# Energy counter anomalies: plan

Goal: a timeline chart, like the fleet timeline in the
[outages report](https://claude.ai/artifact/48VJ2tGDWZ7LNRtW5Ye7FM), that shows where the Sunvolt energy
accumulators misbehave. Start with one site, Pouarua-Farm-E
(`723cd6bb-648a-46b7-9f81-e45f01e69e20`), then extend to the fleet.

## Fields

The accumulators the portal ingests into `series_raw`
(`BCPortal.Lambda.Energy.Sunvolt.Ingest/SeriesIngestor/SunvoltSeriesIngestor.cs`). `AccumulatedLoad`
(`consume_kwh`) is left out because it's calculated from the other terms.

| Payload field | Tag |
|---|---|
| `TotalAccumulatedSolar` | `pv_kwh` |
| `AccumulatedLifetimeCharge` | `charge_kwh` |
| `AccumulatedLifetimeDischarge` | `discharge_kwh` |
| `TotalAccumulativePowerFromGrid` | `import_kwh` |
| `TotalAccumulativePowerToGrid` | `export_kwh` |

## Anomaly classes

1. **Modbus blips: zero.** The value is exactly `0`. The ingestor drops these today.
2. **Modbus blips: 64-bit max.** The value is above `1.8e17`. The ingestor drops these today.
3. **Rate blips.** The counter moves faster than the inverter can, then returns to the previous level. These come in levels, based on how long the bad value lasts:
   - single reading
   - short (a few readings, under about 1 hour)
   - long (hours to days)
4. **Permanent drop (reset).** The counter falls and never returns to the earlier level. Causes include a meter
   replacement or a firmware reset.
5. **Permanent jump.** The counter rises faster than the rated limit and stays there. This might be a meter swap
   to a unit with a higher starting value, or catching up after an outage.
6. **Sustained above limit.** Three or more jumps less than an hour apart. That is the counter genuinely moving
   faster than the limit (high output, or a rating above what we assumed), not a fault.

## Detection

For each system and field, in time order:

1. Mark classes 1 and 2, and drop those values from the series used for the steps below.
2. Compute the step from the last trusted value: `dv` (kWh), and `dt` (h) measured from when that value
   **first appeared**. Counters often hold a value for a few readings and then catch up, so measuring from the
   previous reading turns normal catch-up steps into false rate flags.
3. Flag a step as **implausible** when `dv > rate_limit * max(dt, 5 min) + slack` or `dv < -slack`.
   - The **5 minute minimum window** is needed because reading timestamps jitter against when the counter
     actually updates. Over one 30 s step, normal output can look like twice the rating.
   - The **slack** is 0.25 kWh, or the counter's own resolution if larger (the 5th percentile of its positive
     steps, snapped to a power of ten). FLO's counters move in steps of up to 1 kWh.
4. Look up to 7 days ahead for the first reading that is plausible from the trusted value *and* moves back
   from the bad value (down after a rise, up after a fall). Paired steps make a **blip**, and its length (readings and time) sets its level. An unpaired
   fall is a **reset**, and an unpaired rise is a **jump**.
5. Write out one event row per anomaly: `system, field, class, start, end, readings, magnitude_kwh`.

## Chart

- One lane per field (5 lanes) for the single site. For the fleet version, one lane per system, with a field
  filter.
- The lane background shows data coverage, in muted grey.
- Event marks:
  - zero and 64-bit max blips: thin ticks in two colours
  - rate blips: one colour ramp for single, short and long, with long blips drawn as spans
  - resets and jumps: a full-height marker with the step size in the tooltip
- Hover shows the values before, during and after the event. Click opens a small line chart of the raw counter
  around the event, so you can check what the detector found.
- Below the chart: an event table you can sort and filter by field and class.

## Status

- Single site done: [Pouarua-Farm-E energy counter anomalies](https://claude.ai/artifact/SmcrjKxWxJ5gJm1cdgyEbt)
  (before the 5 minute window, resolution slack and sustained merge were added).
- Fleet done: [Energy counter anomalies across the fleet](https://claude.ai/artifact/SwncGGh7J5MFnHguk2jMNH).
  Code in `tools/counter-anomalies/`.

## Fleet results (2026-12-08 archive)

| Class | Events |
|---|---|
| Zero runs | 10,393 on 58 systems (84% on Fairbank-Farms, Pouarua-Farm-E, Pouarua-Farm-D, FLO, CB-Farms) |
| 1.8e17+ runs | 20 on 4 systems |
| Rate blips | 2,932 (1,351 single, 1,239 short, 342 long) |
| Resets | 112 on 37 systems (Fairbank-Farms 20, MacHops 12, Gavins-Goats 11) |
| Jumps | 224 |
| Sustained above limit | 202, 171 of them on Gavins-Goats (probably a 200 kW unit) |

Patterns the new data model needs to handle:

- PV, charge and discharge zero out on the same reading: a whole Modbus block read fails.
- Site totals briefly report only one unit (Kaiwaiwai-Farms: 376 dips to about half).
- Counters that flip between two unrelated values (Gubb-Farm import and export, March 2026).
- Single-reading spikes of thousands of kWh (Pouarua-Farm-E export, September 2026).
- Permanent resets that need stitching, sometimes on several counters at once (Fairbank-Farms).

## Early observations (Pouarua-Farm-E)

- 464k readings, Dec 2025 to Dec 2026.
- About 84k zero readings each for `pv`, `charge` and `discharge`, almost all one run at commissioning, before
  the counters first counted. The detector reports these as *not counting yet*, not as blips.
- Excluding that run, there are about 1,500 zero runs. PV, charge and discharge zero out together (99% start on
  the same reading), which points to a whole Modbus block read failing.
- The September 2026 `export` peak (25,359 kWh) is 10 single-reading spikes of +6,000 to +8,700 kWh, each
  followed by a return to normal.
- Since late October 2026 (S3 feed), import and export show 25 dips that always last exactly 3 readings.
- One permanent reset: discharge fell from 56.1 to 8.6 kWh on 2026-01-16, during commissioning.
- At 100/200 kW, PV had 20 midday steps of 118–180 kW. None are flagged at 144/288 kW, which suggests this is a
  200 kW unit.

## Decisions

- **Rate limit:** two levels. Inverters are 100 or 200 kW, and PV arrays are oversized 1.44×, so PV can reach
  144 or 288 kW. A step above the higher limit (200 kW, or 288 kW for PV) is *definite*. A step between the two
  limits is *suspect*, since we don't know which rating a unit has. A fall of more than the slack is always
  definite.
- **Fields:** the rate limit applies to all five, including import.
- **Blip levels:** single reading; short (2+ readings, back within 1 hour); long (back after more than 1 hour).
- **Output:** a new artifact page for the single site, linked from the readme.
- **Site totals:** Kaiwaiwai-Farms, Martinborough-P-and-K, NZGB-Hastings, Trinity Holdings Ltd and VN_KM-Thomas
  report the total of two inverters (their PV equals the sum of their -1/-2 units), so their limits are doubled.
  Gavins-Goats is *not* a total: its PV matches each of its units.
