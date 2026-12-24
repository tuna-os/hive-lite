package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const triagedOnBluefin = `{"verdict":"ACTIONABLE","done_when":"go test ./...","rationale":"a port to bluefin","base":"bluefin"}`

// withBluefin gives the remote a branch bluefin that has diverged from main.
func withBluefin(t *testing.T, r *rig) (tip string) {
	t.Helper()
	sh(t, r.remote, "git", "branch", "bluefin", "main")
	r.pushToMain(t, "ONLY-MAIN.md", "only on main")
	r.fk.branches = append(r.fk.branches, "bluefin")
	return r.pushTo(t, "bluefin", "ONLY-BLUEFIN.md", "only on bluefin")
}

func issueNaming(labels ...Label) *Issue {
	return &Issue{Number: 7, Title: "Port the panel", Body: "base: bluefin\nPlease do this on the `bluefin` branch.", User: User{"boss"}, Labels: labels, UpdatedAt: "2026-01-01T00:00:00Z"}
}

// triagedPR has triage judge issue 7 and a worker open its PR.
func triagedPR(t *testing.T, r *rig) *fakePR {
	t.Helper()
	r.fk.issues[7] = issueNaming()
	r.intake(t)
	r.tick(t)
	pr := r.fk.onlyPR()
	if pr == nil {
		t.Fatalf("no PR: %+v", r.bead(t, 7))
	}
	return pr
}

func onBluefin(t *testing.T, r *rig, pr *fakePR, tip string) {
	t.Helper()
	if pr.Base.Ref != "bluefin" {
		t.Fatalf("the PR's base is %q, want bluefin", pr.Base.Ref)
	}
	if ps := parents(t, r.remote, "hive-lite/7"); !slices.Equal(ps, []string{tip}) {
		t.Fatalf("the work branch starts from %v, want bluefin's tip %s", ps, tip)
	}
}

func readLog(t *testing.T, path string) string {
	t.Helper()
	p, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(p)
}

func TestBaseSetByTriageFromCheckoutToClose(t *testing.T) {
	plog := filepath.Join(t.TempDir(), "prompts")
	r := backlogRig(t, triagedOnBluefin, "PROMPT_LOG="+plog)
	tip := withBluefin(t, r)
	// A tag of the same name must not stand in for the branch.
	sh(t, r.remote, "git", "tag", "bluefin", "main")
	pr := triagedPR(t, r)
	onBluefin(t, r, pr, tip)
	if c := comments(r, 7); !strings.Contains(c, "**Base branch:** `bluefin`") {
		t.Errorf("the triage comment does not name the base:\n%s", c)
	}
	r.fk.syncHeads(t, r.remote, "success")
	os.Remove(plog)
	r.tick(t)
	review := readLog(t, plog)
	if !strings.Contains(review, "## Diff (bluefin...HEAD)") || !strings.Contains(review, "+line ") || strings.Contains(review, "ONLY-") {
		t.Errorf("the reviewer did not get the diff against bluefin:\n%s", review)
	}
	for i := 0; i < 3 && !pr.Merged; i++ {
		r.tick(t)
	}
	if !pr.Merged {
		t.Fatalf("not merged: %+v", r.bead(t, 7))
	}
	r.tick(t)
	if r.fk.closed[7] != "completed" {
		t.Fatalf("GitHub does not close the issue for a merge into bluefin, and hive-lite did not either: %+v", r.bead(t, 7))
	}
	// A person who opens it again is not overruled.
	delete(r.fk.closed, 7)
	r.clearBackoff(t)
	r.tick(t)
	if len(r.fk.closed) != 0 {
		t.Error("the reopened issue was closed again")
	}
}

