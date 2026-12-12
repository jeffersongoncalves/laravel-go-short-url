// Package shorturl is short URLs for Laravel for Go: Create builds a link (random or custom key,
// expiry, visit limit, single use, UTM tags or a UTM template, folder, tags, pixels, custom
// domain); the package registers GET /<prefix>/{key}, which redirects (through a pixel
// interstitial when the link has pixels) and records the visit in the background: hashed and
// anonymized IP, bot, device, browser, OS, referer type, language, UTM tags and geo from CDN
// headers (all from laravel-go-visitor-fingerprint). Changes go to an audit log; Stats merges
// daily aggregates with today's live visits; short-url:aggregate-and-prune, scheduled daily,
// folds yesterday into daily stats and deletes visits past retention. Optional multi-tenancy
// scopes data and enforces plan limits.
package shorturl

import (
	"context"
	"flag"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/console"
	"go.laravel.com/date"
	"go.laravel.com/db"
	"go.laravel.com/model"
	"go.laravel.com/routing"
	"go.laravel.com/schedule"
	"go.laravel.com/schema"
	"go.laravel.com/str"
	"go.laravel.com/urls"
	"go.laravel.com/web"

	vf "github.com/jeffersongoncalves/laravel-go-visitor-fingerprint"
)

// UTMKeys are the UTM tags a link or a visit can carry.
var UTMKeys = []string{"utm_source", "utm_medium", "utm_campaign", "utm_term", "utm_content"}

const maxKeyAttempts = 10

// Config is the package config, read from SHORT_URL_* env vars.
type Config struct {
	// Prefix (SHORT_URL_ROUTE_PREFIX), default empty: links are /{key}.
	Prefix string
	// KeyLength (SHORT_URL_KEY_LENGTH, 4 to 32), default 7.
	KeyLength int
	// Blacklist are words never used or generated as a key (case-insensitive).
	Blacklist []string
	// RequiredUTM (SHORT_URL_REQUIRED_UTM, comma separated) are UTM tags every link must carry.
	RequiredUTM []string
	// DefaultStatusCode (SHORT_URL_DEFAULT_STATUS_CODE), default 302.
	DefaultStatusCode int
	// RetentionDays (SHORT_URL_VISIT_RETENTION_DAYS), default 400; 0 keeps visits forever.
	RetentionDays int
	// HashSalt for visitor IPs: VISITOR_FINGERPRINT_HASH_SALT, falling back to APP_KEY.
	HashSalt string

	// DomainsEnabled (SHORT_URL_DOMAINS_ENABLED): the redirect resolves the request host against
	// verified custom domains; a link only answers on its own domain (or the app's when it has
	// none). Off by default.
	DomainsEnabled bool
	// MaxVerificationFailures (SHORT_URL_DOMAIN_MAX_FAILURES, default 10) failed DNS checks in a
	// row disable a domain.
	MaxVerificationFailures int
	// AppHost is what a CNAME must point to (SHORT_URL_ROUTE_DOMAIN, else APP_URL's host);
	// ServerIP (SHORT_URL_SERVER_IP) what an A record may equal.
	AppHost, ServerIP string
	// DNS answers domain verification lookups; nil = net.DefaultResolver.
	DNS DNS

	// Audit (SHORT_URL_AUDIT_ENABLED, default true) records link changes in short_url_audit_logs;
	// User is the acting user id of a change.
	Audit bool
	User  func(ctx context.Context) *int64

	// PixelProviders are the pixel kinds by key (default DefaultPixelProviders);
	// PixelsRequireConsent (SHORT_URL_PIXELS_REQUIRE_CONSENT) asks before firing them. SiteName
	// (SHORT_URL_SITE_NAME, else APP_NAME) titles the interstitial.
	PixelProviders       map[string]PixelProvider
	PixelsRequireConsent bool
	SiteName             string

	// Importers by driver name: csv and bitly (SHORT_URL_BITLY_ACCESS_TOKEN) by default.
	Importers map[string]Importer

	// Tenant is the current tenant id, ok false when none: nil = no tenancy. Tenant data is
	// stamped with it and Scoped filters on it.
	Tenant func(ctx context.Context) (int64, bool)
	// PlanOf names a tenant's plan (default "default"); Plans are their limits.
	PlanOf func(ctx context.Context, tenant int64) string
	Plans  map[string]Plan
}

