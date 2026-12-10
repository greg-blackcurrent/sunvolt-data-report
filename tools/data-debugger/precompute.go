package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/duckdb/duckdb-go/v2"

	"github.com/blackcurrent-energy/BlackcurrentPortal/tools/data-debugger/detect"
)

//go:embed sql/system_rating.sql
var systemRatingSQL string

// attachLine matches the ATTACH in system_rating.sql, which is there so the file can be run by hand.
var attachLine = regexp.MustCompile(`(?m)^ATTACH .*$`)

const createPrecomputeTablesSQL = `
CREATE OR REPLACE TABLE anomaly (
    battery_id    VARCHAR     NOT NULL,
    metric        VARCHAR     NOT NULL,
    class         VARCHAR     NOT NULL,
    level         VARCHAR,
    detected_by   VARCHAR     NOT NULL,
    start_ts      TIMESTAMPTZ NOT NULL,
    end_ts        TIMESTAMPTZ NOT NULL,
    readings      INTEGER     NOT NULL,
    magnitude_kwh DOUBLE,
    detail        VARCHAR -- appended as text, converted to JSON once loaded
);
CREATE OR REPLACE TABLE sync_window (
    battery_id VARCHAR     NOT NULL,
    metric     VARCHAR     NOT NULL,
    start_ts   TIMESTAMPTZ NOT NULL,
    end_ts     TIMESTAMPTZ NOT NULL,
    e_inst_kwh DOUBLE      NOT NULL,
    e_acc_kwh  DOUBLE      NOT NULL,
    coverage   DOUBLE      NOT NULL
);
-- How each counter's instantaneous power normally relates to it (see detect.Baseline).
CREATE OR REPLACE TABLE sync_baseline (
    battery_id VARCHAR NOT NULL,
    metric     VARCHAR NOT NULL,
    kind       VARCHAR NOT NULL, -- normal, scaled, no_reference, few
    ratio      DOUBLE  NOT NULL, -- median E_inst / E_acc
    p25        DOUBLE  NOT NULL,
    p75        DOUBLE  NOT NULL,
    no_ref     DOUBLE  NOT NULL, -- share of windows with instantaneous energy under 10% of the counter's
    windows    INTEGER NOT NULL
);
CREATE OR REPLACE TABLE meta (key VARCHAR NOT NULL, value VARCHAR NOT NULL);`

// ratedSystem is a system with its limits from system_rating, in metric order.
type ratedSystem struct {
	id, name string
	limits   []float64
}

