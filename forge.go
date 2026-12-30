package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	edited  map[string]editedSeen // keyed repo#issue, under reqMu

	queue queueState

	registry string

	pacLogged sync.Map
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
	return f.audited(ctx, runID, method, path, repo, in, out)
}

// audited writes in any mode. Only write, after its check, and Dequeue call it.
func (f *Forge) audited(ctx context.Context, runID, method, path, repo string, in, out any) error {
	err := f.gh.Do(context.WithValue(ctx, repoKey{}, repo), method, path, in, out)
	reason := "ok"
	if err != nil {
		reason = err.Error()
		if strings.Contains(path, "/security-advisories") {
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
	for _, name := range names {
		is, err := allPages[Issue](ctx, f.gh, fmt.Sprintf("/repos/%s/issues?state=open&labels=%s", repo, url.QueryEscape(name)))
		if err != nil {
			return nil, err
		}
		for _, i := range is {
			if i.PullRequest == nil && !seen[i.Number] {
				seen[i.Number] = true
				out = append(out, i)
			}
		}
	}
	return f.asAdmitted(ctx, repo, out), nil
}

func (f *Forge) OpenPRs(ctx context.Context, repo string) (map[int]*PRState, map[int]*PRState, error) {
	prs, err := allPages[PRState](ctx, f.gh, fmt.Sprintf("/repos/%s/pulls?state=open", repo))
	if err != nil {
		return nil, nil, err
	}
	out, all := map[int]*PRState{}, map[int]*PRState{}
	for i := range prs {
		p := &prs[i]
		if isBatchPR(repo, p) {
			continue // hive-lite's own test branch: no agent and no sweep touches it
		}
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

type prFile struct {
	Filename string `json:"filename"`
	Previous string `json:"previous_filename"` // of a renamed file
}

func (f *Forge) PRFiles(ctx context.Context, repo string, n int) ([]string, error) {
	fs, err := f.prFiles(ctx, repo, n)
	var out []string
	for _, x := range fs {
		out = append(out, x.Filename)
	}
	return out, err
}

// prPaths is every path that the PR touches, also a renamed file's old one, and how many
// files GitHub listed.
func (f *Forge) prPaths(ctx context.Context, repo string, n int) (paths []string, files int, err error) {
	fs, err := f.prFiles(ctx, repo, n)
	for _, x := range fs {
		paths = append(paths, x.Filename)
		if x.Previous != "" {
			paths = append(paths, x.Previous)
		}
	}
	return paths, len(fs), err
}

func (f *Forge) prFiles(ctx context.Context, repo string, n int) ([]prFile, error) {
	var out []prFile
	for page := 1; page <= 3; page++ {
		var fs []prFile
		if err := f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/pulls/%d/files?per_page=100&page=%d", repo, n, page), nil, &fs); err != nil {
			return nil, err
		}
		out = append(out, fs...)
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

func (f *Forge) orDefault(ctx context.Context, repo, branch string) (string, error) {
	if branch != "" {
		return branch, nil
	}
	return f.DefaultBranch(ctx, repo)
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

func (f *Forge) UpdatePR(ctx context.Context, runID, repo string, old *PRState, title, body string) error {
	set := map[string]string{}
	if title != old.Title {
		set["title"] = title
	}
	if body != old.Body {
		set["body"] = body
	}
	return f.write(ctx, runID, "PATCH", fmt.Sprintf("/repos/%s/pulls/%d", repo, old.Number), repo, set, nil)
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

type bodyEdits struct {
	Total int
	At    []time.Time
}

func (f *Forge) BodyEdits(ctx context.Context, repo string, pr int) (bodyEdits, error) {
	owner, name, _ := strings.Cut(repo, "/")
	var out struct {
		Data struct {
			Repository struct {
				PullRequest *struct {
					UserContentEdits *struct {
						TotalCount int `json:"totalCount"`
						Nodes      []struct {
							EditedAt time.Time `json:"editedAt"`
						} `json:"nodes"`
					} `json:"userContentEdits"`
				} `json:"pullRequest"`
			} `json:"repository"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	q := `query($owner: String!, $name: String!, $number: Int!) { repository(owner: $owner, name: $name) { pullRequest(number: $number) { userContentEdits(first: 100) { totalCount nodes { editedAt } } } } }`
	if err := f.gh.Do(ctx, "POST", "/graphql", map[string]any{"query": q, "variables": map[string]any{"owner": owner, "name": name, "number": pr}}, &out); err != nil {
		return bodyEdits{}, err
	}
	if len(out.Errors) > 0 {
		return bodyEdits{}, errors.New(out.Errors[0].Message)
	}
	p := out.Data.Repository.PullRequest
	if p == nil {
		return bodyEdits{}, fmt.Errorf("no PR #%d in %s", pr, repo)
	}
	var e bodyEdits
	if u := p.UserContentEdits; u != nil {
		e.Total = u.TotalCount
		for _, n := range u.Nodes {
			e.At = append(e.At, n.EditedAt)
		}
	}
	return e, nil
}

var errConflict = errors.New("the PR has merge conflicts with its base")

// queueRefusal is why GitHub did not take a PR into the merge queue.
type queueRefusal string

func (e queueRefusal) Error() string { return "merge queue: " + string(e) }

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
		return queueRefusal(out.Errors[0].Message)
	}
	return errQueued
}

// Dequeue takes the PR out of the repo's merge queue. Advisory mode allows it, as it only stops a merge: a PR
// without its E2E proof must not merge there either.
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
	if err := f.audited(ctx, "", "POST", "/graphql", repo, map[string]any{"query": q, "variables": map[string]string{"id": p.NodeID}}, &out); err != nil {
		return fmt.Errorf("merge queue: %w", err)
	}
	if len(out.Errors) > 0 {
		return fmt.Errorf("merge queue: %s", out.Errors[0].Message)
	}
	return nil
}

func hasHold(cfg *Config, ls []Label) bool { return hasLabel(ls, cfg.Labels.Hold) }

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

// AllIssues lists a repo's issues, open and closed, without its pull requests.
func (f *Forge) AllIssues(ctx context.Context, repo string) ([]Issue, error) {
	all, err := allPages[Issue](ctx, f.gh, "/repos/"+repo+"/issues?state=all&sort=created&direction=desc")
	return slices.DeleteFunc(all, func(i Issue) bool { return i.PullRequest != nil }), err
}

func allPages[T any](ctx context.Context, gh *GH, path string) ([]T, error) {
	var all []T
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	for page := 1; ; page++ {
		var pg []T
		if err := gh.Do(ctx, "GET", fmt.Sprintf("%s%sper_page=100&page=%d", path, sep, page), nil, &pg); err != nil {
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

// BaseChanges lists the files that the base changed since the head branched off
// it. GitHub gives at most 300 files: complete is false when there may be more.
// mergeBase is the base commit that the head was built on.
func (f *Forge) BaseChanges(ctx context.Context, repo, base, head string) (files []string, mergeBase string, complete bool, err error) {
	var c struct {
		MergeBase struct {
			SHA string `json:"sha"`
		} `json:"merge_base_commit"`
		Files []struct {
			Filename string `json:"filename"`
			Previous string `json:"previous_filename"`
		} `json:"files"`
	}
	if err := f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/compare/%s...%s", repo, url.PathEscape(head), url.PathEscape(base)), nil, &c); err != nil {
		return nil, "", false, err
	}
	for _, x := range c.Files {
		files = append(files, x.Filename)
		if x.Previous != "" {
			files = append(files, x.Previous)
		}
	}
	return files, c.MergeBase.SHA, len(c.Files) < 300, nil
}
