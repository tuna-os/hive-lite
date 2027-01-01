package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"
)

const ownerMerges = "the owner reviews and merges it"

const guardedAsk = ". If the issue's done-when does not need that change, DIRECT the worker to drop it so the rest can merge; if it does, ESCALATE to the owner, who merges guarded paths himself."

const (
	mergeWaitUpdate       = 24 * time.Hour
	mergeWaitUpdateStrict = time.Hour
)

type mergeWait struct {
	Why     string `json:"why"`
	Head    string `json:"head"`
	Since   int64  `json:"since"`
	Pending int64  `json:"pending,omitempty"`
	Updated int64  `json:"updated,omitempty"`
	Asked   string `json:"asked,omitempty"`
	Until   int64  `json:"until,omitempty"`
	Tries   int    `json:"tries,omitempty"`
	Err     string `json:"err,omitempty"`
	Note    string `json:"note,omitempty"`
	Noted   string `json:"noted,omitempty"`
	Refused string `json:"refused,omitempty"` // the head whose branch update GitHub refused over a conflict
	// The newest approval there before the last merge that GitHub refused for a code owner's review.
	Approval int64 `json:"approval,omitempty"`
}

func mergeOnly(lastErr string) bool {
	return strings.HasSuffix(lastErr, ownerMerges) ||
		(strings.HasPrefix(lastErr, "decider: MERGE refused: ") && strings.HasSuffix(lastErr, errGuarded.Error()))
}

func (b *Bead) setMergeWait(mw *mergeWait) {
	raw, _ := json.Marshal(mw)
	b.MergeWait = string(raw)
}

func (b *Bead) parkedWhy() string {
	mw := &mergeWait{}
	if b.MergeWait != "" && json.Unmarshal([]byte(b.MergeWait), mw) == nil {
		return mw.Why
	}
	return b.LastError
}

func (g *Governor) waitsForMergeOnly(b *Bead) bool {
	if mergeOnly(b.parkedWhy()) || g.parkedForStep(b) {
		return true
	}
	_, why, _ := strings.Cut(g.store.CommentMark(b.Repo, b.Issue, escalationMarker).Key, "\x00")
	why, _, _ = strings.Cut(why, "\x00")
	return mergeOnly(why) && strings.HasPrefix(b.LastError, why+"\n\n")
}

func (g *Governor) mergedWhileParked(ctx context.Context, b *Bead, is *Issue, labelled bool) bool {
	// Findings that the merge left open are the next round, whatever it was parked for.
	if labelled && !g.waitsForMergeOnly(b) && !b.leavesFindings() {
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
			return true
		}
	}
	g.queue(ctx, b, "", false)
	b.Escalated, b.DoneProbe, b.LastError = false, "", ""
	g.store.SetCommentMark(b.Repo, b.Issue, escalationMarker, CommentMark{})
	g.store.SetCommentMark(b.Repo, b.Issue, operatorRetryMark, CommentMark{})
	log.Printf("%s: PR #%d merged: out of the queue", b.ID, b.PR)
	return false
}

// countMergedRound counts a merged PR of an item whose issue stays open, and
// reports whether it refreshes the item's budgets: only maxMergedOpenRounds do.
// ruleAgain and restartReleased start the count again.
func (b *Bead) countMergedRound() bool {
	if b.MergedOpenRounds >= maxMergedOpenRounds {
		return false
	}
	b.MergedOpenRounds++
	b.RunsTotal = 0
	return true
}

// refreshRunsOnMerge is for a merged PR that leaves b on another way than through
// continueAfterMerge. Its callers take the PR off b, so each merge counts once.
func (b *Bead) refreshRunsOnMerge() {
	b.countMergedRound()
	b.RunsUsed, b.RunsLastSpec = 0, ""
}

func (g *Governor) mergedNote(ctx context.Context, b *Bead, open *PRState) (string, error) {
	if open != nil || b.PR == 0 || !g.deciderOn() {
		return "", nil
	}
	p, err := g.forge.GetPR(ctx, b.Repo, b.PR)
	if isNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("has PR #%d merged? %w", b.PR, err)
	}
	if !p.Merged {
		return "", nil
	}
	// The caller takes the PR off b, and its owner steps would be lost with it.
	if !g.stepsBeforeMerged(b) || b.OwnerSteps != "" {
		return "", fmt.Errorf("PR #%d merged, and its owner steps are filed first", b.PR)
	}
	b.mergedHead(p)
	return fmt.Sprintf("\n\nPR #%d of this item merged while the item waited, and the issue is still open.", b.PR), nil
}

