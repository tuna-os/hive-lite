package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDeciderRulesInsteadOfParking(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "PROMPT_LOG="+log))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Do the thing", Body: "A or B", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	if b := r.bead(t, 7); b.Retries != 1 || !strings.Contains(b.LastError, "A or B?") {
		t.Fatalf("worker's reason not kept: %+v", b)
	}
	r.clearBackoff(t)
	r.tick(t)
	b := r.bead(t, 7)
	if b.Decisions != 1 || b.Direction == "" || b.Stage != StActionable {
		t.Fatalf("after ruling: %+v", b)
	}
	if c := comments(r, 7); !strings.Contains(c, "hive-lite ruled, on the maintainer's behalf: go ahead") || !strings.Contains(c, "Append one line") {
		t.Fatalf("ruling comment: %q", c)
	}
	r.tick(t)
	pr := r.fk.onlyPR()
	if pr == nil {
		t.Fatalf("no PR after the ruling: %+v", r.bead(t, 7))
	}
	p, _ := os.ReadFile(log)
	if !strings.Contains(string(p), "## Maintainer's ruling (binding") {
		t.Fatal("ruling missing from the worker prompt")
	}
	if hasLabel(r.fk.issues[7].Labels, r.a.cfg.Labels.NeedsHuman) {
		t.Fatal("parked for a human")
	}
}

func TestDeciderClosesResolvedIssue(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1",
		`DECISION_JSON={"decision":"CLOSE_ISSUE","close_reason":"completed","rationale":"Already on main.","evidence":[{"kind":"file","ref":"README.md:1","claim":"the readme the issue is about"}]}`))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Old", Body: "done already", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.clearBackoff(t)
	r.tick(t)
	if b := r.bead(t, 7); b.Stage != StClosed {
		t.Fatalf("stage %s", b.Stage)
	}
	if r.fk.closed[7] != "completed" {
		t.Fatalf("issue not closed as completed: %v", r.fk.closed)
	}
}

func TestDeciderPromptStatesWorkerLimits(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "PROMPT_LOG="+log))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.clearBackoff(t)
	r.tick(t)
	b, _ := os.ReadFile(log)
	for _, want := range []string{"NO forge access", "keep_issue_open", "Never DIRECT a rebase"} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("decider prompt lacks %q", want)
		}
	}
}

func TestStalledPRGoesToTheDecider(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", "PROMPT_LOG="+log))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "pending")
	r.tick(t)
	if b := r.bead(t, 7); b.Stage != StPROpen || b.Decisions != 0 {
		t.Fatalf("want a PR waiting on CI: %+v", b)
	}
	b := r.bead(t, 7)
	if _, err := r.a.store.db.Exec(`UPDATE beads SET stage_since = ? WHERE id = ?`, time.Now().Add(-7*time.Hour).Unix(), b.ID); err != nil {
		t.Fatal(err)
	}
	r.tick(t)
	p, _ := os.ReadFile(log)
	if b := r.bead(t, 7); b.Decisions != 1 || !strings.Contains(string(p), "stalled in 030-pr-open") {
		t.Fatalf("a stalled PR was not ruled on: %+v", b)
	}
}

func TestDeciderIsToldItsTimeLimit(t *testing.T) {
	if !strings.Contains(deciderRules, "Never build images or run whole test suites") || !strings.Contains(deciderRules, "time limit") {
		t.Fatal("the decider is not told to stay inside its time limit")
	}
}

func TestDeciderPromptRequiresProvenUpstreamBug(t *testing.T) {
	p := strings.Join(strings.Fields(deciderPrompt(&Config{}, deciderInput{Repo: "o/r", Issue: &Issue{}, Now: time.Now()})), " ")
	for _, want := range []string{
		"A bug report for another project goes to the owner only with the version tested, the steps, and the output or log that shows the fault",
		"A cause read from source is named as that, not as a reproduction",
		"When an agent can get what is missing, for example in a VM, rule DIRECT or RUN to get it",
		"When the fault does not reproduce, drop the step and say so in the rationale",
		"When only the owner's own hardware can show the fault, ESCALATE for that test, not for the post",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("the decider prompt lacks %q", want)
		}
	}
}

func TestDeciderPromptRequiresBuiltUpstreamPatch(t *testing.T) {
	p := strings.Join(strings.Fields(deciderPrompt(&Config{}, deciderInput{Repo: "o/r", Issue: &Issue{}, Now: time.Now()})), " ")
	for _, want := range []string{
		"A patch for another project goes to the owner only after an agent has applied it to the target branch and run the narrowest build or test that covers it, with the result in the text",
		"When it cannot be built here, the ESCALATE says so and why",
		`"kind": "issue" | "pull_request"`,
		`{"kind": "upstream_pr", "repo": "owner/name"`,
	} {
		if !strings.Contains(p, want) {
			t.Errorf("the decider prompt lacks %q", want)
		}
	}
}

