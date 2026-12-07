# Migrating the Sunvolt archive to DuckDB 2

These steps convert the existing Sunvolt DuckDB file to the DuckDB 2.0 storage
format. They also change `inverter_data.payload` from `TEXT` to `VARIANT`,
DuckDB's binary semi-structured type and its closest equivalent to Postgres
`JSONB`.

Source file: `s3://sunvolt-archive-ju8iphxzh6kf9tdg/sunvolt-2026-10-22.duckdb`

| | Before | After |
|---|---|---|
| Written by | DuckDB v1.4.1 | DuckDB v2.0.1 |
| `inverter_data.payload` | `TEXT` | `VARIANT` |
| Go driver | `github.com/marcboeker/go-duckdb/v2` (deprecated, bundles DuckDB 1.4) | `github.com/duckdb/duckdb-go/v2` v2.20001.0 (bundles DuckDB 2.0.1) |

> **This is a one-way upgrade.** DuckDB 1.x cannot open the converted file,
> and `VARIANT` columns need storage version v1.5.0 or later. Keep the original
> file until everything that reads the archive is on DuckDB 2.

## Prerequisites

- DuckDB CLI v2.0.1 (`duckdb --version`)
- AWS CLI with read and write access to the `sunvolt-archive-ju8iphxzh6kf9tdg` bucket
- At least 3× the file size in free disk (about 50 GB for the 16 GB file): the
  original, the copy, and working space while the column type is rewritten
- Enough free memory for the cap set in step 2 (8 GB) plus some headroom.
  Check with `free -h`.

## 1. Download the original

```sh
aws s3 cp s3://sunvolt-archive-ju8iphxzh6kf9tdg/sunvolt-2026-10-22.duckdb .
```

Make sure no other process has the file open. DuckDB takes an exclusive lock,
and the steps below fail with `Could not set lock on file` if another session
holds it.

## 2. Convert

> **Cap DuckDB's memory.** By default DuckDB allows itself 80% of RAM. On a
> 30 GB machine the copy and type change grew to about 21 GB, and the kernel's
> out-of-memory killer took down DuckDB along with the terminal it ran in.
> The settings below make DuckDB spill to disk instead of growing.

Run `duckdb` (v2.0.1) in the directory that contains the file. As a second
safeguard, run it in its own memory-limited group so that if it overshoots,
only DuckDB is killed:

```sh
systemd-run --user --scope -p MemoryMax=11G -p MemorySwapMax=0 duckdb
```

Then:

```sql
-- Keep DuckDB's memory well below MemoryMax. It spills to temp_directory.
SET memory_limit = '8GB';
SET threads = 4;
SET preserve_insertion_order = false;
SET temp_directory = '/path/with/free/space/duckdb_tmp';

ATTACH 'sunvolt-2026-10-22.duckdb'    AS old (READ_ONLY);
ATTACH 'sunvolt-2026-10-22-v2.duckdb' AS new;

-- Pre-check: any payload that isn't valid JSON makes the type change fail.
-- This should return 0. Otherwise, inspect or fix those rows first.
SELECT count(*) FROM old.inverter_data
WHERE payload IS NOT NULL AND NOT json_valid(payload);

-- Copy every table, with its primary key, into a new file in 2.0 format.
COPY FROM DATABASE old TO new;

-- Convert the payload column in the new file.
ALTER TABLE new.inverter_data
  ALTER payload TYPE VARIANT USING payload::JSON::VARIANT;

CHECKPOINT new;
```

## 3. Verify

With both databases still attached:

```sql
-- Row counts must match for every table.
SELECT 'inverter_data' AS tbl,
       (SELECT count(*) FROM old.inverter_data)   AS old_rows,
       (SELECT count(*) FROM new.inverter_data)   AS new_rows
UNION ALL
SELECT 'system',
       (SELECT count(*) FROM old.system),
       (SELECT count(*) FROM new.system)
UNION ALL
SELECT 'ingest_progress',
       (SELECT count(*) FROM old.ingest_progress),
       (SELECT count(*) FROM new.ingest_progress);

-- The schema should show payload VARIANT and the primary key still in place.
SELECT sql FROM duckdb_tables() WHERE database_name = 'new';

-- Spot-check that payload fields can be read directly.
SELECT battery_id, date_measured, payload.dateMeasured
FROM new.inverter_data
LIMIT 5;
```

## 4. Upload

Upload the converted file under a new key so the original stays in place:

```sh
aws s3 cp sunvolt-2026-10-22-v2.duckdb \
  s3://sunvolt-archive-ju8iphxzh6kf9tdg/sunvolt-2026-10-22-v2.duckdb
```

Delete or replace `sunvolt-2026-10-22.duckdb` in S3 only after every reader of
the archive has moved to DuckDB 2.

## 5. Update the archiver (`tools/sunvoltarchiver`)

Make these changes before the archiver runs against the converted file.
Otherwise it fails when it opens the file.

1. Switch the driver in `main.go`:

   ```go
   _ "github.com/duckdb/duckdb-go/v2"
   ```

   The archiver has no `go.mod` of its own yet. Add one and pin the driver:

   ```sh
   cd tools/sunvoltarchiver
   go mod init <module path>
   go get github.com/duckdb/duckdb-go/v2@v2.20001.0
   go mod tidy
   ```

2. Change the column type in `createInverterTableSQL`:

   ```sql
   payload       VARIANT,
   ```

3. Cast the inserted JSON text in the `inverter_data` insert:

   ```sql
   INSERT INTO inverter_data (battery_id, date_measured, payload)
   VALUES (?, ?, ?::JSON::VARIANT)
   ON CONFLICT (battery_id, date_measured) DO UPDATE SET payload = excluded.payload
   ```

4. Read `payload` as text wherever Go scans it into a `string`, as the test in
   `main_test.go` does:

   ```sql
   SELECT date_measured, payload::JSON FROM inverter_data ...
   ```

   The cast output is normalised JSON, so a test that compares raw strings may
   need to compare parsed JSON instead.

5. Run the tests: `go test ./...`

## Querying `VARIANT` payloads

```sql
-- Field access
SELECT payload.someField FROM inverter_data;

-- Cast a field to a concrete type
SELECT payload.someField::DOUBLE FROM inverter_data;

-- Back to JSON text
SELECT payload::JSON FROM inverter_data;
```
