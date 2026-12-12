package shorturl_test

import (
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/httpclienttest"
	"go.laravel.com/laraveltest"
	"go.laravel.com/model"

	"github.com/jeffersongoncalves/laravel-go-short-url"
)

func ptr[T any](v T) *T { return &v }

func newConfigured(t *testing.T, env map[string]string, configure func(c *shorturl.Config)) (*laraveltest.Client, context.Context) {
	t.Helper()
	vars := map[string]string{"DATABASE_URL": "sqlite::memory:", "APP_URL": "https://sho.rt"}
	for k, v := range env {
		vars[k] = v
	}
	if configure == nil {
		configure = func(*shorturl.Config) {}
	}
	client := laraveltest.New(t, laravel.Options{
		Drivers:  []db.Driver{sqlite.Driver},
		Packages: []laravel.Package{shorturl.New(configure)},
	}, laraveltest.Env(vars), laraveltest.RefreshDatabase)
	return client.WithoutRedirects(), client.Context()
}

func TestTenancyScopesAndPlanLimits(t *testing.T) {
	tenant := int64(7)
	_, ctx := newConfigured(t, nil, func(c *shorturl.Config) {
		c.Tenant = func(context.Context) (int64, bool) { return tenant, tenant != 0 }
		c.Plans = map[string]shorturl.Plan{"default": {LinksPerMonth: ptr(2), Domains: ptr(1)}}
	})
	for range 2 {
		_, err := shorturl.Create(ctx, shorturl.Link{Destination: "https://example.com"})
		ok(t, err)
	}
	_, err := shorturl.Create(ctx, shorturl.Link{Destination: "https://example.com"})
	var limit *shorturl.PlanLimitExceeded
	if !errors.As(err, &limit) || limit.Limit != "links_per_month" || limit.Max != 2 {
		t.Fatalf("err = %v", err)
	}
	_, err = shorturl.CreateDomain(ctx, shorturl.NewDomain{Domain: "go.acme.com"})
	ok(t, err)
	if _, err = shorturl.CreateDomain(ctx, shorturl.NewDomain{Domain: "two.acme.com"}); !errors.As(err, &limit) {
		t.Fatalf("domain err = %v", err)
	}

	tenant = 8
	mine, err := shorturl.Scoped[shorturl.ShortURL](ctx).Count(ctx)
	ok(t, err)
	if mine != 0 {
		t.Errorf("tenant 8 sees %d links", mine)
	}
	link, err := shorturl.Create(ctx, shorturl.Link{Destination: "https://example.com"})
	ok(t, err)
	if link.TenantID == nil || *link.TenantID != 8 {
		t.Errorf("tenant = %v", link.TenantID)
	}
}

func TestSettingsOverrideDefaults(t *testing.T) {
	_, ctx := newConfigured(t, nil, nil)
	ok(t, shorturl.SetSetting(ctx, "redirect.default_status_code", 301))
	ok(t, shorturl.SetSetting(ctx, "key.length", 12))
	link, err := shorturl.Create(ctx, shorturl.Link{Destination: "https://example.com"})
	ok(t, err)
	if link.RedirectStatusCode != 301 || len(link.URLKey) != 12 {
		t.Errorf("status %d key %q", link.RedirectStatusCode, link.URLKey)
	}
	ok(t, shorturl.ForgetSetting(ctx, "key.length"))
	var length int
	found, err := shorturl.GetSetting(ctx, "key.length", &length)
	ok(t, err)
	if found {
		t.Error("forgotten setting still found")
	}
}

