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

type Forge struct {
	gh    *GH
	cfg   *Config
	store *Store

	reqMu   sync.Mutex
	req     map[string]reqEntry
	renamed map[string]bool

	queue queueState

	registry string

	pacLogged sync.Map
}

type reqEntry struct {
	names []string
	at    time.Time
}

const reqTTL = 10 * time.Minute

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
	Draft          bool `json:"draft"`
	Merged         bool `json:"merged"`
	State          string
	MergeableState string `json:"mergeable_state"`
}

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
			reason = bare(err).Error()
		}
	}
	f.store.Audit(runID, method, path, repo, "ALLOW", reason)
	return err
}

func (c *Config) admissionLabels() []string {
	names := []string{c.Labels.Actionable}
	if l := c.Intake.Actionable; l != "" && l != names[0] {
		names = append(names, l)
	}
	return names
}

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

func (f *Forge) BehindBy(ctx context.Context, repo, base, head string) (int, error) {
	var c struct {
		BehindBy int `json:"behind_by"`
	}
	err := f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/compare/%s...%s", repo, url.PathEscape(base), url.PathEscape(head)), nil, &c)
	return c.BehindBy, err
}

func (f *Forge) UpdateBranch(ctx context.Context, repo string, pr int, sha string) error {
	err := f.write(ctx, "", "PUT", fmt.Sprintf("/repos/%s/pulls/%d/update-branch", repo, pr), repo, map[string]string{"expected_head_sha": sha}, nil)
	var he *HTTPError
	if errors.As(err, &he) && he.Status == 422 && strings.Contains(strings.ToLower(he.Body), "merge conflict") {
		return fmt.Errorf("%w: %w", errConflict, err)
	}
	return err
}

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

const maxCheckPages = 10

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
	return append(all, CheckRun{Name: "(more check runs than hive-lite reads)", Status: "queued"}), nil
}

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

func (f *Forge) CommitStatuses(ctx context.Context, repo, sha string) ([]commitStatus, error) {
	var st struct {
		Statuses []commitStatus `json:"statuses"`
	}
	if err := f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/commits/%s/status", repo, sha), nil, &st); err != nil {
		return nil, err
	}
	return st.Statuses, nil
}

type CI struct {
	State        string
	HeadState    string
	Failed       []CheckRun
	Checks       []CheckRun
	HeadFailures []CheckRun
	Idle         bool
	Stuck        []CheckRun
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

func (f *Forge) CheckLog(ctx context.Context, repo string, c CheckRun) string {
	return f.CheckLogTail(ctx, repo, c, 12000)
}

func (f *Forge) CheckLogTail(ctx context.Context, repo string, c CheckRun, n int) string {
	if c.App == nil || c.App.Slug != "github-actions" || c.ID == 0 {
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

var postStepRE = regexp.MustCompile(`^(?:##\[group\])?(?:Post job cleanup\.|Post Run [^\s/]+/\S+)$`)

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

func checkText(text string, budget int) string {
	t := html.UnescapeString(htmlTagRE.ReplaceAllString(strings.ReplaceAll(text, "<br>", "\n"), " "))
	t = strings.TrimSpace(blankLineRE.ReplaceAllString(t, "\n\n"))
	if len(t) > budget {
		t = t[len(t)-budget:]
	}
	return t
}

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

func (f *Forge) AddLabel(ctx context.Context, runID, repo string, n int, labels ...string) error {
	return f.write(ctx, runID, "POST", fmt.Sprintf("/repos/%s/issues/%d/labels", repo, n), repo, map[string]any{"labels": labels}, nil)
}

func (f *Forge) RemoveLabel(ctx context.Context, runID, repo string, n int, label string) error {
	err := f.write(ctx, runID, "DELETE", fmt.Sprintf("/repos/%s/issues/%d/labels/%s", repo, n, urlPathEscape(label)), repo, nil, nil)
	var he *HTTPError
	if errors.As(err, &he) && he.Status == 404 {
		return nil
	}
	return err
}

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

func closingRE(n int) *regexp.Regexp {
	return regexp.MustCompile(`(?i)\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?):?\s+#` + strconv.Itoa(n) + `\b`)
}

func (f *Forge) Comment(ctx context.Context, runID, repo string, n int, body string) error {
	_, err := f.post(ctx, runID, repo, n, body)
	return err
}

func (f *Forge) post(ctx context.Context, runID, repo string, n int, body string) (int64, error) {
	var c Comment
	err := f.write(ctx, runID, "POST", fmt.Sprintf("/repos/%s/issues/%d/comments", repo, n), repo, map[string]string{"body": body}, &c)
	return c.ID, err
}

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
	}
	id, err := f.post(ctx, runID, repo, n, body)
	if err != nil {
		return 0, err
	}
	m.ID, m.At = id, time.Now().Unix()
	f.store.SetCommentMark(repo, n, marker, m)
	return id, nil
}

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

func (f *Forge) PostReview(ctx context.Context, runID, repo string, pr int, sha, body string) error {
	return f.write(ctx, runID, "POST", fmt.Sprintf("/repos/%s/pulls/%d/reviews", repo, pr), repo,
		map[string]string{"commit_id": sha, "body": body, "event": "COMMENT"}, nil)
}

var errQueued = errors.New("in the merge queue")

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

var errConflict = errors.New("the PR has merge conflicts with its base")

func (f *Forge) Merge(ctx context.Context, repo string, pr int, sha, method string) error {
	if f.store != nil && f.store.Paused("merge") {
		return errPaused
	}
	err := f.write(ctx, "", "PUT", fmt.Sprintf("/repos/%s/pulls/%d/merge", repo, pr), repo,
		map[string]string{"sha": sha, "merge_method": method}, nil)
	var he *HTTPError
	if errors.As(err, &he) && he.Status == 405 && strings.Contains(strings.ToLower(he.Body), "merge conflict") {
		return fmt.Errorf("%w: %w", errConflict, err)
	}
	if errors.As(err, &he) && he.Status == 405 && strings.Contains(strings.ToLower(he.Body), "base branch was modified") {
		return fmt.Errorf("%w: %w", errInfra, err)
	}
	if errors.As(err, &he) && he.Status == 409 && strings.Contains(strings.ToLower(he.Body), "head branch was modified") {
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
	for i := range stuck {
		if c := &stuck[i]; c.Since == "" {
			if c.Since = f.checkCreated(ctx, repo, *c); !older(c.Since, grace(*c)) {
				return nil
			}
		}
	}
	return stuck
}

var jobURLRE = regexp.MustCompile(`/actions/runs/\d+(?:/attempts/\d+)?/job/(\d+)`)

func (f *Forge) checkCreated(ctx context.Context, repo string, c CheckRun) string {
	if c.ID == 0 {
		return ""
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
			return ""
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
			pending = true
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

var errPaused = fmt.Errorf("%w: paused by a person (hive-lite resume to lift)", errInfra)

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
