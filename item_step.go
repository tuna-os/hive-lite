package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

func (g *Governor) step(ctx context.Context, b *Bead, is *Issue, pr *PRState, load string) (candidate, bool) {
	gc := g.cfg.Governor
	if pr != nil {
		if !g.enforceSteps(ctx, b, pr.Number) {
			return candidate{}, false
		}
	}
	proof := g.e2eProof(ctx, b, pr)
	if proof == proofAdded {
		return candidate{}, false
	}
	if b.Plumb != "" {
		return g.followRun(ctx, b, is, pr)
	}
	if g.contrib != nil && g.store.Leased(b.ID) {
		return candidate{}, false
	}
	needsHuman := g.cfg.parkedFor(is.Labels)
	if b.Stage == StMerged && b.Escalated && b.OwnerSteps == "" {
		needsHuman = g.mergedWhileParked(ctx, b, is, needsHuman)
	}
	if !(b.Stage == StNeedsHuman && b.Escalated && needsHuman) {
		b.MergeWait = ""
	}
	if pr != nil && b.stepWithdrawn() {
		if !g.releaseWithdrawn(ctx, b, is) {
			return candidate{}, false
		}
		needsHuman = false
	}
	if b.Stage == StWaiting {
		if issue, ok := mainBreakageWaitIssue(b.WaitThen); ok {
			if needsHuman || time.Now().Unix() < b.WaitUntil {
				return candidate{}, false
			}
			dependency, err := g.forge.GetIssue(ctx, b.Repo, issue)
			if err != nil {
				log.Printf("%s: check main-wide breakage issue #%d: %v", b.ID, issue, err)
				b.WaitUntil = time.Now().Add(mainBreakageRecheck).Unix()
				return candidate{}, false
			}
			if dependency.State != "closed" {
				b.WaitUntil = time.Now().Add(mainBreakageRecheck).Unix()
				return candidate{}, false
			}
			b.WaitUntil, b.WaitThen = 0, ""
			b.Stage = StPROpen
			b.LastError = fmt.Sprintf("main-wide breakage issue #%d closed; checking this item again", issue)
			log.Printf("%s: main-wide breakage issue #%d closed: resuming", b.ID, issue)
		} else {
			if needsHuman || time.Now().Unix() < b.WaitUntil {
				return candidate{}, false
			}
			why := fmt.Sprintf("the wait until %s ended; check what you noted:\n%s",
				time.Unix(b.WaitUntil, 0).UTC().Format(time.RFC3339), b.WaitThen)
			b.WaitUntil, b.WaitThen, b.BackoffUntil = 0, "", 0
			log.Printf("%s: wait ended: back to the decider", b.ID)
			if b.Decisions >= gc.MaxDecisions || !g.deciderOn() {
				g.escalate(ctx, b, why)
				return candidate{}, false
			}
			b.Stage, b.DecideWhy, b.LastError = StNeedsHuman, why, ""
			return g.askDecider(ctx, b, is, pr)
		}
	}
	if g.addMissedLabel(ctx, b) {
		return candidate{}, false
	}
	if b.Stage == StNeedsHuman && b.Escalated && needsHuman {
		if !g.queued(b) {
			if hasLabel(is.Labels, g.cfg.Labels.NeedsHuman) && g.cfg.Governor.Maintainer != "" {
				g.queue(ctx, b, whoOwner, true)
			} else if hasLabel(is.Labels, g.cfg.Labels.Operator) && g.cfg.Governor.OperatorProject != "" {
				g.queue(ctx, b, whoOperator, true)
			}
		}
		g.fixProbeComment(ctx, b, is)
		if c := g.maintainerAnswer(ctx, b, is); c != nil {
			note, err := g.mergedNote(ctx, b, pr)
			if err != nil {
				log.Printf("%s: %s answered, but the item stays parked: %v", b.ID, c.User.Login, err)
				g.forge.queue.unsee(b.ID)
				return candidate{}, false
			}
			_ = g.unlabel(ctx, "", b, is)
			g.queue(ctx, b, "", false)
			log.Printf("%s: %s answered: out of the queue", b.ID, c.User.Login)
			_ = g.store.RestartStage(b.ID)
			b.Retries, b.Escalated, b.BackoffUntil, b.Decisions, b.RunsUsed, b.MalformedNoChange = 0, false, 0, 0, 0, 0
			b.resetConflicts()
			b.DirectedNoChangeSHA = ""
			g.store.ForgetConflicts(b.ID)
			if g.answersStep(c.User.Login) {
				b.moveSteps(stepAsked, stepAnswered)
			}
			b.DecideWhy = fmt.Sprintf(answeredWhy+" (%s, issuecomment-%d); %srule on that answer:\n%s", c.User.Login, c.ID, b.answeredStepNote(), trunc(c.Body, 3000)) + b.dropMergedPR(note)
			b.LastError = b.DecideWhy
			g.store.SetCommentMark(b.Repo, b.Issue, operatorRetryMark, CommentMark{})
			if g.deciderOn() {
				return candidate{bead: b, issue: is, pr: pr, role: "decider"}, true
			}
			needsHuman = false
			if pr != nil && b.answeredStepNote() != "" {
				b.moveSteps(stepAnswered, stepSettled)
				b.Stage, b.DecideWhy, b.LastError = StPROpen, "", ""
			}
		} else if strings.HasPrefix(b.DecideWhy, unansweredWhy) && g.deciderOn() {
			if time.Now().Unix() < b.BackoffUntil {
				return candidate{}, false
			}
			return g.askDecider(ctx, b, is, pr)
		} else if why := g.probeReleased(ctx, b, is, pr); why != "" {
			g.queue(ctx, b, "", false)
			_ = g.store.RestartStage(b.ID)
			b.Retries, b.Escalated, b.BackoffUntil, b.Decisions, b.RunsUsed, b.MalformedNoChange = 0, false, 0, 0, 0, 0
			b.ConflictRounds, b.ConflictUnproven = 0, 0
			g.store.ForgetConflicts(b.ID)
			b.DecideWhy, b.LastError = why, why
			g.store.SetCommentMark(b.Repo, b.Issue, operatorRetryMark, CommentMark{})
			g.store.SetCommentMark(b.Repo, b.Issue, escalationMarker, CommentMark{})
			return candidate{bead: b, issue: is, pr: pr, role: "decider"}, true
		} else if g.operatorRetryDue(b, is) {
			b.DecideWhy = unansweredWhy + "; rule again on the state of today. If the old obstacle is still there, prefer a step that agents can take (DIRECT, RUN, WAIT_UNTIL or CLOSE_ISSUE). ESCALATE again only if a person must act. The earlier reason:\n" + trunc(b.LastError, 3000)
			b.Retries, b.BackoffUntil, b.Decisions, b.RunsUsed, b.MergedOpenRounds, b.MalformedNoChange = 0, 0, 0, 0, 0, 0
			b.ConflictRounds, b.ConflictUnproven = 0, 0
			g.store.ForgetConflicts(b.ID)
			return g.askDecider(ctx, b, is, pr)
		} else if pr != nil && quorumParked(b.parkedWhy()) && g.unparkForQuorum(ctx, b, is, pr) {
			needsHuman = false
		} else if pr != nil && (b.MergeWait != "" || mergeOnly(b.LastError)) {
			return g.keepMergeable(ctx, b, is, pr)
		} else if !gateParked(b.LastError) || pr == nil {
			return candidate{}, false
		}
	}
	if b.Stage == StActionable && pr == nil && !needsHuman && b.Decisions == 0 && b.Direction == "" && b.DecideWhy == "" &&
		g.deciderOn() && g.cfg.Intake.Decision != "" && hasLabel(is.Labels, g.cfg.Intake.Decision) {
		b.Stage, b.DecideWhy = StNeedsHuman, triageDecision
	}
	if (b.Stage == StPROpen || b.Stage == StFixing || b.Stage == StMergeReady) && pr != nil && !g.running(b.ID) {
		coolingWait := b.LastError == errLimit.Error() || strings.HasPrefix(b.LastError, errLimit.Error()+":")
		if d := g.store.InStageFor(b.ID); d > stallAfter && !coolingWait {
			why := fmt.Sprintf("stalled in %s for %s with no progress", b.Stage, d.Round(time.Minute))
			if b.LastError != "" {
				why += "; last error: " + b.LastError
			}
			log.Printf("%s: %s", b.ID, why)
			return g.park(ctx, b, is, pr, why)
		}
	}
	if b.Stage == StNeedsHuman && b.Escalated && !needsHuman {
		b.DirectedNoChangeSHA = ""
	}
	reviewAgain := false
	if b.Stage == StNeedsHuman && !needsHuman && pr != nil {
		if n := neededAt(b, pr.Head.SHA); n != nil && (b.Escalated || strings.HasPrefix(b.DecideWhy, noPushHelps) && n.edited(pr)) {
			dropBlocker(b, pr)
			b.DecideWhy = ""
			if !b.Escalated {
				b.Stage, b.LastError = StPROpen, ""
			}
			reviewAgain = true
		}
	}
	capRetry := b.Escalated && !needsHuman && strings.Contains(b.LastError, parkConflictCap)
	if b.Stage == StNeedsHuman && b.DecideWhy == "" && g.deciderOn() && b.Decisions < gc.MaxDecisions && decidable(b) && !capRetry && !reviewAgain {
		b.DecideWhy = "it was parked for a human: " + b.LastError
	}
	if b.Stage == StNeedsHuman && b.DecideWhy != "" && g.deciderOn() {
		if time.Now().Unix() < b.BackoffUntil {
			return candidate{}, false
		}
		return g.askDecider(ctx, b, is, pr)
	}
	if b.Stage == StNeedsHuman && b.Escalated && needsHuman && pr != nil && gateParked(b.LastError) && time.Now().Unix() >= b.BackoffUntil {
		b.BackoffUntil = time.Now().Add(gateRecheck).Unix()
		if ci, err := g.forge.CIState(ctx, b.Repo, pr.Head.SHA); err == nil && ci.State == "success" &&
			!(strings.HasPrefix(b.LastError, parkStuck+" ") && g.stuckHolds(b, pr.Head.SHA, ci)) {
			if err := g.unlabel(ctx, "", b, is); err == nil {
				why, _, _ := strings.Cut(b.LastError, "\n")
				log.Printf("%s: parked PR #%d passes the merge gate now: back in the pipeline", b.ID, pr.Number)
				b.Retries, b.Escalated, b.LastError, b.BackoffUntil, b.Decisions, b.DecideWhy, b.RunsUsed, b.MalformedNoChange = 0, false, "", 0, 0, "", 0, 0
				b.Stage, needsHuman = StPROpen, false
				dropBlocker(b, pr)
				g.status(ctx, "", b, fmt.Sprintf(
					"🐝 hive-lite: the required checks pass now on %s, so this PR goes back into the pipeline (review, then the merge gate). It was parked because: %s", short(pr.Head.SHA), why), "")
				g.queue(ctx, b, "", false)
			}
		}
	}
	if b.Stage == StNeedsHuman && b.Escalated && !needsHuman {
		b.Retries, b.Escalated, b.LastError, b.BackoffUntil, b.Decisions, b.RunsUsed, b.MalformedNoChange = 0, false, "", 0, 0, 0, 0
		b.resetConflicts()
		b.MergedOpenRounds = 0
		b.moveSteps(stepAsked, "")
		g.store.ForgetConflicts(b.ID)
		b.Direction, b.DirectionPending = "", false
		if assigned(is, g.cfg.Governor.Maintainer) {
			g.queue(ctx, b, "", false)
		}
		b.Stage = StActionable
		if pr != nil {
			b.Stage = StPROpen
		}
	}
	if b.Stage == StClosed && !needsHuman && pr == nil && g.store.InStageFor(b.ID) > reopenGrace {
		log.Printf("%s: reopened: starting again", b.ID)
		totalRuns, steps := b.RunsTotal, b.carried()
		*b = Bead{ID: b.ID, Ref: b.Ref, Title: b.Title, Repo: b.Repo, Issue: b.Issue, Stage: StActionable, RunsTotal: totalRuns}
		b.setOwnerSteps(steps)
	}
	if b.Stage == StMerged && b.OwnerSteps != "" {
		return candidate{}, false
	}
	if b.Stage == StMerged && !needsHuman && b.PR != 0 {
		if !strings.HasPrefix(b.LastError, mergedOpenMark) {
			b.LastError = fmt.Sprintf("%s%d", mergedOpenMark, b.PR)
			b.BackoffUntil = time.Now().Add(nextPartGrace).Unix()
			return candidate{}, false
		}
		if time.Now().Unix() < b.BackoffUntil {
			return candidate{}, false
		}
		if g.deciderOn() {
			merged := b.PR
			if b.MergedOpenRounds < maxMergedOpenRounds {
				b.MergedOpenRounds++
				b.Decisions, b.Retries = 0, 0
			}
			b.RunsUsed, b.RunsLastSpec = 0, ""
			b.PR, b.HeadSHA = 0, ""
			b.Direction, b.DirectionPending = "", false
			return g.park(ctx, b, is, nil, fmt.Sprintf("PR #%d merged and the issue is still open: is anything left to do (DIRECT), something to run or wait for, or is it done (CLOSE_ISSUE)?", merged))
		}
		log.Printf("%s: PR #%d merged and the issue is still open: next part", b.ID, b.PR)
		totalRuns := b.RunsTotal
		*b = Bead{ID: b.ID, Ref: b.Ref, Title: b.Title, Repo: b.Repo, Issue: b.Issue,
			Stage: StActionable, LastError: fmt.Sprintf("%s%d", nextPartMark, b.PR), RunsTotal: totalRuns}
	}
	if needsHuman || b.Stage == StNeedsHuman || b.Stage == StWaiting || b.Stage == StMerged || b.Stage == StClosed {
		return candidate{}, false
	}
	if time.Now().Unix() < b.BackoffUntil {
		return candidate{}, false
	}
	if pr == nil {
		if b.PR != 0 {
			p, err := g.forge.GetPR(ctx, b.Repo, b.PR)
			if err != nil && !isNotFound(err) {
				log.Printf("%s: has PR #%d merged? %v", b.ID, b.PR, err)
				return candidate{}, false
			}
			if err == nil && p.Merged {
				if !g.stepsBeforeMerged(b) {
					return candidate{}, false
				}
				b.Stage = StMerged

				b.resetConflicts()
				return candidate{}, false
			}
		}
		if b.Stage != StActionable && b.Stage != StClaimed {
			b.Stage = StActionable
			b.PR, b.HeadSHA = 0, ""
			g.endPRSteps(b)
		}
		malformedReport := b.MalformedNoChange == 1
		if b.Retries > 0 && alreadyDone(b) && g.deciderOn() {
			return g.park(ctx, b, is, pr, alreadyDoneWhy+"the worker reports the issue is already satisfied on the default branch and made no change: "+b.LastError)
		}
		if b.Retries > 0 && strings.Contains(b.LastError, errNoChange.Error()) && !malformedReport && g.deciderOn() {
			if b.Direction != "" {
				g.escalate(ctx, b, "the worker made no change after the decider's ruling: "+b.LastError)
				return candidate{}, false
			}
			if b.Decisions < gc.MaxDecisions {
				return g.park(ctx, b, is, pr, "the worker made no change: "+b.LastError)
			}
		}
		if b.Retries >= gc.MaxRetries && !malformedReport {
			return g.park(ctx, b, is, pr, "the worker failed "+fmt.Sprint(b.Retries)+" times: "+b.LastError)
		}
		if load == "drain" {
			return candidate{}, false
		}
		return candidate{bead: b, issue: is, role: "worker"}, true
	}

	b.PR = pr.Number
	if g.roles.headLags(b.ID, pr.Head.SHA) {
		return candidate{}, false
	}
	if g.contrib != nil && g.store.ConflictPushed(b.ID, pr.Number, pr.Head.SHA) {
		b.countConflict(true)
	}
	if pr.Head.SHA != b.HeadSHA {
		b.HeadSHA = pr.Head.SHA
		if strings.Contains(b.LastError, errNoChange.Error()) || reviewFails(b.LastError) > 0 {
			b.LastError, b.MalformedNoChange = "", 0
		}
	}
	if b.ConflictUnproven > 0 {
		if p, err := g.forge.GetPR(ctx, b.Repo, pr.Number); err == nil && p.Head.SHA == pr.Head.SHA && p.mergesCleanly() {
			b.proveConflicts()
		}
	}
	if b.Stage == StActionable || b.Stage == StClaimed {
		b.Stage = StPROpen
	}
	inQueue := sync.OnceValue(func() bool { return g.inMergeQueue(ctx, b, pr) })
	if b.Stage == StMergeReady && queued(b, pr.Head.SHA) && inQueue() {
		return candidate{}, false
	}
	fix := func(fb *Feedback) (candidate, bool) {
		if inQueue() {
			return candidate{}, false
		}
		malformedReport := b.MalformedNoChange == 1
		directed := ""
		if b.DirectionPending {
			directed = directedNoChangeWhy(pr.Head.SHA)
		}
		ran := b.Retries > 0 || conflictNoChange(b, pr.Head.SHA)
		if ran && b.DirectionPending && !malformedReport && strings.Contains(b.LastError, errNoChange.Error()) {
			b.DirectedNoChangeSHA = pr.Head.SHA
		}
		if ran && alreadyDone(b) && g.deciderOn() {
			return g.park(ctx, b, is, pr, alreadyDoneWhy+directed+"the worker reports this PR's head already satisfies the feedback ("+fb.Why+") and made no change: "+b.LastError)
		}
		if ran && strings.Contains(b.LastError, errNoChange.Error()) && !malformedReport && g.deciderOn() {
			why := directed + fmt.Sprintf("the fix round made no change (last feedback: %s): %s", fb.Why, b.LastError)
			if fb.Why == "review" && fb.Verdict != "" {
				why += "\n\nLast review:\n" + trunc(fb.Verdict, 3000)
			}
			return g.park(ctx, b, is, pr, why)
		}
		if fb.Why == "conflict" && g.contrib != nil {
			if n := g.store.ConflictUnpushed(b.ID, pr.Number, pr.Head.SHA); n >= gc.MaxRetries {
				return g.park(ctx, b, is, pr, fmt.Sprintf("%d conflict rounds went to the PR's author and ended without a push: the PR still conflicts with its base (last head %s)", n, short(pr.Head.SHA)))
			}
		}
		maxTries := gc.MaxRetries
		if fb.Why == "conflict" {
			maxTries *= 2
		}
		if b.Retries >= maxTries && !malformedReport {
			why := fmt.Sprintf("%d fix rounds did not converge (last feedback: %s)", b.Retries, fb.Why)
			if fb.Why == "review" && fb.Verdict != "" {
				why += "\n\nLast review:\n" + trunc(fb.Verdict, 3000)
			}
			return g.park(ctx, b, is, pr, why)
		}
		if g.contrib != nil && g.contrib.fix(ctx, b, pr, fb) {
			return candidate{}, false
		}
		b.Stage = StFixing
		return candidate{bead: b, issue: is, pr: pr, role: "worker", fb: fb}, true
	}
	conflictRound := func(cause string) (candidate, bool) {
		if inQueue() || g.conflictCapped(ctx, b, pr.Head.SHA) {
			return candidate{}, false
		}
		if strings.HasPrefix(b.LastError, errBaseMerged) && b.Retries >= gc.MaxRetries {
			return g.park(ctx, b, is, pr, fmt.Sprintf("%s (%d rounds at %s)", errBaseMerged, b.Retries, short(pr.Head.SHA)))
		}
		if !conflictNoChange(b, pr.Head.SHA) {
			g.markConflict(b, pr.Head.SHA)
		}
		return fix(&Feedback{Why: "conflict", Cause: cause})
	}
	ciFix := func(failed []CheckRun) (candidate, bool) {
		own, onBase := g.forge.splitOnBase(ctx, b.Repo, pr.Base.Ref, failed)
		if len(onBase) > 0 && len(own) == 0 {
			names := make([]string, len(onBase))
			for i, c := range onBase {
				names[i] = c.Name
			}
			b.CIHandledSHA = pr.Head.SHA
			return g.park(ctx, b, is, pr, fmt.Sprintf("CI check %s fail on the head and also fail on %s, the PR's base branch: the PR cannot fix them", strings.Join(names, ", "), pr.Base.Ref))
		}
		if len(onBase) > 0 {
			failed = own
		}
		updated, err := g.updateStale(ctx, b, pr)
		if errors.Is(err, errConflict) {
			return conflictRound(", so GitHub refused to update its branch")
		}
		if updated {
			return candidate{}, false
		}
		return fix(&Feedback{Why: "ci", Checks: failed})
	}
	if conflicted(b, pr.Head.SHA) || conflictNoChange(b, pr.Head.SHA) {
		return conflictRound("")
	}
	if names := refusedChecks(b, pr.Head.SHA); len(names) > 0 && b.CIHandledSHA != pr.Head.SHA {
		if inQueue() || g.awaitProof(ctx, b, pr, proof) {
			return candidate{}, false
		}
		return ciFix(g.matchingFailedChecks(ctx, b.Repo, pr.Head.SHA, names))
	}
	if b.DirectionPending {
		return fix(&Feedback{Why: "decision", Verdict: b.Direction})
	}
	if hr, err := g.forge.HumanChangesRequest(ctx, b.Repo, pr.Number); err == nil && hr != nil && hr.ID != b.HumanReviewID {
		return fix(&Feedback{Why: "human", Human: hr})
	}
	ci, err := g.forge.CIState(ctx, b.Repo, pr.Head.SHA)
	if err != nil {
		return candidate{}, false
	}
	if (ci.State == "pending" || ci.State == "none") && !anyReported(ci.Checks) {
		if p, err := g.forge.GetPR(ctx, b.Repo, pr.Number); err == nil && p.MergeableState == "dirty" {
			return conflictRound(" and has no checks")
		}
	}
	if g.stuckHolds(b, pr.Head.SHA, ci) {
		if inQueue() || g.awaitProof(ctx, b, pr, proof) {
			return candidate{}, false
		}
		b.Stage = StPROpen
		if g.clearStuck(ctx, b, pr, ci) {
			return candidate{}, false
		}
		if ci.State == "success" && neededAt(b, pr.Head.SHA) == nil && !g.cfg.requiredChecksOnly(b.Repo) {
			red := slices.DeleteFunc(slices.Clone(ci.HeadFailures), func(c CheckRun) bool { return c.Conclusion == "pending" })
			ci.Failed = g.forge.notOnBase(ctx, b.Repo, red)
		}
		if len(ci.Failed) == 0 || b.CIHandledSHA == pr.Head.SHA {
			beside := "nothing else runs there"
			if len(ci.Failed) > 0 {
				names := make([]string, len(ci.Failed))
				for i, c := range ci.Failed {
					names[i] = c.Name
				}
				beside = "what failed beside it was already acted on at this head (" + strings.Join(names, ", ") + ")"
			}
			c := ci.Stuck[0]
			g.escalate(ctx, b, fmt.Sprintf("%s %q has been %s since %s on %s and hive-lite could not clear it, and %s: re-run or cancel its workflow run, or check that its runners exist", parkStuck, c.Name, c.Status, c.Since, short(pr.Head.SHA), beside))
			return candidate{}, false
		}
		ci.State = "failure"
	} else if ci.State == "failure" && b.StuckMark == cancelMark(pr.Head.SHA) && b.CIHandledSHA != pr.Head.SHA {
		if inQueue() || g.awaitProof(ctx, b, pr, proof) || g.clearStuck(ctx, b, pr, ci) {
			return candidate{}, false
		}
	}
	if ci.State == "failure" && b.CIHandledSHA != pr.Head.SHA {
		if p, err := g.forge.GetPR(ctx, b.Repo, pr.Number); err == nil && p.MergeableState == "dirty" {
			return conflictRound(" and its checks failed")
		}
	}
	switch ci.State {
	case "pending":
		b.Stage = StPROpen
		if name := missingRequired(ci); name != "" && g.store.InStageFor(b.ID) > requiredGrace {
			if p, err := g.forge.GetPR(ctx, b.Repo, pr.Number); err == nil && p.MergeableState == "dirty" {
				return conflictRound(fmt.Sprintf(" and %q never reported", name))
			}
			g.escalate(ctx, b, fmt.Sprintf("%s %q never reported on %s while every other check finished; the branch rule may name a check no workflow runs any more", parkNoRequired, name, short(pr.Head.SHA)))
		}
		return candidate{}, false
	case "failure":
		if b.CIHandledSHA != pr.Head.SHA {
			if inQueue() || g.awaitProof(ctx, b, pr, proof) {
				return candidate{}, false
			}
			if ids := g.forge.CancelledOnly(ctx, b.Repo, ci.Failed); len(ids) > 0 {
				if rerunTried(b, pr.Head.SHA) {
					if g.deciderOn() && b.Decisions < gc.MaxDecisions {
						b.CIHandledSHA = pr.Head.SHA
						return g.park(ctx, b, is, pr, "CI failed again after hive-lite re-ran the cancelled jobs on this head")
					}
				} else if g.rerunRuns(ctx, b, pr, ids, "CI failed only through cancelled jobs") {
					return candidate{}, false
				}
			}
			if names := pacInfraOnly(ci.Failed, g.cfg.PaC().Prefix); len(names) > 0 {
				if rerunTried(b, pr.Head.SHA) {
					if g.deciderOn() && b.Decisions < gc.MaxDecisions {
						b.CIHandledSHA = pr.Head.SHA
						return g.park(ctx, b, is, pr, "CI failed again through the cluster (cancelled or timed out) after hive-lite re-ran "+strings.Join(names, ", ")+" on this head")
					}
				} else if g.retestPaC(ctx, b, pr, names, "ended by the cluster") {
					return candidate{}, false
				}
			}
			return ciFix(ci.Failed)
		}
		return candidate{}, false
	}
	if n := neededAt(b, pr.Head.SHA); n != nil {
		if c, ok, review := g.supplyNeeds(ctx, b, is, pr, n, fix); !review {
			return c, ok
		}
	}
	if b.ReviewSHA != pr.Head.SHA {
		b.Stage = StPROpen
		if n := reviewFails(b.LastError); n >= gc.MaxRetries {
			return g.park(ctx, b, is, pr, "the review did not complete: "+b.LastError)
		}
		return candidate{bead: b, issue: is, pr: pr, role: "reviewer"}, true
	}
	if b.Verdict == "REQUEST_CHANGES" {
		return fix(&Feedback{Why: "review", Verdict: b.VerdictBody})
	}
	if ci.State == "none" {
		b.Stage = StPROpen
		if !pr.CreatedAt.IsZero() && time.Since(pr.CreatedAt) > noCIGrace {
			return g.park(ctx, b, is, pr, parkNoCI+", and hive-lite auto-merges only on green CI: rule whether to merge it")
		}
		return candidate{}, false
	}
	if rerunTried(b, pr.Head.SHA) && !ci.Idle {
		b.Stage = StPROpen
		return candidate{}, false
	}
	if awaitsProof(b, pr.Head.SHA) {
		if g.awaitProof(ctx, b, pr, proof) {
			return candidate{}, false
		}
		b.LastError = ""
	}
	b.Stage = StMergeReady
	return candidate{}, false
}

