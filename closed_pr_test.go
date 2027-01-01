package main

import (
	"fmt"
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

// waitThenClosePR puts the item in a wait of 48h with note and closes its PR.
func waitThenClosePR(t *testing.T, r *rig, b *Bead, pr *fakePR, note string) int64 {
	t.Helper()
	until := time.Now().Add(48 * time.Hour).Unix()
	b.Stage, b.WaitUntil, b.WaitThen = StWaiting, until, note
	r.put(t, b)
	r.setPR(func() { pr.State = "closed" })
	return until
}

// The note of a wait may name the item's own PR, which is not what it waits for.
func TestClosedOwnPRDoesNotEndTheWait(t *testing.T) {
	for name, format := range map[string]string{
		"in the text": "pin the bundle, reusing PR #%d's branch if it is still open",
		"in waits on": "pin the bundle\n(waits on o/r#%d)",
	} {
		t.Run(name, func(t *testing.T) {
			r, b, pr := openPRItem(t)
			note := strings.ReplaceAll(fmt.Sprintf(format, pr.Number), "o/r", b.Repo)
			until := waitThenClosePR(t, r, b, pr, note)
			r.fk.issues[pr.Number] = &Issue{Number: pr.Number, State: "closed", ClosedAt: time.Now().Add(time.Minute).UTC().Format(time.RFC3339)}
			r.fk.closed[pr.Number] = "completed"
			r.ticks(t, 4)

			if b = r.bead(t, 7); b.Stage != StWaiting || b.WaitUntil != until || !strings.HasPrefix(b.WaitThen, note) {
				t.Fatalf("the item's own closed PR ended the wait: %+v", b)
			}
		})
	}
}

// An issue can be missing from the list for a tick, or lose its label for a while.
func TestWaitSurvivesClosedPRWhileUnlisted(t *testing.T) {
	r, b, pr := openPRItem(t)
	r.fk.issues[7].Labels = nil
	until := waitThenClosePR(t, r, b, pr, "check the release")
	r.ticks(t, 3)

	if b = r.bead(t, 7); b.Stage != StWaiting || b.PR != 0 || b.WaitUntil != until || !strings.HasPrefix(b.WaitThen, "check the release") {
		t.Fatalf("bead after the PR was closed while unlisted: %+v", b)
	}
	if c := comments(r, 7); !strings.Contains(c, "The wait stands.") {
		t.Fatalf("status does not mention the closed PR:\n%s", c)
	}
}

func TestWaitWithoutPREndsWithItsIssue(t *testing.T) {
	r, b, pr := openPRItem(t)
	waitThenClosePR(t, r, b, pr, "check the release")
	r.tick(t)
	r.fk.closed[7] = "completed"
	r.ticks(t, 2)

	if b = r.bead(t, 7); b.Stage != StClosed || b.WaitUntil != 0 || b.WaitThen != "" {
		t.Fatalf("bead after the issue was closed: %+v", b)
	}
	if c := comments(r, 7); strings.Contains(c, "it rests until") || !strings.Contains(c, "stage `closed`") {
		t.Fatalf("status still promises the wait:\n%s", c)
	}
}

func TestTrackingIssueWaitSurvivesClosedPR(t *testing.T) {
	r, b, pr := openPRItem(t)
	mark := fmt.Sprintf("%s%d", mainBreakageWaitMark, 20)
	r.fk.issues[20] = &Issue{Number: 20, Title: "main is broken"}
	waitThenClosePR(t, r, b, pr, mark)
	r.ticks(t, 3)

	if b = r.bead(t, 7); b.Stage != StWaiting || b.PR != 0 || b.WaitThen != mark {
		t.Fatalf("bead after the PR was closed in a tracking-issue wait: %+v", b)
	}
	r.fk.closed[20] = "completed"
	b.WaitUntil = time.Now().Add(-time.Minute).Unix()
	r.put(t, b)
	r.ticks(t, 3)
	if b = r.bead(t, 7); b.PR == 0 || b.PR == pr.Number {
		t.Fatalf("no new PR after the tracking issue closed: %+v", b)
	}
}

func TestClosedPRInBackoffWhileUnlisted(t *testing.T) {
	r, b, pr := openPRItem(t)
	b.Stage, b.BackoffUntil = StPROpen, time.Now().Add(time.Hour).Unix()
	r.put(t, b)
	r.setPR(func() { pr.State = "closed" })
	// Missing from the list, but open and labelled when asked by number.
	r.fk.unlisted = map[int]bool{7: true}
	r.ticks(t, 2)

	if b = r.bead(t, 7); b.Stage != StActionable || b.PR != 0 {
		t.Fatalf("bead after the PR was closed while its issue was missing: %+v", b)
	}
}

func TestStrandedClosedPRLeftAlone(t *testing.T) {
	for _, tc := range []struct {
		name, why, label string
		reopen           bool
		stage            string
	}{
		{"a person's label", closedPRWhy, "hive/needs-human", false, StNeedsHuman},
		{"an advisory proposal", "advisory proposal posted", "", false, StNeedsHuman},
		{"reopened", closedPRWhy, "", true, StPROpen},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, b, pr := openPRItem(t)
			if !tc.reopen {
				r.setPR(func() { pr.State = "closed" })
				b.PR = 0
			}
			if tc.label != "" {
				r.fk.issues[7].Labels = append(r.fk.issues[7].Labels, Label{r.a.cfg.Labels.NeedsHuman})
			}
			b.Stage, b.LastError = StNeedsHuman, tc.why
			r.put(t, b)
			r.tick(t)

			b = r.bead(t, 7)
			if b.Stage != tc.stage || b.Escalated || b.DecideWhy != "" || b.Decisions != 0 {
				t.Fatalf("bead: %+v", b)
			}
		})
	}
}

// A proposal keeps its reason, so that the decider stays away from it.
func TestClosedPRKeepsAdvisoryProposal(t *testing.T) {
	r, b, pr := openPRItem(t)
	b.Stage, b.LastError = StNeedsHuman, "advisory proposal posted"
	r.put(t, b)
	r.setPR(func() { pr.State = "closed" })
	r.ticks(t, 3)

	if b = r.bead(t, 7); b.PR != 0 || b.LastError != "advisory proposal posted" || b.Escalated || b.Decisions != 0 {
		t.Fatalf("bead: %+v", b)
	}
}
