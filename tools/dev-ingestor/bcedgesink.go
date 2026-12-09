package main

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/duckdb/duckdb-go/v2"
)

// bcedge_telemetry holds every message published under bcedgeapp/pub/#, one row per (mqtt_path, time).
// See docs/ingesting-bcedge-into-duckdb.md in sunvolt-data-report.
const createBcedgeTableSQL = `
CREATE TABLE IF NOT EXISTS bcedge_telemetry (
    time          TIMESTAMPTZ NOT NULL,  -- msg.time, else received_time
    received_time TIMESTAMPTZ NOT NULL,  -- ruleProcessedTime: when IoT Core processed the message
    device        TEXT        NOT NULL,  -- bcedge-dignam
    topic         TEXT        NOT NULL,  -- telemetry
    mqtt_path     TEXT        NOT NULL,  -- pub/bcedge-dignam/telemetry
    payload       VARIANT,               -- msg
    PRIMARY KEY (mqtt_path, time)
);`

// Rows are written with the DuckDB Appender to a temporary staging table, then moved into bcedge_telemetry
// with one upsert. That is far faster than bound INSERT statements: those cost about 10 ms each, plus over
// 100 µs per row, while the Appender takes a few µs per row.
const (
	createBcedgeStagingSQL = `
CREATE OR REPLACE TEMP TABLE bcedge_staging (
    time          TIMESTAMPTZ,
    received_time TIMESTAMPTZ,
    device        TEXT,
    topic         TEXT,
    mqtt_path     TEXT,
    payload       TEXT
);`
	upsertBcedgeFromStagingSQL = `
INSERT INTO bcedge_telemetry (time, received_time, device, topic, mqtt_path, payload)
SELECT time, received_time, device, topic, mqtt_path, payload::JSON::VARIANT FROM bcedge_staging
ON CONFLICT (mqtt_path, time) DO UPDATE SET received_time = excluded.received_time, payload = excluded.payload
WHERE excluded.received_time >= bcedge_telemetry.received_time`
)

// bcedgeRecord is a record as the IoT Core rule writes it, to both Firehose and Kinesis:
//
//	SELECT * AS msg, topic() AS topic, timestamp() AS ruleProcessedTime FROM 'bcedgeapp/pub/#'
type bcedgeRecord struct {
	Msg               json.RawMessage `json:"msg"`
	Topic             string          `json:"topic"`
	RuleProcessedTime int64           `json:"ruleProcessedTime"` // Unix milliseconds
}

// bcedgeMsgTime is the device's time in a message. encoding/json matches field names case-insensitively, so
// this also reads dvcmetrics' Time.
type bcedgeMsgTime struct {
	Time time.Time `json:"time"`
}

// parseMQTTTopic splits an MQTT topic, bcedgeapp/pub/<device>/<topic…>, into the path without bcedgeapp/,
// the device, and the rest of the topic.
func parseMQTTTopic(mqttTopic string) (path, device, topic string, ok bool) {
	path, ok = strings.CutPrefix(mqttTopic, "bcedgeapp/")
	if !ok {
		return "", "", "", false
	}
	parts := strings.SplitN(path, "/", 3)
	if len(parts) != 3 || parts[0] != "pub" || parts[1] == "" || parts[2] == "" {
		return "", "", "", false
	}
	return path, parts[1], parts[2], true
}

// bcedgeSink loads bcedge records into the bcedge_telemetry table. It is safe for concurrent use.
type bcedgeSink struct {
	*duckdbStore

	// noMsgTime counts, per topic, the records stored with received_time as their time because the message
	// has no time of its own.
	noMsgTime map[string]int
}

func openBcedgeSink(ctx context.Context, log *slog.Logger, path string) (*bcedgeSink, error) {
	store, err := openDuckDB(ctx, log, path, "inverter_data", createBcedgeTableSQL)
	if err != nil {
		return nil, err
	}
	return &bcedgeSink{duckdbStore: store, noMsgTime: map[string]int{}}, nil
}

func (s *bcedgeSink) Close() error {
	s.mutex.Lock()
	for _, topic := range slices.Sorted(maps.Keys(s.noMsgTime)) {
		s.log.Info("stored messages with no time of their own at their IoT Core time",
			"topic", topic, "records", s.noMsgTime[topic])
	}
	s.mutex.Unlock()
	return s.db.Close()
}

// StoreObjects loads the S3 objects' records and marks their keys done, in one transaction.
//
// If an object has records but none of them is readable, it fails instead: the record format has probably
// changed, and marking the object done would mean a fixed version skips it.
func (s *bcedgeSink) StoreObjects(objects []s3Object) error {
	return s.store(objects, true)
}

