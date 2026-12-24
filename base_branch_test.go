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
	r.fk.requiredOn = map[string][]string{"bluefin": {"test"}}
	return r.pushTo(t, "bluefin", "ONLY-BLUEFIN.md", "only on bluefin")
}

// issueNaming is a maintainer's issue that names bluefin.
func issueNaming(labels ...Label) *Issue {
	return &Issue{AuthorAssociation: "OWNER", Number: 7, Title: "Port the panel", Body: "base: bluefin\nPlease do this on the `bluefin` branch.", User: User{"boss"}, Labels: labels, UpdatedAt: "2026-01-01T00:00:00Z"}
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

func TestBaseUnknownInARulingIsRefused(t *testing.T) {
	for _, base := range []string{"nope", "other/repo:main", "hive-lite/9"} {
		t.Run(base, func(t *testing.T) {
			want := `base refused: "` + base + `"`
			plog := filepath.Join(t.TempDir(), "prompts")
			r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "PROMPT_LOG="+plog,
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
			r.fk.requiredOn[base] = []string{"test"}
			r.fk.comments[7] = []Comment{{ID: 901, Body: "Or rather on `" + base + "`.", User: User{"boss"}, AuthorAssociation: "OWNER"}}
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
	r.fk.comments[7] = append(r.fk.comments[7], Comment{ID: 901, Body: "Do it on `main` after all.", User: User{"boss"}, AuthorAssociation: "OWNER"})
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
	if b := r.bead(t, 7); b.Stage != StNeedsHuman || !strings.Contains(b.DecideWhy, `no base branch to work on: "bluefin" is not a branch`) || r.fk.onlyPR() != nil {
		t.Fatalf("not sent to the ruling step at once with the reason: %+v", b)
	}
	for i := 0; i < 6 && r.bead(t, 7).Decisions == 0; i++ {
		r.clearBackoff(t)
		r.tick(t)
	}
	if b := r.bead(t, 7); b.Decisions != 1 || !strings.Contains(readLog(t, plog), "its base branch `bluefin` no longer exists") {
		t.Fatalf("the decider was not asked about it: %+v", b)
	}
	if strings.Contains(readLog(t, plog), "Your last ruling's base was refused") {
		t.Error("the decider is told that a ruling of its own was refused, but it gave none")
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
	b, err := cr.a.store.Ensure("o/r", 7, "Port the panel", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := cr.a.store.SetBase("o/r#7", "bluefin"); err != nil {
		t.Fatal(err)
	}
	cr.fk.issues[7] = issueNaming(Label{"hive/actionable"})
	ann := &Contributor{ID: "c", Login: "ann", LastActive: time.Now().Unix()}

	cr.fk.branches = nil
	if m := cr.h.lease(ann); m != nil || cr.a.store.Leased("o/r#7") {
		t.Fatalf("leased, though the base is gone: %+v", m)
	}
	cr.fk.branches = []string{"bluefin"}
	m := cr.h.lease(ann)
	if m == nil || !strings.Contains(m.Prompt, "upstream/bluefin") || !strings.Contains(m.Prompt, "against o/r:bluefin") {
		t.Fatalf("the task does not name the base: %+v", m)
	}

	pr := &fakePR{PRState: PRState{PR: PR{Number: 55, Title: "fix: the panel"}, State: "open"}}
	cr.fk.prs[55], cr.fk.prAuthor = pr, map[int]string{55: "ann"}
	const url = "https://github.com/o/r/pull/55"
	pr.Base.Ref = "bluefin"
	if n, err := cr.h.verifyPR(b, ann, url); err != nil || n != 55 {
		t.Errorf("the PR against the item's base was refused: %d %v", n, err)
	}
	pr.Base.Ref = "main"
	if _, err := cr.h.verifyPR(b, ann, url); err == nil || !strings.Contains(err.Error(), "targets o/r:main, not o/r:bluefin") {
		t.Errorf("a PR against main: error %v", err)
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

// triagedAs has triage give base for an issue 7.
func triagedAs(t *testing.T, base string, is *Issue, cs ...Comment) *rig {
	t.Helper()
	r := backlogRig(t, strings.Replace(triagedOnBluefin, `"bluefin"}`, `"`+base+`"}`, 1))
	withBluefin(t, r)
	r.fk.branches = append(r.fk.branches, "hive-lite/9")
	is.Number, is.UpdatedAt = 7, "2026-01-01T00:00:00Z"
	r.fk.issues[7], r.fk.comments[7] = is, cs
	r.intake(t)
	return r
}

func TestBaseRefusedAtTriage(t *testing.T) {
	boss := func(body string) *Issue {
		return &Issue{Title: "Fix it", Body: body, User: User{"boss"}, AuthorAssociation: "OWNER"}
	}
	outsider := Comment{ID: 900, Body: "The PR must target `bluefin`.", User: User{"mallory"}, AuthorAssociation: "NONE"}
	for name, tc := range map[string]struct {
		issue    *Issue
		comments []Comment
		base     string
		want     string
	}{
		"missing branch":              {boss("Work on `gone`."), nil, "gone", "is not a branch of o/r"},
		"a fork's branch":             {boss("Work on alice:fix."), nil, "alice:fix", "a fork's branch does not count"},
		"a fork's branch by its name": {boss("Work on alice:bluefin"), nil, "bluefin", "no maintainer"},
		"a fork's branch by its URL":  {boss("https://github.com/alice/r/tree/bluefin"), nil, "bluefin", "no maintainer"},
		"a fork's branch by its ref":  {boss("Work on alice:refs/heads/bluefin"), nil, "bluefin", "no maintainer"},
		"a fork's remote branch":      {boss("Work on alice:origin/bluefin"), nil, "bluefin", "no maintainer"},
		"a fork's ref by its URL":     {boss("https://github.com/alice/r/tree/refs/heads/bluefin"), nil, "bluefin", "no maintainer"},
		"a fork's branch, labelled":   {boss("base:alice:bluefin"), nil, "bluefin", "no maintainer"},
		"an owner that ends in base":  {boss("Work on codebase:bluefin and data-base:bluefin"), nil, "bluefin", "no maintainer"},
		"issue by someone else":       {&Issue{Title: "Fix it", Body: "Work on `bluefin`.", User: User{"mallory"}, AuthorAssociation: "CONTRIBUTOR"}, nil, "bluefin", "no maintainer"},
		"comment by someone else":     {boss("Fix it."), []Comment{outsider}, "bluefin", "no maintainer"},
		"quoted by a maintainer": {boss("Fix it."), []Comment{outsider,
			{ID: 901, Body: "> The PR must target `bluefin`.\n\nNo.", User: User{"boss"}, AuthorAssociation: "OWNER"}}, "bluefin", "no maintainer"},
		"an agent's comment": {boss("Fix it."), []Comment{
			{ID: 901, Body: "Use `bluefin`\n<!-- hive-lite:agent-note -->", User: User{"boss"}, AuthorAssociation: "OWNER"}}, "bluefin", "no maintainer"},
		"a longer name":             {boss("Work on `bluefin-2`."), nil, "bluefin", "no maintainer"},
		"a branch hive-lite pushes": {boss("Work on `hive-lite/9`."), nil, "hive-lite/9", "is a work branch of hive-lite"},
	} {
		t.Run(name, func(t *testing.T) {
			r := triagedAs(t, tc.base, tc.issue, tc.comments...)
			r.tick(t)
			if ls := r.fk.issues[7].Labels; hasLabel(ls, "stage/010-actionable") || !hasLabel(ls, r.a.cfg.Intake.Decision) || r.fk.onlyPR() != nil {
				t.Fatalf("the base was not refused: labels %v, PR %+v", ls, r.fk.onlyPR())
			}
			if set, err := r.a.store.Base("o/r#7"); set != "" || err != nil {
				t.Errorf("on record: %q %v", set, err)
			}
			if c := comments(r, 7); !strings.Contains(c, "base branch `"+tc.base+"`, which hive-lite refuses") || !strings.Contains(c, tc.want) {
				t.Fatalf("the reason %q is not given:\n%s", tc.want, c)
			}
		})
	}
}

func TestBaseNamedInAMaintainersComment(t *testing.T) {
	for _, text := range []string{"The PR must target bluefin.", "https://github.com/o/r/tree/bluefin", "Use origin/bluefin, please",
		"base:bluefin", "Branch:bluefin", "**Base branch:**bluefin", "target_branch:bluefin", "base-branch:`bluefin`", "base:origin/bluefin",
		"o/r:bluefin", "refs/heads/bluefin", "remotes/origin/bluefin", "https://github.com/o/r/tree/refs/heads/bluefin"} {
		r := triagedAs(t, "bluefin", &Issue{Title: "Fix it", User: User{"mallory"}, AuthorAssociation: "NONE"},
			Comment{ID: 901, Body: text, User: User{"boss"}, AuthorAssociation: "MEMBER"})
		r.tick(t)
		if pr := r.fk.onlyPR(); pr == nil || pr.Base.Ref != "bluefin" {
			t.Errorf("%q: PR %+v", text, pr)
		}
	}
}

// A base that a ruling chose needs no maintainer's words when triage repeats it,
// and nobody else's words take it away.
func TestBaseOnRecordStaysUntilAMaintainerMovesIt(t *testing.T) {
	for _, tc := range []struct{ by, assoc, gives, want string }{
		{"mallory", "NONE", "bluefin", "bluefin"},
		{"mallory", "NONE", "main", "bluefin"},
		{"boss", "OWNER", "main", ""},
	} {
		r := backlogRig(t, strings.Replace(triagedOnBluefin, `"bluefin"}`, `"`+tc.gives+`"}`, 1))
		withBluefin(t, r)
		if err := r.a.store.SetBase("o/r#7", "bluefin"); err != nil {
			t.Fatal(err)
		}
		is := &Issue{Number: 7, Title: "Fix it", Body: "This goes on `main`.", User: User{tc.by}, AuthorAssociation: tc.assoc, UpdatedAt: "2026-01-01T00:00:00Z"}
		r.fk.issues[7] = is
		r.intake(t)
		if !hasLabel(is.Labels, "stage/010-actionable") {
			t.Errorf("%+v: refused: %v\n%s", tc, is.Labels, comments(r, 7))
		}
		if got, err := r.a.store.Base("o/r#7"); err != nil || got != tc.want {
			t.Errorf("%+v: on record %q (%v)", tc, got, err)
		}
	}
}

func TestBaseIsRecordedWithATriageQuestion(t *testing.T) {
	r := backlogRig(t, `{"verdict":"NEEDS_DECISION","question":"A or B?","rationale":"x","base":"refs/heads/bluefin"}`)
	withBluefin(t, r)
	r.fk.issues[7] = issueNaming()
	r.intake(t)
	if got, err := r.a.store.Base("o/r#7"); err != nil || got != "bluefin" {
		t.Fatalf("on record %q (%v)", got, err)
	}
}

// Without required checks on the base, green checks are not enough: only a ruling merges.
func TestBaseWithoutRequiredChecksNeedsARuling(t *testing.T) {
	r := withDecider(backlogRig(t, triagedOnBluefin))
	r.a.cfg.Agents["judge"].Env["DECISION_JSON"] = `{"decision":"MERGE","rationale":"Sound.","evidence":[{"kind":"file","ref":"README.md","claim":"read"}]}`
	withBluefin(t, r)
	r.fk.required, r.fk.requiredOn = []string{"test"}, map[string][]string{"bluefin": nil}
	pr := triagedPR(t, r)
	r.fk.syncHeads(t, r.remote, "success")
	for i := 0; i < 5 && r.bead(t, 7).DecideWhy == ""; i++ {
		r.tick(t)
		if pr.Merged {
			t.Fatal("merged with no ruling, though the base requires no checks")
		}
	}
	if b := r.bead(t, 7); !strings.Contains(b.DecideWhy, "requires no checks") {
		t.Fatalf("no ruling asked for: %+v", b)
	}
	for i := 0; i < 4 && !pr.Merged; i++ {
		r.tick(t)
	}
	if !pr.Merged {
		t.Fatalf("the MERGE ruling did not merge it: %+v", r.bead(t, 7))
	}
}

// A check that is red on main too excuses nothing in a PR into another branch.
func TestBaseGateDoesNotExcuseWhatIsRedOnMain(t *testing.T) {
	r := backlogRig(t, triagedOnBluefin)
	withBluefin(t, r)
	pr := triagedPR(t, r)
	r.fk.syncHeads(t, r.remote, "success")
	checks := func(lint string) []CheckRun {
		return []CheckRun{{ID: 1, Name: "test", Status: "completed", Conclusion: "success"}, {ID: 2, Name: "lint", Status: "completed", Conclusion: lint}}
	}
	r.fk.checkRuns = map[string][]CheckRun{"main": checks("failure"), "bluefin": checks("success"), pr.Head.SHA: checks("failure")}
	// The item is approved and at the merge gate, so nothing but the red check holds it.
	atGate := func() {
		t.Helper()
		b := r.bead(t, 7)
		b.Stage, b.Verdict, b.ReviewSHA, b.HeadSHA, b.LastError, b.BackoffUntil = StMergeReady, "APPROVE", pr.Head.SHA, pr.Head.SHA, "", 0
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
		r.a.gov.mergeGate(context.Background())
	}
	atGate()
	if b := r.bead(t, 7); pr.Merged || !strings.HasPrefix(b.LastError, refusedCIMarkPrefix) || !strings.Contains(b.LastError, "lint") {
		t.Fatalf("merged %t over a failure that main has too: %+v", pr.Merged, b)
	}
	r.fk.checkRuns["bluefin"] = checks("failure")
	atGate()
	if !pr.Merged {
		t.Fatalf("not merged, though the check is red on its own base too: %+v", r.bead(t, 7))
	}
}

// duringTheWorker runs one tick, and calls change while the worker is at work.
func (r *rig) duringTheWorker(t *testing.T, change func()) {
	t.Helper()
	dir := t.TempDir()
	started, finish := filepath.Join(dir, "started"), filepath.Join(dir, "finish")
	a := r.a.cfg.Agents["fake"]
	cmd := a.Cmd
	a.Cmd = []string{"sh", "-c", `cat > /dev/null; : > "` + started + `"; while [ ! -e "` + finish + `" ]; do sleep 0.02; done
echo line >> README.md; echo '{"summary":"Appended a line.","title":"docs: append a line"}'`}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 1000 {
			if _, err := os.Stat(started); err == nil {
				change()
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		_ = os.WriteFile(finish, nil, 0o644)
	}()
	r.tick(t)
	<-done
	if _, err := os.Stat(started); err != nil {
		t.Fatal("no worker ran")
	}
	a.Cmd = cmd
}

func TestBaseChangedDuringTheRunStartsAgain(t *testing.T) {
	for _, tc := range []struct{ from, to, want string }{{"", "bluefin", "bluefin"}, {"bluefin", "", "main"}} {
		t.Run("to "+tc.want, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			withBluefin(t, r)
			r.fk.issues[7] = issueNaming(Label{"hive/actionable"})
			if err := r.a.store.SetBase("o/r#7", tc.from); err != nil {
				t.Fatal(err)
			}
			r.duringTheWorker(t, func() {
				if err := r.a.store.SetBase("o/r#7", tc.to); err != nil {
					t.Error(err)
				}
			})
			b := r.bead(t, 7)
			if r.fk.onlyPR() != nil || strings.Contains(sh(t, r.remote, "git", "branch"), "hive-lite/7") {
				t.Fatalf("published work that started from another base: %+v", r.fk.onlyPR())
			}
			if b.Stage != StActionable || b.Retries != 0 || !strings.Contains(b.LastError, errBaseChanged.Error()) {
				t.Fatalf("not free to start again: %+v", b)
			}
			r.tick(t)
			pr, tip := r.fk.onlyPR(), strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", tc.want))
			if pr == nil || pr.Base.Ref != tc.want || !slices.Equal(parents(t, r.remote, "hive-lite/7"), []string{tip}) {
				t.Fatalf("the second run is not on %s: %+v", tc.want, pr)
			}
		})
	}
}

func TestBaseOfABundledIssueChangedDuringTheRun(t *testing.T) {
	r := bundleRig(t)
	withBluefin(t, r)
	r.duringTheWorker(t, func() {
		if r.a.store.bundleState("o/r#8") != "open" {
			t.Error("fixture: #8 is not bundled")
		}
		if err := r.a.store.SetBase("o/r#8", "bluefin"); err != nil {
			t.Error(err)
		}
	})
	if pr := r.fk.onlyPR(); pr != nil {
		t.Fatalf("a PR into %s closes #8, whose base is bluefin:\n%s", pr.Base.Ref, pr.Body)
	}
	for i := 0; i < 3 && r.fk.onlyPR() == nil; i++ {
		r.tick(t)
	}
	if pr := r.fk.onlyPR(); pr == nil || pr.Base.Ref != "main" || strings.Contains(pr.Body, "#8") {
		t.Fatalf("want a PR into main without #8: %+v", pr)
	}
}

// The gate asks which required checks the change stops producing: those of the PR's own base.
func TestBaseRequiredChecksInTheWorkflowGate(t *testing.T) {
	r := newRig(t, "auto-merge")
	withBluefin(t, r)
	setWorkflows(t, r, "main", map[string]string{"ci.yml": wfBase})
	setWorkflows(t, r, "bluefin", map[string]string{"ci.yml": wfBase})
	sh(t, r.remote, "git", "branch", "drops-test", "bluefin")
	setWorkflows(t, r, "drops-test", map[string]string{"ci.yml": strings.Replace(wfBase, "name: Test\n", "name: Renamed\n", 1)})
	sha := strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", "drops-test"))
	sh(t, r.remote, "git", "update-ref", "refs/pull/55/head", sha)
	pr := &PRState{PR: PR{Number: 55}, State: "open"}
	pr.Head.Ref, pr.Head.SHA, pr.Base.Ref = "drops-test", sha, "bluefin"
	for base, want := range map[string]int{"Test": 1, "other": 0} {
		r.fk.required = []string{map[string]string{"Test": "other", "other": "Test"}[base]}
		r.fk.requiredOn = map[string][]string{"bluefin": {base}}
		r.a.forge.req, r.a.roles.wf.seen = nil, nil
		touched, findings, err := r.a.roles.WorkflowGate(context.Background(), "o/r", pr)
		if err != nil || !touched || len(findings) != want {
			t.Errorf("bluefin requires %q and main %q: findings %q (touched %t, %v), want %d", base, r.fk.required, findings, touched, err, want)
		}
	}
}

func leftPR(r *rig, base, sha string) *fakePR {
	p := &fakePR{PRState: PRState{PR: PR{Number: 55, Title: "feat: x", Body: "Closes #7"}, State: "open"}}
	p.Head.Ref, p.Head.SHA, p.Base.Ref = "feat/x", sha, base
	p.Head.Repo = &struct {
		FullName string `json:"full_name"`
	}{"o/r"}
	p.User, p.UpdatedAt = User{"ann"}, time.Now().Add(-72*time.Hour)
	r.fk.prs[55] = p
	return p
}

// The commits of a left PR go on unchanged, so they go only into the branch they were made for.
func TestBaseOfALeftPR(t *testing.T) {
	for _, tc := range []struct {
		set, of string
		carried bool
	}{{"bluefin", "bluefin", true}, {"bluefin", "main", false}, {"", "bluefin", false}, {"", "main", true}} {
		t.Run(tc.set+" on record, PR into "+tc.of, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			withBluefin(t, r)
			if err := r.a.store.SetBase("o/r#7", tc.set); err != nil {
				t.Fatal(err)
			}
			sh(t, r.remote, "git", "update-ref", "refs/pull/55/head", tc.of)
			r.fk.issues[7] = issueNaming()
			r.fk.issues[7].State = "open"
			left := leftPR(r, tc.of, "abc")
			r.a.gov.carryOnLeft(context.Background(), "o/r", map[int]*PRState{}, map[int]*PRState{55: &left.PRState})
			if !tc.carried {
				if len(r.fk.prs) != 1 || left.State != "open" || strings.Contains(sh(t, r.remote, "git", "branch"), "hive-lite/7") {
					t.Fatalf("commits made for %s were carried on: %d PRs, the left one is %s", tc.of, len(r.fk.prs), left.State)
				}
				return
			}
			if np := r.fk.prs[r.bead(t, 7).PR]; np == nil || np.Base.Ref != tc.of || left.State != "closed" {
				t.Fatalf("not carried on into %s: %+v", tc.of, np)
			}
		})
	}
}

// refusedTakeOver has ann, offline, with a PR into bluefin that needs a fix round, and
// steps the item until the refused take-over is at the ruling step.
func refusedTakeOver(t *testing.T) (*contribRig, *fakePR) {
	t.Helper()
	cr := newContribRig(t)
	withDecider(cr.rig)
	withBluefin(t, cr.rig)
	cr.contributor(t, "ann", "contributor", "tok-a")
	annLastActive(t, cr, offlineAdopt+time.Minute)
	b := cr.ready(t, 7)
	if _, err := cr.a.store.db.Exec(`INSERT INTO contrib_prs (bead, contributor, login, pr) VALUES ('o/r#7','c_ann','ann',55)`); err != nil {
		t.Fatal(err)
	}
	sh(t, cr.remote, "git", "update-ref", "refs/pull/55/head", "bluefin")
	pr := leftPR(cr.rig, "bluefin", strings.TrimSpace(sh(t, cr.remote, "git", "rev-parse", "bluefin")))
	b.PR, b.HeadSHA, b.Stage = 55, pr.Head.SHA, StPROpen
	b.Verdict, b.ReviewSHA, b.VerdictBody = "REQUEST_CHANGES", pr.Head.SHA, "add a test"
	if err := cr.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	cr.fk.checks[pr.Head.SHA] = "success"
	stepTakeOver(cr)
	b = cr.bead(t, 7)
	if len(cr.fk.prs) != 1 || pr.State != "open" || !strings.HasPrefix(b.DecideWhy, adoptRefused) || !strings.Contains(b.DecideWhy, `targets "bluefin"`) {
		t.Fatalf("%d PRs; not at the ruling step with the reason: %+v", len(cr.fk.prs), b)
	}
	if note := rejectedNote(b.LastError); note != "" {
		t.Errorf("the decider is told that a ruling of its own was refused, but it gave none: %s", note)
	}
	return cr, pr
}

// stepTakeOver steps the item to a job, without waiting for that job.
func stepTakeOver(cr *contribRig) {
	for i := 0; i < 3 && len(cr.a.gov.Jobs()) == 0; i++ {
		cr.a.gov.Tick(context.Background())
	}
}

func annLastActive(t *testing.T, cr *contribRig, ago time.Duration) {
	t.Helper()
	if _, err := cr.a.store.db.Exec(`UPDATE contributors SET last_active = ? WHERE id = 'c_ann'`, time.Now().Add(-ago).Unix()); err != nil {
		t.Fatal(err)
	}
}

// A PR of an offline contributor that is on another base cannot be taken over: a ruling decides.
func TestBaseOfAnOfflineContributorsPR(t *testing.T) {
	cr, _ := refusedTakeOver(t)
	cr.tick(t)
}

// The refusal of an earlier round is no reason to park the PR once its author is back.
func TestBaseRefusedTakeOverIsForgottenWhenTheAuthorIsBack(t *testing.T) {
	for _, tc := range []struct {
		name            string
		connected, away bool
	}{{"connected", true, false}, {"active lately", false, false}, {"still offline", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			cr, pr := refusedTakeOver(t)
			cr.tick(t) // ends the decider's job
			b := cr.bead(t, 7)
			b.Stage, b.Decisions, b.Escalated, b.BackoffUntil = StNeedsHuman, 0, false, 0
			b.DecideWhy = adoptRefused + "x"
			b.LastError = b.DecideWhy
			cr.fk.checks[pr.Head.SHA] = "pending"
			d := &Decision{Decision: "MERGE", Rationale: "Sound."}
			if err := cr.a.gov.applyDecision(context.Background(), b, cr.fk.issues[7], &pr.PRState, d); err != nil {
				t.Fatal(err)
			}
			if b.Stage != StPROpen {
				t.Fatalf("fixture: not open again: %+v", b)
			}
			if err := cr.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
			if !tc.away {
				annLastActive(t, cr, 0)
			}
			if tc.connected {
				dial(t, cr.url, "tok-a")
			}
			cr.fk.checks[pr.Head.SHA] = "failure"
			stepTakeOver(cr)
			b = cr.bead(t, 7)
			if tc.away {
				if b.Stage != StNeedsHuman || !strings.Contains(b.DecideWhy, `targets "bluefin"`) {
					t.Fatalf("the new refusal is not at the ruling step: %+v", b)
				}
				cr.tick(t)
				return
			}
			if b.Stage != StPROpen || b.DecideWhy != "" || b.LastError != "" || cr.a.store.Leased(b.ID) != tc.connected {
				t.Fatalf("leased %t; parked for the old refusal: %+v", cr.a.store.Leased(b.ID), b)
			}
		})
	}
}

// Work meant for the base on record is a worker's; work meant for a third branch is not.
func TestBaseOnRecordAndTheTargetBranch(t *testing.T) {
	for target, want := range map[string]string{"bluefin": "ACTIONABLE", "release/1": "NEEDS_DECISION"} {
		r := backlogRig(t, `{"verdict":"ACTIONABLE","done_when":"x","rationale":"y","target_branch":"`+target+`"}`)
		withBluefin(t, r)
		if err := r.a.store.SetBase("o/r#7", "bluefin"); err != nil {
			t.Fatal(err)
		}
		r.fk.issues[7] = issueNaming()
		r.intake(t)
		if v, why := r.a.store.TriageNote("o/r#7"); v != want {
			t.Errorf("%s: %s (%s), want %s", target, v, why, want)
		}
	}
}
