package main

import (
	"context"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"
)

func (s *itemStep) resolveConflict(ctx context.Context) *outcome {
	b, pr := s.b, s.pr
	if conflicted(b, pr.Head.SHA) || conflictNoChange(b, pr.Head.SHA) {
		return s.conflictRound(ctx, "")
	}
	return nil
}

func (s *itemStep) fixRefusedChecks(ctx context.Context) *outcome {
	g, b, pr := s.g, s.b, s.pr
	if names := refusedChecks(b, pr.Head.SHA); len(names) > 0 && b.CIHandledSHA != pr.Head.SHA {
		if s.inQueue() || g.awaitProof(ctx, b, pr, s.proof) {
			return rest()
		}
		failed := g.matchingFailedChecks(ctx, b.Repo, pr.Head.SHA, names)
		if o := s.rerunEndedByCluster(ctx, failed); o != nil {
			return o
		}
		// readCI has not run yet, and a gate's jobs are found on the head.
		state, err := g.forge.CIState(ctx, b.Repo, pr.Base.Ref, pr.Head.SHA)
		s.ci, s.ciUnread = state, err != nil
		return s.ciFix(ctx, failed)
	}
	return nil
}

func (s *itemStep) followDirections(ctx context.Context) *outcome {
	g, b, pr := s.g, s.b, s.pr
	if b.DirectionPending {
		return s.fix(ctx, &Feedback{Why: "decision", Verdict: b.Direction})
	}
	if hr, err := g.forge.HumanChangesRequest(ctx, b.Repo, pr.Number); err == nil && hr != nil && hr.ID != b.HumanReviewID {
		return s.fix(ctx, &Feedback{Why: "human", Human: hr})
	}
	return nil
}

func (s *itemStep) readCI(ctx context.Context) *outcome {
	g, b, pr := s.g, s.b, s.pr
	state, err := g.forge.CIState(ctx, b.Repo, pr.Base.Ref, pr.Head.SHA)
	if err != nil {
		return rest()
	}
	s.ci = state
	if (s.ci.State == "pending" || s.ci.State == "none") && !anyReported(s.ci.Checks) {
		if p, err := g.forge.GetPR(ctx, b.Repo, pr.Number); err == nil && p.MergeableState == "dirty" {
			return s.conflictRound(ctx, " and has no checks")
		}
	}
	return nil
}

func (s *itemStep) clearStuckChecks(ctx context.Context) *outcome {
	g, b, pr := s.g, s.b, s.pr
	if g.stuckHolds(b, pr.Head.SHA, s.ci) {
		if s.inQueue() || g.awaitProof(ctx, b, pr, s.proof) {
			return rest()
		}
		b.Stage = StPROpen
		if g.clearStuck(ctx, b, pr, s.ci) {
			return rest()
		}
		if s.ci.State == "success" && neededAt(b, pr.Head.SHA) == nil && !g.cfg.requiredChecksOnly(b.Repo) {
			red := slices.DeleteFunc(slices.Clone(s.ci.HeadFailures), func(c CheckRun) bool { return c.Conclusion == "pending" })
			s.ci.Failed = g.forge.notOnBase(ctx, b.Repo, pr.Base.Ref, red)
		}
		if len(s.ci.Failed) == 0 || b.CIHandledSHA == pr.Head.SHA {
			beside := "nothing else runs there"
			if len(s.ci.Failed) > 0 {
				names := make([]string, len(s.ci.Failed))
				for i, c := range s.ci.Failed {
					names[i] = c.Name
				}
				beside = "what failed beside it was already acted on at this head (" + strings.Join(names, ", ") + ")"
			}
			c := s.ci.Stuck[0]
			g.escalate(ctx, b, fmt.Sprintf("%s %q has been %s since %s on %s and hive-lite could not clear it, and %s: re-run or cancel its workflow run, or check that its runners exist", parkStuck, c.Name, c.Status, c.Since, short(pr.Head.SHA), beside))
			return rest()
		}
		s.ci.State = "failure"
	} else if s.ci.State == "failure" && b.StuckMark == cancelMark(pr.Head.SHA) && b.CIHandledSHA != pr.Head.SHA {
		if s.inQueue() || g.awaitProof(ctx, b, pr, s.proof) || g.clearStuck(ctx, b, pr, s.ci) {
			return rest()
		}
	}
	return nil
}

