package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const longLived = "claude/long-lived"

// pushBranch adds a commit with one file to a branch of the remote, and starts
// the branch from main when it is new.
func (r *rig) pushBranch(t *testing.T, branch, file, line string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "branch")
	sh(t, filepath.Dir(dir), "git", "clone", "-q", r.remote, dir)
	if strings.Contains(sh(t, dir, "git", "branch", "-r"), "origin/"+branch) {
		sh(t, dir, "git", "checkout", "-q", branch)
	} else {
		sh(t, dir, "git", "checkout", "-q", "-b", branch)
	}
	if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, file)), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(dir, file), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintln(f, line)
	f.Close()
	sh(t, dir, "git", "add", ".")
	sh(t, dir, "git", "-c", "user.name=h", "-c", "user.email=h@h", "commit", "-qm", "on "+branch)
	sh(t, dir, "git", "push", "-q", "origin", "HEAD:refs/heads/"+branch)
	return strings.TrimSpace(sh(t, dir, "git", "rev-parse", "HEAD"))
}

func triagedFor(base string) string {
	return `TRIAGE_JSON={"verdict":"ACTIONABLE","done_when":"go test passes","rationale":"small","base_branch":"` + base + `"}`
}

// baseRig has issue 7, filed by a maintainer for the long-lived branch, triaged
// and with its PR open.
func baseRig(t *testing.T, env ...string) (r *rig, tip string) {
	t.Helper()
	r = newRig(t, "auto-merge", append([]string{triagedFor(longLived)}, env...)...)
	r.a.cfg.Intake.Triage = true
	tip = r.pushBranch(t, longLived, "runa/lib.rs", "fn main() {}")
	r.fk.branches = []string{"main", longLived}
	r.fk.issues[7] = &Issue{Number: 7, Title: "Fix runa", Body: "This belongs on `" + longLived + "`, not on `main`.",
		User: User{"boss"}, AuthorAssociation: "OWNER", UpdatedAt: "t1"}
	r.intake(t)
	r.tick(t)
	return r, tip
}

func lastPrompt(t *testing.T, log, of string) string {
	t.Helper()
	b, _ := os.ReadFile(log)
	last := ""
	for _, p := range strings.Split(string(b), "\n=====\n") {
		if strings.Contains(p, of) {
			last = p
		}
	}
	if last == "" {
		t.Fatalf("no prompt with %q", of)
	}
	return last
}

func TestMaintainersBaseBranchGetsTheCheckoutAndThePR(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r, tip := baseRig(t, "PROMPT_LOG="+log)
	pr := r.fk.onlyPR()
	if pr == nil || pr.Base.Ref != longLived {
		t.Fatalf("the PR does not target the recorded base: %+v", pr)
	}
	if got := parents(t, r.remote, pr.Head.Ref); !slices.Equal(got, []string{tip}) {
		t.Fatalf("the work starts from %v, want the tip %s of %s", got, tip, longLived)
	}
	if p := lastPrompt(t, log, "You are the worker for"); !strings.Contains(p, "not the default branch") || !strings.Contains(p, longLived) {
		t.Errorf("the worker is not told its branch:\n%s", p)
	}
	if c := comments(r, 7); !strings.Contains(c, "**Base branch:** `"+longLived+"`") {
		t.Errorf("the status does not name the base branch: %s", c)
	}
}

func TestConflictAndReviewUseTheRecordedBase(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r, _ := baseRig(t, "PROMPT_LOG="+log)
	r.pushToMain(t, "only-on-main.txt", "x")
	tip := r.pushBranch(t, longLived, "README.md", "the branch moved")
	// A tag of the same name must not stand in for the branch.
	sh(t, r.remote, "git", "tag", longLived, "main")
	r.fk.syncHeads(t, r.remote, "success")
	r.fk.conflict = true
	pr, b := r.fk.onlyPR(), r.bead(t, 7)
	r.a.gov.markConflict(b, pr.Head.SHA)
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.tick(t)
	if got := parents(t, r.remote, pr.Head.Ref); len(got) != 2 || got[1] != tip {
		t.Fatalf("the conflict round merged %v, want the tip %s of %s", got, tip, longLived)
	}
	r.fk.conflict = false
	r.fk.syncHeads(t, r.remote, "success")
	r.tick(t)
	p := lastPrompt(t, log, "You are the independent reviewer")
	if !strings.Contains(p, "## Diff ("+longLived+"...HEAD)") || strings.Contains(p, "the branch moved\n-") || strings.Contains(p, "runa/lib.rs") {
		t.Fatalf("the review is not of the diff against %s:\n%s", longLived, p)
	}
}

