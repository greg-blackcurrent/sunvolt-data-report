package main

// metric is one energy counter the debugger plots, with the instantaneous power it is compared against.
type metric struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	// Tag is the portal's name for the counter, used as the metric in the cleaned dataset.
	Tag string `json:"tag"`
	// AccField is the payload field holding the lifetime counter (kWh).
	AccField string `json:"accField"`
	// InstSQL is a SQL expression over inverter_data giving instantaneous power in kW (>= 0), or NULL when the
	// fields are missing. Signs were checked against the counters (data-debugger-plan.md, Metrics).
	InstSQL string `json:"-"`
	// LimitColumn is the system_rating column holding this metric's power limit (kW).
	LimitColumn string `json:"limitColumn"`
}

var metrics = []metric{
	{"solar", "Solar", "pv_kwh", "TotalAccumulatedSolar",
		"(coalesce(payload.Ppv1Wattage::DOUBLE, 0) + coalesce(payload.Ppv2Wattage::DOUBLE, 0)" +
			" + coalesce(payload.Ppv3Wattage::DOUBLE, 0)) / 1000",
		"pv_limit_kw"},
	{"charge", "Charge", "charge_kwh", "AccumulatedLifetimeCharge",
		"greatest(payload.BatteryWattage::DOUBLE, 0) / 1000", "battery_limit_kw"},
	{"discharge", "Discharge", "discharge_kwh", "AccumulatedLifetimeDischarge",
		"greatest(-payload.BatteryWattage::DOUBLE, 0) / 1000", "battery_limit_kw"},
	{"import", "Import", "import_kwh", "TotalAccumulativePowerFromGrid",
		"greatest(payload.GridWattage::DOUBLE, 0) / 1000", "grid_limit_kw"},
	{"export", "Export", "export_kwh", "TotalAccumulativePowerToGrid",
		"greatest(-payload.GridWattage::DOUBLE, 0) / 1000", "grid_limit_kw"},
}

func metricByKey(key string) (metric, bool) {
	for _, m := range metrics {
		if m.Key == key {
			return m, true
		}
	}
	return metric{}, false
}

// nzLocation is the timezone that defines a day.
const nzLocation = "Pacific/Auckland"
