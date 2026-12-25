package main

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hivecommons/hive/crux/api"
)

// timeoutThenOther makes "fake" time out once and then "other" take over, and
// returns the file that holds the prompts "other" got.
func timeoutThenOther(t *testing.T, r *rig) string {
	t.Helper()
	r.a.cfg.Governor.RunTimeoutSec = 1
	r.a.cfg.Roles.InOrder = []string{"worker"}
	fake := r.a.cfg.Agents["fake"]
	other := *fake
	other.Name, other.Env = "other", maps.Clone(fake.Env)
	plog := filepath.Join(t.TempDir(), "other-prompt.log")
	other.Env["PROMPT_LOG"] = plog
	fake.Env["WORKER_TIMEOUT_MARKER"], fake.Env["WORKER_TIMEOUT_SECONDS"] = filepath.Join(t.TempDir(), "once"), "3"
	r.a.cfg.Agents["other"] = &other
	r.a.cfg.Roles.Worker = []string{"fake", "other"}
	return plog
}

func wantTimeoutNote(t *testing.T, plog string) {
	t.Helper()
	p, err := os.ReadFile(plog)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(p), "previous attempt hit the run timeout") {
		t.Fatalf("the next agent of the round is not told of the timeout:\n%s", p)
	}
}

func TestNextAgentOfTheRoundHearsOfATimeout(t *testing.T) {
	r := newRig(t, "auto-merge")
	plog := timeoutThenOther(t, r)
	r.fk.issues[4] = &Issue{Number: 4, Title: "x", Body: "make a change", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	wantTimeoutNote(t, plog)
}

func TestNextResolverOfAMovedBaseHearsOfATimeout(t *testing.T) {
	r := newRig(t, "auto-merge")
	plog := timeoutThenOther(t, r)
	// The fake agent's conflict answer cannot time out.
	for _, a := range r.a.cfg.Agents {
		a.Cmd = []string{"sh", "-c", `p=$(cat)
[ -n "$PROMPT_LOG" ] && printf '%s\n' "$p" >> "$PROMPT_LOG"
[ -n "$WORKER_TIMEOUT_MARKER" ] && sleep "$WORKER_TIMEOUT_SECONDS"
echo resolved >> README.md
echo '{"summary":"Kept both sides."}'`}
	}
	r.a.store.Ensure("o/r", 1, "t", "u")
	wt, err := r.a.roles.git.Checkout(context.Background(), "o/r", "refs/heads/main", "moved")
	if err != nil {
		t.Fatal(err)
	}
	defer wt.Remove()
	b := &Bead{ID: beadID("o/r", 1), Repo: "o/r", Issue: 1}
	name, _, err := r.a.roles.resolveMoved(context.Background(), b, &Issue{Number: 1, Title: "t"}, &PRState{PR: PR{Number: 2}}, []string{"README.md"}, wt)
	if err != nil || name != "other" {
		t.Fatalf("resolved by %q: %v", name, err)
	}
	wantTimeoutNote(t, plog)
}

func TestPromptAfterAStoppedRun(t *testing.T) {
	const timeout, idle = "previous attempt hit the run timeout", "made no model request within the idle limit"
	r := newRig(t, "auto-merge")
	b := &Bead{ID: beadID("o/r", 1), Repo: "o/r"}
	r.a.store.Ensure("o/r", 1, "t", "u")
	ran := func(id, status, detail string) {
		t.Helper()
		run := &Run{ID: id, Bead: b.ID, Role: "worker", Agent: "fake", Status: status, Detail: detail}
		if err := errors.Join(r.a.store.StartRun(run), r.a.store.FinishRun(run)); err != nil {
			t.Fatal(err)
		}
	}
	check := func(wantTimeout, wantIdle bool) {
		t.Helper()
		for _, fb := range []*Feedback{nil, {Why: "ci"}, {Why: "conflict"}} {
			p, err := r.a.roles.workerPrompt(context.Background(), b, &Issue{Number: 1, Title: "t"}, &PRState{PR: PR{Number: 2}}, fb, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(p, timeout) != wantTimeout || strings.Contains(p, idle) != wantIdle {
				t.Fatalf("round %+v: want timeout note %v, idle note %v:\n%s", fb, wantTimeout, wantIdle, p)
			}
			if wantIdle && !strings.Contains(p, "Bound every long command with `timeout`") {
				t.Fatalf("the note does not say to bound long commands:\n%s", p)
			}
			if fb != nil && strings.Contains(p, "smaller slice") {
				t.Fatalf("a fix round is asked for a smaller slice:\n%s", p)
			}
		}
	}
	ran("1", api.StepBackendError, watchdogMark+"no model traffic for 900s")
	check(false, true)
	ran("2", api.StepSucceeded, "")
	check(false, false)
	ran("3", api.StepTimeout, "")
	check(true, false)
	ran("4", api.StepBackendError, watchdogMark+"no model traffic for 900s")
	check(true, true)
	ran("5", api.StepSucceeded, "")
	check(false, false)
}
