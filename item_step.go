package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"
)

type itemStep struct {
	g           *Governor
	b           *Bead
	issue       *Issue
	pr          *PRState
	load        string
	proof       proofState
	needsHuman  bool
	reviewAgain bool
	inQueue     func() bool
	ci          CI
	ciUnread    bool // ci was asked for and could not be read
}

type outcome struct {
	next candidate
	act  bool
}

func rest() *outcome { return &outcome{} }

func decided(next candidate, act bool) *outcome { return &outcome{next, act} }

func (s *itemStep) send(role string, fb *Feedback) *outcome {
	return decided(candidate{bead: s.b, issue: s.issue, pr: s.pr, role: role, fb: fb}, true)
}

func (g *Governor) step(ctx context.Context, b *Bead, is *Issue, pr *PRState, load string) (candidate, bool) {
	s := &itemStep{g: g, b: b, issue: is, pr: pr, load: load}
	s.inQueue = sync.OnceValue(func() bool { return g.inMergeQueue(ctx, b, pr) })
	for _, phase := range []func(context.Context) *outcome{
		s.leaveQueueUnproven,
		s.leaveToRunOrLease,
		s.readHumanLabels,
		s.resumeAfterWait,
		s.addMissingLabel,
		s.holdForHuman,
		s.sendTriageDecision,
		s.parkStalled,
		s.pickUpClosedPR,
		s.askDecider,
		s.recheckParkedGate,
		s.restartReleased,
		s.restartReopened,
		s.continueAfterMerge,
		s.restWhenIdle,
		s.workWithoutPR,
		s.followHead,
		s.retryQuorumDeadlock,
		s.leaveInMergeQueue,
		s.awaitEditedChecks,
		s.resolveConflict,
		s.fixRefusedChecks,
		s.followDirections,
		s.readCI,
		s.clearStuckChecks,
		s.fixConflictBehindRedCI,
		s.actOnCI,
		s.supplyMissingNeeds,
		s.review,
		s.awaitMergeSignals,
		s.markMergeReady,
	} {
		if o := phase(ctx); o != nil {
			return o.next, o.act
		}
	}
	return candidate{}, false
}

// leaveQueueUnproven comes first: the step may edit the description or wait while the queue merges the PR.
func (s *itemStep) leaveQueueUnproven(ctx context.Context) *outcome {
	if s.pr != nil && !s.g.keepUnprovenOut(ctx, s.b, s.pr) {
		return rest()
	}
	return nil
}

func (s *itemStep) leaveToRunOrLease(ctx context.Context) *outcome {
	g, b, is, pr := s.g, s.b, s.issue, s.pr
	if pr != nil && !g.enforceSteps(ctx, b, pr.Number) {
		return rest()
	}
	s.proof = proofNone
	if b.Stage != StPROpen || pr == nil || b.editedAt(pr.Head.SHA) == nil {
		s.proof = g.e2eProof(ctx, b, pr)
	}
	if s.proof == proofAdded {
		return rest()
	}
	if b.Plumb != "" {
		return decided(g.followRun(ctx, b, is, pr))
	}
	if g.contrib != nil && g.store.Leased(b.ID) {
		return rest()
	}
	return nil
}

func (s *itemStep) readHumanLabels(ctx context.Context) *outcome {
	g, b, is := s.g, s.b, s.issue
	s.needsHuman = g.cfg.parkedFor(is.Labels)
	if b.Stage == StMerged && b.Escalated && b.OwnerSteps == "" {
		s.needsHuman = g.mergedWhileParked(ctx, b, is, s.needsHuman)
	}
	if !(b.Stage == StNeedsHuman && b.Escalated && s.needsHuman) {
		b.MergeWait = ""
	}
	if b.Stage != StNeedsHuman && g.store.CommentMark(b.Repo, b.Issue, parkWatchMark) != (CommentMark{}) {
		g.store.SetCommentMark(b.Repo, b.Issue, parkWatchMark, CommentMark{})
		g.store.SetCommentMark(b.Repo, b.Issue, parkEditsMark, CommentMark{})
	}
	if s.pr != nil && g.stepWithdrawn(b) {
		if !g.releaseWithdrawn(ctx, b, is) {
			return rest()
		}
		s.needsHuman = false
	}
	return nil
}

