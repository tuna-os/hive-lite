package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Reviews that name one defect at a time cost a push and a full CI run each:
// 181 of 247 change requests on 2026-12-21 named exactly one, and most of
// what later reviews found was already there. The reviewer is told to report
// everything at once and sees what the last review asked for; the worker is
// told to fix the whole class.
func TestReviewRoundsCarryTheLastReview(t *testing.T) {
	dir := t.TempDir()
	plog := filepath.Join(dir, "prompts")
	r := newRig(t, "auto-merge", "PROMPT_LOG="+plog, "RC_FIRST=1", "RC_COUNT="+filepath.Join(dir, "n"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t) // worker opens the PR
	r.fk.syncHeads(t, r.remote, "success")
	r.tick(t) // review: changes requested ("again")
	first := short(r.fk.onlyPR().Head.SHA)
	r.tick(t) // fix round
	r.fk.syncHeads(t, r.remote, "success")
	r.tick(t) // second review
	data, err := os.ReadFile(plog)
	if err != nil {
		t.Fatal(err)
	}
	var reviews, fixes []string
	for _, p := range strings.Split(string(data), "\n=====\n") {
		switch {
		case strings.Contains(p, "You are the independent reviewer"):
			reviews = append(reviews, p)
		case strings.Contains(p, "### The independent reviewer requested changes"):
			fixes = append(fixes, p)
		}
	}
	if len(reviews) != 2 || len(fixes) != 1 {
		t.Fatalf("want 2 reviews and 1 fix round, got %d and %d", len(reviews), len(fixes))
	}
	const last = "## The last review, of "
	if !strings.Contains(reviews[0], "Report every defect in this one review") || strings.Contains(reviews[0], last) {
		t.Errorf("first review prompt:\n%s", reviews[0])
	}
	if !strings.Contains(reviews[1], last+first) || !strings.Contains(reviews[1], "again") ||
		!strings.Contains(reviews[1], "review the whole diff as if for the first time") {
		t.Errorf("the second review does not see the first:\n%s", reviews[1])
	}
	if !strings.Contains(fixes[0], "other cases of the same kind") {
		t.Errorf("fix round prompt:\n%s", fixes[0])
	}
}

// Only a change request on an earlier head is shown.
func TestEarlierReview(t *testing.T) {
	for _, b := range []*Bead{
		{},
		{Verdict: "APPROVE", VerdictBody: "ok", ReviewSHA: "aaaaaaa"},
		{Verdict: "REQUEST_CHANGES", VerdictBody: "x", ReviewSHA: "bbbbbbb"}, // this head
		{Verdict: "REQUEST_CHANGES", ReviewSHA: "aaaaaaa"},
	} {
		if got := earlierReview(b, "bbbbbbb"); got != "" {
			t.Errorf("%+v: %q", b, got)
		}
	}
}

// A quorum's reviews are independent: none is shown an earlier review.
func TestQuorumReviewersDoNotSeeEarlierReviews(t *testing.T) {
	r, plog := quorumRig(t, []string{"rev-claude:claude", "rev-gemini:gemini"}, quorumMerge)
	r.a.cfg.Governor.GuardedPaths = []string{"o/r:README.md"}
	openedPR(t, r)
	b := r.bead(t, 7)
	b.Verdict, b.VerdictBody, b.ReviewSHA = "REQUEST_CHANGES", "an earlier objection", "aaaaaaa"
	_ = r.a.store.Save(b)
	r.tick(t)
	if b := r.bead(t, 7); b.Verdict != "APPROVE" {
		t.Fatalf("the quorum did not run: %+v", b)
	}
	p, _ := os.ReadFile(plog)
	if strings.Contains(string(p), "an earlier objection") {
		t.Error("a quorum reviewer was shown an earlier review")
	}
}

const (
	redJob = "Build OCI (KDE, x86_64)" // not required: the merge gate is green without it
	redPaC = "Pipelines as Code CI / bst-validate"
)

// blockedRig has a PR for issue 7 whose reviewer answers verdict, with a green
// required check and the given optional check failed on the head.
func blockedRig(t *testing.T, verdict, check, plog string) (*rig, string) {
	t.Helper()
	r := withDecider(newRig(t, "auto-merge", "VERDICT_JSON="+verdict, "PROMPT_LOG="+plog))
	r.a.cfg.Agents["judge"].Env = map[string]string{"PROMPT_LOG": plog,
		"DECISION_JSON": `{"decision":"ESCALATE","who":"operator","rationale":"a person must do it"}`}
	r.fk.required = []string{"test"}
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t) // worker opens the PR
	r.fk.syncHeads(t, r.remote, "success")
	sha := r.fk.onlyPR().Head.SHA
	setCheck(r, sha, CheckRun{ID: 2, Name: check, Status: "completed", Conclusion: "failure"})
	r.tick(t) // review
	if b := r.bead(t, 7); b.Verdict != "REQUEST_CHANGES" || b.ReviewSHA != sha {
		t.Fatalf("no blocking review: %+v", b)
	}
	return r, sha
}

