package main

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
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

func save(t *testing.T, r *rig, i int, set func(*Bead)) {
	t.Helper()
	b := r.bead(t, 7+i)
	set(b)
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
}

// newHead is the state after prs[i]'s round: its new head has checks that still run.
func newHead(t *testing.T, r *rig, pr *fakePR, i int, approved bool) {
	t.Helper()
	pushed(t, r, pr)
	head := r.fk.prs[pr.Number].Head.SHA
	r.fk.checks[head] = "pending"
	save(t, r, i, func(b *Bead) {
		b.Stage, b.HeadSHA, b.LastError = StPROpen, head, ""
		if approved {
			b.Stage, b.Verdict, b.ReviewSHA = StMergeReady, "APPROVE", head
		}
	})
}

// holds says whether the conflict round of pr, which belongs to issue 7+i, waits.
func holds(t *testing.T, r *rig, pr *fakePR, i int) bool {
	t.Helper()
	p, err := r.a.gov.forge.GetPR(context.Background(), "o/r", pr.Number)
	if err != nil {
		t.Fatal(err)
	}
	return r.a.gov.conflictHold(context.Background(), r.bead(t, 7+i), p) != nil
}

func TestConflictTurnEnds(t *testing.T) {
	for name, c := range map[string]struct {
		end func(t *testing.T, r *rig, pr *fakePR, i int)
		// The item's own fix round clears these, so they are also checked while it runs.
		fixing bool
	}{
		"closed": {end: func(t *testing.T, r *rig, pr *fakePR, i int) { pr.State = "closed" }},
		"issue closed": {end: func(t *testing.T, r *rig, pr *fakePR, i int) {
			r.fk.closed[7+i] = "completed"
		}},
		"parked": {end: func(t *testing.T, r *rig, pr *fakePR, i int) {
			save(t, r, i, func(b *Bead) { b.Stage, b.Escalated, b.LastError = StNeedsHuman, true, "parked" })
			r.fk.issues[7+i].Labels = append(r.fk.issues[7+i].Labels, Label{r.a.cfg.Labels.NeedsHuman})
		}},
		"on hold": {end: func(t *testing.T, r *rig, pr *fakePR, i int) {
			r.fk.issues[7+i].Labels = append(r.fk.issues[7+i].Labels, Label{r.a.cfg.Labels.Hold})
		}},
		"checks fail": {end: func(t *testing.T, r *rig, pr *fakePR, i int) { r.fk.checks[pr.Head.SHA] = "failure" }},
		"the gate refused a check": {end: func(t *testing.T, r *rig, pr *fakePR, i int) {
			save(t, r, i, func(b *Bead) {
				b.Stage, b.LastError = StPROpen, refusedCIMark(r.fk.prs[pr.Number].Head.SHA, []string{"lint"})
			})
		}},
		"changes requested": {fixing: true, end: func(t *testing.T, r *rig, pr *fakePR, i int) {
			rv := Review{ID: 99, State: "CHANGES_REQUESTED", AuthorAssociation: "OWNER", Body: "also this"}
			rv.User.Login = "owner"
			pr.reviews = append(pr.reviews, rv)
		}},
		"a pending ruling": {fixing: true, end: func(t *testing.T, r *rig, pr *fakePR, i int) {
			save(t, r, i, func(b *Bead) { b.Direction, b.DirectionPending = "also this", true })
		}},
	} {
		for _, approved := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s approved=%v", name, approved), func(t *testing.T) {
				r, prs := rivals(t, 2)
				first, held := firstRound(t, r, prs)
				one, two := prs[first], prs[held[0]]
				newHead(t, r, one, first, approved)
				if !holds(t, r, two, held[0]) {
					t.Fatal("not held before the turn ends")
				}
				c.end(t, r, one, first)
				if c.fixing {
					save(t, r, first, func(b *Bead) { b.Stage = StFixing })
					if holds(t, r, two, held[0]) {
						t.Fatal("still held during the fix round")
					}
				}
				r.clearBackoff(t)
				r.tick(t)
				if remoteHead(t, r, two) == two.Head.SHA {
					t.Fatalf("no round: %+v", r.bead(t, 7+held[0]))
				}
			})
		}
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
	t.Run("the round finds the base already merged", func(t *testing.T) {
		r, prs := rivals(t, 2)
		first := 0
		if prs[1].Number < prs[0].Number {
			first = 1
		}
		one := prs[first]
		// The PRs' branches hold this main, while GitHub still reports them dirty.
		tip := strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", "main"))
		sh(t, r.remote, "git", "update-ref", "refs/heads/main", tip+"~1")
		r.tick(t)
		b := r.bead(t, 7+first)
		if !strings.HasPrefix(b.LastError, errBaseMerged) || b.ConflictTurn != turnMark(one.Number, turnFailed, one.Head.SHA) {
			t.Fatalf("the turn goes on: %q %q", b.LastError, b.ConflictTurn)
		}
		sh(t, r.remote, "git", "update-ref", "refs/heads/main", tip)
		r.tick(t)
		if got := moved(t, r, prs); len(got) != 1 || got[0] != 1-first {
			t.Fatalf("rounds for %v: %+v", got, r.bead(t, 8-first))
		}
	})
}

