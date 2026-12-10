# Rebuilds the test fixtures from the archive. Run from the repo root: bash tools/data-debugger/clean/testdata/fixtures.sh
set -e
OUT=tools/data-debugger/clean/testdata
INST="(coalesce(payload.Ppv1Wattage::DOUBLE,0)+coalesce(payload.Ppv2Wattage::DOUBLE,0)+coalesce(payload.Ppv3Wattage::DOUBLE,0))/1000, greatest(payload.BatteryWattage::DOUBLE,0)/1000, greatest(-payload.BatteryWattage::DOUBLE,0)/1000, greatest(payload.GridWattage::DOUBLE,0)/1000, greatest(-payload.GridWattage::DOUBLE,0)/1000"
CTR="payload.TotalAccumulatedSolar::DOUBLE, payload.AccumulatedLifetimeCharge::DOUBLE, payload.AccumulatedLifetimeDischarge::DOUBLE, payload.TotalAccumulativePowerFromGrid::DOUBLE, payload.TotalAccumulativePowerToGrid::DOUBLE"
fix() { # name system from to (NZ)
  duckdb -no-agent -readonly sunvolt-2026-12-08.duckdb -c "COPY (SELECT epoch_ms(date_measured), $CTR, $INST FROM inverter_data i JOIN system s USING (battery_id)
    WHERE s.name = '$2' AND date_measured >= TIMESTAMPTZ '$3' AND date_measured < TIMESTAMPTZ '$4' ORDER BY date_measured) TO '$OUT/$1.csv.gz' (HEADER false)"
}
fix pfe-jan Pouarua-Farm-E '2026-01-16 00:00+13' '2026-01-29 00:00+13'
fix pfe-stale Pouarua-Farm-E '2026-10-31 12:00+13' '2026-11-01 00:00+13'
fix mundt826 Mundtville-826 '2026-03-13 10:00+13' '2026-03-13 20:00+13'
fix bellevue Bellevue-Farms '2026-10-15 10:00+13' '2026-10-15 20:00+13'
fix rodger Rodger-Lamb '2026-09-15 12:00+12' '2026-09-17 12:00+12'
fix pfe-export Pouarua-Farm-E '2026-09-03 12:00+12' '2026-09-05 00:00+12'
fix pfj Pouarua-Farm-J '2026-08-03 12:00+12' '2026-08-06 12:00+12'
fix baron Baron-Farm '2026-09-10 00:00+12' '2026-09-14 00:00+12'
fix flo FLO '2026-11-28 09:40+13' '2026-11-28 10:20+13'
duckdb -no-agent -readonly -json sunvolt-2026-12-08-debugger.duckdb -c "SELECT r.name, [r.pv_limit_kw, r.battery_limit_kw, r.battery_limit_kw, r.grid_limit_kw, r.grid_limit_kw] limits,
  [coalesce(max(CASE WHEN b.metric='solar' THEN b.kind END)='normal', false), coalesce(max(CASE WHEN b.metric='charge' THEN b.kind END)='normal', false),
   coalesce(max(CASE WHEN b.metric='discharge' THEN b.kind END)='normal', false), coalesce(max(CASE WHEN b.metric='import' THEN b.kind END)='normal', false),
   coalesce(max(CASE WHEN b.metric='export' THEN b.kind END)='normal', false)] inst_fill
  FROM system_rating r LEFT JOIN sync_baseline b USING (battery_id) WHERE r.name IN ('Pouarua-Farm-E','Mundtville-826','Bellevue-Farms','Rodger-Lamb','FLO','Pouarua-Farm-J','Baron-Farm') GROUP BY ALL" > $OUT/systems.json
ls -la $OUT; cat $OUT/systems.json