// setCheck puts c next to the green required check on sha.
func setCheck(r *rig, sha string, c CheckRun) {
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	if !strings.HasPrefix(c.Name, "Pipelines as Code") {
		c.DetailsURL = "https://github.com/o/r/actions/runs/42/job/1"
	}
	r.fk.checkRuns = map[string][]CheckRun{sha: {{ID: 1, Name: "test", Status: "completed", Conclusion: "success"}, c}}
}

// reruns counts the re-runs hive-lite asked for, of either kind.
func reruns(r *rig) int {
	n := strings.Count(comments(r, r.fk.onlyPR().Number), "/retest bst-validate")
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	return n + strings.Count(strings.Join(r.fk.writes, "\n"), "POST /actions/runs/42/rerun-failed-jobs")
}

func noFixRound(t *testing.T, r *rig, plog string) {
	t.Helper()
	data, err := os.ReadFile(plog)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "### The independent reviewer requested changes") {
		t.Fatal("a worker was sent a blocker that no push can clear")
	}
	if b := r.bead(t, 7); b.Retries != 0 || b.Stage == StFixing {
		t.Fatalf("a fix round was spent: %+v", b)
	}
	if r.fk.onlyPR().Merged {
		t.Fatal("a non-code blocker counted as an approval")
	}
}

func rerunVerdict(check string) string {
	return `{"verdict":"REQUEST_CHANGES","summary":"The code is fine; ` + check + ` died on a network error.","needs":"rerun","checks":["` + check + `"]}`
}

// hive-lite#283: a review that only asks for a re-run gets the re-run, once
// per head, and never a worker. A green re-run is reviewed again: the re-run
// itself approves nothing.
func TestReviewThatNeedsARerunGetsOneAndNoWorker(t *testing.T) {
	for _, check := range []string{redJob, redPaC} {
		t.Run(check, func(t *testing.T) {
			plog := filepath.Join(t.TempDir(), "prompts")
			r, sha := blockedRig(t, rerunVerdict(check), check, plog)
			r.tick(t) // the re-run
			if n := reruns(r); n != 1 {
				t.Fatalf("%d re-runs, want 1: %v", n, r.fk.writes)
			}
			noFixRound(t, r, plog)
			setCheck(r, sha, CheckRun{ID: 3, Name: check, Status: "in_progress"})
			r.clearBackoff(t)
			r.tick(t) // still running: wait
			if b := r.bead(t, 7); b.Decisions != 0 || b.Verdict != "REQUEST_CHANGES" {
				t.Fatalf("did not wait for the re-run: %+v", b)
			}
			setCheck(r, sha, CheckRun{ID: 3, Name: check, Status: "completed", Conclusion: "success"})
			r.a.cfg.Agents["fake"].Env["VERDICT_JSON"] = `{"verdict":"APPROVE","summary":"ok"}`
			r.tick(t) // green: a fresh review
			noFixRound(t, r, plog)
			if b := r.bead(t, 7); b.Verdict != "APPROVE" || b.ReviewNeeds != "" || b.Decisions != 0 {
				t.Fatalf("no fresh review after the re-run: %+v", b)
			}
			r.tick(t)
			r.tick(t)
			if !r.fk.onlyPR().Merged {
				t.Fatalf("not merged after the approval: %+v", r.bead(t, 7))
			}
		})
	}
}

