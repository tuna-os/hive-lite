package main

// RUN: the CI-run stage. Many items stall only because the next step is a
// CI run nobody starts (a workflow_dispatch with publish=false) or one
// nobody waits for (a nightly render on main), and no agent can do either.
// The decider names the run; hive-lite checks it, starts it or waits for
// it, and hands the result back to the decider, which rules again.

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// RunSpec is the run a RUN ruling asks for.
type RunSpec struct {
	Workflow string            `json:"workflow"` // a file in .github/workflows, or a Pipelines-as-Code file (.tekton/*.yaml)
	Ref      string            `json:"ref"`      // the default branch or the PR's head branch
	Inputs   map[string]string `json:"inputs,omitempty"`
	Dispatch bool              `json:"dispatch"`        // false: wait for the next run GitHub starts itself
	Rerun    bool              `json:"rerun,omitempty"` // re-run the failed jobs of the newest run on ref
	Check    string            `json:"check,omitempty"` // a PaC target's pipelinerun name, set by checkRun; empty: /retest re-runs them all
}

// plumbing is a bead's RUN in flight.
type plumbing struct {
	RunSpec
	Since   int64 `json:"since"`
	RunID   int64 `json:"run_id,omitempty"`
	Attempt int   `json:"attempt,omitempty"` // a rerun: the attempt to wait for
	// Reused says which run stands in for a dispatch ("" when one was started)
	Reused string `json:"reused,omitempty"`
	// a Pipelines-as-Code re-run: the check runs on SHA newer than MinID
	PaC   bool   `json:"pac,omitempty"`
	SHA   string `json:"sha,omitempty"`
	MinID int64  `json:"min_id,omitempty"`
}

