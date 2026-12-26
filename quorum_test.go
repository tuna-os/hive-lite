package main

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const quorumMerge = `DECISION_JSON={"decision":"MERGE","rationale":"Sound change.","evidence":[{"kind":"file","ref":"README.md:1","claim":"the readme the issue is about"}]}`

func quorumRig(t *testing.T, reviewers []string, env ...string) (*rig, string) {
	t.Helper()
	log := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", append([]string{"PROMPT_LOG=" + log}, env...)...))
	r.a.cfg.Governor.Maintainer = "boss"
	r.a.cfg.Roles.Reviewer = nil
	for _, nf := range reviewers {
		name, fam, _ := strings.Cut(nf, ":")
		a := *r.a.cfg.Agents["fake"]
		a.Name, a.Family = name, fam
		r.a.cfg.Agents[name] = &a
		r.a.cfg.Roles.Reviewer = append(r.a.cfg.Roles.Reviewer, name)
	}
	return r, log
}

func drive(t *testing.T, r *rig, pr *fakePR, n int) {
	t.Helper()
	for i := 0; i < n && !pr.Merged; i++ {
		r.clearBackoff(t)
		r.tick(t)
	}
}

func openedPR(t *testing.T, r *rig) *fakePR {
	t.Helper()
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success")
	pr := r.fk.onlyPR()
	if pr == nil {
		t.Fatal("no PR")
	}
	return pr
}

func TestGuardedQuorumOfTwoFamiliesMerges(t *testing.T) {
	r, log := quorumRig(t, []string{"rev-claude:claude", "rev-gemini:gemini"}, quorumMerge)
	r.a.cfg.Governor.GuardedPaths = []string{"o/r:README.md"}
	pr := openedPR(t, r)
	r.tick(t)
	b := r.bead(t, 7)
	if b.Verdict != "APPROVE" || !strings.Contains(b.VerdictBody, "review quorum: APPROVE") {
		t.Fatalf("quorum did not approve: %+v", b)
	}
	if as, _ := r.a.store.Approvals(b.ID, pr.Head.SHA); len(as) != 2 {
		t.Fatalf("approvals: %+v", as)
	}
	drive(t, r, pr, 6)
	if !pr.Merged {
		t.Fatalf("a guarded PR with two families' approvals and a MERGE ruling did not merge: %+v", r.bead(t, 7))
	}
	if b := r.bead(t, 7); b.Escalated {
		t.Fatalf("escalated: %+v", b)
	}
	p, _ := os.ReadFile(log)
	for _, want := range []string{"guarded path of o/r", "weakened guardrails", "secrets exposure", "new permissions", "2 independent reviews approved its head"} {
		if !strings.Contains(string(p), want) {
			t.Errorf("prompts lack %q", want)
		}
	}
}

func TestGuardedQuorumSameFamilyMerges(t *testing.T) {
	r, _ := quorumRig(t, []string{"rev-a:claude", "rev-b:claude"}, quorumMerge)
	r.a.cfg.Governor.GuardedPaths = []string{"o/r:README.md"}
	pr := openedPR(t, r)
	drive(t, r, pr, 6)
	if !pr.Merged {
		t.Fatalf("two approvals of one family did not merge it: %+v", r.bead(t, 7))
	}
}

func TestGuardedQuorumRepeatModelMerges(t *testing.T) {
	r, _ := quorumRig(t, []string{"rev-claude:claude"}, quorumMerge)
	r.a.cfg.Governor.GuardedPaths = []string{"o/r:README.md"}
	pr := openedPR(t, r)
	r.tick(t)
	b := r.bead(t, 7)
	as, _ := r.a.store.Approvals(b.ID, pr.Head.SHA)
	var agents []string
	for _, a := range as {
		agents = append(agents, a.Agent)
	}
	if b.Verdict != "APPROVE" || strings.Join(agents, ",") != "rev-claude,rev-claude#2" {
		t.Fatalf("one model did not review twice: %+v %v", b, agents)
	}
	drive(t, r, pr, 6)
	if !pr.Merged {
		t.Fatalf("two runs of one model did not merge it: %+v", r.bead(t, 7))
	}
}

