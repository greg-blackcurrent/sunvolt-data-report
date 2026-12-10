// Package detect finds anomalies in one lifetime energy counter, and ranges where the counter disagrees with
// the inverter's instantaneous power.
//
// Counter is a port of tools/counter-anomalies/detect.js with the changes in data-debugger-plan.md
// ("Counter anomalies"): a single per-system rate limit, an expected-energy check against instantaneous power,
// returns bounded by that expected energy, and no merging of over-limit runs into "sustained" events. It also
// has the detection changes in docs/clean-dataset-plan.md: 32-bit wraps, returns that must land where the
// counter should be (so a rewind that keeps counting isn't a long blip), and rewinds.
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

	// Wrap is a 32-bit register overflow at the counter's 0.1 kWh scale: 2^32 / 10 kWh. No counter here gets
	// anywhere near it, so a value of at least half of it is an overflow or a sentinel (Bellevue-Farms read
	// 429,496,740 for one reading), and a step of a whole number of wraps is a wrap, not energy.
	Wrap = 4294967296.0 / 10
	// ReturnShortMs: a blip shorter than this may return without instantaneous power to check the return
	// against. A longer one, without it, must return with a sudden step back (see Counter).
	ReturnShortMs = hour
	// RewindMinAgeMs is how much older a value must have been seen for a fall to it to be a rewind.
	RewindMinAgeMs = 60e3
	// MaxResolutionKWh and ResolutionMaxStepKWh bound Resolution. The coarsest counter seen moves in 1 kWh steps
	// (FLO).
	MaxResolutionKWh     = 1.0
	ResolutionMaxStepKWh = 5.0
)

// Series is one counter for one system, in time order. T is epoch ms. V is the counter (kWh) and P the
// instantaneous power (kW), with NaN where a reading lacks the field. Skip, if set, marks readings already
// known to be bad for the whole record (duplicates and stale snapshots, see SystemMasks): Counter treats them
// as missing.
type Series struct {
	T    []int64
	V    []float64
	P    []float64
	Skip []bool
}

func (s Series) skipped(i int) bool { return s.Skip != nil && s.Skip[i] }

