package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/user"
	"strings"
	"sync"
	"time"
)

// cleanStore gives the server the cleaned dataset (see docs/clean-dataset-plan.md). The database is attached
// read-only as cleandb, and re-attached when the file changes: `clean` replaces it with a rename, and other
// read-only processes can open it alongside the server. Review decisions are written by briefly attaching it
// read-write, which fails while a `clean` run has it open.
type cleanStore struct {
	path string
	// mutex is held for reading by queries, and for writing while the attachment changes.
	mutex    sync.RWMutex
	attached bool
	mtime    time.Time
	// tagToKey maps the dataset's metric (portal tag) to the debugger's metric key.
	tagToKey map[string]string
}

func newCleanStore(path string) *cleanStore {
	c := &cleanStore{path: path, tagToKey: map[string]string{}}
	for _, m := range metrics {
		c.tagToKey[m.Tag] = m.Key
	}
	return c
}

func quoted(path string) string { return "'" + strings.ReplaceAll(path, "'", "''") + "'" }

// refresh attaches the dataset if it exists and has changed since it was attached. It holds the write lock
// only when the attachment changes.
func (c *cleanStore) refresh(ctx context.Context, db *sql.DB) error {
	info, err := os.Stat(c.path)
	c.mutex.RLock()
	current := c.attached && err == nil && info.ModTime().Equal(c.mtime)
	missing := !c.attached && err != nil
	c.mutex.RUnlock()
	if current || missing {
		return nil
	}
	c.mutex.Lock()
	defer c.mutex.Unlock()
	return c.attachLocked(ctx, db)
}

func (c *cleanStore) attachLocked(ctx context.Context, db *sql.DB) error {
	if c.attached {
		if _, err := db.ExecContext(ctx, "DETACH cleandb"); err != nil {
			return fmt.Errorf("detach cleaned dataset: %w", err)
		}
		c.attached = false
	}
	info, err := os.Stat(c.path)
	if err != nil {
		return nil // no dataset yet
	}
	if _, err := db.ExecContext(ctx, fmt.Sprintf("ATTACH %s AS cleandb (READ_ONLY)", quoted(c.path))); err != nil {
		// Most likely a `clean` run is writing it. Try again on the next request.
		return nil
	}
	c.attached, c.mtime = true, info.ModTime()
	return nil
}

