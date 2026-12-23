package main

import (
	"strings"
	"testing"
	"time"
)

// stuckRig has an open PR whose head shows a check of Actions run 42 that has
// been in the given status for age, and the other checks. Run 42 itself is in
// runStatus. The check run (1) and its workflow job (stuckJob) have their own ids.
func stuckRig(t *testing.T, runStatus, status string, age time.Duration, others ...CheckRun) (*rig, string) {
	t.Helper()
	r := newRig(t, "auto-merge")
	r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "")
	sha := r.fk.onlyPR().Head.SHA
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	r.fk.runs = []WorkflowRun{{ID: 42, Status: runStatus, Event: "pull_request", RunAttempt: 1}}
	r.fk.checkRuns = map[string][]CheckRun{sha: append([]CheckRun{{ID: 1, Name: "test (rest 2/4)", Status: status,
		StartedAt:  time.Now().Add(-age).UTC().Format(time.RFC3339),
		DetailsURL: "https://github.com/o/r/actions/runs/42/job/901"}}, others...)}
	return r, sha
}

func (r *rig) count(s string) int {
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	return strings.Count(strings.Join(r.fk.writes, "\n"), s)
}

// stuckJob is the job in the details URL of stuckRig's check.
const stuckJob = 901

const cancel42, rerun42 = "POST /actions/runs/42/cancel", "POST /actions/runs/42/rerun-failed-jobs"

var lintRed = CheckRun{ID: 2, Name: "Lint", Status: "completed", Conclusion: "failure"}

// tuna-os/hive#428: four matrix legs stayed queued for more than a day, CI read
// "pending", and nothing acted on the checks that had failed beside them. The
// stale run is cancelled once and re-run once, and the failures then get their
// fix round, also when neither clears anything.
func TestStuckQueuedCheckDoesNotHideFailures(t *testing.T) {
	for _, required := range [][]string{nil, {"test (rest 2/4)"}, {"test (rest 2/4)", "Lint"}} {
		t.Run("required="+strings.Join(required, ","), func(t *testing.T) {
			r, sha := stuckRig(t, "queued", "queued", 2*time.Hour, lintRed)
			r.fk.required = required
			r.tick(t)
			if n := r.count(cancel42); n != 1 {
				t.Fatalf("%d cancels of the stale run, want 1: %+v", n, r.bead(t, 8))
			}
			if b := r.bead(t, 8); b.Stage != StPROpen || b.Retries != 0 || b.BackoffUntil == 0 {
				t.Fatalf("want a wait for the cancel to land: %+v", b)
			}
			r.clearBackoff(t)
			r.tick(t) // the run is over, the check still reads queued: the re-run
			if b := r.bead(t, 8); r.count(rerun42) != 1 || b.Retries != 0 || b.Escalated {
				t.Fatalf("want one re-run after the cancel: %+v", b)
			}
			r.clearBackoff(t)
			r.tick(t) // and still
			if b := r.bead(t, 8); b.Retries != 1 || b.Escalated {
				t.Fatalf("the failed check got no fix round: %+v", b)
			}
			if n := r.count("/actions/runs/"); n != 2 {
				t.Fatalf("%d cancels and re-runs on %s, want one each", n, sha)
			}
		})
	}
}

// With nothing red, a stuck check whose run is over gets one re-run; when it is
// still stuck after that, an operator is told which check it is.
func TestStuckQueuedCheckAloneIsRerunThenEscalated(t *testing.T) {
	r, _ := stuckRig(t, "completed", "queued", 2*time.Hour)
	r.tick(t)
	if n := r.count(rerun42); n != 1 || r.bead(t, 8).Escalated {
		t.Fatalf("%d re-runs, want 1: %+v", n, r.bead(t, 8))
	}
	r.clearBackoff(t)
	r.tick(t)
	b := r.bead(t, 8)
	if !b.Escalated || !strings.Contains(b.LastError, `"test (rest 2/4)"`) || !gateParked(b.LastError) {
		t.Fatalf("want a gate park naming the check: %+v", b)
	}
	if n := r.count(rerun42) + r.count(cancel42); n != 1 {
		t.Fatalf("%d re-runs and cancels, want 1", n)
	}
	if r.count("/merge") != 0 {
		t.Fatal("merged over a queued check")
	}
}

