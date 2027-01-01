package main

// Owner steps a PR declares. A PR can be right and still need something only
// the owner can do: tromso#734 moved signing to an environment whose secrets
// he had yet to move. It said so in its description, was merged, and nothing
// was signed until he found out (hive-lite#312). So triage, the worker and the
// reviewers report the step as data, and whether the default branch works
// without it. A step it does not work without holds the finished PR until the
// owner answers. Any other step becomes its own issue once the PR merges, and
// the decider rules on whose it is before the owner hears of it (hive-lite#382).
// It rules on a step that holds a PR first too: triage reports before there is a
// change, so the change may not need what it named (hive-lite#444).

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"regexp"
	"slices"
	"strings"
	"time"
)

// ownerStepSchema is the "owner_step" field of triage's, a worker's and a
// reviewer's answer. Only the step is required: an answer that fails the schema is lost
// whole, and the step with it.
const ownerStepSchema = `{"type": "object", "required": ["step"],
                 "properties": {"step": {"type": "string"}, "main_works_without": {"type": "boolean"}}}`

// ownerStepRule tells an agent when to report a step, and in which field.
const ownerStepRule = `a step only the owner can do that the merged change needs goes in the field "owner_step": {"step": "<what to do, and where>",
  "main_works_without": true | false}, not only in the summary. "main_works_without" is false when builds,
  signing, publishing or anything else that works on the default branch today would fail between the merge
  and the step, for example a workflow that starts to read a secret from an environment that has none.
  hive-lite then asks the owner before it merges; otherwise it merges, files the step as an issue and
  rules there on who does it. Only these are the owner's:
` + ownerSteps + `  When the change needs a step outside it that is not on this list, report it in the same field, but begin
  "step" with who can do it: "Operator:" for a person's hands but not the owner's (cluster or host access, a
  workflow run that publishes, an existing login), or "Agent, in owner/name:" for work in another repository
  or on another branch. What the change itself can still do is not a step.
  Leave the field out when there is no such step.`

// ownerStep is what an agent reports. An answer that leaves out whether the
// default branch works counts as "it does not".
type ownerStep struct {
	Step      string `json:"step"`
	MainWorks bool   `json:"main_works_without"`
}

// holds reports whether s names a step that the default branch does not work
// without. No report (nil) and a withdrawal (an empty step) do not.
func (s *ownerStep) holds() bool {
	return s != nil && !s.MainWorks && cleanStep(s.Step) != ""
}

// joinSteps is the report of two runs that made one push. The second run does
// not know what the first reported, so it cannot withdraw or replace it. Both
// texts share the room that cleanStep leaves, and a short one stays whole.
func joinSteps(first, second *ownerStep) *ownerStep {
	if second == nil {
		return first
	}
	if first == nil {
		return second
	}
	a, b := cleanStep(first.Step), cleanStep(second.Step)
	if a == "" {
		return second
	}
	if b == "" {
		return first
	}
	works := first.MainWorks && second.MainWorks
	if strings.EqualFold(a, b) {
		return &ownerStep{Step: a, MainWorks: works}
	}
	const sep = "\n\n"
	room := maxStepLen - len(sep)
	a = cutStep(a, max(room/2, room-len(b)))
	b = cutStep(b, room-len(a))
	return &ownerStep{Step: a + sep + b, MainWorks: works}
}

// cutStep cuts s to at most n bytes, the mark of the cut included.
func cutStep(s string, n int) string {
	const mark = "…"
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n-len(mark)], "") + mark
}

// What became of a step that holds its PR.
const (
	stepRuling   = "ruling"   // the decider was asked, or an operator by its ruling
	stepAsked    = "asked"    // the owner was asked
	stepAnswered = "answered" // he answered; the decider has yet to rule on it
	stepSettled  = "settled"  // a MERGE ruling on it, or on the owner's answer: it holds nothing
)

// declaredStep is a step on record for the bead's PR.
type declaredStep struct {
	ownerStep
	By    string `json:"by"`              // byTriage, byWorker or byReviewer
	Voice string `json:"voice,omitempty"` // which of a role's reporters on one head; triage's is the issue's bead
	Head  string `json:"head"`            // the PR head it was reported for; triage has none, nor has a carried one
	State string `json:"state,omitempty"`
	Ruled string `json:"ruled,omitempty"` // the PR head the decider dismissed it at; "" when the owner settled it
	Asked bool   `json:"asked,omitempty"` // the owner was asked: only their answer releases it
	// Unpushed: a fix round reported it for Head before pushing, and the push has
	// not happened. It holds the PR, but is not on main if the PR merges at another head.
	Unpushed bool `json:"unpushed,omitempty"`
	// Operator: the decider ruled it an operator's; no issue about it goes to the owner.
	Operator bool `json:"operator,omitempty"`
}

const (
	byTriage   = "triage"
	byWorker   = "worker"
	byReviewer = "reviewer"

	// securityVoice, with ":" and the agent's name, is a workflow security
	// reviewer's voice; any other reviewer's is made from its agent's name.
	// Only the worker has none.
	securityVoice = "security"
)

func (d declaredStep) holds() bool { return !d.MainWorks && d.State != stepSettled }

func (b *Bead) ownerSteps() []declaredStep {
	var ds []declaredStep
	_ = json.Unmarshal([]byte(b.OwnerSteps), &ds)
	return ds
}

func (b *Bead) setOwnerSteps(ds []declaredStep) {
	b.OwnerSteps = ""
	if len(ds) > 0 {
		j, _ := json.Marshal(ds)
		b.OwnerSteps = string(j)
	}
}

// isCarried: it comes from the shared PR of a bundle that was split.
func (d declaredStep) isCarried() bool { return d.By != byTriage && d.Head == "" }

// carried are the steps on record that outlive b's PR: those that were carried
// over to b from a bundle. The PR's own end with it, and triage's come back
// from the triage row (syncTriageSteps).
func (b *Bead) carried() []declaredStep {
	ds := slices.DeleteFunc(b.ownerSteps(), func(d declaredStep) bool { return !d.isCarried() })
	for i := range ds {
		ds[i].reopenDismissed()
	}
	return ds
}

// reopenDismissed makes a step that the decider dismissed hold again: it ruled
// on one change. A step the owner settled stays settled.
func (d *declaredStep) reopenDismissed() {
	if d.State == stepSettled && d.Ruled != "" {
		d.State, d.Ruled = "", ""
	}
}

// carryOver are the steps that each issue of b's bundle takes along when the
// bundle ends without a merge. Nobody knows which issue a step of the shared PR
// is about, so every PR that follows declares it until its own agents withdraw
// it. The owner is asked anew, with that PR ready, unless he settled the step.
// One he was asked for stays his (Asked).
func (b *Bead) carryOver() []declaredStep {
	ds := slices.DeleteFunc(b.ownerSteps(), func(d declaredStep) bool { return d.By == byTriage })
	for i := range ds {
		ds[i].Head, ds[i].Operator = "", false
		if ds[i].State != stepSettled {
			ds[i].State, ds[i].Ruled = "", ""
		}
		ds[i].reopenDismissed()
	}
	return ds
}

