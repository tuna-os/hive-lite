package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"
)

const (
	closedPRWhy    = "PR closed without merge"
	advisoryPosted = "advisory proposal posted"
)

const (
	evidenceRejectMark   = "decider: evidence rejected ("
	waitRejectMark       = "decider: wait rejected ("
	runRefRejectMark     = "decider: RUN ref rejected ("
	maxDeciderRejections = 3
)

func evidenceRejections(lastErr string) int {
	var n int
	if _, err := fmt.Sscanf(lastErr, evidenceRejectMark+"%d):", &n); err != nil {
		return 0
	}
	return n
}

func evidenceRejected(err error) bool {
	if errors.Is(err, errInfra) {
		return false
	}
	if errors.Is(err, errRerunRefused) {
		return true
	}
	m := err.Error()
	return strings.Contains(m, directRefused) || strings.Contains(m, directRefusedOnIssue) || strings.Contains(m, errProofLine.Error()+": ") || strings.Contains(m, errInputs.Error()+": ") || strings.Contains(m, errBase.Error()+": ") || strings.Contains(m, noRunToWait) || strings.Contains(m, "evidence does not check out: ") || strings.Contains(m, "the ruling cites no evidence")
}

var errTrackerClose = errors.New("CLOSE_ISSUE refused: this issue tracks a failing check, and closing it releases the items that wait for it")

// refuseTrackerClose is triage's rule for a CLOSE_ISSUE ruling: closing a
// tracker says its cause is gone. instead is what the decider can rule.
func (g *Governor) refuseTrackerClose(ctx context.Context, repo string, is *Issue, d *Decision, instead string) error {
	if d.CloseReason == "completed" {
		return nil
	}
	own, err := g.forge.isTracker(ctx, repo, is, mainBreakageIssueMarker)
	if err != nil || !own {
		return err
	}
	return fmt.Errorf(`%w. Rule close_reason "completed" only when the check passes again; %s`, errTrackerClose, instead)
}

func waitRejected(err error) bool {
	return !errors.Is(err, errInfra) && strings.Contains(err.Error(), "wait refused: ")
}

func waitRejections(lastErr string) int {
	var n int
	if _, err := fmt.Sscanf(lastErr, waitRejectMark+"%d):", &n); err != nil {
		return 0
	}
	return n
}

func runRefRejections(lastErr string) int {
	var n int
	if _, err := fmt.Sscanf(lastErr, runRefRejectMark+"%d):", &n); err != nil {
		return 0
	}
	return n
}

func deciderRejections(lastErr string) int {
	return max(evidenceRejections(lastErr), waitRejections(lastErr), runRefRejections(lastErr))
}

func runRefRejected(err error) bool {
	return errors.Is(err, errRunRefRejected) && !errors.Is(err, errInfra)
}

func (g *Governor) deciderOn() bool {
	return g.cfg.mode() != "advisory" && len(g.cfg.Roles.Decider) > 0
}

func decidable(b *Bead) bool {
	return b.LastError != closedPRWhy && b.LastError != advisoryPosted && b.LastError != parkedByLabel && !unlistedPark(b)
}

func (g *Governor) park(ctx context.Context, b *Bead, is *Issue, pr *PRState, why string) (candidate, bool) {
	if g.splitBundle(ctx, b, why) {
		return candidate{}, false
	}
	if !g.deciderOn() || b.Decisions >= g.cfg.Governor.MaxDecisions {
		if g.deciderOn() {
			why = fmt.Sprintf("%s (after %d rulings by the decider)", why, b.Decisions)
		}
		g.escalate(ctx, b, why)
		return candidate{}, false
	}
	b.Stage, b.DecideWhy, b.LastError = StNeedsHuman, why, why
	return candidate{bead: b, issue: is, pr: pr, role: "decider"}, true
}

const heldReason = "approved: waits for a person to remove the hold label"

