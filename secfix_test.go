package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// a fake draft advisory, its private comments, and what was done to it
type fakeAdvisories struct {
	adv      Advisory
	comments []advisoryComment
	cves     int
	moveMain bool // a merge lands on main at once (false: it lags)
	// publishedWith: whether the merged fix was on main when it was published
	publishedOnMain bool
}

const (
	testGHSA    = "GHSA-abcd-efgh-2345"
	testSummary = "frobnicator path escape lets a caller read any file"
	testSecret  = "the ../ in frob_path is joined unchecked" // a detail only the advisory holds
)

func secfixRig(t *testing.T) (*rig, *SecFixer, *fakeAdvisories) {
	t.Helper()
	r := newRig(t, "auto-merge")
	r.a.cfg.Security.Enabled, r.a.cfg.Security.RequestCVE = true, true
	r.a.cfg.Governor.Maintainer = "owner"
	r.a.cfg.Labels.NeedsHuman = "hive-lite/needs-human"
	fa := &fakeAdvisories{moveMain: true, adv: Advisory{GHSA: testGHSA, State: "draft", Severity: "high",
		Summary: testSummary, Description: "Details: " + testSecret, HTMLURL: "https://example/advisories/" + testGHSA}}
	// the public issue that points at the private report, already parked on the owner
	r.fk.issues[7] = &Issue{Number: 7, Title: "[sec-check] Private report (details withheld)",
		Body: "Owner step: apply the fixes from " + testGHSA, Labels: []Label{{"hive-lite/needs-human"}}}
	r.fk.extra = func(w http.ResponseWriter, req *http.Request, p string) bool { return fa.serve(t, r, w, req, p) }
	sf := newSecFixer(r.a.cfg, r.a.store, r.a.forge, r.a.roles)
	if sf == nil {
		t.Fatal("secfix off")
	}
	return r, sf, fa
}

func (fa *fakeAdvisories) serve(t *testing.T, r *rig, w http.ResponseWriter, req *http.Request, p string) bool {
	f := r.fk
	out := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	note := func() {
		if req.Method != "GET" {
			f.writes = append(f.writes, req.Method+" "+p)
		}
	}
	adv := "/security-advisories/" + testGHSA
	switch {
	case p == "/security-advisories" && req.Method == "GET":
		f.mu.Lock()
		defer f.mu.Unlock()
		l := []Advisory{}
		if fa.adv.State == req.URL.Query().Get("state") {
			l = append(l, fa.adv)
		}
		out(l)
	case p == adv && req.Method == "GET":
		f.mu.Lock()
		defer f.mu.Unlock()
		out(fa.adv)
	case p == adv && req.Method == "PATCH":
		f.mu.Lock()
		defer f.mu.Unlock()
		note()
		var in map[string]string
		_ = json.NewDecoder(req.Body).Decode(&in)
		fa.adv.State = in["state"]
		for _, pr := range f.prs {
			if pr.Merged {
				fa.publishedOnMain = exec.Command("git", "-C", r.remote, "merge-base", "--is-ancestor", pr.MergeCommitSHA, "main").Run() == nil
			}
		}
		out(fa.adv)
	case p == adv+"/cve" && req.Method == "POST":
		f.mu.Lock()
		defer f.mu.Unlock()
		note()
		fa.cves++
		w.WriteHeader(http.StatusAccepted)
		out(map[string]any{})
	case strings.HasPrefix(p, adv+"/comments"):
		f.mu.Lock()
		defer f.mu.Unlock()
		if req.Method == "POST" {
			note()
			var in map[string]string
			_ = json.NewDecoder(req.Body).Decode(&in)
			fa.comments = append(fa.comments, advisoryComment{Body: in["body"], User: User{"hive-lite[bot]"}, CreatedAt: time.Now()})
			w.WriteHeader(http.StatusCreated)
			out(map[string]any{})
			return true
		}
		out(fa.comments)
	case strings.HasPrefix(p, "/compare/") && req.Method == "GET":
		a, b, _ := strings.Cut(strings.TrimPrefix(p, "/compare/"), "...")
		st := "diverged"
		if exec.Command("git", "-C", r.remote, "merge-base", "--is-ancestor", a, b).Run() == nil {
			st = "ahead"
		}
		out(map[string]string{"status": st})
	case strings.HasPrefix(p, "/pulls/") && strings.HasSuffix(p, "/merge") && req.Method == "PUT":
		f.mu.Lock()
		defer f.mu.Unlock()
		note()
		var n int
		fmt.Sscanf(p, "/pulls/%d/merge", &n)
		pr := f.prs[n]
		if fa.moveMain {
			if b, err := exec.Command("git", "-C", r.remote, "update-ref", "refs/heads/main", pr.Head.SHA).CombinedOutput(); err != nil {
				t.Errorf("fast-forward main: %v %s", err, b)
			}
		}
		pr.Merged, pr.State, pr.MergeCommitSHA = true, "closed", pr.Head.SHA
		out(map[string]any{"merged": true})
	default:
		return false
	}
	return true
}