func TestAReleasedPRHasNoEarlierTurn(t *testing.T) {
	r, prs := rivals(t, 1)
	prs[0].MergeableState = "clean" // no new round takes a turn after the release
	save(t, r, 0, func(b *Bead) {
		b.Stage, b.Escalated, b.LastError = StNeedsHuman, true, "parked"
		b.ConflictTurn = turnMark(prs[0].Number, turnRuns, prs[0].Head.SHA)
	})
	r.tick(t)
	if b := r.bead(t, 7); b.Stage == StNeedsHuman || b.ConflictTurn != "" {
		t.Fatalf("released with its turn: %s %q", b.Stage, b.ConflictTurn)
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

// GitHub merges a queued PR whatever its issue says, so it still holds others.
func TestAQueuedPRKeepsHoldingWhenStopped(t *testing.T) {
	r, prs := rivals(t, 2)
	first, held := firstRound(t, r, prs)
	one := prs[first]
	r.fk.mq = true
	newHead(t, r, one, first, true)
	r.fk.inQueue[one.Number] = true
	r.fk.issues[7+first].Labels = append(r.fk.issues[7+first].Labels, Label{r.a.cfg.Labels.Hold})
	save(t, r, first, func(b *Bead) { b.DirectionPending = true })
	if !holds(t, r, prs[held[0]], held[0]) {
		t.Fatal("not held behind a queued PR")
	}
}

// Where no checks are required, the gate refuses a head with any failed check.
func TestAFailedCheckThatIsNotRequiredEndsTheTurn(t *testing.T) {
	for _, requiredOnly := range []bool{false, true} {
		for _, approved := range []bool{false, true} {
			t.Run(fmt.Sprintf("required only=%v approved=%v", requiredOnly, approved), func(t *testing.T) {
				r, prs := rivals(t, 2)
				if requiredOnly {
					r.a.cfg.Governor.RequiredChecksOnly = []string{"o/r"}
				}
				first, held := firstRound(t, r, prs)
				newHead(t, r, prs[first], first, approved)
				r.fk.required = []string{"test"}
				clear(r.a.gov.forge.req) // read and cached by the first round
				r.fk.checkRuns = map[string][]CheckRun{r.fk.prs[prs[first].Number].Head.SHA: {
					{ID: 1, Name: "test", Status: "completed", Conclusion: "success"},
					{ID: 2, Name: "lint", Status: "completed", Conclusion: "failure"},
				}}
				if got := holds(t, r, prs[held[0]], held[0]); got != requiredOnly {
					t.Fatalf("held = %v, want %v", got, requiredOnly)
				}
			})
		}
	}
}

// A bundle's companion shares the lead's PR, and only the lead says what stops it.
func TestABundleCompanionHoldsNothing(t *testing.T) {
	r, prs := rivals(t, 2)
	first, held := firstRound(t, r, prs)
	one := prs[first]
	r.fk.issues[7+first].Labels = append(r.fk.issues[7+first].Labels, Label{r.a.cfg.Labels.Hold})
	lead := r.bead(t, 7+first)
	mate, err := r.a.store.Ensure("o/r", 9, "Another line", "")
	if err != nil {
		t.Fatal(err)
	}
	mate.Stage, mate.PR, mate.LastError = StPROpen, one.Number, bundledWith(lead.ID)
	if err := r.a.store.Save(mate); err != nil {
		t.Fatal(err)
	}
	r.fk.issues[9] = &Issue{Number: 9, Title: "Another line", Labels: []Label{{"hive/actionable"}}}
	for _, id := range []string{lead.ID, mate.ID} {
		if _, err := r.a.store.db.Exec(`INSERT INTO bundles (bead_id, lead, state, at) VALUES (?, ?, 'open', 0)`, id, lead.ID); err != nil {
			t.Fatal(err)
		}
	}
	if holds(t, r, prs[held[0]], held[0]) {
		t.Fatal("held behind the companion of a lead that is on hold")
	}
}

// contributed gives the lower-numbered of two rivals to a contributor, who has its branch
// in head and was active just now.
func contributed(t *testing.T, head string) (cr *contribRig, prs []*fakePR, theirs, ours int) {
	t.Helper()
	r, prs := rivals(t, 2)
	cr = withHub(t, r)
	if prs[1].Number < prs[0].Number {
		theirs = 1
	}
	cr.contributor(t, "alice", "trusted", "tok-a")
	prs[theirs].Head.Repo.FullName = head
	if _, err := r.a.store.db.Exec(`INSERT INTO contrib_prs (bead, contributor, login, pr) VALUES (?,'c_alice','alice',?)`,
		beadID("o/r", 7+theirs), prs[theirs].Number); err != nil {
		t.Fatal(err)
	}
	return cr, prs, theirs, 1 - theirs
}

// authorFirst ticks while the other PR's issue is on hold, so the author's round starts.
func authorFirst(t *testing.T, cr *contribRig, theirs, ours int) {
	t.Helper()
	is := cr.fk.issues[7+ours]
	labels := is.Labels
	is.Labels = append(slices.Clone(labels), Label{cr.a.cfg.Labels.Hold})
	cr.tick(t)
	is.Labels = labels
	if !cr.a.store.Leased(beadID("o/r", 7+theirs)) {
		t.Fatalf("no round for the author: %+v", cr.bead(t, 7+theirs))
	}
}

// taskEnds answers the conflict task that the session got and waits until the hub took it.
func taskEnds(t *testing.T, cr *contribRig, a *websocket.Conn, how string) {
	t.Helper()
	m := next(t, a)
	for m.Type != "task_assign" {
		m = next(t, a)
	}
	if m.Kind != "fix-pr" || m.FixPRs[0].ConflictDetail == "" {
		t.Fatalf("want a conflict round, got %+v", m)
	}
	_ = a.WriteJSON(wsMsg{Type: how, TaskID: m.TaskID, TaskGen: 1})
	for range 200 {
		if !cr.busy() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the task did not end")
}

func TestAContributorsConflictRoundTakesItsTurn(t *testing.T) {
	cr, prs, theirs, ours := contributed(t, "alice/r")
	r, one, two := cr.rig, prs[theirs], prs[ours]
	a, _ := dial(t, cr.url, "tok-a")
	runs := roleRuns(t, r, "worker")
	still := func(when string) {
		t.Helper()
		r.clearBackoff(t)
		r.tick(t)
		if remoteHead(t, r, two) != two.Head.SHA || roleRuns(t, r, "worker") != runs {
			t.Fatalf("a round started %s: %+v", when, r.bead(t, 7+theirs))
		}
		noRoundCounted(t, r.bead(t, 7+ours))
	}
	authorFirst(t, cr, theirs, ours)
	still("while the author works")
	// The author pushes the resolution, and the new head's checks run.
	dir := filepath.Join(t.TempDir(), "w")
	sh(t, filepath.Dir(dir), "git", "clone", "-q", "-b", one.Head.Ref, r.remote, dir)
	sh(t, dir, "git", "-c", "user.name=a", "-c", "user.email=a@a", "commit", "-q", "--allow-empty", "-m", "merge main")
	sh(t, dir, "git", "push", "-q", "origin", one.Head.Ref)
	pushed(t, r, one)
	r.fk.checks[r.fk.prs[one.Number].Head.SHA] = "pending"
	taskEnds(t, cr, a, "task_complete")
	still("while the author's new head is in CI")
	still("while the author's new head is in CI")
}

func TestAContributorsRoundThatDoesNotRunHoldsNothing(t *testing.T) {
	for _, head := range []string{"o/r", "alice/r"} {
		t.Run(head+" the author has no session", func(t *testing.T) {
			cr, prs, _, ours := contributed(t, head)
			cr.tick(t)
			if got := moved(t, cr.rig, prs); len(got) != 1 || got[0] != ours {
				t.Fatalf("rounds for %v, want %d: %+v", got, ours, cr.bead(t, 7+ours))
			}
		})
		for _, how := range []string{"task_declined", "task_complete"} {
			t.Run(head+" "+how+" without a push", func(t *testing.T) {
				cr, prs, theirs, ours := contributed(t, head)
				a, _ := dial(t, cr.url, "tok-a")
				authorFirst(t, cr, theirs, ours)
				if !holds(t, cr.rig, prs[ours], ours) {
					t.Fatal("not held while the author works")
				}
				taskEnds(t, cr, a, how)
				cr.clearBackoff(t)
				cr.tick(t)
				// The author's retry goes behind, so it does not run beside the other round.
				if got := moved(t, cr.rig, prs); len(got) != 1 || got[0] != ours || cr.a.store.Leased(beadID("o/r", 7+theirs)) {
					t.Fatalf("rounds for %v, want only %d: %+v", got, ours, cr.bead(t, 7+theirs))
				}
			})
		}
	}
}

// Both PRs had a round before. Whichever item is stepped first, one round starts.
func TestAnAuthorsEarlierTurnStartsNoSecondRound(t *testing.T) {
	for theirs := range 2 {
		for _, session := range []bool{false, true} {
			t.Run(fmt.Sprintf("author of %d session=%v", theirs, session), func(t *testing.T) {
				r, prs := rivals(t, 2)
				cr := withHub(t, r)
				cr.contributor(t, "alice", "trusted", "tok-a")
				if _, err := r.a.store.db.Exec(`INSERT INTO contrib_prs (bead, contributor, login, pr) VALUES (?,'c_alice','alice',?)`,
					beadID("o/r", 7+theirs), prs[theirs].Number); err != nil {
					t.Fatal(err)
				}
				for i, pr := range prs {
					save(t, r, i, func(b *Bead) { b.ConflictTurn = turnMark(pr.Number, turnRuns, "old") })
				}
				if session {
					dial(t, cr.url, "tok-a")
				}
				runs := roleRuns(t, r, "worker")
				r.tick(t)
				rounds := roleRuns(t, r, "worker") - runs
				if r.a.store.Leased(beadID("o/r", 7+theirs)) {
					rounds++
				}
				if rounds != 1 {
					t.Fatalf("%d rounds: %+v %+v", rounds, r.bead(t, 7), r.bead(t, 8))
				}
			})
		}
	}
}

// A running round is ahead of a PR that had its round before and would come first.
func TestARunningRoundHoldsAnEarlierTurn(t *testing.T) {
	for _, author := range []bool{false, true} {
		t.Run(fmt.Sprintf("author=%v", author), func(t *testing.T) {
			r, prs := rivals(t, 2)
			low := 0
			if prs[1].Number < prs[0].Number {
				low = 1
			}
			high := 1 - low
			for i, pr := range prs {
				save(t, r, i, func(b *Bead) { b.ConflictTurn = turnMark(pr.Number, turnRuns, "old") })
			}
			if holds(t, r, prs[low], low) {
				t.Fatal("held with no round running")
			}
			id := beadID("o/r", 7+high)
			if author {
				withHub(t, r)
				if _, err := r.a.store.db.Exec(`INSERT INTO contrib_prs (bead, contributor, login, pr) VALUES (?,'c_alice','alice',?)`, id, prs[high].Number); err != nil {
					t.Fatal(err)
				}
				if _, err := r.a.store.db.Exec(`INSERT INTO contrib_tasks (task_id, task_gen, contributor, bead, kind, assigned_at, progress_at, conflict_head)
					VALUES ('t',1,'c_alice',?,'fix-pr',0,0,?)`, id, prs[high].Head.SHA); err != nil {
					t.Fatal(err)
				}
			} else {
				r.a.gov.mu.Lock()
				r.a.gov.jobs[id] = &Job{Bead: id, Role: "worker", Why: "conflict"}
				r.a.gov.mu.Unlock()
				defer func() {
					r.a.gov.mu.Lock()
					delete(r.a.gov.jobs, id)
					r.a.gov.mu.Unlock()
				}()
			}
			if !holds(t, r, prs[low], low) {
				t.Fatal("not held while the other PR's round runs")
			}
		})
	}
}

// The author's fix round for anything else ends the PR's turn, as a worker's does.
func TestAnAuthorsFixRoundEndsTheTurn(t *testing.T) {
	for _, why := range []string{"ci", "review", "human", "decision", "metadata"} {
		t.Run(why, func(t *testing.T) {
			cr, prs, theirs, _ := contributed(t, "alice/r")
			a, _ := dial(t, cr.url, "tok-a")
			p, err := cr.a.gov.forge.GetPR(context.Background(), "o/r", prs[theirs].Number)
			if err != nil {
				t.Fatal(err)
			}
			b := cr.bead(t, 7+theirs)
			b.ConflictTurn = turnMark(p.Number, turnRuns, p.Head.SHA)
			if !cr.h.fix(context.Background(), b, p, &Feedback{Why: why}) || next(t, a).Type != "task_assign" {
				t.Fatal("no round")
			}
			if b.ConflictTurn != "" {
				t.Fatalf("the turn goes on: %q", b.ConflictTurn)
			}
		})
	}
}

// reviewedAt gives prs[i] an early review that asks for changes at its current head.
func reviewedAt(t *testing.T, r *rig, pr *fakePR, i int) {
	t.Helper()
	r.a.cfg.Governor.EarlyReview = true
	save(t, r, i, func(b *Bead) {
		b.Verdict, b.VerdictBody, b.ReviewSHA, b.HeadSHA = "REQUEST_CHANGES", "fix it", pr.Head.SHA, pr.Head.SHA
	})
}

func lowest(prs []*fakePR) (low, high int) {
	if prs[1].Number < prs[0].Number {
		return 1, 0
	}
	return 0, 1
}

func running(r *rig, i int) {
	id := beadID("o/r", 7+i)
	r.a.gov.mu.Lock()
	defer r.a.gov.mu.Unlock()
	r.a.gov.jobs[id] = &Job{Bead: id, Role: "worker", Why: "conflict"}
}

// What asks for another fix round does not end the wait while the conflict round of the
// marked PR still comes first: one tick starts one round.
func TestAMarkedPRWithAChangeRequestStillGetsOneRound(t *testing.T) {
	for name, set := range map[string]func(t *testing.T, r *rig, pr *fakePR, i int){
		"early review, checks pending": reviewedAt,
		"early review, checks passed": func(t *testing.T, r *rig, pr *fakePR, i int) {
			reviewedAt(t, r, pr, i)
			r.fk.checks[pr.Head.SHA] = "success"
		},
		"a verdict with needs": func(t *testing.T, r *rig, pr *fakePR, i int) {
			reviewedAt(t, r, pr, i)
			r.fk.checks[pr.Head.SHA] = "success"
			save(t, r, i, func(b *Bead) { b.ReviewNeeds = `{"pr_text":"x"}` })
		},
		"a person": func(t *testing.T, r *rig, pr *fakePR, i int) {
			rv := Review{ID: 99, State: "CHANGES_REQUESTED", AuthorAssociation: "OWNER", Body: "also this"}
			rv.User.Login = "owner"
			pr.reviews = append(pr.reviews, rv)
		},
		"a ruling": func(t *testing.T, r *rig, pr *fakePR, i int) {
			save(t, r, i, func(b *Bead) { b.Direction, b.DirectionPending = "also this", true })
		},
	} {
		for _, turns := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s turns=%v", name, turns), func(t *testing.T) {
				r, prs := rivals(t, 2)
				if turns {
					for i, pr := range prs {
						save(t, r, i, func(b *Bead) { b.ConflictTurn = turnMark(pr.Number, turnRuns, "old") })
					}
				}
				low, high := lowest(prs)
				set(t, r, prs[low], low)
				if !holds(t, r, prs[high], high) {
					t.Fatal("not held behind the PR whose conflict round is next")
				}
				runs := roleRuns(t, r, "worker")
				r.tick(t)
				if got := moved(t, r, prs); len(got) != 1 || got[0] != low || roleRuns(t, r, "worker") != runs+1 {
					t.Fatalf("rounds for %v, want only %d: %+v %+v", got, low, r.bead(t, 7), r.bead(t, 8))
				}
			})
		}
	}
}

