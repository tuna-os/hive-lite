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

func TestStaleCoverOptOut(t *testing.T) {
	r := coverRig(t)
	r.a.cfg.Intake.CoveredStaleDays = -1
	r.refer(20, "Refs #6", 10*day).Draft = true
	r.intake(t)
	if v, _, _ := r.a.store.Triage(beadID("o/r", 6)); v != "COVERED" {
		t.Fatalf("verdict %q, want COVERED", v)
	}
}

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
	covered(r.fk, 2)
	verdict("o/r", 2, "COVERED", time.Hour)
	covered(r.fk, 3)
	verdict("o/r", 3, "COVERED", 25*time.Hour)
	covered(r.fk, 4)
	verdict("o/r", 4, "SKIP", 10*day)
	covered(r.fk, 5, r.a.cfg.Labels.Hold)
	covered(r.fk, 6, "blocked")
	covered(r.fk, 7)
	covered(r.fk, 8, "stage/010-actionable")
	covered(two, 2)
	covered(two, 9, r.a.cfg.Labels.NeedsHuman)
	verdict("o/two", 9, "FAILED", time.Hour)
	verdict("o/gone", 2, "COVERED", time.Hour)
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

	r.a.intake = nil
	if s := statusText(t, r.a); strings.Contains(s, "covered by a PR") {
		t.Fatalf("a count without intake's lists:\n%s", s)
	}
}

func TestReleaseCoveredIssueTriageWillNot(t *testing.T) {
	stored := func(r *rig) { r.a.store.SetTriageCat(beadID("o/r", 6), "o/r", 6, "t1", "SKIP", "cat", "why") }
	bot := func(r *rig) {
		r.a.cfg.Intake.TriageMaintainer, r.a.cfg.Governor.Maintainer = true, "ann"
		r.fk.issues[6].User = User{"renovate[bot]"}
	}
	for name, c := range map[string]struct {
		setup          func(r *rig)
		released       bool
		verdict, after string
	}{
		"stored SKIP, stale PR":       {func(r *rig) { stored(r); r.refer(20, "Closes #6", 10*day) }, true, "SKIP", "why"},
		"stored SKIP, conflicting PR": {func(r *rig) { stored(r); r.refer(20, "Closes #6", time.Hour).MergeableState = "dirty" }, true, "SKIP", "why"},
		"stored SKIP, live PR":        {func(r *rig) { stored(r); r.refer(20, "Closes #6", time.Hour) }, false, "SKIP", "why"},
		"stored SKIP, error":          {func(r *rig) { stored(r); r.fk.failPath = "/timeline" }, false, "SKIP", "why"},
		"stored SKIP, held": {func(r *rig) {
			stored(r)
			r.fk.issues[6].Labels = append(r.fk.issues[6].Labels, Label{r.a.cfg.Labels.Hold})
		}, false, "SKIP", "why"},
		"tracker title, no PR":  {func(r *rig) { r.fk.issues[6].Title = "[Epic] all" }, true, "SKIP", "tracker title"},
		"bot's issue, no PR":    {bot, true, "", ""},
		"bot's issue, live PR":  {func(r *rig) { bot(r); r.refer(20, "Closes #6", time.Hour) }, false, "", ""},
		"bot's issue, an error": {func(r *rig) { bot(r); r.fk.failPath = "/timeline" }, false, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			r := coverRig(t)
			r.fk.touchOnUnlabel = true
			c.setup(r)
			for range 3 {
				r.intake(t)
			}
			if got := !hasLabel(r.fk.issues[6].Labels, "stage/040-covered-by-pr"); got != c.released {
				t.Fatalf("released %v, labels: %v", got, r.fk.issues[6].Labels)
			}
			id := beadID("o/r", 6)
			verdict, why := r.a.store.TriageNote(id)
			if verdict != c.verdict || why != c.after || len(r.fk.comments[6]) != 0 || hasLabel(r.fk.issues[6].Labels, "stage/010-actionable") {
				t.Fatalf("triaged: %q %q, labels %v", verdict, why, r.fk.issues[6].Labels)
			}
			if _, updated, _ := r.a.store.Triage(id); verdict == "SKIP" && updated != r.fk.issues[6].UpdatedAt {
				t.Fatalf("stored %q, the issue is at %q", updated, r.fk.issues[6].UpdatedAt)
			}
		})
	}
}

// A label that keeps the covered label on a SKIP verdict keeps it on every later
// intake pass too.
func TestReleaseLeavesIssuesIntakeMayNotAdmit(t *testing.T) {
	paths := map[string]func(r *rig){
		"stored SKIP": func(r *rig) { r.a.store.SetTriage(beadID("o/r", 6), "o/r", 6, "t1", "SKIP", "why") },
		"bot's issue": func(r *rig) {
			r.a.cfg.Intake.TriageMaintainer, r.a.cfg.Governor.Maintainer = true, "ann"
			r.fk.issues[6].User = User{"renovate[bot]"}
		},
		"tracker title": func(r *rig) { r.fk.issues[6].Title = "[Epic] all" },
		"SKIP verdict": func(r *rig) {
			is := *r.fk.issues[6]
			if err := r.a.intake.apply(t.Context(), "", "o/r", &is, &triageVerdict{Verdict: "SKIP", Rationale: "r"}, "fake"); err != nil {
				t.Fatal(err)
			}
		},
	}
	for _, label := range []string{"needs-human/agent-hopeless", "hive/needs-operator", "pinned", "tracker"} {
		for path, setup := range paths {
			t.Run(label+", "+path, func(t *testing.T) {
				r := coverRig(t)
				r.fk.touchOnUnlabel = true
				r.fk.issues[6].Labels = append(r.fk.issues[6].Labels, Label{label})
				r.refer(20, "Closes #6", 10*day)
				setup(r)
				r.intake(t)
				r.intake(t)
				if !hasLabel(r.fk.issues[6].Labels, "stage/040-covered-by-pr") {
					t.Fatalf("released, labels: %v", r.fk.issues[6].Labels)
				}
			})
		}
	}
}

