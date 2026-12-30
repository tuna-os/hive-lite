// Batch merging: approved PRs that share files are merged onto one temporary
// branch, CI judges that branch once, and one merge commit lands them all.
//
// mergeGate stays the only judge of a PR: a PR is a member only on a tick where
// it would otherwise merge now. The open batch PR is the whole state (a marker
// in its body), so a restart adopts it. Git builds the branch; the forge only
// has to open a PR, report its checks, merge it and close it.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const batchPrefix = "hive-lite-batch/"

var (
	batchSettle = 2 * time.Minute // a new head's checks take a while to appear
	batchTTL    = 2 * time.Hour   // then its members merge one at a time
)

// batchForge is what batching asks of a forge.
type batchForge interface {
	Batchable(ctx context.Context, repo, base string) bool
	BatchPR(ctx context.Context, repo string) (*PRState, error)
	OpenPR(ctx context.Context, runID, repo, head, base, title, body string) (*PRState, error)
	UpdatePR(ctx context.Context, runID, repo string, old *PRState, title, body string) error
	ClosePR(ctx context.Context, runID, repo string, n int) error
	CIState(ctx context.Context, repo, base, sha string) (CI, error)
	Merge(ctx context.Context, repo string, pr int, sha, method string) error
}

var _ batchForge = (*Forge)(nil)

type member struct {
	b *Bead
	p *PRState
}

type bisect struct {
	suspects map[string]bool // head SHAs of a red batch
	size     int
}

type batchState struct {
	skip   map[string]bool // head SHAs that merge one at a time
	bisect map[string]*bisect
}

// Batchable: merge commits are allowed and no rule would refuse the batch PR.
// Anything unknown is a no, and the repo merges as without batching.
func (f *Forge) Batchable(ctx context.Context, repo, base string) bool {
	var r struct {
		Merge *bool `json:"allow_merge_commit"`
	}
	if f.gh.Do(ctx, "GET", "/repos/"+repo, nil, &r) != nil || r.Merge == nil || !*r.Merge {
		return false
	}
	var rules []struct {
		Type       string `json:"type"`
		Parameters struct {
			Approvals int  `json:"required_approving_review_count"`
			Owners    bool `json:"require_code_owner_review"`
		} `json:"parameters"`
	}
	if err := f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/rules/branches/%s", repo, urlPathEscape(base)), nil, &rules); err != nil && !isNotFound(err) {
		return false
	}
	for _, x := range rules {
		switch {
		case x.Type == "merge_queue", x.Type == "required_linear_history":
			return false
		case x.Type == "pull_request" && (x.Parameters.Approvals > 0 || x.Parameters.Owners):
			return false
		}
	}
	return true
}

func isBatchPR(repo string, p *PRState) bool {
	return p.Head.Repo != nil && strings.EqualFold(p.Head.Repo.FullName, repo) && strings.HasPrefix(p.Head.Ref, batchPrefix)
}

func (f *Forge) BatchPR(ctx context.Context, repo string) (*PRState, error) {
	prs, err := allPages[PRState](ctx, f.gh, fmt.Sprintf("/repos/%s/pulls?state=open", repo))
	if err != nil {
		return nil, err
	}
	for i := range prs {
		// The marker too: a person's branch with the same prefix is left alone.
		if _, ours := parseBatch(prs[i].Body); ours && isBatchPR(repo, &prs[i]) {
			return &prs[i], nil
		}
	}
	return nil, nil
}

// mayBatch: this PR, which the gate is about to merge, may go in a batch.
func (g *Governor) mayBatch(ctx context.Context, repo string, p *PRState, gs gateState) bool {
	if g.cfg.Governor.BatchSize < 2 || g.batch.skip[p.Head.SHA] || g.cfg.e2eProof(repo) != nil {
		return false
	}
	// A fork's code must not run with this repo's secrets; guarded and workflow
	// changes keep their own path.
	if p.Head.Repo == nil || !strings.EqualFold(p.Head.Repo.FullName, repo) || gs.hit != "" || len(gs.findings) > 0 {
		return false
	}
	if hasLabel(p.Labels, "needs-e2e") || hasLabel(p.Labels, "e2e-proof-required") {
		return false
	}
	return g.forge.Batchable(ctx, repo, p.Base.Ref)
}

