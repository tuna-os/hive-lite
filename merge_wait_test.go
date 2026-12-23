package main

import (
	"context"
	"strings"
	"testing"
	"time"
)

// ownerMergeRig parks issue 7's approved PR for the owner's merge: its review
// quorum approved it, and no decider ruling is left to merge it.
func ownerMergeRig(t *testing.T, env ...string) (*rig, *fakePR) {
	t.Helper()
	r, _ := quorumRig(t, []string{"rev-claude:claude", "rev-gemini:gemini"}, env...)
	r.a.cfg.Governor.GuardedPaths = []string{"o/r:README.md"}
	pr := approvedPR(t, r)
	b := r.bead(t, 7)
	b.Decisions = r.a.cfg.Governor.MaxDecisions
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.look(t)
	stillParked(t, r)
	if b := r.bead(t, 7); !strings.Contains(b.LastError, "no decider ruling is left") {
		t.Fatalf("not parked for the owner's merge: %+v", b)
	}
	return r, pr
}

// look ticks with every backoff over.
func (r *rig) look(t *testing.T) {
	t.Helper()
	r.clearBackoff(t)
	_, _ = r.a.store.db.Exec(`UPDATE beads SET merge_wait = json_remove(merge_wait, '$.until') WHERE merge_wait != ''`)
	r.tick(t)
}

