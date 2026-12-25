package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	earlyFinding = "off by one in README"
	ciRunning    = "CI is still running on this head"
	earlyChanges = `{"verdict":"REQUEST_CHANGES","summary":"` + earlyFinding + `"}`
)

// earlyRig opens a PR whose CI is pending and ticks once on it.
func earlyRig(t *testing.T, on bool, verdict string) (*rig, string) {
	t.Helper()
	plog := filepath.Join(t.TempDir(), "prompts")
	r := newRig(t, "auto-merge", "VERDICT_JSON="+verdict, "PROMPT_LOG="+plog)
	r.a.cfg.Governor.EarlyReview = on
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "pending")
	r.tick(t)
	return r, plog
}

func promptsWith(t *testing.T, plog, mark string) []string {
	t.Helper()
	data, err := os.ReadFile(plog)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, p := range strings.Split(string(data), "\n=====\n") {
		if strings.Contains(p, mark) {
			out = append(out, p)
		}
	}
	return out
}

func TestEarlyReviewOffWaitsForCI(t *testing.T) {
	r, _ := earlyRig(t, false, earlyChanges)
	r.tick(t)
	if n := roleRuns(t, r, "reviewer"); n != 0 {
		t.Fatalf("%d reviewer runs while CI is pending", n)
	}
}

func TestEarlyReviewRestsUntilCIFinishes(t *testing.T) {
	for verdict, answer := range map[string]string{"APPROVE": `{"verdict":"APPROVE","summary":"ok"}`, "REQUEST_CHANGES": earlyChanges} {
		t.Run(verdict, func(t *testing.T) {
			r, plog := earlyRig(t, true, answer)
			r.tick(t)
			r.tick(t)
			b := r.bead(t, 7)
			if n := roleRuns(t, r, "reviewer"); n != 1 || b.Verdict != verdict {
				t.Fatalf("%d reviewer runs, want 1: %+v", n, b)
			}
			if n := roleRuns(t, r, "worker"); n != 1 || b.Stage != StPROpen || r.fk.onlyPR().Merged {
				t.Fatalf("acted on a pending head (%d worker runs): %+v", n, b)
			}
			if p := promptsWith(t, plog, "You are the independent reviewer"); len(p) != 1 || !strings.Contains(p[0], ciRunning) {
				t.Fatalf("the reviewer was not told CI is running: %q", p)
			}
		})
	}
}

func TestEarlyReviewThenFailedCIFixesBoth(t *testing.T) {
	r, plog := earlyRig(t, true, earlyChanges)
	r.fk.syncHeads(t, r.remote, "failure")
	r.tick(t)
	if n := roleRuns(t, r, "worker"); n != 2 {
		t.Fatalf("%d worker runs, want 2", n)
	}
	p := promptsWith(t, plog, "### Failing CI")
	if len(p) != 1 || !strings.Contains(p[0], "#### test (failure)") || !strings.Contains(p[0], earlyFinding) ||
		!strings.Contains(p[0], "in this same round") {
		t.Fatalf("one round does not cover both: %q", p)
	}
	if b := r.bead(t, 7); b.Retries != 1 {
		t.Fatalf("fix rounds: %+v", b)
	}
}

// A review that only has needs found no defect: a push cannot answer it, so the CI round leaves it out.
func TestEarlyReviewNeedsStayOutOfTheCIRound(t *testing.T) {
	for _, needs := range []string{"rerun", "proof", "metadata"} {
		t.Run(needs, func(t *testing.T) {
			r, plog := earlyRig(t, true, `{"verdict":"REQUEST_CHANGES","needs":"`+needs+`","checks":["test"],"summary":"`+earlyFinding+`"}`)
			if b := r.bead(t, 7); neededAt(b, r.fk.onlyPR().Head.SHA) == nil {
				t.Fatalf("not a needs-only review: %+v", b)
			}
			r.fk.syncHeads(t, r.remote, "failure")
			r.tick(t)
			p := promptsWith(t, plog, "### Failing CI")
			if len(p) != 1 || !strings.Contains(p[0], "#### test (failure)") || strings.Contains(p[0], earlyFinding) {
				t.Fatalf("CI prompt after a needs-only review: %q", p)
			}
		})
	}
}

func TestEarlyReviewThenGreenCIStartsAReviewFix(t *testing.T) {
	r, plog := earlyRig(t, true, earlyChanges)
	r.fk.syncHeads(t, r.remote, "success")
	r.tick(t)
	if p := promptsWith(t, plog, "### The independent reviewer requested changes"); len(p) != 1 || !strings.Contains(p[0], earlyFinding) {
		t.Fatalf("no review fix round: %q", p)
	}
	if n := roleRuns(t, r, "reviewer"); n != 1 {
		t.Fatalf("%d reviewer runs, want 1", n)
	}
}

func TestEarlyReviewOffKeepsTheCIPrompt(t *testing.T) {
	r, plog := earlyRig(t, false, earlyChanges)
	b := r.bead(t, 7)
	b.Verdict, b.VerdictBody, b.ReviewSHA = "REQUEST_CHANGES", earlyFinding, r.fk.onlyPR().Head.SHA
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.fk.syncHeads(t, r.remote, "failure")
	r.tick(t)
	if p := promptsWith(t, plog, "### Failing CI"); len(p) != 1 || strings.Contains(p[0], earlyFinding) {
		t.Fatalf("CI prompt with the flag off: %q", p)
	}
}

func TestReviewerToldOfUnfinishedChecks(t *testing.T) {
	for _, on := range []bool{true, false} {
		plog := filepath.Join(t.TempDir(), "prompts")
		r := withDecider(newRig(t, "auto-merge", "PROMPT_LOG="+plog))
		r.a.cfg.Agents["judge"].Env = map[string]string{"PROMPT_LOG": plog}
		r.a.cfg.Governor.EarlyReview = on
		r.fk.required = []string{"test"}
		r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
		r.tick(t)
		// A workflow change brings the security reviewer in too.
		r.pushTo(t, r.fk.onlyPR().Head.Ref, ".github/workflows/ci.yml", "on: pull_request")
		r.fk.syncHeads(t, r.remote, "unlisted-pending")
		r.tick(t)
		for _, who := range []string{"You are the independent reviewer", "You are the security reviewer"} {
			p := promptsWith(t, plog, who)
			if len(p) != 1 || strings.Contains(p[0], ciRunning) != on {
				t.Fatalf("early_review=%v, %s: %q", on, who, p)
			}
		}
	}
}

// A held conflict round runs pending review feedback instead, which must wait for CI too.
func TestEarlyReviewHeldConflictWaitsForCI(t *testing.T) {
	r, _ := earlyRig(t, true, earlyChanges)
	b, p := r.bead(t, 7), r.fk.onlyPR()
	pr, err := r.a.forge.GetPR(context.Background(), "o/r", p.Number)
	if err != nil {
		t.Fatal(err)
	}
	s := &itemStep{g: r.a.gov, b: b, pr: pr}
	if fb, now := s.pendingWork(context.Background()); fb != nil || now {
		t.Fatalf("pending head: %+v now=%v", fb, now)
	}
	r.fk.syncHeads(t, r.remote, "success")
	if fb, _ := s.pendingWork(context.Background()); fb == nil || fb.Why != "review" {
		t.Fatalf("green head: %+v", fb)
	}
}
