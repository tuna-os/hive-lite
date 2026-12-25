package main

import (
	"context"
	"fmt"
	"log"
)

// openFindings says whether the last review of b's PR requested changes that a
// push can make: one that only waits for something else (reviewNeeds) has none.
func (b *Bead) openFindings() bool {
	return b.Verdict == "REQUEST_CHANGES" && b.VerdictBody != "" && neededAt(b, b.ReviewSHA) == nil
}

// keepMergedFindings takes the verdict of b's merged PR off b, and keeps what it
// left open for the next worker.
func (b *Bead) keepMergedFindings() {
	b.MergedFindings = ""
	if b.openFindings() {
		b.MergedFindings = fmt.Sprintf("PR #%d merged while the review of %s requested changes:\n\n%s", b.PR, short(b.ReviewSHA), b.VerdictBody)
	}
	b.clearVerdict()
}

func (b *Bead) clearVerdict() {
	b.Verdict, b.ReviewSHA, b.VerdictBody, b.ReviewNeeds = "", "", "", ""
}

// workOnFindings makes b's merged findings the next worker round. It is no
// ruling, so it counts against neither Decisions nor MergedOpenRounds.
func (g *Governor) workOnFindings(b *Bead) {
	log.Printf("%s: PR #%d merged with open review findings: they are the next round", b.ID, b.PR)
	b.Stage, b.LastError = StActionable, fmt.Sprintf("%s%d", nextPartMark, b.PR)
	b.PR, b.HeadSHA, b.CIHandledSHA = 0, "", ""
	b.Retries, b.BackoffUntil, b.MalformedNoChange, b.RunsUsed, b.RunsLastSpec = 0, 0, 0, 0, ""
	b.Direction, b.DirectionPending, b.DecideWhy, b.DirectedNoChangeSHA = "", false, "", ""
	b.resetConflicts()
	g.store.ForgetConflicts(b.ID)
}

// fileMergedFindings files the findings of a merged PR as a follow-up where the
// merge closed the issue: such an item is not stepped again.
func (g *Governor) fileMergedFindings(ctx context.Context) {
	if g.cfg.mode() == "advisory" {
		return
	}
	merged, err := g.store.Beads("stage = ? AND pr_number > 0", StMerged)
	if err != nil {
		log.Printf("merged findings: %v", err)
		return
	}
	for _, b := range merged {
		if !b.openFindings() || g.running(b.ID) {
			continue
		}
		if err := g.fileFindings(ctx, b); err != nil {
			log.Printf("%s: file the open findings of PR #%d: %v", b.ID, b.PR, err)
		}
	}
}

func (g *Governor) fileFindings(ctx context.Context, b *Bead) error {
	is, err := g.forge.GetIssue(ctx, b.Repo, b.Issue)
	if err != nil || is.State != "closed" {
		return err
	}
	p, err := g.forge.GetPR(ctx, b.Repo, b.PR)
	if err != nil {
		return err
	}
	findings := mentionRE.ReplaceAllString(trunc(b.VerdictBody, 8000), "$1@\u200b$2")
	f := FollowUp{
		Repo:  b.Repo,
		Title: fmt.Sprintf("Review findings left open when PR #%d merged", b.PR),
		Body: fmt.Sprintf("%s merged while hive-lite's review of %s requested changes, and the merge closed #%d. "+
			"Check which of these findings still apply, and fix those.\n\n## Findings\n\n%s", p.HTMLURL, short(b.ReviewSHA), b.Issue, findings),
		Actionable: true,
	}
	filed, err := g.fileFollowUps(ctx, b, &Decision{FollowUps: []FollowUp{f}})
	if err != nil {
		return err
	}
	for _, n := range filed {
		log.Printf("%s: PR #%d merged with open review findings and closed the issue: follow-up %s#%d", b.ID, b.PR, n.Repo, n.Number)
	}
	b.clearVerdict()
	return g.store.Save(b)
}