func (s *itemStep) resumeAfterWait(ctx context.Context) *outcome {
	g, b := s.g, s.b
	if b.Stage == StWaiting {
		if issue, ok := mainBreakageWaitIssue(b.WaitThen); ok {
			if s.needsHuman {
				return rest()
			}
			// Asked on every pass: the PR body can be edited during the wait.
			resolves := g.resolvesIssue(b.ID, b.Repo, s.pr, issue)
			why := fmt.Sprintf("tracking issue #%d closed", issue)
			if resolves {
				why = fmt.Sprintf("this item's PR resolves tracking issue #%d", issue)
			} else {
				if time.Now().Unix() < b.WaitUntil {
					return rest()
				}
				dependency, err := g.forge.GetIssue(ctx, b.Repo, issue)
				if err != nil && !isGone(err) {
					log.Printf("%s: check tracking issue #%d: %v", b.ID, issue, err)
					b.WaitUntil = time.Now().Add(mainBreakageRecheck).Unix()
					return rest()
				}
				if err == nil && dependency.State != "closed" {
					b.WaitUntil = time.Now().Add(mainBreakageRecheck).Unix()
					return rest()
				}
			}
			b.WaitUntil, b.WaitThen = 0, ""
			b.Stage = StPROpen
			// Else parkStalled counts the time it waited.
			if err := g.store.RestartStage(b.ID); err != nil {
				log.Printf("%s: restart its stage: %v", b.ID, err)
			}
			b.LastError = why + "; checking this item again"
			log.Printf("%s: %s: resuming", b.ID, why)
			if !resolves && s.pr != nil && g.store.tracksFailureIn(b.Repo, s.pr.Number, issue) && g.freshCI(ctx, b, s.pr) {
				return rest()
			}
		} else {
			early := time.Now().Unix() < b.WaitUntil
			if s.needsHuman || early && !g.waitOver(ctx, b) {
				return rest()
			}
			ended := "ended"
			if early {
				ended = "ended early, because every issue and PR that your note names is closed"
			}
			why := fmt.Sprintf("the wait until %s %s; check what you noted:\n%s",
				time.Unix(b.WaitUntil, 0).UTC().Format(time.RFC3339), ended, b.WaitThen)
			// Before the used-up rulings escalate it.
			if g.handOverFindings(ctx, b, s.pr) {
				return rest()
			}
			b.WaitUntil, b.WaitThen, b.BackoffUntil = 0, "", 0
			b.forgetIssueDirect()
			log.Printf("%s: wait ended: back to the decider", b.ID)
			if b.Decisions >= g.cfg.Governor.MaxDecisions || !g.deciderOn() {
				g.escalate(ctx, b, why)
				return rest()
			}
			b.Stage, b.DecideWhy, b.LastError = StNeedsHuman, why, ""
			return decided(g.askDecider(ctx, b, s.issue, s.pr))
		}
	}
	return nil
}

func (s *itemStep) addMissingLabel(ctx context.Context) *outcome {
	g, b := s.g, s.b
	if g.addMissedLabel(ctx, b) {
		return rest()
	}
	return nil
}