func TestTemplatesTagsPixelsAndAudit(t *testing.T) {
	client, ctx := newConfigured(t, map[string]string{"SHORT_URL_REQUIRED_UTM": "utm_medium"}, func(c *shorturl.Config) {
		c.User = func(context.Context) *int64 { return ptr(int64(42)) }
	})
	tmpl := shorturl.UTMTemplate{Name: "Mail", UTMSource: ptr("newsletter"), UTMMedium: ptr("email")}
	ok(t, model.Create(ctx, &tmpl))
	tag := shorturl.Tag{Name: "promo"}
	ok(t, model.Create(ctx, &tag))
	folder := shorturl.Folder{Name: "Campaigns"}
	ok(t, model.Create(ctx, &folder))
	pixel := shorturl.Pixel{Name: "Meta", ProviderKey: "meta_pixel", Config: db.JSON[map[string]string]{V: map[string]string{"pixel_id": "123"}}}
	ok(t, model.Create(ctx, &pixel))

	link, err := shorturl.Create(ctx, shorturl.Link{Destination: "https://example.com", Key: "mail",
		UTMTemplateID: &tmpl.ID, UTM: map[string]string{"utm_source": "mine"}, FolderID: &folder.ID,
		TagIDs: []int64{tag.ID, tag.ID}, PixelIDs: []int64{pixel.ID}})
	ok(t, err)
	if *link.UTMSource != "mine" || *link.UTMMedium != "email" || *link.FolderID != folder.ID {
		t.Errorf("utm %s/%s", *link.UTMSource, *link.UTMMedium)
	}
	tags, err := link.Tags(ctx)
	ok(t, err)
	if len(tags) != 1 || tags[0].Name != "promo" {
		t.Errorf("tags = %+v", tags)
	}

	res := client.Do(httptest.NewRequest("GET", "/mail", nil)).AssertOK()
	for _, want := range []string{"fbq('init','123')", "https://example.com?utm_source=mine\\u0026utm_medium=email"} {
		if !strings.Contains(res.Body, want) {
			t.Errorf("interstitial lacks %q:\n%s", want, res.Body)
		}
	}

	if _, err := shorturl.Update(ctx, link, db.Values{"utm_medium": nil}); err == nil {
		t.Error("required utm_medium removed")
	}
	link, err = shorturl.Update(ctx, link, db.Values{"title": "Mail campaign"})
	ok(t, err)
	ok(t, shorturl.Delete(ctx, link))
	logs, err := shorturl.AuditLogs(ctx, link.ID)
	ok(t, err)
	if len(logs) != 3 || logs[0].Event != "deleted" || logs[1].Event != "updated" || logs[2].Event != "created" {
		t.Fatalf("logs = %+v", logs)
	}
	if logs[1].After.V["title"] != "Mail campaign" || logs[1].Before.V["title"] != nil || *logs[1].UserID != 42 {
		t.Errorf("update log = %+v / %+v", logs[1].Before.V, logs[1].After.V)
	}
}

type fakeDNS struct{ txt map[string][]string }

func (f fakeDNS) LookupTXT(_ context.Context, name string) ([]string, error) { return f.txt[name], nil }
func (fakeDNS) LookupCNAME(context.Context, string) (string, error)          { return "", errors.New("none") }
func (fakeDNS) LookupHost(context.Context, string) ([]string, error)         { return nil, errors.New("none") }

func TestCustomDomains(t *testing.T) {
	dns := fakeDNS{txt: map[string][]string{}}
	client, ctx := newConfigured(t, map[string]string{"SHORT_URL_DOMAINS_ENABLED": "true", "SHORT_URL_DOMAIN_MAX_FAILURES": "2"},
		func(c *shorturl.Config) { c.DNS = dns })
	d, err := shorturl.CreateDomain(ctx, shorturl.NewDomain{Domain: "Go.Acme.com", Default: true})
	ok(t, err)
	if d.Domain != "go.acme.com" || !strings.HasPrefix(d.VerificationToken, "short-url-verify-") {
		t.Fatalf("domain = %+v", d)
	}
	if _, found, _ := shorturl.DefaultDomain(ctx); found {
		t.Error("unverified domain is default")
	}

	bad, err := shorturl.CreateDomain(ctx, shorturl.NewDomain{Domain: "bad.example"})
	ok(t, err)
	for range 2 {
		_, err := shorturl.VerifyDomain(ctx, &bad)
		ok(t, err)
	}
	if bad.DisabledAt == nil || bad.FailureCount != 2 {
		t.Errorf("bad = %+v", bad)
	}

	dns.txt["_short-url-verify.go.acme.com"] = []string{d.VerificationToken}
	result, err := shorturl.VerifyDomain(ctx, &d)
	ok(t, err)
	if !result.Verified || result.Method != "txt" || !d.IsVerified {
		t.Fatalf("result = %+v", result)
	}

	onDomain, err := shorturl.Create(ctx, shorturl.Link{Destination: "https://example.com/a", Key: "a"})
	ok(t, err)
	onApp, err := shorturl.Create(ctx, shorturl.Link{Destination: "https://example.com/b", Key: "b", CustomDomainID: ptr(int64(0))})
	ok(t, err)
	if onDomain.CustomDomainID != d.ID || onDomain.URL(ctx) != "https://go.acme.com/a" || onApp.URL(ctx) != "https://sho.rt/b" {
		t.Fatalf("urls %s %s", onDomain.URL(ctx), onApp.URL(ctx))
	}
	client.Do(httptest.NewRequest("GET", "https://go.acme.com/a", nil)).AssertStatus(302)
	client.Do(httptest.NewRequest("GET", "https://sho.rt/a", nil)).AssertNotFound()
	client.Do(httptest.NewRequest("GET", "https://go.acme.com/b", nil)).AssertNotFound()
	client.Do(httptest.NewRequest("GET", "https://sho.rt/b", nil)).AssertStatus(302)
}

