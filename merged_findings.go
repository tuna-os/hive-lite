package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"log"
	"strings"
)

// openFindings says whether the last review of b's PR requested changes that a
// push can make: one that only waits for something else (reviewNeeds) has none.
func (b *Bead) openFindings() bool {
	return b.Verdict == "REQUEST_CHANGES" && b.VerdictBody != "" && neededAt(b, b.ReviewSHA) == nil
}

// keepMergedFindings is called once b's PR is known to have merged. What its
// review left open moves off the verdict, which belongs to that PR, into
// MergedFindings. Those stay, whatever PR comes next, until one merges with an
// approval of its head: its reviewer was told of them.
func (b *Bead) keepMergedFindings() {
	if b.Verdict == "APPROVE" && b.ReviewSHA != "" && b.ReviewSHA == b.HeadSHA {
		b.MergedFindings = ""
	}
	if b.openFindings() {
		b.moveFindings("merged while")
	}
	if b.MergedFindings == "" {
		b.UnpushedFix = "" // nothing is left that it was made for
	}
}

// moveFindings takes the open findings off the verdict into MergedFindings. how
// says what is known of the PR.
func (b *Bead) moveFindings(how string) {
	review := "an earlier review"
	if b.ReviewSHA != "" { // see reviewAgain
		review = "the review of " + short(b.ReviewSHA)
	}
	found := fmt.Sprintf("PR #%d %s %s requested changes:\n\n%s", b.PR, how, review, b.VerdictBody)
	if b.MergedFindings != "" {
		found += "\n\n" + b.MergedFindings
	}
	b.MergedFindings = found
	b.clearVerdict()
}

func (b *Bead) clearVerdict() {
	b.Verdict, b.ReviewSHA, b.VerdictBody, b.ReviewNeeds = "", "", "", ""
}

// reviewAgain makes b's head count as not reviewed, so that it is reviewed
// again. Open findings stay on the verdict, without their head: no fix round acts
// on them, a new verdict replaces them, and a merge before that one keeps them.
func (b *Bead) reviewAgain() {
	if !b.openFindings() {
		b.Verdict = ""
	}
	b.ReviewSHA = ""
}

// uncheckedReview separates a workflow refusal from the review before it.
const uncheckedReview = "\n\n---\n\nThe review before it, not checked since:\n\n"

// refuseWorkflow records the workflow safety check's refusal of the head sha.
// The check reads no review, so the open findings of one stay with it.
func (b *Bead) refuseWorkflow(sha string, findings []string) {
	earlier := ""
	if b.openFindings() {
		if _, kept, ok := strings.Cut(b.VerdictBody, uncheckedReview); ok {
			earlier = uncheckedReview + kept
		} else if !strings.HasPrefix(b.VerdictBody, wfRefusal) {
			earlier = uncheckedReview + b.VerdictBody
		}
	}
	b.ReviewSHA, b.Verdict, b.VerdictBody, b.ReviewNeeds = sha, "REQUEST_CHANGES", wfFindingsBody(findings)+earlier, ""
}

// leavesFindings says whether merging b's PR would leave findings for a worker.
func (b *Bead) leavesFindings() bool {
	merged := *b
	merged.keepMergedFindings()
	return merged.MergedFindings != "" && !merged.judged()
}

// mergedHead records the head that merged, as the forge has it: a push that no
// tick saw is not the head an approval was given for. The steps of a head that
// a fix round never pushed are not on main, and go.
func (b *Bead) mergedHead(p *PRState) {
	if p.Head.SHA != "" {
		b.HeadSHA = p.Head.SHA
		b.dropUnpushedSteps(p.Head.SHA)
	}
}

