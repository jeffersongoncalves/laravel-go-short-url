package shorturl

import (
	"context"
	"flag"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"go.laravel.com/console"
	"go.laravel.com/db"
	"go.laravel.com/model"
	"go.laravel.com/queue"
	"go.laravel.com/str"
	"go.laravel.com/web"
)

// CustomDomain is a domain the app answers short links on.
type CustomDomain struct {
	ID                int64
	TenantID          *int64
	Domain            string
	IsWildcard        bool
	IsDefault         bool
	VerificationToken string
	IsVerified        bool
	VerifiedAt        *time.Time
	DNSRecordType     *string `db:"dns_record_type"`
	LastCheckedAt     *time.Time
	FailureCount      int
	DisabledAt        *time.Time
	RootRedirectURL   *string `db:"root_redirect_url"`
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

func (CustomDomain) TableName() string { return "short_url_custom_domains" }

// IsActive reports a verified, not disabled domain.
func (d CustomDomain) IsActive() bool { return d.IsVerified && d.DisabledAt == nil }

// NewDomain is what CreateDomain stores.
type NewDomain struct {
	Domain          string
	Wildcard        bool
	Default         bool
	RootRedirectURL string
}

// CreateDomain stores an unverified domain with a fresh verification token for the current
// tenant. Errors: *PlanLimitExceeded, a 422 for an empty or taken domain, or the database error.
func CreateDomain(ctx context.Context, n NewDomain) (CustomDomain, error) {
	name := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(n.Domain), "."))
	if name == "" || strings.ContainsAny(name, "/: ") {
		return CustomDomain{}, web.Errorf(http.StatusUnprocessableEntity, "Invalid domain %q", n.Domain)
	}
	if err := AssertCanCreateDomain(ctx); err != nil {
		return CustomDomain{}, err
	}
	taken, err := model.Query[CustomDomain]().WhereEq("domain", name).Exists(ctx)
	if err != nil {
		return CustomDomain{}, err
	}
	if taken {
		return CustomDomain{}, web.Errorf(http.StatusUnprocessableEntity, "The domain %s is taken", name)
	}
	d := CustomDomain{TenantID: tenantPtr(ctx), Domain: name, IsWildcard: n.Wildcard,
		VerificationToken: "short-url-verify-" + str.Random(32), RootRedirectURL: optional(n.RootRedirectURL)}
	if err := model.Create(ctx, &d); err != nil {
		return d, err
	}
	if n.Default {
		return d, SetDefaultDomain(ctx, &d)
	}
	return d, nil
}

// SetDefaultDomain makes d the tenant's default domain (new links fall back to it) and unsets
// the others.
func SetDefaultDomain(ctx context.Context, d *CustomDomain) error {
	q := model.Query[CustomDomain]().Where("id", "!=", d.ID)
	if d.TenantID == nil {
		q = q.WhereNull("tenant_id")
	} else {
		q = q.WhereEq("tenant_id", *d.TenantID)
	}
	if _, err := q.Update(ctx, db.Values{"is_default": false}); err != nil {
		return err
	}
	return model.Update(ctx, d, db.Values{"is_default": true})
}

// DefaultDomain is the current tenant's active default domain; ok false when none.
func DefaultDomain(ctx context.Context) (CustomDomain, bool, error) {
	d, err := Scoped[CustomDomain](ctx).WhereEq("is_default", true).WhereEq("is_verified", true).
		WhereNull("disabled_at").First(ctx)
	if db.IsNotFound(err) {
		return d, false, nil
	}
	return d, err == nil, err
}

// DomainForHost is the active domain matching host exactly, or a wildcard domain host is a
// subdomain of (the longest wins).
func DomainForHost(ctx context.Context, host string) (CustomDomain, bool, error) {
	host = strings.ToLower(host)
	domains, err := model.Query[CustomDomain]().WhereEq("is_verified", true).WhereNull("disabled_at").Get(ctx)
	if err != nil {
		return CustomDomain{}, false, err
	}
	slices.SortFunc(domains, func(a, b CustomDomain) int { return len(b.Domain) - len(a.Domain) })
	for _, d := range domains {
		if host == d.Domain || (d.IsWildcard && strings.HasSuffix(host, "."+d.Domain)) {
			return d, true, nil
		}
	}
	return CustomDomain{}, false, nil
}