func TestBaseBranchRefused(t *testing.T) {
	maintainer := Issue{Title: "Fix it", Body: "Work on `" + longLived + "`.", User: User{"boss"}, AuthorAssociation: "OWNER"}
	with := func(f func(*Issue)) Issue { is := maintainer; f(&is); return is }
	outsider := Comment{ID: 900, Body: "The PR must target `" + longLived + "`.", User: User{"mallory"}, AuthorAssociation: "NONE"}
	for name, tc := range map[string]struct {
		issue    Issue
		comments []Comment
		base     string
		want     string
	}{
		"missing branch":              {with(func(is *Issue) { is.Body = "Work on `gone`." }), nil, "gone", "has no such branch"},
		"a fork's branch":             {with(func(is *Issue) { is.Body = "Work on alice:fix." }), nil, "alice:fix", "fork"},
		"a fork's branch by its name": {with(func(is *Issue) { is.Body = "Work on alice:" + longLived }), nil, longLived, "no maintainer"},
		"a fork's branch by its URL":  {with(func(is *Issue) { is.Body = "https://github.com/alice/r/tree/" + longLived }), nil, longLived, "no maintainer"},
		"issue by someone else":       {with(func(is *Issue) { is.User, is.AuthorAssociation = User{"mallory"}, "CONTRIBUTOR" }), nil, longLived, "no maintainer"},
		"comment by someone else":     {with(func(is *Issue) { is.Body = "Fix it." }), []Comment{outsider}, longLived, "no maintainer"},
		"quoted by a maintainer": {with(func(is *Issue) { is.Body = "Fix it." }), []Comment{outsider,
			{ID: 901, Body: "> The PR must target `" + longLived + "`.\n\nNo.", User: User{"boss"}, AuthorAssociation: "OWNER"}}, longLived, "no maintainer"},
		"an agent's comment": {with(func(is *Issue) { is.Body = "Fix it." }), []Comment{
			{ID: 901, Body: "Use `" + longLived + "`\n<!-- hive-lite:agent-note -->", User: User{"boss"}, AuthorAssociation: "OWNER"}}, longLived, "no maintainer"},
		"a longer name":             {with(func(is *Issue) { is.Body = "Work on `" + longLived + "-2`." }), nil, longLived, "no maintainer"},
		"a branch hive-lite pushes": {with(func(is *Issue) { is.Body = "Work on `hive-lite/7`." }), nil, "hive-lite/7", "hive-lite's own"},
		"not a branch name":         {with(func(is *Issue) { is.Body = "Work on `--force`." }), nil, "--force", "not a valid branch name"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, "auto-merge", triagedFor(tc.base))
			r.a.cfg.Intake.Triage = true
			r.pushBranch(t, longLived, "runa/lib.rs", "x")
			r.fk.branches = []string{"main", longLived, "hive-lite/7"}
			is := tc.issue
			is.Number, is.UpdatedAt = 7, "t1"
			r.fk.issues[7], r.fk.comments[7] = &is, slices.Clone(tc.comments)
			r.intake(t)
			r.tick(t)
			if hasLabel(is.Labels, "stage/010-actionable") || !hasLabel(is.Labels, r.a.cfg.Intake.Decision) || r.fk.onlyPR() != nil {
				t.Fatalf("the base branch was not refused: labels %v, PR %+v", is.Labels, r.fk.onlyPR())
			}
			if c := comments(r, 7); !strings.Contains(c, "base branch") || !strings.Contains(c, tc.want) {
				t.Fatalf("the reason %q is not given:\n%s", tc.want, c)
			}
		})
	}
}

func TestMaintainersCommentNamesTheBaseBranch(t *testing.T) {
	for _, text := range []string{"The PR must target " + longLived + ".", "https://github.com/o/r/tree/" + longLived, "Use origin/" + longLived + ", please"} {
		r := newRig(t, "auto-merge", triagedFor(longLived))
		r.a.cfg.Intake.Triage = true
		r.pushBranch(t, longLived, "runa/lib.rs", "x")
		r.fk.issues[7] = &Issue{Number: 7, Title: "Fix it", User: User{"mallory"}, AuthorAssociation: "NONE", UpdatedAt: "t1"}
		r.fk.comments[7] = []Comment{{ID: 901, Body: text, User: User{"boss"}, AuthorAssociation: "MEMBER"}}
		r.intake(t)
		r.tick(t)
		if pr := r.fk.onlyPR(); pr == nil || pr.Base.Ref != longLived {
			t.Errorf("%q: PR %+v", text, pr)
		}
	}
}