var batchMarkRE = regexp.MustCompile(`<!-- hive-lite-batch at=(\d+) members=([0-9:a-f,]+) -->`)

type batchMark struct {
	at      time.Time
	numbers []int
	shas    []string
}

func parseBatch(body string) (m batchMark, ok bool) {
	s := batchMarkRE.FindStringSubmatch(body)
	if s == nil {
		return m, false
	}
	at, _ := strconv.ParseInt(s[1], 10, 64)
	m.at = time.Unix(at, 0)
	for _, x := range strings.Split(s[2], ",") {
		n, sha, _ := strings.Cut(x, ":")
		num, err := strconv.Atoi(n)
		if err != nil || sha == "" {
			return m, false
		}
		m.numbers, m.shas = append(m.numbers, num), append(m.shas, sha)
	}
	return m, true
}

// mergeTree merges head into cur without a checkout. conflict means git could not.
func (g *Git) mergeTree(ctx context.Context, dir, cur, head string) (tree string, conflict bool, err error) {
	out, err := g.run(ctx, dir, "rev-parse", "--verify", head+"^{commit}")
	if err != nil {
		return "", false, fmt.Errorf("%w: %s", err, out)
	}
	cmd, err := g.command(ctx, dir, "merge-tree", "--write-tree", cur, head)
	if err != nil {
		return "", false, err
	}
	b, err := cmd.Output()
	var x *exec.ExitError
	if errors.As(err, &x) && x.ExitCode() == 1 {
		return "", true, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("git merge-tree: %w", err)
	}
	tree, _, _ = strings.Cut(string(b), "\n")
	return tree, false, nil
}

// build merges the members onto tip in order. A member that conflicts is left
// out; alone lists those that conflict with tip itself.
func (g *Git) build(ctx context.Context, dir, tip string, ms []member) (head string, in, alone []member, err error) {
	head = tip
	for _, m := range ms {
		tree, conflict, err := g.mergeTree(ctx, dir, head, m.p.Head.SHA)
		if err != nil {
			return "", nil, nil, err
		}
		if conflict {
			if _, own, err := g.mergeTree(ctx, dir, tip, m.p.Head.SHA); err == nil && own {
				alone = append(alone, m)
			}
			continue
		}
		c, err := g.run(ctx, dir, "commit-tree", tree, "-p", head, "-p", m.p.Head.SHA, "-m", fmt.Sprintf("Merge #%d into the batch", m.p.Number))
		if err != nil {
			return "", nil, nil, err
		}
		head, in = strings.TrimSpace(c), append(in, m)
	}
	return head, in, alone, nil
}

// batchHolds: head is exactly the members merged onto tip, and nothing else.
// The branch and the PR body are not trusted to say so.
func (g *Git) batchHolds(ctx context.Context, dir, tip, head string, ms []member) bool {
	want, in, _, err := g.build(ctx, dir, tip, ms)
	if err != nil || len(in) != len(ms) {
		return false
	}
	trees, err := g.run(ctx, dir, "rev-parse", want+"^{tree}", head+"^{tree}")
	if f := strings.Fields(trees); err != nil || len(f) != 2 || f[0] != f[1] {
		return false
	}
	args := []string{"rev-list", head, "^" + tip}
	for _, m := range append([]string{tip}, heads(ms)...) {
		if _, err := g.run(ctx, dir, "merge-base", "--is-ancestor", m, head); err != nil {
			return false
		}
	}
	for _, sha := range heads(ms) {
		args = append(args, "^"+sha)
	}
	own, err := g.run(ctx, dir, args...)
	return err == nil && len(strings.Fields(own)) == len(ms)
}

func heads(ms []member) (out []string) {
	for _, m := range ms {
		out = append(out, m.p.Head.SHA)
	}
	return out
}

