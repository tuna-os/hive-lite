package main

// done_probe: how hive-lite notices that a person's step is done. Many steps
// leave a result that can be checked (a merged PR, a green workflow, a package
// made private), but the item stayed queued until the person also said so
// (#307). An ESCALATE ruling may name one check from the fixed list below. The
// control plane runs it about hourly while the item is parked. A pass takes the
// item off the queue and asks the decider for a fresh ruling; it never closes
// anything itself. The model gives typed fields only, never a command or a URL,
// and they reach only managed repos, their owners' packages on ghcr.io, and
// the one allowlisted place outside them (flatparkRepo).

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	probePRMerged        = "pr_merged"
	probeIssueClosed     = "issue_closed"
	probeWorkflow        = "workflow_succeeded"
	probeManifestPresent = "manifest_present"
	probeManifestRefused = "manifest_refused"
	probeFlatparkPR      = "flatpark_pr"

	probeEvery   = time.Hour
	probeTimeout = 20 * time.Second // the governor's pass waits for a probe

	rerunWindow = 31 * 24 * time.Hour // GitHub re-runs a run for up to 30 days

	// doneProbeWhy starts the decider's reason when a probe passed.
	doneProbeWhy = "hive-lite's own check says that the escalated step is done"
	// spentProbesMark remembers which probes passed on an item, so that one
	// that is given again cannot release the item again.
	spentProbesMark = "done-probes-spent"
)

// The allowlist's one entry outside the managed repos: flatpark_pr reads PRs
// for our own apps in FlatPark's repository. An app lives in registry/<its id>/
// there. No other kind reaches that repository, and flatpark_pr no other app.
const flatparkRepo = "flatpark/flatpark"

var flatparkAppRE = regexp.MustCompile(`^org\.tunaos(?:\.[A-Za-z0-9_-]+)+$`)

// DoneProbe is the check an ESCALATE ruling asks for.
type DoneProbe struct {
	Kind     string `json:"kind"`
	Repo     string `json:"repo,omitempty"`     // pr_merged, issue_closed, workflow_succeeded
	Number   int    `json:"number,omitempty"`   // pr_merged, issue_closed
	Workflow string `json:"workflow,omitempty"` // workflow_succeeded: a file in .github/workflows
	Image    string `json:"image,omitempty"`    // manifest_*: ghcr.io/owner/name:tag or @sha256:digest
	App      string `json:"app,omitempty"`      // flatpark_pr: org.tunaos.<Name>
}

// pendingProbe is a bead's probe while the item is parked.
type pendingProbe struct {
	DoneProbe
	Since   int64 `json:"since"`   // the escalation: an earlier workflow run does not count
	Checked int64 `json:"checked"` // the last check (at first, the escalation)
}

// ghcrImageRE: owner, name, and a tag or a digest. A tag is required: a
// missing "latest" answers 404, which would read as "refused".
var ghcrImageRE = regexp.MustCompile(`^ghcr\.io/([a-z0-9]+(?:-[a-z0-9]+)*)/([a-z0-9]+(?:(?:\.|_|__|-+)[a-z0-9]+)*(?:/[a-z0-9]+(?:(?:\.|_|__|-+)[a-z0-9]+)*)*)(?::([A-Za-z0-9_][A-Za-z0-9_.-]{0,127})|@(sha256:[0-9a-f]{64}))$`)

// String says what must hold, for the escalation comment and the decider. The
// code marks keep GitHub from linking the target back to this issue.
func (p DoneProbe) String() string {
	switch p.Kind {
	case probePRMerged:
		return fmt.Sprintf("PR `%s#%d` is merged", p.Repo, p.Number)
	case probeIssueClosed:
		return fmt.Sprintf("issue `%s#%d` is closed", p.Repo, p.Number)
	case probeWorkflow:
		return fmt.Sprintf("the latest run of `%s` on the default branch of `%s`, started after this escalation, succeeded", p.Workflow, p.Repo)
	case probeManifestPresent:
		return fmt.Sprintf("an anonymous pull of `%s` works", p.Image)
	case probeManifestRefused:
		return fmt.Sprintf("an anonymous pull of `%s` is refused", p.Image)
	case probeFlatparkPR:
		return fmt.Sprintf("a PR for `%s` in `%s` is open or merged", p.App, flatparkRepo)
	}
	return "unknown probe"
}

