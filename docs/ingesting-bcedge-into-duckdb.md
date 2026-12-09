# Ingesting bcedge telemetry into DuckDB

Status: implemented in `tools/dev-ingestor` (`bcedgesink.go`, with the code
shared with the Sunvolt sink in `duckdbstore.go`, and tests in
`bcedgesink_test.go`). Record format checked against one hour of the archive
(2026-12-08 00:00–01:00 UTC; see "Sample" below). Loading that hour through
the sink gave 2,285 rows from 2,286 records, the difference being the MQTT
redelivery. Every message had its own time.

```sh
make ingest-bcedge            # into bcedge.duckdb; BCEDGE_DB=… to change
```

### Performance

The first version stored each S3 object in its own transaction, with bound
`INSERT` statements, and ran at about 50 objects/s (about 1,500 rows/s on
the early archive). Each statement had a fixed cost of about 10 ms, plus over
100 µs a row, and early objects hold only about 30 records. Now:

- The catch-up fetches objects `-parallel` at a time, and one writer stores
  whatever has been fetched since its last write (up to 500 objects or 50,000
  records) in one `StoreObjects` call and one transaction.
- The bcedge sink appends rows with the DuckDB Appender to a temp table,
  `bcedge_staging`, then moves them into `bcedge_telemetry` with one upsert.
- `s3_ingest_progress` rows for a batch go in one statement, and the loaded
  keys are read into memory at open, so `Done` needs no query.
- The Sunvolt sink gets the batching (one transaction, and rows from all the
  objects in shared upserts), but not the Appender.

Measured against a local file with a fake S3: about 1,700 objects/s (52,000
rows/s) with 30 records an object, and 128,000 rows/s with 600. Against real
S3, fetching is now likely to be the limit.

On a repeated `(mqtt_path, time)`, the copy with the latest `received_time`
wins, both within a batch and in the upsert
(`… DO UPDATE … WHERE excluded.received_time >= bcedge_telemetry.received_time`).
Objects are fetched in parallel, so the order they're stored in says nothing.

Two details turned up while building it:

- VARIANT stores object keys sorted, so `payload::JSON` reads back with the
  keys in a different order from the message. Values are unchanged.
- Times are truncated to microseconds before deduplicating within a batch.
  Otherwise, two times differing only in nanoseconds would be two keys in Go
  but one row in the table, and the batch upsert would fail.

## Goal

Let `tools/dev-ingestor` load bcedge telemetry from its S3 Firehose archive
(and, with `--follow-kinesis`, the `bcedge` Kinesis stream) into a DuckDB
database, the same way `--duckdb` already does for Sunvolt (see
[updating-dev-ingestor-for-duckdb.md](updating-dev-ingestor-for-duckdb.md)).

```sh
cd tools/dev-ingestor
go run . bcedge --duckdb ../../bcedge.duckdb --since 2026-12-01
```

## Where things are today

- dev-ingestor already fetches bcedge: the bucket is found by name
  (`bcedge-firehose-telemetry-`), keys are Firehose's default
  `yyyy/MM/dd/HH/bcedge-telemetry-s3-delivery-…` at the bucket root, and the
  buffer is 15 minutes (`source.go`). Without `--duckdb` it writes day files.
- `--duckdb` is rejected for `bcedge` and `all` (`main.go`,
  `TestDuckDBOnlyForSunvolt`). The only sink, `duckdbSink`, is Sunvolt
  specific: it creates `inverter_data` and `system`, and reads `BatteryId` and
  `Date`/`DateMeasured`.
- Records come from the AWS IoT rule in
  `Infrastructure/compositions/platform/modules/iot-core/main.tf`:

  ```sql
  SELECT * AS msg, topic() AS topic, timestamp() AS ruleProcessedTime
  FROM 'bcedgeapp/pub/#'
  ```

  The same rule feeds both Firehose (S3) and the Kinesis stream, so both
  paths deliver the same shape:

  ```json
  {"msg": {...}, "topic": "bcedgeapp/pub/bcedge-dignam/telemetry", "ruleProcessedTime": 1765238400123}
  ```

  `ruleProcessedTime` is when IoT Core processed the message, in Unix
  milliseconds. The C# `BcedgeSeriesIngestor` parses the topic the same way
  this plan does, and reads a device-side `msg.time` from `series-values`
  messages.

## Decisions

- **Separate database file.** bcedge data goes in its own file (for example
  `bcedge.duckdb`), not in the Sunvolt archive. That keeps sunvoltarchiver and
  `make update-systems` from contending for the Sunvolt file's lock, and keeps
  the Sunvolt-only tables out of it. `all --duckdb` stays rejected, because one
  file can't hold both.
- **All topics.** Everything under `bcedgeapp/pub/#` is loaded (telemetry,
  series-values, alarms and the rest). Queries filter on `topic`.
