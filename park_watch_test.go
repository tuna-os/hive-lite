package main

import (
	"os"
	"strings"
	"testing"
	"time"
)

const escalateReview = `{"decision":"ESCALATE","who":"owner","rationale":"Someone must review the design."}`

// parkedRig is issue 7 escalated to the owner by the decider, with the
// follow-up 20 that agents work on, after the tick that records its state.
func parkedRig(t *testing.T) *rig {
	t.Helper()
	r := relatedRig(t)
	r.a.cfg.Governor.Maintainer = "boss"
	r.a.cfg.Agents["judge"].Env["DECISION_JSON"] = escalateReview
	r.fk.issues[7].State, r.fk.issues[7].Body = "open", "Review the confirmation design."
	r.followUp(t, 20, "open", "stage/010-actionable", "review the design")
	// The follow-up's own work is not what is tested here.
	b, err := r.a.store.Ensure("o/r", 20, "x", "")
	if err != nil {
		t.Fatal(err)
	}
	b.Stage, b.BackoffUntil = StActionable, time.Now().Add(24*time.Hour).Unix()
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.stuck(t, 7)
	r.tick(t)
	r.tick(t)
	if b := r.bead(t, 7); !b.Escalated || b.DecideWhy != "" {
		t.Fatalf("not parked: %+v", b)
	}
	return r
}

func (r *rig) rulings(t *testing.T) int {
	t.Helper()
	p, _ := os.ReadFile(r.a.cfg.Agents["judge"].Env["PROMPT_LOG"])
	return strings.Count(string(p), "You decide on behalf of the maintainer")
}

func (r *rig) lastPrompt() string {
	p, _ := os.ReadFile(r.a.cfg.Agents["judge"].Env["PROMPT_LOG"])
	all := strings.Split(string(p), "You decide on behalf of the maintainer")
	return all[len(all)-1]
}

// later ticks as if the next hourly check were due.
func (r *rig) later(t *testing.T, ticks int) {
	t.Helper()
	for range ticks {
		if _, err := r.a.store.db.Exec(`UPDATE comment_marks SET at = at - 7200 WHERE marker = ? AND at > 0`, parkWatchMark); err != nil {
			t.Fatal(err)
		}
		if _, err := r.a.store.db.Exec(`UPDATE beads SET backoff_until = 0 WHERE issue = 7`); err != nil {
			t.Fatal(err)
		}
		r.tick(t)
	}
}

func (r *rig) closeIssue(n int, reason string) {
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	if r.fk.closed == nil {
		r.fk.closed = map[int]string{}
	}
	r.fk.closed[n] = reason
	r.fk.issues[n].State, r.fk.issues[n].StateReason = "closed", reason
}

func (r *rig) edit(n int, title, body string) {
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	r.fk.issues[n].Title, r.fk.issues[n].Body = title, body
	r.fk.issues[n].UpdatedAt = time.Now().Add(5 * time.Minute).UTC().Format(time.RFC3339)
}

func (r *rig) stillParked(t *testing.T) {
	t.Helper()
	if b := r.bead(t, 7); b.Stage != StNeedsHuman || !b.Escalated || b.DecideWhy != "" {
		t.Fatalf("not parked: %+v", b)
	}
	if !hasLabel(r.fk.issues[7].Labels, r.a.cfg.Labels.NeedsHuman) {
		t.Fatalf("label gone: %v", r.fk.issues[7].Labels)
	}
}

func (r *rig) commentCount(n int) int {
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	return len(r.fk.comments[n])
}

// tuna-desktop#3088 was escalated for the review that its follow-up #3137 was
// doing, and stayed with the owner after that was done (#469).
func TestClosedFollowUpOfAParkedItemGetsOneRuling(t *testing.T) {
	r := parkedRig(t)
	before, said := r.rulings(t), r.commentCount(7)
	r.closeIssue(20, "completed")
	r.tick(t)
	if n := r.rulings(t); n != before {
		t.Fatalf("the follow-ups are read on every tick: %d rulings, want %d", n, before)
	}
	r.later(t, 1)
	if n := r.rulings(t); n != before+1 {
		t.Fatalf("%d rulings, want %d", n, before+1)
	}
	p := r.lastPrompt()
	if !strings.Contains(p, followUpClosedWhy) || !strings.Contains(p, "o/r#20") {
		t.Fatalf("the decider is not told which follow-up closed:\n%s", p)
	}
	r.later(t, 3)
	if n := r.rulings(t); n != before+1 {
		t.Fatalf("fired again: %d rulings, want %d", n, before+1)
	}
	r.stillParked(t)
	if n := r.commentCount(7); n != said {
		t.Fatalf("a second notification:\n%s", comments(r, 7))
	}
}

func TestNotPlannedFollowUpDoesNotFire(t *testing.T) {
	r := parkedRig(t)
	before := r.rulings(t)
	r.closeIssue(20, "not_planned")
	r.later(t, 2)
	if n := r.rulings(t); n != before {
		t.Fatalf("%d rulings, want %d", n, before)
	}
	r.stillParked(t)
}

func TestEditedTextOfAParkedIssueGetsOneRuling(t *testing.T) {
	for name, text := range map[string][2]string{
		"title": {"An agent may review", "Review the confirmation design."},
		"body":  {"", "An agent may do this review."},
	} {
		t.Run(name, func(t *testing.T) {
			r := parkedRig(t)
			before, said := r.rulings(t), r.commentCount(7)
			title := text[0]
			if title == "" {
				title = r.fk.issues[7].Title
			}
			r.edit(7, title, text[1])
			r.later(t, 1)
			if n := r.rulings(t); n != before+1 {
				t.Fatalf("%d rulings, want %d", n, before+1)
			}
			p := r.lastPrompt()
			if !strings.Contains(p, textChangedWhy) || !strings.Contains(p, text[1]) || strings.Contains(p, answeredWhy) {
				t.Fatalf("wrong prompt:\n%s", p)
			}
			r.later(t, 3)
			if n := r.rulings(t); n != before+1 {
				t.Fatalf("fired again: %d rulings, want %d", n, before+1)
			}
			r.stillParked(t)
			if n := r.commentCount(7); n != said {
				t.Fatalf("a second notification:\n%s", comments(r, 7))
			}
		})
	}
}

func TestParkedBeforeTheRecordTakesABaseline(t *testing.T) {
	r := parkedRig(t)
	r.closeIssue(20, "completed")
	r.a.store.SetCommentMark("o/r", 7, parkWatchMark, CommentMark{})
	before := r.rulings(t)
	r.later(t, 3)
	if n := r.rulings(t); n != before {
		t.Fatalf("%d rulings, want %d", n, before)
	}
}

func TestRulingOnAClosedFollowUpLeavesTheOwnersQueue(t *testing.T) {
	r := parkedRig(t)
	r.a.cfg.Agents["judge"].Env["DECISION_JSON"] = `{"decision":"DIRECT","direction":"Implement the reviewed design.","rationale":"The review is done.","evidence":[{"kind":"file","ref":"README.md:1","claim":"the readme"}]}`
	r.closeIssue(20, "completed")
	writes := len(r.fk.writes)
	r.later(t, 1)
	if hasLabel(r.fk.issues[7].Labels, r.a.cfg.Labels.NeedsHuman) {
		t.Fatalf("still labelled: %v", r.fk.issues[7].Labels)
	}
	if w := strings.Join(r.fk.writes[writes:], "\n"); !strings.Contains(w, "DELETE /issues/7/assignees") {
		t.Fatalf("still in the owner's queue: %s", w)
	}
}
