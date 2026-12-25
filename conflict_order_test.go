package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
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

// A PR with hive-lite's conflict mark gets a conflict round whatever GitHub says of it, so
// it is in the same line as a dirty one, and the two never wait for each other.
func TestAMarkedPRThatGitHubCallsMergeableStillGetsOneRound(t *testing.T) {
	for _, state := range []string{"clean", "unstable", "blocked", "behind", "unknown"} {
		for _, approved := range []bool{true, false} {
			for _, marked := range []int{0, 1} {
				t.Run(fmt.Sprintf("%s approved=%v PR %d", state, approved, marked), func(t *testing.T) {
					r, prs := rivals(t, 2)
					prs[marked].MergeableState = state
					for i, pr := range prs {
						r.fk.checks[pr.Head.SHA] = "success"
						b := r.bead(t, 7+i)
						// The other one had its round before, so it is checked without a mark's help.
						b.ConflictTurn = turnMark(pr.Number, turnRuns, "old")
						if approved {
							b.Verdict, b.ReviewSHA, b.HeadSHA = "APPROVE", pr.Head.SHA, pr.Head.SHA
						}
						if err := r.a.store.Save(b); err != nil {
							t.Fatal(err)
						}
					}
					runs := roleRuns(t, r, "worker")
					r.tick(t)
					if got := moved(t, r, prs); len(got) != 1 || roleRuns(t, r, "worker") != runs+1 {
						t.Fatalf("rounds for %v, want one: %+v %+v", got, r.bead(t, 7), r.bead(t, 8))
					}
				})
			}
		}
	}
}

// After the first PR's round, the second one's round waits while the first one's E2E proof
// can still pass, and starts once it cannot.
func TestConflictTurnLastsWhileTheE2EProofCanPass(t *testing.T) {
	green := CheckRun{ID: 1, Name: "test", Status: "completed", Conclusion: "success"}
	gate := func(status, conclusion string) CheckRun {
		return CheckRun{ID: 2, Name: proofGateName, Status: status, Conclusion: conclusion}
	}
	other := CheckRun{ID: 3, Name: "slow", Status: "in_progress"}
	workflow := func(r *rig) {
		r.a.cfg.E2EProof = map[string]*E2EProof{"o/r": {Check: proofGateName, Workflow: "e2e.yml", Prefix: "E2E:"}}
	}
	run := func(r *rig, pr *fakePR, status, conclusion string) {
		r.fk.runs = append(r.fk.runs, WorkflowRun{ID: 5, Status: status, Conclusion: conclusion,
			HeadSHA: r.fk.prs[pr.Number].Head.SHA, Event: "workflow_dispatch", HTMLURL: "https://example/run/5"})
	}
	for name, c := range map[string]struct {
		required []string
		checks   []CheckRun
		set      func(r *rig, pr *fakePR)
		held     bool
	}{
		"the gate runs":                    {[]string{"test"}, []CheckRun{green, gate("in_progress", "")}, nil, true},
		"the gate is queued":               {[]string{"test"}, []CheckRun{green, gate("queued", "")}, nil, true},
		"a required gate runs":             {[]string{proofGateName}, []CheckRun{green, gate("in_progress", "")}, nil, true},
		"the gate failed":                  {[]string{"test"}, []CheckRun{green, gate("completed", "failure")}, nil, false},
		"the gate failed, others run":      {[]string{"test"}, []CheckRun{green, gate("completed", "failure"), other}, nil, false},
		"the proof run runs":               {[]string{"test"}, []CheckRun{green, gate("completed", "failure")}, func(r *rig, pr *fakePR) { workflow(r); run(r, pr, "in_progress", "") }, true},
		"the proof run of a required gate": {[]string{proofGateName}, []CheckRun{green, gate("completed", "failure")}, func(r *rig, pr *fakePR) { workflow(r); run(r, pr, "queued", "") }, true},
		"the proof run is not yet written": {[]string{"test"}, []CheckRun{green, gate("completed", "failure")}, func(r *rig, pr *fakePR) { workflow(r); run(r, pr, "completed", "success") }, true},
		"the proof run is yet to start":    {[]string{"test"}, []CheckRun{green, gate("completed", "failure")}, func(r *rig, pr *fakePR) { workflow(r); r.a.cfg.E2EProof["o/r"].Dispatch = true }, true},
		"the written proof is settling": {[]string{"test"}, []CheckRun{green, gate("completed", "failure")}, func(r *rig, pr *fakePR) {
			workflow(r)
			run(r, pr, "completed", "success")
			r.fk.prs[pr.Number].Body = "E2E: https://example/run/5"
		}, true},
		"nothing starts a proof run": {[]string{"test"}, []CheckRun{green, gate("completed", "failure")}, func(r *rig, pr *fakePR) { workflow(r) }, false},
		"the gate has yet to report": {[]string{"test"}, []CheckRun{green, other}, func(r *rig, pr *fakePR) { workflow(r) }, true},
		"another check failed too":   {[]string{"test"}, []CheckRun{{ID: 1, Name: "test", Status: "completed", Conclusion: "failure"}, gate("completed", "failure")}, func(r *rig, pr *fakePR) { workflow(r); run(r, pr, "in_progress", "") }, false},
		"the proof run failed":       {[]string{"test"}, []CheckRun{green, gate("completed", "failure")}, func(r *rig, pr *fakePR) { workflow(r); run(r, pr, "completed", "failure") }, false},
	} {
		for _, approved := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s approved=%v", name, approved), func(t *testing.T) {
				r, prs := rivals(t, 2)
				first, held := firstRound(t, r, prs)
				one, two := prs[first], prs[held[0]]
				pushed(t, r, one)
				head := r.fk.prs[one.Number].Head.SHA
				r.fk.required = c.required
				r.fk.checkRuns = map[string][]CheckRun{head: c.checks}
				if c.set != nil {
					c.set(r, one)
				}
				b := r.bead(t, 7+first)
				b.Stage, b.HeadSHA, b.LastError = StPROpen, head, ""
				// hive-lite backs an item off while its proof settles.
				b.BackoffUntil = time.Now().Add(proofSettle).Unix()
				if approved {
					b.Stage, b.Verdict, b.ReviewSHA = StMergeReady, "APPROVE", head
				}
				if err := r.a.store.Save(b); err != nil {
					t.Fatal(err)
				}
				waiting := r.bead(t, 7+held[0])
				pr, err := r.a.gov.forge.GetPR(context.Background(), "o/r", two.Number)
				if err != nil {
					t.Fatal(err)
				}
				if got := r.a.gov.conflictHold(context.Background(), waiting, pr) != nil; got != c.held {
					t.Fatalf("held = %v, want %v", got, c.held)
				}
			})
		}
	}
}
