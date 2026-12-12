package shorturl

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.laravel.com/console"
	"go.laravel.com/httpclient"
)

// ImportPreview is what an import would read.
type ImportPreview struct {
	TotalRows  int
	SampleRows []map[string]string
	Columns    []string
	Warnings   []string
}

// ImportReport is what an import did.
type ImportReport struct {
	Imported, Skipped, Failed int
	Errors                    []string
}

// Importer reads links from a source (a file path, a provider group id...).
type Importer interface {
	Preview(ctx context.Context, source string) (ImportPreview, error)
	Import(ctx context.Context, source string) (ImportReport, error)
}

// Import runs Config.Importers[driver].
func Import(ctx context.Context, driver, source string) (ImportReport, error) {
	im, ok := From(ctx).config.Importers[driver]
	if !ok {
		return ImportReport{}, fmt.Errorf("shorturl: unknown importer %q", driver)
	}
	return im.Import(ctx, source)
}

func importRows(ctx context.Context, rows []map[string]string, id func(int, map[string]string) string) ImportReport {
	var r ImportReport
	for i, row := range rows {
		dest := strings.TrimSpace(row["destination_url"])
		if dest == "" {
			r.Skipped++
			continue
		}
		if _, err := Create(ctx, Link{Destination: dest, Key: strings.TrimSpace(row["url_key"]), Title: row["title"]}); err != nil {
			r.Failed++
			r.Errors = append(r.Errors, id(i, row)+": "+err.Error())
			continue
		}
		r.Imported++
	}
	return r
}

// CSVImporter reads a CSV file with a header: destination_url (required), url_key and title.
type CSVImporter struct{}

func readCSV(path string) ([]string, []map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	r := csv.NewReader(f)
	r.FieldsPerRecord = -1
	header, err := r.Read()
	if errors.Is(err, io.EOF) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	for i := range header {
		header[i] = strings.TrimSpace(strings.TrimPrefix(header[i], "\ufeff"))
	}
	var rows []map[string]string
	for {
		rec, err := r.Read()
		if errors.Is(err, io.EOF) {
			return header, rows, nil
		}
		if err != nil {
			return nil, nil, err
		}
		row := map[string]string{}
		for i, col := range header {
			if i < len(rec) {
				row[col] = rec[i]
			}
		}
		rows = append(rows, row)
	}
}

func (CSVImporter) Preview(_ context.Context, source string) (ImportPreview, error) {
	header, rows, err := readCSV(source)
	if err != nil {
		return ImportPreview{}, err
	}
	p := ImportPreview{TotalRows: len(rows), SampleRows: rows[:min(5, len(rows))], Columns: header}
	if !slices.Contains(header, "destination_url") {
		p.Warnings = append(p.Warnings, "Missing required column: destination_url")
	}
	return p, nil
}

func (CSVImporter) Import(ctx context.Context, source string) (ImportReport, error) {
	_, rows, err := readCSV(source)
	if err != nil {
		return ImportReport{}, err
	}
	return importRows(ctx, rows, func(i int, _ map[string]string) string { return "Row " + strconv.Itoa(i+1) }), nil
}

// BitlyImporter imports a Bitly group's links (source = group GUID) with API v4.
type BitlyImporter struct {
	Token   string
	BaseURL string // default https://api-ssl.bitly.com/v4
}

type bitlyPage struct {
	Links []struct {
		ID      string `json:"id"`
		LongURL string `json:"long_url"`
		Title   string `json:"title"`
	} `json:"links"`
	Pagination struct {
		Total int    `json:"total"`
		Next  string `json:"next"`
	} `json:"pagination"`
}

func (b BitlyImporter) page(ctx context.Context, group string, n int) (bitlyPage, error) {
	var out bitlyPage
	if b.Token == "" {
		return out, errors.New("shorturl: SHORT_URL_BITLY_ACCESS_TOKEN is not set")
	}
	base := b.BaseURL
	if base == "" {
		base = "https://api-ssl.bitly.com/v4"
	}
	q := url.Values{"size": {"50"}, "page": {strconv.Itoa(n)}}
	res, err := httpclient.AcceptJSON().Token(b.Token).Timeout(10*time.Second).
		Get(ctx, base+"/groups/"+url.PathEscape(group)+"/bitlinks?"+q.Encode())
	if err != nil {
		return out, err
	}
	if res.Failed() {
		return out, fmt.Errorf("shorturl: bitly answered %d: %s", res.Status, res.Text())
	}
	return out, json.Unmarshal(res.Body, &out)
}

