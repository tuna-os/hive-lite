package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Forge is the GitHub adapter (spec §3). Reads are ETag-cached polls. Every
// write goes through write(), which records it in audit_log: hive-lite is
// the only holder of forge credentials, so this is the write broker.
//
// The forge carries only what a human acts on. Inputs: the actionable and
// hold labels people set, human reviews, CI results. Outputs: branches, PRs,
// one posted review verdict, merges, and a needs-human label + comment when a
// bead escalates. All other tracking stays in SQLite.
type Forge struct {
	gh    *GH
	cfg   *Config
	store *Store

	reqMu   sync.Mutex
	req     map[string]reqEntry // repo -> required checks on its default branch
	renamed map[string]bool     // repo -> configured under an old name (Renamed)

	queue queueState // the maintainer's queue (queue.go)

	registry string // the container registry's URL; empty: ghcr.io (done_probe.go)

	pacLogged sync.Map // checks whose unreadable cluster log was logged (pac_log.go)
}

type reqEntry struct {
	names []string
	at    time.Time
}

const reqTTL = 10 * time.Minute

// RequiredChecks lists the checks the default branch requires, from its
// rulesets and its classic branch protection. These are the checks GitHub
// itself gates a merge on. A repo with none returns an empty list. A failure
// to read the rules is an error: the caller waits instead of guessing.
func (f *Forge) RequiredChecks(ctx context.Context, repo string) ([]string, error) {
	f.reqMu.Lock()
	if e, ok := f.req[repo]; ok && time.Since(e.at) < reqTTL {
		f.reqMu.Unlock()
		return e.names, nil
	}
	f.reqMu.Unlock()
	branch, err := f.DefaultBranch(ctx, repo)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var names []string
	add := func(n string) {
		if n != "" && !seen[n] {
			seen[n] = true
			names = append(names, n)
		}
	}
	var rules []struct {
		Type       string `json:"type"`
		Parameters struct {
			Checks []struct {
				Context string `json:"context"`
			} `json:"required_status_checks"`
		} `json:"parameters"`
	}
	if err := f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/rules/branches/%s", repo, urlPathEscape(branch)), nil, &rules); err != nil && !isNotFound(err) {
		return nil, err
	}
	for _, r := range rules {
		if r.Type == "required_status_checks" {
			for _, c := range r.Parameters.Checks {
				add(c.Context)
			}
		}
	}
	var br struct {
		Protection struct {
			Required struct {
				Contexts []string `json:"contexts"`
				Checks   []struct {
					Context string `json:"context"`
				} `json:"checks"`
			} `json:"required_status_checks"`
		} `json:"protection"`
	}
	if err := f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/branches/%s", repo, urlPathEscape(branch)), nil, &br); err != nil && !isNotFound(err) {
		return nil, err
	}
	for _, c := range br.Protection.Required.Contexts {
		add(c)
	}
	for _, c := range br.Protection.Required.Checks {
		add(c.Context)
	}
	f.reqMu.Lock()
	if f.req == nil {
		f.req = map[string]reqEntry{}
	}
	f.req[repo] = reqEntry{names, time.Now()}
	f.reqMu.Unlock()
	return names, nil
}

// BranchPrefix names hive-lite's branches: hive-lite/<issue>.
const BranchPrefix = "hive-lite/"

func branchFor(issue int) string { return fmt.Sprintf("%s%d", BranchPrefix, issue) }

func issueOfBranch(ref string) (int, bool) {
	suffix, ok := strings.CutPrefix(ref, BranchPrefix)
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(suffix)
	if err != nil || n <= 0 || branchFor(n) != ref {
		return 0, false
	}
	return n, true
}

type PRState struct {
	PR
	Draft  bool `json:"draft"`
	Merged bool `json:"merged"`
	State  string
	// MergeableState is set only by a single-PR GET: "dirty" means the PR
	// conflicts with its base.
	MergeableState string `json:"mergeable_state"`
}

// mergesCleanly: GitHub computed that the PR does not conflict with its base.
// "unknown" is not computed yet, and "draft" can hide a conflict.
func (p *PRState) mergesCleanly() bool {
	switch p.MergeableState {
	case "clean", "unstable", "has_hooks", "behind", "blocked":
		return true
	}
	return false
}

func (f *Forge) write(ctx context.Context, runID, method, path, repo string, in, out any) error {
	if f.cfg.mode() == "advisory" && !strings.HasSuffix(path, "/comments") && !(method == "PATCH" && strings.Contains(path, "/issues/comments/")) {
		f.store.Audit(runID, method, path, repo, "DENY", "advisory mode: comments only")
		return fmt.Errorf("advisory mode forbids %s %s", method, path)
	}
	err := f.gh.Do(ctx, method, path, in, out)
	reason := "ok"
	if err != nil {
		reason = err.Error()
		if strings.HasSuffix(path, "/security-advisories") {
			reason = bare(err).Error() // GitHub's answer may quote an undisclosed finding
		}
	}
	f.store.Audit(runID, method, path, repo, "ALLOW", reason)
	return err
}

// admissionLabels: an open issue that carries any of these is admitted.
func (c *Config) admissionLabels() []string {
	names := []string{c.Labels.Actionable}
	if l := c.Intake.Actionable; l != "" && l != names[0] {
		names = append(names, l)
	}
	return names
}

// ActionableIssues returns open issues that carry labels.actionable or
// intake.actionable_label (what triage sets), each once.
func (f *Forge) ActionableIssues(ctx context.Context, repo string) ([]Issue, error) {
	names := f.cfg.admissionLabels()
	var out []Issue
	seen := map[int]bool{}
	var firstErr error
	for _, name := range names {
		var is []Issue
		err := f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/issues?state=open&per_page=100&labels=%s", repo, url.QueryEscape(name)), nil, &is)
		if err != nil && firstErr == nil {
			firstErr = err
		}
		for _, i := range is {
			if i.PullRequest == nil && !seen[i.Number] {
				seen[i.Number] = true
				out = append(out, i)
			}
		}
	}
	return out, firstErr
}

