// Package clean turns one system's raw lifetime counters into a cleaned dataset: each reading of each counter
// gets a flag, a cleaned value (or none) and the offset applied to it, and each reset, rewind or jump becomes a
// stitch that a person can confirm or reject. The rules are in docs/clean-dataset-plan.md.
package clean

import (
	"math"
	"slices"

	"github.com/blackcurrent-energy/BlackcurrentPortal/tools/data-debugger/detect"
)

const (
	// InstFillMinCoverage, InstFillMaxDiff: a bad span is filled from instantaneous power when it covers at
	// least this share of the span, and the integrated energy is within this share of what the counter moved.
	InstFillMinCoverage = 0.9
	InstFillMaxDiff     = 0.25
	// InstFillFlatKWh: below this, a span where both the counter and instantaneous power barely moved (night)
	// is filled flat from instantaneous power, as the ratio test means nothing.
	InstFillFlatKWh = 0.5
	// LinearMaxMs is the longest bad span filled linearly when instantaneous power can't be used.
	LinearMaxMs = 3600e3
	// WholeRecordMin: when this many counters on one reading are bad, all of them are.
	WholeRecordMin = 2
	// UsedMinShare: a counter is part of the dataset only when at least this share of its readings are valid.
	// Sub-units often report import and export as 0 for good (the site meter belongs to the site total), with
	// a handful of stray values; counting those zeros as bad would make every reading bad by the whole-record
	// rule (FLO-ETC50: 5 valid import values in 1.48 million readings).
	UsedMinShare = 0.1
	// WholeRecordMaxRunMs: a counter's run of zero or missing readings this long or longer is the counter not
	// being reported (Kaiwaiwai-Farms-1 import and export from 2026-09-13 on), not a failed read. It is still
	// invalid for that counter, but doesn't make the rest of the record bad.
	WholeRecordMaxRunMs = 3600e3
)

// Flags, one per reading and counter.
const (
	OK            = "ok"
	Duplicate     = "duplicate"
	Invalid       = "invalid"
	Blip          = "blip"
	Stale         = "stale"
	Deleted       = "deleted"
	FilledInst    = "filled_inst"
	Interpolated  = "interpolated"
	Gap           = "gap"
	Reset         = "reset"
	Rewind        = "rewind"
	Jump          = "jump"
	Commissioning = "commissioning"
)

// Decisions a person can make about a stitch.
const (
	Confirm = "confirm"
	Reject  = "reject"
)

// Input is one system: every counter, in metric order, over the same readings.
type Input struct {
	T []int64     // epoch ms, ascending
	V [][]float64 // counter kWh per metric, NaN where a reading lacks it
	P [][]float64 // instantaneous kW per metric, NaN where missing
	// Limits is each metric's power limit (kW), from system_rating.
	Limits []float64
	// InstFill says whether a metric's instantaneous power tracks its counter (sync_baseline kind "normal"), so
	// it can fill bad spans.
	InstFill []bool
	// Review holds decisions on stitches, by metric index and the stitch's start time (epoch ms).
	Review map[ReviewKey]string
}

// ReviewKey identifies a stitch across runs.
type ReviewKey struct {
	Metric int
	Start  int64
}

// Reading is one reading of one counter.
type Reading struct {
	Raw    float64 // NaN when the reading lacks the counter
	Value  float64 // NaN when there is no usable value (gap, deleted, duplicate, commissioning)
	Flag   string
	Offset float64
}

// Stitch is a reset, rewind or jump that an offset carries the cleaned counter across.
type Stitch struct {
	Metric     int
	Class      string // reset, rewind, jump
	T0, T1     int64
	Steps      int
	KWh        float64 // raw size of the step(s)
	Offset     float64 // offset added by this stitch; 0 when rejected
	DetectedBy string
	Status     string // unreviewed, confirmed, rejected
	Detail     map[string]any
}

