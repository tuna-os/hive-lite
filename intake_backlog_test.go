package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// backlogRig is a rig with triage on and the maintainer named.
func backlogRig(t *testing.T, triageJSON string, env ...string) *rig {
	t.Helper()
	r := newRig(t, "auto-merge", append([]string{"TRIAGE_JSON=" + triageJSON}, env...)...)
	r.a.cfg.Intake.Triage = true
	r.a.cfg.Governor.Maintainer = "boss"
	return r
}

func triageRuns(t *testing.T, log string) int {
	t.Helper()
	p, _ := os.ReadFile(log)
	return strings.Count(string(p), "You triage issue")
}

// An issue the older hive labelled actionable, which hive-lite never
// judged, is triaged once: told its labels are no verdict, given a
// done-when in the status comment, and not judged again.
func TestBacklogTriagesLabelledUnjudgedIssue(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r := backlogRig(t, `{"verdict":"ACTIONABLE","category":"done","done_when":"go test ./parser covers the empty file","rationale":"vague but good: sharpened"}`, "PROMPT_LOG="+log)
	r.fk.issues[5] = &Issue{Number: 5, Title: "parser is flaky", User: User{"boss"}, Labels: []Label{{"stage/010-actionable"}}, UpdatedAt: "2026-01-01T00:00:00Z"}
	r.intake(t)
	if v, _, _ := r.a.store.Triage(beadID("o/r", 5)); v != "ACTIONABLE" {
		t.Fatalf("verdict %q, want ACTIONABLE", v)
	}
	if m := r.a.store.TriageByRepo()["o/r"]; m["ACTIONABLE/done"] != 0 {
		t.Fatalf("a good issue kept a bad one's category: %v", m)
	}
	p, _ := os.ReadFile(log)
	for _, want := range []string{"judge it afresh", "(e) \"low_value\"", "(g) a physical or attended action", "Filed by: boss"} {
		if !strings.Contains(string(p), want) {
			t.Errorf("the backlog prompt lacks %q", want)
		}
	}
	cs := r.fk.comments[5]
	if len(cs) != 1 || !strings.Contains(cs[0].Body, statusMarker) || !strings.Contains(cs[0].Body, "Done when: go test ./parser covers the empty file") {
		t.Fatalf("want the done-when in the status comment: %+v", cs)
	}
	if n := strings.Count(labelNames(r.fk.issues[5].Labels), "stage/010-actionable"); n != 1 {
		t.Fatalf("labels: %v", r.fk.issues[5].Labels)
	}
	r.fk.issues[5].UpdatedAt = "2026-02-01T00:00:00Z" // agents comment on it: no second judgement
	r.intake(t)
	if n := triageRuns(t, log); n != 1 {
		t.Fatalf("%d triage runs, want 1", n)
	}
	// the governor's status comment keeps triage's done-when in view
	b, _ := r.a.store.Ensure("o/r", 5, "parser is flaky", beadID("o/r", 5))
	r.a.gov.status(t.Context(), "", b, "working on it", "")
	if c := r.fk.comments[5]; len(c) != 1 || !strings.Contains(c[0].Body, "**Done when** (triage): go test ./parser covers the empty file") {
		t.Fatalf("status comment: %+v", c)
	}
}

// Escalated issues, ones hive-lite is working, and ones an open hive-lite PR
// works are not judged; held and never-close labels keep it off too.
func TestBacklogSkipsEscalatedAndInProgress(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r := backlogRig(t, `{"verdict":"CLOSE","category":"done","close_reason":"completed","rationale":"done","evidence":[{"kind":"file","ref":"README.md","claim":"it is there"}]}`, "PROMPT_LOG="+log)
	r.a.cfg.Intake.BacklogPerTick = 10
	r.a.cfg.Intake.Parallel = 10
	st := []Label{{"stage/010-actionable"}}
	r.fk.issues[1] = &Issue{Number: 1, Title: "escalated", Labels: []Label{{"stage/010-actionable"}, {"hive-lite/needs-human"}}, UpdatedAt: "a"}
	r.fk.issues[2] = &Issue{Number: 2, Title: "operator", Labels: []Label{{"stage/010-actionable"}, {"hive-lite/needs-operator"}}, UpdatedAt: "a"}
	r.fk.issues[3] = &Issue{Number: 3, Title: "claimed", Labels: st, UpdatedAt: "a"}
	r.fk.issues[4] = &Issue{Number: 4, Title: "has a PR", Labels: st, UpdatedAt: "a"}
	r.fk.issues[6] = &Issue{Number: 6, Title: "pinned", Labels: []Label{{"stage/010-actionable"}, {"pinned"}}, UpdatedAt: "a"}
	r.fk.issues[8] = &Issue{Number: 8, Title: "escalated bead", Labels: st, UpdatedAt: "a"}
	for n, stage := range map[int]string{3: StClaimed, 8: StActionable} {
		b, err := r.a.store.Ensure("o/r", n, "x", beadID("o/r", n))
		if err != nil {
			t.Fatal(err)
		}
		b.Stage, b.Escalated = stage, n == 8
		r.a.store.Save(b)
	}
	pr := &fakePR{}
	pr.Number, pr.State, pr.Head.Ref, pr.Base.Ref = 40, "open", "hive-lite/4", "main"
	pr.Head.Repo = &struct {
		FullName string `json:"full_name"`
	}{"o/r"}
	r.fk.prs[40] = pr
	r.intake(t)
	if n := triageRuns(t, log); n != 0 || len(r.fk.closed) != 0 {
		t.Fatalf("%d triage runs, closed %v: want none", n, r.fk.closed)
	}
	// a free one is judged
	r.fk.issues[9] = &Issue{Number: 9, Title: "free", Labels: st, UpdatedAt: "a"}
	r.intake(t)
	if r.fk.closed[9] != "completed" || len(r.fk.closed) != 1 {
		t.Fatalf("closed: %v", r.fk.closed)
	}
}

