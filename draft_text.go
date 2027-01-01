package main

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

var draftHoldNoticeRE = regexp.MustCompile(`(?im)^[ \t]*(?:(?:>|#+|[\p{So}\x{FE0F}])[ \t]*)*[*_]*do not merge` +
	`(?:[ \t]+this[ \t]+(?:pr|pull request|branch)\b` +
	`|(?:[ \t]+this)?[*_]*(?:[.!]+[*_]*(?:[ \t]|\r?$)|[ \t]*\r?$|[ \t]+[*_]*(?:until|before|yet)\b))`)

var quotedTextRE = regexp.MustCompile("(?ms)<!--.*?-->|^[ \t]*```.*?^[ \t]*```|^[ \t]*~~~.*?^[ \t]*~~~")

var draftMarkerRE = regexp.MustCompile(`(?i)[(\[]\s*(?:draft|experiment)[\s,:;]*#([0-9]+)\s*[)\]]`)

var experimentSubjectRE = regexp.MustCompile(`(?i)^\s*(?:ci(?:\([^)]*\))?!?:\s*)?experiment(?:[\s:(]|$)`)

var issueNumberRE = regexp.MustCompile(`#([0-9]+)`)

var fixRoundSubjectRE = regexp.MustCompile(`^(?:fix: address \w+ feedback|Merge \S+ into \S+)$`)

func staleDraftPRTitle(title string, issues ...int) bool {
	marks := draftMarkerRE.FindAllStringSubmatch(title, -1)
	if experimentSubjectRE.MatchString(title) {
		marks = append(marks, issueNumberRE.FindAllStringSubmatch(title, -1)...)
	}
	for _, m := range marks {
		if n, err := strconv.Atoi(m[1]); err == nil && !slices.Contains(issues, n) {
			return true
		}
	}
	return false
}

func holdNotice(body string) bool {
	return draftHoldNoticeRE.MatchString(quotedTextRE.ReplaceAllString(body, ""))
}

func (g *Governor) refreshDraftPRText(ctx context.Context, runID string, b *Bead, pr *PRState, keepOpen bool) error {
	others, err := g.roles.bundled(b)
	if err != nil {
		return err
	}
	nums := append([]int{b.Issue}, others...)
	agent := b.AuthorAgent
	if agent == "" {
		agent = "hive-lite"
	}
	var failed error
	_, err = g.roles.editPR(ctx, runID, b, pr.Number, func(title, old string) (string, string) {
		staleTitle, staleBody := staleDraftPRTitle(title, nums...), holdNotice(old)
		if !staleTitle && !staleBody {
			return title, old
		}
		files, commits, err := g.roles.git.PRChange(ctx, b.Repo, pr)
		if err == nil && len(files) == 0 {
			err = errors.New("the branch changes no files")
		}
		if err != nil {
			failed = err
			return title, old
		}
		if staleTitle {
			title = trunc(strings.Join(strings.Fields(agentPRText(branchTitle(files, commits, nums...))), " "), 100)
		}
		if !staleBody {
			return title, old
		}
		_, _, footer := splitDescription(old)
		if footer == "" {
			footer = g.cfg.prFooter(agent)
		}
		body := continuedCredit(old) + strings.Join(draftLinks(old, nums, keepOpen), "\n") + "\n\n" +
			agentPRText(trunc(branchSummary(files, commits, nums...), 50000)) + "\n\n" + footer
		return title, g.roles.carryProof(b, pr.Number, old, body)
	})
	return errors.Join(failed, err)
}

func draftLinks(old string, nums []int, keepLeadOpen bool) []string {
	var links []string
	for i, n := range nums {
		closes := closingRE(n).MatchString(old)
		refs := !closes && regexp.MustCompile(`(?i)\brefs?:?\s+#`+strconv.Itoa(n)+`\b`).MatchString(old)
		switch {
		case refs || i == 0 && keepLeadOpen:
			links = append(links, "Refs #"+strconv.Itoa(n))
		case closes || i == 0:
			links = append(links, "Closes #"+strconv.Itoa(n))
		}
	}
	return links
}

func branchTitle(files []string, commits []prCommit, issues ...int) string {
	for _, c := range commits {
		if !fixRoundSubjectRE.MatchString(c.Subject) && !staleDraftPRTitle(c.Subject, issues...) {
			return c.Subject
		}
	}
	if len(files) == 1 {
		return "Update " + pathText(files[0])
	}
	return fmt.Sprintf("Update %s and %d more", pathText(files[0]), len(files)-1)
}

func pathText(path string) string {
	if strings.ContainsFunc(path, unicode.IsControl) {
		return strconv.Quote(path)
	}
	return path
}

func branchSummary(files []string, commits []prCommit, issues ...int) string {
	const most = 50
	var s strings.Builder
	s.WriteString("hive-lite replaced this PR's stale draft description with what its branch holds.\n\nFiles changed:\n\n")
	for i, f := range files {
		if i == most {
			fmt.Fprintf(&s, "- and %d more\n", len(files)-most)
			break
		}
		fmt.Fprintf(&s, "- `%s`\n", pathText(f))
	}
	var lines []string
	for _, c := range commits {
		line := c.Subject
		if fixRoundSubjectRE.MatchString(line) {
			line, _, _ = strings.Cut(c.Body, "\n")
		}
		if line = strings.TrimSpace(line); line != "" && !staleDraftPRTitle(line, issues...) && len(lines) < most {
			lines = append(lines, "- "+trunc(line, 200))
		}
	}
	if len(lines) > 0 {
		s.WriteString("\nCommits, newest first:\n\n" + strings.Join(lines, "\n"))
	}
	return s.String()
}
