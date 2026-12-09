package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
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

// apiTimestampSlack allows for a stream timestamp (whole seconds) being rounded up from the API's
// sub-second one for the same reading. Readings are about 30 s apart, so this never skips a different one.
const apiTimestampSlack = time.Second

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

// sunvoltSink loads Sunvolt records into the inverter_data table. It is safe for concurrent use.
type sunvoltSink struct {
	*duckdbStore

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

func openSunvoltSink(ctx context.Context, log *slog.Logger, path string) (*sunvoltSink, error) {
	store, err := openDuckDB(ctx, log, path, "bcedge_telemetry", createInverterTableSQL, createSystemTableSQL)
	if err != nil {
		return nil, err
	}
	db := store.db

	s := &sunvoltSink{duckdbStore: store, known: map[string]bool{}, apiCoveredThrough: map[string]time.Time{}}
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
func (s *sunvoltSink) loadAPICoverage(ctx context.Context) error {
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

func (s *sunvoltSink) Close() error {
	s.mutex.Lock()
	if s.covered > 0 {
		s.log.Info("skipped stream records already covered by ARIES API data", "records", s.covered)
	}
	s.mutex.Unlock()
	return s.db.Close()
}

// StoreObjects loads the S3 objects' records and marks their keys done, in one transaction.
//
// If an object has records but none of them has a battery ID and measurement time, it fails instead: the
// record format is probably not what recordKey expects, and marking the object done would mean a fixed
// version skips it.
func (s *sunvoltSink) StoreObjects(objects []s3Object) error {
	return s.store(objects, true)
}

// Append loads records from Kinesis.
func (s *sunvoltSink) Append(arrival time.Time, records [][]byte) error {
	return s.store([]s3Object{{arrival: arrival, records: records}}, false)
}

// store upserts the objects' records into inverter_data, adds placeholder system rows for unknown batteries,
// and (if markProgress) marks the objects done, all in one transaction. Records without a battery ID or
// measurement time are skipped.
func (s *sunvoltSink) store(objects []s3Object, markProgress bool) error {
	ctx := context.Background()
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
		rows     []row
		index    = map[rowKey]int{}
		covered  int
		added    []string
		progress []progressRow
	)
	for _, obj := range objects {
		// stored counts the object's rows: its readable, uncovered records, less repeated keys.
		var skipped, readable, stored int
		seen := map[rowKey]bool{}
		for _, record := range obj.records {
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
			key := rowKey{k.BatteryID, measured}
			if !seen[key] {
				seen[key] = true
				stored++
			}
			// One statement can't update the same row twice, so a repeated key keeps only its last record, as
			// row-by-row upserts would.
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
		if markProgress && readable == 0 && len(obj.records) > 0 {
			return fmt.Errorf("s3 object %s: none of its %d records has a battery ID and measurement time; "+
				"has the record format changed? first record: %.300s", obj.key, len(obj.records), obj.records[0])
		}
		if skipped > 0 {
			s.log.Warn("skipped records with no battery ID or measurement time",
				"skipped", skipped, "stored", stored, "arrival", obj.arrival)
		}
		progress = append(progress, progressRow{obj.key, obj.arrival, stored})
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
	if markProgress {
		if err := markDone(ctx, tx, progress); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}

	// Only after the commit, so a rolled-back placeholder is added again next time.
	if markProgress {
		s.markedDone(progress)
	}
	s.covered += covered
	for _, id := range added {
		s.known[id] = true
		s.log.Info("added placeholder system row for a battery not in the system table", "batteryId", id)
	}
	return nil
}
