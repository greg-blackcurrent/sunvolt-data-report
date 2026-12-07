# Updating dev-ingestor to write to DuckDB

Status: implemented in `tools/dev-ingestor` (`duckdbsink.go`, with tests in
`duckdbsink_test.go`). A first test run against one hour of the archive loaded
nothing, because the stream records' timestamp field is `Date`, not
`DateMeasured` (see open question 1). That's fixed, and a whole object that
can't be read now stops the catch-up instead of being marked done. Open
questions 2 and 3 are still to decide.

Details of the implementation:

- The sink reads `BatteryId`, and `DateMeasured` or else `Date`, from each
  record. Go's JSON decoding matches field names regardless of case, so
  camelCase works too.
- `--follow-kinesis` with `--duckdb` keeps its checkpoint in
  `<db>.kinesis-checkpoint.json`, separate from the day-file checkpoint, so
  switching modes never resumes from the other mode's position.
- `memory_limit` is set to 4 GB. DuckDB spills to `<db>.tmp` next to the
  database file, so it spills to the same disk as the database.

```sh
cd tools/dev-ingestor
go run . sunvolt --duckdb ../../sunvolt-2026-10-22-v2.duckdb --since 2026-10-22T13:00
```

## Goal

Let `tools/dev-ingestor` load Sunvolt telemetry from the S3 Firehose archive
straight into the `inverter_data` table of the DuckDB 2 archive
(`sunvolt-2026-10-22-v2.duckdb`, see [duckdb2-migration.md](duckdb2-migration.md)).
It must also accept records for battery IDs that aren't in the `system` table.

## Where things are today

- **dev-ingestor** copies raw records from
  `s3://sunvolt-archive-ju8iphxzh6kf9tdg/sunvolt-direct/yyyy/MM/dd/HH/…`
  (and, with `--follow-kinesis`, from the `sunvolt-direct-ingest` stream) into
  `$BACKUPS_DIR/ingest/sunvolt/<yyyy-mm-dd>.jsonl` day files. A separate tool,
  ingest-replay, loads those files into Postgres/Timescale. dev-ingestor never
  parses the records: it splits and compacts the JSON values and appends them.
- **sunvoltarchiver** fills the DuckDB archive from the Sunvolt ARIES API:
  `system` from `api/Fleet/PropertyList`, and `inverter_data` from
  `api/inverterData`, one row per `(battery_id, date_measured)` with the whole
  entry stored as `payload VARIANT`.

Both S3 catch-up (`copyObject`) and the Kinesis handler deliver records through
one call, `dayWriter.Append(arrival, records)`. That's the seam for the change.

## Proposed design

### A pluggable sink

Introduce an interface with the method both paths already call:

```go
// recordSink stores raw JSON records that arrived at the given time.
type recordSink interface {
	Append(arrival time.Time, records [][]byte) error
	Close()
}
```

`dayWriter` already satisfies it. Add a `duckdbSink` alongside it, chosen with a
new flag:

```sh
dev-ingestor sunvolt --duckdb ../../sunvolt-2026-10-22-v2.duckdb --since 2026-10-22
```

Without `--duckdb`, behaviour is unchanged. With it:

- Only the `sunvolt` source is allowed. `bcedge` and `all` are rejected, since
  bcedge records don't belong in `inverter_data`.
- Day files are not written, and `--keep-days` doesn't apply.
- `--follow-kinesis` works as before. Each record goes through the same sink.

### Mapping a record to a row

For each record, `duckdbSink.Append`:

1. Parses only the fields it needs: the battery ID and the measurement
   timestamp (see open question 1). It doesn't parse the rest of the record.
2. Upserts into `inverter_data`, using the same statement as sunvoltarchiver so
   the two tools store payloads the same way:

   ```sql
   INSERT INTO inverter_data (battery_id, date_measured, payload)
   VALUES (?, ?, ?::JSON::VARIANT)
   ON CONFLICT (battery_id, date_measured) DO UPDATE SET payload = excluded.payload
   ```

   The upsert makes reruns and the S3/Kinesis overlap idempotent, matching how
   ingest-replay treats the day files today.
3. Skips, logs and counts any record that has no battery ID or timestamp, or
   that isn't valid JSON. This matches how `copyObject` keeps going past a
   malformed record.

All records from one S3 object are written in one transaction, together with
the S3 progress record (below). An object is either fully loaded and marked
done, or not at all.

### Battery IDs that aren't in `system`

`inverter_data` has no foreign key to `system`, so rows for unknown battery IDs
insert without errors. The ingestor must not look up `system` before inserting,
and must not drop records whose battery isn't there.

To keep unknown batteries visible, the sink also adds a placeholder `system` row
for each battery ID it hasn't seen, in the same transaction:

```sql
INSERT INTO system (battery_id) VALUES (?) ON CONFLICT (battery_id) DO NOTHING
```

`DO NOTHING` never overwrites a real row. A placeholder has `NULL`
`date_created` and `name`. The next `make update-systems` fills in any battery
the API knows about, because sunvoltarchiver's upsert sets both columns.
Batteries the API doesn't list keep `NULL`s, which makes them easy to find:

```sql
SELECT battery_id FROM system WHERE date_created IS NULL;
```

Each run logs the number of new placeholder rows. The sink keeps an in-memory
set of battery IDs it has already handled, so each ID is upserted once per run,
not once per record.

`ingest_progress` is not touched. It is sunvoltarchiver's cursor for the ARIES
API, and S3 data shouldn't move it.

### S3 progress

Today, `.state.json` in the day-file directory records which S3 keys have been
copied. Keys older than `--keep-days` are pruned, which is fine for day files
that are deleted at the same age. For the database, record progress in the
database itself, so it is committed in the same transaction as the rows:

