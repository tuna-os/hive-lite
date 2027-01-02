package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
)

func TestDeployConfigsCapSessionCPUs(t *testing.T) {
	for _, f := range []string{"deploy/hive.toml.reef", "deploy/hive.toml.school"} {
		var c Config
		if _, err := toml.DecodeFile(f, &c); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		if c.Sandbox.CPUs != 2 {
			t.Errorf("%s: sandbox cpus = %v, want 2", f, c.Sandbox.CPUs)
		}
	}
}

func TestDeployConfigsListEachRepoOnce(t *testing.T) {
	repos := func(f string) map[string]bool {
		t.Helper()
		var c Config
		if _, err := toml.DecodeFile(f, &c); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		set := map[string]bool{}
		for _, r := range c.Forge.Repos {
			set[strings.ToLower(r)] = true
		}
		if set["tuna-os/media-writer"] {
			t.Errorf("%s lists tuna-os/media-writer, the old name of tuna-os/escape-hatch", f)
		}
		return set
	}
	reef, school := repos("deploy/hive.toml.reef"), repos("deploy/hive.toml.school")
	if !school["tuna-os/escape-hatch"] {
		t.Error("school does not list tuna-os/escape-hatch")
	}
	if reef["tuna-os/escape-hatch"] {
		t.Error("reef lists tuna-os/escape-hatch, which school works")
	}
	// installer uses fisherman as a submodule, so the same spoke works both.
	if !school["tuna-os/fisherman"] {
		t.Error("school does not list tuna-os/fisherman")
	}
	if reef["tuna-os/fisherman"] {
		t.Error("reef lists tuna-os/fisherman, which school works")
	}
	for r := range reef {
		if school[r] {
			t.Errorf("both reef and school list %s", r)
		}
	}
}

func TestReefManagesSpeechdSpiel(t *testing.T) {
	cfg, err := loadConfig("deploy/hive.toml.reef")
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := cfg.managedRepo("tuna-os/speechd-spiel"); !ok || got != "tuna-os/speechd-spiel" {
		t.Fatalf("managedRepo(speechd-spiel) = %q, %v", got, ok)
	}
	probe := DoneProbe{Kind: probeIssueClosed, Repo: "tuna-os/speechd-spiel", Number: 1}
	if why := checkDoneProbe(cfg, &probe); why != "" {
		t.Fatalf("done_probe rejected managed speechd-spiel: %s", why)
	}
}

