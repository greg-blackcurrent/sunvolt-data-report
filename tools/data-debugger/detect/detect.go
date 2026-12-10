// Package detect finds anomalies in one lifetime energy counter, and ranges where the counter disagrees with
// the inverter's instantaneous power.
//
// Counter is a port of tools/counter-anomalies/detect.js with the changes in data-debugger-plan.md
// ("Counter anomalies"): a single per-system rate limit, an expected-energy check against instantaneous power,
// returns bounded by that expected energy, and no merging of over-limit runs into "sustained" events.
package detect

import (
	"cmp"
	"math"
	"slices"
)

const (
	// Huge is the smallest value treated as a Modbus 64-bit max blip.
	Huge = 1.8e17
	hour = 3600e3 // ms

	// MinSlackKWh is the smallest tolerance on a counter step. It grows to the counter's own resolution.
	MinSlackKWh = 0.25
	// MinWindowMs is the shortest time a rate is measured over. Reading timestamps jitter against when the
	// counter actually updates, so over a single 30 s step normal output can look like twice the rating.
	MinWindowMs = 5 * 60e3
	// LookaheadMs and LookaheadMax bound the search for a blip's return.
	LookaheadMs  = 7 * 24 * hour
	LookaheadMax = 200000
	// RateMargin scales the system's limit for the rate check, which is for physically impossible steps:
	// reading timestamps jitter against counter updates, so at full output a 5 minute step can read about
	// 1.2x the limit. The energy check covers smaller faults.
	RateMargin = 1.5
	// MergeGapMs merges consecutive jumps (or resets) closer than this into one event. A counter that has
	// switched to a garbage scale jumps on every step.
	MergeGapMs = hour
	// EnergyLookaheadMs bounds the search for the return of a blip found only by the energy check. Those are
	// small, and a step that never returns means instantaneous power was wrong, so a long search is wasted.
	EnergyLookaheadMs = 24 * hour

	// MaxGapMs is the longest interval that instantaneous power is integrated across.
	MaxGapMs = 10 * 60e3
	// A step is implausible against instantaneous power when it exceeds the expected energy by more than
	// max(slack, EnergyRelTol * expected) + EnergyAbsTolKWh + limit * EnergyLagMs. The lag term allows for a
	// counter that held its value for a few readings before the step, so it catches up energy from before tL.
	EnergyRelTol    = 0.2
	EnergyAbsTolKWh = 1.0
	EnergyLagMs     = 2 * 60e3
	// EnergyMinCoverage is the share of a step's time that must have clean instantaneous power for the
	// energy check to apply. Below it, only the rate limit applies.
	EnergyMinCoverage = 0.9
)

// Series is one counter for one system, in time order. T is epoch ms. V is the counter (kWh) and P the
// instantaneous power (kW), with NaN where a reading lacks the field.
type Series struct {
	T []int64
	V []float64
	P []float64
}

// Event is one anomaly. I0 and I1 are the first and last bad readings. T1 is the time of the return reading
// for a blip, and of the last bad reading otherwise. KWh is NaN when the event has no magnitude.
type Event struct {
	Class      string // zero, zero_leading, max64, blip, reset, jump, out_of_sync
	Level      string // single, short, long, or "" when not applicable
	DetectedBy string // value, rate, energy, sync
	I0, I1     int
	T0, T1     int64
	Readings   int
	KWh        float64
	Detail     map[string]any
}

func valid(x float64) bool { return x > 0 && x < Huge }

func level(durMs int64, n int) string {
	switch {
	case n == 1:
		return "single"
	case float64(durMs) <= hour:
		return "short"
	default:
		return "long"
	}
}

// CleanInst returns P with implausible values set to NaN: negative, above limitKW, or 0 while the counter
// reads 0 (a failed Modbus block read zeroes both).
func CleanInst(s Series, limitKW float64) []float64 {
	p := slices.Clone(s.P)
	for i, x := range p {
		if x < 0 || x > limitKW || (x == 0 && s.V[i] == 0) {
			p[i] = math.NaN()
		}
	}
	return p
}