func TestBaseOfPartialPRKeepsTheIssueOpen(t *testing.T) {
	r := backlogRig(t, triagedOnBluefin, "WORKER_PARTIAL=1")
	tip := withBluefin(t, r)
	pr := triagedPR(t, r)
	for i := 0; i < 5 && !pr.Merged; i++ {
		r.fk.syncHeads(t, r.remote, "success")
		r.tick(t)
	}
	r.tick(t)
	if !pr.Merged || len(r.fk.closed) != 0 {
		t.Fatalf("merged %t, closed %v: the issue is to stay open", pr.Merged, r.fk.closed)
	}
	// The next part starts from bluefin too.
	r.clearBackoff(t)
	r.tick(t)
	open := r.openPRs()
	if len(open) != 1 {
		t.Fatalf("no PR for the next part: %+v", r.bead(t, 7))
	}
	onBluefin(t, r, open[0], tip)
}

func TestBaseSetByDecider(t *testing.T) {
	plog := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "PROMPT_LOG="+plog,
		`DECISION_JSON={"decision":"DIRECT","direction":"Port it.","base":"bluefin","rationale":"It belongs on bluefin.","evidence":[{"kind":"file","ref":"README.md","claim":"the file to change"}]}`))
	tip := withBluefin(t, r)
	r.fk.issues[7] = issueNaming(Label{"hive/actionable"})
	for i := 0; i < 4 && r.fk.onlyPR() == nil; i++ {
		r.tick(t)
		r.clearBackoff(t)
	}
	pr := r.fk.onlyPR()
	if pr == nil {
		t.Fatalf("no PR: %+v", r.bead(t, 7))
	}
	onBluefin(t, r, pr, tip)
	if !strings.Contains(readLog(t, plog), `"base": "<for DIRECT`) {
		t.Error("the decider's prompt does not mention base")
	}
	if c := comments(r, 7); !strings.Contains(c, "Base branch: `bluefin`") {
		t.Errorf("the ruling does not name the base:\n%s", c)
	}
}

func TestBaseUnknownIsRefused(t *testing.T) {
	for _, base := range []string{"nope", "other/repo:main", "hive-lite/9"} {
		t.Run(base, func(t *testing.T) {
			want := `base refused: "` + base + `"`
			r := backlogRig(t, strings.Replace(triagedOnBluefin, `"bluefin"}`, `"`+base+`"}`, 1))
			r.fk.branches = []string{"hive-lite/9"}
			r.fk.issues[7] = issueNaming()
			r.intake(t)
			if v, why := r.a.store.TriageNote("o/r#7"); v != "FAILED" || !strings.Contains(why, want) {
				t.Errorf("triage: %q %q, want FAILED with %q", v, why, want)
			}
			r.tick(t)
			if r.fk.onlyPR() != nil {
				t.Error("a PR was opened")
			}

			plog := filepath.Join(t.TempDir(), "prompts")
			r = withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "PROMPT_LOG="+plog,
				`DECISION_JSON={"decision":"DIRECT","direction":"Port it.","base":"`+base+`","rationale":"x","evidence":[{"kind":"file","ref":"README.md","claim":"the file to change"}]}`))
			r.fk.branches = []string{"hive-lite/9"}
			r.fk.issues[7] = issueNaming(Label{"hive/actionable"})
			r.tick(t)
			r.clearBackoff(t)
			r.tick(t)
			if b := r.bead(t, 7); !strings.Contains(b.LastError, want) || b.Direction != "" {
				t.Fatalf("decider: %+v, want %q", b, want)
			}
			os.Remove(plog)
			r.clearBackoff(t)
			r.tick(t)
			if !strings.Contains(readLog(t, plog), "Your last ruling's base was refused") {
				t.Error("the next decider is not told why the base was refused")
			}
		})
	}
}

