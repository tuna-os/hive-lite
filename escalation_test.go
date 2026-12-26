package main

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestNoCIEscalatesInsteadOfHanging(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "")
	pr := r.fk.onlyPR()
	r.fk.mu.Lock()
	pr.CreatedAt = time.Now().Add(-time.Hour)
	r.fk.mu.Unlock()
	r.tick(t)
	r.tick(t)
	if pr.Merged {
		t.Fatal("merged without CI")
	}
	if b := r.bead(t, 7); b.Stage != StNeedsHuman || b.Verdict != "APPROVE" || !hasLabel(r.fk.issues[7].Labels, r.a.cfg.Labels.NeedsHuman) {
		t.Fatalf("not escalated: %+v", b)
	}
}

func TestDeciderEscalates(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1",
		`DECISION_JSON={"decision":"ESCALATE","rationale":"Needs a hardware token."}`))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Enroll the key", Body: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.clearBackoff(t)
	r.tick(t)
	r.clearBackoff(t)
	r.tick(t)
	b := r.bead(t, 7)
	if b.Stage != StNeedsHuman || !b.Escalated || b.Decisions != r.a.cfg.Governor.MaxDecisions {
		t.Fatalf("%+v", b)
	}
	if n := strings.Count(comments(r, 7), "needs a human"); n != 1 {
		t.Fatalf("%d escalation comments", n)
	}
}

func TestParkedWorkStaysWithThePerson(t *testing.T) {
	r := newRig(t, "auto-merge", "WORKER_FAIL=boom")
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Body: "y", Labels: []Label{{"hive/actionable"}}}
	for i := 0; i < 4; i++ {
		r.tick(t)
		r.clearBackoff(t)
	}
	if b := r.bead(t, 7); !b.Escalated || !hasLabel(r.fk.issues[7].Labels, r.a.cfg.Labels.NeedsHuman) {
		t.Fatalf("not parked: %+v", b)
	}
	withDecider(r).tick(t)
	b := r.bead(t, 7)
	if !b.Escalated || b.Decisions != 0 || !hasLabel(r.fk.issues[7].Labels, r.a.cfg.Labels.NeedsHuman) || b.Stage != StNeedsHuman {
		t.Fatalf("an agent took over the person's item: %+v labels %v", b, r.fk.issues[7].Labels)
	}
}

func TestGateParkedPRRecovers(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	pr := r.fk.onlyPR()
	park := func(why string) {
		b := r.bead(t, 7)
		b.Stage, b.Escalated, b.LastError, b.Retries, b.Decisions, b.BackoffUntil = StNeedsHuman, true, why, 3, 3, 0
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
		r.fk.issues[7].Labels = []Label{{"hive/actionable"}, {r.a.cfg.Labels.NeedsHuman}}
	}
	park("3 fix rounds did not converge (last feedback: ci) (after 3 rulings by the decider)")
	r.fk.checks[pr.Head.SHA] = "failure"
	r.tick(t)
	if b := r.bead(t, 7); b.Stage != StNeedsHuman {
		t.Fatalf("recovered on red CI: %s", b.Stage)
	}
	r.fk.checks[pr.Head.SHA] = "success"
	r.clearBackoff(t)
	r.tick(t)
	b := r.bead(t, 7)
	if b.Stage == StNeedsHuman || b.Retries != 0 || b.Escalated {
		t.Fatalf("not recovered on green CI: %+v", b)
	}
	if hasLabel(r.fk.issues[7].Labels, r.a.cfg.Labels.NeedsHuman) {
		t.Error("needs-human label still on the issue")
	}
	if !strings.Contains(comments(r, 7), "required checks pass now") {
		t.Error("no comment saying why it resumed")
	}
	park("the decider escalated: needs a hardware token")
	r.tick(t)
	if b := r.bead(t, 7); b.Stage != StNeedsHuman {
		t.Fatalf("a decision escalation was undone: %s", b.Stage)
	}
}