// integral holds the running integral of instantaneous power at each reading, and how much time it covers.
type integral struct {
	t   []int64
	e   []float64 // kWh from reading 0 to reading i
	cov []float64 // ms with clean power from reading 0 to reading i
}

func integrate(t []int64, p []float64) integral {
	in := integral{t: t, e: make([]float64, len(t)), cov: make([]float64, len(t))}
	for i := 1; i < len(t); i++ {
		in.e[i], in.cov[i] = in.e[i-1], in.cov[i-1]
		dt := float64(t[i] - t[i-1])
		if dt <= MaxGapMs && !math.IsNaN(p[i]) && !math.IsNaN(p[i-1]) {
			in.e[i] += (p[i] + p[i-1]) / 2 * dt / hour
			in.cov[i] += dt
		}
	}
	return in
}

// between returns the expected energy from reading a to reading b, and the share of that time covered.
func (in integral) between(a, b int) (kwh, coverage float64) {
	dt := float64(in.t[b] - in.t[a])
	if dt <= 0 {
		return 0, 1
	}
	return in.e[b] - in.e[a], (in.cov[b] - in.cov[a]) / dt
}

// Resolution is the smallest step the counter normally moves by: the 5th percentile of its positive steps over
// valid readings, snapped to a power of ten. It is 0 when the counter never moves.
func Resolution(v []float64) float64 {
	var steps []float64
	last := math.NaN()
	for _, x := range v {
		if !valid(x) {
			continue
		}
		if d := x - last; d > 1e-9 {
			steps = append(steps, d)
			if len(steps) >= 200000 {
				break
			}
		}
		last = x
	}
	if len(steps) == 0 {
		return 0
	}
	slices.Sort(steps)
	return math.Pow(10, math.Round(math.Log10(steps[len(steps)*5/100])))
}