func TestLiveCoversDoNotStarveRelease(t *testing.T) {
	r := coverRig(t)
	r.a.cfg.Intake.CoveredStaleDays = -1
	r.fk.events, r.fk.timeline = nil, map[int]string{}
	for n := 6; n <= 12; n++ {
		r.fk.issues[n] = &Issue{Number: n, Title: "x", Labels: []Label{{"stage/040-covered-by-pr"}}, UpdatedAt: "t1"}
		r.a.store.SetTriage(beadID("o/r", n), "o/r", n, "t1", "SKIP", "why")
		if n > 6 { // listed first
			r.fk.timeline[n] = "open"
		}
	}
	r.intake(t)
	r.intake(t)
	if hasLabel(r.fk.issues[6].Labels, "stage/040-covered-by-pr") {
		t.Fatal("issues with a live PR used up every lookup")
	}
}

func TestSkipVerdictReleasesOnlyWithoutLivePR(t *testing.T) {
	for name, live := range map[string]bool{"no live PR": false, "live PR": true} {
		t.Run(name, func(t *testing.T) {
			r := coverRig(t)
			if live {
				r.refer(20, "Closes #6", time.Hour)
			}
			is := *r.fk.issues[6]
			if err := r.a.intake.apply(t.Context(), "", "o/r", &is, &triageVerdict{Verdict: "SKIP", Rationale: "r"}, "fake"); err != nil {
				t.Fatal(err)
			}
			if got := hasLabel(r.fk.issues[6].Labels, "stage/040-covered-by-pr"); got != live {
				t.Fatalf("labels: %v", r.fk.issues[6].Labels)
			}
		})
	}
}

func skipVerdict(r *rig) {
	r.a.cfg.Agents["fake"].Env["TRIAGE_JSON"] = `{"verdict":"SKIP","rationale":"r"}`
}

func deletes(t *testing.T, r *rig) (n int) {
	t.Helper()
	rows, err := r.a.store.AuditTail(1000)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range rows {
		if a.Method == "DELETE" {
			n++
		}
	}
	return n
}

// Advisory mode forbids removing a label: nothing tries, and a SKIP is stored.
func TestAdvisoryModeKeepsCoveredLabelAndSkip(t *testing.T) {
	for name, c := range map[string]struct {
		setup        func(r *rig)
		verdict, why string
	}{
		"SKIP verdict": {skipVerdict, "SKIP", "r"},
		"stored SKIP":  {func(r *rig) { r.a.store.SetTriage(beadID("o/r", 6), "o/r", 6, "t1", "SKIP", "why") }, "SKIP", "why"},
		"bot's issue": {func(r *rig) {
			r.a.cfg.Intake.TriageMaintainer, r.a.cfg.Governor.Maintainer = true, "ann"
			r.fk.issues[6].User = User{"renovate[bot]"}
		}, "", ""},
		"tracker title": {func(r *rig) { r.fk.issues[6].Title = "[Epic] all" }, "SKIP", "tracker title"},
	} {
		t.Run(name, func(t *testing.T) {
			r := coverRig(t)
			r.a.cfg.Governor.AutonomyMode = "advisory"
			c.setup(r)
			r.intake(t)
			r.intake(t)
			if verdict, why := r.a.store.TriageNote(beadID("o/r", 6)); verdict != c.verdict || why != c.why {
				t.Fatalf("stored %q %q", verdict, why)
			}
			if n := deletes(t, r); n != 0 || !hasLabel(r.fk.issues[6].Labels, "stage/040-covered-by-pr") {
				t.Fatalf("%d removals tried, labels: %v", n, r.fk.issues[6].Labels)
			}
		})
	}
}

func TestSkipIsStoredWhenTheReleaseFails(t *testing.T) {
	r := coverRig(t)
	r.fk.touchOnUnlabel = true
	r.fk.removeLabelFailures = 1
	skipVerdict(r)
	r.intake(t)
	id := beadID("o/r", 6)
	if verdict, why := r.a.store.TriageNote(id); verdict != "SKIP" || why != "r" {
		t.Fatalf("stored %q %q", verdict, why)
	}
	// Another triage would answer this.
	r.a.cfg.Agents["fake"].Env["TRIAGE_JSON"] = `{"verdict":"ACTIONABLE","done_when":"x","rationale":"again"}`
	r.intake(t)
	if hasLabel(r.fk.issues[6].Labels, "stage/040-covered-by-pr") {
		t.Fatalf("not released, labels: %v", r.fk.issues[6].Labels)
	}
	if verdict, why := r.a.store.TriageNote(id); verdict != "SKIP" || why != "r" {
		t.Fatalf("triaged again: %q %q", verdict, why)
	}
}

// A removal that fails changes nothing, so the cached list stays good.
func TestFailedReleaseKeepsTheCachedList(t *testing.T) {
	r := coverRig(t)
	r.a.store.SetTriage(beadID("o/r", 6), "o/r", 6, "t1", "SKIP", "why")
	r.fk.removeLabelFailures = 1
	issues, err := r.a.intake.list(t.Context(), "o/r")
	if err != nil {
		t.Fatal(err)
	}
	r.a.intake.candidate(t.Context(), "o/r", issues)
	if _, ok := r.a.intake.lists["o/r"]; !ok || deletes(t, r) != 1 {
		t.Fatalf("list cached %v, %d removals tried", ok, deletes(t, r))
	}
}