func TestDeployConfigsCopilotFallback(t *testing.T) {
	for _, f := range []string{"deploy/hive.toml.reef", "deploy/hive.toml.school"} {
		t.Run(f, func(t *testing.T) {
			var c Config
			if _, err := toml.DecodeFile(f, &c); err != nil {
				t.Fatal(err)
			}

			copilot := c.Agents["copilot-luna"]
			if copilot == nil {
				t.Fatal("missing agents.copilot-luna")
			}
			if copilot.Backend != "process" || strings.Join(copilot.Cmd, " ") != `sh -c exec sh "$HIVE_LITE_HOME/copilot-agent.sh"` {
				t.Errorf("copilot backend/cmd = %q/%q", copilot.Backend, copilot.Cmd)
			}
			if copilot.Env["COPILOT_MODEL"] != "gpt-6-luna" {
				t.Errorf("COPILOT_MODEL = %q, want gpt-6-luna", copilot.Env["COPILOT_MODEL"])
			}
			if copilot.Family != "openai" {
				t.Errorf("copilot family = %q, want openai", copilot.Family)
			}
			if got := agentFamily(copilot); got != "openai" {
				t.Errorf("agentFamily(copilot-luna) = %q, want openai", got)
			}
			wantHomeFiles := []string{
				"~/.config/hive-lite/copilot-token:.copilot-token",
				"~/.local/share/hive-lite/copilot-agent.sh:copilot-agent.sh",
			}
			if strings.Join(copilot.HomeFiles, "\n") != strings.Join(wantHomeFiles, "\n") || !copilot.Fallback {
				t.Errorf("copilot home_files/fallback = %q/%v", copilot.HomeFiles, copilot.Fallback)
			}

			home := t.TempDir()
			t.Setenv("HOME", home)
			for _, hf := range copilot.HomeFiles {
				src, dst, _ := strings.Cut(hf, ":")
				if dst == ".copilot-token" {
					continue
				}
				path := expandHome(src)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("script"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			ro := &Roles{cfg: &c, cool: map[string]time.Time{}}
			for _, role := range []string{"worker", "reviewer"} {
				names := c.Roles.Worker
				if role == "reviewer" {
					names = c.Roles.Reviewer
				}
				if !slices.Contains(names, "copilot-luna") {
					t.Errorf("%s role does not include copilot-luna: %v", role, names)
				}
				for _, name := range names {
					if name != "copilot-luna" {
						ro.cool[name] = time.Now().Add(time.Hour)
					}
				}
				if got := ro.order(role, names); len(got) != 0 {
					t.Errorf("%s order with missing Copilot token = %v, want none", role, got)
				}

				token := expandHome("~/.config/hive-lite/copilot-token")
				if err := os.MkdirAll(filepath.Dir(token), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(token, []byte("token"), 0o600); err != nil {
					t.Fatal(err)
				}
				if got := ro.order(role, names); !slices.Equal(got, []string{"copilot-luna"}) {
					t.Errorf("%s order with main agents cooling and Copilot token present = %v, want [copilot-luna]", role, got)
				}
				if err := os.Remove(token); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestCopilotAgentRunsTwiceInOneHome(t *testing.T) {
	const token = "stub-copilot-token"
	home, bin := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(home, ".copilot-token"), []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stub := `#!/bin/sh
printf '%s\n' "$COPILOT_GITHUB_TOKEN" >> "$HOME/seen-tokens"
printf '%s\n' "$@" > "$HOME/seen-args"
echo answer
`
	if err := os.WriteFile(filepath.Join(bin, "copilot"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	for attempt := 1; attempt <= 2; attempt++ {
		prompt := fmt.Sprintf("prompt %d", attempt)
		cmd := exec.Command("sh", "deploy/copilot-agent.sh")
		cmd.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "HIVE_LITE_HOME=" + home, "COPILOT_MODEL=stub-model"}
		cmd.Stdin = strings.NewReader(prompt)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("attempt %d: %v\n%s", attempt, err, out)
		}
		if string(out) != "answer\n" {
			t.Errorf("attempt %d printed %q, want only copilot's answer", attempt, out)
		}
		if task, _ := os.ReadFile(filepath.Join(home, "task.md")); string(task) != prompt {
			t.Errorf("attempt %d: task.md = %q, want %q", attempt, task, prompt)
		}
		args, _ := os.ReadFile(filepath.Join(home, "seen-args"))
		if !slices.Contains(strings.Split(string(args), "\n"), "--secret-env-vars=COPILOT_GITHUB_TOKEN") {
			t.Errorf("attempt %d: --secret-env-vars missing from copilot's arguments:\n%s", attempt, args)
		}
		if strings.Contains(string(args), token) {
			t.Errorf("attempt %d: the token is in copilot's arguments", attempt)
		}
	}
	if seen, _ := os.ReadFile(filepath.Join(home, "seen-tokens")); string(seen) != token+"\n"+token+"\n" {
		t.Errorf("tokens copilot received = %q, want the token on both attempts", seen)
	}
}

func TestReefConfigLeavesJcodePilotOff(t *testing.T) {
	c, err := loadConfig("deploy/hive.toml.reef")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if len(c.Agents) != 3 || c.Agents["claude"] == nil || c.Agents["opus"] == nil || c.Agents["copilot-luna"] == nil {
		t.Fatalf("reef agents changed: %v", c.Agents)
	}
	if c.Agents["claude"].MaxParallel != 0 || c.Agents["opus"].MaxParallel != 0 {
		t.Fatalf("reef existing agent caps changed: claude=%d opus=%d", c.Agents["claude"].MaxParallel, c.Agents["opus"].MaxParallel)
	}
	if strings.Join(c.Roles.Worker, ",") != "claude,copilot-luna" ||
		strings.Join(c.Roles.Reviewer, ",") != "claude,copilot-luna" ||
		strings.Join(c.Roles.Decider, ",") != "opus" {
		t.Fatalf("reef roles changed: worker=%v reviewer=%v decider=%v", c.Roles.Worker, c.Roles.Reviewer, c.Roles.Decider)
	}
}

func TestDeployConfigsE2EProofEscapeHatch(t *testing.T) {
	var school, reef Config
	if _, err := toml.DecodeFile("deploy/hive.toml.school", &school); err != nil {
		t.Fatal(err)
	}
	if _, err := toml.DecodeFile("deploy/hive.toml.reef", &reef); err != nil {
		t.Fatal(err)
	}
	p := school.E2EProof["tuna-os/escape-hatch"]
	if p == nil {
		t.Fatal(`school has no [e2e_proof."tuna-os/escape-hatch"] section`)
	}
	want := E2EProof{Check: "e2e-proof-gate", Workflow: "windows-e2e-nightly.yml", Prefix: "E2E proof:", Dispatch: false}
	if *p != want {
		t.Errorf("school e2e_proof = %+v, want %+v", *p, want)
	}
	if err := p.validate(); err != nil {
		t.Errorf("school e2e_proof: %v", err)
	}
	if reef.E2EProof["tuna-os/escape-hatch"] != nil {
		t.Error("reef has an e2e_proof section for escape-hatch, which school works")
	}
}

// The #409 early-review trial runs on school, with reef as the comparison.
func TestDeployConfigsEarlyReviewTrial(t *testing.T) {
	for f, want := range map[string]bool{"deploy/hive.toml.school": true, "deploy/hive.toml.reef": false} {
		var c Config
		if _, err := toml.DecodeFile(f, &c); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		if c.Governor.EarlyReview != want {
			t.Errorf("%s: governor.early_review = %v, want %v", f, c.Governor.EarlyReview, want)
		}
	}
}

// #499: both deployments auto-triage the maintainer's unlabeled issues, while
// other authors' issues still need a person to add the admission label.
func TestDeployConfigsOwnerOnlyIntake(t *testing.T) {
	for _, f := range []string{"deploy/hive.toml.reef", "deploy/hive.toml.school"} {
		var c Config
		if _, err := toml.DecodeFile(f, &c); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		if !c.Intake.Triage {
			t.Errorf("%s: intake.triage = false, want true", f)
		}
		if !c.Intake.TriageMaintainer {
			t.Errorf("%s: intake.triage_maintainer_only = false, want true", f)
		}
		if !strings.EqualFold(c.Governor.Maintainer, "hanthor") {
			t.Errorf("%s: governor.maintainer = %q, want hanthor", f, c.Governor.Maintainer)
		}
	}
}
