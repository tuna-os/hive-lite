package main

import "testing"

// A parked item without a PR used to stay in "needs a person" for good when a
// maintainer closed its issue by hand.
func TestAParkedItemLeavesTheQueueWhenItsIssueCloses(t *testing.T) {
	r := newRig(t, "auto-merge")
	for _, n := range []int{7, 8} {
		r.fk.issues[n] = &Issue{Number: n, Title: "parked", Labels: []Label{{"hive/actionable"}}}
	}
	r.tick(t)
	clear(r.fk.prs)
	for _, n := range []int{7, 8} {
		b := r.bead(t, n)
		b.Stage, b.Escalated, b.PR, b.LastError = StNeedsHuman, true, 0, "the decider escalated: a person has to look"
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
		r.fk.issues[n].Labels = append(r.fk.issues[n].Labels, Label{r.a.cfg.Labels.NeedsHuman})
	}
	r.fk.closed[7] = "completed"
	r.tick(t)
	if b := r.bead(t, 7); b.Stage != StClosed || b.Escalated {
		t.Errorf("closed issue: stage %s, escalated %v; want %s", b.Stage, b.Escalated, StClosed)
	}
	if b := r.bead(t, 8); b.Stage != StNeedsHuman {
		t.Errorf("open issue: stage %s, want %s", b.Stage, StNeedsHuman)
	}
}
