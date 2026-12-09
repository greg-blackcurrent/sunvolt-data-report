package main

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	_ "github.com/duckdb/duckdb-go/v2"
)

// dbSink is a database that the S3 catch-up and Kinesis both load into: sunvoltSink or bcedgeSink.
type dbSink interface {
	recordSink
	catchUpTarget
	// NewestArrival returns the latest arrival hour of the S3 objects loaded, or zero if there are none.
	NewestArrival(ctx context.Context) (time.Time, error)
	Close() error
}

// s3_ingest_progress records each Firehose object loaded into the database. It is written in the same
// transaction as the object's rows, so an object is either fully loaded and marked done, or neither.
const createS3ProgressTableSQL = `
CREATE TABLE IF NOT EXISTS s3_ingest_progress (
    s3_key      TEXT        NOT NULL PRIMARY KEY,
    arrival     TIMESTAMPTZ NOT NULL,
    records     INTEGER     NOT NULL,
    ingested_at TIMESTAMPTZ NOT NULL
);`

// duckdbMemoryLimit caps DuckDB's memory. Its default, 80% of RAM, can take down the machine on large
// writes; past the limit DuckDB spills to <db>.tmp next to the database file.
const duckdbMemoryLimit = "4GB"

// upsertBatchSize is the most rows written by one upsert statement. One statement per batch rather than per
// row is several times faster: each statement probes the primary-key index of a table with millions of rows.
const upsertBatchSize = 500

// duckdbStore is the part of a dbSink that doesn't depend on the source: the connection, and S3 progress.
type duckdbStore struct {
	db  *sql.DB
	log *slog.Logger

	// mutex serialises writes, as DuckDB has a single writer.
	mutex sync.Mutex

	// done holds the keys in s3_ingest_progress, so Done needs no query. It has its own mutex, so the S3
	// listing can check keys while a write holds mutex.
	doneMutex sync.Mutex
	done      map[string]bool
}

// progressRow is one s3_ingest_progress row: an S3 object loaded, with the number of rows it stored.
type progressRow struct {
	key     string
	arrival time.Time
	records int
}

// openDuckDB opens the database and creates s3_ingest_progress and the tables in ddl. It refuses a database
// that has the table foreignTable, which belongs to another source: each source needs its own database, as
// s3_ingest_progress holds one source's keys.
func openDuckDB(ctx context.Context, log *slog.Logger, path, foreignTable string, ddl ...string) (*duckdbStore, error) {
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

	var n int
	err = db.QueryRowContext(ctx,
		`SELECT count(*) FROM duckdb_tables() WHERE database_name = current_database() AND table_name = ?`,
		foreignTable).Scan(&n)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("read tables of duckdb %q: %w", path, err)
	}
	if n > 0 {
		_ = db.Close()
		return nil, fmt.Errorf("duckdb %q has a %s table, so it belongs to another source; "+
			"each source needs its own database", path, foreignTable)
	}

	ddl = append([]string{"SET memory_limit = '" + duckdbMemoryLimit + "'", createS3ProgressTableSQL}, ddl...)
	for _, stmt := range ddl {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("set up duckdb %q: %w", path, err)
		}
	}
	s := &duckdbStore{db: db, log: log, done: map[string]bool{}}
	rows, err := db.QueryContext(ctx, `SELECT s3_key FROM s3_ingest_progress`)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("read s3 progress: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("read s3 progress: %w", err)
		}
		s.done[key] = true
	}
	if err := rows.Err(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("read s3 progress: %w", err)
	}
	return s, nil
}

func (s *duckdbStore) Close() error {
	return s.db.Close()
}

// Done reports whether the S3 object has already been loaded.
func (s *duckdbStore) Done(key string) bool {
	s.doneMutex.Lock()
	defer s.doneMutex.Unlock()
	return s.done[key]
}

// markDone records, in tx, that the S3 objects have been loaded. Once tx commits, call markedDone.
func markDone(ctx context.Context, tx execer, progress []progressRow) error {
	now := time.Now().UTC()
	for batch := range slices.Chunk(progress, upsertBatchSize) {
		var b strings.Builder
		b.WriteString("INSERT INTO s3_ingest_progress (s3_key, arrival, records, ingested_at) VALUES ")
		args := make([]any, 0, 4*len(batch))
		for i, p := range batch {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString("(?, ?, ?, ?)")
			args = append(args, p.key, p.arrival.UTC(), p.records, now)
		}
		b.WriteString(" ON CONFLICT (s3_key) DO UPDATE SET" +
			" arrival = excluded.arrival, records = excluded.records, ingested_at = excluded.ingested_at")
		if _, err := tx.ExecContext(ctx, b.String(), args...); err != nil {
			return fmt.Errorf("mark %d s3 objects done: %w", len(batch), err)
		}
	}
	return nil
}

// markedDone adds committed progress to the keys Done knows.
func (s *duckdbStore) markedDone(progress []progressRow) {
	s.doneMutex.Lock()
	defer s.doneMutex.Unlock()
	for _, p := range progress {
		s.done[p.key] = true
	}
}

// execer is what markDone needs: a *sql.Tx, or a *sql.Conn inside a transaction.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// DeleteOlderThan does nothing: the database keeps all history.
func (s *duckdbStore) DeleteOlderThan(int, time.Time) error {
	return nil
}

// NewestArrival returns the latest arrival hour recorded in s3_ingest_progress, or zero if it is empty.
func (s *duckdbStore) NewestArrival(ctx context.Context) (time.Time, error) {
	var t sql.NullTime
	if err := s.db.QueryRowContext(ctx, `SELECT max(arrival) FROM s3_ingest_progress`).Scan(&t); err != nil {
		return time.Time{}, fmt.Errorf("read s3 progress: %w", err)
	}
	return t.Time, nil
}
