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
- At least 5× the file size in free disk (about 80 GB for the 16 GB file): the
  original (16 GB), the new file (16 GB or more), and the spill folder, which
  reached 36 GB during the type change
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
-- Spill to a folder in the project dir. It must be on a real disk: if it were
-- under a tmpfs /tmp, spilled data would still use RAM.
SET temp_directory = 'duckdb_tmp';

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

With the 8 GB cap, expect this to take 20 minutes or more for the 16 GB file.
Most of the time goes on the `ALTER` and the final `CHECKPOINT`. DuckDB shows
no progress for these steps. You can see it working by watching the new file
and `duckdb_tmp` grow.

The new file won't be smaller than the original, even if `VARIANT` stores the
data more compactly. The `ALTER` writes the new column before freeing the old
text blocks, and DuckDB keeps freed blocks as free space in the file rather
than shrinking it. To check, run `FROM pragma_database_size();` and compare
`used_blocks` with `free_blocks`. For a compact file, `COPY FROM DATABASE` the
result into another new file.

When the run has finished, delete the spill folder: `rm -rf duckdb_tmp`.

## 2b. Compact

The converted file is about the same size as the original (16 GB), but most of
it is free space left by the old text column. On the 2026-10-22 file,
`pragma_database_size()` reported 8,825 used and 57,023 free blocks (256 KiB
each), so only about 2.2 GB of the 16 GB was data.

DuckDB has no `VACUUM` that shrinks a file. To reclaim the space, copy the
database into another new file. Run this in a fresh `duckdb` session, with the
same `systemd-run` wrapper and `SET` lines as step 2:

```sql
ATTACH 'sunvolt-2026-10-22-v2.duckdb'         AS src (READ_ONLY);
ATTACH 'sunvolt-2026-10-22-v2-compact.duckdb' AS dst;
COPY FROM DATABASE src TO dst;
CHECKPOINT dst;
```

This is much lighter than step 2: there's no `ALTER`, so nothing is rewritten
in place. Run the step 3 checks against the compact file (attach it as `new`),
then swap the files:

```sh
mv sunvolt-2026-10-22-v2.duckdb         sunvolt-2026-10-22-v2-uncompacted.duckdb
mv sunvolt-2026-10-22-v2-compact.duckdb sunvolt-2026-10-22-v2.duckdb
```

Delete `sunvolt-2026-10-22-v2-uncompacted.duckdb` once you're happy with the
compact file.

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

-- Spot-check that payload fields can be read directly. Field names are
-- case-sensitive and the payload uses PascalCase: payload.dateMeasured
-- returns NULL, payload.DateMeasured works.
SELECT battery_id, date_measured, payload.DateMeasured, payload.BatteryId
FROM new.inverter_data
LIMIT 5;

-- Expect 0.
SELECT count(*) FROM new.inverter_data WHERE payload IS NULL;
```

Field values come back as `VARIANT`. Cast them to read them as ordinary types,
for example `payload.StateOfCharge::DOUBLE`. `DateMeasured` is stored as a
string, so convert it with `::TIMESTAMPTZ` when you need a timestamp. Object
keys are stored in sorted order, so `payload::JSON` reorders keys compared
with the original text.

## 4. Upload

Upload the converted file under a new key so the original stays in place:

```sh
aws s3 cp sunvolt-2026-10-22-v2.duckdb \
  s3://sunvolt-archive-ju8iphxzh6kf9tdg/sunvolt-2026-10-22-v2.duckdb
```

Delete or replace `sunvolt-2026-10-22.duckdb` in S3 only after every reader of
the archive has moved to DuckDB 2.

## 5. The archiver (`tools/sunvoltarchiver`)

The archiver has already been updated for DuckDB 2. Older builds, which use
the DuckDB 1.4 driver, cannot open the converted file. The changes:

- **Driver:** `github.com/duckdb/duckdb-go/v2` v2.20001.0, pinned in the
  archiver's own `go.mod`.
- **Schema:** `createInverterTableSQL` declares `payload VARIANT`.
- **Insert:** the `inverter_data` insert casts the raw JSON text with
  `?::JSON::VARIANT`. Without the cast, the text would be stored as a single
  VARIANT string rather than as structured JSON.
- **Reading payloads in Go:** the driver returns DuckDB's `JSON` type as a
  `map[string]any`, not a string. To scan into a `string`, cast to `VARCHAR`:

  ```sql
  SELECT date_measured, payload::JSON::VARCHAR FROM inverter_data ...
  ```

- **Flags:** `-db <path>` chooses the database file (default
  `sunvolt.duckdb`). `-systems-only` refreshes the `system` table without
  ingesting inverter data.

To refresh the system table in the converted file, put the Sunvolt credentials
in `tools/sunvoltarchiver/local.env` (copy `local.env.sample`), then from the
project root run:

```sh
make update-systems
```

## Querying `VARIANT` payloads

```sql
-- Field access
SELECT payload.someField FROM inverter_data;

-- Cast a field to a concrete type
SELECT payload.someField::DOUBLE FROM inverter_data;

-- Back to JSON (from Go, add ::VARCHAR to scan it into a string)
SELECT payload::JSON FROM inverter_data;
```
