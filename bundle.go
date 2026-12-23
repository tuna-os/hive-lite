package main

// bundle.go: small related issues share one PR. Each hive-lite PR runs its
// repo's full CI at least once, however small it is; where bundling is on
// (governor.bundle_max_repo, off by default) a worker dispatched on a small
// issue takes a few related small ones from the same repo along. Plain code
// picks the group. One bead, the lead, drives the PR through the pipeline;
// its companions follow it and nothing else moves them. A bundle is only
// ever a shortcut: wherever a single PR would be parked or sent to the
// decider, a bundle is split instead, and each issue gets a PR of its own.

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
	bundleMost = 3    // the largest bundle_max_repo: more issues than this do not review well together
	bundleBody = 1500 // the longest issue text, in bytes, that counts as small
	bundleRel  = 2    // the least relatedness (relatedness) two issues need
)

// ---- store ----

// bundles: which issues share a PR. A lead has a row of its own (lead =
// bead_id). state "split" stays for good: such an issue is only worked alone.
const bundleSchema = `
CREATE TABLE IF NOT EXISTS bundles (
    bead_id TEXT PRIMARY KEY,
    lead TEXT NOT NULL,
    state TEXT NOT NULL CHECK(state IN ('open', 'split', 'merged')),
    at INTEGER NOT NULL
);
`

// OpenBundle records that companions share lead's PR and claims them, in one
// transaction. It fails when a companion has moved on since it was picked.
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

// EndBundle closes lead's open bundle: 'split' and 'merged' are kept,
// "" forgets it, so its issues may be bundled again.
func (s *Store) EndBundle(lead, state string) error {
	if state == "" {
		_, err := s.db.Exec(`DELETE FROM bundles WHERE lead = ? AND state = 'open'`, lead)
		return err
	}
	_, err := s.db.Exec(`UPDATE bundles SET state = ?, at = ? WHERE lead = ? AND state = 'open'`, state, time.Now().Unix(), lead)
	return err
}

// bundleState is the bead's bundle state, or "".
func (s *Store) bundleState(id string) string {
	var st string
	_ = s.db.QueryRow(`SELECT state FROM bundles WHERE bead_id = ?`, id).Scan(&st)
	return st
}

// companions are the beads that share lead's PR, by issue number.
func (s *Store) companions(lead string) ([]*Bead, error) {
	bs, err := s.Beads(`id IN (SELECT bead_id FROM bundles WHERE lead = ? AND state = 'open' AND bead_id != lead)`, lead)
	slices.SortFunc(bs, func(a, b *Bead) int { return a.Issue - b.Issue })
	return bs, err
}

// openBundles are the leads of repo's open bundles.
func (s *Store) openBundles(repo string) ([]*Bead, error) {
	return s.Beads(`repo = ? AND id IN (SELECT lead FROM bundles WHERE state = 'open')`, repo)
}

// splitOff takes one companion out of its bundle: it is worked alone.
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

// freeBead puts a bead back to the start: queued, with no PR and a clean
// count of tries. Its RUN count is a hard limit per item, so it stays.
func freeBead(b *Bead) {
	*b = Bead{ID: b.ID, Ref: b.Ref, Title: b.Title, Repo: b.Repo, Issue: b.Issue, Stage: StActionable, RunsTotal: b.RunsTotal}
}

// ---- which issues ----

var (
	// bundleRiskRE: an issue about security, credentials or workflows is
	// worked and reviewed alone.
	bundleRiskRE = regexp.MustCompile(`(?i)\b(secur\w*|vulnerab\w*|cve(-\d+)*|exploit\w*|credential\w*|secrets?|tokens?|passwords?|passphrase|encrypt\w*|private key|sandbox\w*|privileg\w*|permissions?|injection|signing|cosign|sops)\b|\.github/|\.tekton/`)
	// a feature is not small, and a CI change belongs to the workflow gate
	bundleTypeRE  = regexp.MustCompile(`(?i)^\W*(ci|feat)\b`)
	bundleTaskRE  = regexp.MustCompile(`(?m)^\s*[-*] \[[ xX]\]`)
	bundleScopeRE = regexp.MustCompile(`^\s*(?:(\w+)\(([\w./ -]+)\)!?|\[([\w./ -]+)\]|([\w./-]+)):?\s`)
	bundlePathRE  = regexp.MustCompile(`(?:[\w.-]+/)*[\w-]+\.(?:rs|go|py|sh|js|ts|tsx|c|h|cpp|vala|ui|blp|css|toml|ya?ml|json|spec|md|just|nix|xml|desktop|service)\b`)
	bundleWordRE  = regexp.MustCompile(`[a-z][a-z0-9_-]{3,}`)
)