// sfTick runs one pass and returns the item.
func sfTick(t *testing.T, r *rig, sf *SecFixer) *SecFix {
	t.Helper()
	sf.Tick(context.Background())
	it, err := r.a.store.SecFix(testGHSA)
	if err != nil || it == nil {
		t.Fatalf("item: %v", err)
	}
	return it
}

// publicText is everything anyone can read on the forge and in the public
// repository: comments, PR titles and bodies, branch names, commit messages.
func publicText(t *testing.T, r *rig) string {
	t.Helper()
	var s strings.Builder
	r.fk.mu.Lock()
	for _, cs := range r.fk.comments {
		for _, c := range cs {
			s.WriteString(c.Body + "\n")
		}
	}
	for _, p := range r.fk.prs {
		s.WriteString(p.Title + "\n" + p.Body + "\n" + p.Head.Ref + "\n")
	}
	r.fk.mu.Unlock()
	s.WriteString(sh(t, r.remote, "git", "for-each-ref", "--format=%(refname)"))
	s.WriteString(sh(t, r.remote, "git", "log", "--all", "--format=%B"))
	return s.String()
}

func assertNeutral(t *testing.T, text string) {
	t.Helper()
	for _, w := range []string{testGHSA, strings.ToLower(testGHSA), testSummary, testSecret, "frob", "CVE-", "vulnerab", "advisory"} {
		if strings.Contains(text, w) {
			t.Fatalf("public text discloses %q before publication:\n%s", w, text)
		}
	}
}

// The whole route: a draft advisory is fixed privately, reviewed, landed
// under neutral text, and published only after the merge is on main. No
// public text names the vulnerability before the advisory is published.
func TestSecFixHappyPathStaysNeutralUntilPublished(t *testing.T) {
	r, sf, fa := secfixRig(t)

	it := sfTick(t, r, sf) // intake + the private worker run
	if it.Stage != sfReview || it.SHA == "" || it.Issue != 7 {
		t.Fatalf("after work: %+v", it)
	}
	if got := comments(r, 7); !strings.Contains(got, "Private fix in progress") {
		t.Fatalf("issue note: %q", got)
	}
	if refs := sh(t, r.remote, "git", "for-each-ref"); strings.Contains(refs, "hive-lite") {
		t.Fatalf("the private commit reached the forge before review:\n%s", refs)
	}
	if len(r.fk.prs) != 0 {
		t.Fatal("a PR before review")
	}

	it = sfTick(t, r, sf) // review
	if it.Stage != sfLand || it.Reviewed != it.SHA {
		t.Fatalf("after review: %+v", it)
	}
	runs, _ := r.a.store.Runs(10)
	if len(runs) != 2 || runs[0].Role != "reviewer" || runs[1].Role != "worker" {
		t.Fatalf("runs: %+v", runs)
	}

	it = sfTick(t, r, sf) // push + open the PR
	pr := r.fk.onlyPR()
	if pr == nil || pr.Title != secfixTitle || !strings.HasPrefix(pr.Head.Ref, "hive-lite/m-") {
		t.Fatalf("PR: %+v", pr)
	}
	if got := strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)); got != it.Reviewed {
		t.Fatalf("pushed %s, reviewed %s", got, it.Reviewed)
	}
	assertNeutral(t, publicText(t, r))

	r.fk.syncHeads(t, r.remote, "pending")
	if it = sfTick(t, r, sf); it.Stage != sfLand || pr.Merged {
		t.Fatalf("merged on pending CI: %+v", it)
	}
	r.fk.syncHeads(t, r.remote, "success")
	sfTick(t, r, sf) // merge
	if !pr.Merged {
		t.Fatalf("not merged: %+v", it)
	}
	assertNeutral(t, publicText(t, r)) // merged, still not published

	it = sfTick(t, r, sf) // on main: publish, CVE, announce
	if it.Stage != sfDone || fa.adv.State != "published" || !fa.publishedOnMain || fa.cves != 1 {
		t.Fatalf("after publish: %+v adv %+v cves %d onMain %v", it, fa.adv, fa.cves, fa.publishedOnMain)
	}
	w := strings.Join(r.fk.writes, ",")
	merge, publish, announce := strings.Index(w, "PUT /pulls/"), strings.Index(w, "PATCH /security-advisories/"), strings.LastIndex(w, "POST /issues/7/comments")
	if merge < 0 || publish < merge || announce < publish {
		t.Fatalf("order of writes: %s", w)
	}
	if got := comments(r, 7); !strings.Contains(got, fmt.Sprintf("landed in #%d", pr.Number)) || !strings.Contains(got, fa.adv.HTMLURL) {
		t.Fatalf("announcement: %q", got)
	}
	if hasLabel(r.fk.issues[7].Labels, "hive-lite/needs-human") {
		t.Fatal("the issue is still parked on the owner")
	}
	if it = sfTick(t, r, sf); it.Stage != sfDone || fa.cves != 1 {
		t.Fatalf("done twice: %+v", it)
	}
}

