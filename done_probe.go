package main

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
	probeUpstreamIssue   = "upstream_issue"
	probeUpstreamPR      = "upstream_pr"

	probeEvery   = time.Hour
	probeTimeout = 20 * time.Second

	rerunWindow = 31 * 24 * time.Hour

	doneProbeWhy    = "hive-lite's own check says that the escalated step is done"
	spentProbesMark = "done-probes-spent"
)

const flatparkRepo = "flatpark/flatpark"

var flatparkAppRE = regexp.MustCompile(`^org\.tunaos(?:\.[A-Za-z0-9_-]+)+$`)

// githubRepoRE is any owner/name: an upstream repo is in no roster.
var githubRepoRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_.-]+$`)

type DoneProbe struct {
	Kind     string `json:"kind"`
	Repo     string `json:"repo,omitempty"`
	Number   int    `json:"number,omitempty"`
	Workflow string `json:"workflow,omitempty"`
	Image    string `json:"image,omitempty"`
	App      string `json:"app,omitempty"`
	Phrase   string `json:"phrase,omitempty"`
}

type pendingProbe struct {
	DoneProbe
	Who     string `json:"who"`
	Since   int64  `json:"since"`
	Checked int64  `json:"checked"`
}

var ghcrImageRE = regexp.MustCompile(`^ghcr\.io/([a-z0-9]+(?:-[a-z0-9]+)*)/([a-z0-9]+(?:(?:\.|_|__|-+)[a-z0-9]+)*(?:/[a-z0-9]+(?:(?:\.|_|__|-+)[a-z0-9]+)*)*)(?::([A-Za-z0-9_][A-Za-z0-9_.-]{0,127})|@(sha256:[0-9a-f]{64}))$`)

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
	case probeUpstreamIssue:
		return fmt.Sprintf("the maintainer has opened an issue in `%s`, after this escalation, with \"%s\" in its title", p.Repo, inertText(p.Phrase))
	case probeUpstreamPR:
		return fmt.Sprintf("the maintainer has opened a pull request in `%s`, after this escalation, with \"%s\" in its title", p.Repo, inertText(p.Phrase))
	}
	return "unknown probe"
}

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
	case probeUpstreamIssue, probeUpstreamPR:
		_, name, _ := strings.Cut(p.Repo, "/")
		if !githubRepoRE.MatchString(p.Repo) || name == "." || name == ".." {
			return fmt.Sprintf("repo %q is not a GitHub owner/name", p.Repo)
		}
		clean.Repo, clean.Phrase = p.Repo, strings.Join(strings.Fields(p.Phrase), " ")
		if clean.Phrase == "" {
			return p.Kind + ` needs a "phrase"`
		}
	default:
		return fmt.Sprintf("unknown kind %q", p.Kind)
	}
	*p = clean
	return ""
}

func (f *Forge) runProbe(ctx context.Context, p pendingProbe) (done bool, detail string, err error) {
	if why := checkDoneProbe(f.cfg, &p.DoneProbe); why != "" {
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
	case probeUpstreamIssue, probeUpstreamPR:
		return f.upstreamPost(ctx, p)
	default:
		code, err := f.anonymousManifest(ctx, p.Image)
		if err != nil {
			return false, "", err
		}
		return (code == http.StatusOK) == (p.Kind == probeManifestPresent), fmt.Sprintf("the registry answered HTTP %d", code), nil
	}
}

func (f *Forge) latestRunSince(ctx context.Context, repo, workflow string, since time.Time) (*WorkflowRun, error) {
	base, err := f.DefaultBranch(ctx, repo)
	if err != nil {
		return nil, err
	}
	q := fmt.Sprintf("/repos/%s/actions/workflows/%s/runs?per_page=100&branch=%s&created=%s", repo, url.PathEscape(workflow),
		url.QueryEscape(base), url.QueryEscape(">="+since.Add(-rerunWindow).UTC().Format(time.RFC3339)))
	var last *WorkflowRun
	for page := 1; page <= 10; page++ {
		var r struct {
			Runs []WorkflowRun `json:"workflow_runs"`
		}
		if err := f.gh.Do(ctx, "GET", fmt.Sprintf("%s&page=%d", q, page), nil, &r); err != nil {
			return nil, err
		}
		for i := range r.Runs {
			run := &r.Runs[i]
			if strings.HasPrefix(run.Event, "pull_request") {
				continue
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

// upstreamPost looks for the post, an issue or a pull request as p.Kind says, in
// another project's repo. It reads public repos only, though the token may see
// more.
func (f *Forge) upstreamPost(ctx context.Context, p pendingProbe) (bool, string, error) {
	author := f.cfg.Governor.Maintainer
	if author == "" {
		return false, "", fmt.Errorf("governor.maintainer is not set, so nobody's post counts")
	}
	var repo struct {
		Private *bool `json:"private"`
	}
	if err := f.gh.Do(ctx, "GET", "/repos/"+p.Repo, nil, &repo); err != nil {
		return false, "", err
	}
	if repo.Private == nil || *repo.Private {
		return false, "", fmt.Errorf("%s is not public", p.Repo)
	}
	since := time.Unix(p.Since, 0)
	q := url.Values{"state": {"all"}, "creator": {author}, "since": {since.UTC().Format(time.RFC3339)}, "per_page": {"100"}}
	for page := 1; page <= 10; page++ {
		q.Set("page", fmt.Sprint(page))
		var issues []Issue
		if err := f.gh.Do(ctx, "GET", "/repos/"+p.Repo+"/issues?"+q.Encode(), nil, &issues); err != nil {
			return false, "", err
		}
		for _, is := range issues {
			at, err := time.Parse(time.RFC3339, is.CreatedAt)
			if err == nil && at.After(since) && (is.PullRequest != nil) == (p.Kind == probeUpstreamPR) && strings.EqualFold(is.User.Login, author) &&
				strings.Contains(strings.ToLower(is.Title), strings.ToLower(p.Phrase)) {
				return true, "posted: " + is.HTMLURL, nil
			}
		}
		if len(issues) < 100 {
			break
		}
	}
	if p.Kind == probeUpstreamPR {
		return false, "no such pull request", nil
	}
	return false, "no such issue", nil
}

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

func (p DoneProbe) key() string {
	k := fmt.Sprintf("%s:%s#%d:%s:%s:%s", p.Kind, strings.ToLower(p.Repo), p.Number, p.Workflow, p.Image, p.App)
	if p.Phrase != "" {
		k += ":" + url.QueryEscape(strings.ToLower(p.Phrase)) // spent keys are split at spaces
	}
	return k
}

func (g *Governor) setProbe(b *Bead, p *DoneProbe, who string) {
	old := b.DoneProbe
	b.DoneProbe = ""
	if p == nil {
		return
	}
	why := checkDoneProbe(g.cfg, p)
	if why == "" && slices.Contains(g.spentProbes(b), p.key()) {
		why = "it passed on this item before"
	}
	if why == "" && (p.Kind == probeUpstreamIssue || p.Kind == probeUpstreamPR) && g.cfg.Governor.Maintainer == "" {
		why = "governor.maintainer is not set, so nobody's post counts"
	}
	if why != "" {
		log.Printf("%s: done_probe dropped: %s", b.ID, why)
		return
	}
	now := time.Now().Unix()
	next := pendingProbe{DoneProbe: *p, Who: who, Since: now, Checked: now}
	var was pendingProbe
	if b.Escalated && json.Unmarshal([]byte(old), &was) == nil && was.DoneProbe == *p {
		next = was
	}
	j, _ := json.Marshal(next)
	b.DoneProbe = string(j)
}

// upstreamProbe: the stored probe waits for a post on another project.
func upstreamProbe(stored string) bool {
	var p pendingProbe
	return json.Unmarshal([]byte(stored), &p) == nil && (p.Kind == probeUpstreamIssue || p.Kind == probeUpstreamPR)
}

func probeNote(b *Bead) string {
	var p pendingProbe
	if b.DoneProbe == "" || json.Unmarshal([]byte(b.DoneProbe), &p) != nil {
		return ""
	}
	return fmt.Sprintf("hive-lite checks about hourly whether %s. Once that holds, the item leaves this queue by itself and the decider rules again.", p.DoneProbe)
}

func (g *Governor) addMissedLabel(ctx context.Context, b *Bead) bool {
	var p pendingProbe
	if b.Stage != StNeedsHuman || b.Escalated || b.DecideWhy != "" || !strings.HasPrefix(b.LastError, deciderEscalated) ||
		b.DoneProbe == "" || json.Unmarshal([]byte(b.DoneProbe), &p) != nil || g.cfg.mode() == "advisory" {
		return false
	}
	label := g.cfg.Labels.NeedsHuman
	if p.Who == whoOperator {
		label = g.cfg.Labels.Operator
	}
	if err := g.forge.AddLabel(ctx, "", b.Repo, b.Issue, label); err != nil {
		log.Printf("%s: add the park label: %v", b.ID, err)
		return true
	}
	b.Escalated = true
	return true
}

func (g *Governor) fixProbeComment(ctx context.Context, b *Bead, is *Issue) {
	m := g.store.CommentMark(b.Repo, b.Issue, escalationMarker)
	who, why, _ := strings.Cut(m.Key, "\x00")
	_, named, _ := strings.Cut(why, "\x00")
	label := g.cfg.Labels.NeedsHuman
	if who == whoOperator {
		label = g.cfg.Labels.Operator
	}
	if m.ID == 0 || named == probeNote(b) || b.DecideWhy != "" || b.LastError == parkedByLabel ||
		!hasLabel(is.Labels, label) || time.Since(time.Unix(m.At, 0)) < probeEvery {
		return
	}
	mw := &mergeWait{}
	if b.MergeWait != "" && json.Unmarshal([]byte(b.MergeWait), mw) == nil && mw.Note != "" {
		if !g.writeMergeWait(ctx, b, mw.Why, mw.Note) {
			m.At = time.Now().Unix()
			g.store.SetCommentMark(b.Repo, b.Issue, escalationMarker, m)
		}
		return
	}
	upkeep := b.MergeWait
	g.escalateWith(ctx, b, who, b.LastError, nil, false)
	b.MergeWait = upkeep
}

func (g *Governor) probeReleased(ctx context.Context, b *Bead, is *Issue, pr *PRState) string {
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
	if g.handOverFindings(ctx, b, pr) {
		return ""
	}
	note, err := g.mergedNote(ctx, b, pr)
	if err != nil {
		log.Printf("%s: done_probe %s passed, but the item stays parked: %v", b.ID, p.Kind, err)
		return ""
	}
	if err := g.unlabel(ctx, "", b, is); err != nil {
		log.Printf("%s: done_probe %s passed, but the item stays parked: remove its label: %v", b.ID, p.Kind, err)
		return ""
	}
	b.DoneProbe = ""
	g.store.SetCommentMark(b.Repo, b.Issue, spentProbesMark,
		CommentMark{At: time.Now().Unix(), Key: strings.Join(append(g.spentProbes(b), p.key()), " ")})
	log.Printf("%s: done_probe %s passed: out of the queue", b.ID, p.Kind)
	return fmt.Sprintf("%s: %s (%s). Rule on what is left. The check covers that one step only, so verify the issue's done-when before CLOSE_ISSUE. This probe is spent: hive-lite does not run it again on this item. The escalation was:\n%s",
		doneProbeWhy, p.DoneProbe, detail, trunc(b.LastError, 3000)) + b.dropMergedPR(note)
}
