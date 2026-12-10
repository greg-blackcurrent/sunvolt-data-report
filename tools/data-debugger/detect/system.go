package detect

import "math"

const (
	// DuplicateMaxMs: a reading this soon after the last kept one, with no counter newer and at least one
	// older, is an out-of-order record (FLO sends 3 or 4 records per 30 s, some carrying the previous values).
	// Identical repeats aren't duplicates: they lose nothing, and on a system polled every 30 s they are most
	// readings at night.
	DuplicateMaxMs = 60e3
	// StaleMinAgeMs is how much older a matching snapshot must be for a reading to count as stale. Without it,
	// a counter that simply holds its value would match itself.
	StaleMinAgeMs = 60e3
)

// Block is the indices, in metric order, of the counters read in one Modbus block: solar, charge and
// discharge. A stale snapshot repeats all three together.
var Block = [3]int{0, 1, 2}

// SystemMasks finds readings that are bad for the whole record, from all of a system's counters together:
//   - dup: an out-of-order record, less than DuplicateMaxMs after the last kept reading, with no counter
//     newer than it and at least one older;
//   - stale: the block counters (solar, charge, discharge) exactly repeat a snapshot from at least
//     StaleMinAgeMs earlier, and at least one of them fell. The inverter is resending old values.
//
// v holds one series per metric, in metric order, NaN where a reading lacks the field.
func SystemMasks(t []int64, v [][]float64) (dup, stale []bool) {
	n := len(t)
	dup = make([]bool, n)
	stale = make([]bool, n)
	if n == 0 {
		return
	}

	// Duplicates.
	last := 0
	for i := 1; i < n; i++ {
		if float64(t[i]-t[last]) < DuplicateMaxMs && !newer(v, i, last) && older(v, i, last) {
			dup[i] = true
			continue
		}
		last = i
	}

	// Stale snapshots: a hash of each block snapshot's first time, and each block counter's last valid value.
	type key [3]uint64
	first := map[key]int64{}
	lastValid := [3]float64{math.NaN(), math.NaN(), math.NaN()}
	for i := range n {
		if dup[i] {
			continue
		}
		var k key
		fell := false
		for b, m := range Block {
			if m >= len(v) {
				continue
			}
			x := v[m][i]
			k[b] = math.Float64bits(x)
			if valid(x) && !math.IsNaN(lastValid[b]) && x < lastValid[b]-MinSlackKWh {
				fell = true
			}
		}
		if t0, seen := first[k]; seen && fell && t[i]-t0 >= StaleMinAgeMs {
			stale[i] = true
			continue
		}
		if _, seen := first[k]; !seen {
			first[k] = t[i]
		}
		for b, m := range Block {
			if m < len(v) && valid(v[m][i]) {
				lastValid[b] = v[m][i]
			}
		}
	}
	return dup, stale
}

// older reports whether any counter valid at both readings is lower at i than at j.
func older(v [][]float64, i, j int) bool {
	for _, s := range v {
		if valid(s[i]) && valid(s[j]) && s[i] < s[j] {
			return true
		}
	}
	return false
}

// newer reports whether any counter at reading i is greater than at reading j.
func newer(v [][]float64, i, j int) bool {
	for _, s := range v {
		if valid(s[i]) && (!valid(s[j]) || s[i] > s[j]) {
			return true
		}
	}
	return false
}

// StaleEvents groups a counter's stale readings into events: runs of stale readings with nothing between them
// but duplicates. Only readings where the counter has a valid value count, so a counter outside the block, or
// one a system doesn't have, gets none.
func StaleEvents(s Series, dup, stale []bool) []Event {
	var out []Event
	var run []int
	flush := func() {
		if len(run) == 0 {
			return
		}
		i, j := run[0], run[len(run)-1]
		out = append(out, Event{Class: "stale", Level: level(s.T[j]-s.T[i], len(run)), DetectedBy: "value",
			I0: i, I1: j, T0: s.T[i], T1: s.T[j], Readings: len(run), KWh: math.NaN(), Idx: run})
		run = nil
	}
	for i := range s.T {
		switch {
		case dup[i]:
		case stale[i]:
			if valid(s.V[i]) {
				run = append(run, i)
			}
		default:
			flush()
		}
	}
	flush()
	return out
}