// WorkflowRun is one Actions run.
type WorkflowRun struct {
	ID         int64  `json:"id"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	HTMLURL    string `json:"html_url"`
	Event      string `json:"event"`
	HeadSHA    string `json:"head_sha"`
	CreatedAt  string `json:"created_at"`
	StartedAt  string `json:"run_started_at"` // of the latest attempt; CreatedAt stays that of the first
	RunAttempt int    `json:"run_attempt"`
}

var (
	workflowFileRE = regexp.MustCompile(`^[A-Za-z0-9_.-]+\.ya?ml$`)
	publishRE      = regexp.MustCompile(`(?i)publish|push|release|deploy|upload`)
	// steps that publish whatever the inputs say
	publishStepRE = regexp.MustCompile(`(?i)\b(docker|podman|buildah|oras|skopeo)\s+(push|copy)\b|\bpush:\s*true\b|\bgh\s+release\b|action-gh-release|cosign\s+sign|push-to-registry`)
	dispatchRE    = regexp.MustCompile(`(?m)^\s*workflow_dispatch\b`)
	pacNameRE     = regexp.MustCompile(`(?m)^metadata:\s*\n(?:[ \t]+\S.*\n)*?[ \t]+name:\s*["']?([A-Za-z0-9][A-Za-z0-9_.-]*)["']?\s*$`)
	localUsesRE   = regexp.MustCompile(`uses:\s*\./\.github/workflows/([A-Za-z0-9_.-]+\.ya?ml)`)
)

const (
	defaultPaCPrefix = "Pipelines as Code CI / "
	maxRuns          = 2 // RUNs whose result fails before a fresh budget is needed
	maxRunAttempts   = 6 // per-item loop guard, including green and infrastructure-ended runs
	plumbPoll        = 5 * time.Minute
	plumbStart       = 30 * time.Minute // a dispatch, or a wait on a PR's head, must have a run by then
	plumbReuse       = 3 * time.Hour    // a dispatched run on the default branch answers later RUNs for this long
	plumbWait        = 26 * time.Hour   // the longest a run, or the wait for the next nightly, may take
)

func runConclusionFailed(conclusion string) bool {
	// Unknown conclusions, timeouts and startup failures must not refresh it.
	return conclusion != "success" && conclusion != "cancelled"
}

func runSpecKey(spec RunSpec) string {
	b, _ := json.Marshal(spec)
	return string(b)
}

// checkRun refuses a RUN that is not safe and sound: the workflow exists, the
// ref is the default branch or the PR's head, and a dispatch publishes
// nothing (publishing needs a person). It fills in a missing ref.
func checkRun(spec *RunSpec, dir, base string, pr *PRState, allowPublish bool, pac pacConf) string {
	if spec == nil {
		return `RUN needs "run"`
	}
	if isPaC(spec.Workflow, pac.Prefix) {
		return checkPaC(spec, dir, pr, pac.Prefix)
	}
	if !workflowFileRE.MatchString(spec.Workflow) {
		return fmt.Sprintf("workflow %q is not a file name in .github/workflows", spec.Workflow)
	}
	src, err := os.ReadFile(filepath.Join(dir, ".github", "workflows", spec.Workflow))
	if err != nil {
		return fmt.Sprintf("there is no .github/workflows/%s in this checkout", spec.Workflow)
	}
	if spec.Ref == "" {
		spec.Ref = base
	}
	if why := runRefRefusal(spec.Ref, base, pr); why != "" {
		return why
	}
	if spec.Rerun && (spec.Dispatch || len(spec.Inputs) > 0) {
		return "a rerun takes no dispatch and no inputs"
	}
	if !spec.Dispatch {
		if len(spec.Inputs) > 0 {
			return "inputs are given, but waiting for a run dispatches nothing"
		}
		return ""
	}
	return checkDispatch(*spec, src, func(name string) string {
		b, _ := os.ReadFile(filepath.Join(dir, ".github", "workflows", name))
		return string(b)
	}, allowPublish)
}

// checkDispatch refuses a workflow_dispatch of src that the file does not take
// or, without allowPublish, one that would publish. local reads a workflow in
// the same directory that src may call ("": there is none).
func checkDispatch(spec RunSpec, src []byte, local func(name string) string, allowPublish bool) string {
	if !dispatchRE.Match(src) {
		return fmt.Sprintf("%s has no workflow_dispatch trigger", spec.Workflow)
	}
	declared := dispatchInputs(src)
	for k := range spec.Inputs {
		if !declared[k] {
			return fmt.Sprintf("%s declares no input %q", spec.Workflow, k)
		}
	}
	if allowPublish {
		return "" // the maintainer allows runs that publish
	}
	gated := false
	for k := range declared {
		if publishRE.MatchString(k) {
			gated = true
			if !falsy(spec.Inputs[k]) {
				return fmt.Sprintf(`input %q publishes: set it to "false" (a publishing run needs a person)`, k)
			}
		}
	}
	for k, v := range spec.Inputs {
		if !declared[k] {
			return fmt.Sprintf("%s declares no input %q", spec.Workflow, k)
		}
		if !publishRE.MatchString(k) && publishRE.MatchString(v) {
			return fmt.Sprintf("input %q=%q looks like it publishes (a publishing run needs a person)", k, v)
		}
	}
	if !gated {
		// no publish input: refuse a workflow (or a local one it calls)
		// whose steps publish anyway
		all := string(src)
		for _, m := range localUsesRE.FindAllStringSubmatch(all, -1) {
			all += "\n" + local(m[1])
		}
		if publishStepRE.MatchString(all) {
			return fmt.Sprintf("%s publishes and has no input to turn that off (a publishing run needs a person)", spec.Workflow)
		}
	}
	return ""
}

// noRunToWait is the refusal of a wait on a PR's head with no run in progress
// there. Like directRefused, it uses no ruling (evidenceRejected).
const noRunToWait = "there is nothing to wait for on the PR's head: "

// runToWait is the run a plain wait (no dispatch, no rerun) waits for: the one
// in progress on its ref, or 0 for the next one. Its id is kept from here on,
// since a run that ends before followRun first looks is no longer told from
// one that ended before the ruling. On a PR's head only a push starts the next
// run, and nothing pushes while the item waits, so why refuses a wait there
// with no run in progress (hive-lite#256).
func (f *Forge) runToWait(ctx context.Context, repo string, spec RunSpec, base string, pac pacConf) (id int64, why string, err error) {
	if spec.Dispatch || spec.Rerun || isPaC(spec.Workflow, pac.Prefix) {
		return 0, "", nil
	}
	run, err := f.FindRun(ctx, repo, plumbing{RunSpec: spec, Since: time.Now().Unix()})
	switch {
	case err != nil:
		return 0, "", err
	case run != nil && run.Status != "completed":
		return run.ID, "", nil
	case spec.Ref == base:
		return 0, "", nil
	}
	return 0, noRunToWait + fmt.Sprintf(`no run of %s is in progress on %s, and a new one starts there only with a new push. To run a failed check again, give "rerun": true for an Actions run, or "workflow": ".tekton/<file>.yaml" for a Pipelines-as-Code check`, spec.Workflow, spec.Ref), nil
}

func runRefRefusal(ref, base string, pr *PRState) string {
	if ref == base {
		return ""
	}
	if pr == nil {
		return fmt.Sprintf("no open PR is available; only the default branch %q is allowed", base)
	}
	if ref != pr.Head.Ref {
		return fmt.Sprintf("ref %q is neither the default branch %q nor the PR's head branch", ref, base)
	}
	return ""
}

// isPaC: the target is a Pipelines-as-Code pipeline, re-run by a "/retest" comment.
func isPaC(w, prefix string) bool {
	return strings.HasPrefix(w, ".tekton/") || strings.HasPrefix(w, prefix)
}

// pacCheck is the check name a PaC target stands for ("" when the pipeline's
// name cannot be read: /retest then re-runs them all).
func pacCheck(w, dir, prefix string) string {
	if n, ok := strings.CutPrefix(w, prefix); ok {
		return n
	}
	src, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(w)))
	if err != nil {
		return ""
	}
	if m := pacNameRE.FindSubmatch(src); m != nil {
		return string(m[1])
	}
	return ""
}

