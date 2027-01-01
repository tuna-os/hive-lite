package main

import (
	"fmt"
	"log"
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

func (r *Roles) mayEditText(b *Bead, pr *PRState, fb *Feedback) bool {
	return fb != nil && metadataFixable(fb.Why) && r.ownPR(b, pr) && r.cfg.mode() != "advisory"
}

func (r *Roles) editsPR(b *Bead, pr *PRState, fb *Feedback, ans workerAnswer) bool {
	return r.mayEditText(b, pr, fb) && !ans.AlreadyDone && ans.prText() != "" &&
		(ans.EditPR || fb.Why == "metadata" && strings.TrimSpace(ans.Title) != "")
}

func (a workerAnswer) prText() string {
	if _, text, _ := splitDescription(a.Description); text != "" {
		return text
	}
	return strings.TrimSpace(a.Summary)
}

func (r *Roles) newPRText(b *Bead, pr *PRState, others []int, fb *Feedback, agent string, ans workerAnswer) func(title, body string) (string, string) {
	open := leftOpen(b, others, ans)
	nums := append([]int{b.Issue}, others...)
	if !r.editsPR(b, pr, fb, ans) {
		text := ans.Description
		if !r.mayEditText(b, pr, fb) {
			text = ""
		}
		return func(title, old string) (string, string) {
			return title, r.correctedBody(b, prNumber(pr), agent, old, text, nums, open)
		}
	}
	if b.AuthorAgent != "" && !strings.Contains(b.AuthorAgent, ":") {
		agent = b.AuthorAgent
	}
	return func(title, old string) (string, string) {
		open := slices.Clone(open)
		for _, n := range nums {
			if !slices.Contains(open, n) && !closingRE(n).MatchString(old) {
				open = append(open, n)
			}
		}
		if t := strings.Join(strings.Fields(agentPRText(ans.Title)), " "); t != "" {
			title = trunc(t, 100)
		}
		body := continuedCredit(old) + r.prBody(b, others, open, ans.NotDone, agentPRText(trunc(ans.prText(), 50000)), agent)
		return title, r.carryProof(b, pr.Number, old, body)
	}
}

func (r *Roles) carryProof(b *Bead, pr int, old, body string) string {
	if p := r.cfg.e2eProof(b.Repo); p != nil {
		for _, l := range p.dropped(old, body) {
			log.Printf("%s: PR #%d: dropped a proof line from an agent's text: %q", b.ID, pr, trunc(l, 200))
		}
		return p.carry(old, body)
	}
	return body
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
	return fmt.Sprintf("%s\n\n%s\n\n%s", strings.Join(links, "\n"), summary, r.cfg.prFooter(agent))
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