// GitHub sends started_at null until a check starts, and a check run has no
// created_at: the age of a queued check then comes from its Actions job, or
// from its check suite for another app's check.
func TestStuckCheckWithoutStartTime(t *testing.T) {
	ago := func(d time.Duration) string { return time.Now().Add(-d).UTC().Format(time.RFC3339) }
	job := func(d time.Duration) func(*fakeGH, *CheckRun) {
		return func(f *fakeGH, c *CheckRun) { f.jobMade = map[int64]string{stuckJob: ago(d)} }
	}
	suite := func(created, updated time.Duration) func(*fakeGH, *CheckRun) {
		return func(f *fakeGH, c *CheckRun) {
			c.DetailsURL = "https://ci.example/1"
			c.CheckSuite = &struct {
				ID int64 `json:"id"`
			}{77}
			f.suites = map[int64]map[string]any{77: {"id": 77, "created_at": ago(created), "updated_at": ago(updated)}}
		}
	}
	both := func(code int, updated time.Duration) func(*fakeGH, *CheckRun) {
		return func(f *fakeGH, c *CheckRun) {
			url := c.DetailsURL
			suite(3*time.Hour, updated)(f, c)
			c.DetailsURL, f.jobCode = url, code
		}
	}
	// another job has the check run's id as its own: its age says nothing
	other := func(own, others time.Duration) func(*fakeGH, *CheckRun) {
		return func(f *fakeGH, c *CheckRun) {
			f.jobMade = map[int64]string{stuckJob: ago(own), c.ID: ago(others)}
		}
	}
	// the details URL names the run but not the job
	noJob := func(updated time.Duration) func(*fakeGH, *CheckRun) {
		return func(f *fakeGH, c *CheckRun) {
			suite(3*time.Hour, updated)(f, c)
			c.DetailsURL = "https://github.com/o/r/actions/runs/42"
			f.jobMade = map[int64]string{c.ID: ago(5 * time.Hour)}
		}
	}
	for name, tc := range map[string]struct {
		status  string
		set     func(*fakeGH, *CheckRun)
		cancels int
		stuck   bool
	}{
		"old job":                             {"queued", job(2 * time.Hour), 1, true},
		"new job":                             {"queued", job(10 * time.Minute), 0, false},
		"running job, over the queue's grace": {"in_progress", job(2 * time.Hour), 0, false},
		"running job, over its own grace":     {"in_progress", job(7 * time.Hour), 1, true},
		"old suite of another app":            {"queued", suite(3*time.Hour, 2*time.Hour), 0, true},
		"new run in an old suite":             {"queued", suite(3*time.Hour, 10*time.Minute), 0, false},
		"job is gone, old suite":              {"queued", both(404, 2*time.Hour), 1, true},
		"job is gone, retry in an old suite":  {"queued", both(404, 10*time.Minute), 0, false},
		"old job, new job with the check id":  {"queued", other(2*time.Hour, 10*time.Minute), 1, true},
		"new job, old job with the check id":  {"queued", other(10*time.Minute, 2*time.Hour), 0, false},
		"job of a later attempt": {"queued", func(f *fakeGH, c *CheckRun) {
			job(2*time.Hour)(f, c)
			c.DetailsURL = "https://github.com/o/r/actions/runs/42/attempts/2/job/901"
		}, 1, true},
		"no job in the URL, old suite":          {"queued", noJob(2 * time.Hour), 1, true},
		"no job in the URL, retry in old suite": {"queued", noJob(10 * time.Minute), 0, false},
		"suite does not say when it changed": {"queued", func(f *fakeGH, c *CheckRun) {
			suite(3*time.Hour, 0)(f, c)
			delete(f.suites[77], "updated_at")
		}, 0, false},
		"job cannot be read now": {"queued", both(502, 2*time.Hour), 0, false},
		"no age at all":          {"queued", func(*fakeGH, *CheckRun) {}, 0, false},
	} {
		t.Run(name, func(t *testing.T) {
			r, sha := stuckRig(t, "queued", tc.status, 0, lintRed)
			r.fk.mu.Lock()
			c := &r.fk.checkRuns[sha][0]
			c.StartedAt = ""
			tc.set(r.fk, c)
			r.fk.mu.Unlock()
			r.tick(t)
			if n := r.count("/actions/runs/"); n != tc.cancels || r.count(cancel42) != n {
				t.Fatalf("%d writes to the run, want %d cancels: %v", n, tc.cancels, r.fk.writes)
			}
			for range 1 + tc.cancels { // after a cancel comes the re-run
				r.clearBackoff(t)
				r.tick(t)
			}
			want := 0
			if tc.stuck {
				want = 1
			}
			if b := r.bead(t, 8); b.Retries != want || b.Escalated {
				t.Fatalf("%d fix rounds, want %d: %+v", b.Retries, want, b)
			}
		})
	}
}

