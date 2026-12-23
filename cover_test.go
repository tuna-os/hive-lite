package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

// coverRig is a repo whose issue 6 is marked covered by a PR, with
// [intake] covered_stale_days = 3 and a triager that says ACTIONABLE.
func coverRig(t *testing.T) *rig {
	t.Helper()
	r := newRig(t, "auto-merge", `TRIAGE_JSON={"verdict":"ACTIONABLE","done_when":"go test ./...","rationale":"r"}`)
	r.a.cfg.Intake.Triage = true
	r.a.cfg.Intake.CoveredStaleDays = 3
	r.fk.issues[6] = &Issue{Number: 6, Title: "x", Labels: []Label{{"stage/040-covered-by-pr"}}, UpdatedAt: "t1"}
	r.fk.events = map[int][]map[string]any{6: {}}
	r.fk.commitAt = map[string]time.Time{}
	return r
}

// refer opens PR n, whose head commit is age old, and puts its reference to
// issue 6 on the issue's timeline.
func (r *rig) refer(n int, body string, age time.Duration) *fakePR {
	pr := &fakePR{}
	pr.Number, pr.Body, pr.State = n, body, "open"
	pr.Head.Ref, pr.Head.SHA = fmt.Sprintf("topic-%d", n), fmt.Sprintf("sha%d", n)
	pr.Head.Repo = &struct {
		FullName string `json:"full_name"`
	}{"o/r"}
	r.fk.prs[n] = pr
	r.fk.commitAt[pr.Head.SHA] = time.Now().Add(-age)
	r.fk.events[6] = append(r.fk.events[6], map[string]any{"event": "cross-referenced", "source": map[string]any{"issue": map[string]any{
		"number": n, "state": "open", "body": body, "pull_request": map[string]any{}, "repository": map[string]any{"full_name": "o/r"}}}})
	return pr
}

const day = 24 * time.Hour

// With covered_stale_days above 0, only a live PR that closes the issue, or
// hive-lite's own PR for it, keeps the issue parked.
func TestStalePRReleasesCoveredIssue(t *testing.T) {
	person, bot := User{"ann"}, User{"renovate[bot]"}
	for name, c := range map[string]struct {
		setup   func(r *rig)
		covered bool
	}{
		"fresh draft":                        {func(r *rig) { r.refer(20, "Closes #6", time.Hour).Draft = true }, true},
		"stale draft":                        {func(r *rig) { r.refer(20, "Closes #6", 10*day).Draft = true }, false},
		"stale PR that is not a draft":       {func(r *rig) { r.refer(20, "Closes #6", 10*day) }, false},
		"conflicting PR":                     {func(r *rig) { r.refer(20, "Closes #6", time.Hour).MergeableState = "dirty" }, false},
		"PR that only mentions the issue":    {func(r *rig) { r.refer(20, "Refs #6, closes #60", time.Hour) }, false},
		"PR that closes it by its full name": {func(r *rig) { r.refer(20, "Fixes: o/r#6", time.Hour) }, true},
		"PR that closes it by its URL":       {func(r *rig) { r.refer(20, "resolves https://github.com/o/r/issues/6", time.Hour) }, true},
		"hive-lite's partial PR":             {func(r *rig) { r.refer(20, "Refs #6", time.Hour).Head.Ref = branchFor(6) }, true},
		"hive-lite's stale PR":               {func(r *rig) { r.refer(20, "Refs #6", 10*day).Head.Ref = branchFor(6) }, false},
		"a fork's hive-lite branch": {func(r *rig) {
			pr := r.refer(20, "Refs #6", time.Hour)
			pr.Head.Ref, pr.Head.Repo.FullName = branchFor(6), "ann/r"
		}, false},
		"closed PR": {func(r *rig) {
			r.refer(20, "Closes #6", time.Hour).State = "closed"
			r.fk.events[6][0]["source"].(map[string]any)["issue"].(map[string]any)["state"] = "closed"
		}, false},
		"stale commits, a person commented": {func(r *rig) {
			r.refer(20, "Closes #6", 10*day).Draft = true
			r.fk.comments[20] = []Comment{{Body: "still on it", User: person, CreatedAt: time.Now().Add(-day)}}
		}, true},
		"stale commits, a person reviewed": {func(r *rig) {
			r.refer(20, "Closes #6", 10*day).reviews = []Review{{Body: "nearly", User: person, SubmittedAt: time.Now().Add(-day)}}
		}, true},
		"stale commits, only automation or old comments": {func(r *rig) {
			r.refer(20, "Closes #6", 10*day)
			r.fk.comments[20] = []Comment{
				{Body: "from long ago", User: person, CreatedAt: time.Now().Add(-9 * day)},
				{Body: "rebased", User: bot, CreatedAt: time.Now()},
				{Body: "done\n\n-- hive: backend=x", User: person, CreatedAt: time.Now()},
			}
		}, false},
		"a stale and a live PR": {func(r *rig) {
			r.refer(20, "Closes #6", time.Hour)
			r.refer(21, "Closes #6", 10*day)
		}, true},
		"live PR past the first 100 events": {func(r *rig) {
			for range 150 {
				r.fk.events[6] = append(r.fk.events[6], map[string]any{"event": "labeled"})
			}
			r.refer(20, "Closes #6", time.Hour)
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			r := coverRig(t)
			c.setup(r)
			r.intake(t)
			want := "ACTIONABLE"
			if c.covered {
				want = "COVERED"
			}
			if v, _, _ := r.a.store.Triage(beadID("o/r", 6)); v != want {
				t.Fatalf("verdict %q, want %s", v, want)
			}
			if got := hasLabel(r.fk.issues[6].Labels, "stage/040-covered-by-pr"); got != c.covered {
				t.Fatalf("labels: %v", r.fk.issues[6].Labels)
			}
			for n, pr := range r.fk.prs {
				if pr.State == "closed" && name != "closed PR" || len(r.fk.comments[n]) > 3 {
					t.Fatalf("PR #%d was touched: %+v", n, pr)
				}
			}
		})
	}
}