// A running round holds others whatever is on record for its PR.
func TestARunningRoundHoldsWithAChangeRequest(t *testing.T) {
	for name, set := range map[string]func(t *testing.T, r *rig, pr *fakePR, i int){
		"early review": reviewedAt,
		"a ruling": func(t *testing.T, r *rig, pr *fakePR, i int) {
			save(t, r, i, func(b *Bead) { b.Direction, b.DirectionPending = "also this", true })
		},
		"a retry after no change": func(t *testing.T, r *rig, pr *fakePR, i int) {
			save(t, r, i, func(b *Bead) { b.LastError = conflictMark(pr.Head.SHA) + ": " + errNoChange.Error() })
		},
	} {
		for _, author := range []bool{false, true} {
			if author && name == "a retry after no change" {
				continue // a retry of an author's round holds nothing
			}
			t.Run(fmt.Sprintf("%s author=%v", name, author), func(t *testing.T) {
				r, prs := rivals(t, 2)
				// The higher number, so that only the running round puts it first.
				low, high := lowest(prs)
				set(t, r, prs[high], high)
				save(t, r, high, func(b *Bead) {
					b.Stage, b.ConflictTurn = StFixing, turnMark(prs[high].Number, turnRuns, prs[high].Head.SHA)
				})
				if author {
					id := beadID("o/r", 7+high)
					withHub(t, r)
					if _, err := r.a.store.db.Exec(`INSERT INTO contrib_prs (bead, contributor, login, pr) VALUES (?,'c_alice','alice',?)`, id, prs[high].Number); err != nil {
						t.Fatal(err)
					}
					if _, err := r.a.store.db.Exec(`INSERT INTO contrib_tasks (task_id, task_gen, contributor, bead, kind, assigned_at, progress_at, conflict_head)
						VALUES ('t',1,'c_alice',?,'fix-pr',0,0,?)`, id, prs[high].Head.SHA); err != nil {
						t.Fatal(err)
					}
				} else {
					running(r, high)
					defer clear(r.a.gov.jobs)
				}
				if !holds(t, r, prs[low], low) {
					t.Fatal("not held while the other PR's round runs")
				}
			})
		}
	}
}