// Result is the cleaned system.
type Result struct {
	Used     []bool      // whether each metric is reported (see UsedMinShare); unused ones have no readings
	Readings [][]Reading // per metric, aligned with Input.T (nil for unused metrics)
	Stitches []Stitch
	// GuardHits counts cleaned values the monotonic guard had to raise by more than the counter's slack: a
	// rule missed something. Clamped counts smaller wobbles (out-of-order records within the slack).
	GuardHits, Clamped int
}

func valid(x float64) bool { return x > 0 && x < detect.Huge }

func bad(flag string) bool { return flag == Invalid || flag == Blip || flag == Stale }

// System cleans one system.
func System(in Input) Result {
	n, nm := len(in.T), len(in.V)
	res := Result{Used: make([]bool, nm), Readings: make([][]Reading, nm)}
	dup, stale := detect.SystemMasks(in.T, in.V)
	skip := make([]bool, n)
	for i := range skip {
		skip[i] = dup[i] || stale[i]
	}

	// 1. Flags from the detector, counter by counter.
	events := make([][]detect.Event, nm)
	clean := make([][]float64, nm)
	for k := range nm {
		nValid, nAll := 0, 0
		for i, x := range in.V[k] {
			if dup[i] {
				continue
			}
			nAll++
			if valid(x) {
				nValid++
			}
		}
		res.Used[k] = nValid > 0 && float64(nValid) >= UsedMinShare*float64(nAll)
		if !res.Used[k] {
			continue
		}
		s := detect.Series{T: in.T, V: in.V[k], P: in.P[k], Skip: skip}
		clean[k] = detect.CleanInst(s, in.Limits[k])
		events[k] = detect.Counter(s, clean[k], in.Limits[k])
		rs := make([]Reading, n)
		first := -1
		for i, x := range in.V[k] {
			rs[i] = Reading{Raw: x, Value: math.NaN(), Flag: OK}
			if first < 0 && valid(x) && !skip[i] {
				first = i
			}
			switch {
			case dup[i]:
				rs[i].Flag = Duplicate
			case first < 0 || i < first:
				rs[i].Flag = Commissioning
			case stale[i]:
				rs[i].Flag = Stale
			case !valid(x):
				rs[i].Flag = Invalid
			}
		}
		for _, e := range events[k] {
			switch e.Class {
			case "blip", "wrap32":
				for _, i := range e.Idx {
					if rs[i].Flag == OK {
						rs[i].Flag = map[bool]string{true: Blip, false: Invalid}[e.Class == "blip"]
					}
				}
			case "reset", "rewind", "jump":
				for _, i := range e.Idx {
					if rs[i].Flag == OK {
						rs[i].Flag = e.Class
					}
				}
			}
		}
		res.Readings[k] = rs
	}

	// 2. Whole-record rule: when 2 or more counters on a reading are bad, all are. A long run of zero or missing
	// readings is a counter that isn't being reported, so it doesn't count.
	notReported := make([][]bool, nm)
	for k := range nm {
		if res.Used[k] {
			notReported[k] = longRuns(in.T, in.V[k], dup)
		}
	}
	for i := range n {
		nbad := 0
		for k := range nm {
			if res.Used[k] && bad(res.Readings[k][i].Flag) && !notReported[k][i] {
				nbad++
			}
		}
		if nbad < WholeRecordMin {
			continue
		}
		for k := range nm {
			if res.Used[k] && res.Readings[k][i].Flag == OK {
				res.Readings[k][i].Flag = Blip
			}
		}
	}

	// 3. Offsets and stitches, then fill bad spans, then the monotonic guard.
	for k := range nm {
		if !res.Used[k] {
			continue
		}
		ig := integrate(in.T, clean[k])
		res.Stitches = append(res.Stitches, stitch(in, k, res.Readings[k], events[k], ig)...)
		fill(in, k, res.Readings[k], ig)
		g, c := guard(in.V[k], res.Readings[k])
		res.GuardHits += g
		res.Clamped += c
	}
	return res
}

