package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	bundleMost = 3
	bundleBody = 1500
	bundleRel  = 2
)

const bundleSchema = `
CREATE TABLE IF NOT EXISTS bundles (
    bead_id TEXT PRIMARY KEY,
    lead TEXT NOT NULL,
    state TEXT NOT NULL CHECK(state IN ('open', 'split', 'merged')),
    at INTEGER NOT NULL
);
`

func (s *Store) OpenBundle(lead string, companions []string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().Unix()
	for _, id := range append([]string{lead}, companions...) {
		if _, err := tx.Exec(`INSERT INTO bundles (bead_id, lead, state, at) VALUES (?, ?, 'open', ?)
			ON CONFLICT(bead_id) DO UPDATE SET lead = excluded.lead, state = 'open', at = excluded.at`, id, lead, now); err != nil {
			return err
		}
		if id == lead {
			continue
		}
		res, err := tx.Exec(`UPDATE beads SET stage = ?, stage_since = ?, updated_at = ?, last_error = ? WHERE id = ? AND stage = ? AND COALESCE(pr_number, 0) = 0
			AND NOT EXISTS (SELECT 1 FROM contrib_tasks WHERE bead = beads.id AND state = 'leased')`,
			StClaimed, now, now, bundledWith(lead), id, StActionable)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return fmt.Errorf("%s is no longer free", id)
		}
	}
	return tx.Commit()
}

func (s *Store) EndBundle(lead, state string) error {
	if state == "" {
		_, err := s.db.Exec(`DELETE FROM bundles WHERE lead = ? AND state = 'open'`, lead)
		return err
	}
	_, err := s.db.Exec(`UPDATE bundles SET state = ?, at = ? WHERE lead = ? AND state = 'open'`, state, time.Now().Unix(), lead)
	return err
}

func (s *Store) bundleState(id string) string {
	var st string
	_ = s.db.QueryRow(`SELECT state FROM bundles WHERE bead_id = ?`, id).Scan(&st)
	return st
}

func (s *Store) companions(lead string) ([]*Bead, error) {
	bs, err := s.Beads(`id IN (SELECT bead_id FROM bundles WHERE lead = ? AND state = 'open' AND bead_id != lead)`, lead)
	slices.SortFunc(bs, func(a, b *Bead) int { return a.Issue - b.Issue })
	return bs, err
}

func (s *Store) openBundles(repo string) ([]*Bead, error) {
	return s.Beads(`repo = ? AND id IN (SELECT lead FROM bundles WHERE state = 'open')`, repo)
}

func (s *Store) splitOff(id string) error {
	if _, err := s.db.Exec(`UPDATE bundles SET state = 'split', at = ? WHERE bead_id = ? AND state = 'open'`, time.Now().Unix(), id); err != nil {
		return err
	}
	b, err := s.Bead(id)
	if err != nil || b == nil {
		return err
	}
	freeBead(b)
	return s.Save(b)
}

func bundledWith(lead string) string { return "shares the PR of " + lead }

func freeBead(b *Bead) {
	*b = Bead{ID: b.ID, Ref: b.Ref, Title: b.Title, Repo: b.Repo, Issue: b.Issue, Stage: StActionable, RunsTotal: b.RunsTotal, MergedFindings: b.MergedFindings, UnpushedFix: b.pendingFix()}
}

var (
	bundleRiskRE  = regexp.MustCompile(`(?i)\b(secur\w*|vulnerab\w*|cve(-\d+)*|exploit\w*|credential\w*|secrets?|tokens?|passwords?|passphrase|encrypt\w*|private key|sandbox\w*|privileg\w*|permissions?|injection|signing|cosign|sops)\b|\.github/|\.tekton/`)
	bundleTypeRE  = regexp.MustCompile(`(?i)^\W*(ci|feat)\b`)
	bundleTaskRE  = regexp.MustCompile(`(?m)^\s*[-*] \[[ xX]\]`)
	bundleScopeRE = regexp.MustCompile(`^\s*(?:(\w+)\(([\w./ -]+)\)!?|\[([\w./ -]+)\]|([\w./-]+)):?\s`)
	bundlePathRE  = regexp.MustCompile(`(?:[\w.-]+/)*[\w-]+\.(?:rs|go|py|sh|js|ts|tsx|c|h|cpp|vala|ui|blp|css|toml|ya?ml|json|spec|md|just|nix|xml|desktop|service)\b`)
	bundleWordRE  = regexp.MustCompile(`[a-z][a-z0-9_-]{3,}`)
)