// OpenPRs returns hive-lite's open PRs keyed by issue number, and every
// open PR keyed by its own number (a contributor's comes from a fork).
func (f *Forge) OpenPRs(ctx context.Context, repo string) (map[int]*PRState, map[int]*PRState, error) {
	var prs []PRState
	if err := f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/pulls?state=open&per_page=100", repo), nil, &prs); err != nil {
		return nil, nil, err
	}
	out, all := map[int]*PRState{}, map[int]*PRState{}
	for i := range prs {
		p := &prs[i]
		all[p.Number] = p
		if p.Head.Repo == nil || !strings.EqualFold(p.Head.Repo.FullName, repo) {
			continue
		}
		if n, ok := issueOfBranch(p.Head.Ref); ok {
			out[n] = p
		}
	}
	return out, all, nil
}

// PRFiles lists the paths a PR changes (up to 300).
func (f *Forge) PRFiles(ctx context.Context, repo string, n int) ([]string, error) {
	var out []string
	for page := 1; page <= 3; page++ {
		var fs []struct {
			Filename string `json:"filename"`
		}
		if err := f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/pulls/%d/files?per_page=100&page=%d", repo, n, page), nil, &fs); err != nil {
			return nil, err
		}
		for _, x := range fs {
			out = append(out, x.Filename)
		}
		if len(fs) < 100 {
			break
		}
	}
	return out, nil
}

func (f *Forge) GetPR(ctx context.Context, repo string, n int) (*PRState, error) {
	var p PRState
	err := f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/pulls/%d", repo, n), nil, &p)
	return &p, err
}

// BehindBy is how many commits base has that head lacks (compare API).
func (f *Forge) BehindBy(ctx context.Context, repo, base, head string) (int, error) {
	var c struct {
		BehindBy int `json:"behind_by"`
	}
	err := f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/compare/%s...%s", repo, url.PathEscape(base), url.PathEscape(head)), nil, &c)
	return c.BehindBy, err
}

// UpdateBranch merges the PR's base into its head on GitHub, if the head is
// still sha. GitHub refuses (422) when the merge conflicts: errConflict. It
// also answers 422 when the head moved, which says nothing about a conflict.
func (f *Forge) UpdateBranch(ctx context.Context, repo string, pr int, sha string) error {
	err := f.write(ctx, "", "PUT", fmt.Sprintf("/repos/%s/pulls/%d/update-branch", repo, pr), repo, map[string]string{"expected_head_sha": sha}, nil)
	var he *HTTPError
	if errors.As(err, &he) && he.Status == 422 && strings.Contains(strings.ToLower(he.Body), "merge conflict") {
		return fmt.Errorf("%w: %w", errConflict, err)
	}
	return err
}

// UpdatedOnto says whether sha is the merge commit GitHub's update-branch
// made of base: nothing has been pushed since the branch was updated.
func (f *Forge) UpdatedOnto(ctx context.Context, repo, base, sha string) (bool, error) {
	var c struct {
		Parents []struct {
			SHA string `json:"sha"`
		} `json:"parents"`
		Commit struct {
			Message string `json:"message"`
		} `json:"commit"`
	}
	err := f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/commits/%s", repo, sha), nil, &c)
	return len(c.Parents) == 2 && strings.HasPrefix(c.Commit.Message, "Merge branch '"+base+"' into "), err
}

func (f *Forge) GetIssue(ctx context.Context, repo string, n int) (*Issue, error) {
	var is Issue
	err := f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/issues/%d", repo, n), nil, &is)
	return &is, err
}

// maxCheckPages bounds the check-run pages read per commit (100 runs each).
const maxCheckPages = 10

// CheckRuns lists every check run on a sha. It reads every page: a big
// matrix (tunaOS has 300+ check runs per commit) hides a failing required
// check past the first 100, and CI then reads green when it is red.
func (f *Forge) CheckRuns(ctx context.Context, repo, sha string) ([]CheckRun, error) {
	var all []CheckRun
	for page := 1; page <= maxCheckPages; page++ {
		var pg struct {
			Total     int        `json:"total_count"`
			CheckRuns []CheckRun `json:"check_runs"`
		}
		if err := f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/commits/%s/check-runs?per_page=100&page=%d", repo, sha, page), nil, &pg); err != nil {
			return nil, err
		}
		all = append(all, pg.CheckRuns...)
		if len(pg.CheckRuns) < 100 || len(all) >= pg.Total {
			return all, nil
		}
	}
	// cannot see them all: never let that read as green
	return append(all, CheckRun{Name: "(more check runs than hive-lite reads)", Status: "queued"}), nil
}

// latestRuns keeps only the newest run of each check (by app and name), as
// GitHub does when it gates a merge: a re-run that passed replaces the run it
// re-ran. Without this a cancelled first attempt reads as a failing check
// forever (tuna-os/hive PR #370: "ste" was cancelled, re-run green, and
// hive-lite refused the merge and sent the worker to fix it).
func latestRuns(runs []CheckRun) []CheckRun {
	idx := map[string]int{}
	var out []CheckRun
	for _, r := range runs {
		k := r.Name
		if r.App != nil {
			k = r.App.Slug + "\x00" + r.Name
		}
		if i, ok := idx[k]; ok {
			if r.ID > out[i].ID {
				out[i] = r
			}
			continue
		}
		idx[k] = len(out)
		out = append(out, r)
	}
	return out
}

// CommitStatuses lists the commit statuses on a sha, the newest per context
// (the combined-status API already collapses them).
func (f *Forge) CommitStatuses(ctx context.Context, repo, sha string) ([]commitStatus, error) {
	var st struct {
		Statuses []commitStatus `json:"statuses"`
	}
	if err := f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/commits/%s/status", repo, sha), nil, &st); err != nil {
		return nil, err
	}
	return st.Statuses, nil
}

// CI is the combined state of check runs and commit statuses on a sha.
type CI struct {
	State        string // none | pending | success | failure
	HeadState    string // state of every reported check and required check on this sha
	Failed       []CheckRun
	Checks       []CheckRun // the checks that gate the merge, newest run of each
	HeadFailures []CheckRun
	Idle         bool // nothing on the sha is still running
	// Stuck: the checks that hold the sha in pending and will not move
	// (stuckChecks). State stays pending: a stuck check is never green.
	Stuck []CheckRun
}

