package detect

import (
	"math"
	"sort"
)

const (
	// SyncWindowMs and SyncStepMs are the comparison window and how far it steps.
	SyncWindowMs = 30 * 60e3
	SyncStepMs   = 5 * 60e3
	// A window is flagged when |E_inst - k*E_acc| > max(SyncAbsKWh, SyncRel * max(E_inst, k*E_acc)), where k is
	// the counter's baseline ratio (1 unless it is "scaled"). Tuned on the 2026-12-08 archive: 2 kWh / 20% /
	// 30 min flagged battery direction changes and 5-minute sampling noise; this keeps 12 kWh median peaks.
	SyncAbsKWh = 3.0
	SyncRel    = 0.25
	// SyncMinCoverage is the share of a window that must have usable intervals for it to be compared.
	SyncMinCoverage = 0.5
	// SyncMinRunMs is how long a run of flagged windows must last (first start to last start) to count. With
	// overlapping windows, one bad interval flags up to 6 windows in a row, spanning 25 minutes.
	SyncMinRunMs = 60 * 60e3
	// SyncStoreMinKWh skips storing windows with no energy on either side (nights for solar).
	SyncStoreMinKWh = 0.1

	// The baseline compares E_inst / E_acc over windows where the counter moved at least BaselineMinKWh.
	BaselineMinKWh     = 2.0
	BaselineMinWindows = 50
	// BaselineNoRefShare: if instantaneous energy is under 10% of the counter's in more than this share of
	// windows, instantaneous power doesn't measure this counter at all (e.g. GridWattage never negative on a
	// unit whose export counter is the site meter). Those counters aren't checked.
	BaselineNoRefShare = 0.8
	// A counter is "scaled" when its median ratio is off 1 by more than BaselineScaleTol and steady: the
	// interquartile range is under BaselineMaxSpread of the median (e.g. a site meter shared by 3 units reads
	// 0.33). The IQR, so a fault covering up to a quarter of the history doesn't hide the baseline. Its windows
	// are then compared against the median ratio, so only changes are flagged.
	BaselineScaleTol  = 0.05
	BaselineMaxSpread = 0.3
)

// Baseline is how a counter's instantaneous power normally relates to it.
type Baseline struct {
	Kind     string  // normal, scaled, no_reference, or few (too few windows to tell)
	Ratio    float64 // median E_inst / E_acc
	P25, P75 float64
	NoRef    float64 // share of windows with instantaneous energy under 10% of the counter's
	Windows  int
}

// k is the ratio windows are compared against.
func (b Baseline) k() float64 {
	if b.Kind == "scaled" {
		return b.Ratio
	}
	return 1
}

func baseline(windows []Window) Baseline {
	var ratios []float64
	noRef := 0
	for _, w := range windows {
		if w.skip || w.EAcc <= BaselineMinKWh {
			continue
		}
		r := w.EInst / w.EAcc
		ratios = append(ratios, r)
		if r < 0.1 {
			noRef++
		}
	}
	b := Baseline{Kind: "few", Ratio: 1, Windows: len(ratios)}
	if len(ratios) == 0 {
		return b
	}
	sort.Float64s(ratios)
	q := func(f float64) float64 { return ratios[int(f*float64(len(ratios)-1))] }
	b.Ratio, b.P25, b.P75 = q(0.5), q(0.25), q(0.75)
	b.NoRef = float64(noRef) / float64(len(ratios))
	switch {
	case len(ratios) < BaselineMinWindows:
		b.Kind = "few"
	case b.NoRef > BaselineNoRefShare:
		b.Kind = "no_reference"
	case math.Abs(b.Ratio-1) > BaselineScaleTol && (b.P75-b.P25)/b.Ratio < BaselineMaxSpread:
		b.Kind = "scaled"
	default:
		b.Kind = "normal"
	}
	return b
}

// Window is one compared window.
type Window struct {
	T0, T1   int64
	EInst    float64
	EAcc     float64
	Coverage float64
	Flagged  bool
	// skip marks a window that wasn't compared (it touches a counter anomaly, or has too little data). It
	// breaks a run of flagged windows and isn't stored.
	skip bool
}