func checkPaC(spec *RunSpec, dir string, pr *PRState, prefix string) string {
	if pr == nil {
		return "a Pipelines-as-Code check is re-run on a PR; this item has none"
	}
	if strings.HasPrefix(spec.Workflow, ".tekton/") {
		if strings.Contains(spec.Workflow, "..") || !workflowFileRE.MatchString(strings.TrimPrefix(spec.Workflow, ".tekton/")) {
			return fmt.Sprintf("%q is not a file in .tekton", spec.Workflow)
		}
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(spec.Workflow))); err != nil {
			return fmt.Sprintf("there is no %s in this checkout", spec.Workflow)
		}
	}
	if spec.Dispatch || spec.Rerun || len(spec.Inputs) > 0 {
		return "a Pipelines-as-Code check is re-run by a /retest comment: no dispatch, rerun or inputs"
	}
	spec.Ref, spec.Check = pr.Head.Ref, pacCheck(spec.Workflow, dir, prefix)
	return ""
}

// pacConf says which checks are Pipelines-as-Code's: the app that posts them
// (0: none, match by name prefix only) and the prefix of their names.
type pacConf struct {
	AppID  int64
	Prefix string
}

func (c *Config) PaC() pacConf {
	if c == nil {
		return pacConf{Prefix: defaultPaCPrefix}
	}
	p := pacConf{c.Forge.PaCAppID, c.Forge.PaCCheckPrefix}
	if p.Prefix == "" {
		p.Prefix = defaultPaCPrefix
	}
	return p
}

func isPaCCheck(c CheckRun, name string, pac pacConf) bool {
	if name != "" {
		return c.Name == pac.Prefix+name
	}
	return (pac.AppID != 0 && c.App != nil && c.App.ID == pac.AppID) || strings.HasPrefix(c.Name, pac.Prefix)
}

func falsy(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "false", "no", "0", "off":
		return true
	}
	return false
}

// dispatchInputs lists the input names under on.workflow_dispatch.inputs.
func dispatchInputs(src []byte) map[string]bool {
	out := map[string]bool{}
	wd, in, key := -1, -1, -1
	for _, l := range strings.Split(string(src), "\n") {
		t := strings.TrimSpace(l)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		ind := len(l) - len(strings.TrimLeft(l, " "))
		switch {
		case wd < 0:
			if strings.HasPrefix(t, "workflow_dispatch:") {
				wd = ind
			}
		case in < 0:
			if ind <= wd {
				return out
			}
			if t == "inputs:" {
				in = ind
			}
		default:
			if ind <= in {
				return out
			}
			if key < 0 {
				key = ind
			}
			if ind == key {
				if k, _, ok := strings.Cut(t, ":"); ok {
					out[strings.Trim(k, `"'`)] = true
				}
			}
		}
	}
	return out
}

// ---- forge ----

// Dispatch starts a workflow_dispatch run.
func (f *Forge) Dispatch(ctx context.Context, runID, repo string, s RunSpec) error {
	in := map[string]any{"ref": s.Ref}
	if len(s.Inputs) > 0 {
		in["inputs"] = s.Inputs
	}
	return f.write(ctx, runID, "POST", fmt.Sprintf("/repos/%s/actions/workflows/%s/dispatches", repo, url.PathEscape(s.Workflow)), repo, in, nil)
}

// FindRun returns the first run of the workflow on ref created at or after
// since (a dispatched one when dispatched), or nil. A 404 is nil too: GitHub
// has never run this workflow.
func (f *Forge) FindRun(ctx context.Context, repo string, p plumbing) (*WorkflowRun, error) {
	q := fmt.Sprintf("/repos/%s/actions/workflows/%s/runs?per_page=30&branch=%s", repo, url.PathEscape(p.Workflow), url.QueryEscape(p.Ref))
	if p.Dispatch {
		q += "&event=workflow_dispatch"
	}
	var r struct {
		Runs []WorkflowRun `json:"workflow_runs"`
	}
	if err := f.gh.Do(ctx, "GET", q, nil, &r); err != nil {
		var he *HTTPError
		if errors.As(err, &he) && he.Status == 404 {
			return nil, nil
		}
		return nil, err
	}
	if !p.Dispatch {
		// a wait takes the run still going (the decider saw it running),
		// else the first one created after the ruling
		for i := range r.Runs {
			if r.Runs[i].Status != "completed" {
				return &r.Runs[i], nil
			}
		}
	}
	var first *WorkflowRun
	for i := range r.Runs { // newest first
		t, err := time.Parse(time.RFC3339, r.Runs[i].CreatedAt)
		if err == nil && t.Unix() >= p.Since-60 {
			first = &r.Runs[i]
		}
	}
	return first, nil
}

