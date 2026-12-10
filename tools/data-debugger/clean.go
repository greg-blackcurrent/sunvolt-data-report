package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/duckdb/duckdb-go/v2"

	"github.com/blackcurrent-energy/BlackcurrentPortal/tools/data-debugger/clean"
	"github.com/blackcurrent-energy/BlackcurrentPortal/tools/data-debugger/detect"
)

// The cleaned dataset: see docs/clean-dataset-plan.md.
const createCleanTablesSQL = `
CREATE TABLE counter_clean (
    system_id VARCHAR     NOT NULL,
    time      TIMESTAMPTZ NOT NULL,
    metric    VARCHAR     NOT NULL,
    value     DOUBLE      NOT NULL
);
CREATE TABLE counter_clean_flags (
    system_id  VARCHAR     NOT NULL,
    time       TIMESTAMPTZ NOT NULL, -- inverter_data.date_measured, exactly
    metric     VARCHAR     NOT NULL,
    raw        DOUBLE,
    value      DOUBLE,
    flag       VARCHAR     NOT NULL,
    offset_kwh DOUBLE      NOT NULL
);
CREATE TABLE counter_events (
    event_id      VARCHAR     NOT NULL, -- system_id|metric|epoch ms of start_ts
    system_id     VARCHAR     NOT NULL,
    metric        VARCHAR     NOT NULL,
    class         VARCHAR     NOT NULL, -- reset, rewind, jump
    start_ts      TIMESTAMPTZ NOT NULL,
    end_ts        TIMESTAMPTZ NOT NULL,
    readings      INTEGER     NOT NULL,
    magnitude_kwh DOUBLE,
    offset_kwh    DOUBLE      NOT NULL,
    detected_by   VARCHAR     NOT NULL,
    status        VARCHAR     NOT NULL, -- the decision applied in this run: unreviewed, confirmed, rejected
    detail        VARCHAR               -- appended as text, converted to JSON once loaded
);
CREATE TABLE counter_review (
    system_id   VARCHAR     NOT NULL,
    metric      VARCHAR     NOT NULL,
    start_ts    TIMESTAMPTZ NOT NULL,
    decision    VARCHAR     NOT NULL, -- confirm, reject
    reviewed_by VARCHAR,
    reviewed_at TIMESTAMPTZ,
    PRIMARY KEY (system_id, metric, start_ts)
);
CREATE TABLE meta (key VARCHAR NOT NULL, value VARCHAR NOT NULL);`

// excludedSystems are left out of the cleaned dataset besides the site totals (see the plan's Decisions).
var excludedSystems = []string{"Fairbank-Farms"}

// cleanWorkers is how many systems are loaded and cleaned at once. A large system holds a few hundred MB of
// readings while it waits its turn to be written, so this stays small.
const cleanWorkers = 3

// cleanSystem is a system to clean, with what the sidecar says about it.
type cleanSystem struct {
	id, name string
	limits   []float64
	instFill []bool
}

// review is a person's decision on a stitch, as stored in counter_review.
type review struct {
	systemID, metric string
	startUs          int64
	decision, by     string
	at               sql.NullTime
}