```sql
CREATE TABLE IF NOT EXISTS s3_ingest_progress (
    s3_key      TEXT        NOT NULL PRIMARY KEY,
    arrival     TIMESTAMPTZ NOT NULL,
    records     INTEGER     NOT NULL,
    ingested_at TIMESTAMPTZ NOT NULL
);
```

`state.Done(key)` and `state.MarkDone(...)` become an interface, with the
existing JSON file as one implementation and this table as the other. Keys are
never pruned from the table: it stays small (one row per Firehose object), and
it records what was loaded.

When `--duckdb` is given without `--since`, the default becomes the newest
`arrival` in `s3_ingest_progress`, minus one hour. The current default, the
Timescale backup time, doesn't apply to DuckDB. On an empty table, the
catch-up starts from the beginning of the archive, so the first run loads
everything and later runs pick up where the last one stopped. This is what
`make ingest-sunvolt` relies on.

### Concurrency and DuckDB constraints

- **One writer.** DuckDB locks the file exclusively. dev-ingestor with
  `--duckdb`, sunvoltarchiver and `make update-systems` can't run at the same
  time against the same file. A long `--follow-kinesis` run holds the lock
  until it's stopped. The open error should say so instead of just failing.
- **Fetching in parallel, writing in sequence.** S3 objects are still fetched
  `--parallel` at a time. Writes go through one connection
  (`db.SetMaxOpenConns(1)`) behind a mutex, as `dayWriter` already does.
- **Memory.** Set `memory_limit` (for example `4GB`) and a `temp_directory` on
  a real disk when opening the database. The migration showed that DuckDB's
  default of 80% of RAM can bring down the machine.
- **Batch size.** A Firehose object holds up to a few MB of records. One
  prepared upsert per record inside the object's transaction is simple and
  should be fast enough. If it isn't, load each object into a temp table
  through the DuckDB Appender, then run one `INSERT … SELECT … ON CONFLICT`.

### Dependencies

Add `github.com/duckdb/duckdb-go/v2` v2.20001.0 to `tools/dev-ingestor/go.mod`,
the same version as sunvoltarchiver. This makes dev-ingestor a cgo build, which
it isn't today. Check that this is fine wherever it's built and run (devboxes,
CI).

The table DDL (`inverter_data`, `system`) should match sunvoltarchiver's
exactly. Either copy it with a comment pointing at
`tools/sunvoltarchiver/main.go`, or move it into a small shared package that
both tools import.

## Tests

Use the existing fake S3 client with an in-memory DuckDB (`OpenDB(ctx, "")`):

- Records load into `inverter_data`, and `payload` reads back as the original
  JSON (`payload::JSON::VARCHAR`).
- A battery ID missing from `system` still gets its rows, plus one placeholder
  `system` row. An existing `system` row is left unchanged.
- Loading the same object twice, or overlapping S3 and Kinesis records, leaves
  one row per `(battery_id, date_measured)`.
- A record with no battery ID or timestamp is skipped and counted, and the
  rest of the object still loads.
- After a failure partway through an object, nothing from that object is
  committed and its key is not marked done.
- `--duckdb` with `bcedge` or `all` is rejected.

## Open questions

1. **Record format (resolved).** Records come from two sources, and their
   timestamp field differs:

   | Source | Where it's stored | Battery ID | Measurement time |
   |---|---|---|---|
   | Sunvolt ARIES API (`api/inverterData`), loaded by sunvoltarchiver | the existing `inverter_data` rows, up to 2026-10-22 | `BatteryId` | `DateMeasured`, sub-second (`2026-10-14T22:00:30.2425589+00:00`) |
   | Kinesis `sunvolt-direct-ingest`, backed up by Firehose to `sunvolt-direct/` in S3 | loaded by dev-ingestor | `BatteryId` | `Date`, whole seconds (`2026-12-07T00:59:33Z`) |

   The sink uses `DateMeasured` when it's present, and `Date` otherwise. The
   stream records also have `ReceivedDate`, which is when Sunvolt received the
   reading, not when it was measured. A sample object from 2026-12-07 00:00 UTC
   had 67 records, all with the same 63 fields.

2. **Same table?** The shapes differ (see the table above). Besides the
   timestamp field, the API has about 120 fields and the stream 63, for
   example `CurrentMode` versus `InverterMode` and `InterconnectionState`
   versus a list in `InterconnectionStates`. In one table, `payload` holds
   both shapes, and queries need things like
   `coalesce(payload.DateMeasured, payload.Date)`. The alternative is a
   separate table with the same columns, for example `inverter_stream_data`.
   Decide this before loading the whole archive.
3. **Near-duplicates (resolved).** API timestamps are sub-second and stream
   timestamps are whole seconds, so the same reading from both sources would
   get two rows instead of colliding on the primary key. The periods do
   overlap: the S3 archive starts on 2026-10-22 around 04:00 UTC, and the API
   data runs to between 07:15 and 13:04 UTC that day, depending on the
   battery.

   The sink skips any stream record that isn't more than one second after
   that battery's last API reading (`max(date_measured)` over rows whose
   payload has `DateMeasured`). The one second allows for the stream rounding
   a timestamp up. A first version cut off at sunvoltarchiver's
   `ingest_progress.completed_through` instead. That's where its last request
   window ended, a median of 92 seconds after the last reading, so it skipped
   about three real readings per battery. The objects loaded by that version
   were reprocessed.

   Once stream data takes over, run sunvoltarchiver only with
   `-systems-only`. Fetching more API inverter data would create the same
   near-duplicates the other way round.
4. **Day files as well?** Should `--duckdb` also write the day files, so that
   ingest-replay keeps working from the same run? The sink interface makes a
   "tee" sink easy if so.
