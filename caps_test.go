package main

import (
	"strings"
	"testing"
	"time"
)

func TestCapsReportsTimeBoundByEachLimit(t *testing.T) {
	labelled := func(n int) *Issue {
		return &Issue{Number: n, Title: "x", Labels: []Label{{"hive/actionable"}}}
	}
	for _, tc := range []struct {
		name                  string
		openPRs, queued, para int
		openH, queueH, slotsH time.Duration
		by                    string
	}{
		{"open PR cap", 1, 5, 5, time.Minute, 0, 0, "open-prs"},
		{"queue cap", 5, 1, 5, 0, time.Minute, 0, "queue"},
		{"max_parallel", 5, 5, 1, 0, 0, time.Minute, "slots"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			gov := &r.a.cfg.Governor
			gov.MaxOpenPRs, gov.MaxQueued, gov.MaxParallel = tc.openPRs, tc.queued, tc.para
			r.fk.addRepo("o/idle")
			r.a.cfg.Forge.Repos = append(r.a.cfg.Forge.Repos, "o/idle")
			r.fk.issues[1] = labelled(1)
			if tc.openH > 0 {
				r.tick(t)
				r.fk.syncHeads(t, r.remote, "pending")
			}
			r.fk.issues[2] = labelled(2)
			r.a.gov.Tick(t.Context())
			// What a tick sees holds until the next one.
			r.a.gov.capAt = r.a.gov.capAt.Add(-time.Minute)
			r.tick(t)
			if _, err := r.a.store.db.Exec(`UPDATE queued SET at = (SELECT MIN(started_at) FROM runs WHERE runs.bead_id = queued.bead_id) - 600
				WHERE bead_id IN (SELECT bead_id FROM runs)`); err != nil {
				t.Fatal(err)
			}

			now := time.Now()
			rows, err := r.a.store.capReport(r.a.cfg, now.Add(-24*time.Hour), now.Add(time.Second))
			if err != nil || len(rows) != 2 {
				t.Fatalf("rows %+v err %v", rows, err)
			}
			got, idle := rows[0], rows[1]
			near := func(a, b time.Duration) bool { return (a - b).Abs() < 10*time.Second }
			if !near(got.Observed, time.Minute) || !near(got.OpenPRs, tc.openH) || !near(got.Queue, tc.queueH) || !near(got.Slots, tc.slotsH) {
				t.Errorf("times: %+v", got)
			}
			if got.Waiting < 0.9 || got.Waiting > 1.1 || got.boundBy() != tc.by {
				t.Errorf("waiting %v bound by %q: %+v", got.Waiting, got.boundBy(), got)
			}
			if got.Wait != 10*time.Minute {
				t.Errorf("median wait %v", got.Wait)
			}
			if idle.Repo != "o/idle" || !near(idle.Observed, time.Minute) || idle.OpenPRs+idle.Queue+idle.Slots != 0 || idle.Waiting != 0 || idle.boundBy() != "-" {
				t.Errorf("repo without backlog: %+v", idle)
			}
			var out strings.Builder
			if err := printCaps(&out, rows); err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(out.String(), "\n")
			if f := strings.Fields(lines[1]); f[0] != "o/r" || f[len(f)-1] != tc.by || !strings.Contains(lines[1], "10m") {
				t.Errorf("printed:\n%s", out.String())
			}
			if f := strings.Fields(lines[2]); f[0] != "o/idle" || f[len(f)-1] != "-" {
				t.Errorf("printed:\n%s", out.String())
			}
		})
	}
}