func (g *Governor) applyDecision(ctx context.Context, b *Bead, is *Issue, pr *PRState, d *Decision) error {
	if why := checkFollowUps(g.cfg, d); why != "" {
		return errors.New("follow_ups refused: " + why)
	}
	if why := checkPost(d); why != "" {
		return errors.New("post refused: " + why)
	}
	base, err := g.forge.checkRulingBase(ctx, b, pr, d)
	if err != nil {
		return err
	}
	if d.Decision == "DIRECT" {
		d.Direction += d.InputFiles.sources()
	}
	if strings.HasPrefix(b.DecideWhy, mergedStepWhy) {
		return g.applyMergedStep(ctx, b, d, base)
	}
	if d.Decision == "CLOSE_ISSUE" && is != nil {
		if err := g.refuseTrackerClose(ctx, b.Repo, is, d,
			`when another open issue covers the cause, rule WAIT_UNTIL with it in "waits_on"`); err != nil {
			return err
		}
	}
	var (
		ci       CI
		touched  bool
		quorum   bool
		filed    []filedFollowUp
		blockers []blocker
		closeNow = d.Decision != "CLOSE_ISSUE" || !g.store.Paused("close")
	)
	if d.Decision == "MERGE" {
		if pr == nil {
			return errors.New("MERGE without an open PR")
		}
		var err error
		ci, err = g.forge.CIState(ctx, b.Repo, pr.Base.Ref, pr.Head.SHA)
		if err != nil {
			return err
		}
		// The decider may have run for long: read the labels again, as one can ask for the proof.
		now, err := g.forge.GetPR(ctx, b.Repo, pr.Number)
		if err != nil {
			return err
		}
		// The ruling is about pr: an older PR of the item may have merged, and
		// its verdict is not pr's.
		if pr.Number != b.PR {
			if err := leavePR(ctx, g.forge, b, pr.Number); err != nil {
				return err
			}
			b.clearVerdict()
			b.PR, b.HeadSHA = pr.Number, pr.Head.SHA
		}
		// A person may have merged meanwhile. A ruling made without knowing that
		// approves nothing: the item goes on as a merged one.
		merged, err := keepIfMerged(ctx, g.forge, b)
		if err != nil {
			return err
		}
		if merged || now.Merged {
			b.mergedHead(now)
			b.keepMergedFindings()
			// The rest of the ruling still holds.
			if _, err := g.fileFollowUps(ctx, b, d); err != nil {
				return err
			}
			if d.KeepOpen {
				if err := g.forge.KeepIssueOpen(ctx, d.RunID, b.Repo, pr.Number, b.Issue); err != nil {
					log.Printf("%s: keep issue open: %v", b.ID, err)
				}
			}
			b.moveSteps(stepAnswered, stepSettled)
			b.DecideWhy, b.Direction, b.DirectionPending = "", "", false
			if b.Escalated || (is != nil && g.cfg.parkedFor(is.Labels)) {
				if err := g.unlabel(ctx, d.RunID, b, is); err != nil {
					return err
				}
				g.queue(ctx, b, "", false)
				b.Escalated = false
			}
			// Left parked without a reason, it would be ruled on again at once.
			// Where the owner steps cannot be read, reconcile tries again.
			b.PR, b.Stage, b.WaitUntil, b.WaitThen = pr.Number, StPROpen, 0, ""
			if g.stepsBeforeMerged(b) {
				b.Stage = StMerged
			}
			b.resetConflicts()
			log.Printf("%s: PR #%d merged while the decider ran: its MERGE ruling is dropped", b.ID, pr.Number)
			return nil
		}
		if proof := g.missingProof(b.Repo, now.Labels, ci); proof != "" {
			return fmt.Errorf("%s %q has not passed at %s (CI: %s)", proofRefused, proof, short(pr.Head.SHA), ci.State)
		}
		if ci.State == "failure" {
			return errors.New("MERGE refused: CI is failing")
		}
		gs, err := g.roles.gate(ctx, b.Repo, pr)
		if err != nil {
			return err
		}
		touched, quorum = gs.touched, gs.quorum(g.cfg.quorumN())
		if gs.hit != "" && !quorum {
			return fmt.Errorf("MERGE refused: PR #%d changes the guarded path %s; a person merges it: %w", pr.Number, gs.hit, errGuarded)
		}
		if len(gs.findings) > 0 && !quorum {
			return errors.New("MERGE refused: workflow safety check: " + strings.Join(gs.findings, "; "))
		}
	}
	if d.Decision == "WAIT_UNTIL" {
		var err error
		if blockers, err = g.admitBlockers(ctx, b, d); err != nil {
			return err
		}
	}
	if d.Decision == "DIRECT" {
		b.unjudge() // it overrules the worker
	}
	merged := false
	if d.Decision == "CLOSE_ISSUE" {
		// A person may have merged while the decider ran.
		var err error
		if merged, err = keepIfMerged(ctx, g.forge, b); err != nil {
			return err
		}
	}
	if closeNow && d.Decision == "CLOSE_ISSUE" && b.MergedFindings != "" && !b.judged() {
		f := closingFindings(b)
		if b.PR != 0 && !merged {
			f.fix = "" // it is of an unmerged PR, which goes with the issue
		}
		d.FollowUps = append(d.FollowUps, f)
	}
	// An escalation is about the held steps while their PR is ready: else it may
	// name another obstacle, and the steps stay with the decider. An operator who
	// has them already keeps them. An item that is with the operators is taken
	// off them first when the owner must act, or when an operator has it for
	// another reason and is now to be told the step.
	aboutStep := false
	if d.Decision == "ESCALATE" {
		onOperator := b.Escalated && is != nil && hasLabel(is.Labels, g.cfg.Labels.Operator)
		forStep := onOperator && g.parkedForStep(b)
		if pr != nil && b.stepsToRule() != "" {
			aboutStep = forStep && d.who() == whoOperator
			if !aboutStep && b.Verdict == "APPROVE" && b.ReviewSHA == pr.Head.SHA {
				now, err := g.forge.CIState(ctx, b.Repo, pr.Base.Ref, pr.Head.SHA)
				if err != nil {
					return err
				}
				aboutStep = now.State == "success"
			}
		}
		// A new ruling on a standing park may name the other person.
		again := b.Escalated && is != nil && ruledAgain(b.DecideWhy)
		// One that names nobody leaves it with who has it.
		if again && onOperator && !forStep && !aboutStep && d.Who == "" {
			d.Who = whoOperator
		}
		toOwner := d.who() == whoOwner && (forStep || (aboutStep || again) && onOperator)
		toOperator := d.who() == whoOperator && aboutStep && onOperator && !forStep
		if toOwner || toOperator {
			if err := g.handToOwner(ctx, b); err != nil {
				return err
			}
		} else if again && d.who() == whoOperator && hasLabel(is.Labels, g.cfg.Labels.NeedsHuman) {
			if err := g.handToOperator(ctx, b); err != nil {
				return err
			}
		}
	}
	if closeNow {
		var err error
		if filed, err = g.fileFollowUps(ctx, b, d); err != nil {
			return err
		}
	}
	if (b.DecideWhy == triageDecision || b.DecideWhy == afterMergeWhy) && d.Decision != "ESCALATE" {
		_ = g.forge.RemoveLabel(ctx, d.RunID, b.Repo, b.Issue, g.cfg.Intake.Decision)
	}
	if b.Decisions == 0 && b.ExtraRuling == extraDirected {
		b.ExtraRuling = ""
	}
	b.Decisions++
	switch d.Decision {
	case "MERGE":
		b.moveSteps(stepAnswered, stepSettled)
		b.dismissSteps(pr.Head.SHA)
	case "DIRECT":
		// The change is about to differ: its steps are ruled on afresh.
		b.moveSteps(stepAnswered, "")
		b.moveSteps(stepRuling, "")
	}
	rejectedBefore := b.LastError
	if strings.HasPrefix(b.DecideWhy, alreadyDoneWhy) && d.Decision != "DIRECT" && d.Decision != "RUN" && d.Decision != "WAIT_UNTIL" {
		b.Decisions--
	}
	if evidenceRejections(b.LastError) > 0 {
		b.LastError = ""
	}
	what := map[string]string{
		"DIRECT":      "go ahead, as directed",
		"MERGE":       "merge",
		"CLOSE_ISSUE": "close",
		"RUN":         "run CI and rule on the result",
		"WAIT_UNTIL":  "wait until " + waitDate(d.Until),
		"ESCALATE":    "a person is needed",
	}[d.Decision]
	body := fmt.Sprintf("🐝 **hive-lite ruled, on the maintainer's behalf: %s.** %s", what, d.Rationale)
	if ev := formatEvidence(d.Evidence); ev != "" {
		body += "\n\n" + ev
	}
	if d.Decision == "DIRECT" {
		if d.Base != "" {
			body += "\n\nBase branch: `" + d.Base + "`"
		}
		body += "\n\n<details><summary>direction to the worker</summary>\n\n" + d.Direction + "\n</details>"
	}
	if d.Decision == "WAIT_UNTIL" {
		body += "\n\n<details><summary>what to check on " + waitDate(d.Until) + "</summary>\n\n" + strings.TrimSpace(d.Then) + "\n</details>"
		body += formatBlockers(blockers)
	}
	if d.Decision == "RUN" && d.Run != nil {
		how := "waits for the next run of"
		if d.Run.Dispatch {
			how = "dispatches"
		}
		in, _ := json.Marshal(d.Run.Inputs)
		body += fmt.Sprintf("\n\nhive-lite %s `%s` on `%s`", how, d.Run.Workflow, d.Run.Ref)
		if len(d.Run.Inputs) > 0 {
			body += fmt.Sprintf(" with inputs `%s`", in)
		}
		body += "."
	}
	body += formatFollowUps(filed)
	if d.Decision == "WAIT_UNTIL" {
		body += fmt.Sprintf("\n\n<sub>decider `%s` · uses no ruling</sub>", d.Agent)
	} else {
		body += fmt.Sprintf("\n\n<sub>decider `%s` · ruling %d of %d</sub>", d.Agent, b.Decisions, g.cfg.Governor.MaxDecisions)
	}
	// These leave the item parked until the ruling, unlike an answer or a probe.
	watched := strings.HasPrefix(b.DecideWhy, followUpClosedWhy) || strings.HasPrefix(b.DecideWhy, textChangedWhy) ||
		strings.HasPrefix(b.DecideWhy, oldPostWhy)
	statusBody := ""
	defer func() {
		g.store.SetRunPosted(d.RunID, body)
		if statusBody != "" {
			g.status(ctx, d.RunID, b, strings.Replace(statusBody, d.Rationale, sentences(d.Rationale, 2), 1), "")
		}
	}()
	unpark := func() {
		if b.Escalated || (is != nil && g.cfg.parkedFor(is.Labels)) {
			if err := g.unlabel(ctx, d.RunID, b, is); err == nil {
				b.Escalated = false
				if watched {
					g.queue(ctx, b, "", false)
				}
			}
		}
	}
	if d.KeepOpen && pr != nil && d.Decision != "CLOSE_ISSUE" && d.Decision != "ESCALATE" {
		if err := g.forge.KeepIssueOpen(ctx, d.RunID, b.Repo, pr.Number, b.Issue); err != nil {
			log.Printf("%s: keep issue open: %v", b.ID, err)
		}
	}
	switch d.Decision {
	case "MERGE":
		baseMerged := strings.HasPrefix(b.LastError, errBaseMerged)
		b.Direction, b.DirectionPending, b.BackoffUntil, b.RefusedChange = "", false, 0, ""
		if !baseMerged {
			b.Retries = 0
		}
		// A push that no tick saw: the approval below is of this head.
		b.newHead(pr.Head.SHA)
		if quorum {
			b.recordMerge(pr.Number, d.Rationale, filed)
			n := g.cfg.quorumN()
			if !quorumMet(g.store, b, pr.Head.SHA, n) {
				b.Stage, b.DecideWhy = StPROpen, ""
				b.reviewAgain()
				statusBody = body + fmt.Sprintf("\n\nIt changes a guarded path or a workflow, so it merges once %d independent reviews approve this head and the decider rules MERGE again.", n)
				unpark()
				log.Printf("%s: decider MERGE of a guarded PR: to its review quorum first", b.ID)
				return nil
			}
			if err := g.store.AddApproval(b.ID, pr.Head.SHA, deciderAgent, ""); err != nil {
				return err
			}
			statusBody = body
			unpark()
			b.Verdict, b.ReviewSHA, b.DecideWhy = "APPROVE", pr.Head.SHA, ""
			if pr.Draft && b.openSteps(declaredStep.holds) == "" {
				return g.readyOwnDraft(ctx, d, b, pr)
			}
			if ci.State != "success" {
				b.Stage = StPROpen
				return nil
			}
			if g.holdForOwner(ctx, b) {
				return nil
			}
			if hasHold(g.cfg, pr.Labels) {
				b.Stage, b.LastError = StMergeReady, heldReason
				return nil
			}
			if g.store.Paused("merge") {
				b.Stage, b.LastError = StMergeReady, "merges are paused"
				return nil
			}
			if err := g.merge(ctx, b, pr.Number, pr.Head.SHA); errors.Is(err, errQueued) {
				b.Stage, b.LastError = StMergeReady, queuedMark(pr.Head.SHA)
			} else if errors.Is(err, errConflict) {
				if g.conflictCapped(ctx, b, pr.Head.SHA) {
					return nil
				}
				b.Stage = StPROpen
				g.markConflict(b, pr.Head.SHA)
			} else if owners, ok := codeOwnerRefusal(err); ok {
				g.parkForCodeOwner(ctx, b, pr, owners, err)
			} else if err != nil {
				b.Stage = StPROpen
				return fmt.Errorf("merge: %w", err)
			} else {
				b.Stage = StMerged
				b.resetConflicts()
				log.Printf("%s: decider merged guarded PR #%d on its review quorum", b.ID, pr.Number)
			}
			return nil
		}
		if touched && (b.Verdict != "APPROVE" || b.ReviewSHA != pr.Head.SHA) {
			b.Stage, b.DecideWhy = StPROpen, ""
			b.reviewAgain()
			statusBody = body + "\n\nIt changes a workflow, so it merges once the reviewer and the workflow security review approve this head."
			unpark()
			log.Printf("%s: decider MERGE of a workflow change: to the reviews first", b.ID)
			return nil
		}
		b.Verdict, b.ReviewSHA, b.DecideWhy = "APPROVE", pr.Head.SHA, ""
		b.VerdictBody = deciderApproved + d.Rationale
		statusBody = body
		unpark()
		if pr.Draft && b.openSteps(declaredStep.holds) == "" {
			return g.readyOwnDraft(ctx, d, b, pr)
		}
		if ci.State == "pending" {
			b.Stage = StPROpen
			return nil
		}
		if g.holdForOwner(ctx, b) {
			return nil
		}
		// a ruling is not a person lifting the hold: the merge gate merges this
		// approved head once the label is gone.
		if hasHold(g.cfg, pr.Labels) {
			b.Stage, b.LastError = StMergeReady, heldReason
			return nil
		}
		if g.store.Paused("merge") {
			b.Stage, b.LastError = StMergeReady, "merges are paused"
			return nil
		}
		err := g.merge(ctx, b, pr.Number, pr.Head.SHA)
		if errors.Is(err, errQueued) {
			b.Stage, b.LastError = StMergeReady, queuedMark(pr.Head.SHA)
			log.Printf("%s: decider enqueued PR #%d", b.ID, pr.Number)
			return nil
		}
		if errors.Is(err, errConflict) {
			if baseMerged || g.baseMergedCap(ctx, b, pr) != "" {
				g.escalate(ctx, b, fmt.Sprintf("%s: the decider ruled MERGE but GitHub still refuses it", errBaseMerged))
				return nil
			}
			if g.conflictCapped(ctx, b, pr.Head.SHA) {
				return nil
			}
			b.Stage = StPROpen
			g.markConflict(b, pr.Head.SHA)
			return nil
		}
		if owners, ok := codeOwnerRefusal(err); ok {
			g.parkForCodeOwner(ctx, b, pr, owners, err)
			return nil
		}
		if err != nil {
			b.Stage = StPROpen
			return fmt.Errorf("merge: %w", err)
		}
		b.Stage = StMerged

		b.resetConflicts()
		log.Printf("%s: decider merged PR #%d", b.ID, pr.Number)
	case "CLOSE_ISSUE":
		reason := d.CloseReason
		if reason != "completed" {
			reason = "not_planned"
		}
		if g.store.Paused("close") {
			why := "closes are paused: the decider proposes closing this (" + reason + "); a person decides"
			// A standing park says so in its comment, so that nobody is told twice.
			again := b.Escalated && is != nil && ruledAgain(b.DecideWhy)
			if !again {
				_ = g.forge.Comment(ctx, d.RunID, b.Repo, b.Issue, strings.Replace(body,
					"hive-lite ruled, on the maintainer's behalf: close.", "hive-lite proposes closing this. Closes are paused, so a person decides.", 1))
			}
			// First, so that a failure leaves the ruling pending.
			if again && hasLabel(is.Labels, g.cfg.Labels.NeedsHuman) {
				if err := g.handToOperator(ctx, b); err != nil {
					return err
				}
			}
			b.Decisions, b.DecideWhy, b.StepHeld = g.cfg.Governor.MaxDecisions, "", false
			if !again {
				g.escalate(ctx, b, why)
			} else {
				b.DoneProbe = "" // it was for the old request
				why += ". " + d.Rationale
				if ev := formatEvidence(d.Evidence); ev != "" {
					why += "\n\n" + ev
				}
				g.escalateWith(ctx, b, whoOperator, why, nil, true)
			}
			if d.watch != nil {
				g.store.SetCommentMark(b.Repo, b.Issue, parkWatchMark, *d.watch)
			}
			return nil
		}
		_ = g.forge.Comment(ctx, d.RunID, b.Repo, b.Issue, body)
		if pr != nil {
			if err := g.forge.ClosePR(ctx, d.RunID, b.Repo, pr.Number); err != nil {
				return err
			}
		}
		if err := g.forge.CloseIssue(ctx, d.RunID, b.Repo, b.Issue, reason); err != nil {
			return err
		}
		unpark()
		b.Stage, b.DecideWhy, b.Direction, b.DirectionPending, b.RefusedChange = StClosed, "", "", false, ""
		b.MergedFindings, b.UnpushedFix = "", "" // filed above
	case "RUN":
		b.Decisions--
		b.RunsUsed, b.RunsTotal = b.RunsUsed+1, b.RunsTotal+1
		if err := g.startRun(ctx, b, d); err != nil {
			if errors.Is(err, errRerunRefused) {
				b.RunsUsed--
				b.RunsTotal--
				if evidenceRejections(rejectedBefore) > 0 {
					b.LastError = rejectedBefore
				}
			}
			return err
		}
		statusBody = body
		unpark()
		b.forgetIssueDirect() // what the run shows is new
	case "WAIT_UNTIL":
		until, why := checkWaitUntil(d, time.Now())
		if why != "" {
			return errors.New("wait refused: " + why)
		}
		b.Decisions--
		wasEscalated := b.Escalated
		unpark()
		if wasEscalated {
			g.queue(ctx, b, "", false)
		}
		statusBody = body
		b.Stage = StWaiting
		b.WaitUntil = until.Unix()
		b.WaitThen = strings.TrimSpace(d.Then)
		if len(d.WaitsOn) > 0 {
			b.WaitThen += "\n(waits on " + strings.Join(d.WaitsOn, ", ") + ")"
		}
		b.DecideWhy, b.Direction, b.DirectionPending, b.BackoffUntil = "", "", false, 0
		b.LastError = "waiting until " + until.UTC().Format("2006-01-02 15:04 UTC") + ": " + trunc(b.WaitThen, 120)
		log.Printf("%s: WAIT_UNTIL %s", b.ID, until.UTC().Format(time.RFC3339))
	case "ESCALATE":
		b.Decisions = g.cfg.Governor.MaxDecisions
		continuing := strings.HasPrefix(b.DecideWhy, answeredWhy) || ruledAgain(b.DecideWhy)
		why := deciderEscalated + d.Rationale
		// A step it sends to the owner is asked for as one: only their answer releases it.
		askOwner := aboutStep && d.who() == whoOwner
		switch {
		case askOwner:
			why = b.askOwnerWhy(b.openSteps(declaredStep.holds), d.Rationale)
		case aboutStep:
			why = b.askOperatorWhy(b.rulingSteps(), d.Rationale)
			b.operatorsSteps()
		}
		if pr != nil && d.who() == whoOwner && strings.HasSuffix(b.DecideWhy, guardedAsk) {
			why += "\n\nThe PR is approved and changes a guarded path: " + ownerMerges
		}
		// An old done_probe is for the old request: keep it for that one only.
		// A post from before the AI-rules check goes, and so does its probe.
		oldPost := strings.HasPrefix(b.DecideWhy, oldPostWhy)
		mWho, mWhy, _ := strings.Cut(g.store.CommentMark(b.Repo, b.Issue, escalationMarker).Key, "\x00")
		mWhy, _, _ = strings.Cut(mWhy, "\x00")
		if d.DoneProbe != nil || oldPost && upstreamProbe(b.DoneProbe) || !ruledAgain(b.DecideWhy) || mWho != d.who() || mWhy != why {
			g.setProbe(b, d.DoneProbe, d.who())
		}
		if d.Post != nil || oldPost || !ruledAgain(b.DecideWhy) || mWho != d.who() || mWhy != why {
			post := d.Post
			if d.who() != whoOwner {
				post = nil
			}
			g.setPost(b, why, post)
		}
		b.DecideWhy = ""
		// A ruling on something else: the park that follows is not about the steps.
		b.StepHeld = b.StepHeld && aboutStep
		wasEscalated := b.Escalated
		if g.escalateWith(ctx, b, d.who(), why, filed, continuing) && askOwner {
			b.askedSteps()
		}
		// What changed while the decider ran is still news to it.
		if d.watch != nil {
			g.store.SetCommentMark(b.Repo, b.Issue, parkWatchMark, *d.watch)
		}
		// A park that is ruled on again lists them in its comment.
		if wasEscalated && !continuing && len(filed) > 0 {
			_ = g.forge.Comment(ctx, d.RunID, b.Repo, b.Issue, strings.TrimSpace(formatFollowUps(filed)))
		}
	default:
		if d.Base != "" {
			if err := g.store.SetBase(b.ID, base); err != nil {
				return err
			}
		}
		statusBody = body
		unpark()
		b.Direction, b.DecideWhy, b.Retries, b.BackoffUntil, b.LastError, b.MalformedNoChange = d.Direction, "", 0, 0, "", 0
		b.MergeRuling = "" // the change is about to differ
		b.DirectionInputs, b.RefusedChange = d.InputFiles.encode(), ""
		b.Stage = StActionable
		if pr != nil {
			b.Stage, b.DirectionPending = StPROpen, true
			if b.ExtraRuling == pr.Head.SHA && b.Decisions >= g.cfg.Governor.MaxDecisions {
				b.ExtraRuling = extraDirected
			}
		}
	}
	return nil
}

