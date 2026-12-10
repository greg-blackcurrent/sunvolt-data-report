package detect

import (
	"math"
	"testing"
)

// steady returns n readings 30 s apart of a counter moving at kw from 1000 kWh, shown to 0.1 kWh, with the
// matching instantaneous power.
func steady(n int, kw float64) Series {
	s := Series{T: make([]int64, n), V: make([]float64, n), P: make([]float64, n)}
	for i := range n {
		s.T[i] = 1_700_000_000_000 + int64(i)*30_000
		s.V[i] = math.Floor((1000+kw*float64(i)*30/3600)*10) / 10
		s.P[i] = kw
	}
	return s
}

func run(s Series, limit float64) []Event {
	return Counter(s, CleanInst(s, limit), limit)
}

func only(t *testing.T, evs []Event, class, level, by string) Event {
	t.Helper()
	if len(evs) != 1 {
		t.Fatalf("got %d events, want 1: %+v", len(evs), evs)
	}
	e := evs[0]
	if e.Class != class || e.Level != level || e.DetectedBy != by {
		t.Fatalf("got %s/%s/%s, want %s/%s/%s: %+v", e.Class, e.Level, e.DetectedBy, class, level, by, e)
	}
	return e
}

func TestClean(t *testing.T) {
	if evs := run(steady(500, 60), 112); len(evs) != 0 {
		t.Fatalf("steady counter: got %+v", evs)
	}
}

func TestZeroRun(t *testing.T) {
	s := steady(500, 60)
	for i := 100; i < 103; i++ {
		s.V[i], s.P[i] = 0, 0
	}
	e := only(t, run(s, 112), "zero", "short", "value")
	if e.I0 != 100 || e.I1 != 102 || e.Readings != 3 {
		t.Fatalf("got %+v", e)
	}
}

func TestLeadingZeros(t *testing.T) {
	s := steady(500, 60)
	for i := range 200 {
		s.V[i] = 0
	}
	only(t, run(s, 112), "zero_leading", "long", "value")
}

func TestMax64(t *testing.T) {
	s := steady(500, 60)
	s.V[200] = 1.9e17
	only(t, run(s, 112), "max64", "single", "value")
}

func TestSingleBlip(t *testing.T) {
	s := steady(500, 60)
	s.V[200] += 6000
	e := only(t, run(s, 112), "blip", "single", "rate")
	if e.T1 != s.T[201] || math.Abs(e.KWh-6000) > 1 {
		t.Fatalf("got %+v", e)
	}
}

func TestShortAndLongBlips(t *testing.T) {
	s := steady(2000, 60)
	for i := 100; i < 110; i++ { // 5 minutes
		s.V[i] -= 500
	}
	for i := 1000; i < 1200; i++ { // 100 minutes
		s.V[i] += 3000
	}
	evs := run(s, 112)
	if len(evs) != 2 || evs[0].Level != "short" || evs[1].Level != "long" || evs[0].Readings != 10 {
		t.Fatalf("got %+v", evs)
	}
}

func TestReset(t *testing.T) {
	s := steady(500, 60)
	for i := 200; i < 500; i++ {
		s.V[i] -= 900
	}
	e := only(t, run(s, 112), "reset", "", "rate")
	if math.Abs(e.KWh+900) > 1 {
		t.Fatalf("got %+v", e)
	}
}

func TestJump(t *testing.T) {
	s := steady(500, 60)
	for i := 200; i < 500; i++ {
		s.V[i] += 900
	}
	only(t, run(s, 112), "jump", "", "rate")
}

// A +8 kWh blip over 10 minutes is well inside a 112 kW rate limit (18.7 kWh), but instantaneous power says
// only 10 kWh was produced.
func TestEnergyCatchesSmallBlip(t *testing.T) {
	s := steady(500, 60)
	for i := 200; i < 220; i++ {
		s.V[i] += 8
	}
	e := only(t, run(s, 112), "blip", "short", "energy")
	if e.I0 != 200 || e.Readings != 20 {
		t.Fatalf("got %+v", e)
	}

	// Without instantaneous power the rise passes the rate limit. Only the fall back is seen, as a "down" blip
	// in the wrong place.
	for i := range s.P {
		s.P[i] = math.NaN()
	}
	e = only(t, run(s, 112), "blip", "short", "rate")
	if e.I0 != 220 || e.Detail["dir"] != "down" {
		t.Fatalf("rate only: got %+v", e)
	}
}

// A counter that holds for a few readings and then catches up is normal.
func TestHoldAndCatchUp(t *testing.T) {
	s := steady(500, 100)
	for i := 0; i+4 < 500; i += 4 {
		for k := 1; k < 4; k++ {
			s.V[i+k] = s.V[i]
		}
	}
	if evs := run(s, 112); len(evs) != 0 {
		t.Fatalf("got %+v", evs)
	}
}