// backlog_per_tick bounds the backlog judged a tick, oldest-updated first,
// and focus repos come first.
func TestBacklogRateLimit(t *testing.T) {
	r := backlogRig(t, `{"verdict":"SKIP","rationale":"a discussion"}`)
	r.a.cfg.Intake.Parallel = 10
	r.a.cfg.Intake.BacklogPerTick = 2
	for i, up := range []string{"2026-05", "2026-01", "2026-03", "2026-02", "2026-04"} {
		r.fk.issues[10+i] = &Issue{Number: 10 + i, Title: "old", Labels: []Label{{"stage/010-actionable"}}, UpdatedAt: up}
	}
	judged := func() []int {
		var out []int
		for n := 10; n < 15; n++ {
			if v, _, _ := r.a.store.Triage(beadID("o/r", n)); v != "" {
				out = append(out, n)
			}
		}
		return out
	}
	r.intake(t)
	if got := judged(); !slices.Equal(got, []int{11, 13}) {
		t.Fatalf("judged %v after one tick, want the two oldest [11 13]", got)
	}
	r.intake(t)
	if got := judged(); len(got) != 4 {
		t.Fatalf("judged %v after two ticks, want 4", got)
	}
	r.a.cfg.Intake.BacklogPerTick = -1 // off
	r.intake(t)
	if got := judged(); len(got) != 4 {
		t.Fatalf("judged %v with the backlog off", got)
	}

	r.a.cfg.Forge.Repos = []string{"o/a", "o/r", "o/b"}
	r.a.cfg.Intake.FocusRepos = []string{"o/b", "O/R", "o/missing"}
	if got := r.a.intake.backlogOrder(); got[0] != "o/b" || got[1] != "o/r" || got[2] != "o/a" || len(got) != 3 {
		t.Fatalf("order %v", got)
	}
}

// An outside contributor's issue is never closed for low value alone: it
// goes to the maintainer. The maintainer's own can be.
func TestBacklogNeverClosesContributorForLowValue(t *testing.T) {
	low := `{"verdict":"CLOSE","category":"low_value","close_reason":"not_planned","rationale":"The README scopes this repo to the desktop image; a game launcher is out of it.","evidence":[{"kind":"file","ref":"README.md:1","claim":"the scope"}]}`
	r := backlogRig(t, low)
	r.fk.issues[5] = &Issue{Number: 5, Title: "add a game launcher", User: User{"drive-by"}, AuthorAssociation: "NONE", Labels: []Label{{"stage/010-actionable"}}, UpdatedAt: "a"}
	r.intake(t)
	if _, gone := r.fk.closed[5]; gone {
		t.Fatal("closed an outside contributor's issue for low value")
	}
	ls := r.fk.issues[5].Labels
	if !hasLabel(ls, "stage/045-needs-decision") || hasLabel(ls, "stage/010-actionable") {
		t.Fatalf("labels %v, want it put to the maintainer", ls)
	}
	if c := r.fk.comments[5]; len(c) != 1 || !strings.Contains(c[0].Body, "low value or out of scope") {
		t.Fatalf("comments: %+v", c)
	}
	if v, why := r.a.store.TriageNote(beadID("o/r", 5)); v != "NEEDS_DECISION" || why == "" {
		t.Fatalf("verdict %q", v)
	}
	if m := r.a.store.TriageByRepo()["o/r"]; m["NEEDS_DECISION/low_value"] != 1 {
		t.Fatalf("counts %v", m)
	}

	// the maintainer's own, and a bot's, close as not planned
	r2 := backlogRig(t, low)
	r2.a.cfg.Intake.Parallel = 4
	r2.fk.issues[5] = &Issue{Number: 5, Title: "x", User: User{"boss"}, Labels: []Label{{"stage/010-actionable"}}, UpdatedAt: "a"}
	r2.fk.issues[6] = &Issue{Number: 6, Title: "y", User: User{"renovate[bot]"}, Labels: []Label{{"stage/010-actionable"}}, UpdatedAt: "b"}
	r2.intake(t)
	if r2.fk.closed[5] != "not_planned" || r2.fk.closed[6] != "not_planned" {
		t.Fatalf("closed %v", r2.fk.closed)
	}
	// a low-value close must cite a scope document
	r3 := backlogRig(t, `{"verdict":"CLOSE","category":"low_value","rationale":"meh","evidence":[{"kind":"issue","ref":"#7","claim":"x"}]}`)
	r3.fk.issues[5] = &Issue{Number: 5, Title: "x", User: User{"boss"}, Labels: []Label{{"stage/010-actionable"}}, UpdatedAt: "a"}
	r3.fk.issues[7] = &Issue{Number: 7, Title: "y", Labels: []Label{{"epic"}}, UpdatedAt: "a"}
	r3.intake(t)
	if _, gone := r3.fk.closed[5]; gone {
		t.Fatal("closed for low value without a scope citation")
	}
}