// Every existing branch is accepted, whatever its name, and works from the checkout to the merge.
func TestBaseWithAnUnusualNameIsUsed(t *testing.T) {
	for i, base := range []string{"-x", "--force", "fix#1", "50%25", "hive-lite/docs"} {
		// Not the branch name: it would go into the path of the store, where "#" and "%" have a meaning.
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			plog := filepath.Join(t.TempDir(), "prompts")
			r := backlogRig(t, strings.Replace(triagedOnBluefin, `"bluefin"}`, `"`+base+`"}`, 1), "PROMPT_LOG="+plog)
			tip := withBluefin(t, r)
			sh(t, r.remote, "git", "update-ref", "refs/heads/"+base, tip)
			r.fk.branches = append(r.fk.branches, base)
			pr := triagedPR(t, r)
			if ps := parents(t, r.remote, "hive-lite/7"); pr.Base.Ref != base || !slices.Equal(ps, []string{tip}) {
				t.Fatalf("the PR's base is %q and its branch starts from %v, want %q at %s", pr.Base.Ref, ps, base, tip)
			}

			tip = r.pushTo(t, "bluefin", "README.md", "moved")
			sh(t, r.remote, "git", "update-ref", "refs/heads/"+base, tip)
			r.fk.syncHeads(t, r.remote, "")
			r.fk.conflict = true
			for i := 0; i < 3 && len(parents(t, r.remote, pr.Head.Ref)) != 2; i++ {
				r.tick(t)
				r.clearBackoff(t)
			}
			if ps := parents(t, r.remote, pr.Head.Ref); len(ps) != 2 || ps[1] != tip {
				t.Fatalf("parents %v, want a merge of the base's tip %s: %+v", ps, tip, r.bead(t, 7))
			}

			r.fk.conflict = false
			r.fk.syncHeads(t, r.remote, "success")
			red := []CheckRun{{ID: 1, Name: "lint", Status: "completed", Conclusion: "failure"}}
			r.fk.checkRuns = map[string][]CheckRun{base: red, pr.Head.SHA: red}
			ci, err := r.a.forge.CIState(context.Background(), "o/r", base, pr.Head.SHA)
			if err != nil || len(ci.Failed) != 0 {
				t.Errorf("a check that is red on the base too counts against the PR: %+v %v", ci, err)
			}
			r.fk.checkRuns = nil
			os.Remove(plog)
			for i := 0; i < 5 && !pr.Merged; i++ {
				r.tick(t)
				r.clearBackoff(t)
			}
			if !pr.Merged {
				t.Fatalf("not merged: %+v", r.bead(t, 7))
			}
			if review := readLog(t, plog); !strings.Contains(review, "## Diff ("+base+"...HEAD)") || !strings.Contains(review, "+line ") {
				t.Errorf("the reviewer did not get the diff against the base:\n%s", review)
			}
		})
	}
}

func TestBaseNotGivenIsTheDefaultBranch(t *testing.T) {
	r := backlogRig(t, `{"verdict":"ACTIONABLE","done_when":"go test ./...","rationale":"small"}`)
	withBluefin(t, r)
	main := strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", "main"))
	pr := triagedPR(t, r) // its body asks for bluefin
	if pr.Base.Ref != "main" || !slices.Equal(parents(t, r.remote, "hive-lite/7"), []string{main}) {
		t.Fatalf("the issue's text chose the base: %q", pr.Base.Ref)
	}
	if strings.Contains(comments(r, 7), "Base branch") {
		t.Error("the triage comment names a base that triage did not set")
	}
	for i := 0; i < 5 && !pr.Merged; i++ {
		r.fk.syncHeads(t, r.remote, "success")
		r.tick(t)
	}
	r.tick(t)
	if !pr.Merged || len(r.fk.closed) != 0 {
		t.Fatalf("merged %t, closed %v: GitHub closes the issue here", pr.Merged, r.fk.closed)
	}
}

func TestBaseNamedAsTheDefaultBranchResetsIt(t *testing.T) {
	r := backlogRig(t, triagedOnBluefin)
	withBluefin(t, r)
	r.fk.issues[7] = issueNaming()
	r.intake(t)
	r.a.cfg.Agents["fake"].Env["TRIAGE_JSON"] = strings.Replace(triagedOnBluefin, `"bluefin"}`, `"main"}`, 1)
	r.fk.issues[7].UpdatedAt = "2026-01-02T00:00:00Z"
	r.fk.issues[7].Labels = nil
	r.intake(t)
	r.tick(t)
	if pr := r.fk.onlyPR(); pr == nil || pr.Base.Ref != "main" {
		t.Fatalf("the base was not reset: %+v", pr)
	}
}

