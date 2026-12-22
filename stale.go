package main

// stale.go: hive-lite carries on PRs their authors left. An open PR in a
// managed repo that is not on a hive-lite/ branch, has not changed for
// leftAfter and names the issue it closes becomes that issue's item. Its
// commits move to hive-lite/<issue> with the author credited, the original
// closes with a pointer, and the pipeline drives the rest: rebase, CI
// fixes, review, merge. The maintainer, 2026-12-19: "Can hive-lite drive
// those PRs?" (52 of his agents' PRs sat open in tuna-desktop alone).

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

// leftAfter: how long a PR sits untouched before hive-lite takes it over.
const leftAfter = 48 * time.Hour

// leftInFlight: how many carried-on PRs a repo works at once (1: each one
// costs a full CI run per push, and CI minutes are the scarce thing). A
// carried-on PR counts against the repo's PR cap like any of hive-lite's:
// the cap limits the CI hive-lite drives, and tunaOS went to 6 open PRs
// against its cap of 3 on 2026-12-19 when carry-on skipped it.
const leftInFlight = 1

var (
	leftClosesRE = regexp.MustCompile(`(?i)\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?)\s+#(\d+)\b`)
	leftRefsRE   = regexp.MustCompile(`(?i)\brefs?\.?\s+#(\d+)\b`)
)

// leftPRIssue is the issue a PR body names in this repo, and the keyword to
// carry on: "Closes" for a PR that closes it, "Refs" for one that only
// refers to it. 0 when it names none.
func leftPRIssue(body string) (int, string) {
	kw, m := "Closes", leftClosesRE.FindStringSubmatch(body)
	if m == nil {
		kw, m = "Refs", leftRefsRE.FindStringSubmatch(body)
	}
	if m == nil {
		return 0, ""
	}
	n, _ := strconv.Atoi(m[1])
	return n, kw
}

// left says whether p is a PR its author left, one hive-lite should carry on.
func (g *Governor) left(repo string, p *PRState, now time.Time) bool {
	if p.Head.Repo == nil || !strings.EqualFold(p.Head.Repo.FullName, repo) {
		return false // a fork's PR is the contribute module's; hive-lite's own are driven already
	}
	if _, ok := issueOfBranch(p.Head.Ref); ok {
		return false
	}
	if p.UpdatedAt.IsZero() || now.Sub(p.UpdatedAt) < leftAfter || strings.HasSuffix(p.User.Login, "[bot]") || p.User.Login == "" {
		return false
	}
	for _, l := range p.Labels {
		n := strings.ToLower(l.Name)
		if l.Name == g.cfg.Labels.Hold || l.Name == g.cfg.Labels.NeedsHuman || l.Name == g.cfg.Labels.Operator || n == "do-not-merge" || slices.Contains(g.cfg.Intake.SkipLabels, n) {
			return false
		}
	}
	return true
}

