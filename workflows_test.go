package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const wfBase = `name: CI
on:
  pull_request:
  push:
    branches: [main]
permissions:
  contents: read
jobs:
  test:
    name: Test
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - name: Run
        run: |
          echo hi
`

// James, 2026-12-18: agents may change workflows behind an extra
// autonomous safety check. Each rule refuses its bad change and lets a
// benign one through.
func TestWorkflowFindings(t *testing.T) {
	p := ".github/workflows/ci.yml"
	base := map[string]string{p: wfBase}
	benign := strings.Replace(wfBase, "          echo hi\n", "          echo hi\n          pytest -n auto\n    timeout-minutes: 20\n", 1)
	if f := workflowFindings(base, map[string]string{p: benign}, []string{"Test"}); len(f) != 0 {
		t.Fatalf("a benign change was refused: %v", f)
	}
	sha := strings.Repeat("a", 40)
	for _, tc := range []struct {
		name, head, want string
		required         []string
	}{
		{"pull_request_target", strings.Replace(wfBase, "  pull_request:\n", "  pull_request_target:\n", 1), "pull_request_target", nil},
		{"workflow_run", strings.Replace(wfBase, "  push:\n", "  workflow_run:\n    workflows: [x]\n  push:\n", 1), "workflow_run", nil},
		{"write-all", strings.Replace(wfBase, "  contents: read\n", "  contents: read\n  actions: write-all\n", 1), "write-all", nil},
		{"write scope", strings.Replace(wfBase, "  contents: read\n", "  contents: write\n", 1), "new write permission: contents", nil},
		{"injection", strings.Replace(wfBase, "echo hi", `echo "${{ github.event.pull_request.title }}"`, 1), "script injection", nil},
		{"head_ref", strings.Replace(wfBase, "echo hi", `git checkout ${{ github.head_ref }}`, 1), "script injection", nil},
		{"new secret", strings.Replace(wfBase, "        run: |", "        env:\n          T: ${{ secrets.DEPLOY_KEY }}\n        run: |", 1), "new secrets: DEPLOY_KEY", nil},
		{"inherit", wfBase + "  call:\n    uses: ./.github/workflows/x.yml\n    secrets: inherit\n", "secrets: inherit", nil},
		{"required renamed", strings.Replace(strings.Replace(wfBase, "  test:\n", "  tests:\n", 1), "name: Test\n", "name: Tests\n", 1), `required check "Test"`, []string{"Test"}},
		{"unpinned", strings.Replace(wfBase, "      - uses: actions/checkout@v4\n", "      - uses: actions/checkout@v4\n      - uses: someone/tool@v1\n", 1), "someone/tool@v1", nil},
		{"if false", strings.Replace(wfBase, "    runs-on: ubuntu-latest\n", "    if: ${{ false }}\n    runs-on: ubuntu-latest\n", 1), "if: false", nil},
	} {
		f := workflowFindings(base, map[string]string{p: tc.head}, tc.required)
		if !strings.Contains(strings.Join(f, "\n"), tc.want) {
			t.Errorf("%s: want a finding with %q, got %v", tc.name, tc.want, f)
		}
	}
	// a pinned third-party action, actions/* and a required check main never
	// produced (another app's) all pass
	ok := strings.Replace(wfBase, "      - uses: actions/checkout@v4\n", "      - uses: actions/checkout@v4\n      - uses: someone/tool@"+sha+"\n      - uses: actions/cache@v4\n", 1)
	if f := workflowFindings(base, map[string]string{p: ok}, []string{"Test", "codecov/patch"}); len(f) != 0 {
		t.Fatalf("a pinned action was refused: %v", f)
	}
	// deleting a workflow that runs on pull_request or push
	if f := workflowFindings(base, map[string]string{}, nil); !strings.Contains(strings.Join(f, ""), "is deleted") {
		t.Fatalf("a deleted workflow passed: %v", f)
	}
	// removing permissions is fine
	if f := workflowFindings(map[string]string{p: strings.Replace(wfBase, "  contents: read\n", "  contents: write\n", 1)}, map[string]string{p: wfBase}, nil); len(f) != 0 {
		t.Fatalf("narrowing permissions was refused: %v", f)
	}
}

