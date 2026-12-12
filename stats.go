package shorturl

import (
	"context"
	"flag"
	"strconv"
	"time"

	"go.laravel.com/console"
	"go.laravel.com/db"
)

// dimensions maps each StatsPayload breakdown to its visits column.
var dimensions = []struct{ key, column string }{
	{"device_stats", "device_type"}, {"browser_stats", "browser"}, {"os_stats", "operating_system"},
	{"country_stats", "country_code"}, {"city_stats", "city"}, {"referer_stats", "referer_host"},
	{"referer_type_stats", "referer_type"}, {"utm_source_stats", "utm_source"}, {"utm_medium_stats", "utm_medium"},
	{"utm_campaign_stats", "utm_campaign"}, {"language_stats", "browser_language"},
}

// Counts is a breakdown: label → visits.
type Counts map[string]int64

// StatsPayload is the aggregate of a link or a set of links over a period. Hourly is keyed by
// hour "0".."23" (UTC).
type StatsPayload struct {
	TotalVisits  int64             `json:"total_visits"`
	UniqueVisits int64             `json:"unique_visits"`
	BotVisits    int64             `json:"bot_visits"`
	Breakdowns   map[string]Counts `json:"breakdowns"` // device_stats, browser_stats, ... hourly_stats
}

// Breakdown is one breakdown (device_stats, country_stats, hourly_stats...), never nil.
func (s StatsPayload) Breakdown(key string) Counts {
	if c := s.Breakdowns[key]; c != nil {
		return c
	}
	return Counts{}
}

func newPayload() StatsPayload {
	p := StatsPayload{Breakdowns: map[string]Counts{"hourly_stats": {}}}
	for _, d := range dimensions {
		p.Breakdowns[d.key] = Counts{}
	}
	return p
}

func (s *StatsPayload) add(o StatsPayload) {
	s.TotalVisits += o.TotalVisits
	s.UniqueVisits += o.UniqueVisits
	s.BotVisits += o.BotVisits
	for key, counts := range o.Breakdowns {
		if s.Breakdowns[key] == nil {
			s.Breakdowns[key] = Counts{}
		}
		for label, n := range counts {
			s.Breakdowns[key][label] += n
		}
	}
}

