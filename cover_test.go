package main

import (
	"fmt"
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

// With covered_stale_days set, only a live PR that closes the issue, or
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

// Without covered_stale_days, any open PR that refers to the issue covers it.
func TestStaleCoverIsOptIn(t *testing.T) {
	r := coverRig(t)
	r.a.cfg.Intake.CoveredStaleDays = 0
	r.refer(20, "Refs #6", 10*day).Draft = true
	r.intake(t)
	if v, _, _ := r.a.store.Triage(beadID("o/r", 6)); v != "COVERED" {
		t.Fatalf("verdict %q, want COVERED", v)
	}
}