// Sync compares counter deltas with integrated instantaneous power over sliding windows. p is the cleaned
// instantaneous power, and events the counter's anomalies: windows that touch one are skipped. It returns the
// windows worth storing, the out-of-sync ranges, and the counter's baseline. Windows are compared against the
// baseline ratio, and a counter with no instantaneous reference gets no ranges.
func Sync(s Series, p []float64, events []Event) ([]Window, []Event, Baseline) {
	t, v := s.T, s.V
	n := len(t)
	if n < 2 {
		return nil, nil, Baseline{Kind: "few", Ratio: 1}
	}
	bad := make([]bool, n)
	for _, e := range events {
		for i := e.I0; i <= e.I1; i++ {
			bad[i] = true
		}
	}
	// Prefix sums over intervals (i, i+1), indexed by the interval's start reading.
	ei := make([]float64, n)  // instantaneous energy, usable intervals
	ea := make([]float64, n)  // counter delta, usable intervals
	cov := make([]float64, n) // ms of usable intervals
	nbad := make([]int, n)    // intervals touching a bad reading
	for i := 0; i+1 < n; i++ {
		ei[i+1], ea[i+1], cov[i+1], nbad[i+1] = ei[i], ea[i], cov[i], nbad[i]
		dt := float64(t[i+1] - t[i])
		if dt > MaxGapMs {
			continue
		}
		if bad[i] || bad[i+1] {
			nbad[i+1]++
			continue
		}
		if !valid(v[i]) || !valid(v[i+1]) || math.IsNaN(p[i]) || math.IsNaN(p[i+1]) {
			continue
		}
		ei[i+1] += (p[i] + p[i+1]) / 2 * dt / hour
		ea[i+1] += v[i+1] - v[i]
		cov[i+1] += dt
	}
	// intervals starting in [from, to) are [lo, hi) in the prefix arrays
	span := func(from, to int64) (lo, hi int) {
		lo = sort.Search(n-1, func(k int) bool { return t[k] >= from })
		hi = sort.Search(n-1, func(k int) bool { return t[k] >= to })
		return lo, hi
	}

	// Pass 1: every window with readings. A gap with no readings is a skipped window, so it breaks runs.
	var all []Window
	start := t[0] - t[0]%int64(SyncStepMs)
	for ws := start; ws <= t[n-1]; ws += int64(SyncStepMs) {
		we := ws + int64(SyncWindowMs)
		lo, hi := span(ws, we)
		if lo == hi {
			all = append(all, Window{T0: ws, T1: we, skip: true})
			if lo >= n-1 {
				break
			}
			// jump to the first window start after t[lo]-window, less a step for the loop's increment
			next := t[lo] - int64(SyncWindowMs)
			next = next - next%int64(SyncStepMs) + int64(SyncStepMs)
			if next > ws {
				ws = next - int64(SyncStepMs)
			}
			continue
		}
		w := Window{T0: ws, T1: we, EInst: ei[hi] - ei[lo], EAcc: ea[hi] - ea[lo], Coverage: (cov[hi] - cov[lo]) / SyncWindowMs}
		w.skip = nbad[hi]-nbad[lo] > 0 || w.Coverage < SyncMinCoverage
		all = append(all, w)
	}

	// Pass 2: flag against the baseline, and merge runs.
	base := baseline(all)
	k := base.k()
	check := base.Kind != "no_reference"
	var windows []Window
	var ranges []Event
	var run []Window
	flush := func() {
		if len(run) > 0 && run[len(run)-1].T0-run[0].T0 >= SyncMinRunMs {
			ranges = append(ranges, syncRange(run, span, ei, ea, base))
		}
		run = run[:0]
	}
	for _, w := range all {
		if w.skip {
			flush()
			continue
		}
		w.Flagged = check && math.Abs(w.EInst-k*w.EAcc) > max(SyncAbsKWh, SyncRel*max(w.EInst, k*w.EAcc))
		if max(math.Abs(w.EInst), math.Abs(w.EAcc)) >= SyncStoreMinKWh || w.Flagged {
			windows = append(windows, w)
		}
		if w.Flagged {
			run = append(run, w)
		} else {
			flush()
		}
	}
	flush()
	return windows, ranges, base
}

func syncRange(run []Window, span func(int64, int64) (int, int), ei, ea []float64, base Baseline) Event {
	k := base.k()
	t0, t1 := run[0].T0, run[len(run)-1].T1
	lo, hi := span(t0, t1)
	peak, sum := 0.0, 0.0
	for _, w := range run {
		d := w.EInst - k*w.EAcc
		sum += d
		if math.Abs(d) > math.Abs(peak) {
			peak = d
		}
	}
	i1 := max(lo, hi-1)
	eInst, eAcc := ei[hi]-ei[lo], ea[hi]-ea[lo]
	return Event{Class: "out_of_sync", DetectedBy: "sync", I0: lo, I1: i1, T0: t0, T1: t1, Readings: hi - lo,
		// inst minus the counter (times the baseline ratio) over the whole range: positive when the counter is
		// short of the inverter
		KWh: eInst - k*eAcc,
		Detail: map[string]any{
			"windows":        len(run),
			"mean_diff_kwh":  round(sum/float64(len(run)), 2),
			"peak_diff_kwh":  round(peak, 2),
			"window_minutes": SyncWindowMs / 60e3,
			"e_inst_kwh":     round(eInst, 2),
			"e_acc_kwh":      round(eAcc, 2),
			"baseline_ratio": round(k, 3),
		}}
}
