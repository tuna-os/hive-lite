package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/hive/crux/sandbox"
)

const reviewChecklist = `# Security review gate

- [ ] Input injection needs a paired peer
- [x] Secrets never reach the log
- [ ] Maintainer approval

Findings of 7.0 or more block the release.
`

const goodReview = `{"summary":"One hole.","approval":"approved","checklist":[
 {"id":"C1","item":"Input injection needs a paired peer","result":"fail","notes":"see finding"},
 {"id":"C2","item":"reworded by the agent","result":"pass","notes":"src/log.rs redacts"}],
 "findings":[{"title":"Unpaired peer can inject input","cvss_vector":"CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H",
  "enforcement_point":"pairing check","location":"src/input.rs:12","target_milestone":"v0.1","description":"No check before inject()."}]}`

// reviewRig is a rig with a gate checklist on main and one process agent
// per "name:family", each running script (which may use $PROMPT_LOG).
func reviewRig(t *testing.T, script string, agents ...string) (r *rig, sha, promptLog string) {
	t.Helper()
	r = newRig(t, "auto-merge")
	sha = r.pushToMain(t, "gate.md", reviewChecklist)
	dir := t.TempDir()
	promptLog = filepath.Join(dir, "prompts")
	bin := filepath.Join(dir, "reviewer.sh")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\ncat >> \"$PROMPT_LOG\"\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	r.a.cfg.Agents["fake"].Family = "claude"
	for _, nf := range agents {
		name, fam, _ := strings.Cut(nf, ":")
		r.a.cfg.Agents[name] = &Agent{Name: name, Family: fam, Backend: "process", Cmd: []string{bin},
			Env: map[string]string{"PROMPT_LOG": promptLog, "REVIEW_JSON": goodReview, "AGENT": name, "X_MODEL": name + "-model"}}
	}
	return r, sha, promptLog
}

const answerReview = `printf '%s' "$REVIEW_JSON"` + "\n"

func reviewReq(sha string, exclude ...string) CommitReviewRequest {
	return CommitReviewRequest{Repo: "o/r", SHA: sha, Checklist: "gate.md", Exclude: exclude}
}

