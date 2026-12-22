package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const (
	vecCritical = "CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H" // 9.8
	vecHigh     = "CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:N/A:N" // 7.5
	vecMedium   = "CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:L/I:N/A:N" // 5.3
	fileRunID   = "20261222-150405-0123456789ab"
)

// fileFinding is a finding whose every text is recognisable by name.
func fileFinding(name, vector string) SecurityFinding {
	f := SecurityFinding{Title: name + "-title", Severity: "none", EnforcementPoint: name + "-point", Location: name + "/src.rs:1",
		TargetMilestone: name + "-milestone", Description: name + "-description"}
	f.CVSS.Vector = vector
	return f
}

var testAppKey = sync.OnceValue(func() *rsa.PrivateKey {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return key
})

// fileRig is a rig with gate issue #14 and a saved report of fs. hive-lite is
// an App with every permission it needs.
func fileRig(t *testing.T, fs ...SecurityFinding) (*rig, *CommitReview) {
	t.Helper()
	r := newRig(t, "auto-merge", "FAKE_TOKEN=gh-hive-lite[bot]")
	r.a.gh.key, r.a.cfg.Forge.AppID, r.a.cfg.Forge.InstallationID = testAppKey(), 1, 1
	r.auth(map[string]string{"issues": "write", "repository_advisories": "write"})
	r.fk.issues[14] = &Issue{Number: 14, Title: "gate", Body: "- [ ] approve"}
	return r, &CommitReview{Repo: "o/r", Commit: strings.Repeat("a", 40), RunID: fileRunID, Model: "gpt-x", Family: "openai",
		Findings: fs, Approval: approvalPending}
}

// auth makes hive-lite's next installation token one that grants perms; nil
// is an answer that does not name them.
func (r *rig) auth(perms map[string]string) {
	r.fk.tokenPerms, r.a.gh.tok = perms, ""
}

func fileReview(r *rig, rep *CommitReview, bar string) ([]FiledFinding, error) {
	return r.a.forge.FileCommitReview(context.Background(), rep, 14, bar)
}

// filedIssues are the issues on the fake forge other than the gate.
func (r *rig) filedIssues() []*Issue {
	var out []*Issue
	for n, is := range r.fk.issues {
		if n > 100 {
			out = append(out, is)
		}
	}
	return out
}

// noLeak fails if text of the blocking finding called name is anywhere public,
// in the audit log or in msgs.
func (r *rig) noLeak(t *testing.T, name string, msgs ...any) {
	t.Helper()
	b, _ := json.Marshal(r.filedIssues())
	rows, _ := r.a.store.AuditTail(100)
	if len(rows) == 0 && len(r.fk.writes) > 0 {
		t.Error("the writes are not in the audit log")
	}
	for where, s := range map[string]string{"public issues": string(b), "audit": fmt.Sprint(rows), "messages": fmt.Sprint(msgs...)} {
		for _, secret := range []string{name + "-", name + "/", vecCritical, vecHigh, "9.8", "7.5", "critical"} {
			if strings.Contains(s, secret) {
				t.Errorf("%s: %q of a blocking finding got out: %s", where, secret, s)
			}
		}
	}
	if len(r.fk.comments) != 0 {
		t.Errorf("comments: %v", r.fk.comments)
	}
}

func TestReviewFileBelowTheBar(t *testing.T) {
	r, rep := fileRig(t, fileFinding("med", vecMedium))
	got, err := fileReview(r, rep, "high")
	if err != nil || len(got) != 1 || got[0].Number != 1 || got[0].Private || got[0].Issue == 0 || got[0].GHSA != "" || got[0].Existed {
		t.Fatalf("%+v %v", got, err)
	}
	is := r.fk.issues[got[0].Issue]
	if is.Title != "security-review: med-title" || len(is.Labels) != 0 {
		t.Errorf("issue: %+v", is)
	}
	for _, s := range []string{"medium", "5.3", vecMedium, "med-point", "med/src.rs:1", "med-milestone", "med-description", rep.Commit, "gpt-x", "openai", "Refs #14"} {
		if !strings.Contains(is.Body, s) {
			t.Errorf("the body lacks %q:\n%s", s, is.Body)
		}
	}
	if fmt.Sprint(r.fk.writes) != "[POST /issues]" { // so the gate is untouched
		t.Errorf("writes: %v", r.fk.writes)
	}
}