- **Two time columns.** `time` is the device's `msg.time` when present.
  `received_time` is `ruleProcessedTime`.
- **Primary key `(mqtt_path, time)`**, upserted like `inverter_data`, so
  reruns and the S3/Kinesis overlap are idempotent.

## Table

```sql
CREATE TABLE IF NOT EXISTS bcedge_telemetry (
    time          TIMESTAMPTZ NOT NULL,  -- msg.time, else ruleProcessedTime
    received_time TIMESTAMPTZ NOT NULL,  -- ruleProcessedTime (IoT Core, ms)
    device        TEXT        NOT NULL,  -- bcedge-dignam
    topic         TEXT        NOT NULL,  -- telemetry
    mqtt_path     TEXT        NOT NULL,  -- pub/bcedge-dignam/telemetry
    payload       VARIANT,               -- msg
    PRIMARY KEY (mqtt_path, time)
);
```

`s3_ingest_progress` is created in the same file, with the same DDL as the
Sunvolt sink, and is used in the same way.

### Mapping a record to a row

For each record:

1. Parse `topic`, `ruleProcessedTime` and `msg.time` only. `msg` itself is
   kept as raw JSON and is not parsed further.
2. `mqtt_path` is `topic` with the `bcedgeapp/` prefix removed:
   `bcedgeapp/pub/bcedge-dignam/telemetry` → `pub/bcedge-dignam/telemetry`.
   Splitting it on `/` gives `pub`, the device, and then the topic. `device`
   is the second segment. `topic` is everything after the device, joined with
   `/`, so a deeper path such as `pub/<device>/a/b` keeps `a/b`.
3. `time` is `msg.time` if it parses as an RFC 3339 timestamp, otherwise
   `received_time`. `dvcmetrics` spells it `Time`. Go's JSON decoding matches
   field names case-insensitively, so a `json:"time"` field reads both. The
   fallback means a payload with no time still gets a row and a non-null key.
   The sink counts and logs how many records fell back, by topic. In the
   sample, none did.

   Devices send nanosecond times (`2026-12-08T00:47:00.000591028Z`), and
   `TIMESTAMPTZ` keeps microseconds. The truncation is harmless: messages on
   one path are a minute or more apart.
4. `payload` is `msg`, stored with `?::JSON::VARIANT` like `inverter_data`.
5. Upsert in batches of `upsertBatchSize`:

   ```sql
   INSERT INTO bcedge_telemetry (time, received_time, device, topic, mqtt_path, payload)
   VALUES (?, ?, ?, ?, ?, ?::JSON::VARIANT), ...
   ON CONFLICT (mqtt_path, time) DO UPDATE SET
       received_time = excluded.received_time, payload = excluded.payload
   ```

   As in the Sunvolt sink, a key repeated within one batch keeps its last
   record, because one statement can't update the same row twice.
6. Skip, count and log a record that isn't JSON, has no `topic`, has a
   `topic` that doesn't match `bcedgeapp/pub/<device>/<topic…>`, or has no
   `ruleProcessedTime`.

A whole S3 object with records but no readable ones fails instead of being
marked done, as the Sunvolt sink does. That way a format change stops the
catch-up rather than silently loading nothing.

## Code changes

### Split the sink

`duckdbSink` today holds two kinds of code. One part is generic: opening the
file, the lock error message, `memory_limit`, `s3_ingest_progress`, `Done`,
`NewestArrival`, `DeleteOlderThan`, the transaction around an object. The
other part is Sunvolt-specific: the tables, the record key, API coverage and
placeholder `system` rows.