// DefaultConfig is the config without env vars.
func DefaultConfig() Config {
	return Config{KeyLength: 7, DefaultStatusCode: http.StatusFound, RetentionDays: 400, MaxVerificationFailures: 10,
		Audit: true, PixelProviders: DefaultPixelProviders(), Importers: map[string]Importer{"csv": CSVImporter{}, "bitly": BitlyImporter{}},
		Blacklist: []string{"admin", "api", "login", "logout", "register", "dashboard", "settings", "app", "www", "short-url"}}
}

// Package registers the migration, the redirect route, short-url:prune and a daily prune.
type Package struct {
	configure []func(cfg *Config)
	config    Config
}

// New returns the package. configure runs after the env vars.
func New(configure ...func(cfg *Config)) *Package {
	p := &Package{configure: configure, config: DefaultConfig()}
	for _, c := range configure {
		c(&p.config)
	}
	return p
}

// Register reads SHORT_URL_*, adds the migration, the command, the daily prune and the redirect
// route (no middleware group, named short-url.redirect).
func (p *Package) Register(app *laravel.Registrar) error {
	env := app.Env()
	cfg := DefaultConfig()
	cfg.Prefix = env.String("SHORT_URL_ROUTE_PREFIX", "")
	cfg.KeyLength = min(max(env.Int("SHORT_URL_KEY_LENGTH", cfg.KeyLength), 4), 32)
	for _, tag := range strings.Split(env.String("SHORT_URL_REQUIRED_UTM", ""), ",") {
		if tag = strings.TrimSpace(tag); tag != "" {
			cfg.RequiredUTM = append(cfg.RequiredUTM, tag)
		}
	}
	cfg.DefaultStatusCode = env.Int("SHORT_URL_DEFAULT_STATUS_CODE", cfg.DefaultStatusCode)
	cfg.RetentionDays = env.Int("SHORT_URL_VISIT_RETENTION_DAYS", cfg.RetentionDays)
	cfg.HashSalt = env.String("VISITOR_FINGERPRINT_HASH_SALT", env.String("APP_KEY", ""))
	cfg.DomainsEnabled = env.Bool("SHORT_URL_DOMAINS_ENABLED", false)
	cfg.MaxVerificationFailures = env.Int("SHORT_URL_DOMAIN_MAX_FAILURES", cfg.MaxVerificationFailures)
	cfg.AppHost = env.String("SHORT_URL_ROUTE_DOMAIN", "")
	if u, err := url.Parse(env.String("APP_URL", "")); cfg.AppHost == "" && err == nil {
		cfg.AppHost = u.Hostname()
	}
	cfg.ServerIP = env.String("SHORT_URL_SERVER_IP", "")
	cfg.Audit = env.Bool("SHORT_URL_AUDIT_ENABLED", true)
	cfg.PixelsRequireConsent = env.Bool("SHORT_URL_PIXELS_REQUIRE_CONSENT", false)
	cfg.SiteName = env.String("SHORT_URL_SITE_NAME", env.String("APP_NAME", "Laravel"))
	cfg.Importers["bitly"] = BitlyImporter{Token: env.String("SHORT_URL_BITLY_ACCESS_TOKEN", "")}
	for _, c := range p.configure {
		c(&cfg)
	}
	p.config = cfg
	app.Services(p)
	app.Migrations(Migrations...)
	app.Commands(&PruneCommand{}, &AggregateAndPruneCommand{}, &VerifyDomainsCommand{}, &ImportCommand{})
	app.Jobs(VerifyDomainJob{})
	app.Schedule(func(_ context.Context, s *schedule.Schedule) {
		s.Call("short-url:aggregate-and-prune", func(ctx context.Context) error {
			if _, err := AggregateDay(ctx, now(ctx).AddDate(0, 0, -1)); err != nil {
				return err
			}
			_, err := Prune(ctx, false)
			return err
		}).DailyAt("02:00")
	})
	app.Bare(func(route *routing.Router, _ *config.Config) {
		route.Get(path(cfg.Prefix, "{key}"), p.Redirect).Name("short-url.redirect")
	})
	return nil
}

// From resolves the registered service.
func From(ctx context.Context) *Package { return laravel.ServicesOf[*Package](ctx) }

