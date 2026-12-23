package main

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// James, 2026-12-20: "These guarded merges should totally be hive-mergeable
// with enough reviews." A guarded PR merges on green CI, approvals from
// governor.guarded_reviews independent reviews (a model may repeat), and a
// decider MERGE; never on fewer approvals, and never on an owner-only path.

const quorumMerge = `DECISION_JSON={"decision":"MERGE","rationale":"Sound change.","evidence":[{"kind":"file","ref":"README.md:1","claim":"the readme the issue is about"}]}`

// quorumRig is a rig whose reviewers are the named agents, each of the
// given family (name:family); the worker "fake" is of no known family.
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

// drive ticks until the PR merges or n ticks pass.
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
	r.tick(t) // worker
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
	r.tick(t) // the review quorum
	b := r.bead(t, 7)
	if b.Verdict != "APPROVE" || !strings.Contains(b.VerdictBody, "review quorum: APPROVE") {
		t.Fatalf("quorum did not approve: %+v", b)
	}
	if as, _ := r.a.store.Approvals(b.ID, pr.Head.SHA); len(as) != 2 {
		t.Fatalf("approvals: %+v", as)
	}
	drive(t, r, pr, 6) // merge gate -> decider -> merge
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

// James, 2026-12-21: "we dont need 2 model family reviews just 2 review it
// can be repeat models". Two approvals of one family merge it.
func TestGuardedQuorumSameFamilyMerges(t *testing.T) {
	r, _ := quorumRig(t, []string{"rev-a:claude", "rev-b:claude"}, quorumMerge)
	r.a.cfg.Governor.GuardedPaths = []string{"o/r:README.md"}
	pr := openedPR(t, r)
	drive(t, r, pr, 6)
	if !pr.Merged {
		t.Fatalf("two approvals of one family did not merge it: %+v", r.bead(t, 7))
	}
}

// One reviewer model reviewing twice is two approvals, each its own row.
func TestGuardedQuorumRepeatModelMerges(t *testing.T) {
	r, _ := quorumRig(t, []string{"rev-claude:claude"}, quorumMerge)
	r.a.cfg.Governor.GuardedPaths = []string{"o/r:README.md"}
	pr := openedPR(t, r)
	r.tick(t) // the review quorum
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
	// a decider MERGE does not bypass the quorum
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

// A workflow change that grants a new write permission: with the quorum,
// its reviewers weigh the safety check's findings, and it merges; the
// findings stay on the PR in the posted review.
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
	r.tick(t) // worker
	r.fk.syncHeads(t, r.remote, "success")
	pr := r.fk.onlyPR()
	r.tick(t) // review quorum, not a refusal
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

// A PR whose item waits on a person holds no slot: with max_open_prs 1 and
// that PR escalated, new work still starts (5 of 7 slots waited on the
// owner on 2026-12-20).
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

// A PR whose item sleeps on a WAIT_UNTIL ruling holds no slot: tunaOS (cap
// 3) merged nothing on 2026-12-21 while two slots waited days for a base fix.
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

// A guarded PR escalated to the owner before the quorum existed goes back
// into the pipeline by itself and merges on its quorum.
func TestParkedGuardedPRGoesToTheQuorum(t *testing.T) {
	r, _ := quorumRig(t, []string{"rev-claude:claude", "rev-gemini:gemini"}, quorumMerge)
	r.a.cfg.Governor.GuardedPaths = []string{"o/r:README.md"}
	r.a.cfg.Governor.GuardedReviews = -1 // the old way: a person merges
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

// An approval that names a blocker is none: it does not count towards the
// quorum, and it clears the approvals the head already has.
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

// spentOnDirects drives a guarded PR through DIRECT rulings, each on a
// quorum-approved head, until max_decisions is spent and the worker has
// pushed the last direction's change.
func spentOnDirects(t *testing.T) (*rig, *fakePR) {
	t.Helper()
	r, _ := quorumRig(t, []string{"rev-claude:claude", "rev-gemini:gemini"}) // the decider rules DIRECT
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

// directTick is one tick, with green CI on whatever head it pushed.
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

// #104 and #19 (2026-12-21) had green CI and an approving quorum, but went to
// the owner because DIRECT rulings had used up max_decisions: the quorum's
// approval of a head brings the one ruling that merges it.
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

// A DIRECT as the extra ruling is the last one: the head it leads to goes to
// the owner, even with its quorum. A person's reset allows an extra again.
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
	r.fk.issues[7].Labels = []Label{{"hive/actionable"}} // the owner says go on
	r.fk.mu.Unlock()
	for i := 0; i < 40 && (i == 0 || !r.bead(t, 7).Escalated); i++ {
		directTick(t, r)
	}
	if n := roleRuns(t, r, "decider"); n != 2*want {
		t.Fatalf("%d decider runs after a person's reset, want %d", n, 2*want)
	}
}

// approvedAndSpent is a guarded PR at the merge gate with its quorum's approval
// and no ruling left; gate runs the merge gate on it with the given checks.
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

// The extra ruling is one per head, and only for a head whose CI is green.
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
	b.Decisions = n // the ruling is used
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	if b = gate("success"); b.DecideWhy != "" || !b.Escalated {
		t.Fatalf("a second extra ruling at one head: %+v", b)
	}
	ownerQueued(t, r, 7)
}

// Red CI on a quorum-approved head with no ruling left takes the merge gate's
// usual way to a fix round. It neither waits at the gate nor uses the extra
// ruling, also when the red check is not a required one.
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
			clear(r.a.forge.req) // the required checks were read before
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

// Red CI that was acted on at this head already gets no fix round, so with no
// ruling left the PR goes to the owner instead of circling at the merge gate.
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
