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

// An item that waits only for its owner to merge the PR stays in the queue
// with its label on, and hive-lite keeps the PR mergeable meanwhile: it
// updates the branch, runs conflict rounds and has each new head reviewed.
// PRs #112 and #178 were frozen instead, and by the time the owner looked
// (2026-12-23) main was 76 and 78 commits ahead and both conflicted (#306).

// ownerMerges ends the reason of an escalation that asks only for the merge.
const ownerMerges = "the owner reviews and merges it"

// guardedAsk ends what the decider is asked about a guarded PR (guarded):
// escalating to the owner there means that the owner merges it.
const guardedAsk = ". If the issue's done-when does not need that change, DIRECT the worker to drop it so the rest can merge; if it does, ESCALATE to the owner, who merges guarded paths himself."

// A merge of the base costs a full CI run and a new review, so a PR that is
// merely stale gets one a day. Where the branch rule refuses a PR that is
// behind its base, it gets one an hour.
const (
	mergeWaitUpdate       = 24 * time.Hour
	mergeWaitUpdateStrict = time.Hour
)

// mergeWait is the upkeep of a PR that waits for the owner's merge. It is kept
// apart from the bead's own fields: those say why the item is parked.
type mergeWait struct {
	Why     string `json:"why"`               // the escalation's reason
	Head    string `json:"head"`              // the PR head last seen
	Since   int64  `json:"since"`             // when Head was first seen
	Pending int64  `json:"pending,omitempty"` // when the CI that now runs on Head was first seen, else 0
	Updated int64  `json:"updated,omitempty"` // when the branch last changed or was updated
	Asked   string `json:"asked,omitempty"`   // the head GitHub last agreed to update
	Until   int64  `json:"until,omitempty"`   // no look before then
	Tries   int    `json:"tries,omitempty"`   // failed runs since the PR was last ready
	Err     string `json:"err,omitempty"`     // the last run's error
	Note    string `json:"note,omitempty"`    // what the escalation says of the PR's state
	Noted   string `json:"noted,omitempty"`   // the head that the escalation speaks of
}

// mergeOnly: the escalation asks for nothing but the merge. These are
// hive-lite's own wordings; every other escalation is a decision.
func mergeOnly(lastErr string) bool {
	return strings.HasSuffix(lastErr, ownerMerges) ||
		(strings.HasPrefix(lastErr, "decider: MERGE refused: ") && strings.HasSuffix(lastErr, errGuarded.Error()))
}

func (b *Bead) setMergeWait(mw *mergeWait) {
	raw, _ := json.Marshal(mw)
	b.MergeWait = string(raw)
}

// parkedWhy is why the bead was parked, without what the upkeep added to
// last_error: that may quote a review or an agent.
func (b *Bead) parkedWhy() string {
	mw := &mergeWait{}
	if b.MergeWait != "" && json.Unmarshal([]byte(b.MergeWait), mw) == nil {
		return mw.Why
	}
	return b.LastError
}

// waitsForMergeOnly: a parked item waits for nothing but the owner's merge.
// Builds before #334 dropped merge_wait when the PR merged and kept what the
// upkeep had added to last_error; the escalation's mark has the reason alone.
func (g *Governor) waitsForMergeOnly(b *Bead) bool {
	if mergeOnly(b.parkedWhy()) {
		return true
	}
	_, why, _ := strings.Cut(g.store.CommentMark(b.Repo, b.Issue, escalationMarker).Key, "\x00")
	why, _, _ = strings.Cut(why, "\x00")
	return mergeOnly(why) && strings.HasPrefix(b.LastError, why+"\n\n")
}