func (b *Bead) dropMergedPR(note string) string {
	if note != "" {
		b.keepMergedFindings()
		b.refreshRunsOnMerge()
		b.PR, b.HeadSHA, b.RefusedChange, b.StepHeld = 0, "", "", false
		b.resetConflicts()
	}
	return note
}

// handOverFindings is asked before a ruling: where b's PR merged over findings,
// they are the next round and no ruling is due. b goes on as a merged item
// (continueAfterMerge, fileMergedFindings). A person's answer is still ruled on.
// It reports whether the caller must not ask the decider now.
func (g *Governor) handOverFindings(ctx context.Context, b *Bead, open *PRState) bool {
	if open != nil || b.PR == 0 || !b.openFindings() && b.MergedFindings == "" || strings.HasPrefix(b.DecideWhy, answeredWhy) {
		return false
	}
	p, err := g.forge.GetPR(ctx, b.Repo, b.PR)
	if isNotFound(err) {
		return false
	}
	if err != nil {
		log.Printf("%s: the ruling waits: has PR #%d merged? %v", b.ID, b.PR, err)
		return true
	}
	if !p.Merged {
		return false
	}
	merged := *b
	merged.mergedHead(p)
	if !merged.leavesFindings() {
		return false
	}
	if !g.stepsBeforeMerged(b) {
		return true
	}
	log.Printf("%s: PR #%d merged over review findings: no ruling is asked", b.ID, b.PR)
	b.mergedHead(p)
	b.Stage, b.DecideWhy, b.WaitUntil, b.WaitThen = StMerged, "", 0, ""
	b.resetConflicts()
	return true
}

func (g *Governor) askDecider(ctx context.Context, b *Bead, is *Issue, pr *PRState) (candidate, bool) {
	if g.handOverFindings(ctx, b, pr) {
		return candidate{}, false
	}
	note, err := g.mergedNote(ctx, b, pr)
	if err != nil {
		log.Printf("%s: the ruling waits: %v", b.ID, err)
		return candidate{}, false
	}
	b.DecideWhy += b.dropMergedPR(note)
	return candidate{bead: b, issue: is, pr: pr, role: "decider"}, true
}