func (f *Forge) CIState(ctx context.Context, repo, sha string) (CI, error) {
	var runs struct {
		CheckRuns []CheckRun
	}
	var err error
	if runs.CheckRuns, err = f.CheckRuns(ctx, repo, sha); err != nil {
		return CI{}, err
	}
	runs.CheckRuns = latestRuns(runs.CheckRuns)
	var st struct {
		State    string         `json:"state"`
		Statuses []commitStatus `json:"statuses"`
	}
	if err := f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/commits/%s/status", repo, sha), nil, &st); err != nil {
		return CI{}, err
	}
	ci := CI{State: "none"}
	required, err := f.RequiredChecks(ctx, repo)
	if err != nil {
		// cannot read what the branch requires: wait, never guess green
		return CI{State: "pending", HeadState: "pending"}, nil
	}
	headState, headChecks := allHeadCheckState(required, runs.CheckRuns, st.Statuses)
	if len(required) > 0 {
		ci := gateOnRequired(required, runs.CheckRuns, st.Statuses)
		ci.HeadState, ci.Checks = headState, headChecks
		ci.HeadFailures = failedHeadChecks(headChecks)
		ci.Idle = idle(runs.CheckRuns, st.Statuses)
		ci.Stuck = f.stuckChecks(ctx, repo, runs.CheckRuns, st.Statuses, time.Now())
		if ci.State == "pending" && (ci.Idle || len(ci.Stuck) > 0 && len(ci.Failed) == 0) {
			// A required check is missing or stuck and nothing else runs, so
			// it may never come (a renamed job). A failure the PR caused is worth
			// a fix round meanwhile; one main shares is not (bst-ci#205).
			var red []CheckRun
			for _, c := range runs.CheckRuns {
				if c.Conclusion == "failure" || c.Conclusion == "timed_out" {
					red = append(red, c)
				}
			}
			if red = f.notOnBase(ctx, repo, red); len(red) > 0 {
				ci.Failed = red
				if ci.Idle {
					ci.State = "failure"
				}
			}
		}
		return ci, nil
	}
	ci.Idle = idle(runs.CheckRuns, st.Statuses)
	ci.Stuck = f.stuckChecks(ctx, repo, runs.CheckRuns, st.Statuses, time.Now())
	ci.HeadState = headState
	ci.Checks = headChecks
	ci.HeadFailures = failedHeadChecks(headChecks)
	pending := false
	for _, c := range runs.CheckRuns {
		switch {
		case c.Status != "completed":
			pending = true
		case c.Conclusion == "failure" || c.Conclusion == "timed_out" || c.Conclusion == "cancelled":
			ci.Failed = append(ci.Failed, c)
		}
	}
	for _, s := range st.Statuses {
		switch s.State {
		case "pending":
			pending = true
		case "failure", "error":
			c := CheckRun{Name: s.Context, Conclusion: s.State, DetailsURL: s.TargetURL}
			c.Output.Summary = s.Description
			ci.Failed = append(ci.Failed, c)
		}
	}
	if len(ci.Failed) > 0 && (!pending || len(ci.Stuck) > 0) {
		ci.Failed = f.notOnBase(ctx, repo, ci.Failed)
	}
	switch {
	case len(ci.Failed) > 0 && !pending:
		ci.State = "failure"
	case pending:
		ci.State = "pending"
	case len(runs.CheckRuns)+len(st.Statuses) > 0:
		ci.State = "success"
	}
	return ci, nil
}

// allHeadCheckState includes non-required checks because hive-lite's merge
// gate must wait for every check reported on the exact head.
func allHeadCheckState(required []string, runs []CheckRun, statuses []commitStatus) (string, []CheckRun) {
	checks := append([]CheckRun(nil), runs...)
	present := make(map[string]bool, len(runs)+len(statuses))
	pending, failed := false, false
	for _, c := range runs {
		present[c.Name] = true
		if c.Status != "completed" {
			pending = true
		} else if c.Conclusion != "success" && c.Conclusion != "skipped" && c.Conclusion != "neutral" {
			failed = true
		}
	}
	for _, s := range statuses {
		present[s.Context] = true
		checks = append(checks, CheckRun{Name: s.Context, Status: "completed", Conclusion: s.State, DetailsURL: s.TargetURL})
		switch s.State {
		case "pending":
			pending = true
		case "failure", "error":
			failed = true
		}
	}
	for _, name := range required {
		if !present[name] {
			checks = append(checks, CheckRun{Name: name, Status: "expected"})
			pending = true
		}
	}
	switch {
	case pending:
		return "pending", checks
	case failed:
		return "failure", checks
	case len(checks) > 0:
		return "success", checks
	default:
		return "none", checks
	}
}

func failedHeadChecks(checks []CheckRun) []CheckRun {
	var failed []CheckRun
	for _, c := range checks {
		if c.Status == "completed" && c.Conclusion != "success" && c.Conclusion != "skipped" && c.Conclusion != "neutral" {
			failed = append(failed, c)
		}
	}
	return failed
}

// notOnBase drops the failures the default branch has too: with no required
// checks every check gates the merge, and a check that is red on main
// (homebrew-tap's "Test casks" since 2026-12-14) is not the PR's to fix.
// When the base cannot be read, every failure stays.
func (f *Forge) notOnBase(ctx context.Context, repo string, failed []CheckRun) []CheckRun {
	base, err := f.DefaultBranch(ctx, repo)
	if err != nil || base == "" {
		return failed
	}
	runs, err := f.CheckRuns(ctx, repo, base)
	if err != nil {
		return failed
	}
	red := map[string]bool{}
	for _, c := range latestRuns(runs) {
		if c.Status == "completed" && (c.Conclusion == "failure" || c.Conclusion == "timed_out") {
			red[c.Name] = true
		}
	}
	var out []CheckRun
	for _, c := range failed {
		if !red[c.Name] {
			out = append(out, c)
		}
	}
	return out
}

// splitOnBase separates the failures that the PR's base branch has too (a
// completed failure of the same name on base's head) from those only the head
// has. When the base cannot be read, everything counts as the head's.
func (f *Forge) splitOnBase(ctx context.Context, repo, base string, failed []CheckRun) (own, onBase []CheckRun) {
	if base == "" || len(failed) == 0 {
		return failed, nil
	}
	runs, err := f.CheckRuns(ctx, repo, base)
	if err != nil {
		return failed, nil
	}
	red := map[string]bool{}
	for _, c := range latestRuns(runs) {
		if c.Status == "completed" && c.Conclusion == "failure" {
			red[c.Name] = true
		}
	}
	for _, c := range failed {
		if c.Conclusion == "failure" && red[c.Name] {
			onBase = append(onBase, c)
		} else {
			own = append(own, c)
		}
	}
	return own, onBase
}