// With nothing red, the escalation says since when a check that never started
// has waited.
func TestStuckCheckWithoutStartTimeIsEscalatedWithItsAge(t *testing.T) {
	r, sha := stuckRig(t, "completed", "queued", 0)
	made := time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)
	r.fk.mu.Lock()
	r.fk.checkRuns[sha][0].StartedAt = ""
	r.fk.jobMade = map[int64]string{stuckJob: made}
	r.fk.mu.Unlock()
	r.tick(t)
	r.clearBackoff(t)
	r.tick(t)
	if b := r.bead(t, 8); !b.Escalated || !strings.Contains(b.LastError, "queued since "+made) {
		t.Fatalf("want an escalation with the check's age: %+v", b)
	}
}

// A commit status an app leaves pending for good does not hide a stuck check;
// one that changed lately may still be a running build.
func TestPendingStatusBesideStuckCheck(t *testing.T) {
	for age, want := range map[time.Duration]int{7 * time.Hour: 1, 2 * time.Hour: 0} {
		r, sha := stuckRig(t, "queued", "queued", 8*time.Hour, lintRed)
		r.fk.mu.Lock()
		r.fk.statuses = map[string][]commitStatus{sha: {{Context: "tide", State: "pending", UpdatedAt: time.Now().Add(-age).UTC().Format(time.RFC3339)}}}
		r.fk.mu.Unlock()
		r.tick(t)
		if n := r.count(cancel42); n != want {
			t.Fatalf("status pending for %v: %d cancels, want %d", age, n, want)
		}
	}
}

// A cancel that lands leaves only cancelled jobs: the existing re-run follows.
func TestCancelledStuckRunIsRerun(t *testing.T) {
	r, sha := stuckRig(t, "queued", "queued", 2*time.Hour)
	r.tick(t)
	r.fk.mu.Lock()
	c := &r.fk.checkRuns[sha][0]
	c.Status, c.Conclusion = "completed", "cancelled"
	r.fk.jobs = map[int64][]map[string]any{42: {{"id": stuckJob, "name": c.Name, "conclusion": "cancelled"}}}
	r.fk.mu.Unlock()
	r.clearBackoff(t)
	r.tick(t)
	if b := r.bead(t, 8); r.count(cancel42) != 1 || r.count(rerun42) != 1 || b.Retries != 0 || b.Escalated {
		t.Fatalf("want one cancel, then one re-run: %+v %v", b, r.fk.writes)
	}
}