// A change request ends the wait when its fix round is what the PR gets next.
func TestAChangeRequestEndsTheWaitWhenItsRoundIsNext(t *testing.T) {
	for name, c := range map[string]struct {
		set  func(t *testing.T, r *rig, pr *fakePR, i int)
		held bool
	}{
		"unmarked, checks passed": {func(t *testing.T, r *rig, pr *fakePR, i int) {
			r.fk.checks[pr.Head.SHA] = "success"
			save(t, r, i, func(b *Bead) { b.LastError = "" })
		}, false},
		"unmarked, checks run": {func(t *testing.T, r *rig, pr *fakePR, i int) {
			r.fk.checkRuns = map[string][]CheckRun{pr.Head.SHA: {
				{ID: 1, Name: "test", Status: "completed", Conclusion: "success"},
				{ID: 2, Name: "slow", Status: "in_progress"},
			}}
			save(t, r, i, func(b *Bead) { b.LastError = "" })
		}, false},
		"unmarked, checks failed": {func(t *testing.T, r *rig, pr *fakePR, i int) {
			r.fk.checks[pr.Head.SHA] = "failure"
			save(t, r, i, func(b *Bead) { b.LastError = "" })
		}, true},
		"unmarked, a required check never reported": {func(t *testing.T, r *rig, pr *fakePR, i int) {
			r.fk.required = []string{"never"}
			clear(r.a.gov.forge.req)
			r.fk.checkRuns = map[string][]CheckRun{pr.Head.SHA: {{ID: 1, Name: "test", Status: "completed", Conclusion: "success"}}}
			save(t, r, i, func(b *Bead) { b.LastError = "" })
			if err := r.a.store.setStageSince(beadID("o/r", 7+i), time.Now().Add(-requiredGrace-time.Minute)); err != nil {
				t.Fatal(err)
			}
		}, true},
		"marked, its fix round was chosen": {func(t *testing.T, r *rig, pr *fakePR, i int) {
			r.fk.checks[pr.Head.SHA] = "success"
			save(t, r, i, func(b *Bead) { b.Stage = StFixing })
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			r, prs := rivals(t, 2)
			low, high := lowest(prs)
			reviewedAt(t, r, prs[low], low)
			c.set(t, r, prs[low], low)
			if got := holds(t, r, prs[high], high); got != c.held {
				t.Fatalf("held = %v, want %v", got, c.held)
			}
		})
	}
}