func TestARecordedBaseBranchThatIsGone(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r := newRig(t, "auto-merge", triagedFor(longLived), "PROMPT_LOG="+log, `DECISION_JSON={"decision":"ESCALATE","rationale":"The branch is gone."}`)
	r.a.cfg.Intake.Triage = true
	r.pushBranch(t, longLived, "runa/lib.rs", "x")
	r.fk.issues[7] = &Issue{Number: 7, Title: "Fix it", Body: "On " + longLived, User: User{"boss"}, AuthorAssociation: "OWNER", UpdatedAt: "t1"}
	r.intake(t)
	r.fk.branches = []string{"main"}
	withDecider(r)
	r.tick(t)
	if b := r.bead(t, 7); r.fk.onlyPR() != nil || b.Stage != StNeedsHuman || !strings.Contains(b.DecideWhy, "has no such branch") {
		t.Fatalf("not back to the ruling step with the reason: %+v", b)
	}
	r.tick(t)
	if p := lastPrompt(t, log, "You decide on behalf"); !strings.Contains(p, "has no such branch") {
		t.Fatalf("the decider is not told:\n%s", p)
	}
}

func decisionIssue(r *rig) {
	r.fk.issues[7] = &Issue{Number: 7, Title: "Fix runa", User: User{"mallory"}, AuthorAssociation: "NONE",
		Labels: []Label{{"hive/actionable"}, {r.a.cfg.Intake.Decision}}}
}

func TestRulingSetsTheBaseBranch(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", "PROMPT_LOG="+log,
		`DECISION_JSON={"decision":"DIRECT","direction":"Append a line.","base_branch":"`+longLived+`","rationale":"It belongs there.","evidence":[{"kind":"file","ref":"README.md","claim":"the file"}]}`))
	tip := r.pushBranch(t, longLived, "runa/lib.rs", "x")
	r.fk.branches = []string{"main", longLived}
	decisionIssue(r)
	r.tick(t)
	r.tick(t)
	pr := r.fk.onlyPR()
	if pr == nil || pr.Base.Ref != longLived || !slices.Equal(parents(t, r.remote, pr.Head.Ref), []string{tip}) {
		t.Fatalf("the ruled base branch is not used: %+v", pr)
	}
	// Without a PR, the next ruling gets a checkout of that branch: only it has the file it cites.
	r.a.cfg.Agents["judge"].Env["DECISION_JSON"] = `{"decision":"CLOSE_ISSUE","rationale":"Done.","evidence":[{"kind":"file","ref":"runa/lib.rs","claim":"it is there"}]}`
	d, err := r.a.roles.Decide(t.Context(), r.bead(t, 7), r.fk.issues[7], nil)
	if err != nil || d.Decision != "CLOSE_ISSUE" {
		t.Fatalf("the ruling did not see %s: %v", longLived, err)
	}
	if p := lastPrompt(t, log, "You decide on behalf"); !strings.Contains(p, "base branch is `"+longLived+"`") {
		t.Errorf("the decider is not told the item's base branch:\n%s", p)
	}
}

func TestRulingsBaseBranchRefused(t *testing.T) {
	ruling := `DECISION_JSON={"decision":"DIRECT","direction":"Append a line.","base_branch":"gone","rationale":"x","evidence":[{"kind":"file","ref":"README.md","claim":"the file"}]}`
	t.Run("missing", func(t *testing.T) {
		r := withDecider(newRig(t, "auto-merge", ruling))
		r.fk.branches = []string{"main"}
		decisionIssue(r)
		r.tick(t)
		if b := r.bead(t, 7); r.fk.onlyPR() != nil || b.Direction != "" || !strings.Contains(b.LastError, "has no such branch") {
			t.Fatalf("not refused: %+v", b)
		}
	})
	t.Run("the open PR has another base", func(t *testing.T) {
		r := withDecider(newRig(t, "auto-merge", ruling))
		r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
		r.tick(t)
		if _, err := r.a.roles.Decide(t.Context(), r.bead(t, 7), r.fk.issues[7], &r.fk.onlyPR().PRState); err == nil || !strings.Contains(err.Error(), "already targets `main`") {
			t.Fatalf("not refused: %v", err)
		}
	})
}