// checkDoneProbe returns why hive-lite will not run the probe, or "". It
// brings the probe to its canonical form: only the fields its kind uses.
func checkDoneProbe(cfg *Config, p *DoneProbe) string {
	clean := DoneProbe{Kind: p.Kind}
	switch p.Kind {
	case probePRMerged, probeIssueClosed, probeWorkflow:
		repo, ok := cfg.managedRepo(p.Repo)
		if !ok {
			return fmt.Sprintf("repo %q is not in this spoke's or a peer spoke's roster", p.Repo)
		}
		clean.Repo = repo
		if p.Kind == probeWorkflow {
			if !workflowFileRE.MatchString(p.Workflow) {
				return fmt.Sprintf("workflow %q is not a file name in .github/workflows", p.Workflow)
			}
			clean.Workflow = p.Workflow
			break
		}
		if p.Number <= 0 {
			return p.Kind + ` needs a "number"`
		}
		clean.Number = p.Number
	case probeManifestPresent, probeManifestRefused:
		m := ghcrImageRE.FindStringSubmatch(p.Image)
		if m == nil {
			return fmt.Sprintf("image %q is not ghcr.io/<owner>/<name> with a tag or a digest", p.Image)
		}
		if !slices.ContainsFunc(cfg.allManagedRepos(), func(repo string) bool {
			owner, _, _ := strings.Cut(strings.TrimSpace(repo), "/")
			return strings.EqualFold(owner, m[1])
		}) {
			return fmt.Sprintf("image %q belongs to no owner of a managed repo", p.Image)
		}
		clean.Image = p.Image
	case probeFlatparkPR:
		if !flatparkAppRE.MatchString(p.App) {
			return fmt.Sprintf("app %q is not org.tunaos.<Name>", p.App)
		}
		clean.App = p.App
	default:
		return fmt.Sprintf("unknown kind %q", p.Kind)
	}
	*p = clean
	return ""
}

