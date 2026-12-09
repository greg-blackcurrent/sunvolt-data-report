# Counter anomalies

Detects anomalies in the Sunvolt lifetime energy counters. The rules are in
[docs/energy-counter-anomalies-plan.md](../../docs/energy-counter-anomalies-plan.md).

- `detect.js`: the detector for one system.
- `run.js`: runs it over every system and writes one JSON file for the report page.

## Run

From the repo root, with DuckDB 2 and Node:

```sh
OUT=/tmp/counter-anomalies && mkdir -p $OUT

# 1. Export the five counters, partitioned by system (about 1 GB of CSV).
duckdb -c "
SET memory_limit='8GB';
ATTACH 'sunvolt-2026-12-08.duckdb' AS src (READ_ONLY);
COPY (SELECT battery_id, epoch_ms(date_measured) t,
  payload.TotalAccumulatedSolar::DOUBLE, payload.AccumulatedLifetimeCharge::DOUBLE,
  payload.AccumulatedLifetimeDischarge::DOUBLE, payload.TotalAccumulativePowerFromGrid::DOUBLE,
  payload.TotalAccumulativePowerToGrid::DOUBLE
  FROM src.inverter_data) TO '$OUT/parts' (FORMAT csv, HEADER false, PARTITION_BY (battery_id));
COPY (SELECT battery_id, name, strftime(date_created AT TIME ZONE 'UTC', '%Y-%m-%dT%H:%M:%SZ') date_created
  FROM src.system) TO '$OUT/systems.json' (FORMAT json, ARRAY true);"

# 2. Detect (about 30 s).
node --max-old-space-size=8000 tools/counter-anomalies/run.js $OUT/parts $OUT/systems.json $OUT/fleet.json
```

`fleet.json` is the data embedded in the fleet report page.