- Move the generic part into a `duckdbStore` (`openDuckDB`, `Done`,
  `NewestArrival`, `DeleteOlderThan`, `Close`, and a helper that runs one
  object's rows and its progress row in one transaction).
- Keep the Sunvolt logic as `sunvoltSink` on top of it, with its behaviour and
  tests unchanged (`duckdbsink.go` is now `sunvoltsink.go`).
- Add `bcedgeSink` on top of it, in `bcedgesink.go`.

`runSource` takes a `*duckdbSink` today. Change it to an interface:

```go
// dbSink is a database that S3 catch-up and Kinesis both load into.
type dbSink interface {
	recordSink
	catchUpTarget
	NewestArrival(ctx context.Context) (time.Time, error)
	Close() error
}
```

### Choosing the sink

Add an `openSink` field to `source` (or a switch on `src.name`) that returns
the right `dbSink` for `--duckdb`. In `run`:

- Allow `--duckdb` with exactly one source, `sunvolt` or `bcedge`. Reject
  `all` with a message saying each source needs its own database.
- Update the `--duckdb` flag help, which says "sunvolt records … inverter_data".

### Guarding against the wrong file

Pointing `bcedge --duckdb` at the Sunvolt archive by mistake would add
bcedge tables to it, and an `s3_ingest_progress` holding two buckets' keys
would give the wrong default `--since`. On open:

- `bcedgeSink` refuses a file that has an `inverter_data` table.
- `sunvoltSink` refuses a file that has a `bcedge_telemetry` table.

### Defaults and Kinesis

Nothing new is needed:

- Without `--since`, the start is the newest `arrival` in
  `s3_ingest_progress` minus one hour, or the whole archive on a new file.
- The Kinesis checkpoint is `<db>.kinesis-checkpoint.json`, which is
  per-source because the files are separate.
- Kinesis records go through `Append`, and the S3/Kinesis overlap is absorbed
  by the upsert.

### Makefile

Add a target next to `ingest-sunvolt`:

```make
BCEDGE_DB ?= bcedge.duckdb

.PHONY: ingest-bcedge
ingest-bcedge: ## Load the bcedge S3 archive into bcedge_telemetry (needs AWS credentials)
	cd tools/dev-ingestor && go run . bcedge -duckdb $(CURDIR)/$(BCEDGE_DB) -parallel 32
```

### Sizing

bcedge is small. The sample hour had 4 objects (one per 15-minute buffer) and
2,286 records, 0.8 MB in all, from 22 devices. That's about 55,000 rows a day.
The Firehose would flush early at 50 MB, but at this rate it never gets near
that, so `-parallel 32` is fine.

## Tests

Use an in-memory database and the existing fake S3 client:

- A record loads with the expected `time`, `received_time`, `device`,
  `topic` and `mqtt_path`, and `payload::JSON::VARCHAR` reads back as `msg`.
- A message without `msg.time` uses `ruleProcessedTime` for `time`.
- A multi-segment topic (`bcedgeapp/pub/dev/a/b`) gives `topic = 'a/b'`.
- Loading the same object twice, or the same record from S3 and Kinesis,
  leaves one row.
- Records with a bad topic, no `ruleProcessedTime`, or invalid JSON are
  skipped, and the rest of the object loads. An object with none readable
  fails and isn't marked done.
- A failure partway through an object commits nothing from it.
- `bcedge --duckdb` opens a new file. `all --duckdb` is rejected.
  `TestDuckDBOnlyForSunvolt` is replaced by these tests.
- `bcedge --duckdb` on a file with `inverter_data`, and `sunvolt --duckdb`
  on a file with `bcedge_telemetry`, are refused.

## Sample

One hour of the archive, 2026-12-08 00:00–01:00 UTC, fetched with:

```sh
go run . bcedge --since 2026-12-08T00:00 --until 2026-12-08T00:59 --dir <tmp>
```

Every record had exactly `msg`, `topic` and `ruleProcessedTime`, and every
topic matched `bcedgeapp/pub/<device>/<topic>`, with a single topic segment:

| Topic | Messages | Device time | Payload fields |
|---|---|---|---|
| `telemetry` | 1,140 | `time` | `pv`, `consumed`, `imported`, `exported`, `charged`, `discharged`, `stateOfCharge`, `current1-3`, `voltage1-3` |
| `alarm` | 720 | `time` | `alarms` (often `null`) |
| `dvcmetrics` | 126 | `Time` | `HostMetrics`, `ProcessMetrics` |
| `test-data` | 120 | `time` | same as `telemetry` |
| `cellular` | 120 | `time` | `online`, `rsrp`, `rsrq` |
| `series-values` | 60 | `time` | `values` (per-device, per-tag readings, each with its own `time`) |

The topic is `alarm`, not `alarms`. Every payload was a JSON object, so there
were no base64 payloads.

There was one repeated `(mqtt_path, time)` pair:
`pub/bcedge-rumball-battery/telemetry` at `00:48:00.000489306Z`. It arrived
twice, 20 s apart, with identical payloads, which looks like an MQTT QoS 1
redelivery. The primary key collapses it into one row, as intended.

## Open questions

1. **Indexes.** DuckDB's zonemaps make time-range scans cheap as long as rows
   arrive roughly in time order, which they do here. If per-device queries
   turn out slow, consider `ORDER BY device, time` in a periodic rewrite
   rather than more indexes.
2. **`test-data`.** Some devices publish on `test-data` with the same fields
   as `telemetry`. It's loaded like any other topic. Should it be excluded, or
   is it worth keeping?

Resolved by the sample:

- `msg.time` is on every topic, spelled `Time` on `dvcmetrics`, so `time`
  is the device's time, not the arrival time.
- `(mqtt_path, time)` is unique apart from redeliveries with the same payload,
  so `received_time` doesn't need to be in the key.
- No non-JSON payloads were seen. The plan still handles them (see step 6
  of the mapping).