// 7.5 is exactly "high"; the file says "none", which is ignored.
func TestReviewFileAtTheBarIsPrivate(t *testing.T) {
	r, rep := fileRig(t, fileFinding("hole", vecHigh))
	got, err := fileReview(r, rep, "high")
	if err != nil || len(got) != 1 || !got[0].Private || got[0].GHSA != "GHSA-aaaa-bbbb-0001" || got[0].Issue == 0 {
		t.Fatalf("%+v %v", got, err)
	}
	r.noLeak(t, "hole", err)
	is := r.fk.issues[got[0].Issue]
	if is.Title != "security-review: blocking finding 1 of review "+fileRunID || !strings.Contains(is.Body, got[0].GHSA) || !strings.Contains(is.Body, "Refs #14") {
		t.Errorf("reference: %+v", is)
	}
	ad := r.fk.advisories[0]
	if _, both := ad["severity"]; both || ad["cvss_vector_string"] != vecHigh || ad["summary"] != "hole-title" || ad["state"] != "draft" {
		t.Errorf("advisory: %v", ad)
	}
	if vs, _ := ad["vulnerabilities"].([]any); len(vs) != 1 {
		t.Errorf("vulnerabilities: %v", ad["vulnerabilities"])
	}
	if d := ad["description"].(string); !strings.Contains(d, "hole-description") || !strings.Contains(d, "hole/src.rs:1") {
		t.Errorf("description: %s", d)
	}
	if fmt.Sprint(r.fk.writes) != "[POST /security-advisories POST /issues]" {
		t.Errorf("writes: %v", r.fk.writes)
	}
}

func TestReviewFileFailsClosedWithoutAdvisories(t *testing.T) {
	for _, c := range []struct {
		list, post int
		hidden     bool // a public repository: the list answers 200, without the drafts
	}{{0, 403, false}, {0, 422, false}, {403, 0, false}, {404, 0, false}, {500, 0, false}, {0, 0, true}} {
		r, rep := fileRig(t, fileFinding("hole", vecCritical), fileFinding("med", vecMedium))
		if r.fk.advisoryHidden = c.hidden; c.hidden {
			r.auth(map[string]string{"issues": "write"})
		}
		r.fk.advisoryListCode, r.fk.advisoryPostCode = c.list, c.post
		got, err := fileReview(r, rep, "high")
		if err == nil || !strings.Contains(err.Error(), "finding 1") || !strings.Contains(err.Error(), "repository_advisories: write") {
			t.Errorf("%+v: error %v", c, err)
		}
		if len(got) != 2 || got[0].Issue != 0 || got[0].Error == "" {
			t.Fatalf("%+v: %+v", c, got)
		}
		r.fk.mu.Lock()
		is := r.filedIssues()
		if c.list == 500 { // it may well hold the other finding: a retry can tell
			if len(is) != 0 || got[1].Error == "" {
				t.Errorf("%+v: published without the list: %+v", c, got[1])
			}
		} else if len(is) != 1 || is[0].Title != "security-review: med-title" || got[1].Issue == 0 || got[1].Error != "" {
			t.Errorf("%+v: %+v, issues %+v", c, got[1], is)
		}
		if c.list == 403 || c.list == 404 || c.hidden {
			if !strings.Contains(got[1].Warning, "repository_advisories: write") {
				t.Errorf("%+v: the unread list is not reported: %+v", c, got[1])
			}
		} else if got[1].Warning != "" {
			t.Errorf("%+v: warning %q", c, got[1].Warning)
		}
		r.fk.mu.Unlock()
		r.noLeak(t, "hole", got[0].Error, err)
	}
}

