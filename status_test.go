package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// botComments counts the comments hive-lite created on issue n.
func botComments(r *rig, n int) int {
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	return len(r.fk.comments[n])
}

// a decider ruling, applied as if run id made it
func rule(t *testing.T, r *rig, b *Bead, id, js string) {
	t.Helper()
	if err := r.a.store.StartRun(&Run{ID: id, Bead: b.ID, Role: "decider", Agent: "judge"}); err != nil {
		t.Fatal(err)
	}
	var d Decision
	if err := json.Unmarshal([]byte(js), &d); err != nil {
		t.Fatal(err)
	}
	d.RunID, d.Agent = id, "judge"
	if err := r.a.gov.applyDecision(context.Background(), b, r.fk.issues[b.Issue], nil, &d); err != nil {
		t.Fatalf("%s: %v", id, err)
	}
}

// a RUN the decider asked for finishes
func runFinishes(t *testing.T, r *rig, b *Bead, id int64, conclusion string) {
	t.Helper()
	r.fk.mu.Lock()
	r.fk.runs = append([]WorkflowRun{{ID: id, Status: "completed", Conclusion: conclusion, HTMLURL: "https://example/run"}}, r.fk.runs...)
	r.fk.mu.Unlock()
	p, _ := json.Marshal(plumbing{RunSpec: RunSpec{Workflow: "check.yml", Ref: "main"}, Since: time.Now().Unix(), RunID: id})
	b.Plumb, b.BackoffUntil = string(p), 0
	r.a.gov.followRun(context.Background(), b, r.fk.issues[b.Issue], nil)
	if b.Plumb != "" {
		t.Fatalf("run %d not followed", id)
	}
}

const (
	directJS = `{"decision":"DIRECT","direction":"Append one line.","rationale":"Go ahead: %s. The second sentence. A third that the status leaves out.","evidence":[{"kind":"file","ref":"README.md:1","claim":"the readme"}]}`
	waitJS   = `{"decision":"WAIT_UNTIL","until":%q,"then":"look again","rationale":"Wait for %s.","evidence":[{"kind":"file","ref":"README.md:1","claim":"the readme"}]}`
)

// tunaOS#4154 got nine comments in ten hours, each one notifying every
// subscriber. Rulings that keep work moving and RUN results edit one status
// comment instead: four rulings and two run results make one comment.
func TestRulingsAndRunsEditOneStatusComment(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Do the thing", Body: "A or B", Labels: []Label{{"hive/actionable"}}}
	r.tick(t) // the bead exists; the worker made no change
	b := r.bead(t, 7)
	before := botComments(r, 7)
	until := time.Now().Add(48 * time.Hour).UTC().Format(time.RFC3339)
	rule(t, r, b, "d1", strings.Replace(directJS, "%s", "first", 1))
	runFinishes(t, r, b, 801, "failure")
	rule(t, r, b, "d2", strings.Replace(strings.Replace(waitJS, "%q", `"`+until+`"`, 1), "%s", "second", 1))
	rule(t, r, b, "d3", strings.Replace(directJS, "%s", "third", 1))
	runFinishes(t, r, b, 802, "success")
	rule(t, r, b, "d4", strings.Replace(directJS, "%s", "fourth", 1))
	if n := botComments(r, 7) - before; n != 1 {
		t.Fatalf("%d new comments, want 1 status comment:\n%s", n, comments(r, 7))
	}
	if r.fk.edits != 5 {
		t.Fatalf("%d edits, want 5", r.fk.edits)
	}
	c := r.fk.comments[7][len(r.fk.comments[7])-1].Body
	for _, want := range []string{statusMarker, "Go ahead: fourth. The second sentence.", "evidence (checked by hive-lite)", "**Next:**", "stage `actionable`"} {
		if !strings.Contains(c, want) {
			t.Fatalf("status comment lacks %q:\n%s", want, c)
		}
	}
	if strings.Contains(c, "A third that the status leaves out") || strings.Contains(c, "first") {
		t.Fatalf("status comment carries more than the latest ruling in short:\n%s", c)
	}
}

