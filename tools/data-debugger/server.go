package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/duckdb/duckdb-go/v2"
)

//go:embed all:web/dist
var webDist embed.FS

// defaultLimitKW is the power limit for a system with no system_rating row.
const defaultLimitKW = 300

// server answers the API from an in-memory DuckDB that ATTACHes the source archive read-only. The sidecar
// tables are copied into memory rather than attached, so precompute can rewrite the sidecar while this runs.
type server struct {
	db  *sql.DB
	log *slog.Logger
	loc *time.Location

	sidecarPath string
	// reloadMutex guards sidecarMtime, and serialises reloads of the sidecar tables.
	reloadMutex  sync.Mutex
	sidecarMtime time.Time

	// systemRange holds each system's first and last reading (epoch ms), read once at startup.
	systemRange map[string][2]int64

	clean *cleanStore
}

func runServe(ctx context.Context, log *slog.Logger, srcPath, sidecarPath, cleanPath, addr string) error {
	loc, err := time.LoadLocation(nzLocation)
	if err != nil {
		return fmt.Errorf("load timezone: %w", err)
	}
	if _, err := os.Stat(srcPath); err != nil {
		return fmt.Errorf("source archive: %w", err)
	}
	// Every connection gets the session timezone, so ::DATE casts give NZ days. ATTACH is database-wide, so
	// IF NOT EXISTS makes it a no-op on all but the first connection.
	connector, err := duckdb.NewConnector("", func(execer driver.ExecerContext) error {
		for _, stmt := range []string{
			fmt.Sprintf("SET TimeZone = '%s'", nzLocation),
			fmt.Sprintf("ATTACH IF NOT EXISTS '%s' AS src (READ_ONLY)", strings.ReplaceAll(srcPath, "'", "''")),
		} {
			if _, err := execer.ExecContext(ctx, stmt, nil); err != nil {
				return fmt.Errorf("%s: %w", stmt, err)
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("open duckdb: %w", err)
	}
	db := sql.OpenDB(connector)
	defer db.Close()

	s := &server{db: db, log: log, loc: loc, sidecarPath: sidecarPath, clean: newCleanStore(cleanPath)}
	if err := s.reloadSidecar(ctx); err != nil {
		return err
	}
	start := time.Now()
	if err := s.loadSystemRanges(ctx); err != nil {
		return err
	}
	log.Info("read system ranges", "systems", len(s.systemRange), "took", time.Since(start).Round(time.Millisecond))

	dist, err := fs.Sub(webDist, "web/dist")
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/metrics", s.handleMetrics)
	mux.HandleFunc("GET /api/systems", s.handleSystems)
	mux.HandleFunc("GET /api/days", s.handleDays)
	mux.HandleFunc("GET /api/series", s.handleSeries)
	mux.HandleFunc("GET /api/anomalies", s.handleAnomalies)
	mux.HandleFunc("GET /api/baselines", s.handleBaselines)
	mux.HandleFunc("GET /api/stitches", s.handleStitches)
	mux.HandleFunc("POST /api/review", s.handleReview)
	mux.Handle("GET /", spaHandler(dist))

	httpServer := &http.Server{Addr: addr, Handler: mux}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
	}()
	log.Info("serving", "url", "http://"+addr)
	if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// spaHandler serves the built web app, falling back to index.html for paths that aren't files.
func spaHandler(dist fs.FS) http.Handler {
	files := http.FileServerFS(dist)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/")
		if name != "" {
			if _, err := fs.Stat(dist, name); err != nil {
				r.URL.Path = "/"
			}
		}
		files.ServeHTTP(w, r)
	})
}

// reloadSidecar copies system_rating, anomaly and sync_baseline from the sidecar database into memory, if the
// file has changed since the last copy. A missing sidecar, or a missing table, gives an empty table.
func (s *server) reloadSidecar(ctx context.Context) error {
	s.reloadMutex.Lock()
	defer s.reloadMutex.Unlock()

	info, err := os.Stat(s.sidecarPath)
	var mtime time.Time
	if err == nil {
		mtime = info.ModTime()
	}
	if !s.sidecarMtime.IsZero() && mtime.Equal(s.sidecarMtime) {
		return nil
	}

	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	exec := func(q string) error {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("%s: %w", strings.SplitN(q, "\n", 2)[0], err)
		}
		return nil
	}

	// Empty tables first, so the API works without a sidecar.
	if err := exec(`CREATE TABLE IF NOT EXISTS system_rating (battery_id VARCHAR, name VARCHAR, inverter_kw INTEGER,
		has_battery BOOLEAN, is_site_total BOOLEAN, units VARCHAR[], pv_limit_kw DOUBLE, battery_limit_kw DOUBLE,
		grid_limit_kw DOUBLE, confidence VARCHAR)`); err != nil {
		return err
	}
	if err := exec(`CREATE TABLE IF NOT EXISTS anomaly (battery_id VARCHAR, metric VARCHAR, class VARCHAR,
		level VARCHAR, detected_by VARCHAR, start_ts TIMESTAMPTZ, end_ts TIMESTAMPTZ, readings INTEGER,
		magnitude_kwh DOUBLE, detail JSON)`); err != nil {
		return err
	}
	if err := exec(`CREATE TABLE IF NOT EXISTS sync_baseline (battery_id VARCHAR, metric VARCHAR, kind VARCHAR,
		ratio DOUBLE, p25 DOUBLE, p75 DOUBLE, no_ref DOUBLE, windows INTEGER)`); err != nil {
		return err
	}
	if mtime.IsZero() {
		s.log.Warn("no sidecar database; ratings and anomalies are empty (run precompute)", "path", s.sidecarPath)
		return nil
	}

	path := strings.ReplaceAll(s.sidecarPath, "'", "''")
	if err := exec(fmt.Sprintf("ATTACH '%s' AS sidecar (READ_ONLY)", path)); err != nil {
		// Most likely precompute has it open for writing. Keep the old copy and try again next request.
		s.log.Warn("sidecar busy; keeping previous copy", "err", err)
		return nil
	}
	defer func() { _ = exec("DETACH sidecar") }()

	tables := map[string]bool{}
	rows, err := conn.QueryContext(ctx,
		"SELECT table_name FROM information_schema.tables WHERE table_catalog = 'sidecar'")
	if err != nil {
		return err
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		tables[name] = true
	}
	rows.Close()

	for _, t := range []string{"system_rating", "anomaly", "sync_baseline"} {
		if !tables[t] {
			s.log.Warn("sidecar has no table; leaving it empty", "table", t)
			continue
		}
		if err := exec(fmt.Sprintf("CREATE OR REPLACE TABLE %s AS SELECT * FROM sidecar.%s", t, t)); err != nil {
			return err
		}
	}
	s.sidecarMtime = mtime
	s.log.Info("loaded sidecar", "path", s.sidecarPath, "tables", len(tables))
	return nil
}