func TestGuardedQuorumWithoutReviewersDoesNotMerge(t *testing.T) {
	r, _ := quorumRig(t, nil, quorumMerge)
	r.a.cfg.Governor.GuardedPaths = []string{"o/r:README.md"}
	pr := openedPR(t, r)
	drive(t, r, pr, 6)
	b := r.bead(t, 7)
	if pr.Merged || b.Verdict == "APPROVE" || b.Escalated {
		t.Fatalf("no reviewer merged or escalated it: %+v", b)
	}
	if !strings.Contains(b.LastError, "review quorum: 0 of 2") {
		t.Fatalf("not waiting for a reviewer: %+v", b)
	}
	if err := r.a.gov.applyDecision(context.Background(), b, nil, &pr.PRState, &Decision{Decision: "MERGE", Rationale: "x", Agent: "judge"}); err != nil || pr.Merged {
		t.Fatalf("MERGE without a quorum: %v (merged %v)", err, pr.Merged)
	}
}

func TestGuardedOwnerOnlyNeverMerges(t *testing.T) {
	r, _ := quorumRig(t, []string{"rev-claude:claude", "rev-gemini:gemini", "rev-gpt:openai"}, quorumMerge)
	r.a.cfg.Governor.GuardedPaths = []string{"o/r:README.md"}
	r.a.cfg.Governor.GuardedPathsOwnerOnly = []string{"o/r:README"}
	pr := openedPR(t, r)
	drive(t, r, pr, 8)
	b := r.bead(t, 7)
	if pr.Merged {
		t.Fatal("an owner-only path merged")
	}
	if !b.Escalated || !strings.Contains(b.LastError, "guarded path") {
		t.Fatalf("not the owner's: %+v", b)
	}
	ownerQueued(t, r, 7)
}

func TestWorkflowPermissionQuorumMerges(t *testing.T) {
	r, log := quorumRig(t, []string{"rev-claude:claude", "rev-gpt:openai"})
	r.a.cfg.Governor.AllowWorkflows, r.a.cfg.DenyPaths = true, []string{}
	dir := filepath.Join(t.TempDir(), "wf")
	sh(t, filepath.Dir(dir), "git", "clone", "-q", r.remote, dir)
	os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755)
	os.WriteFile(filepath.Join(dir, ".github", "workflows", "ci.yml"), []byte(wfBase), 0o644)
	sh(t, dir, "git", "add", ".")
	sh(t, dir, "git", "-c", "user.name=h", "-c", "user.email=h@h", "commit", "-qm", "ci")
	sh(t, dir, "git", "push", "-q", "origin", "main")
	perm := strings.Replace(wfBase, "  contents: read\n", "  contents: write\n", 1)
	cmd := []string{"sh", "-c", `p=$(cat); printf '%s\n=====\n' "$p" >> "$PROMPT_LOG"
case "$p" in
*"You decide on behalf of the maintainer"*) echo '{"decision":"MERGE","rationale":"The release job needs it.","evidence":[{"kind":"file","ref":".github/workflows/ci.yml","claim":"the permission change"}]}' ;;
*"You are the security reviewer"*) echo '{"verdict":"APPROVE","summary":"no workflow risk"}' ;;
*"You are the independent reviewer"*) echo '{"verdict":"APPROVE","summary":"contents: write is needed to push tags"}' ;;
*) printf '%s' "$PERM" > .github/workflows/ci.yml; echo '{"summary":"Let CI push tags."}' ;;
esac`}
	for _, n := range []string{"fake", "judge", "rev-claude", "rev-gpt"} {
		a := r.a.cfg.Agents[n]
		a.Cmd = cmd
		a.Env = map[string]string{"PERM": perm, "PROMPT_LOG": log}
	}
	r.fk.issues[7] = &Issue{Number: 7, Title: "Push tags from CI", Body: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success")
	pr := r.fk.onlyPR()
	r.tick(t)
	b := r.bead(t, 7)
	if b.Verdict != "APPROVE" {
		t.Fatalf("the quorum did not approve: %+v", b)
	}
	drive(t, r, pr, 6)
	if !pr.Merged {
		t.Fatalf("a workflow-permission PR with the quorum did not merge: %+v", r.bead(t, 7))
	}
	p, _ := os.ReadFile(log)
	if !strings.Contains(string(p), "workflow safety check flagged it") || !strings.Contains(string(p), "grants new write permission: contents") {
		t.Fatal("the reviewers were not given the safety check's findings")
	}
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	posted := ""
	for _, rv := range pr.reviews {
		posted += rv.Body
	}
	if !strings.Contains(posted, "review quorum: APPROVE") {
		t.Fatalf("the quorum's review is not on the PR: %q", posted)
	}
}