// stillParked: the item is in the owner's queue and he was pinged once.
func stillParked(t *testing.T, r *rig) {
	t.Helper()
	if b := r.bead(t, 7); b.Stage != StNeedsHuman || !b.Escalated {
		t.Fatalf("the item left the owner's queue: %+v", b)
	}
	ownerQueued(t, r, 7)
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	n := 0
	for _, c := range r.fk.comments[7] {
		if strings.Contains(c.Body, escalationMarker) {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d escalation comments, want one: %+v", n, r.fk.comments[7])
	}
}

func (r *rig) setConflict(on bool) {
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	r.fk.conflict = on
}

func wantComment(t *testing.T, r *rig, want string) {
	t.Helper()
	if c := comments(r, 7); !strings.Contains(c, want) {
		t.Fatalf("the escalation does not say %q:\n%s", want, c)
	}
}

func branchUpdates(r *rig) int {
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	return strings.Count(strings.Join(r.fk.writes, "\n"), "PUT /pulls/")
}

// A PR that waits only for the owner's merge was frozen: main moved on, and it
// conflicted by the time he looked (hive-lite#306; PRs #112 and #178).
func TestOwnerMergeParkedPRStaysMergeable(t *testing.T) {
	t.Run("conflict", func(t *testing.T) {
		r, pr := ownerMergeRig(t)
		old, reviews := pr.Head.SHA, roleRuns(t, r, "reviewer")
		since := func() (at int64) {
			_ = r.a.store.db.QueryRow(`SELECT stage_since FROM beads WHERE issue = 7`).Scan(&at)
			return at
		}
		if _, err := r.a.store.db.Exec(`UPDATE beads SET stage_since = stage_since - 100`); err != nil {
			t.Fatal(err)
		}
		parkedAt := since()
		main := r.pushToMain(t, "README.md", "a line from main")
		r.setConflict(true)
		r.look(t)
		if ps := parents(t, r.remote, pr.Head.Ref); len(ps) != 2 || ps[0] != old || ps[1] != main {
			t.Fatalf("no conflict round merged main (%s) into %s: parents %v, bead %+v", main, old, ps, r.bead(t, 7))
		}
		stillParked(t, r)
		wantComment(t, r, "not ready to merge yet")
		if n := r.bead(t, 7).ConflictRounds; n != 1 {
			t.Fatalf("%d conflict rounds counted, want 1", n)
		}

		r.setConflict(false)
		r.fk.syncHeads(t, r.remote, "pending")
		r.look(t) // CI runs on the new head: no review yet, and not ready
		if n := roleRuns(t, r, "reviewer"); n != reviews || strings.Contains(comments(r, 7), "**ready to merge**") {
			t.Fatalf("%d new reviews before CI passed:\n%s", n-reviews, comments(r, 7))
		}
		r.fk.syncHeads(t, r.remote, "success")
		r.look(t) // the review
		if n := roleRuns(t, r, "reviewer"); n != reviews+2 {
			t.Fatalf("%d reviews of the new head, want its quorum of 2", n-reviews)
		}
		stillParked(t, r)
		r.look(t)
		stillParked(t, r)
		wantComment(t, r, "**ready to merge** at "+short(pr.Head.SHA))
		if strings.Contains(comments(r, 7), "not ready to merge") || pr.Merged {
			t.Fatalf("merged %v, comments:\n%s", pr.Merged, comments(r, 7))
		}
		if at := since(); at != parkedAt {
			t.Fatalf("the time in the queue started over (%d, was %d): an answer given meanwhile would be missed", at, parkedAt)
		}
		edits := r.fk.edits
		r.look(t)
		if r.fk.edits != edits {
			t.Fatal("an unchanged state was written again")
		}
	})
	t.Run("stale", func(t *testing.T) {
		r, _ := ownerMergeRig(t)
		r.fk.behind = 5
		r.look(t)
		if n := branchUpdates(r); n != 0 {
			t.Fatalf("a PR parked just now was updated %d times", n)
		}
		if _, err := r.a.store.db.Exec(`UPDATE beads SET stage_since = ?`, time.Now().Add(-25*time.Hour).Unix()); err != nil {
			t.Fatal(err)
		}
		r.look(t)
		r.look(t)
		if n := branchUpdates(r); n != 1 {
			t.Fatalf("a stale PR was updated %d times, want once a day", n)
		}
		stillParked(t, r)
	})
	t.Run("update refused over a conflict", func(t *testing.T) {
		r, pr := ownerMergeRig(t)
		main := r.pushToMain(t, "README.md", "a line from main")
		r.fk.behind, r.fk.updateRefuse = 1, true
		if _, err := r.a.store.db.Exec(`UPDATE beads SET stage_since = ?`, time.Now().Add(-25*time.Hour).Unix()); err != nil {
			t.Fatal(err)
		}
		r.look(t)
		if ps := parents(t, r.remote, pr.Head.Ref); len(ps) != 2 || ps[1] != main {
			t.Fatalf("no conflict round: parents %v, bead %+v", ps, r.bead(t, 7))
		}
		stillParked(t, r)
	})
	t.Run("rounds used up", func(t *testing.T) {
		r, _ := ownerMergeRig(t)
		b := r.bead(t, 7)
		b.ConflictRounds = r.a.cfg.Governor.MaxRetries
		_ = r.a.store.Save(b)
		runs := roleRuns(t, r, "worker")
		r.setConflict(true)
		r.look(t)
		r.look(t)
		stillParked(t, r)
		wantComment(t, r, "could not keep PR")
		if b := r.bead(t, 7); !strings.Contains(b.LastError, parkConflictCap) || roleRuns(t, r, "worker") != runs {
			t.Fatalf("a round ran past the cap, or the cap is not in the reason: %+v", b)
		}
	})
	t.Run("round fails", func(t *testing.T) {
		r, _ := ownerMergeRig(t, "CONFLICT_UNRESOLVED=1")
		r.pushToMain(t, "README.md", "a line from main")
		r.setConflict(true)
		for range 3 * r.a.cfg.Governor.MaxRetries {
			r.look(t)
		}
		stillParked(t, r)
		wantComment(t, r, "could not keep PR")
		if n := roleRuns(t, r, "worker") - 1; n < 1 || n > r.a.cfg.Governor.MaxRetries {
			t.Fatalf("%d conflict rounds, want 1 to %d", n, r.a.cfg.Governor.MaxRetries)
		}
	})
	// What broke #112: the merge was clean, and a test crashed after it.
	t.Run("new head fails CI", func(t *testing.T) {
		r, _ := ownerMergeRig(t)
		r.pushToMain(t, "other.txt", "a line from main")
		r.setConflict(true)
		r.look(t)
		r.setConflict(false)
		r.fk.syncHeads(t, r.remote, "build-red")
		r.look(t)
		stillParked(t, r)
		wantComment(t, r, "CI fails there: build")
	})
	t.Run("new head refused by its review", func(t *testing.T) {
		r, _ := ownerMergeRig(t)
		r.pushToMain(t, "README.md", "a line from main")
		r.setConflict(true)
		r.look(t)
		r.setConflict(false)
		r.fk.syncHeads(t, r.remote, "success")
		for _, n := range []string{"rev-claude", "rev-gemini"} {
			r.a.cfg.Agents[n].Env["VERDICT_JSON"] = `{"verdict":"REQUEST_CHANGES","summary":"the merge dropped a line and changes the guarded path"}`
		}
		r.look(t)
		r.look(t)
		stillParked(t, r)
		wantComment(t, r, "the merge dropped a line")
	})
	// The decider answers the guarded-path question with ESCALATE: also a
	// wait for the owner's merge only.
	t.Run("the decider hands the merge to the owner", func(t *testing.T) {
		r, _ := quorumRig(t, []string{"rev-claude:claude"}, `DECISION_JSON={"decision":"ESCALATE","who":"owner","rationale":"The change is needed."}`)
		r.a.cfg.Governor.GuardedPathsOwnerOnly = []string{"o/r:README.md"}
		pr := approvedPR(t, r)
		r.look(t)
		r.look(t)
		stillParked(t, r)
		main := r.pushToMain(t, "README.md", "a line from main")
		r.setConflict(true)
		r.look(t)
		if ps := parents(t, r.remote, pr.Head.Ref); len(ps) != 2 || ps[1] != main {
			t.Fatalf("no conflict round: parents %v, bead %+v", ps, r.bead(t, 7))
		}
		stillParked(t, r)
	})
	t.Run("a decision stays frozen", func(t *testing.T) {
		r := withDecider(newRig(t, "auto-merge"))
		r.a.cfg.Governor.Maintainer = "boss"
		pr := approvedPR(t, r)
		b := r.bead(t, 7)
		b.Decisions = r.a.cfg.Governor.MaxDecisions
		r.a.gov.escalateWith(context.Background(), b, whoOwner, "the decider escalated: which licence?", "", false)
		_ = r.a.store.Save(b)
		old := pr.Head.SHA
		r.pushToMain(t, "README.md", "a line from main")
		r.setConflict(true)
		r.fk.behind = 5
		_, _ = r.a.store.db.Exec(`UPDATE beads SET stage_since = ?`, time.Now().Add(-48*time.Hour).Unix())
		r.look(t)
		if head := strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)); head != old || branchUpdates(r) != 0 {
			t.Fatalf("a PR parked for a decision was touched: %s, was %s", head, old)
		}
		stillParked(t, r)
	})
}