func TestReviewFileTwiceCreatesNothing(t *testing.T) {
	r, rep := fileRig(t, fileFinding("hole", vecCritical), fileFinding("med", vecMedium))
	first, err := fileReview(r, rep, "high")
	if err != nil {
		t.Fatal(err)
	}
	r.fk.advisories[0]["state"] = "closed"
	// push hive-lite's items off the first page of both lists
	var older []map[string]any
	for i := range 150 {
		older = append(older, map[string]any{"ghsa_id": "GHSA-zzzz-zzzz-zzzz", "description": "x", "state": "published", "author": nil})
		r.fk.issues[i-1000] = &Issue{Number: i - 1000}
	}
	r.fk.advisories = append(older, r.fk.advisories...)
	for _, f := range first {
		r.fk.closed[f.Issue] = "completed"
	}
	r.fk.writes = nil
	for _, empty := range []bool{false, true} {
		if empty {
			if _, err := r.a.store.db.Exec(`DELETE FROM follow_ups`); err != nil {
				t.Fatal(err)
			}
		}
		again, err := fileReview(r, rep, "high")
		if err != nil || len(r.fk.writes) != 0 {
			t.Fatalf("empty store %v: %v, writes %v", empty, err, r.fk.writes)
		}
		for i := range again {
			if !again[i].Existed || again[i].Issue != first[i].Issue || again[i].GHSA != first[i].GHSA {
				t.Errorf("empty store %v: %+v, first %+v", empty, again[i], first[i])
			}
		}
	}
}

func TestReviewFileRetryCompletesAPartialRun(t *testing.T) {
	r, rep := fileRig(t, fileFinding("hole", vecCritical))
	r.fk.archived = true // the advisory is created, the public reference is not
	got, err := fileReview(r, rep, "high")
	if err == nil || got[0].GHSA == "" || got[0].Issue != 0 || len(r.fk.advisories) != 1 {
		t.Fatalf("%+v %v", got, err)
	}
	r.noLeak(t, "hole", err)
	// a higher bar on the retry must not publish what is already private
	r.fk.archived = false
	rep.Findings[0].CVSS.Vector = vecHigh
	if _, err := fileReview(r, rep, "critical"); err == nil || len(r.filedIssues()) != 0 {
		t.Errorf("published a finding that is tracked privately: %v", err)
	}
	rep.Findings[0].CVSS.Vector = vecCritical
	r.fk.writes = nil
	again, err := fileReview(r, rep, "high")
	if err != nil || again[0].GHSA != got[0].GHSA || again[0].Issue == 0 || fmt.Sprint(r.fk.writes) != "[POST /issues]" {
		t.Errorf("%+v %v, writes %v", again, err, r.fk.writes)
	}
}

// A finding that an advisory holds is not published under a higher bar,
// whatever the store and the public reference say about it.
func TestReviewFileHigherBarNeverPublishesAnAdvisory(t *testing.T) {
	for name, c := range map[string]struct {
		lost, forget bool // the advisory's POST answers an error; the store is emptied
		listCode     int  // of the retry
	}{
		"empty store":                      {forget: true},
		"lost answer":                      {lost: true},
		"lost answer, empty store":         {lost: true, forget: true},
		"lost answer, no list":             {lost: true, listCode: 403},
		"empty store, list fails for once": {forget: true, listCode: 502},
	} {
		t.Run(name, func(t *testing.T) {
			r, rep := fileRig(t, fileFinding("hole", vecHigh))
			r.fk.archived, r.fk.advisoryLost = !c.lost, c.lost
			if got, err := fileReview(r, rep, "high"); err == nil || len(r.fk.advisories) != 1 || got[0].Issue != 0 {
				t.Fatalf("%+v %v", got, err)
			}
			r.fk.archived, r.fk.advisoryLost, r.fk.advisoryListCode, r.fk.writes = false, false, c.listCode, nil
			if c.forget {
				if _, err := r.a.store.db.Exec(`DELETE FROM follow_ups`); err != nil {
					t.Fatal(err)
				}
			}
			got, err := fileReview(r, rep, "critical")
			if err == nil || got[0].Issue != 0 || len(r.fk.writes) != 0 {
				t.Errorf("published a finding that is tracked privately: %+v %v", got, err)
			}
			r.noLeak(t, "hole", err)
			// the bar it was filed under completes it, with the same advisory
			r.fk.advisoryListCode = 0
			got, err = fileReview(r, rep, "high")
			if err != nil || got[0].GHSA != "GHSA-aaaa-bbbb-0001" || got[0].Issue == 0 || fmt.Sprint(r.fk.writes) != "[POST /issues]" {
				t.Errorf("%+v %v, writes %v", got, err, r.fk.writes)
			}
		})
	}
}

