![Laravel Go Short URL](banners/laravel-go-short-url.png)

# Laravel Go Short URL

[![Release](https://img.shields.io/github/v/release/jeffersongoncalves/laravel-go-short-url?style=flat-square)](https://github.com/jeffersongoncalves/laravel-go-short-url/releases)
[![Tests](https://img.shields.io/github/actions/workflow/status/jeffersongoncalves/laravel-go-short-url/tests.yml?branch=main&label=tests&style=flat-square)](https://github.com/jeffersongoncalves/laravel-go-short-url/actions/workflows/tests.yml)
[![License](https://img.shields.io/github/license/jeffersongoncalves/laravel-go-short-url?style=flat-square)](LICENSE.md)

Short URLs for [Laravel for Go](https://go.laravel.com): random or custom keys, expiry with an optional fallback redirect, visit limits, single-use links, UTM tags and templates, query forwarding, folders, tags, tracking pixels, custom domains with DNS verification, an audit log, daily stats, CSV/Bitly import, CSV export, stored settings and optional multi-tenancy with plan limits. Every redirect records the visit in the background: hashed and anonymized IP, unique and bot visits, device, browser, OS, referer type, language, UTM tags and geo from CDN headers (via [laravel-go-visitor-fingerprint](https://github.com/jeffersongoncalves/laravel-go-visitor-fingerprint)).

Go port of [jeffersongoncalves/laravel-short-url](https://github.com/jeffersongoncalves/laravel-short-url).

> Laravel for Go is in beta (0.x). This module follows it and may break with it until 1.0.

## Installation

```bash
go get github.com/jeffersongoncalves/laravel-go-short-url
```

```go
import shorturl "github.com/jeffersongoncalves/laravel-go-short-url"

laravel.Options{
	Packages: []laravel.Package{shorturl.New()},
}
```

The package adds the `short_url_*` migrations, the `GET /<prefix>/{key}` route (no middleware group, named `short-url.redirect`), the `short-url:prune`, `short-url:aggregate-and-prune`, `short-url:verify-domains` and `short-url:import` commands, the domain verification job and a daily aggregate-and-prune at 02:00.

| Env | Default | |
|---|---|---|
| `SHORT_URL_ROUTE_PREFIX` | | Links are `/<prefix>/{key}`; empty = `/{key}` |
| `SHORT_URL_KEY_LENGTH` | `7` | Random key length (4 to 32) |
| `SHORT_URL_REQUIRED_UTM` | | Comma separated UTM tags every link must carry |
| `SHORT_URL_DEFAULT_STATUS_CODE` | `302` | 301, 302, 307 or 308 |
| `SHORT_URL_VISIT_RETENTION_DAYS` | `400` | `0` keeps visits forever |
| `VISITOR_FINGERPRINT_HASH_SALT` | `APP_KEY` | Salt of the IP hash |
| `SHORT_URL_DOMAINS_ENABLED` | `false` | Resolve the request host against verified custom domains |
| `SHORT_URL_DOMAIN_MAX_FAILURES` | `10` | Failed DNS checks in a row before a domain is disabled |
| `SHORT_URL_ROUTE_DOMAIN` | `APP_URL` host | What a domain's CNAME must point to |
| `SHORT_URL_SERVER_IP` | | What a domain's A record may equal |
| `SHORT_URL_AUDIT_ENABLED` | `true` | Record link changes |
| `SHORT_URL_PIXELS_REQUIRE_CONSENT` | `false` | Ask before firing pixels |
| `SHORT_URL_SITE_NAME` | `APP_NAME` | Title of the pixel interstitial |
| `SHORT_URL_BITLY_ACCESS_TOKEN` | | Token of the Bitly importer |

`Config.Blacklist` holds keys never used or generated (admin, api, login...).

## Usage

```go
link, err := shorturl.Create(ctx, shorturl.Link{
	Destination: "https://example.com/landing",
	Key:         "promo", // empty = random
	UTM:         map[string]string{"utm_medium": "email"},
	ExpiresAt:   &deadline, ExpirationRedirectURL: "https://example.com/expired",
	MaxVisits:   &limit,
	SingleUse:   true,
}) // err is a *web.Error 422 for a bad destination, key, status code or UTM tag

link.URL(ctx) // https://your.app/promo

link, found, err := shorturl.Find(ctx, "promo")
link.TotalVisits, link.UniqueVisits, link.BotVisits
```

A visit to an unknown, disabled, deactivated, archived or used-up link is a `404`; an expired one is a `410`, or its expiration redirect. The visitor's query string is forwarded (`NoForwardQuery` drops it, `StripUTM` drops its UTM tags) and the link's own UTM tags win. `WithoutTracking` records nothing; `WithoutIPAddress` records visits without the IP.

```bash
your-app short-url:prune [--dry-run]
```

### Organizing links

```go
link, err := shorturl.Create(ctx, shorturl.Link{
	Destination:   "https://example.com",
	UTMTemplateID: &template.ID, // fills the UTM tags not given in UTM
	FolderID:      &folder.ID,
	TagIDs:        []int64{tag.ID},
	PixelIDs:      []int64{pixel.ID},
})
link, err = shorturl.Update(ctx, link, db.Values{"title": "Spring sale", "utm_template_id": template.ID})
err = shorturl.Delete(ctx, link)
logs, err := shorturl.AuditLogs(ctx, link.ID) // created, updated (before/after of the changed columns), deleted
```

`Folder` (nested through `ParentID`), `Tag`, `UTMTemplate` and `Pixel` are plain models: create them with `model.Create`. `SyncTags` and `SyncPixels` replace a link's set. `Config.User` names the user recorded in the audit log.

A link with pixels redirects through a short interstitial that runs each pixel's script first (or after consent with `SHORT_URL_PIXELS_REQUIRE_CONSENT`). Providers come from `Config.PixelProviders`: `meta_pixel`, `google_ads`, `tiktok_pixel` and `google_analytics` by default, each script filled from the pixel's `Config` (`{pixel_id}`...).

### Custom domains

```go
d, err := shorturl.CreateDomain(ctx, shorturl.NewDomain{Domain: "go.acme.com", Default: true})
// The owner adds a TXT record on _short-url-verify.go.acme.com with d.VerificationToken,
// a CNAME to the app host, or an A record to SHORT_URL_SERVER_IP.
result, err := shorturl.VerifyDomain(ctx, &d) // or short-url:verify-domains, which queues every domain
```

New links use the tenant's verified default domain unless `Link.CustomDomainID` says otherwise (a pointer to `0` = the app's host). With `SHORT_URL_DOMAINS_ENABLED`, a link only answers on its own domain, and `link.URL(ctx)` uses it. Wildcard domains match their subdomains. Keys stay unique across every domain.

### Stats

```go
stats, err := shorturl.Stats(ctx, shorturl.StatsQuery{LinkIDs: []int64{link.ID}, From: from, To: to})
stats.TotalVisits, stats.UniqueVisits, stats.BotVisits
stats.Breakdown("country_stats") // also device, browser, os, city, referer, referer_type, utm_source,
                                 // utm_medium, utm_campaign, language and hourly
```

Days before today come from `short_url_daily_stats`, which `short-url:aggregate-and-prune [--date=Y-m-d]` fills (yesterday by default, every night at 02:00) before pruning; today is counted live from the visits. `LinkIDs: nil` aggregates every link (of the current tenant).

### Import and export

```bash
your-app short-url:import csv links.csv --dry-run   # columns destination_url, url_key, title
your-app short-url:import bitly <group-guid>
```

`shorturl.Import(ctx, driver, source)` does the same in code, `shorturl.ExportCSV(ctx, w)` writes every link. Add your own importer to `Config.Importers`.

### Settings and tenancy

`SetSetting(ctx, "redirect.default_status_code", 301)` and `"key.length"` override the config at runtime (`GetSetting`, `ForgetSetting`, `SettingsSchema` for a settings screen).

```go
shorturl.New(func(c *shorturl.Config) {
	c.Tenant = func(ctx context.Context) (int64, bool) { return currentTeam(ctx) }
	c.PlanOf = func(ctx context.Context, tenant int64) string { return planOf(tenant) }
	c.Plans = map[string]shorturl.Plan{"default": {LinksPerMonth: ptr(100), Domains: ptr(1)}}
})
```

With a tenant, links, domains, visits and settings are stamped with it, `shorturl.Scoped[T](ctx)` queries only its rows, and creating past a plan limit fails with `*shorturl.PlanLimitExceeded`.

Errors come back as `error`. Differences from the PHP package: no Filament resources, QR codes, password or warning pages, targeting rules, A/B rotation or geo fences, Safe Browsing, server-side analytics, conversions, alerts, scheduled reports, root redirects of custom domains, rate limits, VPN detection, ClickHouse/Redis visit drivers or counter buffering. Per-plan retention is not applied: `SHORT_URL_VISIT_RETENTION_DAYS` holds for every tenant.

## Testing

```bash
go test ./...
```

## License

The MIT License (MIT). See [LICENSE](LICENSE.md).