func path(prefix, key string) string {
	if prefix = strings.Trim(prefix, "/"); prefix == "" {
		return "/" + key
	}
	return "/" + prefix + "/" + key
}

func now(ctx context.Context) time.Time { return date.Now(ctx).UTC() }

// ShortURL is a link.
type ShortURL struct {
	ID       int64
	UUID     string
	TenantID *int64
	UserID   *int64
	FolderID *int64
	// CustomDomainID is 0 for a link on the app's own host.
	CustomDomainID          int64
	URLKey                  string
	DestinationURL          string
	Title                   *string
	Notes                   *string
	IsEnabled               bool
	RedirectStatusCode      int
	SingleUse               bool
	ForwardQueryParams      bool
	StripUTMFromDestination bool `db:"strip_utm_from_destination"`
	MaxVisits               *int64
	TotalVisits             int64
	UniqueVisits            int64
	BotVisits               int64
	ExpiresAt               *time.Time
	DeactivatedAt           *time.Time
	ExpirationRedirectURL   *string
	UTMSource               *string `db:"utm_source"`
	UTMMedium               *string `db:"utm_medium"`
	UTMCampaign             *string `db:"utm_campaign"`
	UTMTerm                 *string `db:"utm_term"`
	UTMContent              *string `db:"utm_content"`
	TrackVisits             bool
	TrackIPAddress          bool `db:"track_ip_address"`
	LastVisitedAt           *time.Time
	ArchivedAt              *time.Time
	CreatedAt               time.Time
	UpdatedAt               time.Time
}

func (ShortURL) TableName() string { return "short_url_urls" }

// Visit is one recorded redirect.
type Visit struct {
	ID                     int64
	ShortURLID             int64 `db:"short_url_id"`
	TenantID               *int64
	VisitedAt              time.Time
	IPHash                 *string `db:"ip_hash"`
	IPAnonymized           *string `db:"ip_anonymized"`
	DeviceType             *string
	Browser                *string
	BrowserVersion         *string
	OperatingSystem        *string
	OperatingSystemVersion *string
	Country                *string
	CountryCode            *string
	Region                 *string
	City                   *string
	Timezone               *string
	RefererURL             *string `db:"referer_url"`
	RefererHost            *string
	RefererType            *string
	BrowserLanguage        *string
	UTMSource              *string `db:"utm_source"`
	UTMMedium              *string `db:"utm_medium"`
	UTMCampaign            *string `db:"utm_campaign"`
	UTMTerm                *string `db:"utm_term"`
	UTMContent             *string `db:"utm_content"`
	IsBot                  bool
	IsUnique               bool
	CreatedAt              time.Time
	UpdatedAt              time.Time
}

func (Visit) TableName() string { return "short_url_visits" }

// Find finds a link by its key; ok is false when there is none.
func Find(ctx context.Context, key string) (ShortURL, bool, error) {
	link, err := model.Query[ShortURL]().WhereEq("url_key", key).First(ctx)
	if db.IsNotFound(err) {
		return ShortURL{}, false, nil
	}
	return link, err == nil, err
}

// URL is the public link: APP_URL (or https:// + its custom domain) + prefix + key.
func (l ShortURL) URL(ctx context.Context) string {
	p := path(From(ctx).config.Prefix, l.URLKey)
	if l.CustomDomainID != 0 {
		if d, err := model.Find[CustomDomain](ctx, l.CustomDomainID); err == nil {
			return "https://" + d.Domain + p
		}
	}
	return urls.To(ctx, p)
}

// IsExpired reports a link past its expiry.
func (l ShortURL) IsExpired(ctx context.Context) bool {
	return l.ExpiresAt != nil && !l.ExpiresAt.After(now(ctx))
}

// IsActive reports a link enabled, not deactivated, not archived and under its visit limit
// (expiry aside).
func (l ShortURL) IsActive() bool {
	return l.IsEnabled && l.DeactivatedAt == nil && l.ArchivedAt == nil &&
		(l.MaxVisits == nil || l.TotalVisits < *l.MaxVisits)
}

func (l ShortURL) utm() []*string {
	return []*string{l.UTMSource, l.UTMMedium, l.UTMCampaign, l.UTMTerm, l.UTMContent}
}