func TestSync(t *testing.T) {
	s := steady(2000, 60)
	p := CleanInst(s, 112)
	if _, ranges, _ := Sync(s, p, nil); len(ranges) != 0 {
		t.Fatalf("in sync: got %+v", ranges)
	}

	// Instantaneous power reads 40% high for 2 hours: one merged range.
	for i := 600; i < 840; i++ {
		p[i] = 84
	}
	windows, ranges, _ := Sync(s, p, nil)
	if len(ranges) != 1 {
		t.Fatalf("got %d ranges: %+v", len(ranges), ranges)
	}
	r := ranges[0]
	if r.T0 > s.T[600] || r.T1 < s.T[839] || r.KWh < 40 || r.KWh > 56 {
		t.Fatalf("range %+v, from %d to %d", r, s.T[600], s.T[839])
	}
	if len(windows) == 0 {
		t.Fatal("no windows stored")
	}

	// A single bad 5 minutes flags overlapping windows but isn't a range.
	p = CleanInst(s, 112)
	for i := 600; i < 610; i++ {
		p[i] = 110
	}
	if _, ranges, _ := Sync(s, p, nil); len(ranges) != 0 {
		t.Fatalf("short glitch: got %+v", ranges)
	}

	// Windows touching a counter anomaly are skipped.
	p = CleanInst(s, 112)
	for i := 600; i < 840; i++ {
		p[i] = 84
	}
	anomaly := []Event{{I0: 500, I1: 900}}
	if _, ranges, _ := Sync(s, p, anomaly); len(ranges) != 0 {
		t.Fatalf("inside anomaly: got %+v", ranges)
	}
}

// A counter that steadily reads 3x its instantaneous power (a site meter shared by three units) is "scaled":
// it isn't out of sync, but a change from that ratio is.
func TestSyncScaledBaseline(t *testing.T) {
	s := steady(2000, 60)
	p := CleanInst(s, 112)
	for i := range p {
		p[i] = 20
	}
	_, ranges, base := Sync(s, p, nil)
	if base.Kind != "scaled" || math.Abs(base.Ratio-1.0/3) > 0.02 {
		t.Fatalf("baseline %+v", base)
	}
	if len(ranges) != 0 {
		t.Fatalf("steady ratio: got %+v", ranges)
	}
	// Instantaneous power reads the counter's full 60 kW for 2 hours: one range against the 1/3 baseline.
	for i := 600; i < 840; i++ {
		p[i] = 60
	}
	if _, ranges, _ := Sync(s, p, nil); len(ranges) != 1 {
		t.Fatalf("change from baseline: got %d ranges: %+v", len(ranges), ranges)
	}
}

// Instantaneous power that is always 0 doesn't measure the counter: no reference, so no ranges.
func TestSyncNoReference(t *testing.T) {
	s := steady(2000, 60)
	p := CleanInst(s, 112)
	for i := range p {
		p[i] = 0
	}
	_, ranges, base := Sync(s, p, nil)
	if base.Kind != "no_reference" || len(ranges) != 0 {
		t.Fatalf("baseline %+v, ranges %+v", base, ranges)
	}
}

// Battery-style noise: instantaneous power 20% off for an hour at modest power isn't flagged.
func TestSyncToleratesSmallDifferences(t *testing.T) {
	s := steady(2000, 20)
	p := CleanInst(s, 56)
	for i := 600; i < 720; i++ {
		p[i] = 24
	}
	if _, ranges, base := Sync(s, p, nil); len(ranges) != 0 || base.Kind != "normal" {
		t.Fatalf("baseline %+v, ranges %+v", base, ranges)
	}
}

// When instantaneous power reads 0 but the counter moves at a plausible rate and keeps its level, the
// instantaneous power is wrong: no counter event (Sync reports the range).
func TestEnergyStepThatStays(t *testing.T) {
	s := steady(500, 60)
	for i := 200; i < 230; i++ {
		s.P[i] = 0.001
	}
	if evs := run(s, 112); len(evs) != 0 {
		t.Fatalf("got %+v", evs)
	}
}

// A counter that switches to a garbage scale (NZGB-Hastings import, about 1.36e15) is invalid from then on:
// one overflow event, not hundreds of jumps.
func TestGarbageScale(t *testing.T) {
	s := steady(500, 60)
	for i := 200; i < 500; i++ {
		s.V[i] = 1.3e15 + float64(i)*2.8e10
	}
	e := only(t, run(s, 112), "wrap32", "long", "value")
	if e.Readings != 300 {
		t.Fatalf("got %+v", e)
	}
}

// Steps at a smaller scale that keep coming less than an hour apart merge into one jump.
func TestJumpsMerge(t *testing.T) {
	s := steady(500, 60)
	for i := 200; i < 500; i++ {
		s.V[i] += float64(i-199) * 1000
	}
	e := only(t, run(s, 112), "jump", "", "rate")
	if e.Readings != 300 || len(e.Idx) != 300 {
		t.Fatalf("got %+v", e)
	}
}