// One re-run per head: a check that fails again, or a second review that asks
// again although the check is green now, goes to the decider.
func TestReviewRerunIsBoundedPerHead(t *testing.T) {
	for _, second := range []string{"failure", "success"} {
		t.Run(second, func(t *testing.T) {
			plog := filepath.Join(t.TempDir(), "prompts")
			r, sha := blockedRig(t, rerunVerdict(redJob), redJob, plog)
			r.tick(t)
			setCheck(r, sha, CheckRun{ID: 3, Name: redJob, Status: "completed", Conclusion: second})
			for range 3 {
				r.clearBackoff(t)
				r.tick(t)
			}
			if n := reruns(r); n != 1 {
				t.Fatalf("%d re-runs on one head, want 1", n)
			}
			if b := r.bead(t, 7); !b.Escalated {
				t.Fatalf("the decider did not rule: %+v", b)
			}
			noFixRound(t, r, plog)
		})
	}
}

// What hive-lite cannot supply itself goes straight to the decider, with the
// review quoted: a proof, the PR's title or description, or a re-run of a
// check that is not on the head or that GitHub refuses to re-run.
func TestReviewWithNonCodeBlockerGoesToTheDecider(t *testing.T) {
	for name, v := range map[string]string{
		"metadata":      `{"verdict":"REQUEST_CHANGES","summary":"The title names the wrong unit.","needs":"metadata"}`,
		"proof":         `{"verdict":"REQUEST_CHANGES","summary":"The title names no boot proof.","needs":"proof","comments":[]}`,
		"unknown check": `{"verdict":"REQUEST_CHANGES","summary":"The title check needs a re-run.","needs":"rerun","checks":["nope"]}`,
		"no check":      `{"verdict":"REQUEST_CHANGES","summary":"The title check needs a re-run.","needs":"rerun"}`,
		"approve":       `{"verdict":"APPROVE","summary":"The title is wrong, else fine.","needs":"metadata"}`,
		"refused":       strings.Replace(rerunVerdict(redJob), "The code", "The title and code", 1),
	} {
		t.Run(name, func(t *testing.T) {
			plog := filepath.Join(t.TempDir(), "prompts")
			r, _ := blockedRig(t, v, redJob, plog)
			r.fk.rerun403 = true
			r.tick(t)
			noFixRound(t, r, plog)
			if b := r.bead(t, 7); !b.Escalated {
				t.Fatalf("the decider did not rule: %+v", b)
			}
			data, _ := os.ReadFile(plog)
			_, why, ok := strings.Cut(string(data), noPushHelps)
			if !ok || !strings.Contains(why, "The title") {
				t.Fatal("the decider was not told the blocker with the review quoted")
			}
		})
	}
}

// A review with a defect is a fix round, whatever else it asks for.
func TestReviewWithDefectsStillGetsAFixRound(t *testing.T) {
	for name, v := range map[string]string{
		"plain": `{"verdict":"REQUEST_CHANGES","summary":"off by one"}`,
		"both":  `{"verdict":"REQUEST_CHANGES","summary":"two things","needs":"rerun","checks":["` + redJob + `"],"comments":[{"path":"README.md","line":1,"body":"off by one"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			r, _ := blockedRig(t, v, redJob, filepath.Join(t.TempDir(), "prompts"))
			r.tick(t)
			if b := r.bead(t, 7); b.Retries != 1 || b.Decisions != 0 || reruns(r) != 0 {
				t.Fatalf("no fix round for a defect: %+v", b)
			}
		})
	}
}
