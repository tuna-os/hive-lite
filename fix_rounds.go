package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

func (s *itemStep) fix(ctx context.Context, fb *Feedback) *outcome {
	g, b, is, pr := s.g, s.b, s.issue, s.pr
	if s.inQueue() {
		return rest()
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
		return decided(g.park(ctx, b, is, pr, alreadyDoneWhy+directed+"the worker reports this PR's head already satisfies the feedback ("+fb.Why+") and made no change: "+b.LastError))
	}
	if ran && strings.Contains(b.LastError, errNoChange.Error()) && !malformedReport && g.deciderOn() {
		why := directed + fmt.Sprintf("the fix round made no change (last feedback: %s): %s", fb.Why, b.LastError)
		if fb.Why == "review" && fb.Verdict != "" {
			why += "\n\nLast review:\n" + trunc(fb.Verdict, 3000)
		}
		return decided(g.park(ctx, b, is, pr, why))
	}
	if fb.Why == "conflict" && g.contrib != nil {
		if n := g.store.ConflictUnpushed(b.ID, pr.Number, pr.Head.SHA); n >= g.cfg.Governor.MaxRetries {
			return decided(g.park(ctx, b, is, pr, fmt.Sprintf("%d conflict rounds went to the PR's author and ended without a push: the PR still conflicts with its base (last head %s)", n, short(pr.Head.SHA))))
		}
	}
	maxTries := g.cfg.Governor.MaxRetries
	if fb.Why == "conflict" {
		maxTries *= 2
	}
	if b.Retries >= maxTries && !malformedReport {
		why := fmt.Sprintf("%d fix rounds did not converge (last feedback: %s)", b.Retries, fb.Why)
		if fb.Why == "review" && fb.Verdict != "" {
			why += "\n\nLast review:\n" + trunc(fb.Verdict, 3000)
		}
		return decided(g.park(ctx, b, is, pr, why))
	}
	if g.contrib != nil && g.contrib.fix(ctx, b, pr, fb) {
		if strings.HasPrefix(b.LastError, adoptRefused) {
			return decided(g.park(ctx, b, is, pr, b.LastError))
		}
		return rest()
	}
	if mergesBase(fb.Why) {
		if p, err := g.forge.GetPR(ctx, b.Repo, pr.Number); err == nil && p.MergeableState == "dirty" {
			if g.conflictCapped(ctx, b, pr.Head.SHA) {
				return rest()
			}
			fb.Dirty = true
		}
	}
	b.Stage = StFixing
	return s.send("worker", fb)
}

func (s *itemStep) conflictRound(ctx context.Context, cause string) *outcome {
	g, b, is, pr := s.g, s.b, s.issue, s.pr
	if s.inQueue() || g.conflictCapped(ctx, b, pr.Head.SHA) {
		return rest()
	}
	if why := g.baseMergedCap(ctx, b, pr); why != "" {
		return decided(g.park(ctx, b, is, pr, why))
	}
	if !conflictNoChange(b, pr.Head.SHA) {
		g.markConflict(b, pr.Head.SHA)
	}
	return s.fix(ctx, &Feedback{Why: "conflict", Cause: cause})
}

func (s *itemStep) ciFix(ctx context.Context, failed []CheckRun) *outcome {
	g, b, is, pr := s.g, s.b, s.issue, s.pr
	p := g.cfg.proofGate(b.Repo, failed)
	gating := failed
	failed, proofRed := p.split(failed)
	own, onBase := g.forge.splitOnBase(ctx, b.Repo, pr.Base.Ref, failed)
	proofOnly := proofRed && len(own) == 0
	if len(onBase) > 0 && len(own) == 0 && !proofOnly {
		names := make([]string, len(onBase))
		for i, c := range onBase {
			names[i] = c.Name
		}
		b.CIHandledSHA = pr.Head.SHA
		return decided(g.park(ctx, b, is, pr, fmt.Sprintf("CI check %s fail on the head and also fail on %s, the PR's base branch: the PR cannot fix them", strings.Join(names, ", "), pr.Base.Ref)))
	}
	if len(onBase) > 0 {
		failed = own
	}
	updated, err := g.updateStale(ctx, b, pr, failed)
	if errors.Is(err, errConflict) {
		return s.conflictRound(ctx, ", so GitHub refused to update its branch")
	}
	if updated {
		return rest()
	}
	if proofOnly {
		return decided(g.park(ctx, b, is, pr, g.proofNeeds(ctx, p, b.Repo, pr)))
	}
	// Without an e2e_proof entry the gate is known by its name on the head, where
	// it need not be required.
	head, _ := g.cfg.proofGate(b.Repo, s.ci.HeadFailures).split(s.ci.HeadFailures)
	behind := g.forge.behindGate(ctx, b.Repo, pr.Base.Ref, gating, head)
	return s.fix(ctx, &Feedback{Why: "ci", Checks: failed, Behind: behind})
}
