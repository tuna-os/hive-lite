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

const leftInFlight = 1

var (
	leftClosesRE = regexp.MustCompile(`(?i)\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?)\s+#(\d+)\b`)
	leftRefsRE   = regexp.MustCompile(`(?i)\brefs?\.?\s+#(\d+)\b`)
)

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

func (g *Governor) left(repo string, p *PRState, now time.Time) bool {
	if p.Head.Repo == nil || !strings.EqualFold(p.Head.Repo.FullName, repo) {
		return false
	}
	if _, ok := issueOfBranch(p.Head.Ref); ok {
		return false
	}
	after := g.cfg.carryOnAfter()
	if after <= 0 || p.UpdatedAt.IsZero() || now.Sub(p.UpdatedAt) < after || strings.HasSuffix(p.User.Login, "[bot]") || p.User.Login == "" {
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

func (g *Governor) carryOnLeft(ctx context.Context, repo string, ours, all map[int]*PRState) {
	if g.cfg.carryOnAfter() <= 0 || len(ours) >= g.openPRCap(repo) {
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
	slices.Sort(nums)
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
		g.triedLeft[key] = true
		g.mu.Unlock()
		is, err := g.forge.GetIssue(ctx, repo, issue)
		if err != nil || is.PullRequest != nil || is.State != "open" || g.cfg.parkedFor(is.Labels) || hasLabel(is.Labels, g.cfg.Labels.Hold) {
			continue
		}
		b, err := g.store.Ensure(repo, issue, is.Title, is.HTMLURL)
		if err != nil || g.running(b.ID) || (b.PR != 0 && all[b.PR] != nil) || (g.contrib != nil && g.store.Leased(b.ID)) || g.store.bundleState(b.ID) == "open" {
			continue
		}
		// The verdict goes below, and its PR may have merged unnoticed.
		if _, err := keepIfMerged(ctx, g.forge, b); err != nil {
			log.Printf("%s: carry on PR #%d: %v", b.ID, n, err)
			g.mu.Lock()
			delete(g.triedLeft, key)
			g.mu.Unlock()
			continue
		}
		days := int(now.Sub(p.UpdatedAt).Hours() / 24)
		np, err := continuePR(ctx, g.roles.git, g.forge, g.forge.gh, b, p, p.User.Login,
			fmt.Sprintf("it had not changed for %d days", days), kw, fmt.Sprintf("it had not changed for %d days", days))
		if err != nil {
			log.Printf("%s: carry on PR #%d: %v", b.ID, n, err)
			continue
		}
		ours[issue] = np
		_ = g.forge.AddLabel(ctx, "", repo, issue, g.cfg.Labels.Actionable)
		b.unjudge()
		b.UnpushedFix = "" // of the PR that was closed
		b.PR, b.HeadSHA, b.AuthorAgent, b.Stage = np.Number, np.Head.SHA, "adopted:"+p.User.Login, StPROpen
		b.Retries, b.Escalated, b.LastError, b.Verdict, b.ReviewSHA, b.MalformedNoChange, b.RefusedChange = 0, false, "", "", "", 0, ""
		if err := g.store.Save(b); err != nil {
			log.Printf("%s: save: %v", b.ID, err)
		}
		log.Printf("%s: carried on %s's PR #%d as #%d (untouched %d days)", b.ID, p.User.Login, n, np.Number, days)
		return
	}
}

func continuePR(ctx context.Context, git *Git, forge *Forge, gh *GH, b *Bead, pr *PRState, login, why, keyword, toAuthor string) (*PRState, error) {
	base, err := forge.BaseBranch(ctx, b)
	if err != nil {
		return nil, err
	}
	// Its commits go on unchanged: on another base the new PR would bring in that branch's own commits.
	if pr.Base.Ref != base {
		return nil, fmt.Errorf("%w: PR #%d targets %q, but the item's base branch is %q, so hive-lite does not carry its commits on", errBase, pr.Number, pr.Base.Ref, base)
	}
	mirror, err := git.mirror(ctx, b.Repo)
	if err != nil {
		return nil, err
	}
	branch := branchFor(b.Issue)
	if _, err := git.runInMirror(ctx, mirror, "fetch", "--force", git.remote(b.Repo), fmt.Sprintf("+refs/pull/%d/head:refs/heads/%s", pr.Number, branch)); err != nil {
		return nil, err
	}
	if _, err := git.run(ctx, mirror, "push", "--force", git.remote(b.Repo), "refs/heads/"+branch+":refs/heads/"+branch); err != nil {
		return nil, err
	}
	var u struct {
		ID int64 `json:"id"`
	}
	_ = gh.Do(ctx, "GET", "/users/"+login, nil, &u)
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