func (s *itemStep) holdForHuman(ctx context.Context) *outcome {
	g, b, is, pr := s.g, s.b, s.issue, s.pr
	if b.Stage == StNeedsHuman && b.Escalated && s.needsHuman {
		if !g.queued(b) {
			if hasLabel(is.Labels, g.cfg.Labels.NeedsHuman) && g.cfg.Governor.Maintainer != "" {
				g.queue(ctx, b, whoOwner, true)
			} else if hasLabel(is.Labels, g.cfg.Labels.Operator) && g.cfg.Governor.OperatorProject != "" {
				g.queue(ctx, b, whoOperator, true)
			}
		}
		g.fixProbeComment(ctx, b, is)
		g.withholdOldPost(ctx, b)
		if c := g.maintainerAnswer(ctx, b, is); c != nil {
			note, err := g.mergedNote(ctx, b, pr)
			if err != nil {
				log.Printf("%s: %s answered, but the item stays parked: %v", b.ID, c.User.Login, err)
				g.forge.queue.unsee(b.ID)
				return rest()
			}
			_ = g.unlabel(ctx, "", b, is)
			g.queue(ctx, b, "", false)
			log.Printf("%s: %s answered: out of the queue", b.ID, c.User.Login)
			_ = g.store.RestartStage(b.ID)
			b.Retries, b.Escalated, b.BackoffUntil, b.Decisions, b.RunsUsed, b.MalformedNoChange = 0, false, 0, 0, 0, 0
			b.RunsTotal = 0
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
				return s.send("decider", nil)
			}
			s.needsHuman = false
			if pr != nil && b.answeredStepNote() != "" {
				b.moveSteps(stepAnswered, stepSettled)
				b.Stage, b.DecideWhy, b.LastError = StPROpen, "", ""
			}
		} else if ruledAgain(b.DecideWhy) && g.deciderOn() {
			if time.Now().Unix() < b.BackoffUntil {
				return rest()
			}
			return decided(g.askDecider(ctx, b, s.issue, s.pr))
		} else if why := g.probeReleased(ctx, b, is, pr); why != "" {
			g.queue(ctx, b, "", false)
			_ = g.store.RestartStage(b.ID)
			b.Retries, b.Escalated, b.BackoffUntil, b.Decisions, b.RunsUsed, b.MalformedNoChange = 0, false, 0, 0, 0, 0
			b.ConflictRounds, b.ConflictUnproven = 0, 0
			g.store.ForgetConflicts(b.ID)
			b.DecideWhy, b.LastError = why, why
			b.forgetIssueDirect()
			g.store.SetCommentMark(b.Repo, b.Issue, operatorRetryMark, CommentMark{})
			g.store.SetCommentMark(b.Repo, b.Issue, escalationMarker, CommentMark{})
			return s.send("decider", nil)
		} else if parkedFor := g.oldPostDue(b, is); parkedFor != "" {
			// Once per item, also when no ruling comes of it.
			g.store.SetCommentMark(b.Repo, b.Issue, oldPostMark, CommentMark{At: time.Now().Unix()})
			log.Printf("%s: %s: the decider rules again", b.ID, oldPostWhy)
			b.LastError = parkedFor // not the error of a ruling that failed since
			return s.ruleAgain(ctx, oldPostWhy+". Its text must not be posted as it stands. If the post is still needed, ESCALATE again with a new post.")
		} else if why := g.parkWatch(ctx, b, is); why != "" {
			log.Printf("%s: %s: the decider rules again", b.ID, why)
			b.forgetIssueDirect()
			return s.ruleAgain(ctx, why+"; rule again on the state of today. ESCALATE again only if a person must still act.")
		} else if g.operatorRetryDue(b, is) {
			return s.ruleAgain(ctx, unansweredWhy+"; rule again on the state of today. If the old obstacle is still there, prefer a step that agents can take (DIRECT, RUN, WAIT_UNTIL or CLOSE_ISSUE). ESCALATE again only if a person must act.")
		} else if pr != nil && quorumParked(b.parkedWhy()) && g.unparkForQuorum(ctx, b, is, pr) {
			s.needsHuman = false
		} else if pr != nil && g.releaseApproved(ctx, b, is, pr) {
			return rest()
		} else if pr != nil && (b.MergeWait != "" || mergeOnly(b.LastError)) {
			return decided(g.keepMergeable(ctx, b, is, pr))
		} else if !gateParked(b.LastError) || pr == nil {
			return rest()
		}
	}
	return nil
}