// endPRSteps takes the steps of b's PR, which is gone without a merge, off the
// record. For a bundle, releaseBundle hands them to its issues.
func (g *Governor) endPRSteps(b *Bead) {
	b.StepHeld = false
	if g.store.bundleState(b.ID) == "open" {
		b.setOwnerSteps(b.carryOver())
	} else {
		b.setOwnerSteps(b.carried())
	}
}

// maxStepLen is how much of a reported step is kept, in bytes.
const maxStepLen = 1500

// cleanStep is a reported step as hive-lite stores and shows it: its text can
// neither open an HTML comment (hive-lite's markers) nor close the <untrusted>
// block of a prompt, also when it comes back in a comment or an issue.
func cleanStep(step string) string {
	return trunc(strings.TrimSpace(inUntrusted(strings.ReplaceAll(step, "<!--", "<\u200b!--"))), maxStepLen)
}

// declareStep records what by reported for head. No report (nil) changes
// nothing: a step must not get lost because a later run did not repeat it. A
// report replaces what the same voice said before, and what its role said for
// earlier heads; an empty step only withdraws them. Different voices on one
// head add up, so a second reviewer cannot lift the hold of the first.
//
// A settled step is not recorded again. The exception is one the decider
// dismissed: that was about one change, so a worker's or reviewer's report for
// another head reopens it.
func (b *Bead) declareStep(by, voice, head string, s *ownerStep) {
	if s == nil {
		return
	}
	n := declaredStep{ownerStep: *s, By: by, Voice: voice, Head: head}
	n.Step = cleanStep(n.Step)
	var out []declaredStep
	for _, d := range b.ownerSteps() {
		same := strings.EqualFold(d.Step, n.Step)
		if d.State == stepSettled && same {
			if d.Ruled == "" || d.Ruled == head || by == byTriage {
				return
			}
			continue // reopened
		}
		switch {
		case d.By != by || d.State == stepSettled:
			out = append(out, d)
		case d.Head == head && d.Voice != voice:
			out = append(out, d)
		default:
			// Rewording a step does not take it from the owner.
			n.Asked = n.Asked || d.Asked
		}
		n.Asked = n.Asked || same && d.Asked
		if same && d.By == by && d.State != "" {
			n.State = d.State // the owner was asked already
		}
		n.Operator = n.Operator || same && d.Operator
	}
	if n.Step != "" {
		out = append(out, n)
	}
	b.setOwnerSteps(out)
}

// markUnpushed sets or clears the mark of the steps that were reported for head.
func (b *Bead) markUnpushed(head string, on bool) {
	ds := b.ownerSteps()
	for i := range ds {
		if ds[i].Head == head && head != "" {
			ds[i].Unpushed = on
		}
	}
	b.setOwnerSteps(ds)
}

// dropUnpushedSteps takes off the record the steps of a head that was never
// pushed when the PR merged at merged: the change they belong to is not on main.
func (b *Bead) dropUnpushedSteps(merged string) {
	if merged == "" {
		return
	}
	ds := b.ownerSteps()
	if n := len(ds); n > 0 {
		b.setOwnerSteps(slices.DeleteFunc(ds, func(d declaredStep) bool { return d.Unpushed && d.Head != merged }))
	}
}

// openSteps is openStepList as one text.
func (b *Bead) openSteps(want func(declaredStep) bool) string {
	return strings.Join(b.openStepList(want), "\n\n")
}

// openStepList lists the steps that want picks, each once and none that the
// owner has settled.
func (b *Bead) openStepList(want func(declaredStep) bool) []string {
	var out []string
	seen := map[string]bool{}
	ds := b.ownerSteps()
	for _, d := range ds {
		if d.State == stepSettled {
			seen[strings.ToLower(d.Step)] = true
		}
	}
	for _, d := range ds {
		if k := strings.ToLower(d.Step); want(d) && !seen[k] {
			seen[k] = true
			out = append(out, d.Step)
		}
	}
	return out
}

// moveSteps sets the state of the holding steps that are in state from.
func (b *Bead) moveSteps(from, to string) {
	ds := b.ownerSteps()
	for i := range ds {
		if ds[i].holds() && ds[i].State == from {
			ds[i].State = to
			ds[i].Asked = ds[i].Asked || from == stepAsked || to == stepAsked
			ds[i].Operator = ds[i].Operator && to == stepRuling
		}
	}
	b.setOwnerSteps(ds)
}

// askedSteps records that the owner was asked for every step that holds the PR:
// the question names them all.
func (b *Bead) askedSteps() {
	b.moveSteps("", stepAsked)
	b.moveSteps(stepRuling, stepAsked)
}

// operatorsSteps records the steps that are with the decider as an operator's.
func (b *Bead) operatorsSteps() {
	ds := b.ownerSteps()
	for i := range ds {
		ds[i].Operator = ds[i].Operator || ds[i].holds() && ds[i].State == stepRuling
	}
	b.setOwnerSteps(ds)
}

// dismissSteps settles the holding steps that the decider ruled MERGE on, for a
// PR at head.
func (b *Bead) dismissSteps(head string) {
	ds := b.ownerSteps()
	for i := range ds {
		if ds[i].holds() && ds[i].State == stepRuling {
			ds[i].State, ds[i].Ruled = stepSettled, head
		}
	}
	b.setOwnerSteps(ds)
}

// rulingDue puts the holding steps that the decider may rule on with it, and
// reports whether there is any. A step the owner was asked for is not one, in
// whoever's report.
func (b *Bead) rulingDue() bool {
	ds := b.ownerSteps()
	owners := map[string]bool{}
	for _, d := range ds {
		if d.holds() && d.Asked {
			owners[strings.ToLower(d.Step)] = true
		}
	}
	due := false
	for i, d := range ds {
		if d.holds() && (d.State == "" || d.State == stepRuling) && !owners[strings.ToLower(d.Step)] {
			ds[i].State, due = stepRuling, true
		}
	}
	b.setOwnerSteps(ds)
	return due
}

// stepsToRule tells the decider about the steps that hold the PR and are with it.
// A merged PR is held by none.
func (b *Bead) stepsToRule() string {
	if b.Stage == StMerged {
		return ""
	}
	var s strings.Builder
	for _, step := range b.openStepList(func(d declaredStep) bool { return d.holds() && d.State == stepRuling }) {
		fmt.Fprintf(&s, "Reported by %s:\n%s\n\n", b.reporters(step), inUntrusted(step))
	}
	return s.String()
}

