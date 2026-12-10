-- Infers each system's inverter rating from its typical daily peak powers and writes the system_rating table.
--
-- Run from the repo root (takes a few minutes):
--   duckdb sunvolt-2026-12-08-debugger.duckdb < tools/data-debugger/sql/system_rating.sql
-- `data-debugger precompute` embeds this file and runs it with the ATTACH line removed (it attaches -src itself).
--
-- Evidence, per system, from daily peaks over its whole history (days with >= 100 readings):
--   bat99   p99 of daily max |BatteryWattage|. The battery ceiling is a hard inverter limit (about 1.08x rating),
--           so it is the best signal. It can be lower when the battery itself is small (Trinity Holdings).
--   pv99    p99 of daily max PV (Ppv1+2+3) between 10:00 and 15:00 NZ time. This is DC string power: on hybrids it
--           can reach about 1.85x the AC rating, while PV-only units clip at about 1.13x.
--   grid99  p99 of daily max |GridWattage|. Not used for the rating: sub-units often report the site's grid meter.
-- p99 of daily peaks ignores blip days, which a plain max would not.

SET memory_limit = '10GB';
SET TimeZone = 'Pacific/Auckland';
ATTACH 'sunvolt-2026-12-08.duckdb' AS src (READ_ONLY);

CREATE OR REPLACE TEMP TABLE daily_peak AS
SELECT battery_id, date_measured::DATE AS day, count(*) AS n,
  max(pv) FILTER (WHERE hour(date_measured) BETWEEN 10 AND 14 AND pv < 1000) AS pv,
  max(bat) FILTER (WHERE bat < 1000) AS bat,
  max(grid) FILTER (WHERE grid < 1000) AS grid
FROM (
  SELECT battery_id, date_measured,
    (coalesce(payload.Ppv1Wattage::DOUBLE, 0) + coalesce(payload.Ppv2Wattage::DOUBLE, 0)
      + coalesce(payload.Ppv3Wattage::DOUBLE, 0)) / 1000 AS pv,
    abs(payload.BatteryWattage::DOUBLE) / 1000 AS bat,
    abs(payload.GridWattage::DOUBLE) / 1000 AS grid
  FROM src.inverter_data)
GROUP BY ALL;

-- Systems that report the sum of other units (their PV equals the sum of the units').
CREATE OR REPLACE TEMP TABLE site_total(name VARCHAR, units VARCHAR[]);
INSERT INTO site_total VALUES
  ('Kaiwaiwai-Farms', ['Kaiwaiwai-Farms-1', 'Kaiwaiwai-Farms-2']),
  ('Gavins-Goats', ['Gavins-Goats-1', 'Gavins-Goats-2']),
  ('NZGB-Hastings', ['NZGB-Hastings-1', 'NZGB-Hastings-2']),
  ('VN_KM-Thomas', ['VN_KM-Thomas-1', 'VN_KM-Thomas-2']),
  ('Trinity Holdings Ltd', ['Trinity Holdings 1', 'Trinity Holdings 2']),
  ('Martinborough-P-and-K', ['Martinborough-P-and-K-1', 'Martinborough-P-and-K-2']),
  ('FLO', ['FLO-ETC100', 'FLO-ETC50']);

CREATE OR REPLACE TABLE system_rating AS
WITH ev AS (
  SELECT s.battery_id, s.name, count(*) AS days,
    round(coalesce(quantile_cont(p.bat, 0.99), 0), 1) AS bat99,
    round(coalesce(quantile_cont(p.pv, 0.99), 0), 1) AS pv99,
    round(coalesce(quantile_cont(p.grid, 0.99), 0), 1) AS grid99
  FROM daily_peak p JOIN src.system s USING (battery_id)
  WHERE p.n >= 100
  GROUP BY ALL),
sized AS (
  -- Smallest standard size that explains the peaks. Hybrids: battery <= 1.12x, PV DC <= 2.1x.
  -- PV-only: PV is AC-clipped, so <= 1.2x.
  SELECT ev.*, bat99 > 1 AS has_battery,
    (SELECT min(sz) FROM unnest([20, 50, 100, 150, 200]) t(sz)
     WHERE CASE WHEN bat99 > 1 THEN bat99 <= 1.12 * sz AND pv99 <= 2.1 * sz ELSE pv99 <= 1.2 * sz END) AS inverter_kw
  FROM ev WHERE bat99 > 1 OR pv99 > 1)
SELECT sized.battery_id, sized.name, inverter_kw, has_battery,
  st.name IS NOT NULL AS is_site_total, st.units,
  -- Limits for the chart and detector. Systems can generate up to 2x their rating: PV is DC string power (up to
  -- 2.1x seen), and grid counters often see the whole site (over 2x is common). So PV and grid are at least 2x,
  -- or what the system has actually done plus a margin. Battery power is a hard inverter limit (p99.9 is 1.04x
  -- across 10.7M readings since June 2026), so charge and discharge stay at 1.12x.
  round(greatest(2 * inverter_kw, 1.15 * pv99)) AS pv_limit_kw,
  round(1.12 * inverter_kw) AS battery_limit_kw,
  round(greatest(2 * inverter_kw, 1.2 * grid99)) AS grid_limit_kw,
  CASE WHEN days < 30 THEN 'low' ELSE 'high' END AS confidence,
  days, bat99, pv99, grid99, now() AS computed_at
FROM sized LEFT JOIN site_total st ON st.name = sized.name;

-- Manual corrections. The battery is a weak signal when the battery is small relative to the inverter.
UPDATE system_rating SET inverter_kw = 100, battery_limit_kw = 112, pv_limit_kw = 200, grid_limit_kw = 200,
  confidence = 'manual'
WHERE name = 'Trinity Holdings 2'; -- small battery (bat99 27 kW), but PV matches its 100 kW sibling

-- A site total's rating is the sum of its units'.
UPDATE system_rating r SET inverter_kw = u.kw, battery_limit_kw = round(1.12 * u.kw),
  pv_limit_kw = round(greatest(2 * u.kw, 1.15 * r.pv99)), grid_limit_kw = round(greatest(2 * u.kw, 1.2 * r.grid99))
FROM (SELECT st.name, sum(r2.inverter_kw) AS kw FROM site_total st, unnest(st.units) t(unit)
      JOIN system_rating r2 ON r2.name = t.unit GROUP BY st.name) u
WHERE r.name = u.name;

SELECT inverter_kw, has_battery, is_site_total, count(*) AS systems, string_agg(name, ', ' ORDER BY name) AS names
FROM system_rating GROUP BY ALL ORDER BY inverter_kw DESC, has_battery DESC, is_site_total DESC;