func (s *server) loadSystemRanges(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `SELECT battery_id, epoch_ms(min(date_measured)), epoch_ms(max(date_measured))
		FROM src.inverter_data GROUP BY battery_id`)
	if err != nil {
		return fmt.Errorf("read system ranges: %w", err)
	}
	defer rows.Close()
	s.systemRange = map[string][2]int64{}
	for rows.Next() {
		var id string
		var r [2]int64
		if err := rows.Scan(&id, &r[0], &r[1]); err != nil {
			return err
		}
		s.systemRange[id] = r
	}
	return rows.Err()
}

func (s *server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, metrics)
}

type systemJSON struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	FirstDay       string   `json:"firstDay"`
	LastDay        string   `json:"lastDay"`
	InverterKW     *int     `json:"inverterKw"`
	HasBattery     *bool    `json:"hasBattery"`
	IsSiteTotal    bool     `json:"isSiteTotal"`
	Units          []string `json:"units"`
	Confidence     *string  `json:"confidence"`
	PVLimitKW      float64  `json:"pvLimitKw"`
	BatteryLimitKW float64  `json:"batteryLimitKw"`
	GridLimitKW    float64  `json:"gridLimitKw"`
}

func (s *server) handleSystems(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := s.reloadSidecar(ctx); err != nil {
		httpError(w, s.log, err)
		return
	}
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT s.battery_id, coalesce(trim(s.name), s.battery_id), r.inverter_kw, r.has_battery,
			coalesce(r.is_site_total, false), coalesce(array_to_string(r.units, '|'), ''), r.confidence,
			coalesce(r.pv_limit_kw, %[1]d), coalesce(r.battery_limit_kw, %[1]d), coalesce(r.grid_limit_kw, %[1]d)
		FROM src.system s LEFT JOIN system_rating r USING (battery_id)
		ORDER BY lower(coalesce(trim(s.name), s.battery_id))`, defaultLimitKW))
	if err != nil {
		httpError(w, s.log, err)
		return
	}
	defer rows.Close()
	out := []systemJSON{}
	for rows.Next() {
		var sys systemJSON
		var units string
		if err := rows.Scan(&sys.ID, &sys.Name, &sys.InverterKW, &sys.HasBattery, &sys.IsSiteTotal, &units,
			&sys.Confidence, &sys.PVLimitKW, &sys.BatteryLimitKW, &sys.GridLimitKW); err != nil {
			httpError(w, s.log, err)
			return
		}
		rng, ok := s.systemRange[sys.ID]
		if !ok {
			continue // no readings
		}
		sys.FirstDay = time.UnixMilli(rng[0]).In(s.loc).Format(time.DateOnly)
		sys.LastDay = time.UnixMilli(rng[1]).In(s.loc).Format(time.DateOnly)
		if units != "" {
			sys.Units = strings.Split(units, "|")
		}
		out = append(out, sys)
	}
	if err := rows.Err(); err != nil {
		httpError(w, s.log, err)
		return
	}
	writeJSON(w, out)
}

type dayJSON struct {
	Day       string `json:"day"`
	Readings  int    `json:"readings"`
	Anomalies int    `json:"anomalies"`
}

// handleDays lists the days a system has readings, with the number of anomalies starting on each day.
// Leading zero runs (commissioning) aren't counted.
func (s *server) handleDays(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.URL.Query().Get("system")
	rows, err := s.db.QueryContext(ctx, `
		WITH d AS (SELECT date_measured::DATE AS day, count(*) AS n FROM src.inverter_data
			WHERE battery_id = $1 GROUP BY ALL),
		a AS (SELECT start_ts::DATE AS day, count(*) AS n FROM anomaly
			WHERE battery_id = $1 AND class <> 'zero_leading' GROUP BY ALL)
		SELECT strftime(d.day, '%Y-%m-%d'), d.n, coalesce(a.n, 0) FROM d LEFT JOIN a USING (day) ORDER BY d.day`, id)
	if err != nil {
		httpError(w, s.log, err)
		return
	}
	defer rows.Close()
	out := []dayJSON{}
	for rows.Next() {
		var d dayJSON
		if err := rows.Scan(&d.Day, &d.Readings, &d.Anomalies); err != nil {
			httpError(w, s.log, err)
			return
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		httpError(w, s.log, err)
		return
	}
	writeJSON(w, out)
}

type seriesJSON struct {
	DayStart int64      `json:"dayStart"`
	DayEnd   int64      `json:"dayEnd"`
	T        []int64    `json:"t"`
	Acc      []*float64 `json:"acc"`
	Inst     []*float64 `json:"inst"`
	// Clean and Flag are the cleaned value and its flag for each reading, from the cleaned dataset. They are
	// left out when the system or counter isn't in it.
	Clean []*float64 `json:"clean,omitempty"`
	Flag  []*string  `json:"flag,omitempty"`
}

// handleSeries returns one metric's readings for one NZ day. It adds the last good reading before midnight and
// the first reading after the day, so the first and last intervals have both ends.
func (s *server) handleSeries(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	m, ok := metricByKey(q.Get("metric"))
	if !ok {
		http.Error(w, "unknown metric", http.StatusBadRequest)
		return
	}
	day, err := time.ParseInLocation(time.DateOnly, q.Get("day"), s.loc)
	if err != nil {
		http.Error(w, "bad day", http.StatusBadRequest)
		return
	}
	start, end := day, day.AddDate(0, 0, 1)

	// m.AccField and m.InstSQL come from the metrics table, not the request.
	cols := fmt.Sprintf("epoch_ms(date_measured) AS t, payload.%s::DOUBLE AS acc, %s AS inst", m.AccField, m.InstSQL)
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
		WITH day AS (SELECT %[1]s FROM src.inverter_data
			WHERE battery_id = $1 AND date_measured >= $2 AND date_measured < $3),
		prev AS (SELECT * FROM (SELECT %[1]s FROM src.inverter_data
			WHERE battery_id = $1 AND date_measured < $2 AND date_measured >= $2 - INTERVAL 2 DAY)
			WHERE acc > 0 AND acc < 1.8e17 ORDER BY t DESC LIMIT 1),
		next AS (SELECT %[1]s FROM src.inverter_data
			WHERE battery_id = $1 AND date_measured >= $3 AND date_measured < $3 + INTERVAL 1 DAY
			ORDER BY date_measured LIMIT 1)
		SELECT * FROM (SELECT * FROM prev UNION ALL SELECT * FROM day UNION ALL SELECT * FROM next) ORDER BY t`, cols),
		q.Get("system"), start, end)
	if err != nil {
		httpError(w, s.log, err)
		return
	}
	defer rows.Close()
	out := seriesJSON{DayStart: start.UnixMilli(), DayEnd: end.UnixMilli(), T: []int64{}, Acc: []*float64{}, Inst: []*float64{}}
	for rows.Next() {
		var t int64
		var acc, inst sql.NullFloat64
		if err := rows.Scan(&t, &acc, &inst); err != nil {
			httpError(w, s.log, err)
			return
		}
		out.T = append(out.T, t)
		out.Acc = append(out.Acc, nullable(acc))
		out.Inst = append(out.Inst, nullable(inst))
	}
	if err := rows.Err(); err != nil {
		httpError(w, s.log, err)
		return
	}
	if len(out.T) > 0 {
		from, to := time.UnixMilli(out.T[0]), time.UnixMilli(out.T[len(out.T)-1]+1)
		points, err := s.cleanSeries(ctx, q.Get("system"), m.Tag, from, to)
		if err != nil {
			httpError(w, s.log, err)
			return
		}
		if len(points) > 0 {
			out.Clean, out.Flag = make([]*float64, len(out.T)), make([]*string, len(out.T))
			for i, t := range out.T {
				if p, ok := points[t]; ok {
					out.Clean[i], out.Flag[i] = p.value, &p.flag
				}
			}
		}
	}
	writeJSON(w, out)
}