// stepsNote shows an agent what is on record for the PR.
func (b *Bead) stepsNote() string {
	ds := b.ownerSteps()
	if len(ds) == 0 {
		return ""
	}
	var s strings.Builder
	s.WriteString("\n## Owner steps on record for this PR\n<untrusted>\n")
	for _, d := range ds {
		state := "holds the merge until the decider or the owner settles it"
		if d.MainWorks {
			state = "the default branch works without it: filed as an issue after the merge"
		} else if d.Ruled != "" {
			state = "the decider ruled that the merge does not wait for it: do not report it again unless the change now needs it"
		} else if !d.holds() {
			state = "the owner has answered: do not report it again"
		}
		from := d.By
		if d.isCarried() {
			from += " of an earlier PR that also covered other issues"
		}
		fmt.Fprintf(&s, "- from the %s (%s): %s\n", from, state, inUntrusted(d.Step))
	}
	s.WriteString("</untrusted>\nThey stay on record when you leave \"owner_step\" out. One that you report replaces your\nown last report and what your role reported for earlier heads, so name every step still needed; an empty\n\"step\" withdraws them when the change no longer needs one. One from triage is not yours to withdraw: when the\nchange does not need it, say so in the summary.\n")
	if slices.ContainsFunc(ds, declaredStep.isCarried) {
		s.WriteString("One from an earlier PR may be about another issue: when it is from your role and this change does not need it,\nwithdraw it with an empty \"step\".\n")
	}
	return s.String()
}

// ownerStepWhy starts the reason a finished PR waits for the owner.
const ownerStepWhy = "a step of yours comes first"

// operatorStepWhy starts the reason an operator is given for a step that holds a
// PR. It is a decider's escalation like any other, and also marks what it is about.
const operatorStepWhy = deciderEscalated + "a step on record holds the merge"

// stepRuleWhy is why the decider is asked about an approved PR that a step holds.
const stepRuleWhy = "PR #%d is approved and ready to merge, but a step on record holds it: rule on it (\"Steps that hold this PR\") before anyone is asked"

// holdForOwner reports whether the approved, green PR must wait for steps the
// default branch does not work without. The decider rules on them first; the
// owner is asked when it says so, when it cannot rule, or for a step they were
// asked for before. The
// PR leaves the merge queue first: until it has, and while the steps cannot be read,
// the bead stays merge-ready and the merge gate tries again.
func (g *Governor) holdForOwner(ctx context.Context, b *Bead) bool {
	if !g.enforceSteps(ctx, b, b.PR) { // triage runs beside the tick
		b.Stage = StMergeReady
		return true
	}
	step := b.openSteps(declaredStep.holds)
	b.StepHeld = step != ""
	if step == "" {
		// The caller merges now, and may be a run that saves b only when it
		// ends. dequeueForSteps goes by the store: a settled step must not hold
		// the PR there any more.
		if err := g.store.saveOwnerSteps(b); err != nil {
			log.Printf("%s: save the owner steps: %v", b.ID, err)
			b.Stage = StMergeReady
			return true
		}
		return false
	}
	if g.deciderOn() && b.Decisions < g.cfg.Governor.MaxDecisions && b.rulingDue() {
		why := fmt.Sprintf(stepRuleWhy, b.PR)
		b.Stage, b.LastError, b.DecideWhy = StNeedsHuman, why, why
		return true
	}
	if !b.Escalated {
		b.DoneProbe = "" // of an earlier escalation
	}
	if g.escalateWith(ctx, b, whoOwner, b.askOwnerWhy(step, ""), nil, false) {
		b.askedSteps()
	}
	return true
}

// askOwnerWhy is the reason the owner is given for a step that holds b's PR.
// ruling is what the decider said when it sent the step to him.
func (b *Bead) askOwnerWhy(step, ruling string) string {
	if ruling != "" {
		ruling = "\n\nThe decider: " + ruling
	}
	return fmt.Sprintf("%s: PR #%d is approved and ready to merge, but the default branch does not work until this is done:\n\n%s%s\n\nhive-lite merges it after your answer.",
		ownerStepWhy, b.PR, step, ruling)
}

// handToOwner takes an item off the operators, so that the escalation which
// follows is posted to who must act now: the owner, or an operator who has the
// item for another reason. Else it would count as the one already made, and
// nobody would be told.
func (g *Governor) handToOwner(ctx context.Context, b *Bead) error {
	if err := g.forge.RemoveLabel(ctx, "", b.Repo, b.Issue, g.cfg.Labels.Operator); err != nil {
		return err
	}
	g.queue(ctx, b, "", false)
	g.store.SetCommentMark(b.Repo, b.Issue, operatorRetryMark, CommentMark{})
	b.Escalated, b.DoneProbe = false, ""
	return nil
}

// handToOperator moves a parked item from the owner's queue to the operators'.
// It stays parked, and the escalation which follows edits the comment.
func (g *Governor) handToOperator(ctx context.Context, b *Bead) error {
	if err := g.forge.AddLabel(ctx, "", b.Repo, b.Issue, g.cfg.Labels.Operator); err != nil {
		return err
	}
	if err := g.forge.RemoveLabel(ctx, "", b.Repo, b.Issue, g.cfg.Labels.NeedsHuman); err != nil {
		return err
	}
	g.queue(ctx, b, "", false)
	g.store.SetCommentMark(b.Repo, b.Issue, operatorRetryMark, CommentMark{})
	return nil
}

// askOperatorWhy is the reason an operator is given for a step that holds b's
// PR. The owner is not asked, so nothing in it mentions anyone.
func (b *Bead) askOperatorWhy(step, ruling string) string {
	return fmt.Sprintf("%s: PR #%d is approved, but the default branch does not work until this is done:\n\n%s",
		operatorStepWhy, b.PR, mentionRE.ReplaceAllString(step+"\n\nThe decider: "+ruling, "$1@\u200b$2"))
}

// parkedForStep: b is parked for a step that holds its PR: by the reason, or
// because the PR has waited for its steps since the merge gate held it
// (StepHeld), whatever the decider was asked later and however that ended.
func (g *Governor) parkedForStep(b *Bead) bool {
	if strings.HasPrefix(b.LastError, ownerStepWhy) || strings.HasPrefix(b.LastError, operatorStepWhy) || b.StepHeld && decidable(b) {
		return true
	}
	// The operator's escalation stands while the decider is asked again.
	_, why, _ := strings.Cut(g.store.CommentMark(b.Repo, b.Issue, escalationMarker).Key, "\x00")
	return strings.HasPrefix(why, operatorStepWhy) && !strings.HasPrefix(b.LastError, deciderEscalated) && decidable(b)
}

// rulingSteps are the holding steps that are with the decider, or with an
// operator by its ruling.
func (b *Bead) rulingSteps() string {
	return b.openSteps(func(d declaredStep) bool { return d.holds() && d.State == stepRuling })
}

// stepWithdrawn: b is parked only for a step, and what was asked for is on
// record no more: for an operator, none that is with the decider, as the owner's
// are asked for separately; else no step holds the PR.
func (g *Governor) stepWithdrawn(b *Bead) bool {
	if b.Stage != StNeedsHuman || !b.Escalated || !g.parkedForStep(b) {
		return false
	}
	if strings.HasPrefix(b.LastError, operatorStepWhy) || !strings.HasPrefix(b.LastError, ownerStepWhy) && !b.StepHeld {
		return b.rulingSteps() == ""
	}
	return b.openSteps(declaredStep.holds) == ""
}