// runClean builds the cleaned dataset at cleanPath from the archive and the sidecar. It writes to cleanPath.tmp
// and renames it into place, keeping the review decisions already in cleanPath.
func runClean(ctx context.Context, log *slog.Logger, srcPath, sidecarPath, cleanPath string) error {
	started := time.Now()
	reviews, err := readReviews(ctx, cleanPath)
	if err != nil {
		return fmt.Errorf("read reviews from %s: %w", cleanPath, err)
	}
	log.Info("read reviews", "count", len(reviews))

	tmp := cleanPath + ".tmp"
	_ = os.Remove(tmp)
	_ = os.Remove(tmp + ".wal")
	db, err := sql.Open("duckdb", tmp)
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(cleanWorkers + 1)
	for _, stmt := range []string{
		"SET memory_limit = '8GB'",
		fmt.Sprintf("ATTACH %s AS src (READ_ONLY)", sqlString(srcPath)),
		fmt.Sprintf("ATTACH %s AS side (READ_ONLY)", sqlString(sidecarPath)),
		createCleanTablesSQL,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("%s: %w", strings.SplitN(stmt, "\n", 2)[0], err)
		}
	}
	systems, err := loadCleanSystems(ctx, log, db)
	if err != nil {
		return err
	}

	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	var stats cleanStats
	err = conn.Raw(func(dc any) error {
		app := map[string]*duckdb.Appender{}
		for _, t := range []string{"counter_clean", "counter_clean_flags", "counter_events"} {
			a, err := duckdb.NewAppenderFromConn(dc.(driver.Conn), "", t)
			if err != nil {
				return err
			}
			app[t] = a
		}
		stats, err = cleanAll(ctx, log, db, systems, reviews, app)
		var errs []error
		for _, a := range app {
			errs = append(errs, a.Close())
		}
		return errors.Join(append([]error{err}, errs...)...)
	})
	conn.Close()
	if err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx,
		"ALTER TABLE counter_events ALTER COLUMN detail SET DATA TYPE JSON USING json(detail)"); err != nil {
		return fmt.Errorf("counter_events.detail to JSON: %w", err)
	}

	meta := map[string]any{
		"source":                 srcPath,
		"sidecar":                sidecarPath,
		"generated_at":           time.Now().UTC().Format(time.RFC3339),
		"systems":                len(systems),
		"excluded":               "site totals, " + strings.Join(excludedSystems, ", ") + ", systems with no rating",
		"inst_fill_min_coverage": clean.InstFillMinCoverage,
		"inst_fill_max_diff":     clean.InstFillMaxDiff,
		"inst_fill_flat_kwh":     clean.InstFillFlatKWh,
		"linear_max_minutes":     clean.LinearMaxMs / 60e3,
		"whole_record_min":       clean.WholeRecordMin,
		"duplicate_max_seconds":  detect.DuplicateMaxMs / 1e3,
		"stale_min_age_seconds":  detect.StaleMinAgeMs / 1e3,
		"rewind_min_age_seconds": detect.RewindMinAgeMs / 1e3,
		"return_short_minutes":   detect.ReturnShortMs / 60e3,
		"guard_hits":             stats.guardHits,
		"clamped":                stats.clamped,
		"rows":                   stats.rows,
		"readings":               stats.readings,
		"reviews_applied":        stats.reviewsApplied,
		"clean_seconds":          math.Round(time.Since(started).Seconds()),
	}
	for f, n := range stats.flags {
		meta["flag_"+f] = n
	}
	for c, n := range stats.stitches {
		meta["stitches_"+c] = n
	}
	for k, v := range meta {
		if _, err := db.ExecContext(ctx, "INSERT INTO meta VALUES (?, ?)", k, fmt.Sprint(v)); err != nil {
			return err
		}
	}

	// Reviews written while this ran (the server writes them into cleanPath) must not be lost: copy them
	// from the live file last, just before the rename.
	if err := copyReviews(ctx, log, db, cleanPath); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, "DETACH src; DETACH side; CHECKPOINT"); err != nil {
		return err
	}
	if err := db.Close(); err != nil {
		return err
	}
	_ = os.Remove(tmp + ".wal")
	if err := os.Rename(tmp, cleanPath); err != nil {
		return err
	}
	log.Info("clean done", "db", cleanPath, "seconds", math.Round(time.Since(started).Seconds()),
		"rows", stats.rows, "guard_hits", stats.guardHits, "flags", stats.flags, "stitches", stats.stitches)
	return nil
}