// mergedWhileParked settles an item whose PR merged while it was escalated, and
// reports whether it still waits for a person. One that waited only for that
// merge leaves the queue, and the decider is asked what is left. Any other goes
// back to its person: builds before #334 left those in StMerged, where nothing
// read an answer.
func (g *Governor) mergedWhileParked(ctx context.Context, b *Bead, is *Issue, labelled bool) bool {
	if labelled && !g.waitsForMergeOnly(b) {
		// Its time in the queue goes on, so an answer given meanwhile counts.
		since := time.Now().Add(-g.store.InStageFor(b.ID))
		if m := g.store.CommentMark(b.Repo, b.Issue, escalationMarker); m.At != 0 && m.At < since.Unix() {
			since = time.Unix(m.At, 0)
		}
		b.Stage = StNeedsHuman
		if err := g.store.Save(b); err != nil {
			log.Printf("%s: save: %v", b.ID, err)
		} else if err := g.store.setStageSince(b.ID, since); err != nil {
			log.Printf("%s: keep its time in the queue: %v", b.ID, err)
		}
		log.Printf("%s: PR #%d merged, but the item waits for another step: back in the queue", b.ID, b.PR)
		return true
	}
	if labelled {
		if err := g.unlabel(ctx, "", b, is); err != nil {
			log.Printf("%s: PR #%d merged, but the item stays parked: remove its label: %v", b.ID, b.PR, err)
			return true // the next tick tries again
		}
	}
	g.queue(ctx, b, "", false)
	b.Escalated, b.DoneProbe, b.LastError = false, "", ""
	// That escalation is over: a next one gets its own comment, and its ping.
	g.store.SetCommentMark(b.Repo, b.Issue, escalationMarker, CommentMark{})
	g.store.SetCommentMark(b.Repo, b.Issue, operatorRetryMark, CommentMark{})
	log.Printf("%s: PR #%d merged: out of the queue", b.ID, b.PR)
	return false
}

// mergedNote is what to tell the decider about the PR of an item that it gets
// back: "" unless that PR merged while the item was parked. On an error nobody
// knows. The item must then stay as it is until a later tick: ruled on with a
// merged PR still on it, it would count as merged and lose the ruling.
func (g *Governor) mergedNote(ctx context.Context, b *Bead, open *PRState) (string, error) {
	if open != nil || b.PR == 0 || !g.deciderOn() {
		return "", nil
	}
	p, err := g.forge.GetPR(ctx, b.Repo, b.PR)
	if isNotFound(err) {
		return "", nil // no such PR, and a later look will not find it either
	}
	if err != nil {
		return "", fmt.Errorf("has PR #%d merged? %w", b.PR, err)
	}
	if !p.Merged {
		return "", nil
	}
	return fmt.Sprintf("\n\nPR #%d of this item merged while the item waited, and the issue is still open.", b.PR), nil
}

// dropMergedPR takes the PR off the bead if mergedNote found it merged, and
// returns the note.
func (b *Bead) dropMergedPR(note string) string {
	if note != "" {
		b.PR, b.HeadSHA = 0, ""
		b.resetConflicts()
	}
	return note
}

// askDecider hands a parked item to the decider. While GitHub does not say
// whether its PR merged, the question waits in decide_why for the next tick.
func (g *Governor) askDecider(ctx context.Context, b *Bead, is *Issue, pr *PRState) (candidate, bool) {
	note, err := g.mergedNote(ctx, b, pr)
	if err != nil {
		log.Printf("%s: the ruling waits: %v", b.ID, err)
		return candidate{}, false
	}
	b.DecideWhy += b.dropMergedPR(note)
	return candidate{bead: b, issue: is, pr: pr, role: "decider"}, true
}