// Event is one anomaly. I0 and I1 are the first and last bad readings. T1 is the time of the return reading
// for a blip, and of the last bad reading otherwise. KWh is NaN when the event has no magnitude.
type Event struct {
	Class      string // zero, zero_leading, max64, wrap32, stale, blip, reset, rewind, jump, out_of_sync
	Level      string // single, short, long, or "" when not applicable
	DetectedBy string // value, rate, energy, sync
	I0, I1     int
	T0, T1     int64
	Readings   int
	KWh        float64
	Detail     map[string]any
	// Idx lists the readings the event is about: the bad readings of a blip or wrap32, or the step readings of
	// a reset, rewind or jump (more than one when steps were merged).
	Idx []int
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
// valid readings, snapped to a power of ten, and at most MaxResolutionKWh. Steps over ResolutionMaxStepKWh are
// left out: a counter that flips between two values (Baron-Farm export, 0.03 and 78.2) would otherwise look
// like it moves in 100 kWh steps, and its slack would hide every fault. It is 0 when the counter never moves.
func Resolution(v []float64) float64 {
	var steps []float64
	last := math.NaN()
	for _, x := range v {
		if !valid(x) {
			continue
		}
		if d := x - last; d > 1e-9 && d <= ResolutionMaxStepKWh {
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
	return min(MaxResolutionKWh, math.Pow(10, math.Round(math.Log10(steps[len(steps)*5/100]))))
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
		if math.IsNaN(x) || s.skipped(i) {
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

	// 2. Blips, resets and jumps, over valid readings only. Overflowed values are set aside first: one must
	// never become the trusted value, or every real reading after it looks like a wrap (Christensen-Farms
	// discharge read 429,496,740 as its first value).
	var idx, wraps []int
	for _, i := range pres {
		switch {
		case v[i] >= Wrap/2 && valid(v[i]):
			wraps = append(wraps, i)
		case valid(v[i]):
			idx = append(idx, i)
		}
	}
	if len(idx) == 0 {
		return events
	}
	slack := max(MinSlackKWh, Resolution(v)*1.05)
	in := integrate(t, p)
	energyTol := EnergyAbsTolKWh + limitKW*EnergyLagMs/hour
	// firstSeen is when each value first appeared, to tell a rewind (back to an old value) from a reset.
	firstSeen := map[float64]int64{}
	for _, i := range idx {
		if _, ok := firstSeen[v[i]]; !ok {
			firstSeen[v[i]] = t[i]
		}
	}
	allowance := func(dtMs float64) float64 {
		return RateMargin*limitKW*max(dtMs, MinWindowMs)/hour + slack
	}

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
		// A whole number of 32-bit wraps away from where the counter should be: the reading is invalid.
		if d := v[i] - L; math.Abs(d) > Wrap/2 {
			if k := math.Round(d / Wrap); k != 0 && math.Abs(d-k*Wrap) <= allowance(float64(t[i]-t[iL])) {
				wraps = append(wraps, i)
				a++
				continue
			}
		}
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
		// A return must also land where the counter should be. Without this, a counter that rewound and kept
		// counting would "return" once it climbed past L (Pouarua-Farm-E, 2026-01-21 11:41).
		//   - Within ReturnShortMs of the fault, where instantaneous power covers the time since L appeared, the
		//     return must be within the energy tolerance of L plus that energy, and closer than half the size of
		//     the fault. Without instantaneous power, a short blip returns as before.
		//   - Later, the return must also be a sudden step back from the reading before it, of at least half the
		//     fault: more than the instantaneous energy over that one interval allows, or, without it, faster
		//     than the rate limit. A counter that rewound and carries on counting never makes such a step; one
		//     that snaps back from a held or stale value always does. (Over long spans the energy test alone drifts: up to 10% of the
		//     time can lack instantaneous power, which can add up to the size of the fault.)
		size := math.Abs(v[i] - L)
		lands := func(b int) bool {
			j := idx[b]
			e, cov := in.between(iL, j)
			if cov >= EnergyMinCoverage {
				tol := max(slack, EnergyRelTol*e) + energyTol
				if half := max(size/2, slack); half < tol {
					tol = half
				}
				if math.Abs(v[j]-(L+e)) > tol {
					return false
				}
			}
			if float64(t[j]-t[i]) <= ReturnShortMs {
				return true
			}
			prev := idx[b-1]
			step := v[j] - v[prev]
			if up {
				step = -step
			}
			if step < size/2 {
				return false
			}
			if e, cov := in.between(prev, j); cov >= EnergyMinCoverage {
				if up {
					e = -e
				}
				return step-e > max(slack, EnergyRelTol*math.Abs(e))+EnergyAbsTolKWh
			}
			return step > allowance(float64(t[j]-t[prev]))
		}
		b := a + 1
		bMax := min(len(idx), a+LookaheadMax)
		for b < bMax && float64(t[idx[b]]-t[i]) <= lookahead {
			if f, _, _ := check(idx[b]); f == "" && back(idx[b]) && lands(b) {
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
				I0: i, I1: last, T0: t[i], T1: t[ret], Readings: n, KWh: peak, Detail: detail,
				Idx: slices.Clone(idx[a:b])})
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
			// A fall to a value the counter showed before is a rewind: it restored an old snapshot.
			cls = "reset"
			if t0, ok := firstSeen[v[i]]; ok && t[i]-t0 >= RewindMinAgeMs {
				cls = "rewind"
				detail["seen_at"] = t0
			}
		}
		events = append(events, Event{Class: cls, DetectedBy: fail, I0: i, I1: i, T0: t[i], T1: t[i],
			Readings: 1, KWh: v[i] - L, Detail: detail, Idx: []int{i}})
		accept(i)
		a++
	}
	// consecutive wrapped readings are one event
	slices.Sort(wraps)
	for k := 0; k < len(wraps); {
		e := k
		for e+1 < len(wraps) && wraps[e+1] == next(pres, wraps[e]) {
			e++
		}
		i, j := wraps[k], wraps[e]
		events = append(events, Event{Class: "wrap32", Level: level(t[j]-t[i], e-k+1), DetectedBy: "value",
			I0: i, I1: j, T0: t[i], T1: t[j], Readings: e - k + 1, KWh: math.NaN(), Idx: slices.Clone(wraps[k : e+1])})
		k = e + 1
	}
	slices.SortStableFunc(events, func(x, y Event) int { return cmp.Compare(x.T0, y.T0) })
	return mergeSteps(events)
}

// next returns the reading after i in idx, or -1.
func next(idx []int, i int) int {
	k, ok := slices.BinarySearch(idx, i)
	if !ok || k+1 >= len(idx) {
		return -1
	}
	return idx[k+1]
}

// mergeSteps merges runs of jumps, resets or rewinds, less than MergeGapMs apart, into one event.
func mergeSteps(evs []Event) []Event {
	var out []Event
	for _, e := range evs {
		if n := len(out); n > 0 && (e.Class == "jump" || e.Class == "reset" || e.Class == "rewind") {
			last := &out[n-1]
			if last.Class == e.Class && last.DetectedBy == e.DetectedBy && float64(e.T0-last.T1) <= MergeGapMs {
				last.I1, last.T1 = e.I1, e.T1
				last.Readings++
				last.KWh += e.KWh
				last.Detail["steps"] = last.Readings
				last.Idx = append(last.Idx, e.Idx...)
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
