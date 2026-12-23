package main

import (
	"context"
	"strings"
	"testing"
	"time"
)

// ownerMergeRig parks issue 7's approved PR for the owner's merge: its review
// quorum approved it, and no decider ruling is left to merge it, nor the extra
// one that an approved head gets (extraRuling).
func ownerMergeRig(t *testing.T, env ...string) (*rig, *fakePR) {
	t.Helper()
	r, _ := quorumRig(t, []string{"rev-claude:claude", "rev-gemini:gemini"}, env...)
	r.a.cfg.Governor.GuardedPaths = []string{"o/r:README.md"}
	pr := approvedPR(t, r)
	b := r.bead(t, 7)
	b.Decisions, b.ExtraRuling = r.a.cfg.Governor.MaxDecisions, extraDirected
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

// These tests look at the forge, the runs and the database only, never at a
// name that merge_wait.go defines: so they also compile, and fail on the
// missing upkeep, against the code from before it.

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
	t.Run("hard limit reached", func(t *testing.T) {
		r, _ := ownerMergeRig(t)
		b := r.bead(t, 7)
		b.ConflictTotal = conflictTotalFactor * r.a.cfg.Governor.MaxRetries
		_ = r.a.store.Save(b)
		runs := roleRuns(t, r, "worker")
		r.pushToMain(t, "README.md", "a line from main")
		r.setConflict(true)
		r.look(t)
		stillParked(t, r)
		wantComment(t, r, "could not keep PR")
		if b := r.bead(t, 7); !strings.Contains(b.LastError, parkConflictCap) || roleRuns(t, r, "worker") != runs {
			t.Fatalf("a round ran past the hard limit, or the limit is not in the reason: %+v", b)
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
	edits := r.fk.edits
	r.look(t)
	if r.fk.edits != edits {
		t.Fatal("an unchanged state was written again")
	}
	r.setConflict(false)
	r.look(t) // the correction did not end the upkeep
	wantComment(t, r, "**ready to merge**")
	wantComment(t, r, "`o/r#42` is merged")
}

// parkedFor sets how long the item has waited for the owner.
func parkedFor(t *testing.T, r *rig, d time.Duration) {
	t.Helper()
	if _, err := r.a.store.db.Exec(`UPDATE beads SET stage_since = ?`, time.Now().Add(-d).Unix()); err != nil {
		t.Fatal(err)
	}
}

// setPR changes what GitHub says of the PR.
func (r *rig) setPR(change func()) {
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	change()
}

func dontWantComment(t *testing.T, r *rig, not string) {
	t.Helper()
	if c := comments(r, 7); strings.Contains(c, not) {
		t.Fatalf("the escalation says %q:\n%s", not, c)
	}
}

// steady: another look at the same state edits nothing.
func steady(t *testing.T, r *rig) {
	t.Helper()
	stillParked(t, r)
	edits := r.fk.edits
	r.look(t)
	if r.fk.edits != edits {
		t.Fatalf("an unchanged state was written again:\n%s", comments(r, 7))
	}
}

// A branch that hive-lite cannot update goes stale without a conflict. The
// escalation says so, whatever the reason.
func TestOwnerMergeWaitSaysWhenItCannotUpdate(t *testing.T) {
	const cannot = "could not keep PR"
	fork := func(pr *fakePR) {
		pr.Head.Repo = &struct {
			FullName string `json:"full_name"`
		}{"someone/r"}
	}
	t.Run("a fork behind a strict branch rule", func(t *testing.T) {
		r, pr := ownerMergeRig(t)
		r.setPR(func() { fork(pr); pr.MergeableState = "behind"; r.fk.behind = 5 })
		r.look(t)
		wantComment(t, r, cannot)
		wantComment(t, r, "on a fork")
		if branchUpdates(r) != 0 {
			t.Fatal("pushed to a fork")
		}
		steady(t, r)
		r.setPR(func() { pr.MergeableState = "clean"; r.fk.behind = 0 }) // its author updated it
		r.look(t)
		wantComment(t, r, "**ready to merge**")
	})
	t.Run("a stale fork that still merges", func(t *testing.T) {
		r, pr := ownerMergeRig(t)
		r.setPR(func() { fork(pr); r.fk.behind = 5 })
		r.look(t)
		dontWantComment(t, r, "on a fork") // parked just now
		parkedFor(t, r, 25*time.Hour)
		r.look(t)
		wantComment(t, r, "**ready to merge**")
		wantComment(t, r, "on a fork")
		r.setPR(func() { r.fk.behind++ })
		steady(t, r)
	})
	t.Run("GitHub refuses the update", func(t *testing.T) {
		for _, state := range []string{"behind", "clean"} {
			r, pr := ownerMergeRig(t)
			parkedFor(t, r, 25*time.Hour)
			r.setPR(func() {
				pr.MergeableState, r.fk.behind = state, 5
				r.fk.updateFail = &HTTPError{Status: 422, Body: "a rule forbids the update"}
			})
			r.look(t)
			wantComment(t, r, "a rule forbids the update")
			if state == "behind" {
				wantComment(t, r, cannot)
				dontWantComment(t, r, "**ready to merge**")
			}
			steady(t, r)
			tried := branchUpdates(r)
			r.setPR(func() { r.fk.updateFail = nil })
			r.look(t)
			if branchUpdates(r) != tried+1 {
				t.Fatalf("%s: a failed update was not tried again", state)
			}
			wantComment(t, r, "not ready to merge yet")
		}
	})
	t.Run("GitHub accepts the update and makes no new head", func(t *testing.T) {
		r, pr := ownerMergeRig(t)
		parkedFor(t, r, 25*time.Hour)
		r.setPR(func() { pr.MergeableState, r.fk.behind = "behind", 5 })
		r.look(t)
		wantComment(t, r, "not ready to merge yet")
		r.look(t)
		wantComment(t, r, cannot)
		wantComment(t, r, "no new head")
		steady(t, r)
	})
	t.Run("behind again within the hour", func(t *testing.T) {
		r, pr := ownerMergeRig(t)
		r.setPR(func() { pr.MergeableState, r.fk.behind = "behind", 5 })
		r.look(t)
		wantComment(t, r, "not ready to merge yet")
		wantComment(t, r, "at most once an hour")
		steady(t, r)
	})
}

// What the escalation says holds for the head the PR has now, and for its
// checks as they are now.
func TestOwnerMergeWaitTakesBackReady(t *testing.T) {
	// ready is a rig whose escalation says that the PR is ready.
	ready := func(t *testing.T) (*rig, *fakePR) {
		r, pr := ownerMergeRig(t)
		r.pushToMain(t, "README.md", "a line from main")
		r.setConflict(true)
		r.look(t)
		r.setConflict(false)
		r.fk.syncHeads(t, r.remote, "success")
		r.look(t)
		r.look(t)
		wantComment(t, r, "**ready to merge** at "+short(pr.Head.SHA))
		return r, pr
	}
	push := func(t *testing.T, r *rig, pr *fakePR, ci string) string {
		old := pr.Head.SHA
		tree := strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", old+"^{tree}"))
		sha := strings.TrimSpace(sh(t, r.remote, "git", "-c", "user.name=p", "-c", "user.email=p@x", "commit-tree", tree, "-p", old, "-m", "a push"))
		sh(t, r.remote, "git", "update-ref", "refs/heads/"+pr.Head.Ref, sha)
		r.fk.syncHeads(t, r.remote, ci)
		// headLags: hive-lite's own push is no longer recent
		r.a.roles.coolMu.Lock()
		r.a.roles.pushed = nil
		r.a.roles.coolMu.Unlock()
		return sha
	}
	t.Run("a new head while its CI is pending", func(t *testing.T) {
		r, pr := ready(t)
		sha := push(t, r, pr, "pending")
		r.tick(t) // at once: not only when the next look at the old head is due
		dontWantComment(t, r, "**ready to merge**")
		wantComment(t, r, "not ready to merge yet")
		wantComment(t, r, short(sha))
		steady(t, r)
	})
	t.Run("a new head while GitHub works out whether it merges", func(t *testing.T) {
		r, pr := ready(t)
		r.setPR(func() { pr.MergeableState = "unknown" })
		sha := push(t, r, pr, "pending")
		r.tick(t)
		dontWantComment(t, r, "**ready to merge**")
		wantComment(t, r, short(sha))
	})
	t.Run("a new head whose checks are not there yet", func(t *testing.T) {
		r, pr := ready(t)
		reviews := roleRuns(t, r, "reviewer")
		push(t, r, pr, "none")
		r.look(t)
		r.look(t)
		dontWantComment(t, r, "**ready to merge**")
		if n := roleRuns(t, r, "reviewer"); n != reviews {
			t.Fatalf("%d reviews before the checks registered", n-reviews)
		}
	})
	t.Run("a new head after the last one failed", func(t *testing.T) {
		r, pr := ready(t)
		r.fk.syncHeads(t, r.remote, "failure")
		r.look(t)
		wantComment(t, r, "CI fails there: test")
		push(t, r, pr, "pending")
		r.tick(t)
		dontWantComment(t, r, "CI fails there")
		wantComment(t, r, "not ready to merge yet")
	})
	t.Run("the first head after parking", func(t *testing.T) {
		r, pr := ownerMergeRig(t)
		sha := push(t, r, pr, "pending")
		r.look(t)
		wantComment(t, r, "not ready to merge yet")
		wantComment(t, r, short(sha))
	})
	t.Run("the checks of a ready head run again", func(t *testing.T) {
		for name, rig := range map[string]func(*testing.T) (*rig, *fakePR){
			"said ready":  ready,
			"just parked": func(t *testing.T) (*rig, *fakePR) { return ownerMergeRig(t) },
		} {
			t.Run(name, func(t *testing.T) {
				r, _ := rig(t)
				reviews := roleRuns(t, r, "reviewer")
				r.look(t)
				// The head is older than stallAfter; the re-run is not.
				_, _ = r.a.store.db.Exec(`UPDATE beads SET merge_wait = json_set(merge_wait, '$.since', ?)`, time.Now().Add(-2*stallAfter).Unix())
				r.fk.syncHeads(t, r.remote, "pending")
				r.look(t)
				dontWantComment(t, r, "**ready to merge**")
				dontWantComment(t, r, "has not finished")
				wantComment(t, r, "not ready to merge yet")
				r.fk.syncHeads(t, r.remote, "failure")
				r.look(t)
				wantComment(t, r, "could not keep PR")
				wantComment(t, r, "CI fails there: test")
				steady(t, r)
				r.fk.syncHeads(t, r.remote, "success")
				r.look(t)
				wantComment(t, r, "**ready to merge**")
				if n := roleRuns(t, r, "reviewer"); n != reviews {
					t.Fatalf("the same head was reviewed again %d times", n-reviews)
				}
				steady(t, r)
			})
		}
	})
	t.Run("a review that failed on the last head", func(t *testing.T) {
		r, pr := ready(t)
		push(t, r, pr, "success")
		if _, err := r.a.store.db.Exec(`UPDATE beads SET merge_wait = json_set(merge_wait, '$.err', 'review failed (9): timeout', '$.tries', 9)`); err != nil {
			t.Fatal(err)
		}
		r.look(t)
		r.look(t)
		wantComment(t, r, "**ready to merge** at "+short(pr.Head.SHA))
	})
}

// A head without checks is reviewed at once where the repo has no CI. Where it
// has CI, they may only not have registered yet, and the review waits for them.
func TestOwnerMergeWaitWithoutChecks(t *testing.T) {
	// newHead runs a conflict round; no check reports on the head it makes.
	newHead := func(t *testing.T, r *rig, pr *fakePR) {
		t.Helper()
		old := pr.Head.SHA
		r.pushToMain(t, "README.md", "a line from main")
		r.setConflict(true)
		r.look(t)
		r.setConflict(false)
		r.fk.syncHeads(t, r.remote, "none")
		if pr.Head.SHA == old {
			t.Fatalf("no conflict round: %+v", r.bead(t, 7))
		}
	}
	reviewed := func(t *testing.T, r *rig, want int, why string) {
		t.Helper()
		if n := roleRuns(t, r, "reviewer"); n != want {
			t.Fatalf("%s: %d review runs, want %d\n%s", why, n, want, comments(r, 7))
		}
		stillParked(t, r)
	}
	t.Run("no CI", func(t *testing.T) {
		r, pr := ownerMergeRig(t)
		reviews := roleRuns(t, r, "reviewer")
		// The base's checks (a deploy, say) are not the PR's.
		r.setPR(func() { r.fk.checks[pr.Head.SHA] = "none"; r.fk.checks["main"] = "success" })
		newHead(t, r, pr)
		r.look(t)
		reviewed(t, r, reviews+2, "the first look at a head of a repo with no CI")
		r.look(t)
		wantComment(t, r, "**ready to merge** at "+short(pr.Head.SHA))
	})
	t.Run("CI reports commit statuses only", func(t *testing.T) {
		r, pr := ownerMergeRig(t)
		reviews := roleRuns(t, r, "reviewer")
		r.setPR(func() {
			r.fk.checks[pr.Head.SHA] = "none"
			r.fk.statuses = map[string][]commitStatus{pr.Head.SHA: {{Context: "ci/x", State: "success"}}}
		})
		newHead(t, r, pr)
		r.look(t)
		reviewed(t, r, reviews, "the statuses may still come")
	})
	t.Run("CI has not registered", func(t *testing.T) {
		r, pr := ownerMergeRig(t)
		reviews := roleRuns(t, r, "reviewer")
		newHead(t, r, pr)
		r.look(t)
		r.look(t)
		reviewed(t, r, reviews, "the checks may still come")
		wantComment(t, r, "not ready to merge yet")
		r.fk.syncHeads(t, r.remote, "success")
		r.look(t)
		reviewed(t, r, reviews+2, "the checks came and passed")
	})
	t.Run("CI never registers", func(t *testing.T) {
		r, pr := ownerMergeRig(t)
		reviews := roleRuns(t, r, "reviewer")
		newHead(t, r, pr)
		r.look(t)
		reviewed(t, r, reviews, "the checks may still come")
		if _, err := r.a.store.db.Exec(`UPDATE beads SET merge_wait = json_set(merge_wait, '$.since', ?)`, time.Now().Add(-noCIGrace-time.Minute).Unix()); err != nil {
			t.Fatal(err)
		}
		r.look(t)
		reviewed(t, r, reviews+2, "the grace period is over")
	})
	// Without a reviewed head to compare with, the base branch tells.
	for state, want := range map[string]int{"none": 2, "success": 0} {
		t.Run("no head was reviewed, base checks "+state, func(t *testing.T) {
			r, pr := ownerMergeRig(t)
			reviews := roleRuns(t, r, "reviewer")
			newHead(t, r, pr)
			r.setPR(func() { r.fk.checks["main"] = state })
			b := r.bead(t, 7)
			b.ReviewSHA, b.Verdict = "", ""
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
			r.look(t)
			reviewed(t, r, reviews+want, "the first look")
		})
	}
}