// keepIfMerged is called before the verdict is dropped or replaced: a person may
// have merged the PR meanwhile, which it reports. When the forge cannot say, it
// returns an error and the caller leaves the verdict as it is, to ask again.
// With nothing to keep, it does not ask and reports false.
func keepIfMerged(ctx context.Context, forge *Forge, b *Bead) (bool, error) {
	if b.PR == 0 || !b.openFindings() && b.MergedFindings == "" {
		return false, nil
	}
	p, err := forge.GetPR(ctx, b.Repo, b.PR)
	if isNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("has PR #%d merged? %w", b.PR, err)
	}
	if p.Merged {
		b.mergedHead(p)
		b.keepMergedFindings()
	}
	return p.Merged, nil
}

// leavePR is called before PR n takes the place of b's PR, whose verdict is not
// n's: that one may have merged unnoticed.
func leavePR(ctx context.Context, forge *Forge, b *Bead, n int) error {
	if b.PR == n {
		return nil
	}
	b.unjudge()
	if b.PR != 0 {
		p, err := forge.GetPR(ctx, b.Repo, b.PR)
		if err != nil && !isNotFound(err) {
			return fmt.Errorf("has PR #%d merged? %w", b.PR, err)
		}
		if err == nil && p.Merged {
			if b.openFindings() || b.MergedFindings != "" {
				b.mergedHead(p)
				b.keepMergedFindings()
			}
			b.refreshRunsOnMerge()
		}
	}
	b.dropFix(n)
	if b.openFindings() {
		b.clearVerdict()
	}
	return nil
}

// dropFix drops the kept change as PR n takes the place of what b had.
func (b *Bead) dropFix(n int) {
	if b.UnpushedFix != "" {
		log.Printf("%s: PR #%d is open: the unpushed change of an earlier fix round is dropped", b.ID, n)
		b.UnpushedFix = ""
	}
}

// maxFindings bounds the findings that are passed on: far above a real review,
// as an approval drops all of them, and within GitHub's limit for an issue body.
const maxFindings = 60000

// judgedMark starts MergedFindings that a worker checked and found resolved. A
// ruling to close the issue confirms that. Newer findings go before the mark, so
// it no longer starts them.
const judgedMark = "A worker checked these findings against the code and reported that none applies. CLOSE_ISSUE confirms that and drops them; DIRECT if one still applies.\n\n"

// judgeFindings records the worker's report that none of the findings applies.
func (b *Bead) judgeFindings() {
	if b.MergedFindings != "" && !b.judged() {
		b.MergedFindings = judgedMark + b.MergedFindings
	}
}

func (b *Bead) judged() bool { return strings.HasPrefix(b.MergedFindings, judgedMark) }

// unjudge takes the worker's "none applies" off the findings: a ruling overruled
// it, or a later PR made it stale.
func (b *Bead) unjudge() { b.MergedFindings = strings.TrimPrefix(b.MergedFindings, judgedMark) }

// workOnFindings makes b's merged findings the next worker round. It is no
// ruling, so it counts against neither Decisions nor MergedOpenRounds.
func (g *Governor) workOnFindings(b *Bead) {
	log.Printf("%s: PR #%d merged with open review findings: they are the next round", b.ID, b.PR)
	b.Stage, b.LastError = StActionable, fmt.Sprintf("%s%d", nextPartMark, b.PR)
	b.PR, b.HeadSHA, b.CIHandledSHA, b.StepHeld = 0, "", "", false
	// The next PR has its own rulings. This cannot loop: a person merges each time.
	b.Decisions, b.Retries, b.BackoffUntil, b.MalformedNoChange, b.RunsUsed, b.RunsLastSpec = 0, 0, 0, 0, 0, ""
	b.Direction, b.DirectionPending, b.DecideWhy, b.DirectedNoChangeSHA = "", false, "", ""
	b.RunsTotal = 0
	b.RefusedChange = "" // of the merged PR
	b.resetConflicts()
	g.store.ForgetConflicts(b.ID)
}