// HumanChangesRequest returns the newest CHANGES_REQUESTED review from a
// human writer that no later approval superseded.
func (f *Forge) HumanChangesRequest(ctx context.Context, repo string, pr int) (*Review, error) {
	var rs []Review
	if err := f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/pulls/%d/reviews?per_page=100", repo, pr), nil, &rs); err != nil {
		return nil, err
	}
	for i := len(rs) - 1; i >= 0; i-- {
		r := rs[i]
		if !writer(r.AuthorAssociation) || strings.HasSuffix(r.User.Login, "[bot]") {
			continue
		}
		switch r.State {
		case "CHANGES_REQUESTED":
			return &r, nil
		case "APPROVED", "DISMISSED":
			return nil, nil
		}
	}
	return nil, nil
}

type ReviewComment struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Body string `json:"body"`
}

func (f *Forge) ReviewComments(ctx context.Context, repo string, pr int, review int64) ([]ReviewComment, error) {
	var rc []ReviewComment
	err := f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/pulls/%d/reviews/%d/comments", repo, pr, review), nil, &rc)
	return rc, err
}

func (f *Forge) IssueComments(ctx context.Context, repo string, n int) ([]Comment, error) {
	var cs []Comment
	err := f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/issues/%d/comments?per_page=100", repo, n), nil, &cs)
	return cs, err
}

// CheckLog returns what a failed Actions job (check run id == job id) tells:
// its annotations (the ::error lines, which can be far from the log's end),
// then the tail of its log without the trailing post-job cleanup.
func (f *Forge) CheckLog(ctx context.Context, repo string, c CheckRun) string {
	return f.CheckLogTail(ctx, repo, c, 12000)
}

// CheckLogTail is CheckLog with the log tail cut to n bytes.
func (f *Forge) CheckLogTail(ctx context.Context, repo string, c CheckRun, n int) string {
	if c.App == nil || c.App.Slug != "github-actions" || c.ID == 0 {
		// Other check apps have no job log to fetch, but may put one in
		// the check's text: Pipelines-as-Code writes the failing step's
		// tail there, and its details link is often not reachable. When
		// that shows no failure (only a test runner's summary, a list of
		// skipped tests), the cluster has the full log.
		t := checkText(c.Output.Text, 12000)
		if isPaCCheck(c, "", f.cfg.PaC()) && !showsFailure(t) {
			lg, err := pacClusterLog(ctx, c.Output.Text)
			if err != nil {
				f.pacLogFailed(repo, c, err)
			}
			if lg != "" {
				return failureExcerpt(lg, n)
			}
		}
		if len(t) > n {
			t = t[len(t)-n:]
		}
		return t
	}
	return f.JobLog(ctx, repo, c.ID, n)
}

// JobLog is a job's annotations, failures first, followed by its log, cut
// before the post-job cleanup steps, which say nothing about a failure. n is
// the budget in bytes for the annotations and the log together: annotations
// that do not fit are cut from the end, and a long log is cut to its failure
// lines plus a tail.
func (f *Forge) JobLog(ctx context.Context, repo string, id int64, n int) string {
	type annotation struct {
		Level   string `json:"annotation_level"`
		Title   string `json:"title"`
		Message string `json:"message"`
		Path    string `json:"path"`
		Line    int    `json:"start_line"`
	}
	var anns []annotation
	var out strings.Builder
	if f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/check-runs/%d/annotations?per_page=100", repo, id), nil, &anns) == nil {
		rank := func(a annotation) int {
			if a.Level == "failure" {
				return 0
			}
			return 1
		}
		slices.SortStableFunc(anns, func(a, b annotation) int { return rank(a) - rank(b) })
		for _, a := range anns {
			if a.Level == "notice" {
				continue
			}
			fmt.Fprintf(&out, "[%s] %s", a.Level, trunc(strings.TrimSpace(a.Title+" "+a.Message), 1000))
			if a.Path != "" && a.Path != ".github" {
				fmt.Fprintf(&out, " (%s:%d)", a.Path, a.Line)
			}
			out.WriteString("\n")
		}
	}
	raw, err := f.gh.Raw(ctx, fmt.Sprintf("/repos/%s/actions/jobs/%d/logs", repo, id), 8<<20)
	if err != nil && out.Len() == 0 {
		return ""
	}
	return boundedJobLog(out.String(), trimCleanup(raw), n)
}

func boundedJobLog(annotations, log string, budget int) string {
	if budget <= 0 {
		return ""
	}
	if annotations == "" {
		return failureExcerpt(log, budget)
	}

	const annotationsHeader = "Annotations:\n"
	const logHeader = "\nLog:\n"
	fullLog := failureExcerpt(log, budget)
	full := annotationsHeader + annotations
	if fullLog != "" {
		full += logHeader + fullLog
	}
	if len(full) <= budget {
		return full
	}
	if fullLog == "" {
		return full[:budget]
	}

	annotationBudget := (budget - len(annotationsHeader) - len(logHeader)) / 2
	if annotationBudget <= 0 {
		return full[:budget]
	}
	annotations = boundedAnnotationText(annotations, annotationBudget)
	logBudget := budget - len(annotationsHeader) - len(annotations) - len(logHeader)
	if logBudget <= 0 {
		return (annotationsHeader + annotations)[:budget]
	}
	log = failureExcerpt(log, logBudget)
	return annotationsHeader + annotations + logHeader + log
}

func boundedAnnotationText(annotations string, budget int) string {
	if len(annotations) <= budget {
		return annotations
	}
	const marker = "[annotations truncated]\n"
	if budget <= len(marker) {
		return annotations[:budget]
	}
	prefix := annotations[:budget-len(marker)]
	if i := strings.LastIndexByte(prefix, '\n'); i >= 0 {
		prefix = prefix[:i+1]
	}
	if prefix == "" {
		prefix = annotations[:budget-len(marker)]
	}
	return prefix + marker
}

// postStepRE matches the line that opens a post step's output: "Post job
// cleanup." or "Post Run <action>", either of them in a log group or not. An
// action reference has a slash and no space, which build output that only
// starts with "Post Run" does not.
var postStepRE = regexp.MustCompile(`^(?:##\[group\])?(?:Post job cleanup\.|Post Run [^\s/]+/\S+)$`)

