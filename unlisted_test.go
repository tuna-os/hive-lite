package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fillIssues(r *rig, from, n int, labels ...string) {
	for i := from; i < from+n; i++ {
		is := &Issue{Number: i, Title: fmt.Sprintf("newer %d", i)}
		for _, l := range labels {
			is.Labels = append(is.Labels, Label{l})
		}
		r.fk.issues[i] = is
	}
}

func fillPRs(r *rig, from, n int) {
	for i := from; i < from+n; i++ {
		p := &fakePR{PRState: PRState{PR: PR{Number: i}, State: "open"}}
		p.Head.Ref, p.Head.SHA = fmt.Sprintf("someone/%d", i), fmt.Sprintf("sha%d", i)
		r.fk.prs[i] = p
	}
}

// waitingPR leaves item 7 in 030-pr-open with an open PR that waits on CI, and no room for another item.
func waitingPR(t *testing.T, env ...string) (*rig, *fakePR) {
	t.Helper()
	r := withDecider(newRig(t, "auto-merge", env...))
	r.a.cfg.Governor.MaxQueued = 1
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "pending")
	r.tick(t)
	if b := r.bead(t, 7); b.Stage != StPROpen || b.PR == 0 {
		t.Fatalf("want a PR waiting on CI: %+v", b)
	}
	return r, r.fk.onlyPR()
}

func stall(t *testing.T, r *rig) {
	t.Helper()
	if err := r.a.store.setStageSince("o/r#7", time.Now().Add(-21*time.Hour)); err != nil {
		t.Fatal(err)
	}
}

func TestStalledPRBeyondTheFirstPageOfIssuesGoesToTheDecider(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r, _ := waitingPR(t, "PROMPT_LOG="+log)
	fillIssues(r, 1000, 100, "hive/actionable")
	stall(t, r)
	r.tick(t)
	p, _ := os.ReadFile(log)
	if b := r.bead(t, 7); b.Decisions != 1 || !strings.Contains(string(p), "stalled in 030-pr-open") {
		t.Fatalf("a stalled PR was not ruled on: %+v", b)
	}
	bs, err := r.a.store.Beads("issue >= 1000")
	if err != nil || len(bs) > r.a.cfg.queueCap("o/r") {
		t.Fatalf("%d items admitted, the queue cap is %d (%v)", len(bs), r.a.cfg.queueCap("o/r"), err)
	}
}

func TestOpenPRBeyondTheFirstPageKeepsItsItem(t *testing.T) {
	r, pr := waitingPR(t)
	fillPRs(r, 1000, 100)
	r.tick(t)
	if b := r.bead(t, 7); b.Stage != StPROpen || b.PR != pr.Number {
		t.Fatalf("the item lost its open PR: %+v", b)
	}
	if n := roleRuns(t, r, "worker"); n != 1 {
		t.Fatalf("%d worker runs, want 1", n)
	}
}

func TestListsReadEveryPageOrFail(t *testing.T) {
	r := newRig(t, "auto-merge")
	fillIssues(r, 1, 250, "hive/actionable")
	fillPRs(r, 1000, 250)
	issues, err := r.a.forge.ActionableIssues(context.Background(), "o/r")
	if err != nil || len(issues) != 250 {
		t.Fatalf("%d issues, %v; want 250", len(issues), err)
	}
	_, all, err := r.a.forge.OpenPRs(context.Background(), "o/r")
	if err != nil || len(all) != 250 {
		t.Fatalf("%d PRs, %v; want 250", len(all), err)
	}
	r.fk.failPage = "2"
	if issues, err := r.a.forge.ActionableIssues(context.Background(), "o/r"); err == nil || issues != nil {
		t.Fatalf("%d issues, %v; want only an error", len(issues), err)
	}
	if ours, all, err := r.a.forge.OpenPRs(context.Background(), "o/r"); err == nil || ours != nil || all != nil {
		t.Fatalf("%d PRs, %v; want only an error", len(all), err)
	}
}

func TestAFailedPageChangesNoItem(t *testing.T) {
	r, pr := waitingPR(t)
	fillIssues(r, 1000, 100, "hive/actionable")
	stall(t, r)
	r.fk.failPage = "2"
	r.tick(t)
	if b := r.bead(t, 7); b.Stage != StPROpen || b.PR != pr.Number || b.Decisions != 0 {
		t.Fatalf("the item moved on a partial read: %+v", b)
	}
}

// Pages can shift while they are read, so a missing PR is asked for by its number.
func TestAnOpenPRMissingFromTheListKeepsItsItem(t *testing.T) {
	r, pr := waitingPR(t)
	r.fk.listPRs = []PRState{}
	r.tick(t)
	if b := r.bead(t, 7); b.Stage != StPROpen || b.PR != pr.Number || roleRuns(t, r, "worker") != 1 {
		t.Fatalf("the item lost its open PR: %+v", b)
	}
}