// runProbe reports whether the probe's condition holds, and what it saw. An
// error means that it cannot tell, which counts as not done.
func (f *Forge) runProbe(ctx context.Context, p pendingProbe) (done bool, detail string, err error) {
	if why := checkDoneProbe(f.cfg, &p.DoneProbe); why != "" { // the roster may have changed since the ruling
		return false, "", fmt.Errorf("refused: %s", why)
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	switch p.Kind {
	case probePRMerged:
		pr, err := f.GetPR(ctx, p.Repo, p.Number)
		if err != nil {
			return false, "", err
		}
		return pr.Merged, fmt.Sprintf("merged: %t", pr.Merged), nil
	case probeIssueClosed:
		is, err := f.GetIssue(ctx, p.Repo, p.Number)
		if err != nil {
			return false, "", err
		}
		if is.PullRequest != nil {
			return false, "", fmt.Errorf("%s#%d is a pull request", p.Repo, p.Number)
		}
		return is.State == "closed", "state: " + is.State, nil
	case probeWorkflow:
		run, err := f.latestRunSince(ctx, p.Repo, p.Workflow, time.Unix(p.Since, 0))
		if err != nil {
			return false, "", err
		}
		if run == nil {
			return false, "no run since the escalation", nil
		}
		return run.Status == "completed" && run.Conclusion == "success",
			strings.TrimSpace(fmt.Sprintf("%s %s %s", run.Status, run.Conclusion, run.HTMLURL)), nil
	case probeFlatparkPR:
		return f.flatparkPR(ctx, p.App)
	default: // the two manifest kinds
		code, err := f.anonymousManifest(ctx, p.Image)
		if err != nil {
			return false, "", err
		}
		return (code == http.StatusOK) == (p.Kind == probeManifestPresent), fmt.Sprintf("the registry answered HTTP %d", code), nil
	}
}

// latestRunSince is the run of the workflow on the default branch that started
// last, if it started after since, or nil. A re-run counts from its re-run, but
// GitHub lists it by its first start, so every run young enough to have been
// re-run after since is read.
func (f *Forge) latestRunSince(ctx context.Context, repo, workflow string, since time.Time) (*WorkflowRun, error) {
	base, err := f.DefaultBranch(ctx, repo)
	if err != nil {
		return nil, err
	}
	q := fmt.Sprintf("/repos/%s/actions/workflows/%s/runs?per_page=100&branch=%s&created=%s", repo, url.PathEscape(workflow),
		url.QueryEscape(base), url.QueryEscape(">="+since.Add(-rerunWindow).UTC().Format(time.RFC3339)))
	var last *WorkflowRun
	for page := 1; page <= 10; page++ { // GitHub serves at most 1000 runs of a filtered list
		var r struct {
			Runs []WorkflowRun `json:"workflow_runs"`
		}
		if err := f.gh.Do(ctx, "GET", fmt.Sprintf("%s&page=%d", q, page), nil, &r); err != nil {
			return nil, err
		}
		for i := range r.Runs {
			run := &r.Runs[i]
			if strings.HasPrefix(run.Event, "pull_request") {
				continue // a fork's branch may carry the default branch's name
			}
			at, err := time.Parse(time.RFC3339, cmp.Or(run.StartedAt, run.CreatedAt))
			if err != nil {
				return nil, fmt.Errorf("run %d: %w", run.ID, err)
			}
			if at.After(since) {
				last, since = run, at
			}
		}
		if len(r.Runs) < 100 {
			return last, nil
		}
	}
	return nil, fmt.Errorf("%s has too many runs to tell which started last", workflow)
}

// flatparkPR reports whether a PR for the app exists in FlatPark's repository:
// the app is on the default branch (a PR for it was merged), or an open PR that
// names the app changes its directory.
func (f *Forge) flatparkPR(ctx context.Context, app string) (bool, string, error) {
	dir := "registry/" + app
	err := f.gh.Do(ctx, "GET", "/repos/"+flatparkRepo+"/contents/"+dir, nil, nil)
	if err == nil {
		return true, "`" + dir + "` is on the default branch", nil
	}
	if !isNotFound(err) {
		return false, "", err
	}
	for page := 1; ; page++ {
		var prs []PRState
		if err := f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/pulls?state=open&per_page=100&page=%d", flatparkRepo, page), nil, &prs); err != nil {
			return false, "", err
		}
		for _, pr := range prs {
			if !strings.Contains(pr.Title+"\n"+pr.Body+"\n"+pr.Head.Ref, app) {
				continue
			}
			files, err := f.PRFiles(ctx, flatparkRepo, pr.Number)
			if err != nil {
				return false, "", err
			}
			if slices.ContainsFunc(files, func(name string) bool { return strings.HasPrefix(name, dir+"/") }) {
				return true, fmt.Sprintf("open: https://github.com/%s/pull/%d", flatparkRepo, pr.Number), nil
			}
		}
		if len(prs) < 100 {
			return false, "no PR for it", nil
		}
	}
}

// anonymousManifest asks the registry for an image's manifest without any
// credential. It returns 200, or the 401, 403 or 404 that refused it (ghcr.io
// refuses a private package at the token already); anything else is an error.
func (f *Forge) anonymousManifest(ctx context.Context, image string) (int, error) {
	m := ghcrImageRE.FindStringSubmatch(image)
	if m == nil {
		return 0, fmt.Errorf("not a ghcr.io image: %q", image)
	}
	name, ref := m[1]+"/"+m[2], m[3]+m[4]
	base := cmp.Or(f.registry, "https://ghcr.io")
	hc := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	do := func(method, u, token string) (int, []byte, error) {
		req, err := http.NewRequestWithContext(ctx, method, u, nil)
		if err != nil {
			return 0, nil, err
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Accept", "application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.docker.distribution.manifest.v2+json")
		}
		resp, err := hc.Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if err != nil {
			return 0, nil, err
		}
		switch resp.StatusCode {
		case http.StatusOK, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
			return resp.StatusCode, body, nil
		}
		return 0, nil, fmt.Errorf("registry: HTTP %d", resp.StatusCode)
	}
	code, body, err := do("GET", base+"/token?"+url.Values{"service": {"ghcr.io"}, "scope": {"repository:" + name + ":pull"}}.Encode(), "")
	if err != nil || code != http.StatusOK {
		return code, err
	}
	var tok struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(body, &tok); err != nil || tok.Token == "" {
		return 0, fmt.Errorf("registry: no anonymous token in the answer (%v)", err)
	}
	code, _, err = do("HEAD", base+"/v2/"+name+"/manifests/"+ref, tok.Token)
	return code, err
}