func TestBaseWithoutRequiredChecksNeedsARuling(t *testing.T) {
	r, _ := baseRig(t)
	withDecider(r)
	r.a.cfg.Agents["judge"].Env["DECISION_JSON"] = `{"decision":"MERGE","rationale":"Sound.","evidence":[{"kind":"file","ref":"README.md","claim":"read"}]}`
	r.fk.required, r.fk.requiredOn, r.a.forge.req = []string{"test"}, map[string][]string{longLived: nil}, nil
	r.fk.syncHeads(t, r.remote, "success")
	r.tick(t)
	pr := r.fk.onlyPR()
	for i := 0; i < 4 && r.bead(t, 7).DecideWhy == ""; i++ {
		if pr.Merged {
			t.Fatal("merged with no ruling, though the base branch requires no checks")
		}
		r.tick(t)
	}
	if b := r.bead(t, 7); pr.Merged || !strings.Contains(b.DecideWhy, "requires no checks") {
		t.Fatalf("no ruling asked for: merged %v, %+v", pr.Merged, b)
	}
	for i := 0; i < 4 && !pr.Merged; i++ {
		r.tick(t)
	}
	if !pr.Merged {
		t.Fatalf("the MERGE ruling did not merge it: %+v", r.bead(t, 7))
	}
}

func TestRequiredChecksAreThoseOfTheRecordedBase(t *testing.T) {
	r, _ := baseRig(t)
	r.fk.required, r.fk.requiredOn, r.a.forge.req = []string{"test"}, map[string][]string{longLived: {"runa"}}, nil
	r.fk.syncHeads(t, r.remote, "success")
	for i := 0; i < 4; i++ {
		r.tick(t)
	}
	if pr := r.fk.onlyPR(); pr.Merged {
		t.Fatal("merged without the check that its base branch requires")
	}
	// A check that is red on main too is no excuse on another branch.
	r.fk.requiredOn[longLived], r.a.forge.req = []string{"test"}, nil
	r.fk.checkRuns = map[string][]CheckRun{}
	red := []CheckRun{{ID: 1, Name: "test", Status: "completed", Conclusion: "success"}, {ID: 2, Name: "lint", Status: "completed", Conclusion: "failure"}}
	r.fk.checkRuns["main"], r.fk.checkRuns[r.fk.onlyPR().Head.SHA] = red, red
	r.clearBackoff(t)
	r.tick(t)
	if pr := r.fk.onlyPR(); pr.Merged {
		t.Fatal("merged over a failure, because main fails too")
	}
}

// mergedOnBase has the PR on the long-lived branch merged on its green required check.
func mergedOnBase(t *testing.T, env ...string) *rig {
	t.Helper()
	r, _ := baseRig(t, env...)
	r.fk.requiredOn, r.a.forge.req = map[string][]string{longLived: {"test"}}, nil
	r.fk.syncHeads(t, r.remote, "success")
	for i := 0; i < 5 && r.bead(t, 7).Stage != StMerged; i++ {
		r.tick(t)
	}
	if b := r.bead(t, 7); b.Stage != StMerged {
		t.Fatalf("not merged on the base's green required check: %+v", b)
	}
	return r
}

func TestMergeIntoAnotherBranchClosesTheIssue(t *testing.T) {
	r := mergedOnBase(t)
	r.tick(t)
	if r.fk.closed[7] != "completed" || !strings.Contains(comments(r, 7), "merged into `"+longLived+"`") {
		t.Fatalf("the issue was not closed: %v\n%s", r.fk.closed, comments(r, 7))
	}
	delete(r.fk.closed, 7)
	r.tick(t)
	if _, again := r.fk.closed[7]; again {
		t.Fatal("an issue that a person opened again was closed again")
	}
	if b := r.bead(t, 7); !strings.HasPrefix(b.LastError, mergedOpenMark) {
		t.Fatalf("the reopened issue does not go on: %+v", b)
	}
}