func (g *Governor) baseMergedLoop(ctx context.Context, b *Bead) bool {
	if !strings.HasPrefix(b.LastError, errBaseMerged) || b.Retries < g.cfg.Governor.MaxRetries {
		return false
	}
	why := fmt.Sprintf("%s (%d rounds)", errBaseMerged, b.Retries)
	if g.deciderOn() && b.Decisions < g.cfg.Governor.MaxDecisions {
		b.Stage, b.DecideWhy, b.LastError = StNeedsHuman, why, why
		return true
	}
	g.escalate(ctx, b, why)
	return true
}

const (
	maxMergedOpenRounds = 8
	mergedOpenMark      = "merged, issue still open: PR #"
	nextPartMark        = "next part after PR #"
)

var nextPartGrace = 15 * time.Minute

func nextPartAfter(b *Bead) int {
	n, _ := strconv.Atoi(strings.TrimPrefix(b.LastError, nextPartMark))
	if !strings.HasPrefix(b.LastError, nextPartMark) {
		return 0
	}
	return n
}

func conflictMark(sha string) string { return "merge conflict @" + sha }

const reviewFailMark = "review failed ("

func reviewFails(lastErr string) int {
	var n int
	if _, err := fmt.Sscanf(lastErr, reviewFailMark+"%d):", &n); err != nil {
		return 0
	}
	return n
}