// carryOnLeft takes over at most one left PR in repo per tick, while fewer
// than leftInFlight carried-on PRs are open there and the repo is under its
// PR cap.
func (g *Governor) carryOnLeft(ctx context.Context, repo string, ours, all map[int]*PRState) {
	if len(ours) >= g.cfg.openPRCap(repo) {
		return
	}
	busy, err := g.store.Beads("repo = ? AND author_agent LIKE 'adopted:%' AND stage IN (?, ?, ?)", repo, StPROpen, StFixing, StMergeReady)
	if err != nil || len(busy) >= leftInFlight {
		return
	}
	var nums []int
	for n := range all {
		nums = append(nums, n)
	}
	slices.Sort(nums) // oldest first
	now := time.Now()
	for _, n := range nums {
		p := all[n]
		key := fmt.Sprintf("%s#%d", repo, n)
		g.mu.Lock()
		tried := g.triedLeft[key]
		g.mu.Unlock()
		if tried || !g.left(repo, p, now) {
			continue
		}
		issue, kw := leftPRIssue(p.Body)
		if issue == 0 || ours[issue] != nil {
			continue
		}
		g.mu.Lock()
		g.triedLeft[key] = true // once per start, whatever happens
		g.mu.Unlock()
		is, err := g.forge.GetIssue(ctx, repo, issue)
		if err != nil || is.PullRequest != nil || is.State != "open" || g.cfg.parkedFor(is.Labels) || hasLabel(is.Labels, g.cfg.Labels.Hold) {
			continue
		}
		b, err := g.store.Ensure(repo, issue, is.Title, is.HTMLURL)
		if err != nil || g.running(b.ID) || (b.PR != 0 && all[b.PR] != nil) || (g.contrib != nil && g.store.Leased(b.ID)) || g.store.bundleState(b.ID) == "open" {
			continue
		}
		days := int(now.Sub(p.UpdatedAt).Hours() / 24)
		np, err := continuePR(ctx, g.roles.git, g.forge, g.forge.gh, b, p, p.User.Login,
			fmt.Sprintf("it had not changed for %d days", days), kw, fmt.Sprintf("it had not changed for %d days", days))
		if err != nil {
			log.Printf("%s: carry on PR #%d: %v", b.ID, n, err)
			continue
		}
		ours[issue] = np // this tick's pipeline sees the continuation, not a vanished PR
		_ = g.forge.AddLabel(ctx, "", repo, issue, g.cfg.Labels.Actionable)
		b.PR, b.HeadSHA, b.AuthorAgent, b.Stage = np.Number, np.Head.SHA, "adopted:"+p.User.Login, StPROpen
		b.Retries, b.Escalated, b.LastError, b.Verdict, b.ReviewSHA, b.MalformedNoChange = 0, false, "", "", "", 0
		if err := g.store.Save(b); err != nil {
			log.Printf("%s: save: %v", b.ID, err)
		}
		log.Printf("%s: carried on %s's PR #%d as #%d (untouched %d days)", b.ID, p.User.Login, n, np.Number, days)
		return
	}
}

// continuePR continues pr in hive-lite's own branch for b's issue: its head
// becomes hive-lite/<issue>, a PR from there credits the author, and the
// original closes with a pointer to it.
func continuePR(ctx context.Context, git *Git, forge *Forge, gh *GH, b *Bead, pr *PRState, login, why, keyword, toAuthor string) (*PRState, error) {
	mirror, err := git.mirror(ctx, b.Repo)
	if err != nil {
		return nil, err
	}
	branch := branchFor(b.Issue)
	if _, err := git.run(ctx, mirror, "fetch", "--force", git.remote(b.Repo), fmt.Sprintf("+refs/pull/%d/head:refs/heads/%s", pr.Number, branch)); err != nil {
		return nil, err
	}
	if _, err := git.run(ctx, mirror, "push", "--force", git.remote(b.Repo), "refs/heads/"+branch+":refs/heads/"+branch); err != nil {
		return nil, err
	}
	var u struct {
		ID int64 `json:"id"`
	}
	_ = gh.Do(ctx, "GET", "/users/"+login, nil, &u)
	base, _ := forge.DefaultBranch(ctx, b.Repo)
	body := fmt.Sprintf("Continues #%d by @%s: %s, so hive-lite carries it on from the same commits.\n\n%s #%d\n\nCo-authored-by: %s <%d+%s@users.noreply.github.com>",
		pr.Number, login, why, keyword, b.Issue, login, u.ID, login)
	np, err := forge.OpenPR(ctx, "", b.Repo, branch, base, pr.Title, body)
	if err != nil {
		return nil, err
	}
	_ = forge.Comment(ctx, "", b.Repo, pr.Number, fmt.Sprintf("🐝 hive-lite continues this in #%d (%s). Your commits and credit carry over.", np.Number, toAuthor))
	_ = forge.ClosePR(ctx, "", b.Repo, pr.Number)
	return np, nil
}