func TestCapsCountsMergedPerDayAndSkipsStalls(t *testing.T) {
	r := newRig(t, "auto-merge")
	st, now := r.a.store, time.Now()
	for n := 1; n <= 4; n++ {
		b, err := st.Ensure("o/r", n, "x", "")
		if err != nil {
			t.Fatal(err)
		}
		b.Stage = StMerged
		if err := st.Save(b); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.db.Exec(`UPDATE caps_since SET at = ?`, now.Add(-72*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	g := r.a.gov
	g.recordCaps(now.Add(-2*time.Hour), map[string]*capSeen{"o/r": {openPRs: 3}})
	g.recordCaps(now, map[string]*capSeen{"o/r": {}})
	rows, err := st.capReport(r.a.cfg, now.Add(-48*time.Hour), now.Add(time.Second))
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows %+v err %v", rows, err)
	}
	if got := rows[0]; got.Observed != 0 || got.OpenPRs != 0 || got.Merged < 1.9 || got.Merged > 2.1 {
		t.Fatalf("a stopped daemon counts no time, 4 merged in 2 days: %+v", got)
	}
}

// capRowAfterAMinute ticks once and reports what that tick saw, held for a minute.
func capRowAfterAMinute(t *testing.T, r *rig) capRow {
	t.Helper()
	r.a.gov.Tick(t.Context())
	r.a.gov.capAt = r.a.gov.capAt.Add(-time.Minute)
	r.tick(t)
	now := time.Now()
	rows, err := r.a.store.capReport(r.a.cfg, now.Add(-24*time.Hour), now.Add(time.Second))
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows %+v err %v", rows, err)
	}
	return rows[0]
}

func TestCapsLeavesOutWhatAHigherCapWouldNotRun(t *testing.T) {
	labelled := func(n int) *Issue {
		return &Issue{Number: n, Title: "x", Labels: []Label{{"hive/actionable"}}}
	}
	covered := func(r *rig) {
		r.a.cfg.Intake.CoveredStaleDays = 0
		r.fk.timeline = map[int]string{6: "open"}
	}
	unanswered := func(r *rig) {
		r.a.cfg.Intake.CoveredStaleDays = 0
		r.fk.failPath = "/issues/6/timeline"
	}
	overBudget := func(r *rig) {
		r.a.cfg.Governor.BudgetUSDDaily = 1
		if _, err := r.a.store.db.Exec(`UPDATE runs SET est_cost_usd = 2`); err != nil {
			panic(err)
		}
	}
	for _, tc := range []struct {
		name            string
		openPRs, queued int
		not             func(r *rig)
	}{
		{"open PR cap, covered", 1, 5, covered},
		{"open PR cap, cover unknown", 1, 5, unanswered},
		{"open PR cap, over budget", 1, 5, overBudget},
		{"queue cap, covered", 5, 0, covered},
		{"queue cap, cover unknown", 5, 0, unanswered},
		{"queue cap, over budget", 5, 0, overBudget},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			r.a.cfg.Governor.MaxOpenPRs = tc.openPRs
			r.fk.issues[1] = labelled(1)
			r.tick(t)
			r.fk.syncHeads(t, r.remote, "pending")
			r.a.cfg.Governor.MaxQueued = tc.queued
			tc.not(r)
			r.fk.issues[6] = labelled(6)
			// A second tick: by then the item held by the open-PR cap is known.
			r.tick(t)
			if _, err := r.a.store.db.Exec(`DELETE FROM cap_time`); err != nil {
				t.Fatal(err)
			}
			r.a.gov.capAt = time.Time{}
			if got := capRowAfterAMinute(t, r); got.Observed == 0 || got.OpenPRs+got.Queue != 0 || got.Waiting != 0 {
				t.Errorf("counted: %+v", got)
			}
		})
	}
}

func TestCapsCountsAMergeOfAnItemThatGoesOn(t *testing.T) {
	r := newRig(t, "auto-merge")
	st := r.a.store
	b, err := st.Ensure("o/r", 1, "x", "")
	if err != nil {
		t.Fatal(err)
	}
	for part, pr := range []int{11, 12} {
		b.Stage, b.PR = StMerged, pr
		if err := st.Save(b); err != nil {
			t.Fatal(err)
		}
		if err := st.Save(b); err != nil {
			t.Fatal(err)
		}
		b.Stage, b.PR = StActionable, 0
		if err := st.Save(b); err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		rows, err := st.capReport(r.a.cfg, now.Add(-24*time.Hour), now.Add(time.Second))
		if err != nil {
			t.Fatal(err)
		}
		// Recording began just now, so the rate is over the shortest span, an hour.
		if got, want := rows[0].Merged, float64((part+1)*24); got < want-1 || got > want+1 {
			t.Fatalf("after part %d: %v merged a day, want %v", part+1, got, want)
		}
	}
}

func TestCapsQueueWaitStartsWhenNoPRCoversTheItem(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.a.cfg.Intake.CoveredStaleDays = 0
	r.fk.timeline = map[int]string{6: "open"}
	r.fk.issues[6] = &Issue{Number: 6, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	if _, err := r.a.store.db.Exec(`UPDATE queued SET at = at - 3600`); err != nil {
		t.Fatal(err)
	}
	r.tick(t)
	r.fk.timeline = nil
	r.tick(t)
	now := time.Now()
	rows, err := r.a.store.capReport(r.a.cfg, now.Add(-24*time.Hour), now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if got := rows[0]; got.Started != 1 || got.Wait > time.Minute {
		t.Fatalf("time under a covering PR is no queue wait: %+v", got)
	}
}

func TestCapsNamesTheLimitsTuningHolds(t *testing.T) {
	r := newRig(t, "auto-merge")
	cfg, st := r.a.cfg, r.a.store
	cfg.Governor.MaxParallel, cfg.Governor.MaxOpenPRs = 4, 10
	if got := st.slotsLimit(cfg); got != "max_parallel = 4" {
		t.Errorf("tuning off: %q", got)
	}
	cfg.Tune = TuneConfig{Enabled: true, Min: 2, Max: 8, OpenPRs: true}
	st.addTuneEvent(time.Now(), 6, 6, "work is waiting")
	st.setTuneCap("o/r", 7)
	if got, want := st.slotsLimit(cfg), "[tune] sets the limit on agents at once (2 to 8), aiming for 6"; got != want {
		t.Errorf("tuning on: %q, want %q", got, want)
	}
	now := time.Now()
	rows, err := st.capReport(cfg, now.Add(-time.Hour), now)
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := printCaps(&out, rows); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "10 (now 7)") {
		t.Errorf("printed:\n%s", out.String())
	}
}