func TestBaseConflictRoundMergesThatBranch(t *testing.T) {
	r := backlogRig(t, triagedOnBluefin)
	withBluefin(t, r)
	pr := triagedPR(t, r)
	tip := r.pushTo(t, "bluefin", "README.md", "moved")
	r.pushToMain(t, "README.md", "unrelated")
	r.fk.syncHeads(t, r.remote, "")
	r.fk.conflict = true
	for i := 0; i < 3 && len(parents(t, r.remote, pr.Head.Ref)) != 2; i++ {
		r.tick(t)
		r.clearBackoff(t)
	}
	if ps := parents(t, r.remote, pr.Head.Ref); len(ps) != 2 || ps[1] != tip {
		t.Fatalf("parents %v, want a merge of bluefin's tip %s: %+v", ps, tip, r.bead(t, 7))
	}
}

func TestBaseRulesGateTheMerge(t *testing.T) {
	r := backlogRig(t, triagedOnBluefin)
	withBluefin(t, r)
	r.fk.requiredOn = map[string][]string{"bluefin": {"image"}}
	pr := triagedPR(t, r)
	r.fk.syncHeads(t, r.remote, "success") // "test" passed, "image" is missing
	for range 4 {
		r.tick(t)
	}
	if pr.Merged {
		t.Fatal("merged without the check that bluefin requires")
	}
	// A check that is red on main only is the PR's own failure here.
	red := []CheckRun{{ID: 1, Name: "image", Status: "completed", Conclusion: "failure"}, {ID: 2, Name: "lint", Status: "completed", Conclusion: "failure"}}
	r.fk.requiredOn = nil
	r.a.forge.req = nil
	r.fk.checkRuns = map[string][]CheckRun{"main": red, "bluefin": red[1:], pr.Head.SHA: red}
	ci, err := r.a.forge.CIState(context.Background(), "o/r", "bluefin", pr.Head.SHA)
	if err != nil || ci.State != "failure" || len(ci.Failed) != 1 || ci.Failed[0].Name != "image" {
		t.Fatalf("CI against bluefin: %+v %v", ci, err)
	}
}

func TestBaseThatIsGone(t *testing.T) {
	plog := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(backlogRig(t, triagedOnBluefin, "PROMPT_LOG="+plog))
	withBluefin(t, r)
	r.fk.issues[7] = issueNaming()
	r.intake(t)
	r.fk.branches = nil
	r.tick(t)
	if b := r.bead(t, 7); !strings.Contains(b.LastError, `base refused: "bluefin"`) || r.fk.onlyPR() != nil {
		t.Fatalf("worked on a base that is gone: %+v", b)
	}
	for i := 0; i < 6 && r.bead(t, 7).Decisions == 0; i++ {
		r.clearBackoff(t)
		r.tick(t)
	}
	if b := r.bead(t, 7); b.Decisions != 1 || !strings.Contains(readLog(t, plog), "its base branch `bluefin` no longer exists") {
		t.Fatalf("the decider was not asked about it: %+v", b)
	}
}

func TestBaseIsNotChangedUnderAnOpenPR(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	withBluefin(t, r)
	r.fk.issues[7] = issueNaming(Label{"hive/actionable"})
	r.tick(t)
	pr := r.fk.onlyPR()
	r.fk.syncHeads(t, r.remote, "success")
	b := r.bead(t, 7)
	d := &Decision{Decision: "DIRECT", Direction: "Port it.", Base: "bluefin", Rationale: "x"}
	err := r.a.gov.applyDecision(context.Background(), b, r.fk.issues[7], &pr.PRState, d)
	if err == nil || !strings.Contains(err.Error(), "base refused: ") || b.Direction != "" {
		t.Fatalf("err %v, bead %+v", err, b)
	}
	d.Decision = "CLOSE_ISSUE"
	if err := r.a.gov.applyDecision(context.Background(), b, r.fk.issues[7], &pr.PRState, d); err == nil || len(r.fk.closed) != 0 {
		t.Fatalf("a base went with CLOSE_ISSUE: %v", err)
	}
}