// Publish waits until the merged fix is on the default branch.
func TestSecFixPublishesOnlyOnceTheFixIsOnMain(t *testing.T) {
	r, sf, fa := secfixRig(t)
	fa.moveMain = false // GitHub says merged; main does not have it yet
	sfTick(t, r, sf)
	sfTick(t, r, sf)
	sfTick(t, r, sf)
	r.fk.syncHeads(t, r.remote, "success")
	sfTick(t, r, sf) // merge
	pr := r.fk.onlyPR()
	if !pr.Merged {
		t.Fatal("not merged")
	}
	for range 2 {
		it := sfTick(t, r, sf)
		if it.Stage != sfMerged || fa.adv.State != "draft" || !strings.Contains(it.LastError, "not on the default branch") {
			t.Fatalf("published before the fix is on main: %+v, advisory %s", it, fa.adv.State)
		}
	}
	assertNeutral(t, publicText(t, r))
	sh(t, r.remote, "git", "update-ref", "refs/heads/main", pr.MergeCommitSHA)
	if it := sfTick(t, r, sf); it.Stage != sfDone || fa.adv.State != "published" || !fa.publishedOnMain {
		t.Fatalf("not published once on main: %+v", it)
	}
}

// What only the owner can settle goes to the owner privately, once; the
// public issue gets nothing about it.
func TestSecFixAsksOwnerPrivatelyForSeverity(t *testing.T) {
	r, sf, fa := secfixRig(t)
	fa.adv.Severity = ""
	for range 4 {
		sfTick(t, r, sf)
		r.fk.syncHeads(t, r.remote, "success")
	}
	it := sfTick(t, r, sf)
	if it.Stage != sfMerged || fa.adv.State != "draft" || len(fa.comments) != 1 || !strings.Contains(fa.comments[0].Body, "@owner") {
		t.Fatalf("severity: %+v comments %+v", it, fa.comments)
	}
	sfTick(t, r, sf)
	if len(fa.comments) != 1 {
		t.Fatalf("asked twice: %+v", fa.comments)
	}
	assertNeutral(t, publicText(t, r))
	fa.adv.Severity = "medium"
	if it := sfTick(t, r, sf); it.Stage != sfDone || fa.adv.State != "published" {
		t.Fatalf("not published after severity was set: %+v", it)
	}
}

// Rounds that do not converge park the item on the owner: details in a
// private advisory comment, a neutral line in public; the owner's reply
// starts a fresh round.
func TestSecFixReviewRoundsGoToOwnerPrivately(t *testing.T) {
	r, sf, fa := secfixRig(t)
	r.a.cfg.Governor.MaxRetries = 1
	r.a.cfg.Agents["fake"].Env["VERDICT_JSON"] = `{"verdict":"REQUEST_CHANGES","summary":"` + testSecret + ` is still reachable"}`
	var it *SecFix
	for range 6 {
		it = sfTick(t, r, sf)
	}
	if it.Stage != sfOwner || len(fa.comments) != 1 || !strings.Contains(fa.comments[0].Body, testSecret) {
		t.Fatalf("owner: %+v comments %+v", it, fa.comments)
	}
	if len(r.fk.prs) != 0 {
		t.Fatal("an unapproved fix was opened as a PR")
	}
	public := publicText(t, r)
	assertNeutral(t, public)
	if !strings.Contains(public, "needs the owner") {
		t.Fatalf("no neutral note: %s", public)
	}
	fa.comments = append(fa.comments, advisoryComment{Body: "use filepath.IsLocal", User: User{"owner"}, CreatedAt: time.Now().Add(time.Second)})
	r.a.cfg.Agents["fake"].Env["VERDICT_JSON"] = ""
	if it = sfTick(t, r, sf); it.Stage != sfWork || it.Rounds != 0 || !strings.Contains(it.Feedback, "filepath.IsLocal") {
		t.Fatalf("owner's reply did not restart it: %+v", it)
	}
	if it = sfTick(t, r, sf); it.Stage != sfReview {
		t.Fatalf("no fresh round: %+v", it)
	}
}

