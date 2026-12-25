package main

// tuna-desktop#2841 and #2825: the owner was asked for one touchpad run twice,
// as the decider ruled on each issue without knowing of the other (#422).

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// decisionPrompt is the decider's prompt for issue n, after its header.
func (r *rig) decisionPrompt(t *testing.T, n int) string {
	t.Helper()
	log, _ := os.ReadFile(r.a.cfg.Agents["fake"].Env["PROMPT_LOG"])
	_, p, ok := strings.Cut(string(log), "## Issue #"+strconv.Itoa(n)+"\n<untrusted>\n")
	if !ok {
		t.Fatalf("no ruling on #%d", n)
	}
	p, _, _ = strings.Cut(p, "\n## Issue #") // later rulings share the log
	return p
}

func relatedRig(t *testing.T) *rig {
	t.Helper()
	r := signRig(t, "", "")
	env := r.a.cfg.Agents["fake"].Env
	env["DECISION_JSON"] = strings.Replace(escalateMore, `"who":"owner"`, `"who":"operator"`, 1)
	env["PROMPT_LOG"] = filepath.Join(t.TempDir(), "prompts")
	return r
}

func TestStepAfterMergeNamesTheOpenSourceIssue(t *testing.T) {
	r := relatedRig(t)
	r.fk.issues[7].State, r.fk.issues[7].Body = "open", "- [ ] run it on the touchpad"
	r.mergedWith(t, declaredStep{ownerStep: ownerStep{Step: "Run it on the touchpad.", MainWorks: true}, By: byWorker, Head: "h1"})
	step := 0
	for n := range r.fk.issues {
		if n != 7 {
			step = n
		}
	}
	r.settle(t)
	p := r.decisionPrompt(t, step)
	for _, want := range []string{"left by a merged PR of o/r#7, which is open", "already tracks the step, rule CLOSE_ISSUE", "- [ ] run it on the touchpad"} {
		if !strings.Contains(p, want) {
			t.Errorf("the decider is not told %q:\n%s", want, p)
		}
	}
}

// followUp puts issue n on record as filed from issue 7.
func (r *rig) followUp(t *testing.T, n int, state, label, title string) {
	t.Helper()
	if state == "closed" {
		if r.fk.closed == nil {
			r.fk.closed = map[int]string{}
		}
		r.fk.closed[n] = "completed"
	}
	r.fk.issues[n] = &Issue{Number: n, State: state, Title: title, Body: "body of " + title, Labels: []Label{{label}}}
	if err := r.a.store.SetFollowUp("o/r", "fp-"+strconv.Itoa(n), n, "o/r", 7); err != nil {
		t.Fatal(err)
	}
}

func (r *rig) stuck(t *testing.T, n int) {
	t.Helper()
	b, err := r.a.store.Ensure("o/r", n, "x", "")
	if err != nil {
		t.Fatal(err)
	}
	b.Stage, b.DecideWhy = StNeedsHuman, "stuck"
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
}

func TestDeciderSeesWhatAlreadyWaitsForTheOwner(t *testing.T) {
	t.Run("on the source issue", func(t *testing.T) {
		r := relatedRig(t)
		r.fk.issues[7].State = "open"
		r.followUp(t, 20, "open", "needs-human", "waiting step")
		r.followUp(t, 21, "closed", "needs-human", "done step")
		r.followUp(t, 22, "open", "needs-operator", "operator step")
		r.stuck(t, 7)
		r.tick(t)
		p := r.decisionPrompt(t, 7)
		for _, want := range []string{"o/r#20", "waiting step", "body of waiting step", "before you ESCALATE to the owner"} {
			if !strings.Contains(p, want) {
				t.Errorf("the decider is not told %q:\n%s", want, p)
			}
		}
		if strings.Contains(p, "o/r#21") || strings.Contains(p, "o/r#22") {
			t.Errorf("listed an issue that does not wait for the owner:\n%s", p)
		}
	})
	t.Run("on a sibling follow-up", func(t *testing.T) {
		r := relatedRig(t)
		r.fk.issues[7].State, r.fk.issues[7].Labels = "open", []Label{{"needs-human"}}
		r.followUp(t, 20, "open", "needs-human", "waiting step")
		r.followUp(t, 23, "open", "hive/actionable", "another step")
		r.stuck(t, 23)
		r.tick(t)
		p := r.decisionPrompt(t, 23)
		for _, want := range []string{"o/r#20", "o/r#7", "Sign from the environment"} {
			if !strings.Contains(p, want) {
				t.Errorf("the decider is not told %q:\n%s", want, p)
			}
		}
		if strings.Contains(p, "- o/r#23") {
			t.Errorf("listed the issue under ruling as its own relative:\n%s", p)
		}
	})
}
