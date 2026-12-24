package main

import (
	"context"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"
)

// conflictHoldMax is the longest that one head's conflict round waits for other PRs. It is
// below stallAfter, so parkStalled never parks an item for this wait.
const conflictHoldMax = 2 * time.Hour

// maxPRFiles is where PRFiles stops: a list that long may be cut off.
const maxPRFiles = 300

// holdConflict holds the conflict round at pr's head if it has a reason to wait, and says
// whether it did.
func (g *Governor) holdConflict(ctx context.Context, b *Bead, pr *PRState) bool {
	hold := g.conflictHold(ctx, b, pr)
	if hold != nil {
		hold()
	}
	return hold != nil
}

// conflictHold is the hold that the conflict round at pr's head can take, or nil: a round
// now would have to be repeated while another PR that changes the same files is about to
// merge. Only calling it records and logs the hold, so a caller that starts a round after
// all leaves no trace of one. ConflictHold keeps the head, when its wait began, and the PR
// it waits for.
func (g *Governor) conflictHold(ctx context.Context, b *Bead, pr *PRState) (hold func()) {
	var head string
	var since int64
	var on int
	if n, _ := fmt.Sscan(b.ConflictHold, &head, &since, &on); n != 3 || head != pr.Head.SHA {
		since, on = time.Now().Unix(), 0
	}
	if time.Since(time.Unix(since, 0)) >= conflictHoldMax {
		return nil
	}
	blocker := g.overtakes(ctx, b, pr, on)
	if blocker == 0 {
		return nil
	}
	return func() {
		// A parked item keeps its age in its person's queue.
		if on == 0 && b.Stage != StNeedsHuman {
			if err := g.store.RestartStage(b.ID); err != nil {
				log.Printf("%s: restart its stage: %v", b.ID, err)
			}
		}
		if blocker != on {
			log.Printf("%s: PR #%d conflicts with its base: its conflict round waits for PR #%d, which changes the same files and is about to merge (at most until %s)",
				b.ID, pr.Number, blocker, time.Unix(since, 0).Add(conflictHoldMax).UTC().Format(time.RFC3339))
		}
		b.ConflictHold = fmt.Sprintf("%s %d %d", pr.Head.SHA, since, blocker)
	}
}

// heldFor is the PR that b's held conflict round waits for.
func (b *Bead) heldFor() (pr int) {
	var head string
	var since int64
	_, _ = fmt.Sscan(b.ConflictHold, &head, &since, &pr)
	return pr
}

// overtakes is the number of a PR that is about to merge into pr's base and changes a
// file that pr changes, or 0. It prefers last. Whatever cannot be read holds nothing.
func (g *Governor) overtakes(ctx context.Context, b *Bead, pr *PRState, last int) int {
	ready, err := g.store.Beads("repo = ? AND stage = ? AND id != ?", b.Repo, StMergeReady, b.ID)
	if err != nil {
		return 0
	}
	slices.SortStableFunc(ready, func(x, y *Bead) int {
		switch last {
		case x.PR:
			return -1
		case y.PR:
			return 1
		}
		return 0
	})
	var mine []string
	for _, o := range ready {
		if !g.aboutToMerge(ctx, o, pr.Base.Ref) {
			continue
		}
		if mine == nil {
			var n int
			if mine, n, err = g.forge.prPaths(ctx, b.Repo, pr.Number); err != nil || n == 0 || n >= maxPRFiles {
				return 0
			}
		}
		theirs, n, err := g.forge.prPaths(ctx, o.Repo, o.PR)
		if err != nil || n >= maxPRFiles {
			continue
		}
		if slices.ContainsFunc(theirs, func(f string) bool { return slices.Contains(mine, f) }) {
			return o.PR
		}
	}
	return 0
}

// aboutToMerge says whether the merge-ready item o is approved or queued, and nothing
// known keeps its PR from merging into base. A dirty PR never is, so two PRs that both
// conflict never wait for each other.
func (g *Governor) aboutToMerge(ctx context.Context, o *Bead, base string) bool {
	if o.PR == 0 || o.Verdict != "APPROVE" || o.ReviewSHA != o.HeadSHA || o.BackoffUntil > time.Now().Unix() || o.LastError == heldReason {
		return false
	}
	p, err := g.forge.GetPR(ctx, o.Repo, o.PR)
	if err != nil || p.State != "open" || p.Draft || p.Head.SHA != o.HeadSHA || p.Base.Ref != base ||
		p.MergeableState == "dirty" || hasHold(g.cfg, p.Labels) {
		return false
	}
	in, open, _, err := g.forge.QueueState(ctx, o.Repo, o.PR)
	if err != nil || !open {
		return false
	}
	return in || g.gateWouldMerge(ctx, o, p)
}

// gateWouldMerge says whether nothing known stops the merge gate from merging or queueing
// o's approved PR, which is not in the queue. The gate leaves some such items merge-ready.
func (g *Governor) gateWouldMerge(ctx context.Context, o *Bead, p *PRState) bool {
	// One that was queued and no longer is has left the queue. "merge: " is a merge that
	// GitHub refused.
	if g.cfg.mode() == "advisory" || g.store.Paused("merge") || o.openSteps(declaredStep.holds) != "" ||
		strings.HasPrefix(o.LastError, queuedPrefix) || strings.HasPrefix(o.LastError, queueCauseMark) ||
		strings.HasPrefix(o.LastError, mergeRefusedMark) {
		return false
	}
	ci, err := g.forge.CIState(ctx, o.Repo, p.Base.Ref, p.Head.SHA)
	if err != nil || ci.State != "success" || (rerunTried(o, p.Head.SHA) && !ci.Idle) ||
		(ci.Ungated && !ruledMerge(o, p.Head.SHA)) || g.missingProof(o.Repo, p.Labels, ci) != "" {
		return false
	}
	switch {
	case g.cfg.requiredChecksOnly(o.Repo) || ci.HeadState == "success":
		return true
	case ci.HeadState != "failure":
		return false
	}
	// A check that is red on the base too does not stop the gate.
	return len(g.forge.notOnBase(ctx, o.Repo, p.Base.Ref, ci.HeadFailures)) == 0
}