// A conflicting PR without the mark holds others only while something still starts its
// conflict round.
func TestAnUnmarkedPRHoldsOnlyWhileItsRoundComes(t *testing.T) {
	green := CheckRun{ID: 1, Name: "test", Status: "completed", Conclusion: "success"}
	red := CheckRun{ID: 1, Name: "test", Status: "completed", Conclusion: "failure"}
	gate := func(status, conclusion string) CheckRun {
		return CheckRun{ID: 2, Name: proofGateName, Status: status, Conclusion: conclusion}
	}
	configured := func(r *rig) {
		r.a.cfg.E2EProof = map[string]*E2EProof{"o/r": {Check: proofGateName, Workflow: "e2e.yml", Prefix: "E2E:"}}
	}
	needsProof := func(pr *fakePR) { pr.Labels = append(pr.Labels, Label{"needs-e2e"}) }
	approve := func(b *Bead, head string) {
		b.Stage, b.Verdict, b.ReviewSHA, b.HeadSHA = StMergeReady, "APPROVE", head, head
	}
	for name, c := range map[string]struct {
		checks []CheckRun
		set    func(r *rig, pr *fakePR, b *Bead)
		held   bool
	}{
		"failed checks, not handled":   {[]CheckRun{red}, nil, true},
		"failed checks, handled":       {[]CheckRun{red}, func(r *rig, pr *fakePR, b *Bead) { b.CIHandledSHA = pr.Head.SHA }, false},
		"approved, failed and handled": {[]CheckRun{red}, func(r *rig, pr *fakePR, b *Bead) { approve(b, pr.Head.SHA); b.CIHandledSHA = pr.Head.SHA }, false},
		"a CI fix round was chosen":    {[]CheckRun{red}, func(r *rig, pr *fakePR, b *Bead) { b.Stage = StFixing }, false},
		"the gate refused a check": {[]CheckRun{green}, func(r *rig, pr *fakePR, b *Bead) {
			approve(b, pr.Head.SHA)
			b.LastError = refusedCIMark(pr.Head.SHA, []string{"lint"})
		}, false},
		"approved, checks passed":      {[]CheckRun{green}, func(r *rig, pr *fakePR, b *Bead) { approve(b, pr.Head.SHA) }, true},
		"approved, the merge refused":  {[]CheckRun{green}, func(r *rig, pr *fakePR, b *Bead) { approve(b, pr.Head.SHA); b.LastError = mergeRefusedMark + "no" }, false},
		"approved, not queued again":   {[]CheckRun{green}, func(r *rig, pr *fakePR, b *Bead) { approve(b, pr.Head.SHA); b.LastError = queueCauseMark + pr.Head.SHA }, false},
		"approved, the label's proof":  {[]CheckRun{green}, func(r *rig, pr *fakePR, b *Bead) { approve(b, pr.Head.SHA); needsProof(pr) }, false},
		"approved, the config's proof": {[]CheckRun{green}, func(r *rig, pr *fakePR, b *Bead) { approve(b, pr.Head.SHA); configured(r) }, false},
		"approved, the proof can come": {[]CheckRun{green}, func(r *rig, pr *fakePR, b *Bead) {
			approve(b, pr.Head.SHA)
			configured(r)
			r.a.cfg.E2EProof["o/r"].Dispatch = true
		}, true},
		"approved, the proof runs":      {[]CheckRun{green, gate("in_progress", "")}, func(r *rig, pr *fakePR, b *Bead) { approve(b, pr.Head.SHA); needsProof(pr) }, true},
		"approved, the proof passed":    {[]CheckRun{green, gate("completed", "success")}, func(r *rig, pr *fakePR, b *Bead) { approve(b, pr.Head.SHA); needsProof(pr) }, true},
		"not reviewed, the proof lacks": {[]CheckRun{green}, func(r *rig, pr *fakePR, b *Bead) { needsProof(pr) }, true},
	} {
		t.Run(name, func(t *testing.T) {
			r, prs := rivals(t, 2)
			low, high := lowest(prs)
			one := prs[low]
			r.fk.checkRuns = map[string][]CheckRun{one.Head.SHA: c.checks}
			save(t, r, low, func(b *Bead) {
				b.LastError = ""
				if c.set != nil {
					c.set(r, one, b)
				}
			})
			if got := holds(t, r, prs[high], high); got != c.held {
				t.Fatalf("held = %v, want %v", got, c.held)
			}
		})
	}
}

// The reviewer's two states: neither PR ever got a round.
func TestAPRWithoutARoundOfItsOwnDoesNotStopTheOther(t *testing.T) {
	for name, set := range map[string]func(r *rig, pr *fakePR, b *Bead){
		"released after its failed checks": func(r *rig, pr *fakePR, b *Bead) {
			r.fk.checks[pr.Head.SHA] = "failure"
			b.CIHandledSHA = pr.Head.SHA
		},
		"approved without its proof": func(r *rig, pr *fakePR, b *Bead) {
			r.fk.checks[pr.Head.SHA] = "success"
			pr.Labels = append(pr.Labels, Label{"needs-e2e"})
			b.Stage, b.Verdict, b.ReviewSHA, b.HeadSHA = StMergeReady, "APPROVE", pr.Head.SHA, pr.Head.SHA
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, prs := rivals(t, 2)
			low, high := lowest(prs)
			save(t, r, low, func(b *Bead) {
				b.LastError = ""
				set(r, prs[low], b)
			})
			r.tick(t)
			if got := moved(t, r, prs); len(got) != 1 || got[0] != high {
				t.Fatalf("rounds for %v, want %d: %+v %+v", got, high, r.bead(t, 7), r.bead(t, 8))
			}
		})
	}
}
