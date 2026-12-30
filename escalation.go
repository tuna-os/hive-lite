package main

import (
	"cmp"
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"
)

const parkedByLabel = "parked: the issue is labelled needs-human"

const deciderEscalated = "the decider escalated: "

const (
	whoOwner    = "owner"
	whoOperator = "operator"
)

func (d *Decision) who() string {
	if d.Who == whoOperator {
		return whoOperator
	}
	return whoOwner
}

func (g *Governor) escalate(ctx context.Context, b *Bead, why string) {
	who := whoOwner
	if g.deciderOn() {
		who = whoOperator
	}
	if !b.Escalated {
		b.DoneProbe = ""
	}
	// An approved PR that waits for its steps is parked for them, so that the
	// operator is told which.
	if step := b.rulingSteps(); step != "" && b.StepHeld && b.Stage != StMerged && g.deciderOn() {
		why = b.askOperatorWhy(step, why)
	}
	g.escalateWith(ctx, b, who, why, nil, false)
}

// escalateWith parks b for who. It reports whether who has why before them: not
// when the bundle was split instead, or when an earlier escalation stands. A
// wait for a code owner's review does not split a bundle.
// continuing marks a new ruling on a park that stands: its comment is edited to
// say what that ruling asks for. filed are the ruling's follow-ups, which the
// comment of such a park lists, so that they notify nobody.
func (g *Governor) escalateWith(ctx context.Context, b *Bead, who, why string, filed []filedFollowUp, continuing bool) bool {
	if !strings.Contains(why, codeOwnerWaits) && g.splitBundle(ctx, b, why) {
		return false
	}
	b.Stage, b.LastError, b.DecideWhy, b.MergeWait = StNeedsHuman, why, "", ""
	b.moveSteps(stepAnswered, stepAsked)
	// The owner is asked for something else: that park is not about the steps.
	if who == whoOwner && !strings.HasPrefix(why, ownerStepWhy) {
		b.StepHeld = false
	}
	probe := probeNote(b)
	m := g.store.CommentMark(b.Repo, b.Issue, escalationMarker)
	mWho, mWhy, _ := strings.Cut(m.Key, "\x00")
	mWhy, mProbe, _ := strings.Cut(mWhy, "\x00")
	parked := b.Escalated
	post := g.postRecord(b)
	// A park that stands keeps its post. Another request has its own, or none.
	if post.Post != nil && post.Why != why && !(parked && !continuing) {
		post = postRecord{}
		g.savePost(b, post)
	}
	switch {
	case parked && !continuing:
		if mProbe == probe && !post.Dirty {
			return mWho == who && mWhy == why
		}
		who = cmp.Or(mWho, who)
	case !parked:
		log.Printf("%s: %s: %s", b.ID, escalationLog(who), trunc(firstLine(why), 200))
		g.startParkWatch(ctx, b)
	}
	label := g.cfg.Labels.NeedsHuman
	if who == whoOperator {
		label = g.cfg.Labels.Operator
	}
	body := fmt.Sprintf("🐝 hive-lite needs a human here: %s\n\nRemove the `%s` label to let it try again.", why, label)
	act := fmt.Sprintf("**comment with your answer** (the decider takes it from there), or remove the `%s` label to let hive-lite try again.", label)
	if strings.HasPrefix(why, ownerStepWhy) {
		act = fmt.Sprintf("**comment when it is done**, or say what you want instead. Taking the `%s` label off does not answer it.", label)
		if !g.deciderOn() {
			act = fmt.Sprintf("**comment when it is done**: any comment of yours merges the PR. Taking the `%s` label off does not answer it.", label)
		}
		body = fmt.Sprintf("🐝 hive-lite needs a human here: %s\n\nTo go on, %s", why, act)
	}
	if who == whoOperator {
		body = fmt.Sprintf("🐝 hive-lite needs an operator here: %s\n\nAny maintainer with write access can do this; it is not the owner's call.", why)
		if g.cfg.mode() != "advisory" {
			if board := g.queue(ctx, b, whoOperator, true); board != "" {
				body += " It is on the [" + g.cfg.Governor.OperatorProject + "](" + board + ") board."
			}
		}
		body += fmt.Sprintf(" **Comment with your answer** (the decider takes it from there), or remove the `%s` label to let hive-lite try again.", label)
	} else if m := g.cfg.Governor.Maintainer; m != "" && g.cfg.mode() != "advisory" {
		board := g.queue(ctx, b, whoOwner, true)
		body = fmt.Sprintf("@%s 🙋 **hive-lite needs you here.** %s\n\nThis is in your queue", m, why)
		if board != "" {
			body += " ([" + g.cfg.Governor.QueueProject + "](" + board + "))"
		}
		if mergeOnly(why) {
			body += ". " + mergeWaitHelp(label)
		} else {
			body += ". No agent touches it until you act: " + act
		}
	}
	views := ""
	if m := b.ruling(b.PR); m != nil && strings.HasPrefix(why, quorumDeadlockWhy) {
		views = m.views(b.VerdictBody)
		body += views
	}
	if !parked || continuing {
		body += formatFollowUps(filed)
	}
	if post.Post != nil {
		body += "\n\n" + renderPost(post.Post, g.postChecked(b, post.Post))
	}
	if probe != "" {
		body += "\n\n" + probe
	}
	if views == "" && b.VerdictBody != "" && b.PostedReviewSHA != b.ReviewSHA {
		body += "\n\n<details><summary>last review</summary>\n\n" + b.VerdictBody + "\n</details>"
	}
	if b.MergedFindings != "" {
		body += "\n\n<details><summary>review findings left open by a merged PR</summary>\n\n" + trunc(inert(inUntrusted(b.MergedFindings)), 8000) + "\n</details>"
	}
	if !parked && g.cfg.mode() != "advisory" && g.forge.AddLabel(ctx, "", b.Repo, b.Issue, label) == nil {
		b.Escalated = true
	}
	key := who + "\x00" + why
	if probe != "" {
		key += "\x00" + probe
	}
	same := parked || m.ID != 0 && mWho == who &&
		(continuing || (escalationClass(mWhy) == escalationClass(why) && time.Since(time.Unix(m.At, 0)) < escalationWindow))
	body = escalationMarker + "\n" + body
	switch {
	// A follow-up filed just now is not in the comment yet.
	case same && mWho == who && mWhy == why && mProbe == probe && !post.Dirty && !(continuing && newlyFiled(filed)):
	case same:
		body += fmt.Sprintf("\n\n<sub>escalated again %s</sub>", time.Now().UTC().Format("2006-01-02 15:04 UTC"))
		if id, err := g.forge.UpsertComment(ctx, "", b.Repo, b.Issue, escalationMarker, body); err == nil {
			g.savePost(b, postRecord{Why: why, Post: post.Post})
			g.store.SetCommentMark(b.Repo, b.Issue, escalationMarker, CommentMark{ID: id, At: time.Now().Unix(), Key: key})
		} else if m.ID != 0 {
			log.Printf("%s: edit the escalation comment: %v", b.ID, err)
			g.store.SetCommentMark(b.Repo, b.Issue, escalationMarker, CommentMark{ID: m.ID, At: time.Now().Unix(), Key: m.Key})
		}
	default:
		if id, err := g.forge.post(ctx, "", b.Repo, b.Issue, body); err == nil {
			g.savePost(b, postRecord{Why: why, Post: post.Post})
			g.store.SetCommentMark(b.Repo, b.Issue, escalationMarker, CommentMark{ID: id, At: time.Now().Unix(), Key: key})
		}
	}
	if g.cfg.mode() == "advisory" {
		b.Escalated = false
	}
	return true
}

