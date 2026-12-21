package main

import (
	"strings"
	"testing"
)

// A PR whose CI failed while it is behind its base gets its base merged in
// before a fix round, once per round: main had often fixed the failure
// (hive-lite#147; gtk-office-suite#1337 and tunaOS#5128 escalated on
// 2026-12-20 and an update-branch fixed them). An up-to-date or
// conflicting branch goes straight to the fix round.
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
	t.Run("conflicts", func(t *testing.T) {
		r := newRig(t, "auto-merge")
		r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
		r.tick(t)
		r.fk.behind, r.fk.updateRefuse = 3, true
		r.fk.syncHeads(t, r.remote, "build-red")
		r.tick(t)
		if b := r.bead(t, 8); b.Retries != 1 {
			t.Fatalf("a refused update-branch blocked the fix round: %+v", b)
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