// ruleAgain sends a parked item, which stays parked, to the decider with fresh
// ruling and failure-streak RUN budgets. It runs on its own, so RunsTotal stays:
// only a merge (see countMergedRound) or a person refreshes that loop guard.
func (s *itemStep) ruleAgain(ctx context.Context, why string) *outcome {
	g, b := s.g, s.b
	b.DecideWhy = why + " The earlier reason:\n" + trunc(b.LastError, 3000)
	b.Retries, b.BackoffUntil, b.Decisions, b.RunsUsed, b.MergedOpenRounds, b.MalformedNoChange = 0, 0, 0, 0, 0, 0
	b.ConflictRounds, b.ConflictUnproven = 0, 0
	g.store.ForgetConflicts(b.ID)
	return decided(g.askDecider(ctx, b, s.issue, s.pr))
}

func (s *itemStep) sendTriageDecision(ctx context.Context) *outcome {
	g, b, is, pr := s.g, s.b, s.issue, s.pr
	if b.Stage == StActionable && pr == nil && !s.needsHuman && b.Decisions == 0 && b.Direction == "" && b.DecideWhy == "" &&
		g.deciderOn() && g.cfg.Intake.Decision != "" && hasLabel(is.Labels, g.cfg.Intake.Decision) {
		b.Stage, b.DecideWhy = StNeedsHuman, triageDecision
		if g.store.afterMergeStep(b.Repo, b.Issue) {
			b.DecideWhy = afterMergeWhy
		}
	}
	return nil
}

func (s *itemStep) parkStalled(ctx context.Context) *outcome {
	g, b, is, pr := s.g, s.b, s.issue, s.pr
	if (b.Stage == StPROpen || b.Stage == StFixing || b.Stage == StMergeReady) && pr != nil && !g.running(b.ID) {
		coolingWait := b.LastError == errLimit.Error() || strings.HasPrefix(b.LastError, errLimit.Error()+":")
		if d := g.store.InStageFor(b.ID); d > stallAfter && !coolingWait {
			why := fmt.Sprintf("stalled in %s for %s with no progress", b.Stage, d.Round(time.Minute))
			if b.LastError != "" {
				why += "; last error: " + b.LastError
			}
			log.Printf("%s: %s", b.ID, why)
			return decided(g.park(ctx, b, is, pr, why))
		}
	}
	return nil
}

// pickUpClosedPR gives an item whose PR was closed, and that nobody was asked
// about, a next step: a ruling, or a person where none can be had.
func (s *itemStep) pickUpClosedPR(ctx context.Context) *outcome {
	g, b, is, pr := s.g, s.b, s.issue, s.pr
	if b.Stage != StNeedsHuman || b.Escalated || b.DecideWhy != "" || b.LastError != closedPRWhy || s.needsHuman {
		return nil
	}
	if pr != nil { // reopened, or a new one
		b.Stage, b.LastError = StPROpen, ""
		return nil
	}
	if time.Now().Unix() < b.BackoffUntil {
		return rest()
	}
	next, act := g.park(ctx, b, is, nil, "the PR of this item was closed without a merge, and nothing says what comes next. Do not reopen, push to or merge that PR")
	after := ""
	if act {
		after = "the decider rules on it."
	}
	g.status(ctx, "", b, "The PR of this item was closed without a merge.", after)
	return decided(next, act)
}