// CI that may still move is waited on: no cancel, no fix round, no escalation.
func TestCheckThatMayStillRunIsWaitedOn(t *testing.T) {
	now := time.Now().UTC().Format(time.RFC3339)
	for name, tc := range map[string]struct {
		status string
		age    time.Duration
		others []CheckRun
	}{
		"queued a short time":               {"queued", 10 * time.Minute, []CheckRun{lintRed}},
		"a long build":                      {"in_progress", 2 * time.Hour, []CheckRun{lintRed}},
		"queued behind a running job":       {"queued", 2 * time.Hour, []CheckRun{lintRed, {ID: 3, Name: "build", Status: "in_progress", StartedAt: now}}},
		"queued behind one that just ended": {"queued", 2 * time.Hour, []CheckRun{{ID: 2, Name: "Lint", Status: "completed", Conclusion: "failure", CompletedAt: now}}},
		"another check has no known age":    {"queued", 2 * time.Hour, []CheckRun{lintRed, {ID: 3, Name: "build", Status: "queued"}}},
	} {
		t.Run(name, func(t *testing.T) {
			r, _ := stuckRig(t, "in_progress", tc.status, tc.age, tc.others...)
			// long in the stage: a push restarts CI but not the stage's clock
			if _, err := r.a.store.db.Exec(`UPDATE beads SET stage_since = ?`, time.Now().Add(-3*time.Hour).Unix()); err != nil {
				t.Fatal(err)
			}
			r.tick(t)
			if b := r.bead(t, 8); b.Stage != StPROpen || b.Retries != 0 || b.Escalated || r.count("/actions/runs/") != 0 {
				t.Fatalf("want a plain wait: %+v %v", b, r.fk.writes)
			}
		})
	}
}

// A run a person or a RUN dispatched may publish: it is neither cancelled nor
// re-run, and the check still does not hold the PR in silence.
func TestStuckDispatchedRunIsLeftAlone(t *testing.T) {
	r, _ := stuckRig(t, "queued", "queued", 2*time.Hour)
	r.fk.runs[0].Event = "workflow_dispatch"
	r.tick(t)
	if b := r.bead(t, 8); !b.Escalated || r.count("/actions/runs/") != 0 {
		t.Fatalf("want an escalation and no write to the run: %+v %v", b, r.fk.writes)
	}
}

// addStuck puts more checks on the head beside run 42's, each queued for two
// hours, and more workflow runs.
func (r *rig) addStuck(sha string, runs []WorkflowRun, checks ...CheckRun) {
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	r.fk.runs = append(r.fk.runs, runs...)
	for _, c := range checks {
		c.Status, c.StartedAt = "queued", time.Now().Add(-2*time.Hour).UTC().Format(time.RFC3339)
		r.fk.checkRuns[sha] = append(r.fk.checkRuns[sha], c)
	}
}

const rerun43 = "POST /actions/runs/43/rerun-failed-jobs"

var (
	run43     = WorkflowRun{ID: 43, Status: "completed", Event: "pull_request", RunAttempt: 1}
	stuck43   = CheckRun{ID: 11, Name: "docs", DetailsURL: "https://github.com/o/r/actions/runs/43/job/902"}
	stuckPaC  = CheckRun{ID: 12, Name: defaultPaCPrefix + "lint", DetailsURL: "https://pac.example/lint"}
	stuckApp  = CheckRun{ID: 13, Name: "some app", DetailsURL: "https://ci.example/1"}
	stuckGone = CheckRun{ID: 14, Name: "gone", DetailsURL: "https://github.com/o/r/actions/runs/99/job/903"}
)