func (s *itemStep) fixConflictBehindRedCI(ctx context.Context) *outcome {
	g, b, pr := s.g, s.b, s.pr
	if s.ci.State == "failure" && b.CIHandledSHA != pr.Head.SHA {
		if p, err := g.forge.GetPR(ctx, b.Repo, pr.Number); err == nil && p.MergeableState == "dirty" {
			// The round moves the head, which takes the failures off GitHub's list.
			g.recordFailures(ctx, b.Repo, pr.Base.Ref, pr.Number, pr.Head.SHA, s.ci.HeadFailures)
			return s.conflictRound(ctx, " and its checks failed")
		}
	}
	return nil
}

func (s *itemStep) actOnCI(ctx context.Context) *outcome {
	g, b, is, pr := s.g, s.b, s.issue, s.pr
	switch s.ci.State {
	case "pending":
		b.Stage = StPROpen
		if name := missingRequired(s.ci); name != "" && g.store.InStageFor(b.ID) > requiredGrace {
			if p, err := g.forge.GetPR(ctx, b.Repo, pr.Number); err == nil && p.MergeableState == "dirty" {
				return s.conflictRound(ctx, fmt.Sprintf(" and %q never reported", name))
			}
			g.escalate(ctx, b, fmt.Sprintf("%s %q never reported on %s while every other check finished; the branch rule may name a check no workflow runs any more", parkNoRequired, name, short(pr.Head.SHA)))
			return rest()
		}
		// Only the review starts early: what it says waits for CI to finish.
		if g.cfg.Governor.EarlyReview && b.ReviewSHA != pr.Head.SHA {
			return s.review(ctx)
		}
		return rest()
	case "failure":
		if b.CIHandledSHA != pr.Head.SHA {
			if s.inQueue() || g.awaitProof(ctx, b, pr, s.proof) {
				return rest()
			}
			if ids := g.forge.CancelledOnly(ctx, b.Repo, s.ci.Failed); len(ids) > 0 {
				if rerunTried(b, pr.Head.SHA) {
					if g.deciderOn() && b.Decisions < g.cfg.Governor.MaxDecisions {
						b.CIHandledSHA = pr.Head.SHA
						return decided(g.park(ctx, b, is, pr, "CI failed again after hive-lite re-ran the cancelled jobs on this head"))
					}
				} else if g.rerunRuns(ctx, b, pr, ids, "CI failed only through cancelled jobs") {
					return rest()
				}
			}
			if o := s.rerunEndedByCluster(ctx, s.ci.Failed); o != nil {
				return o
			}
			return s.ciFix(ctx, s.ci.Failed)
		}
		return rest()
	case "success":
		// The re-run passed, so what the worker could not change is gone.
		// A red check that is not required leaves the result to the merge gate.
		if s.ci.Idle && carriesNoChange(b) && !g.redOnHead(ctx, b.Repo, pr.Base.Ref, s.ci) {
			b.LastError, b.MalformedNoChange = "", 0
		}
		if strings.HasPrefix(b.LastError, sharedWaitMark) {
			b.LastError = ""
		}
	}
	return nil
}

func (s *itemStep) rerunEndedByCluster(ctx context.Context, failed []CheckRun) *outcome {
	g, b, pr := s.g, s.b, s.pr
	names := pacInfraOnly(failed, g.cfg.PaC().Prefix)
	if len(names) == 0 {
		return nil
	}
	checks, why := strings.Join(names, ", "), ""
	switch {
	case rerunTried(b, pr.Head.SHA):
		why = "CI failed again through the cluster (cancelled or timed out) after hive-lite re-ran " + checks + " on this head"
	case g.retestPaC(ctx, b, pr, names, "ended by the cluster"):
		b.LastError = ""
		return rest()
	default:
		why = "the cluster ended " + checks + " (cancelled or timed out) and hive-lite could not post /retest"
	}
	neverRan := s.neverStarted(ctx, failed)
	if neverRan == "" && (!rerunTried(b, pr.Head.SHA) || !g.deciderOn() || b.Decisions >= g.cfg.Governor.MaxDecisions) {
		return nil
	}
	b.CIHandledSHA = pr.Head.SHA
	return decided(g.park(ctx, b, s.issue, pr, why+neverRan))
}

func (s *itemStep) neverStarted(ctx context.Context, failed []CheckRun) string {
	for _, c := range failed {
		if !s.g.forge.pacNeverStarted(ctx, s.b.Repo, c) {
			return ""
		}
	}
	return ". " + neverStartedNote
}

