package main

import (
	"strings"
	"testing"
	"time"
)

const codeOwnerRuleset = "Waiting on code owner review from hanthor."

func (r *rig) merges() int {
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	return r.fk.merges
}

func codeOwnerParked(t *testing.T, r *rig) {
	t.Helper()
	b := r.bead(t, 7)
	if b.Stage != StNeedsHuman || !b.Escalated {
		t.Fatalf("not parked for the owner: %+v", b)
	}
	ownerQueued(t, r, 7)
	c := comments(r, 7)
	for _, want := range []string{"PR #", "waits for a code owner's review from `hanthor`"} {
		if !strings.Contains(c, want) {
			t.Fatalf("the comment does not say %q:\n%s", want, c)
		}
	}
	for _, raw := range []string{"Repository rule violations", `"status"`, `{"message"`} {
		if strings.Contains(c, raw) {
			t.Fatalf("the comment holds the raw refusal %q:\n%s", raw, c)
		}
	}
}

// staysParked: nothing changed, so nothing is tried or ruled on again.
func staysParked(t *testing.T, r *rig, merges int) {
	t.Helper()
	rulings := roleRuns(t, r, "decider")
	for range 5 {
		r.look(t)
	}
	if n := r.merges(); n != merges {
		t.Fatalf("%d merge attempts, want %d: %+v", n, merges, r.bead(t, 7))
	}
	if n := roleRuns(t, r, "decider"); n != rulings {
		t.Fatalf("%d more decider runs on the same refusal", n-rulings)
	}
	codeOwnerParked(t, r)
}

func codeOwnerRig(t *testing.T) (*rig, *fakePR) {
	t.Helper()
	r := newRig(t, "auto-merge")
	r.a.cfg.Governor.Maintainer = "boss"
	r.fk.ruleset = codeOwnerRuleset
	pr := approvedPR(t, r)
	for range 3 {
		r.tick(t)
	}
	return r, pr
}

func TestCodeOwnerRefusalParksForTheOwner(t *testing.T) {
	r, _ := codeOwnerRig(t)
	codeOwnerParked(t, r)
	staysParked(t, r, 1)
}

func TestCodeOwnerRefusalAfterADeciderMerge(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	r.fk.mu.Lock()
	r.fk.ruleset = codeOwnerRuleset
	r.fk.mu.Unlock()
	r.a.cfg.Governor.GuardedPaths = nil
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success")
	pr := r.fk.onlyPR()
	b := r.bead(t, 7)
	b.Stage, b.HeadSHA = StNeedsHuman, pr.Head.SHA
	if err := r.a.gov.applyDecision(t.Context(), b, r.fk.issues[7], &pr.PRState, &Decision{Decision: "MERGE", Rationale: "Sound.", Agent: "judge"}); err != nil {
		t.Fatalf("the ruling failed: %v", err)
	}
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	if b.Decisions != 1 {
		t.Fatalf("%d rulings counted, want 1", b.Decisions)
	}
	codeOwnerParked(t, r)
	staysParked(t, r, 1)
}

func TestCodeOwnerRefusalAfterAQuorumMerge(t *testing.T) {
	r, _ := quorumRig(t, []string{"rev-claude:claude", "rev-gemini:gemini"}, quorumMerge)
	r.a.cfg.Governor.GuardedPaths = []string{"o/r:README.md"}
	r.fk.ruleset = codeOwnerRuleset
	openedPR(t, r)
	for i := 0; i < 20 && !r.bead(t, 7).Escalated; i++ {
		directTick(t, r)
	}
	codeOwnerParked(t, r)
	if b := r.bead(t, 7); b.Decisions != 1 {
		t.Fatalf("%d rulings counted, want 1: %+v", b.Decisions, b)
	}
	staysParked(t, r, 1)
}