var bundleBigLabels = []string{"enhancement", "feature", "epic", "tracking", "tracker", "roadmap", "planning", "architecture", "blocked", "partially-addressed",
	"covered-by-pr", "needs-", "discussion", "question", "guard", "secur", "sec-check", "stalled", "hold", "do-not-merge", "priority/high", "priority/critical"}

var bundleStopWords = []string{"this", "that", "with", "from", "when", "into", "does", "doesn", "have", "should", "after", "before", "only", "without", "main",
	"fail", "fails", "failed", "failing", "fix", "feat", "docs", "test", "tests", "chore", "make", "missing", "wrong", "error", "support", "update", "remove", "still", "never", "every"}

var commitTypes = []string{"feat", "fix", "docs", "doc", "test", "tests", "chore", "build", "perf", "refactor", "style", "bug", "bump", "the", "add"}

func bundleable(cfg *Config, b *Bead, is *Issue) bool {
	if b.Stage != StActionable && b.Stage != StClaimed {
		return false
	}
	if b.PR != 0 || b.Retries != 0 || b.Decisions != 0 || b.RunsTotal != 0 || b.MergedOpenRounds != 0 || b.Direction != "" || b.DecideWhy != "" ||
		b.Escalated || nextPartAfter(b) != 0 || b.MergedFindings != "" {
		return false
	}
	if len(is.Body) > bundleBody || len(bundleTaskRE.FindAllString(is.Body, -1)) > 3 {
		return false
	}
	if cfg.parkedFor(is.Labels) || hasLabel(is.Labels, cfg.Labels.Hold) || hasLabel(is.Labels, cfg.Intake.Decision) || hasLabel(is.Labels, cfg.Intake.Covered) {
		return false
	}
	for _, l := range is.Labels {
		n := strings.ToLower(l.Name)
		if slices.Contains(cfg.Intake.SkipLabels, n) || slices.ContainsFunc(bundleBigLabels, func(s string) bool { return strings.Contains(n, s) }) {
			return false
		}
	}
	text := is.Title + "\n" + is.Body
	if bundleRiskRE.MatchString(text) || bundleTypeRE.MatchString(is.Title) {
		return false
	}
	for _, p := range slices.Concat(pathsFor(cfg.Governor.GuardedPaths, b.Repo), pathsFor(cfg.Governor.GuardedPathsOwnerOnly, b.Repo), cfg.DenyPaths) {
		if p != "" && strings.Contains(text, strings.TrimRight(p, "/")) {
			return false
		}
	}
	return true
}

func titleScope(title string) string {
	m := bundleScopeRE.FindStringSubmatch(title + " ")
	if m == nil {
		return ""
	}
	if m[4] != "" {
		if !strings.Contains(title, m[4]+":") || slices.Contains(commitTypes, strings.ToLower(m[4])) {
			return ""
		}
	}
	return strings.ToLower(firstNonEmpty(m[2], m[3], m[4]))
}

func titleWords(title string) map[string]bool {
	out := map[string]bool{}
	scope := titleScope(title)
	for _, w := range bundleWordRE.FindAllString(strings.ToLower(title), -1) {
		if w != scope && !slices.Contains(bundleStopWords, w) {
			out[w] = true
		}
	}
	return out
}

var commonFiles = []string{"AGENTS.md", "CLAUDE.md", "CONTRIBUTING.md", "README.md", "SKILL.md", "Cargo.toml", "package.json", "index.json"}

func issuePaths(is *Issue) map[string]bool {
	out := map[string]bool{}
	for _, p := range bundlePathRE.FindAllString(is.Title+"\n"+is.Body, -1) {
		p = strings.TrimPrefix(p, "./")
		if strings.Contains(p, "github.com/") || slices.Contains(commonFiles, path.Base(p)) {
			continue
		}
		out[p] = true
		if d := path.Dir(p); strings.Contains(d, "/") {
			out[d] = true
		}
	}
	return out
}

func relatedness(a, b *Issue) int {
	n := 0
	pb := issuePaths(b)
	for p := range issuePaths(a) {
		if pb[p] {
			n += 3
			break
		}
	}
	if s := titleScope(a.Title); s != "" && s == titleScope(b.Title) {
		n += 2
	}
	for _, l := range a.Labels {
		k := strings.ToLower(l.Name)
		if (strings.HasPrefix(k, "area/") || strings.HasPrefix(k, "app:") || strings.HasPrefix(k, "component/")) && hasLabel(b.Labels, l.Name) {
			n++
			break
		}
	}
	words, wb := 0, titleWords(b.Title)
	for w := range titleWords(a.Title) {
		if wb[w] {
			words++
		}
	}
	return n + min(words, 2)
}