// ReusableRun is a dispatched run that can stand in for one more dispatch of s,
// and the commit s.Ref points at now. On 2026-12-22 the deciders of separate
// items started tuna-desktop's full battery (600 machine-minutes) on main 13
// times in 8 hours, up to four at once, and each failed in the same jobs.
//
// Only a dispatched run counts: a push run may leave jobs out (tuna-desktop
// runs its full battery once in 3 hours of pushes). A dispatch with inputs is
// never replaced, since GitHub does not say which inputs a run had, and a
// cancelled run measured nothing. On the default branch the run may be of an
// older commit, for plumbReuse; on a PR's head it must be of the same one.
func (f *Forge) ReusableRun(ctx context.Context, repo string, s RunSpec) (run *WorkflowRun, head string, err error) {
	if len(s.Inputs) > 0 {
		return nil, "", nil
	}
	base, err := f.DefaultBranch(ctx, repo)
	if err != nil {
		return nil, "", err
	}
	var c struct {
		SHA string `json:"sha"`
	}
	if err := f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/commits/%s", repo, url.PathEscape(s.Ref)), nil, &c); err != nil {
		return nil, "", err
	}
	var r struct {
		Runs []WorkflowRun `json:"workflow_runs"`
	}
	q := fmt.Sprintf("/repos/%s/actions/workflows/%s/runs?per_page=30&branch=%s&event=workflow_dispatch", repo, url.PathEscape(s.Workflow), url.QueryEscape(s.Ref))
	if err := f.gh.Do(ctx, "GET", q, nil, &r); err != nil {
		return nil, "", err
	}
	for i := range r.Runs { // newest first
		w := &r.Runs[i]
		t, err := time.Parse(time.RFC3339, w.CreatedAt)
		if err != nil || time.Since(t) > plumbReuse || w.Event != "workflow_dispatch" || (s.Ref != base && w.HeadSHA != c.SHA) {
			continue
		}
		if w.Status != "completed" || w.Conclusion == "success" || w.Conclusion == "failure" {
			return w, c.SHA, nil
		}
	}
	return nil, c.SHA, nil
}

// reusedNote tells the decider that the result is of a run it did not start.
func reusedNote(run *WorkflowRun, ref, head string) string {
	at := "the commit " + ref + " was at when you ruled"
	if run.HeadSHA != head {
		at = fmt.Sprintf("commit %.10s, while %s was at %.10s when you ruled", run.HeadSHA, ref, head)
	}
	return fmt.Sprintf("No new run was started: this one, dispatched at %s for another ruling, is of %s. If it cannot answer your question (it lacks a change that merged later, or you need a second measurement), give the same RUN again and a new one starts.", run.CreatedAt, at)
}

// LatestRun is the newest run of the workflow on ref, or nil.
func (f *Forge) LatestRun(ctx context.Context, repo, workflow, ref string) (*WorkflowRun, error) {
	var r struct {
		Runs []WorkflowRun `json:"workflow_runs"`
	}
	q := fmt.Sprintf("/repos/%s/actions/workflows/%s/runs?per_page=10&branch=%s", repo, url.PathEscape(workflow), url.QueryEscape(ref))
	if err := f.gh.Do(ctx, "GET", q, nil, &r); err != nil {
		return nil, err
	}
	for i := range r.Runs { // newest first; a dispatched run never gates a PR
		if r.Runs[i].Event != "workflow_dispatch" {
			return &r.Runs[i], nil
		}
	}
	return nil, nil
}

// Rerun re-runs a run's failed (and cancelled) jobs.
func (f *Forge) Rerun(ctx context.Context, runID, repo string, id int64) error {
	return f.write(ctx, runID, "POST", fmt.Sprintf("/repos/%s/actions/runs/%d/rerun-failed-jobs", repo, id), repo, map[string]any{}, nil)
}

// CancelRun cancels a run that has not finished.
func (f *Forge) CancelRun(ctx context.Context, repo string, id int64) error {
	return f.write(ctx, "", "POST", fmt.Sprintf("/repos/%s/actions/runs/%d/cancel", repo, id), repo, map[string]any{}, nil)
}

func (f *Forge) Run(ctx context.Context, repo string, id int64) (*WorkflowRun, error) {
	var r WorkflowRun
	err := f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/actions/runs/%d", repo, id), nil, &r)
	return &r, err
}