// A public repository's list answers 200 also to a caller that cannot see the
// drafts. It counts as complete only if the token is known to grant them.
func TestReviewFileListWithoutDraftsIsNotTrusted(t *testing.T) {
	for name, c := range map[string]struct {
		perms map[string]string
		plain bool // a token from the environment, not an App
		sees  bool
		want  string // in the warning
	}{
		"no permission":       {perms: map[string]string{"issues": "write"}, want: "repository_advisories: write"},
		"permissions unknown": {want: "does not say"},
		"plain token":         {plain: true, want: "does not say"},
		"read permission":     {perms: map[string]string{"issues": "write", "repository_advisories": "read"}, sees: true},
	} {
		t.Run(name, func(t *testing.T) {
			r, rep := fileRig(t, fileFinding("hole", vecHigh))
			r.fk.archived = true // the draft is created, the public reference is not
			if _, err := fileReview(r, rep, "high"); err == nil || len(r.fk.advisories) != 1 {
				t.Fatalf("%v, advisories %v", err, r.fk.advisories)
			}
			r.fk.archived, r.fk.advisoryHidden, r.fk.writes = false, !c.sees, nil
			r.auth(c.perms)
			if c.plain {
				r.a.gh.key = nil
			}
			// this host's store knows about the draft
			if got, err := fileReview(r, rep, "critical"); err == nil || len(r.fk.writes) != 0 {
				t.Errorf("published against the store: %+v", got)
			}
			// another host's does not
			if _, err := r.a.store.db.Exec(`DELETE FROM follow_ups`); err != nil {
				t.Fatal(err)
			}
			if !c.sees {
				got, err := fileReview(r, rep, "high")
				if err == nil || got[0].Issue != 0 || len(r.fk.advisories) != 1 {
					t.Errorf("without the drafts, at the bar: %+v %v", got, err)
				}
				r.noLeak(t, "hole", err)
			}
			got, err := fileReview(r, rep, "critical")
			if c.sees {
				if err == nil || got[0].Issue != 0 || len(r.fk.writes) != 0 {
					t.Errorf("published a finding that is tracked privately: %+v %v", got, err)
				}
				return
			}
			if err != nil || got[0].Issue == 0 || !strings.Contains(got[0].Warning, c.want) {
				t.Errorf("published without a warning: %+v %v", got, err)
			}
		})
	}
}

// A clear refusal creates no advisory, so it does not bind the finding to the
// bar of that run.
func TestReviewFileRefusedAdvisoryLeavesTheBarOpen(t *testing.T) {
	r, rep := fileRig(t, fileFinding("med", vecMedium))
	r.fk.advisoryPostCode = 403
	if _, err := fileReview(r, rep, "medium"); err == nil {
		t.Fatal("the refusal is not an error")
	}
	if got, err := fileReview(r, rep, "high"); err != nil || got[0].Issue == 0 {
		t.Errorf("%+v %v", got, err)
	}
}

// Without a store that remembers it, no advisory is created and nothing is
// published.
func TestReviewFileBrokenStoreCreatesNothing(t *testing.T) {
	for _, sql := range []string{
		`DROP TABLE follow_ups`,
		`CREATE TRIGGER full BEFORE INSERT ON follow_ups BEGIN SELECT RAISE(FAIL, 'disk full'); END`,
	} {
		r, rep := fileRig(t, fileFinding("hole", vecHigh))
		if _, err := r.a.store.db.Exec(sql); err != nil {
			t.Fatal(err)
		}
		if _, err := fileReview(r, rep, "high"); err == nil || len(r.fk.writes) != 0 {
			t.Errorf("%s: %v, writes %v", sql, err, r.fk.writes)
		}
	}
	r, rep := fileRig(t, fileFinding("med", vecMedium))
	if _, err := r.a.store.db.Exec(`DROP TABLE follow_ups`); err != nil {
		t.Fatal(err)
	}
	if _, err := fileReview(r, rep, "high"); err == nil || len(r.fk.writes) != 0 {
		t.Errorf("published without the store: %v, writes %v", err, r.fk.writes)
	}
}

func TestReviewFileListingFailureCreatesNothing(t *testing.T) {
	r, rep := fileRig(t, fileFinding("hole", vecCritical), fileFinding("med", vecMedium))
	r.fk.issueListCode = 502
	if _, err := fileReview(r, rep, "high"); err == nil || len(r.fk.writes) != 0 {
		t.Errorf("%v, writes %v", err, r.fk.writes)
	}
}