func TestCodeOwnerParkResumes(t *testing.T) {
	approve := func(r *rig, pr *fakePR, id int64, login string) {
		r.setPR(func() {
			pr.reviews = append(pr.reviews, Review{ID: id, State: "APPROVED", User: User{login}})
		})
	}
	t.Run("the owner approves", func(t *testing.T) {
		r, pr := codeOwnerRig(t)
		reviews := roleRuns(t, r, "reviewer")
		r.setPR(func() { r.fk.ruleset = "" })
		approve(r, pr, 50, "hanthor")
		for range 3 {
			r.look(t)
		}
		b := r.bead(t, 7)
		if !pr.Merged || b.Escalated || hasLabel(r.fk.issues[7].Labels, r.a.cfg.Labels.NeedsHuman) {
			t.Fatalf("merged=%v after the approval: %+v", pr.Merged, b)
		}
		if n := roleRuns(t, r, "reviewer"); n != reviews {
			t.Fatalf("%d more reviews of an unchanged head", n-reviews)
		}
	})
	t.Run("an approval that is not enough is tried once", func(t *testing.T) {
		r, pr := codeOwnerRig(t)
		approve(r, pr, 50, "colleague")
		for range 3 {
			r.look(t)
		}
		staysParked(t, r, 2)
	})
	t.Run("an approval by a bot", func(t *testing.T) {
		r, pr := codeOwnerRig(t)
		approve(r, pr, 51, "other[bot]")
		staysParked(t, r, 1)
	})
	t.Run("an approval of the head before", func(t *testing.T) {
		r, pr := codeOwnerRig(t)
		old, reviews := pr.Head.SHA, roleRuns(t, r, "reviewer")
		r.pushTo(t, pr.Head.Ref, "other.txt", "more")
		r.fk.syncHeads(t, r.remote, "success")
		if pr.Head.SHA == old {
			t.Fatal("the head did not move")
		}
		approve(r, pr, 50, "hanthor")
		r.setPR(func() { r.fk.ruleset = "" })
		for range 8 {
			r.look(t)
		}
		if b := r.bead(t, 7); !pr.Merged || b.Escalated {
			t.Fatalf("merged=%v after the approval of the head before: %+v", pr.Merged, b)
		}
		if n := roleRuns(t, r, "reviewer"); n <= reviews {
			t.Fatal("the new head merged without a review")
		}
	})
	t.Run("an approval that lands during the refusal", func(t *testing.T) {
		r := newRig(t, "auto-merge")
		r.a.cfg.Governor.Maintainer = "boss"
		r.fk.ruleset = codeOwnerRuleset
		r.fk.onRefusal = func() {
			pr := r.fk.onlyPR()
			pr.reviews = append(pr.reviews, Review{ID: 50, State: "APPROVED", User: User{"hanthor"}})
			r.fk.ruleset, r.fk.onRefusal = "", nil
		}
		pr := approvedPR(t, r)
		for range 4 {
			r.look(t)
		}
		if b := r.bead(t, 7); !pr.Merged || b.Escalated {
			t.Fatalf("merged=%v: %+v", pr.Merged, b)
		}
	})
	t.Run("the owner merges", func(t *testing.T) {
		r, pr := codeOwnerRig(t)
		r.setPR(func() { pr.Merged, pr.State = true, "closed" })
		for range 3 {
			r.look(t)
		}
		b := r.bead(t, 7)
		// The fake's issue stays open, so the item goes on to its next part.
		if b.Escalated || b.PR == pr.Number || r.merges() != 1 || hasLabel(r.fk.issues[7].Labels, r.a.cfg.Labels.NeedsHuman) {
			t.Fatalf("not finished after the owner's merge: %+v", b)
		}
	})
}

func TestCodeOwnerRefusalWithAFailingCheck(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.ruleset = `Required status check \"Ratchet\" is failing.\n\n` + codeOwnerRuleset
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success")
	head := r.fk.onlyPR().Head.SHA
	r.setPR(func() {
		r.fk.checkRuns = map[string][]CheckRun{head: {
			{ID: 1, Name: "Ratchet", Status: "completed", Conclusion: "failure"},
			{ID: 2, Name: "Ratchet", Status: "completed", Conclusion: "neutral"},
		}}
	})
	for i := 0; i < 6 && roleRuns(t, r, "worker") < 2; i++ {
		r.tick(t)
	}
	if b := r.bead(t, 7); roleRuns(t, r, "worker") != 2 || b.Escalated {
		t.Fatalf("want a fix round for the failing check first: %+v", b)
	}
}

func codeOwnerBundle(t *testing.T) (*rig, *fakePR) {
	t.Helper()
	r := bundleRig(t)
	r.a.cfg.Governor.Maintainer = "boss"
	r.fk.ruleset = codeOwnerRuleset
	pr := bundledPR(t, r)
	r.fk.syncHeads(t, r.remote, "success")
	for i := 0; i < 6 && !r.bead(t, 7).Escalated; i++ {
		r.tick(t)
	}
	bundleStaysParked(t, r, pr)
	return r, pr
}

func bundleStaysParked(t *testing.T, r *rig, pr *fakePR) {
	t.Helper()
	for range 4 {
		r.look(t)
	}
	if pr.State != "open" || len(r.fk.prs) != 1 {
		t.Fatalf("the bundle's PR is %s, of %d PRs: %+v", pr.State, len(r.fk.prs), r.bead(t, 7))
	}
	for _, n := range []int{7, 8, 9} {
		if st := r.a.store.bundleState(beadID("o/r", n)); st != "open" {
			t.Fatalf("#%d: bundle state %q", n, st)
		}
	}
	codeOwnerParked(t, r)
}

