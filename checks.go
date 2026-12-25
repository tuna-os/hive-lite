package main

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

type reqEntry struct {
	names []string
	other bool // the branch is not the default one
	at    time.Time
}

const reqTTL = 10 * time.Minute

// RequiredChecks lists the checks that the rules of base require; "" is the default branch.
func (f *Forge) RequiredChecks(ctx context.Context, repo, base string) ([]string, error) {
	e, err := f.requiredOn(ctx, repo, base)
	return e.names, err
}

func (f *Forge) requiredOn(ctx context.Context, repo, base string) (reqEntry, error) {
	key := repo + "@" + base
	f.reqMu.Lock()
	if e, ok := f.req[key]; ok && time.Since(e.at) < reqTTL {
		f.reqMu.Unlock()
		return e, nil
	}
	f.reqMu.Unlock()
	def, err := f.DefaultBranch(ctx, repo)
	if err != nil {
		return reqEntry{}, err
	}
	branch := cmp.Or(base, def)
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
		return reqEntry{}, err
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
		return reqEntry{}, err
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
	e := reqEntry{names, branch != def, time.Now()}
	f.req[key] = e
	f.reqMu.Unlock()
	return e, nil
}

const maxCheckPages = 10

func (f *Forge) CheckRuns(ctx context.Context, repo, sha string) ([]CheckRun, error) {
	var all []CheckRun
	for page := 1; page <= maxCheckPages; page++ {
		var pg struct {
			Total     int        `json:"total_count"`
			CheckRuns []CheckRun `json:"check_runs"`
		}
		if err := f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/commits/%s/check-runs?per_page=100&page=%d", repo, urlPathEscape(sha), page), nil, &pg); err != nil {
			return nil, err
		}
		all = append(all, pg.CheckRuns...)
		if len(pg.CheckRuns) < 100 || len(all) >= pg.Total {
			return all, nil
		}
	}
	return append(all, CheckRun{Name: "(more check runs than hive-lite reads)", Status: "queued"}), nil
}

// latestRuns keeps the newest run of each check. A skipped run says nothing, so it never replaces one that ran or runs:
// a label event starts a skipped twin of a check that has failed.
func latestRuns(runs []CheckRun) []CheckRun {
	idx := map[string]int{}
	var out []CheckRun
	for _, r := range runs {
		k := r.Name
		if r.App != nil {
			k = r.App.Slug + "\x00" + r.Name
		}
		if i, ok := idx[k]; ok {
			if a, b := r.Conclusion == "skipped", out[i].Conclusion == "skipped"; a != b && b || a == b && r.ID > out[i].ID {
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
	if err := f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/commits/%s/status", repo, urlPathEscape(sha)), nil, &st); err != nil {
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
	Ungated      bool // the base is not the default branch and requires no checks
}

// CIState reads the checks of sha as the rules of base gate them; "" is the default branch.
func (f *Forge) CIState(ctx context.Context, repo, base, sha string) (CI, error) {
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
	req, err := f.requiredOn(ctx, repo, base)
	if err != nil {
		// What reported is still known, and an E2E proof gate among it counts.
		_, checks := allHeadCheckState(nil, runs.CheckRuns, st.Statuses)
		return CI{State: "pending", HeadState: "pending", Checks: checks, HeadFailures: failedHeadChecks(checks)}, nil
	}
	required := req.names
	ci.Ungated = req.other && len(required) == 0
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
			if red = f.notOnBase(ctx, repo, base, red); len(red) > 0 {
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
		ci.Failed = f.notOnBase(ctx, repo, base, ci.Failed)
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
		c := CheckRun{Name: s.Context, Status: "completed", Conclusion: s.State, DetailsURL: s.TargetURL}
		c.Output.Summary = s.Description
		checks = append(checks, c)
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

func (f *Forge) notOnBase(ctx context.Context, repo, base string, failed []CheckRun) []CheckRun {
	base, err := f.orDefault(ctx, repo, base)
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

// behindGate is the head's red checks that gating leaves out and that are not
// red on base too. When a required check only collects other jobs' results, the
// log that says why it failed is one of these. Those most likely to say why come
// first, so that the bounds on logs do not cut them. They never decide CI.State.
func (f *Forge) behindGate(ctx context.Context, repo, base string, gating, head []CheckRun) []CheckRun {
	var red []CheckRun
	for _, c := range head {
		switch c.Conclusion {
		case "failure", "timed_out", "error":
			if !slices.ContainsFunc(gating, func(g CheckRun) bool { return g.Name == c.Name }) {
				red = append(red, c)
			}
		}
	}
	if len(red) == 0 {
		return nil
	}
	slices.SortStableFunc(red, func(a, b CheckRun) int { return f.logRank(a) - f.logRank(b) })
	red = f.notOnBase(ctx, repo, base, red)
	base, err := f.orDefault(ctx, repo, base)
	if err != nil || base == "" {
		return red
	}
	statuses, err := f.CommitStatuses(ctx, repo, base)
	if err != nil {
		return red
	}
	return slices.DeleteFunc(red, func(c CheckRun) bool {
		return slices.ContainsFunc(statuses, func(s commitStatus) bool {
			return s.Context == c.Name && (s.State == "failure" || s.State == "error")
		})
	})
}

// logRank orders checks by what they can show: a job or PipelineRun log, then
// the check's own text, then only a title or description, then nothing.
func (f *Forge) logRank(c CheckRun) int {
	switch {
	case hasFetchedLog(c, f.cfg.PaC()):
		return 0
	case c.Output.Text != "":
		return 1
	case c.Output.Title != "" || c.Output.Summary != "":
		return 2
	}
	return 3
}

func hasFetchedLog(c CheckRun, pac pacConf) bool {
	return c.App != nil && c.App.Slug == "github-actions" && c.ID != 0 || isPaCCheck(c, "", pac)
}

// withDescriptions gives failLogs, which reads logs only, the title and summary
// of a check that has nothing else to show.
func withDescriptions(checks []CheckRun, pac pacConf) []CheckRun {
	out := slices.Clone(checks)
	for i := range out {
		if c := &out[i]; c.Output.Text == "" && !hasFetchedLog(*c, pac) {
			c.Output.Text = strings.TrimSpace(c.Output.Title + "\n" + c.Output.Summary)
		}
	}
	return out
}

// checkName makes a check's name, which a PR's own workflow can choose, one
// bounded line that cannot close an <untrusted> block.
func checkName(name string) string {
	return inUntrusted(trunc(strings.Join(strings.Fields(name), " "), 200))
}

// maxBehindLogs bounds how many of the checks behindGate finds bring their log
// to the fix worker; maxBehindNames bounds how many more it names.
const maxBehindLogs, maxBehindNames = 3, 20

// gateLast orders failures for failLogs: the jobs behind the gate come before
// the gating checks, and at least one gating check stays within failLogChecks.
func gateLast(behind, gating []CheckRun) []CheckRun {
	n := min(len(behind), max(1, failLogChecks-len(gating)))
	return slices.Concat(behind[:n], gating, behind[n:])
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