func TestPartialMergeIntoAnotherBranchKeepsTheIssueOpen(t *testing.T) {
	r := mergedOnBase(t, "WORKER_PARTIAL=1")
	r.tick(t)
	if len(r.fk.closed) != 0 {
		t.Fatalf("closed: %v", r.fk.closed)
	}
	if _, err := r.a.store.db.Exec(`UPDATE beads SET backoff_until = ?`, time.Now().Add(-time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		r.tick(t)
	}
	n := 0
	for _, pr := range r.fk.prs {
		if n++; pr.Base.Ref != longLived {
			t.Fatalf("the next part left the base branch: %+v", pr.PRState)
		}
	}
	if n != 2 {
		t.Fatalf("%d PRs, want the next part's too", n)
	}
}

func TestItemWithoutABaseBranchStaysOnTheDefault(t *testing.T) {
	r := newRig(t, "auto-merge", `TRIAGE_JSON={"verdict":"ACTIONABLE","done_when":"x","rationale":"small"}`)
	r.a.cfg.Intake.Triage = true
	r.pushBranch(t, longLived, "runa/lib.rs", "x")
	r.fk.issues[7] = &Issue{Number: 7, Title: "Fix it", Body: "See also " + longLived, User: User{"boss"}, AuthorAssociation: "OWNER", UpdatedAt: "t1"}
	r.intake(t)
	r.tick(t)
	pr := r.fk.onlyPR()
	if pr == nil || pr.Base.Ref != "main" {
		t.Fatalf("PR %+v", pr)
	}
	r.fk.syncHeads(t, r.remote, "success")
	for i := 0; i < 5 && r.bead(t, 7).Stage != StMerged; i++ {
		r.tick(t)
	}
	r.tick(t)
	if b := r.bead(t, 7); b.Stage != StMerged || len(r.fk.closed) != 0 {
		t.Fatalf("closed %v, %+v", r.fk.closed, b)
	}
}

func TestTriageNamesTheDefaultBranch(t *testing.T) {
	for by, want := range map[string]string{"mallory": longLived, "boss": ""} {
		r := newRig(t, "auto-merge", triagedFor("main"))
		r.a.cfg.Intake.Triage = true
		is := &Issue{Number: 7, Title: "Fix it", Body: "This goes on `main`.", User: User{by}, AuthorAssociation: "NONE", UpdatedAt: "t1"}
		if by == "boss" {
			is.AuthorAssociation = "OWNER"
		}
		r.fk.issues[7] = is
		if err := r.a.store.setBaseBranch("o/r#7", longLived); err != nil {
			t.Fatal(err)
		}
		r.intake(t)
		if !hasLabel(is.Labels, "stage/010-actionable") {
			t.Errorf("%s: the default branch was refused: %v\n%s", by, is.Labels, comments(r, 7))
		}
		if got, err := r.a.store.BaseBranch("o/r#7"); err != nil || got != want {
			t.Errorf("%s: on record %q (%v), want %q", by, got, err, want)
		}
	}
}

func TestItemWithABaseBranchIsNotBundled(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.a.cfg.Governor.BundleMaxRepo = map[string]int{"o/r": 3}
	var cs []candidate
	for n := 7; n <= 8; n++ {
		is := &Issue{Number: n, Title: "fix(parser): drops the last line", Body: "In src/parser/read.go"}
		b, err := r.a.store.Ensure("o/r", n, is.Title, fmt.Sprint("u", n))
		if err != nil {
			t.Fatal(err)
		}
		cs = append(cs, candidate{bead: b, issue: is, role: "worker"})
	}
	if got := r.a.gov.pickBundle(cs[0], cs); len(got) != 1 {
		t.Fatalf("fixture: the two issues do not bundle: %v", got)
	}
	if err := r.a.store.setBaseBranch("o/r#8", longLived); err != nil {
		t.Fatal(err)
	}
	for i := range cs {
		if got := r.a.gov.pickBundle(cs[i], cs); len(got) != 0 {
			t.Errorf("#%d is bundled across base branches", cs[i].bead.Issue)
		}
	}
}

// A target branch keeps an issue from the worker only while no base branch
// makes that work possible.
func TestTargetBranchYieldsToABaseBranch(t *testing.T) {
	for name, tc := range map[string]struct {
		target, base, recorded, want string
	}{
		"no base branch":              {longLived, "", "", "NEEDS_DECISION"},
		"a base branch in the answer": {longLived, longLived, "", "ACTIONABLE"},
		"a base branch on record":     {longLived, "", longLived, "ACTIONABLE"},
		"another base on record":      {longLived, "", "release/1", "NEEDS_DECISION"},
		"the default as the base":     {longLived, "main", longLived, "NEEDS_DECISION"},
	} {
		t.Run(name, func(t *testing.T) {
			v := triageVerdict{Verdict: "ACTIONABLE", DoneWhen: "x", TargetBranch: tc.target, BaseBranch: tc.base}
			v.keepOffOtherBranch("main", tc.recorded)
			if v.Verdict != tc.want {
				t.Errorf("verdict %s, want %s", v.Verdict, tc.want)
			}
		})
	}
}
