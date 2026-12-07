package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	_ "github.com/duckdb/duckdb-go/v2"
)

func main() {
	systemsOnly := flag.Bool("systems-only", false, "update the system table only; do not ingest inverter data")
	dbPath := flag.String("db", defaultDBPath, "DuckDB database file; created if it does not exist")
	flag.Parse()

	ctx := context.Background()

	cfg, err := ConfigFromEnv()
	if err != nil {
		log.Fatal(err)
	}

	db, err := OpenDB(ctx, *dbPath)
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	client := &http.Client{Timeout: 30 * time.Second}

	systems, err := IngestSystem(ctx, db, client, cfg)
	if err != nil {
		log.Fatal(err)
	}
	if len(systems) == 0 {
		log.Fatal("no systems found")
	}
	if *systemsOnly {
		log.Printf("updated %d systems", len(systems))
		return
	}

	// Ingest newest systems first.
	slices.SortFunc(systems, func(a, b systemRecord) int {
		return b.DateCreated.Compare(a.DateCreated)
	})

	for _, system := range systems {

		// Resume from the saved cursor if we have one; otherwise start from when
		// the system was created (the earliest data could exist).
		start := system.DateCreated
		cursor, resuming, err := loadCursor(ctx, db, system.BatteryID)
		if err != nil {
			log.Fatal(err)
		}
		if resuming {
			start = cursor
		}
		if start.IsZero() {
			log.Printf("skipping system %s (%s): no start date", system.BatteryID, system.Name)
			continue
		}

		log.Printf("ingesting system %s (%s) from %s", system.BatteryID, system.Name, start.Format(time.RFC3339))
		if err := Ingest(ctx, db, client, cfg, system.BatteryID, start, 24); err != nil {
			// Progress is saved per window, so the next run resumes where this
			// one stopped. Log and move on rather than aborting the whole fleet.
			log.Printf("ingest system %s failed (will resume next run): %v", system.BatteryID, err)
			continue
		}
	}
}

// defaultBaseURL is the production Sunvolt ARIES API base.
// See https://api.enterprise.sunvolt.co.nz/ARIES/swagger/index.html
const defaultBaseURL = "https://api.enterprise.sunvolt.co.nz/ARIES/"

// sunvoltTimeLayout is the timestamp format the ARIES API expects for the
// StartDate/EndDate query parameters: UTC with a fixed millisecond component,
// e.g. 2026-10-22T09:00:00.000Z.
const sunvoltTimeLayout = "2006-01-02T15:04:05.000Z"

// defaultDBPath is the DuckDB database file used when -db is not given.
const defaultDBPath = "sunvolt.duckdb"

const createInverterTableSQL = `
CREATE TABLE IF NOT EXISTS inverter_data (
    battery_id    TEXT        NOT NULL,
    date_measured TIMESTAMPTZ NOT NULL,
    payload       VARIANT,
    PRIMARY KEY (battery_id, date_measured)
);`

const createSystemTableSQL = `
CREATE TABLE IF NOT EXISTS system (
    battery_id   TEXT NOT NULL,
    date_created TIMESTAMPTZ,
    name         TEXT,
    PRIMARY KEY (battery_id)
);`

// ingest_progress records, per system, the window end through which inverter
// data has been durably stored. Ingestion resumes from this point, so a crash
// or error mid-download is retried without re-fetching completed windows.
const createProgressTableSQL = `
CREATE TABLE IF NOT EXISTS ingest_progress (
    battery_id        TEXT        NOT NULL,
    completed_through TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (battery_id)
);`

// recordHeader is the only part of a response entry we parse: the measurement
// timestamp used in the primary key. The whole entry is stored as a VARIANT.
type recordHeader struct {
	DateMeasured time.Time `json:"dateMeasured"`
}

// Config holds the Sunvolt API endpoint and Basic-auth credentials.
type Config struct {
	BaseURL  string // e.g. https://api.enterprise.sunvolt.co.nz/ARIES/
	Username string
	Password string
}

