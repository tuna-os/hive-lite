package main

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

// ownerStepLeft is a merged-and-still-open question answered with an owner step, so
// that a ruling leaves a trace and no worker starts.
const ownerStepLeft = `{"decision":"ESCALATE","who":"owner","rationale":"Only a person can do the rest."}`

// ownerMergesPR: the owner merges the PR by hand, and the issue stays open.
func ownerMergesPR(t *testing.T, r *rig, pr *fakePR) {
	t.Helper()
	grace := nextPartGrace
	nextPartGrace = 0
	t.Cleanup(func() { nextPartGrace = grace })
	r.a.cfg.Agents["judge"].Env["DECISION_JSON"] = ownerStepLeft
	r.setPR(func() { pr.Merged, pr.State, r.fk.writes = true, "closed", nil })
}

// stuckMerged puts the item in the state that builds before #334 left it in.
func stuckMerged(t *testing.T, r *rig) {
	t.Helper()
	b := r.bead(t, 7)
	b.Stage, b.MergeWait = StMerged, ""
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
}

// askedWhatIsLeft: the item left the queue, and the decider was asked once.
func askedWhatIsLeft(t *testing.T, r *rig, before int) {
	t.Helper()
	for range 5 {
		r.look(t)
	}
	if n := roleRuns(t, r, "decider") - before; n != 1 {
		t.Fatalf("%d decider rulings after the merge, want 1: %+v", n, r.bead(t, 7))
	}
	writes := strings.Join(r.fk.writes, "\n")
	for _, want := range []string{"DELETE /issues/7/labels/", "DELETE /issues/7/assignees"} {
		if !strings.Contains(writes, want) {
			t.Fatalf("not taken off the queue (%s):\n%s", want, writes)
		}
	}
	// What is left is a new escalation, with its own label and comment.
	b := r.bead(t, 7)
	if b.Stage != StNeedsHuman || !b.Escalated || b.PR != 0 || !strings.Contains(b.LastError, "Only a person can do the rest") {
		t.Fatalf("the ruling on what is left did not hold: %+v", b)
	}
	ownerQueued(t, r, 7)
	if n := strings.Count(comments(r, 7), escalationMarker); n != 2 {
		t.Fatalf("%d escalation comments, want one per escalation:\n%s", n, comments(r, 7))
	}
}

// An item that waited only for the owner's merge stayed in the owner's queue
// for good once the PR was merged (#334; blueshell#338).
func TestOwnerMergedPRLeavesTheQueue(t *testing.T) {
	t.Run("merged", func(t *testing.T) {
		r, pr := ownerMergeRig(t)
		before := roleRuns(t, r, "decider")
		ownerMergesPR(t, r, pr)
		askedWhatIsLeft(t, r, before)
	})
	t.Run("merged after the upkeep noted a state", func(t *testing.T) {
		r, pr := ownerMergeRig(t)
		r.fk.syncHeads(t, r.remote, "failure")
		r.look(t)
		wantComment(t, r, "CI fails there")
		before := roleRuns(t, r, "decider")
		ownerMergesPR(t, r, pr)
		askedWhatIsLeft(t, r, before)
	})
	t.Run("the label cannot be removed at first", func(t *testing.T) {
		r, pr := ownerMergeRig(t)
		before := roleRuns(t, r, "decider")
		ownerMergesPR(t, r, pr)
		r.setPR(func() { r.fk.removeLabelFailures = 1 })
		askedWhatIsLeft(t, r, before)
	})
	t.Run("stuck before the upgrade", func(t *testing.T) {
		r, pr := ownerMergeRig(t)
		before := roleRuns(t, r, "decider")
		ownerMergesPR(t, r, pr)
		stuckMerged(t, r)
		askedWhatIsLeft(t, r, before)
	})
	t.Run("stuck before the upgrade, with a noted state", func(t *testing.T) {
		r, pr := ownerMergeRig(t)
		r.fk.syncHeads(t, r.remote, "failure")
		r.look(t)
		before := roleRuns(t, r, "decider")
		ownerMergesPR(t, r, pr)
		stuckMerged(t, r)
		askedWhatIsLeft(t, r, before)
	})
}