func TestCommitReviewByAnIndependentFamily(t *testing.T) {
	r, sha, prompts := reviewRig(t, `git rev-parse HEAD >> "$PROMPT_LOG"`+"\n"+answerReview, "agy:gemini", "luna:openai")
	r.pushToMain(t, "later.txt", "after the gate commit") // the branch moves on; the review does not
	rep, err := r.a.roles.ReviewCommit(context.Background(), reviewReq(sha, "Claude", "google"))
	if err != nil {
		t.Fatal(err)
	}
	if rep.Agent != "luna" || rep.Family != "openai" || rep.Model != "luna-model" || rep.Commit != sha || rep.RunID == "" {
		t.Errorf("who reviewed what: %+v", rep)
	}
	if fmt.Sprint(rep.ExcludedFamilies) != "[claude gemini]" {
		t.Errorf("excluded = %v", rep.ExcludedFamilies)
	}
	if len(rep.Findings) != 1 {
		t.Fatalf("findings: %+v", rep.Findings)
	}
	f := rep.Findings[0]
	if f.Severity != "critical" || f.CVSS.Score != 9.8 || f.CVSS.Vector != "CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H" ||
		f.EnforcementPoint != "pairing check" || f.Location != "src/input.rs:12" || f.TargetMilestone != "v0.1" || f.Title == "" {
		t.Errorf("finding: %+v", f)
	}
	// every item of the file has a result, in the file's words, even one the agent left out
	want := []ChecklistResult{
		{ID: "C1", Item: "Input injection needs a paired peer", Result: "fail", Notes: "see finding"},
		{ID: "C2", Item: "Secrets never reach the log", Result: "pass", Notes: "src/log.rs redacts"},
		{ID: "C3", Item: "Maintainer approval", Result: "not_checked", Notes: "the reviewer gave no result for this item"},
	}
	if fmt.Sprint(rep.Checklist) != fmt.Sprint(want) {
		t.Errorf("checklist:\n got %v\nwant %v", rep.Checklist, want)
	}
	if rep.Approval != approvalPending {
		t.Errorf("approval = %q: only the maintainer approves", rep.Approval)
	}
	b, _ := os.ReadFile(prompts)
	for _, s := range []string{sha, "C1: Input injection needs a paired peer", "Findings of 7.0 or more block"} {
		if !strings.Contains(string(b), s) {
			t.Errorf("the reviewer did not see %q", s)
		}
	}
	// kept for a later step, readable by the daemon's user only
	fi, err := os.Stat(filepath.Join(r.a.cfg.DataDir, "reviews", rep.RunID+".json"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("saved report: %v %v", fi, err)
	}
	if runs, _ := r.a.store.Runs(5); len(runs) != 1 || runs[0].Agent != "luna" || runs[0].Status != "succeeded" {
		t.Errorf("ledger: %+v", runs)
	}
	if len(r.fk.writes) != 0 {
		t.Errorf("a review-only run wrote to the forge: %v", r.fk.writes)
	}
	if left, _ := os.ReadDir(filepath.Join(r.a.cfg.DataDir, "work")); len(left) != 0 {
		t.Errorf("the checkout was left behind: %v", left)
	}
}

func TestCommitReviewWithoutAnIndependentAgent(t *testing.T) {
	r, sha, prompts := reviewRig(t, answerReview, "agy:gemini", "mystery:", "nomodel:meta", "twomodels:meta", "nokey:openai", "resting:amazon")
	delete(r.a.cfg.Agents["nomodel"].Env, "X_MODEL")
	r.a.cfg.Agents["twomodels"].Env["Y_MODEL"] = "other"
	r.a.cfg.Agents["nokey"].HomeFiles = []string{"/nonexistent/login:.login"}
	r.a.roles.cool = map[string]time.Time{"resting": time.Now().Add(time.Hour)}
	_, err := r.a.roles.ReviewCommit(context.Background(), reviewReq(sha, "claude", "gemini"))
	if err == nil {
		t.Fatal("a review ran without an independent agent")
	}
	for _, s := range []string{"outside the excluded families (claude, gemini)", "fake: family claude is excluded", "agy: family gemini is excluded",
		"mystery: its model family is unknown: set agents.mystery.family", "nomodel: its model is unknown: set agents.nomodel.env.HIVE_LITE_MODEL",
		"twomodels: its model is unknown (its settings name twomodels-model, other): set agents.twomodels.env.HIVE_LITE_MODEL",
		"nokey (openai): not set up: /nonexistent/login is missing", "resting (amazon): resting until"} {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("the error does not say %q:\n%v", s, err)
		}
	}
	if _, err := os.Stat(prompts); err == nil {
		t.Error("an agent ran")
	}
}