// Off by default: workflows stay a denied path and the prompts say so.
// allow_workflows lifts both; an explicit deny_paths still wins.
func TestAllowWorkflowsConfigAndPrompts(t *testing.T) {
	off := &Config{}
	off.defaults()
	if off.workflowsAllowed() || !strings.Contains(wfRules(off, workerRules), "Do not touch .github/workflows/.") {
		t.Fatal("workflows allowed by default")
	}
	on := &Config{}
	on.Governor.AllowWorkflows = true
	on.defaults()
	if !on.workflowsAllowed() || len(on.DenyPaths) != 0 {
		t.Fatalf("allow_workflows did not lift the deny path: %v", on.DenyPaths)
	}
	for name, rules := range map[string]string{"worker": workerRules, "decider": deciderRules, "scan": scanRules} {
		if got := wfRules(on, rules); strings.Contains(got, "Do not touch .github/workflows/") || strings.Contains(got, "must not touch .github/workflows/") || strings.Contains(got, "Workers cannot edit .github/workflows/") {
			t.Errorf("%s prompt still forbids workflows", name)
		}
	}
	strict := &Config{DenyPaths: []string{".github/"}}
	strict.Governor.AllowWorkflows = true
	strict.defaults()
	if strict.workflowsAllowed() {
		t.Fatal("an explicit deny_paths did not win")
	}
}

// End to end: a worker changes a workflow badly; the safety check refuses
// it and a fix round follows; the fixed change passes the gate, the normal
// review and the decider agent's security review, and merges. A decider
// MERGE ruling cannot bypass the gate.
func TestWorkflowChangeEndToEnd(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", "PROMPT_LOG="+log))
	r.a.cfg.Governor.GuardedReviews = -1 // no review quorum: the check refuses (TestWorkflowQuorumMerges)
	r.a.cfg.Governor.AllowWorkflows, r.a.cfg.DenyPaths = true, []string{}
	dir := filepath.Join(t.TempDir(), "wf")
	sh(t, filepath.Dir(dir), "git", "clone", "-q", r.remote, dir)
	os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755)
	os.WriteFile(filepath.Join(dir, ".github", "workflows", "ci.yml"), []byte(wfBase), 0o644)
	sh(t, dir, "git", "add", ".")
	sh(t, dir, "git", "-c", "user.name=h", "-c", "user.email=h@h", "commit", "-qm", "ci")
	sh(t, dir, "git", "push", "-q", "origin", "main")
	bad := strings.Replace(wfBase, "  pull_request:\n", "  pull_request_target:\n", 1)
	good := strings.Replace(wfBase, "          echo hi\n", "          echo hi\n          pytest -n auto\n", 1)
	r.a.cfg.Agents["fake"].Cmd = []string{"sh", "-c", `p=$(cat); [ -n "$PROMPT_LOG" ] && printf '%s\n=====\n' "$p" >> "$PROMPT_LOG"
case "$p" in
*"You are the security reviewer"*) echo '{"verdict":"APPROVE","summary":"no workflow risk"}' ;;
*"You are the independent reviewer"*) echo '{"verdict":"APPROVE","summary":"looks right"}' ;;
*) if echo "$p" | grep -q "workflow safety check"; then printf '%s' "$GOOD" > .github/workflows/ci.yml; else printf '%s' "$BAD" > .github/workflows/ci.yml; fi
   echo '{"summary":"Changed the CI workflow."}' ;;
esac`}
	r.a.cfg.Agents["fake"].Env["GOOD"], r.a.cfg.Agents["fake"].Env["BAD"] = good, bad
	r.fk.issues[7] = &Issue{Number: 7, Title: "Run pytest in parallel", Body: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t) // worker: the bad change
	r.fk.syncHeads(t, r.remote, "success")
	pr := r.fk.onlyPR()
	// an earlier review's non-code blocker must not outlive the gate's refusal,
	// which is work for a push
	stale := func(b *Bead) {
		t.Helper()
		b.ReviewNeeds = reviewNeeds{Kind: "proof"}.String()
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
	}
	refused := func(where string) *Bead {
		t.Helper()
		b := r.bead(t, 7)
		if b.Verdict != "REQUEST_CHANGES" || !strings.Contains(b.VerdictBody, "pull_request_target") || neededAt(b, pr.Head.SHA) != nil {
			t.Fatalf("%s did not refuse the bad change as work for a push: %+v", where, b)
		}
		return b
	}
	stale(r.bead(t, 7))
	r.tick(t) // review: the gate refuses
	b := refused("the review")
	b.Stage, b.Verdict, b.HeadSHA, b.VerdictBody = StMergeReady, "APPROVE", pr.Head.SHA, ""
	stale(b)
	r.a.gov.mergeGate(context.Background())
	b = refused("the merge gate")
	if err := r.a.gov.applyDecision(context.Background(), b, nil, &pr.PRState, &Decision{Decision: "MERGE", Rationale: "ship it"}); err == nil || !strings.Contains(err.Error(), "workflow safety check") {
		t.Fatalf("a decider MERGE bypassed the workflow gate: %v", err)
	}
	for i := 0; i < 6 && r.bead(t, 7).Stage != StMerged; i++ {
		r.clearBackoff(t)
		r.tick(t) // the fix round, then the reviews, then the merge
		r.fk.syncHeads(t, r.remote, "success")
	}
	if b := r.bead(t, 7); b.Stage != StMerged {
		t.Fatalf("the fixed workflow change did not merge: %+v", b)
	}
	if p, _ := os.ReadFile(log); !strings.Contains(string(p), "You are the security reviewer") {
		t.Fatal("no workflow security review ran")
	}
}