// GitHub shows only the latest ruling; the store keeps every one in full.
func TestRulingTextOutlivesTheEditedComment(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Do the thing", Body: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	b := r.bead(t, 7)
	rule(t, r, b, "d1", strings.Replace(directJS, "%s", "first", 1))
	rule(t, r, b, "d2", strings.Replace(directJS, "%s", "second", 1))
	if strings.Contains(comments(r, 7), "first") {
		t.Fatalf("the first ruling is still on GitHub:\n%s", comments(r, 7))
	}
	runs, err := r.a.store.ItemRuns(b.ID)
	if err != nil {
		t.Fatal(err)
	}
	var all []string
	for _, x := range runs {
		all = append(all, x.Posted)
	}
	got := strings.Join(all, "\n")
	for _, want := range []string{"Go ahead: first. The second sentence. A third that the status leaves out.", "Go ahead: second.", "Append one line."} {
		if !strings.Contains(got, want) {
			t.Fatalf("store lacks %q:\n%s", want, got)
		}
	}
}

// Two escalations of one item within an hour, for the same reason, are one
// comment: the second edits it (tunaOS#4154: two 56 minutes apart).
func TestReEscalationEditsTheEscalationComment(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Do the thing", Body: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	b := r.bead(t, 7)
	before := botComments(r, 7)
	ctx := context.Background()
	r.a.gov.escalateWith(ctx, b, whoOperator, "the decider escalated: the cluster check's logs cannot be read", "", false)
	// a ruling took the label off; the decider escalates again
	b.Escalated = false
	_ = r.a.gov.unlabel(ctx, "", b, r.fk.issues[7])
	r.a.gov.escalateWith(ctx, b, whoOperator, "the decider escalated: the workflow safety check refuses the permissions", "", false)
	if n := botComments(r, 7) - before; n != 1 {
		t.Fatalf("%d escalation comments, want 1:\n%s", n, comments(r, 7))
	}
	if r.fk.edits != 1 || !strings.Contains(comments(r, 7), "refuses the permissions") {
		t.Fatalf("second escalation not an edit (%d edits):\n%s", r.fk.edits, comments(r, 7))
	}
	// a different person's call is a new comment: it must notify
	b.Escalated = false
	_ = r.a.gov.unlabel(ctx, "", b, r.fk.issues[7])
	r.a.gov.escalateWith(ctx, b, whoOwner, "a product call", "", false)
	if n := botComments(r, 7) - before; n != 2 {
		t.Fatalf("%d escalation comments, want 2", n)
	}
}

// A close is the record of why: a new comment, even with a status comment.
func TestCloseRulingIsANewComment(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Old", Body: "done already", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	b := r.bead(t, 7)
	rule(t, r, b, "d1", strings.Replace(directJS, "%s", "first", 1))
	n := botComments(r, 7)
	rule(t, r, b, "d2", `{"decision":"CLOSE_ISSUE","close_reason":"completed","rationale":"Already on main.","evidence":[{"kind":"file","ref":"README.md:1","claim":"the readme"}]}`)
	if got := botComments(r, 7); got != n+1 || !strings.Contains(r.fk.comments[7][got-1].Body, "ruled, on the maintainer's behalf: close.") {
		t.Fatalf("close not a new comment:\n%s", comments(r, 7))
	}
	if r.fk.closed[7] != "completed" {
		t.Fatalf("not closed: %v", r.fk.closed)
	}
}

// A person's reply that restates the ask makes the decider re-rule; when it
// escalates to the same person again, that is the same escalation: no new
// comment and no new @-mention (tuna-mail#16 and about 13 more items were
// re-pinged within 3 minutes on 2026-12-20).
func TestReEscalationAfterAnAnswerDoesNotPingAgain(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", `DECISION_JSON={"decision":"ESCALATE","rationale":"Register the OAuth clients in the console; only the owner can."}`))
	r.a.cfg.Governor.Maintainer = "boss"
	r.fk.issues[7] = &Issue{Number: 7, Title: "Mail login", Body: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t) // worker: no change
	r.clearBackoff(t)
	r.tick(t) // decider: ESCALATE, one comment pinging @boss
	if b := r.bead(t, 7); !b.Escalated || !hasLabel(r.fk.issues[7].Labels, r.a.cfg.Labels.NeedsHuman) {
		t.Fatalf("not escalated: %+v", b)
	}
	before, mentions := botComments(r, 7), strings.Count(comments(r, 7), "@boss")
	r.fk.mu.Lock()
	r.fk.comments[7] = append(r.fk.comments[7], Comment{ID: 78, Body: "For @boss, one ask: register the OAuth clients.", User: User{"boss"}, AuthorAssociation: "OWNER", CreatedAt: time.Now().Add(-2 * time.Second)})
	r.fk.issues[7].UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	r.fk.mu.Unlock()
	before++ // the person's own comment
	r.clearBackoff(t)
	r.tick(t) // the decider re-rules on the reply and escalates again
	if b := r.bead(t, 7); !b.Escalated {
		t.Fatalf("not escalated again: %+v", b)
	}
	if n := botComments(r, 7) - before; n != 0 {
		t.Fatalf("%d new comments on a re-escalation:\n%s", n, comments(r, 7))
	}
	if m := strings.Count(comments(r, 7), "@boss") - 1; m != mentions {
		t.Fatalf("new mentions: %d, was %d", m, mentions)
	}
}