// GitHub computes a PR's mergeability on demand: until it says, the issue is
// neither released nor parked for a day, and the next tick looks again.
func TestCoverWaitsForMergeability(t *testing.T) {
	r := coverRig(t)
	pr := r.refer(20, "Closes #6", time.Hour)
	pr.MergeableState = "unknown"
	r.intake(t)
	if v, _, _ := r.a.store.Triage(beadID("o/r", 6)); v != "" {
		t.Fatalf("verdict %q before GitHub knew whether the PR conflicts", v)
	}
	pr.MergeableState = "dirty"
	r.intake(t)
	if v, _, _ := r.a.store.Triage(beadID("o/r", 6)); v != "ACTIONABLE" {
		t.Fatalf("verdict %q, want ACTIONABLE", v)
	}
}

// covered_stale_days = -1 opts out: any open PR that refers to the issue
// covers it.
func TestStaleCoverOptOut(t *testing.T) {
	r := coverRig(t)
	r.a.cfg.Intake.CoveredStaleDays = -1
	r.refer(20, "Refs #6", 10*day).Draft = true
	r.intake(t)
	if v, _, _ := r.a.store.Triage(beadID("o/r", 6)); v != "COVERED" {
		t.Fatalf("verdict %q, want COVERED", v)
	}
}

// The live-PR rule is on by default, at 3 days.
func TestCoveredStaleDaysDefault(t *testing.T) {
	for set, want := range map[int]int{0: 3, -1: -1, 7: 7} {
		var c Config
		c.Intake.CoveredStaleDays = set
		c.defaults()
		if got := c.Intake.CoveredStaleDays; got != want {
			t.Errorf("covered_stale_days = %d became %d, want %d", set, got, want)
		}
	}
}

// statusText is what `hive-lite status` prints.
func statusText(t *testing.T, a *app) string {
	t.Helper()
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan string)
	go func() {
		p, _ := io.ReadAll(pr)
		got <- string(p)
	}()
	old := os.Stdout
	os.Stdout = pw
	defer func() { os.Stdout = old }()
	printStatus(a.status())
	pw.Close()
	return <-got
}

