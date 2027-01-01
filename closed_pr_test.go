package main

import (
	"strings"
	"testing"
	"time"
)

// openPRItem is a rig with an open PR for issue 7.
func openPRItem(t *testing.T) (*rig, *Bead, *fakePR) {
	t.Helper()
	r := withDecider(newRig(t, "auto-merge", `DECISION_JSON={"decision":"ESCALATE","rationale":"A person must pick.","evidence":[{"kind":"file","ref":"README.md","claim":"the repository file"}]}`))
	r.a.cfg.Governor.Maintainer = "boss"
	r.fk.issues[7] = &Issue{Number: 7, Title: "closed PR", Body: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	b := r.bead(t, 7)
	pr := r.fk.prs[b.PR]
	if pr == nil {
		t.Fatalf("no PR: %+v", b)
	}
	return r, b, pr
}

func (r *rig) put(t *testing.T, b *Bead) {
	t.Helper()
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
}

func TestWaitSurvivesClosedPR(t *testing.T) {
	r, b, pr := openPRItem(t)
	until := time.Now().Add(48 * time.Hour).Unix()
	b.Stage, b.WaitUntil, b.WaitThen, b.Verdict, b.ReviewSHA = StWaiting, until, "check the release", "APPROVE", pr.Head.SHA
	r.put(t, b)
	r.setPR(func() { pr.State = "closed" })
	r.ticks(t, 3)

	b = r.bead(t, 7)
	if b.Stage != StWaiting || b.PR != 0 || b.WaitUntil != until || !strings.HasPrefix(b.WaitThen, "check the release") || b.Verdict != "" || b.ReviewSHA != "" {
		t.Fatalf("bead after the PR was closed in a wait: %+v", b)
	}
	if !strings.Contains(b.WaitThen, "closed") {
		t.Fatalf("the note does not say that the PR was closed: %q", b.WaitThen)
	}
	if c := comments(r, 7); !strings.Contains(c, "was closed without a merge") {
		t.Fatalf("status does not mention the closed PR:\n%s", c)
	}

	b.WaitUntil = time.Now().Add(-time.Minute).Unix()
	r.put(t, b)
	r.ticks(t, 2)
	if b = r.bead(t, 7); !b.Escalated {
		t.Fatalf("the decider did not rule when the wait ended: %+v", b)
	}
}

func TestClosedPRInBackoffGoesBackToAWorker(t *testing.T) {
	r, b, pr := openPRItem(t)
	b.Stage, b.BackoffUntil, b.Verdict, b.ReviewSHA = StPROpen, time.Now().Add(time.Hour).Unix(), "APPROVE", pr.Head.SHA
	r.put(t, b)
	r.setPR(func() { pr.State = "closed" })
	r.tick(t)
	r.tick(t)

	b = r.bead(t, 7)
	if b.Stage != StActionable || b.PR != 0 || b.Verdict != "" || b.ReviewSHA != "" || b.BackoffUntil == 0 {
		t.Fatalf("bead after the PR was closed in a backoff: %+v", b)
	}
	r.ticks(t, 2)
	if b = r.bead(t, 7); b.PR == 0 || b.PR == pr.Number {
		t.Fatalf("no new PR after the backoff: %+v", b)
	}
}

func TestStrandedClosedPRIsPickedUp(t *testing.T) {
	for _, tc := range []struct {
		name      string
		decisions int
		ruled     bool
	}{
		{"asks the decider", 0, true},
		{"escalates with no rulings left", 1000, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, b, pr := openPRItem(t)
			r.setPR(func() { pr.State = "closed" })
			b.Stage, b.LastError, b.PR, b.Decisions = StNeedsHuman, "PR closed without merge", 0, tc.decisions
			r.put(t, b)
			r.ticks(t, 3)

			b = r.bead(t, 7)
			if b.Stage != StNeedsHuman || !b.Escalated {
				t.Fatalf("still stranded: %+v", b)
			}
			c := comments(r, 7)
			if !strings.Contains(c, escalationMarker) || !strings.Contains(c, "closed without a merge") {
				t.Fatalf("no escalation about the closed PR:\n%s", c)
			}
			if got := strings.Contains(c, deciderEscalated); got != tc.ruled {
				t.Fatalf("the decider ruled: %v, want %v\n%s", got, tc.ruled, c)
			}
		})
	}
}