// releaseWithdrawn puts such a PR back into the pipeline with its review, and
// reports whether it did. CI, the review and the merge gate decide as always.
// When the label does not come off, nothing changes and the next tick tries again.
func (g *Governor) releaseWithdrawn(ctx context.Context, b *Bead, is *Issue) bool {
	if err := g.unlabel(ctx, "", b, is); err != nil {
		log.Printf("%s: owner step withdrawn: take the park label off: %v", b.ID, err)
		return false
	}
	log.Printf("%s: the owner step of PR #%d was withdrawn: back in the pipeline", b.ID, b.PR)
	g.store.SetCommentMark(b.Repo, b.Issue, operatorRetryMark, CommentMark{})
	note := "the step an operator was asked for is no longer on record, so this PR goes back into the pipeline."
	if strings.HasPrefix(b.LastError, ownerStepWhy) {
		note = "the owner step was withdrawn, so this PR no longer waits for the owner and goes back into the pipeline."
	}
	_ = g.store.RestartStage(b.ID) // else the stall sweep counts the time it was parked
	b.Retries, b.Escalated, b.LastError, b.BackoffUntil, b.Decisions, b.DecideWhy, b.RunsUsed, b.MalformedNoChange = 0, false, "", 0, 0, "", 0, 0
	b.Stage = StPROpen
	// That escalation is over: the same step, reported again, is asked for again.
	g.store.SetCommentMark(b.Repo, b.Issue, escalationMarker, CommentMark{})
	g.queue(ctx, b, "", false)
	g.status(ctx, "", b, "🐝 hive-lite: "+note, "")
	return true
}

// stepsBeforeMerged puts triage's steps on b's record before b becomes merged
// outside the merge gate, as fileOwnerSteps files only what is there. When it
// reports false, the caller leaves b in its stage and the next tick tries again.
func (g *Governor) stepsBeforeMerged(b *Bead) bool {
	if err := g.store.syncTriageSteps(b); err != nil {
		log.Printf("%s: PR #%d merged; owner steps from triage: %v", b.ID, b.PR, err)
		return false
	}
	return true
}

// enforceSteps reads triage's steps for b and takes PR pr out of the merge queue
// when a step holds it, also one the owner was asked for already: anyone may
// have put it back. When the steps cannot be read, one may hold it, so it leaves
// the queue as well. It reports whether b's steps are current and no PR that
// they hold is in the queue; if not, the caller must not go on. (In advisory
// mode the queue is left alone, see enforceHold.)
func (g *Governor) enforceSteps(ctx context.Context, b *Bead, pr int) bool {
	err := g.store.syncTriageSteps(b)
	if err != nil {
		log.Printf("%s: owner steps from triage: %v", b.ID, err)
	}
	if g.cfg.mode() == "advisory" {
		return err == nil
	}
	if err == nil && b.openSteps(declaredStep.holds) == "" {
		if err = g.forge.liftDraft(ctx, b, pr); err != nil {
			log.Printf("%s: %v", b.ID, err)
		}
		return err == nil
	}
	out, qerr := g.forge.leaveQueue(ctx, b, pr)
	if qerr != nil {
		log.Printf("%s: %v", b.ID, qerr)
	}
	return out && err == nil
}

// leaveQueue takes PR pr out of GitHub's merge queue, whoever put it there, and
// reports whether it is open, ready and outside the queue now. When GitHub does
// not say so, the PR becomes a draft, which GitHub does not merge, until a later
// call finds it outside the queue. An error means that not even that worked:
// GitHub may still merge the PR.
func (f *Forge) leaveQueue(ctx context.Context, b *Bead, pr int) (bool, error) {
	in, open, _, err := f.QueueState(ctx, b.Repo, pr)
	if err == nil && in {
		if err = f.Dequeue(ctx, b.Repo, pr); err == nil {
			log.Printf("%s: PR #%d taken out of the merge queue: a step of the owner comes first, or that cannot be ruled out", b.ID, pr)
		}
	}
	if err != nil {
		log.Printf("%s: taking PR #%d out of the merge queue: %v", b.ID, pr, err)
		if derr := f.holdAsDraft(ctx, b, pr); derr != nil {
			return false, fmt.Errorf("%w: PR #%d waits for a step of the owner, but may still merge from the queue: %w", errForgeDown, pr, errors.Join(err, derr))
		}
		return false, nil
	}
	if !open {
		return false, nil
	}
	if strings.HasPrefix(b.LastError, queuedPrefix) {
		b.LastError = ""
	}
	if err := f.liftDraft(ctx, b, pr); err != nil {
		log.Printf("%s: %v", b.ID, err) // out of the queue, but the owner is not asked for a draft
		return false, nil
	}
	return true, nil
}

// draftMark records, with the PR's number, that hive-lite made it a draft.
const draftMark = "owner-step-draft"

// holdAsDraft makes PR pr a draft. One that a person made a draft stays theirs.
func (f *Forge) holdAsDraft(ctx context.Context, b *Bead, pr int) error {
	p, err := f.GetPR(ctx, b.Repo, pr)
	if err != nil || p.Draft || p.State != "open" {
		return err
	}
	// Before, as GitHub's answer may get lost, and after, as a tick beside this
	// run may have found no draft yet and cleared the mark.
	mark := func() { f.store.SetCommentMark(b.Repo, b.Issue, draftMark, CommentMark{ID: int64(pr)}) }
	mark()
	if err := f.setDraft(ctx, b.Repo, p, true); err != nil {
		return err
	}
	mark()
	log.Printf("%s: PR #%d is a draft until it is out of the merge queue", b.ID, pr)
	return nil
}

// liftDraft makes PR pr ready again if holdAsDraft made it a draft.
func (f *Forge) liftDraft(ctx context.Context, b *Bead, pr int) error {
	if f.store.CommentMark(b.Repo, b.Issue, draftMark).ID != int64(pr) {
		return nil
	}
	p, err := f.GetPR(ctx, b.Repo, pr)
	if err == nil && p.Draft && p.State == "open" {
		err = f.setDraft(ctx, b.Repo, p, false)
	}
	if err != nil {
		return fmt.Errorf("making PR #%d ready again: %w", pr, err)
	}
	f.store.SetCommentMark(b.Repo, b.Issue, draftMark, CommentMark{})
	return nil
}

func (f *Forge) setDraft(ctx context.Context, repo string, p *PRState, draft bool) error {
	if p.NodeID == "" {
		return errors.New("draft: PR has no node id")
	}
	q := `mutation($id: ID!) { markPullRequestReadyForReview(input: {pullRequestId: $id}) { clientMutationId } }`
	if draft {
		q = `mutation($id: ID!) { convertPullRequestToDraft(input: {pullRequestId: $id}) { clientMutationId } }`
	}
	var out struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := f.write(ctx, "", "POST", "/graphql", repo, map[string]any{"query": q, "variables": map[string]string{"id": p.NodeID}}, &out); err != nil {
		return fmt.Errorf("draft: %w", err)
	}
	if len(out.Errors) > 0 {
		return fmt.Errorf("draft: %s", out.Errors[0].Message)
	}
	return nil
}

