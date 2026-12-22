package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

// runKiroAgent runs deploy/kiro-agent.sh with a stub kiro-cli.
func runKiroAgent(t *testing.T, home, stub, prompt string) (stdout, stderr string, err error) {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "kiro-cli"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "deploy/kiro-agent.sh")
	cmd.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "HIVE_LITE_HOME=" + home, "KIRO_MODEL=stub-model"}
	cmd.Stdin = strings.NewReader(prompt)
	var out, errb strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errb
	err = cmd.Run()
	return out.String(), errb.String(), err
}

func kiroHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, ".kiro-seat"), []byte("stub-seat\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return home
}

// Only the answer reaches stdout, on a schema rerun in the same HOME too, and
// the seat's key goes to kiro-cli in its environment, never in its arguments.
func TestKiroAgentPrintsOnlyTheAnswer(t *testing.T) {
	home := kiroHome(t)
	stub := `#!/bin/sh
printf '%s\n' "$KIRO_API_KEY" >> "$HOME/seen-keys"
printf '%s\n' "$@" > "$HOME/seen-args"
echo "Reading file (using tool: read)"
[ -e "$HOME/kiro-answer" ] && echo "stale answer left behind" >> "$HOME/stale"
printf '{"n":"%s"}' "$(cat "$HOME/task.md")" > "$HOME/kiro-answer"
echo "Credits: 0.39"
`
	for _, prompt := range []string{"one", "two"} {
		out, errb, err := runKiroAgent(t, home, stub, prompt)
		if err != nil {
			t.Fatalf("%s: %v\n%s", prompt, err, errb)
		}
		if want := `{"n":"` + prompt + `"}`; out != want {
			t.Errorf("stdout = %q, want %q", out, want)
		}
	}
	if _, err := os.Stat(filepath.Join(home, "stale")); err == nil {
		t.Error("the first run's answer was still there for the second")
	}
	args, _ := os.ReadFile(filepath.Join(home, "seen-args"))
	for _, want := range []string{"chat", "--no-interactive", "--trust-all-tools", "stub-model"} {
		if !slices.Contains(strings.Split(string(args), "\n"), want) {
			t.Errorf("kiro-cli arguments lack %q:\n%s", want, args)
		}
	}
	if strings.Contains(string(args), "stub-seat") {
		t.Error("the seat's key is in kiro-cli's arguments")
	}
	if keys, _ := os.ReadFile(filepath.Join(home, "seen-keys")); string(keys) != "stub-seat\nstub-seat\n" {
		t.Errorf("keys kiro-cli received = %q", keys)
	}
}

// A run without an answer fails, and hive-lite can read the limit in its output.
func TestKiroAgentFailsWithoutAnAnswer(t *testing.T) {
	for name, tc := range map[string]struct {
		stub string
		code int
	}{
		"kiro-cli fails":       {"#!/bin/sh\necho 'reason: MONTHLY_REQUEST_COUNT, usage limit reached'\nexit 3\n", 3},
		"no answer is written": {"#!/bin/sh\necho 'reason: MONTHLY_REQUEST_COUNT, usage limit reached'\n", 1},
	} {
		t.Run(name, func(t *testing.T) {
			out, errb, err := runKiroAgent(t, kiroHome(t), tc.stub, "x")
			ee, ok := err.(*exec.ExitError)
			if !ok || ee.ExitCode() != tc.code {
				t.Fatalf("err = %v, want exit %d", err, tc.code)
			}
			if out != "" {
				t.Errorf("stdout = %q, want nothing", out)
			}
			if !quotaRE.MatchString(errb) || !monthlyRE.MatchString(errb) {
				t.Errorf("the usage limit is not readable from stderr: %q", errb)
			}
		})
	}
}

// The seat lanes ship commented out, and uncommented they load as two lanes,
// one key file each, that are skipped until that file exists.
func TestDeployConfigsKiroSeatsAreOptIn(t *testing.T) {
	for _, f := range []string{"deploy/hive.toml.reef", "deploy/hive.toml.school"} {
		t.Run(f, func(t *testing.T) {
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			var off Config
			if _, err := toml.Decode(string(b), &off); err != nil {
				t.Fatal(err)
			}
			for name := range off.Agents {
				if strings.HasPrefix(name, "kiro") {
					t.Errorf("%s is on by default", name)
				}
			}
			i := strings.Index(string(b), "# [agents.kiro-seat-1]")
			j := strings.Index(string(b), "[providers.anthropic]")
			if i < 0 || j < i {
				t.Fatal("no commented Kiro seat lanes")
			}
			var on Config
			if _, err := toml.Decode(regexp.MustCompile(`(?m)^# ?`).ReplaceAllString(string(b)[i:j], ""), &on); err != nil {
				t.Fatal(err)
			}
			t.Setenv("HOME", t.TempDir())
			seen := map[string]bool{}
			for _, name := range []string{"kiro-seat-1", "kiro-seat-2"} {
				a := on.Agents[name]
				if a == nil {
					t.Fatalf("missing %s", name)
				}
				if a.Backend != "process" || a.MaxParallel != 1 || agentFamily(a) != "claude" || a.Env["KIRO_MODEL"] == "" {
					t.Errorf("%s = %+v", name, a)
				}
				if ok, _ := on.ready(a); ok {
					t.Errorf("%s is ready without its key file", name)
				}
				seen[a.HomeFiles[0]] = true
			}
			if len(seen) != 2 {
				t.Errorf("the seats share a key file: %v", seen)
			}
		})
	}
}