// The category decides the close state: done is completed, the rest not
// planned, whatever close_reason the model gave; each needs its evidence.
func TestBacklogClosePaths(t *testing.T) {
	for _, tc := range []struct {
		name, json, want string
	}{
		{"done", `{"verdict":"CLOSE","category":"done","close_reason":"not_planned","rationale":"r","evidence":[{"kind":"file","ref":"README.md","claim":"it is there"}]}`, "completed"},
		{"obsolete", `{"verdict":"CLOSE","category":"obsolete","close_reason":"completed","rationale":"r","evidence":[{"kind":"file","ref":"README.md","claim":"GHCR now"}]}`, "not_planned"},
		{"duplicate", `{"verdict":"CLOSE","category":"duplicate","rationale":"r","evidence":[{"kind":"issue","ref":"#3","claim":"same ask"}]}`, "not_planned"},
		{"duplicate of a newer issue", `{"verdict":"CLOSE","category":"duplicate","rationale":"r","evidence":[{"kind":"issue","ref":"#7","claim":"same ask"}]}`, ""},
		{"duplicate without the other issue", `{"verdict":"CLOSE","category":"duplicate","rationale":"r","evidence":[{"kind":"file","ref":"README.md","claim":"x"}]}`, ""},
		{"unactionable", `{"verdict":"CLOSE","category":"unactionable","rationale":"one word, no context, author gone","missing":"what is broken and where"}`, "not_planned"},
		{"unactionable saying nothing", `{"verdict":"CLOSE","category":"unactionable","rationale":"r"}`, ""},
		{"no category", `{"verdict":"CLOSE","close_reason":"not_planned","rationale":"r","evidence":[{"kind":"file","ref":"README.md","claim":"x"}]}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := backlogRig(t, tc.json)
			r.fk.issues[5] = &Issue{Number: 5, Title: "x", User: User{"boss"}, Labels: []Label{{"stage/045-needs-decision"}, {"stage/stalled"}}, UpdatedAt: "a"}
			r.fk.issues[7] = &Issue{Number: 7, Title: "y", Labels: []Label{{"epic"}}, UpdatedAt: "a"}
			r.fk.issues[3] = &Issue{Number: 3, Title: "older", Labels: []Label{{"epic"}}, UpdatedAt: "a"}
			r.intake(t)
			if got := r.fk.closed[5]; got != tc.want {
				t.Fatalf("closed as %q, want %q (verdict %v)", got, tc.want, r.a.store.TriageByRepo())
			}
			if tc.want == "" {
				return
			}
			if c := r.fk.comments[5]; len(c) != 1 || !strings.Contains(c[0].Body, "**Closing** as "+strings.ReplaceAll(tc.want, "_", " ")) {
				t.Fatalf("want one close comment first: %+v", c)
			}
			if m := r.a.store.TriageByRepo()["o/r"]; m["CLOSE/"+tc.name] != 1 {
				t.Fatalf("counts %v", m)
			}
			if line := verdictLine(r.a.store.TriageByRepo()["o/r"]); !strings.Contains(line, "close 1 ("+closeCategories[tc.name]+" 1)") {
				t.Fatalf("status line %q", line)
			}
		})
	}
}

// A hold, pinned or epic label keeps triage from closing, even an issue
// that reaches apply (the new-issue path with a label added meanwhile).
func TestTriageNeverClosesGuardedLabels(t *testing.T) {
	r := backlogRig(t, `{"verdict":"CLOSE","category":"done","rationale":"r","evidence":[{"kind":"file","ref":"README.md","claim":"x"}]}`)
	is := &Issue{Number: 5, Title: "x", Labels: []Label{{"Pinned"}}, UpdatedAt: "a"}
	r.fk.issues[5] = is
	v := &triageVerdict{Verdict: "CLOSE", Category: "done", CloseReason: "completed", Rationale: "r"}
	if err := r.a.intake.apply(t.Context(), "", "o/r", is, v, "fake"); err != nil {
		t.Fatal(err)
	}
	if _, gone := r.fk.closed[5]; gone || v.Verdict != "SKIP" {
		t.Fatalf("closed a pinned issue (verdict %s)", v.Verdict)
	}
}
