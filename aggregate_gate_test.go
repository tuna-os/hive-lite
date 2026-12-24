package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func actionsRun(id int64, name, conclusion string) CheckRun {
	c := CheckRun{ID: id, Name: name, Status: "completed", Conclusion: conclusion}
	c.App = &struct {
		ID   int64  `json:"id"`
		Slug string `json:"slug"`
	}{Slug: "github-actions"}
	return c
}

// gatedRed opens a PR for issue 8 where only ci-gate is required and runs red on its head.
func gatedRed(t *testing.T, r *rig, runs ...CheckRun) {
	t.Helper()
	r.fk.required = []string{"ci-gate"}
	r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "")
	r.fk.jobLogs = map[int64]string{}
	for _, c := range runs {
		r.fk.jobLogs[c.ID] = "error: marker-of-" + c.Name
	}
	r.fk.checkRuns = map[string][]CheckRun{r.fk.onlyPR().Head.SHA: runs}
}

func lastPrompt(t *testing.T, log, containing string) string {
	t.Helper()
	b, _ := os.ReadFile(log)
	all := strings.Split(string(b), "=====")
	slices.Reverse(all)
	for _, p := range all {
		if strings.Contains(p, containing) {
			return p
		}
	}
	t.Fatalf("no prompt with %q:\n%s", containing, b)
	return ""
}

func TestAggregateGateFixRoundSeesTheFailedJob(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r := newRig(t, "auto-merge", "PROMPT_LOG="+log)
	gatedRed(t, r, actionsRun(1, "ci-gate", "failure"), actionsRun(2, "check-scripts", "failure"),
		actionsRun(3, "red-on-base", "failure"), actionsRun(4, "green", "success"))
	r.fk.checkRuns["main"] = []CheckRun{actionsRun(3, "red-on-base", "failure")}
	r.tick(t)
	p := lastPrompt(t, log, "### Failing CI")
	job, gate := strings.Index(p, "#### check-scripts (failure)"), strings.Index(p, "#### ci-gate (failure)")
	if job < 0 || gate < 0 || job > gate || !strings.Contains(p, "marker-of-check-scripts") {
		t.Fatalf("the failed job does not come before the gate:\n%s", p)
	}
	if strings.Contains(p, "red-on-base") || strings.Contains(p, "#### green") {
		t.Fatalf("a check the PR need not fix is shown:\n%s", p)
	}
	if body := p[job:gate]; !strings.Contains(body, "<untrusted>") || !strings.Contains(body, "```\n") {
		t.Fatalf("the log is not fenced as untrusted:\n%s", body)
	}
}

func TestAggregateGateDeciderSeesTheFailedJob(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", "PROMPT_LOG="+log,
		`DECISION_JSON={"decision":"ESCALATE","rationale":"Needs an operator.","evidence":[{"kind":"file","ref":"README.md","claim":"the file"}]}`))
	runs := []CheckRun{actionsRun(1, "ci-gate", "failure")}
	for i, name := range []string{"job-a", "job-b", "job-c", "job-d"} {
		runs = append(runs, actionsRun(int64(i+2), name, "failure"))
	}
	gatedRed(t, r, runs...)
	b := r.bead(t, 8)
	b.Retries = r.a.cfg.Governor.MaxRetries
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.tick(t)
	r.tick(t)
	p := lastPrompt(t, log, "The failed checks' logs")
	job, gate := strings.Index(p, "marker-of-job-a"), strings.Index(p, "marker-of-ci-gate")
	if job < 0 || gate < 0 || job > gate || !strings.Contains(p, "#### job-a (failure)") {
		t.Fatalf("the failed job does not come before the gate:\n%s", p)
	}
}

func TestAggregateGateBoundsAndLeavesTheGate(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r := newRig(t, "auto-merge", "PROMPT_LOG="+log)
	runs := []CheckRun{actionsRun(1, "ci-gate", "failure")}
	for i := range 40 {
		runs = append(runs, actionsRun(int64(i+2), fmt.Sprintf("job-%02d", i), "failure"))
	}
	gatedRed(t, r, runs...)
	ci, err := r.a.forge.CIState(context.Background(), "o/r", "", r.fk.onlyPR().Head.SHA)
	if err != nil || ci.State != "failure" || len(ci.Failed) != 1 || ci.Failed[0].Name != "ci-gate" {
		t.Fatalf("the gate changed: %+v %v", ci, err)
	}
	r.tick(t)
	p := lastPrompt(t, log, "### Failing CI")
	if n := strings.Count(p, "Log tail:"); n != 4 {
		t.Fatalf("%d logs, want 3 jobs and the gate", n)
	}
	if !strings.Contains(p, "job-10") || strings.Contains(p, "job-39") || !strings.Contains(p, "and 17 more") {
		t.Fatalf("the other names are not listed within bounds:\n%s", p)
	}
}

func TestRedOptionalCheckAloneStartsNoFixRound(t *testing.T) {
	r := newRig(t, "auto-merge")
	gatedRed(t, r, actionsRun(1, "ci-gate", "success"), actionsRun(2, "optional", "failure"))
	r.tick(t)
	if b := r.bead(t, 8); b.Retries != 0 {
		t.Fatalf("an optional check started a fix round: %+v", b)
	}
}

func TestBehindGateDropsStatusesRedOnBase(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.statuses = map[string][]commitStatus{"main": {{Context: "shared", State: "error"}}}
	got := r.a.forge.behindGate(context.Background(), "o/r", "main",
		[]CheckRun{{Name: "ci-gate", Conclusion: "failure"}},
		[]CheckRun{{Name: "shared", Conclusion: "failure"}, {Name: "own", Conclusion: "error"},
			{Name: "wait", Conclusion: "pending"}, {Name: "stopped", Conclusion: "cancelled"}, {Name: "ci-gate", Conclusion: "failure"}})
	if len(got) != 1 || got[0].Name != "own" {
		t.Fatalf("behind the gate: %+v", got)
	}
}