func (g *Governor) keepMergeable(ctx context.Context, b *Bead, is *Issue, pr *PRState) (candidate, bool) {
	sha, now := pr.Head.SHA, time.Now()
	mw := &mergeWait{}
	if b.MergeWait == "" || json.Unmarshal([]byte(b.MergeWait), mw) != nil {
		mw = &mergeWait{Why: b.LastError, Head: sha, Since: now.Unix()}
		if b.ReviewSHA == sha && b.Verdict == "APPROVE" {
			mw.Noted = sha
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
			mw.Tries, mw.Err = 0, ""
		}
	}
	unproven := fmt.Sprintf("PR #%d is **not ready to merge yet**: its head %s needs a review, and green CI if the repo has CI.", pr.Number, short(sha))
	if mw.Noted != sha {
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
	if p.mergesCleanly() {
		b.proveConflicts()
	}
	if in, open, _, err := g.forge.QueueState(ctx, b.Repo, pr.Number); err != nil || in || !open {
		return wait(time.Minute)
	}
	if err := leavePR(ctx, g.forge, b, pr.Number); err != nil {
		log.Printf("%s: PR #%d waits: %v", b.ID, pr.Number, err)
		return wait(time.Minute)
	}
	b.PR, b.HeadSHA = pr.Number, sha
	refreshing := fmt.Sprintf("PR #%d is **not ready to merge yet**: hive-lite is merging `%s` into it, and the new head then needs a review, and green CI if the repo has CI.", pr.Number, pr.Base.Ref)
	stuck := func(why string) (candidate, bool) {
		g.noteMergeWait(ctx, b, mw, fmt.Sprintf("hive-lite **could not keep PR #%d mergeable** (head %s): %s", pr.Number, short(sha), why))
		return wait(gateRecheck)
	}
	run := func(role string, fb *Feedback) (candidate, bool) {
		return candidate{bead: b, issue: is, pr: pr, role: role, fb: fb, upkeep: true}, true
	}
	maxTries := g.cfg.Governor.MaxRetries
	ours := pr.Head.Repo != nil && strings.EqualFold(pr.Head.Repo.FullName, b.Repo)
	conflict := func() (candidate, bool) {
		capped := cmp.Or(g.conflictCap(b, sha), g.baseMergedCap(ctx, b, pr))
		switch {
		case !ours:
			return stuck("it conflicts with its base, and its branch is on a fork that hive-lite does not push to")
		case conflictNoChange(&Bead{LastError: mw.Err}, sha):
			return stuck("it conflicts with its base, and the conflict round made no change: " + mw.Err)
		case capped != "":
			return stuck(capped)
		case mw.Tries >= 2*maxTries || (strings.HasPrefix(mw.Err, errBaseMerged) && mw.Tries >= maxTries):
			return stuck("it conflicts with its base, and the conflict rounds failed: " + mw.Err)
		case g.holdConflict(ctx, b, pr):
			g.noteMergeWait(ctx, b, mw, fmt.Sprintf("PR #%d is **not ready to merge yet**: it conflicts with `%s`, and hive-lite resolves that after PR #%d, which changes the same files, has merged (or after %s at the latest).", pr.Number, pr.Base.Ref, b.heldFor(), conflictHoldMax))
			return wait(time.Minute)
		}
		g.noteMergeWait(ctx, b, mw, refreshing)
		return run("worker", &Feedback{Why: "conflict", Cause: " while it waits for the owner's merge"})
	}

	switch p.MergeableState {
	case "dirty":
		return conflict()
	case "unknown":
		return wait(time.Minute)
	}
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
	case due && mw.Refused == sha:
		// Asking again while the conflict round waits would only be refused again.
		return conflict()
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
			mw.Refused = sha
			return conflict()
		}
		if err == nil {
			mw.Updated, mw.Asked = now.Unix(), sha
			log.Printf("%s: PR #%d waits for the owner's merge, %d commits behind %s: updated the branch", b.ID, pr.Number, n, pr.Base.Ref)
			g.noteMergeWait(ctx, b, mw, refreshing)
			return wait(2 * time.Minute)
		}
		log.Printf("%s: PR #%d is %d behind %s; update-branch: %v", b.ID, pr.Number, n, pr.Base.Ref, err)
		notUpdated = "it is behind its base, and the update of its branch failed: " + trunc(err.Error(), 300)
	case mw.Asked == sha:
		notUpdated = "it was behind its base, and GitHub accepted the update of its branch but made no new head"
	}
	if behind && notUpdated != "" {
		return stuck(notUpdated)
	}

	ci, err := g.forge.CIState(ctx, b.Repo, pr.Base.Ref, sha)
	if err != nil {
		return wait(time.Minute)
	}
	if ci.State == "none" && b.ReviewSHA != sha && now.Sub(time.Unix(mw.Since, 0)) < noCIGrace {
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
	if mw.Note != "" || notUpdated != "" {
		g.noteMergeWait(ctx, b, mw, ready)
	}
	return wait(gateRecheck)
}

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

func (g *Governor) noteMergeWait(ctx context.Context, b *Bead, mw *mergeWait, note string) {
	if note == mw.Note {
		mw.Noted = mw.Head
		return
	}
	b.LastError = mw.Why + "\n\n" + note
	if g.writeMergeWait(ctx, b, mw.Why, note) {
		mw.Note, mw.Noted = note, mw.Head
	}
}

func (g *Governor) writeMergeWait(ctx context.Context, b *Bead, why, note string) bool {
	body := fmt.Sprintf("%s\n🙋 **hive-lite needs the owner here.** %s\n\n%s\n\n%s", escalationMarker, why, note, mergeWaitHelp(g.cfg.Labels.NeedsHuman))
	post := g.postRecord(b)
	if post.Post != nil {
		body += "\n\n" + g.postBlock(b, post.Post)
	}
	probe := probeNote(b)
	if probe != "" {
		body += "\n\n" + probe
	}
	if _, err := g.forge.UpsertComment(ctx, "", b.Repo, b.Issue, escalationMarker, body); err != nil {
		log.Printf("%s: escalation comment: %v", b.ID, err)
		return false
	}
	g.savePost(b, postRecord{Why: post.Why, Post: post.Post}) // the comment shows it now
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

func mergeWaitHelp(label string) string {
	return fmt.Sprintf("hive-lite keeps the PR up to date with its base until you merge it, and this comment says when it is not ready. To change course, **comment with your answer** (the decider takes it from there), or remove the `%s` label to let hive-lite try again.", label)
}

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
