package main

import (
	"fmt"
	"os"
	"slices"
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
		if _, err := r.a.store.db.Exec(`UPDATE comment_marks SET at = at - 7200 WHERE marker LIKE 'park-%' AND at > 0`); err != nil {
			t.Fatal(err)
		}
		if _, err := r.a.store.db.Exec(`UPDATE beads SET backoff_until = 0 WHERE issue = 7`); err != nil {
			t.Fatal(err)
		}
		r.tick(t)
	}
}

// pass moves every park-watch clock forward by d and ticks twice.
func (r *rig) pass(t *testing.T, d time.Duration) {
	t.Helper()
	if _, err := r.a.store.db.Exec(`UPDATE comment_marks SET at = at - ? WHERE marker LIKE 'park-%' AND at > 0`, int64(d/time.Second)); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := r.a.store.db.Exec(`UPDATE beads SET backoff_until = 0 WHERE issue = 7`); err != nil {
			t.Fatal(err)
		}
		r.tick(t)
	}
}

// editHourly rewrites issue 7's body n times, an hour apart, the last one being
// "Free: <n> GiB".
func (r *rig) editHourly(t *testing.T, n int) {
	t.Helper()
	for i := range n {
		r.edit(7, r.fk.issues[7].Title, fmt.Sprintf("Free: %d GiB", i+1))
		r.pass(t, time.Hour)
	}
}

// An issue whose body is a recurring report cost one ruling per edit (#552).
func TestRegularEditsOfAParkedIssueAreRuledOnWithBackoff(t *testing.T) {
	r := parkedRig(t)
	before, said := r.rulings(t), r.commentCount(7)
	r.edit(7, r.fk.issues[7].Title, "Free: 0 GiB")
	r.tick(t)
	if n := r.rulings(t); n != before+1 {
		t.Fatalf("the first edit is not ruled on at once: %d rulings, want %d", n, before+1)
	}
	r.editHourly(t, 12)
	if n := r.rulings(t) - before; n > 4 {
		t.Fatalf("%d rulings for 13 edits", n)
	}
	r.stillParked(t)
	if n := r.commentCount(7); n != said {
		t.Fatalf("a second notification:\n%s", comments(r, 7))
	}
}

func TestHeldBackEditIsRuledOnLater(t *testing.T) {
	r := parkedRig(t)
	r.editHourly(t, 6)
	before := r.rulings(t)
	if strings.Contains(r.lastPrompt(), "Free: 6 GiB") {
		t.Fatal("the last edit is not held back")
	}
	r.pass(t, operatorRetryMax)
	if n := r.rulings(t); n != before+1 || !strings.Contains(r.lastPrompt(), "Free: 6 GiB") {
		t.Fatalf("%d rulings, want %d on the latest text:\n%s", n, before+1, r.lastPrompt())
	}
	r.pass(t, operatorRetryMax)
	if n := r.rulings(t); n != before+1 {
		t.Fatalf("fired again: %d rulings, want %d", n, before+1)
	}
	r.stillParked(t)
}

func TestClosedFollowUpIsNotHeldBackByEdits(t *testing.T) {
	r := parkedRig(t)
	r.editHourly(t, 6)
	before := r.rulings(t)
	r.closeIssue(20, "completed")
	r.pass(t, time.Hour)
	p := r.lastPrompt()
	if n := r.rulings(t); n != before+1 || !strings.Contains(p, followUpClosedWhy) || !strings.Contains(p, "Free: 6 GiB") {
		t.Fatalf("%d rulings, want %d:\n%s", n, before+1, p)
	}
}