// RunReport is what the decider needs from a finished run: the conclusion,
// each job's result, the tail of up to three failed jobs' logs, and the
// artifacts' names.
func (f *Forge) RunReport(ctx context.Context, repo string, run *WorkflowRun) string {
	var s strings.Builder
	fmt.Fprintf(&s, "run %d (%s) finished: %s.", run.ID, run.HTMLURL, firstNonEmpty(run.Conclusion, run.Status))
	var jobs struct {
		Jobs []struct {
			ID         int64  `json:"id"`
			Name       string `json:"name"`
			Conclusion string `json:"conclusion"`
		} `json:"jobs"`
	}
	if f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/actions/runs/%d/jobs?per_page=100", repo, run.ID), nil, &jobs) == nil {
		s.WriteString("\nJobs:")
		for i, j := range jobs.Jobs {
			if i == 40 {
				fmt.Fprintf(&s, "\n- … %d more", len(jobs.Jobs)-40)
				break
			}
			fmt.Fprintf(&s, "\n- %s: %s", j.Name, j.Conclusion)
		}
		// log tails of up to three jobs, failed ones first: a successful
		// run's numbers are often only in its log (tuna-desktop#1542)
		var order []int
		for i, j := range jobs.Jobs {
			if j.Conclusion == "failure" || j.Conclusion == "timed_out" {
				order = append(order, i)
			}
		}
		for i, j := range jobs.Jobs {
			if j.Conclusion == "success" {
				order = append(order, i)
			}
		}
		for n, i := range order {
			if n == 3 {
				break
			}
			j := jobs.Jobs[i]
			if l := f.JobLog(ctx, repo, j.ID, 2500); l != "" {
				fmt.Fprintf(&s, "\n\nLog tail of %s (%s):\n```\n%s\n```", j.Name, j.Conclusion, fence(l))
			}
		}
	}
	var arts struct {
		Artifacts []struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
			Size int64  `json:"size_in_bytes"`
		} `json:"artifacts"`
	}
	if f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/actions/runs/%d/artifacts?per_page=50", repo, run.ID), nil, &arts) == nil && len(arts.Artifacts) > 0 {
		s.WriteString("\nArtifacts:")
		for _, a := range arts.Artifacts {
			s.WriteString(" " + a.Name)
		}
		// the text in small artifacts (a report, a table): what a run
		// measured is often there and nowhere else
		left := 6000
		for _, a := range arts.Artifacts {
			if a.Size == 0 || a.Size > 256<<10 || left <= 0 {
				continue
			}
			b, err := f.gh.Raw(ctx, fmt.Sprintf("/repos/%s/actions/artifacts/%d/zip", repo, a.ID), 512<<10)
			if err != nil {
				continue
			}
			for name, text := range zipTexts([]byte(b)) {
				if left <= 0 {
					break
				}
				t := trunc(text, min(3000, left))
				left -= len(t)
				fmt.Fprintf(&s, "\n\n%s / %s:\n```\n%s\n```", a.Name, name, fence(t))
			}
		}
	}
	return s.String()
}

// ---- governor ----

// errRerunRefused: GitHub answered that the run cannot be re-run.
var errRerunRefused = errors.New("GitHub refused the re-run")

// startRun carries out a RUN ruling.
func (g *Governor) startRun(ctx context.Context, b *Bead, d *Decision) error {
	p := plumbing{RunSpec: *d.Run, Since: time.Now().Unix(), RunID: d.waitRun}
	if isPaC(p.Workflow, g.cfg.PaC().Prefix) {
		return g.startPaC(ctx, b, d, p)
	}
	if p.Rerun {
		run, err := g.forge.LatestRun(ctx, b.Repo, p.Workflow, p.Ref)
		if err != nil {
			return err
		}
		if run == nil || run.Status != "completed" {
			return fmt.Errorf("rerun %s: no finished run on %s to re-run", p.Workflow, p.Ref)
		}
		if err := g.forge.Rerun(ctx, d.RunID, b.Repo, run.ID); err != nil {
			var he *HTTPError
			if errors.As(err, &he) && he.Status == 403 && strings.Contains(he.Body, "cannot be retried") {
				// GitHub will not re-run this run (too old, archived): a fact
				// for the next ruling, not a failed ruling.
				return fmt.Errorf("%w: re-run of %s was refused by GitHub: %s", errRerunRefused, p.Workflow, he.Body)
			}
			return fmt.Errorf("rerun %s: %w", p.Workflow, err)
		}
		p.RunID, p.Attempt = run.ID, run.RunAttempt+1
	}
	if p.Dispatch && runSpecKey(p.RunSpec) != b.RunsLastSpec { // the same RUN twice in a row asks for a new run
		run, head, err := g.forge.ReusableRun(ctx, b.Repo, p.RunSpec)
		if err != nil {
			log.Printf("%s: RUN %s: no look for a run to reuse: %v", b.ID, p.Workflow, err)
		} else if run != nil {
			p.RunID, p.Reused = run.ID, reusedNote(run, p.Ref, head)
			log.Printf("%s: RUN %s: reuse run %d (%s)", b.ID, p.Workflow, run.ID, run.Status)
		}
	}
	if p.Dispatch && p.RunID == 0 {
		if err := g.forge.Dispatch(ctx, d.RunID, b.Repo, p.RunSpec); err != nil {
			return fmt.Errorf("dispatch %s: %w", p.Workflow, err)
		}
	}
	j, _ := json.Marshal(p)
	b.Plumb, b.DecideWhy, b.Stage, b.BackoffUntil = string(j), "", StNeedsHuman, time.Now().Add(time.Minute).Unix()
	b.LastError = "waiting for a run of " + p.Workflow
	log.Printf("%s: RUN %s on %s (dispatch %v)", b.ID, p.Workflow, p.Ref, p.Dispatch)
	return nil
}

