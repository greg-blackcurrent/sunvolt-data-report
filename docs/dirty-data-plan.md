# Sunvolt Dirty Data Plan

## Claude says: Data quality issues in the Sunvolt data
 
 - Zero values. A counter briefly reads exactly 0, often PV, charge and discharge together on one reading because a whole Modbus block read failed. There are 10,393 runs across 58 systems, mostly Pouarua-Farm-D/E, Fairbank-Farms, FLO and CB-Farms.
 - 64-bit max values. Values of 1.8e17 or more, mean "unread register". There are 20 runs, all in API records.
 - Wrong values from the API. Before 2026-10-22 the API gives values that are simply wrong. Site totals drop to about half (Kaiwaiwai, NZGB), and fixed bogus values appear (Pouarua-Farm-E export at +6,000–7,300 kWh). The median blip is about 2,000 kWh.
 - Old readings resent in the stream. After 2026-10-22, Kinesis records sometimes repeat an earlier real reading. Pouarua-Farm-E has 3-reading dips that repeat a snapshot from about 12 h before.
 - Duplicate and out-of-order records. FLO sends about 4 records per 30 s, and some carry the previous value, so the counter steps back and forth.
 - Pseudo-totals drop a unit. The summing systems (Kaiwaiwai, Martinborough, NZGB) often report one unit's value while both units are reporting. Trinity reports a partial sum while a unit is down.
 - Permanent resets and jumps. There are 112 resets across 37 systems (meter swaps, firmware) and 224 unexplained jumps.
 - Gaps and dropouts. Whole sites go missing for hours. A single inverter can stop producing while still reporting (Trinity Holdings 2: 160 daylight hours).
 - Two record formats. API records have about 120 fields with DateMeasured; stream records have 63 with Date, and field names differ (for example CurrentMode and InverterMode).

 How each can be fixed or deleted
 
 - Delete duplicate records. A record less than half a reporting interval after the previous one, with no counter newer, is dropped whole.
 - Delete invalid values. Values of 0 (after the counter has started), negatives, and 1.8e17+ are removed.
 - Delete blips. Values that jump or fall implausibly and then return (wrong values, resent snapshots, half-sums) are removed. Detection uses the rated kW limit, measured from the last good value over at least 5 minutes.
 - Throw out whole readings. If 2 or more counters on one reading are bad, the reading is treated as bad. That catches failed block reads and resent snapshots.
 - Interpolate short stretches. A deleted stretch of 1 h or less with good values either side is filled linearly. This covers about 88–99% of the cases.
 - Leave long stretches as gaps. Anything over 1 h is null. While it's open, the lifetime total holds at the last good value.
 - Stitch resets. A fall with no return within 24 h gets an offset so the counter carries on. A person confirms each one, and the offset is undone if the counter later comes back. Unexplained jumps are handled the same way, with a negative offset.
 - Accept fast but real rises. Runs of steady fast rises are real output; the fix is to raise that system's rated kW in config.
 - Replace pseudo-totals. Rebuild each two-inverter site as unit 1 + unit 2 on a 1-minute grid. Take import and export from the system that holds the grid meter. Flag minutes when a unit is down or not producing. This is done in sunvolt-sites.duckdb.
 - Keep the raw data. Store raw readings unchanged and write the cleaned series beside them with a flag on each reading, so it can be rebuilt when rules change. The full plan is in docs/energy-counter-cleanup-plan.md.
 - Fix upstream. Ask Sunvolt to stop resending old snapshots and out-of-order records in the stream. Stop using the API's summed pseudo-totals.


## Other notes

The blips don't happen for our bcedge Goodwe integration.


## Plan

 - Do our own multi inverter summing for multi-inverter sites.
 - Gaps: make our plots render these sensibly. i.e. Don't show giant spikes before/after a gap.
 - Multi-inverter site - inverter drop outs: make our plots render these sensibly. Warning icon. No drops or jumps.
 - Calculate load on the fly at request time.
 - Do a cleaning pass to remove blips before reingesting sunvolt data.
 - Re-ingest properly so we don't skip some Thursdays. Make a script that does chunk decompress/ingest/compress.
 - Remove zeros and huge int values during ingest (I think we do this already - but check).
 - Get off Sunvolt as soon as possible to improve data quality.


TODO: what about meter drop outs?
