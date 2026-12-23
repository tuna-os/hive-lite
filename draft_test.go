package main

import (
	"testing"
	"time"
)

func TestDeciderMergeReadiesItsOwnDraft(t *testing.T) {
	const merge = `DECISION_JSON={"decision":"MERGE","rationale":"Sound.","evidence":[{"kind":"file","ref":"README.md:1","claim":"the readme"}]}`
	ruled := func(t *testing.T, branch string) (*rig, *fakePR) {
		r := withDecider(newRig(t, "auto-merge", merge))
		pr := approvedPR(t, r)
		r.fk.mu.Lock()
		pr.Draft, pr.NodeID, pr.Merged, pr.State = true, "PR_7", false, "open"
		if branch != "" {
			pr.Head.Ref = branch
		}
		r.fk.mu.Unlock()
		b := r.bead(t, 7)
		b.Stage, b.DecideWhy = StNeedsHuman, "rule on it"
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
		return r, pr
	}
	t.Run("ready, a wait for its checks, then the merge", func(t *testing.T) {
		r, pr := ruled(t, "")
		r.tick(t)
		if b := r.bead(t, 7); pr.Draft || pr.Merged || b.Stage != StPROpen || b.BackoffUntil <= time.Now().Unix() {
			t.Fatalf("draft %v, merged %v: %+v", pr.Draft, pr.Merged, b)
		}
		for range 3 {
			r.clearBackoff(t)
			r.tick(t)
		}
		if !pr.Merged {
			t.Fatalf("not merged: %+v", r.bead(t, 7))
		}
	})
	t.Run("a red check that readiness started holds the merge", func(t *testing.T) {
		r, pr := ruled(t, "")
		r.tick(t)
		r.fk.syncHeads(t, r.remote, "failure")
		r.clearBackoff(t)
		r.tick(t)
		if pr.Merged {
			t.Fatal("merged on red checks")
		}
	})
	t.Run("a step of the owner that holds the PR comes first", func(t *testing.T) {
		r, pr := ruled(t, "")
		b := r.bead(t, 7)
		b.declareStep(byReviewer, "fake", pr.Head.SHA, &ownerStep{Step: moveSecret})
		r.fk.mu.Lock()
		r.fk.mq, r.fk.dequeueErr, r.fk.inQueue[pr.Number] = true, true, true
		r.fk.mu.Unlock()
		if err := r.a.gov.applyDecision(t.Context(), b, r.fk.issues[7], &pr.PRState, &Decision{Decision: "MERGE", Rationale: "Sound.", Agent: "fake"}); err != nil {
			t.Fatal(err)
		}
		if r.fk.runQueue(); !pr.Draft || pr.Merged {
			t.Fatalf("draft %v, merged %v without the owner's answer: %+v", pr.Draft, pr.Merged, b)
		}
	})
	t.Run("someone else's draft stays a draft", func(t *testing.T) {
		r, pr := ruled(t, "their-branch")
		b := r.bead(t, 7)
		if err := r.a.gov.readyOwnDraft(t.Context(), b, &pr.PRState); err == nil || !pr.Draft {
			t.Fatalf("draft %v, err %v", pr.Draft, err)
		}
	})
}
