package detect

import (
	"math"
	"sort"
)

const (
	// SyncWindowMs and SyncStepMs are the comparison window and how far it steps.
	SyncWindowMs = 30 * 60e3
	SyncStepMs   = 5 * 60e3
	// A window is flagged when |E_inst - E_acc| > max(SyncAbsKWh, SyncRel * max(E_inst, E_acc)).
	SyncAbsKWh = 2.0
	SyncRel    = 0.2
	// SyncMinCoverage is the share of a window that must have usable intervals for it to be compared.
	SyncMinCoverage = 0.5
	// SyncMinRunMs is how long a run of flagged windows must last (first start to last start) to count. With
	// overlapping windows, one bad interval flags up to 6 windows in a row, spanning 25 minutes, so a run of
	// a full window length means at least two independent windows disagree.
	SyncMinRunMs = SyncWindowMs
	// SyncStoreMinKWh skips storing windows with no energy on either side (nights for solar).
	SyncStoreMinKWh = 0.1
)

// Window is one compared window.
type Window struct {
	T0, T1   int64
	EInst    float64
	EAcc     float64
	Coverage float64
	Flagged  bool
}

// Sync compares counter deltas with integrated instantaneous power over sliding windows. p is the cleaned
// instantaneous power, and events the counter's anomalies: windows that touch one are skipped. It returns the
// windows worth storing and the out-of-sync ranges.
func Sync(s Series, p []float64, events []Event) ([]Window, []Event) {
	t, v := s.T, s.V
	n := len(t)
	if n < 2 {
		return nil, nil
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

	var windows []Window
	var ranges []Event
	var run []Window
	flush := func() {
		if len(run) > 0 && run[len(run)-1].T0-run[0].T0 >= SyncMinRunMs {
			ranges = append(ranges, syncRange(t, run, span, ei, ea))
		}
		run = run[:0]
	}
	start := t[0] - t[0]%int64(SyncStepMs)
	for ws := start; ws <= t[n-1]; ws += int64(SyncStepMs) {
		we := ws + int64(SyncWindowMs)
		lo, hi := span(ws, we)
		if lo == hi {
			// no readings here: jump to the next window that has one
			flush()
			if lo >= n-1 {
				break
			}
			// the first window start after t[lo]-window, less a step for the loop's increment
			next := t[lo] - int64(SyncWindowMs)
			next = next - next%int64(SyncStepMs) + int64(SyncStepMs)
			if next > ws {
				ws = next - int64(SyncStepMs)
			}
			continue
		}
		w := Window{T0: ws, T1: we, EInst: ei[hi] - ei[lo], EAcc: ea[hi] - ea[lo], Coverage: (cov[hi] - cov[lo]) / SyncWindowMs}
		if nbad[hi]-nbad[lo] > 0 || w.Coverage < SyncMinCoverage {
			flush()
			continue
		}
		w.Flagged = math.Abs(w.EInst-w.EAcc) > max(SyncAbsKWh, SyncRel*max(w.EInst, w.EAcc))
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
	return windows, ranges
}

func syncRange(t []int64, run []Window, span func(int64, int64) (int, int), ei, ea []float64) Event {
	t0, t1 := run[0].T0, run[len(run)-1].T1
	lo, hi := span(t0, t1)
	peak, sum := 0.0, 0.0
	for _, w := range run {
		d := w.EInst - w.EAcc
		sum += d
		if math.Abs(d) > math.Abs(peak) {
			peak = d
		}
	}
	i1 := max(lo, hi-1)
	return Event{Class: "out_of_sync", DetectedBy: "sync", I0: lo, I1: i1, T0: t0, T1: t1, Readings: hi - lo,
		// inst minus counter over the whole range: positive when the counter is short of the inverter
		KWh: (ei[hi] - ei[lo]) - (ea[hi] - ea[lo]),
		Detail: map[string]any{
			"windows":        len(run),
			"mean_diff_kwh":  round(sum/float64(len(run)), 2),
			"peak_diff_kwh":  round(peak, 2),
			"window_minutes": SyncWindowMs / 60e3,
			"e_inst_kwh":     round(ei[hi]-ei[lo], 2),
			"e_acc_kwh":      round(ea[hi]-ea[lo], 2),
		}}
}