// An escalation may also name a check that hive-lite runs (done_probe.go). Its
// comment then says both, and correcting it does not end the PR's upkeep.
func TestOwnerMergeWaitKeepsItsDoneProbe(t *testing.T) {
	r, _ := ownerMergeRig(t)
	r.fk.prs[41] = &fakePR{PRState: PRState{PR: PR{Number: 41}, State: "open"}}
	probe := func(number int) {
		t.Helper()
		b := r.bead(t, 7)
		r.a.gov.setProbe(b, &DoneProbe{Kind: probePRMerged, Repo: "o/r", Number: number}, whoOwner)
		b.ConflictRounds = r.a.cfg.Governor.MaxRetries // no round is left
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
	}
	probe(41)
	r.setConflict(true)
	r.look(t)
	stillParked(t, r)
	wantComment(t, r, "could not keep PR")
	wantComment(t, r, "`o/r#41` is merged")

	// The comment names another check than the one that runs: it is corrected.
	probe(42)
	m := r.a.store.CommentMark("o/r", 7, escalationMarker)
	m.At -= int64(2 * probeEvery / time.Second)
	r.a.store.SetCommentMark("o/r", 7, escalationMarker, m)
	r.tick(t)
	stillParked(t, r)
	wantComment(t, r, "could not keep PR")
	wantComment(t, r, "`o/r#42` is merged")
	if b := r.bead(t, 7); b.MergeWait == "" || !mergeOnly(b.parkedWhy()) {
		t.Fatalf("the PR's upkeep ended: %+v", b)
	}
	edits := r.fk.edits
	r.look(t)
	if r.fk.edits != edits {
		t.Fatal("an unchanged state was written again")
	}
	r.setConflict(false)
	r.look(t)
	wantComment(t, r, "**ready to merge**")
	wantComment(t, r, "`o/r#42` is merged")
}
