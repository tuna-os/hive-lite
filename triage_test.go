package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
)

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

func TestTriageMakesIssueActionable(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r := newRig(t, "auto-merge", "PROMPT_LOG="+log,
		`TRIAGE_JSON={"verdict":"ACTIONABLE","done_when":"go test ./... covers the parser","rationale":"small and local"}`)
	r.a.cfg.Intake.Triage = true
	r.fk.issues[5] = &Issue{Number: 5, Title: "parser drops the last line", UpdatedAt: "t1"}
	r.fk.issues[6] = &Issue{Number: 6, Title: "staged already", Labels: []Label{{"stage/040-covered-by-pr"}}, UpdatedAt: "t1"}
	r.fk.timeline = map[int]string{6: "open"}
	r.a.cfg.Intake.CoveredStaleDays = -1
	r.fk.issues[7] = &Issue{Number: 7, Title: "[Epic] everything", UpdatedAt: "t1"}
	r.fk.issues[9] = &Issue{Number: 9, Title: "Dependency Dashboard", UpdatedAt: "t1"}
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
	r.fk.issues[5].Labels = nil
	r.intake(t)
	p, _ = os.ReadFile(log)
	if n := strings.Count(string(p), "You triage issue"); n != 1 {
		t.Fatalf("%d triage runs after a no-op tick, want 1", n)
	}
}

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
	r.a.store.db.Exec(`UPDATE scanned SET at = 0`)
	delete(r.fk.issues, filed[0].Number)
	r.intake(t)
	for _, is := range r.fk.issues {
		if strings.Contains(is.Body, "hive-lite:scan") {
			t.Fatalf("filed again: %+v", is)
		}
	}
	r.a.store.db.Exec(`UPDATE scanned SET at = 0`)
	for i := 0; i < 5; i++ {
		r.fk.issues[200+i] = &Issue{Number: 200 + i, Title: fmt.Sprint("w", i), Labels: []Label{{"stage/010-actionable"}}}
	}
	r.intake(t)
	if r.a.store.Scanned("o/r").Unix() != 0 {
		t.Fatal("scanned a repo with enough work")
	}
}

func TestTriageRevisitsAnsweredDecision(t *testing.T) {
	r := newRig(t, "auto-merge", `TRIAGE_JSON={"verdict":"NEEDS_DECISION","question":"A or B?","rationale":"r"}`)
	r.a.cfg.Intake.Triage = true
	r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"stage/045-needs-decision"}}, UpdatedAt: "t1"}
	r.intake(t)
	if len(r.fk.comments[8]) != 0 {
		t.Fatalf("asked again: %+v", r.fk.comments[8])
	}
	r.fk.issues[8].UpdatedAt = "t2"
	r.a.cfg.Agents["fake"].Env["TRIAGE_JSON"] = `{"verdict":"ACTIONABLE","done_when":"B is built and tested","rationale":"answered: B"}`
	r.intake(t)
	ls := r.fk.issues[8].Labels
	if !hasLabel(ls, "stage/010-actionable") || hasLabel(ls, "stage/045-needs-decision") {
		t.Fatalf("labels: %v", ls)
	}
}

func TestRulesWantMeasuredOutcomes(t *testing.T) {
	for name, rules := range map[string]string{"decider": deciderRules, "triage": triageRules} {
		if !strings.Contains(rules, "fixture leaves amber") {
			t.Errorf("%s rules do not ask for a check that shows a measured outcome", name)
		}
	}
}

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

func TestScannerFilesPracticeOnlyWhereItFits(t *testing.T) {
	for _, want := range []string{`"practice:fuzz"`, `"practice:mutation"`, `"practice:static"`, "only where it fits this project", "Never for a repository of docs"} {
		if !strings.Contains(scanRules, want) {
			t.Errorf("scan rules lack %q", want)
		}
	}
}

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
	r.tick(t)
	if r.fk.onlyPR() == nil {
		t.Fatalf("no PR after the ruling: %+v", r.bead(t, 7))
	}
}

func TestTriageRulesStateRefFormat(t *testing.T) {
	if !strings.Contains(triageRules, `"#123" or "owner/repo#123"`) {
		t.Error("triage rules do not state the pr/issue ref format")
	}
}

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

func TestTriageMaintainer(t *testing.T) {
	for _, on := range []bool{true, false} {
		log := filepath.Join(t.TempDir(), "prompts")
		r := newRig(t, "auto-merge", "PROMPT_LOG="+log,
			`TRIAGE_JSON={"verdict":"ACTIONABLE","done_when":"go test ./... covers the parser","rationale":"small and local"}`)
		r.a.cfg.Intake.Triage = true
		r.a.cfg.Intake.TriageMaintainer = on
		r.a.cfg.Governor.Maintainer = "Hanthor"
		r.fk.issues[5] = &Issue{Number: 5, Title: "mine", User: User{"hanthor"}, UpdatedAt: "t1"}
		r.fk.issues[6] = &Issue{Number: 6, Title: "theirs", User: User{"stranger"}, UpdatedAt: "t1"}
		r.fk.issues[7] = &Issue{Number: 7, Title: "a bot's", User: User{"hanthor[bot]"}, UpdatedAt: "t1"}
		r.intake(t)
		r.intake(t)
		r.intake(t)
		got := func(n int) bool { return hasLabel(r.fk.issues[n].Labels, "stage/010-actionable") }
		if !got(5) {
			t.Errorf("on=%v: the maintainer's issue was not triaged: %v", on, r.fk.issues[5].Labels)
		}
		if got(6) == on || got(7) == on {
			t.Errorf("on=%v: others' issues: 6 labelled %v, 7 labelled %v", on, got(6), got(7))
		}
		p, _ := os.ReadFile(log)
		want := 3
		if on {
			want = 1
		}
		if n := strings.Count(string(p), "You triage issue"); n != want {
			t.Errorf("on=%v: %d triage runs, want %d", on, n, want)
		}
	}
}