// cleanSeries returns the cleaned value and flag for each reading time (epoch ms) of one counter in a range.
func (s *server) cleanSeries(ctx context.Context, id, tag string, from, to time.Time) (map[int64]cleanPoint, error) {
	if err := s.clean.refresh(ctx, s.db); err != nil {
		return nil, err
	}
	s.clean.mutex.RLock()
	defer s.clean.mutex.RUnlock()
	if !s.clean.attached {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT epoch_ms(time), value, flag FROM cleandb.counter_clean_flags
		WHERE system_id = $1 AND metric = $2 AND time >= $3 AND time < $4`, id, tag, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]cleanPoint{}
	for rows.Next() {
		var t int64
		var p cleanPoint
		var v sql.NullFloat64
		if err := rows.Scan(&t, &v, &p.flag); err != nil {
			return nil, err
		}
		p.value = nullable(v)
		out[t] = p
	}
	return out, rows.Err()
}

type cleanPoint struct {
	value *float64
	flag  string
}

type stitchJSON struct {
	ID           string   `json:"id"`
	System       string   `json:"system"`
	Metric       string   `json:"metric"`
	Class        string   `json:"class"`
	Start        int64    `json:"start"`
	End          int64    `json:"end"`
	Readings     int      `json:"readings"`
	MagnitudeKWh *float64 `json:"magnitudeKwh"`
	OffsetKWh    *float64 `json:"offsetKwh"`
	DetectedBy   *string  `json:"detectedBy"`
	// Status is the decision the current cleaned data was built with.
	Status string `json:"status"`
	// Decision is the latest review (confirm, reject, or null), which may not be applied yet.
	Decision   *string         `json:"decision"`
	ReviewedBy *string         `json:"reviewedBy"`
	ReviewedAt *int64          `json:"reviewedAt"`
	Detail     json.RawMessage `json:"detail"`
}

type stitchesJSON struct {
	// Available is false when there is no cleaned dataset, or the system isn't in it.
	Available   bool         `json:"available"`
	GeneratedAt *string      `json:"generatedAt"`
	Stitches    []stitchJSON `json:"stitches"`
}

// handleStitches lists a system's stitches (resets, rewinds and jumps the cleaner offset) with their reviews,
// or every system's when no system is given.
func (s *server) handleStitches(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := s.clean.refresh(ctx, s.db); err != nil {
		httpError(w, s.log, err)
		return
	}
	s.clean.mutex.RLock()
	defer s.clean.mutex.RUnlock()
	out := stitchesJSON{Stitches: []stitchJSON{}}
	if !s.clean.attached {
		writeJSON(w, out)
		return
	}
	id := r.URL.Query().Get("system")
	var generated sql.NullString
	_ = s.db.QueryRowContext(ctx, "SELECT value FROM cleandb.meta WHERE key = 'generated_at'").Scan(&generated)
	if generated.Valid {
		out.GeneratedAt = &generated.String
	}
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT 1 FROM cleandb.counter_clean_flags
		WHERE $1 = '' OR system_id = $1 LIMIT 1)`, id).Scan(&n); err != nil {
		httpError(w, s.log, err)
		return
	}
	out.Available = n > 0
	rows, err := s.db.QueryContext(ctx, `
		SELECT e.event_id, e.system_id, e.metric, e.class, epoch_ms(e.start_ts), epoch_ms(e.end_ts), e.readings, e.magnitude_kwh, e.offset_kwh,
			e.detected_by, e.status, r.decision, r.reviewed_by, epoch_ms(r.reviewed_at), coalesce(e.detail::VARCHAR, 'null')
		FROM cleandb.counter_events e
		LEFT JOIN cleandb.counter_review r USING (system_id, metric, start_ts)
		WHERE $1 = '' OR e.system_id = $1 ORDER BY e.system_id, e.start_ts, e.metric`, id)
	if err != nil {
		httpError(w, s.log, err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var st stitchJSON
		var tag, detail string
		var mag, off sql.NullFloat64
		if err := rows.Scan(&st.ID, &st.System, &tag, &st.Class, &st.Start, &st.End, &st.Readings, &mag, &off, &st.DetectedBy, &st.Status,
			&st.Decision, &st.ReviewedBy, &st.ReviewedAt, &detail); err != nil {
			httpError(w, s.log, err)
			return
		}
		st.Metric = s.clean.tagToKey[tag]
		st.MagnitudeKWh, st.OffsetKWh = nullable(mag), nullable(off)
		st.Detail = json.RawMessage(detail)
		out.Stitches = append(out.Stitches, st)
	}
	if err := rows.Err(); err != nil {
		httpError(w, s.log, err)
		return
	}
	writeJSON(w, out)
}

// errNoStitch is a review for a stitch the cleaned dataset doesn't have.
var errNoStitch = errors.New("no such stitch")

type reviewRequest struct {
	System string `json:"system"`
	Metric string `json:"metric"` // debugger key
	Start  int64  `json:"start"`  // epoch ms, as in the stitch
	// Decision is confirm or reject, or clear to remove the review.
	Decision string `json:"decision"`
}

// handleReview records a person's decision on a stitch in counter_review. The cleaned data changes on the
// next `clean` run, which reads the table.
func (s *server) handleReview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var req reviewRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request body", http.StatusBadRequest)
		return
	}
	m, ok := metricByKey(req.Metric)
	if !ok || req.System == "" || req.Start == 0 {
		http.Error(w, "system, metric and start are required", http.StatusBadRequest)
		return
	}
	if req.Decision != "confirm" && req.Decision != "reject" && req.Decision != "clear" {
		http.Error(w, "decision must be confirm, reject or clear", http.StatusBadRequest)
		return
	}
	reviewer := "unknown"
	if u, err := user.Current(); err == nil {
		reviewer = u.Username
	}

	s.clean.mutex.Lock()
	defer s.clean.mutex.Unlock()
	if s.clean.attached {
		if _, err := s.db.ExecContext(ctx, "DETACH cleandb"); err != nil {
			httpError(w, s.log, err)
			return
		}
		s.clean.attached = false
	}
	// Whatever happens, go back to the read-only attachment.
	defer func() {
		if err := s.clean.attachLocked(context.WithoutCancel(ctx), s.db); err != nil {
			s.log.Error("reattach cleaned dataset", "err", err)
		}
	}()
	if _, err := os.Stat(s.clean.path); err != nil {
		http.Error(w, "no cleaned dataset yet: run make debugger-clean", http.StatusConflict)
		return
	}
	if _, err := s.db.ExecContext(ctx, fmt.Sprintf("ATTACH %s AS cleanrw", quoted(s.clean.path))); err != nil {
		http.Error(w, "the cleaned dataset is busy (is a clean run going?): try again when it finishes",
			http.StatusConflict)
		return
	}
	err := s.writeReview(ctx, req, m.Tag, reviewer)
	if _, derr := s.db.ExecContext(context.WithoutCancel(ctx), "DETACH cleanrw"); derr != nil {
		err = errors.Join(err, derr)
	}
	if errors.Is(err, errNoStitch) {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if err != nil {
		httpError(w, s.log, err)
		return
	}
	writeJSON(w, map[string]string{"status": "saved"})
}

// writeReview stores a decision. The stitch's start_ts is copied from counter_events rather than built from the
// request's milliseconds, since the clean run matches reviews to stitches on the exact (microsecond) time.
func (s *server) writeReview(ctx context.Context, req reviewRequest, tag, reviewer string) error {
	if req.Decision == "clear" {
		_, err := s.db.ExecContext(ctx, `DELETE FROM cleanrw.counter_review
			WHERE system_id = $1 AND metric = $2 AND epoch_ms(start_ts) = $3`, req.System, tag, req.Start)
		return err
	}
	res, err := s.db.ExecContext(ctx, `INSERT OR REPLACE INTO cleanrw.counter_review
		(system_id, metric, start_ts, decision, reviewed_by, reviewed_at)
		SELECT system_id, metric, start_ts, $4, $5, now() FROM cleanrw.counter_events
		WHERE system_id = $1 AND metric = $2 AND epoch_ms(start_ts) = $3`,
		req.System, tag, req.Start, req.Decision, reviewer)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("%w: %s %s at %d", errNoStitch, req.System, tag, req.Start)
	}
	return nil
}