// runPrecompute builds the sidecar database at dbPath from the archive at srcPath. It writes to dbPath.tmp and
// renames it over dbPath at the end, so a server holding the old file open keeps working (until restarted).
func runPrecompute(ctx context.Context, log *slog.Logger, srcPath, dbPath string) error {
	started := time.Now()
	tmp := dbPath + ".tmp"
	for _, p := range []string{tmp, tmp + ".wal"} {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	db, err := sql.Open("duckdb", tmp)
	if err != nil {
		return fmt.Errorf("open %s: %w", tmp, err)
	}
	defer db.Close()

	setup := []string{
		"SET memory_limit = '8GB'",
		fmt.Sprintf("ATTACH %s AS src (READ_ONLY)", sqlString(srcPath)),
	}
	for _, q := range setup {
		if _, err := db.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("%s: %w", q, err)
		}
	}

	log.Info("system_rating: inferring ratings from daily peaks (a few minutes)")
	if _, err := db.ExecContext(ctx, attachLine.ReplaceAllString(systemRatingSQL, "")); err != nil {
		return fmt.Errorf("system_rating.sql: %w", err)
	}
	if _, err := db.ExecContext(ctx, createPrecomputeTablesSQL); err != nil {
		return fmt.Errorf("create tables: %w", err)
	}
	systems, err := loadRatedSystems(ctx, log, db)
	if err != nil {
		return err
	}

	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	var counts map[string]int
	err = conn.Raw(func(dc any) error {
		anomalies, err := duckdb.NewAppenderFromConn(dc.(driver.Conn), "", "anomaly")
		if err != nil {
			return err
		}
		windows, err := duckdb.NewAppenderFromConn(dc.(driver.Conn), "", "sync_window")
		if err != nil {
			return err
		}
		baselines, err := duckdb.NewAppenderFromConn(dc.(driver.Conn), "", "sync_baseline")
		if err != nil {
			return err
		}
		counts, err = detectAll(ctx, log, db, systems, anomalies, windows, baselines)
		return errors.Join(err, anomalies.Close(), windows.Close(), baselines.Close())
	})
	if err != nil {
		return err
	}

	// The appender writes a string into a JSON column as a JSON string, so detail is text until here.
	if _, err := db.ExecContext(ctx,
		"ALTER TABLE anomaly ALTER COLUMN detail SET DATA TYPE JSON USING json(detail)"); err != nil {
		return fmt.Errorf("anomaly.detail to JSON: %w", err)
	}

	meta := map[string]any{
		"source":                 srcPath,
		"generated_at":           time.Now().UTC().Format(time.RFC3339),
		"min_slack_kwh":          detect.MinSlackKWh,
		"min_window_minutes":     detect.MinWindowMs / 60e3,
		"lookahead_days":         detect.LookaheadMs / 86400e3,
		"energy_lookahead_hours": detect.EnergyLookaheadMs / 3600e3,
		"rate_margin":            detect.RateMargin,
		"merge_gap_minutes":      detect.MergeGapMs / 60e3,
		"max_gap_minutes":        detect.MaxGapMs / 60e3,
		"energy_rel_tol":         detect.EnergyRelTol,
		"energy_abs_tol_kwh":     detect.EnergyAbsTolKWh,
		"energy_lag_minutes":     detect.EnergyLagMs / 60e3,
		"energy_min_coverage":    detect.EnergyMinCoverage,
		"sync_window_minutes":    detect.SyncWindowMs / 60e3,
		"sync_step_minutes":      detect.SyncStepMs / 60e3,
		"sync_abs_kwh":           detect.SyncAbsKWh,
		"sync_rel":               detect.SyncRel,
		"sync_min_coverage":      detect.SyncMinCoverage,
		"sync_min_run_minutes":   detect.SyncMinRunMs / 60e3,
		"sync_store_min_kwh":     detect.SyncStoreMinKWh,
		"baseline_min_kwh":       detect.BaselineMinKWh,
		"baseline_min_windows":   detect.BaselineMinWindows,
		"baseline_no_ref_share":  detect.BaselineNoRefShare,
		"baseline_scale_tol":     detect.BaselineScaleTol,
		"baseline_max_spread":    detect.BaselineMaxSpread,
		"precompute_seconds":     math.Round(time.Since(started).Seconds()),
	}
	for k, v := range meta {
		if _, err := db.ExecContext(ctx, "INSERT INTO meta VALUES (?, ?)", k, fmt.Sprint(v)); err != nil {
			return err
		}
	}
	if _, err := db.ExecContext(ctx, "DETACH src; CHECKPOINT"); err != nil {
		return err
	}
	if err := db.Close(); err != nil {
		return err
	}
	_ = os.Remove(dbPath + ".wal")
	if err := os.Rename(tmp, dbPath); err != nil {
		return err
	}
	log.Info("precompute done", "db", dbPath, "seconds", math.Round(time.Since(started).Seconds()), "events", counts)
	return nil
}