// DailyStat is one link's finalized day (short-url:aggregate-and-prune).
type DailyStat struct {
	ID                int64
	ShortURLID        int64 `db:"short_url_id"`
	Date              string
	VisitsCount       int64
	UniqueVisitsCount int64
	BotVisitsCount    int64
	Breakdowns        db.JSON[map[string]Counts]
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

func (DailyStat) TableName() string { return "short_url_daily_stats" }

// StatsQuery picks what Stats aggregates: LinkIDs (nil = every link of the current tenant, or
// every link without tenancy; empty = none) between From and To, inclusive days in UTC.
type StatsQuery struct {
	LinkIDs  []int64
	From, To time.Time
}

func day(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

func (q StatsQuery) scope(query *db.Query, ctx context.Context) *db.Query {
	if q.LinkIDs != nil {
		return query.WhereIn("short_url_id", q.LinkIDs)
	}
	if id, ok := CurrentTenant(ctx); ok {
		return query.WhereIn("short_url_id", db.Table("short_url_urls").Select("id").WhereEq("tenant_id", id))
	}
	return query
}

// Stats merges the finalized daily rows before today with a live aggregate of today's visits.
func Stats(ctx context.Context, q StatsQuery) (StatsPayload, error) {
	out := newPayload()
	if q.LinkIDs != nil && len(q.LinkIDs) == 0 {
		return out, nil
	}
	from, to, today := day(q.From), day(q.To), day(now(ctx))
	if from.Before(today) {
		last := today.AddDate(0, 0, -1)
		if to.Before(last) {
			last = to
		}
		rows, err := q.scope(db.Table("short_url_daily_stats"), ctx).
			WhereBetween("date", from.Format(time.DateOnly), last.Format(time.DateOnly)).Get[DailyStat](ctx)
		if err != nil {
			return out, err
		}
		for _, r := range rows {
			out.add(StatsPayload{TotalVisits: r.VisitsCount, UniqueVisits: r.UniqueVisitsCount,
				BotVisits: r.BotVisitsCount, Breakdowns: r.Breakdowns.V})
		}
	}
	if !to.Before(today) {
		start := today
		if from.After(today) {
			start = from
		}
		live, err := aggregate(ctx, q.scope(db.Table("short_url_visits"), ctx), start, to.AddDate(0, 0, 1))
		if err != nil {
			return out, err
		}
		out.add(live)
	}
	return out, nil
}

// aggregate counts the visits of query in [from, to).
func aggregate(ctx context.Context, query *db.Query, from, to time.Time) (StatsPayload, error) {
	out := newPayload()
	query = query.Where("visited_at", ">=", from).Where("visited_at", "<", to)
	humans := query.WhereEq("is_bot", false)
	var err error
	var n int
	if n, err = humans.Count(ctx); err != nil {
		return out, err
	}
	out.TotalVisits = int64(n)
	if n, err = humans.CountDistinct(ctx, "ip_hash"); err != nil {
		return out, err
	}
	out.UniqueVisits = int64(n)
	if n, err = query.WhereEq("is_bot", true).Count(ctx); err != nil {
		return out, err
	}
	out.BotVisits = int64(n)
	type row struct {
		Label     string
		Aggregate int64
	}
	for _, d := range dimensions {
		rows, err := query.WhereNotNull(d.column).WhereNe(d.column, "").
			SelectRaw(d.column + " as label, count(*) as aggregate").GroupBy(d.column).Get[row](ctx)
		if err != nil {
			return out, err
		}
		for _, r := range rows {
			out.Breakdowns[d.key][r.Label] = r.Aggregate
		}
	}
	// ponytail: hours bucketed in Go (portable across drivers); one row per visit of the range.
	times, err := query.Pluck[time.Time](ctx, "visited_at")
	if err != nil {
		return out, err
	}
	for _, t := range times {
		out.Breakdowns["hourly_stats"][strconv.Itoa(t.UTC().Hour())]++
	}
	return out, nil
}

// AggregateDay folds one UTC day of visits into short_url_daily_stats, one row per link.
func AggregateDay(ctx context.Context, date time.Time) (int, error) {
	from := day(date)
	to := from.AddDate(0, 0, 1)
	ids, err := db.Table("short_url_visits").Where("visited_at", ">=", from).Where("visited_at", "<", to).
		Distinct().Pluck[int64](ctx, "short_url_id")
	if err != nil {
		return 0, err
	}
	at := now(ctx)
	for _, id := range ids {
		s, err := aggregate(ctx, db.Table("short_url_visits").WhereEq("short_url_id", id), from, to)
		if err != nil {
			return 0, err
		}
		breakdowns, err := db.JSON[map[string]Counts]{V: s.Breakdowns}.Value()
		if err != nil {
			return 0, err
		}
		err = db.Table("short_url_daily_stats").UpdateOrInsert(ctx,
			db.Values{"short_url_id": id, "date": from.Format(time.DateOnly)},
			db.Values{"visits_count": s.TotalVisits, "unique_visits_count": s.UniqueVisits, "bot_visits_count": s.BotVisits,
				"breakdowns": breakdowns, "created_at": at, "updated_at": at})
		if err != nil {
			return 0, err
		}
	}
	return len(ids), nil
}

// AggregateAndPruneCommand is short-url:aggregate-and-prune [--date=Y-m-d]: aggregates a day
// (default yesterday), then prunes visits past retention. Scheduled daily at 02:00.
type AggregateAndPruneCommand struct{ date string }

func (*AggregateAndPruneCommand) Name() string { return "short-url:aggregate-and-prune" }
func (*AggregateAndPruneCommand) Description() string {
	return "Aggregate visits into daily stats and prune expired visit rows"
}
func (c *AggregateAndPruneCommand) Flags(flags *flag.FlagSet) {
	flags.StringVar(&c.date, "date", "", "Day to aggregate (Y-m-d), default yesterday")
}
func (c *AggregateAndPruneCommand) Run(ctx context.Context, out *console.Console) error {
	date := now(ctx).AddDate(0, 0, -1)
	if c.date != "" {
		var err error
		if date, err = time.Parse(time.DateOnly, c.date); err != nil {
			return err
		}
	}
	links, err := AggregateDay(ctx, date)
	if err != nil {
		return err
	}
	pruned, err := Prune(ctx, false)
	if err != nil {
		return err
	}
	out.Linef("%d link(s) aggregated for %s, %d visit(s) pruned.", links, date.Format(time.DateOnly), pruned)
	return nil
}
