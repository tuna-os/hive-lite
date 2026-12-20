package main

import (
	"testing"
)

// A reviewer answer of REQUEST_CHANGES that names no change (codex without
// a tool its prompt expected, 2026-12-20) is a failed run, not a review:
// the next reviewer is asked, and no fix round runs on it (hive-lite#149).
func TestVoidRequestChangesIsAFailedReview(t *testing.T) {
	r := newRig(t, "auto-merge")
	void := *r.a.cfg.Agents["fake"]
	void.Name = "void"
	void.Env = map[string]string{"VERDICT_JSON": `{"verdict":"REQUEST_CHANGES","summary":"  ","comments":[{"path":"README.md","line":1,"body":""}]}`}
	r.a.cfg.Agents["void"] = &void
	r.a.cfg.Roles.Reviewer = []string{"void", "fake"}
	r.a.cfg.Roles.InOrder = append(r.a.cfg.Roles.InOrder, "reviewer")
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t) // worker
	r.fk.syncHeads(t, r.remote, "success")
	r.tick(t) // review: void, then the next reviewer approves
	if b := r.bead(t, 7); b.Verdict != "APPROVE" || b.Retries != 0 {
		t.Fatalf("an empty REQUEST_CHANGES counted as a review: %+v", b)
	}
}

func TestVerdictVoid(t *testing.T) {
	for _, c := range []struct {
		v    verdict
		void bool
	}{
		{verdict{}, true},
		{verdict{Verdict: "REQUEST_CHANGES"}, true},
		{verdict{Verdict: "REQUEST_CHANGES", Summary: "Fix the typo in README.md."}, false},
		{verdict{Verdict: "APPROVE"}, false},
	} {
		if got := c.v.void(); got != c.void {
			t.Errorf("%+v: void %v, want %v", c.v, got, c.void)
		}
	}
}