func TestWaitUntilParksAndWakesWithNote(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	until := time.Now().UTC().Add(maxWait + 10*time.Minute).Truncate(time.Second).Format(time.RFC3339)
	note := "Run bench.yml to compare before/after metrics."
	wait := fmt.Sprintf(`{"decision":"WAIT_UNTIL","until":%q,"then":%q,"rationale":"Wait through the comparison window.","evidence":[{"kind":"file","ref":"README.md","claim":"the repository file"}]}`, until, note)
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "PROMPT_LOG="+log, "DECISION_JSON="+wait))
	r.a.cfg.Governor.Maintainer = "maintainer"
	r.a.cfg.Governor.QueueProject = "Queue"
	r.fk.issues[7] = &Issue{Number: 7, Title: "comparison window", Body: "x", Labels: []Label{{"hive/actionable"}}}

	r.tick(t)
	b := r.bead(t, 7)
	b.Decisions = r.a.cfg.Governor.MaxDecisions - 1
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.clearBackoff(t)
	r.tick(t)

	b = r.bead(t, 7)
	if b.Stage != StWaiting || b.Escalated || b.WaitUntil == 0 || b.WaitThen != note || b.Decisions != r.a.cfg.Governor.MaxDecisions-1 {
		t.Fatalf("unexpected bead after WAIT_UNTIL: %+v", b)
	}
	if hasLabel(r.fk.issues[7].Labels, r.a.cfg.Labels.NeedsHuman) {
		t.Fatalf("needs-human label added on WAIT_UNTIL: %v", r.fk.issues[7].Labels)
	}
	if r.a.gov.queued(b) || strings.Contains(strings.Join(r.fk.writes, "\n"), "/assignees") || strings.Contains(strings.Join(r.fk.writes, "\n"), "/graphql") {
		t.Fatalf("WAIT_UNTIL put item on maintainer's board: %v", r.fk.writes)
	}
	if !strings.Contains(comments(r, 7), "wait until") || !strings.Contains(comments(r, 7), note) {
		t.Fatalf("WAIT_UNTIL comment missing wait details:\n%s", comments(r, 7))
	}

	if _, err := r.a.store.db.Exec(`UPDATE beads SET stage_since = ? WHERE id = ?`, time.Now().Add(-7*24*time.Hour).Unix(), b.ID); err != nil {
		t.Fatal(err)
	}
	runsBefore, _ := r.a.store.Runs(50)
	r.clearBackoff(t)
	r.tick(t)
	runsAfter, _ := r.a.store.Runs(50)
	if len(runsAfter) != len(runsBefore) {
		t.Fatalf("dispatched before wait date: before=%d after=%d", len(runsBefore), len(runsAfter))
	}
	if b := r.bead(t, 7); b.Stage != StWaiting || b.Escalated {
		t.Fatalf("moved before wait date: %+v", b)
	}
	stages, done, _, err := r.a.store.Pipeline(time.Now(), time.Now().Add(-24*time.Hour), r.a.cfg.Forge.Repos)
	if err != nil {
		t.Fatal(err)
	}
	for _, sc := range stages {
		if sc.Stuck > 0 || sc.Moving > 0 {
			t.Fatalf("waiting bead counted in pipeline stage %+v", sc)
		}
	}
	if done[StWaiting] != 0 {
		t.Fatalf("waiting bead counted in done: %+v", done)
	}
	if d := (&Plumber{cfg: r.a.cfg}).Digest(time.Now().Add(-6 * time.Hour)); d != "" {
		t.Fatalf("waiting bead appeared in plumber digest:\n%s", d)
	}

	if _, err := r.a.store.db.Exec(`UPDATE beads SET wait_until = ? WHERE id = ?`, time.Now().Add(-time.Minute).Unix(), b.ID); err != nil {
		t.Fatal(err)
	}
	r.a.cfg.Agents["fake"].Env["DECISION_JSON"] = `{"decision":"CLOSE_ISSUE","close_reason":"completed","rationale":"Measurement verified.","evidence":[{"kind":"file","ref":"README.md","claim":"verified"}]}`
	r.tick(t)

	p, _ := os.ReadFile(log)
	parts := strings.Split(string(p), "=====")
	var last string
	for _, x := range parts {
		if strings.Contains(x, "You decide on behalf of the maintainer") {
			last = x
		}
	}
	if !strings.Contains(last, note) {
		t.Fatalf("decider prompt after wait did not carry note %q:\n%s", note, last)
	}
	if b := r.bead(t, 7); b.Stage != StClosed {
		t.Fatalf("decider did not rule after wait ended: %+v", b)
	}
}