// FinalURL is where a visit lands: the destination, plus the visitor's query string when
// ForwardQueryParams (minus its UTM tags when StripUTMFromDestination), plus the link's own UTM
// tags, which win.
func (l ShortURL) FinalURL(incomingQuery string) string {
	target, err := url.Parse(l.DestinationURL)
	if err != nil {
		return l.DestinationURL
	}
	own := url.Values{}
	for i, value := range l.utm() {
		if value != nil && *value != "" {
			own.Set(UTMKeys[i], *value)
		}
	}
	var forwarded [][2]string
	if l.ForwardQueryParams && incomingQuery != "" {
		for _, pair := range strings.Split(incomingQuery, "&") {
			raw, rawValue, _ := strings.Cut(pair, "=")
			key, err1 := url.QueryUnescape(raw)
			value, err2 := url.QueryUnescape(rawValue)
			if err1 != nil || err2 != nil || key == "" || own.Has(key) ||
				(l.StripUTMFromDestination && slices.Contains(UTMKeys, key)) {
				continue
			}
			forwarded = append(forwarded, [2]string{key, value})
		}
	}
	if len(forwarded) == 0 && len(own) == 0 {
		return l.DestinationURL
	}
	// Order kept: destination's query, then forwarded, then the link's UTM tags.
	parts := []string{}
	if target.RawQuery != "" {
		parts = append(parts, target.RawQuery)
	}
	for _, kv := range forwarded {
		parts = append(parts, url.QueryEscape(kv[0])+"="+url.QueryEscape(kv[1]))
	}
	for _, key := range UTMKeys {
		if own.Has(key) {
			parts = append(parts, key+"="+url.QueryEscape(own.Get(key)))
		}
	}
	target.RawQuery = strings.Join(parts, "&")
	return target.String()
}

