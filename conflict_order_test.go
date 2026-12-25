package main

import (
	"strings"
	"testing"
)

// rivals has n PRs that change README.md, all in the state that gateConflict leaves.
// prs[i] belongs to issue 7+i, and their numbers need not follow that order.
func rivals(t *testing.T, n int) (r *rig, prs []*fakePR) {
	t.Helper()
	r = newRig(t, "auto-merge")
	for i := range n {
		r.fk.issues[7+i] = &Issue{Number: 7 + i, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	}
	for i := 0; i < n && len(r.fk.prs) < n; i++ {
		r.tick(t)
	}
	prs = make([]*fakePR, n)
	for _, pr := range r.fk.prs {
		i, _ := issueOfBranch(pr.Head.Ref)
		prs[i-7] = pr
	}
	r.fk.syncHeads(t, r.remote, "")
	r.pushToMain(t, "README.md", "a line someone else landed")
	for i, pr := range prs {
		if pr == nil {
			t.Fatalf("want %d PRs: %v", n, r.fk.prs)
		}
		r.fk.checks[pr.Head.SHA] = "pending"
		pr.MergeableState = "dirty"
		b := r.bead(t, 7+i)
		b.Stage, b.LastError = StPROpen, conflictMark(pr.Head.SHA)
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
	}
	conflictWorker(t, r, "sed -i '/^<<<<<<< /d;/^=======$/d;/^>>>>>>> /d' README.md", "done")
	return r, prs
}

// moved lists the PRs that have a new head.
func moved(t *testing.T, r *rig, prs []*fakePR) (out []int) {
	t.Helper()
	for i, pr := range prs {
		if remoteHead(t, r, pr) != pr.Head.SHA {
			out = append(out, i)
		}
	}
	return out
}

// firstRound ticks once: exactly the lowest-numbered PR gets a round.
func firstRound(t *testing.T, r *rig, prs []*fakePR) (first int, held []int) {
	t.Helper()
	runs := roleRuns(t, r, "worker")
	for i, pr := range prs {
		if pr.Number < prs[first].Number {
			first = i
		}
	}
	r.tick(t)
	if got := moved(t, r, prs); len(got) != 1 || got[0] != first || roleRuns(t, r, "worker") != runs+1 {
		t.Fatalf("rounds for %v, want only %d", got, first)
	}
	for i := range prs {
		if i != first {
			held = append(held, i)
			noRoundCounted(t, r.bead(t, 7+i))
		}
	}
	return first, held
}

// pushed is what GitHub says after a round's push.
func pushed(t *testing.T, r *rig, pr *fakePR) {
	t.Helper()
	pr.MergeableState = "clean"
	r.fk.syncHeads(t, r.remote, "")
}

func TestOverlappingConflictsGetOneRoundAtATime(t *testing.T) {
	for _, n := range []int{2, 3} {
		r, prs := rivals(t, n)
		first, held := firstRound(t, r, prs)
		one := prs[first]
		pushed(t, r, one)
		stillHeld := func(when string) {
			t.Helper()
			for range 2 {
				r.clearBackoff(t)
				r.tick(t)
			}
			for _, i := range held {
				if remoteHead(t, r, prs[i]) != prs[i].Head.SHA {
					t.Fatalf("%d PRs: a round started %s: %+v", n, when, r.bead(t, 7+first))
				}
				noRoundCounted(t, r.bead(t, 7+i))
			}
		}
		r.fk.checks[one.Head.SHA] = "pending"
		stillHeld("while the first PR's checks run")
		r.fk.mq = true // the approved PR stays open in the queue
		r.fk.checks[one.Head.SHA] = "success"
		stillHeld("while the first PR is reviewed and queued")
		if b := r.bead(t, 7+first); b.Verdict != "APPROVE" || !r.fk.inQueue[one.Number] {
			t.Fatalf("the first PR is not approved and queued: %+v", b)
		}
		one.Merged, one.State, r.fk.inQueue[one.Number] = true, "closed", false
		runs := roleRuns(t, r, "worker")
		r.clearBackoff(t)
		r.tick(t)
		if roleRuns(t, r, "worker") != runs+1 {
			t.Fatalf("%d PRs: want one more round after the merge, got %d", n, roleRuns(t, r, "worker")-runs)
		}
	}
}

func TestConflictTurnEnds(t *testing.T) {
	save := func(t *testing.T, r *rig, i int, set func(*Bead)) {
		t.Helper()
		b := r.bead(t, 7+i)
		set(b)
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
	}
	for name, end := range map[string]func(t *testing.T, r *rig, pr *fakePR, i int){
		"closed": func(t *testing.T, r *rig, pr *fakePR, i int) { pr.State = "closed" },
		"parked": func(t *testing.T, r *rig, pr *fakePR, i int) {
			save(t, r, i, func(b *Bead) { b.Stage, b.Escalated, b.LastError = StNeedsHuman, true, "parked" })
			r.fk.issues[7+i].Labels = append(r.fk.issues[7+i].Labels, Label{r.a.cfg.Labels.NeedsHuman})
		},
		"on hold": func(t *testing.T, r *rig, pr *fakePR, i int) {
			r.fk.issues[7+i].Labels = append(r.fk.issues[7+i].Labels, Label{r.a.cfg.Labels.Hold})
		},
		"checks fail": func(t *testing.T, r *rig, pr *fakePR, i int) { r.fk.checks[pr.Head.SHA] = "failure" },
		"changes requested": func(t *testing.T, r *rig, pr *fakePR, i int) {
			rv := Review{ID: 99, State: "CHANGES_REQUESTED", AuthorAssociation: "OWNER", Body: "also this"}
			rv.User.Login = "owner"
			pr.reviews = append(pr.reviews, rv)
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, prs := rivals(t, 2)
			first, held := firstRound(t, r, prs)
			one, two := prs[first], prs[held[0]]
			pushed(t, r, one)
			r.fk.checks[one.Head.SHA] = "pending"
			end(t, r, one, first)
			r.clearBackoff(t)
			r.tick(t)
			if remoteHead(t, r, two) == two.Head.SHA {
				t.Fatalf("no round: %+v", r.bead(t, 7+held[0]))
			}
		})
	}
	for name, script := range map[string]string{"the round fails": "exit 1", "the round changes nothing": ":"} {
		t.Run(name, func(t *testing.T) {
			r, prs := rivals(t, 2)
			conflictWorker(t, r, script, "done")
			runs := roleRuns(t, r, "worker")
			r.tick(t)
			if roleRuns(t, r, "worker") != runs+1 {
				t.Fatal("want one round")
			}
			conflictWorker(t, r, "sed -i '/^<<<<<<< /d;/^=======$/d;/^>>>>>>> /d' README.md", "done")
			r.tick(t)
			// The failed PR is in backoff, so the round is the other one's.
			if got := moved(t, r, prs); len(got) != 1 || prs[got[0]].Number < min(prs[0].Number, prs[1].Number)+1 {
				t.Fatalf("rounds for %v: %s %s", got, r.bead(t, 7).LastError, strings.TrimSpace(r.bead(t, 8).LastError))
			}
		})
	}
}

// A PR that conflicts again after its round keeps its place while it is held.
func TestHeldPRKeepsItsConflictTurn(t *testing.T) {
	r, prs := rivals(t, 2)
	for i, pr := range prs {
		b := r.bead(t, 7+i)
		b.ConflictTurn = turnMark(pr.Number, turnRuns, "old")
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
	}
	_, held := firstRound(t, r, prs)
	if b := r.bead(t, 7+held[0]); !b.hasTurn(prs[held[0]].Number) {
		t.Fatalf("the hold took its turn: %q", b.ConflictTurn)
	}
}