// The family an operator wrote, or the one an agent's name suggests, does not
// count against a model setting that says otherwise: such an agent could be
// the author's own family.
func TestCommitReviewRefusesAContradictedFamily(t *testing.T) {
	script := []string{"sh", "-c", "cat >/dev/null; " + answerReview}
	for name, c := range map[string]struct {
		a    Agent
		want string
	}{
		"guessed from the name":   {Agent{Name: "codex-lane", Env: map[string]string{"COPILOT_MODEL": "claude-sonnet-5.5"}}, "families claude and openai"},
		"explicit, model moved":   {Agent{Name: "lane", Family: "openai", Env: map[string]string{"COPILOT_MODEL": "claude-sonnet-5.5"}}, "families claude and openai"},
		"model alias":             {Agent{Name: "lane", Family: "openai", Env: map[string]string{"KIRO_MODEL": "Opus"}}, "families claude and openai"},
		"a second, smaller model": {Agent{Name: "lane", Family: "openai", Env: map[string]string{"HIVE_LITE_MODEL": "gpt-6", "FAST_MODEL": "haiku"}}, "families claude and openai"},
		"model setting":           {Agent{Name: "lane", Family: "openai", Model: "claude-opus-5-5"}, "families claude and openai"},
		"model in a shell string": {Agent{Name: "lane", Family: "gemini", Env: map[string]string{"HIVE_LITE_MODEL": "x"},
			Cmd: []string{"sh", "-c", "agy --model 'claude-sonnet-5-5'"}}, "families claude and gemini"},
		"provider in the command": {Agent{Name: "lane", Family: "gemini", Env: map[string]string{"HIVE_LITE_MODEL": "x"},
			Cmd: []string{"jcode-run", "--provider", "claude"}}, "families claude and gemini"},
		"not the excluded family":       {Agent{Name: "lane", Family: "openai", Env: map[string]string{"COPILOT_MODEL": "gemini-4"}}, "families gemini and openai"},
		"unset family, model excluded":  {Agent{Name: "lane", Env: map[string]string{"COPILOT_MODEL": "claude-sonnet-5.5"}}, "lane: family claude is excluded"},
		"family by another name":        {Agent{Name: "lane", Family: "claude-code", Env: map[string]string{"X_MODEL": "x"}}, "lane: family claude is excluded"},
		"only the name suggests openai": {Agent{Name: "codex-lane", Env: map[string]string{"COPILOT_MODEL": "auto"}}, "codex-lane: its model family is unknown"},
	} {
		r, sha, _ := reviewRig(t, answerReview)
		a := c.a
		a.Backend = "process"
		env := map[string]string{"REVIEW_JSON": goodReview}
		for k, v := range a.Env {
			env[k] = v
		}
		a.Env = env
		if a.Cmd == nil {
			a.Cmd = script
		}
		r.a.cfg.Agents[a.Name] = &a
		rep, err := r.a.roles.ReviewCommit(context.Background(), reviewReq(sha, "claude"))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %+v %v, want %q", name, rep, err, c.want)
		}
	}
}

// The agents the shipped configs and docs describe still have one family.
func TestReviewerFamilies(t *testing.T) {
	for want, agents := range map[string][]Agent{
		"[claude]": {
			{Name: "claude", Backend: "claude", Model: "claude-sonnet-5-5", Provider: "anthropic"},
			{Name: "kiro-seat-1", Family: "claude", Env: map[string]string{"KIRO_MODEL": "claude-sonnet-5.5"}},
			{Name: "agy", Cmd: []string{"sh", "-c", "agy --model claude-sonnet-5-5-medium"}},
			{Name: "bedrock", Family: "claude", Cmd: []string{"x", "--provider", "amazon-bedrock", "--model=claude-opus-5-5"}},
		},
		"[openai]": {
			{Name: "copilot-luna", Family: "openai", Env: map[string]string{"COPILOT_MODEL": "gpt-6-luna"}},
			{Name: "lane", Env: map[string]string{"COPILOT_MODEL": "o4-mini"}},
			{Name: "lane", Family: "openai", Env: map[string]string{"COPILOT_MODEL": "auto"}},
		},
		"[gemini]": {{Name: "jcode-gemini", Family: "gemini", Cmd: []string{"jcode-run", "--provider", "gemini"}}},
		"[meta]":   {{Name: "muse-spark", Provider: "meta", Cmd: []string{"muse", "--model", "muse-spark"}}},
		"[qwen]":   {{Name: "local", Family: "qwen", Env: map[string]string{"X_MODEL": "ollama/qwen4"}}},
		"[]":       {{Name: "opencode", Cmd: []string{"opencode", "-m", "opencode/big-pickle"}}},
	} {
		for _, a := range agents {
			if got := fmt.Sprint(reviewerFamilies(&a)); got != want {
				t.Errorf("%+v: %s, want %s", a, got, want)
			}
		}
	}
}

