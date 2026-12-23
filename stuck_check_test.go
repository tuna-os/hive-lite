package main

import (
	"strings"
	"testing"
	"time"
)

// stuckRig has an open PR whose head shows a check of Actions run 42 that has
// been in the given status for age, and the other checks. Run 42 itself is in
// runStatus.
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
		DetailsURL: "https://github.com/o/r/actions/runs/42/job/1"}}, others...)}
	return r, sha
}

func (r *rig) count(s string) int {
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	return strings.Count(strings.Join(r.fk.writes, "\n"), s)
}

const cancel42, rerun42 = "POST /actions/runs/42/cancel", "POST /actions/runs/42/rerun-failed-jobs"

var lintRed = CheckRun{ID: 2, Name: "Lint", Status: "completed", Conclusion: "failure"}

// tuna-os/hive#428: four matrix legs stayed queued for more than a day, CI read
// "pending", and nothing acted on the checks that had failed beside them. The
// stale run is cancelled once, and the failures then get their fix round, also
// when the cancel clears nothing.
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
			r.tick(t) // the check still reads queued
			if b := r.bead(t, 8); b.Retries != 1 || b.Escalated {
				t.Fatalf("the failed check got no fix round: %+v", b)
			}
			if n := r.count(cancel42); n != 1 {
				t.Fatalf("%d cancels on %s, want 1", n, sha)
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

// A cancel that lands leaves only cancelled jobs: the existing re-run follows.
func TestCancelledStuckRunIsRerun(t *testing.T) {
	r, sha := stuckRig(t, "queued", "queued", 2*time.Hour)
	r.tick(t)
	r.fk.mu.Lock()
	c := &r.fk.checkRuns[sha][0]
	c.Status, c.Conclusion = "completed", "cancelled"
	r.fk.jobs = map[int64][]map[string]any{42: {{"id": 1, "name": c.Name, "conclusion": "cancelled"}}}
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
		"another check has no start time":   {"queued", 2 * time.Hour, []CheckRun{lintRed, {ID: 3, Name: "build", Status: "queued"}}},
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