func TestStatsMergeDailyAndLive(t *testing.T) {
	_, ctx := newConfigured(t, nil, nil)
	link, err := shorturl.Create(ctx, shorturl.Link{Destination: "https://example.com"})
	ok(t, err)
	today := time.Now().UTC()
	yesterday := today.AddDate(0, 0, -1)
	visit := func(at time.Time, ip, country string, bot bool) {
		v := shorturl.Visit{ShortURLID: link.ID, VisitedAt: at, IPHash: ptr(ip), CountryCode: ptr(country), IsBot: bot}
		ok(t, model.Create(ctx, &v))
	}
	visit(yesterday, "a", "BR", false)
	visit(yesterday, "a", "BR", false)
	visit(yesterday, "b", "US", true)
	visit(today, "c", "BR", false)

	n, err := shorturl.AggregateDay(ctx, yesterday)
	ok(t, err)
	if n != 1 {
		t.Fatalf("aggregated %d", n)
	}
	// Raw rows of yesterday go away: the daily row must carry them.
	_, err = db.Table("short_url_visits").Where("visited_at", "<", today.Truncate(24*time.Hour)).Delete(ctx)
	ok(t, err)

	stats, err := shorturl.Stats(ctx, shorturl.StatsQuery{LinkIDs: []int64{link.ID}, From: yesterday, To: today})
	ok(t, err)
	if stats.TotalVisits != 3 || stats.UniqueVisits != 2 || stats.BotVisits != 1 || stats.Breakdown("country_stats")["BR"] != 3 {
		t.Errorf("stats = %+v", stats)
	}
	if stats.Breakdown("hourly_stats")[strconv.Itoa(today.Hour())] != 4 { // bots included, as in PHP
		t.Errorf("hourly = %v", stats.Breakdown("hourly_stats"))
	}
	none, err := shorturl.Stats(ctx, shorturl.StatsQuery{LinkIDs: []int64{}, From: yesterday, To: today})
	ok(t, err)
	if none.TotalVisits != 0 {
		t.Error("empty set counted visits")
	}
}

func TestCSVImportExportAndBitly(t *testing.T) {
	client, ctx := newConfigured(t, map[string]string{"SHORT_URL_BITLY_ACCESS_TOKEN": "tok"}, nil)
	file := filepath.Join(t.TempDir(), "links.csv")
	ok(t, os.WriteFile(file, []byte("destination_url,url_key,title\nhttps://example.com/1,one,First\n,,\nnot-a-url,,\n"), 0o600))
	report, err := shorturl.Import(ctx, "csv", file)
	ok(t, err)
	if report.Imported != 1 || report.Skipped != 1 || report.Failed != 1 || !strings.HasPrefix(report.Errors[0], "Row 3:") {
		t.Errorf("report = %+v", report)
	}

	httpclienttest.New(client).Respond("api-ssl.bitly.com/*", httpclienttest.JSON(map[string]any{
		"links":      []map[string]string{{"id": "bit.ly/x", "long_url": "https://example.com/2", "title": "Two"}},
		"pagination": map[string]any{"total": 1, "next": ""},
	}))
	report, err = shorturl.Import(ctx, "bitly", "GROUP")
	ok(t, err)
	if report.Imported != 1 {
		t.Errorf("bitly = %+v", report)
	}

	var out strings.Builder
	ok(t, shorturl.ExportCSV(ctx, &out))
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 || !strings.Contains(lines[1], ",one,https://example.com/1,First,true,0,0,") {
		t.Errorf("csv = %q", out.String())
	}
}