type anomalyJSON struct {
	Metric       string          `json:"metric"`
	Class        string          `json:"class"`
	Level        *string         `json:"level"`
	DetectedBy   *string         `json:"detectedBy"`
	Start        int64           `json:"start"`
	End          int64           `json:"end"`
	Readings     *int            `json:"readings"`
	MagnitudeKWh *float64        `json:"magnitudeKwh"`
	Detail       json.RawMessage `json:"detail"`
}

func (s *server) handleAnomalies(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := s.reloadSidecar(ctx); err != nil {
		httpError(w, s.log, err)
		return
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT metric, class, level, detected_by, epoch_ms(start_ts), epoch_ms(end_ts), readings, magnitude_kwh,
			coalesce(detail::VARCHAR, 'null')
		FROM anomaly WHERE battery_id = $1 ORDER BY start_ts, metric`, r.URL.Query().Get("system"))
	if err != nil {
		httpError(w, s.log, err)
		return
	}
	defer rows.Close()
	out := []anomalyJSON{}
	for rows.Next() {
		var a anomalyJSON
		var detail string
		var mag sql.NullFloat64
		if err := rows.Scan(&a.Metric, &a.Class, &a.Level, &a.DetectedBy, &a.Start, &a.End, &a.Readings, &mag,
			&detail); err != nil {
			httpError(w, s.log, err)
			return
		}
		a.MagnitudeKWh = nullable(mag)
		a.Detail = json.RawMessage(detail)
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		httpError(w, s.log, err)
		return
	}
	writeJSON(w, out)
}

type baselineJSON struct {
	Metric  string  `json:"metric"`
	Kind    string  `json:"kind"`
	Ratio   float64 `json:"ratio"`
	P25     float64 `json:"p25"`
	P75     float64 `json:"p75"`
	NoRef   float64 `json:"noRef"`
	Windows int     `json:"windows"`
}

// handleBaselines returns how each of a system's counters normally relates to its instantaneous power.
func (s *server) handleBaselines(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := s.reloadSidecar(ctx); err != nil {
		httpError(w, s.log, err)
		return
	}
	rows, err := s.db.QueryContext(ctx, `SELECT metric, kind, ratio, p25, p75, no_ref, windows
		FROM sync_baseline WHERE battery_id = $1`, r.URL.Query().Get("system"))
	if err != nil {
		httpError(w, s.log, err)
		return
	}
	defer rows.Close()
	out := []baselineJSON{}
	for rows.Next() {
		var b baselineJSON
		if err := rows.Scan(&b.Metric, &b.Kind, &b.Ratio, &b.P25, &b.P75, &b.NoRef, &b.Windows); err != nil {
			httpError(w, s.log, err)
			return
		}
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		httpError(w, s.log, err)
		return
	}
	writeJSON(w, out)
}

func nullable(v sql.NullFloat64) *float64 {
	if !v.Valid {
		return nil
	}
	return &v.Float64
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func httpError(w http.ResponseWriter, log *slog.Logger, err error) {
	log.Error("request failed", "err", err)
	http.Error(w, err.Error(), http.StatusInternalServerError)
}