// An item parked for another step of the owner's stays queued when its PR
// merges: the merge is not that step. An answer or a passed probe releases it.
func TestMergedPRKeepsAnotherOwnerStepQueued(t *testing.T) {
	parked := func(t *testing.T, stuck bool, probe *DoneProbe) (*rig, int) {
		t.Helper()
		r := withDecider(newRig(t, "auto-merge", "PROMPT_LOG="+t.TempDir()+"/prompts"))
		r.a.cfg.Governor.Maintainer = "boss"
		pr := approvedPR(t, r)
		b := r.bead(t, 7)
		b.Decisions = r.a.cfg.Governor.MaxDecisions
		r.a.gov.setProbe(b, probe, whoOwner)
		r.a.gov.escalateWith(context.Background(), b, whoOwner, deciderEscalated+"set the secret", nil, false)
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
		before := roleRuns(t, r, "decider")
		ownerMergesPR(t, r, pr)
		// Parked, then merged, then (for a stuck item) upgraded.
		parkedFor(t, r, 3*time.Hour)
		m := r.a.store.CommentMark("o/r", 7, escalationMarker)
		m.At = time.Now().Add(-3 * time.Hour).Unix()
		r.a.store.SetCommentMark("o/r", 7, escalationMarker, m)
		if stuck {
			stuckMerged(t, r)
		}
		for range 3 {
			r.look(t)
			stillParked(t, r)
		}
		if n := roleRuns(t, r, "decider"); n != before {
			t.Fatalf("%d rulings on the owner's step", n-before)
		}
		return r, before
	}
	// released: the decider ruled once, and its DIRECT reaches a worker.
	released := func(t *testing.T, r *rig, before int, why string) {
		t.Helper()
		if n := roleRuns(t, r, "decider") - before; n != 1 {
			t.Fatalf("%d rulings, want 1: %+v", n, r.bead(t, 7))
		}
		prompts, _ := os.ReadFile(r.a.cfg.Agents["judge"].Env["PROMPT_LOG"])
		for _, want := range []string{why, "merged while the item waited"} {
			if !strings.Contains(string(prompts), want) {
				t.Fatalf("the decider was not told %q", want)
			}
		}
		if b := r.bead(t, 7); b.Escalated || b.Direction != "do the second half" {
			t.Fatalf("the ruling was lost: %+v", b)
		}
		workers := roleRuns(t, r, "worker")
		r.look(t)
		if n := roleRuns(t, r, "worker"); n != workers+1 {
			t.Fatalf("the ruling did not reach a worker: %+v", r.bead(t, 7))
		}
	}
	const direct = `{"decision":"DIRECT","direction":"do the second half","rationale":"The secret is set.","evidence":[{"kind":"file","ref":"README.md:1","claim":"the readme"}]}`

	for name, stuck := range map[string]bool{"now": false, "stuck before the upgrade": true} {
		t.Run("comment/"+name, func(t *testing.T) {
			r, before := parked(t, stuck, nil)
			r.a.cfg.Agents["judge"].Env["DECISION_JSON"] = direct
			// Older than the upgrade: an answer given while it was stuck counts.
			at := time.Now().Add(-time.Hour)
			r.setPR(func() {
				r.fk.comments[7] = append(r.fk.comments[7], Comment{ID: 9900, Body: "the secret is set", User: User{"boss"}, AuthorAssociation: "OWNER", CreatedAt: at})
				r.fk.issues[7].UpdatedAt = at.UTC().Format(time.RFC3339)
			})
			r.look(t)
			released(t, r, before, "the secret is set")
		})
		t.Run("probe/"+name, func(t *testing.T) {
			r, before := parked(t, stuck, &DoneProbe{Kind: probePRMerged, Repo: "o/r", Number: 41})
			r.a.cfg.Agents["judge"].Env["DECISION_JSON"] = direct
			r.setPR(func() {
				r.fk.prs[41] = &fakePR{PRState: PRState{PR: PR{Number: 41}, State: "closed", Merged: true}}
			})
			probeDue(t, r)
			r.look(t)
			released(t, r, before, doneProbeWhy)
		})
	}
	t.Run("label removed", func(t *testing.T) {
		r, before := parked(t, false, nil)
		r.setPR(func() { r.fk.issues[7].Labels = []Label{{"hive/actionable"}} })
		workers := roleRuns(t, r, "worker")
		for range 5 {
			r.look(t)
		}
		if n := roleRuns(t, r, "decider") - before; n != 1 || roleRuns(t, r, "worker") != workers {
			t.Fatalf("%d rulings, want the decider asked first: %+v", n, r.bead(t, 7))
		}
	})
	t.Run("the issue is closed", func(t *testing.T) {
		r, _ := parked(t, false, nil)
		r.setPR(func() { delete(r.fk.issues, 7) })
		r.look(t)
		if b := r.bead(t, 7); b.Stage != StMerged {
			t.Fatalf("a closed issue stays in the queue: %+v", b)
		}
	})
}

