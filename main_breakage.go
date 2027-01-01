package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	mainBreakageIssueMarker = "<!-- hive-lite:main-breakage:"
	mainBreakageWaitMark    = "main-breakage-issue:"
	mainBreakageRecheck     = 10 * time.Minute
)

var (
	mainBreakageSHA      = regexp.MustCompile(`\b[0-9a-f]{7,64}\b`)
	mainBreakageDateTime = regexp.MustCompile(`\b\d{4}-\d\d-\d\d[t ][0-9:.+-]+z?\b`)
)

type mainBreakageKey struct {
	check     string
	signature string
}

func mainBreakageWaitIssue(then string) (int, bool) {
	n, err := strconv.Atoi(strings.TrimPrefix(then, mainBreakageWaitMark))
	return n, strings.HasPrefix(then, mainBreakageWaitMark) && err == nil && n > 0
}

func (g *Governor) groupMainBreakages(ctx context.Context, repo string, issues []Issue, prs map[int]*PRState) (map[int]int, error) {
	if g.cfg.mode() == "advisory" || len(issues) == 0 || len(prs) == 0 {
		return nil, nil
	}
	required, err := g.forge.RequiredChecks(ctx, repo, "")
	if err != nil {
		return nil, fmt.Errorf("main-wide failure: required checks: %w", err)
	}
	if len(required) == 0 {
		return nil, nil
	}
	base, err := g.forge.DefaultBranch(ctx, repo)
	if err != nil {
		return nil, fmt.Errorf("main-wide failure: default branch: %w", err)
	}
	mainRuns, err := g.forge.CheckRuns(ctx, repo, base)
	if err != nil {
		return nil, fmt.Errorf("main-wide failure: checks on %s: %w", base, err)
	}
	mainStatuses, err := g.forge.CommitStatuses(ctx, repo, base)
	if err != nil {
		return nil, fmt.Errorf("main-wide failure: statuses on %s: %w", base, err)
	}
	requiredSet := make(map[string]bool, len(required))
	for _, name := range required {
		requiredSet[name] = true
	}
	mainSignatures := map[mainBreakageKey]bool{}
	for _, c := range latestRuns(mainRuns) {
		if requiredSet[c.Name] && c.Status == "completed" && c.Conclusion == "failure" {
			if sig := g.mainBreakageSignature(ctx, repo, c); sig != "" {
				mainSignatures[mainBreakageKey{c.Name, sig}] = true
			}
		}
	}
	for _, status := range mainStatuses {
		if requiredSet[status.Context] && (status.State == "failure" || status.State == "error") {
			if sig := mainBreakageTextSignature(status.Context + "\n" + status.Description); sig != "" {
				mainSignatures[mainBreakageKey{status.Context, sig}] = true
			}
		}
	}
	if len(mainSignatures) == 0 {
		return nil, nil
	}

	items := map[mainBreakageKey][]int{}
	for i := range issues {
		is := &issues[i]
		pr := prs[is.Number]
		if pr == nil || pr.Head.SHA == "" || pr.Base.Ref != base ||
			hasLabel(is.Labels, g.cfg.Labels.Hold) || strings.Contains(is.Body, mainBreakageIssueMarker) {
			continue
		}
		if g.cfg.parkedFor(is.Labels) {
			b, err := g.store.Bead(beadID(repo, is.Number))
			if err != nil {
				return nil, fmt.Errorf("main-wide failure: read item #%d: %w", is.Number, err)
			}
			if b == nil || !b.Escalated {
				continue
			}
		}
		runs, err := g.forge.CheckRuns(ctx, repo, pr.Head.SHA)
		if err != nil {
			return nil, fmt.Errorf("main-wide failure: checks on PR #%d: %w", pr.Number, err)
		}
		statuses, err := g.forge.CommitStatuses(ctx, repo, pr.Head.SHA)
		if err != nil {
			return nil, fmt.Errorf("main-wide failure: statuses on PR #%d: %w", pr.Number, err)
		}
		for _, c := range latestRuns(runs) {
			if !requiredSet[c.Name] || c.Status != "completed" || c.Conclusion != "failure" {
				continue
			}
			sig := g.mainBreakageSignature(ctx, repo, c)
			key := mainBreakageKey{c.Name, sig}
			if sig != "" && mainSignatures[key] && !slices.Contains(items[key], is.Number) {
				items[key] = append(items[key], is.Number)
			}
		}
		for _, status := range statuses {
			if !requiredSet[status.Context] || (status.State != "failure" && status.State != "error") {
				continue
			}
			sig := mainBreakageTextSignature(status.Context + "\n" + status.Description)
			key := mainBreakageKey{status.Context, sig}
			if sig != "" && mainSignatures[key] && !slices.Contains(items[key], is.Number) {
				items[key] = append(items[key], is.Number)
			}
		}
	}

	parked := map[int]int{}
	keys := make([]mainBreakageKey, 0, len(items))
	for key, nums := range items {
		if len(nums) >= 2 {
			keys = append(keys, key)
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].check != keys[j].check {
			return keys[i].check < keys[j].check
		}
		return keys[i].signature < keys[j].signature
	})
	for _, key := range keys {
		nums := items[key]
		sort.Ints(nums)
		issue, err := g.mainBreakageIssue(ctx, repo, base, key, nums)
		if err != nil {
			return nil, err
		}
		for _, n := range nums {
			if !g.resolvesIssue(beadID(repo, n), repo, prs[n], issue) {
				parked[n] = issue
			}
		}
	}
	return parked, nil
}

