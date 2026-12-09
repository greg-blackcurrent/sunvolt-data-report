# Sunvolt Data Report

An investigation into our sunvolt data to understand the types of data problems we have.

With a goal of producing a report to describe these problems and their prevalence in the dataset.

With a further goal of making our new data model able to handle as many of these issues automatically as possible.

This will allow us to reduce the amount of time the dev team spends fixing data issues.

## Data

`s3://sunvolt-archive-ju8iphxzh6kf9tdg/sunvolt-2026-12-08.duckdb` ([S3 console](https://ap-southeast-2.console.aws.amazon.com/s3/object/sunvolt-archive-ju8iphxzh6kf9tdg?region=ap-southeast-2&prefix=sunvolt-2026-12-08.duckdb))

## Reports

- [Data outages and reporting intervals by system](https://claude.ai/artifact/48VJ2tGDWZ7LNRtW5Ye7FM): outages, availability and reporting-interval history for each system in the 2026-12-08 archive.
- [Energy counter anomalies across the fleet](https://claude.ai/artifact/SwncGGh7J5MFnHguk2jMNH): Modbus zero/max blips, rate blips, resets, jumps and sustained over-limit runs in every system's energy counters. See [the plan](docs/energy-counter-anomalies-plan.md) and `tools/counter-anomalies/`.
- [Two-inverter site counters](https://claude.ai/artifact/XaNDyMKtSABj98s5erb1EK): per-unit cleaning, a combined counter and unit dropouts for the five sites with -1/-2 units and a pseudo-total. Tables in `sunvolt-sites.duckdb`.
- [Pouarua-Farm-E energy counter anomalies](https://claude.ai/artifact/SmcrjKxWxJ5gJm1cdgyEbt): the first single-site version (earlier detection rules).

