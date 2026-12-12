package shorturl

import (
	"context"

	"go.laravel.com/db"
	"go.laravel.com/schema"
)

// manageMigration adds tenancy, folders, custom domains, tags, pixels, UTM templates, the audit
// log, daily stats and settings.
var manageMigration = db.Migration{Name: "2026_12_12_100000_add_short_url_management_tables", Run: func(ctx context.Context) error {
	steps := []func() error{
		func() error {
			return schema.Alter(ctx, "short_url_urls", func(t *schema.Blueprint) {
				t.BigInteger("tenant_id").Nullable().Index()
				t.BigInteger("folder_id").Nullable().Index()
				t.BigInteger("custom_domain_id").Default(0)
			})
		},
		func() error {
			return schema.Alter(ctx, "short_url_visits", func(t *schema.Blueprint) {
				t.BigInteger("tenant_id").Nullable().Index()
			})
		},
		func() error {
			return schema.Create(ctx, "short_url_custom_domains", func(t *schema.Blueprint) {
				t.ID()
				t.BigInteger("tenant_id").Nullable().Index()
				t.String("domain").Unique()
				t.Boolean("is_wildcard").Default(false)
				t.Boolean("is_default").Default(false)
				t.String("verification_token")
				t.Boolean("is_verified").Default(false)
				t.Timestamp("verified_at").Nullable()
				t.String("dns_record_type").Length(10).Nullable()
				t.Timestamp("last_checked_at").Nullable()
				t.Integer("failure_count").Default(0)
				t.Timestamp("disabled_at").Nullable()
				t.String("root_redirect_url").Nullable()
				t.Timestamps()
			})
		},
		func() error {
			return schema.Create(ctx, "short_url_folders", func(t *schema.Blueprint) {
				t.ID()
				t.BigInteger("tenant_id").Nullable().Index()
				t.BigInteger("parent_id").Nullable().Index()
				t.String("name")
				t.String("color").Length(7).Nullable()
				t.Timestamps()
			})
		},
		func() error {
			return schema.Create(ctx, "short_url_tags", func(t *schema.Blueprint) {
				t.ID()
				t.BigInteger("tenant_id").Nullable().Index()
				t.String("name")
				t.String("color").Length(7).Nullable()
				t.Timestamps()
			})
		},
		func() error {
			return schema.Create(ctx, "short_url_tag_short_url", func(t *schema.Blueprint) {
				t.ID()
				t.BigInteger("tag_id").Index()
				t.BigInteger("short_url_id").Index()
				t.Unique("tag_id", "short_url_id")
			})
		},
		func() error {
			return schema.Create(ctx, "short_url_pixels", func(t *schema.Blueprint) {
				t.ID()
				t.BigInteger("tenant_id").Nullable().Index()
				t.String("name")
				t.String("provider_key")
				t.JSON("config")
				t.Timestamps()
			})
		},
		func() error {
			return schema.Create(ctx, "short_url_pixel_short_url", func(t *schema.Blueprint) {
				t.ID()
				t.BigInteger("pixel_id").Index()
				t.BigInteger("short_url_id").Index()
				t.Unique("pixel_id", "short_url_id")
			})
		},
		func() error {
			return schema.Create(ctx, "short_url_utm_templates", func(t *schema.Blueprint) {
				t.ID()
				t.BigInteger("tenant_id").Nullable().Index()
				t.String("name")
				for _, key := range UTMKeys {
					t.String(key).Nullable()
				}
				t.Timestamps()
			})
		},
		func() error {
			return schema.Create(ctx, "short_url_audit_logs", func(t *schema.Blueprint) {
				t.ID()
				t.BigInteger("short_url_id").Index()
				t.BigInteger("user_id").Nullable()
				t.String("event").Length(20)
				t.JSON("before").Nullable()
				t.JSON("after").Nullable()
				t.Timestamp("created_at").Nullable()
			})
		},
		func() error {
			return schema.Create(ctx, "short_url_daily_stats", func(t *schema.Blueprint) {
				t.ID()
				t.BigInteger("short_url_id")
				t.String("date").Length(10).Index()
				t.BigInteger("visits_count").Default(0)
				t.BigInteger("unique_visits_count").Default(0)
				t.BigInteger("bot_visits_count").Default(0)
				t.JSON("breakdowns").Nullable()
				t.Timestamps()
				t.Unique("short_url_id", "date")
			})
		},
		func() error {
			return schema.Create(ctx, "short_url_settings", func(t *schema.Blueprint) {
				t.ID()
				t.String("key").Unique()
				t.JSON("value").Nullable()
				t.BigInteger("tenant_id").Nullable().Index()
				t.Timestamps()
			})
		},
	}
	for _, step := range steps {
		if err := step(); err != nil {
			return err
		}
	}
	return nil
}}
