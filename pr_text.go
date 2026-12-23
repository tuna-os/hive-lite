package main

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// ownPR: pr comes from hive-lite's branch for b, in the repo itself, and is no
// contributor's. Only such a PR's title and description are hive-lite's to
// rewrite.
func (r *Roles) ownPR(b *Bead, pr *PRState) bool {
	if pr != nil && r.store != nil {
		if _, _, n, adopted, ok := r.store.ContribPR(b.ID); ok && !adopted && n == pr.Number {
			return false
		}
	}
	return pr != nil && pr.Head.Ref == branchFor(b.Issue) && pr.Head.Repo != nil && strings.EqualFold(pr.Head.Repo.FullName, b.Repo)
}

// editsPR: a fix round's answer holds a new title and description for the PR.
// A metadata round asks for nothing else, and an answer without a title says
// what blocks it; the other rounds must say so, since their summary is a
// commit message or the reason for no change.
func (r *Roles) editsPR(b *Bead, pr *PRState, fb *Feedback, ans workerAnswer) bool {
	return fb != nil && metadataFixable(fb.Why) && r.ownPR(b, pr) && r.cfg.mode() != "advisory" &&
		!ans.AlreadyDone && strings.TrimSpace(ans.Summary) != "" &&
		(ans.EditPR || fb.Why == "metadata" && strings.TrimSpace(ans.Title) != "")
}

// editPR replaces the PR's title and description with a fix round's answer.
// Workers have no forge access, so the control plane does it. The link lines
// and the footer stay hive-lite's own, and an issue the PR does not close now
// stays open whatever the answer says. As in a new PR, a companion in not_done
// is left out and freed.
func (r *Roles) editPR(ctx context.Context, runID string, b *Bead, pr *PRState, others []int, agent string, ans workerAnswer) error {
	now, err := r.forge.GetPR(ctx, b.Repo, pr.Number)
	if err != nil {
		return err
	}
	open := leftOpen(b, others, ans)
	for _, n := range append([]int{b.Issue}, others...) {
		if !slices.Contains(open, n) && !closingRE(n).MatchString(now.Body) {
			open = append(open, n)
		}
	}
	title := now.Title
	if t := strings.Join(strings.Fields(agentPRText(ans.Title)), " "); t != "" {
		title = trunc(t, 100)
	}
	if b.AuthorAgent != "" && !strings.Contains(b.AuthorAgent, ":") { // not adopted:<login>
		agent = b.AuthorAgent
	}
	body := continuedCredit(now.Body) + r.prBody(b, others, open, ans.NotDone, agentPRText(trunc(ans.Summary, 50000)), agent)
	if err := r.forge.UpdatePR(ctx, runID, b.Repo, pr.Number, title, body); err != nil {
		return err
	}
	r.freeNotDone(b, others, ans)
	return nil
}

// prBody is the description of hive-lite's PR: its link lines, the worker's
// summary and the footer. The issues in open stay open; those in skip are not
// in the PR at all.
func (r *Roles) prBody(b *Bead, others, open, skip []int, summary, agent string) string {
	var links []string
	for _, n := range append([]int{b.Issue}, others...) {
		if n != b.Issue && slices.Contains(skip, n) {
			continue // nothing of it is in this PR
		}
		if slices.Contains(open, n) {
			links = append(links, fmt.Sprintf("Refs #%d (part of it: the issue stays open for the rest)", n))
		} else {
			links = append(links, fmt.Sprintf("Closes #%d", n))
		}
	}
	return fmt.Sprintf("%s\n\n%s\n\n---\n🐝 hive-lite · worker `%s` · an independent reviewer runs next; CI and %s gate the merge.",
		strings.Join(links, "\n"), summary, agent, map[string]string{"pr-hold": "a human (remove `" + r.cfg.Labels.Hold + "`)", "auto-merge": "the reviewer's approval"}[r.cfg.mode()])
}

// anyClosingRE matches GitHub's closing keywords for any issue.
var anyClosingRE = regexp.MustCompile(`(?i)\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?):?\s+(` + issueRef + `|GH-\d+)`)

// agentPRText is an agent's text made safe for a PR's title or description: it
// closes no issue (hive-lite's link lines do, and a title becomes the subject
// of a squash commit), cannot pass for hive-lite's footer, and cannot open an
// HTML comment that hides it.
func agentPRText(s string) string {
	s = strings.NewReplacer("🐝", "", "<!--", "&lt;!--").Replace(s)
	return strings.TrimSpace(anyClosingRE.ReplaceAllString(s, "Refs $1"))
}

var continuesRE = regexp.MustCompile(`\AContinues #\d+ by @([\w.\[\]-]+): [^\r\n]*`)

// continuedCredit is how the description of a PR that carries on someone's
// work (continuePR) credits them, or "". It goes above any agent's text, so
// the first credit line is always hive-lite's.
func continuedCredit(body string) string {
	m := continuesRE.FindStringSubmatch(body)
	if m == nil {
		return ""
	}
	credit := m[0] + "\n\n"
	if by := regexp.MustCompile(`(?m)^Co-authored-by: ` + regexp.QuoteMeta(m[1]) + ` <[^<>\r\n]*>`).FindString(body); by != "" {
		credit += by + "\n\n"
	}
	return credit
}
