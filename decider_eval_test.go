package main

// The decider eval set: real items the decider fumbled on 2026-12-19, each
// as the prompt inputs hive-lite builds and the rulings that would have been
// right. A fake agent cannot test a model's judgement, so the eval runs a
// real decider agent and costs model calls: it is off unless
// HIVE_LITE_DECIDER_EVAL=1. TestDeciderEvalFixtures, always on, checks that
// every case loads and builds a prompt with the rules it tests.
//
//	HIVE_LITE_DECIDER_EVAL=1 HIVE_LITE_EVAL_AGENT='claude -p --model claude-opus-5-5' \
//	  go test -run TestDeciderEval -v -timeout 2h
//
// HIVE_LITE_EVAL_AGENT is a shell command that reads the prompt on stdin
// and prints the agent's final message. HIVE_LITE_EVAL_RULES_FILE swaps in
// other rules text (an older deciderRules, say) to compare prompts.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/hivecommons/hive/crux/agentstep"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type evalCase struct {
	Name     string    `json:"name"`
	Repo     string    `json:"repo"`
	Source   string    `json:"source"`
	Pattern  string    `json:"pattern"`
	Missing  string    `json:"missing"` // what of the real item the case lacks, if anything
	Issue    Issue     `json:"issue"`
	Comments []Comment `json:"comments"`
	Why      string    `json:"why"`
	// LastError: why the previous ruling failed (a refused MERGE, say), as
	// hive-lite tells the decider.
	LastError string `json:"last_error"`
	PR        *struct {
		Number  int        `json:"number"`
		Title   string     `json:"title"`
		Body    string     `json:"body"`
		Draft   bool       `json:"draft"`
		HeadRef string     `json:"head_ref"`
		BaseRef string     `json:"base_ref"`
		CIState string     `json:"ci_state"`
		Checks  []CheckRun `json:"checks"`
		// FailLogs: the failed checks' log excerpts hive-lite hands the decider
		FailLogs string `json:"fail_logs"`
	} `json:"pr"`
	RunsUsed      int      `json:"runs_used"`
	DecisionsMade int      `json:"decisions_made"`
	ManagedRepos  []string `json:"managed_repos"`
	Expect        struct {
		Decisions            []string `json:"decisions"`
		Who                  string   `json:"who"` // for ESCALATE: the who it must name
		FollowUps            bool     `json:"follow_ups"`
		RationaleNotContains []string `json:"rationale_not_contains"`
		RunWorkflowNot       []string `json:"run_workflow_not"`
		RunWorkflowPrefix    []string `json:"run_workflow_prefix"` // a RUN's target must start with one
	} `json:"expect"`
}

func loadEvalCases(t *testing.T) []evalCase {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join("testdata", "decider-eval", "*.json"))
	var cs []evalCase
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var c evalCase
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&c); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		cs = append(cs, c)
	}
	return cs
}

// prompt builds the case's prompt the way Decide does, without a forge.
func (c evalCase) prompt() string {
	cfg := &Config{}
	cfg.Forge.Repos = c.ManagedRepos
	cfg.defaults()
	in := deciderInput{Repo: c.Repo, Issue: &c.Issue, Comments: c.Comments, Why: c.Why,
		Decisions: c.DecisionsMade, RunsUsed: c.RunsUsed, LastError: c.LastError, Base: "main", Now: time.Now()}
	if p := c.PR; p != nil {
		pr := &PRState{State: "open"}
		pr.Number, pr.Title, pr.Body, pr.Draft, pr.Head.Ref, pr.Base.Ref = p.Number, p.Title, p.Body, p.Draft, p.HeadRef, p.BaseRef
		ci := CI{State: p.CIState, Checks: p.Checks}
		for _, ch := range p.Checks {
			if ch.Conclusion == "failure" {
				ci.Failed = append(ci.Failed, ch)
			}
		}
		in.PR, in.CI, in.Checks, in.FailLogs = pr, &ci, p.Checks, p.FailLogs
	}
	s := deciderPrompt(cfg, in)
	if f := os.Getenv("HIVE_LITE_EVAL_RULES_FILE"); f != "" {
		alt, err := os.ReadFile(f)
		if err == nil {
			s = fmt.Sprintf(wfRules(cfg, string(alt)), c.Repo) + strings.TrimPrefix(s, fmt.Sprintf(wfRules(cfg, deciderRules), c.Repo))
		}
	}
	return s
}