func loadRatedSystems(ctx context.Context, log *slog.Logger, db *sql.DB) ([]ratedSystem, error) {
	cols := make([]string, len(metrics))
	for k, m := range metrics {
		cols[k] = "r." + m.LimitColumn
	}
	rows, err := db.QueryContext(ctx, fmt.Sprintf(`
		SELECT s.battery_id, coalesce(s.name, s.battery_id), r.battery_id IS NOT NULL, %s
		FROM src.system s LEFT JOIN system_rating r USING (battery_id)
		ORDER BY s.name`, strings.Join(cols, ", ")))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ratedSystem
	var skipped []string
	for rows.Next() {
		var s ratedSystem
		var rated bool
		lim := make([]sql.NullFloat64, len(metrics))
		dest := []any{&s.id, &s.name, &rated}
		for k := range lim {
			dest = append(dest, &lim[k])
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		if !rated {
			skipped = append(skipped, s.name)
			continue
		}
		for _, l := range lim {
			s.limits = append(s.limits, l.Float64)
		}
		out = append(out, s)
	}
	if len(skipped) > 0 {
		log.Info("skipping systems with no rating (no PV or battery data)", "count", len(skipped), "systems", skipped)
	}
	return out, rows.Err()
}

// detectWorkers is how many systems are loaded and checked at once. Loading dominates: each system's query
// scans inverter_data for its rows.
const detectWorkers = 4

// detected is one system's results, for one metric.
type detected struct {
	metric   string
	events   []detect.Event
	windows  []detect.Window
	baseline detect.Baseline
}

// detectAll runs the detectors over every system and appends the results. Systems are processed in parallel,
// and the results appended from this goroutine, as an appender isn't safe for concurrent use.
func detectAll(ctx context.Context, log *slog.Logger, db *sql.DB, systems []ratedSystem,
	anomalies, windows, baselines *duckdb.Appender) (map[string]int, error) {
	cols := []string{"epoch_ms(date_measured)"}
	for _, m := range metrics {
		cols = append(cols, fmt.Sprintf("payload.%s::DOUBLE", m.AccField))
	}
	for _, m := range metrics {
		cols = append(cols, m.InstSQL)
	}
	query := fmt.Sprintf("SELECT %s FROM src.inverter_data WHERE battery_id = ? ORDER BY date_measured",
		strings.Join(cols, ", "))

	type result struct {
		sys      ratedSystem
		readings int
		took     time.Duration
		metrics  []detected
		err      error
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs := make(chan ratedSystem)
	results := make(chan result)
	go func() {
		defer close(jobs)
		for _, sys := range systems {
			select {
			case jobs <- sys:
			case <-ctx.Done():
				return
			}
		}
	}()
	var wg sync.WaitGroup
	for range detectWorkers {
		wg.Go(func() {
			for sys := range jobs {
				t0 := time.Now()
				series, err := loadSeries(ctx, db, query, sys.id)
				r := result{sys: sys, err: err}
				if err == nil {
					r.readings = len(series[0].T)
					// duplicates and stale snapshots are found across counters, and the counter detector skips them
					vs := make([][]float64, len(series))
					for k := range series {
						vs[k] = series[k].V
					}
					dup, stale := detect.SystemMasks(series[0].T, vs)
					skip := make([]bool, len(dup))
					for i := range skip {
						skip[i] = dup[i] || stale[i]
					}
					for k, m := range metrics {
						series[k].Skip = skip
						p := detect.CleanInst(series[k], sys.limits[k])
						evs := detect.Counter(series[k], p, sys.limits[k])
						if slices.Contains(detect.Block[:], k) {
							evs = append(evs, detect.StaleEvents(series[k], dup, stale)...)
						}
						wins, ranges, base := detect.Sync(series[k], p, evs)
						r.metrics = append(r.metrics, detected{m.Key, append(evs, ranges...), wins, base})
					}
				}
				r.took = time.Since(t0)
				select {
				case results <- r:
				case <-ctx.Done():
					return
				}
			}
		})
	}
	go func() { wg.Wait(); close(results) }()

	counts := map[string]int{}
	done := 0
	for r := range results {
		if r.err != nil {
			return nil, fmt.Errorf("%s: %w", r.sys.name, r.err)
		}
		events, nwin := 0, 0
		for _, d := range r.metrics {
			for _, e := range d.events {
				if err := appendEvent(anomalies, r.sys.id, d.metric, e); err != nil {
					return nil, err
				}
				counts[e.Class+"/"+e.DetectedBy]++
			}
			for _, w := range d.windows {
				if err := windows.AppendRow(r.sys.id, d.metric, time.UnixMilli(w.T0), time.UnixMilli(w.T1),
					w.EInst, w.EAcc, w.Coverage); err != nil {
					return nil, err
				}
			}
			b := d.baseline
			if err := baselines.AppendRow(r.sys.id, d.metric, b.Kind, b.Ratio, b.P25, b.P75, b.NoRef,
				int32(b.Windows)); err != nil {
				return nil, err
			}
			counts["baseline/"+b.Kind]++
			events += len(d.events)
			nwin += len(d.windows)
		}
		done++
		log.Info("detected", "n", fmt.Sprintf("%d/%d", done, len(systems)), "system", r.sys.name,
			"readings", r.readings, "events", events, "windows", nwin, "seconds", math.Round(r.took.Seconds()*10)/10)
	}
	return counts, ctx.Err()
}

// loadSeries reads one system's readings, returning one series per metric.
func loadSeries(ctx context.Context, db *sql.DB, query, id string) ([]detect.Series, error) {
	rows, err := db.QueryContext(ctx, query, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	nm := len(metrics)
	var t []int64
	v := make([][]float64, nm)
	p := make([][]float64, nm)
	vals := make([]sql.NullFloat64, 2*nm)
	var ms int64
	dest := []any{&ms}
	for k := range vals {
		dest = append(dest, &vals[k])
	}
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		t = append(t, ms)
		for k := range nm {
			v[k] = append(v[k], nullNaN(vals[k]))
			p[k] = append(p[k], nullNaN(vals[nm+k]))
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]detect.Series, nm)
	for k := range nm {
		out[k] = detect.Series{T: t, V: v[k], P: p[k]}
	}
	return out, nil
}

func appendEvent(a *duckdb.Appender, id, metric string, e detect.Event) error {
	var lvl, kwh, detail driver.Value
	if e.Level != "" {
		lvl = e.Level
	}
	if !math.IsNaN(e.KWh) {
		kwh = e.KWh
	}
	if e.Detail != nil {
		b, err := json.Marshal(e.Detail)
		if err != nil {
			return err
		}
		detail = string(b)
	}
	return a.AppendRow(id, metric, e.Class, lvl, e.DetectedBy, time.UnixMilli(e.T0), time.UnixMilli(e.T1),
		int32(e.Readings), kwh, detail)
}

func nullNaN(x sql.NullFloat64) float64 {
	if !x.Valid {
		return math.NaN()
	}
	return x.Float64
}

func sqlString(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