func (g *Governor) spentProbes(b *Bead) []string {
	return strings.Fields(g.store.CommentMark(b.Repo, b.Issue, spentProbesMark).Key)
}

// key names the probe without spaces, for the list of spent ones.
func (p DoneProbe) key() string {
	return fmt.Sprintf("%s:%s#%d:%s:%s:%s", p.Kind, strings.ToLower(p.Repo), p.Number, p.Workflow, p.Image, p.App)
}

// setProbe puts an ESCALATE ruling's probe on the bead. A probe that is refused
// or spent is dropped, not the ruling: the item still reaches its person, and
// waits.
func (g *Governor) setProbe(b *Bead, p *DoneProbe) {
	old := b.DoneProbe
	b.DoneProbe = ""
	if p == nil {
		return
	}
	why := checkDoneProbe(g.cfg, p)
	if why == "" && slices.Contains(g.spentProbes(b), p.key()) {
		why = "it passed on this item before"
	}
	if why != "" {
		log.Printf("%s: done_probe dropped: %s", b.ID, why)
		return
	}
	now := time.Now().Unix()
	next := pendingProbe{DoneProbe: *p, Since: now, Checked: now}
	var was pendingProbe
	if b.Escalated && json.Unmarshal([]byte(old), &was) == nil && was.DoneProbe == *p {
		next = was // the same escalation goes on: a run since it began still counts
	}
	j, _ := json.Marshal(next)
	b.DoneProbe = string(j)
}

// probeNote tells the person what hive-lite checks while the item is parked;
// "" without a probe.
func probeNote(b *Bead) string {
	var p pendingProbe
	if b.DoneProbe == "" || json.Unmarshal([]byte(b.DoneProbe), &p) != nil {
		return ""
	}
	return fmt.Sprintf("hive-lite checks about hourly whether %s. Once that holds, the item leaves this queue by itself and the decider rules again.", p.DoneProbe)
}

// probePassed runs a parked item's probe when it is due. On a pass it spends
// the probe and returns the reason for the decider's ruling, else "".
func (g *Governor) probePassed(ctx context.Context, b *Bead) string {
	if b.DoneProbe == "" || !g.deciderOn() {
		return ""
	}
	var p pendingProbe
	if err := json.Unmarshal([]byte(b.DoneProbe), &p); err != nil {
		log.Printf("%s: done_probe dropped: %v", b.ID, err)
		b.DoneProbe = ""
		return ""
	}
	if time.Since(time.Unix(p.Checked, 0)) < probeEvery {
		return ""
	}
	p.Checked = time.Now().Unix()
	j, _ := json.Marshal(p)
	b.DoneProbe = string(j)
	done, detail, err := g.forge.runProbe(ctx, p)
	if err != nil {
		log.Printf("%s: done_probe %s: not done: %v", b.ID, p.Kind, err)
		return ""
	}
	if !done {
		return ""
	}
	b.DoneProbe = ""
	g.store.SetCommentMark(b.Repo, b.Issue, spentProbesMark,
		CommentMark{At: time.Now().Unix(), Key: strings.Join(append(g.spentProbes(b), p.key()), " ")})
	log.Printf("%s: done_probe %s passed: out of the queue", b.ID, p.Kind)
	return fmt.Sprintf("%s: %s (%s). Rule on what is left. The check covers that one step only, so verify the issue's done-when before CLOSE_ISSUE. This probe is spent: hive-lite does not run it again on this item. The escalation was:\n%s",
		doneProbeWhy, p.DoneProbe, detail, trunc(b.LastError, 3000))
}