// sharing is the first set of at least two PRs that are joined by changed files,
// at most size of them.
func sharing(ms []member, files map[int][]string, size int) []member {
	for i := range ms {
		group, seen := []member{ms[i]}, map[string]bool{}
		for _, f := range files[ms[i].p.Number] {
			seen[f] = true
		}
		for grew := true; grew && len(group) < size; {
			grew = false
			for _, m := range ms[i+1:] {
				n := m.p.Number
				if len(group) >= size || m.p.Base.Ref != ms[i].p.Base.Ref || slices.ContainsFunc(group, func(x member) bool { return x.p.Number == n }) ||
					!slices.ContainsFunc(files[n], func(f string) bool { return seen[f] }) {
					continue
				}
				group, grew = append(group, m), true
				for _, f := range files[n] {
					seen[f] = true
				}
			}
		}
		if len(group) > 1 {
			return group
		}
	}
	return nil
}

// mergeBatch takes the PRs of repo that pass the gate now. While a batch is
// open nothing else that could be batched merges, so that its base stays put.
func (g *Governor) mergeBatch(ctx context.Context, repo string, ready []member) {
	var forge batchForge = g.forge
	open, err := forge.BatchPR(ctx, repo)
	if err != nil {
		log.Printf("%s: batch: %v", repo, err)
		return
	}
	if open != nil && hasHold(g.cfg, open.Labels) {
		return // a person froze it
	}
	slices.SortFunc(ready, func(a, b member) int { return a.p.Number - b.p.Number })
	if len(ready) == 0 && open == nil {
		return
	}
	git := g.roles.git
	dir, err := git.mirror(ctx, repo)
	if err != nil {
		log.Printf("%s: batch: mirror: %v", repo, err)
		return
	}
	tipOf := func(base string) (string, error) {
		out, err := git.run(ctx, dir, "rev-parse", "refs/heads/"+base)
		return strings.TrimSpace(out), err
	}
	if open != nil {
		if mark, ok := parseBatch(open.Body); ok {
			var ms []member
			for i, n := range mark.numbers {
				for _, m := range ready {
					if m.p.Number == n && m.p.Head.SHA == mark.shas[i] && m.p.Base.Ref == open.Base.Ref {
						ms = append(ms, m)
					}
				}
			}
			tip, err := tipOf(open.Base.Ref)
			if err != nil {
				return
			}
			if len(ms) == len(mark.numbers) && git.batchHolds(ctx, dir, tip, open.Head.SHA, ms) {
				again, closed := g.judgeBatch(ctx, repo, open, mark, ms)
				if !again {
					return
				}
				if closed {
					open = nil
				}
				ready = slices.DeleteFunc(ready, func(m member) bool { return g.batch.skip[m.p.Head.SHA] || m.b.Stage != StMergeReady })
			}
		}
	}

	var group []member
	if s := g.batch.bisect[repo]; s != nil {
		for _, m := range ready {
			if s.suspects[m.p.Head.SHA] && (len(group) == 0 || m.p.Base.Ref == group[0].p.Base.Ref) && len(group) < s.size {
				group = append(group, m)
			}
		}
		if len(group) == 0 {
			delete(g.batch.bisect, repo)
		}
	}
	if len(group) == 0 {
		files := map[int][]string{}
		for _, m := range ready {
			paths, _, err := g.forge.prPaths(ctx, repo, m.p.Number)
			if err != nil {
				log.Printf("%s: batch: files of #%d: %v", repo, m.p.Number, err)
				return
			}
			files[m.p.Number] = paths
		}
		group = sharing(ready, files, g.cfg.Governor.BatchSize)
	}
	bisecting := g.batch.bisect[repo] != nil
	if len(group) > 0 {
		base := group[0].p.Base.Ref
		tip, err := tipOf(base)
		if err != nil {
			return
		}
		head, in, alone, err := git.build(ctx, dir, tip, group)
		if err != nil {
			log.Printf("%s: batch: build: %v", repo, err)
			return
		}
		for _, m := range alone {
			log.Printf("%s: PR #%d is approved and conflicts with its base: conflict round", m.b.ID, m.p.Number)
			g.gateConflict(ctx, m.b, m.p)
			_ = g.store.Save(m.b)
			ready = slices.DeleteFunc(ready, func(x member) bool { return x.b == m.b })
		}
		if len(in) > 1 || (bisecting && len(in) == 1) {
			g.openBatch(ctx, repo, dir, base, head, open, in)
			return
		}
	}
	g.closeBatch(ctx, repo, open)
	for _, m := range ready {
		if g.mergeNow(ctx, m.b, m.p) {
			return // one merge per repo per tick
		}
	}
}