// ConfigFromEnv builds a Config from the environment.
//
// SUNVOLT_USERNAME and SUNVOLT_PASSWORD are required. SUNVOLT_BASE_URL is
// optional and defaults to the production ARIES base URL.
func ConfigFromEnv() (Config, error) {
	cfg := Config{
		BaseURL:  os.Getenv("SUNVOLT_BASE_URL"),
		Username: os.Getenv("SUNVOLT_USERNAME"),
		Password: os.Getenv("SUNVOLT_PASSWORD"),
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = defaultBaseURL
	}

	var missing []string
	if cfg.Username == "" {
		missing = append(missing, "SUNVOLT_USERNAME")
	}
	if cfg.Password == "" {
		missing = append(missing, "SUNVOLT_PASSWORD")
	}
	if len(missing) > 0 {
		return Config{}, fmt.Errorf("missing required environment variables: %s", strings.Join(missing, ", "))
	}
	return cfg, nil
}

// OpenDB opens the DuckDB database at path, creating the file if it does not
// exist, and ensures the inverter_data table is present.
func OpenDB(ctx context.Context, path string) (*sql.DB, error) {
	db, err := sql.Open("duckdb", path)
	if err != nil {
		return nil, fmt.Errorf("open duckdb %q: %w", path, err)
	}
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping duckdb %q: %w", path, err)
	}
	for _, ddl := range []string{createInverterTableSQL, createSystemTableSQL, createProgressTableSQL} {
		if _, err := db.ExecContext(ctx, ddl); err != nil {
			db.Close()
			return nil, fmt.Errorf("create table: %w", err)
		}
	}
	return db, nil
}

// maxRetries bounds how many times a single window request is retried after a
// 429 Too Many Requests response.
const maxRetries = 5

// defaultBackoff is used when the server rate-limits us without a usable
// Retry-After header. It mirrors the 60s backoff used by the upstream ingest.
const defaultBackoff = 60 * time.Second

// Ingest pulls inverter data for batteryID from start up to now, in windows of
// hoursPerRequest hours (defaults to 4 when <= 0), storing each record's JSON
// payload as a VARIANT. Existing (battery_id, date_measured) rows are overwritten.
//
// After each window is durably stored, the ingest_progress cursor is advanced
// to that window's end in the same transaction, so a failure part-way through
// can be resumed from the last committed window (see loadCursor).
func Ingest(
	ctx context.Context,
	db *sql.DB,
	client *http.Client,
	cfg Config,
	batteryID string,
	start time.Time,
	hoursPerRequest int,
) error {
	if client == nil {
		client = http.DefaultClient
	}
	if batteryID == "" {
		return fmt.Errorf("batteryID must not be empty")
	}
	if hoursPerRequest <= 0 {
		hoursPerRequest = 4
	}
	size := time.Duration(hoursPerRequest) * time.Hour
	end := time.Now().UTC()

	// Track a running record count per calendar month, printing a line each time
	// we roll over into a new month.
	var curMonth string
	var monthCount int
	flushMonth := func() {
		if curMonth != "" {
			log.Printf("%s %s: %d records", batteryID, curMonth, monthCount)
		}
	}

	for _, w := range windows(start, end, size) {
		if month := w[0].Format("2006-01"); month != curMonth {
			flushMonth()
			curMonth = month
			monthCount = 0
		}

		entries, err := fetchWindow(ctx, client, cfg, batteryID, w[0], w[1])
		if err != nil {
			return fmt.Errorf("fetch [%s,%s]: %w",
				w[0].Format(time.RFC3339), w[1].Format(time.RFC3339), err)
		}
		if err := storeWindow(ctx, db, batteryID, w[1], entries); err != nil {
			return fmt.Errorf("store [%s,%s]: %w",
				w[0].Format(time.RFC3339), w[1].Format(time.RFC3339), err)
		}
		monthCount += len(entries)
	}
	flushMonth()
	return nil
}

