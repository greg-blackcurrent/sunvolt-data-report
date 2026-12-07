package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	_ "github.com/duckdb/duckdb-go/v2"
)

// The inverter_data and system tables are shared with sunvoltarchiver and must match its DDL
// (tools/sunvoltarchiver/main.go).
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

// s3_ingest_progress records each Firehose object loaded into the database. It is written in the same
// transaction as the object's rows, so an object is either fully loaded and marked done, or neither.
const createS3ProgressTableSQL = `
CREATE TABLE IF NOT EXISTS s3_ingest_progress (
    s3_key      TEXT        NOT NULL PRIMARY KEY,
    arrival     TIMESTAMPTZ NOT NULL,
    records     INTEGER     NOT NULL,
    ingested_at TIMESTAMPTZ NOT NULL
);`

// apiTimestampSlack allows for a stream timestamp (whole seconds) being rounded up from the API's
// sub-second one for the same reading. Readings are about 30 s apart, so this never skips a different one.
const apiTimestampSlack = time.Second

// duckdbMemoryLimit caps DuckDB's memory. Its default, 80% of RAM, can take down the machine on large
// writes; past the limit DuckDB spills to <db>.tmp next to the database file.
const duckdbMemoryLimit = "4GB"

// upsertBatchSize is the most rows written by one upsert statement. One statement per batch rather than per
// row is several times faster: each statement probes the primary-key index of a table with millions of rows.
const upsertBatchSize = 500

// upsertInverterSQL returns an upsert of n rows, each bound as (battery_id, date_measured, payload JSON).
func upsertInverterSQL(n int) string {
	var b strings.Builder
	b.WriteString("INSERT INTO inverter_data (battery_id, date_measured, payload) VALUES ")
	for i := range n {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString("(?, ?, ?::JSON::VARIANT)")
	}
	b.WriteString(" ON CONFLICT (battery_id, date_measured) DO UPDATE SET payload = excluded.payload")
	return b.String()
}

// A placeholder for a battery the system table doesn't know yet. sunvoltarchiver's -systems-only run
// (make update-systems) fills in date_created and name for batteries the Sunvolt API lists.
const insertPlaceholderSystemSQL = `
INSERT INTO system (battery_id) VALUES (?) ON CONFLICT (battery_id) DO NOTHING`

// recordKey is the part of a Sunvolt record that becomes the inverter_data primary key. encoding/json
// matches field names case-insensitively, so this reads BatteryId as well as batteryId.
//
// The measurement time is Date in sunvolt-direct stream records, and DateMeasured in ARIES API entries
// (what sunvoltarchiver stores). Either is accepted.
type recordKey struct {
	BatteryID    string    `json:"batteryId"`
	Date         time.Time `json:"date"`
	DateMeasured time.Time `json:"dateMeasured"`
}

// measured returns the record's measurement time, or zero if it has none.
func (k recordKey) measured() time.Time {
	if !k.DateMeasured.IsZero() {
		return k.DateMeasured
	}
	return k.Date
}

// duckdbSink loads Sunvolt records into the inverter_data table. It is safe for concurrent use; writes are
// serialised, as DuckDB has a single writer.
type duckdbSink struct {
	db  *sql.DB
	log *slog.Logger

	mutex sync.Mutex
	// known holds battery IDs already present in, or added to, the system table.
	known map[string]bool
	// apiCoveredThrough is, per battery, the time of the last reading stored from the ARIES API. Stream
	// records up to then (plus apiTimestampSlack) are skipped: the API already has those readings, with more
	// fields, and its timestamps are sub-second where the stream's are whole seconds, so storing both would
	// give two rows for one reading instead of an upsert.
	apiCoveredThrough map[string]time.Time
	// covered counts the stream records skipped for that reason.
	covered int
}

func openDuckDBSink(ctx context.Context, log *slog.Logger, path string) (*duckdbSink, error) {
	db, err := sql.Open("duckdb", path)
	if err != nil {
		return nil, fmt.Errorf("open duckdb %q: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		if strings.Contains(err.Error(), "Could not set lock") {
			return nil, fmt.Errorf("open duckdb %q: another process has it open "+
				"(sunvoltarchiver, make update-systems or a duckdb shell?): %w", path, err)
		}
		return nil, fmt.Errorf("open duckdb %q: %w", path, err)
	}
	ddl := []string{
		"SET memory_limit = '" + duckdbMemoryLimit + "'",
		createInverterTableSQL,
		createSystemTableSQL,
		createS3ProgressTableSQL,
	}
	for _, stmt := range ddl {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("set up duckdb %q: %w", path, err)
		}
	}

	s := &duckdbSink{db: db, log: log, known: map[string]bool{}, apiCoveredThrough: map[string]time.Time{}}
	if err := s.loadAPICoverage(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT battery_id FROM system`)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("read systems: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("read systems: %w", err)
		}
		s.known[id] = true
	}
	if err := rows.Err(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("read systems: %w", err)
	}
	return s, nil
}

// loadAPICoverage reads, per battery, the time of the last reading stored from the ARIES API into
// apiCoveredThrough. API rows are the ones whose payload has DateMeasured (stream records have Date).
//
// This is the last reading, not sunvoltarchiver's ingest_progress.completed_through: that is where its
// last request window ended, typically a minute or more after the last reading, so stream readings in
// between would be skipped although the API never had them.
func (s *duckdbSink) loadAPICoverage(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `
		SELECT battery_id, max(date_measured) FROM inverter_data
		WHERE payload.DateMeasured IS NOT NULL
		GROUP BY battery_id`)
	if err != nil {
		return fmt.Errorf("read last API readings: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var last time.Time
		if err := rows.Scan(&id, &last); err != nil {
			return fmt.Errorf("read last API readings: %w", err)
		}
		s.apiCoveredThrough[id] = last
	}
	return rows.Err()
}

func (s *duckdbSink) Close() error {
	s.mutex.Lock()
	if s.covered > 0 {
		s.log.Info("skipped stream records already covered by ARIES API data", "records", s.covered)
	}
	s.mutex.Unlock()
	return s.db.Close()
}

// Done reports whether the S3 object has already been loaded.
func (s *duckdbSink) Done(key string) bool {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM s3_ingest_progress WHERE s3_key = ?`, key).Scan(&n)
	if err != nil {
		// Loading it again is harmless (the upserts are idempotent), so don't fail the catch-up over this.
		s.log.Warn("check s3 progress; loading the object again", "key", key, "error", err)
		return false
	}
	return n > 0
}

