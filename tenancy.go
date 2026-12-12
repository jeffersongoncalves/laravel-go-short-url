package shorturl

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"go.laravel.com/db"
	"go.laravel.com/model"
)

// Plan is one entry of Config.Plans. A nil limit is unlimited.
type Plan struct {
	LinksPerMonth *int
	Domains       *int
}

// PlanLimitExceeded is the error of a create past the current tenant's plan.
type PlanLimitExceeded struct {
	Limit string // links_per_month or domains
	Max   int
}

func (e *PlanLimitExceeded) Error() string {
	return fmt.Sprintf("Plan limit exceeded: %s (limit: %d).", e.Limit, e.Max)
}

// CurrentTenant is Config.Tenant's answer: ok false when there is none (tenancy off).
func CurrentTenant(ctx context.Context) (int64, bool) {
	if t := From(ctx).config.Tenant; t != nil {
		return t(ctx)
	}
	return 0, false
}

// Scoped starts a query on a tenant model (ShortURL, CustomDomain, Folder, Tag, Pixel,
// UTMTemplate), limited to the current tenant when there is one.
func Scoped[T any](ctx context.Context) *model.Builder[T] {
	q := model.Query[T]()
	if id, ok := CurrentTenant(ctx); ok {
		q = q.WhereEq("tenant_id", id)
	}
	return q
}

func tenantPtr(ctx context.Context) *int64 {
	if id, ok := CurrentTenant(ctx); ok {
		return &id
	}
	return nil
}

// PlanFor is the plan of a tenant: Config.PlanOf, else "default".
func PlanFor(ctx context.Context, tenant int64) Plan {
	cfg := From(ctx).config
	name := "default"
	if cfg.PlanOf != nil {
		name = cfg.PlanOf(ctx, tenant)
	}
	return cfg.Plans[name]
}

func currentPlan(ctx context.Context) (Plan, bool) {
	id, ok := CurrentTenant(ctx)
	if !ok {
		return Plan{}, false
	}
	return PlanFor(ctx, id), true
}

// AssertCanCreateLink fails with *PlanLimitExceeded once the tenant created LinksPerMonth links
// this calendar month. No tenant = no limit.
func AssertCanCreateLink(ctx context.Context) error {
	plan, ok := currentPlan(ctx)
	if !ok || plan.LinksPerMonth == nil {
		return nil
	}
	n := now(ctx)
	month := time.Date(n.Year(), n.Month(), 1, 0, 0, 0, 0, time.UTC)
	count, err := Scoped[ShortURL](ctx).Where("created_at", ">=", month).Count(ctx)
	if err != nil {
		return err
	}
	if count >= *plan.LinksPerMonth {
		return &PlanLimitExceeded{Limit: "links_per_month", Max: *plan.LinksPerMonth}
	}
	return nil
}

// AssertCanCreateDomain fails with *PlanLimitExceeded once the tenant has Domains domains.
func AssertCanCreateDomain(ctx context.Context) error {
	plan, ok := currentPlan(ctx)
	if !ok || plan.Domains == nil {
		return nil
	}
	count, err := Scoped[CustomDomain](ctx).Count(ctx)
	if err != nil {
		return err
	}
	if count >= *plan.Domains {
		return &PlanLimitExceeded{Limit: "domains", Max: *plan.Domains}
	}
	return nil
}

// Setting is one stored setting. Keys are prefixed with "<tenant>:" under a tenant.
type Setting struct {
	ID        int64
	Key       string
	Value     *string // JSON
	TenantID  *int64
	CreatedAt time.Time
	UpdatedAt time.Time
}

func (Setting) TableName() string { return "short_url_settings" }

// SettingField describes a known setting, for a settings screen.
type SettingField struct {
	Key, Type, Group string
	Default          any
	Min, Max         int
	Options          []int
}

// SettingsSchema lists the known settings with the config value as default.
func SettingsSchema(ctx context.Context) []SettingField {
	cfg := From(ctx).config
	return []SettingField{
		{Key: "redirect.default_status_code", Type: "integer", Group: "redirect", Default: cfg.DefaultStatusCode, Options: []int{301, 302, 307, 308}},
		{Key: "key.length", Type: "integer", Group: "keys", Default: cfg.KeyLength, Min: 4, Max: 32},
	}
}

func settingKey(ctx context.Context, key string) string {
	if id, ok := CurrentTenant(ctx); ok {
		return fmt.Sprintf("%d:%s", id, key)
	}
	return key
}

// GetSetting decodes a stored setting into dst; found is false when none is stored.
func GetSetting(ctx context.Context, key string, dst any) (found bool, err error) {
	s, err := model.Query[Setting]().WhereEq("key", settingKey(ctx, key)).First(ctx)
	if db.IsNotFound(err) || (err == nil && s.Value == nil) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, json.Unmarshal([]byte(*s.Value), dst)
}

// SetSetting stores a setting for the current tenant.
func SetSetting(ctx context.Context, key string, value any) error {
	b, err := json.Marshal(value)
	if err != nil {
		return err
	}
	at := now(ctx)
	return db.Table("short_url_settings").UpdateOrInsert(ctx, db.Values{"key": settingKey(ctx, key)},
		db.Values{"value": string(b), "tenant_id": tenantPtr(ctx), "created_at": at, "updated_at": at})
}

// ForgetSetting removes a stored setting: the config value applies again.
func ForgetSetting(ctx context.Context, key string) error {
	_, err := model.Query[Setting]().WhereEq("key", settingKey(ctx, key)).Delete(ctx)
	return err
}

func settingInt(ctx context.Context, key string, fallback int) (int, error) {
	var v int
	found, err := GetSetting(ctx, key, &v)
	if err != nil || !found {
		return fallback, err
	}
	return v, nil
}