func TestCommitReviewRequestIsChecked(t *testing.T) {
	r, sha, prompts := reviewRig(t, answerReview, "luna:openai")
	unclosed := r.pushToMain(t, "open.md", "- [ ] one\n```\n- [ ] two\n")
	for name, c := range map[string]struct {
		edit func(*CommitReviewRequest)
		want string
	}{
		"short sha":         {func(q *CommitReviewRequest) { q.SHA = sha[:12] }, "full 40-character commit SHA"},
		"branch":            {func(q *CommitReviewRequest) { q.SHA = "main" }, "full 40-character commit SHA"},
		"absent commit":     {func(q *CommitReviewRequest) { q.SHA = strings.Repeat("a", 40) }, "is not in o/r"},
		"unmanaged repo":    {func(q *CommitReviewRequest) { q.Repo = "x/y" }, "not a repository hive-lite manages"},
		"nothing excluded":  {func(q *CommitReviewRequest) { q.Exclude = nil }, "at least one model family"},
		"misspelt family":   {func(q *CommitReviewRequest) { q.Exclude = []string{"cluade"} }, `"cluade"`},
		"absent checklist":  {func(q *CommitReviewRequest) { q.Checklist = "nope.md" }, "checklist nope.md"},
		"unclosed block":    {func(q *CommitReviewRequest) { q.SHA, q.Checklist = unclosed, "open.md" }, "checklist open.md: the code block or comment that starts on line 2"},
		"checklist outside": {func(q *CommitReviewRequest) { q.Checklist = "../../../hive.db" }, "checklist"},
	} {
		q := reviewReq(sha, "claude")
		c.edit(&q)
		if _, err := r.a.roles.ReviewCommit(context.Background(), q); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
	if _, err := os.Stat(prompts); err == nil {
		t.Error("an agent ran on a bad request")
	}
}

// A commit no branch holds any more (a rewritten or deleted branch) is
// fetched by its SHA.
func TestCommitReviewOfACommitOffEveryBranch(t *testing.T) {
	r, sha, _ := reviewRig(t, answerReview, "luna:openai")
	sh(t, r.remote, "git", "update-ref", "refs/heads/main", sha+"~1")
	rep, err := r.a.roles.ReviewCommit(context.Background(), reviewReq(sha, "claude"))
	if err != nil || rep.Commit != sha {
		t.Fatalf("%+v %v", rep, err)
	}
}

func TestCommitReviewCheckoutIsReadOnly(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file modes")
	}
	r, sha, prompts := reviewRig(t, `for f in README.md new.txt .hive/new.txt; do (echo x >> $f) 2>/dev/null && echo "WROTE $f" >> "$PROMPT_LOG"; done
rm -f gate.md 2>/dev/null && echo "WROTE gate.md" >> "$PROMPT_LOG"
`+answerReview, "luna:openai")
	if _, err := r.a.roles.ReviewCommit(context.Background(), reviewReq(sha, "claude")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(prompts); strings.Contains(string(b), "WROTE") {
		t.Errorf("the reviewer changed its checkout:\n%s", tail(string(b), 200))
	}
}

// An agent that gets round the read-only modes (engine local shares the
// daemon's user) did not review the commit: its answer does not count, and no
// other agent reviews the changed tree.
func TestCommitReviewOfAChangedTreeIsRefused(t *testing.T) {
	for name, change := range map[string]string{
		"edit": "chmod u+w README.md; echo x >> README.md\n",
		"new":  "chmod u+w .; echo x > new.txt\n",
		"mode": "chmod u+w README.md\n",
		"link": "chmod u+w . README.md; mv README.md .crux/x; ln -s .crux/x README.md\n",
		// the agent can write the index and the config git status trusts
		"assume unchanged":           "git update-index --assume-unchanged README.md; chmod u+w README.md; echo x >> README.md\n",
		"skip worktree":              "git update-index --skip-worktree README.md; chmod u+w README.md; echo x >> README.md\n",
		"hidden, and the run failed": "git update-index --assume-unchanged README.md; chmod u+w README.md; echo x >> README.md; exit 3\n",
		"commit":                     "git -c user.name=x -c user.email=x@x commit -q --allow-empty -m x\n",
	} {
		r, sha, _ := reviewRig(t, change+answerReview, "luna:openai", "muse:meta")
		_, err := r.a.roles.ReviewCommit(context.Background(), reviewReq(sha, "claude"))
		if err == nil || !strings.Contains(err.Error(), "changed the checkout") {
			t.Errorf("%s: %v", name, err)
		}
		if runs, _ := r.a.store.Runs(5); len(runs) != 1 {
			t.Errorf("%s: %d runs, want 1", name, len(runs))
		}
	}
}

func TestCommitReviewTriesTheNextIndependentAgent(t *testing.T) {
	r, sha, _ := reviewRig(t, `[ "$AGENT" = luna ] && { echo '{"summary":"SECRET-HOLE in src/x.rs"}'; exit 3; }`+"\n"+answerReview, "luna:openai", "muse:meta")
	r.a.cfg.Roles.Reviewer = []string{"luna", "muse"}
	rep, err := r.a.roles.ReviewCommit(context.Background(), reviewReq(sha, "claude"))
	if err != nil || rep.Agent != "muse" || rep.Family != "meta" {
		t.Fatalf("%+v %v", rep, err)
	}
	// the ledger's detail reaches the status page and the plumber, so a
	// failed security review leaves none of its output there
	runs, _ := r.a.store.Runs(5)
	for _, run := range runs {
		if strings.Contains(run.Detail, "SECRET-HOLE") {
			t.Errorf("findings in the ledger: %s", run.Detail)
		}
	}
}

// A fallback agent waits for the others, but a failed run of theirs does not
// end the review while it qualifies.
func TestCommitReviewTriesFallbackAgentsLast(t *testing.T) {
	r, sha, _ := reviewRig(t, `[ "$AGENT" = muse ] && exit 3`+"\n"+answerReview, "luna:openai", "muse:meta")
	r.a.cfg.Agents["luna"].Fallback = true
	rep, err := r.a.roles.ReviewCommit(context.Background(), reviewReq(sha, "claude"))
	if err != nil || rep.Agent != "luna" {
		t.Fatalf("%+v %v", rep, err)
	}
	if runs, _ := r.a.store.Runs(5); len(runs) != 2 || runs[0].Agent == runs[1].Agent {
		t.Errorf("runs: %+v, want muse, then luna", runs)
	}
}

func TestChecklistItems(t *testing.T) {
	for name, c := range map[string]struct {
		md   string
		want []string
	}{
		"wrapped":             {"- [ ] first half\n      second half\n- [x] next\n", []string{"first half second half", "next"}},
		"wrapped, unindented": {"- [ ] first half\nsecond half\n\nNot an item.\n", []string{"first half second half"}},
		"wrapped, CRLF":       {"1. [ ] first half\r\n   second half\r\n2. [ ] next\r\n", []string{"first half second half", "next"}},
		"text under it":       {"- [ ] Every input is checked:\n  - RPC\n  - files\n\n  Also the clipboard.\n\nNot an item.\n", []string{"Every input is checked: - RPC - files Also the clipboard."}},
		"nested boxes":        {"- [ ] outer\n\t- [ ] inner\n\t  wrapped\n\n  outer again\n", []string{"outer outer again", "inner wrapped"}},
		"what ends an item":   {"- [ ] one\n## Heading\n- [ ] two\n- a plain bullet\n  of its own\n- [ ] three\n---\n", []string{"one", "two", "three"}},
		"code block":          {"- [ ] one\n\n```md\n- [ ] sample\n```\n~~~~\n~~~\n- [ ] sample\n~~~~\n- [ ] two\n", []string{"one", "two"}},
		"code in an item":     {"- [ ] run this:\n  ```\n  - [ ] sample\n  ```\n  and read the log\n- ```\n  - [ ] sample\n  ```\n- [ ] two\n", []string{"run this: and read the log", "two"}},
		"code span":           {"- [ ] one\n```not a block```\n- [ ] two\n", []string{"one ```not a block```", "two"}},
		"comment":             {"<!-- copy this:\n- [ ] sample\n-->\n- [ ] one\n<!-- short -->\n- [ ] two\n", []string{"one", "two"}},
		"no boxes":            {"- plain\n", nil},
	} {
		items, err := checklistItems(c.md)
		var got []string
		for i, it := range items {
			got = append(got, it.Item)
			if it.ID != fmt.Sprintf("C%d", i+1) {
				t.Errorf("%s: item %d has id %s", name, i+1, it.ID)
			}
		}
		if err != nil || fmt.Sprintf("%q", got) != fmt.Sprintf("%q", c.want) {
			t.Errorf("%s: %q %v, want %q", name, got, err, c.want)
		}
	}
	if _, err := checklistItems("- [ ] one\n\n<!-- later\n- [ ] two\n"); err == nil || !strings.Contains(err.Error(), "line 3") {
		t.Errorf("an unclosed comment: %v", err)
	}
}

func TestParseCommitReview(t *testing.T) {
	items, err := checklistItems(reviewChecklist)
	if err != nil || len(items) != 3 {
		t.Fatalf("items: %+v %v", items, err)
	}
	edit := func(old, new string) string { return strings.Replace(goodReview, old, new, 1) }
	for name, c := range map[string]struct{ answer, want string }{
		"unknown item":  {edit(`"id":"C2"`, `"id":"C9"`), "C9"},
		"item twice":    {edit(`"id":"C2"`, `"id":"C1"`), "C1"},
		"cvss 3.0":      {edit("CVSS:3.1", "CVSS:3.0"), "CVSS v3.1"},
		"partial cvss":  {edit("/A:H", ""), "CVSS v3.1"},
		"not an object": {`[]`, "cannot unmarshal"},
	} {
		if _, err := parseCommitReview(json.RawMessage(c.answer), items); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// a checklist without task boxes: the reviewer's own numbering stands
	rep, err := parseCommitReview(json.RawMessage(goodReview), nil)
	if err != nil || len(rep.Checklist) != 2 || rep.Checklist[1].Item != "reworded by the agent" {
		t.Errorf("%+v %v", rep, err)
	}
	// a score or severity the agent adds beside the vector, of whatever type,
	// neither counts nor costs the review
	for _, extra := range []string{`"cvss":9.8`, `"cvss":{"score":1,"vector":"x"}`, `"cvss":"9.8"`, `"severity":1`, `"severity":"low"`} {
		rep, err = parseCommitReview(json.RawMessage(edit(`"title"`, extra+`,"title"`)), items)
		if err != nil || rep.Findings[0].Severity != "critical" || rep.Findings[0].CVSS.Score != 9.8 || !strings.HasPrefix(rep.Findings[0].CVSS.Vector, "CVSS:3.1/") {
			t.Errorf("%s: %+v %v", extra, rep, err)
		}
	}
	// no findings is a result, and serialises as a list
	rep, err = parseCommitReview(json.RawMessage(`{"summary":"clean","checklist":[{"id":"C1","item":"x","result":"pass","notes":"y"}],"findings":[]}`), items)
	if b, _ := json.Marshal(rep); err != nil || !strings.Contains(string(b), `"findings":[]`) {
		t.Errorf("%s %v", b, err)
	}
}

// Scores from the CVSS v3.1 specification's formulas (FIRST's calculator).
func TestCVSS31(t *testing.T) {
	for v, want := range map[string]struct {
		score float64
		sev   string
	}{
		"AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H": {9.8, "critical"},
		"AV:N/AC:L/PR:N/UI:N/S:C/C:H/I:H/A:H": {10, "critical"},
		"AV:N/AC:L/PR:H/UI:N/S:C/C:H/I:H/A:H": {9.1, "critical"},
		"AV:N/AC:H/PR:N/UI:N/S:U/C:H/I:H/A:H": {8.1, "high"},
		"AV:L/AC:L/PR:L/UI:N/S:U/C:H/I:H/A:H": {7.8, "high"},
		"AV:N/AC:L/PR:N/UI:R/S:C/C:L/I:L/A:N": {6.1, "medium"},
		"AV:N/AC:L/PR:L/UI:N/S:C/C:L/I:L/A:N": {6.4, "medium"},
		"AV:P/AC:L/PR:N/UI:N/S:U/C:H/I:N/A:N": {4.6, "medium"},
		"AV:N/AC:H/PR:N/UI:R/S:U/C:L/I:N/A:N": {3.1, "low"},
		"AV:N/AC:L/PR:N/UI:N/S:U/C:N/I:N/A:N": {0, "none"},
	} {
		score, err := cvss31("CVSS:3.1/" + v)
		if err != nil || score != want.score || cvssSeverity(score) != want.sev {
			t.Errorf("%s: %v %s %v, want %v %s", v, score, cvssSeverity(score), err, want.score, want.sev)
		}
	}
}

// In a container the checkout is a read-only mount, whatever the file modes
// say; only .crux, where the prompt and answer files go, is writable.
func TestReadOnlySessionMounts(t *testing.T) {
	bin, data := t.TempDir(), t.TempDir()
	args := filepath.Join(bin, "args")
	if err := os.WriteFile(filepath.Join(bin, "podman"), []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" >> "+args+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	var c Config
	c.DataDir = data
	c.Sandbox.Engine, c.Sandbox.Image, c.Sandbox.Kube.Claim = "podman", "runner:x", "data"
	ws := filepath.Join(data, "work", "x")
	l := &watchLauncher{s: &Sandbox{cfg: &c}, readOnly: true}
	spec := sandbox.LaunchSpec{Name: "s", Image: "runner:x", Workspace: ws, Command: []string{"true"}}
	if _, err := l.Run(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(args)
	got := string(b)
	for _, s := range []string{ws + ":/workspace:ro,Z\n", ws + "/.crux:/workspace/.crux:Z\n", "--workdir\n/workspace\n"} {
		if !strings.Contains(got, s) {
			t.Errorf("podman is not given %q:\n%s", s, got)
		}
	}
	if strings.Contains(got, ws+":/workspace:Z") {
		t.Errorf("the checkout is writable:\n%s", got)
	}

	c.Sandbox.Engine = "kube"
	lr, err := l.kubeLauncher(spec)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, v := range lr.Options.ExtraVolumes {
		found = found || v.MountPath == "/workspace" && v.ReadOnly && v.SubPath == "work/x" && v.Claim == "data"
	}
	if !found {
		t.Errorf("no read-only checkout in %+v", lr.Options.ExtraVolumes)
	}
}

// A commit whose .crux is a symlink must not get the link's target mounted
// writable into the sandbox.
func TestReadOnlySessionRefusesLinkedCrux(t *testing.T) {
	r, _, prompts := reviewRig(t, answerReview, "luna:openai")
	target := t.TempDir()
	seed := filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(r.remote))), "seed")
	sh(t, seed, "git", "pull", "-q", r.remote, "main")
	if err := os.Symlink(target, filepath.Join(seed, ".crux")); err != nil {
		t.Fatal(err)
	}
	sh(t, seed, "git", "add", "-f", ".crux")
	sh(t, seed, "git", "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "link")
	sh(t, seed, "git", "push", "-q", r.remote, "HEAD:main")
	sha := strings.TrimSpace(sh(t, seed, "git", "rev-parse", "HEAD"))
	if _, err := r.a.roles.ReviewCommit(context.Background(), reviewReq(sha, "claude")); err == nil || !strings.Contains(err.Error(), ".crux") {
		t.Errorf("%v", err)
	}
	if left, _ := os.ReadDir(target); len(left) != 0 {
		t.Errorf("written through the link: %v", left)
	}
	if _, err := os.Stat(prompts); err == nil {
		t.Error("the agent ran")
	}
}

// `hive-lite review` runs beside the daemon: the daemon holds the proxy's
// port, and the command still serves its own run's model traffic.
func TestCmdReviewBesideTheDaemon(t *testing.T) {
	r, sha, prompts := reviewRig(t, `curl -sS -H "Authorization: Bearer $(cat "$HIVE_LITE_HOME/hive-lite-token")" "$HIVE_LITE_BASE_URL/v1/models" >> "$PROMPT_LOG"`+"\n"+answerReview, "luna:openai")
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		fmt.Fprintf(w, "MODELS key=%s", q.Header.Get("X-Api-Key"))
	}))
	defer up.Close()
	daemon, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer daemon.Close()
	t.Setenv("REVIEW_KEY", "real-key")
	path := reviewConfig(t, r, prompts, filepath.Join(t.TempDir(), "data"), up.URL, daemon.Addr().String())
	var out bytes.Buffer
	if err := cmdReview(path, reviewReq(sha, "claude", "gemini"), &out); err != nil {
		t.Fatal(err)
	}
	var rep CommitReview
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil || rep.Family != "openai" || rep.Model != "gpt-x" || len(rep.Findings) != 1 {
		t.Errorf("%v\n%s", err, out.String())
	}
	if b, _ := os.ReadFile(prompts); !strings.Contains(string(b), "MODELS key=real-key") {
		t.Errorf("the run's model traffic did not get through:\n%s", tail(string(b), 300))
	}
}