func (b BitlyImporter) Preview(ctx context.Context, source string) (ImportPreview, error) {
	pg, err := b.page(ctx, source, 1)
	if err != nil {
		return ImportPreview{}, err
	}
	p := ImportPreview{TotalRows: pg.Pagination.Total, Columns: []string{"long_url", "id", "title"}}
	for _, l := range pg.Links[:min(5, len(pg.Links))] {
		p.SampleRows = append(p.SampleRows, map[string]string{"long_url": l.LongURL, "id": l.ID, "title": l.Title})
	}
	return p, nil
}

func (b BitlyImporter) Import(ctx context.Context, source string) (ImportReport, error) {
	var total ImportReport
	for n := 1; ; n++ {
		pg, err := b.page(ctx, source, n)
		if err != nil {
			return total, err
		}
		rows := make([]map[string]string, len(pg.Links))
		for i, l := range pg.Links {
			rows[i] = map[string]string{"destination_url": l.LongURL, "title": l.Title, "id": l.ID}
		}
		r := importRows(ctx, rows, func(_ int, row map[string]string) string { return row["id"] })
		total.Imported += r.Imported
		total.Skipped += r.Skipped
		total.Failed += r.Failed
		total.Errors = append(total.Errors, r.Errors...)
		if pg.Pagination.Next == "" || len(pg.Links) == 0 {
			return total, nil
		}
	}
}

// ExportCSV writes every link of the current tenant as CSV: uuid, url_key, destination_url,
// title, is_enabled, total_visits, unique_visits, created_at.
func ExportCSV(ctx context.Context, w io.Writer) error {
	out := csv.NewWriter(w)
	_ = out.Write([]string{"uuid", "url_key", "destination_url", "title", "is_enabled", "total_visits", "unique_visits", "created_at"})
	for link, err := range Scoped[ShortURL](ctx).OrderBy("id").Cursor(ctx) {
		if err != nil {
			return err
		}
		title := ""
		if link.Title != nil {
			title = *link.Title
		}
		_ = out.Write([]string{link.UUID, link.URLKey, link.DestinationURL, title, strconv.FormatBool(link.IsEnabled),
			strconv.FormatInt(link.TotalVisits, 10), strconv.FormatInt(link.UniqueVisits, 10), link.CreatedAt.UTC().Format(time.RFC3339)})
	}
	out.Flush()
	return out.Error()
}

// ImportCommand is short-url:import <driver> <source> [--dry-run].
type ImportCommand struct{ dry bool }

func (*ImportCommand) Name() string { return "short-url:import" }
func (*ImportCommand) Description() string {
	return "Import short URLs from a CSV file or a provider (bitly)"
}
func (c *ImportCommand) Flags(flags *flag.FlagSet) {
	flags.BoolVar(&c.dry, "dry-run", false, "Preview only")
}
func (c *ImportCommand) Run(ctx context.Context, out *console.Console) error {
	args := out.Args
	if len(args) != 2 {
		return errors.New("usage: short-url:import <driver> <source> [--dry-run]")
	}
	im, ok := From(ctx).config.Importers[args[0]]
	if !ok {
		return fmt.Errorf("unknown importer %q", args[0])
	}
	p, err := im.Preview(ctx, args[1])
	if err != nil {
		return err
	}
	for _, w := range p.Warnings {
		out.Warn(w)
	}
	out.Linef("Found %d row(s) to import.", p.TotalRows)
	if c.dry {
		return nil
	}
	r, err := im.Import(ctx, args[1])
	if err != nil {
		return err
	}
	out.Linef("Imported: %d, skipped: %d, failed: %d.", r.Imported, r.Skipped, r.Failed)
	for _, e := range r.Errors {
		out.Error(e)
	}
	if r.Failed > 0 {
		return fmt.Errorf("%d row(s) failed", r.Failed)
	}
	return nil
}