// readReviews reads counter_review from an existing cleaned dataset, if there is one.
func readReviews(ctx context.Context, path string) ([]review, error) {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	db, err := sql.Open("duckdb", path+"?access_mode=read_only")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	var n int
	if err := db.QueryRowContext(ctx,
		"SELECT count(*) FROM information_schema.tables WHERE table_name = 'counter_review'").Scan(&n); err != nil || n == 0 {
		return nil, err
	}
	rows, err := db.QueryContext(ctx,
		"SELECT system_id, metric, epoch_us(start_ts), decision, coalesce(reviewed_by, ''), reviewed_at FROM counter_review")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []review
	for rows.Next() {
		var r review
		if err := rows.Scan(&r.systemID, &r.metric, &r.startUs, &r.decision, &r.by, &r.at); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// copyReviews copies counter_review from the live cleaned dataset into the new one. The server may be writing
// a review at that moment, so it retries for a little while.
func copyReviews(ctx context.Context, log *slog.Logger, db *sql.DB, livePath string) error {
	if _, err := os.Stat(livePath); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	var err error
	for attempt := range 10 {
		if _, err = db.ExecContext(ctx, fmt.Sprintf("ATTACH %s AS live (READ_ONLY)", sqlString(livePath))); err == nil {
			break
		}
		log.Warn("live cleaned dataset busy; retrying", "attempt", attempt+1, "err", err)
		time.Sleep(time.Second)
	}
	if err != nil {
		return fmt.Errorf("attach %s to copy reviews: %w", livePath, err)
	}
	defer db.ExecContext(ctx, "DETACH live") //nolint:errcheck
	var n int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM information_schema.tables
		WHERE table_catalog = 'live' AND table_name = 'counter_review'`).Scan(&n); err != nil || n == 0 {
		return err
	}
	_, err = db.ExecContext(ctx, `INSERT INTO counter_review SELECT system_id, metric, start_ts, decision,
		reviewed_by, reviewed_at FROM live.counter_review`)
	return err
}

func loadCleanSystems(ctx context.Context, log *slog.Logger, db *sql.DB) ([]cleanSystem, error) {
	cols := make([]string, len(metrics))
	for k, m := range metrics {
		cols[k] = "r." + m.LimitColumn
	}
	rows, err := db.QueryContext(ctx, fmt.Sprintf(`
		SELECT r.battery_id, coalesce(trim(r.name), r.battery_id), r.is_site_total, %s FROM side.system_rating r
		JOIN src.system s USING (battery_id) ORDER BY r.battery_id`, strings.Join(cols, ", ")))
	if err != nil {
		return nil, err
	}
	var out []cleanSystem
	var skipped []string
	for rows.Next() {
		var s cleanSystem
		var siteTotal sql.NullBool
		lim := make([]sql.NullFloat64, len(metrics))
		dest := []any{&s.id, &s.name, &siteTotal}
		for k := range lim {
			dest = append(dest, &lim[k])
		}
		if err := rows.Scan(dest...); err != nil {
			rows.Close()
			return nil, err
		}
		if siteTotal.Bool || slices.Contains(excludedSystems, s.name) {
			skipped = append(skipped, s.name)
			continue
		}
		for _, l := range lim {
			s.limits = append(s.limits, l.Float64)
		}
		s.instFill = make([]bool, len(metrics))
		out = append(out, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	log.Info("left out of the cleaned dataset", "systems", skipped)

	// Instantaneous power may fill gaps only where it tracks the counter (sync_baseline kind normal).
	byID := map[string]*cleanSystem{}
	for i := range out {
		byID[out[i].id] = &out[i]
	}
	keyIdx := map[string]int{}
	for k, m := range metrics {
		keyIdx[m.Key] = k
	}
	brows, err := db.QueryContext(ctx, "SELECT battery_id, metric FROM side.sync_baseline WHERE kind = 'normal'")
	if err != nil {
		return nil, fmt.Errorf("sync_baseline (run precompute first): %w", err)
	}
	defer brows.Close()
	for brows.Next() {
		var id, m string
		if err := brows.Scan(&id, &m); err != nil {
			return nil, err
		}
		if s, ok := byID[id]; ok {
			s.instFill[keyIdx[m]] = true
		}
	}
	return out, brows.Err()
}

type cleanStats struct {
	rows, readings, guardHits, clamped, reviewsApplied int
	flags, stitches                                    map[string]int
}

// cleaned is one system's result, ready to write.
type cleaned struct {
	sys  cleanSystem
	us   []int64 // reading times, epoch µs (date_measured exactly)
	res  clean.Result
	took time.Duration
	err  error
}

// cleanAll cleans every system in parallel, and writes them in system order (then metric, then time), from
// this goroutine, as an appender isn't safe for concurrent use.
func cleanAll(ctx context.Context, log *slog.Logger, db *sql.DB, systems []cleanSystem, reviews []review,
	app map[string]*duckdb.Appender) (cleanStats, error) {
	stats := cleanStats{flags: map[string]int{}, stitches: map[string]int{}}
	cols := []string{"epoch_us(date_measured)"}
	for _, m := range metrics {
		cols = append(cols, fmt.Sprintf("payload.%s::DOUBLE", m.AccField))
	}
	for _, m := range metrics {
		cols = append(cols, m.InstSQL)
	}
	query := fmt.Sprintf("SELECT %s FROM src.inverter_data WHERE battery_id = ? ORDER BY date_measured",
		strings.Join(cols, ", "))
	tagIdx := map[string]int{}
	for k, m := range metrics {
		tagIdx[m.Tag] = k
	}
	bySystem := map[string]map[clean.ReviewKey]string{}
	for _, r := range reviews {
		k, ok := tagIdx[r.metric]
		if !ok {
			continue
		}
		if bySystem[r.systemID] == nil {
			bySystem[r.systemID] = map[clean.ReviewKey]string{}
		}
		bySystem[r.systemID][clean.ReviewKey{Metric: k, Start: r.startUs / 1000}] = r.decision
	}
	// metrics in tag order, so rows are written sorted by system_id, metric, time
	order := make([]int, len(metrics))
	for k := range order {
		order[k] = k
	}
	sort.Slice(order, func(a, b int) bool { return metrics[order[a]].Tag < metrics[order[b]].Tag })

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs := make(chan int)
	results := make([]chan cleaned, len(systems))
	for i := range results {
		results[i] = make(chan cleaned, 1)
	}
	go func() {
		defer close(jobs)
		for i := range systems {
			select {
			case jobs <- i:
			case <-ctx.Done():
				return
			}
		}
	}()
	var wg sync.WaitGroup
	// sem bounds how many finished systems wait to be written, so memory stays bounded
	sem := make(chan struct{}, cleanWorkers*2)
	for range cleanWorkers {
		wg.Go(func() {
			for i := range jobs {
				select {
				case sem <- struct{}{}:
				case <-ctx.Done():
					return
				}
				sys := systems[i]
				t0 := time.Now()
				c := cleaned{sys: sys}
				var in clean.Input
				in, c.us, c.err = loadCleanInput(ctx, db, query, sys.id)
				if c.err == nil {
					in.Limits, in.InstFill, in.Review = sys.limits, sys.instFill, bySystem[sys.id]
					c.res = clean.System(in)
				}
				c.took = time.Since(t0)
				results[i] <- c
			}
		})
	}

	for i := range systems {
		var c cleaned
		select {
		case c = <-results[i]:
		case <-ctx.Done():
			return stats, ctx.Err()
		}
		<-sem
		if c.err != nil {
			return stats, fmt.Errorf("%s: %w", c.sys.name, c.err)
		}
		if err := writeCleaned(c, order, app, &stats); err != nil {
			return stats, fmt.Errorf("%s: %w", c.sys.name, err)
		}
		stats.reviewsApplied += len(bySystem[c.sys.id])
		log.Info("cleaned", "n", fmt.Sprintf("%d/%d", i+1, len(systems)), "system", c.sys.name,
			"readings", len(c.us), "stitches", len(c.res.Stitches), "guard_hits", c.res.GuardHits,
			"seconds", math.Round(c.took.Seconds()*10)/10)
	}
	wg.Wait()
	return stats, nil
}

func writeCleaned(c cleaned, order []int, app map[string]*duckdb.Appender, stats *cleanStats) error {
	stats.readings += len(c.us)
	stats.guardHits += c.res.GuardHits
	stats.clamped += c.res.Clamped
	ts := make([]time.Time, len(c.us))
	for i, us := range c.us {
		ts[i] = time.UnixMicro(us)
	}
	nullable := func(x float64) driver.Value {
		if math.IsNaN(x) {
			return nil
		}
		return x
	}
	for _, k := range order {
		if !c.res.Used[k] {
			continue
		}
		tag := metrics[k].Tag
		last := int64(math.MinInt64)
		for i, r := range c.res.Readings[k] {
			stats.flags[r.Flag]++
			if err := app["counter_clean_flags"].AppendRow(c.sys.id, ts[i], tag, nullable(r.Raw), nullable(r.Value),
				r.Flag, r.Offset); err != nil {
				return err
			}
			// one row per time: two records with the same timestamp keep the first usable value
			if math.IsNaN(r.Value) || c.us[i] == last {
				continue
			}
			last = c.us[i]
			if err := app["counter_clean"].AppendRow(c.sys.id, ts[i], tag, r.Value); err != nil {
				return err
			}
			stats.rows++
		}
	}
	usAt := map[int64]int64{} // stitch start (ms) -> reading time (µs), so start_ts is a real reading time
	for _, us := range c.us {
		if _, ok := usAt[us/1000]; !ok {
			usAt[us/1000] = us
		}
	}
	for _, s := range c.res.Stitches {
		stats.stitches[s.Class]++
		tag := metrics[s.Metric].Tag
		detail := maps.Clone(s.Detail)
		if detail == nil {
			detail = map[string]any{}
		}
		detail["steps"] = s.Steps
		b, err := json.Marshal(detail)
		if err != nil {
			return err
		}
		start, end := time.UnixMicro(usAt[s.T0]), time.UnixMicro(usAt[s.T1])
		id := fmt.Sprintf("%s|%s|%d", c.sys.id, tag, start.UnixMilli())
		if err := app["counter_events"].AppendRow(id, c.sys.id, tag, s.Class, start, end, int32(s.Steps),
			nullable(s.KWh), s.Offset, s.DetectedBy, s.Status, string(b)); err != nil {
			return err
		}
	}
	return nil
}

// loadCleanInput reads one system's readings: all counters and instantaneous powers, in metric order, with
// the reading times in µs (to write back exactly) and ms (for the cleaner).
func loadCleanInput(ctx context.Context, db *sql.DB, query, id string) (clean.Input, []int64, error) {
	rows, err := db.QueryContext(ctx, query, id)
	if err != nil {
		return clean.Input{}, nil, err
	}
	defer rows.Close()
	nm := len(metrics)
	in := clean.Input{V: make([][]float64, nm), P: make([][]float64, nm)}
	var us []int64
	vals := make([]sql.NullFloat64, 2*nm)
	var t int64
	dest := []any{&t}
	for k := range vals {
		dest = append(dest, &vals[k])
	}
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return clean.Input{}, nil, err
		}
		us = append(us, t)
		in.T = append(in.T, t/1000)
		for k := range nm {
			in.V[k] = append(in.V[k], nullNaN(vals[k]))
			in.P[k] = append(in.P[k], nullNaN(vals[nm+k]))
		}
	}
	return in, us, rows.Err()
}