// Link is what Create stores. The zero value of every option is the default.
type Link struct {
	Destination string
	// Key is a custom key instead of a random one: letters, digits, - and _, up to 64.
	Key    string
	Title  string
	Notes  string
	UserID *int64
	// After ExpiresAt, visits get 410 Gone, or go to ExpirationRedirectURL when set.
	ExpiresAt             *time.Time
	ExpirationRedirectURL string
	MaxVisits             *int64
	Disabled              bool
	// StatusCode is 301, 302, 307 or 308; 0 = SHORT_URL_DEFAULT_STATUS_CODE.
	StatusCode int
	// SingleUse: the first visit deactivates the link.
	SingleUse bool
	// NoForwardQuery drops the visitor's query string (forwarded by default).
	NoForwardQuery bool
	// StripUTM drops UTM tags from the forwarded query string.
	StripUTM bool
	// UTM tags (utm_source...) appended to the destination on every visit.
	UTM map[string]string
	// WithoutTracking records no visits (counters stay at zero).
	WithoutTracking bool
	// WithoutIPAddress records visits without IP hash/anonymized IP, so no unique counting.
	WithoutIPAddress bool
	// UTMTemplateID fills the UTM tags not set in UTM from a saved template.
	UTMTemplateID *int64
	FolderID      *int64
	// CustomDomainID nil = the tenant's default domain, if any; a pointer to 0 = the app's host.
	CustomDomainID *int64
	TagIDs         []int64
	PixelIDs       []int64
}

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// ValidKey reports a usable custom key shape.
func ValidKey(key string) bool {
	if len(key) == 0 || len(key) > 64 {
		return false
	}
	for _, c := range key {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func (p *Package) blacklisted(key string) bool {
	return slices.ContainsFunc(p.config.Blacklist, func(word string) bool { return strings.EqualFold(word, key) })
}

func (p *Package) generateKey(ctx context.Context, length int) (string, error) {
	for range maxKeyAttempts {
		key := str.Random(length)
		if p.blacklisted(key) {
			continue
		}
		taken, err := model.Query[ShortURL]().WhereEq("url_key", key).Exists(ctx)
		if err != nil || !taken {
			return key, err
		}
	}
	return "", fmt.Errorf("shorturl: unable to generate a unique key after %d attempts", maxKeyAttempts)
}

// Create validates and stores a link. Errors are *web.Error 422 for a destination that isn't
// http(s), an invalid/reserved/taken key, a bad status code, an unknown UTM tag or a missing
// required one; otherwise the database error.
func Create(ctx context.Context, l Link) (ShortURL, error) {
	p := From(ctx)
	invalid := func(format string, args ...any) (ShortURL, error) {
		return ShortURL{}, web.Errorf(http.StatusUnprocessableEntity, format, args...)
	}
	if !validDestination(l.Destination) {
		return invalid("The destination must be an http(s) URL: %s", l.Destination)
	}
	if err := AssertCanCreateLink(ctx); err != nil {
		return ShortURL{}, err
	}
	defaultStatus, err := settingInt(ctx, "redirect.default_status_code", p.config.DefaultStatusCode)
	if err != nil {
		return ShortURL{}, err
	}
	status := cmpOr(l.StatusCode, defaultStatus)
	if !slices.Contains([]int{301, 302, 307, 308}, status) {
		return invalid("Invalid redirect status code %d", status)
	}
	tags := map[string]string{}
	if l.UTMTemplateID != nil {
		t, err := model.Find[UTMTemplate](ctx, *l.UTMTemplateID)
		if err != nil && !db.IsNotFound(err) {
			return ShortURL{}, err
		}
		maps.Copy(tags, t.UTM())
	}
	maps.Copy(tags, l.UTM)
	utm := make([]*string, len(UTMKeys))
	for key, value := range tags {
		i := slices.Index(UTMKeys, key)
		if i < 0 {
			return invalid("Unknown UTM tag %s", key)
		}
		utm[i] = optional(value)
	}
	for _, required := range p.config.RequiredUTM {
		if i := slices.Index(UTMKeys, required); i < 0 || utm[i] == nil {
			return invalid("The %s UTM tag is required", required)
		}
	}
	domainID := int64(0)
	if l.CustomDomainID != nil {
		domainID = *l.CustomDomainID
	} else if d, ok, err := DefaultDomain(ctx); err != nil {
		return ShortURL{}, err
	} else if ok {
		domainID = d.ID
	}
	key := l.Key
	if key == "" {
		length, err := settingInt(ctx, "key.length", p.config.KeyLength)
		if err != nil {
			return ShortURL{}, err
		}
		if key, err = p.generateKey(ctx, min(max(length, 4), 32)); err != nil {
			return ShortURL{}, err
		}
	} else {
		if !ValidKey(key) || p.blacklisted(key) {
			return invalid("The key %s can't be used", key)
		}
		taken, err := model.Query[ShortURL]().WhereEq("url_key", key).Exists(ctx)
		if err != nil {
			return ShortURL{}, err
		}
		if taken {
			return invalid("The key %s is taken", key)
		}
	}
	link := ShortURL{UUID: str.UUID(), TenantID: tenantPtr(ctx), FolderID: l.FolderID, CustomDomainID: domainID, UserID: l.UserID, URLKey: key, DestinationURL: l.Destination,
		Title: optional(l.Title), Notes: optional(l.Notes), IsEnabled: !l.Disabled, RedirectStatusCode: status,
		SingleUse: l.SingleUse, ForwardQueryParams: !l.NoForwardQuery, StripUTMFromDestination: l.StripUTM,
		MaxVisits: l.MaxVisits, ExpiresAt: l.ExpiresAt, ExpirationRedirectURL: optional(l.ExpirationRedirectURL),
		UTMSource: utm[0], UTMMedium: utm[1], UTMCampaign: utm[2], UTMTerm: utm[3], UTMContent: utm[4],
		TrackVisits: !l.WithoutTracking, TrackIPAddress: !l.WithoutIPAddress}
	if link.ExpiresAt != nil {
		at := link.ExpiresAt.UTC()
		link.ExpiresAt = &at
	}
	if err := model.Create(ctx, &link); err != nil {
		return link, err
	}
	if err := SyncTags(ctx, link.ID, l.TagIDs); err != nil {
		return link, err
	}
	if err := SyncPixels(ctx, link.ID, l.PixelIDs); err != nil {
		return link, err
	}
	return link, audit(ctx, link.ID, "created", nil, link.attributes())
}

func validDestination(dest string) bool {
	u, err := url.Parse(dest)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

func cmpOr(v, fallback int) int {
	if v == 0 {
		return fallback
	}
	return v
}

// hit is what the redirect hands to the background tracker.
type hit struct {
	linkID         int64
	tenantID       *int64
	trackIP        bool
	ip, userAgent  string
	referer        string
	acceptLanguage string
	host, query    string
	geo            vf.GeoLocation
}

// Redirect is GET /<prefix>/{key}: 404 for an unknown, disabled, deactivated, archived or
// used-up link; expired → 410 or its expiration redirect; otherwise redirects with the link's
// status code and records the visit in the background.
func (p *Package) Redirect(r *web.Request) *web.Response {
	link, found, err := Find(r, r.PathValue("key"))
	if err != nil {
		return web.Fail(err)
	}
	if !found || !link.IsActive() {
		return web.Abort(http.StatusNotFound)
	}
	if p.config.DomainsEnabled {
		d, ok, err := DomainForHost(r, r.Hostname())
		if err != nil {
			return web.Fail(err)
		}
		if want := map[bool]int64{true: d.ID}[ok]; link.CustomDomainID != want {
			return web.Abort(http.StatusNotFound)
		}
	}
	if link.IsExpired(r) {
		if link.ExpirationRedirectURL != nil {
			return web.Redirect(*link.ExpirationRedirectURL)
		}
		return web.Abort(http.StatusGone)
	}
	if link.SingleUse {
		// Atomic: of two simultaneous first visits, only one gets through.
		claimed, err := db.Table("short_url_urls").Where("id", "=", link.ID).WhereNull("deactivated_at").
			Update(r, db.Values{"deactivated_at": now(r)})
		if err != nil {
			return web.Fail(err)
		}
		if claimed == 0 {
			return web.Abort(http.StatusNotFound)
		}
	}
	query := r.URL.RawQuery
	if link.TrackVisits {
		h := hit{linkID: link.ID, tenantID: link.TenantID, trackIP: link.TrackIPAddress, ip: r.IP(), userAgent: r.Header.Get("User-Agent"),
			referer: r.Header.Get("Referer"), acceptLanguage: r.Header.Get("Accept-Language"), host: r.Hostname(),
			query: query, geo: vf.GeoFromHeaders(r.Header)}
		r.Background(func(ctx context.Context) error { return p.track(ctx, h) })
	}
	target := link.FinalURL(query)
	scripts, err := p.pixelScripts(r, link)
	if err != nil {
		return web.Fail(err)
	}
	if len(scripts) > 0 {
		return p.renderInterstitial(target, scripts)
	}
	res := web.Redirect(target)
	res.Status = link.RedirectStatusCode
	return res
}

func (p *Package) track(ctx context.Context, h hit) error {
	bot := vf.IsBot(h.userAgent)
	agent := vf.ParseUserAgent(h.userAgent)
	visit := Visit{ShortURLID: h.linkID, TenantID: h.tenantID, VisitedAt: now(ctx), IsBot: bot,
		DeviceType: optional(vf.DeviceType(h.userAgent)), Browser: optional(agent.Browser),
		BrowserVersion: optional(agent.BrowserVersion), OperatingSystem: optional(agent.OperatingSystem),
		OperatingSystemVersion: optional(agent.OperatingSystemVersion), Country: optional(h.geo.Country),
		CountryCode: optional(h.geo.CountryCode), Region: optional(h.geo.Region), City: optional(h.geo.City),
		Timezone: optional(h.geo.Timezone), RefererURL: optional(h.referer),
		RefererType:     optional(vf.ClassifyReferer(h.referer, h.host, vf.RefererDomains{})),
		BrowserLanguage: optional(vf.PreferredLanguage(h.acceptLanguage))}
	if u, err := url.Parse(h.referer); err == nil && h.referer != "" {
		visit.RefererHost = optional(u.Hostname())
	}
	if h.trackIP && h.ip != "" {
		visit.IPHash = optional(vf.HashIP(h.ip, p.config.HashSalt))
		visit.IPAnonymized = optional(vf.AnonymizeIP(h.ip))
	}
	visit.IsUnique = !bot
	if !bot && visit.IPHash != nil {
		seen, err := model.Query[Visit]().WhereEq("short_url_id", h.linkID).WhereEq("ip_hash", *visit.IPHash).Exists(ctx)
		if err != nil {
			return err
		}
		visit.IsUnique = !seen
	}
	if values, err := url.ParseQuery(h.query); err == nil {
		fields := []**string{&visit.UTMSource, &visit.UTMMedium, &visit.UTMCampaign, &visit.UTMTerm, &visit.UTMContent}
		for i, key := range UTMKeys {
			if values.Has(key) {
				*fields[i] = optional(values.Get(key))
			}
		}
	}
	if err := model.Create(ctx, &visit); err != nil {
		return err
	}
	link := func() *db.Query { return db.Table("short_url_urls").Where("id", "=", h.linkID) }
	counters := []string{"bot_visits"}
	if !bot {
		counters = []string{"total_visits"}
		if visit.IsUnique {
			counters = append(counters, "unique_visits")
		}
	}
	for _, column := range counters {
		if _, err := link().Increment(ctx, column, 1); err != nil {
			return err
		}
	}
	_, err := link().Update(ctx, db.Values{"last_visited_at": visit.VisitedAt})
	return err
}

// Prune deletes visits older than RetentionDays (none when it's 0) and returns how many there
// were; dry only counts them.
func Prune(ctx context.Context, dry bool) (int64, error) {
	days := From(ctx).config.RetentionDays
	if days <= 0 {
		return 0, nil
	}
	old := model.Query[Visit]().Where("visited_at", "<", now(ctx).AddDate(0, 0, -days))
	if dry {
		n, err := old.Count(ctx)
		return int64(n), err
	}
	return old.Delete(ctx)
}

// PruneCommand is short-url:prune [--dry-run].
type PruneCommand struct{ dry bool }

func (*PruneCommand) Name() string        { return "short-url:prune" }
func (*PruneCommand) Description() string { return "Delete short URL visits past the retention period" }
func (c *PruneCommand) Flags(flags *flag.FlagSet) {
	flags.BoolVar(&c.dry, "dry-run", false, "Only count them")
}
func (c *PruneCommand) Run(ctx context.Context, out *console.Console) error {
	n, err := Prune(ctx, c.dry)
	if err != nil {
		return err
	}
	verb := "were"
	if c.dry {
		verb = "would be"
	}
	out.Linef("%d visit(s) %s deleted.", n, verb)
	return nil
}

// Migrations creates the short_url_* tables; Register adds them.
var Migrations = []db.Migration{{Name: "2026_12_07_600000_create_short_url_tables", Run: func(ctx context.Context) error {
	err := schema.Create(ctx, "short_url_urls", func(t *schema.Blueprint) {
		t.ID()
		t.String("uuid").Unique()
		t.BigInteger("user_id").Nullable().Index()
		t.String("url_key").Length(64).Unique()
		t.Text("destination_url")
		t.String("title").Nullable()
		t.Text("notes").Nullable()
		t.Boolean("is_enabled").Default(true)
		t.Integer("redirect_status_code").Default(302)
		t.Boolean("single_use").Default(false)
		t.Boolean("forward_query_params").Default(true)
		t.Boolean("strip_utm_from_destination").Default(false)
		t.BigInteger("max_visits").Nullable()
		t.BigInteger("total_visits").Default(0)
		t.BigInteger("unique_visits").Default(0)
		t.BigInteger("bot_visits").Default(0)
		t.Timestamp("expires_at").Nullable()
		t.Timestamp("deactivated_at").Nullable()
		t.Text("expiration_redirect_url").Nullable()
		for _, key := range UTMKeys {
			t.String(key).Nullable()
		}
		t.Boolean("track_visits").Default(true)
		t.Boolean("track_ip_address").Default(true)
		t.Timestamp("last_visited_at").Nullable()
		t.Timestamp("archived_at").Nullable()
		t.Timestamps()
	})
	if err != nil {
		return err
	}
	return schema.Create(ctx, "short_url_visits", func(t *schema.Blueprint) {
		t.ID()
		t.BigInteger("short_url_id").Index()
		t.Timestamp("visited_at").Index()
		t.String("ip_hash").Length(64).Nullable().Index()
		t.String("ip_anonymized").Length(45).Nullable()
		for _, column := range []string{"device_type", "browser", "browser_version", "operating_system",
			"operating_system_version", "country", "country_code", "region", "city", "timezone"} {
			t.String(column).Nullable()
		}
		t.Text("referer_url").Nullable()
		t.String("referer_host").Nullable()
		t.String("referer_type").Length(20).Nullable()
		t.String("browser_language").Length(20).Nullable()
		for _, key := range UTMKeys {
			t.String(key).Nullable()
		}
		t.Boolean("is_bot").Default(false)
		t.Boolean("is_unique").Default(false)
		t.Timestamps()
	})
}}, manageMigration}
