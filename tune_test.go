package main

import (
	"errors"
	"math"
	"math/rand"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testTuner(t *testing.T, start, lo, hi int) *tuner {
	t.Helper()
	st, err := openStore(filepath.Join(t.TempDir(), "hive.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	c := &Config{}
	c.Governor.MaxParallel = start
	c.Tune = TuneConfig{Enabled: true, Min: lo, Max: hi}
	c.tuneDefaults()
	if err := c.Tune.validate(); err != nil {
		t.Fatal(err)
	}
	tu := newTuner(c, st)
	tu.pressure = func() (float64, float64, error) { return 5, 0, nil }
	tu.output = func(_, _ time.Time) (float64, float64, error) { return 0, 0, nil }
	return tu
}

var tuneT0 = time.Unix(1_800_000_000, 0)

// The whole loop against a host whose output stops growing at 10 agents, with
// the noise of counting about 40 runs an hour: it must spend the second week
// near the knee, from either side.
func TestTuneFindsTheKnee(t *testing.T) {
	for _, start := range []int{4, 18} {
		inside, all := 0, 0
		for seed := int64(0); seed < 10; seed++ {
			rnd := rand.New(rand.NewSource(seed))
			tu := testTuner(t, start, 2, 20)
			tu.output = func(_, _ time.Time) (float64, float64, error) {
				want := 4.4 * math.Min(float64(tu.limit), 10)
				return want + rnd.NormFloat64()*math.Sqrt(want), 0, nil
			}
			for m := 0; m < 14*24*60; m += 2 {
				tu.tick(tuneT0.Add(time.Duration(m)*time.Minute), tu.limit, 3)
				if tu.limit < 2 || tu.limit > 20 {
					t.Fatalf("limit %d out of bounds", tu.limit)
				}
				if m >= 7*24*60 {
					all++
					if tu.limit >= 8 && tu.limit <= 12 {
						inside++
					}
				}
			}
		}
		if share := float64(inside) / float64(all); share < 0.75 {
			t.Errorf("start %d: %.0f%% of the second week at 8 to 12 agents, want 75%%", start, 100*share)
		} else {
			t.Logf("start %d: %.0f%% of the second week at 8 to 12 agents", start, 100*share)
		}
	}
}

func TestTuneHoldsWithoutWaitingWork(t *testing.T) {
	tu := testTuner(t, 6, 2, 12)
	for m := 0; m < 3*24*60; m += 2 {
		tu.tick(tuneT0.Add(time.Duration(m)*time.Minute), 3, 0)
	}
	if tu.limit != 6 {
		t.Fatalf("limit moved to %d with no work waiting", tu.limit)
	}
}

func TestTuneCutsUnderPressureAndRecovers(t *testing.T) {
	tu := testTuner(t, 12, 4, 12)
	disk := 80.0
	tu.pressure = func() (float64, float64, error) { return disk, 0, nil }
	at := tuneT0
	step := func(d time.Duration) {
		for end := at.Add(d); at.Before(end); at = at.Add(time.Minute) {
			tu.tick(at, tu.limit, 1)
		}
	}
	step(time.Minute)
	if tu.limit != 9 || tu.target != 12 {
		t.Fatalf("after the first reading: limit %d target %d, want 9 and 12", tu.limit, tu.target)
	}
	step(9 * time.Minute)
	if tu.limit != 9 {
		t.Fatalf("cut twice within 10 minutes: %d", tu.limit)
	}
	step(2 * time.Hour)
	if tu.limit != 4 {
		t.Fatalf("limit %d under lasting pressure, want the floor 4", tu.limit)
	}
	disk = 50 // below the threshold, not calm
	step(time.Hour)
	if tu.limit != 4 {
		t.Fatalf("raised to %d without a calm host", tu.limit)
	}
	disk = 10
	step(17 * time.Minute)
	if tu.limit != 6 {
		t.Fatalf("limit %d after 15 calm minutes, want one step up to 6", tu.limit)
	}
	step(2 * time.Hour)
	if tu.limit != 12 {
		t.Fatalf("limit %d, want back at the target 12", tu.limit)
	}
	if s, _ := tu.store.tuneSamples(time.Time{}); len(s) > 1 {
		t.Fatalf("%d samples: hours below the target were measured", len(s))
	}
}

func TestTuneMemoryPressureCuts(t *testing.T) {
	tu := testTuner(t, 8, 2, 8)
	tu.pressure = func() (float64, float64, error) { return 0, 20, nil }
	tu.tick(tuneT0, 8, 0)
	if tu.limit != 6 {
		t.Fatalf("limit %d, want 6", tu.limit)
	}
}

func TestTuneHoldsWhenPressureIsUnreadable(t *testing.T) {
	tu := testTuner(t, 6, 2, 12)
	tu.pressure = func() (float64, float64, error) { return 0, 0, errors.New("no psi") }
	for m := 0; m < 2*24*60; m += 2 {
		tu.tick(tuneT0.Add(time.Duration(m)*time.Minute), 6, 5)
	}
	if s, _ := tu.store.tuneSamples(time.Time{}); tu.limit != 6 || len(s) != 0 {
		t.Fatalf("limit %d, %d samples; want it to hold at 6 and measure nothing", tu.limit, len(s))
	}
}

func TestTuneKeepsItsChoiceOverARestart(t *testing.T) {
	tu := testTuner(t, 6, 2, 12)
	tu.set(tuneT0, 10, 7, "test")
	c := &Config{Tune: tu.cfg}
	c.Governor.MaxParallel = 6
	if again := newTuner(c, tu.store); again.target != 10 || again.limit != 10 {
		t.Fatalf("restarted at %d/%d, want 10", again.limit, again.target)
	}
	c.Tune.Max = 8 // a lower ceiling wins over what was stored
	if again := newTuner(c, tu.store); again.limit != 8 {
		t.Fatalf("restarted at %d, want the ceiling 8", again.limit)
	}
}

func TestTuneOffAndBounds(t *testing.T) {
	c := &Config{}
	c.Governor.MaxParallel = 14
	c.tuneDefaults()
	if newTuner(c, nil) != nil {
		t.Fatal("the tuner runs without [tune].enabled")
	}
	if c.Tune.Max != 14 || c.Tune.Min != 7 {
		t.Fatalf("default bounds %d to %d, want 7 to 14", c.Tune.Min, c.Tune.Max)
	}
	for _, bad := range []TuneConfig{
		{Enabled: true, Min: 5, Max: 4, Step: 1, IOHigh: 60, MemHigh: 10},
		{Enabled: true, Min: 1, Max: 4, Step: -1, IOHigh: 60, MemHigh: 10},
		{Enabled: true, Min: 1, Max: 4, Step: 1, IOHigh: math.NaN(), MemHigh: 10},
		{Enabled: true, Min: 1, Max: 4, Step: 1, IOHigh: 60, MemHigh: 101},
	} {
		if bad.validate() == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

func TestParsePressure(t *testing.T) {
	v, err := parsePressure("some avg10=1.00 avg60=27.31 avg300=21.00 total=5\nfull avg10=0.00 avg60=9.00 avg300=0.00 total=1\n")
	if err != nil || v != 27.31 {
		t.Fatalf("%v %v", v, err)
	}
	for _, s := range []string{"", "full avg60=1", "some avg10=1", "some avg60=x", "some avg60=NaN"} {
		if _, err := parsePressure(s); err == nil {
			t.Errorf("accepted %q", s)
		}
	}
}

func TestTuneOutputCountsTheWindow(t *testing.T) {
	st := testTuner(t, 2, 1, 2).store
	b, err := st.Ensure("o/r", 1, "x", "o/r#1")
	if err != nil {
		t.Fatal(err)
	}
	b.Stage = StMerged
	if err := st.Save(b); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for i, r := range []struct {
		role, status string
		at           time.Time
	}{{"worker", "succeeded", now}, {"worker", "succeeded", now.Add(-3 * time.Hour)}, {"worker", "cancelled", now}, {"reviewer", "succeeded", now}} {
		if _, err := st.db.Exec(`INSERT INTO runs (id, bead_id, role, agent_cli, started_at, finished_at, status) VALUES (?, ?, ?, 'a', 0, ?, ?)`,
			i, b.ID, r.role, r.at.Unix(), r.status); err != nil {
			t.Fatal(err)
		}
	}
	done, merged, err := st.tuneOutput(now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil || done != 0.5 || merged != 0.5 {
		t.Fatalf("done %v merged %v err %v, want one of each in two hours", done, merged, err)
	}
}

// The governor obeys the tuner's limit and counts what waited.
func TestGovernorCountsWorkWithoutASlot(t *testing.T) {
	r := newRig(t, "pr-hold")
	g := r.a.gov
	r.a.cfg.Governor.MaxParallel = 1
	g.jobs["other"] = &Job{Bead: "other", Role: "worker"}
	b, err := r.a.store.Ensure("o/r", 9, "x", "o/r#9")
	if err != nil {
		t.Fatal(err)
	}
	if g.dispatch(t.Context(), candidate{bead: b, role: "worker"}) || g.unslotted != 1 {
		t.Fatalf("dispatched past the limit, or %d waiting counted, want 1", g.unslotted)
	}
}

func TestPrintTune(t *testing.T) {
	var out strings.Builder
	if err := printTune(&out, []tuneSample{{Limit: 8, Busy: 1, Running: 7.5, Done: 40, Merged: 17, IO: 20}, {Limit: 8, Busy: 0.1}, {Limit: 10, Busy: 0}}); err != nil {
		t.Fatal(err)
	}
	if s := out.String(); !strings.Contains(s, "7.5") || !strings.Contains(s, "40.0") || strings.Contains(s, "NaN") {
		t.Fatal(s)
	}
}