// keepMergeable takes the next step to keep a parked PR mergeable. The bead
// keeps its stage, its label and its place in the queue whatever happens.
func (g *Governor) keepMergeable(ctx context.Context, b *Bead, is *Issue, pr *PRState) (candidate, bool) {
	sha, now := pr.Head.SHA, time.Now()
	mw := &mergeWait{}
	if b.MergeWait == "" || json.Unmarshal([]byte(b.MergeWait), mw) != nil {
		mw = &mergeWait{Why: b.LastError, Head: sha, Since: now.Unix()}
		if b.ReviewSHA == sha && b.Verdict == "APPROVE" {
			mw.Noted = sha // the escalation itself says that it is approved
		}
	}
	defer func() { b.setMergeWait(mw) }()
	if g.roles.headLags(b.ID, sha) {
		return candidate{}, false
	}
	if mw.Head != sha {
		mw.Head, mw.Since, mw.Updated = sha, now.Unix(), now.Unix()
		mw.Pending, mw.Until = 0, 0
		if reviewFails(mw.Err) > 0 {
			mw.Tries, mw.Err = 0, "" // the reviews of another head
		}
	}
	unproven := fmt.Sprintf("PR #%d is **not ready to merge yet**: its head %s needs a review, and green CI if the repo has CI.", pr.Number, short(sha))
	if mw.Noted != sha {
		// Before anything below can return: what the escalation says is about
		// a head the PR no longer has.
		g.noteMergeWait(ctx, b, mw, unproven)
	}
	if now.Unix() < mw.Until {
		return candidate{}, false
	}
	wait := func(d time.Duration) (candidate, bool) {
		mw.Until = now.Add(d).Unix()
		return candidate{}, false
	}
	p, err := g.forge.GetPR(ctx, b.Repo, pr.Number)
	if err != nil || p.State != "open" || p.Draft || p.Head.SHA != sha || hasHold(g.cfg, p.Labels) {
		return wait(time.Minute)
	}
	if in, open, _, err := g.forge.QueueState(ctx, b.Repo, pr.Number); err != nil || in || !open {
		return wait(time.Minute) // the owner is merging it, or GitHub does not say
	}
	b.PR, b.HeadSHA = pr.Number, sha
	refreshing := fmt.Sprintf("PR #%d is **not ready to merge yet**: hive-lite is merging `%s` into it, and the new head then needs a review, and green CI if the repo has CI.", pr.Number, pr.Base.Ref)
	stuck := func(why string) (candidate, bool) {
		g.noteMergeWait(ctx, b, mw, fmt.Sprintf("hive-lite **could not keep PR #%d mergeable** (head %s): %s", pr.Number, short(sha), why))
		return wait(gateRecheck) // it may clear: a re-run, a push, a moved base
	}
	run := func(role string, fb *Feedback) (candidate, bool) {
		return candidate{bead: b, issue: is, pr: pr, role: role, fb: fb, upkeep: true}, true
	}
	maxTries := g.cfg.Governor.MaxRetries
	ours := pr.Head.Repo != nil && strings.EqualFold(pr.Head.Repo.FullName, b.Repo)
	conflict := func() (candidate, bool) {
		capped := g.conflictCap(b, sha)
		switch {
		case !ours:
			return stuck("it conflicts with its base, and its branch is on a fork that hive-lite does not push to")
		case conflictNoChange(&Bead{LastError: mw.Err}, sha):
			return stuck("it conflicts with its base, and the conflict round made no change: " + mw.Err)
		case capped != "":
			return stuck(capped)
		case mw.Tries >= 2*maxTries || (strings.HasPrefix(mw.Err, errBaseMerged) && mw.Tries >= maxTries):
			return stuck("it conflicts with its base, and the conflict rounds failed: " + mw.Err)
		}
		g.noteMergeWait(ctx, b, mw, refreshing)
		return run("worker", &Feedback{Why: "conflict", Cause: " while it waits for the owner's merge"})
	}

	switch p.MergeableState {
	case "dirty":
		return conflict()
	case "unknown":
		return wait(time.Minute) // GitHub is still working it out
	}
	// A PR that is behind a strict branch rule cannot merge. One that is merely
	// stale still can, so there a failed update is told beside its state.
	const onFork = "it is behind its base, and its branch is on a fork that hive-lite does not push to"
	behind := p.MergeableState == "behind"
	every := mergeWaitUpdate
	if behind {
		every = mergeWaitUpdateStrict
	}
	due := g.store.InStageFor(b.ID) >= every && now.Sub(time.Unix(mw.Updated, 0)) >= every
	notUpdated := ""
	switch n, err := 0, error(nil); {
	case behind && !ours:
		notUpdated = onFork
	case due:
		if n, err = g.forge.BehindBy(ctx, b.Repo, pr.Base.Ref, sha); err != nil {
			notUpdated = "hive-lite could not see how far it is behind its base: " + trunc(err.Error(), 300)
			break
		} else if n == 0 {
			break
		} else if !ours {
			notUpdated = onFork
			break
		}
		err = g.forge.UpdateBranch(ctx, b.Repo, pr.Number, sha)
		if errors.Is(err, errConflict) {
			return conflict()
		}
		if err == nil {
			mw.Updated, mw.Asked = now.Unix(), sha
			log.Printf("%s: PR #%d waits for the owner's merge, %d commits behind %s: updated the branch", b.ID, pr.Number, n, pr.Base.Ref)
			g.noteMergeWait(ctx, b, mw, refreshing)
			return wait(2 * time.Minute) // GitHub makes the new head
		}
		// mw.Updated stays: the next look tries again
		log.Printf("%s: PR #%d is %d behind %s; update-branch: %v", b.ID, pr.Number, n, pr.Base.Ref, err)
		notUpdated = "it is behind its base, and the update of its branch failed: " + trunc(err.Error(), 300)
	case mw.Asked == sha:
		notUpdated = "it was behind its base, and GitHub accepted the update of its branch but made no new head"
	}
	if behind && notUpdated != "" {
		return stuck(notUpdated)
	}

	// The escalation calls a head ready only while its CI (if the repo has any)
	// passes and its review approves it. A head that was ready is looked at
	// again: its checks may run again and fail.
	ci, err := g.forge.CIState(ctx, b.Repo, sha)
	if err != nil {
		return wait(time.Minute)
	}
	if ci.State == "none" && b.ReviewSHA != sha && now.Sub(time.Unix(mw.Since, 0)) < noCIGrace {
		// The checks of a new head register a little after the push. Where the
		// repo has no CI there is nothing to wait for.
		had, err := g.hadChecks(ctx, b, pr)
		if err != nil {
			return wait(time.Minute)
		}
		if had {
			ci.State = "pending"
		}
	}
	if ci.State != "pending" {
		mw.Pending = 0
	} else if mw.Pending == 0 {
		mw.Pending = now.Unix()
	}
	switch {
	case ci.State == "failure":
		return stuck("CI fails there: " + strings.Join(failedCheckNames(ci.Failed), ", "))
	case ci.State == "pending" && now.Sub(time.Unix(mw.Pending, 0)) > stallAfter:
		return stuck(fmt.Sprintf("CI has not finished there in %s", stallAfter))
	case ci.State == "pending":
		g.noteMergeWait(ctx, b, mw, unproven)
		return wait(time.Minute)
	case b.ReviewSHA != sha && reviewFails(mw.Err) >= maxTries:
		return stuck("the review did not complete: " + mw.Err)
	case b.ReviewSHA != sha:
		g.noteMergeWait(ctx, b, mw, unproven)
		return run("reviewer", nil)
	case b.Verdict != "APPROVE":
		return stuck("its review does not approve it:\n\n" + trunc(b.VerdictBody, 3000))
	}
	mw.Tries, mw.Err = 0, ""
	if behind {
		g.noteMergeWait(ctx, b, mw, fmt.Sprintf("PR #%d is **not ready to merge yet**: its head %s is reviewed and approved, but it is behind `%s` again and the branch rule wants it up to date. hive-lite updates it at most once an hour; you can also update it yourself.", pr.Number, short(sha), pr.Base.Ref))
		return wait(gateRecheck)
	}
	ready := fmt.Sprintf("PR #%d is **ready to merge** at %s: that head is reviewed and approved.", pr.Number, short(sha))
	if notUpdated != "" {
		ready += " hive-lite could not bring it up to date, so it may conflict later: " + notUpdated
	}
	if mw.Note != "" || notUpdated != "" { // else the escalation itself says it
		g.noteMergeWait(ctx, b, mw, ready)
	}
	return wait(gateRecheck)
}

