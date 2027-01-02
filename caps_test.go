package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCapsJSONHandler(t *testing.T) {
	r := newRig(t, "auto-merge")
	now := time.Now()
	if err := r.a.store.addCapTime(now, time.Minute, map[string]*capSeen{
		"o/r": {openPRs: 1, queue: 1, slots: 1},
	}); err != nil {
		t.Fatal(err)
	}

	type repoRow struct {
		Repo         string  `json:"repo"`
		PRCap        int     `json:"pr_cap"`
		PRCapNow     int     `json:"pr_cap_now"`
		QueueCap     int     `json:"queue_cap"`
		WatchedH     float64 `json:"watched_h"`
		OpenPRCapH   float64 `json:"open_pr_cap_h"`
		QueueCapH    float64 `json:"queue_cap_h"`
		SlotsH       float64 `json:"slots_h"`
		Waiting      float64 `json:"waiting"`
		MergedPerDay float64 `json:"merged_per_day"`
		QueueWaitS   float64 `json:"queue_wait_s"`
		Items        int     `json:"items"`
		BoundBy      string  `json:"bound_by"`
	}
	type report struct {
		WindowHours float64   `json:"window_hours"`
		From        time.Time `json:"from"`
		To          time.Time `json:"to"`
		SlotsLimit  string    `json:"slots_limit"`
		Repos       []repoRow `json:"repos"`
	}
	mux := http.NewServeMux()
	r.a.publicPages(mux)
	get := func(query string) (*httptest.ResponseRecorder, report) {
		t.Helper()
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/caps"+query, nil)
		mux.ServeHTTP(w, req)
		var got report
		if err := json.Unmarshal(w.Body.Bytes(), &got); err == nil && w.Code == http.StatusOK {
			return w, got
		} else if w.Code == http.StatusOK {
			t.Fatalf("decode report: %v: %s", err, w.Body)
		}
		return w, got
	}

	w, got := get("")
	if w.Code != http.StatusOK {
		t.Fatalf("default window: status %d: %s", w.Code, w.Body)
	}
	if got.WindowHours != 168 || got.To.IsZero() || got.From.IsZero() ||
		got.To.Sub(got.From) != 168*time.Hour || got.SlotsLimit != r.a.store.slotsLimit(r.a.cfg) {
		t.Fatalf("report window/limit: %+v", got)
	}
	if len(got.Repos) != 1 {
		t.Fatalf("repos: %+v", got.Repos)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &fields); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"window_hours", "from", "to", "slots_limit", "repos"} {
		if _, ok := fields[key]; !ok {
			t.Errorf("report missing JSON field %q", key)
		}
	}
	var repoFields []map[string]json.RawMessage
	if err := json.Unmarshal(fields["repos"], &repoFields); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"repo", "pr_cap", "pr_cap_now", "queue_cap", "watched_h", "open_pr_cap_h",
		"queue_cap_h", "slots_h", "waiting", "merged_per_day", "queue_wait_s", "items", "bound_by"} {
		if _, ok := repoFields[0][key]; !ok {
			t.Errorf("repo missing JSON field %q", key)
		}
	}
	row := got.Repos[0]
	if row.Repo != "o/r" || row.PRCap != r.a.cfg.openPRCap("o/r") ||
		row.PRCapNow != 0 || row.QueueCap != r.a.cfg.queueCap("o/r") || row.WatchedH <= 0 ||
		row.OpenPRCapH <= 0 || row.QueueCapH <= 0 || row.SlotsH <= 0 ||
		row.Waiting != 3 || row.MergedPerDay < 0 || row.QueueWaitS < 0 ||
		row.Items < 0 || row.BoundBy != "open-prs" {
		t.Fatalf("repo row: %+v", row)
	}

	w, got = get("?window=999h")
	if w.Code != http.StatusOK || got.WindowHours != 720 || got.To.Sub(got.From) != 720*time.Hour {
		t.Fatalf("clamped window: status %d, report %+v, body %s", w.Code, got, w.Body)
	}
	for _, window := range []string{"bad", "0", "-24h"} {
		w, _ = get("?window=" + window)
		if w.Code != http.StatusBadRequest {
			t.Errorf("window %q: status %d, want %d", window, w.Code, http.StatusBadRequest)
		}
	}
}