// stitch walks a counter in time order, giving good readings their cleaned value (raw plus the running offset)
// and deciding each reset, rewind or jump. A stitch that isn't rejected moves the offset so the cleaned counter
// carries on from where it should be: the last good value plus the energy instantaneous power shows since,
// where that is clean. A rejected reset or rewind gets no offset, and the counter is treated as bad until it
// climbs back to where it was. A rejected jump is taken as real energy.
func stitch(in Input, k int, rs []Reading, events []detect.Event, ig integral) []Stitch {
	steps := map[int]*Stitch{} // step reading -> its stitch
	var out []Stitch
	for _, e := range events {
		if e.Class != "reset" && e.Class != "rewind" && e.Class != "jump" {
			continue
		}
		status := "unreviewed"
		switch in.Review[ReviewKey{k, e.T0}] {
		case Confirm:
			status = "confirmed"
		case Reject:
			status = "rejected"
		}
		out = append(out, Stitch{Metric: k, Class: e.Class, T0: e.T0, T1: e.T1, Steps: len(e.Idx), KWh: e.KWh,
			DetectedBy: e.DetectedBy, Status: status, Detail: e.Detail})
	}
	for si, e := 0, 0; e < len(events); e++ {
		ev := events[e]
		if ev.Class != "reset" && ev.Class != "rewind" && ev.Class != "jump" {
			continue
		}
		for _, i := range ev.Idx {
			steps[i] = &out[si]
		}
		si++
	}

	slack := max(detect.MinSlackKWh, detect.Resolution(in.V[k])*1.05)
	offset := 0.0
	lastI, last := -1, math.NaN() // last good reading and its cleaned value
	recovering := false           // after a rejected reset: bad until the counter is back to `last`
	for i := range rs {
		r := &rs[i]
		r.Offset = offset
		switch {
		case r.Flag == Duplicate || r.Flag == Commissioning || bad(r.Flag):
			continue
		case recovering:
			if r.Raw+offset >= last-slack {
				recovering = false
			} else {
				r.Flag = Blip
				continue
			}
		}
		if st, ok := steps[i]; ok {
			if st.Status == "rejected" {
				r.Flag = OK
				if st.Class != "jump" && lastI >= 0 && r.Raw+offset < last-slack {
					recovering = true
					r.Flag = Blip
					continue
				}
			} else if lastI >= 0 {
				expected, source := last, "last"
				if e, cov := ig.between(lastI, i); cov >= detect.EnergyMinCoverage {
					expected, source = last+e, "inst"
				}
				delta := expected - (r.Raw + offset)
				offset += delta
				st.Offset += delta
				if st.Detail == nil {
					st.Detail = map[string]any{}
				}
				st.Detail["offset_from"] = source
				r.Offset = offset
			}
		}
		r.Value = r.Raw + offset
		lastI, last = i, r.Value
	}
	return out
}

// integral is the running integral of instantaneous power over intervals no longer than detect.MaxGapMs with
// both ends valid, and the time it covers, at each reading.
type integral struct {
	t        []int64
	e, cover []float64
}

func integrate(t []int64, p []float64) integral {
	in := integral{t: t, e: make([]float64, len(t)), cover: make([]float64, len(t))}
	for i := 1; i < len(t); i++ {
		in.e[i], in.cover[i] = in.e[i-1], in.cover[i-1]
		dt := float64(t[i] - t[i-1])
		if dt <= detect.MaxGapMs && !math.IsNaN(p[i]) && !math.IsNaN(p[i-1]) {
			in.e[i] += (p[i] + p[i-1]) / 2 * dt / 3600e3
			in.cover[i] += dt
		}
	}
	return in
}

// between is the energy (kWh) from reading a to reading b, and the share of that time covered.
func (in integral) between(a, b int) (kwh, coverage float64) {
	if b <= a || in.t[b] <= in.t[a] {
		return 0, 1
	}
	return in.e[b] - in.e[a], (in.cover[b] - in.cover[a]) / float64(in.t[b]-in.t[a])
}