func TestRequiredCheckThatNeverReportsIsEscalated(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.a.cfg.Governor.MaxDecisions = 0
	r.fk.required = []string{"actionlint"}
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success")
	r.tick(t)
	if b := r.bead(t, 7); b.Stage != StPROpen {
		t.Fatalf("parked too early: %+v", b)
	}
	b := r.bead(t, 7)
	if _, err := r.a.store.db.Exec(`UPDATE beads SET stage_since = ? WHERE id = ?`, time.Now().Add(-2*time.Hour).Unix(), b.ID); err != nil {
		t.Fatal(err)
	}
	r.tick(t)
	b = r.bead(t, 7)
	if b.Stage != StNeedsHuman || !strings.Contains(b.LastError, `"actionlint"`) || !gateParked(b.LastError) {
		t.Fatalf("want a gate park naming the check, got %+v", b)
	}
}

func TestEscalationQueuesForTheMaintainer(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "PROMPT_LOG="+log, `DECISION_JSON={"decision":"ESCALATE","rationale":"It needs runs on the physical laptop."}`))
	r.a.cfg.Governor.Maintainer = "boss"
	r.fk.issues[7] = &Issue{Number: 7, Title: "Bench it", Body: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.clearBackoff(t)
	r.tick(t)
	b := r.bead(t, 7)
	if !b.Escalated || !strings.Contains(strings.Join(r.fk.writes, "\n"), "POST /issues/7/assignees") || !strings.Contains(comments(r, 7), "@boss") {
		t.Fatalf("not queued for the maintainer: %+v\nwrites %v\n%s", b, r.fk.writes, comments(r, 7))
	}
	decides := func() int {
		p, _ := os.ReadFile(log)
		return strings.Count(string(p), "You decide on behalf of the maintainer")
	}
	before := decides()
	b.Decisions = 0
	r.a.store.Save(b)
	r.a.store.db.Exec(`UPDATE beads SET stage_since = ? WHERE id = ?`, time.Now().Add(-9*time.Hour).Unix(), b.ID)
	for i := 0; i < 3; i++ {
		r.clearBackoff(t)
		r.tick(t)
	}
	if n := decides(); n != before {
		t.Fatalf("an agent revisited a queued item: %d decider runs, want %d", n, before)
	}
	r.fk.mu.Lock()
	r.fk.comments[7] = append(r.fk.comments[7], Comment{ID: 77, Body: "Use the numbers from my laptop run; table attached.", User: User{"boss"}, AuthorAssociation: "OWNER", CreatedAt: time.Now().Add(-2 * time.Second)})
	r.fk.issues[7].UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	r.fk.mu.Unlock()
	r.clearBackoff(t)
	r.tick(t)
	p, _ := os.ReadFile(log)
	if decides() != before+1 || !strings.Contains(string(p), "Use the numbers from my laptop run") {
		t.Fatalf("the maintainer's answer did not reach the decider")
	}
	if !strings.Contains(strings.Join(r.fk.writes, "\n"), "DELETE /issues/7/assignees") {
		t.Fatalf("not taken out of the maintainer's queue: %v", r.fk.writes)
	}
	if b := r.bead(t, 7); !b.Escalated {
		t.Fatalf("the decider's ESCALATE did not queue it again: %+v", b)
	}
	for i := 0; i < 3; i++ {
		r.fk.mu.Lock()
		r.fk.issues[7].UpdatedAt = time.Now().Add(time.Duration(5+i) * time.Minute).UTC().Format(time.RFC3339)
		r.fk.mu.Unlock()
		r.clearBackoff(t)
		r.tick(t)
	}
	if n := decides(); n != before+1 {
		t.Fatalf("one answer released the item again and again: %d decider runs, want %d", n, before+1)
	}
}