func (g *Governor) openBatch(ctx context.Context, repo, dir, base, head string, open *PRState, ms []member) {
	if open != nil && open.Base.Ref != base {
		g.closeBatch(ctx, repo, open)
		open = nil
	}
	if _, err := g.roles.git.run(ctx, dir, "push", "--force", g.roles.git.remote(repo), head+":refs/heads/"+batchPrefix+base); err != nil {
		log.Printf("%s: batch: push: %v", repo, err)
		g.skipBatch(ms) // e.g. a ruleset on new branches
		return
	}
	var marks, list, closes []string
	for _, m := range ms {
		marks = append(marks, fmt.Sprintf("%d:%s", m.p.Number, m.p.Head.SHA))
		list = append(list, fmt.Sprintf("#%d", m.p.Number))
		if m.b.Issue > 0 && closingRE(m.b.Issue).MatchString(m.p.Body) {
			closes = append(closes, fmt.Sprintf("Closes #%d", m.b.Issue))
		}
	}
	title := "chore: merge " + strings.Join(list, ", ") + " in one batch"
	body := fmt.Sprintf("<!-- hive-lite-batch at=%d members=%s -->\nhive-lite tests %s together here: they share files. If the checks pass, this merges and lands all of them. Do not push to this branch; add the hold label to stop it.\n\n%s",
		time.Now().Unix(), strings.Join(marks, ","), strings.Join(list, ", "), strings.Join(closes, "\n"))
	var err error
	if open == nil {
		_, err = g.forge.OpenPR(ctx, "", repo, batchPrefix+base, base, title, body)
	} else {
		err = g.forge.UpdatePR(ctx, "", repo, open, title, body)
	}
	if err != nil {
		log.Printf("%s: batch: %v", repo, err)
		g.skipBatch(ms)
		return
	}
	log.Printf("%s: batch of %s on %s: waiting for its checks", repo, strings.Join(list, " "), base)
}

func (g *Governor) skipBatch(ms []member) {
	for _, m := range ms {
		g.batch.skip[m.p.Head.SHA] = true
	}
}

func (g *Governor) closeBatch(ctx context.Context, repo string, open *PRState) {
	if open == nil {
		return
	}
	if err := g.forge.ClosePR(ctx, "", repo, open.Number); err != nil {
		log.Printf("%s: batch: close #%d: %v", repo, open.Number, err)
		return
	}
	g.deleteBatchBranch(ctx, repo, open.Head.Ref)
}

func (g *Governor) deleteBatchBranch(ctx context.Context, repo, branch string) {
	git := g.roles.git
	dir, err := git.mirror(ctx, repo)
	if err == nil {
		_, err = git.run(ctx, dir, "push", git.remote(repo), ":refs/heads/"+branch)
	}
	if err != nil {
		log.Printf("%s: batch: delete %s: %v", repo, branch, err) // the forge may have done it
	}
}