// trimCleanup drops the post-job steps at the end of a job log, so a tail of
// it reaches the failing step. The runner prints a header (postStepRE) for
// every action with a post step, so the cut is at the first one after the last
// ##[error] line: a build that prints the same words before it fails keeps its
// error.
func trimCleanup(log string) string {
	lines := strings.Split(log, "\n")
	cut := -1
	for i, l := range lines {
		t := strings.TrimSpace(stripTS(l))
		if strings.HasPrefix(t, "##[error]") {
			cut = -1
		} else if cut < 0 && postStepRE.MatchString(t) {
			cut = i
		}
	}
	if cut >= 0 {
		return strings.TrimRight(strings.Join(lines[:cut], "\n"), "\n")
	}
	return log
}

var (
	htmlTagRE   = regexp.MustCompile(`<[^>]*>`)
	blankLineRE = regexp.MustCompile(`\n{3,}`)
)

// checkText is a check's output text as plain text, its tail kept within
// budget bytes: the error snippet comes last.
func checkText(text string, budget int) string {
	t := html.UnescapeString(htmlTagRE.ReplaceAllString(strings.ReplaceAll(text, "<br>", "\n"), " "))
	t = strings.TrimSpace(blankLineRE.ReplaceAllString(t, "\n\n"))
	if len(t) > budget {
		t = t[len(t)-budget:]
	}
	return t
}

// Renamed reports a repo configured under a name GitHub no longer uses.
// GitHub redirects the old name, so another spoke listing the new one would
// work the same issues (tuna-os/media-writer was tuna-os/escape-hatch,
// 2026-12-19). Checked once per process; an unreadable repo is not renamed.
func (f *Forge) Renamed(ctx context.Context, repo string) bool {
	f.reqMu.Lock()
	if f.renamed == nil {
		f.renamed = map[string]bool{}
	}
	v, ok := f.renamed[repo]
	f.reqMu.Unlock()
	if ok {
		return v
	}
	var r struct {
		FullName string `json:"full_name"`
	}
	if err := f.gh.Do(ctx, "GET", "/repos/"+repo, nil, &r); err != nil {
		return false
	}
	v = r.FullName != "" && !strings.EqualFold(r.FullName, repo)
	if v {
		log.Printf("%s: GitHub calls this repo %s now: skipped; list it under its new name, on one spoke only", repo, r.FullName)
	}
	f.reqMu.Lock()
	f.renamed[repo] = v
	f.reqMu.Unlock()
	return v
}

// Public reports whether GitHub says repo is public; any error says no.
func (f *Forge) Public(ctx context.Context, repo string) bool {
	var r struct {
		Private *bool `json:"private"`
	}
	err := f.gh.Do(ctx, "GET", "/repos/"+repo, nil, &r)
	return err == nil && r.Private != nil && !*r.Private
}

func (f *Forge) DefaultBranch(ctx context.Context, repo string) (string, error) {
	var r struct {
		DefaultBranch string `json:"default_branch"`
	}
	err := f.gh.Do(ctx, "GET", "/repos/"+repo, nil, &r)
	return r.DefaultBranch, err
}

// ---- writes (audited) ----

func (f *Forge) AddLabel(ctx context.Context, runID, repo string, n int, labels ...string) error {
	return f.write(ctx, runID, "POST", fmt.Sprintf("/repos/%s/issues/%d/labels", repo, n), repo, map[string]any{"labels": labels}, nil)
}

func (f *Forge) RemoveLabel(ctx context.Context, runID, repo string, n int, label string) error {
	err := f.write(ctx, runID, "DELETE", fmt.Sprintf("/repos/%s/issues/%d/labels/%s", repo, n, urlPathEscape(label)), repo, nil, nil)
	var he *HTTPError
	if errors.As(err, &he) && he.Status == 404 {
		return nil // already gone
	}
	return err
}

// CloseIssue closes an issue; reason is completed or not_planned.
func (f *Forge) CloseIssue(ctx context.Context, runID, repo string, n int, reason string) error {
	if f.store != nil && f.store.Paused("close") {
		return errPaused
	}
	return f.write(ctx, runID, "PATCH", fmt.Sprintf("/repos/%s/issues/%d", repo, n), repo,
		map[string]string{"state": "closed", "state_reason": reason}, nil)
}

func (f *Forge) UpdateIssue(ctx context.Context, runID, repo string, n int, title, body string) error {
	return f.write(ctx, runID, "PATCH", fmt.Sprintf("/repos/%s/issues/%d", repo, n), repo,
		map[string]string{"title": title, "body": body}, nil)
}

func (f *Forge) ClosePR(ctx context.Context, runID, repo string, n int) error {
	return f.write(ctx, runID, "PATCH", fmt.Sprintf("/repos/%s/pulls/%d", repo, n), repo, map[string]string{"state": "closed"}, nil)
}

// KeepIssueOpen rewrites closing keywords for issue in the PR's description
// ("Closes #12" -> "Refs #12"), so merging the PR leaves the issue open.
func (f *Forge) KeepIssueOpen(ctx context.Context, runID, repo string, pr, issue int) error {
	p, err := f.GetPR(ctx, repo, pr)
	if err != nil {
		return err
	}
	body := closingRE(issue).ReplaceAllString(p.Body, "Refs #"+strconv.Itoa(issue))
	if body == p.Body {
		return nil
	}
	return f.write(ctx, runID, "PATCH", fmt.Sprintf("/repos/%s/pulls/%d", repo, pr), repo, map[string]string{"body": body}, nil)
}

// closingRE matches GitHub's closing keywords for issue n.
func closingRE(n int) *regexp.Regexp {
	return regexp.MustCompile(`(?i)\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?):?\s+#` + strconv.Itoa(n) + `\b`)
}

func (f *Forge) Comment(ctx context.Context, runID, repo string, n int, body string) error {
	_, err := f.post(ctx, runID, repo, n, body)
	return err
}

// post creates a comment and returns its id.
func (f *Forge) post(ctx context.Context, runID, repo string, n int, body string) (int64, error) {
	var c Comment
	err := f.write(ctx, runID, "POST", fmt.Sprintf("/repos/%s/issues/%d/comments", repo, n), repo, map[string]string{"body": body}, &c)
	return c.ID, err
}