func (s *itemStep) askDecider(ctx context.Context) *outcome {
	g, b, pr := s.g, s.b, s.pr
	if b.Stage == StNeedsHuman && b.Escalated && !s.needsHuman {
		b.DirectedNoChangeSHA = ""
		// A person took the park label off; an unlisted park never had one. Once
		// only: a RUN that fails to start leaves the item here, with DecideWhy set.
		if b.DecideWhy == "" && !unlistedPark(b) {
			b.RunsUsed, b.RunsTotal = 0, 0
		}
	}
	if b.Stage == StNeedsHuman && !s.needsHuman && pr != nil {
		if n := neededAt(b, pr.Head.SHA); n != nil && (b.Escalated || strings.HasPrefix(b.DecideWhy, noPushHelps) && n.edited(pr)) {
			dropBlocker(b, pr)
			b.DecideWhy = ""
			if !b.Escalated {
				b.Stage, b.LastError = StPROpen, ""
			}
			s.reviewAgain = true
		}
	}
	capRetry := b.Escalated && !s.needsHuman && strings.Contains(b.LastError, parkConflictCap)
	if b.Stage == StNeedsHuman && b.DecideWhy == "" && g.deciderOn() && b.Decisions < g.cfg.Governor.MaxDecisions && decidable(b) && !capRetry && !s.reviewAgain {
		b.DecideWhy = "it was parked for a human: " + b.LastError
	}
	if b.Stage == StNeedsHuman && b.DecideWhy != "" && g.deciderOn() {
		if time.Now().Unix() < b.BackoffUntil {
			return rest()
		}
		return decided(g.askDecider(ctx, b, s.issue, s.pr))
	}
	return nil
}

func (s *itemStep) recheckParkedGate(ctx context.Context) *outcome {
	g, b, is, pr := s.g, s.b, s.issue, s.pr
	if b.Stage == StNeedsHuman && b.Escalated && s.needsHuman && pr != nil && gateParked(b.LastError) && time.Now().Unix() >= b.BackoffUntil {
		b.BackoffUntil = time.Now().Add(gateRecheck).Unix()
		if ci, err := g.forge.CIState(ctx, b.Repo, pr.Base.Ref, pr.Head.SHA); err == nil && ci.State == "success" && !g.proofKeepsPark(b, pr, ci) &&
			!(strings.HasPrefix(b.LastError, parkStuck+" ") && g.stuckHolds(b, pr.Head.SHA, ci)) &&
			!(strings.Contains(b.LastError, failedAfterRerun) && g.redOnHead(ctx, b.Repo, pr.Base.Ref, ci)) {
			if err := g.unlabel(ctx, "", b, is); err == nil {
				why, _, _ := strings.Cut(b.LastError, "\n")
				log.Printf("%s: parked PR #%d passes the merge gate now: back in the pipeline", b.ID, pr.Number)
				b.Retries, b.Escalated, b.LastError, b.BackoffUntil, b.Decisions, b.DecideWhy, b.RunsUsed, b.MalformedNoChange = 0, false, "", 0, 0, "", 0, 0
				b.Stage, s.needsHuman = StPROpen, false
				b.forgetVerifyRefusal()
				dropBlocker(b, pr)
				g.status(ctx, "", b, fmt.Sprintf(
					"🐝 hive-lite: the required checks pass now on %s, so this PR goes back into the pipeline (review, then the merge gate). It was parked because: %s", short(pr.Head.SHA), why), "")
				g.queue(ctx, b, "", false)
			}
		}
	}
	return nil
}

func (s *itemStep) restartReleased(ctx context.Context) *outcome {
	g, b, is, pr := s.g, s.b, s.issue, s.pr
	if b.Stage == StNeedsHuman && b.Escalated && !s.needsHuman {
		if !unlistedPark(b) {
			b.RunsTotal = 0
		}
		b.Retries, b.Escalated, b.LastError, b.BackoffUntil, b.Decisions, b.RunsUsed, b.MalformedNoChange = 0, false, "", 0, 0, 0, 0
		b.resetConflicts()
		b.MergedOpenRounds = 0
		b.moveSteps(stepAsked, "")
		g.store.ForgetConflicts(b.ID)
		b.Direction, b.DirectionPending, b.RefusedChange = "", false, ""
		if assigned(is, g.cfg.Governor.Maintainer) {
			g.queue(ctx, b, "", false)
		}
		b.Stage = StActionable
		if pr != nil {
			b.Stage = StPROpen
		}
	}
	return nil
}

