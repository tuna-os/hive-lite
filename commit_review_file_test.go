package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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

// fileRig is a rig with gate issue #14 and a saved report of fs.
func fileRig(t *testing.T, fs ...SecurityFinding) (*rig, *CommitReview) {
	t.Helper()
	r := newRig(t, "auto-merge", "FAKE_TOKEN=gh-hive-lite[bot]")
	r.fk.issues[14] = &Issue{Number: 14, Title: "gate", Body: "- [ ] approve"}
	return r, &CommitReview{Repo: "o/r", Commit: strings.Repeat("a", 40), RunID: fileRunID, Model: "gpt-x", Family: "openai",
		Findings: fs, Approval: approvalPending}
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
	for _, c := range []struct{ list, post int }{{0, 403}, {0, 422}, {403, 0}, {404, 0}, {500, 0}} {
		r, rep := fileRig(t, fileFinding("hole", vecCritical), fileFinding("med", vecMedium))
		r.fk.advisoryListCode, r.fk.advisoryPostCode = c.list, c.post
		got, err := fileReview(r, rep, "high")
		if err == nil || !strings.Contains(err.Error(), "finding 1") || !strings.Contains(err.Error(), "repository_advisories: write") {
			t.Errorf("%+v: error %v", c, err)
		}
		if len(got) != 2 || got[0].Issue != 0 || got[0].Error == "" || got[1].Issue == 0 || got[1].Error != "" {
			t.Errorf("%+v: %+v", c, got)
		}
		r.fk.mu.Lock()
		if is := r.filedIssues(); len(is) != 1 || is[0].Title != "security-review: med-title" {
			t.Errorf("%+v: issues %+v", c, is)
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
		"unknown account": {"high", 14, func(r *rig, _ *CommitReview) { os.Setenv("FAKE_TOKEN", "other") }, "account"},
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
	f.Description = "cc @octocat and &#64;octocat, closes #14\n" + reviewMarker(fileRunID, 2, kindIssue) + "\n```\nnever closed"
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
	for _, s := range []string{"@octocat", "&#64;", "closes #14"} {
		if strings.Contains(is.Title+is.Body, s) {
			t.Errorf("%q survived:\n%s\n%s", s, is.Title, is.Body)
		}
	}
	if strings.Count(is.Title+is.Body, "<!--") != 1 || strings.Count(is.Title+is.Body, "-->") != 1 {
		t.Errorf("comment markers survived:\n%s", is.Body)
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