func TestQueueBoardIsCreatedOnce(t *testing.T) {
	r := newRig(t, "auto-merge")
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, _, err := r.a.forge.queueProject(context.Background(), "o/r", "Needs you"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if len(r.fk.boards) != 1 {
		t.Fatalf("%d boards created, want 1", len(r.fk.boards))
	}
}

func TestGuardedPathWaitsForAPerson(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.a.cfg.Governor.GuardedPathsOwnerOnly = []string{"o/r:README.md"}
	pr := approvedPR(t, r)
	r.tick(t)
	if pr.Merged {
		t.Fatal("a PR touching a guarded path was merged")
	}
	if b := r.bead(t, 7); b.Stage != StNeedsHuman || !strings.Contains(b.LastError, "guarded path README.md") {
		t.Fatalf("not sent to a person: %+v", b)
	}
}

func TestDeciderMergeOnGuardedPathEscalatesAtOnce(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", `DECISION_JSON={"decision":"MERGE","rationale":"Sound change.","evidence":[{"kind":"file","ref":"README.md:1","claim":"the readme the issue is about"}]}`))
	r.a.cfg.Governor.GuardedPathsOwnerOnly = []string{"o/r:README.md"}
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "")
	pr := r.fk.onlyPR()
	b := r.bead(t, 7)
	err := r.a.gov.applyDecision(context.Background(), b, nil, &pr.PRState, &Decision{Decision: "MERGE", Rationale: "x", Agent: "fake"})
	if err == nil || pr.Merged || !errors.Is(err, errGuarded) {
		t.Fatalf("want a guarded refusal, got %v (merged %v)", err, pr.Merged)
	}
	b.Stage, b.DecideWhy, b.Decisions = StNeedsHuman, "needs a ruling", 0
	r.a.store.Save(b)
	pr.CreatedAt = time.Now().Add(-time.Hour)
	r.tick(t)
	b = r.bead(t, 7)
	if pr.Merged || b.Stage != StNeedsHuman || b.DecideWhy != "" || b.Decisions > 1 {
		t.Fatalf("not escalated at once: %+v", b)
	}
	ownerQueued(t, r, 7)
}

func TestRulingClearsAnotherSpokesLabel(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Do the thing", Body: "A or B", Labels: []Label{{"hive/actionable"}, {r.a.cfg.Labels.NeedsHuman}}}
	b, err := r.a.store.Ensure("o/r", 7, "Do the thing", "u")
	if err != nil {
		t.Fatal(err)
	}
	b.Stage, b.DecideWhy = StNeedsHuman, "the worker made no change"
	r.a.store.Save(b)
	r.tick(t)
	if b := r.bead(t, 7); b.Decisions != 1 || b.Direction == "" {
		t.Fatalf("no ruling: %+v", b)
	}
	if hasLabel(r.fk.issues[7].Labels, r.a.cfg.Labels.NeedsHuman) {
		t.Fatalf("the DIRECT ruling left the other spoke's label on: %v", r.fk.issues[7].Labels)
	}
	r.tick(t)
	if r.fk.onlyPR() == nil {
		t.Fatalf("the worker did not start after the ruling: %+v", r.bead(t, 7))
	}
}