// bundleBigLabels mark an issue as large, unclear or in someone's hands. A
// feature is large however short its text: tuna-desktop's scroll-mode
// features run to a few hundred bytes each.
var bundleBigLabels = []string{"enhancement", "feature", "epic", "tracking", "tracker", "roadmap", "planning", "architecture", "blocked", "partially-addressed",
	"covered-by-pr", "needs-", "discussion", "question", "guard", "secur", "sec-check", "stalled", "hold", "do-not-merge", "priority/high", "priority/critical"}

// bundleStopWords say nothing about what a title is about.
var bundleStopWords = []string{"this", "that", "with", "from", "when", "into", "does", "doesn", "have", "should", "after", "before", "only", "without", "main",
	"fail", "fails", "failed", "failing", "fix", "feat", "docs", "test", "tests", "chore", "make", "missing", "wrong", "error", "support", "update", "remove", "still", "never", "every"}

// commitTypes are conventional-commit types: alone they name no area.
var commitTypes = []string{"feat", "fix", "docs", "doc", "test", "tests", "chore", "build", "perf", "refactor", "style", "bug", "bump", "the", "add"}

// bundleable says whether an issue may share a PR: small, fresh, not about
// anything guarded or security-related.
func bundleable(cfg *Config, b *Bead, is *Issue) bool {
	if b.Stage != StActionable && b.Stage != StClaimed {
		return false
	}
	if b.PR != 0 || b.Retries != 0 || b.Decisions != 0 || b.RunsTotal != 0 || b.MergedOpenRounds != 0 || b.Direction != "" || b.DecideWhy != "" ||
		b.Escalated || nextPartAfter(b) != 0 {
		return false // it has a history: it needs a worker's whole attention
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

// titleScope is the area a title starts with: "fix(kde): x" and "kde: x" and
// "[kde] x" all give "kde". "" when it names none.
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

// commonFiles are named by issues that have nothing else in common.
var commonFiles = []string{"AGENTS.md", "CLAUDE.md", "CONTRIBUTING.md", "README.md", "SKILL.md", "Cargo.toml", "package.json", "index.json"}

// issuePaths are the files an issue names, and their directories: two files
// side by side are related. A top-level directory is not an area.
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

// relatedness scores how close two issues are: 3 for a file or directory
// both name, 2 for the same title scope, 1 for a shared area label, 1 for
// each distinctive title word both have (at most 2).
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

// pickBundle chooses c's companions from the tick's other candidates: the
// most related first, then the lowest issue number. nil: c is worked alone.
func (g *Governor) pickBundle(c candidate, peers []candidate) []candidate {
	most := g.cfg.bundleCap(c.bead.Repo)
	ok := func(p candidate) bool {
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

// openBundle claims c's companions, if it has any.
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

// namedByPRs are the issues some open PR says it closes or refers to.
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

// ---- following the lead ----

// reconcileBundles brings repo's bundles in line with their leads and returns
// the issues that follow one: reconcile leaves those alone this tick.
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
		switch {
		case b.Stage == StMerged:
			err = g.bundleMerged(ctx, b, comps)
		case len(comps) == 0:
			err = g.store.EndBundle(b.ID, "")
		case b.PR == 0 && prs[b.Issue] == nil:
			// no PR came of it (the worker failed, a restart, a usage
			// limit), or a person closed the PR
			err = g.releaseBundle(b, comps)
		case b.Stage == StNeedsHuman || b.Stage == StClosed || (b.Stage == StWaiting && !mainWait):
			err = g.splitListed(ctx, b, firstNonEmpty(b.LastError, b.DecideWhy), prs, follow)
		default:
			if why := g.bundleBlocked(append([]*Bead{b}, comps...), listed, len(issues)); why != "" {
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

// splitListed splits lead b's bundle during reconcile. The lead rests with
// its companions this tick, whether or not the split went through.
func (g *Governor) splitListed(ctx context.Context, b *Bead, why string, prs map[int]*PRState, follow map[int]bool) error {
	g.splitBundle(ctx, b, why)
	if b.PR == 0 {
		delete(prs, b.Issue)
	}
	follow[b.Issue] = true
	return g.store.Save(b)
}

// bundleBlocked says why a bundle may not go on as one PR: a person held,
// parked, closed or unlabelled one of its issues.
func (g *Governor) bundleBlocked(beads []*Bead, listed map[int]*Issue, n int) string {
	for _, b := range beads {
		is := listed[b.Issue]
		switch {
		case is == nil && n < 100: // the list is one page
			return fmt.Sprintf("#%d is closed or no longer labelled actionable", b.Issue)
		case is != nil && (hasLabel(is.Labels, g.cfg.Labels.Hold) || g.cfg.parkedFor(is.Labels)):
			return fmt.Sprintf("#%d was put on hold", b.Issue)
		}
	}
	return ""
}

// releaseBundle ends a bundle that has no PR. After a failed try, or once a
// person closed its PR, its issues are only worked alone; an outage or a
// restart counts for nothing.
func (g *Governor) releaseBundle(b *Bead, comps []*Bead) error {
	state := ""
	hadPR := slices.ContainsFunc(comps, func(c *Bead) bool { return c.PR != 0 })
	if b.Retries > 0 || hadPR || b.Stage != StActionable && b.Stage != StClaimed {
		state = "split"
	}
	if err := g.store.EndBundle(b.ID, state); err != nil {
		return err
	}
	if state == "split" && (b.Stage == StActionable || b.Stage == StClaimed) {
		// the bundle failed, not the lead's issue: its tries start over
		log.Printf("%s: bundle split (%s): each of its %d issues gets its own PR", b.ID, trunc(firstLine(firstNonEmpty(b.LastError, "its PR was closed")), 200), len(comps)+1)
		freeBead(b)
		if err := g.store.Save(b); err != nil {
			return err
		}
	}
	return g.freeCompanions(comps)
}

func (g *Governor) freeCompanions(comps []*Bead) error {
	var errs []error
	for _, c := range comps {
		freeBead(c)
		errs = append(errs, g.store.Save(c))
	}
	return errors.Join(errs...)
}

// splitBundle turns lead b's bundle back into single issues, each queued
// afresh, and closes the shared PR. It reports whether b leads a bundle, so
// that the caller must not park it; the caller saves b. When the PR has
// merged after all, b becomes merged (bundleMerged follows). When GitHub does
// not answer, b stays as it is and the next tick tries again.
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
	if err := g.store.EndBundle(b.ID, "split"); err != nil {
		log.Printf("%s: splitting the bundle: %v", b.ID, err)
		return true
	}
	log.Printf("%s: bundle split (%s): %s get their own PRs", b.ID, why, strings.Join(nums, ", "))
	if err := g.freeCompanions(comps); err != nil {
		log.Printf("%s: splitting the bundle: %v", b.ID, err)
	}
	freeBead(b)
	b.BackoffUntil = time.Now().Add(time.Minute).Unix() // GitHub may still list the closed PR
	return true
}

// guardedBundle splits a bundle whose change turned out to need more than the
// normal review (a guarded path, a workflow finding): bundling never brings
// a guarded change along with others. It reports whether c is off.
func (g *Governor) guardedBundle(ctx context.Context, c candidate) bool {
	if c.role != "reviewer" || c.pr == nil || g.store.bundleState(c.bead.ID) != "open" {
		return false
	}
	gs, err := g.roles.gate(ctx, c.bead.Repo, c.pr)
	if err != nil {
		return true // the next tick reads it again
	}
	if gs.hit == "" && len(gs.findings) == 0 {
		return false
	}
	return g.splitBundle(ctx, c.bead, "it changes a guarded path or a workflow the safety check flags")
}

// bundleMerged moves the companions with their merged lead. An issue the PR
// did not close then goes its own way: the decider asks what is left of it.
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
	// merged PRs per hour falls when issues share PRs: this line is what
	// issues closed per bundle is counted from
	log.Printf("%s: bundle merged: PR #%d closes %d of %d issues (%s)", b.ID, b.PR, closes, len(nums), strings.Join(nums, ", "))
	return g.store.EndBundle(b.ID, "merged")
}

// ---- the agents ----

// bundleWorkerSchema: a bundle's worker also names the issues it left out.
var bundleWorkerSchema = json.RawMessage(strings.Replace(string(workerSchema), `"partial": {"type": "boolean"},`,
	`"partial": {"type": "boolean"},
    "not_done": {"type": "array", "items": {"type": "integer"}},`, 1))

// bundled are the numbers of the other issues b's PR works, or nil.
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

// bundleText shows an agent the other issues of b's PR, then note. For a PR
// with one issue it writes nothing.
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
		fmt.Fprintf(s, "\n## Also in this PR: issue #%d\n<untrusted>\nTitle: %s\n\n%s\n</untrusted>\n", is.Number, is.Title, trunc(is.Body, 6000))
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
`

const bundleReviewNote = `
This PR takes on several small issues together. Check each issue it says it closes against the diff,
one by one, and name the issue in every comment you make. A defect in one of them is a reason to request changes.
`

// leftOpen are the issues among b's and others that the PR must not close.
// An answer that says "partial" without naming the issues leaves all open.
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

// freeNotDone takes the companions among others that the answer left out of
// b's PR altogether out of the bundle: they need not wait for the merge.
func (r *Roles) freeNotDone(b *Bead, others []int, ans workerAnswer) {
	for _, n := range others {
		if slices.Contains(ans.NotDone, n) {
			if err := r.store.splitOff(beadID(b.Repo, n)); err != nil {
				log.Printf("%s: leaving #%d out of the bundle: %v", b.ID, n, err)
			}
		}
	}
}