func formatEvidence(ev []Evidence) string {
	if len(ev) == 0 {
		return ""
	}
	var s strings.Builder
	s.WriteString("<details><summary>evidence (checked by hive-lite)</summary>\n\n")
	for _, e := range ev {
		ref := "`" + e.Ref + "`"
		if e.URL != "" {
			ref = "[" + e.Ref + "](" + e.URL + ")"
		}
		fmt.Fprintf(&s, "- %s %s: %s\n", e.Kind, ref, strings.ReplaceAll(e.Claim, "\n", " "))
	}
	s.WriteString("\n</details>")
	return s.String()
}

const triageDecision = "triage found that this issue needs the maintainer's decision before any work (its question is in the Discussion). Make that decision on their behalf: DIRECT the first slice, CLOSE_ISSUE if it is not wanted or already done, RUN if a CI run would settle it, ESCALATE only if it truly needs the person"

const (
	maxWait   = 30 * 24 * time.Hour
	waitGrace = 12 * time.Hour
)

func checkWaitUntil(d *Decision, now time.Time) (time.Time, string) {
	u := strings.TrimSpace(d.Until)
	if u == "" {
		return time.Time{}, `WAIT_UNTIL needs "until" (RFC 3339)`
	}
	t, err := time.Parse(time.RFC3339, u)
	if err != nil {
		return time.Time{}, fmt.Sprintf("until %q is not RFC 3339: %v", u, err)
	}
	if !t.After(now) {
		return time.Time{}, fmt.Sprintf("until %s is not in the future", t.UTC().Format(time.RFC3339))
	}
	deadline := d.waitDeadline
	if deadline.IsZero() {
		deadline = now.Add(maxWait + waitGrace)
	}
	if t.After(deadline) {
		return time.Time{}, fmt.Sprintf("until %s is more than 30 days ahead", t.UTC().Format(time.RFC3339))
	}
	if strings.TrimSpace(d.Then) == "" {
		return time.Time{}, `WAIT_UNTIL needs "then" (what to check when the date arrives)`
	}
	return t, ""
}