func (g *Governor) mainBreakageSignature(ctx context.Context, repo string, c CheckRun) string {
	text := strings.TrimSpace(g.forge.CheckLog(ctx, repo, c))
	if text == "" {
		text = strings.TrimSpace(c.Output.Summary)
	}
	return mainBreakageTextSignature(text)
}

// The signatures are part of the issues' markers, so the cut stays as it is.
func mainBreakageTextSignature(text string) string { return textSignature(text, 4000) }

// textSignature hashes the text without its times, SHAs and spacing, cut to max
// bytes unless max is 0.
func textSignature(text string, max int) string {
	if text == "" {
		return ""
	}
	text = strings.ToLower(text)
	text = mainBreakageDateTime.ReplaceAllString(text, "<time>")
	text = mainBreakageSHA.ReplaceAllString(text, "<sha>")
	text = strings.Join(strings.Fields(text), " ")
	if max > 0 && len(text) > max {
		text = text[:max]
	}
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func (g *Governor) mainBreakageIssue(ctx context.Context, repo, base string, key mainBreakageKey, items []int) (int, error) {
	fpSum := sha256.Sum256([]byte(strings.ToLower(repo) + "\x00" + key.check + "\x00" + key.signature))
	fp := "main-breakage-" + hex.EncodeToString(fpSum[:])
	marker := mainBreakageIssueMarker + fp + " -->"
	title := trunc(fmt.Sprintf("Main-wide breakage: %s failing on %s", key.check, repo), 200)
	var body strings.Builder
	fmt.Fprintf(&body, "Required check `%s` is failing on the default branch `%s` with the same failure signature as these actionable items. Resolve the main-branch failure here; hive-lite will resume the dependent items when this issue closes.\n\nFailure signature: `%s`\n\nAffected items:\n",
		strings.Join(strings.Fields(key.check), " "), base, key.signature[:16])
	for _, n := range items {
		fmt.Fprintf(&body, "- #%d\n", n)
	}
	fmt.Fprintf(&body, "\n%s", marker)
	content := body.String()

	return g.trackingIssue(ctx, repo, fp, marker, title, content, true, items[0])
}

// isTracker tells whether hive-lite filed the issue as a tracker whose marker
// begins with prefix. A marker is public, so anyone can write it into an issue,
// and hive-lite's other issues may quote it: hive-lite must be the author, and
// it must be the only hive-lite marker in the body.
func (f *Forge) isTracker(ctx context.Context, repo string, is *Issue, prefix string) (bool, error) {
	var markers []string
	for _, l := range strings.Split(is.Body, "\n") {
		if l = strings.TrimSpace(l); strings.HasPrefix(l, "<!-- hive-lite") {
			markers = append(markers, l)
		}
	}
	if len(markers) != 1 || !strings.HasPrefix(markers[0], prefix) {
		return false, nil
	}
	h, err := f.history(ctx, repo, is.Number)
	if err != nil {
		return false, fmt.Errorf("tracking issue: who wrote issue #%d: %w", is.Number, err)
	}
	return h.ViewerDidAuthor, nil
}

// trackingIssue gives the open issue with this marker, or files it, and makes it
// actionable. rewrite brings an open one up to the title and content.
func (g *Governor) trackingIssue(ctx context.Context, repo, fp, marker, title, content string, rewrite bool, source int) (int, error) {
	n := g.store.FollowUp(repo, fp)
	var existing *Issue
	if n > 0 {
		is, err := g.forge.GetIssue(ctx, repo, n)
		if err != nil && !isGone(err) {
			return 0, fmt.Errorf("tracking issue: read issue #%d: %w", n, err)
		}
		if err == nil && is.State != "closed" {
			ok, err := g.forge.isTracker(ctx, repo, is, marker)
			if err != nil {
				return 0, err
			}
			if ok {
				existing = is
			}
		}
	}
	if existing == nil {
		open, err := g.forge.OpenIssues(ctx, repo, 5)
		if err != nil {
			return 0, fmt.Errorf("tracking issue: find existing issue: %w", err)
		}
		for i := range open {
			ok, err := g.forge.isTracker(ctx, repo, &open[i], marker)
			if err != nil {
				return 0, err
			}
			if ok {
				existing = &open[i]
				break
			}
		}
	}
	if existing != nil {
		n = existing.Number
		if rewrite && (existing.Body != content || existing.Title != title) {
			if err := g.forge.UpdateIssue(ctx, "", repo, n, title, content); err != nil {
				return 0, fmt.Errorf("tracking issue: update issue #%d: %w", n, err)
			}
		}
		if !hasLabel(existing.Labels, g.cfg.Labels.Actionable) {
			if err := g.forge.AddLabel(ctx, "", repo, n, g.cfg.Labels.Actionable); err != nil {
				return 0, fmt.Errorf("tracking issue: label issue #%d actionable: %w", n, err)
			}
		}
	} else {
		var err error
		n, err = g.forge.CreateIssue(ctx, "", repo, title, content, []string{g.cfg.Labels.Actionable})
		if err != nil {
			return 0, fmt.Errorf("tracking issue: create issue: %w", err)
		}
	}
	g.store.SetFollowUp(repo, fp, n, repo, source)
	return n, nil
}

func (g *Governor) parkForMainBreakage(ctx context.Context, b *Bead, is *Issue, issue int) {
	g.parkOnIssue(ctx, b, is, issue,
		fmt.Sprintf("waiting for main-wide breakage issue #%d to close", issue),
		fmt.Sprintf("This item shares a required-check failure with the default branch. The main-wide breakage is tracked in issue #%d; this item waits for it to close.", issue))
}

// resolvesIssue tells whether the item's own PR is what closes issue n: its
// bundle takes n on, or the PR body closes it. Such an item must not wait for n.
func (g *Governor) resolvesIssue(id, repo string, pr *PRState, n int) bool {
	if pr != nil && closesIssue(pr.Body, repo, repo, n) {
		return true
	}
	comps, err := g.store.companions(id)
	if err != nil {
		log.Printf("%s: does its bundle take on issue #%d: %v", id, n, err)
	}
	return slices.ContainsFunc(comps, func(c *Bead) bool { return c.Issue == n })
}

// parkOnIssue makes the item wait until the issue closes.
func (g *Governor) parkOnIssue(ctx context.Context, b *Bead, is *Issue, issue int, lastError, status string) {
	if waitingOn, ok := mainBreakageWaitIssue(b.WaitThen); ok && waitingOn == issue && b.Stage == StWaiting {
		return
	}
	if b.Escalated {
		if err := g.unlabel(ctx, "", b, is); err != nil {
			log.Printf("%s: park for tracking issue #%d: remove park labels: %v", b.ID, issue, err)
			return
		}
		g.queue(ctx, b, "", false)
	}
	b.Stage = StWaiting
	b.Escalated = false
	b.WaitUntil = time.Now().Add(mainBreakageRecheck).Unix()
	b.WaitThen = fmt.Sprintf("%s%d", mainBreakageWaitMark, issue)
	b.DecideWhy = ""
	b.forgetVerifyRefusal()
	b.LastError = lastError
	g.status(ctx, "", b, status, "")
}
