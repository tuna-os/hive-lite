package main

import (
	"archive/zip"
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakePR struct {
	PRState
	reviews []Review
	files   []string
	renamed map[string]string // a file's previous name
}

type fakeGH struct {
	private, noPrivate                         bool
	mu                                         sync.Mutex
	issues                                     map[int]*Issue
	prs                                        map[int]*fakePR
	listPRs                                    []PRState
	history                                    map[int]map[string]any // issue: what editedQuery answers
	comments                                   map[int][]Comment
	checks                                     map[string]string
	checkRuns                                  map[string][]CheckRun
	statuses                                   map[string][]commitStatus
	required                                   []string
	rulesErr                                   bool
	force422, listPRsErr, patchPRErr, rerun403 bool
	next                                       int
	writes                                     []string
	closed                                     map[int]string
	unlisted                                   map[int]bool // open, but missing from the issue list
	mq, noMergeCommit                          bool
	enqueueRefuse                              string
	ruleset                                    string
	merges                                     int
	conflict                                   bool
	unknown                                    int // this many reads of a PR answer "unknown" first
	archived                                   bool
	issuesOff                                  bool
	baseMoved                                  int
	headMoved                                  int
	queued                                     []string
	inQueue                                    map[int]bool
	dequeued                                   int
	parents                                    map[string]string
	onBase                                     map[string]bool
	queueEventsBy                              map[int][]map[string]any
	branchUpdates                              []int
	queueEvents                                []map[string]any
	queueEventsErr                             bool
	failPath                                   string            // GETs of paths ending so answer 502
	patchFail                                  string            // PATCHes of paths ending so answer 502
	mergeOnQueueAsk                            bool              // a PR merges as its queue state is asked
	issueErr                                   map[int]HTTPError // reads of these issues fail so
	messages                                   map[string]string // commit messages by SHA
	prCommits                                  map[int][]string  // the messages of each PR's commits
	dequeueErr, draftErr, readyErr             bool
	queueErr                                   bool
	timeline                                   map[int]string
	events                                     map[int][]map[string]any
	commitAt                                   map[string]time.Time
	touchOnUnlabel                             bool // removing a label changes updated_at
	runs                                       []WorkflowRun
	boards                                     []string
	fullName                                   string
	prAuthor                                   map[int]string
	minted                                     []map[string]any
	repos                                      map[string]*fakeGH
	jobs                                       map[int64][]map[string]any
	jobMade                                    map[int64]string
	jobLogs                                    map[int64]string
	cancel409                                  bool
	jobCode                                    int
	suites                                     map[int64]map[string]any
	mergeRefuse                                string
	refuseRetest                               bool
	commentID                                  int64
	edits                                      int
	behind                                     int
	updateRefuse                               bool
	updateFail                                 *HTTPError
	updated                                    map[string]bool
	removeLabelFailures                        int
	addLabelFailures, editFailures             int
	prErr                                      int
	compareFail                                bool
	baseFiles                                  []string
	checkText                                  string
	repoErr, runsErr                           bool
	runErr                                     bool
	noRuns                                     bool
	dispatchCode                               int
	checksErr                                  bool
	advisories                                 []map[string]any
	advisoryListCode, advisoryPostCode         int
	advisoryPatchCode                          int
	advisoryLost                               bool
	advisoryHidden                             bool
	tokenPerms                                 map[string]string
	dirs                                       map[string]bool
	issueListCode                              int
	failPage                                   string // this page of the open issues and PRs fails
	artifacts                                  map[int64][]map[string]any
	releases                                   map[string][]map[string]any
	blobs                                      map[string][]byte
	onEdit                                     func()
	onRefusal                                  func() // as ruleset refuses a merge, mu held
	bodyEdits                                  map[int][]time.Time
	editsErr, editsLost                        bool
	branches                                   []string            // besides main
	requiredOn                                 map[string][]string // required, for one branch
}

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
	if r.Method != "GET" && !strings.HasSuffix(p, "/access_tokens") {
		f.writes = append(f.writes, r.Method+" "+p)
	}
	seg := strings.Split(strings.Trim(p, "/"), "/")
	if n := len(seg); n > 3 && seg[0] == "commits" { // a branch name with a slash
		seg = []string{"commits", strings.Join(seg[1:n-1], "/"), seg[n-1]}
	}
	num := func(i int) int { n, _ := strconv.Atoi(seg[i]); return n }
	out := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	var in map[string]any
	_ = json.NewDecoder(r.Body).Decode(&in)
	// The admission check reads over GraphQL, so it is not one of the writes.
	if q, _ := in["query"].(string); p == "/graphql" || r.URL.Path == "/graphql" {
		if strings.Contains(q, "viewerDidAuthor") && len(f.writes) > 0 {
			f.writes = f.writes[:len(f.writes)-1]
		}
	}
	switch {
	case r.URL.Path == "/user" && r.Method == "GET":
		login, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer gh-")
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		out(map[string]string{"login": login})
	case r.URL.Path == "/app" && r.Method == "GET":
		out(map[string]string{"slug": "hive-lite"})
	case f.repoErr && p == "" || f.runsErr && strings.HasPrefix(p, "/actions/workflows/") && seg[len(seg)-1] == "runs":
		w.Header().Set("X-RateLimit-Remaining", "4000")
		http.Error(w, `{"message":"try again"}`, 403)
	case f.noRuns && strings.HasPrefix(p, "/actions/workflows/") && seg[len(seg)-1] == "runs":
		http.Error(w, `{"message":"Not Found"}`, 404)
	case p == "" && r.Method == "GET":
		meta := map[string]any{"default_branch": "main", "full_name": cmp.Or(f.fullName, repo), "private": f.private, "allow_merge_commit": !f.noMergeCommit}
		if f.noPrivate {
			delete(meta, "private")
		}
		out(meta)
	case f.dispatchCode != 0 && len(seg) == 4 && seg[0] == "actions" && seg[1] == "workflows" && seg[3] == "dispatches":
		w.Header().Set("X-RateLimit-Remaining", "4000")
		http.Error(w, `{"message":"no"}`, f.dispatchCode)
	case f.checksErr && len(seg) == 3 && seg[0] == "commits" && seg[2] == "check-runs":
		http.Error(w, `{"message":"bad gateway"}`, 502)
	case f.patchFail != "" && r.Method == "PATCH" && strings.HasSuffix(p, f.patchFail):
		http.Error(w, `{"message":"bad gateway"}`, 502)
	case f.failPath != "" && r.Method == "GET" && strings.HasSuffix(p, f.failPath):
		http.Error(w, `{"message":"bad gateway"}`, 502)
	case len(seg) == 3 && seg[0] == "pulls" && seg[2] == "commits" && r.Method == "GET":
		list := []any{}
		for _, m := range f.prCommits[num(1)] {
			list = append(list, map[string]any{"commit": fakeCommit(m, nil)})
		}
		out(list)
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
	case f.artifacts != nil && len(seg) == 4 && seg[0] == "actions" && seg[1] == "runs" && seg[3] == "artifacts":
		id, _ := strconv.ParseInt(seg[2], 10, 64)
		if f.artifacts[id] == nil {
			http.Error(w, `{"message":"Not Found"}`, 404)
			return
		}
		out(map[string]any{"artifacts": paged(r.URL.Query(), f.artifacts[id])})
	case len(seg) == 3 && seg[0] == "releases" && seg[1] == "tags" && f.releases[seg[2]] != nil:
		out(map[string]any{"id": 77, "tag_name": seg[2]})
	case len(seg) == 3 && seg[0] == "releases" && seg[1] == "77" && seg[2] == "assets":
		for _, as := range f.releases {
			out(paged(r.URL.Query(), as))
		}
	case f.blobs[p] != nil:
		_, _ = w.Write(f.blobs[p])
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
		id, _ := strconv.ParseInt(seg[2], 10, 64)
		_, _ = w.Write([]byte(cmp.Or(f.jobLogs[id], "step 3: assertion failed: wanted green")))
	case len(seg) == 4 && seg[0] == "actions" && seg[1] == "runs" && seg[3] == "rerun-failed-jobs":
		if f.rerun403 {
			w.Header().Set("X-RateLimit-Remaining", "4000")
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
	case len(seg) >= 3 && seg[0] == "rules" && seg[1] == "branches":
		if f.rulesErr {
			http.Error(w, `{"message":"boom"}`, 500)
			return
		}
		rules := []map[string]any{}
		required := f.required
		if on, ok := f.requiredOn[strings.Join(seg[2:], "/")]; ok {
			required = on
		}
		if len(required) > 0 {
			var cs []map[string]string
			for _, c := range required {
				cs = append(cs, map[string]string{"context": c})
			}
			rules = append(rules, map[string]any{"type": "required_status_checks", "parameters": map[string]any{"required_status_checks": cs}})
		}
		out(rules)
	case len(seg) >= 2 && seg[0] == "branches" && r.Method == "GET":
		name := strings.Join(seg[1:], "/")
		if name != "main" && !slices.Contains(f.branches, name) {
			http.Error(w, `{"message":"Branch not found"}`, 404)
			return
		}
		out(map[string]any{"name": name, "protected": false})
	case p == "/issues" && r.Method == "POST" && f.archived:
		w.Header().Set("X-RateLimit-Remaining", "4000")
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
		if f.history == nil {
			f.history = map[int]map[string]any{}
		}
		f.history[is.Number] = hiveWrote()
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
		w.Header().Set("X-RateLimit-Remaining", "4000")
		b, _ := json.Marshal(in)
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
	case len(seg) == 2 && seg[0] == "security-advisories":
		i := slices.IndexFunc(f.advisories, func(a map[string]any) bool { return a["ghsa_id"] == seg[1] })
		switch {
		case i < 0:
			w.WriteHeader(http.StatusNotFound)
			return
		case r.Method == "PATCH" && f.advisoryPatchCode != 0:
			b, _ := json.Marshal(in)
			w.WriteHeader(f.advisoryPatchCode)
			out(map[string]string{"message": "refused: " + string(b)})
			return
		case r.Method == "PATCH":
			if _, ok := in["severity"]; ok {
				delete(f.advisories[i], "cvss_vector_string")
			}
			maps.Copy(f.advisories[i], in)
		}
		out(f.advisories[i])
	case p == "/issues" && r.Method == "GET" && r.URL.Query().Get("state") == "all":
		if f.issueListCode != 0 {
			w.WriteHeader(f.issueListCode)
			return
		}
		all := []Issue{}
		for _, n := range slices.Sorted(maps.Keys(f.issues)) {
			is := *f.issues[n]
			is.State = "open"
			if reason, closed := f.closed[n]; closed {
				is.State, is.StateReason = "closed", reason
			}
			all = append(all, is)
		}
		linked(w, r, all)
	case p == "/issues" && r.Method == "GET":
		l := []Issue{}
		want := r.URL.Query().Get("labels")
		if page := r.URL.Query().Get("page"); f.failPage != "" && page == f.failPage {
			http.Error(w, `{"message":"boom"}`, 500)
			return
		}
		for _, n := range slices.Backward(slices.Sorted(maps.Keys(f.issues))) {
			is := f.issues[n]
			if _, gone := f.closed[n]; !gone && !f.unlisted[n] && (want == "" || hasLabel(is.Labels, want)) {
				l = append(l, *is)
			}
		}
		out(paged(r.URL.Query(), l))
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
		name, _ := url.PathUnescape(strings.Join(seg[3:], "/"))
		var keep []Label
		for _, l := range *ls {
			if l.Name != name {
				keep = append(keep, l)
			}
		}
		*ls = keep
		if is := f.issues[num(1)]; is != nil && f.touchOnUnlabel {
			is.UpdatedAt += "+"
		}
		out(ls)
	case len(seg) == 2 && seg[0] == "issues" && r.Method == "GET":
		if e, ok := f.issueErr[num(1)]; ok {
			w.Header().Set("X-RateLimit-Remaining", "4999") // else a 403 reads as spent quota
			http.Error(w, e.Body, e.Status)
			return
		}
		is, ok := f.issues[num(1)]
		if !ok {
			http.Error(w, `{"message":"Not Found"}`, 404)
			return
		}
		copy := *is
		copy.State = "open"
		if _, closed := f.closed[num(1)]; closed {
			copy.State = "closed"
			copy.ClosedAt = cmp.Or(copy.ClosedAt, time.Now().UTC().Format(time.RFC3339))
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
			if f.onEdit != nil {
				f.onEdit()
			}
			f.prs[num(1)].Body = b
			if f.bodyEdits == nil {
				f.bodyEdits = map[int][]time.Time{}
			}
			if len(f.bodyEdits[num(1)]) == 0 {
				f.bodyEdits[num(1)] = []time.Time{f.prs[num(1)].CreatedAt}
			}
			f.bodyEdits[num(1)] = append(f.bodyEdits[num(1)], time.Now())
			f.editsErr = f.editsErr || f.editsLost
		}
		if b, ok := in["title"].(string); ok {
			if old := f.prs[num(1)].Title; b != old {
				if f.events == nil {
					f.events = map[int][]map[string]any{}
				}
				f.events[num(1)] = append(f.events[num(1)], map[string]any{"event": "renamed", "created_at": time.Now().UTC().Format(time.RFC3339),
					"rename": map[string]string{"from": old, "to": b}})
			}
			f.prs[num(1)].Title = b
		}
		out(map[string]any{})
	case len(seg) == 3 && seg[2] == "comments" && r.Method == "POST" && f.refuseRetest && strings.HasPrefix(fmt.Sprint(in["body"]), "/retest"):
		http.Error(w, `{"message":"no"}`, 403)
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
		if f.listPRsErr || f.failPage != "" && r.URL.Query().Get("page") == f.failPage {
			http.Error(w, `{"message":"boom"}`, 500)
			return
		}
		if f.listPRs != nil {
			out(paged(r.URL.Query(), f.listPRs))
			return
		}
		l := []PRState{}
		for _, n := range slices.Backward(slices.Sorted(maps.Keys(f.prs))) {
			if pr := f.prs[n]; pr.State == "open" {
				l = append(l, pr.PRState)
			}
		}
		out(paged(r.URL.Query(), l))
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
		if f.compareFail {
			http.Error(w, `{"message":"bad gateway"}`, 502)
			return
		}
		ahead := 1
		if _, head, ok := strings.Cut(seg[1], "..."); ok && f.onBase[head] {
			ahead = 0
		}
		changed := []map[string]string{}
		for _, name := range f.baseFiles {
			changed = append(changed, map[string]string{"filename": name})
		}
		out(map[string]any{"behind_by": f.behind, "ahead_by": ahead, "files": changed,
			"merge_base_commit": map[string]any{"sha": "mergebase"}})
	case len(seg) == 3 && seg[0] == "pulls" && seg[2] == "update-branch" && r.Method == "PUT":
		if f.updateFail != nil {
			http.Error(w, f.updateFail.Body, f.updateFail.Status)
			return
		}
		if f.updateRefuse {
			http.Error(w, `{"message":"merge conflict between base and head"}`, 422)
			return
		}
		f.branchUpdates = append(f.branchUpdates, num(1))
		if f.queueEventsBy != nil {
			f.queueEventsBy[num(1)] = append(f.queueEventsBy[num(1)], commitEvent("Merge branch 'main' into "+f.prs[num(1)].Head.Ref, 2))
		}
		w.WriteHeader(http.StatusAccepted)
		out(map[string]any{"message": "Updating pull request branch."})
	case len(seg) == 3 && seg[0] == "pulls" && seg[2] == "files" && r.Method == "GET":
		files := []string{"README.md"}
		var renamed map[string]string
		if fp := f.prs[num(1)]; fp != nil {
			renamed = fp.renamed
			if fp.files != nil {
				files = fp.files
			}
		}
		l := []map[string]string{}
		for _, name := range files {
			l = append(l, map[string]string{"filename": name, "previous_filename": renamed[name]})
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
		if f.unknown > 0 {
			f.unknown--
			p.MergeableState = "unknown"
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
		refusal := f.ruleset
		if f.onRefusal != nil {
			f.onRefusal()
		}
		http.Error(w, `{"message":"Repository rule violations found\n\n`+refusal+`\n\n"}`, 405)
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
		if p := f.parents[seg[1]]; p != "" {
			parents[0]["sha"] = p
		}
		out(map[string]any{"sha": seg[1], "parents": parents, "commit": fakeCommit(cmp.Or(f.messages[seg[1]], msg), f.commitAt[seg[1]])})
	case len(seg) == 3 && seg[0] == "commits" && seg[2] == "check-runs":
		if runs, ok := f.checkRuns[seg[1]]; ok {
			out(map[string]any{"total_count": len(runs), "check_runs": runs})
			return
		}
		runs := []CheckRun{}
		if f.checks[seg[1]] == "failure-on-page-2" {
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
		case "cancelled-leg":
			runs = append(runs, CheckRun{ID: 1, Name: "test", Status: "completed", Conclusion: "failure", DetailsURL: "https://github.com/o/r/actions/runs/42/job/1"})
		case "unlisted-cancelled":
			runs = append(runs,
				CheckRun{ID: 1, Name: "test", Status: "completed", Conclusion: "success"},
				CheckRun{ID: 2, Name: "Recipe compliance", Status: "completed", Conclusion: "failure", DetailsURL: "https://github.com/o/r/actions/runs/42/job/1"})
		case "unlisted-pending":
			runs = append(runs,
				CheckRun{ID: 1, Name: "test", Status: "completed", Conclusion: "success"},
				CheckRun{ID: 2, Name: "Recipe compliance", Status: "in_progress", DetailsURL: "https://github.com/o/r/actions/runs/42/job/1"})
		case "rerun-green":
			runs = append(runs, CheckRun{ID: 9, Name: "test", Status: "completed", Conclusion: "success"},
				CheckRun{ID: 3, Name: "test", Status: "completed", Conclusion: "cancelled"})
		case "matrix":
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
		case "matrix-no-lint-red":
			runs = append(runs, CheckRun{ID: 2, Name: "sailfin:tuna", Status: "completed", Conclusion: "failure"})
		case "pac-cancelled":
			runs = append(runs, CheckRun{ID: 5, Name: "Pipelines as Code CI / tunaos-lint", Status: "completed", Conclusion: "cancelled"})
		case "pac-evicted":
			c := CheckRun{ID: 5, Name: "Pipelines as Code CI / tunaos-lint", Status: "completed", Conclusion: "failure"}
			c.Output.Text = "PipelineRun tunaos-lint-x7 failed: PipelineRunTimeout: the pipelinerun timed out after 40m0s"
			runs = append(runs, c)
		case "pac-never-started":
			c := CheckRun{ID: 5, Name: "Pipelines as Code CI / tunaos-lint", Status: "completed", Conclusion: "failure"}
			c.Output.Text = "<b>Namespace</b>: <a href=\"x\">pac-tuna-os</a> <b>PipelineRun:</b> <a href=\"x\">tunaos-lint-x7</a> PipelineRunTimeout"
			runs = append(runs, c)
		case "pac-old":
			runs = append(runs, CheckRun{ID: 5, Name: "Pipelines as Code CI / tunaos-lint", Status: "completed", Conclusion: "failure"})
		case "pac-new":
			runs = append(runs, CheckRun{ID: 9, Name: "Pipelines as Code CI / tunaos-lint", Status: "completed", Conclusion: "success"},
				CheckRun{ID: 5, Name: "Pipelines as Code CI / tunaos-lint", Status: "completed", Conclusion: "failure"})
		case "build-red":
			c := CheckRun{ID: 1, Name: "build", Status: "completed", Conclusion: "failure"}
			c.Output.Text = f.checkText
			runs = append(runs, c)
		case "build-lint-red":
			runs = append(runs, CheckRun{ID: 1, Name: "build", Status: "completed", Conclusion: "failure"},
				CheckRun{ID: 2, Name: "Lint", Status: "completed", Conclusion: "failure"})
		case "rerun-red":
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
			time.Sleep(20 * time.Millisecond)
			f.mu.Lock()
			id := fmt.Sprintf("P%d", len(f.boards)+1)
			f.boards = append(f.boards, id)
			out(map[string]any{"data": map[string]any{"createProjectV2": map[string]any{"projectV2": map[string]any{"id": id, "url": "https://example/projects/" + id}}}})
			return
		}
		if r.URL.Path == "/graphql" && r.Method == "POST" && strings.Contains(in["query"].(string), "viewerDidAuthor") {
			h := f.history[int(in["variables"].(map[string]any)["number"].(float64))]
			if h == nil { // never edited
				h = map[string]any{"createdAt": "2020-01-01T00:00:00Z", "author": map[string]any{"login": "someone"}}
			}
			out(map[string]any{"data": map[string]any{"repository": map[string]any{"issue": h}}})
			return
		}
		if r.URL.Path == "/graphql" && r.Method == "POST" && strings.Contains(in["query"].(string), "userContentEdits") {
			if f.editsErr {
				out(map[string]any{"data": nil, "errors": []map[string]any{{"message": "Something went wrong"}}})
				return
			}
			all := f.bodyEdits[int(in["variables"].(map[string]any)["number"].(float64))]
			nodes := []map[string]any{}
			for _, at := range all {
				nodes = append(nodes, map[string]any{"editedAt": at.UTC().Format(time.RFC3339)})
			}
			out(map[string]any{"data": map[string]any{"repository": map[string]any{"pullRequest": map[string]any{
				"userContentEdits": map[string]any{"totalCount": len(all), "nodes": nodes}}}}})
			return
		}
		if r.URL.Path == "/graphql" && r.Method == "POST" && strings.Contains(in["query"].(string), "REMOVED_FROM_MERGE_QUEUE_EVENT") {
			if f.queueEventsErr {
				http.Error(w, `{"message":"bad gateway"}`, 502)
				return
			}
			out(map[string]any{"data": map[string]any{"repository": map[string]any{"pullRequest": map[string]any{
				"timelineItems": map[string]any{"nodes": append(append([]map[string]any{}, f.queueEvents...), f.queueEventsBy[int(in["variables"].(map[string]any)["number"].(float64))]...)}}}}})
			return
		}
		if r.URL.Path == "/graphql" && r.Method == "POST" && strings.Contains(in["query"].(string), "isInMergeQueue") {
			if f.queueErr {
				out(map[string]any{"data": nil, "errors": []map[string]any{{"message": "Something went wrong"}}})
				return
			}
			n := int(in["variables"].(map[string]any)["number"].(float64))
			if f.mergeOnQueueAsk {
				f.prs[n].Merged, f.prs[n].State, f.inQueue[n] = true, "closed", false
			}
			state := strings.ToUpper(f.prs[n].State)
			if f.prs[n].Merged {
				state = "MERGED"
			}
			out(map[string]any{"data": map[string]any{"repository": map[string]any{"pullRequest": map[string]any{
				"state": state, "isInMergeQueue": f.inQueue[n], "headRefOid": f.prs[n].Head.SHA}}}})
			return
		}
		if r.URL.Path == "/graphql" && r.Method == "POST" && !f.readyErr && strings.Contains(in["query"].(string), "markPullRequestReadyForReview") {
			for _, pr := range f.prs {
				if pr.NodeID == in["variables"].(map[string]any)["id"] {
					pr.Draft = false
				}
			}
			out(map[string]any{"data": map[string]any{"markPullRequestReadyForReview": map[string]any{"pullRequest": map[string]any{"isDraft": false}}}})
			return
		}
		if r.URL.Path == "/graphql" && r.Method == "POST" {
			if msg := badQueueInput(in["query"].(string)); msg != "" {
				out(map[string]any{"errors": []map[string]any{{"message": msg}}})
				return
			}
		}
		if r.URL.Path == "/graphql" && r.Method == "POST" && strings.Contains(in["query"].(string), "dequeuePullRequest") {
			if f.dequeueErr {
				out(map[string]any{"data": nil, "errors": []map[string]any{{"message": "Something went wrong"}}})
				return
			}
			for n, pr := range f.prs {
				if pr.NodeID == in["variables"].(map[string]any)["id"] {
					f.inQueue[n] = false
					f.dequeued++
				}
			}
			out(map[string]any{"data": map[string]any{"dequeuePullRequest": map[string]any{"mergeQueueEntry": map[string]any{"position": 1}}}})
			return
		}
		if r.URL.Path == "/graphql" && r.Method == "POST" && strings.Contains(in["query"].(string), "PullRequest") && !strings.Contains(in["query"].(string), "enqueuePullRequest") {
			draft := strings.Contains(in["query"].(string), "convertPullRequestToDraft")
			if draft && f.draftErr || !draft && f.readyErr {
				out(map[string]any{"data": nil, "errors": []map[string]any{{"message": "Something went wrong"}}})
				return
			}
			for _, pr := range f.prs {
				if pr.NodeID == in["variables"].(map[string]any)["id"] {
					pr.Draft = draft
				}
			}
			out(map[string]any{"data": map[string]any{}})
			return
		}
		if r.URL.Path == "/graphql" && r.Method == "POST" {
			if f.enqueueRefuse != "" {
				f.merges++
				out(map[string]any{"data": nil, "errors": []map[string]any{{"message": f.enqueueRefuse}}})
				return
			}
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

var queueInputs = map[string]struct {
	pr     string
	fields []string
}{
	"enqueuePullRequest": {"pullRequestId", []string{"clientMutationId", "expectedHeadOid", "jump", "pullRequestId"}},
	"dequeuePullRequest": {"id", []string{"clientMutationId", "id"}},

	"convertPullRequestToDraft":     {"pullRequestId", []string{"clientMutationId", "pullRequestId"}},
	"markPullRequestReadyForReview": {"pullRequestId", []string{"clientMutationId", "pullRequestId"}},
}

var (
	mutationInput = regexp.MustCompile(`(\w+)\(input: \{([^}]*)\}\)`)
	inputField    = regexp.MustCompile(`(\w+):`)
)

func badQueueInput(query string) string {
	m := mutationInput.FindStringSubmatch(query)
	if m == nil {
		return ""
	}
	want, ok := queueInputs[m[1]]
	if !ok {
		return ""
	}
	named := false
	for _, f := range inputField.FindAllStringSubmatch(m[2], -1) {
		if !slices.Contains(want.fields, f[1]) {
			return fmt.Sprintf("InputObject for '%s' doesn't accept argument '%s'", m[1], f[1])
		}
		named = named || f[1] == want.pr
	}
	if !named {
		return fmt.Sprintf("Argument '%s' on InputObject for '%s' is required", want.pr, m[1])
	}
	return ""
}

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

// fakeCommit is the git commit of the REST API. A rebase keeps its message and
// author, and changes its committer.
func fakeCommit(message string, committed any) map[string]any {
	return map[string]any{"message": message, "author": map[string]any{"email": "a@example.com", "date": "2026-01-01T00:00:00Z"},
		"committer": map[string]any{"date": committed}}
}

// commitEvent is a PullRequestCommit item of a PR's timeline.
func commitEvent(message string, parents int) map[string]any {
	return map[string]any{"__typename": "PullRequestCommit", "commit": map[string]any{"message": message, "parents": map[string]any{"totalCount": parents}}}
}

func (f *fakeGH) runQueue() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for n, pr := range f.prs {
		if f.inQueue[n] && pr.State == "open" && !pr.Draft && f.checks[pr.Head.SHA] == "success" {
			pr.Merged, pr.State, f.inQueue[n] = true, "closed", false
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

const fakeAgent = `#!/bin/sh
p=$(cat)
[ -n "$PROMPT_LOG" ] && printf '%s\n=====\n' "$p" >> "$PROMPT_LOG"
case "$p" in
*"You decide on behalf of the maintainer"*)
   case "$p" in
   *"The previous decider's RUN was refused by hive-lite"*) [ -n "$DECISION_RETRY_JSON" ] && { printf '%s\n' "$DECISION_RETRY_JSON"; exit 0; } ;;
   esac
   if [ -n "$DECISION_JSON" ]; then printf '%s\n' "$DECISION_JSON"; else echo '{"decision":"DIRECT","direction":"Append one line to README.md; that is the whole task.","rationale":"Small, reversible: ship the first slice.","evidence":[{"kind":"file","ref":"README.md","claim":"the file to change"}]}'; fi ;;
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
   [ -n "$WORKER_ANSWER" ] && { printf '%s\n' "$WORKER_ANSWER"; exit 0; }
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
		"DECISION_JSON": os.Getenv("DECISION_JSON"), "DECISION_RETRY_JSON": os.Getenv("DECISION_RETRY_JSON"), "PLUMBER_JSON": os.Getenv("PLUMBER_JSON"), "WORKER_NOCHANGE": os.Getenv("WORKER_NOCHANGE"), "WORKER_ALREADY_DONE": os.Getenv("WORKER_ALREADY_DONE"), "WORKER_NOCHANGE_ALWAYS": os.Getenv("WORKER_NOCHANGE_ALWAYS"), "PROMPT_LOG": os.Getenv("PROMPT_LOG"), "WORKER_PARTIAL": os.Getenv("WORKER_PARTIAL"), "WORKER_SLEEP": os.Getenv("WORKER_SLEEP"),
		"TRIAGE_JSON": os.Getenv("TRIAGE_JSON"), "SCAN_JSON": os.Getenv("SCAN_JSON"), "SECURITY_JSON": os.Getenv("SECURITY_JSON"),
		"WORKER_TIMEOUT_MARKER": os.Getenv("WORKER_TIMEOUT_MARKER"), "WORKER_TIMEOUT_SECONDS": os.Getenv("WORKER_TIMEOUT_SECONDS")}}}
	cfg.Sandbox.Engine = "local"
	cfg.Proxy.Listen = "127.0.0.1:0"
	cfg.Intake.Actionable = "stage/010-actionable"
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
	// A probe writes into DataDir, which the test's cleanup removes.
	t.Cleanup(a.gov.roles.probes.Wait)
	return &rig{a: a, fk: fk, remote: remote}
}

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
	b.ReviewNeeds, b.StuckMark, b.DoneProbe, b.ExtraRuling, b.DirectionInputs, b.MovedHead, b.ConflictRuns, b.EditWait, b.BaseMerged, b.ConflictHold = "x", "y", "z", "w", "v", "u", 4, "t", "s", "r"
	if err := st.Save(b); err != nil {
		t.Fatal(err)
	}
	if b, err = st.Bead(b.ID); err != nil || b.ReviewNeeds != "x" || b.StuckMark != "y" || b.DoneProbe != "z" || b.ExtraRuling != "w" || b.DirectionInputs != "v" || b.MovedHead != "u" || b.ConflictRuns != 4 || b.EditWait != "t" || b.BaseMerged != "s" || b.ConflictHold != "r" {
		t.Fatalf("review_needs, stuck_mark, done_probe, extra_ruling, direction_inputs, moved_head, conflict_runs, edit_wait, base_merged or conflict_hold not kept: %+v %v", b, err)
	}
}

func (r *rig) pushToMain(t *testing.T, file, line string) string {
	t.Helper()
	return r.pushTo(t, "main", file, line)
}

func (r *rig) pushTo(t *testing.T, branch, file, line string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "other")
	sh(t, filepath.Dir(dir), "git", "clone", "-q", "-b", branch, r.remote, dir)
	os.MkdirAll(filepath.Dir(filepath.Join(dir, file)), 0o755)
	f, _ := os.OpenFile(filepath.Join(dir, file), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	fmt.Fprintln(f, line)
	f.Close()
	sh(t, dir, "git", "add", ".")
	sh(t, dir, "git", "-c", "user.name=h", "-c", "user.email=h@h", "commit", "-qm", "other change")
	sh(t, dir, "git", "push", "-q", "origin", branch)
	return strings.TrimSpace(sh(t, dir, "git", "rev-parse", "HEAD"))
}

func approvedPR(t *testing.T, r *rig) *fakePR {
	t.Helper()
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success")
	r.tick(t)
	if b := r.bead(t, 7); b.Verdict != "APPROVE" {
		t.Fatalf("not approved: %+v", b)
	}
	return r.fk.onlyPR()
}

func parents(t *testing.T, remote, ref string) []string {
	return strings.Fields(sh(t, remote, "git", "log", "-1", "--format=%P", ref))
}

func mergeCommits(t *testing.T, r *rig, pr *fakePR) int {
	t.Helper()
	return len(strings.Fields(sh(t, r.remote, "git", "rev-list", "--merges", pr.Head.Ref)))
}

func (r *rig) intake(t *testing.T) {
	t.Helper()
	r.a.intake.forget("o/r")
	r.a.intake.Tick(context.Background(), true)
}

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

func conflictWorker(t *testing.T, r *rig, script, summary string) {
	t.Helper()
	w := *r.a.cfg.Agents["fake"]
	w.Name, w.Cmd = "conflict", []string{"sh", "-c", "cat >/dev/null\n" + script + "\necho '{\"summary\":\"" + summary + "\"}'"}
	r.a.cfg.Agents["conflict"] = &w
	r.a.cfg.Roles.Worker = []string{"conflict"}
}

func overtaken(t *testing.T, r *rig, pr *fakePR, i int, state string) bool {
	t.Helper()
	remoteHead := func() string { return strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)) }
	head := remoteHead()
	tip := r.pushToMain(t, "README.md", fmt.Sprintf("base moved again %d", i))
	r.fk.conflict = true
	r.fk.syncHeads(t, r.remote, "")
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
	r.fk.syncHeads(t, r.remote, "")
	r.clearBackoff(t)
	r.tick(t)
	return true
}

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

func ownerQueued(t *testing.T, r *rig, n int) {
	t.Helper()
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	if ls := r.fk.issues[n].Labels; !hasLabel(ls, r.a.cfg.Labels.NeedsHuman) || hasLabel(ls, r.a.cfg.Labels.Operator) {
		t.Fatalf("want the owner's label only, got %v", ls)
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
	r.tick(t)
	// The failed check is re-run once before the decider hears of that round.
	r.clearBackoff(t)
	r.tick(t)
	r.clearBackoff(t)
	r.tick(t)
	if b := r.bead(t, 8); b.Decisions != 1 || !b.DirectionPending {
		t.Fatalf("no DIRECT ruling after the first no-change round: %+v", b)
	}
	r.tick(t)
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

// hiveWrote is what editedQuery answers for an issue that hive-lite opened.
func hiveWrote() map[string]any {
	return map[string]any{"createdAt": "2020-01-01T00:00:00Z", "viewerDidAuthor": true, "author": map[string]any{"login": "hive-lite"}}
}
