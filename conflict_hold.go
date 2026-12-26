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
// merge, or that is ahead of it in line. Only calling it records and logs the hold, so a
// caller that starts a round after all leaves no trace of one. ConflictHold keeps the head,
// when its wait began, and the PR it waits for.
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
			log.Printf("%s: PR #%d conflicts with its base: its conflict round waits for PR #%d, which changes the same files and is ahead of it (at most until %s)",
				b.ID, pr.Number, blocker, time.Unix(since, 0).Add(conflictHoldMax).UTC().Format(time.RFC3339))
		}
		// A round of its own that failed earlier no longer takes it out of the line.
		if !b.hasTurn(pr.Number) {
			b.ConflictTurn = ""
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

// turnMark is the ConflictTurn of a PR whose conflict round started, or failed, at head.
func turnMark(pr int, state, head string) string { return fmt.Sprintf("%d %s %s", pr, state, head) }

const (
	turnRuns   = "round"
	turnFailed = "failed"
)

// hasTurn says whether a conflict round of b's PR started and did not fail since. Such a PR
// stays ahead of those that still wait, also while its new head has CI and a review.
func (b *Bead) hasTurn(pr int) bool {
	return strings.HasPrefix(b.ConflictTurn, fmt.Sprintf("%d %s ", pr, turnRuns))
}

// overtakes is the number of a PR that is ahead of pr, on the same base, and changes a
// file that pr changes, or 0. It prefers last. Whatever cannot be read holds nothing.
func (g *Governor) overtakes(ctx context.Context, b *Bead, pr *PRState, last int) int {
	// A bundle's companion shares the lead's PR, and only the lead says what stops it.
	others, err := g.store.Beads(`repo = ? AND stage IN (?, ?, ?) AND pr_number > 0 AND id != ?
		AND id NOT IN (SELECT bead_id FROM bundles WHERE state = 'open' AND bead_id != lead)`, b.Repo, StPROpen, StFixing, StMergeReady, b.ID)
	if err != nil {
		return 0
	}
	slices.SortStableFunc(others, func(x, y *Bead) int {
		switch last {
		case x.PR:
			return -1
		case y.PR:
			return 1
		}
		return 0
	})
	var mine []string
	for _, o := range others {
		if !g.ahead(ctx, o, b, pr) {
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

// ahead says whether the conflict round of b's PR waits for o's PR. A PR without a conflict
// is ahead when it is about to merge, or has its turn and nothing known stops it. Among PRs
// that conflict, a running round comes first, and the others are in a strict order (a turn,
// then an approval, then the number), so two PRs never wait for each other.
func (g *Governor) ahead(ctx context.Context, o, b *Bead, pr *PRState) bool {
	p, err := g.forge.GetPR(ctx, o.Repo, o.PR)
	if err != nil || p.State != "open" || p.Draft || p.Base.Ref != pr.Base.Ref || hasHold(g.cfg, p.Labels) {
		return false
	}
	head := p.Head.SHA
	approved := o.Verdict == "APPROVE" && o.ReviewSHA == head
	// A marked PR gets a conflict round (resolveConflict) whatever GitHub says of it.
	dirty := p.MergeableState == "dirty" || conflicted(o, head) || conflictNoChange(o, head)
	if approved && !dirty {
		return g.aboutToMerge(ctx, o, pr.Base.Ref)
	}
	if !dirty && !o.hasTurn(o.PR) {
		return false
	}
	if g.cfg.mode() == "advisory" || g.store.Paused("merge") || o.openSteps(declaredStep.holds) != "" {
		return false
	}
	reviewed := o.ReviewSHA == head && o.Verdict == "REQUEST_CHANGES"
	if !dirty {
		if reviewed || g.stopped(ctx, o) {
			return false
		}
		ci, err := g.forge.CIState(ctx, o.Repo, p.Base.Ref, head)
		if err != nil {
			return false
		}
		_, ok := g.checksMayPass(ctx, o, p, ci)
		return ok
	}
	// A change request does not end the wait by itself here: the conflict round may still
	// come before its fix round (otherRoundNext).
	if g.issueStopped(ctx, o) {
		return false
	}
	if g.authors(o.ID, o.PR) {
		// The author's round runs only while its task is leased: hive-lite may be waiting
		// for them, and a retry of a round that pushed nothing holds nothing either.
		return g.store.ConflictLeased(o.ID) && g.store.ConflictUnpushed(o.ID, o.PR, head) == 0
	}
	if p.Head.Repo == nil || !strings.EqualFold(p.Head.Repo.FullName, o.Repo) {
		return false
	}
	// A running round is ahead, whatever is on record for its PR or the other one.
	if g.conflictRunning(o.ID) {
		return true
	}
	// Its own round must be able to run, and be what comes next.
	if o.ConflictTurn == turnMark(o.PR, turnFailed, head) || conflictNoChange(o, head) || g.conflictCap(o, head) != "" ||
		g.otherRoundNext(ctx, o, p, reviewed) || !conflicted(o, head) && !g.roundComes(ctx, o, p, approved) {
		return false
	}
	// A parked PR holds nothing, and neither does one whose author's round at this head
	// pushed nothing, so they go last.
	if b.Stage == StNeedsHuman || g.authors(b.ID, pr.Number) && g.store.ConflictUnpushed(b.ID, pr.Number, pr.Head.SHA) > 0 {
		return true
	}
	// An author's PR whose round is not running holds nothing, so its earlier turn does
	// not put it before one that has started.
	if theirs, ours := o.hasTurn(o.PR), b.hasTurn(pr.Number) && !g.authors(b.ID, pr.Number); theirs != ours {
		return theirs
	}
	if ours := b.Verdict == "APPROVE" && b.ReviewSHA == pr.Head.SHA; approved != ours {
		return approved
	}
	return o.PR < pr.Number
}

// roundComes says whether something still starts the conflict round of o's PR, which has no
// mark. A marked one gets it before anything looks at its checks (resolveConflict).
func (g *Governor) roundComes(ctx context.Context, o *Bead, p *PRState, approved bool) bool {
	// A fix round for something else was chosen.
	if o.Stage == StFixing && !o.hasTurn(o.PR) {
		return false
	}
	head := p.Head.SHA
	ci, err := g.forge.CIState(ctx, o.Repo, p.Base.Ref, head)
	if err != nil {
		return false
	}
	// A refused check gets a CI fix round, which does not merge the base in.
	refused := len(refusedChecks(o, head)) > 0
	switch ci.State {
	case "failure":
		// Failed checks start it once (fixConflictBehindRedCI).
		if !refused && o.CIHandledSHA != head {
			return true
		}
	case "pending":
		// It starts while the checks run, or once they end.
		if !refused {
			return true
		}
	default:
		// The review comes first and starts it.
		if !approved {
			return true
		}
		// Only the merge gate is left to start it. It neither queues such a head again nor
		// gets to see a conflict while GitHub refuses the merge for another reason.
		if strings.HasPrefix(o.LastError, queueCauseMark) || strings.HasPrefix(o.LastError, mergeRefusedMark) {
			return false
		}
	}
	// What is left rules out a merge, and with it the merge gate's round, unless an E2E
	// proof can still turn it around.
	_, ok := g.checksMayPass(ctx, o, p, ci)
	return ok
}

// conflictRunning says whether a worker runs a conflict round for bead.
func (g *Governor) conflictRunning(bead string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	j := g.jobs[bead]
	return j != nil && j.Why == "conflict"
}

// authors says whether the fix rounds of bead's PR go to the contributor who wrote it.
func (g *Governor) authors(bead string, pr int) bool {
	if g.contrib == nil {
		return false
	}
	_, _, n, adopted, ok := g.store.ContribPR(bead)
	return ok && !adopted && n == pr
}

// otherRoundNext says whether o's conflicting PR gets a fix round for a change request or
// a ruling, and not a conflict round, next. reviewed says that a review of its head asks
// for changes.
func (g *Governor) otherRoundNext(ctx context.Context, o *Bead, p *PRState, reviewed bool) bool {
	directed := o.DirectionPending || g.newChangesRequest(ctx, o)
	head := p.Head.SHA
	switch {
	case !directed && !reviewed, o.ConflictTurn == turnMark(o.PR, turnRuns, head):
		return false
	case o.Stage == StFixing && !o.hasTurn(o.PR):
		// That round was chosen, and it ended the turn.
		return true
	case conflicted(o, head):
		// resolveConflict comes before the phases that act on either.
		return false
	case directed:
		return true
	}
	// Failed checks, none at all, or a required one that never reports start the conflict
	// round before the review's findings.
	ci, err := g.forge.CIState(ctx, o.Repo, p.Base.Ref, head)
	if err != nil {
		return true
	}
	failed := ci.State == "failure" && o.CIHandledSHA != head
	silent := (ci.State == "pending" || ci.State == "none") && !anyReported(ci.Checks)
	missing := ci.State == "pending" && missingRequired(ci) != "" && g.store.InStageFor(o.ID) > requiredGrace
	return !failed && !silent && !missing
}

// stopped says whether o's issue or a person keeps hive-lite from taking o's PR to a
// merge: the issue is closed, on hold or parked, or a ruling or a change request waits for
// its fix round. What cannot be read counts as stopped.
func (g *Governor) stopped(ctx context.Context, o *Bead) bool {
	return o.DirectionPending || g.issueStopped(ctx, o) || g.newChangesRequest(ctx, o)
}

// issueStopped says whether o's issue is closed, on hold or parked, or cannot be read.
func (g *Governor) issueStopped(ctx context.Context, o *Bead) bool {
	is, err := g.forge.GetIssue(ctx, o.Repo, o.Issue)
	return err != nil || is.State == "closed" || hasLabel(is.Labels, g.cfg.Labels.Hold) || g.cfg.parkedFor(is.Labels)
}

// newChangesRequest says whether a person's change request on o's PR waits for its fix
// round, or cannot be read.
func (g *Governor) newChangesRequest(ctx context.Context, o *Bead) bool {
	hr, err := g.forge.HumanChangesRequest(ctx, o.Repo, o.PR)
	return err != nil || (hr != nil && hr.ID != o.HumanReviewID)
}

// aboutToMerge says whether o's PR is approved or queued, and nothing known keeps it from
// merging into base. A dirty PR never is: ahead orders those.
func (g *Governor) aboutToMerge(ctx context.Context, o *Bead, base string) bool {
	// The backoff that lets an E2E proof settle stops nothing.
	backedOff := o.BackoffUntil > time.Now().Unix() && o.LastError != "" && o.LastError != proofWaitMark(o.HeadSHA)
	if o.PR == 0 || o.Verdict != "APPROVE" || o.ReviewSHA != o.HeadSHA || backedOff || o.LastError == heldReason {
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
	// GitHub merges a queued PR whatever its issue says.
	return in || (!g.stopped(ctx, o) && g.gateWouldMerge(ctx, o, p))
}

// gateWouldMerge says whether nothing known stops the merge gate from merging or queueing
// o's approved PR, which is not in the queue, at once or when its running checks and E2E
// proof pass.
func (g *Governor) gateWouldMerge(ctx context.Context, o *Bead, p *PRState) bool {
	// One that was queued and no longer is has left the queue. "merge: " is a merge that
	// GitHub refused.
	if g.cfg.mode() == "advisory" || g.store.Paused("merge") || o.openSteps(declaredStep.holds) != "" ||
		strings.HasPrefix(o.LastError, queuedPrefix) || strings.HasPrefix(o.LastError, queueCauseMark) ||
		strings.HasPrefix(o.LastError, mergeRefusedMark) {
		return false
	}
	ci, err := g.forge.CIState(ctx, o.Repo, p.Base.Ref, p.Head.SHA)
	if err != nil || ci.State == "none" || (ci.Ungated && !ruledMerge(o, p.Head.SHA)) {
		return false
	}
	if _, ok := g.checksMayPass(ctx, o, p, ci); !ok {
		return false
	}
	return g.cfg.requiredChecksOnly(o.Repo) || ci.HeadState == "success" || ci.HeadState == "pending" || ci.HeadState == "failure"
}

// checksMayPass says whether nothing at p's head rules out a merge: no check has failed or
// been refused by the gate, and an E2E proof that the PR needs has passed or still can. gate names the proof's check
// while it has not passed, and is "" otherwise.
func (g *Governor) checksMayPass(ctx context.Context, o *Bead, p *PRState, ci CI) (gate string, ok bool) {
	gate = g.missingProof(o.Repo, p.Labels, ci)
	if ci.State == "failure" &&
		(gate == "" || slices.ContainsFunc(ci.Failed, func(c CheckRun) bool { return c.Name != gate })) {
		return gate, false
	}
	if slices.ContainsFunc(refusedChecks(o, p.Head.SHA), func(name string) bool { return name != gate }) {
		return gate, false
	}
	// Where no checks are required, the gate also refuses a red one that is not red on the
	// base too. A proof that can still turn its own gate green is judged below.
	if ci.HeadState == "failure" && !g.cfg.requiredChecksOnly(o.Repo) {
		red := slices.DeleteFunc(slices.Clone(ci.HeadFailures), func(c CheckRun) bool { return c.Name == gate })
		if len(red) > 0 && len(g.forge.notOnBase(ctx, o.Repo, p.Base.Ref, red)) > 0 {
			return gate, false
		}
	}
	if gate == "" {
		return "", true
	}
	reported, others := false, false
	for _, c := range ci.Checks {
		// A commit status is "completed" also while it is pending.
		running := c.Status != "expected" && (c.Status != "completed" || c.Conclusion == "pending")
		switch {
		case c.Name != gate:
			others = others || running
		case running:
			return gate, true
		case c.Status != "expected":
			reported = true
		}
	}
	// A gate that has not reported can follow the other checks, or a head's first ones.
	if !reported && (others || !anyReported(ci.Checks)) {
		return gate, true
	}
	return gate, g.proofComes(ctx, o, p)
}

// proofComes says whether the configured E2E workflow can still turn the gate green at p's
// head: a run of it has not finished, its green run is not yet in the description or the
// gate has had no time to read it, or hive-lite has yet to dispatch it.
func (g *Governor) proofComes(ctx context.Context, o *Bead, p *PRState) bool {
	proof := g.cfg.e2eProof(o.Repo)
	if proof == nil {
		return false
	}
	runs, err := g.forge.RunsAt(ctx, o.Repo, proof.Workflow, p.Head.SHA)
	if err != nil {
		return false
	}
	var green []string
	tested := false
	for _, r := range runs {
		switch {
		case r.Status != "completed":
			return true
		case r.Conclusion == "success" && r.HTMLURL != "":
			green = append(green, r.HTMLURL)
		case r.Conclusion != "cancelled" && r.Conclusion != "skipped" || r.Event == "workflow_dispatch":
			tested = true
		}
	}
	if len(green) > 0 {
		return proof.body(p.Body, green) != p.Body || o.BackoffUntil > time.Now().Unix()
	}
	return !tested && proof.Dispatch && p.Head.Repo != nil && strings.EqualFold(p.Head.Repo.FullName, o.Repo)
}