func (s *itemStep) restartReopened(ctx context.Context) *outcome {
	g, b, pr := s.g, s.b, s.pr
	if b.Stage == StClosed && !s.needsHuman && pr == nil && g.store.InStageFor(b.ID) > reopenGrace {
		log.Printf("%s: reopened: starting again", b.ID)
		totalRuns, steps, findings, unpushed := b.RunsTotal, b.carried(), b.MergedFindings, b.pendingFix()
		*b = Bead{ID: b.ID, Ref: b.Ref, Title: b.Title, Repo: b.Repo, Issue: b.Issue, Stage: StActionable, RunsTotal: totalRuns, MergedFindings: findings, UnpushedFix: unpushed}
		b.setOwnerSteps(steps)
	}
	if b.Stage == StMerged && b.OwnerSteps != "" {
		return rest()
	}
	return nil
}

func (s *itemStep) continueAfterMerge(ctx context.Context) *outcome {
	g, b, is := s.g, s.b, s.issue
	if b.Stage == StMerged && !s.needsHuman && b.PR != 0 {
		if !strings.HasPrefix(b.LastError, mergedOpenMark) {
			if err := g.closeAfterMerge(ctx, b); err != nil {
				if !errors.Is(err, errPaused) {
					log.Printf("%s: close the issue after PR #%d: %v", b.ID, b.PR, err)
				}
				return rest()
			}
			b.LastError = fmt.Sprintf("%s%d", mergedOpenMark, b.PR)
			b.BackoffUntil = time.Now().Add(nextPartGrace).Unix()
			return rest()
		}
		if time.Now().Unix() < b.BackoffUntil {
			return rest()
		}
		if b.keepMergedFindings(); b.MergedFindings != "" {
			g.workOnFindings(b)
			return nil
		}
		if g.deciderOn() {
			merged := b.PR
			if b.countMergedRound() {
				b.Decisions, b.Retries = 0, 0
			}
			b.RunsUsed, b.RunsLastSpec = 0, ""
			b.PR, b.HeadSHA, b.StepHeld = 0, "", false
			b.Direction, b.DirectionPending, b.RefusedChange = "", false, ""
			return decided(g.park(ctx, b, is, nil, fmt.Sprintf("PR #%d merged and the issue is still open: is anything left to do (DIRECT), something to run or wait for, or is it done (CLOSE_ISSUE)?", merged)))
		}
		log.Printf("%s: PR #%d merged and the issue is still open: next part", b.ID, b.PR)
		totalRuns := b.RunsTotal
		*b = Bead{ID: b.ID, Ref: b.Ref, Title: b.Title, Repo: b.Repo, Issue: b.Issue,
			Stage: StActionable, LastError: fmt.Sprintf("%s%d", nextPartMark, b.PR), RunsTotal: totalRuns}
	}
	return nil
}

func (s *itemStep) restWhenIdle(ctx context.Context) *outcome {
	b := s.b
	if s.needsHuman || b.Stage == StNeedsHuman || b.Stage == StWaiting || b.Stage == StMerged || b.Stage == StClosed {
		return rest()
	}
	if time.Now().Unix() < b.BackoffUntil {
		return rest()
	}
	return nil
}