func TestWaitUntilUsesPromptTimeAndGrace(t *testing.T) {
	promptNow := time.Date(2026, 12, 21, 11, 56, 33, 0, time.UTC)
	d := &Decision{
		Decision:     "WAIT_UNTIL",
		Until:        time.Date(2027, 1, 20, 12, 0, 0, 0, time.UTC).Format(time.RFC3339),
		Then:         "check metrics",
		waitDeadline: promptNow.Add(maxWait + waitGrace),
	}

	if _, why := checkWaitUntil(d, promptNow.Add(20*time.Minute)); why != "" {
		t.Fatalf("valid prompt-edge wait was refused after the agent run: %s", why)
	}
	d.Until = promptNow.Add(maxWait + 6*time.Hour).Format(time.RFC3339)
	if _, why := checkWaitUntil(d, promptNow.Add(20*time.Minute)); why != "" {
		t.Fatalf("wait within the documented grace was refused after the agent run: %s", why)
	}

	r := newRig(t, "auto-merge")
	prompt := deciderPrompt(r.a.cfg, deciderInput{Repo: "o/r", Issue: &Issue{Number: 1}, Now: promptNow})
	latest := promptNow.Add(maxWait + 12*time.Hour).Format(time.RFC3339)
	if !strings.Contains(prompt, "Latest accepted until (UTC): "+latest) {
		t.Fatalf("decider prompt did not state the latest accepted until %s:\n%s", latest, prompt)
	}

	far := promptNow.Add(31 * 24 * time.Hour).Format(time.RFC3339)
	d.Until = far
	if _, why := checkWaitUntil(d, promptNow.Add(20*time.Minute)); !strings.Contains(why, "more than 30 days ahead") {
		t.Fatalf("wait beyond the prompt deadline was accepted: %s", why)
	}
}

func TestWaitUntilRefusesInvalidOrOver30Days(t *testing.T) {
	now := time.Now().UTC()
	for _, tc := range []struct {
		name  string
		until string
		then  string
		ok    bool
	}{
		{"valid 14d", now.Add(14 * 24 * time.Hour).Format(time.RFC3339), "check metrics", true},
		{"valid 30d", now.Add(30 * 24 * time.Hour).Format(time.RFC3339), "check metrics", true},
		{"over 30d", now.Add(31 * 24 * time.Hour).Format(time.RFC3339), "check metrics", false},
		{"within rounding grace", now.Add(30*24*time.Hour + time.Minute).Format(time.RFC3339), "check metrics", true},
		{"beyond rounding grace", now.Add(30*24*time.Hour + 13*time.Hour).Format(time.RFC3339), "check metrics", false},
		{"in the past", now.Add(-time.Hour).Format(time.RFC3339), "check metrics", false},
		{"not rfc3339", "2027-01-15", "check metrics", false},
		{"empty until", "", "check metrics", false},
		{"empty then", now.Add(7 * 24 * time.Hour).Format(time.RFC3339), "   ", false},
	} {
		_, why := checkWaitUntil(&Decision{Decision: "WAIT_UNTIL", Until: tc.until, Then: tc.then}, now)
		if (why == "") != tc.ok {
			t.Errorf("%s: ok=%v want %v (%s)", tc.name, why == "", tc.ok, why)
		}
	}

	log := filepath.Join(t.TempDir(), "prompts")
	far := now.Add(31 * 24 * time.Hour).Format(time.RFC3339)
	badWait := fmt.Sprintf(`{"decision":"WAIT_UNTIL","until":%q,"then":"check metrics","rationale":"Wait 31 days.","evidence":[{"kind":"file","ref":"README.md","claim":"the repository file"}]}`, far)
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "PROMPT_LOG="+log, "DECISION_JSON="+badWait))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Wait 31 days", Body: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.clearBackoff(t)
	r.tick(t)

	b := r.bead(t, 7)
	if b.Stage == StWaiting || b.WaitUntil != 0 || !strings.Contains(b.LastError, "wait refused:") || !strings.Contains(b.LastError, "30 days") || b.Decisions != 0 {
		t.Fatalf("date >30 days out was not refused cleanly: %+v", b)
	}

	okDate := time.Now().UTC().Add(7 * 24 * time.Hour).Format(time.RFC3339)
	r.a.cfg.Agents["fake"].Env["DECISION_JSON"] = fmt.Sprintf(`{"decision":"WAIT_UNTIL","until":%q,"then":"check metrics","rationale":"Wait 7 days.","evidence":[{"kind":"file","ref":"README.md","claim":"the repository file"}]}`, okDate)
	r.clearBackoff(t)
	r.tick(t)
	p, _ := os.ReadFile(log)
	if !strings.Contains(string(p), "WAIT_UNTIL that hive-lite refused") {
		t.Fatalf("decider prompt did not explain refused WAIT_UNTIL:\n%s", string(p))
	}
	if b := r.bead(t, 7); b.Stage != StWaiting || b.Decisions != 0 {
		t.Fatalf("valid WAIT_UNTIL after refusal did not park without spending another ruling: %+v", b)
	}
}