// A head can have stuck checks of an open run, of a finished run and of
// Pipelines-as-Code at once: every one gets its try before an operator is
// asked, with the jobs the cancel ended, and nothing is tried twice.
func TestMixedStuckChecksAllGetTheirTry(t *testing.T) {
	for _, landed := range []bool{true, false} {
		r, sha := stuckRig(t, "queued", "queued", 2*time.Hour)
		r.addStuck(sha, []WorkflowRun{run43}, stuck43, stuckPaC)
		pr := r.fk.onlyPR().Number
		r.tick(t)
		if r.count(cancel42) != 1 || r.count("/actions/runs/") != 1 || r.bead(t, 8).Escalated {
			t.Fatalf("want the cancel first: %+v %v", r.bead(t, 8), r.fk.writes)
		}
		if landed { // over an hour ago
			r.fk.mu.Lock()
			c := &r.fk.checkRuns[sha][0]
			c.Status, c.Conclusion = "completed", "cancelled"
			c.CompletedAt = time.Now().Add(-61 * time.Minute).UTC().Format(time.RFC3339)
			r.fk.jobs = map[int64][]map[string]any{42: {{"id": stuckJob, "name": c.Name, "conclusion": "cancelled"}}}
			r.fk.mu.Unlock()
		}
		r.clearBackoff(t)
		r.tick(t)
		if b := r.bead(t, 8); r.count(rerun42) != 1 || r.count(rerun43) != 1 || strings.Count(comments(r, pr), "/retest lint") != 1 || b.Escalated || b.Retries != 0 {
			t.Fatalf("landed=%v: want a re-run of 42 and 43 and a /retest: %+v %v", landed, b, r.fk.writes)
		}
		if landed { // the re-run job is queued again, and stays so
			r.fk.mu.Lock()
			c := &r.fk.checkRuns[sha][0]
			c.Status, c.Conclusion, c.CompletedAt = "queued", "", ""
			r.fk.mu.Unlock()
		}
		r.clearBackoff(t)
		r.tick(t)
		if b := r.bead(t, 8); !b.Escalated || r.count("/actions/runs/") != 3 || strings.Count(comments(r, pr), "/retest") != 1 || r.count("/merge") != 0 {
			t.Fatalf("landed=%v: want an escalation and no second try: %+v %v", landed, b, r.fk.writes)
		}
	}
}

// A stuck check hive-lite cannot clear (another app's, or one whose run is
// gone) does not keep the others from their try, whichever comes first.
func TestUnclearableStuckCheckDoesNotBlockTheOthers(t *testing.T) {
	for _, c := range []CheckRun{stuckApp, stuckGone} {
		r, sha := stuckRig(t, "completed", "queued", 2*time.Hour)
		r.addStuck(sha, []WorkflowRun{run43}, c, stuck43, stuckPaC)
		r.fk.mu.Lock()
		cs := r.fk.checkRuns[sha]
		cs[0], cs[1] = cs[1], cs[0]
		r.fk.mu.Unlock()
		r.tick(t)
		if b := r.bead(t, 8); r.count(rerun42) != 1 || r.count(rerun43) != 1 || !strings.Contains(comments(r, r.fk.onlyPR().Number), "/retest lint") || b.Escalated {
			t.Fatalf("%s: want two re-runs and a /retest: %+v %v", c.Name, b, r.fk.writes)
		}
	}
}

// When GitHub refuses one write, the others still get their try, and hive-lite
// waits for them instead of asking an operator.
func TestRefusedClearDoesNotBlockTheOthers(t *testing.T) {
	for _, runStatus := range []string{"queued", "completed"} {
		r, sha := stuckRig(t, runStatus, "queued", 2*time.Hour)
		r.addStuck(sha, nil, stuckPaC)
		r.fk.cancel409, r.fk.rerun403 = true, true
		r.tick(t)
		pr := r.fk.onlyPR().Number
		if b := r.bead(t, 8); strings.Count(comments(r, pr), "/retest lint") != 1 || b.Escalated || b.BackoffUntil == 0 {
			t.Fatalf("run %s: want a /retest and a wait: %+v %v", runStatus, b, r.fk.writes)
		}
		r.clearBackoff(t)
		r.tick(t)
		if b := r.bead(t, 8); !b.Escalated || r.count("/actions/runs/") != 1 || strings.Count(comments(r, pr), "/retest") != 1 {
			t.Fatalf("run %s: want an escalation and no second try: %+v %v", runStatus, b, r.fk.writes)
		}
	}
}
