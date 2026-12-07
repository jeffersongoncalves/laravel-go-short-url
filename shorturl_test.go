package shorturl_test

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/laraveltest"
	"go.laravel.com/model"
	"go.laravel.com/webtest"

	"github.com/jeffersongoncalves/laravel-go-short-url"
)

func ok(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newApp(t *testing.T, env map[string]string) (*laraveltest.Client, context.Context) {
	t.Helper()
	vars := map[string]string{"DATABASE_URL": "sqlite::memory:", "APP_URL": "https://sho.rt"}
	for k, v := range env {
		vars[k] = v
	}
	client := laraveltest.New(t, laravel.Options{
		Drivers:  []db.Driver{sqlite.Driver},
		Packages: []laravel.Package{shorturl.New()},
	}, laraveltest.Env(vars), laraveltest.RefreshDatabase)
	return client.WithoutRedirects(), client.Context()
}

func TestCreatesRedirectsAndTracks(t *testing.T) {
	client, ctx := newApp(t, nil)
	link, err := shorturl.Create(ctx, shorturl.Link{Destination: "https://example.com/landing?ref=x", Key: "promo",
		UTM: map[string]string{"utm_medium": "email"}})
	ok(t, err)
	if got := link.URL(ctx); got != "https://sho.rt/promo" {
		t.Errorf("url = %s", got)
	}

	req := httptest.NewRequest("GET", "/promo?utm_source=news&utm_medium=sms&page=2", nil)
	req.RemoteAddr = "203.0.113.9:1234"
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/120.0 Safari/537.36")
	req.Header.Set("Referer", "https://www.google.com/search?q=x")
	req.Header.Set("Accept-Language", "pt-BR,pt;q=0.9")
	req.Header.Set("CF-IPCountry", "BR")
	client.Do(req).AssertStatus(302).
		AssertHeader("Location", "https://example.com/landing?ref=x&utm_source=news&page=2&utm_medium=email")
	bot := httptest.NewRequest("GET", "/promo", nil)
	bot.Header.Set("User-Agent", "Googlebot/2.1")
	client.Do(bot).AssertStatus(302)

	human, err := model.Query[shorturl.Visit]().WhereEq("is_bot", false).First(ctx)
	ok(t, err)
	str := func(s *string) string {
		if s == nil {
			return ""
		}
		return *s
	}
	if !human.IsUnique || str(human.RefererType) != "search" || str(human.RefererHost) != "www.google.com" ||
		str(human.BrowserLanguage) != "pt-BR" || str(human.CountryCode) != "BR" || str(human.UTMSource) != "news" ||
		len(str(human.IPHash)) != 64 || str(human.IPAnonymized) != "203.0.113.0" || str(human.Browser) != "Chrome" {
		t.Errorf("visit = %+v", human)
	}
	link, _, err = shorturl.Find(ctx, "promo")
	ok(t, err)
	if link.TotalVisits != 1 || link.UniqueVisits != 1 || link.BotVisits != 1 || link.LastVisitedAt == nil {
		t.Errorf("counters = %d %d %d", link.TotalVisits, link.UniqueVisits, link.BotVisits)
	}
}

func TestAvailabilityRules(t *testing.T) {
	client, ctx := newApp(t, map[string]string{"SHORT_URL_ROUTE_PREFIX": "go"})
	past := time.Now().Add(-time.Minute)
	one := int64(1)
	create := func(l shorturl.Link) shorturl.ShortURL {
		l.Destination = "https://a.test"
		link, err := shorturl.Create(ctx, l)
		ok(t, err)
		return link
	}
	expired := create(shorturl.Link{ExpiresAt: &past, ExpirationRedirectURL: "https://a.test/expired"})
	gone := create(shorturl.Link{ExpiresAt: &past})
	once := create(shorturl.Link{SingleUse: true, WithoutTracking: true})
	capped := create(shorturl.Link{MaxVisits: &one})
	ok(t, model.Update(ctx, &capped, db.Values{"total_visits": 1}))
	off := create(shorturl.Link{Disabled: true})
	if len(once.URLKey) != 7 {
		t.Errorf("key = %q", once.URLKey)
	}

	get := func(key string) *webtest.Response { return client.Get("/go/" + key) }
	get(expired.URLKey).AssertHeader("Location", "https://a.test/expired")
	get(gone.URLKey).AssertStatus(410)
	get(once.URLKey).AssertStatus(302)
	get(once.URLKey).AssertStatus(404)
	get(capped.URLKey).AssertStatus(404)
	get(off.URLKey).AssertStatus(404)
	get("missing").AssertStatus(404)
	client.Get("/" + gone.URLKey).AssertStatus(404)
}

func TestValidationAndPrune(t *testing.T) {
	client, ctx := newApp(t, map[string]string{"SHORT_URL_REQUIRED_UTM": "utm_medium"})
	medium := map[string]string{"utm_medium": "x"}
	for name, l := range map[string]shorturl.Link{
		"scheme":   {Destination: "javascript:alert(1)", UTM: medium},
		"required": {Destination: "https://a.test"},
		"reserved": {Destination: "https://a.test", Key: "admin", UTM: medium},
		"shape":    {Destination: "https://a.test", Key: "a b", UTM: medium},
		"status":   {Destination: "https://a.test", StatusCode: 200, UTM: medium},
		"unknown":  {Destination: "https://a.test", UTM: map[string]string{"utm_medium": "x", "utm_x": "y"}},
	} {
		if _, err := shorturl.Create(ctx, l); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	link, err := shorturl.Create(ctx, shorturl.Link{Destination: "https://a.test", Key: "k", UTM: medium})
	ok(t, err)
	if _, err := shorturl.Create(ctx, shorturl.Link{Destination: "https://a.test", Key: "k", UTM: medium}); err == nil {
		t.Error("taken key")
	}
	if got := link.FinalURL(""); got != "https://a.test?utm_medium=x" {
		t.Errorf("final = %s", got)
	}

	ok(t, model.Create(ctx, &shorturl.Visit{ShortURLID: link.ID, VisitedAt: time.Now().UTC().AddDate(-2, 0, 0)}))
	client.Command("short-url:prune --dry-run").AssertSuccessful().AssertOutputContains("1 visit(s) would be deleted.")
	n, err := shorturl.Prune(ctx, false)
	if err != nil || n != 1 {
		t.Errorf("pruned = %d, %v", n, err)
	}
}