// The security review blocks like the normal review: its REQUEST_CHANGES
// is the verdict, though the normal reviewer approved.
func TestWorkflowSecurityReviewBlocks(t *testing.T) {
	for name, answer := range map[string]string{
		"request changes":        `{"verdict":"REQUEST_CHANGES","summary":"timeout removed"}`,
		"approve with a blocker": `{"verdict":"APPROVE","summary":"timeout removed","needs":"proof"}`,
	} {
		t.Run(name, func(t *testing.T) { securityReviewBlocks(t, answer) })
	}
}

func securityReviewBlocks(t *testing.T, answer string) {
	t.Helper()
	r := withDecider(newRig(t, "auto-merge"))
	r.a.cfg.Governor.AllowWorkflows, r.a.cfg.DenyPaths = true, []string{}
	r.a.cfg.Agents["fake"].Cmd = []string{"sh", "-c", `p=$(cat)
case "$p" in
*"You are the security reviewer"*) echo "$SECURITY_JSON" ;;
*"You are the independent reviewer"*) echo '{"verdict":"APPROVE","summary":"looks right"}' ;;
*) mkdir -p .github/workflows; printf 'name: X\non: [push]\njobs:\n  a:\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo hi\n' > .github/workflows/x.yml; echo '{"summary":"Added a workflow."}' ;;
esac`}
	r.a.cfg.Agents["fake"].Env["SECURITY_JSON"] = answer
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Body: "y", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success")
	r.tick(t)
	if b := r.bead(t, 7); b.Verdict != "REQUEST_CHANGES" || !strings.Contains(b.VerdictBody, "workflow security review") || b.Stage == StMerged {
		t.Fatalf("the security review's objection did not block: %+v", b)
	} else if blocker := strings.Contains(answer, "needs"); (neededAt(b, b.ReviewSHA) != nil) != blocker {
		t.Fatalf("a non-code blocker: %v, but recorded as %q", blocker, b.ReviewNeeds)
	}
}

// bst-image-template#3 (2026-12-19 01:04): "e2e screenshot tests that post
// to the PR" was refused for `pull-requests: write` and for using
// secrets.GITHUB_TOKEN. Posting to a PR needs that scope, and GITHUB_TOKEN
// is the workflow's own scoped token, not a repository secret: both go to
// the security review. Scopes that change code, releases or identity
// (contents, actions, packages, id-token, ...) stay refused.
func TestWorkflowLowRiskScopesGoToTheReview(t *testing.T) {
	p := ".github/workflows/ci.yml"
	base := map[string]string{p: wfBase}
	soft := strings.Replace(wfBase, "  contents: read\n", "  contents: read\n  pull-requests: write\n  issues: write\n  checks: write\n", 1)
	soft = strings.Replace(soft, "          echo hi\n", "          echo hi\n        env:\n          GH_TOKEN: ${{ secrets.GITHUB_TOKEN }}\n", 1)
	if f := workflowFindings(base, map[string]string{p: soft}, nil); len(f) != 0 {
		t.Fatalf("low-risk scopes or GITHUB_TOKEN refused: %v", f)
	}
	if !strings.Contains(securityRules, "A new write on pull-requests, issues") {
		t.Error("the security review is not told it now judges these scopes")
	}
	for _, scope := range []string{"contents", "actions", "packages", "id-token"} {
		hard := strings.Replace(wfBase, "  contents: read\n", "  "+scope+": write\n", 1)
		if f := workflowFindings(base, map[string]string{p: hard}, nil); len(f) == 0 || !strings.Contains(strings.Join(f, " "), scope) {
			t.Errorf("%s: write not refused: %v", scope, f)
		}
	}
}