// UpsertComment keeps one comment of hive-lite's on repo#n, found by the
// hidden marker it carries: it edits that comment, and creates it only when
// there is none. An edit notifies nobody; every new comment notifies every
// subscriber. The comment's id is cached in the store; without it, the
// (ETag-cached) comment list is searched for the newest marked comment that a
// bot wrote. It returns the comment's id.
func (f *Forge) UpsertComment(ctx context.Context, runID, repo string, n int, marker, body string) (int64, error) {
	if !strings.Contains(body, marker) {
		body = marker + "\n" + body
	}
	m := f.store.CommentMark(repo, n, marker)
	if m.ID == 0 {
		if cs, err := f.IssueComments(ctx, repo, n); err == nil {
			for i := len(cs) - 1; i >= 0; i-- {
				if strings.Contains(cs[i].Body, marker) && strings.HasSuffix(cs[i].User.Login, "[bot]") {
					m.ID = cs[i].ID
					break
				}
			}
		}
	}
	if m.ID != 0 {
		err := f.write(ctx, runID, "PATCH", fmt.Sprintf("/repos/%s/issues/comments/%d", repo, m.ID), repo, map[string]string{"body": body}, nil)
		var he *HTTPError
		if !errors.As(err, &he) || he.Status != 404 {
			if err == nil {
				m.At = time.Now().Unix()
				f.store.SetCommentMark(repo, n, marker, m)
			}
			return m.ID, err
		}
		// a person deleted it: post it again
	}
	id, err := f.post(ctx, runID, repo, n, body)
	if err != nil {
		return 0, err
	}
	m.ID, m.At = id, time.Now().Unix()
	f.store.SetCommentMark(repo, n, marker, m)
	return id, nil
}

// OpenPR opens a PR from head into base. When GitHub answers 422 "a pull
// request already exists" (a crashed run opened it, or a retry after a lost
// response), it adopts the open PR from the same head (retargeting it to base if needed) and rewrites its
// title and body to this call's: the earlier run's summary and closing keyword
// no longer describe the branch (tuna-os/media-writer#264 failed 12 times).
func (f *Forge) OpenPR(ctx context.Context, runID, repo, head, base, title, body string) (*PRState, error) {
	var p PRState
	err := f.write(ctx, runID, "POST", "/repos/"+repo+"/pulls", repo,
		map[string]any{"title": title, "head": head, "base": base, "body": body, "draft": false}, &p)
	var he *HTTPError
	if !errors.As(err, &he) || he.Status != 422 || !strings.Contains(strings.ToLower(he.Body), "already exists") {
		return &p, err
	}
	owner, _, _ := strings.Cut(repo, "/")
	var open []PRState
	q := fmt.Sprintf("/repos/%s/pulls?state=open&per_page=100&head=%s", repo, url.QueryEscape(owner+":"+head))
	if gerr := f.gh.Do(ctx, "GET", q, nil, &open); gerr != nil {
		return &p, fmt.Errorf("%w (listing open PRs failed: %v)", err, gerr)
	}
	// Only our own branch in this repo, never a fork's. Prefer the PR with the
	// wanted base; one on another base is retargeted.
	var pick *PRState
	for i := range open {
		o := &open[i]
		if o.Head.Ref != head || o.Head.Repo == nil || !strings.EqualFold(o.Head.Repo.FullName, repo) {
			continue
		}
		if pick == nil || (o.Base.Ref == base && pick.Base.Ref != base) {
			pick = o
		}
	}
	if pick == nil {
		return &p, fmt.Errorf("%w (no open PR from %s in %s to adopt)", err, head, repo)
	}
	patch := map[string]string{"title": title, "body": body}
	if pick.Base.Ref != base {
		patch["base"] = base
	}
	if perr := f.write(ctx, runID, "PATCH", fmt.Sprintf("/repos/%s/pulls/%d", repo, pick.Number), repo, patch, nil); perr != nil {
		return &p, fmt.Errorf("%w (adopting #%d: updating it failed: %v)", err, pick.Number, perr)
	}
	pick.Title, pick.Body, pick.Base.Ref = title, body, base
	return pick, nil
}

// PostReview posts a COMMENT review: a GitHub App cannot approve a PR it
// authored, and approval is the merge gate's call, not the forge's.
func (f *Forge) PostReview(ctx context.Context, runID, repo string, pr int, sha, body string) error {
	return f.write(ctx, runID, "POST", fmt.Sprintf("/repos/%s/pulls/%d/reviews", repo, pr), repo,
		map[string]string{"commit_id": sha, "body": body, "event": "COMMENT"}, nil)
}

// errQueued: the PR is in the repo's merge queue; GitHub merges it once the
// queue's checks pass. Callers treat it as "merging", not as a failure.
var errQueued = errors.New("in the merge queue")