// fill gives each bad span a value, or none. A span is the bad readings between two good ones (duplicates are
// left out of the dataset and don't break a span). A single bad reading is deleted. A longer span is filled
// from instantaneous power where it can be trusted, else linearly if it lasts an hour or less, else it's a gap.
// Readings that don't exist (outages) are never filled: only bad readings get values.
func fill(in Input, k int, rs []Reading, ig integral) {
	t := in.T
	good := func(i int) bool { return !math.IsNaN(rs[i].Value) && !bad(rs[i].Flag) }
	for i := 0; i < len(rs); {
		if !bad(rs[i].Flag) {
			i++
			continue
		}
		var span []int
		j := i
		for ; j < len(rs) && (bad(rs[j].Flag) || rs[j].Flag == Duplicate); j++ {
			if rs[j].Flag != Duplicate {
				span = append(span, j)
			}
		}
		a := i - 1
		for a >= 0 && rs[a].Flag == Duplicate {
			a--
		}
		b := j
		i = j
		switch {
		case len(span) == 1:
			rs[span[0]].Flag = Deleted
			continue
		case a < 0 || b >= len(rs) || !good(a) || !good(b):
			setFlag(rs, span, Gap)
			continue
		}
		A, B := rs[a].Value, rs[b].Value
		if in.InstFill[k] {
			e, cov := ig.between(a, b)
			flat := B-A <= InstFillFlatKWh && e <= InstFillFlatKWh
			if cov >= InstFillMinCoverage && (flat || math.Abs(e-(B-A)) <= InstFillMaxDiff*(B-A)) {
				for _, s := range span {
					part, _ := ig.between(a, s)
					if e > 0 {
						rs[s].Value = A + (B-A)*part/e
					} else {
						rs[s].Value = A
					}
					rs[s].Flag = FilledInst
				}
				continue
			}
		}
		if float64(t[b]-t[a]) <= LinearMaxMs {
			for _, s := range span {
				rs[s].Value = A + (B-A)*float64(t[s]-t[a])/float64(t[b]-t[a])
				rs[s].Flag = Interpolated
			}
			continue
		}
		setFlag(rs, span, Gap)
	}
}

// longRuns marks the readings in runs of zero or missing values lasting at least WholeRecordMaxRunMs.
// Duplicates neither start nor break a run.
func longRuns(t []int64, v []float64, dup []bool) []bool {
	out := make([]bool, len(v))
	var run []int
	flush := func() {
		if len(run) > 0 && float64(t[run[len(run)-1]]-t[run[0]]) >= WholeRecordMaxRunMs {
			for _, i := range run {
				out[i] = true
			}
		}
		run = run[:0]
	}
	for i, x := range v {
		switch {
		case dup[i]:
		case x == 0 || math.IsNaN(x):
			run = append(run, i)
		default:
			flush()
		}
	}
	flush()
	return out
}

func setFlag(rs []Reading, idx []int, flag string) {
	for _, i := range idx {
		rs[i].Flag = flag
		rs[i].Value = math.NaN()
	}
}

// guard keeps the cleaned counter from ever going down. It returns how many values it raised by more than the
// counter's slack (hits: a rule missed something) and by less (clamped: out-of-order records within the slack).
func guard(raw []float64, rs []Reading) (hits, clamped int) {
	slack := max(detect.MinSlackKWh, detect.Resolution(raw)*1.05)
	prev := math.Inf(-1)
	for i := range rs {
		v := rs[i].Value
		if math.IsNaN(v) {
			continue
		}
		if v < prev {
			if prev-v > slack {
				hits++
			} else {
				clamped++
			}
			rs[i].Value = prev
			continue
		}
		prev = v
	}
	return hits, clamped
}

// Flags lists every flag, in a stable order for reports.
var Flags = []string{OK, Duplicate, Invalid, Blip, Stale, Deleted, FilledInst, Interpolated, Gap, Reset, Rewind,
	Jump, Commissioning}

// IsFlag reports whether f is a known flag.
func IsFlag(f string) bool { return slices.Contains(Flags, f) }