func (g *Governor) markConflict(b *Bead, sha string) {
	b.LastError = conflictMark(sha)
}

func (g *Governor) conflictCap(b *Bead, sha string) string {
	why := ""
	switch {
	case g.conflictsSpent(b):
		why = fmt.Sprintf("%d %s: that is the limit for one PR, counting only rounds that failed or whose head GitHub never reported mergeable (last head %s)", b.ConflictTotal, parkConflictCap, short(sha))
	case b.ConflictRounds >= g.cfg.Governor.MaxRetries:
		why = fmt.Sprintf("%d %s: the PR keeps conflicting with its base (last head %s)", b.ConflictRounds, parkConflictCap, short(sha))
	default:
		return ""
	}
	if conflictNoChange(b, sha) {
		why += "; the last round made no change: " + b.LastError
	}
	return why
}

func (g *Governor) conflictsSpent(b *Bead) bool {
	return b.ConflictTotal >= conflictTotalFactor*g.cfg.Governor.MaxRetries
}

func (g *Governor) conflictCapped(ctx context.Context, b *Bead, sha string) bool {
	why := g.conflictCap(b, sha)
	if why == "" {
		return false
	}
	g.escalate(ctx, b, why)
	return true
}

func conflicted(b *Bead, sha string) bool { return b.LastError == conflictMark(sha) }

func conflictNoChange(b *Bead, sha string) bool {
	return strings.HasPrefix(b.LastError, conflictMark(sha)+": ") && strings.Contains(b.LastError, errNoChange.Error())
}

const parkConflictCap = "conflict rounds did not converge"

const conflictTotalFactor = 3

const stallAfter = 6 * time.Hour

const reopenGrace = 10 * time.Minute

func (g *Governor) gateConflict(ctx context.Context, b *Bead, sha string) bool {
	if g.conflictCapped(ctx, b, sha) || g.baseMergedLoop(ctx, b) {
		return false
	}
	if !strings.HasPrefix(b.LastError, errBaseMerged) {
		b.Retries = 0
	}
	b.Stage, b.BackoffUntil = StPROpen, 0
	g.markConflict(b, sha)
	return true
}