func TestWaitUntilWithOpenPRAndMigration(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	until := time.Now().UTC().Add(7 * 24 * time.Hour).Truncate(time.Second).Format(time.RFC3339)
	note := "Check canary error rate and merge if clean."
	wait := fmt.Sprintf(`{"decision":"WAIT_UNTIL","until":%q,"then":%q,"rationale":"Soak PR for 7 days.","evidence":[{"kind":"file","ref":"README.md","claim":"the repository file"}]}`, until, note)
	r := withDecider(newRig(t, "auto-merge", "PROMPT_LOG="+log, "DECISION_JSON="+wait))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Canary PR", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "pending")
	r.tick(t)
	b := r.bead(t, 7)
	if b.Stage != StPROpen || b.PR == 0 {
		t.Fatalf("want open PR waiting on CI: %+v", b)
	}
	if _, err := r.a.store.db.Exec(`UPDATE beads SET stage_since = ? WHERE id = ?`, time.Now().Add(-7*time.Hour).Unix(), b.ID); err != nil {
		t.Fatal(err)
	}
	r.tick(t)
	if b = r.bead(t, 7); b.Stage != StWaiting || b.Escalated || b.Decisions != 0 {
		t.Fatalf("open PR not parked in waiting: %+v", b)
	}

	r.fk.syncHeads(t, r.remote, "success")
	if _, err := r.a.store.db.Exec(`UPDATE beads SET stage_since = ? WHERE id = ?`, time.Now().Add(-8*time.Hour).Unix(), b.ID); err != nil {
		t.Fatal(err)
	}
	runsBefore, _ := r.a.store.Runs(50)
	r.tick(t)
	runsAfter, _ := r.a.store.Runs(50)
	if len(runsAfter) != len(runsBefore) || r.fk.onlyPR().Merged {
		t.Fatalf("PR moved before wait date: runs %d->%d merged=%v", len(runsBefore), len(runsAfter), r.fk.onlyPR().Merged)
	}

	if _, err := r.a.store.db.Exec(`UPDATE beads SET wait_until = ? WHERE id = ?`, time.Now().Add(-time.Minute).Unix(), b.ID); err != nil {
		t.Fatal(err)
	}
	r.a.cfg.Agents["fake"].Env["DECISION_JSON"] = `{"decision":"MERGE","rationale":"7-day canary clean.","evidence":[{"kind":"file","ref":"README.md","claim":"verified"}]}`
	r.tick(t)
	if b = r.bead(t, 7); b.Stage != StMerged || !r.fk.onlyPR().Merged {
		t.Fatalf("PR did not merge after wait ended: %+v merged=%v", b, r.fk.onlyPR().Merged)
	}

	path := filepath.Join(t.TempDir(), "prev.db")
	prev := strings.ReplaceAll(schema, ", '046-waiting'", "")
	i := strings.Index(prev, "    runs_used INTEGER NOT NULL DEFAULT 0,")
	j := strings.Index(prev[i:], "\n);")
	prev = prev[:i] + "    runs_used INTEGER NOT NULL DEFAULT 0" + prev[i+j:]
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(prev); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO beads (id, external_ref, title, stage, retries, updated_at, repo, issue, runs_used) VALUES ('o/r#1','u','t','045-needs-human',1,1,'o/r',1,2)`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	st, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	mb, err := st.Bead("o/r#1")
	if err != nil || mb == nil || mb.RunsUsed != 2 || mb.RunsTotal != 2 {
		t.Fatalf("migrated bead: %+v %v", mb, err)
	}
	mb.Stage, mb.WaitUntil, mb.WaitThen = StWaiting, time.Now().Add(time.Hour).Unix(), "check later"
	if err := st.Save(mb); err != nil {
		t.Fatalf("save migrated waiting bead: %v", err)
	}
}

func TestDeciderDiffsAgainstThePRsBase(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", "PROMPT_LOG="+log))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	pr := r.fk.onlyPR()
	dir := filepath.Join(t.TempDir(), "other")
	sh(t, filepath.Dir(dir), "git", "clone", "-q", "-b", pr.Head.Ref, r.remote, dir)
	sh(t, dir, "git", "push", "-q", "origin", "HEAD:refs/heads/v4")
	if err := os.WriteFile(filepath.Join(dir, "own.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sh(t, dir, "git", "add", ".")
	sh(t, dir, "git", "-c", "user.name=h", "-c", "user.email=h@h", "commit", "-qm", "the-prs-own-commit")
	sh(t, dir, "git", "push", "-q", "origin", "HEAD:refs/heads/"+pr.Head.Ref)
	pr.Base.Ref = "v4"
	if _, err := r.a.roles.Decide(context.Background(), r.bead(t, 7), r.fk.issues[7], &pr.PRState); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(log)
	var dec string
	for _, p := range strings.Split(string(b), "=====") {
		if strings.Contains(p, "You decide on behalf of the maintainer") {
			dec = p
		}
	}
	if !strings.Contains(dec, "the-prs-own-commit") || !strings.Contains(dec, "own.txt") || !strings.Contains(dec, "## Diff (v4...HEAD)") {
		t.Fatalf("decider prompt lacks the PR's own change against its base:\n%s", dec)
	}
	commits := dec[strings.Index(dec, "## Commits"):strings.Index(dec, "## Diff")]
	if n := strings.Count(commits, "\n") - 4; n != 1 {
		t.Fatalf("commit list covers %d commits, want only the PR's own:\n%s", n, commits)
	}
}

func deciderReviewSection(t *testing.T, reviewSHA func(head string) string) (section, head string) {
	t.Helper()
	log := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", "PROMPT_LOG="+log))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	pr, b := r.fk.onlyPR(), r.bead(t, 7)
	if b.HeadSHA == "" {
		t.Fatalf("no head recorded for the PR: %+v", b)
	}
	pr.Head.SHA = b.HeadSHA
	b.Verdict, b.VerdictBody, b.ReviewSHA = "REQUEST_CHANGES", "add the missing filter", reviewSHA(pr.Head.SHA)
	if _, err := r.a.roles.Decide(context.Background(), b, r.fk.issues[7], &pr.PRState); err != nil {
		t.Fatal(err)
	}
	prompts, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range strings.Split(string(prompts), "=====") {
		if !strings.Contains(p, "You decide on behalf of the maintainer") {
			continue
		}
		from, to := strings.LastIndex(p, "\nLast review"), strings.LastIndex(p, "\n## Commits")
		if from < 0 || to < from {
			t.Fatalf("no review section in the decider prompt:\n%s", p)
		}
		section = p[from:to]
	}
	if !strings.Contains(section, "<untrusted>\nadd the missing filter\n</untrusted>") {
		t.Fatalf("the decider was not shown the review: %q", section)
	}
	return section, pr.Head.SHA
}

func TestDeciderIsToldTheReviewIsOfAnOlderHead(t *testing.T) {
	const old = "0123456789abcdef0123456789abcdef01234567"
	got, head := deciderReviewSection(t, func(string) string { return old })
	for _, want := range []string{"Last review, of " + short(old) + ",", "not of the current head " + short(head), "may already address it", "before you DIRECT"} {
		if !strings.Contains(got, want) {
			t.Errorf("stale review section lacks %q:\n%s", want, got)
		}
	}
}

func TestDeciderIsToldTheReviewIsOfTheCurrentHead(t *testing.T) {
	got, head := deciderReviewSection(t, func(head string) string { return head })
	if want := "Last review, of the current head " + short(head) + ":\n"; !strings.Contains(got, want) {
		t.Errorf("review section lacks %q:\n%s", want, got)
	}
	if strings.Contains(got, "may already address it") {
		t.Errorf("a review of the current head is called stale:\n%s", got)
	}
}

func TestDeciderIsToldTheReviewedCommitIsUnknown(t *testing.T) {
	got, head := deciderReviewSection(t, func(string) string { return "" })
	for _, want := range []string{"Last review, of an unrecorded commit", "current head " + short(head), "may already address it"} {
		if !strings.Contains(got, want) {
			t.Errorf("unattributed review section lacks %q:\n%s", want, got)
		}
	}
}