func (s *itemStep) workWithoutPR(ctx context.Context) *outcome {
	g, b, is, pr := s.g, s.b, s.issue, s.pr
	if pr == nil {
		if b.PR != 0 {
			p, err := g.forge.GetPR(ctx, b.Repo, b.PR)
			if err != nil && !isNotFound(err) {
				log.Printf("%s: has PR #%d merged? %v", b.ID, b.PR, err)
				return rest()
			}
			if err == nil && p.Merged {
				if !g.stepsBeforeMerged(b) {
					return rest()
				}
				b.mergedHead(p)
				b.Stage = StMerged

				b.resetConflicts()
				return rest()
			}
			if err == nil && p.State == "open" && b.Stage != StActionable && b.Stage != StClaimed {
				log.Printf("%s: PR #%d is open, but not on the list of open PRs: checking again on the next tick", b.ID, b.PR)
				return rest()
			}
		}
		if b.Stage != StActionable && b.Stage != StClaimed {
			b.Stage = StActionable
			// With no PR to lose this is the same work, after a wait or a park.
			if b.PR != 0 {
				b.RefusedChange, b.UnpushedFix = "", ""
			}
			b.PR, b.HeadSHA = 0, ""
			b.clearVerdict()
			g.endPRSteps(b)
		}
		malformedReport := b.MalformedNoChange == 1
		if b.Retries > 0 && baseMismatched(b) {
			// Another run from the same base ends the same way. Only a ruling can change the base.
			if b.Direction != "" || !g.deciderOn() {
				g.escalate(ctx, b, b.LastError)
				return rest()
			}
			return decided(g.park(ctx, b, is, pr, b.LastError))
		}
		if b.Retries > 0 && alreadyDone(b) && g.deciderOn() {
			return decided(g.park(ctx, b, is, pr, alreadyDoneWhy+"the worker reports the issue is already satisfied on the default branch and made no change: "+b.LastError))
		}
		if b.Retries > 0 && strings.Contains(b.LastError, errNoChange.Error()) && !malformedReport && g.deciderOn() {
			if b.Direction != "" {
				// The decider rules on the report, but may not DIRECT again (refuseDirect).
				b.DirectedNoChangeSHA = directedOnIssue
				return decided(g.park(ctx, b, is, pr, directedNoChangeWhy(directedOnIssue)+b.LastError))
			}
			if b.Decisions < g.cfg.Governor.MaxDecisions {
				return decided(g.park(ctx, b, is, pr, "the worker made no change: "+b.LastError))
			}
		}
		if b.Retries >= g.cfg.Governor.MaxRetries && !malformedReport {
			return decided(g.park(ctx, b, is, pr, "the worker failed "+fmt.Sprint(b.Retries)+" times: "+b.LastError))
		}
		if s.load == "drain" {
			b.heldByPRCap = true
			return rest()
		}
		return s.send("worker", nil)
	}
	return nil
}

func (s *itemStep) followHead(ctx context.Context) *outcome {
	g, b, pr := s.g, s.b, s.pr
	if err := leavePR(ctx, g.forge, b, pr.Number); err != nil {
		log.Printf("%s: PR #%d waits: %v", b.ID, pr.Number, err)
		return rest()
	}
	b.PR = pr.Number
	b.forgetIssueDirect()
	b.StepHeld = false // back in the pipeline: the merge gate holds it again if need be
	if g.roles.headLags(b.ID, pr.Head.SHA) {
		return rest()
	}
	if g.contrib != nil && g.store.ConflictPushed(b.ID, pr.Number, pr.Head.SHA) {
		b.countConflict(true)
	}
	b.newHead(pr.Head.SHA)
	if b.ConflictUnproven > 0 {
		if p, err := g.forge.GetPR(ctx, b.Repo, pr.Number); err == nil && p.Head.SHA == pr.Head.SHA && p.mergesCleanly() {
			b.proveConflicts()
		}
	}
	if b.Stage == StActionable || b.Stage == StClaimed {
		b.Stage = StPROpen
	}
	return nil
}

// retryQuorumDeadlock comes before any fix round: the count stands only when the
// escalation did not park the item.
func (s *itemStep) retryQuorumDeadlock(ctx context.Context) *outcome {
	if s.pr != nil && s.g.quorumDeadlock(ctx, s.b, s.pr) {
		return rest()
	}
	return nil
}