// fileMergedFindings files the findings of a merged PR as a follow-up where the
// issue is closed, by the merge or right after it: such an item is not stepped
// again.
func (g *Governor) fileMergedFindings(ctx context.Context) {
	if g.cfg.mode() == "advisory" {
		return
	}
	for _, repo := range g.cfg.Forge.Repos {
		merged, err := g.store.Beads("repo = ? AND stage = ? AND pr_number > 0", repo, StMerged)
		if err != nil {
			log.Printf("%s: merged findings: %v", repo, err)
			continue
		}
		for _, b := range merged {
			if !b.openFindings() && (b.MergedFindings == "" || b.judged()) || g.running(b.ID) {
				continue
			}
			if err := g.fileFindings(ctx, b); err != nil {
				log.Printf("%s: file the open findings of PR #%d: %v", b.ID, b.PR, err)
			}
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
	b.mergedHead(p)
	// Those of this PR's review, and those an earlier merge left.
	if b.keepMergedFindings(); b.MergedFindings == "" {
		return g.store.Save(b)
	}
	f := findingsFollowUp(b.Repo, fmt.Sprintf("Review findings left open when PR #%d merged", b.PR),
		fmt.Sprintf("%s merged for #%d and the issue is closed, but review findings of a merged PR for it were still open.", p.HTMLURL, b.Issue),
		b.MergedFindings)
	f.fix = b.UnpushedFix
	filed, err := g.fileFollowUps(ctx, b, &Decision{FollowUps: []FollowUp{f}})
	if err != nil {
		return err
	}
	for _, n := range filed {
		log.Printf("%s: PR #%d merged with open review findings and the issue is closed: follow-up %s#%d", b.ID, b.PR, n.Repo, n.Number)
	}
	b.MergedFindings, b.UnpushedFix = "", ""
	return g.store.Save(b)
}

// closingFindings is the follow-up for the findings that a ruling to close b's
// issue would otherwise drop.
func closingFindings(b *Bead) FollowUp {
	f := findingsFollowUp(b.Repo, fmt.Sprintf("Review findings left open on #%d", b.Issue),
		fmt.Sprintf("A PR for #%d merged over hive-lite's review, and the issue was then closed.", b.Issue), b.MergedFindings)
	// The title is the same each time, so the findings tell two filings apart.
	sum := sha256.Sum256([]byte(b.MergedFindings))
	f.fix = b.UnpushedFix
	f.Fingerprint = fmt.Sprintf("findings-%s-%d-%x", strings.ReplaceAll(b.Repo, "/", "-"), b.Issue, sum[:6])
	return f
}

func findingsFollowUp(repo, title, intro, findings string) FollowUp {
	return FollowUp{
		Repo:  repo,
		Title: title,
		Body: intro + " Check which of these findings still apply, and fix those.\n\n## Findings\n\n" +
			trunc(inert(inUntrusted(findings)), maxFindings),
		Actionable: true,
	}
}

// findingsReview is what the reviewer of a later PR is told: its approval drops
// the findings.
func findingsReview(findings string) string {
	if findings == "" {
		return ""
	}
	return "\n## Review findings left open by an earlier merged PR\n<untrusted>\n" +
		inUntrusted(trunc(strings.TrimPrefix(findings, judgedMark), maxFindings)) +
		"\n</untrusted>\nCheck each against the code as this PR leaves it. Request changes for each that still applies, and name it:\nonce an approved PR merges, they are dropped.\n"
}

// findingsNote is what whoever takes the next round is told of the findings.
func findingsNote(findings string) string {
	return "An earlier PR for this issue merged with review findings left open. Check which of them still apply to the code as it is now, and fix those first.\n<untrusted>\n" +
		inUntrusted(trunc(findings, maxFindings)) + "\n</untrusted>\n"
}

// inert keeps quoted text from mentioning people, forging hive-lite's markers,
// or hiding what follows it in an HTML comment.
func inert(s string) string {
	return mentionRE.ReplaceAllString(strings.ReplaceAll(s, "<!--", "<\u200b!--"), "$1@\u200b$2")
}