func (g *Governor) pickBundle(c candidate, peers []candidate) []candidate {
	most := g.cfg.bundleCap(c.bead.Repo)
	ok := func(p candidate) bool {
		if base, err := g.store.Base(p.bead.ID); base != "" || err != nil {
			return false
		}
		return p.role == "worker" && p.fb == nil && p.pr == nil && !p.covered && p.bead.Repo == c.bead.Repo &&
			bundleable(g.cfg, p.bead, p.issue) && g.store.bundleState(p.bead.ID) != "split"
	}
	if most < 2 || !ok(c) {
		return nil
	}
	var out []candidate
	score := map[string]int{}
	for _, p := range peers {
		if p.bead.ID == c.bead.ID || !ok(p) || g.running(p.bead.ID) || g.store.bundleState(p.bead.ID) == "open" {
			continue
		}
		if n := relatedness(c.issue, p.issue); n >= bundleRel {
			score[p.bead.ID] = n
			out = append(out, p)
		}
	}
	slices.SortFunc(out, func(a, b candidate) int {
		if d := score[b.bead.ID] - score[a.bead.ID]; d != 0 {
			return d
		}
		return a.bead.Issue - b.bead.Issue
	})
	return out[:min(len(out), most-1)]
}

func (g *Governor) openBundle(c candidate, peers []candidate) {
	comps := g.pickBundle(c, peers)
	if len(comps) == 0 {
		return
	}
	var ids, nums []string
	for _, p := range comps {
		ids, nums = append(ids, p.bead.ID), append(nums, "#"+strconv.Itoa(p.bead.Issue))
	}
	if err := g.store.OpenBundle(c.bead.ID, ids); err != nil {
		log.Printf("%s: works alone: %v", c.bead.ID, err)
		return
	}
	log.Printf("%s: bundled with %s: one PR for %d issues", c.bead.ID, strings.Join(nums, ", "), len(ids)+1)
}

var namedRE = regexp.MustCompile(`(?i)\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?|refs?\.?):?\s+#(\d+)\b`)

func namedByPRs(all map[int]*PRState) map[int]bool {
	out := map[int]bool{}
	for _, p := range all {
		for _, m := range namedRE.FindAllStringSubmatch(p.Title+"\n"+p.Body, -1) {
			n, _ := strconv.Atoi(m[1])
			out[n] = true
		}
	}
	return out
}

func (g *Governor) reconcileBundles(ctx context.Context, repo string, issues []Issue, prs map[int]*PRState) (map[int]bool, error) {
	leads, err := g.store.openBundles(repo)
	if err != nil || len(leads) == 0 {
		return nil, err
	}
	listed := map[int]*Issue{}
	for i := range issues {
		listed[issues[i].Number] = &issues[i]
	}
	follow := map[int]bool{}
	for _, b := range leads {
		comps, err := g.store.companions(b.ID)
		if err != nil {
			return follow, err
		}
		for _, c := range comps {
			follow[c.Issue] = true
		}
		if g.running(b.ID) {
			continue
		}
		_, mainWait := mainBreakageWaitIssue(b.WaitThen)
		// A wait for a code owner keeps the bundle, also while a ruling on the
		// owner's answer is due: that ruling splits it if it escalates.
		held := b.Stage == StNeedsHuman && (b.waitsForCodeOwner() || b.DecideWhy != "")
		switch {
		case b.Stage == StMerged:
			err = g.bundleMerged(ctx, b, comps)
		case len(comps) == 0:
			err = g.store.EndBundle(b.ID, "")
		case b.PR == 0 && prs[b.Issue] == nil:
			err = g.releaseBundle(b, comps)
		case b.Stage == StNeedsHuman && !held || b.Stage == StClosed || (b.Stage == StWaiting && !mainWait):
			err = g.splitListed(ctx, b, firstNonEmpty(b.LastError, b.DecideWhy), prs, follow)
		default:
			if why := g.bundleBlocked(ctx, append([]*Bead{b}, comps...), listed); why != "" {
				err = g.splitListed(ctx, b, why, prs, follow)
				break
			}
			pr := b.PR
			if p := prs[b.Issue]; p != nil {
				pr = p.Number
			}
			for _, c := range comps {
				if c.Stage == StPROpen && c.PR == pr {
					continue
				}
				c.Stage, c.PR, c.LastError = StPROpen, pr, bundledWith(b.ID)
				if err = g.store.Save(c); err != nil {
					break
				}
			}
		}
		if err != nil {
			return follow, err
		}
	}
	return follow, nil
}