// hadChecks says whether checks are to be expected on a new head of the PR: its
// last reviewed head had some. That head has the same change, so path filters
// and pull_request triggers chose the same checks for it; the base branch can
// have checks that no PR gets. Only without a reviewed head does the base tell.
func (g *Governor) hadChecks(ctx context.Context, b *Bead, pr *PRState) (bool, error) {
	ref := b.ReviewSHA
	if ref == "" {
		ref = pr.Base.Ref
	}
	runs, err := g.forge.CheckRuns(ctx, b.Repo, ref)
	if err != nil || len(runs) > 0 {
		return len(runs) > 0, err
	}
	sts, err := g.forge.CommitStatuses(ctx, b.Repo, ref)
	return len(sts) > 0, err
}

// noteMergeWait puts the PR's state into the escalation comment. It edits the
// comment, which notifies nobody, and only when the state changed.
func (g *Governor) noteMergeWait(ctx context.Context, b *Bead, mw *mergeWait, note string) {
	if note == mw.Note {
		mw.Noted = mw.Head
		return
	}
	b.LastError = mw.Why + "\n\n" + note
	if g.writeMergeWait(ctx, b, mw.Why, note) {
		mw.Note, mw.Noted = note, mw.Head // else said again at the next look
	}
}

// writeMergeWait edits the escalation comment to say the PR's state and the
// check that hive-lite runs (probeNote), and marks which check it names.
func (g *Governor) writeMergeWait(ctx context.Context, b *Bead, why, note string) bool {
	body := fmt.Sprintf("%s\n🙋 **hive-lite needs the owner here.** %s\n\n%s\n\n%s", escalationMarker, why, note, mergeWaitHelp(g.cfg.Labels.NeedsHuman))
	probe := probeNote(b)
	if probe != "" {
		body += "\n\n" + probe
	}
	if _, err := g.forge.UpsertComment(ctx, "", b.Repo, b.Issue, escalationMarker, body); err != nil {
		log.Printf("%s: escalation comment: %v", b.ID, err)
		return false
	}
	if m := g.store.CommentMark(b.Repo, b.Issue, escalationMarker); m.ID != 0 {
		who, rest, _ := strings.Cut(m.Key, "\x00")
		reason, _, _ := strings.Cut(rest, "\x00")
		m.Key = who + "\x00" + reason
		if probe != "" {
			m.Key += "\x00" + probe
		}
		g.store.SetCommentMark(b.Repo, b.Issue, escalationMarker, m)
	}
	return true
}