func waitDate(until string) string {
	if t, err := time.Parse(time.RFC3339, strings.TrimSpace(until)); err == nil {
		return t.UTC().Format("2006-01-02 15:04 UTC")
	}
	return strings.TrimSpace(until)
}

const (
	alreadyDoneMark = "the agent reports the change is already present"
	alreadyDoneWhy  = "WORKER CLAIM TO VERIFY (not evidence): verify it in the code at the PR head or the default branch, then CLOSE_ISSUE (no PR), MERGE (green CI and review at the head) or RUN (only a red check the diff cannot cause is left: re-run it), or DIRECT if the claim is wrong. "
)

func alreadyDone(b *Bead) bool { return strings.Contains(b.LastError, alreadyDoneMark) }

// directedOnIssue stands in DirectedNoChangeSHA for an item with no PR, which
// has no head to compare. New facts lift it: see forgetIssueDirect.
const directedOnIssue = "no-pr"

func (b *Bead) forgetIssueDirect() {
	if b.DirectedNoChangeSHA == directedOnIssue {
		b.DirectedNoChangeSHA = ""
	}
}

// directedNoChangeWhy takes the PR's head, or directedOnIssue.
func directedNoChangeWhy(sha string) string {
	at := "head " + sha
	if sha == directedOnIssue {
		at = "no PR"
	}
	return "the worker made no change under the decider's DIRECT ruling (" + at + "): "
}

const (
	directRefused        = "DIRECT refused: the worker already made no change under your last DIRECT ruling at this head"
	directRefusedOnIssue = "DIRECT refused: the worker already made no change under your last DIRECT ruling on this issue"
)

// directedAt is what DirectedNoChangeSHA is compared with.
func directedAt(pr *PRState) string {
	if pr == nil {
		return directedOnIssue
	}
	return pr.Head.SHA
}

func refuseDirect(b *Bead, pr *PRState) bool {
	rerunRefused := evidenceRejections(b.LastError) > 0 && strings.Contains(b.LastError, errRerunRefused.Error())
	return !rerunRefused && b.DirectedNoChangeSHA != "" && b.DirectedNoChangeSHA == directedAt(pr)
}