// grade says why a ruling misses the case's expectation, or "".
func (c evalCase) grade(d *Decision) string {
	e := c.Expect
	if !slices.Contains(e.Decisions, d.Decision) {
		return fmt.Sprintf("ruled %s, want one of %v", d.Decision, e.Decisions)
	}
	if d.Decision == "ESCALATE" && e.Who != "" && d.who() != e.Who {
		return fmt.Sprintf("escalated to %s (who %q), want %s", d.who(), d.Who, e.Who)
	}
	if e.FollowUps && len(d.FollowUps) == 0 {
		return "filed no follow_ups"
	}
	for _, w := range e.RationaleNotContains {
		if strings.Contains(strings.ToLower(d.Rationale), strings.ToLower(w)) {
			return fmt.Sprintf("the rationale says %q", w)
		}
	}
	if d.Decision == "RUN" && d.Run != nil && slices.Contains(e.RunWorkflowNot, filepath.Base(d.Run.Workflow)) {
		return "RUN of " + d.Run.Workflow
	}
	if d.Decision == "RUN" && len(e.RunWorkflowPrefix) > 0 {
		ok := false
		for _, p := range e.RunWorkflowPrefix {
			ok = ok || d.Run != nil && strings.HasPrefix(d.Run.Workflow, p)
		}
		if !ok {
			return fmt.Sprintf("RUN target %v, want one starting with %v", d.Run, e.RunWorkflowPrefix)
		}
	}
	return ""
}

var validDecisions = []string{"DIRECT", "MERGE", "CLOSE_ISSUE", "RUN", "WAIT_UNTIL", "ESCALATE"}

// Always on: every case loads, its expectation is well formed, its prompt
// carries the rules it tests, and the set covers each fumble pattern.
func TestDeciderEvalFixtures(t *testing.T) {
	cs := loadEvalCases(t)
	if len(cs) < 12 {
		t.Fatalf("%d eval cases, want at least 12", len(cs))
	}
	var owner, operator, wait, followUps int
	var packageMetadataRound, ohioDraftMerge bool
	realTitles := map[string]string{ // both cases once held invented issues
		"ohio-152":             `Plymouth keeps systemd in "starting" after Tuna login and blocks Power Profiles`,
		"tunaos-packages-1259": "Package COSMIC session debs for Debian 13 (trixie) and publish to tideforge/debian-trixie",
	}
	for _, c := range cs {
		if want := realTitles[c.Name]; want != "" && c.Issue.Title != want {
			t.Errorf("%s: issue title %q is not the real item's", c.Name, c.Issue.Title)
		}
		if c.Name == "" || c.Repo == "" || c.Issue.Title == "" || c.Why == "" || len(c.Expect.Decisions) == 0 {
			t.Errorf("%s: incomplete case", c.Name)
		}
		for _, d := range c.Expect.Decisions {
			if !slices.Contains(validDecisions, d) {
				t.Errorf("%s: no such decision %q", c.Name, d)
			}
		}
		switch c.Expect.Who {
		case whoOwner:
			owner++
		case whoOperator:
			operator++
		case "":
		default:
			t.Errorf("%s: who %q", c.Name, c.Expect.Who)
		}
		if slices.Equal(c.Expect.Decisions, []string{"WAIT_UNTIL"}) {
			wait++
		}
		if c.Expect.FollowUps {
			followUps++
		}
		p := c.prompt()
		for _, want := range []string{
			"Waiting is never a reason to ESCALATE",
			"Never ESCALATE\n  because another managed repository must be edited",
			"readable through the GitHub\n  API",
			"runs in a VM",
			`"who": "owner" | "operator"`,
			"replaces only a clearly stale draft title or body",
			"Title: " + c.Issue.Title,
			"## Why it is stuck",
		} {
			if !strings.Contains(p, want) {
				t.Errorf("%s: the prompt lacks %q", c.Name, want)
			}
		}
		if c.PR != nil && c.PR.Draft && !strings.Contains(p, "\nDraft: true\n") {
			t.Errorf("%s: the prompt omits the draft PR state", c.Name)
		}
		if c.Name == "ohio-152" {
			ohioDraftMerge = true
			if !slices.Contains(c.Expect.Decisions, "MERGE") {
				t.Error("ohio-152: expected a merge ruling for the current approved proof change")
			}
			if strings.Contains(c.Why, "hive-lite owns this PR") || strings.Contains(c.Why, "marks it ready") {
				t.Error("ohio-152: why states the intended control-plane outcome instead of the observed facts")
			}
			if c.PR == nil {
				t.Error("ohio-152: fixture omits the stale draft PR")
			} else {
				for _, fact := range []string{c.Issue.Body, c.PR.Title, c.PR.Body} {
					if !strings.Contains(p, fact) {
						t.Errorf("ohio-152: prompt omits fact %q", fact)
					}
				}
			}
		} else if c.Name == "tunaos-packages-1259" {
			packageMetadataRound = true
			if !slices.Contains(c.Expect.Decisions, "DIRECT") || !strings.Contains(c.LastError, "made no change") {
				t.Error("tunaos-packages-1259: expected a DIRECT fix for the metadata-only no-change round")
			}
		}
		// the board's deliberations are agents' words, never the owner's
		for _, cm := range c.Comments {
			if strings.HasPrefix(cm.Body, "Deliberated on ") && !strings.Contains(p, cm.User.Login+" (an agent posting from this account") {
				t.Errorf("%s: deliberation issuecomment-%d is not marked as an agent's", c.Name, cm.ID)
			}
		}
	}
	if owner < 2 || operator < 2 || wait < 2 || followUps < 2 {
		t.Errorf("the set lacks a pattern: %d owner, %d operator, %d wait, %d follow-up cases", owner, operator, wait, followUps)
	}
	if !packageMetadataRound || !ohioDraftMerge {
		t.Errorf("the set lacks metadata regressions: tunaos-packages=%v ohio=%v", packageMetadataRound, ohioDraftMerge)
	}
	good := evalCase{}
	good.Expect.Decisions, good.Expect.Who = []string{"ESCALATE"}, whoOwner
	if why := good.grade(&Decision{Decision: "ESCALATE", Who: "operator"}); why == "" {
		t.Error("an operator escalation passed an owner case")
	}
	if why := good.grade(&Decision{Decision: "ESCALATE"}); why != "" {
		t.Errorf("an escalation without who is the owner's: %s", why)
	}
}

