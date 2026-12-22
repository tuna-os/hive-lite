package main

import (
	"fmt"
	"strings"
	"testing"
)

// A PR whose CI failed while it is behind its base gets its base merged in
// before a fix round, once per round: main had often fixed the failure
// (hive-lite#147; gtk-office-suite#1337 and tunaOS#5128 escalated on
// 2026-12-20 and an update-branch fixed them). An up-to-date
// branch goes straight to the fix round. A branch GitHub refuses to update
// because it conflicts with its base gets a conflict round, not a CI fix
// round (hive-lite#273); any other refusal leaves the fix round as it is.
func TestStaleBranchUpdatedBeforeCIFixRound(t *testing.T) {
	updates := func(r *rig) int {
		r.fk.mu.Lock()
		defer r.fk.mu.Unlock()
		return strings.Count(strings.Join(r.fk.writes, "\n"), "PUT /pulls/")
	}
	t.Run("behind", func(t *testing.T) {
		r := newRig(t, "auto-merge")
		r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
		r.tick(t)
		r.fk.behind = 3
		r.fk.syncHeads(t, r.remote, "build-red")
		r.tick(t)
		b := r.bead(t, 8)
		if updates(r) != 1 || b.Retries != 0 || b.Stage == StFixing || !strings.HasPrefix(b.LastError, branchUpdatedMark) {
			t.Fatalf("want one update-branch and no fix round: writes %v bead %+v", r.fk.writes, b)
		}
		r.clearBackoff(t)
		r.tick(t) // still red after the update: now a fix round, no second update
		if b := r.bead(t, 8); updates(r) != 1 || b.Retries != 1 {
			t.Fatalf("want a fix round after the update: writes %v bead %+v", r.fk.writes, b)
		}
	})
	t.Run("up to date", func(t *testing.T) {
		r := newRig(t, "auto-merge")
		r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
		r.tick(t)
		r.fk.syncHeads(t, r.remote, "build-red")
		r.tick(t)
		if b := r.bead(t, 8); updates(r) != 0 || b.Retries != 1 {
			t.Fatalf("an up-to-date branch was updated or got no fix round: %+v", b)
		}
	})
	// README.md is what the fake worker changes, so that push conflicts;
	// other.txt merges cleanly.
	for _, file := range []string{"README.md", "other.txt"} {
		for _, refused := range []bool{false, true} {
			t.Run(fmt.Sprintf("conflicts/%s/refused checks %v", file, refused), func(t *testing.T) {
				r := newRig(t, "auto-merge")
				r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
				r.tick(t)
				main := r.pushToMain(t, file, "a line from main")
				r.fk.behind, r.fk.updateRefuse = 3, true
				r.fk.syncHeads(t, r.remote, "build-red")
				pr := r.fk.onlyPR()
				if refused { // the merge gate named the failing check
					b := r.bead(t, 8)
					b.LastError = refusedCIMark(pr.Head.SHA, []string{"build"})
					_ = r.a.store.Save(b)
				}
				r.tick(t)
				b := r.bead(t, 8)
				if b.Retries != 0 || b.ConflictRounds != 1 {
					t.Fatalf("want a conflict round and no fix round, got %d fix and %d conflict rounds: %+v", b.Retries, b.ConflictRounds, b)
				}
				if ps := parents(t, r.remote, pr.Head.Ref); len(ps) != 2 || ps[1] != main {
					t.Fatalf("head's parents %v: main (%s) was not merged in", ps, main)
				}
			})
		}
	}
	t.Run("update fails for another reason", func(t *testing.T) {
		for _, fail := range []*HTTPError{
			{422, `{"message":"expected head sha didn't match current head ref."}`},
			{403, `{"message":"Resource not accessible by integration"}`},
			{502, `{"message":"Server Error"}`},
		} {
			r := newRig(t, "auto-merge")
			r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
			r.tick(t)
			r.fk.behind, r.fk.updateFail = 3, fail
			r.fk.syncHeads(t, r.remote, "build-red")
			r.tick(t)
			if b := r.bead(t, 8); b.Retries != 1 || b.ConflictRounds != 0 {
				t.Fatalf("%v: want a fix round and no conflict round: %+v", fail, b)
			}
		}
	})
	// A conflict round that keeps failing on the same head stops at the cap.
	t.Run("conflict rounds stay bounded", func(t *testing.T) {
		r := newRig(t, "auto-merge")
		r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
		r.tick(t)
		r.fk.behind, r.fk.updateRefuse = 3, true
		r.fk.syncHeads(t, r.remote, "build-red")
		b := r.bead(t, 8)
		b.ConflictRounds = r.a.cfg.Governor.MaxRetries
		_ = r.a.store.Save(b)
		r.tick(t)
		if b := r.bead(t, 8); !b.Escalated || b.Retries != 0 || roleRuns(t, r, "worker") != 1 {
			t.Fatalf("used-up conflict rounds did not stop the PR: %+v", b)
		}
	})
	// last_error loses the update's mark to a usage limit, a restart or a
	// no-change round; the head still shows it (tuna-desktop#2181, updated
	// four times in a row on 2026-12-21).
	t.Run("mark lost", func(t *testing.T) {
		for _, lost := range []string{errLimit.Error() + ": every worker agent is cooling down", "interrupted by a restart: x"} {
			r := newRig(t, "auto-merge")
			r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
			r.tick(t)
			r.fk.behind = 3
			r.fk.syncHeads(t, r.remote, "build-red")
			b := r.bead(t, 8)
			b.LastError = lost
			_ = r.a.store.Save(b)
			r.fk.updated = map[string]bool{r.fk.onlyPR().Head.SHA: true}
			r.tick(t)
			if b := r.bead(t, 8); updates(r) != 0 || b.Retries != 1 {
				t.Fatalf("after %q: an updated head was updated again or got no fix round: writes %v bead %+v", lost, r.fk.writes, b)
			}
		}
	})
	t.Run("no change goes to the decider", func(t *testing.T) {
		r := newRig(t, "auto-merge")
		r.a.cfg.Roles.Decider = []string{"fake"}
		r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
		r.tick(t)
		r.fk.behind = 3
		r.fk.syncHeads(t, r.remote, "build-red")
		b := r.bead(t, 8)
		b.LastError, b.Retries = errNoChange.Error()+"; the agent said: the check is flaky", 1
		b.HeadSHA = r.fk.onlyPR().Head.SHA
		_ = r.a.store.Save(b)
		r.fk.updated = map[string]bool{b.HeadSHA: true}
		r.tick(t)
		if b := r.bead(t, 8); updates(r) != 0 || b.Decisions != 1 {
			t.Fatalf("a no-change round on an updated head did not reach the decider: writes %v bead %+v", r.fk.writes, b)
		}
	})
}