// Nobody at the desk: an item parked for an operator is ruled on again after a
// day, then after two, without a new comment. The owner's items stay put.
func TestUnansweredOperatorItemIsRuledOnAgain(t *testing.T) {
	setup := func(t *testing.T, label func(*Config) string) (*rig, func() int, func(time.Duration)) {
		r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", `DECISION_JSON={"decision":"ESCALATE","rationale":"The runner is still offline."}`))
		r.a.cfg.Governor.Maintainer = "boss"
		l := label(r.a.cfg)
		r.fk.issues[7] = &Issue{Number: 7, Title: "Run it", Body: "x", Labels: []Label{{"hive/actionable"}, {l}}}
		b, err := r.a.store.Ensure("o/r", 7, "Run it", "u")
		if err != nil {
			t.Fatal(err)
		}
		b.Stage, b.Escalated, b.Decisions, b.LastError = StNeedsHuman, true, r.a.cfg.Governor.MaxDecisions, "the decider escalated: the runner is offline"
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
		rulings := func() (n int) {
			if err := r.a.store.db.QueryRow(`SELECT count(*) FROM runs WHERE role = 'decider'`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		age := func(d time.Duration) { // since it was parked, and since the last retry
			at := time.Now().Add(-d).Unix()
			r.a.store.db.Exec(`UPDATE beads SET stage_since = ?`, at)
			r.a.store.db.Exec(`UPDATE comment_marks SET at = ? WHERE marker = ?`, at, operatorRetryMark)
		}
		return r, rulings, age
	}
	t.Run("operator", func(t *testing.T) {
		r, rulings, age := setup(t, func(c *Config) string { return c.Labels.Operator })
		for _, s := range []struct {
			age  time.Duration
			want int
		}{{23 * time.Hour, 0}, {25 * time.Hour, 1}, {47 * time.Hour, 1}, {49 * time.Hour, 2}} {
			age(s.age)
			r.clearBackoff(t)
			r.tick(t)
			r.tick(t) // a second tick must not rule once more
			if n := rulings(); n != s.want {
				t.Fatalf("after %s: %d rulings, want %d", s.age, n, s.want)
			}
			if b := r.bead(t, 7); !b.Escalated || b.Stage != StNeedsHuman {
				t.Fatalf("after %s: not parked: %+v", s.age, b)
			}
		}
		if n := strings.Count(comments(r, 7), escalationMarker); n > 1 {
			t.Fatalf("%d escalation comments:\n%s", n, comments(r, 7))
		}
	})
	t.Run("the ruling did not come through", func(t *testing.T) {
		r, rulings, _ := setup(t, func(c *Config) string { return c.Labels.Operator })
		b := r.bead(t, 7)
		b.DecideWhy = unansweredWhy + "; the decider hit a usage limit"
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
		r.tick(t)
		if n := rulings(); n != 1 {
			t.Fatalf("%d rulings, want 1", n)
		}
	})
	t.Run("owner", func(t *testing.T) {
		r, rulings, age := setup(t, func(c *Config) string { return c.Labels.NeedsHuman })
		age(30 * 24 * time.Hour)
		r.tick(t)
		if n := rulings(); n != 0 {
			t.Fatalf("the owner's item was ruled on %d times", n)
		}
	})
}