func TestReleaseStartsTheEditLimitAfresh(t *testing.T) {
	for name, release := range map[string]func(*rig){
		"answer": func(r *rig) {
			r.fk.mu.Lock()
			defer r.fk.mu.Unlock()
			r.fk.comments[7] = append(r.fk.comments[7], Comment{ID: 901, Body: "Ask again.", User: User{"boss"}, AuthorAssociation: "OWNER", CreatedAt: time.Now().Add(time.Minute)})
			r.fk.issues[7].UpdatedAt = time.Now().Add(10 * time.Minute).UTC().Format(time.RFC3339)
		},
		"label": func(r *rig) {
			r.fk.mu.Lock()
			defer r.fk.mu.Unlock()
			r.fk.issues[7].Labels = slices.DeleteFunc(r.fk.issues[7].Labels, func(l Label) bool { return l.Name == r.a.cfg.Labels.NeedsHuman })
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := parkedRig(t)
			r.editHourly(t, 6)
			release(r)
			for range 4 {
				r.tick(t)
			}
			if b := r.bead(t, 7); !b.Escalated {
				r.stuck(t, 7)
				r.tick(t)
				r.tick(t)
			}
			r.stillParked(t)
			before := r.rulings(t)
			r.edit(7, r.fk.issues[7].Title, "A new report.")
			r.tick(t)
			if n := r.rulings(t); n != before+1 {
				t.Fatalf("%d rulings, want %d", n, before+1)
			}
		})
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
	for _, reason := range []string{"not_planned", "duplicate"} {
		t.Run(reason, func(t *testing.T) {
			r := parkedRig(t)
			before := r.rulings(t)
			r.closeIssue(20, reason)
			r.later(t, 2)
			if n := r.rulings(t); n != before {
				t.Fatalf("%d rulings, want %d", n, before)
			}
			r.stillParked(t)
		})
	}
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

// ruleOnEdit has the parked issue 7 ruled on again, with decision as the answer.
func (r *rig) ruleOnEdit(t *testing.T, decision string) {
	t.Helper()
	r.a.cfg.Agents["judge"].Env["DECISION_JSON"] = decision
	r.edit(7, r.fk.issues[7].Title, "An agent may do this review.")
	r.later(t, 1)
}

func TestNewRequestOfASecondEscalationEditsTheComment(t *testing.T) {
	r := parkedRig(t)
	said := r.commentCount(7)
	r.ruleOnEdit(t, `{"decision":"ESCALATE","who":"owner","rationale":"Now add the SIGNING secret."}`)
	r.stillParked(t)
	if n := r.commentCount(7); n != said {
		t.Fatalf("a second notification:\n%s", comments(r, 7))
	}
	c := comments(r, 7)
	if !strings.Contains(c, "Now add the SIGNING secret.") || strings.Contains(c, "Someone must review the design.") {
		t.Fatalf("the owner sees the old request:\n%s", c)
	}
}

func TestSecondEscalationToAnOperatorLeavesTheOwnersQueue(t *testing.T) {
	r := parkedRig(t)
	writes := len(r.fk.writes)
	r.ruleOnEdit(t, `{"decision":"ESCALATE","who":"operator","rationale":"Run it on the host."}`)
	ls := r.fk.issues[7].Labels
	if hasLabel(ls, r.a.cfg.Labels.NeedsHuman) || !hasLabel(ls, r.a.cfg.Labels.Operator) {
		t.Fatalf("labels: %v", ls)
	}
	if w := strings.Join(r.fk.writes[writes:], "\n"); !strings.Contains(w, "DELETE /issues/7/assignees") {
		t.Fatalf("still in the owner's queue: %s", w)
	}
	if c := comments(r, 7); !strings.Contains(c, "needs an operator here: the decider escalated: Run it on the host.") {
		t.Fatalf("not said:\n%s", c)
	}
	if b := r.bead(t, 7); b.Stage != StNeedsHuman || !b.Escalated {
		t.Fatalf("not parked: %+v", b)
	}
}

func TestSecondEscalationFromAnOperatorTellsTheOwner(t *testing.T) {
	r := parkedRig(t)
	r.ruleOnEdit(t, `{"decision":"ESCALATE","who":"operator","rationale":"Run it on the host."}`)
	said := r.commentCount(7)
	r.a.cfg.Agents["judge"].Env["DECISION_JSON"] = `{"decision":"ESCALATE","who":"owner","rationale":"Now add the SIGNING secret."}`
	r.edit(7, r.fk.issues[7].Title, "The host run is done.")
	r.later(t, 1)
	r.stillParked(t)
	if hasLabel(r.fk.issues[7].Labels, r.a.cfg.Labels.Operator) {
		t.Fatalf("labels: %v", r.fk.issues[7].Labels)
	}
	if n := r.commentCount(7); n != said+1 || !strings.Contains(comments(r, 7), "@boss") {
		t.Fatalf("the owner is not told (%d comments, had %d):\n%s", n, said, comments(r, 7))
	}
}

func TestDoneProbeIsKeptOnlyForTheSameRequest(t *testing.T) {
	for name, c := range map[string]struct {
		rationale string
		kept      bool
	}{
		"same":  {"Someone must review the design.", true},
		"other": {"Now add the SIGNING secret.", false},
	} {
		t.Run(name, func(t *testing.T) {
			r := parkedRig(t)
			// Park it again, this time with a probe.
			probe := `,"done_probe":{"kind":"issue_closed","repo":"o/r","number":99}}`
			r.fk.issues[99] = &Issue{Number: 99, State: "open", Title: "elsewhere"}
			r.ruleOnEdit(t, strings.TrimSuffix(escalateReview, "}")+probe)
			if r.bead(t, 7).DoneProbe == "" {
				t.Fatal("no probe to start with")
			}
			r.a.cfg.Agents["judge"].Env["DECISION_JSON"] = `{"decision":"ESCALATE","who":"owner","rationale":"` + c.rationale + `"}`
			r.edit(7, r.fk.issues[7].Title, "Edited once more.")
			r.later(t, 1)
			if b := r.bead(t, 7); (b.DoneProbe != "") != c.kept {
				t.Fatalf("done_probe %q, want kept=%v", b.DoneProbe, c.kept)
			}
		})
	}
}

func TestEditDoesNotRuleOnAHeldOwnerStep(t *testing.T) {
	r := parkedRig(t)
	b := r.bead(t, 7)
	b.LastError, b.StepHeld = ownerStepWhy+": add the secret", true
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	before := r.rulings(t)
	r.edit(7, "another title", "another body")
	r.closeIssue(20, "completed")
	r.later(t, 2)
	if n := r.rulings(t); n != before {
		t.Fatalf("%d rulings, want %d", n, before)
	}
	if b := r.bead(t, 7); !b.StepHeld || !strings.HasPrefix(b.LastError, ownerStepWhy) {
		t.Fatalf("the step's park is lost: %+v", b)
	}
}

func TestEditDoesNotReopenAParkAtTheConflictCap(t *testing.T) {
	r := parkedRig(t)
	b := r.bead(t, 7)
	b.LastError, b.ConflictTotal = "3 "+parkConflictCap, 100
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	before := r.rulings(t)
	r.edit(7, "another title", "another body")
	r.later(t, 2)
	if n := r.rulings(t); n != before || r.bead(t, 7).ConflictTotal != 100 {
		t.Fatalf("%d rulings, want %d: %+v", n, before, r.bead(t, 7))
	}
}

// A decider run takes minutes: what changes meanwhile is not the baseline.
func TestChangeDuringTheDeciderRunIsRuledOn(t *testing.T) {
	edit := func(r *rig) { r.edit(7, "An agent may review", "An agent may do this review.") }
	for name, c := range map[string]struct {
		change func(*rig)
		paused bool // the run proposes a close while closes are paused
	}{
		"edit":         {change: edit},
		"close":        {change: func(r *rig) { r.closeIssue(20, "completed") }},
		"paused close": {change: edit, paused: true},
	} {
		t.Run(name, func(t *testing.T) {
			r := parkedRig(t)
			if c.paused {
				if err := r.a.store.Pause("close", "test"); err != nil {
					t.Fatal(err)
				}
				r.a.cfg.Agents["judge"].Env["DECISION_JSON"] = `{"decision":"CLOSE_ISSUE","close_reason":"completed","rationale":"The review is done.","evidence":[{"kind":"file","ref":"README.md:1","claim":"the readme"}]}`
			}
			before := r.rulings(t)
			old, err := r.a.forge.GetIssue(t.Context(), "o/r", 7)
			if err != nil {
				t.Fatal(err)
			}
			b := r.bead(t, 7)
			b.DecideWhy, b.Escalated, b.Decisions = "stuck", false, 0
			d, err := r.a.gov.roles.Decide(t.Context(), b, old, nil)
			if err != nil {
				t.Fatal(err)
			}
			c.change(r)
			if err := r.a.gov.applyDecision(t.Context(), b, old, nil, d); err != nil {
				t.Fatal(err)
			}
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
			r.later(t, 3)
			// The run above is one, and the change brings one more.
			if n := r.rulings(t); n != before+2 {
				t.Fatalf("%d rulings, want %d", n, before+2)
			}
		})
	}
}

func TestRepeatedEscalationWithFollowUpsPostsNoComment(t *testing.T) {
	r := parkedRig(t)
	said := r.commentCount(7)
	decision := `{"decision":"ESCALATE","who":"owner","rationale":"Someone must review the design.","follow_ups":[{"repo":"o/r","title":"other work","body":"Do the other work.","actionable":true}]}`
	r.a.cfg.Agents["judge"].Env["DECISION_JSON"] = decision
	// The first files it while the request stays as it was; then it exists.
	for i, body := range []string{"Edited.", "Edited again.", "Edited a third time."} {
		r.edit(7, r.fk.issues[7].Title, body)
		r.later(t, 1)
		r.stillParked(t)
		if n := r.commentCount(7); n != said {
			t.Fatalf("edit %d: a second notification:\n%s", i, comments(r, 7))
		}
		if c := comments(r, 7); !strings.Contains(c, "other work (actionable") {
			t.Fatalf("edit %d: the follow-up is not recorded:\n%s", i, c)
		}
	}
}

func TestSecondEscalationThatOnlyChangesWhoEditsTheComment(t *testing.T) {
	r := parkedRig(t)
	said := r.commentCount(7)
	r.ruleOnEdit(t, strings.Replace(escalateReview, `"owner"`, `"operator"`, 1))
	c := comments(r, 7)
	if !strings.Contains(c, "needs an operator here") || strings.Contains(c, "This is in your queue") {
		t.Fatalf("the comment still asks the owner:\n%s", c)
	}
	if n := r.commentCount(7); n != said {
		t.Fatalf("a second notification:\n%s", c)
	}
}

// parkWithProbe parks issue 7 again for the owner, with a done_probe.
func (r *rig) parkWithProbe(t *testing.T) {
	t.Helper()
	r.fk.issues[99] = &Issue{Number: 99, State: "open", Title: "elsewhere"}
	r.ruleOnEdit(t, strings.TrimSuffix(escalateReview, "}")+`,"done_probe":{"kind":"issue_closed","repo":"o/r","number":99}}`)
	if r.bead(t, 7).DoneProbe == "" {
		t.Fatal("no probe to start with")
	}
}

func TestPausedCloseOfAParkedItemEditsTheComment(t *testing.T) {
	r := parkedRig(t)
	r.parkWithProbe(t)
	if err := r.a.store.Pause("close", "test"); err != nil {
		t.Fatal(err)
	}
	said := r.commentCount(7)
	r.a.cfg.Agents["judge"].Env["DECISION_JSON"] = `{"decision":"CLOSE_ISSUE","close_reason":"completed","rationale":"The review is done.","evidence":[{"kind":"file","ref":"README.md:1","claim":"the readme"}]}`
	for _, body := range []string{"Edited once.", "Edited twice."} {
		r.edit(7, r.fk.issues[7].Title, body)
		r.later(t, 1)
	}
	c := comments(r, 7)
	if !strings.Contains(c, "proposes closing this (completed)") || !strings.Contains(c, "The review is done.") ||
		strings.Contains(c, "Someone must review the design.") {
		t.Fatalf("the old request stands:\n%s", c)
	}
	if n := r.commentCount(7); n != said {
		t.Fatalf("a second notification:\n%s", c)
	}
	if b := r.bead(t, 7); b.DoneProbe != "" || b.Stage != StNeedsHuman || !b.Escalated {
		t.Fatalf("%+v", b)
	}
	ls := r.fk.issues[7].Labels
	if hasLabel(ls, r.a.cfg.Labels.NeedsHuman) || !hasLabel(ls, r.a.cfg.Labels.Operator) {
		t.Fatalf("labels: %v", ls)
	}
}

const guardedRefusal = "MERGE refused: PR #9 changes the guarded path x; a person merges it"

// refuseGuarded runs what a refused MERGE does on a park that is ruled on again.
func (r *rig) refuseGuarded(t *testing.T) *Bead {
	t.Helper()
	is, err := r.a.forge.GetIssue(t.Context(), "o/r", 7)
	if err != nil {
		t.Fatal(err)
	}
	b := r.bead(t, 7)
	b.DecideWhy, b.LastError = textChangedWhy, guardedRefusal
	r.a.gov.escalateGuarded(t.Context(), b, is)
	return b
}

func TestGuardedMergeOfAParkedItemAsksTheOwner(t *testing.T) {
	// With no probe to drop, only the new ruling makes the comment change.
	for name, probe := range map[string]bool{"owner": false, "owner with a probe": true} {
		t.Run(name, func(t *testing.T) {
			r := parkedRig(t)
			if probe {
				r.parkWithProbe(t)
			}
			said := r.commentCount(7)
			b := r.refuseGuarded(t)
			c := comments(r, 7)
			if !strings.Contains(c, guardedRefusal) || strings.Contains(c, "Someone must review the design.") {
				t.Fatalf("the old request stands:\n%s", c)
			}
			if n := r.commentCount(7); n != said {
				t.Fatalf("a second notification:\n%s", c)
			}
			if b.DoneProbe != "" || !b.Escalated {
				t.Fatalf("%+v", b)
			}
		})
	}
	t.Run("operator", func(t *testing.T) {
		r := parkedRig(t)
		r.parkWithProbe(t)
		r.a.cfg.Agents["judge"].Env["DECISION_JSON"] = `{"decision":"ESCALATE","who":"operator","rationale":"Run it on the host.","done_probe":{"kind":"issue_closed","repo":"o/r","number":99}}`
		r.edit(7, r.fk.issues[7].Title, "Now for an operator.")
		r.later(t, 1)
		if r.bead(t, 7).DoneProbe == "" {
			t.Fatal("no probe to start with")
		}
		said := r.commentCount(7)
		b := r.refuseGuarded(t)
		r.fk.mu.Lock()
		ls := r.fk.issues[7].Labels
		r.fk.mu.Unlock()
		if !hasLabel(ls, r.a.cfg.Labels.NeedsHuman) || hasLabel(ls, r.a.cfg.Labels.Operator) {
			t.Fatalf("labels: %v", ls)
		}
		c := comments(r, 7)
		if r.commentCount(7) != said+1 || !strings.Contains(c, "@boss") || !strings.Contains(c, guardedRefusal) {
			t.Fatalf("the owner is not told:\n%s", c)
		}
		if b.DoneProbe != "" || !b.Escalated {
			t.Fatalf("%+v", b)
		}
	})
}