// Status counts the issues marked covered by a PR over the repos, and says
// how many of them no live PR is known to work: supply that is otherwise
// hidden. It reads what intake already listed, so the counts outlive a triage
// dropping the cached list, and status itself asks GitHub nothing.
func TestStatusCountsCoveredIssues(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.a.cfg.Forge.Repos = []string{"o/r", "o/two"}
	two := r.fk.addRepo("o/two")
	list := func() {
		t.Helper()
		for _, repo := range r.a.cfg.Forge.Repos {
			if _, err := r.a.intake.list(t.Context(), repo); err != nil {
				t.Fatal(err)
			}
		}
	}
	r.fk.issues[1] = &Issue{Number: 1, Title: "not covered", UpdatedAt: "t1"}
	list()
	if s := statusText(t, r.a); strings.Contains(s, "covered by a PR") {
		t.Fatalf("a line about no covered issues:\n%s", s)
	}

	covered := func(fk *fakeGH, n int, more ...string) {
		is := &Issue{Number: n, Title: "x", UpdatedAt: "t1", Labels: []Label{{"stage/040-covered-by-pr"}}}
		for _, l := range more {
			is.Labels = append(is.Labels, Label{l})
		}
		fk.issues[n] = is
	}
	verdict := func(repo string, n int, v string, age time.Duration) {
		t.Helper()
		id := beadID(repo, n)
		r.a.store.SetTriage(id, repo, n, "t1", v, "")
		if _, err := r.a.store.db.Exec(`UPDATE triage SET at = ? WHERE id = ?`, time.Now().Add(-age).Unix(), id); err != nil {
			t.Fatal(err)
		}
	}
	covered(r.fk, 2) // a live PR
	verdict("o/r", 2, "COVERED", time.Hour)
	covered(r.fk, 3) // a live PR, too long ago to still trust
	verdict("o/r", 3, "COVERED", 25*time.Hour)
	covered(r.fk, 4) // a tracker
	verdict("o/r", 4, "SKIP", 10*day)
	covered(r.fk, 5, r.a.cfg.Labels.Hold)      // held
	covered(r.fk, 6, "blocked")                // a skip label
	covered(r.fk, 7)                           // never looked at
	covered(r.fk, 8, "stage/010-actionable")   // the backlog's
	covered(two, 2)                            // the same number in another repo
	covered(two, 9, r.a.cfg.Labels.NeedsHuman) // escalated
	verdict("o/two", 9, "FAILED", time.Hour)   // held, whatever triage said
	verdict("o/gone", 2, "COVERED", time.Hour) // not a repo of this spoke
	r.a.intake.forget("o/r")
	r.a.intake.forget("o/two")
	list()

	const want = "covered by a PR: 9 issues · 1 with a live PR · 4 skipped or held · 4 with no live PR confirmed\n"
	check := func(when string) {
		t.Helper()
		if s := statusText(t, r.a); !strings.Contains(s, want) {
			t.Fatalf("%s: status lacks %q:\n%s", when, want, s)
		}
		p, _ := json.Marshal(r.a.status())
		if js := `"covered":{"total":9,"live":1,"held":4,"unconfirmed":4}`; !strings.Contains(string(p), js) {
			t.Fatalf("%s: the JSON lacks %s:\n%s", when, js, p)
		}
	}
	check("after listing")
	r.a.intake.forget("o/r")
	r.a.intake.forget("o/two")
	before := r.a.gh.APIStats().Requests
	check("after forget")
	if n := r.a.gh.APIStats().Requests - before; n != 0 {
		t.Fatalf("status made %d GitHub requests", n)
	}

	r.a.intake = nil // status read from the database, with no daemon
	if s := statusText(t, r.a); strings.Contains(s, "covered by a PR") {
		t.Fatalf("a count without intake's lists:\n%s", s)
	}
}
