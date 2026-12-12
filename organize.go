package shorturl

import (
	"context"
	"html/template"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"go.laravel.com/db"
	"go.laravel.com/model"
	"go.laravel.com/web"
)

// Folder groups links; folders nest through ParentID.
type Folder struct {
	ID        int64
	TenantID  *int64
	ParentID  *int64
	Name      string
	Color     *string
	CreatedAt time.Time
	UpdatedAt time.Time
}

func (Folder) TableName() string { return "short_url_folders" }

// Tag labels links (many to many).
type Tag struct {
	ID        int64
	TenantID  *int64
	Name      string
	Color     *string
	CreatedAt time.Time
	UpdatedAt time.Time
}

func (Tag) TableName() string { return "short_url_tags" }

// UTMTemplate is a saved set of UTM tags a link can start from (Link.UTMTemplateID).
type UTMTemplate struct {
	ID          int64
	TenantID    *int64
	Name        string
	UTMSource   *string `db:"utm_source"`
	UTMMedium   *string `db:"utm_medium"`
	UTMCampaign *string `db:"utm_campaign"`
	UTMTerm     *string `db:"utm_term"`
	UTMContent  *string `db:"utm_content"`
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

func (UTMTemplate) TableName() string { return "short_url_utm_templates" }

// UTM is the template's tags by UTMKeys name, unset ones left out.
func (t UTMTemplate) UTM() map[string]string {
	out := map[string]string{}
	for i, v := range []*string{t.UTMSource, t.UTMMedium, t.UTMCampaign, t.UTMTerm, t.UTMContent} {
		if v != nil && *v != "" {
			out[UTMKeys[i]] = *v
		}
	}
	return out
}

// Pixel is a tracking script fired on an interstitial before the redirect.
type Pixel struct {
	ID          int64
	TenantID    *int64
	Name        string
	ProviderKey string
	Config      db.JSON[map[string]string]
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

func (Pixel) TableName() string { return "short_url_pixels" }

// PixelField is one config input of a provider.
type PixelField struct{ Key, Label string }

// PixelProvider renders a pixel's script: each {field} of Script is replaced by its config value.
type PixelProvider struct {
	Label  string
	Fields []PixelField
	Script string
}

// Render fills the script with config.
func (p PixelProvider) Render(config map[string]string) string {
	s := p.Script
	for k, v := range config {
		s = strings.ReplaceAll(s, "{"+k+"}", v)
	}
	return s
}

// DefaultPixelProviders are meta_pixel, google_ads, tiktok_pixel and google_analytics.
func DefaultPixelProviders() map[string]PixelProvider {
	gtag := func(field string) string {
		return "var s=document.createElement('script');s.src='https://www.googletagmanager.com/gtag/js?id={" + field + "}';" +
			"s.async=true;document.head.appendChild(s);window.dataLayer=window.dataLayer||[];" +
			"function gtag(){dataLayer.push(arguments);}gtag('js',new Date());gtag('config','{" + field + "}');"
	}
	return map[string]PixelProvider{
		"meta_pixel": {Label: "Meta Pixel", Fields: []PixelField{{"pixel_id", "Pixel ID"}}, Script: "!function(f,b,e,v,n,t,s){if(f.fbq)return;n=f.fbq=function(){n.callMethod?" +
			"n.callMethod.apply(n,arguments):n.queue.push(arguments)};if(!f._fbq)f._fbq=n;n.push=n;n.loaded=!0;n.version='2.0';" +
			"n.queue=[];t=b.createElement(e);t.async=!0;t.src=v;s=b.getElementsByTagName(e)[0];s.parentNode.insertBefore(t,s)}" +
			"(window,document,'script','https://connect.facebook.net/en_US/fbevents.js');fbq('init','{pixel_id}');fbq('track','PageView');"},
		"google_ads": {Label: "Google Ads", Fields: []PixelField{{"conversion_id", "Conversion ID"}}, Script: gtag("conversion_id")},
		"tiktok_pixel": {Label: "TikTok Pixel", Fields: []PixelField{{"pixel_id", "Pixel ID"}}, Script: "!function(w,d,t){w.TiktokAnalyticsObject=t;var ttq=w[t]=w[t]||[];" +
			"ttq.load=function(e){var s=d.createElement('script');s.async=!0;s.src='https://analytics.tiktok.com/i18n/pixel/events.js?sdkid='+e;" +
			"d.getElementsByTagName('script')[0].parentNode.insertBefore(s,d.getElementsByTagName('script')[0]);};ttq.load('{pixel_id}');ttq.page();}(window,document,'ttq');"},
		"google_analytics": {Label: "Google Analytics (GA4)", Fields: []PixelField{{"measurement_id", "Measurement ID"}}, Script: gtag("measurement_id")},
	}
}

// AuditLog is one created/updated/deleted change of a link. It has no foreign key, so it
// outlives the link.
type AuditLog struct {
	ID         int64
	ShortURLID int64 `db:"short_url_id"`
	UserID     *int64
	Event      string
	Before     *db.JSON[map[string]any]
	After      *db.JSON[map[string]any]
	CreatedAt  time.Time
}

func (AuditLog) TableName() string { return "short_url_audit_logs" }

// AuditLogs is a link's history, newest first.
func AuditLogs(ctx context.Context, linkID int64) ([]AuditLog, error) {
	return model.Query[AuditLog]().WhereEq("short_url_id", linkID).Latest("id").Get(ctx)
}

func audit(ctx context.Context, linkID int64, event string, before, after map[string]any) error {
	cfg := From(ctx).config
	if !cfg.Audit {
		return nil
	}
	entry := AuditLog{ShortURLID: linkID, Event: event, CreatedAt: now(ctx)}
	if cfg.User != nil {
		entry.UserID = cfg.User(ctx)
	}
	if before != nil {
		entry.Before = &db.JSON[map[string]any]{V: before}
	}
	if after != nil {
		entry.After = &db.JSON[map[string]any]{V: after}
	}
	return model.Create(ctx, &entry)
}

// attributes is the audit snapshot of a link.
func (l ShortURL) attributes() map[string]any {
	m := map[string]any{"id": l.ID, "uuid": l.UUID, "url_key": l.URLKey, "destination_url": l.DestinationURL,
		"title": l.Title, "notes": l.Notes, "is_enabled": l.IsEnabled, "redirect_status_code": l.RedirectStatusCode,
		"single_use": l.SingleUse, "forward_query_params": l.ForwardQueryParams, "max_visits": l.MaxVisits,
		"expires_at": l.ExpiresAt, "folder_id": l.FolderID, "custom_domain_id": l.CustomDomainID, "tenant_id": l.TenantID}
	for i, v := range l.utm() {
		m[UTMKeys[i]] = v
	}
	return m
}

func syncPivot(ctx context.Context, table, column string, linkID int64, ids []int64) error {
	if _, err := db.Table(table).WhereEq("short_url_id", linkID).Delete(ctx); err != nil {
		return err
	}
	rows := make([]db.Values, 0, len(ids))
	for _, id := range slices.Compact(slices.Sorted(slices.Values(ids))) {
		rows = append(rows, db.Values{column: id, "short_url_id": linkID})
	}
	if len(rows) == 0 {
		return nil
	}
	return db.Table(table).Insert(ctx, rows...)
}

// SyncTags makes ids the link's tags.
func SyncTags(ctx context.Context, linkID int64, ids []int64) error {
	return syncPivot(ctx, "short_url_tag_short_url", "tag_id", linkID, ids)
}

// SyncPixels makes ids the link's pixels.
func SyncPixels(ctx context.Context, linkID int64, ids []int64) error {
	return syncPivot(ctx, "short_url_pixel_short_url", "pixel_id", linkID, ids)
}

// Tags are the link's tags by name.
func (l ShortURL) Tags(ctx context.Context) ([]Tag, error) {
	ids := db.Table("short_url_tag_short_url").Select("tag_id").WhereEq("short_url_id", l.ID)
	return model.Query[Tag]().WhereIn("id", ids).OrderBy("name").Get(ctx)
}

// Pixels are the link's pixels.
func (l ShortURL) Pixels(ctx context.Context) ([]Pixel, error) {
	ids := db.Table("short_url_pixel_short_url").Select("pixel_id").WhereEq("short_url_id", l.ID)
	return model.Query[Pixel]().WhereIn("id", ids).OrderBy("id").Get(ctx)
}

// Update changes a link and records the change in the audit log. values use column names;
// "utm_template_id" fills the UTM tags not given, a nil "custom_domain_id" means none. The
// destination, key, status code and required UTM tags are checked as in Create (422).
func Update(ctx context.Context, link ShortURL, values db.Values) (ShortURL, error) {
	p := From(ctx)
	values = maps.Clone(values)
	if err := applyTemplate(ctx, values); err != nil {
		return link, err
	}
	if v, ok := values["custom_domain_id"]; ok && v == nil {
		values["custom_domain_id"] = 0
	}
	invalid := func(format string, args ...any) (ShortURL, error) {
		return link, web.Errorf(http.StatusUnprocessableEntity, format, args...)
	}
	if v, ok := values["destination_url"].(string); ok && !validDestination(v) {
		return invalid("The destination must be an http(s) URL: %s", v)
	}
	if v, ok := values["redirect_status_code"].(int); ok && !slices.Contains([]int{301, 302, 307, 308}, v) {
		return invalid("Invalid redirect status code %d", v)
	}
	if v, ok := values["url_key"].(string); ok && v != link.URLKey {
		if !ValidKey(v) || p.blacklisted(v) {
			return invalid("The key %s can't be used", v)
		}
		taken, err := model.Query[ShortURL]().WhereEq("url_key", v).Exists(ctx)
		if err != nil {
			return link, err
		}
		if taken {
			return invalid("The key %s is taken", v)
		}
	}
	current := link.attributes()
	for _, key := range p.config.RequiredUTM {
		v, ok := values[key]
		if !ok {
			v = current[key]
		}
		if asString(v) == "" {
			return invalid("The %s UTM tag is required", key)
		}
	}
	before := map[string]any{}
	for k := range values {
		before[k] = current[k]
	}
	if err := model.Update(ctx, &link, values); err != nil {
		return link, err
	}
	return link, audit(ctx, link.ID, "updated", before, values)
}

func asString(v any) string {
	switch s := v.(type) {
	case string:
		return s
	case *string:
		if s != nil {
			return *s
		}
	}
	return ""
}

func applyTemplate(ctx context.Context, values db.Values) error {
	id, ok := values["utm_template_id"]
	if !ok {
		return nil
	}
	delete(values, "utm_template_id")
	if id == nil {
		return nil
	}
	t, err := model.Find[UTMTemplate](ctx, id)
	if db.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for k, v := range t.UTM() {
		if _, set := values[k]; !set {
			values[k] = v
		}
	}
	return nil
}

// Delete removes a link with its visits, stats and pivots, and records it in the audit log.
func Delete(ctx context.Context, link ShortURL) error {
	for _, table := range []string{"short_url_visits", "short_url_daily_stats", "short_url_tag_short_url", "short_url_pixel_short_url"} {
		if _, err := db.Table(table).WhereEq("short_url_id", link.ID).Delete(ctx); err != nil {
			return err
		}
	}
	if err := model.Delete(ctx, &link); err != nil {
		return err
	}
	return audit(ctx, link.ID, "deleted", link.attributes(), nil)
}

var interstitial = template.Must(template.New("interstitial").Parse(`<!doctype html>
<html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Site}}</title>
<style>body{font-family:system-ui,sans-serif;display:flex;align-items:center;justify-content:center;min-height:100vh;margin:0;background:#0f1115;color:#e6e8eb}
.card{max-width:24rem;width:90%;padding:2rem;text-align:center}button{padding:.5rem 1.25rem;border-radius:.5rem;border:none;margin:0 .25rem;cursor:pointer}</style>
</head><body><div class="card"><p>Redirecting…</p>
{{if .Consent}}<div id="consent"><button onclick="go(true)">Accept</button><button onclick="go(false)">Decline</button></div>{{end}}
</div><script>
var destinationUrl = {{.URL}};
var pixelScripts = {{.Scripts}};
function go(withPixels) {
  if (withPixels) { pixelScripts.forEach(function (s) { try { (new Function(s))(); } catch (e) {} }); }
  window.location.replace(destinationUrl);
}
{{if not .Consent}}setTimeout(function () { go(true); }, 250);{{end}}
</script></body></html>`))

// pixelScripts renders the link's pixels with their providers; unknown providers are skipped.
func (p *Package) pixelScripts(ctx context.Context, link ShortURL) ([]string, error) {
	pixels, err := link.Pixels(ctx)
	if err != nil {
		return nil, err
	}
	var scripts []string
	for _, px := range pixels {
		if provider, ok := p.config.PixelProviders[px.ProviderKey]; ok {
			scripts = append(scripts, provider.Render(px.Config.V))
		}
	}
	return scripts, nil
}

func (p *Package) renderInterstitial(target string, scripts []string) *web.Response {
	var b strings.Builder
	data := map[string]any{"Site": p.config.SiteName, "URL": target, "Scripts": scripts, "Consent": p.config.PixelsRequireConsent}
	if err := interstitial.Execute(&b, data); err != nil {
		return web.Fail(err)
	}
	return web.HTML(b.String())
}