func bundleMergedAll(t *testing.T, r *rig, pr *fakePR) {
	t.Helper()
	for range 5 {
		r.look(t)
	}
	for _, n := range []int{7, 8, 9} {
		if st := r.a.store.bundleState(beadID("o/r", n)); st != "merged" {
			t.Errorf("#%d: bundle state %q, want merged", n, st)
		}
		if b := r.bead(t, n); b.Escalated {
			t.Errorf("#%d is still parked: %+v", n, b)
		}
	}
	if !pr.Merged || hasLabel(r.fk.issues[7].Labels, r.a.cfg.Labels.NeedsHuman) {
		t.Fatalf("merged=%v, labels %v", pr.Merged, r.fk.issues[7].Labels)
	}
}

func TestCodeOwnerRefusalOfABundle(t *testing.T) {
	approve := func(r *rig, pr *fakePR) {
		r.setPR(func() {
			r.fk.ruleset = ""
			pr.reviews = append(pr.reviews, Review{ID: 50, State: "APPROVED", User: User{"hanthor"}})
		})
	}
	t.Run("approved", func(t *testing.T) {
		r, pr := codeOwnerBundle(t)
		if n := r.merges(); n != 1 {
			t.Fatalf("%d merge attempts, want 1", n)
		}
		approve(r, pr)
		bundleMergedAll(t, r, pr)
	})
	t.Run("the owner merges", func(t *testing.T) {
		r, pr := codeOwnerBundle(t)
		r.setPR(func() { pr.Merged, pr.State = true, "closed" })
		bundleMergedAll(t, r, pr)
	})
	t.Run("the owner answers", func(t *testing.T) {
		r, pr := codeOwnerBundle(t)
		r.a.cfg.Roles.Decider = []string{"fake"}
		r.setPR(func() { r.fk.issues[7].Labels = r.fk.issues[7].Labels[:1] })
		b := r.bead(t, 7)
		// As the pass after an answer leaves it, before the decider has ruled.
		b.Escalated, b.MergeWait, b.DecideWhy, b.LastError = false, "", answeredWhy, answeredWhy
		b.BackoffUntil = time.Now().Add(time.Hour).Unix()
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
		r.tick(t)
		if pr.State != "open" || r.a.store.bundleState(beadID("o/r", 7)) != "open" {
			t.Fatalf("the PR is %s while the ruling is due", pr.State)
		}
	})
	t.Run("a later escalation splits it", func(t *testing.T) {
		r, pr := codeOwnerBundle(t)
		b := r.bead(t, 7)
		r.a.gov.escalate(t.Context(), b, "something else needs a person")
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
		if pr.State != "closed" || b.Escalated || hasLabel(r.fk.issues[7].Labels, r.a.cfg.Labels.NeedsHuman) {
			t.Fatalf("PR %s, labels %v: %+v", pr.State, r.fk.issues[7].Labels, b)
		}
	})
	t.Run("a companion is put on hold", func(t *testing.T) {
		r, pr := codeOwnerBundle(t)
		r.setPR(func() { r.fk.issues[8].Labels = append(r.fk.issues[8].Labels, Label{r.a.cfg.Labels.Hold}) })
		r.tick(t)
		if pr.State != "closed" || r.a.store.bundleState(beadID("o/r", 7)) != "split" {
			t.Fatalf("not split: PR %s", pr.State)
		}
		if b := r.bead(t, 7); b.Escalated || hasLabel(r.fk.issues[7].Labels, r.a.cfg.Labels.NeedsHuman) {
			t.Fatalf("the lead keeps the park's label: %v %+v", r.fk.issues[7].Labels, b)
		}
	})
}

func TestCodeOwnerRefusalOfABundleAfterADeciderMerge(t *testing.T) {
	r, pr := codeOwnerBundle(t)
	b := r.bead(t, 7)
	r.a.cfg.Roles.Decider = []string{"fake"}
	r.a.cfg.Governor.GuardedPaths = nil
	if err := r.a.gov.applyDecision(t.Context(), b, r.fk.issues[7], &pr.PRState, &Decision{Decision: "MERGE", Rationale: "Sound.", Agent: "judge"}); err != nil {
		t.Fatalf("the ruling failed: %v", err)
	}
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	bundleStaysParked(t, r, pr)
}
