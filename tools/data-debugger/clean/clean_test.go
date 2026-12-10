package clean

import (
	"compress/gzip"
	"encoding/csv"
	"encoding/json"
	"math"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/blackcurrent-energy/BlackcurrentPortal/tools/data-debugger/detect"
)

// The fixtures are real slices of sunvolt-2026-12-08.duckdb: epoch ms, the five counters, then the five
// instantaneous powers (kW), in metric order (solar, charge, discharge, import, export). systems.json holds
// each system's limits and whether its instantaneous power may fill gaps (sync_baseline kind normal).
// testdata/fixtures.sh rebuilds them.

const (
	solar = iota
	charge
	discharge
	imp
	exp
)

func load(t *testing.T, file, system string) Input {
	t.Helper()
	f, err := os.Open("testdata/" + file + ".csv.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	recs, err := csv.NewReader(z).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	in := Input{V: make([][]float64, 5), P: make([][]float64, 5)}
	num := func(s string) float64 {
		if s == "" {
			return math.NaN()
		}
		x, err := strconv.ParseFloat(s, 64)
		if err != nil {
			t.Fatal(err)
		}
		return x
	}
	for _, r := range recs {
		ms, _ := strconv.ParseInt(r[0], 10, 64)
		in.T = append(in.T, ms)
		for k := range 5 {
			in.V[k] = append(in.V[k], num(r[1+k]))
			in.P[k] = append(in.P[k], num(r[6+k]))
		}
	}
	b, err := os.ReadFile("testdata/systems.json")
	if err != nil {
		t.Fatal(err)
	}
	var systems []struct {
		Name     string
		Limits   []float64
		InstFill []bool `json:"inst_fill"`
	}
	if err := json.Unmarshal(b, &systems); err != nil {
		t.Fatal(err)
	}
	for _, s := range systems {
		if s.Name == system {
			in.Limits, in.InstFill = s.Limits, s.InstFill
		}
	}
	if in.Limits == nil {
		t.Fatalf("no system %s", system)
	}
	return in
}

var nz, _ = time.LoadLocation("Pacific/Auckland")

// at returns the index of the reading at an NZ time given to the second.
func at(t *testing.T, in Input, s string) int {
	t.Helper()
	want, err := time.ParseInLocation(time.DateTime, s, nz)
	if err != nil {
		t.Fatal(err)
	}
	for i, ms := range in.T {
		if ms/1000 == want.Unix() {
			return i
		}
	}
	t.Fatalf("no reading at %s", s)
	return -1
}

// monotonic checks every used counter's cleaned values never go down, and the guard wasn't needed.
func monotonic(t *testing.T, res Result) {
	t.Helper()
	if res.GuardHits != 0 {
		t.Errorf("guard hits: %d", res.GuardHits)
	}
	for k, rs := range res.Readings {
		prev := math.Inf(-1)
		for i, r := range rs {
			if math.IsNaN(r.Value) {
				continue
			}
			if r.Value < prev {
				t.Fatalf("metric %d falls at %d: %v < %v", k, i, r.Value, prev)
			}
			prev = r.Value
		}
	}
}

func usable(r Reading) bool { return !math.IsNaN(r.Value) }

// removed reports whether a reading's raw value was replaced: deleted, filled, or left as a gap. The flag
// records the outcome, not the reason (stale, blip, invalid).
func removed(r Reading) bool {
	switch r.Flag {
	case Deleted, FilledInst, Interpolated, Gap:
		return true
	}
	return false
}

// Pouarua-Farm-E, 2026-01-21 11:41:14: solar, charge and discharge rewind to their values from the first days
// of data and carry on counting. That's a stitch (not a long blip), and the cleaned counter carries on from
// where it was.
func TestRewind(t *testing.T) {
	in := load(t, "pfe-jan", "Pouarua-Farm-E")
	res := System(in)
	monotonic(t, res)
	i := at(t, in, "2026-01-21 11:41:14")
	for _, k := range []int{solar, charge, discharge} {
		if r := res.Readings[k][i]; !removed(r) {
			t.Errorf("metric %d at the rewind (a stale snapshot): kept %+v", k, r)
		}
	}
	var st *Stitch
	for s := range res.Stitches {
		x := &res.Stitches[s]
		if x.Metric == solar && x.T0 >= in.T[i] && x.T0 < in.T[i]+3600e3 {
			st = x
		}
	}
	if st == nil {
		t.Fatalf("no solar stitch within an hour of the rewind: %+v", res.Stitches)
	}
	if st.Class != "rewind" {
		t.Errorf("stitch class %s, want rewind", st.Class)
	}
	if st.Offset < 30 || st.Offset > 60 {
		t.Errorf("solar offset %.1f, want about the 35.7 kWh rewind plus a little production", st.Offset)
	}
	// a day later the cleaned solar counter is above where it was before the rewind
	j := at(t, in, "2026-01-22 10:46:03")
	if v := res.Readings[solar][j].Value; !(v > 49.1+st.Offset-5) {
		t.Errorf("cleaned solar on 22 Jan: %.1f", v)
	}
}

// Pouarua-Farm-E, 2026-01-22 11:30:56: solar and charge drop for one reading (2 s). The whole-record rule makes
// all five counters bad on that reading, and a single bad reading is deleted.
func TestSingleBlipWholeRecord(t *testing.T) {
	in := load(t, "pfe-jan", "Pouarua-Farm-E")
	res := System(in)
	i := at(t, in, "2026-01-22 11:30:56")
	for k := range 5 {
		if !res.Used[k] {
			continue
		}
		if r := res.Readings[k][i]; r.Flag != Deleted || usable(r) {
			t.Errorf("metric %d: flag %s value %v, want deleted", k, r.Flag, r.Value)
		}
	}
	if r := res.Readings[solar][i+1]; r.Flag != OK || r.Value < 116.9 {
		t.Errorf("reading after: %+v", r)
	}
}

// Pouarua-Farm-E, 2026-10-31 18:21:05 NZ: every counter goes back to a snapshot from 12 hours earlier for one
// reading, then returns.
func TestStaleBlip(t *testing.T) {
	in := load(t, "pfe-stale", "Pouarua-Farm-E")
	res := System(in)
	monotonic(t, res)
	i := at(t, in, "2026-10-31 18:21:05")
	for k := range 5 {
		if r := res.Readings[k][i]; res.Used[k] && (!removed(r) || r.Value == r.Raw) {
			t.Errorf("metric %d kept the stale reading: %+v", k, r)
		}
	}
	if len(res.Stitches) != 0 {
		t.Errorf("stitches: %+v", res.Stitches)
	}
}

// Mundtville-826, 2026-03-13: solar and charge go back to the same stale values 4 times in an hour.
func TestRepeatedStale(t *testing.T) {
	in := load(t, "mundt826", "Mundtville-826")
	res := System(in)
	monotonic(t, res)
	n := 0
	for _, r := range res.Readings[solar] {
		if removed(r) && r.Raw > 0 {
			n++
		}
	}
	if n < 4 {
		t.Errorf("stale solar readings: %d, want at least 4", n)
	}
	if len(res.Stitches) != 0 {
		t.Errorf("stitches: %+v", res.Stitches)
	}
}

// Bellevue-Farms, 2026-10-15 16:25:31: solar, charge and discharge read 429,496,7xx for one reading.
func TestOverflow(t *testing.T) {
	in := load(t, "bellevue", "Bellevue-Farms")
	res := System(in)
	monotonic(t, res)
	i := at(t, in, "2026-10-15 16:25:31")
	if r := res.Readings[solar][i]; usable(r) {
		t.Errorf("kept the overflow: %+v", r)
	}
	if len(res.Stitches) != 0 {
		t.Errorf("stitches: %+v", res.Stitches)
	}
}

// Rodger-Lamb, 2026-09-16 16:04:49, during commissioning: every counter jumps to foreign values (solar +3,401
// kWh) for two readings, then comes back. A blip of two readings, filled, with no stitch.
func TestCommissioningBlip(t *testing.T) {
	in := load(t, "rodger", "Rodger-Lamb")
	res := System(in)
	monotonic(t, res)
	for _, ts := range []string{"2026-09-16 16:04:49", "2026-09-16 16:05:10"} {
		if r := res.Readings[solar][at(t, in, ts)]; !removed(r) || r.Value > 2300 {
			t.Errorf("%s kept: %+v", ts, r)
		}
	}
	if len(res.Stitches) != 0 {
		t.Errorf("stitches: %+v", res.Stitches)
	}
}

// Pouarua-Farm-J, 2026-08-04 12:58:12: solar falls from 189.1 to 49.0 kWh (charge and discharge too) and
// carries on from there. It's stitched with an offset, and stays unreviewed until a person decides. Rejected,
// it gets no offset, and the counter is a gap until it climbs back.
func TestReset(t *testing.T) {
	in := load(t, "pfj", "Pouarua-Farm-J")
	res := System(in)
	monotonic(t, res)
	i := at(t, in, "2026-08-04 12:58:12")
	var st Stitch
	for _, s := range res.Stitches {
		if s.Metric == solar {
			st = s
		}
	}
	if st.Class != "reset" || st.T0 != in.T[i] || st.Status != "unreviewed" {
		t.Fatalf("solar stitch %+v", st)
	}
	if st.Offset < 140 || st.Offset > 145 {
		t.Errorf("offset %.1f, want the 140.1 kWh fall plus a little production", st.Offset)
	}
	if r := res.Readings[solar][i]; r.Flag != Reset || r.Value < 189.1 {
		t.Errorf("reset reading %+v", r)
	}
	in.Review = map[ReviewKey]string{{solar, st.T0}: Reject}
	res = System(in)
	monotonic(t, res)
	for _, s := range res.Stitches {
		if s.Metric == solar && (s.Status != "rejected" || s.Offset != 0) {
			t.Errorf("rejected stitch %+v", s)
		}
	}
	if r := res.Readings[solar][i]; usable(r) {
		t.Errorf("rejected reset reading kept: %+v", r)
	}
	in.Review = map[ReviewKey]string{{solar, st.T0}: Confirm}
	res = System(in)
	for _, s := range res.Stitches {
		if s.Metric == solar && (s.Status != "confirmed" || s.Offset < 140) {
			t.Errorf("confirmed stitch %+v", s)
		}
	}
}

// Pouarua-Farm-E export, 2026-09-04: single-reading spikes of +6,000 to +8,700 kWh, each deleted.
func TestExportSpikes(t *testing.T) {
	in := load(t, "pfe-export", "Pouarua-Farm-E")
	res := System(in)
	monotonic(t, res)
	spikes := 0
	for _, r := range res.Readings[exp] {
		if r.Raw > 0 && r.Flag == Deleted {
			spikes++
		}
	}
	if spikes < 5 {
		t.Errorf("deleted export readings: %d, want the 5 spikes on 4 Sep", spikes)
	}
	last := res.Readings[exp][len(res.Readings[exp])-1]
	if last.Value > 20000 {
		t.Errorf("spikes leaked into the cleaned total: %+v", last)
	}
}

// FLO sends extra records, some carrying the previous value. Those are duplicates.
func TestDuplicates(t *testing.T) {
	in := load(t, "flo", "FLO")
	dup, _ := detect.SystemMasks(in.T, in.V)
	n := 0
	for _, d := range dup {
		if d {
			n++
		}
	}
	if n == 0 {
		t.Error("no duplicates found in FLO's extra records")
	}
	res := System(in)
	monotonic(t, res)
}

// Baron-Farm export, 2026-09-11, commissioning: the counter starts at 78.2, flips to 0.03 and back, then counts
// up from 0.03. The flips are faults (not hidden by an inflated resolution), and the counter is stitched once.
func TestFlipFlop(t *testing.T) {
	in := load(t, "baron", "Baron-Farm")
	res := System(in)
	monotonic(t, res)
	if r := res.Readings[exp][at(t, in, "2026-09-11 13:41:30")]; !removed(r) {
		t.Errorf("first flip kept: %+v", r)
	}
	n := 0
	for _, s := range res.Stitches {
		if s.Metric == exp {
			n++
		}
	}
	if n != 1 {
		t.Errorf("export stitches: %d, want 1: %+v", n, res.Stitches)
	}
}