// While GitHub does not say whether the item's PR merged, nobody rules and no
// worker starts: with the merged PR still on the item, the ruling would be lost.
// What asked for the ruling is kept until GitHub answers.
func TestMergedPRLookupFailureKeepsTheRuling(t *testing.T) {
	const direct = `{"decision":"DIRECT","direction":"do the second half","rationale":"The secret is set.","evidence":[{"kind":"file","ref":"README.md:1","claim":"the readme"}]}`
	for _, tc := range []struct {
		name, who string
		probe     *DoneProbe
		rulings   bool // the decider has rulings left
		ask       func(t *testing.T, r *rig)
		why       string // what the decider is told; "" if a ruling is only asked for
	}{
		{name: "comment", who: whoOwner, why: "the secret is set", ask: func(t *testing.T, r *rig) {
			at := time.Now().Add(-time.Hour)
			r.setPR(func() {
				r.fk.comments[7] = append(r.fk.comments[7], Comment{ID: 9900, Body: "the secret is set", User: User{"boss"}, AuthorAssociation: "OWNER", CreatedAt: at})
				r.fk.issues[7].UpdatedAt = at.UTC().Format(time.RFC3339)
			})
		}},
		{name: "probe", who: whoOwner, why: doneProbeWhy, probe: &DoneProbe{Kind: probePRMerged, Repo: "o/r", Number: 41}, ask: func(t *testing.T, r *rig) {
			r.setPR(func() {
				r.fk.prs[41] = &fakePR{PRState: PRState{PR: PR{Number: 41}, State: "closed", Merged: true}}
			})
			probeDue(t, r)
		}},
		{name: "no operator answered", who: whoOperator, why: unansweredWhy, ask: func(t *testing.T, r *rig) {
			parkedFor(t, r, 2*operatorRetryAfter)
		}},
		{name: "no operator answered, and an earlier try got no ruling", who: whoOperator, why: unansweredWhy, ask: func(t *testing.T, r *rig) {
			b := r.bead(t, 7)
			b.DecideWhy = unansweredWhy + "; the decider hit a usage limit"
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "label removed", who: whoOwner, why: "it was parked for a human", rulings: true, ask: func(t *testing.T, r *rig) {
			r.setPR(func() { r.fk.issues[7].Labels = []Label{{"hive/actionable"}} })
		}},
		{name: "wait ended", who: whoOwner, why: "check the second half", rulings: true, ask: func(t *testing.T, r *rig) {
			r.setPR(func() { r.fk.issues[7].Labels = []Label{{"hive/actionable"}} })
			b := r.bead(t, 7)
			b.Stage, b.Escalated, b.LastError = StWaiting, false, ""
			b.WaitUntil, b.WaitThen = time.Now().Add(-time.Minute).Unix(), "check the second half"
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "run ended", who: whoOwner, why: "started no run", rulings: true, ask: func(t *testing.T, r *rig) {
			r.setPR(func() { r.fk.issues[7].Labels = []Label{{"hive/actionable"}} })
			b := r.bead(t, 7)
			j, _ := json.Marshal(plumbing{RunSpec: RunSpec{Workflow: "e2e.yml", Ref: "main", Dispatch: true}, Since: time.Now().Add(-2 * plumbStart).Unix()})
			b.Escalated, b.LastError, b.Plumb = false, "", string(j)
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "label removed, no ruling left", who: whoOwner, ask: func(t *testing.T, r *rig) {
			r.setPR(func() { r.fk.issues[7].Labels = []Label{{"hive/actionable"}} })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := withDecider(newRig(t, "auto-merge", "PROMPT_LOG="+t.TempDir()+"/prompts"))
			r.a.cfg.Governor.Maintainer = "boss"
			pr := approvedPR(t, r)
			b := r.bead(t, 7)
			if !tc.rulings {
				b.Decisions = r.a.cfg.Governor.MaxDecisions
			}
			r.a.gov.setProbe(b, tc.probe, tc.who)
			r.a.gov.escalateWith(context.Background(), b, tc.who, deciderEscalated+"set the secret", nil, false)
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
			ownerMergesPR(t, r, pr)
			r.a.cfg.Agents["judge"].Env["DECISION_JSON"] = direct
			parkedFor(t, r, 3*time.Hour)
			deciders, workers := roleRuns(t, r, "decider"), roleRuns(t, r, "worker")

			tc.ask(t, r)
			r.setPR(func() { r.fk.prErr = pr.Number })
			for range 3 {
				r.look(t)
			}
			if d, w := roleRuns(t, r, "decider")-deciders, roleRuns(t, r, "worker")-workers; d != 0 || w != 0 {
				t.Fatalf("%d rulings and %d workers while nobody knows whether the PR merged: %+v", d, w, r.bead(t, 7))
			}

			r.setPR(func() { r.fk.prErr = 0 })
			if tc.probe != nil {
				probeDue(t, r) // it has its next turn an interval later
			}
			for i := 0; i < 5 && roleRuns(t, r, "decider") == deciders; i++ {
				r.look(t)
			}
			if b := r.bead(t, 7); b.Escalated || b.PR != 0 || b.Direction != "do the second half" {
				t.Fatalf("the ruling was lost: %+v", b)
			}
			if tc.why != "" {
				prompts, _ := os.ReadFile(r.a.cfg.Agents["judge"].Env["PROMPT_LOG"])
				for _, want := range []string{tc.why, "merged while the item waited"} {
					if !strings.Contains(string(prompts), want) {
						t.Fatalf("the decider was not told %q", want)
					}
				}
			}
			r.look(t)
			if d, w := roleRuns(t, r, "decider")-deciders, roleRuns(t, r, "worker")-workers; d != 1 || w != 1 {
				t.Fatalf("%d rulings and %d workers, want the one ruling to reach a worker: %+v", d, w, r.bead(t, 7))
			}
		})
	}
}