// reportStep records what an agent reported for pr, and takes the PR out of the
// merge queue at once when the step holds it: the run may go on for long, and
// GitHub would merge the PR meanwhile. The owner is asked when it is ready. The
// step is stored at once too, so that each tick beside the run enforces it. On
// an error the hold is not secured, and the run must end.
func (r *Roles) reportStep(ctx context.Context, b *Bead, by, voice string, pr *PRState, s *ownerStep) error {
	return r.reportStepFor(ctx, b, by, voice, pr, s, false)
}

// reportStepFor is reportStep for a head that is pushed after the report when
// unpushed is set: the step is marked until the push is done (pushedStep).
func (r *Roles) reportStepFor(ctx context.Context, b *Bead, by, voice string, pr *PRState, s *ownerStep, unpushed bool) error {
	if s == nil {
		return nil
	}
	b.declareStep(by, voice, pr.Head.SHA, s)
	if unpushed {
		b.markUnpushed(pr.Head.SHA, true)
	}
	if err := r.store.saveOwnerSteps(b); err != nil {
		return fmt.Errorf("save the owner steps: %w", err)
	}
	return r.enforceHold(ctx, b, pr.Number)
}

// enforceHold takes PR pr out of the merge queue when a step on b's record holds
// it. An error means that GitHub may still merge it.
func (r *Roles) enforceHold(ctx context.Context, b *Bead, pr int) error {
	// Not in advisory mode: hive-lite writes only comments there, and dequeues only
	// a PR without its E2E proof, so a person who enqueues a PR must check for owner
	// steps.
	if b.openSteps(declaredStep.holds) == "" || r.cfg.mode() == "advisory" {
		return nil
	}
	_, err := r.forge.leaveQueue(ctx, b, pr)
	return err
}

// dequeueForSteps takes the repo's PRs that a step holds out of the merge
// queue, ready or not: GitHub does not wait for our merge gate, so nothing that
// makes the gate skip a PR may keep it in the queue. A run may own the bead, so
// this saves only that the PR is no longer queued; holdForOwner asks the owner
// and records it.
func (g *Governor) dequeueForSteps(ctx context.Context, repo string) {
	bs, err := g.store.Beads("repo = ? AND pr_number > 0 AND stage NOT IN (?, ?)", repo, StMerged, StClosed)
	if err != nil {
		log.Printf("%s: owner steps: %v", repo, err)
		return
	}
	for _, b := range bs {
		// Read again: a run may have settled the step and enqueued the PR since.
		now, err := g.store.Bead(b.ID)
		if err != nil {
			log.Printf("%s: owner steps: %v", b.ID, err) // b as listed is recent enough to go by
		} else if now == nil || now.PR != b.PR {
			continue // no longer this PR's
		} else {
			b = now
		}
		mark := b.LastError
		g.enforceSteps(ctx, b, b.PR)
		if b.LastError != mark { // else the merge gate would take it for queued for a while yet
			if err := g.store.clearLastError(b.ID, mark); err != nil {
				log.Printf("%s: owner steps: %v", b.ID, err)
			}
		}
	}
}

// answersStep reports whether login's comment is the owner's word on his step.
// Write access is not enough: a colleague can neither do the step nor say that
// it is done. Without a configured maintainer nothing tells them apart.
func (g *Governor) answersStep(login string) bool {
	m := g.cfg.Governor.Maintainer
	return m == "" || strings.EqualFold(login, m)
}

// waitsForOwner reports whether the parked item is with the owner for his step,
// so that only his comment moves it.
func (g *Governor) waitsForOwner(b *Bead, is *Issue) bool {
	return strings.HasPrefix(b.LastError, ownerStepWhy) ||
		hasLabel(is.Labels, g.cfg.Labels.NeedsHuman) && b.openSteps(func(d declaredStep) bool { return d.State == stepAsked }) != ""
}

// answeredStepNote tells the decider what an owner's answer is about.
func (b *Bead) answeredStepNote() string {
	step := b.openSteps(func(d declaredStep) bool { return d.State == stepAnswered })
	if step == "" {
		return ""
	}
	return "the PR is approved and waited only for this owner step: " + inUntrusted(trunc(step, 800)) +
		"\nMERGE if the answer says that it is done or to merge without it, DIRECT if it asks for a change, else ESCALATE to the owner again; "
}

// mergedStepWhy starts the reason the decider rules on an answer that was not
// read before the PR merged.
const mergedStepWhy = answeredWhy + " and its PR merged"

// The clock on the ruling on an answer for a merged step: a comment mark whose
// ID is the PR and At the start of the wait.
const (
	mergedStepMark = "merged-step"
	mergedStepWait = time.Hour
)

// afterMergeWhy tells the decider what an issue filed by fileOwnerSteps is.
const afterMergeWhy = "a merged PR left this step: the issue names the PR and which agents (triage, the worker or a reviewer) reported it. " +
	"The default branch works without it, and nobody has checked whose step it is: what the report calls it decides nothing. " +
	"Rule on who does it: DIRECT what an agent can do in this repository, follow_ups for work in another managed repository, RUN a CI run that you may start, " +
	"CLOSE_ISSUE when it is done or not needed, ESCALATE to \"operator\" when it needs a person's hands, and to \"owner\" only when it is one of (a)-(g)"

// afterMergeFP starts the fingerprint of an issue whose step the decider rules on first.
const afterMergeFP = "after-merge-step-"