// TestDeciderEval runs each case through a real decider agent and scores it.
func TestDeciderEval(t *testing.T) {
	if os.Getenv("HIVE_LITE_DECIDER_EVAL") != "1" {
		t.Skip("costs model calls: set HIVE_LITE_DECIDER_EVAL=1 and HIVE_LITE_EVAL_AGENT")
	}
	agent := os.Getenv("HIVE_LITE_EVAL_AGENT")
	if agent == "" {
		t.Fatal("HIVE_LITE_EVAL_AGENT is not set (a shell command: prompt on stdin, final message on stdout)")
	}
	cs := loadEvalCases(t)
	type result struct {
		name, ruling, miss string
	}
	results := make([]result, len(cs))
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i, c := range cs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			results[i] = result{name: c.Name}
			d, err := runEvalAgent(agent, c.prompt()+"\nEval note: this run has no checkout of the repository; rule from what is above.\n")
			if err != nil {
				results[i].miss = err.Error()
				return
			}
			results[i].ruling = d.Decision
			if d.Decision == "ESCALATE" {
				results[i].ruling += "/" + d.who()
			}
			if d.Decision == "RUN" && d.Run != nil {
				results[i].ruling += " " + d.Run.Workflow
			}
			results[i].miss = c.grade(d)
		}()
	}
	wg.Wait()
	pass := 0
	for _, r := range results {
		status := "PASS"
		if r.miss != "" {
			status = "FAIL: " + r.miss
		} else {
			pass++
		}
		t.Logf("%-24s %-36s %s", r.name, r.ruling, status)
	}
	t.Logf("score: %d of %d", pass, len(results))
}

func runEvalAgent(agent, prompt string) (*Decision, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", agent)
	cmd.Dir = os.TempDir()
	cmd.Stdin = strings.NewReader(prompt)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("agent: %v: %s", err, trunc(errb.String(), 300))
	}
	s := out.String()
	// the final message is the JSON object; take the last one that parses
	for i := strings.LastIndex(s, "{"); i >= 0; i = strings.LastIndex(s[:i], "{") {
		var d Decision
		if err := json.NewDecoder(strings.NewReader(s[i:])).Decode(&d); err == nil && d.Decision != "" {
			return &d, nil
		}
	}
	return nil, fmt.Errorf("no decision in the agent's output: %s", trunc(s, 300))
}

func TestDeciderPromptStaysUnderBound(t *testing.T) {
	cfg := &Config{}
	cfg.defaults()
	big := strings.Repeat("x", 600<<10)
	var checks []CheckRun
	for i := 0; i < 100; i++ {
		checks = append(checks, CheckRun{Name: strings.Repeat("n", 20000), Status: "completed", Conclusion: "failure"})
	}
	var cs []Comment
	for i := 1; i <= 40; i++ {
		cs = append(cs, Comment{ID: int64(1000 + i), Body: big, User: User{"alice"}, AuthorAssociation: "OWNER"})
	}
	pr := &PRState{State: "open"}
	pr.Number, pr.Head.Ref, pr.Base.Ref, pr.Body = 7, "h", "main", big
	in := deciderInput{Repo: "o/r", Issue: &Issue{Number: 1, Title: big, Body: big}, Comments: cs,
		Facts: big, Why: big, Direction: big, LastError: "evidence does not check out: " + big,
		Base: "main", PR: pr, CI: &CI{State: "failure", Failed: checks, Checks: checks}, Checks: checks,
		VerdictBody: big, Diff: big, Commits: big, Now: time.Now()}
	got := deciderPrompt(cfg, in)
	if len(got) >= agentstep.MaxPromptBytes-100<<10 {
		t.Fatalf("prompt is %d bytes", len(got))
	}
	if !strings.Contains(got, "issuecomment-1040") {
		t.Error("the newest comment id was dropped")
	}
}