// startPaC re-runs a Pipelines-as-Code check with a /retest comment on the PR.
func (g *Governor) startPaC(ctx context.Context, b *Bead, d *Decision, p plumbing) error {
	pr, err := g.forge.GetPR(ctx, b.Repo, b.PR)
	if err != nil {
		return err
	}
	p.PaC, p.SHA, p.Ref = true, pr.Head.SHA, pr.Head.Ref
	runs, err := g.forge.CheckRuns(ctx, b.Repo, p.SHA)
	if err != nil {
		return err
	}
	for _, c := range runs {
		if isPaCCheck(c, p.Check, g.cfg.PaC()) && c.ID > p.MinID {
			p.MinID = c.ID
		}
	}
	cmd := "/retest"
	if p.Check != "" {
		cmd += " " + p.Check
	}
	if err := g.forge.Comment(ctx, d.RunID, b.Repo, b.PR, cmd); err != nil {
		return fmt.Errorf("%s: %w", cmd, err)
	}
	j, _ := json.Marshal(p)
	b.Plumb, b.DecideWhy, b.Stage, b.BackoffUntil = string(j), "", StNeedsHuman, time.Now().Add(time.Minute).Unix()
	b.LastError = "waiting for the re-run of " + p.Workflow
	log.Printf("%s: RUN %s: posted %q on #%d", b.ID, p.Workflow, cmd, b.PR)
	return nil
}

// followPaC is the result of the re-run once its checks finish ("" while it
// is still going).
func (g *Governor) followPaC(ctx context.Context, b *Bead, p plumbing) (string, bool) {
	runs, err := g.forge.CheckRuns(ctx, b.Repo, p.SHA)
	if err != nil {
		return "", false
	}
	age := time.Since(time.Unix(p.Since, 0))
	var mine []CheckRun
	for _, c := range latestRuns(runs) {
		if isPaCCheck(c, p.Check, g.cfg.PaC()) && c.ID > p.MinID {
			mine = append(mine, c)
		}
	}
	if len(mine) == 0 {
		if age > plumbStart {
			return fmt.Sprintf("the /retest of %s started no check within %s.", p.Workflow, plumbStart), true
		}
		return "", false
	}
	var s strings.Builder
	done := true
	failed := false
	for _, c := range mine {
		if c.Status != "completed" {
			done = false
		}
		if c.Status == "completed" && runConclusionFailed(c.Conclusion) {
			failed = true
		}
		fmt.Fprintf(&s, "\n- %s: %s %s", c.Name, c.Status, c.Conclusion)
		if c.Status == "completed" && c.Conclusion != "success" && c.Output.Summary != "" {
			fmt.Fprintf(&s, "\n```\n%s\n```", fence(trunc(c.Output.Summary, 2500)))
		}
	}
	if !done {
		if age <= plumbWait {
			return "", false
		}
		return fmt.Sprintf("the re-run of %s did not finish within %s.%s", p.Workflow, plumbWait, s.String()), true
	}
	return "the re-run of " + p.Workflow + " finished:" + s.String(), failed
}

