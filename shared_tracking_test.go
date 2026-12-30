package main

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// trackedIssues is the tracking issues hive-lite filed for shared failures.
func trackedIssues(r *rig) []*Issue {
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	var out []*Issue
	for _, is := range r.fk.issues {
		if strings.Contains(is.Body, mainBreakageIssueMarker+"shared-failure-") {
			out = append(out, is)
		}
	}
	return out
}

// waitOnShared fails the checks of both PRs, lets them be re-run, and fails
// them again.
func waitOnShared(t *testing.T, r *rig, prs map[int]*fakePR, logs map[int]map[string]string) *Issue {
	t.Helper()
	failChecks(r, prs, logs)
	r.tick(t)
	r.clearBackoff(t)
	r.tick(t)
	issues := trackedIssues(r)
	if len(issues) != 1 {
		t.Fatalf("want one tracking issue, got %d", len(issues))
	}
	for _, n := range []int{7, 8} {
		b := r.bead(t, n)
		if issue, ok := mainBreakageWaitIssue(b.WaitThen); !ok || issue != issues[0].Number || b.Stage != StWaiting || b.Retries != 0 || b.Decisions != 0 {
			t.Fatalf("#%d: want a wait for issue #%d and no worker or decider: %+v", n, issues[0].Number, b)
		}
	}
	return issues[0]
}

// wake ends the wait of both items, as after mainBreakageRecheck.
func wake(t *testing.T, r *rig) {
	t.Helper()
	for _, n := range []int{7, 8} {
		b := r.bead(t, n)
		b.WaitUntil, b.BackoffUntil = time.Now().Unix()-1, 0
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
	}
	r.tick(t)
}

func TestSharedFailureRedAfterItsRerunIsTrackedOnce(t *testing.T) {
	for name, checks := range map[string]map[string]string{
		"one check": {"check-lint": sailfinLog(7)},
		"behind a gate that only collects": {"check-lint": sailfinLog(7),
			"ci-gate": "##[group]Run exit 1\n##[error]Process completed with exit code 1."},
	} {
		t.Run(name, func(t *testing.T) {
			r, prs, _ := sharedRig(t)
			if len(checks) > 1 {
				r.fk.required = []string{"ci-gate"}
			}
			issue := waitOnShared(t, r, prs, map[int]map[string]string{7: checks, 8: checks})
			if !strings.Contains(issue.Body, "`check-lint`") || !hasLabel(issue.Labels, r.a.cfg.Labels.Actionable) {
				t.Fatalf("want an actionable issue that names the check: %+v", issue)
			}
		})
	}
}

// Once the tracking issue closes, the items are judged on fresh CI. Closed
// without a fix, they get a fix round and do not wait again.
func TestSharedFailureWaitEndsWithItsIssue(t *testing.T) {
	for _, behind := range []int{0, 3} {
		t.Run(fmt.Sprintf("behind %d", behind), func(t *testing.T) {
			r, prs, _ := sharedRig(t)
			logs := map[int]map[string]string{7: {"check-lint": sailfinLog(7)}, 8: {"check-lint": sailfinLog(8)}}
			issue := waitOnShared(t, r, prs, logs)
			reruns := rerunCount(r)
			r.fk.mu.Lock()
			r.fk.closed[issue.Number], r.fk.behind = "completed", behind
			r.fk.mu.Unlock()
			wake(t, r)
			for _, n := range []int{7, 8} {
				b := r.bead(t, n)
				if b.Stage == StWaiting || b.Retries != 0 {
					t.Fatalf("#%d: want it judged on fresh CI first: %+v", n, b)
				}
				if behind > 0 && !strings.HasPrefix(b.LastError, branchUpdatedMark) {
					t.Fatalf("#%d: want the base merged in: %+v", n, b)
				}
			}
			if behind > 0 {
				return
			}
			if got := rerunCount(r); got != reruns+2 {
				t.Fatalf("want a fresh run of each head, got %d re-runs", got-reruns)
			}
			r.clearBackoff(t)
			r.tick(t)
			for _, n := range []int{7, 8} {
				if b := r.bead(t, n); b.Retries != 1 || b.Stage == StWaiting {
					t.Fatalf("#%d: want a fix round: %+v", n, b)
				}
			}
			if got := len(trackedIssues(r)); got != 1 {
				t.Fatalf("want no second tracking issue, got %d", got)
			}
		})
	}
}

// The item that fixes the shared cause does not wait on itself.
func TestSharedFailureFixDoesNotWaitOnItself(t *testing.T) {
	r, prs, _ := sharedRig(t)
	r.fk.issues[7].Body = mainBreakageIssueMarker + "shared-failure-x -->"
	failChecks(r, prs, map[int]map[string]string{7: {"check-lint": sailfinLog(7)}, 8: {"check-lint": sailfinLog(8)}})
	r.tick(t)
	r.clearBackoff(t)
	r.tick(t)
	if b := r.bead(t, 7); b.Stage == StWaiting || b.Retries != 1 {
		t.Fatalf("#7: want a fix round: %+v", b)
	}
}

// Only a gating check can be a collector: a job behind the gate with no marked
// line may be the PR's own failure.
func TestQuietJobBehindTheGateIsFixedAtOnce(t *testing.T) {
	r, prs, _ := sharedRig(t)
	r.fk.required = []string{"ci-gate"}
	quiet := "##[error]Process completed with exit code 1."
	failChecks(r, prs, map[int]map[string]string{
		7: {"check-lint": sailfinLog(7), "ci-gate": quiet, "unit": quiet},
		8: {"check-lint": sailfinLog(8), "ci-gate": quiet},
	})
	r.tick(t)
	if b := r.bead(t, 7); b.Retries != 1 || rerunTried(b, prs[7].Head.SHA) {
		t.Fatalf("#7: want a fix round at once: %+v", b)
	}
}