// A draft a person closes, or publishes before hive-lite has a fix, is dropped.
func TestSecFixDropsClosedAdvisory(t *testing.T) {
	r, sf, fa := secfixRig(t)
	sfTick(t, r, sf)
	fa.adv.State = "closed"
	if it := sfTick(t, r, sf); it.Stage != sfDropped || len(r.fk.prs) != 0 {
		t.Fatalf("closed advisory: %+v", it)
	}
}

func TestDisclosesRefusesCitations(t *testing.T) {
	adv := &Advisory{GHSA: testGHSA, Summary: testSummary}
	for diff, leak := range map[string]bool{
		"+++ b/x.go\n+if !filepath.IsLocal(p) {\n":             false,
		"+// fixes " + strings.ToLower(testGHSA) + "\n":        true,
		"+// see CVE-2026-1234\n":                              true,
		"+t.Run(\"" + testSummary + "\", ...)\n":               true,
		"-// the old security advisory text, removed\n":        false, // a removed line discloses nothing new
		"+func TestPathStaysInRoot(t *testing.T) {}\n":         false,
		"+// Security Advisory: this used to be exploitable\n": true,
	} {
		if got := discloses(diff, adv) != ""; got != leak {
			t.Errorf("discloses(%q) = %v, want %v", diff, got, leak)
		}
	}
}

// The forge write broker lets hive-lite publish an advisory, request its CVE
// and comment on it, and nothing else on an advisory.
func TestAdvisoryWriteAllowList(t *testing.T) {
	const a = "/repos/o/r/security-advisories/" + "GHSA-abcd-efgh-2345"
	pub := map[string]string{"state": "published"}
	for _, c := range []struct {
		method, path string
		in           any
		ok           bool
	}{
		{"PATCH", a, pub, true},
		{"POST", a + "/cve", nil, true},
		{"POST", a + "/comments", map[string]string{"body": "x"}, true},
		{"PATCH", a, map[string]string{"state": "closed"}, false},
		{"PATCH", a, map[string]string{"state": "published", "description": "x"}, false},
		{"PATCH", a, map[string]any{"collaborating_users": []string{"x"}}, false},
		{"POST", a + "/forks", nil, false},
		{"POST", "/repos/o/r/security-advisories", nil, false},
		{"POST", "/repos/o/r/security-advisories/reports", nil, false},
		{"DELETE", a + "/comments", nil, false},
		{"PATCH", a + "/../../pulls/1", pub, false},
		{"POST", "/repos/o/r/issues/1/comments", nil, true}, // not an advisory path
	} {
		if got := advisoryWriteDenied(c.method, c.path, c.in) == ""; got != c.ok {
			t.Errorf("%s %s %v: allowed %v, want %v", c.method, c.path, c.in, got, c.ok)
		}
	}
	r := newRig(t, "auto-merge")
	err := r.a.forge.write(context.Background(), "", "POST", "/repos/o/r/security-advisories/"+testGHSA+"/forks", "o/r", nil, nil)
	if err == nil || len(r.fk.writes) != 0 {
		t.Fatalf("fork request reached the forge: %v %v", err, r.fk.writes)
	}
	rows, _ := r.a.store.AuditTail(1)
	if len(rows) != 1 || rows[0].Decision != "DENY" {
		t.Fatalf("audit: %+v", rows)
	}
}

func TestSecurityNeedsAutoMerge(t *testing.T) {
	r := newRig(t, "pr-hold")
	r.a.cfg.Security.Enabled = true
	if err := r.a.cfg.validate(); err == nil || !strings.Contains(err.Error(), "auto-merge") {
		t.Fatalf("validate: %v", err)
	}
}
