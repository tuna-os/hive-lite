package main

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

func (r *Roles) ownPR(b *Bead, pr *PRState) bool {
	if pr != nil && r.store != nil {
		if _, _, n, adopted, ok := r.store.ContribPR(b.ID); ok && !adopted && n == pr.Number {
			return false
		}
	}
	return pr != nil && pr.Head.Ref == branchFor(b.Issue) && pr.Head.Repo != nil && strings.EqualFold(pr.Head.Repo.FullName, b.Repo)
}

func (r *Roles) editsPR(b *Bead, pr *PRState, fb *Feedback, ans workerAnswer) bool {
	return fb != nil && metadataFixable(fb.Why) && r.ownPR(b, pr) && r.cfg.mode() != "advisory" &&
		!ans.AlreadyDone && strings.TrimSpace(ans.Summary) != "" &&
		(ans.EditPR || fb.Why == "metadata" && strings.TrimSpace(ans.Title) != "")
}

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
	if b.AuthorAgent != "" && !strings.Contains(b.AuthorAgent, ":") {
		agent = b.AuthorAgent
	}
	body := continuedCredit(now.Body) + r.prBody(b, others, open, ans.NotDone, agentPRText(trunc(ans.Summary, 50000)), agent)
	if p := r.cfg.e2eProof(b.Repo); p != nil {
		body = p.carry(now.Body, body)
	}
	if err := r.forge.UpdatePR(ctx, runID, b.Repo, pr.Number, title, body); err != nil {
		return err
	}
	r.freeNotDone(b, others, ans)
	return nil
}

func (r *Roles) prBody(b *Bead, others, open, skip []int, summary, agent string) string {
	var links []string
	for _, n := range append([]int{b.Issue}, others...) {
		if n != b.Issue && slices.Contains(skip, n) {
			continue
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

var anyClosingRE = regexp.MustCompile(`(?i)\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?):?\s+(` + issueRef + `|GH-\d+)`)

func agentPRText(s string) string {
	s = strings.NewReplacer("🐝", "", "<!--", "&lt;!--").Replace(s)
	return strings.TrimSpace(anyClosingRE.ReplaceAllString(s, "Refs $1"))
}

var continuesRE = regexp.MustCompile(`\AContinues #\d+ by @([\w.\[\]-]+): [^\r\n]*`)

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