func TestOpenPROfAnUnlistedIssueIsParkedUntilItIsBack(t *testing.T) {
	for name, tc := range map[string]struct {
		off, on func(r *rig)
		why     string
	}{
		"label removed": {func(r *rig) { r.fk.issues[7].Labels = nil },
			func(r *rig) { r.fk.issues[7].Labels = []Label{{"hive/actionable"}} }, "no longer labelled actionable"},
		"issue closed": {func(r *rig) { r.fk.closed[7] = "completed" },
			func(r *rig) { delete(r.fk.closed, 7) }, "closed"},
	} {
		for _, stage := range []string{StPROpen, StFixing, StMergeReady} {
			t.Run(name+" in "+stage, func(t *testing.T) {
				r, pr := waitingPR(t)
				r.fk.syncHeads(t, r.remote, "success")
				r.fk.mq, r.fk.inQueue[pr.Number] = true, true
				b := r.bead(t, 7)
				b.Stage, b.HeadSHA, b.Verdict, b.ReviewSHA = stage, pr.Head.SHA, "APPROVE", pr.Head.SHA
				if err := r.a.store.Save(b); err != nil {
					t.Fatal(err)
				}
				stall(t, r)
				tc.off(r)
				head := sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)
				for range 3 {
					r.tick(t)
					r.clearBackoff(t)
				}
				b = r.bead(t, 7)
				if b.Stage != StNeedsHuman || !b.Escalated || b.PR != pr.Number || !strings.Contains(b.LastError, tc.why) {
					t.Fatalf("not parked with its reason: %+v", b)
				}
				if r.fk.inQueue[pr.Number] || len(r.fk.queued) != 0 || r.fk.merges != 0 || pr.Merged {
					t.Fatalf("the PR can still merge: in the queue %v, enqueued %v, %d merges", r.fk.inQueue[pr.Number], r.fk.queued, r.fk.merges)
				}
				if roleRuns(t, r, "worker") != 1 || roleRuns(t, r, "decider") != 0 || sh(t, r.remote, "git", "rev-parse", pr.Head.Ref) != head {
					t.Fatal("an agent worked on it")
				}

				r.fk.syncHeads(t, r.remote, "pending")
				tc.on(r)
				r.tick(t)
				if b := r.bead(t, 7); b.Stage != StPROpen || b.Escalated || b.LastError != "" || b.PR != pr.Number {
					t.Fatalf("not back in the pipeline: %+v", b)
				}
			})
		}
	}
}

func TestUnlistedItemDoesNotMergeWhileItsStateIsUnknown(t *testing.T) {
	r, pr := waitingPR(t)
	r.fk.syncHeads(t, r.remote, "success")
	r.fk.mq, r.fk.inQueue[pr.Number], r.fk.dequeueErr = true, true, true
	b := r.bead(t, 7)
	b.Stage, b.HeadSHA, b.Verdict, b.ReviewSHA = StMergeReady, pr.Head.SHA, "APPROVE", pr.Head.SHA
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.fk.issues[7].Labels = nil
	r.tick(t)
	if b := r.bead(t, 7); b.Stage != StPROpen || len(r.fk.queued) != 0 {
		t.Fatalf("still ready to merge: %+v, enqueued %v", b, r.fk.queued)
	}
	r.fk.dequeueErr = false
	r.tick(t)
	if b := r.bead(t, 7); b.Stage != StNeedsHuman || r.fk.inQueue[pr.Number] {
		t.Fatalf("the dequeue was not tried again: %+v", b)
	}
}

// These wait for the decider already: they keep their place, and say why nothing happens.
func TestUnlistedItemKeepsItsRulingAndItsWait(t *testing.T) {
	past := time.Now().Add(-time.Hour).Unix()
	for name, tc := range map[string]struct {
		set      func(b *Bead)
		reported bool
	}{
		"ruling due":   {func(b *Bead) { b.Stage, b.DecideWhy, b.LastError = StNeedsHuman, "which way?", "which way?" }, true},
		"wait is over": {func(b *Bead) { b.Stage, b.WaitUntil, b.WaitThen = StWaiting, past, "look again" }, true},
		"still waits": {func(b *Bead) {
			b.Stage, b.WaitUntil, b.WaitThen, b.LastError = StWaiting, past+7200, "look again", "as noted"
		}, false},
		"with a person": {func(b *Bead) { b.Stage, b.Escalated, b.LastError = StNeedsHuman, true, "a person has to look" }, false},
	} {
		t.Run(name, func(t *testing.T) {
			r, _ := waitingPR(t)
			b := r.bead(t, 7)
			tc.set(b)
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
			r.fk.issues[7].Labels = nil
			r.tick(t)
			now := r.bead(t, 7)
			if now.Stage != b.Stage || now.DecideWhy != b.DecideWhy || now.WaitThen != b.WaitThen || now.Escalated != b.Escalated {
				t.Fatalf("left its place: %+v", now)
			}
			if got := strings.Contains(now.LastError, "no longer labelled actionable"); got != tc.reported || !got && now.LastError != b.LastError {
				t.Fatalf("reported: %v, want %v: %q", got, tc.reported, now.LastError)
			}
		})
	}
}

func TestHeldIssueWithAnOpenPRIsLeftAlone(t *testing.T) {
	r, _ := waitingPR(t)
	stall(t, r)
	r.fk.issues[7].Labels = append(r.fk.issues[7].Labels, Label{r.a.cfg.Labels.Hold})
	r.tick(t)
	if b := r.bead(t, 7); b.Stage != StPROpen || b.Decisions != 0 || b.LastError != "" {
		t.Fatalf("a held item moved: %+v", b)
	}
}
