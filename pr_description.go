package main

import (
	"context"
	"fmt"
	"log"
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

func (r *Roles) correctedBody(b *Bead, pr int, agent, old, text string, nums, open []int) string {
	body := old
	for _, n := range open {
		body = closingRE(n).ReplaceAllString(body, "Refs #"+strconv.Itoa(n))
	}
	_, text, _ = splitDescription(text)
	if text = agentPRText(trunc(text, 50000)); text == "" {
		return body
	}
	now := strings.TrimSpace(strings.ReplaceAll(body, "\r\n", "\n"))
	credit := continuedCredit(now)
	described := r.carryProof(b, pr, now, credit+describePR(strings.TrimPrefix(now, credit), text, r.cfg.prFooter(agent), nums, open))
	if described == now {
		return body
	}
	return described
}

type madeEdit struct {
	undo           func()
	edits, renames int
}

func (r *Roles) editPR(ctx context.Context, runID string, b *Bead, pr int, change func(title, body string) (string, string)) (*madeEdit, error) {
	p, err := r.forge.GetPR(ctx, b.Repo, pr)
	if err != nil {
		return nil, err
	}
	title, body := change(p.Title, p.Body)
	if title == p.Title && body == p.Body {
		return nil, nil
	}
	w := editWait{Head: p.Head.SHA}
	if was := b.editWait(); was.Head == w.Head {
		w.Edits, w.Renames = was.Edits, was.Renames
	}
	runs, headAt, err := r.expectEdited(ctx, b.Repo, p)
	if err != nil {
		return nil, fmt.Errorf("which checks an edit of the description starts: %w", err)
	}
	before, err := r.forge.BodyEdits(ctx, b.Repo, pr)
	if err != nil {
		return nil, fmt.Errorf("the edits of the description: %w", err)
	}
	if err := r.forge.UpdatePR(ctx, runID, b.Repo, p, title, body); err != nil {
		return nil, err
	}
	w.Runs, w.At = runs, time.Now().Unix()
	h := r.historyAt(ctx, b.Repo, p, headAt, before, w, title, body)
	for i := range w.Runs {
		w.Runs[i].Owed = h.owed(w.Runs[i])
	}
	b.setEditWait(w)
	b.CIHandledSHA = ""
	b.BackoffUntil = max(b.BackoffUntil, time.Now().Add(proofSettle).Unix())
	undo := func() {
		ctx, stop := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer stop()
		if _, err := r.editPR(ctx, runID, b, pr, func(nowTitle, nowBody string) (string, string) {
			if nowTitle == title {
				nowTitle = p.Title
			}
			if nowBody == body {
				nowBody = p.Body
			}
			return nowTitle, nowBody
		}); err != nil {
			log.Printf("%s: PR #%d: putting the old title and description back: %v", b.ID, pr, err)
		}
	}
	made := &madeEdit{undo: undo}
	if h != nil {
		made.edits, made.renames = h.totalEdits, h.totalRenames
	}
	return made, nil
}