// Counter finds anomalies in one counter. p is the cleaned instantaneous power (see CleanInst), and limitKW
// the most power the counter can plausibly move at.
func Counter(s Series, p []float64, limitKW float64) []Event {
	t, v := s.T, s.V
	var events []Event

	// 1. Zero and 64-bit max runs. Missing readings neither start nor break a run.
	var pres []int
	firstGood := -1
	for i, x := range v {
		if math.IsNaN(x) {
			continue
		}
		pres = append(pres, i)
		if firstGood < 0 && valid(x) {
			firstGood = i
		}
	}
	kind := func(x float64) string {
		switch {
		case x == 0:
			return "zero"
		case x > Huge:
			return "max64"
		}
		return ""
	}
	for a := 0; a < len(pres); {
		k := kind(v[pres[a]])
		if k == "" {
			a++
			continue
		}
		b := a
		for b+1 < len(pres) && kind(v[pres[b+1]]) == k {
			b++
		}
		i, j, n := pres[a], pres[b], b-a+1
		cls := k
		// a zero run before the counter first counts is commissioning, not a blip
		if k == "zero" && (firstGood < 0 || j < firstGood) {
			cls = "zero_leading"
		}
		events = append(events, Event{Class: cls, Level: level(t[j]-t[i], n), DetectedBy: "value",
			I0: i, I1: j, T0: t[i], T1: t[j], Readings: n, KWh: math.NaN()})
		a = b + 1
	}

	// 2. Blips, resets and jumps, over valid readings only.
	var idx []int
	for _, i := range pres {
		if valid(v[i]) {
			idx = append(idx, i)
		}
	}
	if len(idx) == 0 {
		return events
	}
	slack := max(MinSlackKWh, Resolution(v)*1.05)
	in := integrate(t, p)
	energyTol := EnergyAbsTolKWh + limitKW*EnergyLagMs/hour

	// L is the last trusted value, and iL the reading where it first appeared: counters often hold a value
	// for several readings and then catch up, so allowances are measured from the last change.
	iL := idx[0]
	L := v[iL]
	// check returns "" when reading i is plausible from L, or the test it fails.
	check := func(i int) (fail string, kw, expected float64) {
		window := max(float64(t[i]-t[iL]), MinWindowMs) / hour
		kw = (v[i] - L) / window
		expected = math.NaN()
		if v[i] < L-slack || v[i] > L+RateMargin*limitKW*window+slack {
			return "rate", kw, expected
		}
		if v[i] > L+slack {
			e, cov := in.between(iL, i)
			if cov >= EnergyMinCoverage {
				expected = e
				if v[i]-L > e+max(slack, EnergyRelTol*e)+energyTol {
					return "energy", kw, expected
				}
			}
		}
		return "", kw, expected
	}
	accept := func(i int) {
		if v[i] != L {
			L, iL = v[i], i
		}
	}

	for a := 1; a < len(idx); {
		i := idx[a]
		fail, kw, expected := check(i)
		if fail == "" {
			accept(i)
			a++
			continue
		}
		// A return must be plausible from L and also move back from the bad value (down after a rise, up after
		// a fall), allowing for the energy produced since the bad reading where instantaneous power shows it.
		// Without that, a small blip never "returns": the counter keeps rising past the bad value.
		up := v[i] > L
		back := func(j int) bool {
			drift, cov := in.between(i, j)
			if cov < EnergyMinCoverage {
				drift = 0
			}
			if up {
				return v[j]-v[i] < drift-slack
			}
			return v[j]-v[i] > drift+slack
		}
		lookahead := LookaheadMs
		if fail == "energy" {
			lookahead = EnergyLookaheadMs
		}
		b := a + 1
		bMax := min(len(idx), a+LookaheadMax)
		for b < bMax && float64(t[idx[b]]-t[i]) <= lookahead {
			if f, _, _ := check(idx[b]); f == "" && back(idx[b]) {
				break
			}
			b++
		}
		detail := map[string]any{"base": L, "kw": round(kw, 1)}
		if !math.IsNaN(expected) {
			detail["expected_kwh"] = round(expected, 2)
		}
		if b < bMax && float64(t[idx[b]]-t[i]) <= lookahead {
			n, last, ret := b-a, idx[b-1], idx[b]
			peak := 0.0
			for c := a; c < b; c++ {
				if d := v[idx[c]] - L; math.Abs(d) > math.Abs(peak) {
					peak = d
				}
			}
			detail["dir"] = map[bool]string{true: "up", false: "down"}[peak > 0]
			events = append(events, Event{Class: "blip", Level: level(t[ret]-t[i], n), DetectedBy: fail,
				I0: i, I1: last, T0: t[i], T1: t[ret], Readings: n, KWh: peak, Detail: detail})
			a = b // the returning reading is checked as normal
			continue
		}
		if fail == "energy" {
			// The counter stayed at its new level, so instantaneous power was wrong, not the counter: that is an
			// out-of-sync range, which Sync reports.
			accept(i)
			a++
			continue
		}
		cls := "jump"
		if v[i] < L {
			cls = "reset"
		}
		events = append(events, Event{Class: cls, DetectedBy: fail, I0: i, I1: i, T0: t[i], T1: t[i],
			Readings: 1, KWh: v[i] - L, Detail: detail})
		accept(i)
		a++
	}
	slices.SortStableFunc(events, func(x, y Event) int { return cmp.Compare(x.T0, y.T0) })
	return mergeSteps(events)
}

// mergeSteps merges runs of jumps, or of resets, less than MergeGapMs apart into one event.
func mergeSteps(evs []Event) []Event {
	var out []Event
	for _, e := range evs {
		if n := len(out); n > 0 && (e.Class == "jump" || e.Class == "reset") {
			last := &out[n-1]
			if last.Class == e.Class && last.DetectedBy == e.DetectedBy && float64(e.T0-last.T1) <= MergeGapMs {
				last.I1, last.T1 = e.I1, e.T1
				last.Readings++
				last.KWh += e.KWh
				last.Detail["steps"] = last.Readings
				continue
			}
		}
		out = append(out, e)
	}
	return out
}

func round(x float64, places int) float64 {
	f := math.Pow(10, float64(places))
	return math.Round(x*f) / f
}
