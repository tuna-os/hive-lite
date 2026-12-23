package main

import (
	"archive/zip"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/BurntSushi/toml"
	"io"
	"io/fs"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hivecommons/hive/crux/api"
)

// ---- a fake forge: just enough GitHub REST, backed by maps ----

type fakePR struct {
	PRState
	reviews []Review
	files   []string // the paths it changes; nil: README.md
}

type fakeGH struct {
	mu                                         sync.Mutex
	issues                                     map[int]*Issue
	prs                                        map[int]*fakePR
	listPRs                                    []PRState
	comments                                   map[int][]Comment
	checks                                     map[string]string         // sha -> "success" | "failure" | "pending"
	checkRuns                                  map[string][]CheckRun     // sha -> explicitly supplied check runs
	statuses                                   map[string][]commitStatus // sha -> commit statuses
	required                                   []string                  // checks the default branch requires (a ruleset)
	rulesErr                                   bool                      // reading the rules fails
	force422, listPRsErr, patchPRErr, rerun403 bool                      // force422/listPRsErr/patchPRErr make the PR list / PATCH answer errors; rerun403 makes rerun-failed-jobs answer 403 "cannot be retried"
	next                                       int
	writes                                     []string                 // every non-GET, in order
	closed                                     map[int]string           // closed issues -> state_reason
	mq                                         bool                     // repo requires a merge queue
	ruleset                                    string                   // merges are refused with this ruleset message
	merges                                     int                      // merge attempts
	conflict                                   bool                     // merges are refused: the PR conflicts with its base
	archived                                   bool                     // creating an issue gets 403: the repo is archived
	issuesOff                                  bool                     // creating an issue gets 410: the repo has issues turned off
	baseMoved                                  int                      // the next merges are refused: "Base branch was modified"
	headMoved                                  int                      // the next merges are refused: 409 "Head branch was modified"
	queued                                     []string                 // node ids enqueued
	inQueue                                    map[int]bool             // PRs in the merge queue now
	queueErr                                   bool                     // asking whether a PR is in the merge queue fails
	timeline                                   map[int]string           // issue -> state of a PR that refers to it ("open" | "closed")
	events                                     map[int][]map[string]any // issue -> its timeline, served in pages; replaces timeline
	commitAt                                   map[string]time.Time     // sha -> committer date
	runs                                       []WorkflowRun            // Actions runs, newest first
	boards                                     []string                 // org project boards (ids)
	fullName                                   string                   // the repo's name on GitHub, if renamed
	prAuthor                                   map[int]string           // PR number -> author login (default the App)
	minted                                     []map[string]any         // scoped installation tokens asked for
	repos                                      map[string]*fakeGH
	jobs                                       map[int64][]map[string]any // a run's jobs, when a test sets them
	jobMade                                    map[int64]string           // job id -> created_at; a check run has no such field
	cancel409                                  bool                       // cancelling a run answers 409
	jobCode                                    int                        // reading one job answers this error status
	suites                                     map[int64]map[string]any   // check suite id -> check suite
	mergeRefuse                                string                     // if set, merges are refused over this required check
	commentID                                  int64                      // the last comment id handed out
	edits                                      int                        // comment edits (PATCH /issues/comments/{id})
	behind                                     int                        // commits the base has that a PR head lacks (compare)
	updateRefuse                               bool                       // update-branch answers 422: the merge conflicts
	updateFail                                 *HTTPError                 // update-branch answers this error instead
	updated                                    map[string]bool            // heads that are update-branch merge commits
	removeLabelFailures                        int                        // DELETE label requests that should fail
	addLabelFailures, editFailures             int                        // label additions / comment edits that should fail
	prErr                                      int                        // reading this PR answers 502
	repoErr, runsErr                           bool                       // reading the repository / a workflow's runs answers 403
	runErr                                     bool                       // reading one run answers 500
	noRuns                                     bool                       // a workflow's runs answer 404: GitHub has never run it
	dispatchCode                               int                        // a dispatch answers this error status, and starts no run
	checksErr                                  bool                       // reading a commit's check runs answers 502
	advisories                                 []map[string]any           // repository security advisories, oldest first
	advisoryListCode, advisoryPostCode         int                        // listing / creating an advisory answers this error status
	advisoryLost                               bool                       // creating an advisory works, but answers 502
	advisoryHidden                             bool                       // the token has no advisory permission: a public repository lists the published ones only
	tokenPerms                                 map[string]string          // what an installation token's answer says it grants; nil leaves it out
	dirs                                       map[string]bool            // directories on the default branch (contents)
	issueListCode                              int                        // listing issues of every state answers this error status
}

// linked serves one page of a list as GitHub does, with the next page's URL in
// the Link header.
func linked[T any](w http.ResponseWriter, r *http.Request, all []T) {
	q := r.URL.Query()
	at, _ := strconv.Atoi(q.Get("after"))
	end := min(at+100, len(all))
	if end < len(all) {
		q.Set("after", strconv.Itoa(end))
		w.Header().Set("Link", fmt.Sprintf(`<http://%s%s?%s>; rel="next", <http://%s%s>; rel="first"`, r.Host, r.URL.Path, q.Encode(), r.Host, r.URL.Path))
	}
	_ = json.NewEncoder(w).Encode(append([]T{}, all[at:end]...))
}

// paged is the page of a list that the query asks for; all of it, when the
// query names no page size.
func paged[T any](q url.Values, all []T) []T {
	per, _ := strconv.Atoi(q.Get("per_page"))
	if per < 1 {
		return all
	}
	page, _ := strconv.Atoi(q.Get("page"))
	page = max(page, 1)
	return all[min((page-1)*per, len(all)):min(page*per, len(all))]
}

func newFake() *fakeGH {
	return &fakeGH{issues: map[int]*Issue{}, prs: map[int]*fakePR{}, comments: map[int][]Comment{}, checks: map[string]string{}, closed: map[int]string{}, inQueue: map[int]bool{}, next: 100}
}

func (f *fakeGH) addRepo(repo string) *fakeGH {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.repos == nil {
		f.repos = map[string]*fakeGH{}
	}
	sub := newFake()
	sub.fullName = repo
	f.repos[strings.ToLower(repo)] = sub
	return sub
}

func (f *fakeGH) labels(n int) *[]Label {
	if is, ok := f.issues[n]; ok {
		return &is.Labels
	}
	return &f.prs[n].Labels
}

func (f *fakeGH) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	repo, p := "o/r", strings.TrimPrefix(r.URL.Path, "/repos/o/r")
	if rest, ok := strings.CutPrefix(r.URL.Path, "/repos/"); ok {
		parts := strings.SplitN(rest, "/", 3)
		if len(parts) >= 2 {
			repo = parts[0] + "/" + parts[1]
			p = ""
			if len(parts) == 3 {
				p = "/" + parts[2]
			}
			f.mu.Lock()
			sub := f.repos[strings.ToLower(repo)]
			f.mu.Unlock()
			if sub != nil {
				sub.servePath(w, r, repo, p)
				return
			}
			if !strings.EqualFold(repo, "o/r") {
				http.Error(w, `{"message":"Not Found"}`, 404)
				return
			}
		}
	}
	f.servePath(w, r, repo, p)
}

func (f *fakeGH) servePath(w http.ResponseWriter, r *http.Request, repo, p string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Method != "GET" && !strings.HasSuffix(p, "/access_tokens") { // a token changes nothing on the forge
		f.writes = append(f.writes, r.Method+" "+p)
	}
	seg := strings.Split(strings.Trim(p, "/"), "/")
	num := func(i int) int { n, _ := strconv.Atoi(seg[i]); return n }
	out := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	var in map[string]any
	_ = json.NewDecoder(r.Body).Decode(&in)
	switch {
	case r.URL.Path == "/user" && r.Method == "GET": // a GitHub token's own login: "Bearer gh-<login>"
		login, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer gh-")
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		out(map[string]string{"login": login})
	case r.URL.Path == "/app" && r.Method == "GET":
		out(map[string]string{"slug": "hive-lite"})
	case f.repoErr && p == "" || f.runsErr && strings.HasPrefix(p, "/actions/workflows/") && seg[len(seg)-1] == "runs":
		w.Header().Set("X-RateLimit-Remaining", "4000") // an error, not a rate limit
		http.Error(w, `{"message":"try again"}`, 403)
	case f.noRuns && strings.HasPrefix(p, "/actions/workflows/") && seg[len(seg)-1] == "runs":
		http.Error(w, `{"message":"Not Found"}`, 404)
	case p == "" && r.Method == "GET":
		out(map[string]any{"default_branch": "main", "full_name": cmp.Or(f.fullName, repo), "private": false})
	case f.dispatchCode != 0 && len(seg) == 4 && seg[0] == "actions" && seg[1] == "workflows" && seg[3] == "dispatches":
		w.Header().Set("X-RateLimit-Remaining", "4000")
		http.Error(w, `{"message":"no"}`, f.dispatchCode)
	case f.checksErr && len(seg) == 3 && seg[0] == "commits" && seg[2] == "check-runs":
		http.Error(w, `{"message":"bad gateway"}`, 502)
	case len(seg) == 4 && seg[0] == "actions" && seg[1] == "workflows" && seg[3] == "dispatches":
		f.runs = append([]WorkflowRun{{ID: int64(500 + len(f.runs)), Status: "in_progress", Event: "workflow_dispatch",
			HTMLURL: "https://example/run", CreatedAt: time.Now().UTC().Format(time.RFC3339)}}, f.runs...)
		w.WriteHeader(http.StatusNoContent)
	case len(seg) == 4 && seg[0] == "actions" && seg[1] == "workflows" && seg[3] == "runs":
		q, runs := r.URL.Query(), f.runs
		if from, ok := strings.CutPrefix(q.Get("created"), ">="); ok {
			runs = slices.DeleteFunc(slices.Clone(runs), func(w WorkflowRun) bool { return w.CreatedAt < from })
		}
		out(map[string]any{"workflow_runs": paged(q, runs)})
	case strings.HasPrefix(p, "/contents/") && r.Method == "GET":
		if !f.dirs[strings.TrimPrefix(p, "/contents/")] {
			http.Error(w, `{"message":"Not Found"}`, 404)
			return
		}
		out([]map[string]string{{"type": "file"}})
	case len(seg) == 4 && seg[0] == "actions" && seg[1] == "artifacts" && seg[3] == "zip":
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		fw, _ := zw.Create("bench.txt")
		fw.Write([]byte("idle wakeups/s: 41\n"))
		zw.Close()
		_, _ = w.Write(buf.Bytes())
	case len(seg) == 3 && seg[0] == "actions" && seg[1] == "jobs":
		id, _ := strconv.ParseInt(seg[2], 10, 64)
		if f.jobCode != 0 || f.jobMade[id] == "" {
			w.Header().Set("X-RateLimit-Remaining", "4000")
			http.Error(w, `{"message":"no"}`, cmp.Or(f.jobCode, 404))
			return
		}
		out(map[string]any{"id": id, "created_at": f.jobMade[id]})
	case len(seg) == 2 && seg[0] == "check-suites":
		id, _ := strconv.ParseInt(seg[1], 10, 64)
		if f.suites[id] == nil {
			http.Error(w, `{"message":"Not Found"}`, 404)
			return
		}
		out(f.suites[id])
	case len(seg) == 4 && seg[0] == "actions" && seg[1] == "jobs" && seg[3] == "logs":
		_, _ = w.Write([]byte("step 3: assertion failed: wanted green"))
	case len(seg) == 4 && seg[0] == "actions" && seg[1] == "runs" && seg[3] == "rerun-failed-jobs":
		if f.rerun403 {
			w.Header().Set("X-RateLimit-Remaining", "4000") // a refusal, not a rate limit
			http.Error(w, `{"message":"This workflow run cannot be retried"}`, 403)
			return
		}
		id, _ := strconv.ParseInt(seg[2], 10, 64)
		for i := range f.runs {
			if f.runs[i].ID == id {
				f.runs[i].Status, f.runs[i].Conclusion = "queued", ""
				f.runs[i].RunAttempt++
			}
		}
		w.WriteHeader(http.StatusCreated)
	case len(seg) == 4 && seg[0] == "actions" && seg[1] == "runs" && seg[3] == "cancel":
		if f.cancel409 {
			http.Error(w, `{"message":"Cannot cancel a workflow run that is completed."}`, 409)
			return
		}
		id, _ := strconv.ParseInt(seg[2], 10, 64)
		for i := range f.runs {
			if f.runs[i].ID == id {
				f.runs[i].Status, f.runs[i].Conclusion = "completed", "cancelled"
			}
		}
		w.WriteHeader(http.StatusAccepted)
	case f.runErr && len(seg) == 3 && seg[0] == "actions" && seg[1] == "runs":
		http.Error(w, `{"message":"boom"}`, 500)
	case len(seg) >= 3 && seg[0] == "actions" && seg[1] == "runs":
		id, _ := strconv.ParseInt(seg[2], 10, 64)
		for _, run := range f.runs {
			if run.ID != id {
				continue
			}
			switch {
			case len(seg) == 3:
				out(run)
			case seg[3] == "jobs" && f.jobs[id] != nil:
				all := f.jobs[id]
				page, _ := strconv.Atoi(r.URL.Query().Get("page"))
				if page <= 0 {
					page = 1
				}
				start := min((page-1)*100, len(all))
				end := min(start+100, len(all))
				out(map[string]any{"total_count": len(all), "jobs": all[start:end]})
			case seg[3] == "jobs":
				out(map[string]any{"jobs": []map[string]any{{"id": 9, "name": "render", "conclusion": run.Conclusion}}})
			default:
				out(map[string]any{"artifacts": []map[string]any{{"id": 5, "name": "report", "size_in_bytes": 200}}})
			}
			return
		}
		w.WriteHeader(http.StatusNotFound)
	case len(seg) == 3 && seg[0] == "rules" && seg[1] == "branches":
		if f.rulesErr {
			http.Error(w, `{"message":"boom"}`, 500)
			return
		}
		rules := []map[string]any{}
		if len(f.required) > 0 {
			var cs []map[string]string
			for _, c := range f.required {
				cs = append(cs, map[string]string{"context": c})
			}
			rules = append(rules, map[string]any{"type": "required_status_checks", "parameters": map[string]any{"required_status_checks": cs}})
		}
		out(rules)
	case len(seg) == 2 && seg[0] == "branches" && r.Method == "GET":
		out(map[string]any{"name": seg[1], "protected": false})
	case p == "/issues" && r.Method == "POST" && f.archived:
		w.Header().Set("X-RateLimit-Remaining", "4000") // a permission 403, not a rate limit
		http.Error(w, `{"message":"Repository was archived so is read-only.","status":"403"}`, 403)
	case p == "/issues" && r.Method == "POST" && f.issuesOff:
		http.Error(w, `{"message":"Issues has been disabled in this repository."}`, 410)
	case p == "/issues" && r.Method == "POST":
		f.next++
		is := &Issue{Number: f.next, Title: in["title"].(string), Body: in["body"].(string), User: User{"hive-lite[bot]"}}
		if ls, ok := in["labels"].([]any); ok {
			for _, l := range ls {
				is.Labels = append(is.Labels, Label{l.(string)})
			}
		}
		f.issues[is.Number] = is
		w.WriteHeader(201)
		out(is)
	case len(seg) == 3 && seg[0] == "issues" && seg[2] == "timeline":
		if all := f.events[num(1)]; all != nil {
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			start := min((max(page, 1)-1)*100, len(all))
			out(all[start:min(start+100, len(all))])
			return
		}
		ev := []map[string]any{}
		if st := f.timeline[num(1)]; st != "" {
			ev = append(ev, map[string]any{"event": "cross-referenced", "source": map[string]any{"issue": map[string]any{"state": st, "pull_request": map[string]any{}}}})
		}
		out(ev)
	case p == "/security-advisories" && (r.Method == "GET" && f.advisoryListCode != 0 || r.Method == "POST" && (f.advisoryPostCode != 0 || f.advisoryHidden)):
		w.Header().Set("X-RateLimit-Remaining", "4000") // a refusal, not a rate limit
		b, _ := json.Marshal(in)                        // GitHub may quote what it refuses
		w.WriteHeader(cmp.Or(map[string]int{"GET": f.advisoryListCode, "POST": f.advisoryPostCode}[r.Method], 403))
		out(map[string]string{"message": "Resource not accessible by integration: " + string(b)})
	case p == "/security-advisories" && r.Method == "GET":
		seen := slices.Clone(f.advisories)
		if f.advisoryHidden {
			seen = slices.DeleteFunc(seen, func(a map[string]any) bool { return a["state"] != "published" })
		}
		linked(w, r, seen)
	case p == "/security-advisories" && r.Method == "POST":
		in["ghsa_id"], in["state"], in["author"] = fmt.Sprintf("GHSA-aaaa-bbbb-%04d", len(f.advisories)+1), "draft", map[string]any{"login": "hive-lite[bot]"}
		f.advisories = append(f.advisories, in)
		if f.advisoryLost {
			w.WriteHeader(502)
			return
		}
		w.WriteHeader(201)
		out(in)
	case p == "/issues" && r.Method == "GET" && r.URL.Query().Get("state") == "all":
		if f.issueListCode != 0 {
			w.WriteHeader(f.issueListCode)
			return
		}
		all := []Issue{}
		for _, n := range slices.Sorted(maps.Keys(f.issues)) {
			all = append(all, *f.issues[n])
		}
		linked(w, r, all)
	case p == "/issues" && r.Method == "GET":
		l := []Issue{}
		want := r.URL.Query().Get("labels")
		for _, n := range slices.Sorted(maps.Keys(f.issues)) {
			is := f.issues[n]
			if _, gone := f.closed[n]; !gone && (want == "" || hasLabel(is.Labels, want)) {
				l = append(l, *is)
			}
		}
		out(l)
	case len(seg) == 3 && seg[0] == "issues" && seg[2] == "labels":
		if f.addLabelFailures > 0 {
			f.addLabelFailures--
			http.Error(w, `{"message":"temporary label failure"}`, http.StatusInternalServerError)
			return
		}
		ls := f.labels(num(1))
		for _, n := range in["labels"].([]any) {
			if !hasLabel(*ls, n.(string)) {
				*ls = append(*ls, Label{n.(string)})
			}
		}
		out(ls)
	case len(seg) >= 4 && seg[0] == "issues" && seg[2] == "labels" && r.Method == "DELETE":
		if f.removeLabelFailures > 0 {
			f.removeLabelFailures--
			http.Error(w, `{"message":"temporary label removal failure"}`, http.StatusInternalServerError)
			return
		}
		ls := f.labels(num(1))
		name, _ := url.PathUnescape(strings.Join(seg[3:], "/")) // the server decodes %2F in a label name
		var keep []Label
		for _, l := range *ls {
			if l.Name != name {
				keep = append(keep, l)
			}
		}
		*ls = keep
		out(ls)
	case len(seg) == 2 && seg[0] == "issues" && r.Method == "GET":
		is, ok := f.issues[num(1)]
		if !ok {
			http.Error(w, `{"message":"Not Found"}`, 404)
			return
		}
		copy := *is
		copy.State = "open"
		if _, closed := f.closed[num(1)]; closed {
			copy.State = "closed"
		}
		out(&copy)
	case len(seg) == 2 && seg[0] == "issues" && r.Method == "PATCH":
		if state, ok := in["state"].(string); ok && state == "closed" {
			f.closed[num(1)] = in["state_reason"].(string)
		}
		if body, ok := in["body"].(string); ok {
			f.issues[num(1)].Body = body
		}
		if title, ok := in["title"].(string); ok {
			f.issues[num(1)].Title = title
		}
		out(map[string]any{})
	case len(seg) == 2 && seg[0] == "pulls" && r.Method == "PATCH":
		if f.patchPRErr {
			http.Error(w, `{"message":"boom"}`, 500)
			return
		}
		if b, ok := in["base"].(string); ok {
			f.prs[num(1)].Base.Ref = b
		}
		if st, ok := in["state"].(string); ok {
			f.prs[num(1)].State = st
		}
		if b, ok := in["body"].(string); ok {
			f.prs[num(1)].Body = b
		}
		if b, ok := in["title"].(string); ok {
			f.prs[num(1)].Title = b
		}
		out(map[string]any{})
	case len(seg) == 3 && seg[0] == "issues" && seg[2] == "comments":
		if r.Method == "POST" {
			f.commentID++
			c := Comment{ID: 9000 + f.commentID, Body: in["body"].(string), User: User{"hive-lite[bot]"}, CreatedAt: time.Now()}
			f.comments[num(1)] = append(f.comments[num(1)], c)
			w.WriteHeader(201)
			out(c)
			return
		}
		out(append([]Comment{}, f.comments[num(1)]...))
	case len(seg) == 3 && seg[0] == "issues" && seg[1] == "comments" && r.Method == "PATCH":
		if f.editFailures > 0 && strings.Contains(in["body"].(string), escalationMarker) {
			f.editFailures--
			http.Error(w, `{"message":"temporary edit failure"}`, http.StatusInternalServerError)
			return
		}
		id, _ := strconv.ParseInt(seg[2], 10, 64)
		for n, cs := range f.comments {
			for i := range cs {
				if cs[i].ID == id {
					f.comments[n][i].Body = in["body"].(string)
					f.edits++
					out(f.comments[n][i])
					return
				}
			}
		}
		http.Error(w, `{"message":"Not Found"}`, 404)
	case p == "/pulls" && r.Method == "GET":
		if f.listPRsErr {
			http.Error(w, `{"message":"boom"}`, 500)
			return
		}
		if f.listPRs != nil {
			out(paged(r.URL.Query(), f.listPRs))
			return
		}
		l := []PRState{}
		for _, pr := range f.prs {
			if pr.State == "open" {
				l = append(l, pr.PRState)
			}
		}
		out(l)
	case p == "/pulls" && r.Method == "POST":
		if f.force422 {
			http.Error(w, `{"message":"Validation Failed","errors":[{"message":"A pull request already exists for o:`+in["head"].(string)+`."}]}`, 422)
			return
		}
		for _, o := range f.prs {
			if o.State == "open" && o.Head.Ref == in["head"] && o.Base.Ref == in["base"] {
				http.Error(w, `{"message":"Validation Failed","errors":[{"message":"A pull request already exists for o:`+o.Head.Ref+`."}]}`, 422)
				return
			}
		}
		f.next++
		pr := &fakePR{}
		pr.Number, pr.Title, pr.Body, pr.State = f.next, in["title"].(string), in["body"].(string), "open"
		pr.NodeID = fmt.Sprintf("PR_node%d", f.next)
		pr.HTMLURL = fmt.Sprintf("https://example/pull/%d", f.next)
		pr.Head.Ref, pr.Base.Ref = in["head"].(string), in["base"].(string)
		pr.Head.Repo = &struct {
			FullName string `json:"full_name"`
		}{repo}
		f.prs[pr.Number] = pr
		w.WriteHeader(201)
		out(pr.PRState)
	case len(seg) == 2 && seg[0] == "compare" && r.Method == "GET":
		out(map[string]any{"behind_by": f.behind, "ahead_by": 1})
	case len(seg) == 3 && seg[0] == "pulls" && seg[2] == "update-branch" && r.Method == "PUT":
		if f.updateFail != nil {
			http.Error(w, f.updateFail.Body, f.updateFail.Status)
			return
		}
		if f.updateRefuse {
			http.Error(w, `{"message":"merge conflict between base and head"}`, 422)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		out(map[string]any{"message": "Updating pull request branch."})
	case len(seg) == 3 && seg[0] == "pulls" && seg[2] == "files" && r.Method == "GET":
		files := []string{"README.md"} // what the fake worker changes
		if fp := f.prs[num(1)]; fp != nil && fp.files != nil {
			files = fp.files
		}
		l := []map[string]string{}
		for _, name := range files {
			l = append(l, map[string]string{"filename": name})
		}
		out(l)
	case len(seg) == 2 && seg[0] == "pulls" && r.Method == "GET" && f.prErr != 0 && num(1) == f.prErr:
		http.Error(w, `{"message":"bad gateway"}`, 502)
	case len(seg) == 2 && seg[0] == "pulls" && r.Method == "GET":
		fp := f.prs[num(1)]
		if fp == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		p := fp.PRState
		if f.conflict {
			p.MergeableState = "dirty"
		}
		raw, _ := json.Marshal(p)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		login := f.prAuthor[num(1)]
		if login == "" {
			login = "hive-lite[bot]"
		}
		m["user"] = map[string]any{"login": login}
		m["state"] = m["State"]
		if base, ok := m["base"].(map[string]any); ok {
			base["repo"] = map[string]any{"full_name": repo}
		}
		out(m)
	case len(seg) == 4 && seg[0] == "app" && seg[1] == "installations" && seg[3] == "access_tokens":
		f.minted = append(f.minted, in)
		w.WriteHeader(http.StatusCreated)
		tok := map[string]any{"token": "ghs_scoped", "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}
		if f.tokenPerms != nil {
			tok["permissions"] = f.tokenPerms
		}
		out(tok)
	case len(seg) == 3 && seg[0] == "pulls" && seg[2] == "merge" && f.baseMoved > 0:
		f.baseMoved--
		http.Error(w, `{"message":"Base branch was modified. Review and try the merge again."}`, 405)
	case len(seg) == 3 && seg[0] == "pulls" && seg[2] == "merge" && f.headMoved > 0:
		f.headMoved--
		http.Error(w, `{"message":"Head branch was modified. Review and try the merge again."}`, 409)
	case len(seg) == 3 && seg[0] == "pulls" && seg[2] == "merge" && f.conflict:
		f.merges++
		http.Error(w, `{"message":"Pull Request has merge conflicts"}`, 405)
	case len(seg) == 3 && seg[0] == "pulls" && seg[2] == "merge" && f.ruleset != "":
		f.merges++
		http.Error(w, `{"message":"Repository rule violations found\n\n`+f.ruleset+`\n\n"}`, 405)
	case len(seg) == 3 && seg[0] == "pulls" && seg[2] == "merge" && f.mq:
		http.Error(w, `{"message":"Repository rule violations found\n\nChanges must be made through the merge queue\n\n"}`, 405)
	case len(seg) == 3 && seg[0] == "pulls" && seg[2] == "merge" && f.mergeRefuse != "":
		http.Error(w, fmt.Sprintf(`{"message":%q}`, fmt.Sprintf("Repository rule violations found\n\nRequired status check %q is failing.\n\n", f.mergeRefuse)), 405)
	case len(seg) == 3 && seg[0] == "pulls" && seg[2] == "merge":
		pr := f.prs[num(1)]
		pr.Merged, pr.State = true, "closed"
		out(map[string]any{"merged": true})
	case len(seg) == 3 && seg[0] == "pulls" && seg[2] == "reviews":
		pr := f.prs[num(1)]
		if r.Method == "POST" {
			pr.reviews = append(pr.reviews, Review{ID: int64(len(pr.reviews) + 1), State: "COMMENTED", Body: in["body"].(string), User: User{"hive-lite[bot]"}})
			out(map[string]any{})
			return
		}
		out(append([]Review{}, pr.reviews...))
	case len(seg) == 3 && seg[0] == "pulls" && seg[2] == "comments" && r.Method == "GET":
		out([]Comment{})
	case len(seg) == 2 && seg[0] == "commits" && r.Method == "GET":
		parents, msg := []map[string]string{{"sha": "a"}}, "fix: address ci feedback"
		if f.updated[seg[1]] {
			parents, msg = append(parents, map[string]string{"sha": "b"}), "Merge branch 'main' into hive-lite/8"
		}
		out(map[string]any{"sha": seg[1], "parents": parents, "commit": map[string]any{"message": msg, "committer": map[string]any{"date": f.commitAt[seg[1]]}}})
	case len(seg) == 3 && seg[0] == "commits" && seg[2] == "check-runs":
		if runs, ok := f.checkRuns[seg[1]]; ok {
			out(map[string]any{"total_count": len(runs), "check_runs": runs})
			return
		}
		runs := []CheckRun{}
		if f.checks[seg[1]] == "failure-on-page-2" { // a big matrix: the red check is past the first 100
			if r.URL.Query().Get("page") == "2" {
				runs = append(runs, CheckRun{ID: 101, Name: "Lint", Status: "completed", Conclusion: "failure"})
			} else {
				for i := 1; i <= 100; i++ {
					runs = append(runs, CheckRun{ID: int64(i), Name: fmt.Sprintf("build-%d", i), Status: "completed", Conclusion: "success"})
				}
			}
			out(map[string]any{"total_count": 101, "check_runs": runs})
			return
		}
		switch f.checks[seg[1]] {
		case "success":
			runs = append(runs, CheckRun{ID: 1, Name: "test", Status: "completed", Conclusion: "success"})
		case "failure":
			runs = append(runs, CheckRun{ID: 1, Name: "test", Status: "completed", Conclusion: "failure"})
		case "pending":
			runs = append(runs, CheckRun{ID: 1, Name: "test", Status: "in_progress"})
		case "cancelled-leg": // the aggregate failed because a leg was cancelled
			runs = append(runs, CheckRun{ID: 1, Name: "test", Status: "completed", Conclusion: "failure", DetailsURL: "https://github.com/o/r/actions/runs/42/job/1"})
		case "unlisted-cancelled": // required check "test" passed; ruleset check "Recipe compliance" failed
			runs = append(runs,
				CheckRun{ID: 1, Name: "test", Status: "completed", Conclusion: "success"},
				CheckRun{ID: 2, Name: "Recipe compliance", Status: "completed", Conclusion: "failure", DetailsURL: "https://github.com/o/r/actions/runs/42/job/1"})
		case "unlisted-pending": // re-run of "Recipe compliance" is still running while "test" is green
			runs = append(runs,
				CheckRun{ID: 1, Name: "test", Status: "completed", Conclusion: "success"},
				CheckRun{ID: 2, Name: "Recipe compliance", Status: "in_progress", DetailsURL: "https://github.com/o/r/actions/runs/42/job/1"})
		case "rerun-green": // a cancelled first attempt, then a re-run that passed (listed newest first)
			runs = append(runs, CheckRun{ID: 9, Name: "test", Status: "completed", Conclusion: "success"},
				CheckRun{ID: 3, Name: "test", Status: "completed", Conclusion: "cancelled"})
		case "matrix": // the required check passed; an image cell that is not required failed
			runs = append(runs, CheckRun{ID: 1, Name: "Lint", Status: "completed", Conclusion: "success"},
				CheckRun{ID: 2, Name: "sailfin:tuna", Status: "completed", Conclusion: "failure"})
		case "matrix-green":
			runs = append(runs, CheckRun{ID: 1, Name: "Lint", Status: "completed", Conclusion: "success"},
				CheckRun{ID: 2, Name: "sailfin:tuna", Status: "completed", Conclusion: "success"})
		case "matrix-lint-red":
			runs = append(runs, CheckRun{ID: 1, Name: "Lint", Status: "completed", Conclusion: "failure"},
				CheckRun{ID: 2, Name: "sailfin:tuna", Status: "completed", Conclusion: "success"})
		case "matrix-no-lint":
			runs = append(runs, CheckRun{ID: 2, Name: "sailfin:tuna", Status: "completed", Conclusion: "success"})
		case "matrix-no-lint-red": // the required check never reports; another check the PR broke failed
			runs = append(runs, CheckRun{ID: 2, Name: "sailfin:tuna", Status: "completed", Conclusion: "failure"})
		case "pac-cancelled": // the cluster cancelled a Pipelines-as-Code run
			runs = append(runs, CheckRun{ID: 5, Name: "Pipelines as Code CI / tunaos-lint", Status: "completed", Conclusion: "cancelled"})
		case "pac-evicted": // a run the cluster timed out before it tested anything
			c := CheckRun{ID: 5, Name: "Pipelines as Code CI / tunaos-lint", Status: "completed", Conclusion: "failure"}
			c.Output.Text = "PipelineRun tunaos-lint-x7 failed: PipelineRunTimeout: the pipelinerun timed out after 40m0s"
			runs = append(runs, c)
		case "pac-old": // a failed Pipelines-as-Code check
			runs = append(runs, CheckRun{ID: 5, Name: "Pipelines as Code CI / tunaos-lint", Status: "completed", Conclusion: "failure"})
		case "pac-new": // its re-run, started by /retest
			runs = append(runs, CheckRun{ID: 9, Name: "Pipelines as Code CI / tunaos-lint", Status: "completed", Conclusion: "success"},
				CheckRun{ID: 5, Name: "Pipelines as Code CI / tunaos-lint", Status: "completed", Conclusion: "failure"})
		case "build-red":
			runs = append(runs, CheckRun{ID: 1, Name: "build", Status: "completed", Conclusion: "failure"})
		case "build-lint-red":
			runs = append(runs, CheckRun{ID: 1, Name: "build", Status: "completed", Conclusion: "failure"},
				CheckRun{ID: 2, Name: "Lint", Status: "completed", Conclusion: "failure"})
		case "rerun-red": // passed once, then a re-run failed
			runs = append(runs, CheckRun{ID: 9, Name: "test", Status: "completed", Conclusion: "failure"},
				CheckRun{ID: 3, Name: "test", Status: "completed", Conclusion: "success"})
		}
		out(map[string]any{"check_runs": runs})
	case len(seg) == 3 && seg[0] == "commits" && seg[2] == "status":
		if sts := f.statuses[seg[1]]; len(sts) > 0 {
			out(map[string]any{"state": "failure", "statuses": sts})
			return
		}
		out(map[string]any{"state": "pending", "statuses": []any{}})
	default:
		if r.URL.Path == "/graphql" && r.Method == "POST" && strings.Contains(in["query"].(string), "projectsV2(") {
			nodes := []map[string]any{}
			for i, id := range f.boards {
				nodes = append(nodes, map[string]any{"id": id, "title": "Needs you", "url": "https://example/projects/" + id, "number": i + 1})
			}
			out(map[string]any{"data": map[string]any{"organization": map[string]any{"id": "org", "projectsV2": map[string]any{"nodes": nodes}}}})
			return
		}
		if r.URL.Path == "/graphql" && r.Method == "POST" && strings.Contains(in["query"].(string), "createProjectV2") {
			f.mu.Unlock()
			time.Sleep(20 * time.Millisecond) // a slow create: concurrent callers overlap
			f.mu.Lock()
			id := fmt.Sprintf("P%d", len(f.boards)+1)
			f.boards = append(f.boards, id)
			out(map[string]any{"data": map[string]any{"createProjectV2": map[string]any{"projectV2": map[string]any{"id": id, "url": "https://example/projects/" + id}}}})
			return
		}
		if r.URL.Path == "/graphql" && r.Method == "POST" && strings.Contains(in["query"].(string), "isInMergeQueue") {
			if f.queueErr {
				out(map[string]any{"data": nil, "errors": []map[string]any{{"message": "Something went wrong"}}})
				return
			}
			n := int(in["variables"].(map[string]any)["number"].(float64))
			state := strings.ToUpper(f.prs[n].State)
			if f.prs[n].Merged {
				state = "MERGED"
			}
			out(map[string]any{"data": map[string]any{"repository": map[string]any{"pullRequest": map[string]any{
				"state": state, "isInMergeQueue": f.inQueue[n], "headRefOid": f.prs[n].Head.SHA}}}})
			return
		}
		if r.URL.Path == "/graphql" && r.Method == "POST" {
			v := in["variables"].(map[string]any)
			f.queued = append(f.queued, v["id"].(string)+"@"+v["sha"].(string))
			for n, pr := range f.prs {
				if pr.NodeID == v["id"] {
					f.inQueue[n] = true
				}
			}
			out(map[string]any{"data": map[string]any{"enqueuePullRequest": map[string]any{"mergeQueueEntry": map[string]any{"position": 1}}}})
			return
		}
		http.Error(w, "fake: unhandled "+r.Method+" "+p, 404)
	}
}

// setSHAChecks marks CI for every open PR's current remote head.
func (f *fakeGH) syncHeads(t *testing.T, remote string, state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, pr := range f.prs {
		if pr.State != "open" {
			continue
		}
		pr.Head.SHA = strings.TrimSpace(sh(t, remote, "git", "rev-parse", pr.Head.Ref))
		if state != "" {
			f.checks[pr.Head.SHA] = state
		}
	}
}

func (f *fakeGH) onlyPR() *fakePR {
	for _, p := range f.prs {
		return p
	}
	return nil
}

func sh(t *testing.T, dir string, args ...string) string {
	t.Helper()
	c := exec.Command(args[0], args[1:]...)
	c.Dir = dir
	b, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %v\n%s", args, err, b)
	}
	return string(b)
}

// fakeAgent acts as worker, reviewer or decider depending on the prompt.
// WORKER_NOCHANGE: the worker changes nothing until a ruling is in its prompt.
const fakeAgent = `#!/bin/sh
p=$(cat)
[ -n "$PROMPT_LOG" ] && printf '%s\n=====\n' "$p" >> "$PROMPT_LOG"
case "$p" in
*"You decide on behalf of the maintainer"*)
   case "$p" in
   *"The previous decider's RUN was refused by hive-lite"*) [ -n "$DECISION_RETRY_JSON" ] && { echo "$DECISION_RETRY_JSON"; exit 0; } ;;
   esac
   if [ -n "$DECISION_JSON" ]; then echo "$DECISION_JSON"; else echo '{"decision":"DIRECT","direction":"Append one line to README.md; that is the whole task.","rationale":"Small, reversible: ship the first slice.","evidence":[{"kind":"file","ref":"README.md","claim":"the file to change"}]}'; fi ;;
*"You triage issue"*) echo "$TRIAGE_JSON" ;;
*"You are hive-lite's plumber"*) echo "$PLUMBER_JSON" ;;
*"You scan "*) echo "$SCAN_JSON" ;;
*"You are the security reviewer"*) if [ -n "$SECURITY_JSON" ]; then echo "$SECURITY_JSON"; else echo '{"verdict":"APPROVE","summary":"no workflow risk"}'; fi ;;
*"You are the independent reviewer"*)
   if [ -n "$RC_FIRST" ]; then n=$(cat "$RC_COUNT" 2>/dev/null || echo 0); n=$((n+1)); echo $n > "$RC_COUNT"; [ "$n" -le "$RC_FIRST" ] && { echo '{"verdict":"REQUEST_CHANGES","summary":"again"}'; exit 0; }; fi
   if [ -n "$VERDICT_JSON" ]; then echo "$VERDICT_JSON"; else echo '{"verdict":"APPROVE","summary":"looks right"}'; fi ;;
*"Resolve the merge conflicts"*)
   [ -n "$CONFLICT_UNRESOLVED" ] && { echo '{"summary":"Could not resolve it."}'; exit 0; }
   sed -i '/^<<<<<<< /d;/^=======$/d;/^>>>>>>> /d' README.md
   echo '{"summary":"Kept both sides."}' ;;
*) [ -n "$WORKER_TIMEOUT_MARKER" ] && [ ! -e "$WORKER_TIMEOUT_MARKER" ] && { : > "$WORKER_TIMEOUT_MARKER"; sleep "$WORKER_TIMEOUT_SECONDS"; }
   [ -n "$WORKER_SLEEP" ] && sleep "$WORKER_SLEEP"
   [ -n "$WORKER_FAIL" ] && { echo "$WORKER_FAIL"; exit 1; }
   [ -n "$WORKER_ALREADY_DONE" ] && { echo '{"summary":"The change is already on main.","already_done":true}'; exit 0; }
   case "$p" in *"Maintainer's ruling"*) [ -n "$WORKER_NOCHANGE_ALWAYS" ] && { echo '{"summary":"already merged in #41"}'; exit 0; } ;; *) [ -n "$WORKER_NOCHANGE" ] && { echo '{"summary":"Unclear what is wanted: A or B?"}'; exit 0; } ;; esac
   echo "line $(date +%N)" >> README.md
   if [ -n "$WORKER_PARTIAL" ]; then echo '{"summary":"Appended a line.","title":"docs: append a line","partial":true}'; else echo '{"summary":"Appended a line.","title":"docs: append a line"}'; fi ;;
esac
`

type rig struct {
	a      *app
	fk     *fakeGH
	remote string
}

func newRig(t *testing.T, mode string, env ...string) *rig {
	t.Helper()
	root := t.TempDir()
	remote := filepath.Join(root, "remote", "o", "r.git")
	seed := filepath.Join(root, "seed")
	sh(t, root, "git", "init", "-q", "--bare", "-b", "main", remote)
	sh(t, root, "git", "init", "-q", "-b", "main", seed)
	os.MkdirAll(filepath.Join(seed, ".hive"), 0o755)
	os.WriteFile(filepath.Join(seed, "README.md"), []byte("hello\n"), 0o644)
	var facts strings.Builder
	for i := 0; i < 30; i++ {
		fmt.Fprintf(&facts, "- fact %d\n", i)
	}
	os.WriteFile(filepath.Join(seed, ".hive", "facts.md"), []byte(facts.String()), 0o644)
	sh(t, seed, "git", "add", ".")
	sh(t, seed, "git", "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "init")
	sh(t, seed, "git", "push", "-q", remote, "main")

	agent := filepath.Join(root, "agent.sh")
	os.WriteFile(agent, []byte(fakeAgent), 0o755)

	fk := newFake()
	srv := httptest.NewServer(fk)
	t.Cleanup(srv.Close)
	t.Setenv("FAKE_TOKEN", "t0k-forge")
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, v)
	}
	cfg := &Config{DataDir: filepath.Join(root, "data")}
	cfg.Forge.BaseURL, cfg.Forge.GitURL, cfg.Forge.Repos, cfg.Forge.TokenEnv = srv.URL, "file://"+filepath.Join(root, "remote"), []string{"o/r"}, "FAKE_TOKEN"
	cfg.Governor.AutonomyMode = mode
	cfg.Roles.Worker = []string{"fake"}
	cfg.Agents = map[string]*Agent{"fake": {Cmd: []string{agent}, Env: map[string]string{
		"VERDICT_JSON": os.Getenv("VERDICT_JSON"), "RC_FIRST": os.Getenv("RC_FIRST"), "RC_COUNT": os.Getenv("RC_COUNT"), "WORKER_FAIL": os.Getenv("WORKER_FAIL"), "CONFLICT_UNRESOLVED": os.Getenv("CONFLICT_UNRESOLVED"),
		"DECISION_JSON": os.Getenv("DECISION_JSON"), "DECISION_RETRY_JSON": os.Getenv("DECISION_RETRY_JSON"), "PLUMBER_JSON": os.Getenv("PLUMBER_JSON"), "WORKER_NOCHANGE": os.Getenv("WORKER_NOCHANGE"), "WORKER_NOCHANGE_ALWAYS": os.Getenv("WORKER_NOCHANGE_ALWAYS"), "PROMPT_LOG": os.Getenv("PROMPT_LOG"), "WORKER_PARTIAL": os.Getenv("WORKER_PARTIAL"), "WORKER_SLEEP": os.Getenv("WORKER_SLEEP"),
		"TRIAGE_JSON": os.Getenv("TRIAGE_JSON"), "SCAN_JSON": os.Getenv("SCAN_JSON"), "SECURITY_JSON": os.Getenv("SECURITY_JSON"),
		"WORKER_TIMEOUT_MARKER": os.Getenv("WORKER_TIMEOUT_MARKER"), "WORKER_TIMEOUT_SECONDS": os.Getenv("WORKER_TIMEOUT_SECONDS")}}}
	cfg.Sandbox.Engine = "local"
	cfg.Proxy.Listen = "127.0.0.1:0"
	cfg.Intake.Actionable = "stage/010-actionable" // its default with intake on; tests turn intake on after defaults()
	cfg.defaults()
	if err := cfg.validate(); err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(cfg.DataDir, 0o700)
	st, err := openStore(filepath.Join(cfg.DataDir, "hive.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	gh, err := newGH(cfg)
	if err != nil {
		t.Fatal(err)
	}
	a := &app{cfg: cfg, store: st, gh: gh, forge: &Forge{gh: gh, cfg: cfg, store: st}, start: time.Now()}
	a.wire()
	return &rig{a: a, fk: fk, remote: remote}
}

// tick runs one governor tick and waits for its jobs.
func (r *rig) tick(t *testing.T) {
	t.Helper()
	r.a.gov.Tick(context.Background())
	for i := 0; len(r.a.gov.Jobs()) > 0; i++ {
		if i > 12000 {
			t.Fatal("jobs did not finish")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (r *rig) bead(t *testing.T, n int) *Bead {
	t.Helper()
	b, err := r.a.store.Bead(beadID("o/r", n))
	if err != nil || b == nil {
		t.Fatalf("bead %d: %v", n, err)
	}
	return b
}

func (r *rig) clearBackoff(t *testing.T) {
	if _, err := r.a.store.db.Exec(`UPDATE beads SET backoff_until = 0`); err != nil {
		t.Fatal(err)
	}
}

// ---- tests ----

// The whole happy path in auto-merge mode, and the forge sees only the PR,
// one review and the merge: no labels, no status comments, no markers.
func TestAutoMergeHappyPathAndNoSpam(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}

	r.tick(t) // worker
	pr := r.fk.onlyPR()
	if pr == nil || pr.Head.Ref != "hive-lite/7" || !strings.Contains(pr.Body, "Closes #7") || pr.Title != "docs: append a line" {
		t.Fatalf("PR: %+v", pr)
	}
	if b := r.bead(t, 7); b.Stage != StPROpen || b.AuthorAgent != "fake" {
		t.Fatalf("bead after worker: %+v", b)
	}
	r.fk.syncHeads(t, r.remote, "pending")
	r.tick(t) // CI pending: nothing
	if b := r.bead(t, 7); b.ReviewSHA != "" {
		t.Fatal("reviewed before CI finished")
	}
	r.fk.syncHeads(t, r.remote, "success")
	r.tick(t) // reviewer approves; merge gate merges in the same tick? no: next tick sees 050
	if b := r.bead(t, 7); b.Verdict != "APPROVE" {
		t.Fatalf("verdict: %+v", b)
	}
	r.tick(t) // 050 -> merge
	r.tick(t)
	if !pr.Merged {
		t.Fatalf("not merged; bead %+v", r.bead(t, 7))
	}
	if b := r.bead(t, 7); b.Stage != StMerged {
		t.Fatalf("stage %s", b.Stage)
	}
	want := []string{"POST /pulls", "POST /pulls/101/reviews", "PUT /pulls/101/merge"}
	if strings.Join(r.fk.writes, ",") != strings.Join(want, ",") {
		t.Fatalf("forge writes:\n got %v\nwant %v", r.fk.writes, want)
	}
	if len(r.fk.comments[7]) != 0 {
		t.Fatalf("issue spam: %+v", r.fk.comments[7])
	}
	// The forge writes are in the audit log.
	rows, _ := r.a.store.AuditTail(10)
	if len(rows) != 3 || rows[0].Decision != "ALLOW" {
		t.Fatalf("audit: %+v", rows)
	}
	runs, _ := r.a.store.Runs(10)
	if len(runs) != 2 || runs[0].Role != "reviewer" || runs[1].Role != "worker" {
		t.Fatalf("runs: %+v", runs)
	}
}

func TestFactsCappedAt25(t *testing.T) {
	d := t.TempDir()
	os.MkdirAll(filepath.Join(d, ".hive"), 0o755)
	var b strings.Builder
	b.WriteString("# heading is not a fact\n")
	for i := 0; i < 30; i++ {
		fmt.Fprintf(&b, "- fact %d\n", i)
	}
	os.WriteFile(filepath.Join(d, ".hive", "facts.md"), []byte(b.String()), 0o644)
	cfg := &Config{}
	cfg.defaults()
	f := facts(cfg, d)
	if !strings.Contains(f, "- fact 24") || strings.Contains(f, "- fact 25") || strings.Contains(f, "heading") {
		t.Fatalf("facts: %q", f)
	}
}

func TestPRHoldWaitsForHuman(t *testing.T) {
	r := newRig(t, "pr-hold")
	r.fk.issues[3] = &Issue{Number: 3, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	pr := r.fk.onlyPR()
	if !hasLabel(pr.Labels, "hive/hold") {
		t.Fatal("pr-hold must label the PR")
	}
	r.fk.syncHeads(t, r.remote, "success")
	r.tick(t)
	r.tick(t)
	r.tick(t)
	if pr.Merged {
		t.Fatal("merged while held")
	}
	if r.bead(t, 3).Stage != StMergeReady {
		t.Fatalf("stage %s", r.bead(t, 3).Stage)
	}
	pr.Labels = nil // a human removes the hold
	r.tick(t)
	if !pr.Merged {
		t.Fatal("not merged after hold release")
	}
}

func TestReviewerRequestsChangesThenEscalates(t *testing.T) {
	r := newRig(t, "auto-merge", `VERDICT_JSON={"verdict":"REQUEST_CHANGES","summary":"wrong file"}`)
	r.fk.issues[5] = &Issue{Number: 5, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	for i := 0; i < 12; i++ {
		r.fk.syncHeads(t, r.remote, "success")
		r.clearBackoff(t)
		r.tick(t)
	}
	b := r.bead(t, 5)
	if b.Stage != StNeedsHuman || b.Retries != 3 {
		t.Fatalf("bead: stage %s retries %d", b.Stage, b.Retries)
	}
	if !hasLabel(r.fk.issues[5].Labels, "needs-human") || len(r.fk.comments[5]) != 1 {
		t.Fatalf("escalation should be one label + one comment: %+v %+v", r.fk.issues[5].Labels, r.fk.comments[5])
	}
	if !strings.Contains(r.fk.comments[5][0].Body, "wrong file") {
		t.Fatal("escalation should carry the unposted review")
	}
	// post_reviews=final: REQUEST_CHANGES verdicts stayed internal.
	if n := len(r.fk.onlyPR().reviews); n != 0 {
		t.Fatalf("posted %d internal reviews", n)
	}
	// A human removing needs-human is the retry signal.
	r.fk.issues[5].Labels = []Label{{"hive/actionable"}}
	r.tick(t)
	if b := r.bead(t, 5); b.Retries > 1 || b.Escalated {
		t.Fatalf("not reset: %+v", b)
	}
}

// The MaxRetries-th fix round is still reviewed: fix pushes count in Retries,
// but only a failed review (LastError set) means the review did not complete.
func TestLastFixRoundIsReviewed(t *testing.T) {
	r := newRig(t, "auto-merge", "RC_FIRST=3", "RC_COUNT="+filepath.Join(t.TempDir(), "n"))
	r.fk.issues[6] = &Issue{Number: 6, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	pr := r.fk.onlyPR()
	for i := 0; i < 12 && !pr.Merged; i++ {
		r.fk.syncHeads(t, r.remote, "success")
		r.clearBackoff(t)
		r.tick(t)
	}
	if b := r.bead(t, 6); !pr.Merged || b.Stage != StMerged {
		t.Fatalf("3rd fix head not reviewed and merged: %+v", b)
	}
}

func TestCIFailureFixRound(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "failure")
	r.tick(t) // fix round
	b := r.bead(t, 8)
	if b.Retries != 1 || b.CIHandledSHA == "" {
		t.Fatalf("fix: %+v", b)
	}
	if n := strings.Count(sh(t, r.remote, "git", "log", "--oneline", "hive-lite/8"), "\n"); n != 3 {
		t.Fatalf("want init + work + fix commits, got %d", n)
	}
}

// hive#395: the PR's base (v4) is red on the same check, so a CI fix round
// cannot act on it. The decider is asked; no round is spent.
func TestCIRedOnBaseGoesToDecider(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", "PROMPT_LOG="+log))
	r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.onlyPR().Base.Ref = "v4"
	r.fk.checks["v4"] = "build-red"
	r.fk.syncHeads(t, r.remote, "build-red")
	r.tick(t)
	b := r.bead(t, 8)
	pl, _ := os.ReadFile(log)
	if b.Retries != 0 || b.Stage == StFixing {
		t.Fatalf("a CI fix round ran for a check red on the base: %+v", b)
	}
	if !strings.Contains(string(pl), "build fail on the head and also fail on v4") {
		t.Fatalf("reason does not name the check and base:\n%s", pl)
	}
}

func TestMainWideFailureGroupedOnce(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_COUNT", "0")
	t.Run("same required failure creates one issue and waits for it to close", func(t *testing.T) {
		r := newRig(t, "auto-merge")
		r.fk.required = []string{"Lint"}
		r.fk.issues[7] = &Issue{Number: 7, Title: "first", Labels: []Label{{"hive/actionable"}}}
		r.fk.issues[8] = &Issue{Number: 8, Title: "second", Labels: []Label{{"hive/actionable"}}}
		r.tick(t)
		setMainBreakageChecks(t, r, "same failure", "same failure", "same failure")

		r.tick(t)
		var mainIssue *Issue
		for _, is := range r.fk.issues {
			if strings.Contains(is.Body, "<!-- hive-lite:main-breakage:") {
				mainIssue = is
			}
		}
		if mainIssue == nil || !hasLabel(mainIssue.Labels, r.a.cfg.Labels.Actionable) {
			t.Fatalf("no actionable main-breakage issue: %+v", mainIssue)
		}
		if strings.Count(mainIssue.Body, "#7") != 1 || strings.Count(mainIssue.Body, "#8") != 1 {
			t.Fatalf("main-breakage issue does not name both items:\n%s", mainIssue.Body)
		}
		for _, n := range []int{7, 8} {
			b := r.bead(t, n)
			if b.Stage != StWaiting || !strings.Contains(b.WaitThen, "main-breakage-issue:"+strconv.Itoa(mainIssue.Number)) {
				t.Fatalf("item #%d is not waiting on issue #%d: %+v", n, mainIssue.Number, b)
			}
			if b.Escalated || hasLabel(r.fk.issues[n].Labels, r.a.cfg.Labels.NeedsHuman) || hasLabel(r.fk.issues[n].Labels, r.a.cfg.Labels.Operator) {
				t.Fatalf("item #%d was separately escalated: %+v", n, b)
			}
		}
		count := 0
		for _, is := range r.fk.issues {
			if strings.Contains(is.Body, "<!-- hive-lite:main-breakage:") {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("got %d main-breakage issues, want one", count)
		}

		r.fk.closed[mainIssue.Number] = "completed"
		r.fk.checkRuns["main"][0].Conclusion = "success"
		for _, n := range []int{7, 8} {
			b := r.bead(t, n)
			b.WaitUntil = time.Now().Add(-time.Minute).Unix()
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
		}
		r.tick(t)
		for _, n := range []int{7, 8} {
			if b := r.bead(t, n); b.Stage == StWaiting {
				t.Fatalf("item #%d remained waiting after issue #%d closed: %+v", n, mainIssue.Number, b)
			}
		}
	})

	t.Run("different signatures still escalate separately", func(t *testing.T) {
		r := withDecider(newRig(t, "auto-merge",
			`DECISION_JSON={"decision":"ESCALATE","rationale":"Needs an operator.","evidence":[{"kind":"file","ref":"README.md","claim":"the file"}]}`))
		r.fk.required = []string{"Lint"}
		r.fk.issues[7] = &Issue{Number: 7, Title: "first", Labels: []Label{{"hive/actionable"}}}
		r.fk.issues[8] = &Issue{Number: 8, Title: "second", Labels: []Label{{"hive/actionable"}}}
		r.tick(t)
		setMainBreakageChecks(t, r, "main failure", "failure one", "failure two")
		r.tick(t)

		for _, n := range []int{7, 8} {
			for i := 0; i < 3 && !r.bead(t, n).Escalated; i++ {
				r.tick(t)
			}
			if b := r.bead(t, n); !b.Escalated || b.Stage != StNeedsHuman {
				t.Fatalf("item #%d did not escalate normally: %+v", n, b)
			}
		}
		for _, is := range r.fk.issues {
			if strings.Contains(is.Body, "<!-- hive-lite:main-breakage:") {
				t.Fatalf("different signatures shared issue #%d", is.Number)
			}
		}
	})

	t.Run("green main keeps normal escalation path", func(t *testing.T) {
		r := withDecider(newRig(t, "auto-merge",
			`DECISION_JSON={"decision":"ESCALATE","rationale":"Needs an operator.","evidence":[{"kind":"file","ref":"README.md","claim":"the file"}]}`))
		r.fk.required = []string{"Lint"}
		r.fk.issues[7] = &Issue{Number: 7, Title: "first", Labels: []Label{{"hive/actionable"}}}
		r.fk.issues[8] = &Issue{Number: 8, Title: "second", Labels: []Label{{"hive/actionable"}}}
		r.tick(t)
		setMainBreakageChecks(t, r, "", "same failure", "same failure")
		for _, n := range []int{7, 8} {
			b := r.bead(t, n)
			b.Retries = r.a.cfg.Governor.MaxRetries
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
		}
		r.tick(t)

		for _, n := range []int{7, 8} {
			for i := 0; i < 3 && !r.bead(t, n).Escalated; i++ {
				r.tick(t)
			}
			if b := r.bead(t, n); !b.Escalated || b.Stage != StNeedsHuman {
				t.Fatalf("item #%d did not escalate normally: %+v", n, b)
			}
		}
		for _, is := range r.fk.issues {
			if strings.Contains(is.Body, "<!-- hive-lite:main-breakage:") {
				t.Fatalf("green main created a breakage issue #%d", is.Number)
			}
		}
	})

	t.Run("same required commit status failure groups once", func(t *testing.T) {
		r := newRig(t, "auto-merge")
		r.fk.required = []string{"Lint"}
		r.fk.issues[7] = &Issue{Number: 7, Title: "first", Labels: []Label{{"hive/actionable"}}}
		r.fk.issues[8] = &Issue{Number: 8, Title: "second", Labels: []Label{{"hive/actionable"}}}
		r.tick(t)
		r.fk.syncHeads(t, r.remote, "")
		const description = "dependency repository is unavailable"
		r.fk.statuses = map[string][]commitStatus{"main": {
			{Context: "Lint", State: "failure", Description: description},
		}}
		for _, n := range []int{7, 8} {
			var pr *fakePR
			for _, candidate := range r.fk.prs {
				if candidate.Head.Ref == branchFor(n) {
					pr = candidate
					break
				}
			}
			if pr == nil {
				t.Fatalf("no PR for issue #%d", n)
			}
			state := "failure"
			if n == 8 {
				state = "error"
			}
			r.fk.statuses[pr.Head.SHA] = []commitStatus{
				{Context: "Lint", State: state, Description: description},
			}
		}

		r.tick(t)
		var mainIssue *Issue
		count := 0
		for _, is := range r.fk.issues {
			if strings.Contains(is.Body, "<!-- hive-lite:main-breakage:") {
				mainIssue = is
				count++
			}
		}
		if count != 1 || mainIssue == nil || !hasLabel(mainIssue.Labels, r.a.cfg.Labels.Actionable) {
			t.Fatalf("got %d actionable main-breakage issues, issue=%+v", count, mainIssue)
		}
		for _, n := range []int{7, 8} {
			b := r.bead(t, n)
			if b.Stage != StWaiting || b.WaitThen != mainBreakageWaitMark+strconv.Itoa(mainIssue.Number) {
				t.Fatalf("item #%d is not waiting on issue #%d: %+v", n, mainIssue.Number, b)
			}
		}
	})

	t.Run("rules read failure does not stop reconciliation", func(t *testing.T) {
		r := newRig(t, "auto-merge")
		r.fk.required = []string{"Lint"}
		r.fk.issues[7] = &Issue{Number: 7, Title: "first", Labels: []Label{{"hive/actionable"}}}
		r.fk.issues[8] = &Issue{Number: 8, Title: "second", Labels: []Label{{"hive/actionable"}}}
		r.tick(t)
		r.fk.rulesErr = true

		if _, err := r.a.gov.reconcile(context.Background(), "o/r"); err != nil {
			t.Fatalf("reconcile stopped on optional rules read failure: %v", err)
		}
		for _, n := range []int{7, 8} {
			b := r.bead(t, n)
			if b.Stage != StPROpen || b.Escalated {
				t.Fatalf("item #%d did not continue normally: %+v", n, b)
			}
		}
	})
}

func setMainBreakageChecks(t *testing.T, r *rig, main string, failures ...string) {
	t.Helper()
	r.fk.syncHeads(t, r.remote, "")
	r.fk.checkRuns = map[string][]CheckRun{}
	mainRun := CheckRun{Name: "Lint", Status: "completed", Conclusion: "success"}
	if main != "" {
		mainRun.Conclusion = "failure"
		mainRun.Output.Text = main
	}
	r.fk.checkRuns["main"] = []CheckRun{mainRun}
	for i, n := range []int{7, 8} {
		var pr *fakePR
		for _, candidate := range r.fk.prs {
			if candidate.Head.Ref == branchFor(n) {
				pr = candidate
				break
			}
		}
		if pr == nil || i >= len(failures) {
			t.Fatalf("no PR for issue #%d", n)
		}
		run := CheckRun{Name: "Lint", Status: "completed", Conclusion: "failure"}
		run.Output.Text = failures[i]
		r.fk.checkRuns[pr.Head.SHA] = []CheckRun{run}
	}
}

func TestCIRedOnHeadOnlyStillFixed(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.onlyPR().Base.Ref = "v4"
	r.fk.checks["v4"] = "success"
	r.fk.syncHeads(t, r.remote, "build-red")
	r.tick(t)
	if b := r.bead(t, 8); b.Retries != 1 {
		t.Fatalf("no fix round for a head-only failure: %+v", b)
	}
}

func TestCIMixedKeepsOnlyHeadFailures(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.onlyPR().Base.Ref = "v4"
	r.fk.checks["v4"] = "build-red"
	r.fk.syncHeads(t, r.remote, "build-lint-red")
	ci, err := r.a.forge.CIState(context.Background(), "o/r", r.fk.onlyPR().Head.SHA)
	if err != nil || len(ci.Failed) != 2 {
		t.Fatalf("fixture: %+v %v", ci, err)
	}
	own, onBase := r.a.forge.splitOnBase(context.Background(), "o/r", "v4", ci.Failed)
	if len(own) != 1 || own[0].Name != "Lint" || len(onBase) != 1 || onBase[0].Name != "build" {
		t.Fatalf("split: own=%v base=%v", own, onBase)
	}
	if own, _ := r.a.forge.splitOnBase(context.Background(), "o/r", "nope", ci.Failed); len(own) != 2 {
		t.Fatalf("an unreadable/green base must keep every failure: %v", own)
	}
	r.tick(t)
	if b := r.bead(t, 8); b.Retries != 1 {
		t.Fatalf("mixed failure got no fix round: %+v", b)
	}
}

// installer#442 (PR #581, 2026-12-19): the aggregate required check failed
// only because one leg was cancelled; the merge sat refused for 5 hours.
// The failed jobs are re-run once per head; a second failure goes to the
// decider, and a real failure still gets a fix round.
func TestCancelledLegRerunsOncePerHead(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	r.fk.runs = []WorkflowRun{{ID: 42, Status: "completed", Conclusion: "failure", Event: "pull_request", RunAttempt: 1}}
	r.fk.jobs = map[int64][]map[string]any{42: {
		{"id": 1, "name": "test", "conclusion": "failure"},
		{"id": 2, "name": "test (niri)", "conclusion": "cancelled"},
		{"id": 3, "name": "test (gnome)", "conclusion": "success"},
	}}
	r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "cancelled-leg")
	r.tick(t)
	if n := strings.Count(strings.Join(r.fk.writes, "\n"), "POST /actions/runs/42/rerun-failed-jobs"); n != 1 {
		t.Fatalf("%d re-runs, want 1: %v", n, r.fk.writes)
	}
	if b := r.bead(t, 8); b.Retries != 0 {
		t.Fatalf("a fix round ran for a cancelled leg: %+v", b)
	}
	r.tick(t) // still failing at the same head: no second re-run, the decider is asked
	if n := strings.Count(strings.Join(r.fk.writes, "\n"), "rerun-failed-jobs"); n != 1 {
		t.Fatalf("%d re-runs, want 1", n)
	}
	if b := r.bead(t, 8); b.Stage == StFixing || b.Retries != 0 || b.Decisions != 1 {
		t.Fatalf("second cancellation was not ruled on by the decider: %+v", b)
	}
}

// If a re-run uncovers a real failure in the previously-cancelled leg, the PR
// must go to a CI fix round rather than being parked for the decider.
func TestRealFailureAfterRerunGetsFixRound(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	r.fk.runs = []WorkflowRun{{ID: 42, Status: "completed", Conclusion: "failure", Event: "pull_request", RunAttempt: 1}}
	r.fk.jobs = map[int64][]map[string]any{42: {
		{"id": 1, "name": "test", "conclusion": "failure"},
		{"id": 2, "name": "test (niri)", "conclusion": "cancelled"},
		{"id": 3, "name": "test (gnome)", "conclusion": "success"},
	}}
	r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "cancelled-leg")
	r.tick(t) // re-run once
	if n := strings.Count(strings.Join(r.fk.writes, "\n"), "rerun-failed-jobs"); n != 1 {
		t.Fatalf("%d re-runs, want 1", n)
	}
	r.fk.mu.Lock()
	r.fk.runs[0].Status, r.fk.runs[0].Conclusion = "completed", "failure"
	r.fk.jobs[42][1]["conclusion"] = "failure"
	r.fk.mu.Unlock()
	r.tick(t) // re-run uncovered a real failure: fix round, not decider
	if n := strings.Count(strings.Join(r.fk.writes, "\n"), "rerun-failed-jobs"); n != 1 {
		t.Fatalf("%d re-runs, want 1", n)
	}
	if b := r.bead(t, 8); b.Decisions != 0 || b.Retries != 1 {
		t.Fatalf("want fix round (retries=1, decisions=0), got %+v", b)
	}
}

// Fail-fast workflows (a real failure in one matrix leg cancelling sibling
// legs, with no aggregate job) and large matrices (>100 jobs with a real
// failure on page 2) must go to a fix round, not re-run.
func TestFailFastAndPaginatedJobsGetFixRound(t *testing.T) {
	t.Run("fail-fast", func(t *testing.T) {
		r := newRig(t, "auto-merge")
		r.fk.runs = []WorkflowRun{{ID: 42, Status: "completed", Conclusion: "failure", Event: "pull_request", RunAttempt: 1}}
		r.fk.jobs = map[int64][]map[string]any{42: {
			{"id": 1, "name": "test (gnome)", "conclusion": "failure"},
			{"id": 2, "name": "test (niri)", "conclusion": "cancelled"},
		}}
		r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
		r.tick(t)
		r.fk.syncHeads(t, r.remote, "cancelled-leg")
		r.tick(t)
		if strings.Contains(strings.Join(r.fk.writes, "\n"), "rerun-failed-jobs") {
			t.Fatal("re-ran a fail-fast failure")
		}
		if b := r.bead(t, 8); b.Retries != 1 {
			t.Fatalf("no fix round: %+v", b)
		}
	})

	t.Run("page-2-failure", func(t *testing.T) {
		r := newRig(t, "auto-merge")
		r.fk.runs = []WorkflowRun{{ID: 42, Status: "completed", Conclusion: "failure", Event: "pull_request", RunAttempt: 1}}
		jobs := []map[string]any{
			{"id": 1, "name": "test", "conclusion": "failure"},
			{"id": 2, "name": "test (niri)", "conclusion": "cancelled"},
		}
		for i := 3; i <= 100; i++ {
			jobs = append(jobs, map[string]any{"id": i, "name": fmt.Sprintf("test (leg-%d)", i), "conclusion": "success"})
		}
		jobs = append(jobs, map[string]any{"id": 101, "name": "test (leg-101)", "conclusion": "failure"})
		r.fk.jobs = map[int64][]map[string]any{42: jobs}
		r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
		r.tick(t)
		r.fk.syncHeads(t, r.remote, "cancelled-leg")
		r.tick(t)
		if strings.Contains(strings.Join(r.fk.writes, "\n"), "rerun-failed-jobs") {
			t.Fatal("re-ran a run whose real failure is on page 2")
		}
		if b := r.bead(t, 8); b.Retries != 1 {
			t.Fatalf("no fix round: %+v", b)
		}
	})
}

// installer#442 (PR #581): when the PR reaches 050-merge-ready (CIState read
// success) and GitHub refuses the merge over a required check whose aggregate
// failed only because a leg was cancelled, hive-lite re-runs it once per head,
// waits while it runs, and merges when green; a second cancellation goes to the
// decider, and a real failure goes to a CI fix round.
func TestMergeGateCancelledLegRerunsOncePerHead(t *testing.T) {
	t.Run("rerun-and-merge", func(t *testing.T) {
		r := withDecider(newRig(t, "auto-merge"))
		r.fk.required = []string{"test"}
		r.fk.runs = []WorkflowRun{{ID: 42, Status: "completed", Conclusion: "failure", Event: "pull_request", RunAttempt: 1}}
		r.fk.jobs = map[int64][]map[string]any{42: {
			{"id": 1, "name": "Recipe compliance", "conclusion": "failure"},
			{"id": 2, "name": "Recipe compliance (niri)", "conclusion": "cancelled"},
			{"id": 3, "name": "Recipe compliance (gnome)", "conclusion": "success"},
		}}
		r.fk.mergeRefuse = "Recipe compliance"
		pr := approvedPR(t, r)
		r.fk.syncHeads(t, r.remote, "unlisted-cancelled")
		r.tick(t) // reaches 050-merge-ready, merge refused -> re-runs run 42 once
		if n := strings.Count(strings.Join(r.fk.writes, "\n"), "POST /actions/runs/42/rerun-failed-jobs"); n != 1 {
			t.Fatalf("%d re-runs, want 1: %v", n, r.fk.writes)
		}
		if b := r.bead(t, 7); b.Retries != 0 || b.BackoffUntil != 0 || b.Stage != StPROpen {
			t.Fatalf("after merge-gate re-run: %+v", b)
		}
		// While the re-run is running, hive-lite waits instead of retrying the merge.
		r.fk.syncHeads(t, r.remote, "unlisted-pending")
		mergesBefore := strings.Count(strings.Join(r.fk.writes, "\n"), fmt.Sprintf("PUT /pulls/%d/merge", pr.Number))
		r.tick(t)
		if m := strings.Count(strings.Join(r.fk.writes, "\n"), fmt.Sprintf("PUT /pulls/%d/merge", pr.Number)); m != mergesBefore {
			t.Fatalf("retried merge while re-run was in progress: %v", r.fk.writes)
		}
		// Once the re-run passes, the merge gate merges the PR.
		r.fk.mu.Lock()
		r.fk.mergeRefuse = ""
		r.fk.mu.Unlock()
		r.fk.syncHeads(t, r.remote, "success")
		r.tick(t)
		if b := r.bead(t, 7); b.Stage != StMerged {
			t.Fatalf("want merged after green re-run, got %+v", b)
		}
	})

	t.Run("second-cancellation-goes-to-decider", func(t *testing.T) {
		r := withDecider(newRig(t, "auto-merge"))
		r.fk.required = []string{"test"}
		r.fk.runs = []WorkflowRun{{ID: 42, Status: "completed", Conclusion: "failure", Event: "pull_request", RunAttempt: 1}}
		r.fk.jobs = map[int64][]map[string]any{42: {
			{"id": 1, "name": "Recipe compliance", "conclusion": "failure"},
			{"id": 2, "name": "Recipe compliance (niri)", "conclusion": "cancelled"},
			{"id": 3, "name": "Recipe compliance (gnome)", "conclusion": "success"},
		}}
		r.fk.mergeRefuse = "Recipe compliance"
		approvedPR(t, r)
		r.fk.syncHeads(t, r.remote, "unlisted-cancelled")
		r.tick(t) // 050-merge-ready -> refused -> 1st re-run
		r.tick(t) // 050-merge-ready -> refused again -> parked for decider (no 2nd re-run)
		if n := strings.Count(strings.Join(r.fk.writes, "\n"), "rerun-failed-jobs"); n != 1 {
			t.Fatalf("%d re-runs, want 1", n)
		}
		r.tick(t) // decider runs
		if b := r.bead(t, 7); b.Decisions != 1 || b.Retries != 0 {
			t.Fatalf("want decider ruling after second cancellation, got %+v", b)
		}
	})

	t.Run("real-failure-gets-fix-round", func(t *testing.T) {
		r := withDecider(newRig(t, "auto-merge"))
		r.fk.required = []string{"test"}
		r.fk.runs = []WorkflowRun{{ID: 42, Status: "completed", Conclusion: "failure", Event: "pull_request", RunAttempt: 1}}
		r.fk.jobs = map[int64][]map[string]any{42: {
			{"id": 1, "name": "Recipe compliance", "conclusion": "failure"},
			{"id": 2, "name": "Recipe compliance (niri)", "conclusion": "cancelled"},
			{"id": 3, "name": "Recipe compliance (gnome)", "conclusion": "failure"},
		}}
		r.fk.mergeRefuse = "Recipe compliance"
		approvedPR(t, r)
		r.fk.syncHeads(t, r.remote, "unlisted-cancelled")
		r.tick(t) // 050-merge-ready -> refused -> real failure -> queued for CI fix round
		if strings.Contains(strings.Join(r.fk.writes, "\n"), "rerun-failed-jobs") {
			t.Fatal("re-ran a merge-gate failure with a real failing leg")
		}
		r.tick(t) // worker runs CI fix round
		if b := r.bead(t, 7); b.Retries != 1 || b.Decisions != 0 {
			t.Fatalf("want CI fix round (retries=1, decisions=0), got %+v", b)
		}
	})
}

func TestRealFailureAmongCancelledGetsFixRound(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.runs = []WorkflowRun{{ID: 42, Status: "completed", Conclusion: "failure", Event: "pull_request", RunAttempt: 1}}
	r.fk.jobs = map[int64][]map[string]any{42: {
		{"id": 1, "name": "test", "conclusion": "failure"},
		{"id": 2, "name": "test (niri)", "conclusion": "cancelled"},
		{"id": 3, "name": "test (gnome)", "conclusion": "failure"},
	}}
	r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "cancelled-leg")
	r.tick(t)
	if strings.Contains(strings.Join(r.fk.writes, "\n"), "rerun-failed-jobs") {
		t.Fatal("re-ran a run with a real failure")
	}
	if b := r.bead(t, 8); b.Retries != 1 {
		t.Fatalf("no fix round: %+v", b)
	}
}

// A subscription's usage limit is not the item's fault: the item waits for the
// agent to cool down and does not use up a try, however long the limit lasts.
func TestUsageLimitWaitsWithoutUsingTries(t *testing.T) {
	r := newRig(t, "auto-merge", "WORKER_FAIL=API Error: 429 rate limit")
	r.fk.issues[4] = &Issue{Number: 4, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	b := r.bead(t, 4)
	if b.Retries != 0 || b.Stage != StActionable || b.BackoffUntil < time.Now().Add(50*time.Second).Unix() {
		t.Fatalf("after a usage limit: %+v", b)
	}
	if _, ok := r.a.roles.Cooling()["fake"]; !ok {
		t.Fatal("quota error did not cool the agent")
	}
	for i := 0; i < 5; i++ { // the agent is still cooling: nothing runs, nothing counts
		r.clearBackoff(t)
		r.tick(t)
	}
	if runs, _ := r.a.store.Runs(10); len(runs) != 1 {
		t.Fatalf("ran while cooling: %d", len(runs))
	}
	if b := r.bead(t, 4); b.Retries != 0 || b.Escalated {
		t.Fatalf("a usage limit used up tries: %+v", b)
	}
	if len(r.fk.writes) != 0 {
		t.Fatalf("failures should not touch the forge: %v", r.fk.writes)
	}
}

func TestWorkerFailureBackoff(t *testing.T) {
	r := newRig(t, "auto-merge", "WORKER_FAIL=boom")
	r.fk.issues[4] = &Issue{Number: 4, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	if b := r.bead(t, 4); b.Retries != 1 || b.BackoffUntil <= time.Now().Unix() || b.Stage != StActionable {
		t.Fatalf("after failure: %+v", b)
	}
	r.tick(t) // backoff: nothing runs
	if runs, _ := r.a.store.Runs(10); len(runs) != 1 {
		t.Fatalf("ran during backoff: %d", len(runs))
	}
}

func TestWorkerTimeoutRetryUsesDifferentAgentAndSmallerSlice(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.a.cfg.Governor.RunTimeoutSec = 1
	marker := filepath.Join(t.TempDir(), "timeout-once")
	fake := r.a.cfg.Agents["fake"]
	fake.Env["WORKER_TIMEOUT_MARKER"] = marker
	fake.Env["WORKER_TIMEOUT_SECONDS"] = "3"
	otherPrompt := filepath.Join(t.TempDir(), "other-prompt.log")
	other := *fake
	other.Name = "other"
	other.Env = maps.Clone(fake.Env)
	delete(other.Env, "WORKER_TIMEOUT_MARKER")
	delete(other.Env, "WORKER_TIMEOUT_SECONDS")
	other.Env["PROMPT_LOG"] = otherPrompt
	r.a.cfg.Agents["other"] = &other
	r.a.cfg.Roles.Worker = []string{"fake", "other"}
	r.a.roles.cool = map[string]time.Time{"other": time.Now().Add(time.Hour)}
	r.fk.issues[4] = &Issue{Number: 4, Title: "x", Body: "make a change", Labels: []Label{{"hive/actionable"}}}

	r.tick(t)
	b := r.bead(t, 4)
	if !strings.Contains(b.LastError, api.StepTimeout) {
		t.Fatalf("first round did not time out: %q", b.LastError)
	}
	r.a.roles.coolMu.Lock()
	timeouts := r.a.roles.broken["fake"]
	delete(r.a.roles.cool, "other")
	r.a.roles.coolMu.Unlock()
	if timeouts != 1 {
		t.Fatalf("timeout failure count for fake = %d, want 1", timeouts)
	}

	r.clearBackoff(t)
	r.tick(t)
	prompt, err := os.ReadFile(otherPrompt)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(prompt), "previous attempt hit the run timeout") ||
		!strings.Contains(string(prompt), "smaller") ||
		!strings.Contains(string(prompt), "partial") {
		t.Fatalf("retry prompt does not ask for a smaller partial slice:\n%s", prompt)
	}
}

// The agent whose last worker run on an item hit the run timeout or the
// watchdog goes after the item's other ready agents, although its long run
// makes it the least recently started (gtk-office-suite#1345: 9 timeouts of
// one agent in 6 hours, 2026-12-22). It still runs when no other agent can.
func TestWorkerRunLimitPutsAgentLastForThatItem(t *testing.T) {
	for _, tc := range []struct {
		name, lastError string
		limit           func(r *rig, fake *Agent)
	}{
		{"timeout", api.StepTimeout, func(r *rig, _ *Agent) { r.a.cfg.Governor.RunTimeoutSec = 1 }},
		{"watchdog", "watchdog: no model traffic", func(r *rig, fake *Agent) {
			r.a.cfg.Governor.IdleTimeoutSec = 1
			r.a.roles.sb.idlePoll = 10 * time.Millisecond
			r.a.cfg.Providers = map[string]*Provider{"p": {Name: "p"}}
			fake.Provider = "p" // only a proxied agent has a watchdog
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			ro := r.a.roles
			fake := r.a.cfg.Agents["fake"]
			other := *fake
			other.Name, other.Env, other.MaxParallel = "other", maps.Clone(fake.Env), 1
			r.a.cfg.Agents["other"] = &other
			r.a.cfg.Roles.Worker = []string{"fake", "other"}
			fake.Env["WORKER_TIMEOUT_MARKER"], fake.Env["WORKER_TIMEOUT_SECONDS"] = filepath.Join(t.TempDir(), "once"), "3"
			tc.limit(r, fake)
			r.fk.issues[4] = &Issue{Number: 4, Title: "x", Body: "make a change", Labels: []Label{{"hive/actionable"}}}

			// round runs the item's next round; fake started an hour ago,
			// other minutes ago and, when busy, is still on another item.
			round := func(busy bool) {
				t.Helper()
				if busy {
					release, ok := ro.tryAcquireAgentSlot(&other)
					if !ok {
						t.Fatal("other has no free slot")
					}
					defer release()
				}
				ro.coolMu.Lock()
				ro.used = map[string]time.Time{"fake": time.Now().Add(-time.Hour), "other": time.Now().Add(-5 * time.Minute)}
				ro.coolMu.Unlock()
				r.clearBackoff(t)
				r.tick(t)
				r.fk.syncHeads(t, r.remote, "failure")
			}
			round(true) // fake hits the limit
			if b := r.bead(t, 4); !strings.Contains(b.LastError, tc.lastError) {
				t.Fatalf("first round: %q, want %q", b.LastError, tc.lastError)
			}
			round(false) // the retry: other opens the PR
			round(false) // a fix round: other again
			round(true)  // only fake can run

			runs, err := r.a.store.ItemRuns(beadID("o/r", 4))
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, run := range runs {
				got = append(got, run.Agent)
			}
			if want := []string{"fake", "other", "other", "fake"}; !slices.Equal(got, want) {
				t.Fatalf("agents = %q, want %q", got, want)
			}
			// fake's last run succeeded: least recently used first again
			ro.used = map[string]time.Time{"fake": time.Now().Add(-time.Hour), "other": time.Now()}
			if got, err := ro.workerOrder(r.bead(t, 4)); err != nil || !slices.Equal(got, []string{"fake", "other"}) {
				t.Fatalf("order after fake succeeded = %q, %v", got, err)
			}
		})
	}
}

// A run counts as use until it ends: a long one must not leave its agent
// looking the least recently used.
func TestAgentUsedStampedWhenRunEnds(t *testing.T) {
	r := newRig(t, "auto-merge", "WORKER_SLEEP=1", "WORKER_FAIL=boom")
	r.fk.issues[4] = &Issue{Number: 4, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	runs, err := r.a.store.Runs(10)
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs = %+v, %v; want one", runs, err)
	}
	r.a.roles.coolMu.Lock()
	used := r.a.roles.used["fake"]
	r.a.roles.coolMu.Unlock()
	if used.Unix() < runs[0].Started+1 {
		t.Fatalf("last used at %d, but the 1s run started at %d", used.Unix(), runs[0].Started)
	}
}

// A fix round learns of an earlier timeout too, also when another agent
// finished the round after it and LastError no longer names it
// (tuta-unofficial-sdk#109: ten 1h runs of the same agent, 2026-12-21).
func TestFixRoundAfterWorkerTimeoutAsksForSmallerSlice(t *testing.T) {
	const note = "previous attempt hit the run timeout"
	r := newRig(t, "auto-merge")
	r.a.cfg.Roles.InOrder = []string{"worker"}
	r.fk.issues[4] = &Issue{Number: 4, Title: "x", Body: "make a change", Labels: []Label{{"hive/actionable"}}}
	r.tick(t) // opens the PR
	r.fk.syncHeads(t, r.remote, "failure")

	dir := t.TempDir()
	plog := filepath.Join(dir, "prompts")
	fake := r.a.cfg.Agents["fake"]
	other := *fake
	other.Name, other.Env = "other", maps.Clone(fake.Env)
	r.a.cfg.Agents["other"] = &other
	r.a.cfg.Roles.Worker = []string{"fake", "other"}
	r.a.cfg.Governor.RunTimeoutSec = 1
	fake.Env["PROMPT_LOG"] = plog
	fake.Env["WORKER_TIMEOUT_MARKER"], fake.Env["WORKER_TIMEOUT_SECONDS"] = filepath.Join(dir, "timeout-once"), "3"

	for range 3 { // fake times out and other pushes; fake pushes; fake pushes
		r.clearBackoff(t)
		r.tick(t)
		r.fk.syncHeads(t, r.remote, "failure")
	}
	runs, err := r.a.store.ItemRuns(beadID("o/r", 4))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, run := range runs {
		got = append(got, run.Agent+" "+run.Status)
	}
	if want := []string{"fake succeeded", "fake timeout", "other succeeded", "fake succeeded", "fake succeeded"}; !slices.Equal(got, want) {
		t.Fatalf("runs = %q, want %q", got, want)
	}
	data, err := os.ReadFile(plog)
	if err != nil {
		t.Fatal(err)
	}
	prompts := strings.Split(strings.TrimSuffix(string(data), "\n=====\n"), "\n=====\n")
	if len(prompts) != 3 {
		t.Fatalf("%d fix prompts, want 3", len(prompts))
	}
	for i, want := range []bool{false, true, false} {
		if !strings.Contains(prompts[i], "### Failing CI") || strings.Contains(prompts[i], note) != want {
			t.Errorf("fix round %d: timeout note = %v, want %v:\n%s", i+1, !want, want, prompts[i])
		}
	}
	if !strings.Contains(prompts[1], "smaller slice") || !strings.Contains(prompts[1], "partial") {
		t.Errorf("the note does not ask for a smaller partial slice:\n%s", prompts[1])
	}
}

// A conflict round cannot be done in part: it hears of the timeout, but is not
// told to leave conflicts for later.
func TestConflictRoundAfterWorkerTimeout(t *testing.T) {
	r := newRig(t, "auto-merge")
	b := &Bead{ID: beadID("o/r", 1), Repo: "o/r"}
	r.a.store.Ensure("o/r", 1, "t", "u")
	run := &Run{ID: "run1", Bead: b.ID, Role: "worker", Agent: "fake", Status: api.StepTimeout}
	if err := errors.Join(r.a.store.StartRun(run), r.a.store.FinishRun(run)); err != nil {
		t.Fatal(err)
	}
	p, err := r.a.roles.workerPrompt(context.Background(), b, &Issue{Number: 1, Title: "t"}, &PRState{PR: PR{Number: 2}}, &Feedback{Why: "conflict", Conflicts: []string{"a.go"}}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(p, "previous attempt hit the run timeout") || strings.Contains(p, "smaller slice") {
		t.Fatalf("conflict round after a timeout:\n%s", p)
	}
}

// Workers were told to run CI's commands until they pass, but not that a
// silent command or a long run gets them killed.
func TestWorkerPromptStatesRunLimits(t *testing.T) {
	r := newRig(t, "auto-merge")
	var c CheckRun
	c.Name, c.Conclusion = "mutation testing", "failure"
	ciRound := &Feedback{Why: "ci", Checks: []CheckRun{c}}
	for _, tc := range []struct {
		name      string
		run, idle int
		want      []string
		not       string
	}{
		{"deployed", 3600, 600, []string{"60 minutes in total", "under 10 minutes", "`timeout 480 "}, "seconds"},
		{"from config", 1800, 90, []string{"30 minutes in total", "under 90 seconds", "`timeout 72 "}, "10 minutes"},
		{"run shorter than idle", 300, 600, []string{"5 minutes in total", "under 5 minutes", "`timeout 240 "}, "10 minutes"},
		{"watchdog off", 3600, -1, []string{"60 minutes in total", "`timeout 2880 "}, "model request"},
	} {
		r.a.cfg.Governor.RunTimeoutSec, r.a.cfg.Governor.IdleTimeoutSec = tc.run, tc.idle
		for round, fb := range map[string]*Feedback{"fresh": nil, "ci": ciRound} {
			t.Run(tc.name+"/"+round, func(t *testing.T) {
				p, err := r.a.roles.workerPrompt(context.Background(), &Bead{ID: beadID("o/r", 1), Repo: "o/r"}, &Issue{Number: 1, Title: "t"}, &PRState{PR: PR{Number: 2}}, fb, t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				_, sec, ok := strings.Cut(p, "## Run limits\n")
				sec, _, _ = strings.Cut(sec, "\n## ")
				if !ok {
					t.Fatalf("no run limits in the prompt:\n%s", p)
				}
				for _, w := range append(tc.want, "every single command", "the one failing test or mutant", "in the summary", "CI must confirm") {
					if !strings.Contains(sec, w) {
						t.Errorf("run limits lack %q:\n%s", w, sec)
					}
				}
				if strings.Contains(sec, tc.not) {
					t.Errorf("run limits say %q:\n%s", tc.not, sec)
				}
				if fb != nil && !strings.Contains(p, "cannot finish within the run limits") {
					t.Errorf("the CI round does not refer to the run limits:\n%s", p)
				}
			})
		}
	}
}

func TestAdvisoryCommentsOnly(t *testing.T) {
	r := newRig(t, "advisory")
	r.fk.issues[2] = &Issue{Number: 2, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	if len(r.fk.prs) != 0 {
		t.Fatal("advisory opened a PR")
	}
	if c := r.fk.comments[2]; len(c) != 1 || !strings.Contains(c[0].Body, "```diff") {
		t.Fatalf("advisory comment: %+v", c)
	}
	if out := sh(t, r.remote, "git", "branch", "--list", "hive-lite/*"); strings.TrimSpace(out) != "" {
		t.Fatalf("advisory pushed: %s", out)
	}
	r.tick(t)
	if len(r.fk.comments[2]) != 1 {
		t.Fatal("advisory repeated itself")
	}
	if err := r.a.forge.Merge(context.Background(), "o/r", 1, "x", "squash"); err == nil {
		t.Fatal("advisory allowed a merge")
	}
	if rows, _ := r.a.store.AuditTail(5); rows[len(rows)-1].Decision != "DENY" {
		t.Fatalf("deny not audited: %+v", rows)
	}
}

func TestDrainBackpressure(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.a.cfg.Governor.MaxOpenPRs = 1
	r.fk.issues[1] = &Issue{Number: 1, Title: "a", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.issues[2] = &Issue{Number: 2, Title: "b", Labels: []Label{{"hive/actionable"}}}
	r.fk.syncHeads(t, r.remote, "pending")
	r.tick(t)
	if len(r.fk.prs) != 1 || r.a.gov.load["o/r"] != "drain" {
		t.Fatalf("drain ignored: %d PRs, load %s", len(r.fk.prs), r.a.gov.load["o/r"])
	}
}

func TestAgentSeesNoForgeCredentials(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.a.cfg.Agents["fake"].Cmd = []string{"sh", "-c", `cat >/dev/null; env > leaked.txt; cat .git >> leaked.txt 2>/dev/null; echo '{"summary":"x"}'`}
	r.a.cfg.DenyPaths = nil
	r.fk.issues[9] = &Issue{Number: 9, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	leaked := sh(t, r.remote, "git", "show", "hive-lite/9:leaked.txt")
	if strings.Contains(leaked, "t0k-forge") || strings.Contains(leaked, "FAKE_TOKEN") {
		t.Fatalf("agent saw forge credentials:\n%s", leaked)
	}
}

func TestProxySwapsKeyAndAudits(t *testing.T) {
	var gotKey, gotPath string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey, gotPath = r.Header.Get("X-Api-Key"), r.URL.Path
		io.WriteString(w, `{"ok":true}`)
	}))
	defer up.Close()
	r := newRig(t, "auto-merge", "REAL_KEY=sk-real")
	prov := &Provider{Name: "anthropic", Upstream: up.URL, KeyEnv: "REAL_KEY", Auth: "x-api-key", Allow: []string{"POST /v1/messages"}}
	px := httptest.NewServer(r.a.proxy)
	defer px.Close()
	r.a.store.Ensure("o/r", 1, "x", "u")
	r.a.store.StartRun(&Run{ID: "run1", Bead: "o/r#1", Role: "worker", Agent: "x"})
	tok, _, revoke := r.a.proxy.Grant("run1", "o/r", prov)
	call := func(method, path, key string) int {
		req, _ := http.NewRequest(method, px.URL+"/p/anthropic"+path, strings.NewReader("{}"))
		req.Header.Set("X-Api-Key", key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if c := call("POST", "/v1/messages", tok); c != 200 || gotKey != "sk-real" || gotPath != "/v1/messages" {
		t.Fatalf("forward: %d key=%q path=%q", c, gotKey, gotPath)
	}
	if c := call("POST", "/v1/files", tok); c != 403 {
		t.Fatalf("allowlist: %d", c)
	}
	// a path outside /p/ goes to the run's own provider (muse resolves its
	// model catalog against the host root), still under the allowlist
	root := func(path, key string) int {
		req, _ := http.NewRequest("POST", px.URL+path, strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if c := root("/v1/messages", tok); c != 200 || gotKey != "sk-real" {
		t.Fatalf("root path with a run token: %d key=%q", c, gotKey)
	}
	if c := root("/v1/files", tok); c != 403 {
		t.Fatalf("root path outside the allowlist: %d", c)
	}
	if c := root("/v1/messages", "hl-run-bogus"); c != 404 {
		t.Fatalf("root path without a run token: %d", c)
	}
	if c := call("POST", "/v1/messages", "hl-run-bogus"); c != 403 {
		t.Fatalf("bad token: %d", c)
	}
	revoke()
	if c := call("POST", "/v1/messages", tok); c != 403 {
		t.Fatalf("revoked token: %d", c)
	}
	rows, _ := r.a.store.AuditTail(10)
	var allow, deny int
	for _, a := range rows {
		if a.Decision == "ALLOW" {
			allow++
		} else {
			deny++
		}
	}
	if allow != 2 || deny != 4 {
		t.Fatalf("audit allow=%d deny=%d: %+v", allow, deny, rows)
	}
}

func TestAppJWT(t *testing.T) {
	k, _ := rsa.GenerateKey(rand.Reader, 2048)
	j, err := appJWT(42, k, time.Unix(1_000_000, 0))
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(j, ".")
	c, _ := base64.RawURLEncoding.DecodeString(parts[1])
	if len(parts) != 3 || !strings.Contains(string(c), `"iss":"42"`) {
		t.Fatalf("jwt %s", c)
	}
}

func TestInitAndConfigTemplate(t *testing.T) {
	d := t.TempDir()
	if err := cmdInit(d); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig(filepath.Join(d, "hive.toml")); err != nil {
		t.Fatalf("template does not load: %v", err)
	}
}

// TestRealClaudeThroughProxy runs the real claude CLI (local engine) with
// only a run token: the proxy holds the real OAuth token. Opt-in:
// LITE_REAL_CLAUDE=1 and CLAUDE_CODE_OAUTH_TOKEN set.
func TestRealClaudeThroughProxy(t *testing.T) {
	if os.Getenv("LITE_REAL_CLAUDE") == "" || os.Getenv("CLAUDE_CODE_OAUTH_TOKEN") == "" {
		t.Skip("set LITE_REAL_CLAUDE=1 and CLAUDE_CODE_OAUTH_TOKEN")
	}
	r := newRig(t, "auto-merge")
	r.realClaude(t)
	r.fk.issues[1] = &Issue{Number: 1, Title: "Add CONTRIBUTING.md", Body: "Create CONTRIBUTING.md with one sentence asking people to open an issue first.", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	pr := r.fk.onlyPR()
	if pr == nil {
		runs, _ := r.a.store.Runs(5)
		t.Fatalf("no PR: %+v", runs)
	}
	t.Logf("PR %q\n%s", pr.Title, pr.Body)
	t.Logf("file: %s", sh(t, r.remote, "git", "show", "hive-lite/1:CONTRIBUTING.md"))
	r.fk.syncHeads(t, r.remote, "success")
	r.tick(t)
	b := r.bead(t, 1)
	t.Logf("verdict %s:\n%s", b.Verdict, b.VerdictBody)
	rows, _ := r.a.store.AuditTail(50)
	for _, a := range rows {
		t.Logf("audit %s %s %s %s", a.Decision, a.Method, a.Path, a.Reason)
	}
	if b.Verdict == "" {
		t.Fatal("no verdict")
	}
}

func (r *rig) realClaude(t *testing.T) {
	ln := httptest.NewServer(r.a.proxy)
	t.Cleanup(ln.Close)
	r.a.cfg.Proxy.Listen = strings.TrimPrefix(ln.URL, "http://")
	r.a.cfg.Sandbox.ProxyHost = "127.0.0.1"
	r.a.cfg.Providers = map[string]*Provider{"anthropic": {Name: "anthropic", Upstream: "https://api.anthropic.com",
		KeyEnv: "CLAUDE_CODE_OAUTH_TOKEN", Auth: "anthropic-oauth", Allow: []string{"POST /v1/messages", "GET /v1/models"}}}
	r.a.cfg.Agents["claude"] = &Agent{Name: "claude", Backend: "claude", Model: "claude-haiku-4-5", Provider: "anthropic", PriceInMTok: 1, PriceOutMTk: 5}
	r.a.cfg.Roles.Worker, r.a.cfg.Roles.Reviewer = []string{"claude"}, []string{"claude"}
	r.a.cfg.Governor.RunTimeoutSec = 300
}

// TestRealClaudePodman is the same run inside crux's rootless podman sandbox:
// read-only rootfs, caps dropped, keep-id, pasta with only host loopback
// mapped for the proxy. Opt-in: LITE_REAL_PODMAN_IMAGE=<image with claude>.
func TestRealClaudePodman(t *testing.T) {
	img := os.Getenv("LITE_REAL_PODMAN_IMAGE")
	if img == "" || os.Getenv("CLAUDE_CODE_OAUTH_TOKEN") == "" {
		t.Skip("set LITE_REAL_PODMAN_IMAGE and CLAUDE_CODE_OAUTH_TOKEN")
	}
	r := newRig(t, "auto-merge")
	r.realClaude(t)
	r.a.cfg.Sandbox.Engine, r.a.cfg.Sandbox.Image = "podman", img
	r.a.cfg.Sandbox.ProxyHost = "169.254.1.2"
	r.fk.issues[1] = &Issue{Number: 1, Title: "Add CONTRIBUTING.md", Body: "Create CONTRIBUTING.md with one sentence asking people to open an issue first.", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	runs, _ := r.a.store.Runs(5)
	pr := r.fk.onlyPR()
	if pr == nil {
		t.Fatalf("no PR: %+v", runs)
	}
	t.Logf("PR %q: %s", pr.Title, sh(t, r.remote, "git", "show", "hive-lite/1:CONTRIBUTING.md"))
}

// TestRealClaudePodmanRust checks the runner image's toolchain and the shared
// build cache: the agent must build and test a crate inside the sandbox, and
// the build output must land in the cache. Opt-in like TestRealClaudePodman;
// LITE_REAL_CACHE names the cache (default: a temp dir, a cold toolchain install).
func TestRealClaudePodmanRust(t *testing.T) {
	img := os.Getenv("LITE_REAL_PODMAN_IMAGE")
	if img == "" || os.Getenv("CLAUDE_CODE_OAUTH_TOKEN") == "" {
		t.Skip("set LITE_REAL_PODMAN_IMAGE and CLAUDE_CODE_OAUTH_TOKEN")
	}
	cache := os.Getenv("LITE_REAL_CACHE")
	if cache == "" {
		cache = t.TempDir()
	}
	r := newRig(t, "auto-merge")
	r.realClaude(t)
	r.a.cfg.Sandbox.Engine, r.a.cfg.Sandbox.Image = "podman", img
	r.a.cfg.Sandbox.ProxyHost = "169.254.1.2"
	r.a.cfg.Sandbox.CacheDir = cache
	r.a.cfg.Sandbox.MemoryMB = 8192
	r.fk.issues[1] = &Issue{Number: 1, Title: "Add a tiny Rust crate", Body: "Add a Rust library crate at the repository root: Cargo.toml (package name lite-probe, edition 2021, no dependencies) and src/lib.rs with `pub fn add(a: i32, b: i32) -> i32` and a unit test for it. Run `cargo test` and finish only when it passes. Do not commit a Cargo.lock or target/.", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	if pr := r.fk.onlyPR(); pr == nil {
		runs, _ := r.a.store.Runs(5)
		t.Fatalf("no PR: %+v", runs)
	}
	sh(t, r.remote, "git", "show", "hive-lite/1:Cargo.toml")
	target := filepath.Join(cache, "target", "o_r")
	t.Cleanup(func() { os.RemoveAll(target) })
	var built []string // the layout under target/ changes between cargo releases
	_ = filepath.WalkDir(target, func(p string, d fs.DirEntry, err error) error {
		if err == nil && strings.Contains(strings.ReplaceAll(d.Name(), "_", "-"), "lite-probe") {
			built = append(built, p)
		}
		return nil
	})
	if len(built) == 0 {
		t.Fatalf("no build output in the shared cache %s", cache)
	}
}

func TestQuotaGuardStopsCalling(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
		http.Error(w, `{"message":"API rate limit exceeded"}`, 403)
	}))
	defer srv.Close()
	t.Setenv("T", "x")
	cfg := &Config{}
	cfg.Forge.BaseURL, cfg.Forge.TokenEnv = srv.URL, "T"
	gh, _ := newGH(cfg)
	_ = gh.Do(context.Background(), "GET", "/x", nil, nil)
	for i := 0; i < 5; i++ {
		if err := gh.Do(context.Background(), "GET", "/x", nil, nil); err != errQuota {
			t.Fatalf("want errQuota, got %v", err)
		}
	}
	if s := gh.APIStats(); hits != 1 || s.Limited != 1 || s.Skipped != 5 {
		t.Fatalf("hits=%d stats=%+v", hits, s)
	}
}

// Beside a full hive on the same App, hive-lite's PRs carry the hive's pause
// label so the hive leaves them alone: one extra write, on the PR.
func TestPRLabelsInOneWrite(t *testing.T) {
	r := newRig(t, "pr-hold")
	r.a.cfg.Labels.PR = []string{"hive-pause/school"}
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	pr := r.fk.onlyPR()
	if pr == nil || !hasLabel(pr.Labels, "hive-pause/school") || !hasLabel(pr.Labels, "hive/hold") {
		t.Fatalf("PR labels: %+v", pr)
	}
	want := []string{"POST /pulls", "POST /issues/101/labels"}
	if strings.Join(r.fk.writes, ",") != strings.Join(want, ",") {
		t.Fatalf("forge writes: %v", r.fk.writes)
	}
}

// A repo with no CI: the reviewer approves, the merge gate cannot pass, so
// after the grace period the PR goes to a human instead of waiting forever.
func TestNoCIEscalatesInsteadOfHanging(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t) // worker opens the PR; no checks or statuses will ever appear
	r.fk.syncHeads(t, r.remote, "")
	pr := r.fk.onlyPR()
	r.fk.mu.Lock()
	pr.CreatedAt = time.Now().Add(-time.Hour)
	r.fk.mu.Unlock()
	r.tick(t) // reviewer approves
	r.tick(t)
	if pr.Merged {
		t.Fatal("merged without CI")
	}
	if b := r.bead(t, 7); b.Stage != StNeedsHuman || b.Verdict != "APPROVE" || !hasLabel(r.fk.issues[7].Labels, r.a.cfg.Labels.NeedsHuman) {
		t.Fatalf("not escalated: %+v", b)
	}
}

// ---- the decider ----

// withDecider adds a decider: its own agent, as in production, running the
// same fake (sharing its env), so a worker's failures do not rest it.
func withDecider(r *rig) *rig {
	judge := *r.a.cfg.Agents["fake"]
	judge.Name = "judge"
	r.a.cfg.Agents["judge"] = &judge
	r.a.cfg.Roles.Decider = []string{"judge"}
	return r
}

func comments(r *rig, n int) string {
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	var s []string
	for _, c := range r.fk.comments[n] {
		s = append(s, c.Body)
	}
	return strings.Join(s, "\n---\n")
}

// The worker does not know what is wanted: instead of three blind retries
// and a needs-human label, the decider rules once and the work ships.
func TestDeciderRulesInsteadOfParking(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "PROMPT_LOG="+log))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Do the thing", Body: "A or B", Labels: []Label{{"hive/actionable"}}}
	r.tick(t) // worker: no change
	if b := r.bead(t, 7); b.Retries != 1 || !strings.Contains(b.LastError, "A or B?") {
		t.Fatalf("worker's reason not kept: %+v", b)
	}
	r.clearBackoff(t)
	r.tick(t) // decider rules DIRECT at once, no blind retries
	b := r.bead(t, 7)
	if b.Decisions != 1 || b.Direction == "" || b.Stage != StActionable {
		t.Fatalf("after ruling: %+v", b)
	}
	if c := comments(r, 7); !strings.Contains(c, "hive-lite ruled, on the maintainer's behalf: go ahead") || !strings.Contains(c, "Append one line") {
		t.Fatalf("ruling comment: %q", c)
	}
	r.tick(t) // worker, now with the binding ruling in its prompt
	pr := r.fk.onlyPR()
	if pr == nil {
		t.Fatalf("no PR after the ruling: %+v", r.bead(t, 7))
	}
	p, _ := os.ReadFile(log)
	if !strings.Contains(string(p), "## Maintainer's ruling (binding") {
		t.Fatal("ruling missing from the worker prompt")
	}
	if hasLabel(r.fk.issues[7].Labels, r.a.cfg.Labels.NeedsHuman) {
		t.Fatal("parked for a human")
	}
}

func TestDeciderClosesResolvedIssue(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1",
		`DECISION_JSON={"decision":"CLOSE_ISSUE","close_reason":"completed","rationale":"Already on main.","evidence":[{"kind":"file","ref":"README.md:1","claim":"the readme the issue is about"}]}`))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Old", Body: "done already", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.clearBackoff(t)
	r.tick(t)
	if b := r.bead(t, 7); b.Stage != StClosed {
		t.Fatalf("stage %s", b.Stage)
	}
	if r.fk.closed[7] != "completed" {
		t.Fatalf("issue not closed as completed: %v", r.fk.closed)
	}
}

// A repo with no CI: the decider rules on the approved PR and merges it.
func TestDeciderMergesApprovedPRWithoutCI(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", `DECISION_JSON={"decision":"MERGE","rationale":"Sound change; the repo has no CI.","evidence":[{"kind":"file","ref":"README.md:1","claim":"the readme the issue is about"}]}`))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "")
	pr := r.fk.onlyPR()
	r.fk.mu.Lock()
	pr.CreatedAt = time.Now().Add(-time.Hour)
	r.fk.mu.Unlock()
	r.tick(t) // reviewer approves
	r.tick(t) // no CI past the grace period: decider merges
	r.tick(t)
	if !pr.Merged || r.bead(t, 7).Stage != StMerged {
		t.Fatalf("not merged: %+v", r.bead(t, 7))
	}
}

func TestDeciderMergingGuardedPRResetsConflictRounds(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	r.a.cfg.Governor.GuardedPaths = []string{"o/r:README.md"}
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	pr := r.fk.onlyPR()
	if pr == nil {
		t.Fatal("worker did not open a PR")
	}
	r.fk.syncHeads(t, r.remote, "success")
	b := r.bead(t, 7)
	b.ConflictRounds = 2
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < r.a.cfg.quorumN(); i++ {
		if err := r.a.store.AddApproval(b.ID, pr.Head.SHA, fmt.Sprintf("reviewer-%d", i), fmt.Sprintf("family-%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.a.gov.applyDecision(context.Background(), b, nil, &pr.PRState, &Decision{Decision: "MERGE", Rationale: "Approved.", Agent: "fake"}); err != nil {
		t.Fatal(err)
	}
	if !pr.Merged || b.Stage != StMerged {
		t.Fatalf("guarded PR was not merged: %+v", b)
	}
	if b.ConflictRounds != 0 {
		t.Fatalf("conflict rounds after merge = %d, want 0", b.ConflictRounds)
	}
}

// The decider refuses nothing by fiat: a merge ruling on red CI is refused.
func TestDeciderCannotMergeRedCI(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "failure")
	pr := r.fk.onlyPR()
	b := r.bead(t, 7)
	if err := r.a.gov.applyDecision(context.Background(), b, nil, &pr.PRState, &Decision{Decision: "MERGE", Rationale: "x", Agent: "fake"}); err == nil || pr.Merged {
		t.Fatalf("merged on red CI: %v", err)
	}
}

// The decider's own ESCALATE is final: one label, one comment, no more rulings.
func TestDeciderEscalates(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1",
		`DECISION_JSON={"decision":"ESCALATE","rationale":"Needs a hardware token."}`))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Enroll the key", Body: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.clearBackoff(t)
	r.tick(t)
	r.clearBackoff(t)
	r.tick(t)
	b := r.bead(t, 7)
	if b.Stage != StNeedsHuman || !b.Escalated || b.Decisions != r.a.cfg.Governor.MaxDecisions {
		t.Fatalf("%+v", b)
	}
	if n := strings.Count(comments(r, 7), "needs a human"); n != 1 {
		t.Fatalf("%d escalation comments", n)
	}
}

// Work parked for a human stays with the human, even when the decider is
// turned on later with rulings to spare: no agent revisits the maintainer's
// queue until they act (James, 2026-12-18). This was once a takeover.
func TestParkedWorkStaysWithThePerson(t *testing.T) {
	r := newRig(t, "auto-merge", "WORKER_FAIL=boom")
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Body: "y", Labels: []Label{{"hive/actionable"}}}
	for i := 0; i < 4; i++ {
		r.tick(t)
		r.clearBackoff(t)
	}
	if b := r.bead(t, 7); !b.Escalated || !hasLabel(r.fk.issues[7].Labels, r.a.cfg.Labels.NeedsHuman) {
		t.Fatalf("not parked: %+v", b)
	}
	withDecider(r).tick(t)
	b := r.bead(t, 7)
	if !b.Escalated || b.Decisions != 0 || !hasLabel(r.fk.issues[7].Labels, r.a.cfg.Labels.NeedsHuman) || b.Stage != StNeedsHuman {
		t.Fatalf("an agent took over the person's item: %+v labels %v", b, r.fk.issues[7].Labels)
	}
}

// A database from the previous build (old CHECK constraints) migrates in
// place and keeps its rows.
func TestStoreMigratesOldSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hive.db")
	old := strings.NewReplacer(", '070-closed'", "", ", 'decider'", "").Replace(schema)
	i := strings.Index(old, "    posted_review_sha TEXT NOT NULL DEFAULT '',")
	j := strings.Index(old[i:], "\n);")
	old = old[:i] + "    posted_review_sha TEXT NOT NULL DEFAULT ''" + old[i+j:]
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(old); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO beads (id, external_ref, title, stage, retries, updated_at, repo, issue) VALUES ('o/r#1','u','t','045-needs-human',2,1,'o/r',1);
		INSERT INTO runs (id, bead_id, role, agent_cli, started_at) VALUES ('r1','o/r#1','worker','c',1)`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	st, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	b, err := st.Bead("o/r#1")
	if err != nil || b == nil || b.Retries != 2 {
		t.Fatalf("bead lost: %+v %v", b, err)
	}
	b.Stage, b.OwnerRole, b.DecideWhy, b.MalformedNoChange = StClosed, "decider", "why", 2
	if err := st.Save(b); err != nil {
		t.Fatal(err)
	}
	if b, err = st.Bead("o/r#1"); err != nil || b.MalformedNoChange != 2 {
		t.Fatalf("malformed_no_change not kept: %+v %v", b, err)
	}
	if err := st.StartRun(&Run{ID: "r2", Bead: b.ID, Role: "decider", Agent: "c"}); err != nil {
		t.Fatal(err)
	}
	runs, _ := st.Runs(10)
	if len(runs) != 2 {
		t.Fatalf("runs: %d", len(runs))
	}
}

// A database that lacks only the newest beads columns is rebuilt with them.
func TestStoreMigratesNewestColumns(t *testing.T) {
	for _, last := range []string{",  -- merged-and-still-open", ", -- a PR-description-shaped", ",          -- what a REQUEST_CHANGES", ",            -- the head whose stuck runs", ",            -- the check that tells"} {
		t.Run(last, func(t *testing.T) { migratesFrom(t, last) })
	}
}

// migratesFrom opens a database whose beads table ends at the column before last.
func migratesFrom(t *testing.T, last string) {
	path := filepath.Join(t.TempDir(), "hive.db")
	i := strings.Index(schema, last)
	j := strings.Index(schema[i:], "\n);")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(schema[:i] + schema[i+j:]); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO beads (id, external_ref, title, stage, updated_at, repo, issue, merged_open_rounds) VALUES ('o/r#1','u','t','010-actionable',1,'o/r',1,2)`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	st, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	b, err := st.Bead("o/r#1")
	if err != nil || b == nil || b.MergedOpenRounds != 2 || b.MalformedNoChange != 0 {
		t.Fatalf("bead after the migration: %+v %v", b, err)
	}
	b.ReviewNeeds, b.StuckMark, b.DoneProbe, b.ExtraRuling = "x", "y", "z", "w"
	if err := st.Save(b); err != nil {
		t.Fatal(err)
	}
	if b, err = st.Bead(b.ID); err != nil || b.ReviewNeeds != "x" || b.StuckMark != "y" || b.DoneProbe != "z" || b.ExtraRuling != "w" {
		t.Fatalf("review_needs, stuck_mark, done_probe or extra_ruling not kept: %+v %v", b, err)
	}
}

// An outage (quota, forge, checkout) does not use up one of an item's rulings.
func TestDeciderOutageDoesNotSpendRulings(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Body: "y", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.clearBackoff(t)
	r.a.gh.mu.Lock()
	r.a.gh.pausedUntil = time.Now().Add(time.Hour) // quota exhausted
	r.a.gh.mu.Unlock()
	b := r.bead(t, 7)
	b.Stage, b.DecideWhy = StNeedsHuman, "stuck"
	r.a.store.Save(b)
	c := candidate{bead: b, issue: r.fk.issues[7], role: "decider"}
	r.a.gov.dispatch(context.Background(), c)
	for len(r.a.gov.Jobs()) > 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if b := r.bead(t, 7); b.Decisions != 0 || b.DecideWhy == "" {
		t.Fatalf("outage spent a ruling: %+v", b)
	}
}

// A repo that requires a merge queue: hive-lite enqueues the approved head
// once, then waits for GitHub to merge it.
func TestMergeQueueEnqueuesOnce(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.mq = true
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success")
	r.tick(t) // review
	r.tick(t) // merge gate: 405 -> enqueue
	r.tick(t) // already queued at this head: nothing
	pr := r.fk.onlyPR()
	if len(r.fk.queued) != 1 || r.fk.queued[0] != "PR_node101@"+pr.Head.SHA {
		t.Fatalf("queued: %v", r.fk.queued)
	}
	if b := r.bead(t, 7); !queued(b, pr.Head.SHA) {
		t.Fatalf("not marked queued: %+v", b)
	}
	r.fk.mu.Lock()
	pr.Merged, pr.State = true, "closed" // GitHub merges it from the queue
	r.fk.mu.Unlock()
	r.tick(t)
	if b := r.bead(t, 7); b.Stage != StMerged {
		t.Fatalf("stage %s", b.Stage)
	}
}

// GitHub refuses a push to a PR in the merge queue, so no fix round starts
// while it is there, whoever enqueued it and however long ago
// (tuna-desktop#365). Once GitHub drops it, the fix round comes.
func TestNoFixRoundWhileInMergeQueue(t *testing.T) {
	enqueue := func(t *testing.T, r *rig) {
		r.tick(t) // merge gate: 405 -> enqueue
		if len(r.fk.queued) != 1 {
			t.Fatalf("not enqueued: %v", r.fk.queued)
		}
	}
	change := func(t *testing.T, r *rig, f func(b *Bead)) {
		b := r.bead(t, 7)
		f(b)
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
	}
	oldMark := func(b *Bead) {
		b.LastError = fmt.Sprintf("in merge queue @%s since %d", b.HeadSHA, time.Now().Add(-time.Hour).Unix())
	}
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, r *rig, pr *fakePR)
	}{
		{"a non-required check fails", func(t *testing.T, r *rig, pr *fakePR) {
			enqueue(t, r)
			r.fk.checks[pr.Head.SHA] = "matrix"
		}},
		{"a required check fails after the mark expired", func(t *testing.T, r *rig, pr *fakePR) {
			enqueue(t, r)
			change(t, r, oldMark)
			r.fk.checks[pr.Head.SHA] = "matrix-lint-red"
		}},
		{"a person enqueued it", func(t *testing.T, r *rig, pr *fakePR) {
			r.fk.inQueue[pr.Number] = true
			r.fk.checks[pr.Head.SHA] = "matrix"
		}},
		{"a person enqueued it over requested changes", func(t *testing.T, r *rig, pr *fakePR) {
			r.fk.inQueue[pr.Number] = true
			change(t, r, func(b *Bead) { b.Stage, b.Verdict = StPROpen, "REQUEST_CHANGES" })
		}},
		{"a person enqueued it over a ruling", func(t *testing.T, r *rig, pr *fakePR) {
			r.fk.inQueue[pr.Number] = true
			change(t, r, func(b *Bead) { b.Stage, b.Direction, b.DirectionPending = StPROpen, "Say it better.", true })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			r.fk.mq = true
			r.fk.required = []string{"Lint"}
			r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
			r.tick(t)
			r.fk.syncHeads(t, r.remote, "matrix-green")
			r.tick(t) // review
			pr := r.fk.onlyPR()
			head := pr.Head.SHA
			tip := func() string { return strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)) }
			tc.setup(t, r, pr)
			for i := 0; i < 4; i++ {
				r.tick(t)
				r.clearBackoff(t)
			}
			if tip() != head {
				t.Fatal("a fix round pushed to the queued branch")
			}
			if b := r.bead(t, 7); b.Stage != StMergeReady || b.Retries != 0 || b.ConflictRounds != 0 || b.Decisions != 0 || !queued(b, head) {
				t.Fatalf("bead does not wait on the queue: %+v", b)
			}
			r.fk.inQueue[pr.Number] = false // GitHub drops it: its run failed
			for i := 0; i < 4 && tip() == head; i++ {
				r.tick(t)
			}
			if tip() == head {
				t.Fatalf("no fix round after GitHub dropped the PR: %+v", r.bead(t, 7))
			}
		})
	}
}

// tuna-desktop#2418, 2026-12-23: GitHub dropped the PR from the merge queue
// because of a conflict, and it waited out the 45-minute queue mark before its
// conflict round. A PR dropped without a conflict still waits.
func TestConflictThatDropsAPRFromTheQueueIsFixedAtOnce(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.mq = true
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success")
	r.tick(t) // review
	r.tick(t) // merge gate: 405 -> enqueue
	pr := r.fk.onlyPR()
	head := pr.Head.SHA
	if len(r.fk.queued) != 1 {
		t.Fatalf("not enqueued: %v", r.fk.queued)
	}
	r.fk.inQueue[pr.Number] = false // dropped, no conflict
	r.tick(t)
	if b := r.bead(t, 7); b.Stage != StMergeReady || !queued(b, head) || len(r.fk.queued) != 1 {
		t.Fatalf("a dropped PR without a conflict does not wait: %+v, queued %v", b, r.fk.queued)
	}
	mainTip := r.pushToMain(t, "README.md", "a line someone else landed")
	r.fk.conflict = true
	for i := 0; i < 4 && strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)) == head; i++ {
		r.tick(t)
	}
	if ps := parents(t, r.remote, pr.Head.Ref); len(ps) != 2 || ps[1] != mainTip {
		t.Fatalf("want the base merged in, got parents %v; bead %+v", ps, r.bead(t, 7))
	}
}

// A PR that merged since the PR list was read is not fixed, and not counted as
// merged before GitHub's REST API says so.
func TestMergeQueueAnswers(t *testing.T) {
	r := newRig(t, "auto-merge")
	pr := approvedPR(t, r)
	b, ctx := r.bead(t, 7), context.Background()
	head := &pr.PRState
	b.Stage, b.LastError = StPROpen, ""
	if r.a.gov.inMergeQueue(ctx, b, head) || b.LastError != "" {
		t.Fatalf("a PR outside the queue: %+v", b)
	}
	pr.Merged, pr.State = true, "closed"
	if !r.a.gov.inMergeQueue(ctx, b, head) || b.Stage == StMerged {
		t.Fatalf("a merged PR: %+v", b)
	}
	// GitHub does not answer: hive-lite's own mark decides
	r.fk.queueErr = true
	b.LastError = ""
	if r.a.gov.inMergeQueue(ctx, b, head) {
		t.Fatal("no answer and no mark must not hold the PR")
	}
	b.LastError = queuedMark(pr.Head.SHA)
	if !r.a.gov.inMergeQueue(ctx, b, head) {
		t.Fatal("no answer: a fresh mark must hold the PR")
	}
}

// The PR entered the merge queue while the agent ran: the refused push is a
// wait on the queue, not a failed try.
func TestPushRefusedByMergeQueueCostsNoTry(t *testing.T) {
	for _, why := range []string{"ci", "conflict"} {
		t.Run(why, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			r.fk.mq = true
			pr := approvedPR(t, r)
			head := pr.Head.SHA
			if why == "ci" {
				r.fk.checks[head] = "failure"
			} else {
				r.pushToMain(t, "README.md", "a line someone else landed")
				b := r.bead(t, 7)
				b.Stage, b.LastError = StPROpen, conflictMark(head)
				if err := r.a.store.Save(b); err != nil {
					t.Fatal(err)
				}
			}
			tries := filepath.Join(t.TempDir(), "tries")
			hook := "#!/bin/sh\necho x >> " + tries + "\n" +
				"echo 'error: GH006: Protected branch update failed for refs/heads/" + pr.Head.Ref + ".' >&2\n" +
				"echo '- A pull request for this branch has been added to a merge queue. Branches that are queued for merging cannot be updated. To modify this branch, dequeue the associated pull request.' >&2\nexit 1\n"
			if err := os.WriteFile(filepath.Join(r.remote, "hooks", "pre-receive"), []byte(hook), 0o755); err != nil {
				t.Fatal(err)
			}
			r.tick(t)
			if n, _ := os.ReadFile(tries); string(n) != "x\n" {
				t.Fatalf("want one push, got %q: %+v", n, r.bead(t, 7))
			}
			r.fk.inQueue[pr.Number] = true
			for i := 0; i < 3; i++ {
				if b := r.bead(t, 7); b.Stage != StMergeReady || b.Retries != 0 || b.ConflictRounds != 0 || !queued(b, head) {
					t.Fatalf("the refused push is not a wait on the queue: %+v", b)
				}
				r.clearBackoff(t)
				r.tick(t)
			}
			if n, _ := os.ReadFile(tries); string(n) != "x\n" {
				t.Fatalf("pushed again to the queued branch: %q", n)
			}
		})
	}
}

// pushToMain commits a change to the remote's main, as a human merging
// something else would.
func (r *rig) pushToMain(t *testing.T, file, line string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "other")
	sh(t, filepath.Dir(dir), "git", "clone", "-q", r.remote, dir)
	os.MkdirAll(filepath.Dir(filepath.Join(dir, file)), 0o755)
	f, _ := os.OpenFile(filepath.Join(dir, file), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	fmt.Fprintln(f, line)
	f.Close()
	sh(t, dir, "git", "add", ".")
	sh(t, dir, "git", "-c", "user.name=h", "-c", "user.email=h@h", "commit", "-qm", "other change")
	sh(t, dir, "git", "push", "-q", "origin", "main")
	return strings.TrimSpace(sh(t, dir, "git", "rev-parse", "HEAD"))
}

// approvedPR runs issue 7 to an approved PR with green CI.
func approvedPR(t *testing.T, r *rig) *fakePR {
	t.Helper()
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success")
	r.tick(t) // review
	if b := r.bead(t, 7); b.Verdict != "APPROVE" {
		t.Fatalf("not approved: %+v", b)
	}
	return r.fk.onlyPR()
}

func parents(t *testing.T, remote, ref string) []string {
	return strings.Fields(sh(t, remote, "git", "log", "-1", "--format=%P", ref))
}

func TestConflictRoundMergesBaseIn(t *testing.T) {
	r := newRig(t, "auto-merge")
	pr := approvedPR(t, r)
	oldHead := pr.Head.SHA
	mainTip := r.pushToMain(t, "README.md", "a line someone else landed") // same spot: a real conflict
	r.fk.conflict = true
	for i := 0; i < 4 && strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)) == oldHead; i++ {
		r.tick(t) // merge gate: 405 conflict -> conflict round
	}
	ps := parents(t, r.remote, pr.Head.Ref)
	if len(ps) != 2 || ps[0] != oldHead || ps[1] != mainTip {
		t.Fatalf("want a merge commit of %s and %s, got parents %v", oldHead, mainTip, ps)
	}
	readme := sh(t, r.remote, "git", "show", pr.Head.Ref+":README.md")
	if strings.Contains(readme, "<<<<<<<") || !strings.Contains(readme, "a line someone else landed") {
		t.Fatalf("README after the conflict round:\n%s", readme)
	}
	if b := r.bead(t, 7); b.Stage == StNeedsHuman || b.Escalated {
		t.Fatalf("escalated: %+v", b)
	}
	for _, w := range r.fk.writes {
		if strings.Contains(w, "--force") {
			t.Fatal("force push")
		}
	}
	// the merged head goes through the gate again: CI and a fresh review
	r.fk.conflict = false
	r.fk.syncHeads(t, r.remote, "success")
	r.tick(t)
	r.tick(t)
	if b := r.bead(t, 7); b.Stage != StMerged {
		t.Fatalf("stage %s, last error %q", b.Stage, b.LastError)
	}
}

func TestConflictInOneTableRowMergesByWord(t *testing.T) {
	const row = "| P-1 | Tiling works | pass | cargo:one | The first proof covers tiling. The last proof covers closing. | none |\n"
	const head = "# Ledger\n\n| ID | What | Status | Tests | Notes | Owner |\n|---|---|---|---|---|---|\n"
	edit := func(old, new string) string { return head + strings.Replace(row, old, new, 1) }
	for _, c := range []struct{ name, ours, theirs, want string }{
		{"different sentences", edit("covers tiling.", "covers tiling. Ours adds this."), edit("cargo:one", "cargo:one, cargo:two"),
			head + strings.Replace(strings.Replace(row, "covers tiling.", "covers tiling. Ours adds this.", 1), "cargo:one", "cargo:one, cargo:two", 1)},
		{"the same words", edit("| pass |", "| partial |"), edit("| pass |", "| fail |"), ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			ctx := context.Background()
			dir := filepath.Join(t.TempDir(), "c")
			sh(t, "", "git", "clone", "-q", r.remote, dir)
			commit := func(branch, text string) {
				if err := os.WriteFile(filepath.Join(dir, "LEDGER.md"), []byte(text), 0o644); err != nil {
					t.Fatal(err)
				}
				sh(t, dir, "git", "add", "-A")
				sh(t, dir, "git", "-c", "user.name=x", "-c", "user.email=x@x", "commit", "-qm", branch)
				sh(t, dir, "git", "push", "-q", "origin", "HEAD:refs/heads/"+branch)
			}
			sh(t, dir, "git", "checkout", "-q", "main")
			commit("main", head+row)
			sh(t, dir, "git", "checkout", "-q", "-b", "pr")
			commit("pr", c.ours)
			sh(t, dir, "git", "checkout", "-q", "main")
			commit("main", c.theirs)
			wt, err := r.a.roles.git.Checkout(ctx, "o/r", "pr", "words")
			if err != nil {
				t.Fatal(err)
			}
			defer wt.Remove()
			conflicts, err := wt.MergeIn(ctx, "main")
			if err != nil {
				t.Fatal(err)
			}
			got, _ := os.ReadFile(filepath.Join(wt.Dir, "LEDGER.md"))
			if c.want == "" {
				if len(conflicts) != 1 || !strings.Contains(string(got), "<<<<<<<") {
					t.Fatalf("a real conflict must stay: %v\n%s", conflicts, got)
				}
				return
			}
			if len(conflicts) != 0 || string(got) != c.want {
				t.Fatalf("conflicts %v\n got %q\nwant %q", conflicts, got, c.want)
			}
		})
	}
}

func TestCleanConflictRoundNeedsNoAgent(t *testing.T) {
	r := newRig(t, "auto-merge")
	pr := approvedPR(t, r)
	oldHead := pr.Head.SHA
	mainTip := r.pushToMain(t, "OTHER.md", "unrelated")
	r.fk.conflict = true // GitHub says conflict; git merges it cleanly
	count := func() int {
		rs, _ := r.a.store.Runs(1000)
		return len(rs)
	}
	before := count()
	for i := 0; i < 4 && strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)) == oldHead; i++ {
		r.tick(t)
	}
	if ps := parents(t, r.remote, pr.Head.Ref); len(ps) != 2 || ps[1] != mainTip {
		t.Fatalf("parents %v", ps)
	}
	if after := count(); after != before {
		t.Fatalf("a clean merge ran an agent: %d -> %d runs", before, after)
	}
}

func TestDeciderMergeClearsPendingDirection(t *testing.T) {
	// A ruling to merge used to leave an earlier DIRECT pending: the next
	// tick asked for another fix round and escalated seconds after queueing.
	r := withDecider(newRig(t, "auto-merge", `DECISION_JSON={"decision":"MERGE","keep_issue_open":true,"rationale":"Sound; part of the issue.","evidence":[{"kind":"file","ref":"README.md:1","claim":"the readme the issue is about"}]}`))
	pr := approvedPR(t, r)
	r.fk.mq = true
	b := r.bead(t, 7)
	b.Stage, b.DecideWhy, b.Decisions, b.Retries = StNeedsHuman, "3 rounds did not converge", 2, 3
	b.Direction, b.DirectionPending = "Edit the PR body.", true
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.tick(t) // decider: MERGE -> enqueued
	r.tick(t)
	r.tick(t)
	b = r.bead(t, 7)
	if b.Escalated || hasLabel(r.fk.issues[7].Labels, "hive/needs-human") || b.DirectionPending {
		t.Fatalf("escalated after a MERGE ruling: %+v\n%s", b, comments(r, 7))
	}
	if len(r.fk.queued) != 1 {
		t.Fatalf("queued: %v", r.fk.queued)
	}
	r.fk.mu.Lock()
	body := r.fk.prs[pr.Number].Body
	r.fk.mu.Unlock()
	if !strings.Contains(body, "Refs #7") || closingRE(7).MatchString(body) {
		t.Fatalf("keep_issue_open: body still closes the issue:\n%s", body)
	}
}

func TestDeciderPromptStatesWorkerLimits(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "PROMPT_LOG="+log))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t) // worker: no change
	r.clearBackoff(t)
	r.tick(t) // decider
	b, _ := os.ReadFile(log)
	for _, want := range []string{"NO forge access", "keep_issue_open", "Never DIRECT a rebase"} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("decider prompt lacks %q", want)
		}
	}
}

func TestOutageKinds(t *testing.T) {
	for _, c := range []struct {
		res  StepResult
		want bool
	}{
		{StepResult{Status: api.StepCancelled, Err: errors.New("cancelled")}, true},
		{StepResult{Status: api.StepBackendError, Err: errors.New("x")}, true},
		{StepResult{Idle: true, Status: api.StepSucceeded, Err: errors.New("watchdog")}, true},
		{StepResult{Err: errors.New("never started")}, true},
		{StepResult{Status: api.StepTimeout, Err: errors.New("timeout")}, false},
		{StepResult{Status: api.StepSchemaMismatch, Err: errors.New("bad json")}, false},
	} {
		if got := outage(c.res); got != c.want {
			t.Errorf("outage(%+v) = %v", c.res, got)
		}
	}
}

func TestKeepIssueOpenRegexp(t *testing.T) {
	re := closingRE(12)
	for in, want := range map[string]bool{"Closes #12": true, "fixes: #12": true, "Resolved #12": true, "Closes #123": false, "Refs #12": false} {
		if re.MatchString(in) != want {
			t.Errorf("%q: want %v", in, want)
		}
	}
}

func TestWorktreeSurvivesMirrorRefresh(t *testing.T) {
	// Another run's fetch --prune used to delete this run's local job/*
	// branch, leaving HEAD unborn ("You do not have the initial commit yet").
	r := newRig(t, "auto-merge")
	g := r.a.roles.git
	ctx := context.Background()
	wt, err := g.Checkout(ctx, "o/r", "main", "one")
	if err != nil {
		t.Fatal(err)
	}
	defer wt.Remove()
	r.pushToMain(t, "OTHER.md", "x")
	if _, err := g.mirror(ctx, "o/r"); err != nil { // what a concurrent run does
		t.Fatal(err)
	}
	if conflicts, err := wt.MergeIn(ctx, "main"); err != nil || len(conflicts) != 0 {
		t.Fatalf("merge after a refresh: %v %v", conflicts, err)
	}
	if wt.Head(ctx) != wt.Base {
		t.Fatalf("HEAD moved or is unborn: %q vs %q", wt.Head(ctx), wt.Base)
	}
}

func TestConflictRoundAcceptsOursWhenTreeMatchesBranch(t *testing.T) {
	r := newRig(t, "auto-merge")
	ctx := context.Background()

	branchDir := filepath.Join(t.TempDir(), "branch")
	sh(t, filepath.Dir(branchDir), "git", "clone", "-q", r.remote, branchDir)
	if err := os.WriteFile(filepath.Join(branchDir, "README.md"), []byte("branch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sh(t, branchDir, "git", "add", "README.md")
	sh(t, branchDir, "git", "-c", "user.name=b", "-c", "user.email=b@b", "commit", "-qm", "branch change")
	sh(t, branchDir, "git", "push", "-q", "origin", "HEAD:refs/heads/feature")

	baseDir := filepath.Join(t.TempDir(), "base")
	sh(t, filepath.Dir(baseDir), "git", "clone", "-q", r.remote, baseDir)
	if err := os.WriteFile(filepath.Join(baseDir, "README.md"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sh(t, baseDir, "git", "add", "README.md")
	sh(t, baseDir, "git", "-c", "user.name=b", "-c", "user.email=b@b", "commit", "-qm", "base change")
	sh(t, baseDir, "git", "push", "-q", "origin", "main")
	mainTip := strings.TrimSpace(sh(t, baseDir, "git", "rev-parse", "HEAD"))

	aborted, err := r.a.roles.git.Checkout(ctx, "o/r", "feature", "aborted")
	if err != nil {
		t.Fatal(err)
	}
	defer aborted.Remove()
	if _, err := aborted.MergeIn(ctx, "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.a.roles.git.run(ctx, aborted.Dir, "merge", "--abort"); err != nil {
		t.Fatal(err)
	}
	if _, err := aborted.Accept(ctx, nil); err == nil {
		t.Fatal("Accept after aborting the merge succeeded")
	}
	if got := aborted.Head(ctx); got != aborted.Base {
		t.Fatalf("HEAD moved after aborted merge: %q, want %q", got, aborted.Base)
	}

	plain, err := r.a.roles.git.Checkout(ctx, "o/r", "feature", "plain")
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Remove()
	if _, err := plain.Accept(ctx, nil); !errors.Is(err, errNoChange) {
		t.Fatalf("outside merge, empty change error = %v, want %v", err, errNoChange)
	}

	wt, err := r.a.roles.git.Checkout(ctx, "o/r", "feature", "conflict")
	if err != nil {
		t.Fatal(err)
	}
	defer wt.Remove()
	conflicts, err := wt.MergeIn(ctx, "main")
	if err != nil || len(conflicts) != 1 || conflicts[0] != "README.md" {
		t.Fatalf("MergeIn = %v, %v; want README.md conflict", conflicts, err)
	}

	marked, err := r.a.roles.git.Checkout(ctx, "o/r", "feature", "markers")
	if err != nil {
		t.Fatal(err)
	}
	defer marked.Remove()
	if _, err := marked.MergeIn(ctx, "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := marked.Accept(ctx, nil); err == nil || !strings.Contains(err.Error(), "conflict markers left in: README.md") {
		t.Fatalf("Accept with unresolved markers = %v", err)
	}

	if err := os.WriteFile(filepath.Join(wt.Dir, "README.md"), []byte("branch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := r.a.roles.git.run(ctx, wt.Dir, "add", "README.md"); err != nil {
		t.Fatal(err)
	}
	tree, err := r.a.roles.git.run(ctx, wt.Dir, "write-tree")
	if err != nil {
		t.Fatal(err)
	}
	baseTree := strings.TrimSpace(sh(t, wt.Dir, "git", "rev-parse", wt.Base+"^{tree}"))
	if strings.TrimSpace(tree) != baseTree {
		t.Fatalf("resolved tree %s differs from branch tree %s", strings.TrimSpace(tree), baseTree)
	}
	if _, err := wt.Accept(ctx, nil); err != nil {
		t.Fatalf("Accept branch-side resolution: %v", err)
	}
	if err := wt.Commit(ctx, "merge base"); err != nil {
		t.Fatal(err)
	}
	gotParents := strings.Fields(sh(t, wt.Dir, "git", "log", "-1", "--format=%P", "HEAD"))
	if len(gotParents) != 2 || gotParents[0] != wt.Base || gotParents[1] != mainTip {
		t.Fatalf("merge parents = %v, want %s %s", gotParents, wt.Base, mainTip)
	}
}

// A decider that is out of usage waits for it and keeps all its rulings.
func TestDeciderWaitsOutUsageLimit(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", "WORKER_FAIL=boom"))
	until := time.Now().Add(2 * time.Hour)
	r.a.roles.coolMu.Lock()
	r.a.roles.cool["judge"] = until
	r.a.roles.coolMu.Unlock()
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Body: "y", Labels: []Label{{"hive/actionable"}}}
	for i := 0; i < 5; i++ { // the worker fails its tries; then the decider is wanted
		r.tick(t)
		if b := r.bead(t, 7); b.DecideWhy == "" {
			r.clearBackoff(t)
		}
	}
	b := r.bead(t, 7)
	if b.DecideWhy == "" || b.Escalated || b.Decisions != 0 || b.BackoffUntil < until.Unix()-1 {
		t.Fatalf("a usage limit cost a ruling or did not wait for it: %+v", b)
	}
}

// The shared build cache: one rustup and cargo home, a target dir per repo,
// and the directory to mount; nothing without a cache_dir.
func TestCacheEnv(t *testing.T) {
	dir := t.TempDir()
	s := &Sandbox{cfg: &Config{}}
	env := map[string]string{}
	if m, err := s.cacheEnv("tuna-os/compass", env); err != nil || m != "" || len(env) != 0 {
		t.Fatalf("no cache_dir: mount %q env %v err %v", m, env, err)
	}
	s.cfg.Sandbox.CacheDir = dir
	m, err := s.cacheEnv("tuna-os/compass", env)
	if err != nil || m != dir {
		t.Fatalf("mount %q err %v", m, err)
	}
	want := map[string]string{
		"RUSTUP_HOME":      dir + "/rustup",
		"CARGO_HOME":       dir + "/cargo",
		"CARGO_TARGET_DIR": dir + "/target/tuna-os_compass",
		"GOMODCACHE":       dir + "/gomod",
		"GOCACHE":          dir + "/gobuild",
		// GOPATH too: Go's checksum database (GOPATH/pkg/sumdb) landed in the
		// plumber's checkout, $HOME being the worktree (2026-12-18 21:42)
		"GOPATH": dir + "/gopath",
	}
	for k, v := range want {
		if env[k] != v {
			t.Errorf("%s = %q, want %q", k, env[k], v)
		}
		if fi, err := os.Stat(v); err != nil || !fi.IsDir() {
			t.Errorf("%s: %v", v, err)
		}
	}
}

func TestCacheDirMustBeAbsolute(t *testing.T) {
	c := &Config{}
	c.Forge.Type = "github"
	c.Forge.Repos = []string{"o/r"}
	c.Sandbox.CacheDir = "relative/cache"
	if err := c.validate(); err == nil || !strings.Contains(err.Error(), "cache_dir") {
		t.Fatalf("relative cache_dir accepted: %v", err)
	}
}

// In the podman sandbox the worker learns what it can run, and that a missing
// tool is a reason to do the part it can, not to stop.
func TestWorkerPromptDescribesSandbox(t *testing.T) {
	r := newRig(t, "auto-merge")
	if r.a.roles.envNote() != "" {
		t.Fatal("local engine got the runner image's description")
	}
	r.a.cfg.Sandbox.Engine = "podman"
	note := r.a.roles.envNote()
	for _, want := range []string{"cargo", "libadwaita", "soffice", "no\\npodman"} {
		if !strings.Contains(note, strings.ReplaceAll(want, "\\n", "\n")) {
			t.Errorf("env note lacks %q", want)
		}
	}
	if !strings.Contains(workerRules, "let the PR's CI run it") {
		t.Error("worker rules do not ask for the part it can do")
	}
}

// GitHub can still say "conflict" after a round merged the base in. The next
// round must see the base is already there and push nothing (compass#539 got
// an empty second merge commit), then merge once GitHub catches up.
func TestStaleConflictAddsNoEmptyMerge(t *testing.T) {
	r := newRig(t, "auto-merge")
	pr := approvedPR(t, r)
	oldHead := pr.Head.SHA
	r.pushToMain(t, "OTHER.md", "unrelated")
	r.fk.conflict = true
	for i := 0; i < 4 && strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)) == oldHead; i++ {
		r.tick(t)
	}
	merged := strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref))
	if merged == oldHead {
		t.Fatal("no conflict round")
	}
	r.fk.syncHeads(t, r.remote, "success") // CI green on the merged head; GitHub still says conflict
	for i := 0; i < 6; i++ {
		r.tick(t)
		r.clearBackoff(t)
	}
	if now := strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)); now != merged {
		t.Fatalf("a stale conflict pushed again: %s -> %s (parents %v)", merged, now, parents(t, r.remote, pr.Head.Ref))
	}
	r.fk.conflict = false
	r.tick(t)
	r.clearBackoff(t)
	r.tick(t)
	if b := r.bead(t, 7); b.Stage != StMerged {
		t.Fatalf("stage %s, last error %q", b.Stage, b.LastError)
	}
}

// A PR that does part of an issue must not close it (hive#37 closed after 8 of
// 670 findings), and once it merges the issue gets its next part instead of
// holding a slot forever.
func TestPartialPRLeavesIssueOpenAndContinues(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r := newRig(t, "auto-merge", "WORKER_PARTIAL=1", "PROMPT_LOG="+log)
	defer func(g time.Duration) { nextPartGrace = g }(nextPartGrace)
	nextPartGrace = 0
	pr := approvedPR(t, r)
	if strings.Contains(pr.Body, "Closes #7") || !strings.Contains(pr.Body, "Refs #7") {
		t.Fatalf("a partial PR closes the issue:\n%s", pr.Body)
	}
	first := pr.Number
	for i := 0; i < 4 && r.bead(t, 7).Stage != StMerged; i++ {
		r.tick(t)
	}
	if b := r.bead(t, 7); b.Stage != StMerged {
		t.Fatalf("not merged: %+v", b)
	}
	for i := 0; i < 3 && r.bead(t, 7).PR == first; i++ {
		r.tick(t) // grace, then the next part: a new worker run and PR
		r.clearBackoff(t)
	}
	b := r.bead(t, 7)
	if b.PR == first || b.PR == 0 || b.Stage == StMerged {
		t.Fatalf("no next part: %+v", b)
	}
	p, _ := os.ReadFile(log)
	if !strings.Contains(string(p), fmt.Sprintf("the last was #%d", first)) {
		t.Fatal("the next part's prompt does not name the merged PR")
	}
}

// A merged PR whose issue GitHub closed is done: no next part.
func TestMergedAndClosedIssueIsDone(t *testing.T) {
	r := newRig(t, "auto-merge")
	defer func(g time.Duration) { nextPartGrace = g }(nextPartGrace)
	nextPartGrace = 0
	approvedPR(t, r)
	for i := 0; i < 4 && r.bead(t, 7).Stage != StMerged; i++ {
		r.tick(t)
	}
	r.fk.mu.Lock()
	delete(r.fk.issues, 7) // GitHub closed it: it leaves the actionable list
	r.fk.mu.Unlock()
	for i := 0; i < 3; i++ {
		r.tick(t)
		r.clearBackoff(t)
	}
	if b := r.bead(t, 7); b.Stage != StMerged {
		t.Fatalf("a closed issue started again: %+v", b)
	}
}

// tunaOS#5242: a failing required check past the first 100 check runs read as
// green, the decider ruled MERGE and the merge gate asked again every tick.
func TestCIReadsEveryCheckRunPage(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.checks["abc"] = "failure-on-page-2"
	ci, err := r.a.forge.CIState(context.Background(), "o/r", "abc")
	if err != nil || ci.State != "failure" || len(ci.Failed) != 1 || ci.Failed[0].Name != "Lint" {
		t.Fatalf("CI over two pages: %+v %v", ci, err)
	}
}

// Every ruling except ESCALATE cites evidence, and hive-lite checks it before
// acting: a ruling that rests on a missing file, a false "merged" or a check
// result that is not so is rejected and counts as a failed ruling.
func TestDeciderEvidenceIsChecked(t *testing.T) {
	for name, tc := range map[string]struct {
		evidence string
		ok       bool
	}{
		"file and line":  {`[{"kind":"file","ref":"README.md:1","claim":"x"}]`, true},
		"no evidence":    {`[]`, false},
		"missing file":   {`[{"kind":"file","ref":"src/gone.rs","claim":"x"}]`, false},
		"line too far":   {`[{"kind":"file","ref":"README.md:9999","claim":"x"}]`, false},
		"escapes repo":   {`[{"kind":"file","ref":"../../etc/passwd","claim":"x"}]`, false},
		"bad commit":     {`[{"kind":"commit","ref":"deadbeefdeadbeef","claim":"x"}]`, false},
		"missing issue":  {`[{"kind":"issue","ref":"#404","claim":"x"}]`, false},
		"existing issue": {`[{"kind":"issue","ref":"#7","claim":"this one"}]`, true},
	} {
		t.Run(name, func(t *testing.T) {
			r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1",
				`DECISION_JSON={"decision":"CLOSE_ISSUE","close_reason":"completed","rationale":"Done.","evidence":`+tc.evidence+`}`))
			r.fk.issues[7] = &Issue{Number: 7, Title: "Old", Body: "done already", Labels: []Label{{"hive/actionable"}}}
			r.tick(t)
			r.clearBackoff(t)
			r.tick(t)
			b := r.bead(t, 7)
			if closed := r.fk.closed[7] != ""; closed != tc.ok {
				t.Fatalf("closed=%v, want %v (stage %s, last error %q)", closed, tc.ok, b.Stage, b.LastError)
			}
			if !tc.ok && (b.Decisions != 0 || !strings.Contains(b.LastError, "evidence")) {
				t.Fatalf("a rejected ruling must say why and cost no ruling: %+v", b)
			}
			if tc.ok && !strings.Contains(comments(r, 7), "evidence (checked by hive-lite)") {
				t.Fatalf("ruling comment lacks the evidence:\n%s", comments(r, 7))
			}
		})
	}
}

// A check result that is not so: "passed" for a failing check.
func TestDeciderCheckEvidence(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	pr := r.fk.onlyPR()
	r.fk.checks[pr.Head.SHA] = "failure"
	b := r.bead(t, 7)
	wt := &Worktree{Dir: r.remote, g: r.a.roles.git}
	ps := &PRState{}
	ps.Number = pr.Number
	ps.Head.SHA = pr.Head.SHA
	for claim, ok := range map[string]bool{"passed": false, "failed": true, "is green": false} {
		d := &Decision{Decision: "MERGE", Evidence: []Evidence{{Kind: "check", Ref: "test", Claim: claim}}}
		err := r.a.roles.checkEvidence(context.Background(), b, ps, wt, d)
		if (err == nil) != ok {
			t.Errorf("claim %q on a failing check: err %v", claim, err)
		}
	}
	d := &Decision{Decision: "MERGE", Evidence: []Evidence{{Kind: "check", Ref: "lint", Claim: "passed"}}}
	if err := r.a.roles.checkEvidence(context.Background(), b, ps, wt, d); err == nil {
		t.Error("a check that does not exist was accepted")
	}
}

// #157: a true claim about an open PR was rejected because the word "merged"
// described something else in it. A claim that calls the cited PR open may do
// that; one that says it is merged, or does not say whose merge it means, may not.
func TestDecider_checkEvidenceMergedClaims(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	open := *r.fk.onlyPR()
	open.Number, open.Merged = 204, false
	r.fk.prs[204] = &open
	merged := open
	merged.Number, merged.Merged = 205, true
	r.fk.prs[205] = &merged
	b := r.bead(t, 7)
	wt := &Worktree{Dir: r.remote, g: r.a.roles.git}
	check := func(ref, claim string) error {
		d := &Decision{Decision: "RUN", Evidence: []Evidence{{Kind: "pr", Ref: ref, Claim: claim}}}
		return r.a.roles.checkEvidence(context.Background(), b, nil, wt, d)
	}
	for _, claim := range []string{
		"Open PR that splits the RUN budget into a failure-streak count (maxRuns 2) and a per-item cap of 6 (maxRunAttempts), and resets the streak after a distinct green or cancelled run or a merged PR.",
		"open",
		"unmerged",
		"#204 is not merged",
		"#204 is not yet merged",
		"PR #204 hasn't been merged",
		"#204 is open and counts merged PRs",
		"#204 is still open; it changes the merged-PR streak",
		"Draft PR that reads the merged state from the forge",
		"Open PR that resets the count when a PR was merged",
		"The fix would be merged by the gate when it is green",
		"#204 can be merged now: every check passed",
		"#204 can't be merged until CI is green",
		"PR #204 wasn't merged",
		"Open PR #204 that resets the streak after a merged PR",
		"Open PR that closes #7 once merged",
		"Open PR that closes the item when merged",
		"Open PR that closes #7 when it is merged",
		"Open PR that resets after a closed or merged PR",
		"Open PR that counts open and merged PRs",
		"Open PR that conflicts with a merged PR",
		"Open PR superseded by a merged PR",
		"Open PR that needs to skip already merged PRs",
		"Open PR that follows up on #205, which was merged yesterday",
		"Open PR that builds on merged #205",
		"Open PR, follow-up to merged PR #205",
		"Open PR that reverts #205 (merged)",
		"Open PR; #205 is already merged",
		"Open PR; #205 and #206 are merged",
		"Open PR that can land once #205 is merged",
		"Open PR that is blocked until #205 is merged",
		`Open PR that accepts a claim with the word "merged" in it`,
		"Open PR that reverts merged PRs #205 and #206",
	} {
		if err := check("#204", claim); err != nil {
			t.Errorf("true claim %q on an open PR: %v", claim, err)
		}
	}
	for _, claim := range []string{ // false, or not clear, about an open PR
		"merged",
		"#204 is merged",
		"Merged PR that adds X",
		"PR #204 was merged on main",
		"merged in #204",
		"A merged PR that adds X",
		"#204 is a merged PR",
		"#204, a merged PR, adds X",
		"#204 is one of the merged PRs",
		"#204 and #205 are merged PRs",
		"Fixed by a merged PR",
		"One of the day's merged PRs, including #204",
		"#204 (merged)",
		"Open PR that a maintainer merged",
		"Fixed after a merged PR (#204)",
		"After #204 was merged, main is green",
		"#204 closed #7 when merged",
		"Merged PR that resets the streak after a merged PR",
		"Merged PR that keeps the file open",
		"#204 is not a draft: it is merged",
		"Not merged at first, #204 is merged now",
		"Open PR, now merged",
		"Open PR, now a merged PR",
		"Open PR that was merged on main",
		"Open issue #7 was fixed by a merged PR",
		"#204 was open and is a merged PR",
		// Without "Open PR" at its start, a claim does not say whose merge it means.
		"Resets the streak after a merged PR",
		"Counts merged PRs per day",
		"Closes #7 once merged",
		// A conditional word after a past-tense verb tells of a merge.
		"#204 closed #7 once merged",
		"#204 fixed main once merged",
		"Main went green once the PR merged",
		"The bug stopped once it merged",
		"The regression was fixed once this PR merged",
		"Open PR that closed #7 once merged",
		"Open PR; main went green once it merged",
		"Open PR; once merged, it fixed main",
		// Merged PRs that take in the cited one.
		"#204 is one of several merged PRs",
		"#204 is one of two merged PRs",
		"#204 is one of today's merged PRs",
		"#204 is in the list of merged PRs",
		"#204 belongs to the merged PRs",
		"#204 landed with the other merged PRs",
		"Fixed by merged PRs #205 and #204",
		"The fix shipped in the merged PRs (#205, #204)",
		"Main is fixed by the merged PRs",
		"The fix is in the recently merged PRs",
		"Open PR, one of several merged PRs",
		"Open PR that belongs to the merged PRs",
		"Open PR that counts merged PRs, including this one",
		"Open PR that counts merged PRs #205 and #204",
		// Not merged at one time, merged later.
		"#204 wasn't merged until yesterday",
		"#204 was not merged until yesterday",
		"#204 hadn't been merged before Monday but is now",
		"#204 wasn't merged at first, but is now",
		"#204 wasn't merged by hand but by the queue",
		"#204 could not be merged until yesterday",
		"#204 should be merged by now",
		// The cited PR changed state after the "open".
		"Open PR in the merged state",
		"Open PR until yesterday; in the merged state now",
		"Open PR until yesterday; closes #7 once merged",
		"Draft PR turned into a merged PR",
		"Open PR which ended up a merged PR",
		"Open PR that has the merged label",
		// Another PR's number does not carry the cited PR's merge.
		"Open PR; #205 and #204 are merged",
		"Open PR; #205 is merged and so is #204, a merged PR",
		"Open PR that fixes #205 is merged",
		"Open PR that fixes #7 and #205 is merged",
		"Open PR for #205, merged yesterday",
		"Open PR, merged in #205",
		"Open PR that fixes #7 (now merged)",
	} {
		err := check("#204", claim)
		if err == nil {
			t.Errorf("false claim %q on an open PR was accepted", claim)
			continue
		}
		if !strings.Contains(err.Error(), "the claim says merged, but it is not") {
			t.Errorf("claim %q: rejection %v", claim, err)
		}
		if err := check("#205", claim); err != nil {
			t.Errorf("claim %q on a merged PR: %v", claim, err)
		}
	}

	// The rejection names the wording, and the note says how to rephrase it.
	err := check("#204", "Adds a streak count to the governor. PR #204 was merged on main yesterday.")
	if err == nil || !strings.Contains(err.Error(), `(wording "PR #204 was merged on main yesterday.")`) {
		t.Fatalf("rejection does not name the wording: %v", err)
	}
	if n := rejectedNote(err.Error()); !strings.Contains(n, `begin the claim with "Open PR"`) {
		t.Errorf("no hint on how to rephrase: %s", n)
	}
}

// A commit status (a DCO bot, external CI) is a check the decider may cite.
func TestDeciderCheckEvidenceCommitStatus(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	pr := r.fk.onlyPR()
	r.fk.statuses = map[string][]commitStatus{pr.Head.SHA: {
		{Context: "dco", State: "failure", TargetURL: "https://dco.example/1"},
		{Context: "ext", State: "error"},
		{Context: "ok", State: "success"},
	}}
	b := r.bead(t, 7)
	wt := &Worktree{Dir: r.remote, g: r.a.roles.git}
	ps := &PRState{}
	ps.Number = pr.Number
	ps.Head.SHA = pr.Head.SHA
	for _, tc := range []struct {
		ref, claim string
		ok         bool
	}{
		{"dco", "dco failed", true},
		{"ext", "failed", true}, // error counts as failed
		{"dco", "dco passed", false},
		{"ok", "passed", true},
		{"ok", "failed", false},
		{"nope", "failed", false},
	} {
		e := Evidence{Kind: "check", Ref: tc.ref, Claim: tc.claim}
		d := &Decision{Decision: "MERGE", Evidence: []Evidence{e}}
		err := r.a.roles.checkEvidence(context.Background(), b, ps, wt, d)
		if (err == nil) != tc.ok {
			t.Errorf("%s %q: err %v, want ok=%v", tc.ref, tc.claim, err, tc.ok)
		}
		if tc.ok && tc.ref == "dco" && d.Evidence[0].URL != "https://dco.example/1" {
			t.Errorf("url = %q", d.Evidence[0].URL)
		}
	}
}

// A restart (deploy) cuts in-flight runs short. That must not cost the item
// one of its tries: a busy spoke could otherwise never be redeployed safely.
func TestShutdownCostsNoTry(t *testing.T) {
	r := newRig(t, "auto-merge", "WORKER_SLEEP=5")
	r.fk.issues[4] = &Issue{Number: 4, Title: "x", Labels: []Label{{"hive/actionable"}}}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(700 * time.Millisecond); cancel() }()
	r.a.gov.Tick(ctx)
	deadline := time.Now().Add(10 * time.Second)
	for r.a.gov.running(r.bead(t, 4).ID) && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	b := r.bead(t, 4)
	if b.Retries != 0 || b.Stage != StActionable || !strings.Contains(b.LastError, "restart") {
		t.Fatalf("after a shutdown: %+v", b)
	}
}

// GitHub's 405 "Base branch was modified" means main moved under the merge.
// A decider MERGE that hits it must not use up a ruling (spindle#1022 was
// escalated after this); the merge is simply tried again.
func TestDeciderMergeRetriesWhenBaseMoved(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", `DECISION_JSON={"decision":"MERGE","rationale":"Sound.","evidence":[{"kind":"file","ref":"README.md","claim":"x"}]}`))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success")
	r.fk.baseMoved = 2
	b := r.bead(t, 7)
	b.Stage, b.DecideWhy = StNeedsHuman, "test: rule on it"
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 8 && r.bead(t, 7).Stage != StMerged; i++ {
		r.tick(t) // one ruling; the refused merges are retried by the merge gate
		r.clearBackoff(t)
	}
	if b := r.bead(t, 7); b.Stage != StMerged || b.Decisions != 1 {
		t.Fatalf("want merged after one ruling, got stage %s decisions %d (%s)", b.Stage, b.Decisions, b.LastError)
	}
}

// GitHub's 409 "Head branch was modified": a fix round pushed while the
// decider ruled. Not the decider's fault, so no ruling is used up
// (spindle#1069 was escalated after this); the head is looked at again.
func TestDeciderMergeRetriesWhenHeadMoved(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", `DECISION_JSON={"decision":"MERGE","rationale":"Sound.","evidence":[{"kind":"file","ref":"README.md","claim":"x"}]}`))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success")
	r.fk.headMoved = 1
	b := r.bead(t, 7)
	b.Stage, b.DecideWhy = StNeedsHuman, "test: rule on it"
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.tick(t)
	if b := r.bead(t, 7); b.Decisions != 1 || b.Escalated { // the ruling itself, not the refused merge
		t.Fatalf("a moved head used up a ruling: decisions %d escalated %v (%s)", b.Decisions, b.Escalated, b.LastError)
	}
}

// Only the newest run of each check counts: a cancelled attempt that a
// re-run replaced is not a failure, and a pass that a re-run replaced is not
// a pass.
func TestCIUsesLatestRunOfEachCheck(t *testing.T) {
	r := newRig(t, "auto-merge")
	for mode, want := range map[string]string{"rerun-green": "success", "rerun-red": "failure"} {
		r.fk.checks["abc"+mode] = mode
		ci, err := r.a.forge.CIState(context.Background(), "o/r", "abc"+mode)
		if err != nil || ci.State != want {
			t.Errorf("%s: state %q (err %v), want %s", mode, ci.State, err, want)
		}
	}
}

// Required checks that have not reported are a wait, and rules that cannot be
// read are a wait too. HeadState also records failures from non-required checks
// for the stricter merge gate.
func TestCIGatesOnRequiredChecks(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.required = []string{"Lint"}
	for mode, want := range map[string]string{"matrix": "success", "matrix-lint-red": "failure", "matrix-no-lint": "pending"} {
		r.fk.checks["sha-"+mode] = mode
		ci, err := r.a.forge.CIState(context.Background(), "o/r", "sha-"+mode)
		if err != nil || ci.State != want {
			t.Errorf("%s: state %q (err %v), want %s", mode, ci.State, err, want)
		}
		if mode == "matrix" && ci.HeadState != "failure" {
			t.Errorf("%s: head state %q, want failure", mode, ci.HeadState)
		}
	}
	// no required checks: every check counts, as before
	r2 := newRig(t, "auto-merge")
	r2.fk.checks["m"] = "matrix"
	if ci, _ := r2.a.forge.CIState(context.Background(), "o/r", "m"); ci.State != "failure" {
		t.Errorf("without rules a failing check must block, got %s", ci.State)
	}
	// unreadable rules: wait
	r3 := newRig(t, "auto-merge")
	r3.fk.rulesErr = true
	r3.fk.checks["m"] = "success"
	if ci, _ := r3.a.forge.CIState(context.Background(), "o/r", "m"); ci.State != "pending" {
		t.Errorf("unreadable rules must be a wait, got %s", ci.State)
	}
}

func TestMergeGateWaitsForEveryHeadCheck(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  *CheckRun
	}{
		{name: "missing"},
		{name: "queued", run: &CheckRun{Name: "optional", Status: "queued"}},
		{name: "in progress", run: &CheckRun{Name: "optional", Status: "in_progress"}},
		{name: "failed", run: &CheckRun{Name: "optional", Status: "completed", Conclusion: "failure"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			pr := approvedPR(t, r)
			r.fk.required = []string{"test"}
			r.a.forge.req = nil
			r.fk.checkRuns = map[string][]CheckRun{}
			if tc.run == nil {
				delete(r.fk.checks, pr.Head.SHA)
			} else {
				r.fk.checkRuns[pr.Head.SHA] = []CheckRun{
					{Name: "test", Status: "completed", Conclusion: "success"},
					*tc.run,
				}
			}
			b := r.bead(t, 7)
			b.Stage, b.HeadSHA, b.ReviewSHA, b.Verdict = StMergeReady, pr.Head.SHA, pr.Head.SHA, "APPROVE"
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}

			r.a.gov.mergeGate(context.Background())
			if pr.Merged {
				t.Fatalf("merged with %s check on the head", tc.name)
			}
		})
	}
}

// A repo in required_checks_only merges past its advisory checks, never past a
// required one; elsewhere a red check holds the merge unless the base branch
// is red on it too.
func TestMergeGateAdvisoryChecks(t *testing.T) {
	done := func(name, conclusion string) CheckRun {
		return CheckRun{Name: name, Status: "completed", Conclusion: conclusion}
	}
	for _, tc := range []struct {
		name   string
		listed bool
		head   []CheckRun
		base   []CheckRun
		want   bool
	}{
		{name: "listed, advisory failed", listed: true, head: []CheckRun{done("test", "success"), done("lane", "failure")}, want: true},
		{name: "listed, advisory running", listed: true, head: []CheckRun{done("test", "success"), {Name: "lane", Status: "in_progress"}}, want: true},
		{name: "listed, required failed", listed: true, head: []CheckRun{done("test", "failure"), done("lane", "success")}},
		{name: "listed, required running", listed: true, head: []CheckRun{{Name: "test", Status: "in_progress"}, done("lane", "success")}},
		{name: "listed, required missing", listed: true, head: []CheckRun{done("lane", "success")}},
		{name: "not listed, red on base too", head: []CheckRun{done("test", "success"), done("lane", "failure")}, base: []CheckRun{done("lane", "failure")}, want: true},
		{name: "not listed, one of two red on base", head: []CheckRun{done("test", "success"), done("lane", "failure"), done("own", "failure")}, base: []CheckRun{done("lane", "failure")}},
		{name: "not listed, required red on base too", head: []CheckRun{done("test", "failure")}, base: []CheckRun{done("test", "failure")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			pr := approvedPR(t, r)
			if tc.listed {
				r.a.cfg.Governor.RequiredChecksOnly = []string{"O/R"}
			}
			r.fk.required = []string{"test"}
			r.a.forge.req = nil
			r.fk.checkRuns = map[string][]CheckRun{pr.Head.SHA: tc.head, "main": tc.base}
			b := r.bead(t, 7)
			b.Stage, b.HeadSHA, b.ReviewSHA, b.Verdict = StMergeReady, pr.Head.SHA, pr.Head.SHA, "APPROVE"
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
			r.a.gov.mergeGate(context.Background())
			if pr.Merged != tc.want {
				t.Fatalf("merged = %v, want %v (%s)", pr.Merged, tc.want, r.bead(t, 7).LastError)
			}
		})
	}
}

func TestMergeGateRequiresE2EProofForLabelledPRs(t *testing.T) {
	for _, label := range []string{"needs-e2e", "e2e-proof-required"} {
		for _, tc := range []struct {
			name string
			run  *CheckRun
			want bool
		}{
			{name: "missing"},
			{name: "pending", run: &CheckRun{Name: "e2e-proof-gate", Status: "in_progress"}},
			{name: "failed", run: &CheckRun{Name: "e2e-proof-gate", Status: "completed", Conclusion: "failure"}},
			{name: "passed", run: &CheckRun{Name: "e2e-proof-gate", Status: "completed", Conclusion: "success"}, want: true},
		} {
			t.Run(label+"/"+tc.name, func(t *testing.T) {
				r := newRig(t, "auto-merge")
				pr := approvedPR(t, r)
				pr.Labels = append(pr.Labels, Label{Name: label})
				r.fk.checkRuns = map[string][]CheckRun{}
				r.fk.checkRuns[pr.Head.SHA] = []CheckRun{{Name: "test", Status: "completed", Conclusion: "success"}}
				if tc.run != nil {
					r.fk.checkRuns[pr.Head.SHA] = append(r.fk.checkRuns[pr.Head.SHA], *tc.run)
				}
				b := r.bead(t, 7)
				b.Stage, b.HeadSHA, b.ReviewSHA, b.Verdict = StMergeReady, pr.Head.SHA, pr.Head.SHA, "APPROVE"
				if err := r.a.store.Save(b); err != nil {
					t.Fatal(err)
				}

				r.a.gov.mergeGate(context.Background())
				if pr.Merged != tc.want {
					t.Fatalf("merged = %v, want %v", pr.Merged, tc.want)
				}
			})
		}
	}
}

// The decider is told the exact names of the checks that gate the merge, and
// why its last ruling's evidence was rejected, so it cites a real check.
func TestDeciderSeesCheckNamesAndRejection(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.required = []string{"hive-lite-test"}
	r.fk.checkRuns = map[string][]CheckRun{}
	r.fk.checkRuns["s"] = []CheckRun{{
		Name: "Pipelines as Code CI / hive-lite-test", Status: "completed", Conclusion: "cancelled",
	}}
	ci, err := r.a.forge.CIState(context.Background(), "o/r", "s")
	if err != nil {
		t.Fatal(err)
	}
	if ci.State != "pending" {
		t.Fatalf("missing required check state = %q, want pending", ci.State)
	}
	if n := ciNote(ci); !strings.Contains(n, "hive-lite-test: expected") ||
		strings.Contains(n, "cite a check by one of these exact names):\n- hive-lite-test") {
		t.Errorf("missing required check must be described as expected, not citeable:\n%s", n)
	}
	r2 := newRig(t, "auto-merge")
	r2.fk.checks["s"] = "success"
	ci, _ = r2.a.forge.CIState(context.Background(), "o/r", "s")
	if n := ciNote(ci); !strings.Contains(n, "- test: success") {
		t.Errorf("green check missing from the note:\n%s", n)
	}
	note := rejectedNote(`opus: evidence does not check out: check "CI": no check run of that name on 364747cdc`)
	if !strings.Contains(note, `check "CI": no check run of that name`) {
		t.Errorf("rejection note: %q", note)
	}
	if rejectedNote("merge: boom") != "" {
		t.Error("a note for an unrelated error")
	}
}

// A claim that a maintainer decided something must cite the comment, and
// hive-lite checks the comment exists here, who wrote it, and what it says.
func TestDeciderCommentEvidence(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.fk.comments[7] = []Comment{
		{ID: 9004, Body: "/hive done Fix landed in #911 and the advisory is published. <!-- hive-decider -->", User: User{"owner"}, AuthorAssociation: "OWNER"},
		{ID: 9001, Body: `/hive approve
Close this audit as done; ok; 5" screen.`, User: User{"owner"}, AuthorAssociation: "OWNER"},
		{ID: 9002, Body: "I approve, close it", User: User{"drive-by"}, AuthorAssociation: "NONE"},
		{ID: 9003, Body: "The preview half is merged.\n\n-- hive: backend=claude model=x\n\n---\n🐝 **Hive Agent**: `contributor`", User: User{"owner"}, AuthorAssociation: "OWNER"},
		{ID: 9101, Body: "Needs a decision.", User: User{"tuna-reef-hive[bot]"}, AuthorAssociation: "CONTRIBUTOR"},
		{ID: 9102, Body: "Ruling: stays open.\n\n<!-- hive-decider -->", User: User{"tuna-reef-hive[bot]"}, AuthorAssociation: "NONE"},
		{ID: 9103, Body: "Needs a decision.\n\n-- hive: backend=claude model=x", User: User{"tuna-reef-hive[bot]"}, AuthorAssociation: "NONE"},
		{ID: 9104, Body: "🐝 **hive-lite ruled, on the maintainer's behalf: DIRECT.** Do X.", User: User{"tuna-reef-hive[bot]"}, AuthorAssociation: "CONTRIBUTOR"},
		{ID: 9105, Body: "🐝 hive-lite triage: this needs the maintainer's decision, A or B?", User: User{"tuna-reef-hive[bot]"}, AuthorAssociation: "NONE"},
		{ID: 9005, Body: `Use "ok" on the 5" screen; close this audit.`, User: User{"owner"}, AuthorAssociation: "OWNER"},
		{ID: 9006, Body: `- comment issuecomment-1: Everything merged (#42, #55, #59); next step "run the filer"`, User: User{"owner"}, AuthorAssociation: "OWNER"},
	}
	r.tick(t)
	b := r.bead(t, 7)
	wt := &Worktree{Dir: r.remote, g: r.a.roles.git}
	for _, tc := range []struct {
		ref, claim string
		ok         bool
	}{
		{"issuecomment-9001", `the maintainer approved: "close this audit as done"`, true},
		{"https://github.com/o/r/issues/7#issuecomment-9001", "the maintainer decided it", true},
		{"issuecomment-9001", `the maintainer said "ship the exporters"`, false},
		{"issuecomment-9001", `maintainer said "ok" and the next step is to "close this audit"`, true},
		{"issuecomment-9001", `maintainer said "ok" and the next step is to "ship the exporters"`, false},
		{"issuecomment-9001", `maintainer said “close this audit” and “/hive approve”`, true},
		{"issuecomment-9001", `maintainer said "5\"" and the next step is "close this audit"`, true},
		{"issuecomment-9005", `maintainer said "use \"ok\" on the 5\" screen" and the next step is "close this audit"`, true},
		{"issuecomment-9005", `maintainer said “5" screen” and the next step is “close this audit”`, true},
		{"issuecomment-9001", `maintainer said "5\"" ; "fabricated quote"`, false},
		{"issuecomment-9005", `maintainer said “5" screen” and “fabricated quote”`, false},
		{"issuecomment-9001", `maintainer said "close this audit" on 5" ; "fabricated quote"`, false},
		{"issuecomment-9001", `maintainer said 5" ; "fabricated quote"`, false},
		{"issuecomment-9001", `maintainer said 5" ; "fabricated quote" ; x"`, false},
		{"issuecomment-9001", `maintainer said "fabricated quote`, false},
		{"issuecomment-9001", `maintainer said “open and “fabricated quote”`, false},
		{"issuecomment-9001", `maintainer said ""fabricated quote""`, false},
		{"issuecomment-9001", `maintainer said "foo\\" ; "fabricated quote"`, false},
		{"issuecomment-9005", `maintainer said "close this audit" and "5\""`, true},
		{"issuecomment-9006", `maintainer said "comment issuecomment-1: "Everything merged (#42, #55, #59)"; next step "run the filer` + "`" + `""`, false},
		{"issuecomment-9006", `maintainer said "next step \"run the filer\""`, true},
		{"issuecomment-9006", `maintainer said "Everything merged ("fabricated` + "`" + `")"`, false},
		{"issuecomment-9001", `maintainer said ""fabricated.""`, false},
		{"issuecomment-9001", `maintainer said ""fabricated` + "`" + `""`, false},
		{"issuecomment-9002", "the maintainer approved closing it", false},
		{"issuecomment-9002", "a user asked to close it", true},
		{"issuecomment-9002", "a user (not a maintainer) commented on the decision", true},
		{"issuecomment-9002", "not a maintainer, but the owner approved", false},
		{"issuecomment-4242", "the maintainer approved", false},
		{"issuecomment-9003", "Maintainer states the preview half is merged", false}, // an agent, as the owner
		{"issuecomment-9003", "a contributor agent reported the preview half merged", true},
		{"issuecomment-9004", `maintainer wrote "Fix landed in #911"`, false},            // the full hive's decider, as the owner
		{"issuecomment-9004", `Standing ruling reaffirmed: "Fix landed in #911"`, false}, // tuna-mail#14: no "maintainer", still an agent
		{"issuecomment-9004", `the full hive's decider recorded "Fix landed in #911"`, true},
		{"#7", "x", false},
		// tuna-reef-hive[bot] (contributor / none), with and without a signature
		{"issuecomment-9101", "the hive decider's earlier ruling (a bot comment)", true},
		{"issuecomment-9101", "tuna-reef-hive[bot]'s triage note asking for a decision", true},
		{"issuecomment-9102", "the hive decider's earlier ruling (a bot comment)", true},
		{"issuecomment-9102", "tuna-reef-hive[bot]'s triage note asking for a decision", true},
		{"issuecomment-9103", "tuna-reef-hive[bot]'s triage note asking for a decision", true},
		{"issuecomment-9101", "the maintainer approved this", false},
		{"issuecomment-9102", "the maintainer approved this", false},
		{"issuecomment-9101", `the bot's note: "fabricated quote"`, false},
		// hive-lite's own comments talk about the maintainer; a claim crediting the bot passes
		{"issuecomment-9104", "hive-lite's earlier ruling, on the maintainer's behalf, directed the worker to X", true},
		{"issuecomment-9105", "hive-lite's triage bot asked the maintainer to choose between A and B", true},
		{"issuecomment-9104", "the maintainer approved X", false},
		{"issuecomment-9104", "the maintainer approved X, as the hive bot noted", false},
		{"issuecomment-9104", "approved by the maintainer, as the hive bot noted", false},
		{"issuecomment-9104", "the maintainer approves X, as the hive bot noted", false},
		{"issuecomment-9104", "the maintainer's own word, relayed by the hive bot", false},
		{"issuecomment-9104", "the maintainer's approval for the hive", false},
		{"issuecomment-9104", "the owner's decision about the bot", false},
		{"issuecomment-9104", "hive-lite's bot asked the maintainer, who approved X", false},
		{"issuecomment-9104", "An agent's comment: hive-lite ruled on the maintainer's behalf, who approved X", false},
		{"issuecomment-9104", "An agent's comment: hive-lite ruled on the maintainer's behalf, and they approved X", false},
		{"issuecomment-9003", "the owner decided X", false},
		{"issuecomment-9104", `An agent's comment: "ruled, on the maintainer's behalf"`, true},
		{"issuecomment-9104", `An agent's comment: "ruled, on the maintainer's behalf" but the maintainer approved X`, false},
		{"issuecomment-9105", "hive-lite's earlier decision asked for maintainer approval", true},
		{"issuecomment-9105", "hive-lite's earlier decision asked for maintainer approval, which the maintainer gave", false},
		{"issuecomment-9104", "An agent's comment: the decider escalated this to the owner", true},
		{"issuecomment-9104", "An agent's comment: the decider escalated this to the owner, who approved X", false},
		{"issuecomment-9104", "An agent's comment: the decider escalated this to the owner who approved X", false},
		{"issuecomment-9104", "An agent's comment: the PR was approved by the reviewer quorum", true},
		{"issuecomment-9105", "An agent's comment: hive-lite asked the maintainer to approve X, which they did", false},
		{"issuecomment-9105", "An agent's comment: hive-lite asked the maintainer to approve X and they did", false},
		{"issuecomment-9105", "An agent's comment: hive-lite asked the maintainer to approve X. They did.", false},
		{"issuecomment-9104", "An agent's comment: the bot documented the owner's next step", false},
		{"issuecomment-9105", "An agent's comment: hive-lite asked the maintainer to approve the merge", true},
		{"issuecomment-9104", "An agent's comment: this PR has owner approval", false},
		{"issuecomment-9104", "An agent's comment: the owner gave the go-ahead", false},
		{"issuecomment-9104", "An agent's comment: the owner approved the merge", false},
		{"issuecomment-9104", "An agent's comment: the maintainer wrote the ruling", false},
		{"issuecomment-9104", "An agent's comment: the owner was the one who approved the merge", false},
		{"issuecomment-9104", "An agent's comment: the approval came from the owner", false},
		{"issuecomment-9104", "An agent's comment: the owner has approved the merge", false},
		{"issuecomment-9104", "An agent's comment: the owner also approved the merge", false},
		{"issuecomment-9104", "An agent's comment: the owner signed off on merging", false},
		{"issuecomment-9104", "An agent's comment: the owner confirmed the merge", false},
		{"issuecomment-9104", "An agent's comment: the owner, after the team reviewed the plan and checked all evidence, finally approved the merge", false},
		{"issuecomment-9104", "An agent's comment: the owner chose option B", false},
		{"issuecomment-9104", "An agent's comment: the owner's call was to merge", false},
		{"issuecomment-9104", "An agent's comment: the owner wants this merged", false},
		{"issuecomment-9104", "An agent's comment: the owner okayed the merge", false},
		{"issuecomment-9104", "An agent's comment: the owner agreed to merge", false},
		{"issuecomment-9104", "An agent's comment: the owner is ok to ship", false},
		{"issuecomment-9104", "An agent's comment: the owner ruled this out", false},
		{"issuecomment-9104", "An agent's comment: maintainer says close it", false},
		{"issuecomment-9104", "An agent's comment: the maintainer replied yes", false},
		{"issuecomment-9104", "An agent's comment: owner: approved", false},
	} {
		d := &Decision{Decision: "CLOSE_ISSUE", Evidence: []Evidence{{Kind: "comment", Ref: tc.ref, Claim: tc.claim}}}
		err := r.a.roles.checkEvidence(context.Background(), b, nil, wt, d)
		if (err == nil) != tc.ok {
			t.Errorf("%s %q: err %v, want ok=%v", tc.ref, tc.claim, err, tc.ok)
		}
		if strings.Contains(tc.claim, "ship the exporters") && (err == nil || !strings.Contains(err.Error(), fmt.Sprintf("claim %q", tc.claim))) {
			t.Errorf("%s %q: rejection does not include the claim: %v", tc.ref, tc.claim, err)
		}
	}
	d := &Decision{Decision: "CLOSE_ISSUE", Evidence: []Evidence{{Kind: "comment", Ref: "issuecomment-9104", Claim: "An agent's comment: the owner approved the merge"}}}
	err := r.a.roles.checkEvidence(context.Background(), b, nil, wt, d)
	if err == nil || !strings.Contains(err.Error(), "owner approved") || !strings.Contains(err.Error(), "maintainer's approval or decision") {
		t.Errorf("bot-comment rejection should identify the offending wording: %v", err)
	} else if note := rejectedNote(err.Error()); !strings.Contains(note, "owner approved") || strings.Contains(note, "the claim says a maintainer wrote it") {
		t.Errorf("rejection note should preserve the wording without the generic authorship error: %q", note)
	}
}

// The pipeline chart counts beads per stage, split by how long each has been
// in its stage. stage_since moves only when the stage changes, so a bead that
// keeps retrying in one stage still shows as stuck.
func TestPipelineCountsTimeInStage(t *testing.T) {
	r := newRig(t, "auto-merge")
	st := r.a.store
	mk := func(n int, stage string) *Bead {
		b, err := st.Ensure("o/r", n, "t", fmt.Sprintf("o/r#%d", n))
		if err != nil {
			t.Fatal(err)
		}
		b.Stage = stage
		if err := st.Save(b); err != nil {
			t.Fatal(err)
		}
		return b
	}
	old := mk(1, StPROpen)
	mk(2, StPROpen)
	mk(3, StActionable)
	mk(4, StMerged)
	// bead 1 entered "PR open" 7 hours ago, then kept being saved there
	if _, err := st.db.Exec(`UPDATE beads SET stage_since = ? WHERE id = ?`, time.Now().Add(-7*time.Hour).Unix(), old.ID); err != nil {
		t.Fatal(err)
	}
	old, _ = st.Bead(old.ID)
	old.Retries++
	if err := st.Save(old); err != nil {
		t.Fatal(err)
	}
	p, done, _, err := st.Pipeline(time.Now(), time.Now().Add(-24*time.Hour), []string{"o/r"})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]StageCount{}
	for _, c := range p {
		got[c.Stage] = c
	}
	if c := got[StPROpen]; c.Stuck != 1 || c.Moving != 1 || len(c.Beads) != 1 || c.Beads[0] != old.ID {
		t.Errorf("PR open: %+v (a save in the same stage must not reset the clock)", c)
	}
	if c := got[StActionable]; c.Moving != 1 || c.Stuck != 0 {
		t.Errorf("queued: %+v", c)
	}
	if done[StMerged] != 1 {
		t.Errorf("done: %v", done)
	}
	// a stage change restarts the clock
	old.Stage = StFixing
	if err := st.Save(old); err != nil {
		t.Fatal(err)
	}
	p, _, _, _ = st.Pipeline(time.Now(), time.Now().Add(-24*time.Hour), []string{"o/r"})
	for _, c := range p {
		if c.Stage == StFixing && (c.Moving != 1 || c.Stuck != 0) {
			t.Errorf("fixing after a stage change: %+v", c)
		}
	}
	// the page and the JSON both carry it
	srv := httptest.NewServer(r.a.routes())
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	for _, want := range []string{"<h2>Pipeline</h2>", "PR open, in review", "stuck, 6 h or more", "1 merged"} {
		if !strings.Contains(string(body), want) {
			t.Errorf("page lacks %q", want)
		}
	}
	resp, _ = http.Get(srv.URL + "/api/status")
	var v statusView
	_ = json.NewDecoder(resp.Body).Decode(&v)
	resp.Body.Close()
	if len(v.Pipeline) != len(activeStages) {
		t.Errorf("api pipeline: %+v", v.Pipeline)
	}
}

// Admission: a repo takes at most max_queued issues that have not started;
// the rest wait outside the pipeline, labelled, and the status says so.
func TestAdmissionBoundsTheQueue(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.a.cfg.Governor.MaxQueued = 2
	for n := 1; n <= 6; n++ {
		r.fk.issues[n] = &Issue{Number: n, Title: fmt.Sprint("i", n), Labels: []Label{{"hive/actionable"}}}
	}
	if _, err := r.a.gov.reconcile(context.Background(), "o/r"); err != nil {
		t.Fatal(err)
	}
	bs, _ := r.a.store.Beads("")
	if len(bs) != 2 {
		t.Fatalf("admitted %d beads, want 2", len(bs))
	}
	if l := r.a.status().Load["o/r"]; !strings.Contains(l, "4 waiting for a queue slot") {
		t.Errorf("load %q", l)
	}
	// once a queued bead starts (has a PR), the next issue is admitted
	bs[0].PR = 99
	bs[0].Stage = StPROpen
	if err := r.a.store.Save(bs[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := r.a.gov.reconcile(context.Background(), "o/r"); err != nil {
		t.Fatal(err)
	}
	if bs, _ = r.a.store.Beads(""); len(bs) != 3 {
		t.Fatalf("after one started: %d beads, want 3", len(bs))
	}
}

// A PR parked only because its CI was red goes back into the pipeline by
// itself once its required checks pass, freeing the slot it held. A PR
// parked for a person's decision does not.
func TestGateParkedPRRecovers(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	pr := r.fk.onlyPR()
	park := func(why string) {
		b := r.bead(t, 7)
		b.Stage, b.Escalated, b.LastError, b.Retries, b.Decisions, b.BackoffUntil = StNeedsHuman, true, why, 3, 3, 0
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
		r.fk.issues[7].Labels = []Label{{"hive/actionable"}, {r.a.cfg.Labels.NeedsHuman}}
	}
	// red: stays parked
	park("3 fix rounds did not converge (last feedback: ci) (after 3 rulings by the decider)")
	r.fk.checks[pr.Head.SHA] = "failure"
	r.tick(t)
	if b := r.bead(t, 7); b.Stage != StNeedsHuman {
		t.Fatalf("recovered on red CI: %s", b.Stage)
	}
	// green: back in the pipeline, label gone, a comment says why
	r.fk.checks[pr.Head.SHA] = "success"
	r.clearBackoff(t)
	r.tick(t)
	b := r.bead(t, 7)
	if b.Stage == StNeedsHuman || b.Retries != 0 || b.Escalated {
		t.Fatalf("not recovered on green CI: %+v", b)
	}
	if hasLabel(r.fk.issues[7].Labels, r.a.cfg.Labels.NeedsHuman) {
		t.Error("needs-human label still on the issue")
	}
	if !strings.Contains(comments(r, 7), "required checks pass now") {
		t.Error("no comment saying why it resumed")
	}
	// parked for a person's decision: green CI does not unpark it
	park("the decider escalated: needs a hardware token")
	r.tick(t)
	if b := r.bead(t, 7); b.Stage != StNeedsHuman {
		t.Fatalf("a decision escalation was undone: %s", b.Stage)
	}
}

// The pipeline counts only the repos hive-lite works on; a held repo's
// frozen beads are reported apart instead of as a clog.
func TestPipelineLeavesOutHeldRepos(t *testing.T) {
	r := newRig(t, "auto-merge")
	if _, err := r.a.store.Ensure("x/held", 1, "t", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := r.a.store.Ensure("o/r", 2, "t", ""); err != nil {
		t.Fatal(err)
	}
	p, _, held, err := r.a.store.Pipeline(time.Now(), time.Now().Add(-time.Hour), []string{"o/r"})
	if err != nil {
		t.Fatal(err)
	}
	if p[0].Moving != 1 || held["x/held"] != 1 {
		t.Fatalf("queued %+v, held %v", p[0], held)
	}
}

// Work spreads across agents: least recently used first, cooling and
// unready agents skipped, fallback agents only when no other can run.
func TestAgentOrderSpreadsAndFallsBack(t *testing.T) {
	r := newRig(t, "auto-merge")
	tok := filepath.Join(t.TempDir(), "tok")
	os.WriteFile(tok, []byte("x"), 0o600)
	r.a.cfg.Providers = map[string]*Provider{"b": {Name: "b", KeyEnv: "LITE_TEST_UNSET_KEY"}}
	r.a.cfg.Agents = map[string]*Agent{
		"a": {Name: "a"}, "b": {Name: "b", Provider: "b"},
		"c":    {Name: "c", HomeFiles: []string{tok + ":.c/tok"}},
		"d":    {Name: "d", HomeFiles: []string{"/nonexistent/tok:.d/tok"}},
		"free": {Name: "free", Fallback: true},
	}
	ro := r.a.roles
	names := []string{"a", "b", "c", "d", "free"}
	ro.used = map[string]time.Time{"a": time.Now(), "c": time.Now().Add(-time.Hour)}
	if got := strings.Join(ro.order("worker", names), ","); got != "c,a" {
		t.Errorf("order %q, want c,a (b has no key, d no login, free is a fallback)", got)
	}
	ro.cool["a"], ro.cool["c"] = time.Now().Add(time.Hour), time.Now().Add(time.Hour)
	if got := strings.Join(ro.order("worker", names), ","); got != "free" {
		t.Errorf("all main agents cooling: order %q, want free", got)
	}
	t.Setenv("LITE_TEST_UNSET_KEY", "k")
	if got := strings.Join(ro.order("worker", names), ","); got != "b" {
		t.Errorf("b set up: order %q, want b", got)
	}
	states := map[string]string{}
	r.a.cfg.Roles.Worker = names
	for _, s := range ro.Agents() {
		states[s.Name] = s.State
	}
	if states["a"] != "cooling" || !strings.Contains(states["d"], "is missing") || states["b"] != "ready" {
		t.Errorf("agent states %v", states)
	}
}

func TestLimitReset(t *testing.T) {
	now := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	for in, want := range map[string]time.Duration{
		"Individual quota reached. Resets in 26h23m47s.": 26*time.Hour + 23*time.Minute + 47*time.Second,
		"limit hit, resets in 2d 3h":                     51 * time.Hour,
		"Claude AI usage limit reached|1797560000":       time.Unix(1797560000, 0).Sub(now),
		"resets in 30s":  time.Minute,        // at least a minute
		"Resets in 400h": 8 * 24 * time.Hour, // at most eight days
		// muse: the window's end as a timestamp.
		"API error 429: Subscription quota exhausted. Your usage window resets at 2026-12-21T00:00:00Z.": 72 * time.Hour,
		// codex: a date far off (here past the clamp).
		"You’ve hit your usage limit. Upgrade to Plus to continue using Codex (https://chatgpt.com/explore/plus), or try again at Jan 14th, 2027 6:44 PM.": 8 * 24 * time.Hour,
		// Claude Code: a clock time with no date, the next one (15:00 is 15h after midnight).
		"You've hit your monthly spend limit · raise it at clau.de/usage-credits · your weekly limit resets 3pm (UTC)": 15 * time.Hour,
		// Kiro: a monthly quota lasts to the month's end (here past the clamp).
		`Kiro API error: {"__type":"ServiceQuotaExceededException","message":"You have reached the limit.","reason":"MONTHLY_REQUEST_COUNT"}`: 8 * 24 * time.Hour,
	} {
		if got := limitReset(in, now).Sub(now); got != want {
			t.Errorf("%q: %v, want %v", in, got, want)
		}
	}
	if !limitReset("rate limited", now).IsZero() {
		t.Error("no reset in the message must give zero")
	}
	soon := time.Date(2026, 12, 18, 3, 0, 0, 0, time.Local)
	if got := limitReset("or try again at Dec 18th, 2026 3:30 PM.", soon); !got.Equal(time.Date(2026, 12, 18, 15, 30, 0, 0, time.Local)) {
		t.Errorf("codex try again at: %v", got)
	}
	if got := limitReset("your weekly limit resets 3pm (UTC)", time.Date(2026, 12, 21, 20, 55, 0, 0, time.UTC)); !got.Equal(time.Date(2026, 12, 22, 15, 0, 0, 0, time.UTC)) {
		t.Errorf("a clock time already past today: %v, want tomorrow 15:00", got)
	}
	late := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	if got := limitReset("reason: MONTHLY_REQUEST_COUNT", late); !got.Equal(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("a monthly limit late in the month: %v, want the 1st", got)
	}
}

// An agent's own login is copied into the run's HOME, and only there.
func TestHomeFilesCopied(t *testing.T) {
	src := filepath.Join(t.TempDir(), "token")
	os.WriteFile(src, []byte("secret"), 0o644)
	home := t.TempDir()
	if err := copyHomeFiles(&Agent{Name: "agy", HomeFiles: []string{src + ":.gemini/x/token"}}, home); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(home, ".gemini/x/token"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("copied: %v %v", fi, err)
	}
	c := &Config{DataDir: t.TempDir(), Agents: map[string]*Agent{"x": {Name: "x", Cmd: []string{"true"}, HomeFiles: []string{src + ":../escape"}}}}
	c.Forge.Repos, c.Forge.TokenEnv, c.Sandbox.Engine = []string{"o/r"}, "T", "local"
	c.Roles.Worker = []string{"x"}
	c.defaults()
	if err := c.validate(); err == nil || !strings.Contains(err.Error(), "home_files") {
		t.Errorf("a home file outside HOME was accepted: %v", err)
	}
}

// A process agent gets the answer's schema as a file under its HOME, so a CLI
// that enforces schemas (codex --output-schema) uses hive-lite's keys: codex
// on the decider eval answered "ruling"/"verdict" instead (2026-12-19).
func TestProcessAgentGetsSchemaFile(t *testing.T) {
	home := t.TempDir()
	schema := json.RawMessage(`{"type":"object","required":["decision"]}`)
	if err := writeSchema(home, schema); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(home, schemaFile))
	if err != nil || string(b) != string(schema) {
		t.Fatalf("schema file: %q %v", b, err)
	}
}

// A run's checkout is a worktree of the mirror; the sandbox must mount the
// mirror, or git fails inside every run ("not a git repository").
func TestGitCommonDirFindsTheMirror(t *testing.T) {
	root := t.TempDir()
	m := filepath.Join(root, "mirrors", "o", "r.git")
	for _, c := range [][]string{
		{"init", "-q", "--bare", m},
		{"-C", m, "worktree", "add", "-q", "--orphan", filepath.Join(root, "work", "o_r-1")},
	} {
		if out, err := exec.Command("git", c...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", c, err, out)
		}
	}
	m, _ = filepath.EvalSymlinks(m) // git records the real path (/home -> /var/home)
	if got := gitCommonDir(filepath.Join(root, "work", "o_r-1")); got != m {
		t.Fatalf("gitCommonDir = %q, want the mirror %q", got, m)
	}
	if got := gitCommonDir(root); got != "" {
		t.Fatalf("not a worktree: got %q", got)
	}
}

// Right after a fix round pushes, GitHub may still report the old head. The
// old head's REQUEST_CHANGES must not start another fix round (brussels#160
// lost a round this way and escalated): hive-lite waits for GitHub.
func TestNoFixRoundWhileGitHubLagsAPush(t *testing.T) {
	r := newRig(t, "auto-merge", `VERDICT_JSON={"verdict":"REQUEST_CHANGES","summary":"no"}`)
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success")
	b := r.bead(t, 7)
	if b.PR == 0 {
		t.Fatal("no PR")
	}
	old := r.fk.prs[b.PR].Head.SHA
	b.Stage, b.ReviewSHA, b.Verdict, b.VerdictBody = StPROpen, old, "REQUEST_CHANGES", "fix it"
	b.HeadSHA = "f00dfeedf00dfeedf00dfeedf00dfeedf00dfeed" // pushed a moment ago
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.a.roles.notePush(b.ID, b.HeadSHA)
	r.tick(t)
	if b := r.bead(t, 7); b.Retries != 0 || b.Stage == StFixing || b.HeadSHA != "f00dfeedf00dfeedf00dfeedf00dfeedf00dfeed" {
		t.Fatalf("acted on GitHub's stale head: stage %s retries %d head %s", b.Stage, b.Retries, b.HeadSHA)
	}
}

// A person's pause stops merges until resume, and lives in the store, so a
// restart (a new store handle) does not lift it.
func TestPauseMergeHoldsUntilResume(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	if err := r.a.store.Pause("merge", "test"); err != nil {
		t.Fatal(err)
	}
	st, err := openStore(filepath.Join(r.a.cfg.DataDir, "hive.db"))
	if err != nil {
		t.Fatal(err)
	}
	if !st.Paused("merge") || st.Paused("close") {
		t.Fatal("the pause did not survive a reopen, or spread to closes")
	}
	st.Close()
	r.tick(t)
	pr := r.fk.onlyPR()
	r.fk.syncHeads(t, r.remote, "success")
	for i := 0; i < 4; i++ {
		r.tick(t)
	}
	if pr.Merged {
		t.Fatal("merged while merges are paused")
	}
	if err := r.a.store.Resume("merge"); err != nil {
		t.Fatal(err)
	}
	r.tick(t)
	r.tick(t)
	if !pr.Merged {
		t.Fatalf("not merged after resume: %+v", r.bead(t, 7))
	}
}

// While closes are paused, a CLOSE_ISSUE ruling is a proposal for a person.
func TestPauseCloseTurnsRulingIntoProposal(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1",
		`DECISION_JSON={"decision":"CLOSE_ISSUE","close_reason":"completed","rationale":"Already on main.","evidence":[{"kind":"file","ref":"README.md:1","claim":"the readme the issue is about"}]}`))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Old", Body: "done already", Labels: []Label{{"hive/actionable"}}}
	r.a.store.Pause("all", "test")
	r.tick(t)
	r.clearBackoff(t)
	r.tick(t)
	if _, closed := r.fk.closed[7]; closed {
		t.Fatal("closed while closes are paused")
	}
	if b := r.bead(t, 7); b.Stage != StNeedsHuman || !strings.Contains(comments(r, 7), "Closes are paused, so a person decides") {
		t.Fatalf("stage %s, comments %q", b.Stage, comments(r, 7))
	}
}

// Moving a file out of a denied path is a change to that path.
func TestDeniedPathCaughtThroughRename(t *testing.T) {
	r := newRig(t, "auto-merge")
	c := t.TempDir()
	sh(t, c, "git", "clone", "-q", "file://"+r.remote, ".")
	os.MkdirAll(filepath.Join(c, ".github", "workflows"), 0o755)
	os.WriteFile(filepath.Join(c, ".github", "workflows", "ci.yml"), []byte("on: push\njobs: {}\n"), 0o644)
	sh(t, c, "git", "add", "-A")
	sh(t, c, "git", "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "commit", "-qm", "ci")
	sh(t, c, "git", "push", "-q", "origin", "HEAD")
	r.a.cfg.Agents["fake"].Cmd = []string{"sh", "-c", `cat >/dev/null; mv .github/workflows/ci.yml ci.yml; echo '{"summary":"moved"}'`}
	r.fk.issues[9] = &Issue{Number: 9, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	if len(r.fk.prs) != 0 {
		t.Fatal("a PR that moves a workflow out of .github/workflows/ was opened")
	}
	if b := r.bead(t, 9); !strings.Contains(b.LastError, "denied path: .github/workflows/ci.yml") {
		t.Fatalf("last error %q", b.LastError)
	}
}

// hive-lite is opinionated about tests: the worker writes the failing test
// first, and the reviewer proves red-green before approving.
func TestRulesAskForRedGreen(t *testing.T) {
	for name, want := range map[string][]string{
		"worker":   {workerRules, "red then green", "see it fail", "static analysis"},
		"reviewer": {reviewerRules, "red-green", "git apply -R", "static analysis"},
	} {
		for _, w := range want[1:] {
			if !strings.Contains(want[0], w) {
				t.Errorf("%s rules lack %q", name, w)
			}
		}
	}
}

// A worker that says the issue stays open, without setting "partial", must
// not get a PR that closes the issue on merge.
func TestSummaryThatKeepsIssueOpenIsPartial(t *testing.T) {
	for summary, want := range map[string]bool{
		"Refs #222 (not Closes), because the verbs stay open.":               true, // remora#222
		"Adds the script half of step 2. The issue stays open for the rest.": true, // bst-ci#152
		"This is partial work and does not close the issue.":                 true, // gtk-office-suite#1534
		"Slice 1 of #2537: the signer, no UI yet.":                           true, // gtk-office-suite#2537
		"Fixes the parser and adds a regression test.":                       false,
		"Refs #9 for context.":                                               false, // another issue
	} {
		if got := keepsOpen(summary, 222); got != want && !(strings.Contains(summary, "2537") && got) {
			t.Errorf("keepsOpen(%q) = %v, want %v", summary, got, want)
		}
	}
	r := newRig(t, "auto-merge")
	r.a.cfg.Agents["fake"].Cmd = []string{"sh", "-c", `cat >/dev/null; echo x >> README.md; echo '{"summary":"Closes #7 in part: the rest stays open.","title":"docs: x"}'`}
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	pr := r.fk.onlyPR()
	if pr == nil || strings.Contains(pr.Body, "Closes #7") || !strings.Contains(pr.Body, "Refs #7") {
		t.Fatalf("PR body: %+v", pr)
	}
}

// ---- intake: triage and scans ----

func (r *rig) intake(t *testing.T) {
	t.Helper()
	r.a.intake.forget("o/r")
	r.a.intake.Tick(context.Background(), true)
}

// An issue nobody staged gets a verdict; an actionable one gets the source
// label and its done-when, and is not triaged again until it changes.
func TestTriageMakesIssueActionable(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r := newRig(t, "auto-merge", "PROMPT_LOG="+log,
		`TRIAGE_JSON={"verdict":"ACTIONABLE","done_when":"go test ./... covers the parser","rationale":"small and local"}`)
	r.a.cfg.Intake.Triage = true
	r.fk.issues[5] = &Issue{Number: 5, Title: "parser drops the last line", UpdatedAt: "t1"}
	r.fk.issues[6] = &Issue{Number: 6, Title: "staged already", Labels: []Label{{"stage/040-covered-by-pr"}}, UpdatedAt: "t1"}
	r.fk.timeline = map[int]string{6: "open"}
	r.a.cfg.Intake.CoveredStaleDays = -1 // any open PR that refers to it
	r.fk.issues[7] = &Issue{Number: 7, Title: "[Epic] everything", UpdatedAt: "t1"}
	r.fk.issues[9] = &Issue{Number: 9, Title: "Dependency Dashboard", UpdatedAt: "t1"} // Renovate's
	r.intake(t)
	r.intake(t)
	if v, _, _ := r.a.store.Triage(beadID("o/r", 9)); v != "SKIP" {
		t.Fatalf("dependency dashboard: %q", v)
	}
	if !hasLabel(r.fk.issues[5].Labels, "stage/010-actionable") {
		t.Fatalf("labels: %v", r.fk.issues[5].Labels)
	}
	if c := r.fk.comments[5]; len(c) != 1 || !strings.Contains(c[0].Body, "Done when: go test ./... covers the parser") {
		t.Fatalf("comments: %+v", c)
	}
	if len(r.fk.comments[6])+len(r.fk.comments[7]) != 0 || hasLabel(r.fk.issues[6].Labels, "stage/010-actionable") {
		t.Fatal("an issue an open PR covers, or a tracker, was triaged")
	}
	p, _ := os.ReadFile(log)
	if n := strings.Count(string(p), "You triage issue"); n != 1 {
		t.Fatalf("%d triage runs, want 1", n)
	}
	if !strings.Contains(string(p), "may not change these paths, so work that must change them is not ACTIONABLE: .github/workflows/") {
		t.Fatal("the triager is not told about denied paths")
	}
	// Nothing changed: no second run, even with the label gone.
	r.fk.issues[5].Labels = nil
	r.intake(t)
	p, _ = os.ReadFile(log)
	if n := strings.Count(string(p), "You triage issue"); n != 1 {
		t.Fatalf("%d triage runs after a no-op tick, want 1", n)
	}
}

// Covered by a PR that is no longer open: triaged again, and the stale
// label goes.
func TestTriageRetakesStaleCoveredIssue(t *testing.T) {
	r := newRig(t, "auto-merge", `TRIAGE_JSON={"verdict":"NEEDS_DECISION","question":"Ship A or B? I recommend A.","rationale":"two designs"}`)
	r.a.cfg.Intake.Triage = true
	r.fk.issues[6] = &Issue{Number: 6, Title: "x", Labels: []Label{{"stage/040-covered-by-pr"}}, UpdatedAt: "t1"}
	r.fk.timeline = map[int]string{6: "closed"}
	r.intake(t)
	ls := r.fk.issues[6].Labels
	if !hasLabel(ls, "stage/045-needs-decision") || hasLabel(ls, "stage/040-covered-by-pr") {
		t.Fatalf("labels: %v", ls)
	}
	if c := r.fk.comments[6]; len(c) != 1 || !strings.Contains(c[0].Body, "Ship A or B?") {
		t.Fatalf("comments: %+v", c)
	}
}

// A close needs evidence that holds.
func TestTriageCloseNeedsEvidence(t *testing.T) {
	r := newRig(t, "auto-merge", `TRIAGE_JSON={"verdict":"CLOSE","close_reason":"completed","rationale":"done","evidence":[{"kind":"file","ref":"NOPE.md","claim":"the fix"}]}`)
	r.a.cfg.Intake.Triage = true
	r.fk.issues[5] = &Issue{Number: 5, Title: "x", UpdatedAt: "t1"}
	r.intake(t)
	if _, gone := r.fk.closed[5]; gone {
		t.Fatal("closed on evidence that does not hold")
	}
	if v, _, _ := r.a.store.Triage(beadID("o/r", 5)); v != "FAILED" {
		t.Fatalf("verdict %q, want FAILED", v)
	}

	r2 := newRig(t, "auto-merge", `TRIAGE_JSON={"verdict":"CLOSE","close_reason":"completed","rationale":"done","evidence":[{"kind":"file","ref":"README.md","claim":"the README exists"}]}`)
	r2.a.cfg.Intake.Triage = true
	r2.fk.issues[5] = &Issue{Number: 5, Title: "x", UpdatedAt: "t1"}
	r2.intake(t)
	if r2.fk.closed[5] != "completed" {
		t.Fatalf("closed: %v", r2.fk.closed)
	}
}

// A bare number as a pr/issue ref is normalized to "#N"; the issue must still exist.
func TestTriageCloseBareIssueRef(t *testing.T) {
	r := newRig(t, "auto-merge", `TRIAGE_JSON={"verdict":"CLOSE","close_reason":"completed","rationale":"done","evidence":[{"kind":"issue","ref":"7","claim":"covered"}]}`)
	r.a.cfg.Intake.Triage = true
	r.fk.issues[5] = &Issue{Number: 5, Title: "x", UpdatedAt: "t1"}
	r.fk.issues[7] = &Issue{Number: 7, Title: "y", UpdatedAt: "t1", Labels: []Label{{"stage/010-actionable"}}}
	r.intake(t)
	if r.fk.closed[5] != "completed" {
		t.Fatalf("closed: %v", r.fk.closed)
	}
}

// A scan files each new finding once, skips one an open issue already has,
// and only scans a repo short of work.
func TestScanFilesNewFindingsOnce(t *testing.T) {
	r := newRig(t, "auto-merge", `SCAN_JSON={"findings":[`+
		`{"title":"Parser panics on empty input","body":"src/p.rs:3","done_when":"cargo test empty","fingerprint":"panic:src/p.rs:empty"},`+
		`{"title":"Already filed","body":"b","done_when":"d","fingerprint":"dup"},`+
		`{"title":"No proof","body":"b","done_when":"","fingerprint":"nodw"}]}`)
	r.a.cfg.Intake.ScanHours = 1
	r.fk.issues[3] = &Issue{Number: 3, Title: "already filed"}
	r.intake(t)
	var filed []*Issue
	for _, is := range r.fk.issues {
		if strings.Contains(is.Body, "hive-lite:scan") {
			filed = append(filed, is)
		}
	}
	if len(filed) != 1 || filed[0].Title != "Parser panics on empty input" || !hasLabel(filed[0].Labels, "stage/010-actionable") ||
		!strings.Contains(filed[0].Body, "**Done when:** cargo test empty") {
		t.Fatalf("filed: %+v", filed)
	}
	// Due again, same finding: filed once only.
	r.a.store.db.Exec(`UPDATE scanned SET at = 0`)
	delete(r.fk.issues, filed[0].Number)
	r.intake(t)
	for _, is := range r.fk.issues {
		if strings.Contains(is.Body, "hive-lite:scan") {
			t.Fatalf("filed again: %+v", is)
		}
	}
	// Enough actionable work: no scan.
	r.a.store.db.Exec(`UPDATE scanned SET at = 0`)
	for i := 0; i < 5; i++ {
		r.fk.issues[200+i] = &Issue{Number: 200 + i, Title: fmt.Sprint("w", i), Labels: []Label{{"stage/010-actionable"}}}
	}
	r.intake(t)
	if r.a.store.Scanned("o/r").Unix() != 0 {
		t.Fatal("scanned a repo with enough work")
	}
}

// An issue waiting on a person's decision is not asked again; once someone
// answers (the issue changes), it is triaged again and can become actionable.
func TestTriageRevisitsAnsweredDecision(t *testing.T) {
	r := newRig(t, "auto-merge", `TRIAGE_JSON={"verdict":"NEEDS_DECISION","question":"A or B?","rationale":"r"}`)
	r.a.cfg.Intake.Triage = true
	r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"stage/045-needs-decision"}}, UpdatedAt: "t1"}
	r.intake(t)
	if len(r.fk.comments[8]) != 0 {
		t.Fatalf("asked again: %+v", r.fk.comments[8])
	}
	r.fk.issues[8].UpdatedAt = "t2" // a person answered
	r.a.cfg.Agents["fake"].Env["TRIAGE_JSON"] = `{"verdict":"ACTIONABLE","done_when":"B is built and tested","rationale":"answered: B"}`
	r.intake(t)
	ls := r.fk.issues[8].Labels
	if !hasLabel(ls, "stage/010-actionable") || hasLabel(ls, "stage/045-needs-decision") {
		t.Fatalf("labels: %v", ls)
	}
}

// gtk-office-suite#1553 was closed on code that should turn a render
// fixture green while the fixture was still amber: a measured outcome needs
// a check that shows it.
func TestRulesWantMeasuredOutcomes(t *testing.T) {
	for name, rules := range map[string]string{"decider": deciderRules, "triage": triageRules} {
		if !strings.Contains(rules, "fixture leaves amber") {
			t.Errorf("%s rules do not ask for a check that shows a measured outcome", name)
		}
	}
}

// An agent whose backend fails every run rests after a few, so the fallback
// gets the work instead of the broken agent being tried first forever.
func TestBrokenAgentRestsSoFallbackRuns(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.a.roles.cool = map[string]time.Time{}
	for i := 0; i < brokenAfter; i++ {
		if r.a.roles.cooling("fake") {
			t.Fatalf("resting after %d failures", i)
		}
		r.a.roles.noteBroken("fake", true)
	}
	if !r.a.roles.cooling("fake") {
		t.Fatal("still ready after repeated backend failures")
	}
	r.a.roles.noteBroken("other", true)
	r.a.roles.noteBroken("other", false) // a success clears the count
	r.a.roles.noteBroken("other", true)
	r.a.roles.noteBroken("other", true)
	if r.a.roles.cooling("other") {
		t.Fatal("a success did not clear the failure count")
	}
}

// Triage that fails only because agents are out of quota is retried soon,
// not recorded as a failure that waits six hours.
func TestTriageOutOfQuotaIsNotAFailure(t *testing.T) {
	r := newRig(t, "auto-merge", "WORKER_FAIL=You've hit your usage limit · resets 6am")
	r.a.cfg.Intake.Triage = true
	r.a.cfg.Agents["fake"].Env["TRIAGE_JSON"] = ""
	r.a.cfg.Agents["fake"].Cmd = []string{"sh", "-c", `cat >/dev/null; echo "You've hit your usage limit · resets 6am"; exit 1`}
	r.fk.issues[5] = &Issue{Number: 5, Title: "x", UpdatedAt: "t1"}
	r.intake(t)
	if v, _, _ := r.a.store.Triage(beadID("o/r", 5)); v != "" {
		t.Fatalf("verdict %q, want none (retry once an agent is back)", v)
	}
}

// muse's base URL is the proxy's /p/meta, which maps to https://api.meta.ai/v1,
// but it fetches its model catalog at the host root, /muse-code/models, which
// upstream serves at https://api.meta.ai/muse-code/models (no /v1). A root path
// is forwarded to the upstream's host root, not under the upstream's path.
func TestProxyRootPathSkipsUpstreamPath(t *testing.T) {
	var gotPath string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		io.WriteString(w, `{}`)
	}))
	defer up.Close()
	r := newRig(t, "auto-merge", "META_KEY=mk")
	prov := &Provider{Name: "meta", Upstream: up.URL + "/v1", KeyEnv: "META_KEY", Auth: "bearer",
		Allow: []string{"GET /muse-code/models", "POST /responses"}}
	px := httptest.NewServer(r.a.proxy)
	defer px.Close()
	r.a.store.Ensure("o/r", 1, "x", "u")
	r.a.store.StartRun(&Run{ID: "run1", Bead: "o/r#1", Role: "worker", Agent: "x"})
	tok, _, revoke := r.a.proxy.Grant("run1", "o/r", prov)
	defer revoke()
	do := func(method, path string) {
		req, _ := http.NewRequest(method, px.URL+path, strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("%s %s: %d", method, path, resp.StatusCode)
		}
	}
	do("GET", "/muse-code/models")
	if gotPath != "/muse-code/models" {
		t.Fatalf("root path forwarded to %q, want /muse-code/models", gotPath)
	}
	do("POST", "/p/meta/responses")
	if gotPath != "/v1/responses" {
		t.Fatalf("base-URL path forwarded to %q, want /v1/responses", gotPath)
	}
}

// GitHub runs no pull_request workflows on a PR that conflicts with its
// base, so its required checks never report and CI reads "pending" forever.
// tunaOS#5835, tunaos-packages#1299 and gtk-office-suite#3093 sat 7-9 h that
// way. A PR whose head has no check at all and that GitHub calls dirty gets a
// conflict round.
func TestConflictedPRWithNoChecksGetsConflictRound(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.required = []string{"Lint"}
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "") // no check reports on the head
	pr := r.fk.onlyPR()
	oldHead := pr.Head.SHA
	mainTip := r.pushToMain(t, "README.md", "a line someone else landed")
	r.fk.conflict = true
	for i := 0; i < 4 && strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)) == oldHead; i++ {
		r.tick(t)
	}
	if ps := parents(t, r.remote, pr.Head.Ref); len(ps) != 2 || ps[1] != mainTip {
		t.Fatalf("want the base merged in, got parents %v; bead %+v", ps, r.bead(t, 7))
	}
}

// An agent's own state (muse's .local/share/muse, a pip --user install under
// .local/lib, tool caches under .cache) must never be committed: it reached
// hive-operator#197 and tunaos-packages#1299. Files the repo already tracks
// there still count.
func TestAgentHomeDirsAreNotCommitted(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.a.cfg.Agents["fake"].Cmd = []string{"sh", "-c", `cat >/dev/null; echo more >> README.md; mkdir -p .local/share/muse .cache .config/go/telemetry/local go/pkg/sumdb; echo s > .local/share/muse/s.db; echo c > .cache/c; echo n > .config/go/telemetry/local/asm.count; echo l > go/pkg/sumdb/latest; echo '{"summary":"x"}'`}
	r.a.cfg.DenyPaths = nil
	r.fk.issues[9] = &Issue{Number: 9, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	files := sh(t, r.remote, "git", "ls-tree", "-r", "--name-only", "hive-lite/9")
	// .config/go: Go's telemetry counters, written by any go command an agent
	// runs; they reached the plumber's first fix (2026-12-18 18:44)
	if strings.Contains(files, ".local/") || strings.Contains(files, ".cache/") || strings.Contains(files, ".config/go/") || strings.Contains(files, "go/pkg/") {
		t.Fatalf("agent home files committed:\n%s", files)
	}
	if !strings.Contains(sh(t, r.remote, "git", "show", "hive-lite/9:README.md"), "more") {
		t.Fatal("the real change was lost")
	}
}

// One repo can keep a lower PR cap than the rest (tunaOS stays at 3 while
// other repos take 5): max_open_prs_repo overrides max_open_prs for a repo.
func TestPerRepoOpenPRCap(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.a.cfg.Governor.MaxOpenPRs = 5
	r.a.cfg.Governor.MaxOpenPRsRepo = map[string]int{"o/r": 1}
	r.fk.issues[1] = &Issue{Number: 1, Title: "a", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.issues[2] = &Issue{Number: 2, Title: "b", Labels: []Label{{"hive/actionable"}}}
	r.fk.syncHeads(t, r.remote, "pending")
	r.tick(t)
	if len(r.fk.prs) != 1 || r.a.gov.load["o/r"] != "drain" {
		t.Fatalf("per-repo cap ignored: %d PRs, load %s", len(r.fk.prs), r.a.gov.load["o/r"])
	}
}

// With more candidates than slots, the one that has waited longest in its
// stage goes first. Before, repo order and the forge's newest-first issue
// order decided, and tuna-desktop#1631, #1601 and #1038 sat queued 32 h
// while newer issues ran. Kind still comes first: rulings, fixes, reviews,
// then new work.
func TestLongestWaitingGoesFirst(t *testing.T) {
	b := func(id string) *Bead { return &Bead{ID: id} }
	cands := []candidate{
		{bead: b("new"), role: "worker"},
		{bead: b("old"), role: "worker"},
		{bead: b("fix"), role: "worker", fb: &Feedback{Why: "ci"}},
	}
	rank(cands, map[string]int64{"new": 200, "old": 100, "fix": 300})
	var got []string
	for _, c := range cands {
		got = append(got, c.bead.ID)
	}
	if strings.Join(got, ",") != "fix,old,new" {
		t.Fatalf("order %v, want fix,old,new", got)
	}
}

// A queued bead whose issue was closed or lost its actionable label leaves
// the queue; one a person labelled needs-human is parked, not queued. Both
// used to count against max_queued forever: tuna-desktop held 13 queued
// beads (3 of them closed issues) against a cap of 7 and admitted nothing.
func TestGoneOrParkedIssuesLeaveTheQueue(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.a.cfg.Governor.MaxQueued = 2
	ctx := context.Background()
	for n := 1; n <= 2; n++ {
		r.fk.issues[n] = &Issue{Number: n, Title: fmt.Sprint("i", n), Labels: []Label{{"hive/actionable"}}}
	}
	if _, err := r.a.gov.reconcile(ctx, "o/r"); err != nil {
		t.Fatal(err)
	}
	r.fk.closed[1] = "completed" // closed by someone else
	r.fk.issues[2].Labels = append(r.fk.issues[2].Labels, Label{r.a.cfg.Labels.NeedsHuman})
	r.fk.issues[3] = &Issue{Number: 3, Title: "i3", Labels: []Label{{"hive/actionable"}}}
	r.fk.issues[4] = &Issue{Number: 4, Title: "i4", Labels: []Label{{"hive/actionable"}}}
	if _, err := r.a.gov.reconcile(ctx, "o/r"); err != nil {
		t.Fatal(err)
	}
	if b := r.bead(t, 1); b.Stage != StClosed {
		t.Errorf("closed issue's bead: stage %s", b.Stage)
	}
	if b := r.bead(t, 2); b.Stage != StNeedsHuman || !b.Escalated {
		t.Errorf("needs-human issue's bead: stage %s escalated %v", b.Stage, b.Escalated)
	}
	// the label is a person's (or the decider's own escalation): the
	// decider does not take it back (tunaOS#5487 got a fourth ruling)
	withDecider(r)
	cs, err := r.a.gov.reconcile(ctx, "o/r")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cs {
		if c.bead.Issue == 2 {
			t.Errorf("parked by its label, yet a %s candidate", c.kind())
		}
	}
	for _, n := range []int{3, 4} {
		if b, _ := r.a.store.Bead(beadID("o/r", n)); b == nil {
			t.Errorf("issue %d not admitted", n)
		}
	}
}

// An issue hive-lite closed that a person reopened (and that still carries
// the actionable label) is worked again: the audit reopened
// gtk-office-suite#1553 and tuna-desktop#1699, and both sat closed in the
// store.
func TestReopenedIssueStartsAgain(t *testing.T) {
	r := newRig(t, "auto-merge")
	b, _ := r.a.store.Ensure("o/r", 5, "x", "u")
	b.Stage, b.Decisions = StClosed, 2
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	if _, err := r.a.store.db.Exec(`UPDATE beads SET stage_since = ? WHERE id = ?`, time.Now().Add(-time.Hour).Unix(), b.ID); err != nil {
		t.Fatal(err)
	}
	r.fk.issues[5] = &Issue{Number: 5, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	if len(r.fk.prs) != 1 {
		t.Fatalf("reopened issue not worked: %d PRs, bead %+v", len(r.fk.prs), r.bead(t, 5))
	}
}

// A usage limit outlives a restart. The cooling map lived in memory only, so
// each deploy (eight on 2026-12-18) sent agy and agy-gemini, out of quota
// for days, straight back into runs that failed on the quota.
func TestCoolingSurvivesRestart(t *testing.T) {
	r := newRig(t, "auto-merge", "WORKER_FAIL=usage limit reached. Resets in 16h26m44s.")
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	if !r.a.roles.cooling("fake") {
		t.Fatal("the limit did not cool the agent")
	}
	again := &Roles{cfg: r.a.cfg, store: r.a.store, cool: r.a.store.Cooling()}
	if !again.cooling("fake") {
		t.Fatal("a restart forgot the usage limit")
	}
}

// gtk-office-suite#2537 (a signing feature with UI and certificate
// management) was closed by a one-file PR whose worker gave no summary:
// with nothing saying it was done, the PR still said "Closes". A PR with no
// summary only refs its issue, and the reviewer checks a "Closes" claim.
func TestNoSummaryDoesNotCloseTheIssue(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.a.cfg.Agents["fake"].Cmd = []string{"sh", "-c", `cat >/dev/null; echo x >> README.md; echo '{"title":"feat: a slice"}'`}
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	pr := r.fk.onlyPR()
	if pr == nil || strings.Contains(pr.Body, "Closes #7") || !strings.Contains(pr.Body, "Refs #7") {
		t.Fatalf("PR body: %+v", pr)
	}
	if !strings.Contains(reviewerRules, "everything the issue asks") {
		t.Error("the reviewer is not told to check a Closes claim against the issue")
	}
}

// Go leaves its module cache read-only (dirs 0555). A run that put one in
// its worktree left a tree os.RemoveAll could not delete, so every later
// "git worktree add" for that item failed (ccleft#151: 9 fix rounds and 3
// rulings spent). Checkout clears such a tree; the shared cache keeps Go's
// caches out of the worktree and writable.
func TestCheckoutClearsReadOnlyLeftovers(t *testing.T) {
	r := newRig(t, "auto-merge")
	ro := filepath.Join(r.a.cfg.DataDir, "work", "o_r-7", "go", "pkg", "mod", "x@v1")
	if err := os.MkdirAll(ro, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ro, "a.go"), []byte("package x"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ro, 0o555); err != nil {
		t.Fatal(err)
	}
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	if len(r.fk.prs) != 1 {
		t.Fatalf("no PR: bead %+v", r.bead(t, 7))
	}
}

// With no required checks every check gates the merge, so a check that is
// red on the default branch too blocked every PR in the repo: homebrew-tap's
// "Test casks" (Tavern segfaults, main red since 2026-12-14) escalated a
// sound PR. A failure the default branch has as well is not the PR's.
func TestFailureAlsoOnDefaultBranchDoesNotBlock(t *testing.T) {
	r := newRig(t, "auto-merge")
	ctx := context.Background()
	r.fk.checks["pr"] = "failure"
	r.fk.checks["main"] = "failure"
	if ci, err := r.a.forge.CIState(ctx, "o/r", "pr"); err != nil || ci.State != "success" {
		t.Fatalf("red on main too: state %q err %v", ci.State, err)
	}
	r.fk.checks["main"] = "success"
	if ci, _ := r.a.forge.CIState(ctx, "o/r", "pr"); ci.State != "failure" {
		t.Fatalf("green on main, red on the PR: state %q", ci.State)
	}
}

// bst-ci#205: the branch rule still required "actionlint" after its job was
// folded into "Test", so the required check never reported and CI read
// pending forever, while "Test" failed on the PR's own ruff error (green on
// main). With nothing left running, a failure the PR caused gets a fix
// round; one that main shares stays a wait.
func TestMissingRequiredCheckStillSurfacesThePRsFailure(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.required = []string{"Lint"}
	r.fk.checks["pr"] = "matrix-no-lint-red"
	r.fk.checks["main"] = "matrix-no-lint"
	ci, err := r.a.forge.CIState(context.Background(), "o/r", "pr")
	if err != nil || ci.State != "failure" || len(ci.Failed) != 1 || ci.Failed[0].Name != "sailfin:tuna" {
		t.Fatalf("PR-caused failure hidden behind a missing required check: %+v err %v", ci, err)
	}
	r.fk.checks["main"] = "matrix-no-lint-red"
	if ci, _ := r.a.forge.CIState(context.Background(), "o/r", "pr"); ci.State != "pending" {
		t.Fatalf("a failure main shares must not block: %q", ci.State)
	}
}

// gtk-office-suite#1875: the PR said its "Render parity" check was the
// measurement, that check failed ("green -> amber"), and the reviewer, who
// saw no CI at all, approved; the merge closed the issue. The reviewer now
// sees every check on the head that has not passed, and the rule.
func TestReviewerSeesChecksThatHaveNotPassed(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r := newRig(t, "auto-merge", "PROMPT_LOG="+log)
	r.fk.required = []string{"Lint"}
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "matrix") // Lint (required) passed; sailfin:tuna failed
	r.tick(t)
	b, _ := os.ReadFile(log)
	var review string
	for _, p := range strings.Split(string(b), "=====") {
		if strings.Contains(p, "independent reviewer") {
			review = p
		}
	}
	if review == "" || !strings.Contains(review, "- sailfin:tuna: failure") || strings.Contains(review, "- Lint: success") {
		t.Fatalf("reviewer prompt lacks the checks that have not passed:\n%s", review)
	}
	if !strings.Contains(reviewerRules, "names a CI check as its measurement") {
		t.Fatal("reviewer is not told to hold a PR whose own measurement failed")
	}
}

// gtk-office-suite PR #3155: the decider ruled MERGE saying "CI on the PR
// head is now green throughout" while the real-document render had failed
// on the very baseline the PR set ("A: green -> amber"). It saw only the
// required checks, which were green. It now sees the rest that have not
// passed, and is told a failed one is not green.
func TestDeciderSeesChecksThatHaveNotPassed(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", "PROMPT_LOG="+log))
	r.fk.required = []string{"Lint"}
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "matrix")
	pr := r.fk.onlyPR()
	if _, err := r.a.roles.Decide(context.Background(), r.bead(t, 7), r.fk.issues[7], &pr.PRState); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(log)
	var dec string
	for _, p := range strings.Split(string(b), "=====") {
		if strings.Contains(p, "You decide on behalf of the maintainer") {
			dec = p
		}
	}
	if !strings.Contains(dec, "Head branch: hive-lite/7") { // tuna-mail#9: it wrote "HEAD of PR #102 branch"
		t.Fatalf("decider prompt does not name the PR's head branch:\n%s", dec)
	}
	if !strings.Contains(dec, "- sailfin:tuna: failure") {
		t.Fatalf("decider prompt lacks the failed non-required check:\n%s", dec)
	}
	if !strings.Contains(deciderRules, "is not green CI") {
		t.Fatal("decider not told that a failed check is not green")
	}
}

// tunaOS#6101, 2026-12-23: Pipelines-as-Code reported on a conflicting PR,
// GitHub ran none of the Actions checks, and the PR was parked as if the
// branch rule were wrong. A person had nothing to fix there: the conflict
// needs a conflict round.
func TestConflictedPRWithOnlyAnOutsideCheckGetsConflictRound(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.required = []string{"Lint"}
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "matrix-no-lint") // another check passes; Lint never comes
	pr := r.fk.onlyPR()
	oldHead := pr.Head.SHA
	mainTip := r.pushToMain(t, "README.md", "a line someone else landed")
	r.fk.conflict = true
	b := r.bead(t, 7)
	if _, err := r.a.store.db.Exec(`UPDATE beads SET stage_since = ? WHERE id = ?`, time.Now().Add(-2*time.Hour).Unix(), b.ID); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4 && strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)) == oldHead; i++ {
		r.tick(t)
	}
	if ps := parents(t, r.remote, pr.Head.Ref); len(ps) != 2 || ps[1] != mainTip {
		t.Fatalf("want the base merged in, got parents %v; bead %+v", ps, r.bead(t, 7))
	}
}

// ...and when nothing failed, a required check that never reports while
// every other check finished parks the PR with the check's name after an
// hour, instead of a silent wait; a person must fix the branch rule. Once
// the gate passes, the PR goes back into the pipeline by itself.
func TestRequiredCheckThatNeverReportsIsEscalated(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.a.cfg.Governor.MaxDecisions = 0
	r.fk.required = []string{"actionlint"}
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success") // "test" passes; "actionlint" never comes
	r.tick(t)
	if b := r.bead(t, 7); b.Stage != StPROpen {
		t.Fatalf("parked too early: %+v", b)
	}
	b := r.bead(t, 7)
	if _, err := r.a.store.db.Exec(`UPDATE beads SET stage_since = ? WHERE id = ?`, time.Now().Add(-2*time.Hour).Unix(), b.ID); err != nil {
		t.Fatal(err)
	}
	r.tick(t)
	b = r.bead(t, 7)
	if b.Stage != StNeedsHuman || !strings.Contains(b.LastError, `"actionlint"`) || !gateParked(b.LastError) {
		t.Fatalf("want a gate park naming the check, got %+v", b)
	}
}

// The decider's Discussion labelled an agent's comment posted from the
// owner's account "(maintainer)", and the evidence check then rejected the
// ruling for trusting that label: 27 of 35 rejections on 2026-12-18, each a
// ruling spent. The prompt now says such a comment is an agent's.
func TestDiscussionMarksAgentComments(t *testing.T) {
	var s strings.Builder
	c := Comment{ID: 1234, Body: "Decision: do X.\n\n-- hive: backend=agy", AuthorAssociation: "OWNER"}
	c.User.Login = "hanthor"
	h := Comment{ID: 5678, Body: "Yes, ship it.", AuthorAssociation: "OWNER"}
	h.User.Login = "hanthor"
	writeComments(&s, []Comment{c, h})
	out := s.String()
	if strings.Contains(out, "hanthor (maintainer), issuecomment-1234") || !strings.Contains(out, "issuecomment-1234") || !strings.Contains(out, "an agent") {
		t.Fatalf("agent comment not marked:\n%s", out)
	}
	if !strings.Contains(out, "hanthor (maintainer), issuecomment-5678") {
		t.Fatalf("the maintainer's own comment lost its label:\n%s", out)
	}
	// Three rulings were still rejected after that: the claim said "Earlier
	// ruling: ..." and the check, rightly strict since tuna-mail#14, wants
	// the word agent. The rules say how to cite one, and that form passes.
	if !strings.Contains(deciderRules, `begin the claim with "An agent's comment:"`) || !agentWordRE.MatchString("An agent's comment: \"stays open\"") {
		t.Fatal("the decider is not told how to cite an agent's comment")
	}
}

// GitHub reads closing keywords in commit messages too, and a squash merge
// carries them. A worker wrote "the PR must say `Refs #1022`, not
// `Closes #1022`" in its summary, the summary went into the commit message,
// and the merge closed spindle#1022 that the decider had kept open. The PR
// description alone decides whether the issue closes.
func TestCommitMessageNeverClosesTheIssue(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.a.cfg.Agents["fake"].Cmd = []string{"sh", "-c", "cat >/dev/null; echo x >> README.md; echo '{\"summary\":\"Partial. The PR must say Refs #7, not `Closes #7`.\",\"partial\":true}'"}
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	msg := sh(t, r.remote, "git", "log", "-1", "--format=%B", "hive-lite/7")
	if closingRE(7).MatchString(msg) {
		t.Fatalf("commit message would close #7:\n%s", msg)
	}
}

// RUN: the decider asks for a CI run no agent can start; hive-lite checks it
// publishes nothing, dispatches it, waits, and the decider rules again on its
// result (20 of 55 escalations on 2026-12-18 needed only a run).
func TestRunRulingDispatchesAndRulesOnTheResult(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	run := `{"decision":"RUN","run":{"workflow":"check.yml","ref":"main","inputs":{"publish":"false"},"dispatch":true},"rationale":"Measure it.","evidence":[{"kind":"file","ref":".github/workflows/check.yml","claim":"the workflow"}]}`
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "PROMPT_LOG="+log, "DECISION_JSON="+run))
	dir := filepath.Join(t.TempDir(), "wf")
	sh(t, filepath.Dir(dir), "git", "clone", "-q", r.remote, dir)
	os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755)
	os.WriteFile(filepath.Join(dir, ".github", "workflows", "check.yml"), []byte("on:\n  workflow_dispatch:\n    inputs:\n      publish:\n        default: 'true'\njobs: {}\n"), 0o644)
	sh(t, dir, "git", "add", ".")
	sh(t, dir, "git", "-c", "user.name=h", "-c", "user.email=h@h", "commit", "-qm", "wf")
	sh(t, dir, "git", "push", "-q", "origin", "main")
	r.fk.issues[7] = &Issue{Number: 7, Title: "Measure it", Body: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t) // worker: no change
	r.clearBackoff(t)
	r.tick(t) // decider: RUN
	b := r.bead(t, 7)
	if b.Plumb == "" || len(r.fk.runs) != 1 || !strings.Contains(strings.Join(r.fk.writes, "\n"), "POST /actions/workflows/check.yml/dispatches") {
		t.Fatalf("no dispatch: %+v writes %v", b, r.fk.writes)
	}
	r.clearBackoff(t)
	r.tick(t) // the run is still going: nothing else moves the item
	if b := r.bead(t, 7); b.Plumb == "" || b.RunsUsed != 1 || b.Decisions != 0 {
		t.Fatalf("left the run early: %+v", b)
	}
	r.fk.mu.Lock()
	r.fk.runs[0].Status, r.fk.runs[0].Conclusion = "completed", "failure"
	r.fk.mu.Unlock()
	r.clearBackoff(t)
	r.tick(t) // done: the decider rules again, with the result
	p, _ := os.ReadFile(log)
	parts := strings.Split(string(p), "=====")
	var last string
	for _, x := range parts {
		if strings.Contains(x, "You decide on behalf of the maintainer") {
			last = x
		}
	}
	if !strings.Contains(last, "finished: failure") || !strings.Contains(last, "assertion failed") || !strings.Contains(last, "report") {
		t.Fatalf("the decider did not get the run's result:\n%s", last)
	}
	// the result went into the status comment, which the next ruling then
	// edited over: one comment on the issue, never a new one per event
	if c := r.fk.comments[7]; len(c) != 1 || !strings.Contains(c[0].Body, statusMarker) || r.fk.edits < 2 {
		t.Fatalf("want one status comment, edited: %d edits\n%s", r.fk.edits, comments(r, 7))
	}
}

// tuna-desktop, 2026-12-22: 13 dispatches of the same full battery on main in 8
// hours, one per item. A dispatched run answers other items too, until the
// decider that got its result asks again.
func TestDispatchReusesARecentRun(t *testing.T) {
	ago := func(d time.Duration) string { return time.Now().Add(-d).UTC().Format(time.RFC3339) }
	spec := RunSpec{Workflow: "check.yml", Ref: "main", Dispatch: true}
	onPR := RunSpec{Workflow: "check.yml", Ref: "work-7", Dispatch: true}
	inputs := RunSpec{Workflow: "check.yml", Ref: "main", Dispatch: true, Inputs: map[string]string{"publish": "false"}}
	run := func(status, conclusion, event, sha string, age time.Duration) WorkflowRun {
		return WorkflowRun{ID: 77, Status: status, Conclusion: conclusion, Event: event, HeadSHA: sha, CreatedAt: ago(age)}
	}
	for name, tc := range map[string]struct {
		spec     RunSpec
		run      WorkflowRun
		lastSpec string
		reuse    bool
	}{
		"in progress":             {spec, run("in_progress", "", "workflow_dispatch", "old", time.Hour), "", true},
		"failed":                  {spec, run("completed", "failure", "workflow_dispatch", "main", time.Hour), "", true},
		"cancelled":               {spec, run("completed", "cancelled", "workflow_dispatch", "main", time.Hour), "", false},
		"too old":                 {spec, run("completed", "success", "workflow_dispatch", "main", 4*time.Hour), "", false},
		"a push run":              {spec, run("completed", "success", "push", "main", time.Hour), "", false},
		"with inputs":             {inputs, run("in_progress", "", "workflow_dispatch", "main", time.Hour), "", false},
		"asked again":             {spec, run("completed", "failure", "workflow_dispatch", "main", time.Hour), runSpecKey(spec), false},
		"PR head, same commit":    {onPR, run("in_progress", "", "workflow_dispatch", "work-7", time.Hour), "", true},
		"PR head, another commit": {onPR, run("in_progress", "", "workflow_dispatch", "old", time.Hour), "", false},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, "auto-merge", "WORKER_NOCHANGE=1")
			r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
			r.tick(t)
			b := r.bead(t, 7)
			b.RunsLastSpec = tc.lastSpec
			r.fk.runs = []WorkflowRun{tc.run}
			s := tc.spec
			if err := r.a.gov.startRun(context.Background(), b, &Decision{Decision: "RUN", Run: &s, RunID: "test"}); err != nil {
				t.Fatal(err)
			}
			started := strings.Contains(strings.Join(r.fk.writes, "\n"), "/dispatches")
			var p plumbing
			if err := json.Unmarshal([]byte(b.Plumb), &p); err != nil {
				t.Fatal(err)
			}
			if started == tc.reuse || (p.RunID == 77) != tc.reuse || (p.Reused != "") != tc.reuse {
				t.Fatalf("reuse %v, but started a run: %v, and wait for %+v", tc.reuse, started, p)
			}
			if tc.reuse && tc.run.HeadSHA == "old" && !strings.Contains(p.Reused, "commit old, while main was at main") {
				t.Fatalf("the decider is not told that the run is of another commit: %s", p.Reused)
			}
			if tc.reuse && tc.run.Status == "completed" {
				b.BackoffUntil = 0
				if _, ok := r.a.gov.followRun(context.Background(), b, r.fk.issues[7], nil); !ok || !strings.Contains(b.DecideWhy, "No new run was started") || b.RunsLastSpec != runSpecKey(spec) {
					t.Fatalf("the result did not go back to the decider: %+v", b)
				}
			}
		})
	}
}

func TestGreenRunRefreshesRunBudget(t *testing.T) {
	run := `{"decision":"RUN","run":{"workflow":"check.yml","ref":"main","inputs":{"publish":"false"},"dispatch":true},"rationale":"Measure it.","evidence":[{"kind":"file","ref":".github/workflows/check.yml","claim":"the workflow"}]}`
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "DECISION_JSON="+run))
	dir := filepath.Join(t.TempDir(), "wf")
	sh(t, filepath.Dir(dir), "git", "clone", "-q", r.remote, dir)
	os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755)
	os.WriteFile(filepath.Join(dir, ".github", "workflows", "check.yml"), []byte("on:\n  workflow_dispatch:\n    inputs:\n      publish:\n        default: 'true'\njobs: {}\n"), 0o644)
	sh(t, dir, "git", "add", ".")
	sh(t, dir, "git", "-c", "user.name=h", "-c", "user.email=h@h", "commit", "-qm", "wf")
	sh(t, dir, "git", "push", "-q", "origin", "main")
	issue := &Issue{Number: 7, Title: "Measure it", Body: "x", Labels: []Label{{"hive/actionable"}}}
	r.fk.issues[7] = issue
	r.tick(t)
	b := r.bead(t, 7)
	r.fk.runs = []WorkflowRun{{ID: 77, Status: "completed", Conclusion: "success", HTMLURL: "https://example/run"}}
	p, _ := json.Marshal(plumbing{RunSpec: RunSpec{Workflow: "check.yml", Ref: "main", Dispatch: true,
		Inputs: map[string]string{"publish": "false"}}, Since: time.Now().Unix(), RunID: 77})
	b.RunsUsed, b.RunsTotal, b.Plumb, b.Stage, b.BackoffUntil = maxRuns, maxRuns, string(p), StNeedsHuman, 0
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.a.gov.followRun(context.Background(), b, issue, nil); !ok {
		t.Fatal("finished green RUN did not return to the decider")
	}
	r.clearBackoff(t)
	r.tick(t)
	b = r.bead(t, 7)
	if b.Plumb == "" || b.RunsUsed != 1 || b.RunsTotal != maxRuns+1 || b.Escalated ||
		!strings.Contains(strings.Join(r.fk.writes, "\n"), "POST /actions/workflows/check.yml/dispatches") {
		t.Fatalf("green run did not refresh the budget for a follow-up RUN: %+v", b)
	}
	b.RunsTotal = 1
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	complete := func(id int64, workflow, conclusion string, used int) {
		t.Helper()
		spec := RunSpec{Workflow: workflow, Ref: "main", Dispatch: true, Inputs: map[string]string{"publish": "false"}}
		run := WorkflowRun{ID: id, Status: "completed", Conclusion: conclusion, HTMLURL: "https://example/run"}
		r.fk.runs = []WorkflowRun{run}
		p, _ := json.Marshal(plumbing{RunSpec: spec, Since: time.Now().Unix(), RunID: id})
		b.RunsUsed, b.RunsTotal, b.Plumb, b.Stage, b.BackoffUntil = used, b.RunsTotal+1, string(p), StNeedsHuman, 0
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
		if _, ok := r.a.gov.followRun(context.Background(), b, issue, nil); !ok {
			t.Fatalf("run %d did not return to the decider", id)
		}
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
		b = r.bead(t, 7)
	}
	complete(78, "different.yml", "timed_out", 1)
	if b.RunsUsed != 1 {
		t.Fatalf("timed-out RUN refreshed the failure budget: %+v", b)
	}
	complete(79, "startup.yml", "startup_failure", 1)
	if b.RunsUsed != 1 {
		t.Fatalf("startup-failed RUN refreshed the failure budget: %+v", b)
	}
	noStart := plumbing{RunSpec: RunSpec{Workflow: "not-started.yml", Ref: "main", Dispatch: true,
		Inputs: map[string]string{"publish": "false"}},
		Since: time.Now().Add(-plumbStart - time.Minute).Unix()}
	r.fk.runs = nil
	p, _ = json.Marshal(noStart)
	b.RunsUsed, b.RunsTotal, b.Plumb = 2, b.RunsTotal+1, string(p)
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.a.gov.followRun(context.Background(), b, issue, nil); !ok || b.RunsUsed != 2 {
		t.Fatalf("dispatch that started no run refreshed the failure budget: %+v", b)
	}
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	complete(80, "not-started.yml", "success", 2)
	if b.RunsUsed != 2 {
		t.Fatalf("repeated identical RUN spec refreshed the failure budget: %+v", b)
	}
	if _, err := r.a.roles.Decide(context.Background(), b, issue, nil); err == nil ||
		!strings.Contains(err.Error(), "2 RUNs in this failure streak") {
		t.Fatalf("third RUN with the same spec was not refused: %v", err)
	}
	b.RunsUsed, b.RunsTotal = 0, maxRunAttempts
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	if _, err := r.a.roles.Decide(context.Background(), b, issue, nil); err == nil ||
		!strings.Contains(err.Error(), "6 total RUNs") {
		t.Fatalf("per-item RUN loop guard did not refuse another RUN: %v", err)
	}
}

func TestRunConclusionFailureClassification(t *testing.T) {
	for conclusion, wantFailed := range map[string]bool{
		"success":         false,
		"cancelled":       false,
		"failure":         true,
		"timed_out":       true,
		"startup_failure": true,
		"neutral":         true,
		"":                true,
	} {
		if got := runConclusionFailed(conclusion); got != wantFailed {
			t.Errorf("runConclusionFailed(%q) = %t, want %t", conclusion, got, wantFailed)
		}
	}
}

func TestFailedRunDispatchConsumesRunBudget(t *testing.T) {
	r := newRig(t, "auto-merge", "WORKER_NOCHANGE=1")
	b := &Bead{ID: beadID("missing/repo", 7), Repo: "missing/repo", Issue: 7, Stage: StNeedsHuman}
	d := &Decision{Decision: "RUN", Run: &RunSpec{Workflow: "check.yml", Ref: "main", Dispatch: true}, RunID: "test"}
	if err := r.a.gov.applyDecision(context.Background(), b, &Issue{Number: 7}, nil, d); err == nil {
		t.Fatal("dispatch to a missing repository succeeded")
	}
	if b.RunsUsed != 1 || b.RunsTotal != 1 {
		t.Fatalf("failed dispatch did not consume the RUN guard: %+v", b)
	}
}

// A RUN that publishes, or runs on a ref other than main or the PR's
// head, is refused before anything is dispatched.
func TestRunThatPublishesIsRefused(t *testing.T) {
	dir := t.TempDir()
	wf := filepath.Join(dir, ".github", "workflows")
	os.MkdirAll(wf, 0o755)
	os.WriteFile(filepath.Join(wf, "gated.yml"), []byte("on:\n  workflow_dispatch:\n    inputs:\n      publish:\n        type: boolean\n      flavor:\n        type: string\njobs:\n  b:\n    steps:\n      - run: podman push x\n"), 0o644)
	os.WriteFile(filepath.Join(wf, "ungated.yml"), []byte("on:\n  workflow_dispatch:\njobs:\n  b:\n    uses: ./.github/workflows/push.yml\n"), 0o644)
	os.WriteFile(filepath.Join(wf, "push.yml"), []byte("on: workflow_call\njobs:\n  p:\n    steps:\n      - uses: docker/build-push-action@v6\n        with:\n          push: true\n"), 0o644)
	os.WriteFile(filepath.Join(wf, "nightly.yml"), []byte("on:\n  schedule:\n    - cron: '0 3 * * *'\njobs: {}\n"), 0o644)
	pr := &PRState{}
	pr.Head.Ref = "hive-lite/7"
	for _, tc := range []struct {
		spec RunSpec
		ok   bool
	}{
		{RunSpec{Workflow: "gated.yml", Dispatch: true, Inputs: map[string]string{"publish": "false", "flavor": "base"}}, true},
		{RunSpec{Workflow: "gated.yml", Dispatch: true, Inputs: map[string]string{"flavor": "base"}}, false},                        // publish left at its default
		{RunSpec{Workflow: "gated.yml", Dispatch: true, Inputs: map[string]string{"publish": "true"}}, false},                       // publishes
		{RunSpec{Workflow: "gated.yml", Dispatch: true, Inputs: map[string]string{"publish": "false", "flavor": "release"}}, false}, // a value that publishes
		{RunSpec{Workflow: "gated.yml", Dispatch: true, Inputs: map[string]string{"publish": "false", "nope": "x"}}, false},         // undeclared input
		{RunSpec{Workflow: "ungated.yml", Dispatch: true}, false},                                                                   // publishes via a called workflow
		{RunSpec{Workflow: "nightly.yml", Dispatch: true}, false},                                                                   // no workflow_dispatch
		{RunSpec{Workflow: "nightly.yml"}, true},                                                                                    // wait for the nightly
		{RunSpec{Workflow: "nightly.yml", Ref: "hive-lite/7"}, true},                                                                // the PR's head
		{RunSpec{Workflow: "nightly.yml", Ref: "other"}, false},
		{RunSpec{Workflow: "../../etc/passwd"}, false},
		{RunSpec{Workflow: "missing.yml"}, false},
	} {
		spec := tc.spec
		if why := checkRun(&spec, dir, "main", pr, false, pacConf{Prefix: defaultPaCPrefix}); (why == "") != tc.ok {
			t.Errorf("%+v: ok=%v want %v (%s)", tc.spec, why == "", tc.ok, why)
		}
	}
}

func TestRunRefusalWithoutOpenPRExplainsAllowedRef(t *testing.T) {
	dir := t.TempDir()
	wf := filepath.Join(dir, ".github", "workflows")
	os.MkdirAll(wf, 0o755)
	os.WriteFile(filepath.Join(wf, "nightly.yml"), []byte("on:\n  schedule:\n    - cron: '0 3 * * *'\njobs: {}\n"), 0o644)

	spec := RunSpec{Workflow: "nightly.yml", Ref: "work-branch"}
	why := checkRun(&spec, dir, "main", nil, false, pacConf{Prefix: defaultPaCPrefix})
	if !strings.Contains(why, "no open PR") || !strings.Contains(why, `only the default branch "main" is allowed`) {
		t.Fatalf("refusal did not explain the no-PR rule: %s", why)
	}
}

func TestRefusedRunRefIsFedToNextDeciderWithoutSpendingRuling(t *testing.T) {
	t.Setenv("GIT_CONFIG_VALUE_1", "all")
	run := `{"decision":"RUN","run":{"workflow":"check.yml","ref":"hive-lite/152-prune-experiment-testing","dispatch":false},"rationale":"Check the work branch.","evidence":[{"kind":"file","ref":".github/workflows/check.yml","claim":"the workflow"}]}`
	retry := `{"decision":"DIRECT","direction":"Append one line to README.md.","rationale":"A small change can proceed.","evidence":[{"kind":"file","ref":"README.md","claim":"the project readme"}]}`
	log := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "PROMPT_LOG="+log, "DECISION_JSON="+run, "DECISION_RETRY_JSON="+retry))
	second := *r.a.cfg.Agents["judge"]
	second.Name = "judge2"
	r.a.cfg.Agents["judge2"] = &second
	r.a.cfg.Roles.Decider = []string{"judge", "judge2"}
	r.a.cfg.Roles.InOrder = append(r.a.cfg.Roles.InOrder, "decider")

	dir := filepath.Join(t.TempDir(), "wf")
	sh(t, filepath.Dir(dir), "git", "clone", "-q", r.remote, dir)
	os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755)
	os.WriteFile(filepath.Join(dir, ".github", "workflows", "check.yml"), []byte("on:\n  schedule:\n    - cron: '0 3 * * *'\njobs: {}\n"), 0o644)
	sh(t, dir, "git", "add", ".")
	sh(t, dir, "git", "-c", "user.name=h", "-c", "user.email=h@h", "commit", "-qm", "workflow")
	sh(t, dir, "git", "push", "-q", "origin", "main")

	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Body: "y", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	beforeDecisions := r.bead(t, 7).Decisions
	r.clearBackoff(t)
	r.tick(t)

	prompts, _ := os.ReadFile(log)
	parts := strings.Split(string(prompts), "=====\n")
	var secondPrompt string
	for _, p := range parts {
		if strings.Contains(p, "The previous decider's RUN was refused by hive-lite") {
			secondPrompt = p
		}
	}
	if !strings.Contains(secondPrompt, "no open PR is available") ||
		!strings.Contains(secondPrompt, "only the default branch \"main\" is allowed") {
		t.Fatalf("the refusal was not fed to the next decider in the same call:\n%s", prompts)
	}
	if b := r.bead(t, 7); b.Decisions != beforeDecisions+1 || b.Direction != "Append one line to README.md." {
		t.Fatalf("the rejected ref spent a ruling or the next ruling was lost: %+v", b)
	}
}

func TestRefusedRunRefEscalatesAfterBoundedRetries(t *testing.T) {
	t.Setenv("GIT_CONFIG_VALUE_1", "all")
	run := `{"decision":"RUN","run":{"workflow":"check.yml","ref":"bad-branch","dispatch":false},"rationale":"Check the work branch.","evidence":[{"kind":"file","ref":"README.md","claim":"the repository"}]}`
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "DECISION_JSON="+run))
	r.a.cfg.Governor.MaxDecisions = 3

	dir := filepath.Join(t.TempDir(), "wf")
	sh(t, filepath.Dir(dir), "git", "clone", "-q", r.remote, dir)
	wf := filepath.Join(dir, ".github", "workflows")
	if err := os.MkdirAll(wf, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wf, "check.yml"), []byte("on:\n  schedule:\n    - cron: '0 3 * * *'\njobs: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sh(t, dir, "git", "add", ".")
	sh(t, dir, "git", "-c", "user.name=h", "-c", "user.email=h@h", "commit", "-qm", "workflow")
	sh(t, dir, "git", "push", "-q", "origin", "main")

	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Body: "y", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	for attempt := 1; attempt <= maxDeciderRejections; attempt++ {
		r.clearBackoff(t)
		r.tick(t)
		b := r.bead(t, 7)
		if b.Decisions != 0 {
			t.Fatalf("refusal %d spent a ruling: %+v", attempt, b)
		}
		if attempt < maxDeciderRejections && (b.Escalated || !strings.Contains(b.LastError, "RUN ref rejected")) {
			t.Fatalf("refusal %d was not tracked for bounded retry: %+v", attempt, b)
		}
	}
	if b := r.bead(t, 7); !b.Escalated {
		t.Fatalf("the ref rejection did not escalate after %d attempts: %+v", maxDeciderRejections, b)
	}
}

func TestDeciderFeedbackDoesNotMislabelNonRefusal(t *testing.T) {
	run := `{"decision":"RUN","run":{"workflow":"check.yml","ref":"main","dispatch":false},"rationale":"Check the default branch.","evidence":[{"kind":"file","ref":"README.md","claim":"the repository"}]}`
	log := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "PROMPT_LOG="+log, "DECISION_JSON="+run))
	second := *r.a.cfg.Agents["judge"]
	second.Name = "judge2"
	r.a.cfg.Agents["judge2"] = &second
	r.a.cfg.Roles.Decider = []string{"judge", "judge2"}
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Body: "y", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	b := r.bead(t, 7)
	b.RunsUsed = maxRuns
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.clearBackoff(t)
	r.tick(t)

	prompts, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	var retryPrompt string
	for _, prompt := range strings.Split(string(prompts), "=====\n") {
		if strings.Contains(prompt, "The previous decider's RUN was refused by hive-lite") {
			retryPrompt = prompt
		}
	}
	if !strings.Contains(retryPrompt, "this item has had its "+strconv.Itoa(maxRuns)+" RUNs") ||
		!strings.Contains(retryPrompt, "Correct the RUN or choose a different decision.") {
		t.Fatalf("feedback did not explain the run-limit refusal:\n%s", prompts)
	}
	if strings.Contains(retryPrompt, "using only a ref explicitly allowed above") {
		t.Fatalf("non-refusal feedback incorrectly asked for a different ref:\n%s", retryPrompt)
	}
}

// The stall sweep: an item in a PR stage for over 6 hours with nothing
// running goes to the decider with the reason, whatever kept it there
// (bst-ci PR #205 sat 3 hours on a required check that never came, and
// nothing in hive-lite noticed). No item stays in a stage forever.
func TestStalledPRGoesToTheDecider(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", "PROMPT_LOG="+log))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "pending") // CI never finishes
	r.tick(t)
	if b := r.bead(t, 7); b.Stage != StPROpen || b.Decisions != 0 {
		t.Fatalf("want a PR waiting on CI: %+v", b)
	}
	b := r.bead(t, 7)
	if _, err := r.a.store.db.Exec(`UPDATE beads SET stage_since = ? WHERE id = ?`, time.Now().Add(-7*time.Hour).Unix(), b.ID); err != nil {
		t.Fatal(err)
	}
	r.tick(t)
	p, _ := os.ReadFile(log)
	if b := r.bead(t, 7); b.Decisions != 1 || !strings.Contains(string(p), "stalled in 030-pr-open") {
		t.Fatalf("a stalled PR was not ruled on: %+v", b)
	}
}

func TestStallSweepWaitsForCoolingBackoff(t *testing.T) {
	tests := []struct {
		name      string
		stage     string
		lastErr   string
		role      string
		direction bool
	}{
		{
			name:      "fixing",
			stage:     StFixing,
			lastErr:   errLimit.Error() + ": every worker agent is cooling down",
			role:      "worker",
			direction: true,
		},
		{
			name:    "pr-open quorum",
			stage:   StPROpen,
			lastErr: errLimit.Error() + ": review quorum: 1 of 2 approvals on abc1234 (have: claude); waiting for a free reviewer",
			role:    "reviewer",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := withDecider(newRig(t, "auto-merge"))
			issue := &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
			r.fk.issues[7] = issue
			r.tick(t)
			r.fk.syncHeads(t, r.remote, "success")
			pr := r.fk.onlyPR()
			if pr == nil {
				t.Fatal("no PR")
			}

			b := r.bead(t, 7)
			b.Stage, b.LastError, b.BackoffUntil = tt.stage, tt.lastErr, time.Now().Add(time.Hour).Unix()
			b.Decisions = r.a.cfg.Governor.MaxDecisions
			b.DirectionPending = tt.direction
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
			if _, err := r.a.store.db.Exec(`UPDATE beads SET stage_since = ? WHERE id = ?`, time.Now().Add(-7*time.Hour).Unix(), b.ID); err != nil {
				t.Fatal(err)
			}

			c, ok := r.a.gov.step(context.Background(), b, issue, &pr.PRState, "")
			if ok || b.Stage != tt.stage || b.Escalated || b.Decisions != r.a.cfg.Governor.MaxDecisions {
				t.Fatalf("cooling wait was swept: candidate=%+v ok=%v bead=%+v", c, ok, b)
			}

			b.BackoffUntil = 0
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
			c, ok = r.a.gov.step(context.Background(), b, issue, &pr.PRState, "")
			if !ok || c.role != tt.role || b.Stage != tt.stage || b.Escalated || b.Decisions != r.a.cfg.Governor.MaxDecisions {
				t.Fatalf("did not resume normally after cooldown: candidate=%+v ok=%v bead=%+v", c, ok, b)
			}
		})
	}

	t.Run("no backoff", func(t *testing.T) {
		r := withDecider(newRig(t, "auto-merge"))
		issue := &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
		r.fk.issues[7] = issue
		r.tick(t)
		r.fk.syncHeads(t, r.remote, "success")
		pr := r.fk.onlyPR()
		if pr == nil {
			t.Fatal("no PR")
		}
		b := r.bead(t, 7)
		b.Stage, b.LastError, b.BackoffUntil = StPROpen, "stuck", 0
		b.Decisions = r.a.cfg.Governor.MaxDecisions
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
		if _, err := r.a.store.db.Exec(`UPDATE beads SET stage_since = ? WHERE id = ?`, time.Now().Add(-7*time.Hour).Unix(), b.ID); err != nil {
			t.Fatal(err)
		}

		c, ok := r.a.gov.step(context.Background(), b, issue, &pr.PRState, "")
		if ok || b.Stage != StNeedsHuman || !b.Escalated || b.Decisions != r.a.cfg.Governor.MaxDecisions || !strings.Contains(b.LastError, "stalled in "+StPROpen) {
			t.Fatalf("genuinely stalled PR was not swept: candidate=%+v ok=%v bead=%+v", c, ok, b)
		}
	})
}

// The plumber reads clogs from the logs once per kind, not per item, and
// leaves usage limits out (agent selection handles those).
func TestPlumberDigestGroupsClogs(t *testing.T) {
	dir := t.TempDir()
	lg := filepath.Join(dir, "spoke.log")
	now := time.Now().UTC()
	line := func(d time.Duration, s string) string {
		return now.Add(-d).Format("2006/01/02 15:04:05") + " " + s + "\n"
	}
	os.WriteFile(lg, []byte(line(time.Hour, "o/r#1: worker failed: claude: the agent made no change; the agent said: x")+
		line(time.Hour, "o/r#2: worker failed: claude: the agent made no change; the agent said: x")+
		line(time.Hour, "agent kiro: usage limit, cooling until later")+
		line(9*time.Hour, "o/r#3: decider failed: old")), 0o644)
	cfg := &Config{DataDir: dir}
	cfg.Plumber.Logs = []string{lg}
	st, err := openStore(filepath.Join(dir, "hive.db"))
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	d := (&Plumber{cfg: cfg}).Digest(now.Add(-6 * time.Hour))
	if !strings.Contains(d, "- 2x ") || strings.Contains(d, "usage limit") || strings.Contains(d, "old") {
		t.Fatalf("digest:\n%s", d)
	}
}

// tunaOS#5487 and gtk-office-suite#3040, the first waits: the decider waited
// for a run already in progress on the PR's head, and only runs created
// after the ruling counted, so it would have waited 26 hours. A wait takes
// the run still going, or the next one.
func TestRunWaitTakesTheRunInProgress(t *testing.T) {
	r := newRig(t, "auto-merge")
	old := time.Now().Add(-20 * time.Minute).UTC().Format(time.RFC3339)
	r.fk.runs = []WorkflowRun{{ID: 7, Status: "in_progress", CreatedAt: old}, {ID: 6, Status: "completed", Conclusion: "failure", CreatedAt: old}}
	p := plumbing{RunSpec: RunSpec{Workflow: "ci.yml", Ref: "main"}, Since: time.Now().Unix()}
	run, err := r.a.forge.FindRun(context.Background(), "o/r", p)
	if err != nil || run == nil || run.ID != 7 {
		t.Fatalf("want the run in progress, got %+v %v", run, err)
	}
	r.fk.runs[0].Status = "completed"
	if run, _ := r.a.forge.FindRun(context.Background(), "o/r", p); run != nil {
		t.Fatalf("a run finished before the ruling is not the one waited for: %+v", run)
	}
}

// gtk-office-suite#3041: a RUN was the item's third and last ruling, so the
// run's result went to a person instead of back to the decider. A RUN only
// gathers facts: it uses no ruling, and an item gets at most two failing
// RUNs per streak (with a separate six-RUN total loop guard).
func TestRunUsesNoRuling(t *testing.T) {
	run := `{"decision":"RUN","run":{"workflow":"check.yml","dispatch":false},"rationale":"Measure it.","evidence":[{"kind":"file","ref":".github/workflows/check.yml","claim":"the workflow"}]}`
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "DECISION_JSON="+run))
	dir := filepath.Join(t.TempDir(), "wf")
	sh(t, filepath.Dir(dir), "git", "clone", "-q", r.remote, dir)
	os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755)
	os.WriteFile(filepath.Join(dir, ".github", "workflows", "check.yml"), []byte("on:\n  schedule:\n    - cron: '0 3 * * *'\njobs: {}\n"), 0o644)
	sh(t, dir, "git", "add", ".")
	sh(t, dir, "git", "-c", "user.name=h", "-c", "user.email=h@h", "commit", "-qm", "wf")
	sh(t, dir, "git", "push", "-q", "origin", "main")
	r.fk.issues[7] = &Issue{Number: 7, Title: "Measure it", Body: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t) // worker: no change
	b := r.bead(t, 7)
	b.Decisions = r.a.cfg.Governor.MaxDecisions - 1 // one ruling left
	r.a.store.Save(b)
	finish := func() {
		r.fk.mu.Lock()
		r.fk.runs = []WorkflowRun{{ID: int64(900 + len(r.fk.writes)), Status: "completed", Conclusion: "failure", CreatedAt: time.Now().Add(time.Minute).UTC().Format(time.RFC3339)}}
		r.fk.mu.Unlock()
	}
	r.clearBackoff(t)
	r.tick(t) // decider: RUN, its last ruling left untouched
	if b := r.bead(t, 7); b.Plumb == "" || b.RunsUsed != 1 || b.Decisions != r.a.cfg.Governor.MaxDecisions-1 {
		t.Fatalf("RUN used a ruling: %+v", b)
	}
	for i := 0; i < 3; i++ {
		finish()
		r.clearBackoff(t)
		r.tick(t) // the result goes back to the decider, which asks for another run
	}
	b = r.bead(t, 7)
	if b.RunsUsed != maxRuns || b.RunsTotal != maxRuns || !strings.Contains(b.LastError, "run refused: this item has had its 2 RUNs in this failure streak") {
		t.Fatalf("want two RUNs then a refusal: %+v", b)
	}
}

// James, 2026-12-18 on tuna-desktop#1518 (needs runs on a physical
// laptop): work that truly needs a person goes to a queue that notifies
// them, and no agent revisits it until they act. An escalation assigns the
// maintainer and @-mentions them; the item stays frozen through ticks and
// the stall clock; the maintainer's comment is their answer and goes to
// the decider, with the item back in the pipeline.
func TestEscalationQueuesForTheMaintainer(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "PROMPT_LOG="+log, `DECISION_JSON={"decision":"ESCALATE","rationale":"It needs runs on the physical laptop."}`))
	r.a.cfg.Governor.Maintainer = "boss"
	r.fk.issues[7] = &Issue{Number: 7, Title: "Bench it", Body: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t) // worker: no change
	r.clearBackoff(t)
	r.tick(t) // decider: ESCALATE
	b := r.bead(t, 7)
	if !b.Escalated || !strings.Contains(strings.Join(r.fk.writes, "\n"), "POST /issues/7/assignees") || !strings.Contains(comments(r, 7), "@boss") {
		t.Fatalf("not queued for the maintainer: %+v\nwrites %v\n%s", b, r.fk.writes, comments(r, 7))
	}
	decides := func() int {
		p, _ := os.ReadFile(log)
		return strings.Count(string(p), "You decide on behalf of the maintainer")
	}
	before := decides()
	b.Decisions = 0 // even with rulings left (an older park), nothing revisits it
	r.a.store.Save(b)
	r.a.store.db.Exec(`UPDATE beads SET stage_since = ? WHERE id = ?`, time.Now().Add(-9*time.Hour).Unix(), b.ID)
	for i := 0; i < 3; i++ {
		r.clearBackoff(t)
		r.tick(t)
	}
	if n := decides(); n != before {
		t.Fatalf("an agent revisited a queued item: %d decider runs, want %d", n, before)
	}
	r.fk.mu.Lock()
	r.fk.comments[7] = append(r.fk.comments[7], Comment{ID: 77, Body: "Use the numbers from my laptop run; table attached.", User: User{"boss"}, AuthorAssociation: "OWNER", CreatedAt: time.Now().Add(-2 * time.Second)})
	r.fk.issues[7].UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	r.fk.mu.Unlock()
	r.clearBackoff(t)
	r.tick(t) // the maintainer answered: the decider rules with the answer
	p, _ := os.ReadFile(log)
	if decides() != before+1 || !strings.Contains(string(p), "Use the numbers from my laptop run") {
		t.Fatalf("the maintainer's answer did not reach the decider")
	}
	if !strings.Contains(strings.Join(r.fk.writes, "\n"), "DELETE /issues/7/assignees") {
		t.Fatalf("not taken out of the maintainer's queue: %v", r.fk.writes)
	}
	// The decider escalated again. The answer it ruled on is spent: it
	// must not release the item again (2026-12-19: 25 ESCALATE rulings on
	// ohio#224 in ten minutes, one per tick, on one answer).
	if b := r.bead(t, 7); !b.Escalated {
		t.Fatalf("the decider's ESCALATE did not queue it again: %+v", b)
	}
	for i := 0; i < 3; i++ {
		r.fk.mu.Lock()
		r.fk.issues[7].UpdatedAt = time.Now().Add(time.Duration(5+i) * time.Minute).UTC().Format(time.RFC3339) // the escalation touched it
		r.fk.mu.Unlock()
		r.clearBackoff(t)
		r.tick(t)
	}
	if n := decides(); n != before+1 {
		t.Fatalf("one answer released the item again and again: %d decider runs, want %d", n, before+1)
	}
}

// James, 2026-12-18: "hive-lite can publish without my approval". With
// allow_publish a RUN may publish; undeclared inputs are still refused.
func TestRunMayPublishWhenAllowed(t *testing.T) {
	dir := t.TempDir()
	wf := filepath.Join(dir, ".github", "workflows")
	os.MkdirAll(wf, 0o755)
	os.WriteFile(filepath.Join(wf, "build.yml"), []byte("on:\n  workflow_dispatch:\n    inputs:\n      publish:\n        type: boolean\njobs:\n  b:\n    steps:\n      - run: podman push x\n"), 0o644)
	ok := RunSpec{Workflow: "build.yml", Dispatch: true, Inputs: map[string]string{"publish": "true"}}
	if why := checkRun(&ok, dir, "main", nil, true, pacConf{Prefix: defaultPaCPrefix}); why != "" {
		t.Fatalf("an allowed publish was refused: %s", why)
	}
	if why := checkRun(&ok, dir, "main", nil, false, pacConf{Prefix: defaultPaCPrefix}); why == "" {
		t.Fatal("a publish was allowed without allow_publish")
	}
	bad := RunSpec{Workflow: "build.yml", Dispatch: true, Inputs: map[string]string{"nope": "1"}}
	if why := checkRun(&bad, dir, "main", nil, true, pacConf{Prefix: defaultPaCPrefix}); why == "" {
		t.Fatal("an undeclared input passed")
	}
}

// The queue board was created four times on its first day: the governor
// steps repos concurrently and find-or-create was not serialized.
func TestQueueBoardIsCreatedOnce(t *testing.T) {
	r := newRig(t, "auto-merge")
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, _, err := r.a.forge.queueProject(context.Background(), "o/r", "Needs you"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if len(r.fk.boards) != 1 {
		t.Fatalf("%d boards created, want 1", len(r.fk.boards))
	}
}

// A checkout killed mid-way (a deploy restart, 2026-12-18 19:11) leaves its
// worktree locked in the mirror: "worktree prune" skips locked ones, so
// every later checkout under that name failed ("Preparing worktree", exit
// 128): the plumber's next pass, and earlier ccleft-151 and remora-222.
func TestCheckoutAfterAKilledCheckout(t *testing.T) {
	r := newRig(t, "auto-merge")
	ctx := context.Background()
	wt, err := r.a.roles.git.Checkout(ctx, "o/r", "main", "plumber")
	if err != nil {
		t.Fatal(err)
	}
	sh(t, wt.mirror, "git", "worktree", "lock", wt.Dir)
	os.RemoveAll(wt.Dir) // the kill: a locked registration, a half-made dir
	os.MkdirAll(filepath.Join(wt.Dir, "half"), 0o755)
	if _, err := r.a.roles.git.Checkout(ctx, "o/r", "main", "plumber"); err != nil {
		t.Fatalf("checkout after a killed one: %v", err)
	}
}

// GitHub was unreachable for a few minutes (2026-12-18 19:56-20:09): a
// worker's or reviewer's checkout failed at "git fetch" and the failure
// counted as one of the item's tries, as the decider's never did. An
// outage costs nothing.
func TestCheckoutOutageCostsNoTry(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.a.cfg.Forge.GitURL = filepath.Join(t.TempDir(), "unreachable")
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Body: "y", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	if b := r.bead(t, 7); b.Retries != 0 || !strings.Contains(b.LastError, "mirror") {
		t.Fatalf("an outage cost a try: %+v", b)
	}
}

// installer#442 (2026-12-18 21:08): the PR's own "Recipe compliance" run was
// cancelled, the decider dispatched the workflow, it passed, and the merge
// was refused: GitHub gates on the PR's own run. RUN with rerun re-runs the
// failed jobs of the newest run on the ref and waits for that attempt.
func TestRunRerunsThePRsOwnRun(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	run := `{"decision":"RUN","run":{"workflow":"check.yml","ref":"main","dispatch":false,"rerun":true},"rationale":"Re-run the cancelled check.","evidence":[{"kind":"file","ref":".github/workflows/check.yml","claim":"the workflow"}]}`
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "PROMPT_LOG="+log, "DECISION_JSON="+run))
	dir := filepath.Join(t.TempDir(), "wf")
	sh(t, filepath.Dir(dir), "git", "clone", "-q", r.remote, dir)
	os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755)
	os.WriteFile(filepath.Join(dir, ".github", "workflows", "check.yml"), []byte("on: [push, pull_request]\njobs: {}\n"), 0o644)
	sh(t, dir, "git", "add", ".")
	sh(t, dir, "git", "-c", "user.name=h", "-c", "user.email=h@h", "commit", "-qm", "wf")
	sh(t, dir, "git", "push", "-q", "origin", "main")
	old := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	r.fk.runs = []WorkflowRun{{ID: 42, Status: "completed", Conclusion: "cancelled", Event: "push", RunAttempt: 1, CreatedAt: old}}
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Body: "y", Labels: []Label{{"hive/actionable"}}}
	r.tick(t) // worker: no change
	r.clearBackoff(t)
	r.tick(t) // decider: RUN rerun
	if !strings.Contains(strings.Join(r.fk.writes, "\n"), "POST /actions/runs/42/rerun-failed-jobs") {
		t.Fatalf("no rerun: %v", r.fk.writes)
	}
	r.clearBackoff(t)
	r.tick(t) // the attempt is queued: still waiting
	if b := r.bead(t, 7); b.Plumb == "" {
		t.Fatalf("stopped waiting before the new attempt finished: %+v", b)
	}
	r.fk.mu.Lock()
	r.fk.runs[0].Status, r.fk.runs[0].Conclusion = "completed", "success"
	r.fk.mu.Unlock()
	r.clearBackoff(t)
	r.tick(t)
	if p, _ := os.ReadFile(log); !strings.Contains(string(p), "run 42") || !strings.Contains(string(p), "finished: success") {
		t.Fatal("the decider did not get the re-run's result")
	}
	if !strings.Contains(deciderRules, "satisfies a PR's required check") {
		t.Fatal("the decider is not told a dispatched run does not count for the PR")
	}
}

// tuna-os/hive-lite#107: GitHub answered 403 "cannot be retried" to a RUN
// rerun. That is a fact for the next ruling, not a failed ruling: it costs no
// decision, and the next prompt says it.
func TestRefusedRerunCostsNoRulingAndIsToldToTheDecider(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	run := `{"decision":"RUN","run":{"workflow":"check.yml","ref":"main","dispatch":false,"rerun":true},"rationale":"Re-run it.","evidence":[{"kind":"file","ref":".github/workflows/check.yml","claim":"the workflow"}]}`
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "PROMPT_LOG="+log, "DECISION_JSON="+run))
	dir := filepath.Join(t.TempDir(), "wf")
	sh(t, filepath.Dir(dir), "git", "clone", "-q", r.remote, dir)
	os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755)
	os.WriteFile(filepath.Join(dir, ".github", "workflows", "check.yml"), []byte("on: [push, pull_request]\njobs: {}\n"), 0o644)
	sh(t, dir, "git", "add", ".")
	sh(t, dir, "git", "-c", "user.name=h", "-c", "user.email=h@h", "commit", "-qm", "wf")
	sh(t, dir, "git", "push", "-q", "origin", "main")
	old := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	r.fk.runs = []WorkflowRun{{ID: 42, Status: "completed", Conclusion: "failure", Event: "push", RunAttempt: 1, CreatedAt: old}}
	r.fk.rerun403 = true
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Body: "y", Labels: []Label{{"hive/actionable"}}}
	r.tick(t) // worker: no change
	r.clearBackoff(t)
	r.tick(t) // decider: RUN rerun, refused
	b := r.bead(t, 7)
	if b.RunsUsed != 0 || b.Decisions != 0 || b.Escalated || b.Plumb != "" || b.DecideWhy == "" || !strings.Contains(b.LastError, "re-run of check.yml was refused by GitHub") {
		t.Fatalf("a refused re-run was counted or lost: %+v", b)
	}
	r.clearBackoff(t)
	r.tick(t)
	p, _ := os.ReadFile(log)
	if !strings.Contains(string(p), "that run cannot be re-run") || !strings.Contains(string(p), "Asking for the same re-run again will be refused again") {
		t.Fatalf("the decider was not told its re-run was refused: %.2000s", p)
	}
	// the decider keeps ruling the same re-run: the refusals in a row are
	// counted, no run is used, and the third reaches a person.
	b = r.bead(t, 7)
	if b.Escalated || !strings.HasPrefix(b.LastError, "decider: evidence rejected (2)") || b.RunsUsed != 0 || b.Decisions != 0 {
		t.Fatalf("second refusal not counted in a row: %+v", b)
	}
	r.clearBackoff(t)
	r.tick(t)
	b = r.bead(t, 7)
	if !b.Escalated || b.RunsUsed != 0 || b.Decisions != 0 {
		t.Fatalf("third refusal did not escalate: %+v", b)
	}
}

// Four decider runs on tunaOS timed out at 30 minutes on 2026-12-18 (two on
// tunaOS#4517, which spent its rulings that way and was parked for a person
// for nothing): the decider was building. It is told its time limit and to
// leave measurements to RUN.
func TestDeciderIsToldItsTimeLimit(t *testing.T) {
	if !strings.Contains(deciderRules, "Never build images or run whole test suites") || !strings.Contains(deciderRules, "time limit") {
		t.Fatal("the decider is not told to stay inside its time limit")
	}
}

// James, 2026-12-18: hive-lite files fuzzing, mutation-testing and static
// analysis issues only where they are appropriate for the project. The
// scanner is told when each fits, never for docs or config repos, and once.
func TestScannerFilesPracticeOnlyWhereItFits(t *testing.T) {
	for _, want := range []string{`"practice:fuzz"`, `"practice:mutation"`, `"practice:static"`, "only where it fits this project", "Never for a repository of docs"} {
		if !strings.Contains(scanRules, want) {
			t.Errorf("scan rules lack %q", want)
		}
	}
}

// James, 2026-12-18: issues triage marked as needing the maintainer's
// decision (130 open) are decided by the decider on his behalf; only what
// it escalates reaches him. A fed issue that carries the decision label
// goes to the decider before any worker, and its ruling takes the label off.
func TestDecisionIssueGoesToTheDeciderFirst(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", "PROMPT_LOG="+log))
	r.fk.issues[7] = &Issue{Number: 7, Title: "A or B?", Body: "Which way?", Labels: []Label{{"hive/actionable"}, {"stage/045-needs-decision"}}}
	r.tick(t)
	p, _ := os.ReadFile(log)
	first, _, _ := strings.Cut(string(p), "=====")
	if !strings.Contains(first, "You decide on behalf of the maintainer") || !strings.Contains(first, "triage") {
		t.Fatalf("the first run was not the decider's:\n%.400s", first)
	}
	b := r.bead(t, 7)
	if b.Decisions != 1 || b.Direction == "" || hasLabel(r.fk.issues[7].Labels, "stage/045-needs-decision") {
		t.Fatalf("not ruled, or the label stayed: %+v %v", b, r.fk.issues[7].Labels)
	}
	r.tick(t) // the worker, under the ruling
	if r.fk.onlyPR() == nil {
		t.Fatalf("no PR after the ruling: %+v", r.bead(t, 7))
	}
}

// 80 open decisions were fed at once on 2026-12-18. Rulings rank first, so
// they would take every slot and stall fixes, reviews and merges. Deciders
// get at most half of a spoke's slots (at least one).
func TestDecidersTakeAtMostHalfTheSlots(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	r.a.cfg.Governor.MaxParallel = 4
	g := r.a.gov
	g.mu.Lock()
	g.jobs["a"] = &Job{Bead: "a", Role: "decider"}
	g.jobs["b"] = &Job{Bead: "b", Role: "decider"}
	g.mu.Unlock()
	b := &Bead{ID: "o/r#9", Repo: "o/r", Issue: 9}
	if g.dispatch(context.Background(), candidate{bead: b, issue: &Issue{Number: 9}, role: "decider"}) {
		t.Fatal("a third decider took a slot from delivery")
	}
}

// tuna-desktop#1542 (2026-12-18 22:02): a RUN of the benchmark workflow
// succeeded, and the decider escalated because the numbers were in the job
// log and an artifact it never saw: a run's report gave log tails only for
// failed jobs, and artifact names only. It now gives the log tails of
// successful jobs too, and the text of small artifacts.
func TestRunReportShowsSuccessfulLogsAndArtifacts(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.runs = []WorkflowRun{{ID: 77, Status: "completed", Conclusion: "success", HTMLURL: "https://example/run"}}
	run := r.fk.runs[0]
	rep := r.a.forge.RunReport(context.Background(), "o/r", &run)
	if !strings.Contains(rep, "assertion failed: wanted green") { // the fake's job log
		t.Fatalf("no log tail for a successful job:\n%s", rep)
	}
	if !strings.Contains(rep, "idle wakeups/s: 41") { // the fake artifact's text
		t.Fatalf("no artifact text:\n%s", rep)
	}
}

// tuna-os/ci#28 (2026-12-18 22:47, 22:54): "git push: unable to access
// ... Connection timed out" twice, each counted as one of the item's
// tries. A push that cannot reach the forge is an outage: no try is lost.
func TestPushOutageIsForgeDown(t *testing.T) {
	for _, out := range []string{
		"fatal: unable to access 'https://github.com/tuna-os/ci.git/': Connection timed out after 300041 milliseconds",
		"fatal: unable to access 'https://github.com/o/r.git/': Could not resolve host: github.com",
		"fatal: unable to access 'https://github.com/o/r.git/': Failed to connect to github.com port 443",
	} {
		if !errors.Is(pushErr(errors.New("exit status 128"), out), errForgeDown) {
			t.Errorf("not an outage: %s", out)
		}
	}
	if errors.Is(pushErr(errors.New("exit status 1"), "! [rejected] main -> main (non-fast-forward)"), errForgeDown) {
		t.Error("a rejected push is not an outage")
	}
}

// 2026-12-19: reef listed tuna-os/media-writer, the old name of
// tuna-os/escape-hatch, which school listed under its new name. GitHub
// redirects the old name, so both spokes worked the same issues, opened
// PRs on the same branches and closed the same issue twice. A repo
// configured under a name GitHub no longer uses is skipped, loudly.
func TestRenamedRepoIsNotWorked(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.fullName = "o/new-name"
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Body: "y", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	if len(r.fk.prs) != 0 {
		t.Fatalf("worked a repo under its old name: %d PRs", len(r.fk.prs))
	}
}

// tuna-os/hive#378 (2026-12-19 00:33): load 72 on 32 cores, 52 `pi`
// processes at ~27 cores in all. They were hive-lite sandboxes started
// between 02:13 and 03:41 the day before and left running by restarts:
// stopping hive-lite does not stop the podman containers it started. A
// reaper removes any sandbox older than twice the run timeout plus 10m.
func TestReaperRemovesOrphanedSandboxes(t *testing.T) {
	bin := t.TempDir()
	log := filepath.Join(bin, "log")
	old := time.Now().Add(-21 * time.Hour).Unix()
	fresh := time.Now().Add(-5 * time.Minute).Unix()
	script := fmt.Sprintf(`#!/bin/sh
echo "$@" >> %s
case "$1" in
ps) echo '[{"Names":["crux-step-old-1-1"],"Created":%d},{"Names":["crux-step-new-1-1"],"Created":%d}]' ;;
esac
`, log, old, fresh)
	os.WriteFile(filepath.Join(bin, "podman"), []byte(script), 0o755)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	cfg := &Config{}
	cfg.Sandbox.Engine = "podman"
	cfg.Governor.RunTimeoutSec = 1800
	(&Sandbox{cfg: cfg}).Reap(context.Background())
	b, _ := os.ReadFile(log)
	if !strings.Contains(string(b), "crux-step-old-1-1") || strings.Contains(string(b), "rm -f -t 5 crux-step-new") {
		t.Fatalf("reaper calls:\n%s", b)
	}
	// 2026-12-19 02:20: nine sandboxes sat in podman's "created" state for
	// up to 22h (crun create hung); `podman ps` without -a never saw them
	if !strings.Contains(string(b), "ps -a ") {
		t.Fatalf("the reaper lists only running sandboxes:\n%s", b)
	}
}

// tuna-os/hive#378: sessions had no CPU bound, so a pile of them took the
// host (load up to 115 on 32 cores, Konflux pods killed by node pressure).
// The shipped configs cap a session at 2 CPUs.
func TestDeployConfigsCapSessionCPUs(t *testing.T) {
	for _, f := range []string{"deploy/hive.toml.reef", "deploy/hive.toml.school"} {
		var c Config
		if _, err := toml.DecodeFile(f, &c); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		if c.Sandbox.CPUs != 2 {
			t.Errorf("%s: sandbox cpus = %v, want 2", f, c.Sandbox.CPUs)
		}
	}
}

// tuna-os/media-writer is the old name of tuna-os/escape-hatch, which school
// works. Two spokes that list one repository would both work its issues.
func TestDeployConfigsListEachRepoOnce(t *testing.T) {
	repos := func(f string) map[string]bool {
		t.Helper()
		var c Config
		if _, err := toml.DecodeFile(f, &c); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		set := map[string]bool{}
		for _, r := range c.Forge.Repos {
			set[strings.ToLower(r)] = true // GitHub names ignore case
		}
		if set["tuna-os/media-writer"] {
			t.Errorf("%s lists tuna-os/media-writer, the old name of tuna-os/escape-hatch", f)
		}
		return set
	}
	reef, school := repos("deploy/hive.toml.reef"), repos("deploy/hive.toml.school")
	if !school["tuna-os/escape-hatch"] {
		t.Error("school does not list tuna-os/escape-hatch")
	}
	if reef["tuna-os/escape-hatch"] {
		t.Error("reef lists tuna-os/escape-hatch, which school works")
	}
	for r := range reef {
		if school[r] {
			t.Errorf("both reef and school list %s", r)
		}
	}
}

func TestDeployConfigsCopilotFallback(t *testing.T) {
	for _, f := range []string{"deploy/hive.toml.reef", "deploy/hive.toml.school"} {
		t.Run(f, func(t *testing.T) {
			var c Config
			if _, err := toml.DecodeFile(f, &c); err != nil {
				t.Fatal(err)
			}

			copilot := c.Agents["copilot-luna"]
			if copilot == nil {
				t.Fatal("missing agents.copilot-luna")
			}
			if copilot.Backend != "process" || strings.Join(copilot.Cmd, " ") != `sh -c exec sh "$HIVE_LITE_HOME/copilot-agent.sh"` {
				t.Errorf("copilot backend/cmd = %q/%q", copilot.Backend, copilot.Cmd)
			}
			if copilot.Env["COPILOT_MODEL"] != "gpt-6-luna" {
				t.Errorf("COPILOT_MODEL = %q, want gpt-6-luna", copilot.Env["COPILOT_MODEL"])
			}
			// The family must be explicit: agentFamily does not read env, and
			// the review quorum skips an agent whose family it cannot tell.
			if copilot.Family != "openai" {
				t.Errorf("copilot family = %q, want openai", copilot.Family)
			}
			if got := agentFamily(copilot); got != "openai" {
				t.Errorf("agentFamily(copilot-luna) = %q, want openai", got)
			}
			wantHomeFiles := []string{
				"~/.config/hive-lite/copilot-token:.copilot-token",
				"~/.local/share/hive-lite/copilot-agent.sh:copilot-agent.sh",
			}
			if strings.Join(copilot.HomeFiles, "\n") != strings.Join(wantHomeFiles, "\n") || !copilot.Fallback {
				t.Errorf("copilot home_files/fallback = %q/%v", copilot.HomeFiles, copilot.Fallback)
			}

			home := t.TempDir()
			t.Setenv("HOME", home)
			for _, hf := range copilot.HomeFiles {
				src, dst, _ := strings.Cut(hf, ":")
				if dst == ".copilot-token" {
					continue
				}
				path := expandHome(src)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("script"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			ro := &Roles{cfg: &c, cool: map[string]time.Time{}}
			for _, role := range []string{"worker", "reviewer"} {
				names := c.Roles.Worker
				if role == "reviewer" {
					names = c.Roles.Reviewer
				}
				if !slices.Contains(names, "copilot-luna") {
					t.Errorf("%s role does not include copilot-luna: %v", role, names)
				}
				for _, name := range names {
					if name != "copilot-luna" {
						ro.cool[name] = time.Now().Add(time.Hour)
					}
				}
				if got := ro.order(role, names); len(got) != 0 {
					t.Errorf("%s order with missing Copilot token = %v, want none", role, got)
				}

				token := expandHome("~/.config/hive-lite/copilot-token")
				if err := os.MkdirAll(filepath.Dir(token), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(token, []byte("token"), 0o600); err != nil {
					t.Fatal(err)
				}
				if got := ro.order(role, names); !slices.Equal(got, []string{"copilot-luna"}) {
					t.Errorf("%s order with main agents cooling and Copilot token present = %v, want [copilot-luna]", role, got)
				}
				if err := os.Remove(token); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// tuna-os/hive-lite#220: on a schema mismatch agentstep reruns the whole
// command in the same HOME, so the script must find its token both times.
func TestCopilotAgentRunsTwiceInOneHome(t *testing.T) {
	const token = "stub-copilot-token"
	home, bin := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(home, ".copilot-token"), []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stub := `#!/bin/sh
printf '%s\n' "$COPILOT_GITHUB_TOKEN" >> "$HOME/seen-tokens"
printf '%s\n' "$@" > "$HOME/seen-args"
echo answer
`
	if err := os.WriteFile(filepath.Join(bin, "copilot"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	for attempt := 1; attempt <= 2; attempt++ {
		prompt := fmt.Sprintf("prompt %d", attempt)
		cmd := exec.Command("sh", "deploy/copilot-agent.sh")
		cmd.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "HIVE_LITE_HOME=" + home, "COPILOT_MODEL=stub-model"}
		cmd.Stdin = strings.NewReader(prompt)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("attempt %d: %v\n%s", attempt, err, out)
		}
		if string(out) != "answer\n" {
			t.Errorf("attempt %d printed %q, want only copilot's answer", attempt, out)
		}
		if task, _ := os.ReadFile(filepath.Join(home, "task.md")); string(task) != prompt {
			t.Errorf("attempt %d: task.md = %q, want %q", attempt, task, prompt)
		}
		args, _ := os.ReadFile(filepath.Join(home, "seen-args"))
		if !slices.Contains(strings.Split(string(args), "\n"), "--secret-env-vars=COPILOT_GITHUB_TOKEN") {
			t.Errorf("attempt %d: --secret-env-vars missing from copilot's arguments:\n%s", attempt, args)
		}
		if strings.Contains(string(args), token) {
			t.Errorf("attempt %d: the token is in copilot's arguments", attempt)
		}
	}
	if seen, _ := os.ReadFile(filepath.Join(home, "seen-tokens")); string(seen) != token+"\n"+token+"\n" {
		t.Errorf("tokens copilot received = %q, want the token on both attempts", seen)
	}
}

// James, 2026-12-19: the plumber files the symptom and its root cause as an
// issue; another agent brings the PR through the normal pipeline, so a
// reviewer's objection becomes a fix round instead of a discarded attempt.
// One issue per cause: a fingerprint already open is not filed again.
func TestPlumberFilesTheCauseOnce(t *testing.T) {
	plumb := `{"issue":true,"fingerprint":"openpr-422","title":"OpenPR fails when the branch already has a PR","body":"**Symptom** 2x HTTP 422"}`
	r := withDecider(newRig(t, "auto-merge", "PLUMBER_JSON="+plumb))
	dir := t.TempDir()
	lg := filepath.Join(dir, "spoke.log")
	stamp := time.Now().UTC().Add(-time.Hour).Format("2006/01/02 15:04:05")
	os.WriteFile(lg, []byte(stamp+" o/r#1: worker failed: github: HTTP 422\n"+stamp+" o/r#2: worker failed: github: HTTP 422\n"), 0o644)
	r.a.cfg.Plumber.Repo, r.a.cfg.Plumber.Logs = "o/r", []string{lg}
	p := &Plumber{cfg: r.a.cfg, store: r.a.store, forge: r.a.forge, roles: r.a.roles}
	if err := p.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	var filed *Issue
	r.fk.mu.Lock()
	for _, is := range r.fk.issues {
		if strings.Contains(is.Body, "hive-lite:plumber fp=openpr-422") {
			filed = is
		}
	}
	n := len(r.fk.issues)
	r.fk.mu.Unlock()
	if filed == nil || !hasLabel(filed.Labels, r.a.cfg.Intake.Actionable) {
		t.Fatalf("no actionable plumber issue: %+v", filed)
	}
	if err := p.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(r.fk.issues) != n {
		t.Fatal("the same cause was filed twice")
	}
}

// tuna-os/hive-lite's own code goes through the normal pipeline now
// (2026-12-19); changes to its guardrails (proxy, sandbox, the publish and
// workflow gates) must still wait for a person. A PR touching a guarded
// path is never merged by hive-lite: it goes to the maintainer's queue.
func TestGuardedPathWaitsForAPerson(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.a.cfg.Governor.GuardedPathsOwnerOnly = []string{"o/r:README.md"}
	pr := approvedPR(t, r)
	r.tick(t)
	if pr.Merged {
		t.Fatal("a PR touching a guarded path was merged")
	}
	if b := r.bead(t, 7); b.Stage != StNeedsHuman || !strings.Contains(b.LastError, "guarded path README.md") {
		t.Fatalf("not sent to a person: %+v", b)
	}
}

// TestOpenPRAdoptsExisting: tuna-os/media-writer#264 failed 12 times with 422
// "A pull request already exists" after a crashed run left its PR open.
func TestOpenPRAdoptsExisting(t *testing.T) {
	r := newRig(t, "auto-merge")
	ctx := context.Background()
	other := &fakePR{}
	other.Number, other.State, other.Title = 50, "open", "other base"
	other.Head.Ref, other.Base.Ref = "hive-lite/7", "dev"
	r.fk.prs[50] = other
	old := &fakePR{}
	old.Number, old.State, old.Title, old.Body = 51, "open", "old", "Closes #7"
	old.Head.Ref, old.Base.Ref = "hive-lite/7", "main"
	old.Head.Repo = &struct {
		FullName string `json:"full_name"`
	}{"o/r"}
	r.fk.prs[51] = old
	p, err := r.a.forge.OpenPR(ctx, "", "o/r", "hive-lite/7", "main", "new", "Refs #7")
	if err != nil || p.Number != 51 {
		t.Fatalf("want adopted #51, got %v %v", p.Number, err)
	}
	if old.Title != "new" || old.Body != "Refs #7" || other.Title != "other base" {
		t.Fatalf("title/body not rewritten: %q %q", old.Title, old.Body)
	}
	if _, err := r.a.forge.OpenPR(ctx, "", "o/r", "hive-lite/7", "release", "x", "y"); err != nil {
		t.Fatalf("a new base is a new PR: %v", err)
	}
}

// A PR open on our own branch but targeting another base: the POST still
// answers 422 (the fake is told so), and the PR is adopted and retargeted.
func TestOpenPRAdoptsOtherBase(t *testing.T) {
	for _, tc := range []struct {
		name          string
		list, patch   bool
		fork          bool
		wantAdopt     bool
		wantErrSubstr string
	}{
		{name: "adopt", wantAdopt: true},
		{name: "list fails", list: true, wantErrSubstr: "listing open PRs failed"},
		{name: "patch fails", patch: true, wantErrSubstr: "updating it failed"},
		{name: "fork PR", fork: true, wantErrSubstr: "no open PR from"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			old := &fakePR{}
			old.Number, old.State, old.Title = 51, "open", "old"
			old.Head.Ref, old.Base.Ref = "hive-lite/7", "dev"
			name := "o/r"
			if tc.fork {
				name = "someone/r"
			}
			old.Head.Repo = &struct {
				FullName string `json:"full_name"`
			}{name}
			r.fk.prs[51] = old
			r.fk.force422 = true
			r.fk.listPRsErr, r.fk.patchPRErr = tc.list, tc.patch
			p, err := r.a.forge.OpenPR(context.Background(), "", "o/r", "hive-lite/7", "main", "new", "Refs #7")
			if tc.wantAdopt {
				if err != nil || p.Number != 51 || old.Base.Ref != "main" || old.Title != "new" {
					t.Fatalf("not adopted: %v %v base=%s title=%s", p.Number, err, old.Base.Ref, old.Title)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErrSubstr) || !strings.Contains(err.Error(), "already exists") {
				t.Fatalf("err should name the cause %q: %v", tc.wantErrSubstr, err)
			}
			var he *HTTPError
			if !errors.As(err, &he) || he.Status != 422 {
				t.Fatalf("422 not reachable with errors.As: %v", err)
			}
		})
	}
}

// compass#558 (2026-12-19 02:11, 02:16): the decider ruled RUN of
// actions-security.yml twice, and GitHub refused both dispatches ("failed
// to parse workflow: Invalid dependency lockfile"). It never saw why. It is
// told, and that a workflow GitHub cannot parse needs a DIRECT fix.
func TestDeciderSeesWhyItsRunCouldNotStart(t *testing.T) {
	n := rejectedNote(`decider: dispatch actions-security.yml: github: HTTP 422: {"message":"Invalid Argument - failed to parse workflow: Invalid dependency lockfile"}`)
	if !strings.Contains(n, "failed to parse workflow") || !strings.Contains(n, "DIRECT") {
		t.Fatalf("note: %q", n)
	}
}

// tuna-os/hive-lite#1 (filed by hive-lite's own scan): the allowlist was a
// plain prefix match on the raw path, and the proxy (a bare http.Server)
// cleans nothing, so `/v1/messages/../../admin/keys` passed as
// `/v1/messages` and reached the upstream with the daemon's real key.
// A path that is not canonical is refused before the allowlist.
func TestProxyRefusesPathTraversal(t *testing.T) {
	hits := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		io.WriteString(w, `{}`)
	}))
	defer up.Close()
	r := newRig(t, "auto-merge", "X_KEY=k")
	prov := &Provider{Name: "x", Upstream: up.URL, KeyEnv: "X_KEY", Auth: "bearer", Allow: []string{"POST /v1/messages"}}
	px := httptest.NewServer(r.a.proxy)
	defer px.Close()
	r.a.store.Ensure("o/r", 1, "x", "u")
	r.a.store.StartRun(&Run{ID: "run1", Bead: "o/r#1", Role: "worker", Agent: "x"})
	tok, _, revoke := r.a.proxy.Grant("run1", "o/r", prov)
	defer revoke()
	status := func(path string) int {
		req, _ := http.NewRequest("POST", px.URL+path, strings.NewReader("{}"))
		req.URL.Opaque = path // send the path exactly as written
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	for _, p := range []string{
		"/p/x/v1/messages/../../admin/keys",
		"/p/x/v1/messages/..%2f..%2fadmin",
		"/p/x/v1/messages%2F..%2F..%2Fadmin",
		"/p/x/v1/messages/./../admin",
		"/p/x/v1//messages",
		"/p/x/v1/messages/..",
	} {
		if s := status(p); s != http.StatusForbidden {
			t.Errorf("%s: %d, want 403", p, s)
		}
	}
	if hits != 0 {
		t.Fatalf("%d traversal requests reached the upstream", hits)
	}
	if s := status("/p/x/v1/messages"); s != 200 || hits != 1 {
		t.Fatalf("the allowed path: %d, hits %d", s, hits)
	}
}

// 2026-12-19 02:54-03:17: four rulings (escape-hatch#299, hive#385,
// gnome-extensions-store#42 twice) were rejected for calling a bot
// account's comment (tuna-reef-hive[bot]'s triage) the maintainer's: the
// Discussion labelled agent-signed and maintainer comments, but said
// nothing about bot accounts. A bot's comment is labelled as one.
func TestDiscussionMarksBotComments(t *testing.T) {
	var s strings.Builder
	c := Comment{ID: 4242, Body: "**Needs a decision.** Which option?", AuthorAssociation: "NONE"}
	c.User.Login = "tuna-reef-hive[bot]"
	writeComments(&s, []Comment{c})
	if out := s.String(); !strings.Contains(out, "tuna-reef-hive[bot] (a bot account: automation, not a person or the maintainer), issuecomment-4242") {
		t.Fatalf("bot comment not marked:\n%s", out)
	}
}

func TestNonMaintainerCommentMarkedAndHinted(t *testing.T) {
	var sb strings.Builder
	writeComments(&sb, []Comment{{ID: 5, Body: "hi", User: User{"fizzy"}, AuthorAssociation: "NONE"}})
	if !strings.Contains(sb.String(), "fizzy (not a maintainer; association: none)") {
		t.Errorf("no marker: %s", sb.String())
	}
	n := rejectedNote("evidence does not check out: comment \"issuecomment-5\": the claim says a maintainer wrote it, but fizzy is none")
	if !strings.Contains(n, "(maintainer)") {
		t.Errorf("no hint: %s", n)
	}
	if !strings.Contains(n, "An agent's comment:") {
		t.Errorf("hint does not say how to cite a bot or agent comment: %s", n)
	}
}

// A fix round that changes nothing parks for the decider at once, keeping
// the worker's reason and the "(last feedback: ci)" marker.
func TestFixNoChangeParksForDecider(t *testing.T) {
	plog := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", "PROMPT_LOG="+plog))
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	pr := r.fk.onlyPR()
	r.fk.checks[pr.Head.SHA] = "failure"
	// the next worker run exits cleanly having changed nothing; a fallback
	// agent must not be tried after it
	r.a.cfg.Agents["fake"].Env["WORKER_NOCHANGE"] = "1"
	marker := filepath.Join(t.TempDir(), "second-ran")
	// "second" has not run yet, so it is tried first; "fake" is the fallback
	second := *r.a.cfg.Agents["fake"]
	second.Name = "second"
	r.a.cfg.Agents["second"] = &second
	r.a.cfg.Agents["fake"].Cmd = []string{"sh", "-c", "cat >/dev/null; touch " + marker + `; echo more >> README.md; echo '{"summary":"x"}'`}
	r.a.cfg.Roles.Worker = []string{"fake", "second"}
	b := r.bead(t, 7)
	b.BackoffUntil, b.CIHandledSHA = 0, "none"
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.tick(t) // fix round: no change
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("fallback worker ran after a no-change fix round")
	}
	b = r.bead(t, 7)
	if b.Retries != 1 || !strings.Contains(b.LastError, "A or B?") {
		t.Fatalf("worker's reason not kept: %+v", b)
	}
	r.clearBackoff(t)
	r.tick(t) // parked for the decider on the first no-change, not re-dispatched
	b = r.bead(t, 7)
	p, _ := os.ReadFile(plog)
	if b.Decisions != 1 || b.Direction == "" || !strings.Contains(string(p), "A or B?") || !strings.Contains(string(p), "(last feedback: ci)") {
		t.Fatalf("decider not asked at once with the worker's reason: %+v", b)
	}
	// a new head clears a stale no-change
	b.Stage, b.HeadSHA, b.DecideWhy = StPROpen, "old", ""
	b.LastError = errNoChange.Error()
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.fk.checks[pr.Head.SHA] = "success"
	r.tick(t)
	if b := r.bead(t, 7); strings.Contains(b.LastError, errNoChange.Error()) {
		t.Fatalf("stale no-change kept: %q", b.LastError)
	}
}

func TestMalformedNoChangeReportGetsOneRetry(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_COUNT", "0")
	plog := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", "PROMPT_LOG="+plog))
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	agent := filepath.Join(t.TempDir(), "worker.sh")
	script := `#!/bin/sh
p=$(cat)
printf '%s\n=====\n' "$p" >> "$PROMPT_LOG"
case "$p" in
*"previous response was a malformed no-change report"*)
  echo "implemented change" >> README.md
  echo '{"summary":"Implemented the requested change."}'
  ;;
*)
  printf '%s\n' '{"summary":"## Inline reply from the notification\n\nRemoves stale retry logic."}'
  ;;
esac
`
	if err := os.WriteFile(agent, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	r.a.cfg.Agents["fake"].Cmd = []string{agent}

	r.tick(t)
	b := r.bead(t, 7)
	if b.Stage == StNeedsHuman || b.Decisions != 0 {
		t.Fatalf("malformed report was sent to the decider: %+v", b)
	}

	r.clearBackoff(t)
	r.tick(t)
	b = r.bead(t, 7)
	if pr := r.fk.onlyPR(); pr == nil || b.PR == 0 || b.Decisions != 0 {
		t.Fatalf("corrective retry did not publish without a ruling: bead=%+v pr=%+v", b, pr)
	}
	prompts, err := os.ReadFile(plog)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(prompts), "previous response was a malformed no-change report") {
		t.Fatalf("retry prompt did not require a change or structured reason:\n%s", prompts)
	}
	if got := strings.Count(string(prompts), "=====\n"); got != 2 {
		t.Fatalf("worker got %d prompts, want exactly one retry (2 total):\n%s", got, prompts)
	}
}

func TestMalformedFixNoChangeGetsOneRetry(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_COUNT", "0")
	plog := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", "PROMPT_LOG="+plog))
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	pr := r.fk.onlyPR()
	r.fk.checks[pr.Head.SHA] = "failure"
	baseSHA := pr.Head.SHA
	agent := filepath.Join(t.TempDir(), "worker.sh")
	script := `#!/bin/sh
p=$(cat)
printf '%s\n=====\n' "$p" >> "$PROMPT_LOG"
case "$p" in
*"previous response was a malformed no-change report"*)
  echo "implemented fix" >> README.md
  echo '{"summary":"Implemented the requested fix."}'
  ;;
*)
  echo '{"summary":"Puts four real documents on trial."}'
  ;;
esac
`
	if err := os.WriteFile(agent, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	r.a.cfg.Agents["fake"].Cmd = []string{agent}
	b := r.bead(t, 7)
	b.BackoffUntil, b.CIHandledSHA = 0, "none"
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}

	r.tick(t)
	b = r.bead(t, 7)
	if b.Stage == StNeedsHuman || b.Decisions != 0 {
		t.Fatalf("malformed fix report was sent to the decider: %+v", b)
	}
	r.clearBackoff(t)
	r.tick(t)
	b = r.bead(t, 7)
	if b.Decisions != 0 || b.HeadSHA == baseSHA {
		t.Fatalf("fix retry did not publish without a ruling: bead=%+v pr=%+v", b, r.fk.onlyPR())
	}
	prompts, err := os.ReadFile(plog)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(prompts), "=====\n"); got != 3 || !strings.Contains(string(prompts), "previous response was a malformed no-change report") {
		t.Fatalf("fix retry prompt was not bounded and explicit (got %d):\n%s", got, prompts)
	}
}

// malformedWorker makes the fake worker leave a clean tree: it reports first,
// and retry once its prompt holds the corrective section. The returned log
// holds every worker prompt.
func malformedWorker(t *testing.T, r *rig, first, retry string) (prompts func() []string) {
	t.Helper()
	dir := t.TempDir()
	plog, agent := filepath.Join(dir, "prompts"), filepath.Join(dir, "worker.sh")
	script := fmt.Sprintf(`#!/bin/sh
p=$(cat)
printf '%%s\n=====\n' "$p" >> '%s'
case "$p" in
*"## Required correction"*) echo '{"summary":"%s"}' ;;
*) echo '{"summary":"%s"}' ;;
esac
`, plog, retry, first)
	if err := os.WriteFile(agent, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	w := *r.a.cfg.Agents["fake"]
	w.Name, w.Cmd = "malformed", []string{agent}
	r.a.cfg.Agents["malformed"] = &w
	r.a.cfg.Roles.Worker = []string{"malformed"}
	return func() []string {
		p, _ := os.ReadFile(plog)
		all := strings.Split(string(p), "=====\n")
		return all[:len(all)-1]
	}
}

// A clean tree with a PR description, however it opens, is malformed. A reason
// for making no change is not, even when it opens or ends like a PR body.
func TestMalformedNoChangeSummary(t *testing.T) {
	for _, tc := range []struct {
		name, summary string
		want          bool
	}{
		{"gtk-office-suite#1395", "This PR pins LibreOffice's line breaks for the slide-3 titles in DejaVu Sans and makes three CI repairs. The repairs should let the decks render lab get past its image build and measure this deck again.", true},
		{"gtk-office-suite#1406", "Refs #1406 (stays open for tier C).", true},
		{"this change", "This change lets the render lab build its image.", true},
		{"this pull request also", "This pull request also moves the font setup.", true},
		{"closes", "Closes #12.", true},
		{"several refs", "Refs #12, #13", true},
		{"pins", "Pins the line breaks.", true},
		{"heading", "## Adds a thing", true},
		{"conventional commit", "fix(ci): build the image", true},
		{"body with headings", "The slide-3 titles broke one word early.\n\n## What changed\n\nThe line breaks follow LibreOffice.", true},
		{"body with a bold heading", "The slide-3 titles broke one word early.\n\n**Changes:**\n\nThe line breaks follow LibreOffice.", true},
		{"body with bullets", "The slide-3 titles broke one word early.\n\n- Pins the line breaks.\n- Makes three CI repairs.", true},
		{"body with a later this PR", "The slide-3 titles broke one word early.\n\nThis PR pins the line breaks.", true},
		{"body with a trailer and this PR", "The slide-3 titles now break where LibreOffice breaks them.\n\nThis PR also pins the image.\n\nCloses #12", true},
		{"bold this PR", "**This PR** pins the line breaks.", true},
		{"all-bold this PR", "**This PR pins the line breaks.**", true},
		{"this PR, then bullets", "The titles broke early.\n\nThis PR:\n\n- Updates the line breaks.\n- Fixes the image build.", true},
		{"refs another repo", "Refs tuna-os/gtk-office-suite#1406", true},
		{"closes in another repo", "Closes tuna-os/x#12.", true},
		{"closes a URL", "Closes https://github.com/tuna-os/x/issues/12", true},
		{"refs, stays open", "Refs #1406. Stays open for tier C.", true},
		{"refs, dash, stays open", "Refs #1406 — stays open for tier C.", true},
		{"two trailers", "Refs #12\nCloses #13", true},
		{"body with update bullets", "The titles broke early.\n\n- Updates the line breaks.\n- Fixes the image build.", true},
		{"body with change bullets", "The titles broke early.\n\n1. Changes the font.\n2. **Bumps** the image.", true},
		{"changes, then bullets", "The titles broke early.\n\nChanges:\n\n- Updates the line breaks.\n- Fixes the image build.", true},

		{"already implemented", "Already implemented in commit 1f7ce74 on main.", false},
		{"no code change", "No code change: tools/render-lab/baseline-real.json still marks the deck as failing.", false},
		{"made no changes", "The targeted workflow and release tests pass (34 tests). The advisory is open. I made no changes because upgrading a security-sensitive dependency is a maintainer's call.", false},
		{"question", "Unclear what is wanted: A or B?", false},
		{"question with a trailer", "Which baseline is right, A or B?\n\nRefs #12", false},
		{"options", "The issue names two designs.\n\n- Add a flag\n- Remove the check", false},
		{"no change, with headings", "I made no change.\n\n## Tests\n\nThe suite passes on this head.", false},
		{"this PR needs", "This PR needs the font package from the base image first.", false},
		{"this PR's head", "This PR's head passes the check named in the feedback.", false},
		{"this change would", "This change would break the public API.", false},
		{"trailer, then a reason", "Refs #12: the failing check is a runner outage.", false},
		{"reason that ends in refs", "The CI runner lost its disk during the build. A re-run fixes it.\n\nRefs #12", false},
		{"reason with a tests heading", "The CI runner lost its disk during the build.\n\n## Tests\n\nThe suite passes on this head.", false},
		{"blocked", "This PR adds the lab, but the run is blocked on a runner.", false},
		{"belongs elsewhere", "This change belongs in tuna-os/hive-crux, not in this repository.", false},
		{"builds cleanly", "This PR builds cleanly on this head; the failing job is a runner outage.", false},
		{"works", "This PR works as intended. The failing check lost its runner.", false},
		{"breaks the API", "This change breaks the public API, so I left the tree as it is.", false},
		{"lacks", "This PR lacks the font package; it is built in another repo.", false},
		{"duplicates", "This PR duplicates #12, which covers the same files.", false},
		{"touches only", "This PR touches only docs; the failing test is unrelated to it.", false},
		{"lags", "This branch lags main; the failing test is fixed there.", false},
		{"addresses", "This PR addresses every review comment; the red check is a flake.", false},
		{"unknown verb", "This PR mirrors the one in tuna-os/hive-crux.", false},
		{"changes only", "This PR changes only docs; the lab job reads none of them.", false},
		{"only adds", "This PR only adds docs; the lab job reads none of them.", false},
		{"makes no", "This PR makes no sense without the base image from tuna-os/images.", false},
		{"updates belong", "This change: updates belong in tuna-os/hive-crux.", false},
		{"fixes, but the check is flaky", "This PR fixes every review comment; the red check is a flake.", false},
		{"adds, but the failure is elsewhere", "This PR adds docs; the failing test is in another package.", false},
		{"removes, but left alone", "This change removes the public API, so I left the tree as it is.", false},
		{"quotes the PR", "The feedback quotes the description:\n\n> This PR removes the guard.\n\nThe guard is still in place on this head.", false},
		{"reason that ends in closes", "The CI runner lost its disk during the build. A re-run fixes it.\n\nCloses #12", false},
		{"reason that ends in fixes", "Fixing this needs a token I do not have.\n\nFixes #12", false},
		{"plain reason with a trailer", "The package mirror is down until Monday.\n\nCloses #12", false},
		{"trailer with a reason in brackets", "Refs #12 (the package mirror is down until Monday).", false},
		{"trailer that stays open for a reason", "Refs #12. Stays open because the package mirror is down.", false},
		{"changes: none", "The CI runner lost its disk during the build.\n\n## Changes\n\nNone.", false},
		{"what changed: nothing", "The CI runner lost its disk during the build.\n\n## What changed\n\nNothing.", false},
		{"changes: none, plain reason", "The package mirror is down until Monday.\n\n**Changes:**\n\n- _None_", false},
		{"changes: empty", "The package mirror is down until Monday.\n\n## Changes\n\n## Tests\n\nThe suite passes.", false},
		{"test plan", "The CI runner lost its disk during the build.\n\n## Test plan\n\nRe-run the job.", false},
		{"test plan, plain reason", "The package mirror is down until Monday.\n\n## Test plan\n\nBuild the image on Monday.", false},
		{"options as changes", "The issue names two designs and does not pick one:\n\n- Adds a flag\n- Removes the check", false},
		{"options as changes, no colon", "The issue names two designs.\n\n- Adds a flag\n- Removes the check", false},
		{"options joined by or", "The issue leaves this open.\n\n- Adds a flag, or\n- Removes the check", false},
		{"bullets about something else", "The nightly job does this on each run:\n\n- Removes the cache\n- Updates the image", false},
		{"bullets with nouns", "The rest is owned by the infra team.\n\n- Updates to the image need admin rights\n- Changes in the runner pool need a token", false},
		{"noun at line start", "The failing check is outside the diff.\n\nRemoves of the cache need admin rights.", false},
		{"one bullet", "The package mirror is down until Monday.\n\n- Removes the cache on each run", false},
		{"body with only a trailer", "The slide-3 titles now break where LibreOffice breaks them.\n\nThe image builds again.\n\nCloses #12", false},
		{"opens with a noun", "Pins in the lock file need a release of tuna-os/images first.", false},
		{"empty", "", false},
	} {
		if got := malformedNoChangeSummary(tc.summary); got != tc.want {
			t.Errorf("%s: malformedNoChangeSummary(%q) = %v, want %v", tc.name, tc.summary, got, tc.want)
		}
	}
}

// Issue #235: a fix round that answers a clean tree with "This PR …" gets the
// one corrective retry, not a ruling; a second such answer escalates.
func TestMalformedFixThisPRGetsOneRetry(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "failure")
	const report = "This PR pins the line breaks and makes three CI repairs."
	prompts := malformedWorker(t, r, report, report)
	for i := 0; i < 8 && len(prompts()) < 2; i++ {
		r.clearBackoff(t)
		r.tick(t)
		if b := r.bead(t, 7); b.Decisions != 0 {
			t.Fatalf("a malformed report spent a ruling: %+v", b)
		}
	}
	for i := 0; i < 3; i++ {
		r.clearBackoff(t)
		r.tick(t)
	}
	p := prompts()
	if len(p) != 2 || strings.Contains(p[0], "## Required correction") || !strings.Contains(p[1], "## Required correction") {
		t.Fatalf("%d fix rounds, want the first and one corrective retry: %+v", len(p), r.bead(t, 7))
	}
	if b := r.bead(t, 7); b.Stage != StNeedsHuman || !b.Escalated || b.Decisions != 0 || !strings.Contains(b.LastError, "after its one retry") {
		t.Fatalf("not escalated after the one retry: %+v", b)
	}
}

// The retry state is hive-lite's own: a blocked answer that quotes the
// corrective prompt's phrase still reaches the decider.
func TestMalformedNoChangeEchoReachesDecider(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	prompts := malformedWorker(t, r, "## Adds a thing",
		"My earlier malformed no-change report was wrong. The work is blocked: the render lab cannot run here.")
	r.tick(t) // malformed
	r.clearBackoff(t)
	r.tick(t) // the retry: blocked, quoting the phrase
	r.clearBackoff(t)
	r.tick(t) // the decider rules on the blocker
	if b := r.bead(t, 7); b.Decisions != 1 || b.Direction == "" {
		t.Fatalf("blocked report did not reach the decider: %+v", b)
	}
	if n := len(prompts()); n != 2 {
		t.Fatalf("%d worker runs before the ruling, want 2", n)
	}
	r.tick(t) // the worker acts on the ruling, a fresh start
	if p := prompts(); len(p) != 3 || strings.Contains(p[2], "## Required correction") {
		t.Fatalf("after the ruling the worker was treated as malformed (%d runs)", len(p))
	}
}

// A worker that never stops returning PR descriptions gets exactly one
// corrective retry, even when its tries are already used up.
func TestMalformedNoChangeRetryIsBounded(t *testing.T) {
	for _, tc := range []struct {
		name    string
		retries int // tries used before the first malformed report
	}{{"first try", 0}, {"at the retry cap", 2}} {
		t.Run(tc.name, func(t *testing.T) {
			r := withDecider(newRig(t, "auto-merge"))
			if tc.retries > 0 && tc.retries != r.a.cfg.Governor.MaxRetries-1 {
				t.Fatalf("max_retries is %d: the case must start one below it", r.a.cfg.Governor.MaxRetries)
			}
			r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
			prompts := malformedWorker(t, r, "## Adds a thing", "## Adds a thing")
			b, err := r.a.store.Ensure("o/r", 7, "x", "")
			if err != nil {
				t.Fatal(err)
			}
			b.Retries = tc.retries
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 6; i++ {
				r.clearBackoff(t)
				r.tick(t)
			}
			p := prompts()
			if len(p) != 2 || strings.Contains(p[0], "## Required correction") || !strings.Contains(p[1], "## Required correction") {
				t.Fatalf("%d worker runs, want the first and one corrective retry", len(p))
			}
			if b := r.bead(t, 7); b.Stage != StNeedsHuman || !b.Escalated || b.Decisions != 0 || !strings.Contains(b.LastError, "after its one retry") {
				t.Fatalf("not escalated after the one retry: %+v", b)
			}
		})
	}
}

// Every counted outcome of a corrective retry leaves the "retry owed" state,
// so no failure can repeat the run past max_retries.
func TestMalformedNoChangeStateMovesOn(t *testing.T) {
	malformed := fmt.Errorf("%w; %w", errNoChange, errMalformedNoChange)
	r := withDecider(newRig(t, "auto-merge"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	for _, tc := range []struct {
		from, want int
		err        error
		escalated  bool
	}{
		{0, 1, malformed, false},
		{1, 2, malformed, true},
		{2, 2, malformed, true},
		{1, 0, errNoChange, false},
		{2, 0, errNoChange, false},
		{0, 0, errors.New("crash"), false},
		{1, 2, errors.New("crash"), false},
		{2, 2, errors.New("crash"), false},
	} {
		b := &Bead{ID: "o/r#7", Repo: "o/r", Issue: 7, Stage: StActionable, MalformedNoChange: tc.from}
		r.a.gov.countMalformed(context.Background(), b, "worker", tc.err)
		if b.MalformedNoChange != tc.want || b.Escalated != tc.escalated {
			t.Errorf("%d after %q: state %d escalated %v, want %d %v", tc.from, tc.err, b.MalformedNoChange, b.Escalated, tc.want, tc.escalated)
		}
	}
}

// A merge refused over a required check gets a CI fix round; a malformed
// report from that round gets the corrective retry, not a ruling.
func TestMalformedNoChangeAfterRefusedMergeGetsOneRetry(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	r.fk.required = []string{"test"}
	r.fk.runs = []WorkflowRun{{ID: 42, Status: "completed", Conclusion: "failure", Event: "pull_request", RunAttempt: 1}}
	r.fk.jobs = map[int64][]map[string]any{42: {{"id": 1, "name": "Recipe compliance", "conclusion": "failure"}}}
	r.fk.mergeRefuse = "Recipe compliance"
	approvedPR(t, r)
	r.fk.syncHeads(t, r.remote, "unlisted-cancelled")
	prompts := malformedWorker(t, r, "## Adds a thing", "## Adds a thing")
	for i := 0; i < 8 && len(prompts()) < 2; i++ {
		r.clearBackoff(t)
		r.tick(t)
		if b := r.bead(t, 7); b.Decisions != 0 {
			t.Fatalf("a malformed report spent a ruling: %+v", b)
		}
	}
	p := prompts()
	if len(p) != 2 || strings.Contains(p[0], "## Required correction") || !strings.Contains(p[1], "## Required correction") {
		t.Fatalf("%d fix rounds, want the first and one corrective retry: %+v", len(p), r.bead(t, 7))
	}
	for i := 0; i < 3; i++ {
		r.clearBackoff(t)
		r.tick(t)
	}
	if b := r.bead(t, 7); len(prompts()) != 2 || b.Stage != StNeedsHuman || !b.Escalated || b.Decisions != 0 {
		t.Fatalf("not escalated after the one retry (%d runs): %+v", len(prompts()), b)
	}
}

// a successful fix push clears an earlier no-change from the bead
func TestFixPushClearsNoChange(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	pr := r.fk.onlyPR()
	r.fk.syncHeads(t, r.remote, "failure") // pr.Head.SHA == b.HeadSHA, so only publish can clear it
	b := r.bead(t, 7)
	b.BackoffUntil, b.CIHandledSHA, b.LastError = 0, "none", errNoChange.Error()
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.tick(t)
	if b := r.bead(t, 7); strings.Contains(b.LastError, errNoChange.Error()) || b.HeadSHA == pr.Head.SHA {
		t.Fatalf("fix push did not clear LastError: %+v", b)
	}
}

// Issue #8: a WAIT_UNTIL ruling parks an item until a future date without
// escalating or putting it on the maintainer's board, uses no ruling, ignores
// the stall sweep, and returns to the decider with its note after the date.
func TestWaitUntilParksAndWakesWithNote(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	until := time.Now().UTC().Add(maxWait + 10*time.Minute).Truncate(time.Second).Format(time.RFC3339)
	note := "Run bench.yml to compare before/after metrics."
	wait := fmt.Sprintf(`{"decision":"WAIT_UNTIL","until":%q,"then":%q,"rationale":"Wait through the comparison window.","evidence":[{"kind":"file","ref":"README.md","claim":"the repository file"}]}`, until, note)
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "PROMPT_LOG="+log, "DECISION_JSON="+wait))
	r.a.cfg.Governor.Maintainer = "maintainer"
	r.a.cfg.Governor.QueueProject = "Queue"
	r.fk.issues[7] = &Issue{Number: 7, Title: "comparison window", Body: "x", Labels: []Label{{"hive/actionable"}}}

	r.tick(t) // worker: no change
	b := r.bead(t, 7)
	b.Decisions = r.a.cfg.Governor.MaxDecisions - 1 // one ruling left: WAIT_UNTIL must not spend it
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.clearBackoff(t)
	r.tick(t) // decider: WAIT_UNTIL

	b = r.bead(t, 7)
	if b.Stage != StWaiting || b.Escalated || b.WaitUntil == 0 || b.WaitThen != note || b.Decisions != r.a.cfg.Governor.MaxDecisions-1 {
		t.Fatalf("unexpected bead after WAIT_UNTIL: %+v", b)
	}
	if hasLabel(r.fk.issues[7].Labels, r.a.cfg.Labels.NeedsHuman) {
		t.Fatalf("needs-human label added on WAIT_UNTIL: %v", r.fk.issues[7].Labels)
	}
	if r.a.gov.queued(b) || strings.Contains(strings.Join(r.fk.writes, "\n"), "/assignees") || strings.Contains(strings.Join(r.fk.writes, "\n"), "/graphql") {
		t.Fatalf("WAIT_UNTIL put item on maintainer's board: %v", r.fk.writes)
	}
	if !strings.Contains(comments(r, 7), "wait until") || !strings.Contains(comments(r, 7), note) {
		t.Fatalf("WAIT_UNTIL comment missing wait details:\n%s", comments(r, 7))
	}

	// Even past stallAfter (7 days in stage), before the date nothing dispatches it
	// and neither the stall sweep, Pipeline, nor Plumber marks it stuck/parked.
	if _, err := r.a.store.db.Exec(`UPDATE beads SET stage_since = ? WHERE id = ?`, time.Now().Add(-7*24*time.Hour).Unix(), b.ID); err != nil {
		t.Fatal(err)
	}
	runsBefore, _ := r.a.store.Runs(50)
	r.clearBackoff(t)
	r.tick(t)
	runsAfter, _ := r.a.store.Runs(50)
	if len(runsAfter) != len(runsBefore) {
		t.Fatalf("dispatched before wait date: before=%d after=%d", len(runsBefore), len(runsAfter))
	}
	if b := r.bead(t, 7); b.Stage != StWaiting || b.Escalated {
		t.Fatalf("moved before wait date: %+v", b)
	}
	stages, done, _, err := r.a.store.Pipeline(time.Now(), time.Now().Add(-24*time.Hour), r.a.cfg.Forge.Repos)
	if err != nil {
		t.Fatal(err)
	}
	for _, sc := range stages {
		if sc.Stuck > 0 || sc.Moving > 0 {
			t.Fatalf("waiting bead counted in pipeline stage %+v", sc)
		}
	}
	if done[StWaiting] != 0 {
		t.Fatalf("waiting bead counted in done: %+v", done)
	}
	if d := (&Plumber{cfg: r.a.cfg}).Digest(time.Now().Add(-6 * time.Hour)); d != "" {
		t.Fatalf("waiting bead appeared in plumber digest:\n%s", d)
	}

	// After the date arrives, the decider gets it with the note.
	if _, err := r.a.store.db.Exec(`UPDATE beads SET wait_until = ? WHERE id = ?`, time.Now().Add(-time.Minute).Unix(), b.ID); err != nil {
		t.Fatal(err)
	}
	r.a.cfg.Agents["fake"].Env["DECISION_JSON"] = `{"decision":"CLOSE_ISSUE","close_reason":"completed","rationale":"Measurement verified.","evidence":[{"kind":"file","ref":"README.md","claim":"verified"}]}`
	r.tick(t)

	p, _ := os.ReadFile(log)
	parts := strings.Split(string(p), "=====")
	var last string
	for _, x := range parts {
		if strings.Contains(x, "You decide on behalf of the maintainer") {
			last = x
		}
	}
	if !strings.Contains(last, note) {
		t.Fatalf("decider prompt after wait did not carry note %q:\n%s", note, last)
	}
	if b := r.bead(t, 7); b.Stage != StClosed {
		t.Fatalf("decider did not rule after wait ended: %+v", b)
	}
}

func TestWaitUntilUsesPromptTimeAndGrace(t *testing.T) {
	promptNow := time.Date(2026, 12, 21, 11, 56, 33, 0, time.UTC)
	d := &Decision{
		Decision:     "WAIT_UNTIL",
		Until:        time.Date(2027, 1, 20, 12, 0, 0, 0, time.UTC).Format(time.RFC3339),
		Then:         "check metrics",
		waitDeadline: promptNow.Add(maxWait + waitGrace),
	}

	if _, why := checkWaitUntil(d, promptNow.Add(20*time.Minute)); why != "" {
		t.Fatalf("valid prompt-edge wait was refused after the agent run: %s", why)
	}
	d.Until = promptNow.Add(maxWait + 6*time.Hour).Format(time.RFC3339)
	if _, why := checkWaitUntil(d, promptNow.Add(20*time.Minute)); why != "" {
		t.Fatalf("wait within the documented grace was refused after the agent run: %s", why)
	}

	r := newRig(t, "auto-merge")
	prompt := deciderPrompt(r.a.cfg, deciderInput{Repo: "o/r", Issue: &Issue{Number: 1}, Now: promptNow})
	latest := promptNow.Add(maxWait + 12*time.Hour).Format(time.RFC3339)
	if !strings.Contains(prompt, "Latest accepted until (UTC): "+latest) {
		t.Fatalf("decider prompt did not state the latest accepted until %s:\n%s", latest, prompt)
	}

	far := promptNow.Add(31 * 24 * time.Hour).Format(time.RFC3339)
	d.Until = far
	if _, why := checkWaitUntil(d, promptNow.Add(20*time.Minute)); !strings.Contains(why, "more than 30 days ahead") {
		t.Fatalf("wait beyond the prompt deadline was accepted: %s", why)
	}
}

func TestDeciderPromptStatesAllowedRunRefs(t *testing.T) {
	r := newRig(t, "auto-merge")
	now := time.Date(2026, 12, 21, 11, 56, 33, 0, time.UTC)
	baseOnly := deciderPrompt(r.a.cfg, deciderInput{
		Repo: "o/r", Issue: &Issue{Number: 1}, Base: "testing", Now: now,
	})
	if !strings.Contains(baseOnly, "No open PR") ||
		!strings.Contains(baseOnly, "RUN is limited to the default branch `testing`") {
		t.Fatalf("prompt did not explain the no-PR RUN ref rule:\n%s", baseOnly)
	}

	pr := &PRState{}
	pr.Number, pr.Head.Ref, pr.Base.Ref = 2, "hive-lite/152-prune-experiment-testing", "main"
	withPR := deciderPrompt(r.a.cfg, deciderInput{
		Repo: "o/r", Issue: &Issue{Number: 1}, Base: "testing", PR: pr, Now: now,
	})
	if !strings.Contains(withPR, "Head branch: hive-lite/152-prune-experiment-testing") ||
		!strings.Contains(withPR, "RUN may use only the default branch `testing` or this exact PR head ref") {
		t.Fatalf("prompt did not name the only allowed refs:\n%s", withPR)
	}
}

func TestWaitUntilRefusesInvalidOrOver30Days(t *testing.T) {
	now := time.Now().UTC()
	for _, tc := range []struct {
		name  string
		until string
		then  string
		ok    bool
	}{
		{"valid 14d", now.Add(14 * 24 * time.Hour).Format(time.RFC3339), "check metrics", true},
		{"valid 30d", now.Add(30 * 24 * time.Hour).Format(time.RFC3339), "check metrics", true},
		{"over 30d", now.Add(31 * 24 * time.Hour).Format(time.RFC3339), "check metrics", false},
		{"within rounding grace", now.Add(30*24*time.Hour + time.Minute).Format(time.RFC3339), "check metrics", true},
		{"beyond rounding grace", now.Add(30*24*time.Hour + 13*time.Hour).Format(time.RFC3339), "check metrics", false},
		{"in the past", now.Add(-time.Hour).Format(time.RFC3339), "check metrics", false},
		{"not rfc3339", "2027-01-15", "check metrics", false},
		{"empty until", "", "check metrics", false},
		{"empty then", now.Add(7 * 24 * time.Hour).Format(time.RFC3339), "   ", false},
	} {
		_, why := checkWaitUntil(&Decision{Decision: "WAIT_UNTIL", Until: tc.until, Then: tc.then}, now)
		if (why == "") != tc.ok {
			t.Errorf("%s: ok=%v want %v (%s)", tc.name, why == "", tc.ok, why)
		}
	}

	// End-to-end rig test: a date more than 30 days out is refused by the governor/decider loop.
	log := filepath.Join(t.TempDir(), "prompts")
	far := now.Add(31 * 24 * time.Hour).Format(time.RFC3339)
	badWait := fmt.Sprintf(`{"decision":"WAIT_UNTIL","until":%q,"then":"check metrics","rationale":"Wait 31 days.","evidence":[{"kind":"file","ref":"README.md","claim":"the repository file"}]}`, far)
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "PROMPT_LOG="+log, "DECISION_JSON="+badWait))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Wait 31 days", Body: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t) // worker: no change
	r.clearBackoff(t)
	r.tick(t) // decider: refused WAIT_UNTIL > 30 days

	b := r.bead(t, 7)
	if b.Stage == StWaiting || b.WaitUntil != 0 || !strings.Contains(b.LastError, "wait refused:") || !strings.Contains(b.LastError, "30 days") || b.Decisions != 0 {
		t.Fatalf("date >30 days out was not refused cleanly: %+v", b)
	}

	// Next attempt sees why it was refused and succeeds with a 7-day date.
	okDate := time.Now().UTC().Add(7 * 24 * time.Hour).Format(time.RFC3339)
	r.a.cfg.Agents["fake"].Env["DECISION_JSON"] = fmt.Sprintf(`{"decision":"WAIT_UNTIL","until":%q,"then":"check metrics","rationale":"Wait 7 days.","evidence":[{"kind":"file","ref":"README.md","claim":"the repository file"}]}`, okDate)
	r.clearBackoff(t)
	r.tick(t)
	p, _ := os.ReadFile(log)
	if !strings.Contains(string(p), "WAIT_UNTIL that hive-lite refused") {
		t.Fatalf("decider prompt did not explain refused WAIT_UNTIL:\n%s", string(p))
	}
	if b := r.bead(t, 7); b.Stage != StWaiting || b.Decisions != 0 {
		t.Fatalf("valid WAIT_UNTIL after refusal did not park without spending another ruling: %+v", b)
	}
}

func TestWaitUntilWithOpenPRAndMigration(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	until := time.Now().UTC().Add(7 * 24 * time.Hour).Truncate(time.Second).Format(time.RFC3339)
	note := "Check canary error rate and merge if clean."
	wait := fmt.Sprintf(`{"decision":"WAIT_UNTIL","until":%q,"then":%q,"rationale":"Soak PR for 7 days.","evidence":[{"kind":"file","ref":"README.md","claim":"the repository file"}]}`, until, note)
	r := withDecider(newRig(t, "auto-merge", "PROMPT_LOG="+log, "DECISION_JSON="+wait))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Canary PR", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t) // worker opens PR
	r.fk.syncHeads(t, r.remote, "pending")
	r.tick(t) // CI pending -> 030-pr-open
	b := r.bead(t, 7)
	if b.Stage != StPROpen || b.PR == 0 {
		t.Fatalf("want open PR waiting on CI: %+v", b)
	}
	if _, err := r.a.store.db.Exec(`UPDATE beads SET stage_since = ? WHERE id = ?`, time.Now().Add(-7*time.Hour).Unix(), b.ID); err != nil {
		t.Fatal(err)
	}
	r.tick(t) // stall sweep -> decider -> WAIT_UNTIL
	if b = r.bead(t, 7); b.Stage != StWaiting || b.Escalated || b.Decisions != 0 {
		t.Fatalf("open PR not parked in waiting: %+v", b)
	}

	// Even with green CI and >6h in stage, nothing reviews, merges, or sweeps it before the date.
	r.fk.syncHeads(t, r.remote, "success")
	if _, err := r.a.store.db.Exec(`UPDATE beads SET stage_since = ? WHERE id = ?`, time.Now().Add(-8*time.Hour).Unix(), b.ID); err != nil {
		t.Fatal(err)
	}
	runsBefore, _ := r.a.store.Runs(50)
	r.tick(t)
	runsAfter, _ := r.a.store.Runs(50)
	if len(runsAfter) != len(runsBefore) || r.fk.onlyPR().Merged {
		t.Fatalf("PR moved before wait date: runs %d->%d merged=%v", len(runsBefore), len(runsAfter), r.fk.onlyPR().Merged)
	}

	// After the date, the decider wakes up with the note and merges the green PR.
	if _, err := r.a.store.db.Exec(`UPDATE beads SET wait_until = ? WHERE id = ?`, time.Now().Add(-time.Minute).Unix(), b.ID); err != nil {
		t.Fatal(err)
	}
	r.a.cfg.Agents["fake"].Env["DECISION_JSON"] = `{"decision":"MERGE","rationale":"7-day canary clean.","evidence":[{"kind":"file","ref":"README.md","claim":"verified"}]}`
	r.tick(t)
	if b = r.bead(t, 7); b.Stage != StMerged || !r.fk.onlyPR().Merged {
		t.Fatalf("PR did not merge after wait ended: %+v merged=%v", b, r.fk.onlyPR().Merged)
	}

	// Migration from the schema just prior to WAIT_UNTIL (has runs_used, lacks wait_until and 046-waiting).
	path := filepath.Join(t.TempDir(), "prev.db")
	prev := strings.ReplaceAll(schema, ", '046-waiting'", "")
	i := strings.Index(prev, "    runs_used INTEGER NOT NULL DEFAULT 0,")
	j := strings.Index(prev[i:], "\n);")
	prev = prev[:i] + "    runs_used INTEGER NOT NULL DEFAULT 0" + prev[i+j:]
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(prev); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO beads (id, external_ref, title, stage, retries, updated_at, repo, issue, runs_used) VALUES ('o/r#1','u','t','045-needs-human',1,1,'o/r',1,2)`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	st, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	mb, err := st.Bead("o/r#1")
	if err != nil || mb == nil || mb.RunsUsed != 2 || mb.RunsTotal != 2 {
		t.Fatalf("migrated bead: %+v %v", mb, err)
	}
	mb.Stage, mb.WaitUntil, mb.WaitThen = StWaiting, time.Now().Add(time.Hour).Unix(), "check later"
	if err := st.Save(mb); err != nil {
		t.Fatalf("save migrated waiting bead: %v", err)
	}
}

// A worker that has nothing left to do (already merged) after a DIRECT ruling
// must go to a person, not loop through the remaining rulings.
func TestNoChangeAfterRulingEscalates(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "WORKER_NOCHANGE_ALWAYS=1"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Do the thing", Body: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t) // worker: no change
	r.clearBackoff(t)
	r.tick(t) // decider: DIRECT
	if b := r.bead(t, 7); b.Decisions != 1 || b.Stage != StActionable {
		t.Fatalf("after ruling: %+v", b)
	}
	r.tick(t) // worker: no change again
	r.clearBackoff(t)
	r.tick(t)
	b := r.bead(t, 7)
	if b.Stage != StNeedsHuman || !b.Escalated || b.Decisions != 1 {
		t.Fatalf("not escalated without a further ruling: %+v", b)
	}
}

// A DIRECT on the last allowed ruling must not leave MaxRetries blind reruns,
// and a human retry must not carry the stale ruling.
func TestNoChangeAfterLastRulingEscalates(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "WORKER_NOCHANGE_ALWAYS=1"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Do the thing", Body: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.clearBackoff(t)
	r.tick(t) // decider: DIRECT
	b := r.bead(t, 7)
	if b.Direction == "" {
		t.Fatalf("no direction: %+v", b)
	}
	b.Decisions = r.a.cfg.Governor.MaxDecisions
	r.a.store.Save(b)
	r.tick(t) // worker: no change again
	r.clearBackoff(t)
	r.tick(t)
	if b := r.bead(t, 7); b.Stage != StNeedsHuman || !b.Escalated {
		t.Fatalf("not escalated on the last ruling: %+v", b)
	}
}

// Triage must state the ref format the evidence check enforces.
func TestTriageRulesStateRefFormat(t *testing.T) {
	if !strings.Contains(triageRules, `"#123" or "owner/repo#123"`) {
		t.Error("triage rules do not state the pr/issue ref format")
	}
}

// An issue a maintainer filed is their direction, however short: triage is
// told to research it and find the plausible good idea, not send it back
// (compass#564, "switch gui framework from iced to rune", title only).
func TestTriageResearchesMaintainerIssues(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r := newRig(t, "auto-merge", "PROMPT_LOG="+log,
		`TRIAGE_JSON={"verdict":"ACTIONABLE","done_when":"an ADR compares rune with iced","rationale":"spike first"}`)
	r.a.cfg.Intake.Triage = true
	r.fk.issues[5] = &Issue{Number: 5, Title: "switch gui framework from iced to rune", User: User{"boss"}, AuthorAssociation: "OWNER", UpdatedAt: "t1"}
	r.intake(t)
	p, _ := os.ReadFile(log)
	if !strings.Contains(string(p), "A maintainer (boss) filed this issue: it is their direction") {
		t.Fatal("triage was not told a maintainer filed it")
	}
	if maintainerFiled(&Issue{User: User{"drive-by"}, AuthorAssociation: "NONE"}) != "" ||
		maintainerFiled(&Issue{User: User{"renovate[bot]"}, AuthorAssociation: "MEMBER"}) != "" {
		t.Fatal("an outsider's or a bot's issue counts as the maintainer's")
	}
}

// GitHub keeps calling a PR dirty (stale mergeability, or work that already
// landed) although the base is already merged into its head. The conflict
// round finds nothing to merge; those rounds must count toward max_retries and
// then park the bead instead of cycling forever (hive-lite#34).
func TestAlreadyMergedConflictRoundsAreBounded(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.required = []string{"Lint"}
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "")
	pr := r.fk.onlyPR()
	oldHead := pr.Head.SHA
	r.pushToMain(t, "README.md", "a line someone else landed")
	r.fk.conflict = true
	for i := 0; i < 4 && strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)) == oldHead; i++ {
		r.tick(t)
	}
	r.fk.syncHeads(t, r.remote, "") // base is in the head now; GitHub still says dirty, no checks
	for i := 0; i < 3*r.a.cfg.Governor.MaxRetries+6; i++ {
		r.clearBackoff(t)
		r.tick(t)
		if b := r.bead(t, 7); b.Stage == StNeedsHuman || b.Escalated {
			if b.Retries < r.a.cfg.Governor.MaxRetries {
				t.Fatalf("parked after %d retries: %+v", b.Retries, b)
			}
			if !strings.Contains(b.LastError+b.DecideWhy, "already merged in") {
				t.Fatalf("reason does not say the base is merged in: %+v", b)
			}
			return
		}
	}
	t.Fatalf("conflict rounds never parked: %+v", r.bead(t, 7))
}

// The merge gate is refused as conflicting, yet the base is already in the
// head: each round resets nothing and the rounds count until the bead parks
// (hive-lite#34, merge-gate path).
func TestMergeGateAlreadyMergedConflictIsBounded(t *testing.T) {
	r := newRig(t, "auto-merge")
	pr := approvedPR(t, r)
	r.pushToMain(t, "README.md", "a line someone else landed")
	oldHead := pr.Head.SHA
	r.fk.conflict = true
	for i := 0; i < 4 && strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)) == oldHead; i++ {
		r.tick(t)
	}
	r.fk.syncHeads(t, r.remote, "success") // base is merged in; CI green; GitHub still refuses
	mergesBefore := r.fk.merges
	for i := 0; i < 3*r.a.cfg.Governor.MaxRetries+8; i++ {
		r.clearBackoff(t)
		r.tick(t)
		if b := r.bead(t, 7); b.Stage == StNeedsHuman || b.Escalated {
			if !strings.Contains(b.LastError+b.DecideWhy, "already merged in") {
				t.Fatalf("reason does not say the base is merged in: %+v", b)
			}
			if n := r.fk.merges - mergesBefore; n > 2*r.a.cfg.Governor.MaxRetries+2 {
				t.Fatalf("%d merge attempts before parking; want a bounded number", n)
			}
			return
		}
	}
	t.Fatalf("conflict rounds never parked: %+v", r.bead(t, 7))
}

// GitHub refused the merge for a reason the next tick cannot change (a
// ruleset counting an older failed run of a required check): the merge
// waits mergeRetryWait before it asks again. installer#442 was refused 202
// times on 2026-12-19, every ~45 s, because the merge gate ignored the wait.
func TestRefusedMergeWaitsBeforeRetrying(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.ruleset = `Required status check \"Recipe compliance\" is failing.`
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success")
	r.tick(t) // review
	r.tick(t) // merge gate: refused
	for i := 0; i < 4; i++ {
		r.tick(t)
	}
	r.fk.mu.Lock()
	n := r.fk.merges
	r.fk.mu.Unlock()
	if n != 1 {
		t.Fatalf("%d merge attempts within the retry wait, want 1", n)
	}
	if b := r.bead(t, 7); !strings.HasPrefix(b.LastError, "merge: ") || b.BackoffUntil <= time.Now().Unix() {
		t.Fatalf("refusal not recorded with a wait: %+v", b)
	}
}

// A role named in roles.in_order tries its agents in the order listed,
// skipping cooling ones, instead of spreading least recently used first
// (James 2026-12-19: claude-b falls back to Gemini, then Muse).
func TestAgentOrderInOrderRole(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.a.cfg.Agents = map[string]*Agent{
		"claude-b": {Name: "claude-b"}, "gemini": {Name: "gemini"}, "muse": {Name: "muse"},
		"free": {Name: "free", Fallback: true},
	}
	r.a.cfg.Roles.InOrder = []string{"worker"}
	ro := r.a.roles
	names := []string{"claude-b", "gemini", "muse", "free"}
	ro.used = map[string]time.Time{"claude-b": time.Now(), "gemini": time.Now().Add(-time.Minute)}
	if got := strings.Join(ro.order("worker", names), ","); got != "claude-b,gemini,muse" {
		t.Errorf("in order: %q, want claude-b,gemini,muse", got)
	}
	if got := strings.Join(ro.order("reviewer", names), ","); got != "muse,gemini,claude-b" {
		t.Errorf("reviewer is not in_order, spreads LRU: %q", got)
	}
	ro.cool["claude-b"] = time.Now().Add(time.Hour)
	if got := strings.Join(ro.order("worker", names), ","); got != "gemini,muse" {
		t.Errorf("claude-b cooling: %q, want gemini,muse", got)
	}
}

func TestDeciderFilesCrossRepoFollowUps(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1"))
	r.a.cfg.Forge.PeerRepos = []string{"o/other"}
	other := r.fk.addRepo("o/other")
	r.fk.issues[7] = &Issue{Number: 7, Title: "Split work", Body: "needs o/other", Labels: []Label{{"hive/actionable"}}}
	r.tick(t) // worker: no change
	r.clearBackoff(t)

	// Unmanaged repo must be refused without creating anything.
	r.a.cfg.Agents["fake"].Env["DECISION_JSON"] = `{"decision":"CLOSE_ISSUE","close_reason":"completed","rationale":"Move to unmanaged.","evidence":[{"kind":"file","ref":"README.md:1","claim":"the file"}],"follow_ups":[{"repo":"o/unmanaged","title":"Bad","body":"nope","actionable":true}]}`
	r.tick(t)
	if b := r.bead(t, 7); b.Stage == StClosed || !strings.Contains(b.LastError, "o/unmanaged") {
		t.Fatalf("unmanaged repo was not refused: %+v", b)
	}
	if len(other.issues) != 0 {
		t.Fatalf("unexpected issues in o/other: %d", len(other.issues))
	}
	r.clearBackoff(t)

	// Evidence check must not be weakened even with follow_ups.
	r.a.cfg.Agents["fake"].Env["DECISION_JSON"] = `{"decision":"CLOSE_ISSUE","close_reason":"completed","rationale":"No evidence.","follow_ups":[{"repo":"o/other","title":"Part A","body":"Do A","actionable":true}]}`
	r.tick(t)
	if b := r.bead(t, 7); b.Stage == StClosed || !strings.Contains(b.LastError, "no evidence") {
		t.Fatalf("missing evidence was not refused: %+v", b)
	}
	if len(other.issues) != 0 {
		t.Fatalf("unexpected issues in o/other: %d", len(other.issues))
	}
	r.clearBackoff(t)

	// Cap of 10 follow-up issues per ruling must be enforced.
	var eleven []FollowUp
	for i := 0; i < 11; i++ {
		eleven = append(eleven, FollowUp{Repo: "o/other", Title: fmt.Sprintf("Item %d", i), Body: "body"})
	}
	if err := r.a.gov.applyDecision(context.Background(), r.bead(t, 7), nil, nil, &Decision{
		Decision: "CLOSE_ISSUE", CloseReason: "completed", Rationale: "Too many.", FollowUps: eleven, Agent: "fake",
	}); err == nil || len(other.issues) != 0 {
		t.Fatalf("11 follow-ups were not refused: err=%v issues=%d", err, len(other.issues))
	}

	// Managed repo (2 issues: one actionable, one for a person) files once and links both ways.
	r.a.cfg.Agents["fake"].Env["DECISION_JSON"] = `{"decision":"CLOSE_ISSUE","close_reason":"completed","rationale":"Work moved to o/other.","evidence":[{"kind":"file","ref":"README.md:1","claim":"the file"}],"follow_ups":[{"repo":"o/other","title":"Part A","body":"Do A","actionable":true},{"repo":"o/other","title":"Part B","body":"Do B","actionable":false}]}`
	r.tick(t)
	if b := r.bead(t, 7); b.Stage != StClosed {
		t.Fatalf("source issue not closed: %+v", b)
	}
	if len(other.issues) != 2 {
		t.Fatalf("want 2 follow-up issues in o/other, got %d", len(other.issues))
	}
	var gotA, gotB *Issue
	for _, is := range other.issues {
		if is.Title == "Part A" {
			gotA = is
		} else if is.Title == "Part B" {
			gotB = is
		}
	}
	if gotA == nil || gotB == nil {
		t.Fatalf("missing filed issues: %+v", other.issues)
	}
	if !hasLabel(gotA.Labels, r.a.cfg.Intake.Actionable) {
		t.Fatalf("Part A missing %s: %+v", r.a.cfg.Intake.Actionable, gotA.Labels)
	}
	if len(gotB.Labels) != 0 {
		t.Fatalf("Part B should have no labels: %+v", gotB.Labels)
	}
	for _, is := range []*Issue{gotA, gotB} {
		if !strings.Contains(is.Body, "o/r#7") {
			t.Fatalf("follow-up #%d does not link back to source: %q", is.Number, is.Body)
		}
		if !strings.Contains(is.Body, "hive-lite:follow-up fp=") {
			t.Fatalf("follow-up #%d missing fingerprint marker: %q", is.Number, is.Body)
		}
	}
	srcComments := comments(r, 7)
	for _, want := range []string{fmt.Sprintf("o/other#%d", gotA.Number), fmt.Sprintf("o/other#%d", gotB.Number)} {
		if !strings.Contains(srcComments, want) {
			t.Fatalf("source comment missing %q:\n%s", want, srcComments)
		}
	}

	// Retry (even with an empty follow_ups cache) creates no duplicates thanks to the marker on the forge.
	if _, err := r.a.store.db.Exec(`DELETE FROM follow_ups`); err != nil {
		t.Fatal(err)
	}
	retry := &Decision{
		Decision:  "DIRECT",
		Direction: "noop",
		Rationale: "Retry same follow-ups.",
		FollowUps: []FollowUp{
			{Repo: "o/other", Title: "Part A", Body: "Do A", Actionable: true},
			{Repo: "o/other", Title: "Part B", Body: "Do B", Actionable: false},
		},
		Agent: "fake",
	}
	if err := r.a.gov.applyDecision(context.Background(), r.bead(t, 7), nil, nil, retry); err != nil {
		t.Fatalf("retry failed: %v", err)
	}
	if len(other.issues) != 2 {
		t.Fatalf("retry created duplicate issues: got %d, want 2", len(other.issues))
	}
}

func TestDeciderFollowUpsWithKeepOpenAndEscalate(t *testing.T) {
	// MERGE with keep_issue_open: true keeps the PR referencing the source issue ("Refs #7") and files in peer repo.
	r := withDecider(newRig(t, "auto-merge"))
	r.a.cfg.Forge.PeerRepos = []string{"o/other"}
	other := r.fk.addRepo("o/other")
	pr := approvedPR(t, r)
	b := r.bead(t, 7)
	if err := r.a.gov.applyDecision(context.Background(), b, nil, &pr.PRState, &Decision{
		Decision:  "MERGE",
		KeepOpen:  true,
		Rationale: "Land this part and track the rest in o/other.",
		FollowUps: []FollowUp{{Repo: "o/other", Title: "Other half", Body: "Do rest", Actionable: true}},
		Agent:     "fake",
	}); err != nil {
		t.Fatalf("merge with follow_ups: %v", err)
	}
	if !pr.Merged || !strings.Contains(pr.Body, "Refs #7") || strings.Contains(pr.Body, "Closes #7") {
		t.Fatalf("PR did not stay Refs #7 on merge: merged=%v body=%q", pr.Merged, pr.Body)
	}
	if len(other.issues) != 1 {
		t.Fatalf("want 1 follow-up in o/other, got %d", len(other.issues))
	}

	// ESCALATE with follow_ups still puts the source issue in the maintainer's queue.
	r2 := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1",
		`DECISION_JSON={"decision":"ESCALATE","rationale":"Needs maintainer sign-off.","follow_ups":[{"repo":"o/other","title":"Follow-on","body":"Do after","actionable":false}]}`))
	r2.a.cfg.Forge.PeerRepos = []string{"o/other"}
	r2.a.cfg.Governor.Maintainer = "hanthor"
	other2 := r2.fk.addRepo("o/other")
	r2.fk.issues[8] = &Issue{Number: 8, Title: "Cross-repo", Body: "body", Labels: []Label{{"hive/actionable"}}}
	r2.tick(t) // worker: no change
	r2.clearBackoff(t)
	r2.tick(t) // decider: ESCALATE + follow_up
	b2 := r2.bead(t, 8)
	if b2.Stage != StNeedsHuman || !b2.Escalated || !hasLabel(r2.fk.issues[8].Labels, r2.a.cfg.Labels.NeedsHuman) {
		t.Fatalf("maintainer queue bypassed: %+v", b2)
	}
	if len(other2.issues) != 1 {
		t.Fatalf("want 1 follow-up from ESCALATE, got %d", len(other2.issues))
	}
	c := comments(r2, 8)
	if !strings.Contains(c, "@hanthor") || !strings.Contains(c, "o/other#101") {
		t.Fatalf("escalation comment missing queue mention or follow-up link:\n%s", c)
	}
}

func TestConfigLoadsPeerRoster(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "hive-lite")
	schoolDir := filepath.Join(dir, "school")
	reefDir := filepath.Join(dir, "reef")
	os.MkdirAll(schoolDir, 0o755)
	os.MkdirAll(reefDir, 0o755)
	common := `
[labels]
[roles]
worker = ["fake"]
[agents.fake]
cmd = ["true"]
[sandbox]
engine = "local"
`
	os.WriteFile(filepath.Join(reefDir, "hive.toml"), []byte("[forge]\ntoken_env = \"T\"\nrepos = [\"o/reef-repo\"]\n"+common), 0o644)
	schoolCfg := filepath.Join(schoolDir, "hive.toml")
	os.WriteFile(schoolCfg, []byte("[forge]\ntoken_env = \"T\"\nrepos = [\"o/school-repo\"]\n"+common), 0o644)

	c, err := loadConfig(schoolCfg)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if r, ok := c.managedRepo("o/Reef-Repo"); !ok || r != "o/reef-repo" {
		t.Fatalf("sibling spoke repo not loaded: got %q %v (peer=%v)", r, ok, c.Forge.PeerRepos)
	}
	if _, ok := c.managedRepo("o/stranger"); ok {
		t.Fatal("unmanaged repo matched")
	}
}

func TestAgentMaxParallelConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hive.toml")
	config := `[forge]
repos = ["o/r"]
token_env = "TOKEN"

[roles]
worker = ["pilot"]

[agents.pilot]
backend = "process"
cmd = ["jcode-run", "--provider", "claude"]
max_parallel = 2

[sandbox]
engine = "local"
`
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := loadConfig(path)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if c.Agents["pilot"] == nil {
		t.Fatal("configured pilot agent was not loaded")
	}
	if got := c.Agents["pilot"].MaxParallel; got != 2 {
		t.Fatalf("agent max_parallel = %d, want 2", got)
	}

	config = strings.Replace(config, "max_parallel = 2", "max_parallel = -1", 1)
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig(path); err == nil || !strings.Contains(err.Error(), "max_parallel") {
		t.Fatalf("negative agents.pilot.max_parallel error = %v, want validation error", err)
	}
}

func TestAgentMaxParallelLimitsConcurrentRuns(t *testing.T) {
	r := &Roles{}
	a := &Agent{Name: "pilot", MaxParallel: 1}
	releaseFirst, err := r.acquireAgentSlot(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}

	acquired := make(chan struct{})
	go func() {
		release, err := r.acquireAgentSlot(context.Background(), a)
		if err == nil {
			defer release()
			close(acquired)
		}
	}()
	select {
	case <-acquired:
		t.Fatal("second run acquired the slot while the first run held it")
	case <-time.After(25 * time.Millisecond):
	}
	releaseFirst()
	select {
	case <-acquired:
	case <-time.After(time.Second):
		t.Fatal("second run did not acquire the slot after release")
	}
}

func TestAgentMaxParallelZeroIsUnlimited(t *testing.T) {
	r := &Roles{}
	a := &Agent{Name: "pilot"}
	releaseFirst, err := r.acquireAgentSlot(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseFirst()
	releaseSecond, err := r.acquireAgentSlot(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	releaseSecond()
}

func TestAgentMaxParallelTryAcquireSkipsBusyAgent(t *testing.T) {
	r := &Roles{}
	busy := &Agent{Name: "busy", MaxParallel: 1}
	releaseBusy, ok := r.tryAcquireAgentSlot(busy)
	if !ok {
		t.Fatal("first run did not acquire the slot")
	}
	defer releaseBusy()

	if _, ok := r.tryAcquireAgentSlot(busy); ok {
		t.Fatal("second run acquired a full agent slot")
	}
	releaseFree, ok := r.tryAcquireAgentSlot(&Agent{Name: "free", MaxParallel: 1})
	if !ok {
		t.Fatal("busy agent prevented acquiring another agent's slot")
	}
	releaseFree()
}

// Eight reviews waited for the one kiro seat, each holding a governor slot,
// while other reviewers were free (2026-12-23).
func TestAgentOrderPutsFullAgentsLast(t *testing.T) {
	r := newRig(t, "auto-merge")
	seat := &Agent{Name: "seat", MaxParallel: 1}
	r.a.cfg.Agents = map[string]*Agent{"seat": seat, "luna": {Name: "luna"}, "sonnet": {Name: "sonnet"}}
	r.a.cfg.Roles.InOrder = []string{"reviewer"}
	ro := r.a.roles
	ro.used = map[string]time.Time{"luna": time.Now(), "sonnet": time.Now().Add(-time.Minute)}
	names := []string{"seat", "luna", "sonnet"}
	if got := strings.Join(ro.order("reviewer", names), ","); got != "seat,luna,sonnet" {
		t.Errorf("free seat: %q, want the listed order", got)
	}
	release, ok := ro.tryAcquireAgentSlot(seat)
	if !ok {
		t.Fatal("the seat is not free")
	}
	if got := strings.Join(ro.order("reviewer", names), ","); got != "luna,sonnet,seat" {
		t.Errorf("full seat, in order: %q, want luna,sonnet,seat", got)
	}
	if got := strings.Join(ro.order("decider", names), ","); got != "sonnet,luna,seat" {
		t.Errorf("full seat, least recently used first: %q, want sonnet,luna,seat", got)
	}
	if got := strings.Join(ro.order("reviewer", names[:1]), ","); got != "seat" {
		t.Errorf("only the full seat: %q, want it kept, to wait for", got)
	}
	release()
	if got := strings.Join(ro.order("reviewer", names), ","); got != "seat,luna,sonnet" {
		t.Errorf("released seat: %q, want the listed order", got)
	}
}

// The author reviews its own PR only when every other reviewer failed.
func TestAuthorReviewsLast(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t) // the worker opens the PR
	b := r.bead(t, 7)
	r.fk.syncHeads(t, r.remote, "success")
	fake := r.a.cfg.Agents["fake"]
	broken := func(n string) *Agent {
		a := *fake
		a.Name, a.Cmd = n, []string{"false"}
		return &a
	}
	r.a.cfg.Agents["r1"], r.a.cfg.Agents["r2"] = broken("r1"), broken("r2")
	r.a.cfg.Roles.Reviewer = []string{b.AuthorAgent, "r1", "r2"}
	r.a.cfg.Roles.InOrder = []string{"reviewer"}
	r.tick(t)
	rows, err := r.a.store.db.Query("SELECT agent_cli FROM runs WHERE role = 'reviewer' ORDER BY started_at, rowid")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		got = append(got, n)
	}
	if want := "r1,r2," + b.AuthorAgent; strings.Join(got, ",") != want {
		t.Errorf("reviewers tried: %v, want %s", got, want)
	}
}

func TestReefConfigLeavesJcodePilotOff(t *testing.T) {
	c, err := loadConfig("deploy/hive.toml.reef")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if len(c.Agents) != 3 || c.Agents["claude"] == nil || c.Agents["opus"] == nil || c.Agents["copilot-luna"] == nil {
		t.Fatalf("reef agents changed: %v", c.Agents)
	}
	if c.Agents["claude"].MaxParallel != 0 || c.Agents["opus"].MaxParallel != 0 {
		t.Fatalf("reef existing agent caps changed: claude=%d opus=%d", c.Agents["claude"].MaxParallel, c.Agents["opus"].MaxParallel)
	}
	if strings.Join(c.Roles.Worker, ",") != "claude,copilot-luna" ||
		strings.Join(c.Roles.Reviewer, ",") != "claude,copilot-luna" ||
		strings.Join(c.Roles.Decider, ",") != "opus" {
		t.Fatalf("reef roles changed: worker=%v reviewer=%v decider=%v", c.Roles.Worker, c.Roles.Reviewer, c.Roles.Decider)
	}
}

// At MaxRetries tries, only the reviewer's own failure count parks the item:
// a restart, usage limit or merge-gate note in LastError must not.
func TestReviewParkOnlyOnRepeatedReviewFailures(t *testing.T) {
	for _, tc := range []struct {
		lastErr string
		parked  bool
	}{
		{"review failed (3): boom", true},
		{"review failed (2): boom", false},
		{"interrupted by a restart: context canceled", false},
		{"merges are paused", false},
		{"usage limit reached", false},
	} {
		r := newRig(t, "auto-merge")
		r.fk.issues[6] = &Issue{Number: 6, Title: "x", Labels: []Label{{"hive/actionable"}}}
		r.tick(t)
		r.fk.syncHeads(t, r.remote, "success")
		b := r.bead(t, 6)
		b.Retries, b.LastError, b.HeadSHA = 3, tc.lastErr, r.fk.onlyPR().Head.SHA
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
		r.clearBackoff(t)
		r.tick(t)
		got := r.bead(t, 6)
		if parked := got.Stage == StNeedsHuman; parked != tc.parked {
			t.Fatalf("%q: parked=%v want %v: %+v", tc.lastErr, parked, tc.parked, got)
		}
	}
}

// A worker that says it made no change (with a reason) is not followed by the
// fallback agents on the same checkout: the decider rules on the reason.
func TestNoChangeDoesNotBurnFallbackWorkers(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "PROMPT_LOG="+log))
	r.a.cfg.Agents["fake2"] = r.a.cfg.Agents["fake"]
	r.a.cfg.Roles.Worker = []string{"fake", "fake2"}
	r.fk.issues[7] = &Issue{Number: 7, Title: "Do the thing", Body: "A or B", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	p, _ := os.ReadFile(log)
	if n := strings.Count(string(p), "Do the thing"); n != 1 {
		t.Fatalf("worker prompts after one no-change round: %d, want 1", n)
	}
}

// A follow-up for a repo with issues turned off is filed in the source repo,
// saying where it belongs, and the ruling goes through. brussels#287's ruling
// failed every tick on tuna-os/athens's 410 on 2026-12-19.
func TestFollowUpForRepoWithIssuesOffIsFiledInSource(t *testing.T) {
	testFollowUpUnavailableTarget(t, func(f *fakeGH) { f.issuesOff = true })
}

func TestFollowUpForArchivedRepoIsFiledInSource(t *testing.T) {
	testFollowUpUnavailableTarget(t, func(f *fakeGH) { f.archived = true })
}

func testFollowUpUnavailableTarget(t *testing.T, set func(*fakeGH)) {
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1"))
	r.a.cfg.Forge.PeerRepos = []string{"o/other"}
	set(r.fk.addRepo("o/other"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Split work", Body: "needs o/other", Labels: []Label{{"hive/actionable"}}}
	r.tick(t) // worker: no change
	r.clearBackoff(t)
	r.a.cfg.Agents["fake"].Env["DECISION_JSON"] = `{"decision":"CLOSE_ISSUE","close_reason":"completed","rationale":"Rest belongs in o/other.","evidence":[{"kind":"file","ref":"README.md:1","claim":"the file"}],"follow_ups":[{"repo":"o/other","title":"Part A","body":"Do A","actionable":true}]}`
	r.tick(t)
	if b := r.bead(t, 7); b.Stage != StClosed {
		t.Fatalf("the ruling did not go through: %+v", b)
	}
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	var got *Issue
	for _, is := range r.fk.issues {
		if is.Title == "Part A" {
			got = is
		}
	}
	if got == nil || !strings.Contains(got.Body, "This belongs in o/other") {
		t.Fatalf("follow-up not filed in the source repo with its real home: %+v", got)
	}
}

// A bead parked because the base is already merged in must not get a fresh
// round budget from a decider MERGE ruling that GitHub still refuses as
// conflicting: it goes to a person (hive-lite#34, decider path).
func TestDeciderMergeAlreadyMergedConflictEscalates(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success")
	pr := r.fk.onlyPR()
	r.fk.conflict = true
	b := r.bead(t, 7)
	b.LastError = errBaseMerged + " (3 rounds at abc)" // as park leaves it
	if err := r.a.gov.applyDecision(context.Background(), b, nil, &pr.PRState, &Decision{Decision: "MERGE", Rationale: "x", Agent: "fake"}); err != nil {
		t.Fatal(err)
	}
	if b.Stage != StNeedsHuman || !strings.Contains(b.LastError, "already merged in") {
		t.Fatalf("not escalated: %+v", b)
	}
}

// With the decider on, the merge gate hands a base-merged conflict loop to the
// decider instead of paging a person (hive-lite#34).
func TestMergeGateAlreadyMergedConflictParksForDecider(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	pr := approvedPR(t, r)
	r.pushToMain(t, "README.md", "a line someone else landed")
	oldHead := pr.Head.SHA
	r.fk.conflict = true
	for i := 0; i < 4 && strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)) == oldHead; i++ {
		r.tick(t)
	}
	r.fk.syncHeads(t, r.remote, "success")
	for i := 0; i < 3*r.a.cfg.Governor.MaxRetries+8; i++ {
		r.clearBackoff(t)
		r.tick(t)
		if b := r.bead(t, 7); b.Stage == StNeedsHuman || b.Escalated {
			if b.Escalated {
				t.Fatalf("paged a person with the decider on: %+v", b)
			}
			if !strings.Contains(b.LastError+b.DecideWhy, "already merged in") {
				t.Fatalf("reason missing: %+v", b)
			}
			return
		}
	}
	t.Fatalf("never parked: %+v", r.bead(t, 7))
}

// A MERGE ruling that returns early (CI pending) must not give a base-merged
// bead a fresh round budget.
func TestDeciderMergePendingKeepsBaseMergedRounds(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "pending")
	pr := r.fk.onlyPR()
	b := r.bead(t, 7)
	b.LastError, b.Retries = errBaseMerged+" (3 rounds at abc)", r.a.cfg.Governor.MaxRetries
	if err := r.a.gov.applyDecision(context.Background(), b, nil, &pr.PRState, &Decision{Decision: "MERGE", Rationale: "x", Agent: "fake"}); err != nil {
		t.Fatal(err)
	}
	if b.Retries != r.a.cfg.Governor.MaxRetries || !strings.HasPrefix(b.LastError, errBaseMerged) {
		t.Fatalf("round budget reset: %+v", b)
	}
}

// With the decider on, a merged PR whose issue is still open goes to the
// decider before any worker starts on the already-merged repo.
func TestMergedOpenIssueGoesToDeciderFirst(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", "WORKER_PARTIAL=1"))
	defer func(g time.Duration) { nextPartGrace = g }(nextPartGrace)
	nextPartGrace = 0
	approvedPR(t, r)
	for i := 0; i < 4 && r.bead(t, 7).Stage != StMerged; i++ {
		r.tick(t)
	}
	if b := r.bead(t, 7); b.Stage != StMerged {
		t.Fatalf("not merged: %+v", b)
	}
	for i := 0; i < 2; i++ {
		r.tick(t)
		r.clearBackoff(t)
	}
	b := r.bead(t, 7)
	if strings.HasPrefix(b.LastError, nextPartMark) || b.PR != 0 && b.Stage == StActionable && b.Decisions == 0 {
		t.Fatalf("a worker was dispatched before the decider ruled: %+v", b)
	}
	if b.Decisions == 0 && b.DecideWhy == "" && !strings.Contains(b.LastError, "merged and the issue is still open") {
		t.Fatalf("the decider was not asked: %+v", b)
	}
}

// Whatever the bead carries into a merged-open state (an earlier DIRECT
// ruling, or an exhausted ruling budget), it goes to the decider or a person,
// never to a blind next-part worker.
func TestMergedOpenIssueNeverBlindlyDispatchesWorker(t *testing.T) {
	for _, name := range []string{"after-direct", "budget-exhausted"} {
		t.Run(name, func(t *testing.T) {
			r := withDecider(newRig(t, "auto-merge", "WORKER_PARTIAL=1"))
			defer func(g time.Duration) { nextPartGrace = g }(nextPartGrace)
			nextPartGrace = 0
			approvedPR(t, r)
			for i := 0; i < 4 && r.bead(t, 7).Stage != StMerged; i++ {
				r.tick(t)
			}
			b := r.bead(t, 7)
			if b.Stage != StMerged {
				t.Fatalf("not merged: %+v", b)
			}
			if name == "after-direct" {
				b.Direction = "do the rest"
			} else {
				b.Decisions = r.a.cfg.Governor.MaxDecisions
				b.MergedOpenRounds = maxMergedOpenRounds // fresh budgets already used up
			}
			r.a.store.Save(b)
			for i := 0; i < 2; i++ {
				r.tick(t)
				r.clearBackoff(t)
			}
			b = r.bead(t, 7)
			if strings.HasPrefix(b.LastError, nextPartMark) {
				t.Fatalf("a worker was dispatched blindly: %+v", b)
			}
			if name == "budget-exhausted" && (b.Stage != StNeedsHuman || !b.Escalated || b.Decisions != r.a.cfg.Governor.MaxDecisions) {
				t.Fatalf("not escalated with the budget kept: %+v", b)
			}
			if name == "after-direct" && (b.PR != 0 || b.Stage == StPROpen || (b.Decisions == 0 && b.DecideWhy == "")) {
				t.Fatalf("a worker opened a PR or the decider was not asked: %+v", b)
			}
		})
	}
}

// A decider MERGE on a PR touching a guarded path is the owner's call: one
// ruling parks it for them, instead of the same refused MERGE until
// MaxDecisions runs out.
func TestDeciderMergeOnGuardedPathEscalatesAtOnce(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", `DECISION_JSON={"decision":"MERGE","rationale":"Sound change.","evidence":[{"kind":"file","ref":"README.md:1","claim":"the readme the issue is about"}]}`))
	r.a.cfg.Governor.GuardedPathsOwnerOnly = []string{"o/r:README.md"}
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "")
	pr := r.fk.onlyPR()
	b := r.bead(t, 7)
	err := r.a.gov.applyDecision(context.Background(), b, nil, &pr.PRState, &Decision{Decision: "MERGE", Rationale: "x", Agent: "fake"})
	if err == nil || pr.Merged || !errors.Is(err, errGuarded) {
		t.Fatalf("want a guarded refusal, got %v (merged %v)", err, pr.Merged)
	}
	// through dispatch: the first refusal parks it for good
	b.Stage, b.DecideWhy, b.Decisions = StNeedsHuman, "needs a ruling", 0
	r.a.store.Save(b)
	pr.CreatedAt = time.Now().Add(-time.Hour)
	r.tick(t)
	b = r.bead(t, 7)
	if pr.Merged || b.Stage != StNeedsHuman || b.DecideWhy != "" || b.Decisions > 1 {
		t.Fatalf("not escalated at once: %+v", b)
	}
	ownerQueued(t, r, 7) // the owner's merge, not an operator's (hive-lite#85)
}

func TestDeciderToldRunCap(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", "PROMPT_LOG="+log))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "matrix")
	pr := r.fk.onlyPR()
	prompt := func(used int) string {
		os.Remove(log)
		b := r.bead(t, 7)
		b.RunsUsed = used
		// The ruling (or its refusal) does not matter here: only the prompt does.
		_, _ = r.a.roles.Decide(context.Background(), b, r.fk.issues[7], &pr.PRState)
		raw, _ := os.ReadFile(log)
		for _, p := range strings.Split(string(raw), "=====") {
			if strings.Contains(p, "You decide on behalf of the maintainer") {
				return p
			}
		}
		t.Fatalf("no decider prompt at RunsUsed=%d", used)
		return ""
	}
	if p := prompt(1); !strings.Contains(p, "RUNs used: 1 of 2") || strings.Contains(p, "No RUNs remain") {
		t.Fatalf("open prompt:\n%s", p)
	}
	if p := prompt(maxRuns); !strings.Contains(p, "RUNs used: 2 of 2") || !strings.Contains(p, "No RUNs remain") {
		t.Fatalf("spent prompt:\n%s", p)
	}
	if !strings.Contains(deciderRules, "At most 2 RUNs that fail") || !strings.Contains(deciderRules, "6 RUNs total") {
		t.Fatal("deciderRules omits the RUN cap")
	}
}

func TestRejectedNoteMergeRefused(t *testing.T) {
	n := rejectedNote("decider: MERGE refused: workflow safety check: .github/workflows/upstream-sync.yml grants new write permission: actions")
	if !strings.Contains(n, "MERGE that hive-lite refused") || !strings.Contains(n, "grants new write permission: actions") {
		t.Fatalf("note = %q", n)
	}
}

// CI that tests a PR merged into its base fails every check on a conflicting
// PR. The PR gets a conflict round, not a CI fix round: tunaOS#5872 had three
// CI fix rounds (one hit the 30 min timeout) on 2026-12-19.
func TestConflictedPRWithFailedChecksGetsConflictRound(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.required = []string{"Lint"}
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "failure") // every check failed: "does not merge cleanly"
	pr := r.fk.onlyPR()
	oldHead := pr.Head.SHA
	mainTip := r.pushToMain(t, "README.md", "a line someone else landed")
	r.fk.conflict = true
	for i := 0; i < 4 && strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)) == oldHead; i++ {
		r.tick(t)
	}
	if ps := parents(t, r.remote, pr.Head.Ref); len(ps) != 2 || ps[1] != mainTip {
		t.Fatalf("want the base merged in, got parents %v; bead %+v", ps, r.bead(t, 7))
	}
}

// Rulings used before the merge do not count against the merged-and-open
// question: it gets a fresh budget and reaches the decider, not a person.
func TestMergedOpenGetsFreshRulingBudget(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", "WORKER_PARTIAL=1"))
	defer func(g time.Duration) { nextPartGrace = g }(nextPartGrace)
	nextPartGrace = 0
	approvedPR(t, r)
	for i := 0; i < 4 && r.bead(t, 7).Stage != StMerged; i++ {
		r.tick(t)
	}
	b := r.bead(t, 7)
	if b.Stage != StMerged {
		t.Fatalf("not merged: %+v", b)
	}
	b.Decisions = r.a.cfg.Governor.MaxDecisions
	r.a.store.Save(b)
	for i := 0; i < 2; i++ {
		r.tick(t)
		r.clearBackoff(t)
	}
	b = r.bead(t, 7)
	if b.Escalated || b.Stage == StNeedsHuman || strings.Contains(b.LastError, "rulings by the decider") {
		t.Fatalf("escalated without asking the decider: %+v", b)
	}
	if b.MergedOpenRounds != 1 {
		t.Fatalf("budget not granted once: %+v", b)
	}
}

// merge, still open, rule cannot repeat forever: after maxMergedOpenRounds
// fresh budgets, a spent budget goes to a person.
func TestMergedOpenFreshBudgetIsBounded(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", "WORKER_PARTIAL=1"))
	defer func(g time.Duration) { nextPartGrace = g }(nextPartGrace)
	nextPartGrace = 0
	approvedPR(t, r)
	for i := 0; i < 4 && r.bead(t, 7).Stage != StMerged; i++ {
		r.tick(t)
	}
	b := r.bead(t, 7)
	if b.Stage != StMerged {
		t.Fatalf("not merged: %+v", b)
	}
	b.Decisions = r.a.cfg.Governor.MaxDecisions
	b.MergedOpenRounds = maxMergedOpenRounds
	b.RunsUsed, b.RunsTotal = maxRuns, 4
	r.a.store.Save(b)
	for i := 0; i < 2; i++ {
		r.tick(t)
		r.clearBackoff(t)
	}
	b = r.bead(t, 7)
	if b.Stage != StNeedsHuman || !b.Escalated || b.MergedOpenRounds != maxMergedOpenRounds ||
		b.RunsUsed != 0 || b.RunsTotal != 4 {
		t.Fatalf("loop not bounded: %+v", b)
	}
}

// Removing the needs-human label also resets the phase count: a multi-part
// issue a person sent on must not escalate at every later merge
// (tuna-desktop#1548 and #596, 2026-12-22).
func TestRetrySignalResetsMergedOpenRounds(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	b := r.bead(t, 7)
	b.Stage, b.Escalated, b.MergedOpenRounds = StNeedsHuman, true, maxMergedOpenRounds
	b.Decisions = r.a.cfg.Governor.MaxDecisions
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.tick(t)
	if b = r.bead(t, 7); b.Escalated || b.MergedOpenRounds != 0 {
		t.Fatalf("the retry signal left the phase count: %+v", b)
	}
}

// The commit list in a prompt is bounded like the diff: tuna-os/hive#183's
// decider prompt listed every commit between main and the PR's base (v4) and
// reached 1,090,033 bytes, over the 1 MiB bound (2026-12-19).
func TestCommitLogIsBounded(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 20000; i++ {
		fmt.Fprintf(&b, "%07x a commit subject long enough to matter in a prompt, number %d\n", i, i)
	}
	got := commitLog(b.String())
	if len(got) > commitLogBytes+100 {
		t.Fatalf("commit list is %d bytes, want at most about %d", len(got), commitLogBytes)
	}
	if !strings.HasPrefix(got, "0000000 ") || !strings.Contains(got, "older commits not shown") {
		t.Fatalf("want the newest commits and a note of what was left out:\n%s", got[len(got)-200:])
	}
	if small := "abc1234 one commit\n"; commitLog(small) != small {
		t.Fatal("a short list changed")
	}
}

// tuna-os/hive#395 targets v4, not the default branch: the decider's diff and
// commit list must cover only the PR's own commits.
func TestDeciderDiffsAgainstThePRsBase(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", "PROMPT_LOG="+log))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	pr := r.fk.onlyPR()
	// v4 is the PR's current head; the PR then gains one commit of its own
	dir := filepath.Join(t.TempDir(), "other")
	sh(t, filepath.Dir(dir), "git", "clone", "-q", "-b", pr.Head.Ref, r.remote, dir)
	sh(t, dir, "git", "push", "-q", "origin", "HEAD:refs/heads/v4")
	if err := os.WriteFile(filepath.Join(dir, "own.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sh(t, dir, "git", "add", ".")
	sh(t, dir, "git", "-c", "user.name=h", "-c", "user.email=h@h", "commit", "-qm", "the-prs-own-commit")
	sh(t, dir, "git", "push", "-q", "origin", "HEAD:refs/heads/"+pr.Head.Ref)
	pr.Base.Ref = "v4"
	if _, err := r.a.roles.Decide(context.Background(), r.bead(t, 7), r.fk.issues[7], &pr.PRState); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(log)
	var dec string
	for _, p := range strings.Split(string(b), "=====") {
		if strings.Contains(p, "You decide on behalf of the maintainer") {
			dec = p
		}
	}
	if !strings.Contains(dec, "the-prs-own-commit") || !strings.Contains(dec, "own.txt") || !strings.Contains(dec, "## Diff (v4...HEAD)") {
		t.Fatalf("decider prompt lacks the PR's own change against its base:\n%s", dec)
	}
	commits := dec[strings.Index(dec, "## Commits"):strings.Index(dec, "## Diff")]
	if n := strings.Count(commits, "\n") - 4; n != 1 { // heading, two fences, blank
		t.Fatalf("commit list covers %d commits, want only the PR's own:\n%s", n, commits)
	}
}

// A base that keeps moving makes every merge attempt conflict again. The merge
// gate zeroes Retries for an approved PR, so only a separate conflict-round
// counter bounds the loop (hive-lite#87).
func TestConflictRoundsAcrossMergeGateResetsAreBounded(t *testing.T) {
	r := newRig(t, "auto-merge")
	pr := approvedPR(t, r)
	max := r.a.cfg.Governor.MaxRetries
	r.fk.conflict = true
	for i := 0; i < max+3; i++ {
		head := strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref))
		r.pushToMain(t, "README.md", fmt.Sprintf("base moved again %d", i))
		for j := 0; j < 6 && strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)) == head; j++ {
			r.clearBackoff(t)
			r.tick(t) // merge gate: conflict -> conflict round pushes a new head
			if b := r.bead(t, 7); b.Stage == StNeedsHuman || b.Escalated {
				if !strings.Contains(b.LastError+b.DecideWhy, fmt.Sprintf("%d conflict rounds", max)) {
					t.Fatalf("park reason lacks the round count: %+v", b)
				}
				parkedHead := strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref))
				if !strings.Contains(b.LastError+b.DecideWhy, "last head "+short(parkedHead)) {
					t.Fatalf("park reason lacks the last head SHA %s: %+v", short(parkedHead), b)
				}
				if b.ConflictRounds != max {
					t.Fatalf("conflict rounds = %d, want %d", b.ConflictRounds, max)
				}
				return
			}
		}
		r.fk.syncHeads(t, r.remote, "success")
		r.tick(t) // review of the new head
	}
	t.Fatalf("conflict rounds never parked: %+v", r.bead(t, 7))
}

// No ruling can clear the conflict-round cap: only a merge or a person does.
// So a PR at the cap goes straight to a person instead of spending every
// ruling on the same state first (hive-lite#277).
func TestConflictCapSkipsTheDecider(t *testing.T) {
	for name, ruling := range map[string]string{
		"MERGE":  `DECISION_JSON={"decision":"MERGE","rationale":"The change is sound.","evidence":[{"kind":"file","ref":"README.md","claim":"the file it changes"}]}`,
		"DIRECT": `DECISION_JSON={"decision":"DIRECT","rationale":"Keep going.","direction":"Finish the change.","evidence":[{"kind":"file","ref":"README.md","claim":"the file it changes"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			r := withDecider(newRig(t, "auto-merge", ruling))
			pr := approvedPR(t, r)
			max := r.a.cfg.Governor.MaxRetries
			remoteHead := func() string { return strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)) }
			r.fk.conflict = true
			for i := 0; i < max+8 && !r.bead(t, 7).Escalated; i++ {
				head := remoteHead()
				r.pushToMain(t, "README.md", fmt.Sprintf("base moved again %d", i))
				for j := 0; j < 6 && remoteHead() == head && !r.bead(t, 7).Escalated; j++ {
					r.clearBackoff(t)
					r.tick(t)
				}
				if !r.bead(t, 7).Escalated {
					r.fk.syncHeads(t, r.remote, "success")
					r.tick(t) // review of the new head
				}
			}
			check := func() {
				t.Helper()
				b := r.bead(t, 7)
				if n := roleRuns(t, r, "decider"); n != 0 || b.Decisions != 0 {
					t.Fatalf("%d decider runs and %d rulings at the conflict cap, want none: %+v", n, b.Decisions, b)
				}
				if b.Stage != StNeedsHuman || !b.Escalated || b.ConflictRounds != max || !r.a.cfg.parkedFor(r.fk.issues[7].Labels) {
					t.Fatalf("not with a person at the conflict cap (labels %v): %+v", r.fk.issues[7].Labels, b)
				}
				for _, want := range []string{fmt.Sprintf("%d conflict rounds", max), "last head " + short(remoteHead())} {
					if !strings.Contains(b.LastError, want) {
						t.Fatalf("reason lacks %q: %+v", want, b)
					}
				}
			}
			check()
			for i := 0; i < 3; i++ { // it stays with the person
				r.clearBackoff(t)
				r.tick(t)
			}
			check()

			// The label comes off: a fresh round budget, not a ruling.
			r.fk.mu.Lock()
			r.fk.issues[7].Labels = []Label{{"hive/actionable"}}
			r.fk.mu.Unlock()
			r.clearBackoff(t)
			r.tick(t)
			if b := r.bead(t, 7); b.Escalated || b.Stage == StNeedsHuman || b.ConflictRounds >= max || roleRuns(t, r, "decider") != 0 {
				t.Fatalf("removing the label did not start the PR again: %+v", b)
			}
		})
	}
}

// A worker that cannot resolve the conflict pushes nothing: the head stays
// approved and green, so the merge gate zeroes Retries and asks for the same
// round again. Failed rounds must count too (hive-lite#87).
func TestFailedConflictRoundsAreBounded(t *testing.T) {
	r := newRig(t, "auto-merge", "CONFLICT_UNRESOLVED=1")
	pr := approvedPR(t, r)
	max := r.a.cfg.Governor.MaxRetries
	r.fk.conflict = true
	head := strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref))
	r.pushToMain(t, "README.md", "a conflicting line on main")
	for i := 0; i < 2*max+4; i++ {
		r.clearBackoff(t)
		r.tick(t)
		b := r.bead(t, 7)
		if b.Stage != StNeedsHuman || !b.Escalated {
			continue
		}
		if b.ConflictRounds != max {
			t.Fatalf("conflict rounds = %d, want %d", b.ConflictRounds, max)
		}
		if now := strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)); now != head {
			t.Fatalf("a failed round moved the head from %s to %s", short(head), short(now))
		}
		for _, want := range []string{fmt.Sprintf("%d conflict rounds", max), "last head " + short(head)} {
			if !strings.Contains(b.LastError+b.DecideWhy, want) {
				t.Fatalf("park reason lacks %q: %+v", want, b)
			}
		}
		return
	}
	t.Fatalf("failed conflict rounds never parked: %+v", r.bead(t, 7))
}

// A conflict worker that changes nothing says why. The decider rules on that
// after the one round; the worker is not sent again at the same head
// (hive-lite#293: 21 dispatches for one PR in six hours).
func TestConflictNoChangeParksForDecider(t *testing.T) {
	const escalate = `DECISION_JSON={"decision":"ESCALATE","who":"operator","rationale":"A person must pick a side."}`
	for name, tc := range map[string]struct {
		approved bool
		script   string // what the conflict worker does before it reports
	}{
		"approved, merge left untouched":  {true, ""},
		"no checks, merge left untouched": {false, ""},
		"approved, merge aborted":         {true, "git merge --abort"},
	} {
		t.Run(name, func(t *testing.T) {
			plog := filepath.Join(t.TempDir(), "prompts")
			r := withDecider(newRig(t, "auto-merge", escalate, "PROMPT_LOG="+plog))
			var pr *fakePR
			if tc.approved {
				pr = approvedPR(t, r)
			} else {
				r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
				r.tick(t)
				pr = r.fk.onlyPR()
			}
			conflictWorker(t, r, tc.script, "I made no change: both sides rewrote the line, A or B?")
			head := strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref))
			r.pushToMain(t, "README.md", "a conflicting line on main")
			r.fk.conflict = true
			if !tc.approved {
				r.fk.syncHeads(t, r.remote, "")
			}
			before := roleRuns(t, r, "worker")
			for i := 0; i < 6 && r.bead(t, 7).ConflictRounds == 0; i++ {
				r.clearBackoff(t)
				r.tick(t)
			}
			if b := r.bead(t, 7); b.ConflictRounds != 1 || b.Retries != 0 || b.Decisions != 0 || !strings.Contains(b.LastError, "A or B?") {
				t.Fatalf("after the no-change conflict round: %+v", b)
			}
			for i := 0; i < 5; i++ {
				r.clearBackoff(t)
				r.tick(t)
			}
			b := r.bead(t, 7)
			if n := roleRuns(t, r, "worker") - before; n != 1 || b.ConflictRounds != 1 {
				t.Fatalf("%d conflict workers at one head, want 1: %+v", n, b)
			}
			if n := roleRuns(t, r, "decider"); n != 1 || b.Stage != StNeedsHuman {
				t.Fatalf("%d decider runs, want 1: %+v", n, b)
			}
			p, _ := os.ReadFile(plog)
			if !strings.Contains(string(p), "(last feedback: conflict)") || !strings.Contains(string(p), "A or B?") {
				t.Fatalf("the decider did not get the worker's reason:\n%s", p)
			}
			if now := strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)); now != head {
				t.Fatalf("the head moved from %s to %s", short(head), short(now))
			}
		})
	}
}

// A malformed report from a conflict round still gets its one corrective retry
// before anything else, and spends no ruling.
func TestMalformedConflictNoChangeGetsOneRetry(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	approvedPR(t, r)
	prompts := malformedWorker(t, r, "## Adds a thing", "## Adds a thing")
	r.pushToMain(t, "README.md", "a conflicting line on main")
	r.fk.conflict = true
	for i := 0; i < 8; i++ {
		r.clearBackoff(t)
		r.tick(t)
	}
	p := prompts()
	if len(p) != 2 || strings.Contains(p[0], "## Required correction") || !strings.Contains(p[1], "## Required correction") || !strings.Contains(p[1], "Resolve the merge conflicts") {
		t.Fatalf("%d conflict rounds, want the first and one corrective retry: %+v", len(p), r.bead(t, 7))
	}
	if b := r.bead(t, 7); !b.Escalated || b.Decisions != 0 || b.ConflictRounds != 2 || !strings.Contains(b.LastError, "after its one retry") {
		t.Fatalf("not escalated after the one retry: %+v", b)
	}
}

// The last conflict round of the budget goes to a person even when it changed
// nothing: no ruling clears the cap. The worker's reason goes along.
func TestConflictNoChangeAtTheCapSkipsTheDecider(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	approvedPR(t, r)
	conflictWorker(t, r, "", "I made no change: A or B?")
	r.pushToMain(t, "README.md", "a conflicting line on main")
	r.fk.conflict = true
	max := r.a.cfg.Governor.MaxRetries
	b := r.bead(t, 7)
	b.ConflictRounds = max - 1
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6; i++ {
		r.clearBackoff(t)
		r.tick(t)
	}
	b = r.bead(t, 7)
	if !b.Escalated || b.ConflictRounds != max || roleRuns(t, r, "decider") != 0 {
		t.Fatalf("not with a person at the conflict cap: %+v", b)
	}
	for _, want := range []string{fmt.Sprintf("%d conflict rounds", max), "A or B?"} {
		if !strings.Contains(b.LastError, want) {
			t.Fatalf("reason lacks %q: %+v", want, b)
		}
	}
}

// A worker that tried and left markers did change something: that is a failed
// round, which is retried, not a no-change report for the decider.
func TestPartlyResolvedConflictIsRetried(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	approvedPR(t, r)
	conflictWorker(t, r, "echo half >> README.md", "Kept both sides.")
	r.pushToMain(t, "README.md", "a conflicting line on main")
	r.fk.conflict = true
	for i := 0; i < 10 && !r.bead(t, 7).Escalated; i++ {
		r.clearBackoff(t)
		r.tick(t)
	}
	if b := r.bead(t, 7); !b.Escalated || b.ConflictRounds != r.a.cfg.Governor.MaxRetries || roleRuns(t, r, "decider") != 0 {
		t.Fatalf("failed rounds did not run to the cap: %+v", b)
	}
}

// conflictWorker replaces the worker by one that runs script and reports summary.
func conflictWorker(t *testing.T, r *rig, script, summary string) {
	t.Helper()
	w := *r.a.cfg.Agents["fake"]
	w.Name, w.Cmd = "conflict", []string{"sh", "-c", "cat >/dev/null\n" + script + "\necho '{\"summary\":\"" + summary + "\"}'"}
	r.a.cfg.Agents["conflict"] = &w
	r.a.cfg.Roles.Worker = []string{"conflict"}
}

// A conflict round is hive-lite's own upkeep for a moving base and has its own
// budget: on a PR nobody approved yet it must not use up a round that answers
// the reviewer (hive-lite#238). PR #192 was parked after two review rounds.
func TestConflictRoundsSpendNoFixRounds(t *testing.T) {
	r := newRig(t, "auto-merge", `VERDICT_JSON={"verdict":"REQUEST_CHANGES","summary":"still wrong"}`)
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	pr := r.fk.onlyPR()
	max := r.a.cfg.Governor.MaxRetries
	remoteHead := func() string { return strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)) }
	// round ticks until one round of the given kind pushed, then checks both budgets
	round := func(kind string, retries, conflicts int) {
		t.Helper()
		head := remoteHead()
		for i := 0; i < 6 && remoteHead() == head; i++ {
			r.clearBackoff(t)
			r.tick(t)
			if b := r.bead(t, 7); b.Stage == StNeedsHuman || b.Escalated {
				t.Fatalf("parked before %s round (want %d fix and %d conflict rounds): %+v", kind, retries, conflicts, b)
			}
		}
		if remoteHead() == head {
			t.Fatalf("no %s round pushed: %+v", kind, r.bead(t, 7))
		}
		if n := len(parents(t, r.remote, pr.Head.Ref)); (n == 2) != (kind == "conflict") {
			t.Fatalf("%s round pushed a commit with %d parents", kind, n)
		}
		if b := r.bead(t, 7); b.Retries != retries || b.ConflictRounds != conflicts {
			t.Fatalf("after a %s round: %d fix and %d conflict rounds counted, want %d and %d", kind, b.Retries, b.ConflictRounds, retries, conflicts)
		}
	}
	for i := 1; i <= max; i++ {
		r.fk.conflict = false
		r.fk.syncHeads(t, r.remote, "success")
		round("review", i, i-1)
		// main moves: GitHub calls the new head dirty and runs no checks on it
		r.pushToMain(t, "README.md", fmt.Sprintf("base moved again %d", i))
		r.fk.conflict = true
		r.fk.syncHeads(t, r.remote, "")
		round("conflict", i, i)
	}
	// the last fix is still reviewed; only then are the fix rounds used up
	r.fk.conflict = false
	r.fk.syncHeads(t, r.remote, "success")
	for i := 0; i < 4 && !r.bead(t, 7).Escalated; i++ {
		r.clearBackoff(t)
		r.tick(t)
	}
	b := r.bead(t, 7)
	if want := fmt.Sprintf("%d fix rounds did not converge (last feedback: review)", max); !b.Escalated || !strings.Contains(b.LastError, want) {
		t.Fatalf("not parked with %q: %+v", want, b)
	}
}

// Conflict rounds that ran and failed on a PR nobody approved spend no fix
// round either, and still run out (hive-lite#238).
func TestFailedConflictRoundsSpendNoFixRounds(t *testing.T) {
	r := newRig(t, "auto-merge", "CONFLICT_UNRESOLVED=1")
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	max := r.a.cfg.Governor.MaxRetries
	r.pushToMain(t, "README.md", "a conflicting line on main")
	r.fk.conflict = true
	r.fk.syncHeads(t, r.remote, "")
	for i := 1; i <= max; i++ {
		r.clearBackoff(t)
		r.tick(t)
		b := r.bead(t, 7)
		if b.Retries != 0 || b.ConflictRounds != i || b.Escalated {
			t.Fatalf("after failed conflict round %d: %+v", i, b)
		}
		// 1, 2, 4 … minutes, as for any failed round
		if wait := time.Until(time.Unix(b.BackoffUntil, 0)); wait > time.Minute<<(i-1) || wait < time.Minute<<(i-1)-30*time.Second {
			t.Fatalf("backoff after failed conflict round %d is %s", i, wait)
		}
	}
	r.clearBackoff(t)
	r.tick(t)
	if b := r.bead(t, 7); !b.Escalated || !strings.Contains(b.LastError, fmt.Sprintf("%d conflict rounds did not converge", max)) {
		t.Fatalf("not parked at the conflict cap: %+v", b)
	}
}

// A conflict round an outage stopped, or that found the base already merged in,
// is in Retries, not in ConflictRounds. Used-up fix rounds do not stop a
// conflict round, but Retries still bounds it (hive-lite#238).
func TestConflictRoundsStayBoundedByRetries(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.pushToMain(t, "README.md", "a line someone else landed")
	r.fk.conflict = true
	r.fk.syncHeads(t, r.remote, "")
	b := r.bead(t, 7)
	b.Retries = 2 * r.a.cfg.Governor.MaxRetries
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.clearBackoff(t)
	r.tick(t)
	if b := r.bead(t, 7); !b.Escalated || b.ConflictRounds != 0 {
		t.Fatalf("not parked: %+v", b)
	}
}

// overtaken runs one cycle of a PR that keeps up with a busy base: main moves,
// GitHub calls the PR dirty, a conflict round pushes a merge of main, and
// GitHub then reports that head with the given mergeable_state. It returns
// false when no round was pushed.
func overtaken(t *testing.T, r *rig, pr *fakePR, i int, state string) bool {
	t.Helper()
	remoteHead := func() string { return strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)) }
	head := remoteHead()
	tip := r.pushToMain(t, "README.md", fmt.Sprintf("base moved again %d", i))
	r.fk.conflict = true
	r.fk.syncHeads(t, r.remote, "") // a dirty PR gets no checks
	for j := 0; j < 6 && remoteHead() == head; j++ {
		r.clearBackoff(t)
		r.tick(t)
		if r.bead(t, 7).Escalated {
			break
		}
	}
	if remoteHead() == head {
		return false
	}
	if ps := parents(t, r.remote, pr.Head.Ref); len(ps) != 2 || ps[1] != tip {
		t.Fatalf("conflict round %d did not merge main's tip %s: parents %v", i, short(tip), ps)
	}
	r.fk.conflict = false
	pr.MergeableState = state
	r.fk.syncHeads(t, r.remote, "") // CI has not reported yet
	r.clearBackoff(t)
	r.tick(t)
	return true
}

// A conflict round that made the PR mergeable did its job. When main then moves
// on and conflicts again, that is not a round that failed to converge, so it
// does not count toward the cap (hive-lite#313).
func TestOvertakenConflictRoundsDoNotReachTheCap(t *testing.T) {
	r := newRig(t, "auto-merge")
	pr := approvedPR(t, r)
	for i := 1; i <= r.a.cfg.Governor.MaxRetries+1; i++ {
		if !overtaken(t, r, pr, i, "clean") {
			t.Fatalf("conflict round %d was not dispatched: %+v", i, r.bead(t, 7))
		}
	}
	if b := r.bead(t, 7); b.Escalated || b.ConflictRounds != 0 || b.ConflictTotal != r.a.cfg.Governor.MaxRetries+1 {
		t.Fatalf("after the overtaken conflict rounds: %+v", b)
	}
}

// Rounds that main keeps overtaking still end: their total, which only a merge
// or a person resets, has a hard limit. The label coming off starts it afresh.
func TestOvertakenConflictRoundsHaveAHardLimit(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	pr := approvedPR(t, r)
	limit := conflictTotalFactor * r.a.cfg.Governor.MaxRetries
	for i := 1; i <= limit; i++ {
		if !overtaken(t, r, pr, i, "blocked") {
			t.Fatalf("conflict round %d of %d was not dispatched: %+v", i, limit, r.bead(t, 7))
		}
	}
	if overtaken(t, r, pr, limit+1, "blocked") {
		t.Fatalf("a conflict round ran past the hard limit of %d: %+v", limit, r.bead(t, 7))
	}
	b := r.bead(t, 7)
	if b.Stage != StNeedsHuman || !b.Escalated || roleRuns(t, r, "decider") != 0 || !strings.Contains(b.LastError, fmt.Sprintf("%d %s", limit, parkConflictCap)) {
		t.Fatalf("not with a person at the hard limit: %+v", b)
	}

	r.fk.mu.Lock()
	r.fk.issues[7].Labels = []Label{{"hive/actionable"}}
	r.fk.mu.Unlock()
	if !overtaken(t, r, pr, limit+2, "clean") {
		t.Fatalf("removing the label did not start the PR again: %+v", r.bead(t, 7))
	}
	if b := r.bead(t, 7); b.ConflictTotal != 1 || roleRuns(t, r, "decider") != 0 {
		t.Fatalf("no fresh budget after the label came off: %+v", b)
	}
}

// Only GitHub's word that a head merges forgives a round, and only the rounds
// that pushed: one that ran and failed resolved nothing.
func TestOnlyAMergeableHeadForgivesPushedConflictRounds(t *testing.T) {
	for state, want := range map[string]int{
		"clean": 1, "unstable": 1, "has_hooks": 1, "behind": 1, "blocked": 1,
		"": 2, "unknown": 2, "dirty": 2, "draft": 2,
	} {
		t.Run("state "+state, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			pr := approvedPR(t, r)
			b := r.bead(t, 7)
			b.countConflict(false) // a failed round came first
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
			if !overtaken(t, r, pr, 1, state) {
				t.Fatalf("no conflict round: %+v", r.bead(t, 7))
			}
			total := 2
			if state == "dirty" {
				total++ // one more round ran, and found the base already merged in
			}
			if b := r.bead(t, 7); b.ConflictRounds != want || b.ConflictTotal != total {
				t.Fatalf("%d rounds count of %d, want %d of %d: %+v", b.ConflictRounds, b.ConflictTotal, want, total, b)
			}
		})
	}
}

// A base that conflicts again after every pushed round: some rounds are
// forgiven by a mergeable head, and an operator's item that nobody answers gets
// its ConflictRounds back. Neither may run a round past the hard limit, log a
// round that is not dispatched, or go on once the PR is parked at that limit
// (hive-lite#328).
func TestConflictRoundsAreBoundedAcrossOperatorRetries(t *testing.T) {
	var buf syncBuf
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	r := withDecider(newRig(t, "auto-merge", `DECISION_JSON={"decision":"MERGE","rationale":"The change is sound.","evidence":[{"kind":"file","ref":"README.md","claim":"the file it changes"}]}`))
	pr := approvedPR(t, r)
	limit := conflictTotalFactor * r.a.cfg.Governor.MaxRetries
	pushed, retries := 0, 0
	unanswered := func() { // the longest wait for an operator is over
		t.Helper()
		at := time.Now().Add(-operatorRetryMax - time.Hour).Unix()
		for _, q := range []string{`UPDATE beads SET stage_since = ?`, `UPDATE comment_marks SET at = ? WHERE marker = '` + operatorRetryMark + `'`} {
			if _, err := r.a.store.db.Exec(q, at); err != nil {
				t.Fatal(err)
			}
		}
		r.clearBackoff(t)
		r.tick(t)
	}
	for i := 0; i < 3*limit && r.bead(t, 7).ConflictTotal < limit; i++ {
		state := "" // GitHub has not said whether the new head merges
		if i%4 == 0 {
			state = "clean"
		}
		if overtaken(t, r, pr, i, state) {
			pushed++
		} else if r.bead(t, 7).Escalated {
			retries++
			unanswered()
		} else {
			t.Fatalf("no round and not parked: %+v", r.bead(t, 7))
		}
	}
	if pushed != limit || retries == 0 {
		t.Fatalf("%d rounds pushed and %d operator retries, want %d and some: %+v", pushed, retries, limit, r.bead(t, 7))
	}
	if overtaken(t, r, pr, 3*limit, "clean") {
		t.Fatalf("a round ran past the hard limit: %+v", r.bead(t, 7))
	}
	parked := func() {
		t.Helper()
		if b := r.bead(t, 7); b.Stage != StNeedsHuman || !b.Escalated || b.ConflictTotal != limit || !strings.Contains(b.LastError, fmt.Sprintf("%d %s", limit, parkConflictCap)) {
			t.Fatalf("not parked at the hard limit: %+v", b)
		}
	}
	parked()
	rulings, said := roleRuns(t, r, "decider"), comments(r, 7)
	for range 3 {
		unanswered()
		r.clearBackoff(t)
		r.tick(t)
	}
	parked()
	if n := roleRuns(t, r, "decider"); n != rulings || comments(r, 7) != said {
		t.Fatalf("%d more rulings at the hard limit, or a new comment:\n%s", n-rulings, comments(r, 7))
	}
	out := buf.String()
	// Each round pushed a new head, so as many dispatches as pushes means that
	// no head got two.
	if n := strings.Count(out, "dispatch fix conflict"); n != pushed {
		t.Fatalf("%d conflict dispatches for %d pushed heads:\n%s", n, pushed, out)
	}
	if n := strings.Count(out, ": conflict round"); n != pushed {
		t.Fatalf("%d conflict round lines for %d dispatches:\n%s", n, pushed, out)
	}
}

// Every way into a conflict round stops at the hard limit before it logs, marks
// or dispatches one, and leaves the PR with a person (hive-lite#328).
func TestEveryConflictEntryPointChecksTheCap(t *testing.T) {
	for name, enter := range map[string]func(t *testing.T, r *rig, pr *fakePR){
		"merge gate": func(t *testing.T, r *rig, pr *fakePR) { r.tick(t) },
		"decider MERGE": func(t *testing.T, r *rig, pr *fakePR) {
			b := r.bead(t, 7)
			if err := r.a.gov.applyDecision(context.Background(), b, nil, &pr.PRState, &Decision{Decision: "MERGE", Rationale: "x", Agent: "fake"}); err != nil {
				t.Fatal(err)
			}
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
		},
		"no checks":   func(t *testing.T, r *rig, pr *fakePR) { delete(r.fk.checks, pr.Head.SHA); r.tick(t) },
		"checks fail": func(t *testing.T, r *rig, pr *fakePR) { r.fk.syncHeads(t, r.remote, "build-red"); r.tick(t) },
		"stale update": func(t *testing.T, r *rig, pr *fakePR) {
			r.fk.conflict, r.fk.behind, r.fk.updateRefuse = false, 1, true
			r.fk.syncHeads(t, r.remote, "build-red")
			r.tick(t)
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := withDecider(newRig(t, "auto-merge"))
			pr := approvedPR(t, r)
			b := r.bead(t, 7)
			b.ConflictTotal = conflictTotalFactor * r.a.cfg.Governor.MaxRetries
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
			r.pushToMain(t, "README.md", "a line from main")
			r.fk.conflict = true
			var buf syncBuf
			log.SetOutput(&buf)
			t.Cleanup(func() { log.SetOutput(os.Stderr) })
			runs := roleRuns(t, r, "worker")
			enter(t, r, pr)
			if b := r.bead(t, 7); b.Stage != StNeedsHuman || !b.Escalated || !strings.Contains(b.LastError, parkConflictCap) {
				t.Fatalf("not with a person: %+v", b)
			}
			if out := buf.String(); strings.Contains(out, ": conflict round") || roleRuns(t, r, "worker") != runs {
				t.Fatalf("a round past the cap was logged or run:\n%s", out)
			}
		})
	}
}

// A round that finds the base already merged in is a dispatch too: it counts in
// the hard limit, not toward the cap on rounds that failed (hive-lite#328).
func TestAlreadyMergedConflictRoundCountsInTheTotal(t *testing.T) {
	r := newRig(t, "auto-merge")
	approvedPR(t, r)
	r.fk.conflict = true // main has not moved: there is nothing to merge
	for i := 0; i < 4 && !strings.HasPrefix(r.bead(t, 7).LastError, errBaseMerged); i++ {
		r.tick(t)
	}
	if b := r.bead(t, 7); !strings.HasPrefix(b.LastError, errBaseMerged) || b.ConflictTotal != 1 || b.ConflictRounds != 0 {
		t.Fatalf("want one round in the total only: %+v", b)
	}
}

func TestTrimCleanupDropsPostJobLines(t *testing.T) {
	ts := "2026-01-01T00:00:00.0000000Z "
	in := ts + "build\n" + ts + "::error::emerge failed\n" + ts + "Post job cleanup.\n" + ts + "[command]/usr/bin/git version\n" + ts + "Cleaning up orphan processes\n"
	got := trimCleanup(in)
	if got != ts+"build\n"+ts+"::error::emerge failed" {
		t.Fatalf("got %q", got)
	}
	if trimCleanup("a\nb") != "a\nb" {
		t.Fatal("log without cleanup must be unchanged")
	}
}

func TestTrimCleanupKeepsEarlierMentions(t *testing.T) {
	in := "test output: Post job cleanup is mentioned here\n::error::real failure\n2026-01-01T00:00:00.0000000Z Post job cleanup.\nz"
	if got := trimCleanup(in); got != "test output: Post job cleanup is mentioned here\n::error::real failure" {
		t.Fatalf("got %q", got)
	}
}

func TestTrimCleanupKeepsEarlierExactMatch(t *testing.T) {
	in := "build output\nPost job cleanup.\n##[error]real failure\n2026-01-01T00:00:00.0000000Z Post job cleanup.\ncleanup"
	if got := trimCleanup(in); got != "build output\nPost job cleanup.\n##[error]real failure" {
		t.Fatalf("got %q", got)
	}
}

// The runner may fold a cleanup section in a log group, or head it with the
// post step's name.
func TestTrimCleanupHeaderForms(t *testing.T) {
	ts := "2026-01-01T00:00:00.0000000Z "
	cause := ts + "build\n" + ts + "##[error]Process completed with exit code 1."
	for _, h := range []string{
		"Post job cleanup.",
		"##[group]Post job cleanup.",
		"Post Run actions/checkout@v4",
		"##[group]Post Run actions/checkout@v4",
		"##[group]Post Run ./.github/actions/setup",
	} {
		if got := trimCleanup(cause + "\n" + ts + h + "\n" + ts + "[command]/usr/bin/git version\n"); got != cause {
			t.Errorf("header %q: got %q", h, got)
		}
	}
	for _, l := range []string{
		"Post Run summary: 3 failed",
		"Post Run hooks failed in a/b",
		"see Post Run actions/checkout@v4",
		"##[group]Run actions/checkout@v4",
	} {
		in := ts + "build\n" + ts + l + "\n" + ts + "cause"
		if got := trimCleanup(in); got != in {
			t.Errorf("output line %q was taken for a header: got %q", l, got)
		}
	}
}

// Each action with a post step (checkout, buildx, cache) prints its own
// "Post job cleanup." header: all of them go, not only the last.
func TestJobLogDropsEveryPostStep(t *testing.T) {
	ts := "2026-01-01T00:00:00.0000000Z "
	var log strings.Builder
	for i := 0; i < 300; i++ {
		fmt.Fprintf(&log, "%scompiling unit %d\n", ts, i)
	}
	log.WriteString(ts + " * ERROR: cosmic-base/cosmic-files failed (compile phase):\n")
	log.WriteString(ts + "cannot find -lxkbcommon\n")
	log.WriteString(ts + "##[error]Process completed with exit code 1.\n")
	log.WriteString(ts + "Post job cleanup.\n")
	for i := 0; i < 40; i++ {
		fmt.Fprintf(&log, "%sbuildx cleanup: removing builder state and temporary files, part %d\n", ts, i)
	}
	log.WriteString(ts + "Post job cleanup.\n" + ts + "[command]/usr/bin/git version\n" + ts + "Cleaning up orphan processes\n")

	f := jobLogForgeWithLog(t, `[]`, log.String(), true)
	for _, budget := range []int{2500, 4000} { // RunReport's and failLogs'
		got := f.JobLog(context.Background(), "o/r", 7, budget)
		if !strings.Contains(got, "cannot find -lxkbcommon") || !strings.HasSuffix(got, "##[error]Process completed with exit code 1.") {
			t.Errorf("budget %d: the cause is missing:\n%s", budget, got)
		}
		for _, noise := range []string{"Post job cleanup.", "buildx cleanup", "/usr/bin/git version", "orphan processes"} {
			if strings.Contains(got, noise) {
				t.Errorf("budget %d: cleanup line %q kept", budget, noise)
			}
		}
	}
}

func jobLogForge(t *testing.T, annotations string, logOK bool) *Forge {
	return jobLogForgeWithLog(t, annotations, "build\nemerge failed\n2026-01-01T00:00:00.0000000Z Post job cleanup.\nnoise\n", logOK)
}

func jobLogForgeWithLog(t *testing.T, annotations, jobLog string, logOK bool) *Forge {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/check-runs/7/annotations"):
			if r.URL.Query().Get("per_page") != "100" {
				t.Errorf("annotations page size: %s", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(annotations))
		case strings.HasSuffix(r.URL.Path, "/actions/jobs/7/logs"):
			if !logOK {
				http.Error(w, "gone", 404)
				return
			}
			_, _ = w.Write([]byte(jobLog))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("FAKE_TOKEN", "t")
	cfg := &Config{}
	cfg.Forge.BaseURL, cfg.Forge.TokenEnv = srv.URL, "FAKE_TOKEN"
	gh, err := newGH(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return &Forge{gh: gh, cfg: cfg}
}

const testAnns = `[{"annotation_level":"notice","message":"fyi"},
{"annotation_level":"failure","title":"Build","message":"emerge cosmic-files failed","path":".github","start_line":1},
{"annotation_level":"warning","message":"slow","path":"a.go","start_line":9}]`

func TestJobLogAnnotationsAndTrimmedLog(t *testing.T) {
	f := jobLogForge(t, testAnns, true)
	got := f.JobLog(context.Background(), "o/r", 7, 1000)
	want := "Annotations:\n[failure] Build emerge cosmic-files failed\n[warning] slow (a.go:9)\n\nLog:\nbuild\nemerge failed"
	if got != want {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	c := CheckRun{ID: 7, App: &struct {
		ID   int64  `json:"id"`
		Slug string `json:"slug"`
	}{0, "github-actions"}}
	if got := f.CheckLog(context.Background(), "o/r", c); got != want {
		t.Fatalf("CheckLog got %q", got)
	}
}

func TestJobLogAnnotationsWhenLogFails(t *testing.T) {
	f := jobLogForge(t, testAnns, false)
	got := f.JobLog(context.Background(), "o/r", 7, 1000)
	if got != "Annotations:\n[failure] Build emerge cosmic-files failed\n[warning] slow (a.go:9)\n" {
		t.Fatalf("got %q", got)
	}
	if got := jobLogForge(t, `[]`, false).JobLog(context.Background(), "o/r", 7, 1000); got != "" {
		t.Fatalf("got %q", got)
	}
}

func TestJobLogBoundsHighVolumeAnnotations(t *testing.T) {
	var anns strings.Builder
	anns.WriteByte('[')
	for i := 0; i < 100; i++ {
		if i > 0 {
			anns.WriteByte(',')
		}
		fmt.Fprintf(&anns, `{"annotation_level":"failure","title":"failure %d","message":"%s"}`,
			i, strings.Repeat("x", 1000))
	}
	anns.WriteByte(']')

	f := jobLogForge(t, anns.String(), true)
	const budget = 2500
	got := f.JobLog(context.Background(), "o/r", 7, budget)
	if len(got) > budget {
		t.Fatalf("JobLog exceeded %d-byte budget: %d bytes", budget, len(got))
	}
	if !strings.Contains(got, "[failure] failure 0") || !strings.Contains(got, "Log:\nbuild\nemerge failed") {
		t.Fatalf("expected useful annotations and log within budget:\n%s", got)
	}
}

// GitHub returns annotations in the order they were made, so a failure can come
// after many warnings. It must still survive the cut, which is from the end.
func TestJobLogKeepsFailureListedAfterWarnings(t *testing.T) {
	var anns strings.Builder
	anns.WriteByte('[')
	for i := 0; i < 25; i++ {
		fmt.Fprintf(&anns, `{"annotation_level":"warning","title":"warning %02d","message":"%s"},`,
			i, strings.Repeat("w", 900))
	}
	anns.WriteString(`{"annotation_level":"failure","title":"first","message":"cannot find -lxkbcommon"},`)
	anns.WriteString(`{"annotation_level":"failure","title":"second","message":"exit code 1"}]`)

	for _, logOK := range []bool{true, false} {
		f := jobLogForge(t, anns.String(), logOK)
		for _, budget := range []int{2500, 4000} { // RunReport's and failLogs'
			got := f.JobLog(context.Background(), "o/r", 7, budget)
			if len(got) > budget {
				t.Errorf("log %v, budget %d: got %d bytes", logOK, budget, len(got))
			}
			// The order within a level is the API's.
			want := "Annotations:\n[failure] first cannot find -lxkbcommon\n[failure] second exit code 1\n[warning] warning 00 "
			if !strings.HasPrefix(got, want) {
				t.Errorf("log %v, budget %d: failures are not first:\n%s", logOK, budget, got)
			}
		}
	}
}

func TestFailLogsPreserveAnnotationsWithinBudget(t *testing.T) {
	var log strings.Builder
	log.WriteString("emerge cosmic-files failed\n")
	for i := 0; i < 5000; i++ {
		log.WriteString("noise\n")
	}
	f := jobLogForgeWithLog(t, testAnns, log.String(), true)
	r := &Roles{forge: f}
	app := &struct {
		ID   int64  `json:"id"`
		Slug string `json:"slug"`
	}{0, "github-actions"}
	got := r.failLogs(context.Background(), "o/r", []CheckRun{
		{ID: 7, Name: "cosmic-files", Status: "completed", Conclusion: "failure", App: app},
	})
	if !strings.Contains(got, "[failure] Build emerge cosmic-files failed") {
		t.Fatalf("failed check annotations were truncated:\n%s", got)
	}
}

func TestFailureExcerptKeepsEarlyError(t *testing.T) {
	var sb strings.Builder
	for i := 0; i < 50; i++ {
		fmt.Fprintf(&sb, "setup line %d\n", i)
	}
	sb.WriteString("[00:00:28] FAILURE kde-buildstream.bst:qt/qtdeclarative.bst: Running commands\n")
	sb.WriteString("/usr/lib/libexec/qlalr: error while loading shared libraries: libQt6Core.so.6\n")
	for i := 0; i < 400; i++ {
		fmt.Fprintf(&sb, "cleanup %d\n", i)
	}
	log := sb.String()
	if strings.Contains(tail(log, 2500), "FAILURE") {
		t.Fatal("fixture: tail should miss the error")
	}
	got := failureExcerpt(log, 2500)
	if !strings.Contains(got, "FAILURE kde-buildstream.bst:qt/qtdeclarative.bst") || !strings.Contains(got, "cleanup 399") {
		t.Fatalf("excerpt lacks error or tail:\n%s", got)
	}
	if len(got) > 2500 {
		t.Fatalf("over budget: %d", len(got))
	}
}

// tuna-mail#9: the Gradle log named the fix in "* What went wrong:", but the
// excerpt kept only the generic "* Try:" tail.
func TestFailureExcerptKeepsGradleWhatWentWrong(t *testing.T) {
	var sb strings.Builder
	for i := 0; i < 300; i++ {
		fmt.Fprintf(&sb, "> Task :compile%d\n", i)
	}
	sb.WriteString("FAILURE: Build failed with an exception.\n\n* What went wrong:\n")
	sb.WriteString("Execution failed for task ':spotlessFlexmarkCheck'.\n> The following files had format violations:\n")
	sb.WriteString("      docs/tunamail/device-verification.md\n          @@ -214,3 +214,4 @@\n          +\n")
	sb.WriteString("  Run './gradlew spotlessApply' to fix all violations.\n\n")
	sb.WriteString("* Try:\n> Run with --stacktrace option to get the stack trace.\n")
	for i := 0; i < 300; i++ {
		fmt.Fprintf(&sb, "cleanup %d\n", i)
	}
	log := sb.String()
	got := failureExcerpt(log, 2500)
	for _, want := range []string{"* What went wrong:", "device-verification.md", "Run './gradlew spotlessApply'", "cleanup 299"} {
		if !strings.Contains(got, want) {
			t.Fatalf("excerpt lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "--stacktrace") {
		t.Fatalf("excerpt runs past the * Try: line:\n%s", got)
	}
	if len(got) > 2500 {
		t.Fatalf("over budget: %d", len(got))
	}
}

func TestFailureExcerptOtherTools(t *testing.T) {
	for _, mark := range []string{"FAILED tests/test_a.py::test_x - assert 1 == 2", "error[E0308]: mismatched types", "--- FAIL: TestFoo (0.00s)", "npm ERR! code ELIFECYCLE"} {
		log := strings.Repeat("noise line\n", 50) + mark + "\n" + strings.Repeat("cleanup line\n", 500)
		if got := failureExcerpt(log, 2500); !strings.Contains(got, mark) || len(got) > 2500 {
			t.Errorf("%q: kept=%v len=%d", mark, strings.Contains(got, mark), len(got))
		}
	}
	log := strings.Repeat("noise\n", 50) + "=== short test summary info ===\nFAILED a.py::t - boom\nSKIPPED x\n=== 1 failed in 0.1s ===\n" + strings.Repeat("cleanup\n", 500)
	if got := failureExcerpt(log, 2500); !strings.Contains(got, "FAILED a.py::t - boom") || !strings.Contains(got, "SKIPPED x") {
		t.Errorf("pytest summary lost:\n%s", got)
	}
}

// tunaos-packages#1260: a RUN of .tekton/lint.yaml was refused as "not a file
// name in .github/workflows". A Pipelines-as-Code check is re-run by a
// "/retest <pipelinerun>" comment on the PR; hive-lite then waits for a new
// check run of it to finish on the head.
func TestRunRetestsPipelinesAsCodeCheck(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	pr := r.fk.onlyPR()
	b := r.bead(t, 7)
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, ".tekton"), 0o755)
	os.WriteFile(filepath.Join(dir, ".tekton", "lint.yaml"), []byte("kind: PipelineRun\nmetadata:\n  name: tunaos-lint\n  annotations:\n    a: b\nspec: {}\n"), 0o644)
	spec := RunSpec{Workflow: ".tekton/lint.yaml"}
	if why := checkRun(&spec, dir, "main", &pr.PRState, false, pacConf{Prefix: defaultPaCPrefix}); why != "" || spec.Check != "tunaos-lint" {
		t.Fatalf("PaC target: refused %q, check %q", why, spec.Check)
	}
	if why := checkRun(&RunSpec{Workflow: ".tekton/missing.yaml"}, dir, "main", &pr.PRState, false, pacConf{Prefix: defaultPaCPrefix}); why == "" {
		t.Fatal("a missing .tekton file was accepted")
	}
	ctx := context.Background()
	r.fk.checks[pr.Head.SHA] = "pac-old"
	if err := r.a.gov.startRun(ctx, b, &Decision{Run: &spec}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(comments(r, b.PR), "/retest tunaos-lint") {
		t.Fatalf("no /retest comment on the PR: %s", comments(r, b.PR))
	}
	var p plumbing
	json.Unmarshal([]byte(b.Plumb), &p)
	if !p.PaC || p.MinID != 5 {
		t.Fatalf("plumbing %+v", p)
	}
	if res, _ := r.a.gov.followPaC(ctx, b, p); res != "" {
		t.Fatalf("the old failed check ended the wait: %s", res)
	}
	r.fk.checks[pr.Head.SHA] = "pac-new"
	if res, failed := r.a.gov.followPaC(ctx, b, p); !strings.Contains(res, "tunaos-lint: completed success") || failed {
		t.Fatalf("the re-run's result: %q", res)
	}
}

// The Pipelines-as-Code app id and check prefix come from [forge]: with no app
// id a check is recognized by its name prefix only; with one, by the app too.
func TestIsPaCCheckConfigurable(t *testing.T) {
	byApp := CheckRun{Name: "other", App: &struct {
		ID   int64  `json:"id"`
		Slug string `json:"slug"`
	}{ID: 42}}
	byName := CheckRun{Name: "Tekton / lint"}
	none := pacConf{Prefix: "Tekton / "}
	if isPaCCheck(byApp, "", none) {
		t.Error("no app id set: a check was recognized by its app")
	}
	if !isPaCCheck(byName, "", none) || !isPaCCheck(byName, "lint", none) {
		t.Error("a check with the configured prefix was not recognized")
	}
	if isPaCCheck(CheckRun{Name: "Pipelines as Code CI / lint"}, "", none) {
		t.Error("the default prefix matched a custom-prefix config")
	}
	withApp := pacConf{AppID: 42, Prefix: "Tekton / "}
	if !isPaCCheck(byApp, "", withApp) {
		t.Error("app id set: a check by that app was not recognized")
	}
	var c Config
	if c.PaC().Prefix != defaultPaCPrefix || c.PaC().AppID != 0 {
		t.Errorf("defaults: %+v", c.PaC())
	}
}

// A review that asks for "Refs #7" instead of "Closes #7" gives the worker
// nothing to change in code: the control plane rewrites the description.
func TestFixRoundWithoutDiffRewritesClosesToRefs(t *testing.T) {
	r := newRig(t, "auto-merge", `VERDICT_JSON={"verdict":"REQUEST_CHANGES","summary":"partial: use Refs #7"}`)
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success")
	pr := r.fk.onlyPR()
	if !strings.Contains(pr.Body, "Closes #7") {
		t.Fatalf("setup: %s", pr.Body)
	}
	r.a.cfg.Agents["fake"].Cmd = []string{"sh", "-c", `cat >/dev/null; echo '{"summary":"Refs #7 (does not close it).","partial":true}'`}
	b := r.bead(t, 7)
	b.Stage, b.ReviewSHA, b.Verdict, b.VerdictBody = StPROpen, pr.Head.SHA, "REQUEST_CHANGES", "say Refs #7"
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.tick(t)
	if strings.Contains(r.fk.onlyPR().Body, "Closes #7") || !strings.Contains(r.fk.onlyPR().Body, "Refs #7") {
		t.Fatalf("still closes: %s (bead %+v)", r.fk.onlyPR().Body, r.bead(t, 7))
	}
	// the rewritten description is reviewed again, not sent back to a worker
	r.a.cfg.Agents["fake"].Cmd = []string{"sh", "-c", `p=$(cat); case "$p" in *"independent reviewer"*) echo '{"verdict":"APPROVE","summary":"ok"}';; *) echo '{"summary":"x"}';; esac`}
	r.tick(t)
	if b := r.bead(t, 7); b.Verdict != "APPROVE" || strings.Contains(b.LastError, "no change") {
		t.Fatalf("not re-reviewed: %+v", b)
	}
}

// The same rewrite when the fix round also changes code goes through publish.
func TestFixRoundWithDiffRewritesClosesToRefs(t *testing.T) {
	r := newRig(t, "auto-merge", `VERDICT_JSON={"verdict":"REQUEST_CHANGES","summary":"partial: use Refs #7"}`)
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success")
	pr := r.fk.onlyPR()
	r.a.cfg.Agents["fake"].Cmd = []string{"sh", "-c", `cat >/dev/null; echo "more $(date +%N)" >> README.md; echo '{"summary":"Refs #7 (does not close it).","partial":true}'`}
	b := r.bead(t, 7)
	b.Stage, b.ReviewSHA, b.Verdict, b.VerdictBody = StPROpen, pr.Head.SHA, "REQUEST_CHANGES", "say Refs #7"
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.tick(t)
	if strings.Contains(r.fk.onlyPR().Body, "Closes #7") || !strings.Contains(r.fk.onlyPR().Body, "Refs #7") {
		t.Fatalf("still closes: %s (bead %+v)", r.fk.onlyPR().Body, r.bead(t, 7))
	}
}

// With no rulings left, a fix round that changed nothing escalates instead of
// dispatching the worker again.
func TestFixNoChangeEscalatesWhenRulingsExhausted(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", `VERDICT_JSON={"verdict":"REQUEST_CHANGES","summary":"fix it"}`))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success")
	pr := r.fk.onlyPR()
	b := r.bead(t, 7)
	b.Stage, b.ReviewSHA, b.Verdict, b.VerdictBody = StPROpen, pr.Head.SHA, "REQUEST_CHANGES", "fix it"
	b.HeadSHA, b.Retries, b.LastError, b.Decisions = pr.Head.SHA, 1, "the agent made no change", r.a.cfg.Governor.MaxDecisions
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.tick(t)
	if b := r.bead(t, 7); b.Stage != StNeedsHuman || !b.Escalated {
		t.Fatalf("not escalated: %+v", b)
	}
}

// ---- escalation discipline: only what needs the owner reaches him ----

// "Deliberated on James's behalf (hive-lite board): verdict ..." is agent text
// posted from the owner's account. Read as his answer it reset the ruling
// budget and re-queued the item minutes later (ohio#82, tuna-desktop#1111,
// tuna-remote#5): it is neither his answer nor cited as his word.
func TestDeliberationIsNotTheMaintainersAnswer(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "PROMPT_LOG="+log, `DECISION_JSON={"decision":"ESCALATE","who":"owner","rationale":"Only the owner can generate the backup key."}`))
	r.a.cfg.Governor.Maintainer = "hanthor"
	r.fk.issues[7] = &Issue{Number: 7, Title: "Backup signing key", Body: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t) // worker: no change
	r.clearBackoff(t)
	r.tick(t) // decider: ESCALATE
	b := r.bead(t, 7)
	if !b.Escalated {
		t.Fatalf("not escalated: %+v", b)
	}
	b.RunsUsed = 2
	r.a.store.Save(b)
	decides := func() int {
		p, _ := os.ReadFile(log)
		return strings.Count(string(p), "You decide on behalf of the maintainer")
	}
	before := decides()
	deliberation := "Deliberated on James's behalf (hive-lite board): verdict **NEEDS-JAMES**.\n\nQuestion for James: generate the backup key pair, or decline it?"
	r.fk.mu.Lock()
	r.fk.comments[7] = append(r.fk.comments[7], Comment{ID: 7861192668, Body: deliberation, User: User{"hanthor"}, AuthorAssociation: "MEMBER", CreatedAt: time.Now().Add(time.Minute)})
	r.fk.issues[7].UpdatedAt = time.Now().Add(5 * time.Minute).UTC().Format(time.RFC3339)
	r.fk.mu.Unlock()
	r.clearBackoff(t)
	r.tick(t)
	b = r.bead(t, 7)
	if decides() != before || !b.Escalated || b.Decisions != r.a.cfg.Governor.MaxDecisions || b.RunsUsed != 2 {
		t.Fatalf("the deliberation was taken for the owner's answer: %d decider runs (want %d), %+v", decides(), before, b)
	}
	var s strings.Builder
	c := Comment{ID: 7861192668, Body: deliberation, User: User{"hanthor"}, AuthorAssociation: "MEMBER"}
	writeComments(&s, []Comment{c})
	if strings.Contains(s.String(), "(maintainer)") || !strings.Contains(s.String(), "an agent") {
		t.Fatalf("the deliberation is cited as the owner's word:\n%s", s.String())
	}
}

// An agent's note from the owner's account that carried no Hive signature
// counted as his answer: an "Owner-action sweep" over the queue had 10 items
// ruled on and escalated again within three minutes (cluster#38,
// spindle#1163). Every form agents sign with leaves the item queued, and his
// own words still answer it, also when they quote or mention an agent.
func TestAgentNoteIsNotTheMaintainersAnswer(t *testing.T) {
	const ask = "Still open: generate the backup key pair.\n\n"
	for _, tc := range []struct {
		name, body string
		agent      bool
	}{
		{"sweep", "Owner-action sweep: still open. Exact step: generate the backup key pair.", true},
		{"bold sweep", "**Owner-action sweep:** still open. Exact step: generate the backup key pair.", true},
		{"marker", ask + "<!-- hive-lite:agent-note -->", true},
		{"footer by, link", ask + "---\n_Generated by [Claude Code](https://claude.ai/code)_", true},
		{"footer by, session link, CRLF", "Still open.\r\n\r\n---\r\n_Generated by [Claude Code](https://claude.ai/code/session_01Ab)_\r\n", true},
		{"footer by, no link", ask + "Generated by [Claude Code]", true},
		{"footer by, emoji", ask + "🤖 Generated by [Claude Code](https://claude.ai/code)", true},
		{"footer with, emoji and link", ask + "🤖 Generated with [Claude Code](https://claude.com/claude-code)", true},
		{"footer with, link", ask + "Generated with [Claude Code](https://claude.com/claude-code)", true},
		{"footer with, emoji", ask + "🤖 Generated with [Claude Code]", true},
		{"footer with, bare", ask + "Generated with Claude Code", true},

		{"plain answer", "Done, the key pair is in the vault.", false},
		{"answer quoting the sweep", "> Owner-action sweep: still open. Exact step: generate the backup key pair.\n>\n> 🤖 Generated with [Claude Code](https://claude.com/claude-code)\n\nDone.", false},
		{"answer mentioning the tool", "Generated with Claude Code on my laptop, the key pair is in the vault.", false},
		{"answer mentioning the sweep", "The Owner-action sweep: ignore it. The key pair is in the vault.", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := filepath.Join(t.TempDir(), "prompts")
			r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "PROMPT_LOG="+log, `DECISION_JSON={"decision":"ESCALATE","who":"owner","rationale":"Only the owner can generate the backup key."}`))
			r.a.cfg.Governor.Maintainer = "hanthor"
			r.fk.issues[7] = &Issue{Number: 7, Title: "Backup signing key", Body: "x", Labels: []Label{{"hive/actionable"}}}
			r.tick(t) // worker: no change
			r.clearBackoff(t)
			r.tick(t) // decider: ESCALATE
			if b := r.bead(t, 7); !b.Escalated {
				t.Fatalf("not escalated: %+v", b)
			}
			decides := func() int {
				p, _ := os.ReadFile(log)
				return strings.Count(string(p), "You decide on behalf of the maintainer")
			}
			pings := func() int { // each escalation to the owner assigns them
				r.fk.mu.Lock()
				defer r.fk.mu.Unlock()
				return strings.Count(strings.Join(r.fk.writes, "\n"), "POST /issues/7/assignees")
			}
			before, pinged := decides(), pings()
			c := Comment{ID: 7921571399, Body: tc.body, User: User{"hanthor"}, AuthorAssociation: "MEMBER", CreatedAt: time.Now().Add(time.Minute)}
			r.fk.mu.Lock()
			r.fk.comments[7] = append(r.fk.comments[7], c)
			r.fk.issues[7].UpdatedAt = time.Now().Add(5 * time.Minute).UTC().Format(time.RFC3339)
			r.fk.mu.Unlock()
			r.clearBackoff(t)
			r.tick(t)
			b := r.bead(t, 7)
			if tc.agent && (decides() != before || pings() != pinged || !b.Escalated) {
				t.Errorf("the note was taken for the owner's answer: %d decider runs (want %d), %d escalations (want %d), %+v", decides(), before, pings(), pinged, b)
			}
			if !tc.agent && (decides() != before+1 || pings() != pinged+1) {
				t.Errorf("the owner's answer was not ruled on: %d decider runs (want %d), %d escalations (want %d), %+v", decides(), before+1, pings(), pinged+1, b)
			}

			var s strings.Builder
			writeComments(&s, []Comment{c})
			if got := strings.Contains(s.String(), "hanthor (maintainer)"); got == tc.agent {
				t.Errorf("Discussion credits the maintainer = %v, want %v:\n%s", got, !tc.agent, s.String())
			}
			d := &Decision{Decision: "CLOSE_ISSUE", Evidence: []Evidence{{Kind: "comment", Ref: "issuecomment-7921571399", Claim: "the maintainer keeps this step for himself"}}}
			if err := r.a.roles.checkEvidence(context.Background(), b, nil, &Worktree{Dir: t.TempDir()}, d); (err != nil) != tc.agent {
				t.Errorf("evidence credited to the maintainer: err = %v, want rejected = %v", err, tc.agent)
			}
		})
	}
}

// Evidence that does not check out costs no ruling: the decider is asked
// again with the checker's message, and only three rejections in a row reach
// a person, an operator (spindle#112, tuna-remote#14, compass#558).
func TestEvidenceRejectionsAreFreeUntilThreeInARow(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "PROMPT_LOG="+log,
		`DECISION_JSON={"decision":"CLOSE_ISSUE","close_reason":"completed","rationale":"Done.","evidence":[{"kind":"file","ref":"src/gone.rs","claim":"x"}]}`))
	r.a.cfg.Governor.Maintainer = "boss"
	r.fk.issues[7] = &Issue{Number: 7, Title: "Old", Body: "done already", Labels: []Label{{"hive/actionable"}}}
	r.tick(t) // worker: no change
	for i := 1; i <= 2; i++ {
		r.clearBackoff(t)
		r.tick(t)
		b := r.bead(t, 7)
		if b.Decisions != 0 || b.Escalated || b.DecideWhy == "" || evidenceRejections(b.LastError) != i {
			t.Fatalf("rejection %d: spent a ruling or parked: %+v", i, b)
		}
	}
	if p, _ := os.ReadFile(log); !strings.Contains(string(p), `rejected because its evidence did not check out: file "src/gone.rs"`) {
		t.Fatal("the decider was not told why its evidence was rejected")
	}
	r.clearBackoff(t)
	r.tick(t)
	b := r.bead(t, 7)
	if !b.Escalated || b.Decisions != 0 || !hasLabel(r.fk.issues[7].Labels, r.a.cfg.Labels.Operator) || hasLabel(r.fk.issues[7].Labels, r.a.cfg.Labels.NeedsHuman) {
		t.Fatalf("three rejections in a row did not go to an operator: %+v labels %v", b, r.fk.issues[7].Labels)
	}
}

func TestAlternatingDeciderRejectionsReachRetryCap(t *testing.T) {
	far := time.Now().UTC().Add(31 * 24 * time.Hour).Format(time.RFC3339)
	wait := fmt.Sprintf(`{"decision":"WAIT_UNTIL","until":%q,"then":"check metrics","rationale":"Wait 31 days.","evidence":[{"kind":"file","ref":"README.md","claim":"the repository file"}]}`, far)
	evidence := `{"decision":"CLOSE_ISSUE","close_reason":"completed","rationale":"Done.","evidence":[{"kind":"file","ref":"src/gone.rs","claim":"x"}]}`
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "DECISION_JSON="+wait))
	r.a.cfg.Governor.Maintainer = "boss"
	r.fk.issues[7] = &Issue{Number: 7, Title: "Old", Body: "done already", Labels: []Label{{"hive/actionable"}}}

	r.tick(t) // worker: no change
	for i, response := range []string{wait, evidence, wait} {
		r.a.cfg.Agents["fake"].Env["DECISION_JSON"] = response
		r.clearBackoff(t)
		r.tick(t)
		b := r.bead(t, 7)
		if i < 2 && (b.Decisions != 0 || b.Escalated || b.DecideWhy == "") {
			t.Fatalf("rejection %d prematurely spent a ruling or parked: %+v", i+1, b)
		}
	}

	b := r.bead(t, 7)
	if !b.Escalated || b.Decisions != 0 || !hasLabel(r.fk.issues[7].Labels, r.a.cfg.Labels.Operator) || hasLabel(r.fk.issues[7].Labels, r.a.cfg.Labels.NeedsHuman) {
		t.Fatalf("three alternating rejections did not go to an operator: %+v labels %v", b, r.fk.issues[7].Labels)
	}
}

// Another spoke's needs-human label is not hive-lite's to keep: a ruling that
// moves the item takes it off, or the worker never starts (escape-hatch#264,
// twice).
func TestRulingClearsAnotherSpokesLabel(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Do the thing", Body: "A or B", Labels: []Label{{"hive/actionable"}, {r.a.cfg.Labels.NeedsHuman}}}
	b, err := r.a.store.Ensure("o/r", 7, "Do the thing", "u")
	if err != nil {
		t.Fatal(err)
	}
	b.Stage, b.DecideWhy = StNeedsHuman, "the worker made no change"
	r.a.store.Save(b)
	r.tick(t) // decider: DIRECT
	if b := r.bead(t, 7); b.Decisions != 1 || b.Direction == "" {
		t.Fatalf("no ruling: %+v", b)
	}
	if hasLabel(r.fk.issues[7].Labels, r.a.cfg.Labels.NeedsHuman) {
		t.Fatalf("the DIRECT ruling left the other spoke's label on: %v", r.fk.issues[7].Labels)
	}
	r.tick(t) // the worker, as directed
	if r.fk.onlyPR() == nil {
		t.Fatalf("the worker did not start after the ruling: %+v", r.bead(t, 7))
	}
}

// operatorOnly: the item carries the operator's label, not the owner's, and
// never reached the owner (no assignment, no @-mention, no board).
func operatorOnly(t *testing.T, r *rig, n int) {
	t.Helper()
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	ls := r.fk.issues[n].Labels
	writes := strings.Join(r.fk.writes, "\n")
	var cs []string
	for _, c := range r.fk.comments[n] {
		cs = append(cs, c.Body)
	}
	if !hasLabel(ls, r.a.cfg.Labels.Operator) || hasLabel(ls, r.a.cfg.Labels.NeedsHuman) {
		t.Fatalf("want the operator's label only, got %v", ls)
	}
	if strings.Contains(writes, "/assignees") || strings.Contains(writes, "/graphql") || strings.Contains(strings.Join(cs, "\n"), "@boss") {
		t.Fatalf("an operator's item reached the owner's queue:\nwrites %s\ncomments %v", writes, cs)
	}
}

// hive-lite's own mechanical stops are an operator's work, not the owner's:
// a required check that never reports, the decider out of rulings (the
// round cap), and a MERGE the workflow safety check refuses. A guarded path
// is the owner's (TestGuardedPathAsksTheDeciderThenTheOwner).
func TestMechanicalEscalationsGoToTheOperator(t *testing.T) {
	setup := func(t *testing.T, r *rig) *rig {
		r.a.cfg.Governor.Maintainer, r.a.cfg.Governor.QueueProject = "boss", "Needs you"
		return r
	}
	t.Run("required check never reports", func(t *testing.T) {
		r := setup(t, withDecider(newRig(t, "auto-merge")))
		r.fk.required = []string{"actionlint"}
		r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
		r.tick(t)
		r.fk.syncHeads(t, r.remote, "success")
		r.tick(t)
		r.a.store.db.Exec(`UPDATE beads SET stage_since = ?`, time.Now().Add(-2*time.Hour).Unix())
		r.tick(t)
		if b := r.bead(t, 7); !b.Escalated || !gateParked(b.LastError) {
			t.Fatalf("not parked: %+v", b)
		}
		operatorOnly(t, r, 7)
	})
	t.Run("round cap", func(t *testing.T) {
		r := setup(t, withDecider(newRig(t, "auto-merge")))
		r.fk.issues[7] = &Issue{Number: 7, Title: "x", Body: "y", Labels: []Label{{"hive/actionable"}}}
		b, _ := r.a.store.Ensure("o/r", 7, "x", "u")
		b.Decisions = r.a.cfg.Governor.MaxDecisions
		r.a.gov.park(context.Background(), b, r.fk.issues[7], nil, "3 fix rounds did not converge")
		if !b.Escalated {
			t.Fatalf("not parked: %+v", b)
		}
		operatorOnly(t, r, 7)
	})
	t.Run("workflow safety refusal", func(t *testing.T) {
		r := setup(t, withDecider(newRig(t, "auto-merge")))
		r.a.cfg.Governor.GuardedReviews = -1 // no review quorum: the check refuses
		r.a.cfg.Governor.AllowWorkflows, r.a.cfg.DenyPaths = true, []string{}
		r.a.cfg.Agents["fake"].Env["BAD"] = strings.Replace(wfBase, "  pull_request:\n", "  pull_request_target:\n", 1)
		r.a.cfg.Agents["fake"].Cmd = []string{"sh", "-c", `p=$(cat)
case "$p" in
*"You decide on behalf of the maintainer"*) echo '{"decision":"MERGE","rationale":"Ship it.","evidence":[{"kind":"file","ref":".github/workflows/ci.yml","claim":"the change"}]}' ;;
*"You are the independent reviewer"*) echo '{"verdict":"APPROVE","summary":"ok"}' ;;
*) mkdir -p .github/workflows; printf '%s' "$BAD" > .github/workflows/ci.yml; echo '{"summary":"Changed CI."}' ;;
esac`}
		r.a.cfg.Agents["judge"].Cmd = r.a.cfg.Agents["fake"].Cmd
		r.fk.issues[7] = &Issue{Number: 7, Title: "CI", Body: "x", Labels: []Label{{"hive/actionable"}}}
		r.tick(t) // worker: a workflow change the safety check refuses
		r.fk.syncHeads(t, r.remote, "success")
		b := r.bead(t, 7)
		b.Stage, b.DecideWhy, b.Decisions = StNeedsHuman, "stuck", r.a.cfg.Governor.MaxDecisions-1
		r.a.store.Save(b)
		r.fk.mu.Lock()
		r.fk.writes = nil
		r.fk.mu.Unlock()
		r.tick(t) // decider: MERGE, refused by the workflow safety check, its last ruling
		if b := r.bead(t, 7); !b.Escalated || !strings.Contains(b.LastError, "workflow safety check") {
			t.Fatalf("not parked over the refused MERGE: %+v", b)
		}
		operatorOnly(t, r, 7)
	})
}

// ownerQueued: the item carries the owner's label, not the operator's.
func ownerQueued(t *testing.T, r *rig, n int) {
	t.Helper()
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	if ls := r.fk.issues[n].Labels; !hasLabel(ls, r.a.cfg.Labels.NeedsHuman) || hasLabel(ls, r.a.cfg.Labels.Operator) {
		t.Fatalf("want the owner's label only, got %v", ls)
	}
}

// A PR touching a guarded path goes to the decider before anyone:
// hive-lite#2 sent a whole PR to the owner over one optional CI hunk, which
// a DIRECT could drop. What the decider cannot cut is the owner's merge, not
// an operator's (hive-lite#85: he reserved guarded paths, 2026-12-19).
func TestGuardedPathAsksTheDeciderThenTheOwner(t *testing.T) {
	merge := `DECISION_JSON={"decision":"MERGE","rationale":"Sound change.","evidence":[{"kind":"file","ref":"README.md:1","claim":"the readme the issue is about"}]}`
	t.Run("the decider rules first", func(t *testing.T) {
		log := filepath.Join(t.TempDir(), "prompts")
		r := withDecider(newRig(t, "auto-merge", merge, "PROMPT_LOG="+log))
		r.a.cfg.Governor.Maintainer = "boss"
		r.a.cfg.Governor.GuardedPathsOwnerOnly = []string{"o/r:README.md"}
		pr := approvedPR(t, r)
		r.tick(t) // merge gate: guarded, to the decider
		b := r.bead(t, 7)
		if pr.Merged || b.Escalated || !strings.Contains(b.DecideWhy, "guarded path README.md") {
			t.Fatalf("not handed to the decider: %+v", b)
		}
		r.tick(t) // decider: MERGE, refused: the owner's now
		b = r.bead(t, 7)
		if p, _ := os.ReadFile(log); !strings.Contains(string(p), "DIRECT the worker to drop it") {
			t.Fatal("the decider was not told it may cut the guarded change")
		}
		if pr.Merged || !b.Escalated || !strings.Contains(b.LastError, "guarded path") {
			t.Fatalf("not escalated: %+v", b)
		}
		ownerQueued(t, r, 7)
	})
	t.Run("out of rulings", func(t *testing.T) {
		r := withDecider(newRig(t, "auto-merge"))
		r.a.cfg.Governor.Maintainer = "boss"
		r.a.cfg.Governor.GuardedPathsOwnerOnly = []string{"o/r:README.md"}
		approvedPR(t, r)
		b := r.bead(t, 7)
		b.Decisions = r.a.cfg.Governor.MaxDecisions
		r.a.store.Save(b)
		r.tick(t)
		if b := r.bead(t, 7); !b.Escalated || !strings.Contains(b.LastError, "the owner reviews and merges it") {
			t.Fatalf("not escalated: %+v", b)
		}
		ownerQueued(t, r, 7)
	})
}

// The decider's ESCALATE says who: "operator" stays off the owner's queue;
// "owner" reaches him as before.
func TestEscalateSaysWho(t *testing.T) {
	for who, owner := range map[string]bool{"operator": false, "owner": true} {
		t.Run(who, func(t *testing.T) {
			r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1",
				`DECISION_JSON={"decision":"ESCALATE","who":"`+who+`","rationale":"A person must run the portal consent test in a VM."}`))
			r.a.cfg.Governor.Maintainer = "boss"
			r.fk.issues[7] = &Issue{Number: 7, Title: "Portal consent", Body: "x", Labels: []Label{{"hive/actionable"}}}
			r.tick(t)
			r.clearBackoff(t)
			r.tick(t)
			if !r.bead(t, 7).Escalated {
				t.Fatalf("not escalated: %+v", r.bead(t, 7))
			}
			if !owner {
				operatorOnly(t, r, 7)
				return
			}
			if !hasLabel(r.fk.issues[7].Labels, r.a.cfg.Labels.NeedsHuman) || !strings.Contains(comments(r, 7), "@boss") {
				t.Fatalf("an owner escalation did not reach the owner: %v\n%s", r.fk.issues[7].Labels, comments(r, 7))
			}
		})
	}
}

// follow_ups work with WAIT_UNTIL: the cross-repo rollout is filed and this
// issue waits for it, instead of escalating because other repos must change
// (ci#28, ci#29, ci#32). The rules say so, and so does a refusal.
func TestFollowUpsWithWaitUntil(t *testing.T) {
	until := time.Now().Add(7 * 24 * time.Hour).UTC().Format(time.RFC3339)
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1",
		`DECISION_JSON={"decision":"WAIT_UNTIL","until":"`+until+`","then":"check the rollout issues landed","rationale":"The rest is in o/other.","evidence":[{"kind":"file","ref":"README.md:1","claim":"the file"}],"follow_ups":[{"repo":"o/other","title":"Roll out the schedule","body":"Do it here too","actionable":true}]}`))
	r.a.cfg.Forge.PeerRepos = []string{"o/other"}
	other := r.fk.addRepo("o/other")
	r.fk.issues[7] = &Issue{Number: 7, Title: "Roll out", Body: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.clearBackoff(t)
	r.tick(t)
	if b := r.bead(t, 7); b.Stage != StWaiting || b.Escalated {
		t.Fatalf("not waiting: %+v", b)
	}
	if len(other.issues) != 1 || !strings.Contains(comments(r, 7), "Roll out the schedule") {
		t.Fatalf("follow-up not filed with the wait: %d issues\n%s", len(other.issues), comments(r, 7))
	}
	if !strings.Contains(deciderRules, "CLOSE_ISSUE, WAIT_UNTIL or ESCALATE)") || !strings.Contains(checkFollowUps(r.a.cfg, &Decision{Decision: "RUN", FollowUps: []FollowUp{{}}}), "WAIT_UNTIL") {
		t.Fatal("the decider is not told follow_ups work with WAIT_UNTIL")
	}
}

// The rules that keep the owner's queue to what needs him.
func TestDeciderRulesKeepTheOwnersQueueNarrow(t *testing.T) {
	for _, want := range []string{
		"Waiting is never a reason to ESCALATE",
		"a maintainer's answer to wait\n  is final",
		"Never ESCALATE\n  because another managed repository must be edited",
		"readable through the GitHub\n  API",
		"runs in a VM",
		"tuna-iso-gpu",
		"Physical hardware means\n  a named device the maintainer holds",
		`prefer GITHUB_TOKEN with the narrowest "permissions:"`,
		`"who": "owner" | "operator"`,
		// hive-lite#308: agents finish their half and clear blockers first
		"DIRECT that change now, when it\n     fails safely without the step",
		"ESCALATE only what is left",
		"rule WAIT_UNTIL on\n     that issue and name it in \"waits_on\"",
		"Do not ask the owner yet",
		"list his steps in order, numbered",
		"nothing else is needed after them, or what is",
	} {
		if !strings.Contains(deciderRules, want) {
			t.Errorf("deciderRules lacks %q", want)
		}
	}
	if !strings.Contains(string(deciderSchema), `"who"`) {
		t.Error("the schema has no who")
	}
	if !strings.Contains(string(deciderSchema), `"waits_on"`) {
		t.Error("the schema has no waits_on")
	}
}

// A WAIT_UNTIL that names its blockers gets each into the pipeline, once, and
// never one that is closed, held, waiting on a person or outside the rosters
// (ohio#224 went to the owner while its blocker ohio#223 had no label).
func TestWaitUntilAdmitsItsBlockers(t *testing.T) {
	wait := func(refs ...string) string {
		on, _ := json.Marshal(refs)
		return fmt.Sprintf(`{"decision":"WAIT_UNTIL","until":%q,"then":"see if the blocker landed","rationale":"The blocker comes first.","evidence":[{"kind":"file","ref":"README.md:1","claim":"the file"}],"waits_on":%s}`,
			time.Now().Add(7*24*time.Hour).UTC().Format(time.RFC3339), on)
	}
	setup := func(t *testing.T, refs ...string) (*rig, *fakeGH) {
		r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "DECISION_JSON="+wait(refs...)))
		r.a.cfg.Forge.PeerRepos = []string{"o/other"}
		r.a.cfg.Intake.Actionable = "stage/010-actionable"
		other := r.fk.addRepo("o/other")
		r.fk.issues[7] = &Issue{Number: 7, Title: "Owner step", Body: "x", Labels: []Label{{"hive/actionable"}}}
		r.tick(t) // worker: no change
		r.clearBackoff(t)
		return r, other
	}
	posts := func(f *fakeGH, n int) (c int) {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, w := range f.writes {
			if strings.HasPrefix(w, "POST ") && strings.HasSuffix(w, fmt.Sprintf("/issues/%d/labels", n)) {
				c++
			}
		}
		return c
	}

	t.Run("labels each blocker once", func(t *testing.T) {
		r, other := setup(t, "#23", "o/r#23", "O/Other#5")
		r.fk.issues[23] = &Issue{Number: 23, Title: "Blocker here"}
		other.issues[5] = &Issue{Number: 5, Title: "Blocker there"}
		r.tick(t)
		if b := r.bead(t, 7); b.Stage != StWaiting || b.Escalated {
			t.Fatalf("not waiting: %+v", b)
		}
		if !hasLabel(r.fk.issues[23].Labels, "stage/010-actionable") || !hasLabel(other.issues[5].Labels, "stage/010-actionable") {
			t.Fatalf("blockers not admitted: %v %v", r.fk.issues[23].Labels, other.issues[5].Labels)
		}
		if c := comments(r, 7); !strings.Contains(c, "o/r#23") || !strings.Contains(c, "o/other#5") {
			t.Fatalf("the ruling does not name the blockers:\n%s", c)
		}
		// the same ruling again finds them admitted, and files no copy
		var d Decision
		if err := json.Unmarshal([]byte(wait("#23", "o/other#5")), &d); err != nil {
			t.Fatal(err)
		}
		if err := r.a.gov.applyDecision(context.Background(), r.bead(t, 7), nil, nil, &d); err != nil {
			t.Fatal(err)
		}
		if a, b := posts(r.fk, 23), posts(other, 5); a+b > 2 || len(other.issues) != 1 || len(r.fk.issues) != 2 {
			t.Fatalf("labelled %d and %d times; issues %d and %d", a, b, len(r.fk.issues), len(other.issues))
		}
	})

	for name, label := range map[string]string{"held": "hold", "needs a person": "hive-lite/needs-human", "needs an operator": "hive-lite/needs-operator", "needs a decision": "stage/045-needs-decision", "tracker": "epic"} {
		t.Run("waits without a label: "+name, func(t *testing.T) {
			r, _ := setup(t, "#23")
			r.fk.issues[23] = &Issue{Number: 23, Title: "Blocker", Labels: []Label{{label}}}
			r.tick(t)
			if b := r.bead(t, 7); b.Stage != StWaiting {
				t.Fatalf("not waiting: %+v", b)
			}
			if len(r.fk.issues[23].Labels) != 1 || !strings.Contains(comments(r, 7), "not queued") {
				t.Fatalf("labels %v\n%s", r.fk.issues[23].Labels, comments(r, 7))
			}
		})
	}

	for name, tc := range map[string]struct{ ref, want string }{
		"outside the rosters": {"o/unmanaged#5", "o/unmanaged"},
		"closed":              {"#24", "closed"},
		"missing":             {"#99", "no such issue"},
		"the item itself":     {"#7", "itself"},
		"not a reference":     {"the other issue", "not a reference"},
	} {
		t.Run("refuses: "+name, func(t *testing.T) {
			r, other := setup(t, "#23", tc.ref)
			unmanaged := r.fk.addRepo("o/unmanaged")
			unmanaged.issues[5] = &Issue{Number: 5, Title: "Not ours"}
			r.fk.issues[23] = &Issue{Number: 23, Title: "Blocker"}
			r.fk.issues[24] = &Issue{Number: 24, Title: "Done"}
			r.fk.closed[24] = "completed"
			r.tick(t)
			b := r.bead(t, 7)
			if b.Stage == StWaiting || b.Decisions != 0 || !strings.Contains(b.LastError, "wait refused: ") || !strings.Contains(b.LastError, tc.want) {
				t.Fatalf("not refused: %+v", b)
			}
			if len(r.fk.issues[23].Labels)+len(r.fk.issues[24].Labels)+len(unmanaged.issues[5].Labels)+len(other.issues) != 0 {
				t.Fatal("a refused ruling wrote to the forge")
			}
		})
	}
}

// A Pipelines-as-Code check has no Actions job log; its failing step's log
// tail is in the check's output text, which the fix worker and decider
// never saw (only the summary "has failed"), so items escalated to an
// operator just to read the error (2026-12-20).
func TestCheckLogReadsPaCOutputText(t *testing.T) {
	var c CheckRun
	c.Name = "Pipelines as Code CI / tuna-check"
	c.App = &struct {
		ID   int64  `json:"id"`
		Slug string `json:"slug"`
	}{ID: 6177391, Slug: "konflux-utah"}
	c.Output.Summary = "Pipelines as Code CI/tuna-check has <b>failed</b>."
	c.Output.Text = "<ul><li><b>Namespace</b>: pac-tuna-os</li></ul><hr><h4>Task Statuses:</h4><pre>error[E0425]: cannot find value `x` in this scope<br>  --&gt; src/main.rs:3:5</pre>"
	got := (&Forge{}).CheckLog(context.Background(), "o/r", c)
	if !strings.Contains(got, "error[E0425]: cannot find value `x`") || !strings.Contains(got, "--> src/main.rs:3:5") || strings.Contains(got, "<pre>") {
		t.Fatalf("PaC check text not in the log: %q", got)
	}
}

// Issue #116: a worker that makes no change because the head already
// satisfies the task is not stuck: the decider verifies the claim, no person
// is pinged, and the ruling uses no decision.
func TestWorkerAlreadyDoneIsVerifiedNotEscalated(t *testing.T) {
	closeJSON := `{"decision":"CLOSE_ISSUE","close_reason":"completed","rationale":"Verified in README.md.","evidence":[{"kind":"file","ref":"README.md","claim":"the file"}]}`
	for _, shape := range []string{"direction", "review", "ci"} {
		t.Run(shape, func(t *testing.T) {
			plog := filepath.Join(t.TempDir(), "prompts")
			r := withDecider(newRig(t, "auto-merge", "PROMPT_LOG="+plog, "DECISION_JSON="+closeJSON))
			r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
			if shape != "direction" {
				r.tick(t) // opens the PR
				pr := r.fk.onlyPR()
				r.fk.checks[pr.Head.SHA] = "failure"
			}
			r.a.cfg.Agents["fake"].Env["WORKER_ALREADY_DONE"] = "1"
			if shape == "direction" {
				r.tick(t) // worker: no change, already done
				b := r.bead(t, 7)
				b.Direction, b.Decisions, b.BackoffUntil = "Do the thing.", 1, 0
				if err := r.a.store.Save(b); err != nil {
					t.Fatal(err)
				}
				r.clearBackoff(t)
				r.tick(t)
				r.verifyAlreadyDone(t, plog, 1)
				return
			}
			b := r.bead(t, 7)
			b.BackoffUntil, b.CIHandledSHA = 0, "none"
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
			r.tick(t) // worker: no change, already done
			if b := r.bead(t, 7); !strings.Contains(b.LastError, alreadyDoneMark) {
				t.Fatalf("claim not kept: %+v", b)
			}
			r.clearBackoff(t)
			r.tick(t)
			r.verifyAlreadyDone(t, plog, 0)
		})
	}
}

// Issue #317: a worker copies the final-message template, so a field that only
// the rules above it name is left out, and its claim reads as a stuck worker.
func TestWorkerTemplateListsEverySchemaField(t *testing.T) {
	_, tail, ok := strings.Cut(workerRules, "Your final message must be only this JSON object:")
	if !ok {
		t.Fatal("worker rules lack the final-message template")
	}
	var tmpl map[string]any
	if err := json.NewDecoder(strings.NewReader(tail)).Decode(&tmpl); err != nil {
		t.Fatalf("the template is not JSON: %v", err)
	}
	var schema struct {
		Properties map[string]any `json:"properties"`
	}
	if err := json.Unmarshal(workerSchema, &schema); err != nil {
		t.Fatal(err)
	}
	if _, ok := schema.Properties["already_done"]; !ok {
		t.Fatal("the worker schema lacks already_done")
	}
	for f := range schema.Properties {
		if _, ok := tmpl[f]; !ok {
			t.Errorf("the final-message template lacks %q", f)
		}
	}
	if tmpl["already_done"] == true {
		t.Error("the template must not claim already_done by default")
	}
}

func (r *rig) verifyAlreadyDone(t *testing.T, plog string, decisions int) {
	t.Helper()
	b := r.bead(t, 7)
	p, _ := os.ReadFile(plog)
	if b.Escalated || !strings.Contains(string(p), "WORKER CLAIM TO VERIFY") {
		t.Fatalf("escalated or decider not asked to verify: %+v\n%s", b, p)
	}
	if b.Decisions != decisions || b.Stage != StClosed {
		t.Fatalf("decisions %d (want %d), stage %s", b.Decisions, decisions, b.Stage)
	}
}

// A fix round for a Pipelines-as-Code check shows the worker the check's
// output text, fenced inside <untrusted>, and points at .tekton/, not
// .github/workflows.
func TestWorkerPromptCIFixPaCCheck(t *testing.T) {
	r := newRig(t, "advisory")
	var c CheckRun
	c.Name = "Pipelines as Code CI / x"
	c.Conclusion = "failure"
	c.App = &struct {
		ID   int64  `json:"id"`
		Slug string `json:"slug"`
	}{ID: 6177391, Slug: "konflux-utah"}
	c.Output.Summary = "failed"
	c.Output.Text = strings.Repeat("x", 50000) + "<pre>PACMARKER-7f3 ``` boom</pre>"
	ro := &Roles{cfg: r.a.cfg, forge: r.a.forge, store: r.a.store}
	p, err := ro.workerPrompt(context.Background(), &Bead{Repo: "o/r"}, &Issue{Number: 1, Title: "t"}, &PRState{PR: PR{Number: 2}}, &Feedback{Why: "ci", Checks: []CheckRun{c}}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	i := strings.Index(p, "Failing CI")
	if i < 0 {
		t.Fatal("no CI section")
	}
	sec := p[i:]
	m := strings.Index(sec, "PACMARKER-7f3")
	u := strings.Index(sec, "<untrusted>")
	if m < 0 || u < 0 || u > m || m > strings.LastIndex(sec, "</untrusted>") {
		t.Fatalf("marker not inside <untrusted>: %q", sec[:min(len(sec), 600)])
	}
	if strings.Contains(sec, "``` boom") || len(p) > 40000 {
		t.Fatalf("not fenced or not bounded (%d bytes)", len(p))
	}
	if !strings.Contains(sec, ".tekton") {
		t.Fatal("no pointer to .tekton/")
	}
	if strings.Contains(sec, "find the failing step in .github/workflows") {
		t.Fatal("still points at .github/workflows")
	}
}

func TestRejectedNoteForRefusedRerun(t *testing.T) {
	err := fmt.Errorf("%w: re-run of %s was refused by GitHub: %s", errRerunRefused, "check.yml", `{"message":"This workflow run cannot be retried"}`)
	last := fmt.Sprintf("%s%d): %s", evidenceRejectMark, 1, err.Error())
	note := rejectedNote(last)
	if !strings.Contains(note, "Asking for the same re-run again will be refused again") {
		t.Errorf("note lacks the refused-re-run text: %q", note)
	}
	if strings.Contains(note, "Your last ruling was a RUN that hive-lite refused") {
		t.Errorf("older run-refused branch matched first: %q", note)
	}
}

// Actions job logs prefix every line with a timestamp.
func TestFailureExcerptTimestampedLog(t *testing.T) {
	var sb strings.Builder
	ts := func(s string) { sb.WriteString("2026-12-20T02:37:00.1234567Z " + s + "\n") }
	for i := 0; i < 300; i++ {
		ts(fmt.Sprintf("> Task :compile%d", i))
	}
	ts("* What went wrong:")
	ts("> The following files had format violations:")
	ts("  Run './gradlew spotlessApply' to fix all violations.")
	ts("")
	ts("* Try:")
	ts("> Run with --stacktrace option to get the stack trace.")
	for i := 0; i < 300; i++ {
		ts(fmt.Sprintf("cleanup %d", i))
	}
	got := failureExcerpt(sb.String(), 2500)
	if !strings.Contains(got, "spotlessApply") || strings.Contains(got, "--stacktrace") || len(got) > 2500 {
		t.Fatalf("gradle block wrong (len %d):\n%s", len(got), got)
	}
	sb.Reset()
	for i := 0; i < 50; i++ {
		ts("noise")
	}
	ts("=== short test summary info ===")
	ts("FAILED tests/a.py::t - boom")
	ts("=== 1 failed in 0.1s ===")
	ts("mid")
	ts("after-block-line")
	for i := 0; i < 500; i++ {
		ts("cleanup")
	}
	got = failureExcerpt(sb.String(), 2500)
	if !strings.Contains(got, "FAILED tests/a.py::t - boom") || strings.Contains(got, "after-block-line") {
		t.Fatalf("pytest block wrong:\n%s", got)
	}
}

func TestFailureExcerptManyMarkersWithinBudget(t *testing.T) {
	var sb strings.Builder
	for i := 0; i < 400; i++ {
		fmt.Fprintf(&sb, "error: problem %d\n", i)
		for j := 0; j < 6; j++ {
			sb.WriteString("noise\n")
		}
	}
	if got := failureExcerpt(sb.String(), 2500); len(got) > 2500 {
		t.Fatalf("over budget: %d", len(got))
	}
}

// Every new escalation is one log line naming who it is for, so escalations
// per hour can be counted from a spoke's log; an escalation that is already
// on the issue logs nothing more.
func TestEscalationLogsOneLine(t *testing.T) {
	var buf syncBuf
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	r := withDecider(newRig(t, "auto-merge"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Body: "y", Labels: []Label{{"hive/actionable"}}}
	b, _ := r.a.store.Ensure("o/r", 7, "x", "u")
	r.a.gov.escalate(context.Background(), b, "3 fix rounds did not converge (last feedback: ci)")
	r.a.gov.escalate(context.Background(), b, "3 fix rounds did not converge (last feedback: ci)")
	r.a.gov.escalateWith(context.Background(), &Bead{ID: "o/r#8", Repo: "o/r", Issue: 8}, whoOwner, "secret needed", "", false)
	out := buf.String()
	if n := strings.Count(out, "o/r#7: needs an operator: 3 fix rounds did not converge"); n != 1 {
		t.Fatalf("%d operator lines, want 1:\n%s", n, out)
	}
	if !strings.Contains(out, "o/r#8: needs the owner: secret needed") {
		t.Fatalf("no owner line:\n%s", out)
	}
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// A Pipelines-as-Code check the cluster cancelled or timed out tested
// nothing: hive-lite posts /retest once per head instead of a fix round
// (24 items got no-change fix rounds for it on 2026-12-20, most then
// escalated). A second infra failure on the head goes to the decider; a
// real PaC failure still gets a fix round.
func TestPaCInfraFailureRetestsOncePerHead(t *testing.T) {
	for _, state := range []string{"pac-cancelled", "pac-evicted"} {
		t.Run(state, func(t *testing.T) {
			r := withDecider(newRig(t, "auto-merge"))
			r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
			r.tick(t)
			r.fk.syncHeads(t, r.remote, state)
			pr := r.fk.onlyPR().Number
			r.tick(t)
			if got := comments(r, pr); strings.Count(got, "/retest tunaos-lint") != 1 {
				t.Fatalf("want one /retest on the PR, got %q", got)
			}
			if b := r.bead(t, 8); b.Retries != 0 || b.Stage == StFixing || b.Decisions != 0 {
				t.Fatalf("an infra failure spent a fix round or a ruling: %+v", b)
			}
			r.tick(t) // the re-run ended the same way: the decider, not a second /retest
			if got := comments(r, pr); strings.Count(got, "/retest") != 1 {
				t.Fatalf("re-ran twice on one head: %q", got)
			}
			if b := r.bead(t, 8); b.Retries != 0 || b.Decisions != 1 {
				t.Fatalf("a second infra failure was not ruled on: %+v", b)
			}
		})
	}
	t.Run("real failure", func(t *testing.T) {
		r := withDecider(newRig(t, "auto-merge"))
		r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
		r.tick(t)
		r.fk.syncHeads(t, r.remote, "pac-old")
		r.tick(t)
		if got := comments(r, r.fk.onlyPR().Number); strings.Contains(got, "/retest") {
			t.Fatalf("re-ran a real failure: %q", got)
		}
		if b := r.bead(t, 8); b.Retries != 1 {
			t.Fatalf("a real PaC failure got no fix round: %+v", b)
		}
	})
}

// ActionableIssues must return an issue labelled only by intake
// (intake.actionable_label), and an issue with both labels once.
func TestActionableIssuesAcceptsIntakeLabel(t *testing.T) {
	r := newRig(t, "pr-hold")
	r.fk.issues[1] = &Issue{Number: 1, Title: "intake only", Labels: []Label{{Name: r.a.cfg.Intake.Actionable}}}
	r.fk.issues[2] = &Issue{Number: 2, Title: "feeder only", Labels: []Label{{Name: r.a.cfg.Labels.Actionable}}}
	r.fk.issues[3] = &Issue{Number: 3, Title: "both", Labels: []Label{{Name: r.a.cfg.Labels.Actionable}, {Name: r.a.cfg.Intake.Actionable}}}
	r.fk.issues[4] = &Issue{Number: 4, Title: "neither"}
	if r.a.cfg.Intake.Actionable == r.a.cfg.Labels.Actionable {
		t.Fatal("test needs two different labels")
	}
	got, err := r.a.forge.ActionableIssues(context.Background(), "o/r")
	if err != nil {
		t.Fatal(err)
	}
	n := map[int]int{}
	for _, i := range got {
		n[i.Number]++
	}
	if len(n) != 3 || n[1] != 1 || n[2] != 1 || n[3] != 1 {
		t.Fatalf("got %v, want 1,2,3 once each", n)
	}
}

// With intake off, the default stage/010-actionable (another hive's label)
// admits nothing (#297). An explicit label, or intake on, still admits it. What
// the plumber files is admitted in every case.
func TestAdmissionLabelsFollowIntake(t *testing.T) {
	const own, stage = "hive-lite/actionable", "stage/010-actionable"
	base := "[labels]\nactionable = \"" + own + "\"\n"
	for _, tc := range []struct {
		name, toml string
		stageToo   bool
	}{
		{"no intake section", base, false},
		{"intake section, nothing on", base + "[intake]\nparallel = 1\n", false},
		{"explicit label", base + "[intake]\nactionable_label = \"" + stage + "\"\n", true},
		{"triage", base + "[intake]\ntriage = true\n", true},
		{"scans", base + "[intake]\nscan_hours = 24\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var c Config
			if _, err := toml.Decode(tc.toml, &c); err != nil {
				t.Fatal(err)
			}
			c.defaults()
			plumb := `{"issue":true,"fingerprint":"x-1","title":"filed by the plumber","body":"b"}`
			r := withDecider(newRig(t, "pr-hold", "PLUMBER_JSON="+plumb))
			r.a.cfg.Labels, r.a.cfg.Intake = c.Labels, c.Intake
			r.fk.issues[1] = &Issue{Number: 1, Title: "own", Labels: []Label{{Name: own}}}
			r.fk.issues[2] = &Issue{Number: 2, Title: "stage only", Labels: []Label{{Name: stage}}}
			admitted := func() map[string]bool {
				t.Helper()
				got, err := r.a.forge.ActionableIssues(context.Background(), "o/r")
				if err != nil {
					t.Fatal(err)
				}
				m := map[string]bool{}
				for _, i := range got {
					m[i.Title] = true
				}
				return m
			}
			if m := admitted(); !m["own"] || m["stage only"] != tc.stageToo {
				t.Fatalf("admitted %v, want own, and stage only = %v", m, tc.stageToo)
			}

			lg := filepath.Join(t.TempDir(), "spoke.log")
			stamp := time.Now().UTC().Add(-time.Hour).Format("2006/01/02 15:04:05")
			os.WriteFile(lg, []byte(stamp+" o/r#1: worker failed: github: HTTP 422\n"+stamp+" o/r#2: worker failed: github: HTTP 422\n"), 0o644)
			r.a.cfg.Plumber.Repo, r.a.cfg.Plumber.Logs = "o/r", []string{lg}
			p := &Plumber{cfg: r.a.cfg, store: r.a.store, forge: r.a.forge, roles: r.a.roles}
			if err := p.Run(context.Background()); err != nil {
				t.Fatal(err)
			}
			if m := admitted(); !m["filed by the plumber"] {
				t.Fatalf("the plumber's issue is not admitted: %v", m)
			}
		})
	}
}

// A long cooldown parks an agent that may still work (agy-gemini, 2026-12-20:
// a 140h limit, yet runs kept succeeding). A cooled agent whose probe
// succeeds becomes ready; one whose probe hits the limit stays cooling.
func TestProbeClearsLongCooldown(t *testing.T) {
	for _, tc := range []struct {
		name, cmd string
		ready     bool
	}{
		{"works", `cat >/dev/null; echo '{"reply":"OK"}'`, true},
		{"limited", `cat >/dev/null; echo "usage limit reached. Resets in 16h"; exit 1`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			r.a.cfg.Agents["fake"].Cmd = []string{"sh", "-c", tc.cmd}
			until := time.Now().Add(140 * time.Hour)
			r.a.roles.cool["fake"] = until
			r.a.store.SetCooling("fake", until)
			r.a.roles.probeCooled(context.Background())
			if got := !r.a.roles.cooling("fake"); got != tc.ready {
				t.Fatalf("ready after probe = %v, want %v", got, tc.ready)
			}
			if got := len(r.a.store.Cooling()) == 0; got != tc.ready {
				t.Fatalf("store cleared = %v, want %v", got, tc.ready)
			}
			// at most one probe an hour
			r.a.roles.cool["fake"] = until
			r.a.store.SetCooling("fake", until)
			r.a.cfg.Agents["fake"].Cmd = []string{"sh", "-c", `cat >/dev/null; echo '{"reply":"OK"}'`}
			r.a.roles.probeCooled(context.Background())
			if !r.a.roles.cooling("fake") {
				t.Fatal("probed twice within an hour")
			}
		})
	}
}

func TestProbeSkipsShortCooldown(t *testing.T) {
	r := newRig(t, "auto-merge")
	until := time.Now().Add(30 * time.Minute)
	r.a.roles.cool["fake"] = until
	r.a.roles.probeCooled(context.Background())
	if !r.a.roles.cooling("fake") {
		t.Fatal("a short cooldown was probed")
	}
}

// GitHub refuses a merge over a required check while a newer run of the same
// name (another workflow's job, a re-run) is skipped or successful: the
// refusal is believed. installer#638 retried its merge 6 times and #625 5
// times on 2026-12-21 over a failed "Unit Tests (no display)" with a newer
// skipped twin; escape-hatch#487 7 times over a cancelled "e2e-proof-gate"
// with a newer successful twin.
func TestRefusedCheckRunsBelieveGitHubOverNewerTwins(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.checkRuns = map[string][]CheckRun{
		"a": {
			{ID: 1, Name: "Unit Tests (no display)", Status: "completed", Conclusion: "failure"},
			{ID: 2, Name: "Unit Tests (no display)", Status: "completed", Conclusion: "skipped"},
		},
		"b": {
			{ID: 1, Name: "e2e-proof-gate", Status: "completed", Conclusion: "cancelled"},
			{ID: 2, Name: "e2e-proof-gate", Status: "completed", Conclusion: "success"},
		},
		"c": {
			{ID: 1, Name: "test", Status: "completed", Conclusion: "cancelled"},
			{ID: 2, Name: "test", Status: "completed", Conclusion: "failure"},
		},
	}
	ctx := context.Background()
	for sha, want := range map[string]string{"a": "failure", "b": "cancelled", "c": "failure"} {
		failed, pending, err := r.a.gov.refusedCheckRuns(ctx, "o/r", sha, []string{"Unit Tests (no display)", "e2e-proof-gate", "test"})
		if err != nil || pending || len(failed) != 1 || failed[0].Conclusion != want {
			t.Errorf("%s: failed %+v pending %v err %v, want one %s", sha, failed, pending, err, want)
		}
	}
}

// noChangeAfterDirect is a PR whose Pipelines-as-Code check failed, whose CI
// fix round changed nothing, and whose worker then changed nothing again under
// the decider's DIRECT ruling at the same head.
func noChangeAfterDirect(t *testing.T, workerEnv ...string) *rig {
	t.Helper()
	r := withDecider(newRig(t, "auto-merge"))
	r.pushToMain(t, ".tekton/lint.yaml", "kind: PipelineRun\nmetadata:\n  name: tunaos-lint\nspec: {}")
	r.pushToMain(t, ".github/workflows/ci.yml", "on:\n  pull_request:\n  push:\n    branches: [main]\njobs: {}")
	r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "pac-old")
	for _, k := range workerEnv {
		r.a.cfg.Agents["fake"].Env[k] = "1"
	}
	r.tick(t) // CI fix round: no change
	r.clearBackoff(t)
	r.tick(t) // decider: DIRECT
	if b := r.bead(t, 8); b.Decisions != 1 || !b.DirectionPending {
		t.Fatalf("no DIRECT ruling after the first no-change round: %+v", b)
	}
	r.tick(t) // the ruling's round: no change, same head
	if b := r.bead(t, 8); b.Retries != 1 || !strings.Contains(b.LastError, errNoChange.Error()) {
		t.Fatalf("the ruling's round did not end without a change: %+v", b)
	}
	return r
}

func roleRuns(t *testing.T, r *rig, role string) int {
	t.Helper()
	runs, err := r.a.store.Runs(100)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, x := range runs {
		if x.Role == role {
			n++
		}
	}
	return n
}

// hive-lite#249: five gtk-office-suite PRs with a red Pipelines-as-Code check
// the diff could not cause went DIRECT, no change, DIRECT, no change until an
// operator got them. A DIRECT whose round changed nothing is not followed by
// another at that head; the decider is asked again and RUN re-runs the check.
func TestNoChangeAfterDirectIsNotDirectedAgain(t *testing.T) {
	const retest = `{"decision":"RUN","run":{"workflow":".tekton/lint.yaml","dispatch":false},"rationale":"The diff cannot cause it: re-run the check.","evidence":[{"kind":"file","ref":"README.md","claim":"the changed file"}]}`
	for name, env := range map[string][]string{
		"no change":    {"WORKER_NOCHANGE", "WORKER_NOCHANGE_ALWAYS"},
		"already done": {"WORKER_ALREADY_DONE"},
	} {
		t.Run(name+", then RUN", func(t *testing.T) {
			r := noChangeAfterDirect(t, env...)
			workers := roleRuns(t, r, "worker")
			r.clearBackoff(t)
			r.tick(t) // decider: DIRECT again, refused
			b := r.bead(t, 8)
			if b.Decisions != 1 || b.DecideWhy == "" || b.Stage != StNeedsHuman || b.Escalated {
				t.Fatalf("a second DIRECT at the same head went through: %+v", b)
			}
			if note := rejectedNote(b.LastError); !strings.Contains(note, "DIRECT") || !strings.Contains(note, "RUN") {
				t.Fatalf("the decider is not told why, or what to rule instead: %q", note)
			}
			r.a.cfg.Agents["judge"].Env["DECISION_JSON"] = retest
			r.clearBackoff(t)
			r.tick(t) // decider: RUN
			b = r.bead(t, 8)
			if b.LastError != "waiting for the re-run of .tekton/lint.yaml" || b.Escalated || b.Decisions != 1 || b.RunsUsed != 1 || b.RunsTotal != 1 {
				t.Fatalf("not waiting for the re-run: %+v", b)
			}
			if got := comments(r, b.PR); strings.Count(got, "/retest tunaos-lint") != 1 {
				t.Fatalf("want one /retest on the PR, got %q", got)
			}
			if n := roleRuns(t, r, "worker"); n != workers {
				t.Fatalf("%d more worker runs at the same head", n-workers)
			}
		})
	}
	t.Run("only DIRECT: a person, no worker", func(t *testing.T) {
		r := noChangeAfterDirect(t, "WORKER_NOCHANGE", "WORKER_NOCHANGE_ALWAYS")
		workers := roleRuns(t, r, "worker")
		for i := 0; i < 8; i++ {
			r.clearBackoff(t)
			r.tick(t)
		}
		if b := r.bead(t, 8); !b.Escalated || roleRuns(t, r, "worker") != workers || roleRuns(t, r, "decider") != 1+maxDeciderRejections {
			t.Fatalf("still looping: %d worker runs, want %d; %d decider runs; %+v", roleRuns(t, r, "worker"), workers, roleRuns(t, r, "decider"), b)
		}
	})
	t.Run("a new head may be directed", func(t *testing.T) {
		r := noChangeAfterDirect(t, "WORKER_NOCHANGE", "WORKER_NOCHANGE_ALWAYS")
		r.clearBackoff(t)
		r.tick(t) // refused at the old head
		dir := filepath.Join(t.TempDir(), "human")
		sh(t, filepath.Dir(dir), "git", "clone", "-q", "-b", "hive-lite/8", r.remote, dir)
		sh(t, dir, "git", "-c", "user.name=h", "-c", "user.email=h@h", "commit", "-q", "--allow-empty", "-m", "push")
		sh(t, dir, "git", "push", "-q", "origin", "hive-lite/8")
		r.fk.syncHeads(t, r.remote, "pac-old")
		r.clearBackoff(t)
		r.tick(t)
		if b := r.bead(t, 8); b.Decisions != 2 || !b.DirectionPending {
			t.Fatalf("DIRECT refused on a new head: %+v", b)
		}
	})
	t.Run("GitHub refused the re-run", func(t *testing.T) {
		r := noChangeAfterDirect(t, "WORKER_NOCHANGE", "WORKER_NOCHANGE_ALWAYS")
		r.clearBackoff(t)
		r.tick(t) // refused; the decider then tried a rerun that GitHub refuses
		b := r.bead(t, 8)
		b.LastError = evidenceRejectMark + "2): " + errRerunRefused.Error() + ": re-run of ci.yml was refused by GitHub: cannot be retried"
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
		r.clearBackoff(t)
		r.tick(t)
		if b := r.bead(t, 8); b.Decisions != 2 || !b.DirectionPending {
			t.Fatalf("no way left to start CI again: %+v", b)
		}
	})
}

// hive-lite#301: the refusal of another DIRECT lived in the text of the
// question, which the end of a RUN or a WAIT_UNTIL rewrites, so the next DIRECT
// at the same head bought one more worker round with nothing to do.
func TestDirectStaysRefusedAtTheHeadAfterOtherRulings(t *testing.T) {
	const evidence = `"evidence":[{"kind":"file","ref":"README.md","claim":"the changed file"}]}`
	rule := func(t *testing.T, r *rig, decision string) *Bead {
		t.Helper()
		if decision == "" {
			delete(r.a.cfg.Agents["judge"].Env, "DECISION_JSON") // the fake's default: DIRECT
		} else {
			r.a.cfg.Agents["judge"].Env["DECISION_JSON"] = decision
		}
		r.clearBackoff(t)
		r.tick(t)
		return r.bead(t, 8)
	}
	start := func(t *testing.T) (*rig, int) {
		r := noChangeAfterDirect(t, "WORKER_NOCHANGE", "WORKER_NOCHANGE_ALWAYS")
		return r, roleRuns(t, r, "worker")
	}
	run := func(t *testing.T, r *rig) {
		t.Helper()
		old := time.Now().Add(-20 * time.Minute).UTC().Format(time.RFC3339)
		r.fk.runs = []WorkflowRun{{ID: 42, Status: "in_progress", Event: "pull_request", RunAttempt: 1, CreatedAt: old}}
		b := rule(t, r, `{"decision":"RUN","run":{"workflow":"ci.yml","ref":"hive-lite/8","dispatch":false},"rationale":"Wait for CI.",`+evidence)
		if b.Plumb == "" || b.RunsUsed != 1 {
			t.Fatalf("no RUN under way: %+v", b)
		}
		r.fk.runs[0].Status, r.fk.runs[0].Conclusion = "completed", "failure"
	}
	refused := func(t *testing.T, r *rig, b *Bead, workers int, why string) {
		t.Helper()
		if b.Decisions != 1 || b.Stage != StNeedsHuman || b.Escalated || !strings.Contains(b.DecideWhy, why) || !strings.Contains(b.LastError, directRefused) {
			t.Fatalf("DIRECT at the same head was not refused at no ruling: %+v", b)
		}
		if note := rejectedNote(b.LastError); !strings.Contains(note, "A DIRECT ruling was refused") {
			t.Fatalf("the decider is not told why: %q", note)
		}
		if n := roleRuns(t, r, "worker"); n != workers {
			t.Fatalf("%d more worker runs at the same head", n-workers)
		}
	}
	t.Run("RUN", func(t *testing.T) {
		r, workers := start(t)
		run(t, r)
		log := filepath.Join(t.TempDir(), "prompts")
		r.a.cfg.Agents["judge"].Env["PROMPT_LOG"] = log
		refused(t, r, rule(t, r, ""), workers, "the ci.yml run you asked for") // the run ends: DIRECT
		if p, err := os.ReadFile(log); err != nil || !strings.Contains(string(p), "another DIRECT at this head is refused") {
			t.Fatalf("the decider is not told before it rules (%v): %s", err, p)
		}
		refused(t, r, rule(t, r, ""), workers, "the ci.yml run you asked for") // asked again: DIRECT
	})
	t.Run("WAIT_UNTIL", func(t *testing.T) {
		r, workers := start(t)
		b := rule(t, r, fmt.Sprintf(`{"decision":"WAIT_UNTIL","until":%q,"then":"look at CI","rationale":"Wait.",`+evidence, time.Now().Add(48*time.Hour).UTC().Format(time.RFC3339)))
		if b.Stage != StWaiting {
			t.Fatalf("not waiting: %+v", b)
		}
		b.WaitUntil = time.Now().Unix() - 1
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
		refused(t, r, rule(t, r, ""), workers, "check what you noted")
	})
	t.Run("rejected evidence", func(t *testing.T) {
		r, workers := start(t)
		run(t, r)
		b := rule(t, r, `{"decision":"CLOSE_ISSUE","close_reason":"completed","rationale":"Done.","evidence":[{"kind":"file","ref":"no/such/file","claim":"x"}]}`)
		if evidenceRejections(b.LastError) != 1 {
			t.Fatalf("the evidence was not rejected: %+v", b)
		}
		refused(t, r, rule(t, r, ""), workers, "the ci.yml run you asked for")
	})
	t.Run("a person takes the label off: DIRECT again", func(t *testing.T) {
		r, _ := start(t)
		run(t, r)
		var b *Bead
		for i := 0; i < maxDeciderRejections; i++ {
			b = rule(t, r, "")
		}
		if !b.Escalated {
			t.Fatalf("the refusals did not reach a person: %+v", b)
		}
		r.fk.mu.Lock()
		r.fk.issues[8].Labels = []Label{{"hive/actionable"}}
		r.fk.mu.Unlock()
		if b = rule(t, r, ""); b.Decisions != 2 || !b.DirectionPending {
			t.Fatalf("DIRECT still refused after a person's reset: %+v", b)
		}
	})
	t.Run("a person answers: DIRECT again", func(t *testing.T) {
		r, _ := start(t)
		run(t, r)
		for i := 0; i < maxDeciderRejections; i++ {
			rule(t, r, "")
		}
		r.a.cfg.Governor.Maintainer = "boss"
		r.fk.mu.Lock()
		at := time.Now().Add(10 * time.Minute)
		c := Comment{ID: 99, Body: "Try it once more.", CreatedAt: at, AuthorAssociation: "OWNER"}
		c.User.Login = "boss"
		r.fk.comments[8] = append(r.fk.comments[8], c)
		r.fk.issues[8].UpdatedAt = at.UTC().Format(time.RFC3339)
		r.fk.mu.Unlock()
		if b := rule(t, r, ""); b.Decisions != 1 || !b.DirectionPending || b.Escalated {
			t.Fatalf("DIRECT still refused after a person's answer: %+v", b)
		}
	})
}

// hive-lite#256: two gtk-office-suite PRs whose red check was a
// Pipelines-as-Code one were parked by a RUN that waited for ci.yml on the
// PR's head, where its run had finished and only a push starts another: 26
// hours of waiting for nothing. Such a wait is refused, at no ruling.
func TestWaitForARunThatNothingStartsIsRefused(t *testing.T) {
	wait := func(ref string) string {
		return fmt.Sprintf(`{"decision":"RUN","run":{"workflow":"ci.yml","ref":%q,"dispatch":false},"rationale":"Wait for CI.","evidence":[{"kind":"file","ref":"README.md","claim":"the changed file"}]}`, ref)
	}
	old := time.Now().Add(-20 * time.Minute).UTC().Format(time.RFC3339)
	rule := func(t *testing.T, ref, status string) *rig {
		t.Helper()
		r := noChangeAfterDirect(t, "WORKER_NOCHANGE", "WORKER_NOCHANGE_ALWAYS")
		r.fk.runs = []WorkflowRun{{ID: 42, Status: status, Event: "pull_request", RunAttempt: 1, CreatedAt: old}}
		if status == "completed" {
			r.fk.runs[0].Conclusion = "success"
		}
		r.a.cfg.Agents["judge"].Env["DECISION_JSON"] = wait(ref)
		r.clearBackoff(t)
		r.tick(t)
		return r
	}
	t.Run("finished on the PR head: refused", func(t *testing.T) {
		r := rule(t, "hive-lite/8", "completed")
		b := r.bead(t, 8)
		if b.Plumb != "" || b.Decisions != 1 || b.RunsUsed != 0 || b.RunsTotal != 0 || b.Escalated || b.DecideWhy == "" {
			t.Fatalf("parked on a run that nothing starts, or the refusal cost a ruling: %+v", b)
		}
		note := rejectedNote(b.LastError)
		for _, want := range []string{"no run of ci.yml is in progress", "only with a new push", `"rerun": true`, ".tekton/"} {
			if !strings.Contains(note, want) {
				t.Errorf("the decider is not told %q: %q", want, note)
			}
		}
		for i := 1; i < maxDeciderRejections; i++ {
			r.clearBackoff(t)
			r.tick(t)
		}
		if b := r.bead(t, 8); !b.Escalated || b.Decisions != 1 {
			t.Fatalf("the refusals are not bounded: %+v", b)
		}
	})
	t.Run("in progress on the PR head: waits and reports it", func(t *testing.T) {
		r := rule(t, "hive-lite/8", "in_progress")
		r.clearBackoff(t)
		r.tick(t)
		b := r.bead(t, 8)
		if !strings.Contains(b.Plumb, `"run_id":42`) || b.RunsUsed != 1 {
			t.Fatalf("not waiting for the run in progress: %+v", b)
		}
		r.fk.runs[0].Status, r.fk.runs[0].Conclusion = "completed", "failure"
		b.BackoffUntil = 0
		if _, ok := r.a.gov.followRun(context.Background(), b, r.fk.issues[8], nil); !ok || !strings.Contains(b.DecideWhy, "run 42") || !strings.Contains(b.DecideWhy, "finished: failure") {
			t.Fatalf("the run's result did not reach the decider: %+v", b)
		}
	})
	t.Run("the default branch: waits for the next one", func(t *testing.T) {
		if b := rule(t, "main", "completed").bead(t, 8); b.Plumb == "" || b.LastError != "waiting for a run of ci.yml" || strings.Contains(b.Plumb, "run_id") {
			t.Fatalf("a wait for the next run on main was refused, or took the finished one: %+v", b)
		}
	})
	// The run was created 20 minutes before the ruling and ends before the
	// first look at it: by then only its id tells it from an older one.
	for _, ref := range []string{"hive-lite/8", "main"} {
		t.Run("ends before the first look on "+ref+": reported", func(t *testing.T) {
			r := rule(t, ref, "in_progress")
			r.fk.runs[0].Status, r.fk.runs[0].Conclusion = "completed", "failure"
			b := r.bead(t, 8)
			b.BackoffUntil = 0
			if _, ok := r.a.gov.followRun(context.Background(), b, r.fk.issues[8], nil); !ok || !strings.Contains(b.DecideWhy, "run 42") || !strings.Contains(b.DecideWhy, "finished: failure") {
				t.Fatalf("the result of the run waited for is lost: %+v", b)
			}
		})
	}
	t.Run("never run on the PR head: refused", func(t *testing.T) {
		r := noChangeAfterDirect(t, "WORKER_NOCHANGE", "WORKER_NOCHANGE_ALWAYS")
		r.fk.noRuns = true
		r.a.cfg.Agents["judge"].Env["DECISION_JSON"] = wait("hive-lite/8")
		r.clearBackoff(t)
		r.tick(t)
		if b := r.bead(t, 8); b.Plumb != "" || b.Decisions != 1 || !strings.Contains(b.LastError, noRunToWait) {
			t.Fatalf("a wait for a workflow GitHub never ran: %+v", b)
		}
	})
	t.Run("the lookup fails: an outage, ruled on again", func(t *testing.T) {
		r := noChangeAfterDirect(t, "WORKER_NOCHANGE", "WORKER_NOCHANGE_ALWAYS")
		r.fk.runs = []WorkflowRun{{ID: 42, Status: "in_progress", Event: "pull_request", RunAttempt: 1, CreatedAt: old}}
		r.fk.runsErr = true
		r.a.cfg.Agents["judge"].Env["DECISION_JSON"] = wait("hive-lite/8")
		r.clearBackoff(t)
		r.tick(t)
		if b := r.bead(t, 8); b.Plumb != "" || b.Decisions != 1 || b.RunsTotal != 0 || b.Escalated || b.DecideWhy == "" {
			t.Fatalf("waiting without knowing for which run, or the outage cost a ruling: %+v", b)
		}
		r.fk.runsErr = false
		r.clearBackoff(t)
		r.tick(t)
		if b := r.bead(t, 8); !strings.Contains(b.Plumb, `"run_id":42`) {
			t.Fatalf("not waiting for the run once the lookup works: %+v", b)
		}
	})
}

// A wait on a PR's head that is already parked, or whose run ended before
// the first look, goes back after plumbStart; only the default branch, where
// a schedule or a merge starts the next run, is worth plumbWait.
func TestWaitOnAPRHeadEndsEarly(t *testing.T) {
	r := newRig(t, "auto-merge")
	old := time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339)
	r.fk.runs = []WorkflowRun{{ID: 42, Status: "completed", Conclusion: "success", Event: "pull_request", CreatedAt: old}}
	for _, tc := range []struct {
		ref  string
		age  time.Duration
		done bool
	}{
		{"hive-lite/7", plumbStart - time.Minute, false},
		{"hive-lite/7", plumbStart + time.Minute, true},
		{"main", plumbStart + time.Minute, false},
		{"main", plumbWait - time.Minute, false},
		{"main", plumbWait + time.Minute, true},
	} {
		p, _ := json.Marshal(plumbing{RunSpec: RunSpec{Workflow: "ci.yml", Ref: tc.ref}, Since: time.Now().Add(-tc.age).Unix()})
		b := &Bead{ID: beadID("o/r", 7), Repo: "o/r", Issue: 7, Stage: StNeedsHuman, RunsUsed: 1, Plumb: string(p)}
		_, done := r.a.gov.followRun(context.Background(), b, &Issue{Number: 7}, nil)
		if done != tc.done || (b.Plumb == "") != tc.done {
			t.Errorf("%s after %s: done %v, want %v: %+v", tc.ref, tc.age, done, tc.done, b)
		}
		if done && (b.RunsUsed != 1 || !strings.Contains(b.DecideWhy, "no run of ci.yml")) {
			t.Errorf("%s after %s: budget refreshed or no reason given: %+v", tc.ref, tc.age, b)
		}
	}
}

// A failed lookup of the default branch must not turn a wait on a PR's head
// into one on the default branch, nor the other way round: the PR says which
// it is, and without one the next poll asks again.
func TestWaitOnAPRHeadEndsEarlyWhenTheLookupFails(t *testing.T) {
	r := newRig(t, "auto-merge")
	pr := func(head, base string) *PRState {
		p := &PRState{}
		p.Number, p.Head.Ref, p.Base.Ref = 9, head, base
		return p
	}
	parked := func(ref string) *Bead {
		p, _ := json.Marshal(plumbing{RunSpec: RunSpec{Workflow: "ci.yml", Ref: ref}, Since: time.Now().Add(-plumbStart - time.Minute).Unix()})
		return &Bead{ID: beadID("o/r", 7), Repo: "o/r", Issue: 7, Stage: StNeedsHuman, RunsUsed: 1, Plumb: string(p)}
	}
	for _, tc := range []struct {
		name, ref string
		pr        *PRState
		done      bool
	}{
		{"the PR's head", "hive-lite/7", pr("hive-lite/7", "main"), true},
		{"the default branch", "main", pr("hive-lite/7", "main"), false},
		{"a fork's branch named like the base", "main", pr("main", "main"), false},
	} {
		r.fk.repoErr = true
		b := parked(tc.ref)
		if _, done := r.a.gov.followRun(context.Background(), b, &Issue{Number: 7}, tc.pr); done != tc.done || (b.Plumb == "") != tc.done {
			t.Errorf("%s: done %v, want %v: %+v", tc.name, done, tc.done, b)
		}
	}
	b := parked("hive-lite/7")
	if _, done := r.a.gov.followRun(context.Background(), b, &Issue{Number: 7}, nil); done {
		t.Fatalf("no PR and no default branch, yet the wait ended: %+v", b)
	}
	r.fk.repoErr, b.BackoffUntil = false, 0
	if _, done := r.a.gov.followRun(context.Background(), b, &Issue{Number: 7}, nil); !done {
		t.Fatalf("the next poll did not end the wait: %+v", b)
	}
	// GitHub answers 404 for a workflow it never ran: no run, not an outage
	r.fk.noRuns = true
	b = parked("hive-lite/7")
	if _, done := r.a.gov.followRun(context.Background(), b, &Issue{Number: 7}, nil); !done {
		t.Fatalf("still waiting for a workflow GitHub never ran: %+v", b)
	}
}

// RUN and WAIT_UNTIL use no ruling, and neither does checking a worker's
// "already done" claim: together they must not hand one back.
func TestRunOnAlreadyDoneClaimKeepsTheRulingCount(t *testing.T) {
	r := noChangeAfterDirect(t, "WORKER_ALREADY_DONE")
	r.a.cfg.Agents["judge"].Env["DECISION_JSON"] = fmt.Sprintf(`{"decision":"WAIT_UNTIL","until":%q,"then":"look again","rationale":"Wait.","evidence":[{"kind":"file","ref":"README.md","claim":"the changed file"}]}`,
		time.Now().Add(24*time.Hour).UTC().Format(time.RFC3339))
	r.clearBackoff(t)
	r.tick(t)
	if b := r.bead(t, 8); b.Stage != StWaiting || b.Decisions != 1 {
		t.Fatalf("want waiting with 1 ruling used: %+v", b)
	}
}

// Re-running a check is a RUN, not an operator's step, and a no-change report
// that leaves only a red check is not answered with DIRECT (hive-lite#249).
func TestDeciderRulesRerunChecksWithRun(t *testing.T) {
	_, operator, ok := strings.Cut(deciderRules, `"operator":`)
	operator, _, ok2 := strings.Cut(operator, "an admin merge")
	if !ok || !ok2 || strings.Contains(operator, "re-running") {
		t.Errorf("re-running checks is still an operator's step: %q", operator)
	}
	_, direct, _ := strings.Cut(deciderRules, "- DIRECT: ")
	direct, _, _ = strings.Cut(direct, "- MERGE: ")
	for _, want := range []string{"already holds", "rule RUN", `".tekton/<file>.yaml"`, `"rerun": true`, "not DIRECT"} {
		if !strings.Contains(direct, want) {
			t.Errorf("the DIRECT rule lacks %q:\n%s", want, direct)
		}
	}
}
