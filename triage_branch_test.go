package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const runaBody = "This is for the Runa branch, `claude/upbeat-dirac-m6jn8d`, not `main`."

// hive-lite branches from the default branch and opens its PRs into it, so
// triage must know that work for another branch is not a worker's.
func TestTriagePromptSaysWorkIsOnTheDefaultBranchOnly(t *testing.T) {
	cfg := &Config{}
	cfg.defaults()
	p := triagePrompt(cfg, triageInput{Repo: "o/r", Issue: &Issue{Number: 5, Title: "x", Body: runaBody}, Base: "testing"})
	p = strings.Join(strings.Fields(p), " ")
	for _, want := range []string{
		"start from the default branch and open PRs only into it",
		"meant for another branch is not ACTIONABLE",
		`"target_branch"`,
		"The default branch of o/r is `testing`.",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("the triage prompt lacks %q", want)
		}
	}
	if !strings.Contains(string(triageSchema), `"target_branch"`) || !json.Valid(triageSchema) {
		t.Error("the triage schema has no target_branch, or is not valid JSON")
	}
}

// Even when the triager calls such an issue ACTIONABLE, no worker gets it: the
// owner is asked, once.
func TestTriageKeepsOtherBranchWorkFromTheWorker(t *testing.T) {
	const actionable = `{"verdict":"ACTIONABLE","done_when":"docs/rfc exists","rationale":"clear"`
	for _, tc := range []struct {
		name, answer, asks string
	}{
		{"another branch", actionable + `,"target_branch":"claude/upbeat-dirac-m6jn8d"}`, "`claude/upbeat-dirac-m6jn8d`"},
		{"the triager's own question", actionable + `,"target_branch":"runa","question":"Do it on main? I recommend waiting."}`, "Do it on main? I recommend waiting."},
		{"no usable name", actionable + ",\"target_branch\":\"` @boss <!-- x\"}", "another branch"},
		{"the default branch", actionable + `,"target_branch":"main"}`, ""},
		{"the default branch as a ref", actionable + `,"target_branch":"refs/heads/main"}`, ""},
		{"no branch", actionable + `}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := filepath.Join(t.TempDir(), "prompts")
			r := backlogRig(t, tc.answer, "PROMPT_LOG="+log)
			r.a.cfg.Intake.Actionable = r.a.cfg.Labels.Actionable // as deployed
			r.fk.issues[5] = &Issue{Number: 5, Title: "Runa: write the RFC", Body: runaBody, User: User{"boss"}, UpdatedAt: "a"}
			r.intake(t)
			r.tick(t)
			r.intake(t)
			p, _ := os.ReadFile(log)
			worked := strings.Contains(string(p), "You are the worker for")
			ls := r.fk.issues[5].Labels
			v, why := r.a.store.TriageNote(beadID("o/r", 5))
			if tc.asks == "" {
				if v != "ACTIONABLE" || !worked || hasLabel(ls, r.a.cfg.Intake.Decision) {
					t.Fatalf("verdict %s, worked %v, labels %v: want it worked as before", v, worked, ls)
				}
				return
			}
			if worked || r.fk.onlyPR() != nil {
				t.Fatal("a worker ran on work for another branch")
			}
			if v != "NEEDS_DECISION" || !strings.Contains(why, tc.asks) || !hasLabel(ls, r.a.cfg.Intake.Decision) || hasLabel(ls, r.a.cfg.Intake.Actionable) {
				t.Fatalf("verdict %s (%s), labels %v", v, why, ls)
			}
			c := r.fk.comments[5]
			if len(c) != 1 || !strings.Contains(c[0].Body, "**Needs a decision.**") || !strings.Contains(c[0].Body, tc.asks) || strings.Contains(c[0].Body, "@boss") {
				t.Fatalf("want one question to the owner: %+v", c)
			}
		})
	}
}
