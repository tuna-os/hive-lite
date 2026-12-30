package main

import (
	"context"
	"testing"
)

func TestParkForMainBreakageRetriesLabelRemovalFailure(t *testing.T) {
	r := newRig(t, "auto-merge", "WORKER_NOCHANGE=1")
	is := &Issue{Number: 7, Title: "Do the thing", Labels: []Label{{Name: r.a.cfg.Labels.NeedsHuman}}}
	r.fk.issues[is.Number] = is
	b, err := r.a.store.Ensure("o/r", is.Number, is.Title, "")
	if err != nil {
		t.Fatal(err)
	}
	b.Stage = StNeedsHuman
	b.Escalated = true
	r.fk.removeLabelFailures = 1

	r.a.gov.parkForMainBreakage(context.Background(), b, is, 99)
	if !b.Escalated {
		t.Fatal("failed label removal cleared escalation, preventing a retry")
	}
	if b.Stage == StWaiting {
		t.Fatal("failed label removal marked the bead parked before the issue was unlabelled")
	}
	if !hasLabel(is.Labels, r.a.cfg.Labels.NeedsHuman) {
		t.Fatal("failed label removal unexpectedly cleared the needs-human label")
	}
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	b, err = r.a.store.Bead(b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !b.Escalated {
		t.Fatal("failed label removal was not persisted as escalated")
	}

	r.a.gov.parkForMainBreakage(context.Background(), b, is, 99)
	if b.Escalated {
		t.Fatal("successful retry did not clear escalation")
	}
	if b.Stage != StWaiting || b.WaitThen != mainBreakageWaitMark+"99" {
		t.Fatalf("successful retry did not park bead on issue #99: %+v", b)
	}
	if hasLabel(is.Labels, r.a.cfg.Labels.NeedsHuman) {
		t.Fatal("successful retry left the needs-human label")
	}
}

// An item whose PR resolves the tracking issue is not parked on it.
func TestMainBreakageResolverIsNotParkedOnItsIssue(t *testing.T) {
	for name, resolve := range resolvers {
		t.Run(name, func(t *testing.T) {
			r, prs, _ := sharedRig(t)
			r.fk.required = []string{"check-lint"}
			failChecks(r, prs, map[int]map[string]string{7: {"check-lint": sailfinLog(1)}, 8: {"check-lint": sailfinLog(1)}})
			r.fk.mu.Lock()
			main := CheckRun{ID: 1, Name: "check-lint", Status: "completed", Conclusion: "failure"}
			main.Output.Text = sailfinLog(1)
			r.fk.checkRuns["main"] = []CheckRun{main}
			r.fk.mu.Unlock()
			r.tick(t)
			b := r.bead(t, 7)
			issue, ok := mainBreakageWaitIssue(b.WaitThen)
			if !ok || b.Stage != StWaiting {
				t.Fatalf("#7: want it parked: %+v", b)
			}
			resolve(t, r, b, prs[7], issue)
			for range 2 {
				r.clearBackoff(t)
				r.tick(t)
				if b := r.bead(t, 7); b.Stage == StWaiting || b.WaitThen != "" {
					t.Fatalf("#7: want it not parked: %+v", b)
				}
			}
			if b := r.bead(t, 8); b.Stage != StWaiting {
				t.Fatalf("#8: want it to go on waiting: %+v", b)
			}
		})
	}
}