func escalationLog(who string) string {
	if who == whoOperator {
		return "needs an operator"
	}
	return "needs the owner"
}

const answeredWhy = "the maintainer answered on the issue after it was escalated"

const unansweredWhy = "no operator answered the escalation"

const operatorRetryMark = "operator-retry"

const (
	operatorRetryAfter = 24 * time.Hour
	operatorRetryMax   = 7 * 24 * time.Hour
)

// stoppedAtConflictCap: b is parked at the hard limit of conflict rounds, which
// no new ruling lifts.
func (g *Governor) stoppedAtConflictCap(b *Bead) bool {
	return (g.conflictsSpent(b) || g.conflictRunsSpent(b)) && strings.Contains(b.LastError, parkConflictCap)
}

func (g *Governor) operatorRetryDue(b *Bead, is *Issue) bool {
	if g.stoppedAtConflictCap(b) {
		return false
	}
	if !g.deciderOn() || g.running(b.ID) || b.LastError == parkedByLabel || b.DecideWhy != "" ||
		hasLabel(is.Labels, g.cfg.Labels.NeedsHuman) || !hasLabel(is.Labels, g.cfg.Labels.Operator) {
		return false
	}
	m := g.store.CommentMark(b.Repo, b.Issue, operatorRetryMark)
	n, _ := strconv.Atoi(m.Key)
	wait := operatorRetryMax
	if n < 3 {
		wait = operatorRetryAfter << n
	}
	if g.store.InStageFor(b.ID) < wait || time.Since(time.Unix(m.At, 0)) < wait {
		return false
	}
	g.store.SetCommentMark(b.Repo, b.Issue, operatorRetryMark, CommentMark{At: time.Now().Unix(), Key: strconv.Itoa(n + 1)})
	log.Printf("%s: no operator answered in %s: the decider rules again", b.ID, wait)
	return true
}