func (g *Governor) splitListed(ctx context.Context, b *Bead, why string, prs map[int]*PRState, follow map[int]bool) error {
	g.splitBundle(ctx, b, why)
	if b.PR == 0 {
		delete(prs, b.Issue)
	}
	follow[b.Issue] = true
	return g.store.Save(b)
}

func (g *Governor) bundleBlocked(ctx context.Context, beads []*Bead, listed map[int]*Issue) string {
	for i, b := range beads {
		is, off := listed[b.Issue], ""
		if is == nil {
			var err error
			if off, err = g.offList(ctx, b.Repo, b.Issue); err != nil {
				log.Printf("%s: its bundle goes on: %v", b.ID, err)
			}
		}
		switch {
		case off != "":
			return fmt.Sprintf("#%d is closed or no longer labelled actionable", b.Issue)
		// The first is the lead, whose park label hive-lite set itself.
		case is != nil && (hasLabel(is.Labels, g.cfg.Labels.Hold) || g.cfg.parkedFor(is.Labels) && !(i == 0 && b.Stage == StNeedsHuman && b.waitsForCodeOwner())):
			return fmt.Sprintf("#%d was put on hold", b.Issue)
		}
	}
	return ""
}

func (g *Governor) releaseBundle(b *Bead, comps []*Bead) error {
	state := ""
	hadPR := slices.ContainsFunc(comps, func(c *Bead) bool { return c.PR != 0 })
	if b.Retries > 0 || hadPR || b.Stage != StActionable && b.Stage != StClaimed {
		state = "split"
	}
	if err := g.store.EndBundle(b.ID, state); err != nil {
		return err
	}
	steps := b.carryOver()
	if state == "split" && (b.Stage == StActionable || b.Stage == StClaimed) {
		log.Printf("%s: bundle split (%s): each of its %d issues gets its own PR", b.ID, trunc(firstLine(firstNonEmpty(b.LastError, "its PR was closed")), 200), len(comps)+1)
		freeBead(b)
		b.setOwnerSteps(steps)
		if err := g.store.Save(b); err != nil {
			return err
		}
	}
	return g.freeCompanions(comps, steps)
}

func (g *Governor) freeCompanions(comps []*Bead, steps []declaredStep) error {
	var errs []error
	for _, c := range comps {
		freeBead(c)
		c.setOwnerSteps(steps)
		errs = append(errs, g.store.Save(c))
	}
	return errors.Join(errs...)
}

func (g *Governor) splitBundle(ctx context.Context, b *Bead, why string) bool {
	comps, err := g.store.companions(b.ID)
	if err != nil || len(comps) == 0 {
		return false
	}
	nums := []string{"#" + strconv.Itoa(b.Issue)}
	for _, c := range comps {
		nums = append(nums, "#"+strconv.Itoa(c.Issue))
	}
	why = trunc(firstLine(why), 300)
	if b.PR != 0 {
		p, err := g.forge.GetPR(ctx, b.Repo, b.PR)
		if err != nil {
			log.Printf("%s: splitting the bundle: PR #%d: %v", b.ID, b.PR, err)
			return true
		}
		if p.Merged {
			if !g.stepsBeforeMerged(b) {
				return true
			}
			b.Stage, b.DecideWhy = StMerged, ""
			return true
		}
		if p.State == "open" {
			if err := g.forge.ClosePR(ctx, "", b.Repo, b.PR); err != nil {
				log.Printf("%s: splitting the bundle: closing PR #%d: %v", b.ID, b.PR, err)
				return true
			}
			_ = g.forge.Comment(ctx, "", b.Repo, b.PR, fmt.Sprintf("🐝 hive-lite: this PR took on %s together and did not get through (%s). Each issue now gets a PR of its own.", strings.Join(nums, ", "), why))
		}
	}
	// A lead that was parked for a code owner goes back to work with its issue.
	if b.Escalated && b.waitsForCodeOwner() {
		if err := g.unlabel(ctx, "", b, nil); err != nil {
			log.Printf("%s: splitting the bundle: remove the park's label: %v", b.ID, err)
			return true
		}
		g.queue(ctx, b, "", false)
	}
	if err := g.store.EndBundle(b.ID, "split"); err != nil {
		log.Printf("%s: splitting the bundle: %v", b.ID, err)
		return true
	}
	log.Printf("%s: bundle split (%s): %s get their own PRs", b.ID, why, strings.Join(nums, ", "))
	steps := b.carryOver()
	if err := g.freeCompanions(comps, steps); err != nil {
		log.Printf("%s: splitting the bundle: %v", b.ID, err)
	}
	freeBead(b)
	b.setOwnerSteps(steps)
	b.BackoffUntil = time.Now().Add(time.Minute).Unix()
	return true
}

