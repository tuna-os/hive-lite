package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

func (s *itemStep) fix(ctx context.Context, fb *Feedback) *outcome {
	g, b, is, pr := s.g, s.b, s.issue, s.pr
	if s.inQueue() {
		return rest()
	}
	// What a shared re-run carries says nothing of a round with more to answer.
	if !fb.ciOnly() && carriesNoChange(b) {
		b.LastError, b.MalformedNoChange = "", 0
	}
	malformedReport := b.MalformedNoChange == 1
	directed := ""
	if b.DirectionPending {
		directed = directedNoChangeWhy(pr.Head.SHA)
	}
	ran := b.Retries > 0 || conflictNoChange(b, pr.Head.SHA)
	// The worker saw a base merge that this head lacks: what it reported does not
	// show that the head satisfies the feedback, and a DIRECT on it stays open.
	lacksMerge := strings.Contains(b.LastError, mergeNotPushed) || strings.Contains(b.LastError, mergeUnfinished)
	if ran && b.DirectionPending && !malformedReport && !lacksMerge && strings.Contains(b.LastError, errNoChange.Error()) {
		b.DirectedNoChangeSHA = pr.Head.SHA
	}
	if ran && fb.ciOnly() && g.rerunUnchanged(ctx, b, pr, slices.Concat(fb.Checks, fb.Behind)) {
		return rest()
	}
	// The re-run did not help: no second worker is sent for this head.
	reran := fb.ciOnly() && carriesNoChange(b) && rerunTried(b, pr.Head.SHA)
	if reran {
		directed += failedAfterRerun + " "
	}
	if ran && alreadyDone(b) && !lacksMerge && g.deciderOn() {
		return decided(g.park(ctx, b, is, pr, alreadyDoneWhy+directed+"the worker reports this PR's head already satisfies the feedback ("+fb.Why+") and made no change: "+b.LastError))
	}
	if ran && strings.Contains(b.LastError, errNoChange.Error()) && !malformedReport && (g.deciderOn() || reran) {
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
		if lacksMerge {
			why += "\n\nLast error: " + trunc(b.LastError, 1500)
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
	// A fix round for anything else ends the PR's conflict turn.
	if fb.Why != "conflict" {
		b.ConflictTurn = ""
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
		if hold := g.conflictHold(ctx, b, pr); hold != nil {
			switch fb, now := s.pendingWork(ctx); {
			case fb != nil:
				// Before the mark, which would hide how the last such round ended.
				return s.fix(ctx, fb)
			case !now:
				hold()
				g.markConflict(b, pr.Head.SHA)
				// Not merge-ready: it conflicts, and nothing may wait for it.
				b.Stage = StPROpen
				return rest()
			}
		}
		g.markConflict(b, pr.Head.SHA)
	}
	o := s.fix(ctx, &Feedback{Why: "conflict", Cause: cause})
	if o.act && o.next.role == "worker" {
		b.ConflictTurn = turnMark(pr.Number, turnRuns, pr.Head.SHA)
	}
	return o
}

// pendingWork is what a hold of the conflict round must not delay. fb is a fix round that
// merges the base itself, so it runs in its place. now says that the conflict round runs
// after all: what waits needs a new head, or a round that leaves the conflict in place.
// Feedback that cannot be read counts as waiting.
func (s *itemStep) pendingWork(ctx context.Context) (fb *Feedback, now bool) {
	g, b, pr := s.g, s.b, s.pr
	if b.DirectionPending {
		return &Feedback{Why: "decision", Verdict: b.Direction}, false
	}
	hr, err := g.forge.HumanChangesRequest(ctx, b.Repo, pr.Number)
	if err != nil {
		return nil, true
	}
	if hr != nil && hr.ID != b.HumanReviewID {
		return &Feedback{Why: "human", Human: hr}, false
	}
	// A CI round does not merge the base in.
	if b.CIHandledSHA != pr.Head.SHA {
		if len(refusedChecks(b, pr.Head.SHA)) > 0 {
			return nil, true
		}
		if ci, err := g.forge.CIState(ctx, b.Repo, pr.Base.Ref, pr.Head.SHA); err != nil || ci.State == "failure" {
			return nil, true
		}
	}
	switch {
	case b.ReviewSHA != pr.Head.SHA || b.Verdict != "REQUEST_CHANGES":
		return nil, false
	case neededAt(b, pr.Head.SHA) != nil:
		return nil, true
	}
	// An early review is of a head whose CI may still run: its findings wait.
	if g.cfg.Governor.EarlyReview {
		switch ci, err := g.forge.CIState(ctx, b.Repo, pr.Base.Ref, pr.Head.SHA); {
		case err != nil:
			return nil, true
		case ci.State == "pending":
			return nil, false
		}
	}
	return &Feedback{Why: "review", Verdict: b.VerdictBody}, false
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
	// Without an e2e_proof entry the gate is known by its name on the head, where
	// it need not be required.
	head, _ := g.cfg.proofGate(b.Repo, s.ci.HeadFailures).split(s.ci.HeadFailures)
	behind := g.forge.behindGate(ctx, b.Repo, pr.Base.Ref, gating, head)
	// A gate that only collects results reads alike on every PR, so the jobs
	// behind it must be shared too.
	red := slices.Concat(failed, behind)
	// Before updateStale, which may move the head: this records the failures.
	shared, nearly := g.sharedFailures(ctx, b, pr, red)
	if s.ciUnread {
		// The jobs behind a gate are unknown, so the gate alone would count.
		shared, nearly = nil, nil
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
	if o := s.retrySharedFailure(ctx, failed, behind, shared, nearly); o != nil {
		return o
	}
	fb := &Feedback{Why: "ci", Checks: failed, Behind: behind, Shared: shared}
	// An early review of this head goes with the failed checks: one push answers both.
	// One that only has needs asks for what no push can supply.
	if g.cfg.Governor.EarlyReview && b.ReviewSHA == pr.Head.SHA && b.Verdict == "REQUEST_CHANGES" && neededAt(b, pr.Head.SHA) == nil {
		fb.Verdict = b.VerdictBody
	}
	return s.fix(ctx, fb)
}