func TestCapsJSONHandlerOmitsPrivateRepos(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.private = true
	mux := http.NewServeMux()
	r.a.publicPages(mux)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/caps", nil))

	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	var got struct {
		Repos []struct {
			Repo string `json:"repo"`
		} `json:"repos"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Repos) != 0 {
		t.Fatalf("private repositories exposed: %+v", got.Repos)
	}
}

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

// capsAfter drops what was recorded and reports the next tick, held for a minute.
func capsAfter(t *testing.T, r *rig) capRow {
	t.Helper()
	if _, err := r.a.store.db.Exec(`DELETE FROM cap_time`); err != nil {
		t.Fatal(err)
	}
	r.a.gov.capAt = time.Time{}
	return capRowAfterAMinute(t, r)
}

// drainRig has an open PR at the open-PR cap of one, and issue 2 held by it.
func drainRig(t *testing.T) *rig {
	t.Helper()
	r := newRig(t, "auto-merge")
	r.a.cfg.Governor.MaxOpenPRs = 1
	r.fk.issues[1] = &Issue{Number: 1, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "pending")
	r.fk.issues[2] = &Issue{Number: 2, Title: "x", Labels: []Label{{"hive/actionable"}}}
	return r
}

func TestCapsDoesNotChargeTheQueueCapInDrain(t *testing.T) {
	r := drainRig(t)
	r.a.cfg.Governor.MaxQueued = 1
	r.tick(t)
	r.fk.issues[3] = &Issue{Number: 3, Title: "x", Labels: []Label{{"hive/actionable"}}}
	if got := capsAfter(t, r); got.OpenPRs == 0 || got.Queue != 0 || got.Waiting < 0.9 || got.Waiting > 1.1 {
		t.Errorf("the open-PR cap would still hold issue 3: %+v", got)
	}
}

func TestCapsLeavesOutWhatNoAgentCanRun(t *testing.T) {
	cooled := func(r *rig) {
		// Short of probe_after, so no probe clears it.
		r.a.roles.limitHit("fake", time.Now().Add(time.Minute), time.Now())
	}
	slotsFull := func(r *rig) {
		r.a.cfg.Governor.MaxParallel = 1
		r.a.gov.jobs["o/r#99"] = &Job{}
	}
	agentFull := func(r *rig) {
		r.a.cfg.Agents["fake"].MaxParallel = 1
		r.a.roles.agentSlot(r.a.cfg.Agents["fake"]) <- struct{}{}
	}
	for _, tc := range []struct {
		name  string
		block func(r *rig)
	}{
		{"usage limit", cooled},
		{"no free slot", slotsFull},
		{"every worker agent full", agentFull},
		{"usage limit and no free slot", func(r *rig) { cooled(r); slotsFull(r) }},
	} {
		// The open-PR cap holds the item, then the queue cap, then neither.
		for _, caps := range [][2]int{{1, 5}, {5, 0}, {5, 5}} {
			// With a slot free and neither cap holding it, it is just dispatched.
			// With every slot full that is SLOTS H, tested above.
			if caps == [2]int{5, 5} && tc.name != "usage limit and no free slot" {
				continue
			}
			t.Run(fmt.Sprintf("%s, caps %v", tc.name, caps), func(t *testing.T) {
				r := drainRig(t)
				r.a.cfg.Governor.MaxOpenPRs, r.a.cfg.Governor.MaxQueued = caps[0], caps[1]
				tc.block(r)
				r.a.gov.Tick(t.Context())
				r.a.gov.capAt = r.a.gov.capAt.Add(-time.Minute)
				r.a.gov.Tick(t.Context())
				now := time.Now()
				rows, err := r.a.store.capReport(r.a.cfg, now.Add(-24*time.Hour), now.Add(time.Second))
				if err != nil {
					t.Fatal(err)
				}
				if got := rows[0]; got.OpenPRs+got.Queue+got.Slots != 0 || got.Waiting != 0 {
					t.Errorf("counted: %+v", got)
				}
				r.a.gov.mu.Lock()
				delete(r.a.gov.jobs, "o/r#99")
				r.a.gov.mu.Unlock()
				for len(r.a.gov.Jobs()) > 0 {
					time.Sleep(10 * time.Millisecond)
				}
			})
		}
	}
}

func TestCapsCountsAQueueCapAContributorWouldServe(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.a.cfg.Contribute.Enabled = true
	h := newContributeHub(r.a.cfg, r.a.store, r.a.forge, r.a.gh, r.a.roles.git)
	r.a.gov.contrib = h
	h.sessions["s"] = &contribSession{h: h, c: &Contributor{ID: "c1", Login: "ann", Tier: "contributor"}}
	r.a.cfg.Governor.MaxQueued = 0
	r.a.roles.limitHit("fake", time.Now().Add(time.Minute), time.Now())
	r.fk.issues[1] = &Issue{Number: 1, Title: "x", Labels: []Label{{"hive/actionable"}}}
	if got := capRowAfterAMinute(t, r); got.Queue == 0 {
		t.Errorf("an idle contributor would take it: %+v", got)
	}
}

func queuedRows(t *testing.T, r *rig) (n int) {
	t.Helper()
	if err := r.a.store.db.QueryRow(`SELECT COUNT(*) FROM queued`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestCapsQueueWaitEndsWhenTheItemStopsWaitingForAWorker(t *testing.T) {
	for _, tc := range []struct {
		name  string
		leave func(t *testing.T, r *rig)
	}{
		{"a PR on its branch", func(t *testing.T, r *rig) {
			pr := &fakePR{}
			pr.Number, pr.State = 50, "open"
			pr.Head.Ref, pr.Head.SHA = branchFor(2), "sha50"
			pr.Head.Repo = &struct {
				FullName string `json:"full_name"`
			}{"o/r"}
			r.fk.prs[50] = pr
		}},
		{"held by label", func(t *testing.T, r *rig) {
			r.fk.issues[2].Labels = append(r.fk.issues[2].Labels, Label{r.a.cfg.Labels.Hold})
		}},
		{"parked by label", func(t *testing.T, r *rig) {
			r.fk.issues[2].Labels = append(r.fk.issues[2].Labels, Label{r.a.cfg.Labels.NeedsHuman})
		}},
		{"closed", func(t *testing.T, r *rig) {
			r.fk.issues[2].Labels = nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := drainRig(t)
			r.tick(t)
			if n := queuedRows(t, r); n != 2 {
				t.Fatalf("queued %d, want the run one and the held one", n)
			}
			tc.leave(t, r)
			r.tick(t)
			if n := queuedRows(t, r); n != 1 {
				t.Errorf("queued %d, want only the item a worker ran", n)
			}
		})
	}
}

func TestCapsQueueWaitEndsAtAContributorLease(t *testing.T) {
	r := drainRig(t)
	r.tick(t)
	r.a.cfg.Contribute.Enabled = true
	h := newContributeHub(r.a.cfg, r.a.store, r.a.forge, r.a.gh, r.a.roles.git)
	if m := h.lease(&Contributor{ID: "c1", Login: "ann", Tier: "contributor"}); m == nil {
		t.Fatal("no task")
	}
	if n := queuedRows(t, r); n != 1 {
		t.Errorf("queued %d, want only the item a worker ran", n)
	}
}

func TestCapsAsksAFailedCoverCheckOnceAnHour(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.a.cfg.Intake.CoveredStaleDays = 0
	r.fk.failPath = "/timeline"
	var asks [2]int
	// Two ticks, each with its own asks.
	for _, want := range [][2]int{{coverAsks, 0}, {}} {
		asks = [2]int{}
		for n := 1; n <= coverAsks; n++ {
			if r.a.gov.waitsForRoom(t.Context(), "o/r", n, &asks) {
				t.Fatal("unknown is not counted")
			}
		}
		if asks != want {
			t.Errorf("asked %v, want %v", asks, want)
		}
	}
	// Known answers due again do not use up the asks of issues never asked about.
	for id, a := range r.a.gov.roomCovers {
		a.at = a.at.Add(-coverEvery)
		r.a.gov.roomCovers[id] = a
	}
	asks = [2]int{}
	for n := 1; n <= coverAsks+1; n++ {
		r.a.gov.waitsForRoom(t.Context(), "o/r", n, &asks)
	}
	if asks != [2]int{1, coverAsks} {
		t.Errorf("asked %v", asks)
	}
}
