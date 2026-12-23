package main

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const footerMark = "---\n🐝 hive-lite · worker "

var linkLineRE = regexp.MustCompile(`(?i)^(?:refs?|close[sd]?|fix(?:e[sd])?|resolve[sd]?):?\s+#\d+(?: \(part of it: .*\))?\s*$`)

func (c *Config) prFooter(agent string) string {
	return fmt.Sprintf(footerMark+"`%s` · an independent reviewer runs next; CI and %s gate the merge.",
		agent, map[string]string{"pr-hold": "a human (remove `" + c.Labels.Hold + "`)", "auto-merge": "the reviewer's approval"}[c.mode()])
}

func splitDescription(body string) (links []string, text, footer string) {
	text = strings.TrimSpace(strings.ReplaceAll(body, "\r\n", "\n"))
	if i := strings.LastIndex("\n"+text, "\n"+footerMark); i >= 0 {
		text, footer = text[:i], text[i:]
	}
	for text != "" {
		line, rest, _ := strings.Cut(text, "\n")
		if !linkLineRE.MatchString(line) {
			break
		}
		links, text = append(links, strings.TrimSpace(line)), rest
	}
	return links, strings.TrimSpace(text), footer
}

func describePR(old, text, footer string, nums, open []int) string {
	links, _, oldFooter := splitDescription(old)
	_, text, _ = splitDescription(text)
	if text == "" {
		return old
	}
	if oldFooter != "" {
		footer = oldFooter
	}
	for _, n := range nums {
		ref := "Refs #" + strconv.Itoa(n)
		closes := closingRE(n).MatchString(old) && !slices.Contains(open, n)
		if !closes {
			text = closingRE(n).ReplaceAllString(text, ref)
			for i := range links {
				links[i] = closingRE(n).ReplaceAllString(links[i], ref)
			}
		}
		named := regexp.MustCompile(`#` + strconv.Itoa(n) + `\b`)
		if slices.ContainsFunc(links, named.MatchString) {
			continue
		}
		if closes {
			ref = "Closes #" + strconv.Itoa(n)
		}
		links = append(links, ref)
	}
	return strings.Join(links, "\n") + "\n\n" + text + "\n\n" + footer
}

func (r *Roles) updateDescription(ctx context.Context, runID string, b *Bead, pr int, agent, text string, nums, open []int) (bool, error) {
	if strings.TrimSpace(text) == "" {
		return false, nil
	}
	p, err := r.forge.GetPR(ctx, b.Repo, pr)
	if err != nil {
		return false, err
	}
	body := describePR(p.Body, text, r.cfg.prFooter(agent), nums, open)
	if body == strings.TrimSpace(strings.ReplaceAll(p.Body, "\r\n", "\n")) || body == p.Body {
		return false, nil
	}
	if err := r.forge.write(ctx, runID, "PATCH", fmt.Sprintf("/repos/%s/pulls/%d", b.Repo, pr), b.Repo, map[string]string{"body": body}, nil); err != nil {
		return false, err
	}
	b.CIHandledSHA = ""
	b.BackoffUntil = max(b.BackoffUntil, time.Now().Add(proofSettle).Unix())
	return true, nil
}