func TestMechanicalEscalationsGoToTheOperator(t *testing.T) {
	setup := func(t *testing.T, r *rig) *rig {
		r.a.cfg.Governor.Maintainer, r.a.cfg.Governor.QueueProject = "boss", "Needs you"
		return r
	}
	t.Run("required check never reports", func(t *testing.T) {
		r := setup(t, withDecider(newRig(t, "auto-merge")))
		r.fk.required = []string{"actionlint"}
		r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
		r.tick(t)
		r.fk.syncHeads(t, r.remote, "success")
		r.tick(t)
		r.a.store.db.Exec(`UPDATE beads SET stage_since = ?`, time.Now().Add(-2*time.Hour).Unix())
		r.tick(t)
		if b := r.bead(t, 7); !b.Escalated || !gateParked(b.LastError) {
			t.Fatalf("not parked: %+v", b)
		}
		operatorOnly(t, r, 7)
	})
	t.Run("round cap", func(t *testing.T) {
		r := setup(t, withDecider(newRig(t, "auto-merge")))
		r.fk.issues[7] = &Issue{Number: 7, Title: "x", Body: "y", Labels: []Label{{"hive/actionable"}}}
		b, _ := r.a.store.Ensure("o/r", 7, "x", "u")
		b.Decisions = r.a.cfg.Governor.MaxDecisions
		r.a.gov.park(context.Background(), b, r.fk.issues[7], nil, "3 fix rounds did not converge")
		if !b.Escalated {
			t.Fatalf("not parked: %+v", b)
		}
		operatorOnly(t, r, 7)
	})
	t.Run("workflow safety refusal", func(t *testing.T) {
		r := setup(t, withDecider(newRig(t, "auto-merge")))
		r.a.cfg.Governor.GuardedReviews = -1
		r.a.cfg.Governor.AllowWorkflows, r.a.cfg.DenyPaths = true, []string{}
		r.a.cfg.Agents["fake"].Env["BAD"] = strings.Replace(wfBase, "  pull_request:\n", "  pull_request_target:\n", 1)
		r.a.cfg.Agents["fake"].Cmd = []string{"sh", "-c", `p=$(cat)
case "$p" in
*"You decide on behalf of the maintainer"*) echo '{"decision":"MERGE","rationale":"Ship it.","evidence":[{"kind":"file","ref":".github/workflows/ci.yml","claim":"the change"}]}' ;;
*"You are the independent reviewer"*) echo '{"verdict":"APPROVE","summary":"ok"}' ;;
*) mkdir -p .github/workflows; printf '%s' "$BAD" > .github/workflows/ci.yml; echo '{"summary":"Changed CI."}' ;;
esac`}
		r.a.cfg.Agents["judge"].Cmd = r.a.cfg.Agents["fake"].Cmd
		r.fk.issues[7] = &Issue{Number: 7, Title: "CI", Body: "x", Labels: []Label{{"hive/actionable"}}}
		r.tick(t)
		r.fk.syncHeads(t, r.remote, "success")
		b := r.bead(t, 7)
		b.Stage, b.DecideWhy, b.Decisions = StNeedsHuman, "stuck", r.a.cfg.Governor.MaxDecisions-1
		r.a.store.Save(b)
		r.fk.mu.Lock()
		r.fk.writes = nil
		r.fk.mu.Unlock()
		r.tick(t)
		if b := r.bead(t, 7); !b.Escalated || !strings.Contains(b.LastError, "workflow safety check") {
			t.Fatalf("not parked over the refused MERGE: %+v", b)
		}
		operatorOnly(t, r, 7)
	})
}

func TestGuardedPathAsksTheDeciderThenTheOwner(t *testing.T) {
	merge := `DECISION_JSON={"decision":"MERGE","rationale":"Sound change.","evidence":[{"kind":"file","ref":"README.md:1","claim":"the readme the issue is about"}]}`
	t.Run("the decider rules first", func(t *testing.T) {
		log := filepath.Join(t.TempDir(), "prompts")
		r := withDecider(newRig(t, "auto-merge", merge, "PROMPT_LOG="+log))
		r.a.cfg.Governor.Maintainer = "boss"
		r.a.cfg.Governor.GuardedPathsOwnerOnly = []string{"o/r:README.md"}
		pr := approvedPR(t, r)
		r.tick(t)
		b := r.bead(t, 7)
		if pr.Merged || b.Escalated || !strings.Contains(b.DecideWhy, "guarded path README.md") {
			t.Fatalf("not handed to the decider: %+v", b)
		}
		r.tick(t)
		b = r.bead(t, 7)
		if p, _ := os.ReadFile(log); !strings.Contains(string(p), "DIRECT the worker to drop it") {
			t.Fatal("the decider was not told it may cut the guarded change")
		}
		if pr.Merged || !b.Escalated || !strings.Contains(b.LastError, "guarded path") {
			t.Fatalf("not escalated: %+v", b)
		}
		ownerQueued(t, r, 7)
	})
	t.Run("out of rulings", func(t *testing.T) {
		r := withDecider(newRig(t, "auto-merge"))
		r.a.cfg.Governor.Maintainer = "boss"
		r.a.cfg.Governor.GuardedPathsOwnerOnly = []string{"o/r:README.md"}
		approvedPR(t, r)
		b := r.bead(t, 7)
		b.Decisions = r.a.cfg.Governor.MaxDecisions
		r.a.store.Save(b)
		r.tick(t)
		if b := r.bead(t, 7); !b.Escalated || !strings.Contains(b.LastError, "the owner reviews and merges it") {
			t.Fatalf("not escalated: %+v", b)
		}
		ownerQueued(t, r, 7)
	})
}