const (
	statusMarker     = "<!-- hive-lite:status -->"
	escalationMarker = "<!-- hive-lite:escalation -->"
	escalationWindow = 24 * time.Hour
)

func escalationClass(why string) string {
	if i := strings.IndexAny(why, ":("); i > 0 {
		why = why[:i]
	}
	return strings.TrimSpace(trunc(why, 80))
}

func (g *Governor) status(ctx context.Context, runID string, b *Bead, detail, next string) {
	if next == "" {
		next = nextStep(b)
	}
	var s strings.Builder
	fmt.Fprintf(&s, "%s\n🐝 **hive-lite status** · stage `%s`", statusMarker, stageName(b.Stage))
	if b.PR != 0 && b.PR != b.Issue {
		fmt.Fprintf(&s, " · PR #%d", b.PR)
		if b.HeadSHA != "" {
			if pr, err := g.forge.GetPR(ctx, b.Repo, b.PR); err == nil {
				if ci, err := g.forge.CIState(ctx, b.Repo, pr.Base.Ref, b.HeadSHA); err == nil && ci.State != "" {
					fmt.Fprintf(&s, " · CI `%s` on %s", ci.State, short(b.HeadSHA))
				}
			}
		}
	}
	fmt.Fprintf(&s, " · updated %s\n\n%s", time.Now().UTC().Format("2006-01-02 15:04 UTC"), strings.TrimSpace(detail))
	if v, dw := g.store.TriageNote(b.ID); v == "ACTIONABLE" && dw != "" && !strings.Contains(detail, dw) {
		fmt.Fprintf(&s, "\n\n**Done when** (triage): %s", dw)
	}
	fmt.Fprintf(&s, "\n\n**Next:** %s", next)
	if u := g.cfg.Contribute.PublicURL; u != "" {
		fmt.Fprintf(&s, "\n\n<sub>[every ruling and run on this item](%s)</sub>", itemURL(u, b))
	}
	if _, err := g.forge.UpsertComment(ctx, runID, b.Repo, b.Issue, statusMarker, s.String()); err != nil {
		log.Printf("%s: status comment: %v", b.ID, err)
	}
}

func sentences(s string, n int) string {
	s = strings.TrimSpace(s)
	for i, c := 0, 0; i < len(s)-1; i++ {
		if (s[i] == '.' || s[i] == '!' || s[i] == '?') && (s[i+1] == ' ' || s[i+1] == '\n') {
			if c++; c == n {
				return s[:i+1]
			}
		}
	}
	return s
}

func itemURL(base string, b *Bead) string {
	return fmt.Sprintf("%s/items/%s/%d", strings.TrimRight(base, "/"), b.Repo, b.Issue)
}

func stageName(st string) string {
	if _, name, ok := strings.Cut(st, "-"); ok {
		return name
	}
	return st
}

func nextStep(b *Bead) string {
	switch {
	case b.Plumb != "":
		return "hive-lite waits for the run, then the decider rules again with its result."
	case b.Stage == StActionable:
		return "a worker takes it."
	case b.Stage == StPROpen && b.DirectionPending:
		return "a worker reworks the PR to follow the ruling."
	case b.Stage == StPROpen:
		return "review and CI, then the merge gate."
	case b.Stage == StFixing:
		return "a fix round on the PR."
	case b.Stage == StWaiting:
		return "it rests until " + time.Unix(b.WaitUntil, 0).UTC().Format("2006-01-02") + ", then the decider looks again."
	case b.Stage == StMergeReady:
		return "it merges once CI or the merge queue lets it."
	case b.Stage == StMerged:
		return "nothing: merged."
	case b.Stage == StClosed:
		return "nothing: closed."
	case b.Stage == StNeedsHuman:
		return "a person (see the escalation comment)."
	}
	return "hive-lite picks it up on its next pass."
}

func (g *Governor) unlabel(ctx context.Context, runID string, b *Bead, is *Issue) error {
	var err error
	for _, l := range []string{g.cfg.Labels.NeedsHuman, g.cfg.Labels.Operator} {
		if is != nil && !hasLabel(is.Labels, l) && !(b.Escalated && !g.cfg.parkedFor(is.Labels)) {
			continue
		}
		if e := g.forge.RemoveLabel(ctx, runID, b.Repo, b.Issue, l); e != nil {
			err = e
		}
	}
	return err
}

func assigned(is *Issue, login string) bool {
	for _, u := range is.Assignees {
		if login != "" && strings.EqualFold(u.Login, login) {
			return true
		}
	}
	return false
}