// Somebody else's item with the marker must not suppress a finding.
func TestReviewFileIgnoresForgedMarkers(t *testing.T) {
	r, rep := fileRig(t, fileFinding("hole", vecCritical), fileFinding("med", vecMedium))
	r.fk.issues[50] = &Issue{Number: 50, User: User{"mallory"}, Body: reviewMarker(fileRunID, 2, kindIssue)}
	r.fk.issues[51] = &Issue{Number: 51, User: User{"other[bot]"}, Body: reviewMarker(fileRunID, 1, kindReference)}
	r.fk.advisories = []map[string]any{
		{"ghsa_id": "GHSA-evil-evil-evil", "description": reviewMarker(fileRunID, 1, kindAdvisory), "author": map[string]any{"login": "mallory"}},
		{"ghsa_id": "GHSA-evil-evil-evil", "description": reviewMarker(fileRunID, 1, kindAdvisory), "submission": map[string]any{"accepted": false}},
	}
	got, err := fileReview(r, rep, "high")
	if err != nil || len(r.filedIssues()) != 2 || len(r.fk.advisories) != 3 || got[0].GHSA == "GHSA-evil-evil-evil" {
		t.Errorf("%+v %v", got, err)
	}
}

func TestReviewFileRefusals(t *testing.T) {
	for name, c := range map[string]struct {
		bar  string
		gate int
		edit func(*rig, *CommitReview)
		want string
	}{
		"no bar":          {"", 14, nil, "-private-from"},
		"unknown bar":     {"severe", 14, nil, "-private-from"},
		"none as bar":     {"none", 14, nil, "-private-from"},
		"unmanaged repo":  {"high", 14, func(_ *rig, q *CommitReview) { q.Repo = "o/else" }, "manages"},
		"short sha":       {"high", 14, func(_ *rig, q *CommitReview) { q.Commit = "abc" }, "SHA"},
		"no run id":       {"high", 14, func(_ *rig, q *CommitReview) { q.RunID = "" }, "run_id"},
		"unsafe run id":   {"high", 14, func(_ *rig, q *CommitReview) { q.RunID = "a --> @x" }, "run_id"},
		"no gate":         {"high", 0, nil, "-gate"},
		"missing gate":    {"high", 15, nil, "gate"},
		"gate is a PR":    {"high", 14, func(r *rig, _ *CommitReview) { r.fk.issues[14].PullRequest = &struct{}{} }, "pull request"},
		"advisory mode":   {"high", 14, func(r *rig, _ *CommitReview) { r.a.cfg.Governor.AutonomyMode = "advisory" }, "advisory"},
		"unknown account": {"high", 14, func(r *rig, _ *CommitReview) { r.a.gh.key = nil; os.Setenv("FAKE_TOKEN", "other") }, "account"},
		"bad vector": {"high", 14, func(_ *rig, q *CommitReview) {
			q.Findings = append(q.Findings, fileFinding("bad", "CVSS:3.1/secret"))
		}, "finding 2"},
	} {
		t.Run(name, func(t *testing.T) {
			r, rep := fileRig(t, fileFinding("med", vecMedium))
			if c.edit != nil {
				c.edit(r, rep)
			}
			_, err := r.a.forge.FileCommitReview(context.Background(), rep, c.gate, c.bar)
			if err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "secret") {
				t.Errorf("error: %v", err)
			}
			if len(r.fk.writes) != 0 {
				t.Errorf("writes: %v", r.fk.writes)
			}
		})
	}
}

