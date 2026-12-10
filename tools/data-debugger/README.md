# Data debugger

A local web tool for finding discrepancies in the Sunvolt energy counters, one system and one day at a time. It
plots a counter as power (kW) or energy (kWh), marks bad readings, compares the counter against the inverter's
instantaneous power, and lists detected anomalies. See [data-debugger-plan.md](data-debugger-plan.md).

## Run

From the repo root, with Go, Node and `sunvolt-2026-12-08.duckdb`:

```sh
make debugger-precompute   # builds sunvolt-2026-12-08-debugger.duckdb (system_rating, anomaly, sync_window)
make debugger-clean        # builds sunvolt-2026-12-08-clean.duckdb (the cleaned counters), applying reviews
make debugger              # builds the web UI, then serves http://localhost:8080
```

Use `DB=<archive>.duckdb` with either target to use another archive.

The server copies the sidecar tables into memory and reloads them when the file changes, so precompute can
run while it is serving. It attaches the cleaned dataset read-only and re-attaches it after a clean run.
Confirm and Reject on a stitch write `counter_review` in the cleaned dataset; the next `make debugger-clean`
applies them. See [docs/clean-dataset-plan.md](../../docs/clean-dataset-plan.md).

## Develop

```sh
cd tools/data-debugger && go run . serve -src ../../sunvolt-2026-12-08.duckdb -db ../../sunvolt-2026-12-08-debugger.duckdb \
  -clean ../../sunvolt-2026-12-08-clean.duckdb
cd tools/data-debugger/web && npm run dev    # Vite on http://localhost:5173, proxying /api to :8080
```

`go build` embeds `web/dist`, so build the web UI first (`make debugger-web`).

## Layout

- `main.go`: the `precompute`, `clean` and `serve` subcommands.
- `metrics.go`: the five counters, the instantaneous power each is compared against, and its limit.
- `server.go`: the HTTP API (`/api/systems`, `/api/days`, `/api/series`, `/api/anomalies`, `/api/metrics`).
- `precompute.go`, `detect/`: system ratings, the counter anomaly detector and out-of-sync detection.
- `clean.go`, `clean/`: the cleaned counter dataset (flags, filling, stitching, reviews).
- `server_clean.go`: cleaned values in `/api/series`, `/api/stitches` (one system, or all without `system`) and
  `POST /api/review`.
- `sql/system_rating.sql`: infers each system's inverter rating and power limits.
- `web/`: the React UI. `src/series.ts` computes power, bad-reading flags and the virtual accumulator.

## URL

The view is kept in the URL, so it can be shared:
`http://localhost:8080/?system=Pouarua-Farm-E&day=2026-09-11&metric=export&view=power&mode=changes`.
Add `tab=fleet` to open the list of every system's stitches.