func (s *itemStep) supplyMissingNeeds(ctx context.Context) *outcome {
	g, b, is, pr := s.g, s.b, s.issue, s.pr
	if n := neededAt(b, pr.Head.SHA); n != nil {
		fix := func(fb *Feedback) (candidate, bool) {
			o := s.fix(ctx, fb)
			return o.next, o.act
		}
		if c, ok, review := g.supplyNeeds(ctx, b, is, pr, n, fix); !review {
			return decided(c, ok)
		}
	}
	return nil
}

// GitHub computes mergeability in the background, after the first read that asks for it: an
// "unknown" state is asked about unknownAsks more times per head, unknownWait apart.
const (
	unknownAsks = 3
	unknownWait = 30 * time.Second
)

// conflictsBeforeReview takes GitHub's "dirty" for stale when the head already holds its base's
// tip: a round could merge nothing, so it would only delay the review. In advisory mode a round
// could push nothing. wait says to ask again later, before any review is sent.
func (s *itemStep) conflictsBeforeReview(ctx context.Context) (conflicts, wait bool) {
	g, b, pr := s.g, s.b, s.pr
	if g.cfg.mode() == "advisory" {
		return false, false
	}
	p, err := g.forge.GetPR(ctx, b.Repo, pr.Number)
	if err != nil || p.Head.SHA != pr.Head.SHA {
		return false, false
	}
	if p.MergeableState == "unknown" {
		return false, b.askAgain(pr.Head.SHA)
	}
	if p.MergeableState != "dirty" {
		return false, false
	}
	behind, err := g.forge.BehindBy(ctx, b.Repo, p.Base.Ref, p.Head.SHA)
	return err == nil && behind > 0, false
}

// askAgain counts the waits by head alone, so a moving base cannot restart them.
func (b *Bead) askAgain(sha string) bool {
	var head string
	var n int
	_, _ = fmt.Sscan(b.UnknownAsks, &head, &n)
	if head != sha {
		n = 0
	}
	if n >= unknownAsks {
		log.Printf("%s: mergeability is still unknown at %s after %d asks: reviewing anyway", b.ID, short(sha), n)
		return false
	}
	b.UnknownAsks = fmt.Sprintf("%s %d", sha, n+1)
	b.BackoffUntil = time.Now().Add(unknownWait).Unix()
	log.Printf("%s: mergeability is unknown at %s: waiting before the review (%d of %d)", b.ID, short(sha), n+1, unknownAsks)
	return true
}

func (s *itemStep) review(ctx context.Context) *outcome {
	g, b, is, pr := s.g, s.b, s.issue, s.pr
	if b.ReviewSHA != pr.Head.SHA {
		b.Stage = StPROpen
		if n := reviewFails(b.LastError); n >= g.cfg.Governor.MaxRetries {
			return decided(g.park(ctx, b, is, pr, "the review did not complete: "+b.LastError))
		}
		conflicts, wait := s.conflictsBeforeReview(ctx)
		if wait {
			return rest()
		}
		if conflicts {
			if strings.HasPrefix(b.LastError, errBaseMerged) {
				b.LastError = "" // the base has moved since, so conflictRound must not park for it
			}
			return s.conflictRound(ctx, " before its review")
		}
		return s.send("reviewer", nil)
	}
	if b.Verdict == "REQUEST_CHANGES" {
		return s.fix(ctx, &Feedback{Why: "review", Verdict: b.VerdictBody})
	}
	return nil
}

func (s *itemStep) awaitMergeSignals(ctx context.Context) *outcome {
	g, b, is, pr := s.g, s.b, s.issue, s.pr
	if s.ci.State == "none" {
		b.Stage = StPROpen
		if !pr.CreatedAt.IsZero() && time.Since(pr.CreatedAt) > noCIGrace {
			return decided(g.park(ctx, b, is, pr, parkNoCI+", and hive-lite auto-merges only on green CI: rule whether to merge it"))
		}
		return rest()
	}
	if rerunTried(b, pr.Head.SHA) && !s.ci.Idle {
		b.Stage = StPROpen
		return rest()
	}
	if awaitsProof(b, pr.Head.SHA) {
		if g.awaitProof(ctx, b, pr, s.proof) {
			return rest()
		}
		b.LastError = ""
	}
	return nil
}

func (s *itemStep) markMergeReady(context.Context) *outcome {
	s.b.Stage = StMergeReady
	return rest()
}
