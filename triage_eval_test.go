package main

// The triage eval set: real open issues of tuna-os/tunaOS and
// tuna-os/tuna-desktop (bad ones as they stood just before the 2026-12-20
// backlog sweep closed them), each judged good or bad by hand. A fake agent
// cannot test a model's judgement, so the eval runs a real agent in a
// checkout of the issue's repository and costs model calls: it is off
// unless HIVE_LITE_TRIAGE_EVAL=1. TestTriageEvalFixtures, always on, checks
// that every case loads and builds a prompt with the rules it tests.
//
//	HIVE_LITE_TRIAGE_EVAL=1 HIVE_LITE_EVAL_AGENT='claude -p --model claude-opus-5-5' \
//	  go test -run TestTriageEval$ -v -timeout 90m
//
// HIVE_LITE_EVAL_AGENT is a shell command that reads the prompt on stdin
// and prints the agent's final message. HIVE_LITE_EVAL_CHECKOUTS names a
// directory of checkouts named owner_repo; without it each repository is
// cloned (shallow) from GitHub. HIVE_LITE_EVAL_ONLY runs only the cases
// whose names it lists (comma-separated).

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type triageCase struct {
	Name     string    `json:"name"`
	Repo     string    `json:"repo"`
	Why      string    `json:"why"` // the hand judgement
	Backlog  bool      `json:"backlog"`
	Issue    Issue     `json:"issue"`
	Comments []Comment `json:"comments"`
	Others   []Issue   `json:"others"`
	Expect   struct {
		Verdicts   []string `json:"verdicts"`
		Categories []string `json:"categories"` // for a CLOSE: the categories that count
	} `json:"expect"`
}

func loadTriageCases(t *testing.T) []triageCase {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join("testdata", "triage-eval", "*.json"))
	var cs []triageCase
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var c triageCase
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&c); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		cs = append(cs, c)
	}
	return cs
}

func (c triageCase) prompt() string {
	cfg := &Config{}
	cfg.defaults()
	cfg.DenyPaths = []string{".github/workflows/"}
	return triagePrompt(cfg, triageInput{Repo: c.Repo, Issue: &c.Issue, Comments: c.Comments, Others: c.Others, Backlog: c.Backlog})
}

func (c triageCase) good() bool { return !slices.Contains(c.Expect.Verdicts, "CLOSE") }

// grade says why a verdict misses the case, or "".
func (c triageCase) grade(v *triageVerdict) string {
	if !slices.Contains(c.Expect.Verdicts, v.Verdict) {
		return fmt.Sprintf("%s, want one of %v", v.Verdict, c.Expect.Verdicts)
	}
	if v.Verdict == "CLOSE" && len(c.Expect.Categories) > 0 && !slices.Contains(c.Expect.Categories, v.Category) {
		return fmt.Sprintf("closed as %q, want %v", v.Category, c.Expect.Categories)
	}
	return ""
}

func TestTriageEvalFixtures(t *testing.T) {
	cs := loadTriageCases(t)
	if len(cs) < 8 {
		t.Fatalf("%d triage eval cases, want at least 8", len(cs))
	}
	good, bad := 0, 0
	for _, c := range cs {
		if c.Name == "" || c.Repo == "" || c.Issue.Title == "" || c.Why == "" || len(c.Expect.Verdicts) == 0 {
			t.Errorf("%s: incomplete case", c.Name)
		}
		for _, v := range c.Expect.Verdicts {
			if !slices.Contains([]string{"ACTIONABLE", "NEEDS_DECISION", "CLOSE", "SKIP"}, v) {
				t.Errorf("%s: no such verdict %q", c.Name, v)
			}
		}
		for _, k := range c.Expect.Categories {
			if closeCategories[k] == "" {
				t.Errorf("%s: no such category %q", c.Name, k)
			}
		}
		if c.good() {
			good++
		} else {
			bad++
		}
		p := c.prompt()
		for _, want := range []string{"Title: " + c.Issue.Title, "(d) \"unactionable\"", "(b) credentials, secrets", "judge it afresh", "for duplicates"} {
			if !strings.Contains(p, want) {
				t.Errorf("%s: the prompt lacks %q", c.Name, want)
			}
		}
	}
	if good < 3 || bad < 3 {
		t.Errorf("the set needs both kinds: %d good, %d bad", good, bad)
	}
}

func TestTriageEval(t *testing.T) {
	if os.Getenv("HIVE_LITE_TRIAGE_EVAL") != "1" {
		t.Skip("costs model calls: set HIVE_LITE_TRIAGE_EVAL=1 and HIVE_LITE_EVAL_AGENT")
	}
	agent := os.Getenv("HIVE_LITE_EVAL_AGENT")
	if agent == "" {
		t.Fatal("HIVE_LITE_EVAL_AGENT is not set (a shell command: prompt on stdin, final message on stdout)")
	}
	cs := loadTriageCases(t)
	if only := os.Getenv("HIVE_LITE_EVAL_ONLY"); only != "" {
		cs = slices.DeleteFunc(cs, func(c triageCase) bool { return !slices.Contains(strings.Split(only, ","), c.Name) })
	}
	dirs := map[string]string{}
	for _, c := range cs {
		if dirs[c.Repo] != "" {
			continue
		}
		name := strings.ReplaceAll(c.Repo, "/", "_")
		if root := os.Getenv("HIVE_LITE_EVAL_CHECKOUTS"); root != "" {
			dirs[c.Repo] = filepath.Join(root, name)
			continue
		}
		d := filepath.Join(t.TempDir(), name)
		if out, err := exec.Command("git", "clone", "-q", "--depth", "1", "https://github.com/"+c.Repo, d).CombinedOutput(); err != nil {
			t.Fatalf("cloning %s: %v: %s", c.Repo, err, out)
		}
		dirs[c.Repo] = d
	}
	type result struct{ name, verdict, miss, why string }
	results := make([]result, len(cs))
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i, c := range cs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			results[i].name = c.Name
			p := c.prompt() + "\nAnswer with only one JSON object matching this schema, as your final message:\n" + string(triageSchema) + "\n"
			v, err := runTriageAgent(agent, dirs[c.Repo], p)
			if err != nil {
				results[i].miss = err.Error()
				return
			}
			results[i].verdict, results[i].why = v.Verdict, v.Rationale
			if v.Category != "" {
				results[i].verdict += "/" + v.Category
			}
			results[i].miss = c.grade(v)
		}()
	}
	wg.Wait()
	pass := 0
	for _, r := range results {
		status := "PASS"
		if r.miss != "" {
			status = "FAIL: " + r.miss + "\n\t" + r.why
		} else {
			pass++
		}
		t.Logf("%-20s %-24s %s", r.name, r.verdict, status)
	}
	t.Logf("score: %d of %d", pass, len(results))
}

func runTriageAgent(agent, dir, prompt string) (*triageVerdict, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", agent)
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(prompt)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("agent: %v: %s", err, trunc(errb.String(), 300))
	}
	s := out.String()
	for i := strings.LastIndex(s, "{"); i >= 0; i = strings.LastIndex(s[:i], "{") {
		var v triageVerdict
		if err := json.NewDecoder(strings.NewReader(s[i:])).Decode(&v); err == nil && v.Verdict != "" {
			return &v, nil
		}
	}
	return nil, fmt.Errorf("no verdict in the agent's output: %s", trunc(s, 300))
}