func TestReviewFileNeutralisesAgentText(t *testing.T) {
	f := fileFinding("med", vecMedium)
	f.Title = "A\n@octocat <!-- x --> " + strings.Repeat("é", 500)
	f.Location = "a\n" + reviewMarker(fileRunID, 2, kindIssue)
	f.Description = "cc @octocat and &#64;octocat, closes #14, fixes GH-14, resolves https://github.com/o/r/issues/14\n" + reviewMarker(fileRunID, 2, kindIssue) + "\n```\nnever closed"
	r, rep := fileRig(t, f, fileFinding("two", vecMedium))
	if _, err := fileReview(r, rep, "high"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.a.store.db.Exec(`DELETE FROM follow_ups`); err != nil {
		t.Fatal(err)
	}
	again, err := fileReview(r, rep, "high")
	if err != nil || again[0].Issue == again[1].Issue || len(r.filedIssues()) != 2 {
		t.Fatalf("a forged marker counted: %+v %v", again, err)
	}
	is := r.fk.issues[again[0].Issue]
	if strings.Contains(is.Title, "\n") || len([]rune(is.Title)) > 256 {
		t.Errorf("title: %q", is.Title)
	}
	for _, s := range []string{"@octocat", "&#64;", "closes #14", "GH-14", "issues/14"} {
		if strings.Contains(is.Title+is.Body, s) {
			t.Errorf("%q survived:\n%s\n%s", s, is.Title, is.Body)
		}
	}
	if strings.Count(is.Title+is.Body, "<!--") != 1 || strings.Count(is.Title+is.Body, "-->") != 1 {
		t.Errorf("comment markers survived:\n%s", is.Body)
	}
}

func TestInertText(t *testing.T) {
	const z = "\u200b"
	for in, want := range map[string]string{
		"@octocat":                         "@" + z + "octocat",
		"#14 o/r#14":                       "#" + z + "14 o/r#" + z + "14",
		"GH-14, gh-15 _GH-1_":              "GH-" + z + "14, gh-" + z + "15 _GH-" + z + "1_",
		`GH\-14`:                           `GH\-` + z + "14",
		"https://github.com/o/r/issues/14": "https://github.com/o/r/issues/" + z + "14",
		"[x](HTTPS://GitHub.com/o/r/Pull/14#issue-1)":     "[x](HTTPS://GitHub.com/o/r/Pull/" + z + "14#issue-1)",
		"github.com/o/r/pulls/1 /o/r/discussions/2":       "github.com/o/r/pulls/" + z + "1 /o/r/discussions/" + z + "2",
		`[x](https://github.com/o/r\/issues\/14)`:         `[x](https://github.com/o/r\/issues\/` + z + "14)",
		"&#64;a &#x40;a &commat;a &num;1":                 "&" + z + "#" + z + "64;a &" + z + "#x40;a &" + z + "commat;a &" + z + "num;1",
		"<b>&#64octocat</b>":                              "<b>&" + z + "#" + z + "64octocat</b>", // HTML needs no semicolon
		"GH&#45;14 &#71;H-14 github.com/o/r/issues&#47;1": "GH&" + z + "#" + z + "45;14 &" + z + "#" + z + "71;H-14 github.com/o/r/issues&" + z + "#" + z + "47;1",
	} {
		if got := inertText(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
	// ordinary code must survive a copy and paste
	for _, code := range []string{
		"fn f(&self, x: &mut T) -> &'a str { a && b }", "?a=1&b=2", "let y = &self; g(&x, &notify);", "p = &buf[0]; n = a &0x1f;",
		"high-14 utf-8 SIGH-1", "https://github.com/o/r/blob/main/src/a.rs", `import "github.com/o/r/issues"`, "# Title", "#[derive(Debug)]", "#define X",
	} {
		if got := inertText(code); got != code {
			t.Errorf("code changed: %q became %q", code, got)
		}
	}
}

// The command reads the saved report and prints what it filed, also when a
// finding failed.
func TestCmdReviewFile(t *testing.T) {
	r, sha, prompts := reviewRig(t, answerReview, "luna:openai")
	t.Setenv("REVIEW_KEY", "real-key")
	t.Setenv("FAKE_TOKEN", "gh-hive-lite[bot]")
	data := filepath.Join(t.TempDir(), "data")
	cfg := reviewConfig(t, r, prompts, data, "http://127.0.0.1:1", "127.0.0.1:0")
	var report, out bytes.Buffer
	if err := cmdReview(cfg, reviewReq(sha, "claude"), &report); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "review.json")
	if err := os.WriteFile(path, report.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	r.fk.issues[14] = &Issue{Number: 14}
	r.fk.advisoryPostCode = 403
	var got struct{ Findings []FiledFinding }
	if err := cmdReviewFile(cfg, path, 14, "high", &out); err == nil {
		t.Error("a refused advisory did not fail the command")
	}
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || len(got.Findings) != 1 || got.Findings[0].Issue != 0 {
		t.Errorf("%v\n%s", err, out.String())
	}
	r.fk.advisoryPostCode = 0
	out.Reset()
	if err := cmdReviewFile(cfg, path, 14, "high", &out); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || got.Findings[0].GHSA == "" || got.Findings[0].Issue == 0 {
		t.Errorf("%v\n%s", err, out.String())
	}
}