// mergeWaitHelp tells the owner what goes on while the PR waits, and what to do.
func mergeWaitHelp(label string) string {
	return fmt.Sprintf("hive-lite keeps the PR up to date with its base until you merge it, and this comment says when it is not ready. To change course, **comment with your answer** (the decider takes it from there), or remove the `%s` label to let hive-lite try again.", label)
}

// beginUpkeep gives a run for a parked PR the upkeep's own error, tries and
// backoff to work on. The function it returns keeps what the run left of them
// and puts the parked bead's back: the run moves the item nowhere.
func beginUpkeep(b *Bead) (end func()) {
	mw := &mergeWait{}
	_ = json.Unmarshal([]byte(b.MergeWait), mw)
	parked := *b
	b.LastError, b.Retries, b.BackoffUntil, b.MalformedNoChange = mw.Err, mw.Tries, 0, 0
	return func() {
		mw.Err, mw.Tries, mw.Until = b.LastError, b.Retries, b.BackoffUntil
		b.LastError, b.Retries, b.BackoffUntil, b.MalformedNoChange = parked.LastError, parked.Retries, parked.BackoffUntil, parked.MalformedNoChange
		b.Stage, b.DecideWhy, b.Escalated = parked.Stage, parked.DecideWhy, parked.Escalated
		b.setMergeWait(mw)
	}
}