func TestEscalatedPRHoldsNoSlot(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.a.cfg.Governor.MaxOpenPRs = 1
	pr := openedPR(t, r)
	b := r.bead(t, 7)
	r.a.gov.escalate(context.Background(), b, "something a person must do")
	r.a.store.Save(b)
	if !b.Escalated {
		t.Fatalf("not escalated: %+v", b)
	}
	r.fk.issues[8] = &Issue{Number: 8, Title: "Another line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.mu.Lock()
	n := len(r.fk.prs)
	r.fk.mu.Unlock()
	if n != 2 || pr.Merged {
		t.Fatalf("the escalated PR held the only slot: %d PRs, bead 8 %+v", n, r.bead(t, 8))
	}
	r.a.gov.mu.Lock()
	load := r.a.gov.load["o/r"]
	r.a.gov.mu.Unlock()
	if strings.HasPrefix(load, "drain") || !strings.Contains(load, "wait on a person") {
		t.Fatalf("load: %q", load)
	}
}

func TestWaitingPRHoldsNoSlot(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.a.cfg.Governor.MaxOpenPRs = 1
	pr := openedPR(t, r)
	b := r.bead(t, 7)
	b.Stage, b.WaitUntil = StWaiting, time.Now().Add(72*time.Hour).Unix()
	r.a.store.Save(b)
	r.fk.issues[8] = &Issue{Number: 8, Title: "Another line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.mu.Lock()
	n := len(r.fk.prs)
	r.fk.mu.Unlock()
	if n != 2 || pr.Merged {
		t.Fatalf("the waiting PR held the only slot: %d PRs, bead 8 %+v", n, r.bead(t, 8))
	}
	r.a.gov.mu.Lock()
	load := r.a.gov.load["o/r"]
	r.a.gov.mu.Unlock()
	if strings.HasPrefix(load, "drain") || !strings.Contains(load, "wait on a ruling's date") {
		t.Fatalf("load: %q", load)
	}
	if w := r.bead(t, 7); w.Stage != StWaiting {
		t.Fatalf("the waiting item moved: %+v", w)
	}
}

func TestAgentFamily(t *testing.T) {
	for _, c := range []struct {
		a    Agent
		want string
	}{
		{Agent{Name: "claude-b", Backend: "claude", Model: "claude-sonnet-5-5"}, "claude"},
		{Agent{Name: "agy", Cmd: []string{"sh", "-c", "agy --model claude-sonnet-5-5-medium"}}, "claude"},
		{Agent{Name: "agy-gemini", Cmd: []string{"sh", "-c", "agy --model gemini-4-hydrogen-high"}}, "gemini"},
		{Agent{Name: "codex-b", Cmd: []string{"sh", "-c", "codex-agent.sh"}}, "openai"},
		{Agent{Name: "muse-spark", Provider: "meta"}, "meta"},
		{Agent{Name: "kiro-ergo", Provider: "kiro"}, "amazon"},
		{Agent{Name: "kiro-sonnet", Provider: "kiro"}, "claude"},
		{Agent{Name: "opencode", Cmd: []string{"opencode", "-m", "opencode/big-pickle"}}, ""},
		{Agent{Name: "x", Family: "Gemini"}, "gemini"},
	} {
		if got := agentFamily(&c.a); got != c.want {
			t.Errorf("%s: %q, want %q", c.a.Name, got, c.want)
		}
	}
}

func TestParkedGuardedPRGoesToTheQuorum(t *testing.T) {
	r, _ := quorumRig(t, []string{"rev-claude:claude", "rev-gemini:gemini"}, quorumMerge)
	r.a.cfg.Governor.GuardedPaths = []string{"o/r:README.md"}
	r.a.cfg.Governor.GuardedReviews = -1
	pr := openedPR(t, r)
	drive(t, r, pr, 4)
	b := r.bead(t, 7)
	if pr.Merged || !b.Escalated || !quorumParked(b.LastError) {
		t.Fatalf("not parked for the owner: %+v", b)
	}
	r.a.cfg.Governor.GuardedReviews = 2
	drive(t, r, pr, 8)
	if !pr.Merged {
		t.Fatalf("the parked guarded PR did not merge on its quorum: %+v", r.bead(t, 7))
	}
}

func TestQuorumApprovalWithABlockerDoesNotCount(t *testing.T) {
	const blocked = `{"verdict":"APPROVE","summary":"ok","needs":"proof"}`
	for name, answers := range map[string][]string{
		"every reviewer": {blocked, blocked},
		"the second":     {`{"verdict":"APPROVE","summary":"ok"}`, blocked},
	} {
		t.Run(name, func(t *testing.T) {
			r, log := quorumRig(t, []string{"rev-claude:claude", "rev-gemini:gemini"}, quorumMerge)
			r.a.cfg.Governor.GuardedPaths = []string{"o/r:README.md"}
			for i, n := range []string{"rev-claude", "rev-gemini"} {
				env := maps.Clone(r.a.cfg.Agents[n].Env)
				env["VERDICT_JSON"] = answers[i]
				r.a.cfg.Agents[n].Env = env
			}
			pr := openedPR(t, r)
			sha := pr.Head.SHA
			r.tick(t)
			b := r.bead(t, 7)
			if b.Verdict != "REQUEST_CHANGES" || neededAt(b, sha) == nil {
				t.Fatalf("an approval with a blocker counted: %+v", b)
			}
			if as, _ := r.a.store.Approvals(b.ID, sha); len(as) != 0 {
				t.Fatalf("approvals left on a blocked head: %+v", as)
			}
			p, _ := os.ReadFile(log)
			if n := strings.Count(string(p), "You are the independent reviewer"); name == "the second" && n != 2 {
				t.Fatalf("%d reviews ran, want the clean approval and then the blocker", n)
			}
		})
	}
}

func spentOnDirects(t *testing.T) (*rig, *fakePR) {
	t.Helper()
	r, _ := quorumRig(t, []string{"rev-claude:claude", "rev-gemini:gemini"})
	r.a.cfg.Governor.GuardedPaths = []string{"o/r:README.md"}
	pr := openedPR(t, r)
	spent := func() bool {
		b := r.bead(t, 7)
		return b.Decisions >= r.a.cfg.Governor.MaxDecisions && !b.DirectionPending
	}
	for i := 0; i < 30 && !spent(); i++ {
		directTick(t, r)
	}
	if b := r.bead(t, 7); !spent() || b.Escalated || pr.Merged {
		t.Fatalf("the rulings were not spent on DIRECTs: %+v", b)
	}
	return r, pr
}

func directTick(t *testing.T, r *rig) {
	t.Helper()
	r.clearBackoff(t)
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success")
}

func judgeRules(r *rig, decision string) {
	env := maps.Clone(r.a.cfg.Agents["judge"].Env)
	env["DECISION_JSON"] = strings.TrimPrefix(decision, "DECISION_JSON=")
	r.a.cfg.Agents["judge"].Env = env
}

func TestQuorumApprovalGetsAMergeRulingPastTheBudget(t *testing.T) {
	r, pr := spentOnDirects(t)
	judgeRules(r, quorumMerge)
	for i := 0; i < 8 && !pr.Merged; i++ {
		directTick(t, r)
		if b := r.bead(t, 7); b.Escalated {
			t.Fatalf("a converged PR went to a person: %+v", b)
		}
	}
	if !pr.Merged {
		t.Fatalf("not merged: %+v", r.bead(t, 7))
	}
	if n := roleRuns(t, r, "decider"); n != r.a.cfg.Governor.MaxDecisions+1 {
		t.Fatalf("%d decider runs, want the budget and one more", n)
	}
}

func TestExtraQuorumRulingDirectEndsTheBudget(t *testing.T) {
	r, pr := spentOnDirects(t)
	for i := 0; i < 16 && !r.bead(t, 7).Escalated; i++ {
		directTick(t, r)
	}
	b := r.bead(t, 7)
	if !b.Escalated || pr.Merged || !strings.Contains(b.LastError, "no decider ruling is left") {
		t.Fatalf("DIRECTs past the budget are not bounded: %+v", b)
	}
	ownerQueued(t, r, 7)
	want := r.a.cfg.Governor.MaxDecisions + 1
	if n := roleRuns(t, r, "decider"); n != want {
		t.Fatalf("%d decider runs, want %d", n, want)
	}

	r.fk.mu.Lock()
	r.fk.issues[7].Labels = []Label{{"hive/actionable"}}
	r.fk.mu.Unlock()
	for i := 0; i < 40 && (i == 0 || !r.bead(t, 7).Escalated); i++ {
		directTick(t, r)
	}
	if n := roleRuns(t, r, "decider"); n != 2*want {
		t.Fatalf("%d decider runs after a person's reset, want %d", n, 2*want)
	}
}

func approvedAndSpent(t *testing.T) (r *rig, sha string, gate func(checks string) *Bead) {
	t.Helper()
	r, pr := spentOnDirects(t)
	b, sha := r.bead(t, 7), pr.Head.SHA
	for _, a := range []string{"rev-claude", "rev-gemini"} {
		if err := r.a.store.AddApproval(b.ID, sha, a, "claude"); err != nil {
			t.Fatal(err)
		}
	}
	return r, sha, func(checks string) *Bead {
		t.Helper()
		r.fk.mu.Lock()
		r.fk.checks[sha] = checks
		r.fk.mu.Unlock()
		b := r.bead(t, 7)
		b.Stage, b.DecideWhy, b.LastError, b.BackoffUntil = StMergeReady, "", "", 0
		b.Verdict, b.HeadSHA, b.ReviewSHA = "APPROVE", sha, sha
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
		r.a.gov.mergeGate(context.Background())
		if pr.Merged {
			t.Fatal("merged without a MERGE ruling")
		}
		return r.bead(t, 7)
	}
}

func TestExtraQuorumRulingIsOncePerGreenHead(t *testing.T) {
	r, _, gate := approvedAndSpent(t)
	n := r.a.cfg.Governor.MaxDecisions
	if b := gate("pending"); b.Stage != StMergeReady || b.DecideWhy != "" || b.Escalated || b.Decisions != n {
		t.Fatalf("pending CI: want a wait, no ruling and no person: %+v", b)
	}
	b := gate("success")
	if b.Stage != StNeedsHuman || b.DecideWhy == "" || b.Escalated {
		t.Fatalf("green CI: want a ruling: %+v", b)
	}
	b.Decisions = n
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	if b = gate("success"); b.DecideWhy != "" || !b.Escalated {
		t.Fatalf("a second extra ruling at one head: %+v", b)
	}
	ownerQueued(t, r, 7)
}

func TestExtraQuorumRulingLeavesRedCIToAFixRound(t *testing.T) {
	for name, c := range map[string]struct {
		required []string
		checks   string
	}{
		"every check gates":           {nil, "failure"},
		"a check beside the required": {[]string{"Lint"}, "matrix"},
	} {
		t.Run(name, func(t *testing.T) {
			r, sha, gate := approvedAndSpent(t)
			r.fk.mu.Lock()
			r.fk.required = c.required
			r.fk.mu.Unlock()
			r.a.forge.reqMu.Lock()
			clear(r.a.forge.req)
			r.a.forge.reqMu.Unlock()
			b := gate(c.checks)
			if b.Stage != StPROpen || len(refusedChecks(b, sha)) == 0 || b.ExtraRuling != "" || b.Escalated {
				t.Fatalf("red CI did not leave the merge gate for a fix round: %+v", b)
			}
			rulings, workers := roleRuns(t, r, "decider"), roleRuns(t, r, "worker")
			r.tick(t)
			if n := roleRuns(t, r, "worker"); n != workers+1 {
				t.Fatalf("%d worker runs, want a fix round after %d: %+v", n, workers, r.bead(t, 7))
			}
			if n := roleRuns(t, r, "decider"); n != rulings {
				t.Fatalf("red CI used a ruling: %d, had %d", n, rulings)
			}
		})
	}
}

func TestExtraQuorumRulingHandledRedCIGoesToTheOwner(t *testing.T) {
	r, sha, gate := approvedAndSpent(t)
	b := r.bead(t, 7)
	b.CIHandledSHA = sha
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	if b = gate("failure"); !b.Escalated || b.ExtraRuling != "" || !strings.Contains(b.LastError, "no decider ruling is left") {
		t.Fatalf("want the owner: %+v", b)
	}
	ownerQueued(t, r, 7)
}

// #463: fix rounds do not converge, the decider rules MERGE, and the quorum
// reviewer keeps refusing.
func TestQuorumRefusalsAfterAMergeRulingGoToAnOperator(t *testing.T) {
	for name, verdict := range map[string]string{
		"a code defect": `{"verdict":"REQUEST_CHANGES","summary":"OLDGAP: main has this gap too"}`,
		// It starts a worker round too, so it counts.
		"the PR text only": `{"verdict":"REQUEST_CHANGES","needs":"metadata","summary":"OLDGAP: say so in the description"}`,
		// The merge gate unparks on these words.
		"words of a gate park": `{"verdict":"REQUEST_CHANGES","summary":"OLDGAP: the path that returns MERGE refused: CI is failing has no test (last feedback: ci), MERGE refused: the E2E proof check is moot"}`,
	} {
		t.Run(name, func(t *testing.T) {
			r, log := quorumRig(t, []string{"rev-claude:claude", "rev-gemini:gemini"}, quorumMerge, "VERDICT_JSON="+verdict)
			r.a.cfg.Governor.GuardedPaths = []string{"o/r:README.md"}
			openedPR(t, r)
			for i := 0; i < 30 && roleRuns(t, r, "decider") == 0; i++ {
				directTick(t, r)
			}
			if n := roleRuns(t, r, "decider"); n != 1 {
				t.Fatalf("%d decider runs, want the MERGE ruling: %+v", n, r.bead(t, 7))
			}
			workers, reviews := roleRuns(t, r, "worker"), roleRuns(t, r, "reviewer")
			before, _ := os.ReadFile(log)
			for i := 0; i < 20; i++ {
				directTick(t, r)
			}
			b := r.bead(t, 7)
			if !b.Escalated || !hasLabel(r.fk.issues[7].Labels, r.a.cfg.Labels.Operator) {
				t.Fatalf("not with an operator: %+v", b)
			}
			var comments strings.Builder
			for _, c := range r.fk.comments[7] {
				if strings.Contains(c.Body, escalationMarker) {
					comments.WriteString(c.Body)
				}
			}
			for _, want := range []string{"Sound change.", "OLDGAP"} {
				if !strings.Contains(comments.String(), want) {
					t.Errorf("the escalation lacks %q: %s", want, comments.String())
				}
			}
			if w, v := roleRuns(t, r, "worker")-workers, roleRuns(t, r, "reviewer")-reviews; w != 1 || v != 2 {
				t.Errorf("after the MERGE: %d fix rounds and %d reviews, want 1 and 2", w, v)
			}
			if n := roleRuns(t, r, "decider"); n != 1 {
				t.Errorf("%d decider runs, want 1", n)
			}
			all, _ := os.ReadFile(log)
			after := string(all[len(before):])
			for _, want := range []string{"## The decider ruled MERGE", "only for a regression against", "a security problem", "Sound change.", "## Findings the decider set aside", "Fix only what the review raises beyond this ruling"} {
				if !strings.Contains(after, want) {
					t.Errorf("prompts after the ruling lack %q", want)
				}
			}
		})
	}
}

func TestASecondMergeRulingKeepsWhatTheFirstSetAside(t *testing.T) {
	b := &Bead{Verdict: "REQUEST_CHANGES", VerdictBody: "FINDING-A"}
	b.recordMerge(3, "RULING-A", []filedFollowUp{{Repo: "o/r", Number: 11, Title: "a"}})
	b.VerdictBody = "FINDING-B"
	b.recordMerge(3, "RULING-B", []filedFollowUp{{Repo: "o/r", Number: 12, Title: "b"}})
	// The same again adds nothing.
	b.recordMerge(3, "RULING-B", []filedFollowUp{{Repo: "o/r", Number: 12, Title: "b", Existed: true}})
	m := b.ruling(3)
	for _, note := range []string{m.reviewerNote(), m.workerNote()} {
		for _, want := range []string{"FINDING-A", "FINDING-B", "RULING-A", "RULING-B", "o/r#11", "o/r#12"} {
			if n := strings.Count(note, want); n != 1 {
				t.Errorf("%q is %d times in the note: %s", want, n, note)
			}
		}
	}
	for i := range 40 {
		b.VerdictBody = fmt.Sprintf("FINDING-%d %s", i, strings.Repeat("x", 5000))
		b.recordMerge(3, fmt.Sprintf("RULING-%d %s", i, strings.Repeat("y", 5000)), []filedFollowUp{{Repo: "o/r", Number: 100 + i, Title: "c"}})
	}
	note := b.ruling(3).reviewerNote()
	if len(note) > 30000 || !strings.Contains(note, "FINDING-39 ") || !strings.Contains(note, "o/r#139") {
		t.Errorf("want the newest within a limit, got %d bytes", len(note))
	}
}

// A bundle that cannot be split is not parked: that is tried again, not followed
// by another fix round.
func TestAQuorumDeadlockThatDidNotParkIsTriedBeforeAnyFixRound(t *testing.T) {
	r, _ := quorumRig(t, []string{"rev-claude:claude"}, quorumMerge)
	pr := openedPR(t, r)
	r.fk.issues[8] = &Issue{Number: 8, Title: "And another", Labels: []Label{{"hive/actionable"}}}
	if _, err := r.a.store.Ensure("o/r", 8, "And another", ""); err != nil {
		t.Fatal(err)
	}
	if err := r.a.store.OpenBundle("o/r#7", []string{"o/r#8"}); err != nil {
		t.Fatal(err)
	}
	b := r.bead(t, 7)
	b.Stage, b.HeadSHA, b.ReviewSHA, b.Verdict, b.VerdictBody = StPROpen, pr.Head.SHA, pr.Head.SHA, "REQUEST_CHANGES", "again"
	b.setRuling(&heldMerge{PR: pr.Number, Refusals: maxMergeRefusals})
	r.fk.patchPRErr = true
	for range 2 {
		b.BackoffUntil = 0
		if c, ok := r.a.gov.step(context.Background(), b, r.fk.issues[7], &pr.PRState, ""); ok {
			t.Fatalf("dispatched a %s, not the escalation again: %+v", c.role, b)
		}
		if m := b.ruling(pr.Number); m.Refusals != maxMergeRefusals {
			t.Fatalf("the count is gone though nothing was parked: %+v", m)
		}
	}
	r.fk.patchPRErr = false
	if _, ok := r.a.gov.step(context.Background(), b, r.fk.issues[7], &pr.PRState, ""); ok || pr.State != "closed" {
		t.Fatalf("not split: PR %s, %+v", pr.State, b)
	}
}