// newHead records the head of b's PR: what failed at another one says nothing of it.
func (b *Bead) newHead(sha string) {
	if sha == b.HeadSHA {
		return
	}
	b.HeadSHA = sha
	if strings.Contains(b.LastError, errNoChange.Error()) || reviewFails(b.LastError) > 0 {
		b.LastError, b.MalformedNoChange = "", 0
	}
}

func (s *itemStep) leaveInMergeQueue(ctx context.Context) *outcome {
	b, pr := s.b, s.pr
	if b.Stage == StMergeReady && queued(b, pr.Head.SHA) && s.inQueue() {
		return rest()
	}
	return nil
}

func (s *itemStep) awaitEditedChecks(ctx context.Context) *outcome {
	g, b, pr := s.g, s.b, s.pr
	w := b.editedAt(pr.Head.SHA)
	if w == nil {
		return nil
	}
	if s.inQueue() {
		return rest()
	}
	b.Stage = StPROpen
	if lost := g.awaitEdited(ctx, b, pr, w); lost != "" {
		return decided(g.park(ctx, b, s.issue, pr, lost))
	}
	return rest()
}

// baseMergedCap says why no conflict round may run at the PR's head any more: max_retries
// of them found the base already merged in, so another one cannot push either. Only a new
// head or a base that moved since gives a round something to do; a release does not.
// It asks git for the base's tip, as the rounds do: GitHub's compare can call a head behind
// that already holds its base, and would then let the rounds repeat without end.
func (g *Governor) baseMergedCap(ctx context.Context, b *Bead, pr *PRState) string {
	n, merged := b.baseMergedRounds(pr.Head.SHA)
	if n < g.cfg.Governor.MaxRetries {
		return ""
	}
	if tip, err := g.roles.git.RemoteTip(ctx, b.Repo, pr.Base.Ref); err != nil {
		log.Printf("%s: no more conflict rounds at %s: the tip of %s is unknown: %v", b.ID, short(pr.Head.SHA), pr.Base.Ref, err)
	} else if tip != merged {
		return ""
	}
	return fmt.Sprintf("%s (%d rounds at the unchanged head %s). Another round cannot push anything: the PR needs a new head, or GitHub has to compute its mergeability again", errBaseMerged, n, short(pr.Head.SHA))
}

func (g *Governor) baseMergedLoop(ctx context.Context, b *Bead, pr *PRState) bool {
	why := g.baseMergedCap(ctx, b, pr)
	if why == "" {
		return false
	}
	if g.deciderOn() && b.Decisions < g.cfg.Governor.MaxDecisions {
		b.Stage, b.DecideWhy, b.LastError = StNeedsHuman, why, why
		return true
	}
	g.escalate(ctx, b, why)
	return true
}

const (
	maxMergedOpenRounds = 30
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
	case g.conflictRunsSpent(b):
		why = fmt.Sprintf("%d %s: the base keeps moving, and the PR conflicts again each time before it can merge, also after rounds that resolved the conflict (last head %s). Another round will not help: merge it sooner after a round, use a merge queue, or hold the other changes to the same files", b.ConflictRuns, parkConflictCap, short(sha))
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

func (g *Governor) conflictRunsSpent(b *Bead) bool {
	return b.ConflictRuns >= conflictRunsFactor*g.cfg.Governor.MaxRetries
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

// conflictRunsFactor bounds all conflict rounds of a PR, also those a mergeable head proved.
const conflictRunsFactor = 10

const stallAfter = 6 * time.Hour

const reopenGrace = 10 * time.Minute

func (g *Governor) gateConflict(ctx context.Context, b *Bead, pr *PRState) bool {
	sha := pr.Head.SHA
	if g.conflictCapped(ctx, b, sha) || g.baseMergedLoop(ctx, b, pr) {
		return false
	}
	if !strings.HasPrefix(b.LastError, errBaseMerged) {
		b.Retries = 0
	}
	b.Stage, b.BackoffUntil = StPROpen, 0
	g.markConflict(b, sha)
	return true
}