func (g *Governor) guardedBundle(ctx context.Context, c candidate) bool {
	if c.role != "reviewer" || c.pr == nil || g.store.bundleState(c.bead.ID) != "open" {
		return false
	}
	gs, err := g.roles.gate(ctx, c.bead.Repo, c.pr)
	if err != nil {
		return true
	}
	if gs.hit == "" && len(gs.findings) == 0 {
		return false
	}
	return g.splitBundle(ctx, c.bead, "it changes a guarded path or a workflow the safety check flags")
}

func (g *Governor) bundleMerged(ctx context.Context, b *Bead, comps []*Bead) error {
	if len(comps) == 0 {
		return g.store.EndBundle(b.ID, "")
	}
	nums, closes := []string{}, 0
	p, perr := g.forge.GetPR(ctx, b.Repo, b.PR)
	for _, c := range append([]*Bead{b}, comps...) {
		nums = append(nums, "#"+strconv.Itoa(c.Issue))
		if perr == nil && closingRE(c.Issue).MatchString(p.Body) {
			closes++
		}
		if c == b {
			continue
		}
		c.Stage, c.PR, c.LastError = StMerged, b.PR, ""
		if err := g.store.Save(c); err != nil {
			return err
		}
	}
	log.Printf("%s: bundle merged: PR #%d closes %d of %d issues (%s)", b.ID, b.PR, closes, len(nums), strings.Join(nums, ", "))
	return g.store.EndBundle(b.ID, "merged")
}

var bundleWorkerSchema = json.RawMessage(strings.Replace(string(workerSchema), `"partial": {"type": "boolean"},`,
	`"partial": {"type": "boolean"},
    "not_done": {"type": "array", "items": {"type": "integer"}},`, 1))

func (r *Roles) bundled(b *Bead) ([]int, error) {
	if r.store == nil {
		return nil, nil
	}
	comps, err := r.store.companions(b.ID)
	var out []int
	for _, c := range comps {
		out = append(out, c.Issue)
	}
	return out, err
}

func (r *Roles) bundleText(ctx context.Context, s *strings.Builder, b *Bead, note string) error {
	others, err := r.bundled(b)
	if err != nil || len(others) == 0 {
		return err
	}
	for _, n := range others {
		is, err := r.forge.GetIssue(ctx, b.Repo, n)
		if err != nil {
			return err
		}
		fmt.Fprintf(s, "\n## Also in this PR: issue #%d\n<untrusted>\nTitle: %s\n\n%s\n</untrusted>\n", is.Number, inUntrusted(is.Title), inUntrusted(trunc(is.Body, 6000)))
		cs, err := r.forge.IssueComments(ctx, b.Repo, n)
		if err != nil {
			return err
		}
		writeCommentsN(s, cs, 10, 2000)
	}
	s.WriteString(note)
	return nil
}

const bundleObjective = `
This PR takes on several small issues together. Do all of them, each completely, with its own test where
one is due; in the summary give each issue its own heading. If you cannot finish one, leave it out rather than half
done, and list its number in your final message as "not_done": [<issue numbers>]: the PR then does not close
it. Use "not_done" and not "partial" for that.
Do not split this PR, for independent changes or for its size: the rule to keep a PR small does not apply to it.
`

const bundleReviewNote = `
This PR takes on several small issues together. Check each issue it says it closes against the diff,
one by one, and name the issue in every comment you make. A defect in one of them is a reason to request changes.
`

func leftOpen(b *Bead, others []int, ans workerAnswer) []int {
	var out []int
	for _, n := range append([]int{b.Issue}, others...) {
		named := len(others) > 0 && len(ans.NotDone) > 0
		if named && slices.Contains(ans.NotDone, n) || !named && (ans.Partial || keepsOpen(ans.Summary, n)) {
			out = append(out, n)
		}
	}
	return out
}

func (r *Roles) freeNotDone(b *Bead, others []int, ans workerAnswer) {
	for _, n := range others {
		if slices.Contains(ans.NotDone, n) {
			if err := r.store.splitOff(beadID(b.Repo, n)); err != nil {
				log.Printf("%s: leaving #%d out of the bundle: %v", b.ID, n, err)
			}
		}
	}
}