// followRun watches a bead's RUN; once the run is over (or never came), the
// result goes back to the decider.
func (g *Governor) followRun(ctx context.Context, b *Bead, is *Issue, pr *PRState) (candidate, bool) {
	if time.Now().Unix() < b.BackoffUntil {
		return candidate{}, false
	}
	b.BackoffUntil = time.Now().Add(plumbPoll).Unix()
	var p plumbing
	if json.Unmarshal([]byte(b.Plumb), &p) != nil {
		b.Plumb = ""
		return candidate{}, false
	}
	age := time.Since(time.Unix(p.Since, 0))
	result := ""
	failed := false
	if p.PaC {
		if result, failed = g.followPaC(ctx, b, p); result == "" {
			return candidate{}, false
		}
		g.status(ctx, "", b, fmt.Sprintf("🐝 hive-lite: the `%s` re-run the decider asked for finished. The decider rules again with its result.", p.Workflow), "the decider rules again with its result.")
	} else if p.RunID == 0 {
		run, err := g.forge.FindRun(ctx, b.Repo, p)
		switch {
		case err != nil:
			return candidate{}, false
		case run != nil:
			p.RunID = run.ID
			j, _ := json.Marshal(p)
			b.Plumb = string(j)
		case p.Dispatch && age > plumbStart:
			result = fmt.Sprintf("the dispatch of %s on %s started no run within %s.", p.Workflow, p.Ref, plumbStart)
			failed = true
		case !p.Dispatch && age > plumbStart && g.onPRHead(ctx, b.Repo, p.Ref, pr):
			result = fmt.Sprintf("no run of %s is in progress on %s and none started within %s; a new one starts there only with a new push.", p.Workflow, p.Ref, plumbStart)
			failed = true
		case age > plumbWait:
			result = fmt.Sprintf("no run of %s on %s started within %s.", p.Workflow, p.Ref, plumbWait)
			failed = true
		default:
			return candidate{}, false
		}
	}
	if result == "" {
		run, err := g.forge.Run(ctx, b.Repo, p.RunID)
		if err != nil {
			return candidate{}, false
		}
		if run.Status != "completed" || run.RunAttempt < p.Attempt {
			if age <= plumbWait {
				return candidate{}, false
			}
			result = fmt.Sprintf("run %d (%s) of %s did not finish within %s.", run.ID, run.HTMLURL, p.Workflow, plumbWait)
			failed = true
		} else {
			result = g.forge.RunReport(ctx, b.Repo, run)
			failed = runConclusionFailed(run.Conclusion)
			g.status(ctx, "", b, fmt.Sprintf("🐝 hive-lite: the `%s` run the decider asked for finished: **%s** (%s). The decider rules again with its result.", p.Workflow, run.Conclusion, run.HTMLURL), "the decider rules again with its result.")
		}
	}
	if p.Reused != "" {
		result = p.Reused + " " + result
	}
	why := fmt.Sprintf("the %s run you asked for (RUN on %s): %s", p.Workflow, p.Ref, result)
	log.Printf("%s: RUN %s done: %s", b.ID, p.Workflow, firstLine(result))
	b.Plumb, b.BackoffUntil = "", 0
	specKey := runSpecKey(p.RunSpec)
	repeatedSpec := specKey != "" && specKey == b.RunsLastSpec
	if !failed && !repeatedSpec {
		b.RunsUsed = 0
	}
	b.RunsLastSpec = specKey
	if b.Decisions >= g.cfg.Governor.MaxDecisions {
		g.escalate(ctx, b, why)
		return candidate{}, false
	}
	b.Stage, b.DecideWhy, b.LastError = StNeedsHuman, why, ""
	return candidate{bead: b, issue: is, pr: pr, role: "decider"}, true
}

// onPRHead: a RUN's ref is the default branch or the PR's head (checkRun), so
// it is the head when it is not the default branch. When that lookup fails the
// PR's own refs tell; with no PR either, followRun's next poll asks again.
func (g *Governor) onPRHead(ctx context.Context, repo, ref string, pr *PRState) bool {
	if base, err := g.forge.DefaultBranch(ctx, repo); err == nil && base != "" {
		return ref != base
	}
	return pr != nil && ref == pr.Head.Ref && ref != pr.Base.Ref
}

// zipTexts is the text files in a zip, by name (binary files skipped).
func zipTexts(b []byte) map[string]string {
	out := map[string]string{}
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		return out
	}
	for _, f := range zr.File {
		if f.FileInfo().IsDir() || f.UncompressedSize64 > 1<<20 {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			continue
		}
		data, _ := io.ReadAll(io.LimitReader(rc, 1<<20))
		rc.Close()
		if utf8.Valid(data) && !bytes.ContainsRune(data, 0) {
			out[f.Name] = string(data)
		}
	}
	return out
}

func firstLine(s string) string {
	l, _, _ := strings.Cut(s, "\n")
	return l
}

var runURLRE = regexp.MustCompile(`/actions/runs/(\d+)`)

// CancelledOnly returns the runs behind failed checks when every one of them
// failed only through cancelled jobs: the run has a cancelled job, and either
// no job concluded failure/timed_out or a single aggregate job concluded
// failure because its matrix leg ("<name> (...)") was cancelled. Any other
// failure, or a check with no run, returns nil: that is a real failure and
// goes to a fix round.
func (f *Forge) CancelledOnly(ctx context.Context, repo string, failed []CheckRun) []int64 {
	var ids []int64
	seen := map[int64]bool{}
	for _, c := range failed {
		m := runURLRE.FindStringSubmatch(c.DetailsURL)
		if m == nil {
			return nil
		}
		id, _ := strconv.ParseInt(m[1], 10, 64)
		if seen[id] {
			continue
		}
		seen[id] = true
		jobs, ok := f.runJobs(ctx, repo, id)
		if !ok || !runCancelledOnly(jobs) {
			return nil
		}
		ids = append(ids, id)
	}
	return ids
}

type runJob struct {
	Name       string `json:"name"`
	Conclusion string `json:"conclusion"`
}

func (f *Forge) runJobs(ctx context.Context, repo string, id int64) ([]runJob, bool) {
	var all []runJob
	for page := 1; page <= maxCheckPages; page++ {
		var pg struct {
			Total int      `json:"total_count"`
			Jobs  []runJob `json:"jobs"`
		}
		if f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/actions/runs/%d/jobs?per_page=100&page=%d", repo, id, page), nil, &pg) != nil {
			return nil, false
		}
		all = append(all, pg.Jobs...)
		if len(pg.Jobs) < 100 || (pg.Total > 0 && len(all) >= pg.Total) {
			return all, true
		}
	}
	// cannot see all jobs: never assume cancelled-only
	return nil, false
}

