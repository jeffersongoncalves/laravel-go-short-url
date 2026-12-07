![Laravel Go Short URL](banners/laravel-go-short-url.png)

# Laravel Go Short URL

[![Release](https://img.shields.io/github/v/release/jeffersongoncalves/laravel-go-short-url?style=flat-square)](https://github.com/jeffersongoncalves/laravel-go-short-url/releases)
[![Tests](https://img.shields.io/github/actions/workflow/status/jeffersongoncalves/laravel-go-short-url/tests.yml?branch=main&label=tests&style=flat-square)](https://github.com/jeffersongoncalves/laravel-go-short-url/actions/workflows/tests.yml)
[![License](https://img.shields.io/github/license/jeffersongoncalves/laravel-go-short-url?style=flat-square)](LICENSE.md)

Short URLs for [Laravel for Go](https://go.laravel.com): random or custom keys, expiry with an optional fallback redirect, visit limits, single-use links, UTM tags and query forwarding. Every redirect records the visit in the background: hashed and anonymized IP, unique and bot visits, device, browser, OS, referer type, language, UTM tags and geo from CDN headers (via [laravel-go-visitor-fingerprint](https://github.com/jeffersongoncalves/laravel-go-visitor-fingerprint)).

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

The package adds the `short_url_urls` and `short_url_visits` migrations, the `GET /<prefix>/{key}` route (no middleware group, named `short-url.redirect`), the `short-url:prune` command and a daily prune.

| Env | Default | |
|---|---|---|
| `SHORT_URL_ROUTE_PREFIX` | | Links are `/<prefix>/{key}`; empty = `/{key}` |
| `SHORT_URL_KEY_LENGTH` | `7` | Random key length (4 to 32) |
| `SHORT_URL_REQUIRED_UTM` | | Comma separated UTM tags every link must carry |
| `SHORT_URL_DEFAULT_STATUS_CODE` | `302` | 301, 302, 307 or 308 |
| `SHORT_URL_VISIT_RETENTION_DAYS` | `400` | `0` keeps visits forever |
| `VISITOR_FINGERPRINT_HASH_SALT` | `APP_KEY` | Salt of the IP hash |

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

Errors come back as `error`. Differences from the PHP package: no Filament resources, QR codes, password or warning pages, custom domains, rate limits, VPN detection, ClickHouse/Redis visit drivers or counter buffering.

## Testing

```bash
go test ./...
```

## License

The MIT License (MIT). See [LICENSE](LICENSE.md).