// escape-hatch#238 (2026-12-19 04:05, 04:11): the decider ruled MERGE on a
// workflow PR whose head had passed the gate but not yet both reviews, and
// the MERGE was refused, twice, each time a ruling spent. A MERGE ruling
// on such a head sends it to the reviews; the merge gate merges it once
// both approve.
func TestWorkflowMergeRulingGoesToTheReviews(t *testing.T) {
	t.Run("ready", func(t *testing.T) { workflowMergeRuling(t, false, 0) })
	// #168: the ruling held for a draft too, but the merge gate skipped it
	t.Run("draft", func(t *testing.T) { workflowMergeRuling(t, true, 0) })
	t.Run("draft, first mark-ready fails", func(t *testing.T) { workflowMergeRuling(t, true, 1) })
}

func workflowMergeRuling(t *testing.T, draft bool, readyRefuse int) {
	t.Helper()
	r := withDecider(newRig(t, "auto-merge"))
	r.a.cfg.Governor.AllowWorkflows, r.a.cfg.DenyPaths = true, []string{}
	dir := filepath.Join(t.TempDir(), "wf")
	sh(t, filepath.Dir(dir), "git", "clone", "-q", r.remote, dir)
	os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755)
	os.WriteFile(filepath.Join(dir, ".github", "workflows", "ci.yml"), []byte(wfBase), 0o644)
	sh(t, dir, "git", "add", ".")
	sh(t, dir, "git", "-c", "user.name=h", "-c", "user.email=h@h", "commit", "-qm", "ci")
	sh(t, dir, "git", "push", "-q", "origin", "main")
	good := strings.Replace(wfBase, "          echo hi\n", "          echo hi\n          pytest -n auto\n", 1)
	r.a.cfg.Agents["fake"].Cmd = []string{"sh", "-c", `p=$(cat)
case "$p" in
*"You are the security reviewer"*) echo '{"verdict":"APPROVE","summary":"no workflow risk"}' ;;
*"You are the independent reviewer"*) echo '{"verdict":"APPROVE","summary":"looks right"}' ;;
*) printf '%s' "$GOOD" > .github/workflows/ci.yml; echo '{"summary":"Changed the CI workflow."}' ;;
esac`}
	r.a.cfg.Agents["fake"].Env["GOOD"] = good
	r.fk.issues[7] = &Issue{Number: 7, Title: "Run pytest in parallel", Body: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t) // worker
	r.fk.syncHeads(t, r.remote, "success")
	b := r.bead(t, 7)
	pr := r.fk.onlyPR()
	if pr.Draft = draft; draft {
		pr.Title, pr.Body = "ci: experiment (draft, #302)", "Do not merge"
		r.fk.readyRefuse = readyRefuse
	}
	if err := r.a.gov.applyDecision(context.Background(), b, nil, &pr.PRState, &Decision{Decision: "MERGE", Rationale: "ship it"}); err != nil {
		t.Fatalf("a MERGE ruling on an unreviewed workflow head failed instead of going to the reviews: %v", err)
	}
	r.a.store.Save(b)
	for i := 0; i < 6 && r.bead(t, 7).Stage != StMerged; i++ {
		r.clearBackoff(t)
		r.tick(t)
	}
	if b := r.bead(t, 7); b.Stage != StMerged {
		t.Fatalf("not merged after both reviews: %+v", b)
	}
	if draft && (pr.Draft || strings.Contains(pr.Title, "experiment") || strings.Contains(pr.Body, "Do not merge")) {
		t.Fatalf("merged with stale draft metadata: draft=%v title=%q body=%q", pr.Draft, pr.Title, pr.Body)
	}
}