func TestEscalateSaysWho(t *testing.T) {
	for who, owner := range map[string]bool{"operator": false, "owner": true} {
		t.Run(who, func(t *testing.T) {
			r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1",
				`DECISION_JSON={"decision":"ESCALATE","who":"`+who+`","rationale":"A person must run the portal consent test in a VM."}`))
			r.a.cfg.Governor.Maintainer = "boss"
			r.fk.issues[7] = &Issue{Number: 7, Title: "Portal consent", Body: "x", Labels: []Label{{"hive/actionable"}}}
			r.tick(t)
			r.clearBackoff(t)
			r.tick(t)
			if !r.bead(t, 7).Escalated {
				t.Fatalf("not escalated: %+v", r.bead(t, 7))
			}
			if !owner {
				operatorOnly(t, r, 7)
				return
			}
			if !hasLabel(r.fk.issues[7].Labels, r.a.cfg.Labels.NeedsHuman) || !strings.Contains(comments(r, 7), "@boss") {
				t.Fatalf("an owner escalation did not reach the owner: %v\n%s", r.fk.issues[7].Labels, comments(r, 7))
			}
		})
	}
}

func TestDeciderRulesKeepTheOwnersQueueNarrow(t *testing.T) {
	for _, want := range []string{
		"Waiting is never a reason to ESCALATE",
		"a maintainer's answer to wait\n  is final",
		"Never ESCALATE\n  because another managed repository must be edited",
		"readable through the GitHub\n  API",
		"runs in a VM",
		"tuna-iso-gpu",
		"Physical hardware means\n  a named device the maintainer holds",
		`prefer GITHUB_TOKEN with the narrowest "permissions:"`,
		`"who": "owner" | "operator"`,
		"DIRECT that change now, when it\n     fails safely without the step",
		"ESCALATE only what is left",
		"rule WAIT_UNTIL on\n     that issue and name it in \"waits_on\"",
		"Do not ask the owner yet",
		"list his steps in order, numbered",
		"nothing else is needed after them, or what is",
	} {
		if !strings.Contains(deciderRules, want) {
			t.Errorf("deciderRules lacks %q", want)
		}
	}
	if !strings.Contains(string(deciderSchema), `"who"`) {
		t.Error("the schema has no who")
	}
	if !strings.Contains(string(deciderSchema), `"waits_on"`) {
		t.Error("the schema has no waits_on")
	}
}

func TestEscalationLogsOneLine(t *testing.T) {
	var buf syncBuf
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	r := withDecider(newRig(t, "auto-merge"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Body: "y", Labels: []Label{{"hive/actionable"}}}
	b, _ := r.a.store.Ensure("o/r", 7, "x", "u")
	r.a.gov.escalate(context.Background(), b, "3 fix rounds did not converge (last feedback: ci)")
	r.a.gov.escalate(context.Background(), b, "3 fix rounds did not converge (last feedback: ci)")
	r.a.gov.escalateWith(context.Background(), &Bead{ID: "o/r#8", Repo: "o/r", Issue: 8}, whoOwner, "secret needed", nil, false)
	out := buf.String()
	if n := strings.Count(out, "o/r#7: needs an operator: 3 fix rounds did not converge"); n != 1 {
		t.Fatalf("%d operator lines, want 1:\n%s", n, out)
	}
	if !strings.Contains(out, "o/r#8: needs the owner: secret needed") {
		t.Fatalf("no owner line:\n%s", out)
	}
}