// A finished review whose copy cannot be saved is still printed, and the
// command still fails.
func TestCmdReviewPrintsAReportItCannotSave(t *testing.T) {
	r, sha, prompts := reviewRig(t, answerReview, "luna:openai")
	t.Setenv("REVIEW_KEY", "real-key")
	data := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(data, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(data, "reviews"), nil, 0o600); err != nil { // a file where the directory goes
		t.Fatal(err)
	}
	var out bytes.Buffer
	err := cmdReview(reviewConfig(t, r, prompts, data, "http://127.0.0.1:1", "127.0.0.1:0"), reviewReq(sha, "claude"), &out)
	if err == nil || !strings.Contains(err.Error(), "its copy was not saved") {
		t.Errorf("error: %v", err)
	}
	var rep CommitReview
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil || rep.Commit != sha || len(rep.Findings) != 1 {
		t.Errorf("%v\n%s", err, out.String())
	}
}

// reviewConfig writes a config for cmdReview: r's forge, a claude agent, and
// r's agent luna behind the provider at upstream.
func reviewConfig(t *testing.T, r *rig, prompts, data, upstream, listen string) string {
	t.Helper()
	cfg := fmt.Sprintf(`
data_dir = %q
[forge]
repos = ["o/r"]
base_url = %q
git_url = %q
token_env = "FAKE_TOKEN"
[roles]
worker = ["fake"]
[agents.fake]
cmd = ["true"]
family = "claude"
[agents.luna]
cmd = %s
family = "openai"
provider = "up"
env = { X_MODEL = "gpt-x", PROMPT_LOG = %q, REVIEW_JSON = %q }
[providers.up]
upstream = %q
key_env = "REVIEW_KEY"
[sandbox]
engine = "local"
[proxy]
listen = %q
`, data, r.a.cfg.Forge.BaseURL, r.a.cfg.Forge.GitURL, `["`+r.a.cfg.Agents["luna"].Cmd[0]+`"]`,
		prompts, strings.ReplaceAll(goodReview, "\n", ""), upstream, listen)
	path := filepath.Join(t.TempDir(), "hive.toml")
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAgentModel(t *testing.T) {
	for want, a := range map[string]Agent{
		"opus":  {Model: "opus"},
		"luna":  {Env: map[string]string{"A": "x", "COPILOT_MODEL": "luna"}},
		"spark": {Cmd: []string{"muse", "--model", "spark"}},
		"flash": {Cmd: []string{"agy", "--model=flash", "-p"}},
		"mini":  {Cmd: []string{"sh", "-c", "exec agy --model 'mini' -p"}},
		"":      {Cmd: []string{"agy", "--model"}},
		"real":  {Backend: "process", Model: "unused", Env: map[string]string{"HIVE_LITE_MODEL": "real", "FAST_MODEL": "small"}, Cmd: []string{"x", "--model", "y"}},
		"flag":  {Backend: "claude", Model: "flag", Env: map[string]string{"FAST_MODEL": "small"}},
		"same":  {Env: map[string]string{"A_MODEL": "same", "B_MODEL": "same"}, Cmd: []string{"sh", "-c", `x --model "$A_MODEL"`}},
	} {
		if got := agentModel(&a); got != want {
			t.Errorf("agentModel(%+v) = %q, want %q", a, got, want)
		}
	} // settings that disagree do not tell which model runs
	for _, a := range []Agent{
		{Env: map[string]string{"COPILOT_MODEL": "real", "FAST_MODEL": "small"}},
		{Env: map[string]string{"COPILOT_MODEL": "real"}, Cmd: []string{"x", "--model", "other"}},
	} {
		if got := agentModel(&a); got != "" {
			t.Errorf("agentModel(%+v) = %q, want it unknown", a, got)
		}
	}
}