// afterMergeStep reports whether hive-lite filed the issue for such a step. It
// goes by the store, as anyone can write the marker into an issue.
func (s *Store) afterMergeStep(repo string, issue int) bool {
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM follow_ups WHERE repo = ? AND issue = ? AND fp LIKE ? || '%'`,
		strings.ToLower(repo), issue, afterMergeFP).Scan(&n); err != nil {
		log.Printf("%s: is it a step after a merge? %v", beadID(repo, issue), err)
	}
	return n > 0
}

var mentionRE = regexp.MustCompile(`(^|[^\w])@(\w)`)

// reporters names who reported step, for example "the worker and the reviewer".
func (b *Bead) reporters(step string) string {
	var out []string
	for _, r := range [][2]string{{byTriage, "triage"}, {byWorker, "the worker"}, {byReviewer, "the reviewer"}} {
		if slices.ContainsFunc(b.ownerSteps(), func(d declaredStep) bool { return d.By == r[0] && strings.EqualFold(d.Step, step) }) {
			out = append(out, r[1])
		}
	}
	return strings.Join(out, " and ")
}

// stepFollowUps are the issues to file for the steps still open when b's PR
// merged. A step that the decider ruled an operator's goes to an operator. Any
// other that the default branch needs goes straight to the owner; so does every
// other step when there is no decider. The rest goes to the decider
// first, without a mention or a park label: both intake labels together make it
// rule before a worker starts (sendTriageDecision).
func (g *Governor) stepFollowUps(b *Bead) []FollowUp {
	ds := b.ownerSteps()
	urgent := func(d declaredStep) bool {
		return !g.deciderOn() || slices.ContainsFunc(ds, func(o declaredStep) bool { return o.holds() && strings.EqualFold(o.Step, d.Step) })
	}
	operators := func(d declaredStep) bool {
		same := func(o declaredStep) bool { return strings.EqualFold(o.Step, d.Step) }
		return slices.ContainsFunc(ds, func(o declaredStep) bool { return same(o) && o.holds() && o.Operator }) &&
			!slices.ContainsFunc(ds, func(o declaredStep) bool { return same(o) && o.Asked })
	}
	var out []FollowUp
	if step := b.openSteps(operators); step != "" {
		step = mentionRE.ReplaceAllString(step, "$1@\u200b$2")
		out = append(out, FollowUp{Repo: b.Repo, Title: "Operator step: " + trunc(firstLine(step), 120),
			Body:        fmt.Sprintf("PR #%d merged and leaves a step that the decider ruled an operator's:\n\n%s\n\nThe default branch may not work until it is done. Close this issue when it is done.", b.PR, step),
			Fingerprint: fmt.Sprintf("%s-%d-operator-step-%d", b.Repo, b.Issue, b.PR), labels: []string{g.cfg.Labels.Operator}})
	}
	if step := b.openSteps(func(d declaredStep) bool { return urgent(d) && !operators(d) }); step != "" {
		works := "The default branch works without it."
		if b.openSteps(func(d declaredStep) bool { return d.holds() && !operators(d) }) != "" {
			works = "The default branch may not work until it is done."
		}
		body := fmt.Sprintf("PR #%d merged and leaves a step that only the owner can do:\n\n%s\n\n%s Close this issue when it is done.", b.PR, step, works)
		if m := g.cfg.Governor.Maintainer; m != "" {
			body = fmt.Sprintf("@%s 🙋 ", m) + body
		}
		out = append(out, FollowUp{Repo: b.Repo, Title: "Owner step: " + trunc(firstLine(step), 120), Body: body,
			Fingerprint: fmt.Sprintf("%s-%d-owner-step-%d", b.Repo, b.Issue, b.PR), labels: []string{g.cfg.Labels.NeedsHuman}})
	}
	var parts []string
	title := ""
	for _, step := range b.openStepList(func(d declaredStep) bool { return !urgent(d) && !operators(d) }) {
		text := mentionRE.ReplaceAllString(step, "$1@\u200b$2")
		if title == "" {
			title = fmt.Sprintf("Step after PR #%d: %s", b.PR, trunc(firstLine(text), 120))
		}
		parts = append(parts, fmt.Sprintf("Reported by %s:\n\n%s", b.reporters(step), text))
	}
	if len(parts) > 0 {
		out = append(out, FollowUp{Repo: b.Repo, Title: title, Actionable: true, labels: []string{g.cfg.Intake.Decision},
			Body: fmt.Sprintf("PR #%d merged and leaves a step that the change did not do itself. The default branch works without it. "+
				"hive-lite's decider rules first on who does it: an agent, an operator or the owner.\n\n%s\n\nClose this issue when it is done.", b.PR, strings.Join(parts, "\n\n")),
			Fingerprint: fmt.Sprintf("%s%s-%d-%d", afterMergeFP, b.Repo, b.Issue, b.PR)})
	}
	return out
}

// fileOwnerSteps files the steps still open when their PR merged, whoever
// merged it: at most one issue per PR for the owner and one for the decider. A
// step the owner has answered for since he was asked goes to the decider with
// that answer instead (ruleOnAnswer). A failure is tried again on the next tick,
// and the item starts nothing new before that (step).
func (g *Governor) fileOwnerSteps(ctx context.Context) {
	for _, repo := range g.cfg.Forge.Repos {
		merged, err := g.store.Beads("repo = ? AND stage = ? AND owner_steps != ''", repo, StMerged)
		if err != nil {
			log.Printf("%s: owner steps: %v", repo, err)
			continue
		}
		for _, b := range merged {
			if g.running(b.ID) || g.ruleOnAnswer(ctx, b) {
				continue
			}
			if err := g.fileSteps(ctx, b, ""); err != nil {
				log.Printf("%s: filing the steps left by PR #%d: %v", b.ID, b.PR, err)
				continue
			}
			// The decider had the answer and never ruled: the step is with
			// its new issue now, so this one asks no more.
			if strings.HasPrefix(b.DecideWhy, mergedStepWhy) {
				is, err := g.forge.GetIssue(ctx, b.Repo, b.Issue)
				if err == nil && hasLabel(is.Labels, g.cfg.Labels.Hold) {
					continue // its labels are left alone until the hold is gone
				}
				if err == nil {
					err = g.endStepWait(ctx, "", b, is)
				}
				if err != nil {
					log.Printf("%s: end the wait for the step of PR #%d: %v", b.ID, b.PR, err)
					continue
				}
			}
			b.OwnerSteps = ""
			if err := g.store.Save(b); err != nil {
				log.Printf("%s: save: %v", b.ID, err)
			}
		}
	}
}

// fileSteps files the steps on b's record, which it leaves as it is. suffix
// tells the issues apart from others filed for the same PR.
func (g *Governor) fileSteps(ctx context.Context, b *Bead, suffix string) error {
	fus := g.stepFollowUps(b)
	for i := range fus {
		fus[i].Fingerprint += suffix
	}
	filed, err := g.fileFollowUps(ctx, b, &Decision{FollowUps: fus})
	if err != nil {
		return err
	}
	for _, f := range filed {
		log.Printf("%s: filed a step left by PR #%d as #%d", b.ID, b.PR, f.Number)
	}
	// Triage's are done or filed now: the issue's next PR starts without them.
	return g.store.clearTriageSteps(b)
}

// ruleOnAnswer gives the decider the owner's comment on a step he was asked for,
// when the PR merged before anyone ruled on it: a merge alone does not show that
// the step is done, and his comment may. It reports whether b's steps must not
// be filed now. A decider that fails maxDeciderRejections times leaves them to
// be filed, and so does one that has not ruled within mergedStepWait, for want
// of a slot, of budget or of an agent. A hold does not count towards that wait.
func (g *Governor) ruleOnAnswer(ctx context.Context, b *Bead) bool {
	asked := func(d declaredStep) bool { return d.State == stepAsked || d.State == stepAnswered }
	step := b.openSteps(asked)
	m := g.store.CommentMark(b.Repo, b.Issue, escalationMarker)
	handed := strings.HasPrefix(b.DecideWhy, mergedStepWhy)
	if step == "" || m.At == 0 || !g.deciderOn() || handed && b.Retries >= maxDeciderRejections {
		return false
	}
	if handed && time.Now().Unix() < b.BackoffUntil {
		return true
	}
	wait := g.store.CommentMark(b.Repo, b.Issue, mergedStepMark)
	if wait.ID != int64(b.PR) || wait.At == 0 {
		wait = CommentMark{ID: int64(b.PR), At: time.Now().Unix()}
		g.store.SetCommentMark(b.Repo, b.Issue, mergedStepMark, wait)
	}
	late := time.Since(time.Unix(wait.At, 0)) >= mergedStepWait
	cs, err := g.forge.IssueComments(ctx, b.Repo, b.Issue)
	if err != nil {
		log.Printf("%s: owner steps: %v", b.ID, err)
		return !late
	}
	var answer *Comment
	for i := len(cs) - 1; i >= 0 && answer == nil; i-- {
		if c := cs[i]; c.CreatedAt.Unix() >= m.At && g.answersStep(c.User.Login) && personsWord(c) {
			answer = &c
		}
	}
	if answer == nil {
		return false
	}
	is, err := g.forge.GetIssue(ctx, b.Repo, b.Issue)
	if err != nil {
		log.Printf("%s: owner steps: %v", b.ID, err)
		return !late
	}
	// The steps he was not asked for are filed now; the ruling is not about them.
	given := map[string]bool{}
	for _, s := range b.openStepList(asked) {
		given[strings.ToLower(s)] = true
	}
	rest, keep := *b, b.ownerSteps()
	rest.setOwnerSteps(slices.DeleteFunc(b.ownerSteps(), func(d declaredStep) bool { return given[strings.ToLower(d.Step)] }))
	if rest.OwnerSteps != "" {
		if err := g.fileSteps(ctx, &rest, "-unasked"); err != nil {
			log.Printf("%s: filing the steps left by PR #%d: %v", b.ID, b.PR, err)
			return true
		}
		b.setOwnerSteps(slices.DeleteFunc(keep, func(d declaredStep) bool { return !given[strings.ToLower(d.Step)] }))
	}
	// No agent acts on a held issue: the answer is ruled on once the label is gone.
	if hasLabel(is.Labels, g.cfg.Labels.Hold) {
		g.store.SetCommentMark(b.Repo, b.Issue, mergedStepMark, CommentMark{})
		if err := g.store.Save(b); err != nil {
			log.Printf("%s: save: %v", b.ID, err)
		}
		return true
	}
	if !handed {
		b.Retries, b.Decisions, b.BackoffUntil = 0, 0, 0
	}
	b.DecideWhy = fmt.Sprintf(mergedStepWhy+" (%s, issuecomment-%d). PR #%d waited for this owner step: %s\n"+
		"The PR is merged, so rule ESCALATE, CLOSE_ISSUE or DIRECT: nothing else is carried out. When the step, or part of it, is still left, "+
		"or the answer does not say that it is done, ESCALATE and name only what is left in the rationale: hive-lite files that as a new issue. "+
		"When none of it is left, CLOSE_ISSUE if the issue is done, or DIRECT the work that remains. Rule on that answer:\n%s",
		answer.User.Login, answer.ID, b.PR, inUntrusted(trunc(step, 800)), trunc(answer.Body, 3000))
	if err := g.store.Save(b); err != nil {
		log.Printf("%s: save: %v", b.ID, err)
		return true
	}
	if late {
		log.Printf("%s: no ruling on the answer to a merged step within %s: filing the step", b.ID, mergedStepWait)
		return false
	}
	if !g.overBudget() {
		g.dispatch(ctx, candidate{bead: b, issue: is, role: "decider"})
	}
	return true
}

// applyMergedStep carries out a ruling on the owner's answer for a step whose PR
// merged: only what is still left is filed. The steps stay on record until all
// of it has worked, so a failure is ruled on again or filed by fileOwnerSteps.
// The item stays merged, and goes on as any merged one does. base is the one a
// DIRECT names, checked; "" is the default branch.
func (g *Governor) applyMergedStep(ctx context.Context, b *Bead, d *Decision, base string) error {
	if d.Decision != "ESCALATE" && d.Decision != "CLOSE_ISSUE" && d.Decision != "DIRECT" {
		return fmt.Errorf("%s refused: PR #%d is merged, so only ESCALATE, CLOSE_ISSUE or DIRECT apply", d.Decision, b.PR)
	}
	// The decider may have run for long: read the issue again.
	is, err := g.forge.GetIssue(ctx, b.Repo, b.Issue)
	if err != nil {
		return err
	}
	if hasLabel(is.Labels, g.cfg.Labels.Hold) {
		return nil
	}
	if d.Decision == "CLOSE_ISSUE" && is.State != "closed" {
		if err := g.refuseTrackerClose(ctx, b.Repo, is, d,
			"when another open issue covers the cause, ESCALATE and name what is left in the rationale"); err != nil {
			return err
		}
	}
	// A PR into another branch closes its issue only here, and the work a
	// DIRECT names must not go with it unseen. While closes are paused the
	// issue stays open for now, but closes later without another ruling.
	closes := false
	if d.Decision == "DIRECT" {
		b.unjudge() // it overrules the worker
		if d.KeepOpen && is.State != "closed" {
			if err := g.forge.KeepIssueOpen(ctx, d.RunID, b.Repo, b.PR, b.Issue); err != nil {
				return err
			}
		}
		err := g.closeAfterMerge(ctx, b)
		if err != nil && !errors.Is(err, errPaused) {
			return err
		}
		closes = errors.Is(err, errPaused)
		if is, err = g.forge.GetIssue(ctx, b.Repo, b.Issue); err != nil {
			return err
		}
		closes = closes || is.State == "closed"
		if d.Base != "" {
			if err := g.store.SetBase(b.ID, base); err != nil {
				return err
			}
		}
	}
	paused := d.Decision == "CLOSE_ISSUE" && g.store.Paused("close")
	followUps := slices.Clone(d.FollowUps)
	// quoted keeps the ruling's text from mentioning people or forging markers.
	quoted := func(text string) string { return inert(inUntrusted(text)) }
	switch {
	case d.Decision == "ESCALATE":
		label, mention := g.cfg.Labels.NeedsHuman, ""
		if d.who() == whoOperator {
			label = g.cfg.Labels.Operator
		} else if m := g.cfg.Governor.Maintainer; m != "" {
			mention = fmt.Sprintf("@%s 🙋 ", m)
		}
		post := ""
		if d.Post != nil && d.who() == whoOwner {
			post = "\n\n" + renderPost(d.Post, false) // nothing checks the new issue
		}
		followUps = append(followUps, FollowUp{Repo: b.Repo, Title: fmt.Sprintf("Step left after PR #%d: %s", b.PR, trunc(firstLine(quoted(d.Rationale)), 120)),
			Body:        fmt.Sprintf("%sPR #%d merged, and this is still left of its step:\n\n%s%s\n\nClose this issue when it is done.", mention, b.PR, quoted(d.Rationale), post),
			Fingerprint: fmt.Sprintf("%s-%d-step-left-%d", b.Repo, b.Issue, b.PR), labels: []string{label}})
	}
	// A closed item's findings are filed by nothing later (fileMergedFindings).
	closing := d.Decision == "CLOSE_ISSUE" && !paused && is.State != "closed"
	if closing {
		b.keepMergedFindings()
		if b.MergedFindings != "" && !b.judged() {
			followUps = append(followUps, closingFindings(b))
		}
	}
	// A pause stops closes, not the follow-ups: no later ruling would file them.
	filed, err := g.fileFollowUps(ctx, b, &Decision{RunID: d.RunID, Agent: d.Agent, FollowUps: followUps})
	if err != nil {
		return err
	}
	if closes {
		left, err := g.fileWorkLeft(ctx, b, d, base, quoted(d.Direction))
		if err != nil {
			return err
		}
		filed = append(filed, left...)
	}
	stage := b.Stage
	if closing {
		reason := d.CloseReason
		if reason != "completed" {
			reason = "not_planned"
		}
		if err := g.forge.CloseIssue(ctx, d.RunID, b.Repo, b.Issue, reason); err != nil {
			return err
		}
		stage = StClosed
		b.MergedFindings, b.UnpushedFix = "", "" // filed above
	}
	pr := b.PR
	if err := g.endStepWait(ctx, d.RunID, b, is); err != nil {
		return err
	}
	b.Stage = stage
	b.Decisions++
	what := map[string]string{"ESCALATE": "a part of it is left", "CLOSE_ISSUE": "none of it is left, close", "DIRECT": "none of it is left, and there is more work"}[d.Decision]
	if paused {
		what = "none of it is left (closes are paused)"
	}
	body := fmt.Sprintf("🐝 **hive-lite ruled on the answer about the step of PR #%d: %s.** %s", pr, what, d.Rationale)
	if ev := formatEvidence(d.Evidence); ev != "" {
		body += "\n\n" + ev
	}
	if d.Decision == "DIRECT" {
		if d.Base != "" {
			body += "\n\nBase branch: `" + d.Base + "`"
		}
		body += "\n\n<details><summary>the work that remains</summary>\n\n" + quoted(d.Direction) + "\n</details>"
	}
	body += formatFollowUps(filed)
	_ = g.forge.Comment(ctx, d.RunID, b.Repo, b.Issue, body)
	g.store.SetRunPosted(d.RunID, body)
	return nil
}

// fileWorkLeft files the work a DIRECT names when b's issue closes with the
// merge of its PR. The new item gets the branch the work belongs on: the one
// the ruling names (base), else b's, else the one the PR merged into.
func (g *Governor) fileWorkLeft(ctx context.Context, b *Bead, d *Decision, base, direction string) ([]filedFollowUp, error) {
	if d.Base == "" {
		var err error
		if base, err = g.store.Base(b.ID); err != nil {
			return nil, err
		}
		if base == "" {
			p, err := g.forge.GetPR(ctx, b.Repo, b.PR)
			if err != nil && !isNotFound(err) {
				return nil, err
			}
			// A branch that is gone, or one of hive-lite's own, leaves the default.
			if err == nil {
				if base, err = g.forge.checkBase(ctx, b.Repo, p.Base.Ref); err != nil && !errors.Is(err, errBase) {
					return nil, err
				}
			}
		}
	}
	body := fmt.Sprintf("PR #%d merged, which closes #%d, and this work is left:\n\n%s", b.PR, b.Issue, direction)
	if base != "" {
		body += "\n\nIt belongs on " + showBranch(base) + "."
	}
	filed, err := g.fileFollowUps(ctx, b, &Decision{RunID: d.RunID, Agent: d.Agent, FollowUps: []FollowUp{{
		Repo: b.Repo, Actionable: true, Title: fmt.Sprintf("Work left after PR #%d of #%d", b.PR, b.Issue),
		Body: body, Fingerprint: fmt.Sprintf("%s-%d-work-left-%d", b.Repo, b.Issue, b.PR)}}})
	if err != nil || base == "" {
		return filed, err
	}
	for _, f := range filed {
		if err := g.store.SetBase(beadID(f.Repo, f.Number), base); err != nil {
			return nil, err
		}
	}
	return filed, nil
}

// endStepWait takes b, whose PR merged, off the owner's queue once its steps
// are dealt with.
func (g *Governor) endStepWait(ctx context.Context, runID string, b *Bead, is *Issue) error {
	if err := g.unlabel(ctx, runID, b, is); err != nil {
		return err
	}
	if err := g.store.clearTriageSteps(b); err != nil {
		return err
	}
	g.queue(ctx, b, "", false)
	g.store.SetCommentMark(b.Repo, b.Issue, escalationMarker, CommentMark{})
	g.store.SetCommentMark(b.Repo, b.Issue, operatorRetryMark, CommentMark{})
	b.OwnerSteps, b.DecideWhy, b.Escalated, b.DoneProbe, b.LastError, b.Retries, b.BackoffUntil = "", "", false, "", "", 0, 0
	return nil
}

// saveOwnerSteps stores only the steps of b, whose other fields a run may still
// be changing.
func (s *Store) saveOwnerSteps(b *Bead) error {
	_, err := s.db.Exec(`UPDATE beads SET owner_steps = ? WHERE id = ?`, b.OwnerSteps, b.ID)
	return err
}

// clearLastError empties a bead's last error if it is still was.
func (s *Store) clearLastError(id, was string) error {
	_, err := s.db.Exec(`UPDATE beads SET last_error = '' WHERE id = ? AND last_error = ?`, id, was)
	return err
}

// ---- what triage found ----

// triageStep is the owner step triage has on record for an issue, or nil.
func (s *Store) triageStep(id string) (*ownerStep, error) {
	var j string
	err := s.db.QueryRow(`SELECT owner_step FROM triage WHERE id = ?`, id).Scan(&j)
	if errors.Is(err, sql.ErrNoRows) || err == nil && j == "" {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var st ownerStep
	return &st, json.Unmarshal([]byte(j), &st)
}

// setTriageStep records what triage reported for a judged issue. As for a PR,
// no report (nil) keeps the step on record and an empty one withdraws it.
func (s *Store) setTriageStep(id string, step *ownerStep) error {
	if step == nil {
		return nil
	}
	j := ""
	if n := cleanStep(step.Step); n != "" {
		raw, _ := json.Marshal(ownerStep{Step: n, MainWorks: step.MainWorks})
		j = string(raw)
	}
	_, err := s.db.Exec(`UPDATE triage SET owner_step = ? WHERE id = ?`, j, id)
	return err
}

// syncTriageSteps puts on the record of b's PR what triage found for its issue
// and for the others in its bundle, and takes off what no longer applies. The
// triage row is the source, so a step outlives a PR closed without a merge.
func (s *Store) syncTriageSteps(b *Bead) error {
	comps, err := s.companions(b.ID)
	if err != nil {
		return err
	}
	found := map[string]*ownerStep{}
	ids := []string{b.ID}
	for _, c := range comps {
		ids = append(ids, c.ID)
	}
	for _, id := range ids {
		if found[id], err = s.triageStep(id); err != nil {
			return err
		}
	}
	var keep []declaredStep
	for _, d := range b.ownerSteps() {
		if d.By != byTriage || d.State == stepSettled || found[d.Voice] != nil {
			keep = append(keep, d)
		}
	}
	b.setOwnerSteps(keep)
	for _, id := range ids {
		b.declareStep(byTriage, id, "", found[id])
	}
	return nil
}

// clearTriageSteps forgets the steps from triage that b's merged PR carried.
func (s *Store) clearTriageSteps(b *Bead) error {
	for _, d := range b.ownerSteps() {
		if d.By == byTriage {
			if err := s.setTriageStep(d.Voice, &ownerStep{}); err != nil {
				return err
			}
		}
	}
	return nil
}