// DNS is what domain verification looks up; *net.Resolver satisfies it.
type DNS interface {
	LookupTXT(ctx context.Context, name string) ([]string, error)
	LookupCNAME(ctx context.Context, host string) (string, error)
	LookupHost(ctx context.Context, host string) ([]string, error)
}

// VerificationResult is the outcome of one DNS check.
type VerificationResult struct {
	Verified bool
	Method   string // txt, cname or a
	Error    string
}

// CheckDomain looks for, in order: a TXT record on _short-url-verify.<domain> containing token,
// a CNAME to the app host (Config.AppHost) or an A record equal to Config.ServerIP.
func CheckDomain(ctx context.Context, domain, token string) VerificationResult {
	cfg := From(ctx).config
	resolver := cfg.DNS
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	if records, err := resolver.LookupTXT(ctx, "_short-url-verify."+domain); err == nil {
		for _, r := range records {
			if strings.Contains(r, token) {
				return VerificationResult{Verified: true, Method: "txt"}
			}
		}
	}
	if cfg.AppHost != "" {
		if cname, err := resolver.LookupCNAME(ctx, domain); err == nil &&
			strings.EqualFold(strings.TrimSuffix(cname, "."), cfg.AppHost) {
			return VerificationResult{Verified: true, Method: "cname"}
		}
	}
	if cfg.ServerIP != "" {
		if ips, err := resolver.LookupHost(ctx, domain); err == nil && slices.Contains(ips, cfg.ServerIP) {
			return VerificationResult{Verified: true, Method: "a"}
		}
	}
	return VerificationResult{Error: "No matching DNS record found."}
}

// VerifyDomain checks d's DNS and saves the outcome; MaxVerificationFailures failures in a row
// disable it.
func VerifyDomain(ctx context.Context, d *CustomDomain) (VerificationResult, error) {
	result := CheckDomain(ctx, d.Domain, d.VerificationToken)
	at := now(ctx)
	if result.Verified {
		return result, model.Update(ctx, d, db.Values{"is_verified": true, "verified_at": at,
			"dns_record_type": result.Method, "failure_count": 0, "last_checked_at": at})
	}
	values := db.Values{"failure_count": d.FailureCount + 1, "last_checked_at": at}
	if max := From(ctx).config.MaxVerificationFailures; max > 0 && d.FailureCount+1 >= max && d.DisabledAt == nil {
		values["disabled_at"] = at
	}
	return result, model.Update(ctx, d, values)
}

// VerifyDomainJob re-checks one domain on the queue.
type VerifyDomainJob struct {
	DomainID int64
}

func (VerifyDomainJob) JobName() string { return "short-url:verify-domain" }

func (j VerifyDomainJob) Handle(ctx context.Context) error {
	d, err := model.Find[CustomDomain](ctx, j.DomainID)
	if db.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = VerifyDomain(ctx, &d)
	return err
}

// VerifyDomainsCommand is short-url:verify-domains: queues a check of every domain not disabled.
type VerifyDomainsCommand struct{}

func (*VerifyDomainsCommand) Name() string { return "short-url:verify-domains" }
func (*VerifyDomainsCommand) Description() string {
	return "Re-check DNS verification for every non-disabled custom domain"
}
func (*VerifyDomainsCommand) Flags(*flag.FlagSet) {}
func (*VerifyDomainsCommand) Run(ctx context.Context, out *console.Console) error {
	ids, err := model.Query[CustomDomain]().WhereNull("disabled_at").Pluck[int64](ctx, "id")
	if err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := queue.Dispatch(ctx, VerifyDomainJob{DomainID: id}); err != nil {
			return err
		}
	}
	out.Linef("%d domain(s) queued.", len(ids))
	return nil
}