func TestBaseItemIsNotBundled(t *testing.T) {
	r := bundleRig(t)
	withBluefin(t, r)
	if err := r.a.store.SetBase("o/r#8", "bluefin"); err != nil {
		t.Fatal(err)
	}
	pr := bundledPR(t, r)
	if !strings.Contains(pr.Body, "Closes #7") || !strings.Contains(pr.Body, "#9") || strings.Contains(pr.Body, "#8") || pr.Base.Ref != "main" {
		t.Fatalf("base %q:\n%s", pr.Base.Ref, pr.Body)
	}
}

func TestBaseForContributor(t *testing.T) {
	cr := newContribRig(t)
	withBluefin(t, cr.rig)
	if _, err := cr.a.store.Ensure("o/r", 7, "Port the panel", ""); err != nil {
		t.Fatal(err)
	}
	if err := cr.a.store.SetBase("o/r#7", "bluefin"); err != nil {
		t.Fatal(err)
	}
	cr.fk.issues[7] = issueNaming(Label{"hive/actionable"})
	m := cr.h.lease(&Contributor{ID: "c", Login: "ann", LastActive: time.Now().Unix()})
	if m == nil || !strings.Contains(m.Prompt, "upstream/bluefin") || !strings.Contains(m.Prompt, "against o/r:bluefin") {
		t.Fatalf("the task does not name the base: %+v", m)
	}
}

// GitHub takes pull_request workflows from the PR merged into its base, but pull_request_target
// workflows always from the default branch, whatever the PR's base is.
func TestBaseEditedRunsComeFromTheRightBranch(t *testing.T) {
	r := backlogRig(t, triagedOnBluefin)
	target := strings.Replace(gateWF, "pull_request:", "pull_request_target:", 1)
	withBluefin(t, r)
	setWorkflows(t, r, "main", map[string]string{"main-pull.yml": gateWF, "main-target.yml": target})
	setWorkflows(t, r, "bluefin", map[string]string{"bluefin-pull.yml": gateWF, "bluefin-target.yml": target})
	pr := triagedPR(t, r)
	r.fk.syncHeads(t, r.remote, "success")
	if _, err := r.a.roles.git.PRRef(context.Background(), "o/r", &pr.PRState); err != nil {
		t.Fatal(err)
	}
	runs, _, err := r.a.roles.expectEdited(context.Background(), "o/r", &pr.PRState)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range runs {
		got = append(got, e.Event+" "+e.Workflow)
	}
	if want := []string{"pull_request bluefin-pull.yml", "pull_request_target main-target.yml"}; !slices.Equal(got, want) {
		t.Fatalf("after an edit of a PR into bluefin, waits for %q, want %q", got, want)
	}
}

func TestBaseOfThePRGatesTheStatusComment(t *testing.T) {
	r := newRig(t, "auto-merge")
	withBluefin(t, r)
	r.fk.issues[7] = issueNaming(Label{"hive/actionable"})
	r.tick(t)
	pr := r.fk.onlyPR()
	r.fk.syncHeads(t, r.remote, "success")
	pr.Base.Ref = "bluefin" // a person retargeted it, so the item has no base on record
	r.fk.requiredOn = map[string][]string{"bluefin": {"image"}}
	red := []CheckRun{{ID: 1, Name: "image", Status: "completed", Conclusion: "failure"}}
	r.fk.checkRuns = map[string][]CheckRun{"main": red, pr.Head.SHA: red}
	b := r.bead(t, 7)
	b.HeadSHA = pr.Head.SHA
	r.a.gov.status(context.Background(), "", b, "x", "")
	if c := comments(r, 7); !strings.Contains(c, "CI `failure` on") {
		t.Fatalf("the status does not read CI by the rules of the PR's own base:\n%s", c)
	}
}
