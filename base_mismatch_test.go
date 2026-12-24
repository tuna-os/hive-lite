package main

import (
	"path/filepath"
	"strings"
	"testing"
)

const (
	forXYZ        = "This work belongs on `claude/xyz`, not on `main`."
	saysOtherBase = `{"summary":"No change made: this checkout is main, and the work belongs on claude/xyz.","target_branch":"claude/xyz"}`
)

// mismatchRig has an actionable issue whose text names the existing branch
// claude/xyz, no base on record, and a worker that answers with answer.
func mismatchRig(t *testing.T, answer string, env ...string) (r *rig, plog, tip string) {
	t.Helper()
	plog = filepath.Join(t.TempDir(), "prompts")
	r = newRig(t, "auto-merge", append(env, "PROMPT_LOG="+plog)...)
	sh(t, r.remote, "git", "branch", "claude/xyz", "main")
	r.fk.branches = append(r.fk.branches, "claude/xyz")
	tip = r.pushTo(t, "claude/xyz", "ONLY-XYZ.md", "only there")
	r.a.cfg.Agents["fake"].Env["WORKER_ANSWER"] = answer
	r.fk.issues[7] = &Issue{Number: 7, Title: "Write the lane", Body: forXYZ, Labels: []Label{{"hive/actionable"}}}
	return r, plog, tip
}

func rounds(t *testing.T, r *rig, n int) {
	t.Helper()
	for range n {
		r.tick(t)
		r.clearBackoff(t)
	}
}

func workerRuns(t *testing.T, plog string) int {
	t.Helper()
	return strings.Count(readLog(t, plog), "You are the worker for")
}

func TestBaseMismatchParksOnceWithoutADecider(t *testing.T) {
	for name, answer := range map[string]string{
		"target_branch":              saysOtherBase,
		"no usable name":             "{\"summary\":\"The work belongs elsewhere.\",\"target_branch\":\"` @boss <!-- x\"}",
		"also claims already done":   `{"summary":"It is already on claude/xyz.","target_branch":"claude/xyz","already_done":true}`,
		"reads like a PR":            `{"summary":"Adds the lane.","target_branch":"claude/xyz"}`,
		"no summary":                 `{"summary":"","target_branch":"claude/xyz"}`,
		"only the text (#2562)":      `{"summary":"No change made: this checkout is main, and the work belongs on claude/upbeat-dirac-m6jn8d."}`,
		"only the text (#2566)":      "{\"summary\":\"No change made in this checkout. The lane is written and mostly tested, but it has to land on `claude/upbeat-dirac-m6jn8d`, and this checkout is `main`.\"}",
		"only the text (#2563)":      `{"summary":"No change: this run started from the wrong base branch, so the work could not be delivered from it."}`,
		"only the text (#2565)":      `{"summary":"No change made: the base branch is wrong. The fix is attached below as a patch."}`,
		"the branch as a ref":        `{"summary":"Blocked.","target_branch":"refs/heads/claude/xyz"}`,
		"a branch that is not there": `{"summary":"Blocked.","target_branch":"nope"}`,
	} {
		t.Run(name, func(t *testing.T) {
			r, plog, _ := mismatchRig(t, answer)
			rounds(t, r, 5)
			if n := workerRuns(t, plog); n != 1 {
				t.Errorf("%d worker runs on main, want 1", n)
			}
			b := r.bead(t, 7)
			if b.Stage != StNeedsHuman || !b.Escalated || !strings.HasPrefix(b.LastError, "base mismatch: ") || strings.Contains(b.LastError, "already present") {
				t.Errorf("not parked as a base mismatch: %+v", b)
			}
			reason, _, _ := strings.Cut(b.LastError, "the agent said")
			if !strings.Contains(reason, "`main`") || strings.Contains(reason, "@boss") {
				t.Errorf("unclear reason: %s", reason)
			}
			if base, err := r.a.store.Base("o/r#7"); base != "" || err != nil || r.fk.onlyPR() != nil {
				t.Errorf("the worker's answer chose the base %q (%v)", base, err)
			}
		})
	}
}

func TestBaseMismatchGoesToTheDecider(t *testing.T) {
	r, plog, tip := mismatchRig(t, saysOtherBase,
		`DECISION_JSON={"decision":"DIRECT","direction":"Do it there.","base":"claude/xyz","rationale":"It belongs there.","evidence":[{"kind":"file","ref":"README.md","claim":"the file to change"}]}`)
	withDecider(r)
	rounds(t, r, 2)
	if p := readLog(t, plog); !strings.Contains(p, "base mismatch: ") || strings.Contains(p, "WORKER CLAIM TO VERIFY") {
		t.Fatal("the decider is not told of the base mismatch")
	}
	delete(r.a.cfg.Agents["fake"].Env, "WORKER_ANSWER")
	rounds(t, r, 1)
	pr := r.fk.onlyPR()
	if pr == nil || pr.Base.Ref != "claude/xyz" {
		t.Fatalf("no PR into the ruled base: %+v", r.bead(t, 7))
	}
	if ps := parents(t, r.remote, "hive-lite/7"); len(ps) != 1 || ps[0] != tip {
		t.Fatalf("the work starts from %v, want %s", ps, tip)
	}
}

// A ruling that leaves the base alone gets one more run, not a loop.
func TestBaseMismatchAfterARulingEscalates(t *testing.T) {
	r, plog, _ := mismatchRig(t, saysOtherBase)
	withDecider(r)
	rounds(t, r, 8)
	b := r.bead(t, 7)
	if n := workerRuns(t, plog); n != 2 || b.Decisions != 1 || !b.Escalated || !strings.HasPrefix(b.LastError, "base mismatch: ") {
		t.Fatalf("%d worker runs: %+v", n, b)
	}
}

func TestOtherNoChangeIsNoBaseMismatch(t *testing.T) {
	for name, answer := range map[string]string{
		"already done":         `{"summary":"This checkout is main, and the work that belongs on it is there.","already_done":true}`,
		"the checkout's own":   `{"summary":"Unclear what is wanted: A or B?","target_branch":"main"}`,
		"names the branch":     `{"summary":"Unclear what is wanted: A or B? This checkout is main."}`,
		"empty target":         `{"summary":"Unclear what is wanted: A or B?","target_branch":" "}`,
		"another main-ish one": `{"summary":"Unclear: this checkout is maintained by hand, and the text belongs on a wiki."}`,
	} {
		t.Run(name, func(t *testing.T) {
			r, _, _ := mismatchRig(t, answer)
			rounds(t, r, 1)
			if b := r.bead(t, 7); !strings.Contains(b.LastError, errNoChange.Error()) || strings.Contains(b.LastError, "base mismatch") {
				t.Fatalf("%+v", b)
			}
		})
	}
	// With a change in the checkout the answer is a normal one.
	r, _, _ := mismatchRig(t, "")
	rounds(t, r, 1)
	if r.fk.onlyPR() == nil {
		t.Fatalf("no PR: %+v", r.bead(t, 7))
	}
}