func runCancelledOnly(jobs []runJob) bool {
	var cancelled []string
	var red []runJob
	for _, j := range jobs {
		switch j.Conclusion {
		case "cancelled":
			cancelled = append(cancelled, j.Name)
		case "failure", "timed_out":
			red = append(red, j)
		}
	}
	if len(cancelled) == 0 {
		return false
	}
	if len(red) == 0 {
		return true
	}
	// An aggregate job failing only for a cancelled leg has a single failure
	// job whose name prefixes the cancelled matrix leg ("<name> (<leg>)").
	// A non-aggregate fail-fast workflow (e.g. "test (gnome)" failed and
	// "test (niri)" was cancelled) or a timed_out job never matches.
	if len(red) > 1 || red[0].Conclusion != "failure" || red[0].Name == "" {
		return false
	}
	prefix := red[0].Name + " ("
	for _, name := range cancelled {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// maxInfraRetests bounds the /retest comments hive-lite posts for one head
// whose PaC check never ran.
const maxInfraRetests = 2

var (
	// evidence that a step of some task started: a step container, a log
	// snippet or an exit code.
	pacStepRE = regexp.MustCompile(`(?i)\bstep-[\w-]+|failure snippet|exit code|exited with|\blog tail\b|\bstep started\b`)
)

// pacNeverRan: a failed PaC check has explicit evidence of cluster termination
// and no evidence that a step started. It tested nothing: infrastructure.
func pacNeverRan(c CheckRun, pac pacConf) bool {
	if c.Status != "completed" || (c.Conclusion != "failure" && c.Conclusion != "timed_out" && c.Conclusion != "cancelled") {
		return false
	}
	if !isPaCCheck(c, "", pac) {
		return false
	}
	text := c.Output.Title + "\n" + c.Output.Summary + "\n" + c.Output.Text
	if !pacInfraRE.MatchString(text) || pacStepRE.MatchString(text) {
		return false
	}
	return true
}

// neverRan: every failed check is one that never ran.
func neverRan(failed []CheckRun, pac pacConf) bool {
	for _, c := range failed {
		if !pacNeverRan(c, pac) {
			return false
		}
	}
	return len(failed) > 0
}

const neverRanNote = "it timed out or was cancelled before any step started, so it never ran: infrastructure, not a test failure"

// infraMark records n /retest comments on a head; id is the newest failed
// check seen then and at the time they were posted.
func infraMark(sha string, n int, id int64) string {
	return fmt.Sprintf("pacretest:%d:%d:%d@%s", n, id, time.Now().Unix(), sha)
}

func parseInfraMark(mark, sha string) (n int, id, at int64, ok bool) {
	rest, found := strings.CutSuffix(mark, "@"+sha)
	if !found {
		return
	}
	k, err := fmt.Sscanf(rest, "pacretest:%d:%d:%d", &n, &id, &at)
	return n, id, at, err == nil && k == 3
}

// retestInfra handles failed checks that never ran: it re-runs each pipeline
// with /retest, spending no RUN and no fix round, at most maxInfraRetests
// times per head. It reports whether it acted (or is waiting for the re-run).
// Past the bound it returns a reason to report the checks as infrastructure.
func (g *Governor) retestInfra(ctx context.Context, b *Bead, pr *PRState, failed []CheckRun) (acted bool, exhausted string) {
	var newest int64
	for _, c := range failed {
		newest = max(newest, c.ID)
	}
	n, id, at, ok := parseInfraMark(b.CIHandledSHA, pr.Head.SHA)
	if ok && newest <= id && time.Since(time.Unix(at, 0)) < plumbStart {
		return true, "" // the /retest has not produced a new check yet
	}
	if !ok {
		n = 0
	}
	if n >= maxInfraRetests {
		var names []string
		for _, c := range failed {
			names = append(names, c.Name)
		}
		return false, fmt.Sprintf("CI infrastructure: %s %s; hive-lite re-ran it %d times with /retest and it still never ran", strings.Join(names, ", "), neverRanNote, n)
	}
	var names []string
	for _, c := range failed {
		name, ok := strings.CutPrefix(c.Name, g.cfg.PaC().Prefix)
		if !ok || name == "" {
			return false, fmt.Sprintf("CI infrastructure: cannot identify the PaC pipeline for %s; %s", c.Name, neverRanNote)
		}
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	for _, name := range names {
		if err := g.forge.Comment(ctx, "", b.Repo, b.PR, "/retest "+name); err != nil {
			// transient: wait and try again on a later tick, not a fix round
			// for a check that never ran
			log.Printf("%s: /retest %s: %v", b.ID, name, err)
			return true, ""
		}
	}
	b.CIHandledSHA = infraMark(pr.Head.SHA, n+1, newest)
	log.Printf("%s: PR #%d: PaC check never ran: /retest %d of %d", b.ID, pr.Number, n+1, maxInfraRetests)
	return true, ""
}