// storeWindow upserts a window's JSON entries into inverter_data and
// advances the ingest cursor to windowEnd, atomically in one transaction. The
// cursor is advanced even when the window is empty, so gaps with no data are
// not re-fetched on resume.
func storeWindow(ctx context.Context, db *sql.DB, batteryID string, windowEnd time.Time, entries []json.RawMessage) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	if len(entries) > 0 {
		stmt, err := tx.PrepareContext(ctx, `
			INSERT INTO inverter_data (battery_id, date_measured, payload)
			VALUES (?, ?, ?::JSON::VARIANT)
			ON CONFLICT (battery_id, date_measured) DO UPDATE SET payload = excluded.payload`)
		if err != nil {
			return fmt.Errorf("prepare insert: %w", err)
		}
		defer stmt.Close()

		for _, entry := range entries {
			var h recordHeader
			if err := json.Unmarshal(entry, &h); err != nil {
				return fmt.Errorf("parse entry header: %w", err)
			}
			if _, err := stmt.ExecContext(ctx, batteryID, h.DateMeasured.UTC(), string(entry)); err != nil {
				return fmt.Errorf("insert entry: %w", err)
			}
		}
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO ingest_progress (battery_id, completed_through)
		VALUES (?, ?)
		ON CONFLICT (battery_id) DO UPDATE SET completed_through = excluded.completed_through`,
		batteryID, windowEnd.UTC()); err != nil {
		return fmt.Errorf("update cursor: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// loadCursor returns the window end through which batteryID has been ingested,
// and whether a cursor exists yet.
func loadCursor(ctx context.Context, db *sql.DB, batteryID string) (time.Time, bool, error) {
	var t time.Time
	err := db.QueryRowContext(ctx,
		`SELECT completed_through FROM ingest_progress WHERE battery_id = ?`, batteryID).Scan(&t)
	if err == sql.ErrNoRows {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("load cursor for %s: %w", batteryID, err)
	}
	return t, true, nil
}

// systemRecord is the subset of system properties we persist.
type systemRecord struct {
	BatteryID   string
	DateCreated time.Time
	Name        string
}

// fleetResponse models the GET /api/Fleet/PropertyList payload (only the fields
// we use).
type fleetResponse struct {
	FleetProperties []struct {
		BatteryId      string    `json:"batteryId"`
		DateCreated    time.Time `json:"dateCreated"`
		CustomerNumber string    `json:"customerNumber"`
	} `json:"fleetProperties"`
	HasError     bool   `json:"hasError"`
	ErrorMessage string `json:"errorMessage"`
}

// IngestSystem fetches every system in the fleet and upserts them into the
// system table (customer number used as the display name). It returns the
// stored records in the order the API lists them.
func IngestSystem(ctx context.Context, db *sql.DB, client *http.Client, cfg Config) ([]systemRecord, error) {
	if client == nil {
		client = http.DefaultClient
	}

	records, err := fetchSystems(ctx, client, cfg)
	if err != nil {
		return nil, fmt.Errorf("fetch systems: %w", err)
	}
	if len(records) == 0 {
		return nil, nil
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO system (battery_id, date_created, name)
		VALUES (?, ?, ?)
		ON CONFLICT (battery_id) DO UPDATE SET date_created = excluded.date_created, name = excluded.name`)
	if err != nil {
		return nil, fmt.Errorf("prepare upsert: %w", err)
	}
	defer stmt.Close()

	for _, rec := range records {
		if _, err := stmt.ExecContext(ctx, rec.BatteryID, rec.DateCreated.UTC(), rec.Name); err != nil {
			return nil, fmt.Errorf("upsert system %s: %w", rec.BatteryID, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit: %w", err)
	}
	return records, nil
}

// fetchSystems retrieves all systems from GET /api/Fleet/PropertyList.
func fetchSystems(ctx context.Context, client *http.Client, cfg Config) ([]systemRecord, error) {
	reqURL, err := buildURL(cfg.BaseURL, "api/Fleet/PropertyList", nil)
	if err != nil {
		return nil, err
	}

	body, err := doGet(ctx, client, cfg, reqURL)
	if err != nil {
		return nil, err
	}

	var fr fleetResponse
	if err := json.Unmarshal(body, &fr); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	if fr.HasError {
		return nil, fmt.Errorf("api error: %s", fr.ErrorMessage)
	}

	out := make([]systemRecord, 0, len(fr.FleetProperties))
	for _, p := range fr.FleetProperties {
		out = append(out, systemRecord{
			BatteryID:   p.BatteryId,
			DateCreated: p.DateCreated,
			Name:        p.CustomerNumber,
		})
	}
	return out, nil
}

// windows splits [start, end] into consecutive spans of at most size, with the
// final span clamped to end.
func windows(start, end time.Time, size time.Duration) [][2]time.Time {
	var out [][2]time.Time
	for ws := start; ws.Before(end); ws = ws.Add(size) {
		we := ws.Add(size)
		if we.After(end) {
			we = end
		}
		out = append(out, [2]time.Time{ws, we})
	}
	return out
}

// fetchWindow performs a single GET api/inverterData request for one window. It
// returns the raw JSON text of each entry in the response array, unparsed.
func fetchWindow(
	ctx context.Context,
	client *http.Client,
	cfg Config,
	systemID string,
	start, end time.Time,
) ([]json.RawMessage, error) {
	reqURL, err := buildInverterDataURL(cfg.BaseURL, systemID, start, end)
	if err != nil {
		return nil, err
	}

	body, err := doGet(ctx, client, cfg, reqURL)
	if err != nil {
		return nil, err
	}

	var entries []json.RawMessage
	if err := json.Unmarshal(body, &entries); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	return entries, nil
}

// buildURL joins the base URL with an endpoint path and query parameters.
func buildURL(baseURL, endpoint string, q url.Values) (string, error) {
	// Ensure a trailing slash so ResolveReference treats the base as a
	// directory and appends to it rather than replacing its last segment.
	if !strings.HasSuffix(baseURL, "/") {
		baseURL += "/"
	}
	base, err := url.Parse(baseURL)
	if err != nil {
		return "", fmt.Errorf("invalid base URL %q: %w", baseURL, err)
	}
	ref, err := url.Parse(endpoint)
	if err != nil {
		return "", fmt.Errorf("invalid endpoint path %q: %w", endpoint, err)
	}
	u := base.ResolveReference(ref)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// buildInverterDataURL builds the inverterData request URL, encoding the
// timestamps in the layout the API expects.
func buildInverterDataURL(baseURL, systemID string, start, end time.Time) (string, error) {
	q := url.Values{}
	q.Set("SystemId", systemID)
	q.Set("StartDate", start.UTC().Format(sunvoltTimeLayout))
	q.Set("EndDate", end.UTC().Format(sunvoltTimeLayout))
	return buildURL(baseURL, "api/inverterData", q)
}

// doGet performs an authenticated GET against reqURL, retrying on 429 responses
// with a context-cancellable backoff, and returns the response body on success.
func doGet(ctx context.Context, client *http.Client, cfg Config, reqURL string) ([]byte, error) {
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
		if err != nil {
			return nil, fmt.Errorf("build request: %w", err)
		}
		req.SetBasicAuth(cfg.Username, cfg.Password)
		req.Header.Set("Accept", "application/json")

		resp, err := client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("request failed: %w", err)
		}

		if resp.StatusCode == http.StatusTooManyRequests {
			resp.Body.Close()
			if attempt >= maxRetries {
				return nil, fmt.Errorf("rate limited after %d retries", maxRetries)
			}
			if err := sleepCtx(ctx, retryAfter(resp.Header)); err != nil {
				return nil, err
			}
			continue
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
			resp.Body.Close()
			return nil, fmt.Errorf("unexpected status %s: %s", resp.Status, strings.TrimSpace(string(body)))
		}

		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("read response: %w", err)
		}
		return body, nil
	}
}

// retryAfter returns the delay to wait before retrying, honoring a numeric
// (seconds) Retry-After header and falling back to defaultBackoff.
func retryAfter(h http.Header) time.Duration {
	if v := h.Get("Retry-After"); v != "" {
		if secs, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && secs >= 0 {
			return time.Duration(secs) * time.Second
		}
	}
	return defaultBackoff
}

// sleepCtx waits for d or until ctx is cancelled, whichever comes first.
func sleepCtx(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