// StoreObject loads one S3 object's records and marks its key done, in one transaction.
//
// If the object has records but none of them has a battery ID and measurement time, it fails instead: the
// record format is probably not what recordKey expects, and marking the object done would mean a fixed
// version skips it.
func (s *duckdbSink) StoreObject(key string, arrival time.Time, records [][]byte) error {
	return s.store(arrival, records, func(tx *sql.Tx, stored, readable int) error {
		if readable == 0 && len(records) > 0 {
			return fmt.Errorf("s3 object %s: none of its %d records has a battery ID and measurement time; "+
				"has the record format changed? first record: %.300s", key, len(records), records[0])
		}
		_, err := tx.Exec(`
			INSERT INTO s3_ingest_progress (s3_key, arrival, records, ingested_at)
			VALUES (?, ?, ?, ?)
			ON CONFLICT (s3_key) DO UPDATE SET
				arrival = excluded.arrival, records = excluded.records, ingested_at = excluded.ingested_at`,
			key, arrival.UTC(), stored, time.Now().UTC())
		if err != nil {
			return fmt.Errorf("mark s3 object %s done: %w", key, err)
		}
		return nil
	})
}

// Append loads records from Kinesis.
func (s *duckdbSink) Append(arrival time.Time, records [][]byte) error {
	return s.store(arrival, records, nil)
}

// DeleteOlderThan does nothing: the database keeps all history.
func (s *duckdbSink) DeleteOlderThan(int, time.Time) error {
	return nil
}

// NewestArrival returns the latest arrival hour recorded in s3_ingest_progress, or zero if it is empty.
func (s *duckdbSink) NewestArrival(ctx context.Context) (time.Time, error) {
	var t sql.NullTime
	if err := s.db.QueryRowContext(ctx, `SELECT max(arrival) FROM s3_ingest_progress`).Scan(&t); err != nil {
		return time.Time{}, fmt.Errorf("read s3 progress: %w", err)
	}
	return t.Time, nil
}

// store upserts records into inverter_data, adds placeholder system rows for unknown batteries, and runs
// then (if not nil), all in one transaction. then gets the number of rows stored, and the number of records
// that had a battery ID and measurement time (stored, or skipped as covered by API data). Records without a
// battery ID or measurement time are skipped.
func (s *duckdbSink) store(
	arrival time.Time,
	records [][]byte,
	then func(tx *sql.Tx, stored, readable int) error,
) error {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	type rowKey struct {
		batteryID string
		measured  time.Time
	}
	type row struct {
		rowKey
		record []byte
	}
	var (
		rows                       []row
		index                      = map[rowKey]int{}
		skipped, covered, readable int
		added                      []string
	)
	for _, record := range records {
		var k recordKey
		if err := json.Unmarshal(record, &k); err != nil || k.BatteryID == "" || k.measured().IsZero() {
			skipped++
			continue
		}
		readable++
		measured := k.measured().UTC()
		if last, ok := s.apiCoveredThrough[k.BatteryID]; ok && !measured.After(last.Add(apiTimestampSlack)) {
			covered++
			continue
		}
		// One statement can't update the same row twice, so a repeated key keeps only its last record, as
		// row-by-row upserts would.
		key := rowKey{k.BatteryID, measured}
		if i, ok := index[key]; ok {
			rows[i].record = record
			continue
		}
		index[key] = len(rows)
		rows = append(rows, row{key, record})

		if !s.known[k.BatteryID] && !slices.Contains(added, k.BatteryID) {
			if _, err := tx.Exec(insertPlaceholderSystemSQL, k.BatteryID); err != nil {
				return fmt.Errorf("add system %s: %w", k.BatteryID, err)
			}
			added = append(added, k.BatteryID)
		}
	}

	for batch := range slices.Chunk(rows, upsertBatchSize) {
		args := make([]any, 0, 3*len(batch))
		for _, r := range batch {
			args = append(args, r.batteryID, r.measured, string(r.record))
		}
		if _, err := tx.Exec(upsertInverterSQL(len(batch)), args...); err != nil {
			return fmt.Errorf("insert %d records: %w", len(batch), err)
		}
	}
	stored := len(rows)
	if skipped > 0 {
		s.log.Warn("skipped records with no battery ID or measurement time",
			"skipped", skipped, "stored", stored, "arrival", arrival)
	}

	if then != nil {
		if err := then(tx, stored, readable); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}

	s.covered += covered
	// Only after the commit, so a rolled-back placeholder is added again next time.
	for _, id := range added {
		s.known[id] = true
		s.log.Info("added placeholder system row for a battery not in the system table", "batteryId", id)
	}
	return nil
}