// Append loads records from Kinesis.
func (s *bcedgeSink) Append(arrival time.Time, records [][]byte) error {
	return s.store([]s3Object{{arrival: arrival, records: records}}, false)
}

// store upserts the objects' records into bcedge_telemetry and (if markProgress) marks the objects done, in
// one transaction. Records that aren't JSON, or have no valid topic or IoT Core time, are skipped.
func (s *bcedgeSink) store(objects []s3Object, markProgress bool) error {
	ctx := context.Background()
	s.mutex.Lock()
	defer s.mutex.Unlock()

	type rowKey struct {
		path string
		time time.Time
	}
	type row struct {
		rowKey
		received      time.Time
		device, topic string
		payload       any // string, or nil for no msg
	}
	var (
		rows      []row
		index     = map[rowKey]int{}
		noMsgTime = map[string]int{}
		progress  []progressRow
	)
	for _, obj := range objects {
		// stored counts the object's rows: its readable records, less repeated keys.
		var skipped, stored int
		seen := map[rowKey]bool{}
		for _, record := range obj.records {
			var r bcedgeRecord
			if err := json.Unmarshal(record, &r); err != nil || r.RuleProcessedTime <= 0 {
				skipped++
				continue
			}
			path, device, topic, ok := parseMQTTTopic(r.Topic)
			if !ok {
				skipped++
				continue
			}
			received := time.UnixMilli(r.RuleProcessedTime).UTC()

			// TIMESTAMPTZ keeps microseconds, and devices send nanoseconds. Truncate before deduplicating, so
			// two times that differ only in nanoseconds are one key here, as they are in the table.
			var msgTime bcedgeMsgTime
			t := received
			if err := json.Unmarshal(r.Msg, &msgTime); err == nil && !msgTime.Time.IsZero() {
				t = msgTime.Time.UTC().Truncate(time.Microsecond)
			} else {
				noMsgTime[topic]++
			}

			var payload any
			if len(r.Msg) > 0 {
				payload = string(r.Msg)
			}
			key := rowKey{path, t}
			if !seen[key] {
				seen[key] = true
				stored++
			}
			// One statement can't update the same row twice, so a repeated key keeps one record: the one IoT
			// Core received last, as the upsert does. Objects are fetched in parallel, so the order they're
			// stored in says nothing.
			if i, ok := index[key]; ok {
				if !received.Before(rows[i].received) {
					rows[i].received, rows[i].payload = received, payload
				}
				continue
			}
			index[key] = len(rows)
			rows = append(rows, row{key, received, device, topic, payload})
		}
		if markProgress && stored == 0 && len(obj.records) > 0 {
			return fmt.Errorf("s3 object %s: none of its %d records has an MQTT topic and IoT Core time; "+
				"has the record format changed? first record: %.300s", obj.key, len(obj.records), obj.records[0])
		}
		if skipped > 0 {
			s.log.Warn("skipped records with no MQTT topic or IoT Core time",
				"skipped", skipped, "stored", stored, "arrival", obj.arrival)
		}
		progress = append(progress, progressRow{obj.key, obj.arrival, stored})
	}

	// The Appender needs the driver connection, so the transaction is run by hand on one connection rather
	// than with a *sql.Tx. Appended rows are part of the connection's open transaction.
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("get connection: %w", err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, createBcedgeStagingSQL); err != nil {
		return fmt.Errorf("create staging table: %w", err)
	}
	if _, err := conn.ExecContext(ctx, "BEGIN TRANSACTION"); err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(ctx, "ROLLBACK")
		}
	}()

	err = conn.Raw(func(driverConn any) error {
		appender, err := duckdb.NewAppender(driverConn.(driver.Conn), "temp", "main", "bcedge_staging")
		if err != nil {
			return err
		}
		for _, r := range rows {
			if err := appender.AppendRow(r.time, r.received, r.device, r.topic, r.path, r.payload); err != nil {
				_ = appender.Close()
				return err
			}
		}
		return appender.Close()
	})
	if err != nil {
		return fmt.Errorf("append %d records: %w", len(rows), err)
	}
	if _, err := conn.ExecContext(ctx, upsertBcedgeFromStagingSQL); err != nil {
		return fmt.Errorf("insert %d records: %w", len(rows), err)
	}
	if markProgress {
		if err := markDone(ctx, conn, progress); err != nil {
			return err
		}
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	committed = true

	if markProgress {
		s.markedDone(progress)
	}
	for topic, n := range noMsgTime {
		s.noMsgTime[topic] += n
	}
	return nil
}
