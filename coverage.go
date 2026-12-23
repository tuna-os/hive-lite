package main

import (
	"context"
	"fmt"
	"log"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

type covers struct {
	g     *Governor
	repo  string
	asked map[int]coverAnswer
}

type coverAnswer struct {
	covered bool
	err     error
}

func (c *covers) ask(ctx context.Context, issue int) (bool, error) {
	if a, ok := c.asked[issue]; ok {
		return a.covered, a.err
	}
	covered, err := c.g.forge.OpenPRCovers(ctx, c.repo, issue)
	c.asked[issue] = coverAnswer{covered, err}
	id := beadID(c.repo, issue)
	if err != nil {
		log.Printf("%s: waits: does an open PR cover it: %v", id, err)
		return covered, err
	}
	c.g.mu.Lock()
	was := c.g.covered[id]
	if covered {
		c.g.covered[id] = true
	} else {
		delete(c.g.covered, id)
	}
	c.g.mu.Unlock()
	if covered && !was {
		log.Printf("%s: waits: an open PR covers it", id)
	}
	return covered, nil
}

func (c *covers) freesSlot(ctx context.Context, issue int) bool {
	covered, err := c.ask(ctx, issue)
	return covered && err == nil
}

func (c *covers) count() int {
	n := 0
	for _, a := range c.asked {
		if a.covered && a.err == nil {
			n++
		}
	}
	return n
}

func (f *Forge) OpenPRCovers(ctx context.Context, repo string, n int) (bool, error) {
	if d := f.cfg.Intake.CoveredStaleDays; d > 0 {
		return f.livePRCovers(ctx, repo, n, time.Now().AddDate(0, 0, -d))
	}
	var ev []struct {
		Event  string `json:"event"`
		Source struct {
			Issue *struct {
				State       string    `json:"state"`
				PullRequest *struct{} `json:"pull_request"`
			} `json:"issue"`
		} `json:"source"`
	}
	if err := f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/issues/%d/timeline?per_page=100", repo, n), nil, &ev); err != nil {
		return false, err
	}
	for _, e := range ev {
		if e.Event == "cross-referenced" && e.Source.Issue != nil && e.Source.Issue.PullRequest != nil && e.Source.Issue.State == "open" {
			return true, nil
		}
	}
	return false, nil
}

func (f *Forge) livePRCovers(ctx context.Context, repo string, n int, cutoff time.Time) (bool, error) {
	type ref struct {
		repo string
		n    int
	}
	var refs []ref
	owner, _, _ := strings.Cut(repo, "/")
	var own []PRState
	if err := f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/pulls?state=open&per_page=100&head=%s", repo, url.QueryEscape(owner+":"+branchFor(n))), nil, &own); err != nil {
		return false, err
	}
	for _, p := range own {
		if p.Head.Ref == branchFor(n) && p.Head.Repo != nil && strings.EqualFold(p.Head.Repo.FullName, repo) {
			refs = append(refs, ref{repo, p.Number})
		}
	}
	type event struct {
		Event  string `json:"event"`
		Source struct {
			Issue *struct {
				Number      int       `json:"number"`
				State       string    `json:"state"`
				Body        string    `json:"body"`
				PullRequest *struct{} `json:"pull_request"`
				Repository  struct {
					FullName string `json:"full_name"`
				} `json:"repository"`
			} `json:"issue"`
		} `json:"source"`
	}
	evs, err := allPages[event](ctx, f.gh, fmt.Sprintf("/repos/%s/issues/%d/timeline", repo, n))
	if err != nil {
		return false, err
	}
	for _, e := range slices.Backward(evs) {
		p := e.Source.Issue
		if e.Event != "cross-referenced" || p == nil || p.PullRequest == nil || p.State != "open" {
			continue
		}
		r := ref{p.Repository.FullName, p.Number}
		if r.repo == "" || strings.EqualFold(r.repo, repo) {
			r.repo = repo
		}
		if closesIssue(p.Body, r.repo, repo, n) && !slices.Contains(refs, r) {
			refs = append(refs, r)
		}
	}
	var firstErr error
	for _, r := range refs {
		live, err := f.livePR(ctx, r.repo, r.n, cutoff)
		if live {
			return true, nil
		}
		if err != nil && !isNotFound(err) && firstErr == nil {
			firstErr = err
		}
	}
	return false, firstErr
}

func (f *Forge) livePR(ctx context.Context, repo string, n int, cutoff time.Time) (bool, error) {
	p, err := f.GetPR(ctx, repo, n)
	if err != nil || p.MergeableState == "dirty" {
		return false, err
	}
	active, err := f.activeSince(ctx, repo, p, cutoff)
	if active && p.MergeableState == "unknown" {
		return false, fmt.Errorf("%w: %s#%d: GitHub has not computed yet whether it conflicts", errInfra, repo, n)
	}
	return active, err
}

func (f *Forge) activeSince(ctx context.Context, repo string, p *PRState, cutoff time.Time) (bool, error) {
	var c struct {
		Commit struct {
			Committer struct {
				Date time.Time `json:"date"`
			} `json:"committer"`
		} `json:"commit"`
	}
	if err := f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/commits/%s", repo, p.Head.SHA), nil, &c); err != nil {
		return false, err
	}
	if c.Commit.Committer.Date.After(cutoff) {
		return true, nil
	}
	byPerson := func(u User, body string) bool {
		return !strings.HasSuffix(u.Login, "[bot]") && !agentSigRE.MatchString(body)
	}
	for _, kind := range []string{"issues", "pulls"} {
		cs, err := allPages[Comment](ctx, f.gh, fmt.Sprintf("/repos/%s/%s/%d/comments", repo, kind, p.Number))
		if err != nil {
			return false, err
		}
		for _, c := range cs {
			if c.CreatedAt.After(cutoff) && byPerson(c.User, c.Body) {
				return true, nil
			}
		}
	}
	rs, err := allPages[Review](ctx, f.gh, fmt.Sprintf("/repos/%s/pulls/%d/reviews", repo, p.Number))
	for _, r := range rs {
		if r.SubmittedAt.After(cutoff) && byPerson(r.User, r.Body) {
			return true, nil
		}
	}
	return false, err
}

func closesIssue(body, prRepo, repo string, n int) bool {
	if prRepo == repo && closingRE(n).MatchString(body) {
		return true
	}
	q := regexp.QuoteMeta(repo)
	return regexp.MustCompile(`(?i)\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?):?\s+(?:` + q + `#|https://github\.com/` + q + `/issues/)` + strconv.Itoa(n) + `\b`).MatchString(body)
}