// QueueState asks GitHub whether the PR is in the merge queue now, and at
// which head. open is false once the PR merged or closed.
func (f *Forge) QueueState(ctx context.Context, repo string, pr int) (inQueue, open bool, head string, err error) {
	owner, name, _ := strings.Cut(repo, "/")
	var out struct {
		Data struct {
			Repository struct {
				PullRequest *struct {
					State          string `json:"state"`
					IsInMergeQueue bool   `json:"isInMergeQueue"`
					HeadRefOid     string `json:"headRefOid"`
				} `json:"pullRequest"`
			} `json:"repository"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	// a read, though GraphQL takes it as a POST: not through write, which audits
	q := `query($owner: String!, $name: String!, $number: Int!) { repository(owner: $owner, name: $name) { pullRequest(number: $number) { state isInMergeQueue headRefOid } } }`
	if err := f.gh.Do(ctx, "POST", "/graphql", map[string]any{"query": q, "variables": map[string]any{"owner": owner, "name": name, "number": pr}}, &out); err != nil {
		return false, false, "", err
	}
	if len(out.Errors) > 0 {
		return false, false, "", errors.New(out.Errors[0].Message)
	}
	p := out.Data.Repository.PullRequest
	if p == nil {
		return false, false, "", fmt.Errorf("no PR #%d in %s", pr, repo)
	}
	return p.IsInMergeQueue, p.State == "OPEN", p.HeadRefOid, nil
}

// errConflict: GitHub refused the merge (or the branch update) because the branch conflicts with its
// base. Retrying cannot help; a conflict round on the worker can.
var errConflict = errors.New("the PR has merge conflicts with its base")

// Merge merges the PR at sha. A repo whose rules require a merge queue
// refuses a direct merge (405); the PR is then enqueued, pinned to sha.
func (f *Forge) Merge(ctx context.Context, repo string, pr int, sha, method string) error {
	if f.store != nil && f.store.Paused("merge") {
		return errPaused // the backstop: callers check first and wait
	}
	err := f.write(ctx, "", "PUT", fmt.Sprintf("/repos/%s/pulls/%d/merge", repo, pr), repo,
		map[string]string{"sha": sha, "merge_method": method}, nil)
	var he *HTTPError
	if errors.As(err, &he) && he.Status == 405 && strings.Contains(strings.ToLower(he.Body), "merge conflict") {
		return fmt.Errorf("%w: %w", errConflict, err)
	}
	if errors.As(err, &he) && he.Status == 405 && strings.Contains(strings.ToLower(he.Body), "base branch was modified") {
		// main moved between the check and the merge: try again, it is not
		// a verdict on the PR (spindle#1022 was escalated for this)
		return fmt.Errorf("%w: %w", errInfra, err)
	}
	if errors.As(err, &he) && he.Status == 409 && strings.Contains(strings.ToLower(he.Body), "head branch was modified") {
		// a push landed after the head was read (a fix round): the new head
		// is reviewed and gated again; not a verdict (spindle#1069)
		return fmt.Errorf("%w: %w", errInfra, err)
	}
	if !errors.As(err, &he) || he.Status != 405 || !strings.Contains(strings.ToLower(he.Body), "merge queue") {
		return err
	}
	p, err := f.GetPR(ctx, repo, pr)
	if err != nil {
		return err
	}
	if p.NodeID == "" {
		return errors.New("merge queue: PR has no node id")
	}
	var out struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	q := `mutation($id: ID!, $sha: GitObjectID!) { enqueuePullRequest(input: {pullRequestId: $id, expectedHeadOid: $sha}) { mergeQueueEntry { position } } }`
	if err := f.write(ctx, "", "POST", "/graphql", repo,
		map[string]any{"query": q, "variables": map[string]string{"id": p.NodeID, "sha": sha}}, &out); err != nil {
		return fmt.Errorf("merge queue: %w", err)
	}
	if len(out.Errors) > 0 && !strings.Contains(strings.ToLower(out.Errors[0].Message), "already") {
		return fmt.Errorf("merge queue: %s", out.Errors[0].Message)
	}
	return errQueued
}

// Dequeue takes the PR out of the repo's merge queue.
func (f *Forge) Dequeue(ctx context.Context, repo string, pr int) error {
	p, err := f.GetPR(ctx, repo, pr)
	if err != nil {
		return err
	}
	if p.NodeID == "" {
		return errors.New("merge queue: PR has no node id")
	}
	var out struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	// GitHub names the PR "id" here, but "pullRequestId" in enqueuePullRequest
	// (DequeuePullRequestInput in its public GraphQL schema).
	q := `mutation($id: ID!) { dequeuePullRequest(input: {id: $id}) { mergeQueueEntry { position } } }`
	if err := f.write(ctx, "", "POST", "/graphql", repo, map[string]any{"query": q, "variables": map[string]string{"id": p.NodeID}}, &out); err != nil {
		return fmt.Errorf("merge queue: %w", err)
	}
	if len(out.Errors) > 0 {
		return fmt.Errorf("merge queue: %s", out.Errors[0].Message)
	}
	return nil
}

func hasHold(cfg *Config, ls []Label) bool { return hasLabel(ls, cfg.Labels.Hold) }

func since(t int64) string {
	if t == 0 {
		return "-"
	}
	return time.Since(time.Unix(t, 0)).Round(time.Second).String()
}

type commitStatus struct {
	Context     string `json:"context"`
	State       string `json:"state"`
	Description string `json:"description"`
	TargetURL   string `json:"target_url"`
	UpdatedAt   string `json:"updated_at"`
}

// idle: every check run and commit status on the sha has finished.
func idle(runs []CheckRun, statuses []commitStatus) bool {
	for _, c := range runs {
		if c.Status != "completed" {
			return false
		}
	}
	for _, s := range statuses {
		if s.State == "pending" {
			return false
		}
	}
	return true
}

// stuckChecks returns the unfinished checks of a sha when none of them will
// move any more: each has been queued for over requiredGrace (or running for
// over stallAfter, GitHub's own limit for a job), and nothing else on the sha
// runs or finished within requiredGrace, so they do not wait for a runner that
// another job holds. The clock is each check's own, not the bead's time in its
// stage, which a push does not restart. A check whose age cannot be read may
// still move. A commit status is never stuck itself (there is no run to clear),
// but one left pending for over stallAfter does not hide the stuck checks.
func (f *Forge) stuckChecks(ctx context.Context, repo string, runs []CheckRun, statuses []commitStatus, now time.Time) []CheckRun {
	older := func(at string, d time.Duration) bool {
		t, err := time.Parse(time.RFC3339, at)
		return err == nil && now.Sub(t) > d
	}
	for _, s := range statuses {
		if s.State == "pending" && !older(s.UpdatedAt, stallAfter) {
			return nil
		}
	}
	grace := func(c CheckRun) time.Duration {
		if c.Status == "in_progress" {
			return stallAfter
		}
		return requiredGrace
	}
	var stuck []CheckRun
	for _, c := range runs {
		if c.Status == "completed" {
			if c.CompletedAt != "" && !older(c.CompletedAt, requiredGrace) {
				return nil
			}
			continue
		}
		if c.StartedAt != "" && !older(c.StartedAt, grace(c)) {
			return nil
		}
		c.Since = c.StartedAt
		stuck = append(stuck, c)
	}
	// Last, as it costs a request per check: the first young one ends it.
	for i := range stuck {
		if c := &stuck[i]; c.Since == "" {
			if c.Since = f.checkCreated(ctx, repo, *c); !older(c.Since, grace(*c)) {
				return nil
			}
		}
	}
	return stuck
}

// jobURLRE finds the workflow job in the details URL of an Actions check run.
var jobURLRE = regexp.MustCompile(`/actions/runs/\d+(?:/attempts/\d+)?/job/(\d+)`)

// checkCreated is when a check with no start time was created, "" when that
// cannot be read. GitHub leaves started_at null until a check starts, and a
// check run has no created_at. The job of an Actions check has one; its id is
// the one in the details URL, not the check run's. Any other check has only its
// suite's times, and only the last change counts: a new run in an old suite is
// not old.
func (f *Forge) checkCreated(ctx context.Context, repo string, c CheckRun) string {
	if c.ID == 0 {
		return "" // not a check on GitHub: see CheckRuns
	}
	if m := jobURLRE.FindStringSubmatch(c.DetailsURL); m != nil {
		var job struct {
			CreatedAt string `json:"created_at"`
		}
		err := f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/actions/jobs/%s", repo, m[1]), nil, &job)
		if err == nil {
			return job.CreatedAt
		}
		if !isNotFound(err) && !forgeRefused(err) {
			return "" // an outage: look again next tick
		}
	}
	var suite struct {
		UpdatedAt string `json:"updated_at"`
	}
	if c.CheckSuite == nil || f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/check-suites/%d", repo, c.CheckSuite.ID), nil, &suite) != nil {
		return ""
	}
	return suite.UpdatedAt
}

// gateOnRequired is the CI state as GitHub gates the merge: only required
// checks count. Hive-lite separately gates its merge on every head check.
// A required check that has not reported, or is still running, is a wait;
// a failing one is a failure.
func gateOnRequired(required []string, runs []CheckRun, statuses []commitStatus) CI {
	ci := CI{State: "success"}
	pending := false
	for _, name := range required {
		var run *CheckRun
		for i := range runs {
			if runs[i].Name == name {
				run = &runs[i]
				break
			}
		}
		var stat *commitStatus
		for i := range statuses {
			if statuses[i].Context == name {
				stat = &statuses[i]
				break
			}
		}
		switch {
		case run != nil:
			ci.Checks = append(ci.Checks, *run)
		case stat != nil:
			ci.Checks = append(ci.Checks, CheckRun{Name: stat.Context, Status: "completed", Conclusion: stat.State})
		default:
			ci.Checks = append(ci.Checks, CheckRun{Name: name, Status: "expected"})
		}
		switch {
		case run != nil && run.Status != "completed":
			pending = true
		case run != nil && run.Conclusion != "success" && run.Conclusion != "skipped" && run.Conclusion != "neutral":
			ci.Failed = append(ci.Failed, *run)
		case run != nil:
		case stat != nil && stat.State == "pending":
			pending = true
		case stat != nil && (stat.State == "failure" || stat.State == "error"):
			c := CheckRun{Name: stat.Context, Conclusion: stat.State, DetailsURL: stat.TargetURL}
			c.Output.Summary = stat.Description
			ci.Failed = append(ci.Failed, c)
		case stat != nil:
		default:
			pending = true // required, but it has not reported yet
		}
	}
	switch {
	case len(ci.Failed) > 0 && !pending:
		ci.State = "failure"
	case pending:
		ci.State = "pending"
	}
	return ci
}

// errPaused: a person paused this class of write (hive-lite pause). Not a
// failure of the item: it waits, and no try or ruling is used.
var errPaused = fmt.Errorf("%w: paused by a person (hive-lite resume to lift)", errInfra)

// OpenIssues lists a repo's open issues, newest first, up to pages*100.
func (f *Forge) OpenIssues(ctx context.Context, repo string, pages int) ([]Issue, error) {
	var out []Issue
	for p := 1; p <= pages; p++ {
		var is []Issue
		if err := f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/issues?state=open&per_page=100&sort=created&direction=desc&page=%d", repo, p), nil, &is); err != nil {
			return out, err
		}
		for _, i := range is {
			if i.PullRequest == nil {
				out = append(out, i)
			}
		}
		if len(is) < 100 {
			break
		}
	}
	return out, nil
}

// OpenPRCovers says whether an open pull request works the issue: a live one
// (livePRCovers), or, with intake.covered_stale_days below 0, any that refers
// to it.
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

// livePRCovers says whether a live open PR works the issue: one that closes
// it, or hive-lite's own PR for it, that does not conflict with its base and
// has had a commit or a person's comment since cutoff. A PR that only mentions
// the issue does not count. It only reads.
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
	for _, e := range slices.Backward(evs) { // the newest is the likeliest to be live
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
		if err != nil && !isNotFound(err) && firstErr == nil { // not found: a PR in a repo hive-lite cannot read
			firstErr = err
		}
	}
	return false, firstErr
}

// livePR: the PR does not conflict with its base, and its head commit or a
// person's comment or review on it is newer than cutoff.
func (f *Forge) livePR(ctx context.Context, repo string, n int, cutoff time.Time) (bool, error) {
	p, err := f.GetPR(ctx, repo, n)
	if err != nil || p.MergeableState == "dirty" {
		return false, err
	}
	active, err := f.activeSince(ctx, repo, p, cutoff)
	if active && p.MergeableState == "unknown" {
		// This read makes GitHub compute it: the caller asks again later.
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
	for _, kind := range []string{"issues", "pulls"} { // the conversation, then comments on lines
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

// closesIssue: body, of a PR in prRepo, has a closing keyword for repo#n, in
// any form GitHub links: "#n" (in the same repo), "owner/repo#n" or the URL.
func closesIssue(body, prRepo, repo string, n int) bool {
	if prRepo == repo && closingRE(n).MatchString(body) {
		return true
	}
	q := regexp.QuoteMeta(repo)
	return regexp.MustCompile(`(?i)\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?):?\s+(?:` + q + `#|https://github\.com/` + q + `/issues/)` + strconv.Itoa(n) + `\b`).MatchString(body)
}

// allPages reads every page of a list.
func allPages[T any](ctx context.Context, gh *GH, path string) ([]T, error) {
	var all []T
	for page := 1; ; page++ {
		var pg []T
		if err := gh.Do(ctx, "GET", fmt.Sprintf("%s?per_page=100&page=%d", path, page), nil, &pg); err != nil {
			return nil, err
		}
		all = append(all, pg...)
		if len(pg) < 100 {
			return all, nil
		}
	}
}

func (f *Forge) CreateIssue(ctx context.Context, runID, repo, title, body string, labels []string) (int, error) {
	req := map[string]any{"title": title, "body": body}
	if len(labels) > 0 {
		req["labels"] = labels
	}
	var is Issue
	err := f.write(ctx, runID, "POST", "/repos/"+repo+"/issues", repo, req, &is)
	return is.Number, err
}