// judgeBatch acts on the checks of a batch that still holds its members on the
// base's tip. again: the caller goes on to build the next batch or to merge one
// PR; closed: the batch PR is gone.
func (g *Governor) judgeBatch(ctx context.Context, repo string, open *PRState, mark batchMark, ms []member) (again, closed bool) {
	base := open.Base.Ref
	ci, err := g.forge.CIState(ctx, repo, base, open.Head.SHA)
	if err != nil {
		return false, false
	}
	headState := ci.HeadState
	if ci.State == "success" && g.cfg.requiredChecksOnly(repo) {
		headState = "success"
	}
	var red []string
	if headState == "failure" || ci.State == "failure" {
		failed := g.forge.notOnBase(ctx, repo, base, ci.HeadFailures)
		red = failedCheckNames(failed)
		if len(red) == 0 {
			headState = "success" // red on the base too
		} else if len(g.forge.CancelledOnly(ctx, repo, failed)) > 0 {
			red, headState = nil, "pending" // cancelled says nothing
		}
	}
	old := time.Since(mark.at)
	switch {
	case len(red) > 0 && len(ms) > 1:
		s := &bisect{suspects: map[string]bool{}, size: len(ms) / 2}
		for _, sha := range heads(ms) {
			s.suspects[sha] = true
		}
		g.batch.bisect[repo] = s
		log.Printf("%s: batch #%d is red (%s): splitting it", repo, open.Number, strings.Join(red, ", "))
		return true, false
	case len(red) > 0 && g.holdsBase(ctx, repo, base, ms[0].p.Head.SHA):
		// The batch is the PR's own tree, which passed: the failure belongs to
		// the batch PR itself (a check of its title, branch or author).
		log.Printf("%s: batch #%d fails %s on the tree that #%d passed: it merges alone", repo, open.Number, strings.Join(red, ", "), ms[0].p.Number)
		g.skipBatch(ms)
		delete(g.batch.bisect, repo)
		g.closeBatch(ctx, repo, open)
		return true, true
	case len(red) > 0:
		m := ms[0]
		log.Printf("%s: PR #%d fails %s on top of %s: fix round", m.b.ID, m.p.Number, strings.Join(red, ", "), base)
		m.b.Stage, m.b.Verdict, m.b.ReviewNeeds, m.b.BackoffUntil = StPROpen, "REQUEST_CHANGES", "", 0
		m.b.VerdictBody = fmt.Sprintf("This PR passes its own checks but fails when it is merged with the current `%s` (%s, tested in #%d, commit %s). Merge `%s` into the branch and fix the failure.",
			base, strings.Join(red, ", "), open.Number, open.Head.SHA, base)
		_ = g.store.Save(m.b)
		delete(g.batch.bisect, repo)
		g.closeBatch(ctx, repo, open)
	case ci.State == "success" && headState == "success" && (ci.Idle || g.cfg.requiredChecksOnly(repo)) && len(ci.Checks) > 0 && old >= batchSettle && !g.unproven(repo, ci):
		g.landBatch(ctx, repo, open, ms)
	case old > batchTTL:
		log.Printf("%s: batch #%d did not finish in %s: its PRs merge one at a time", repo, open.Number, batchTTL)
		g.skipBatch(ms)
		delete(g.batch.bisect, repo)
		g.closeBatch(ctx, repo, open)
		return true, true
	}
	return false, false
}

// holdsBase: head already contains the base's tip.
func (g *Governor) holdsBase(ctx context.Context, repo, base, head string) bool {
	dir, err := g.roles.git.mirror(ctx, repo)
	if err == nil {
		_, err = g.roles.git.run(ctx, dir, "merge-base", "--is-ancestor", "refs/heads/"+base, head)
	}
	return err == nil
}

func (g *Governor) landBatch(ctx context.Context, repo string, open *PRState, ms []member) {
	for _, m := range ms {
		if err := g.admitted(ctx, m.b); err != nil {
			log.Printf("%s: batch #%d: %v", m.b.ID, open.Number, err)
			g.skipBatch([]member{m})
			return
		}
	}
	err := g.forge.Merge(ctx, repo, open.Number, open.Head.SHA, "merge")
	switch {
	case errors.Is(err, errInfra), errors.Is(err, errPaused), errors.Is(err, errQueued), errors.Is(err, errConflict):
		log.Printf("%s: batch #%d: %v", repo, open.Number, err)
		return
	case err != nil:
		log.Printf("%s: batch #%d: merge refused, its PRs merge one at a time: %v", repo, open.Number, err)
		g.skipBatch(ms)
		g.closeBatch(ctx, repo, open)
		return
	}
	for _, m := range ms {
		log.Printf("%s: merged PR #%d (batch #%d)", m.b.ID, m.p.Number, open.Number)
		m.b.Stage = StMerged
		m.b.resetConflicts()
		_ = g.store.Save(m.b)
		if s := g.batch.bisect[repo]; s != nil {
			delete(s.suspects, m.p.Head.SHA)
			s.size = max(1, len(s.suspects))
		}
	}
	g.deleteBatchBranch(ctx, repo, open.Head.Ref)
}
