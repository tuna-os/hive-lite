package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReviewRoundsCarryTheLastReview(t *testing.T) {
	dir := t.TempDir()
	plog := filepath.Join(dir, "prompts")
	r := newRig(t, "auto-merge", "PROMPT_LOG="+plog, "RC_FIRST=1", "RC_COUNT="+filepath.Join(dir, "n"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success")
	r.tick(t)
	first := short(r.fk.onlyPR().Head.SHA)
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success")
	r.tick(t)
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

func TestEarlierReview(t *testing.T) {
	for _, b := range []*Bead{
		{},
		{Verdict: "APPROVE", VerdictBody: "ok", ReviewSHA: "aaaaaaa"},
		{Verdict: "REQUEST_CHANGES", VerdictBody: "x", ReviewSHA: "bbbbbbb"},
		{Verdict: "REQUEST_CHANGES", ReviewSHA: "aaaaaaa"},
	} {
		if got := earlierReview(b, "bbbbbbb"); got != "" {
			t.Errorf("%+v: %q", b, got)
		}
	}
}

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
	redJob = "Build OCI (KDE, x86_64)"
	redPaC = "Pipelines as Code CI / bst-validate"
)

func blockedRig(t *testing.T, verdict, check, plog string) (*rig, string) {
	t.Helper()
	r := withDecider(newRig(t, "auto-merge", "VERDICT_JSON="+verdict, "PROMPT_LOG="+plog))
	r.a.cfg.Agents["judge"].Env = map[string]string{"PROMPT_LOG": plog,
		"DECISION_JSON": `{"decision":"ESCALATE","who":"operator","rationale":"a person must do it"}`}
	r.fk.required = []string{"test"}
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success")
	sha := r.fk.onlyPR().Head.SHA
	setCheck(r, sha, CheckRun{ID: 2, Name: check, Status: "completed", Conclusion: "failure"})
	r.tick(t)
	if b := r.bead(t, 7); b.Verdict != "REQUEST_CHANGES" || b.ReviewSHA != sha {
		t.Fatalf("no blocking review: %+v", b)
	}
	return r, sha
}

func setCheck(r *rig, sha string, cs ...CheckRun) {
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	run := WorkflowRun{ID: 42, Status: "completed", Conclusion: "failure"}
	all := []CheckRun{{ID: 1, Name: "test", Status: "completed", Conclusion: "success"}}
	for _, c := range cs {
		if !strings.HasPrefix(c.Name, "Pipelines as Code") {
			c.DetailsURL = "https://github.com/o/r/actions/runs/42/job/1"
			if c.Status != "completed" {
				run.Status, run.Conclusion = "in_progress", ""
			}
		}
		all = append(all, c)
	}
	r.fk.runs = []WorkflowRun{run}
	r.fk.checkRuns = map[string][]CheckRun{sha: all}
}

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

func TestReviewThatNeedsARerunGetsOneAndNoWorker(t *testing.T) {
	for _, check := range []string{redJob, redPaC} {
		t.Run(check, func(t *testing.T) {
			plog := filepath.Join(t.TempDir(), "prompts")
			r, sha := blockedRig(t, rerunVerdict(check), check, plog)
			r.tick(t)
			if n := reruns(r); n != 1 {
				t.Fatalf("%d re-runs, want 1: %v", n, r.fk.writes)
			}
			noFixRound(t, r, plog)
			setCheck(r, sha, CheckRun{ID: 3, Name: check, Status: "in_progress"})
			r.clearBackoff(t)
			r.tick(t)
			if b := r.bead(t, 7); b.Decisions != 0 || b.Verdict != "REQUEST_CHANGES" {
				t.Fatalf("did not wait for the re-run: %+v", b)
			}
			setCheck(r, sha, CheckRun{ID: 3, Name: check, Status: "completed", Conclusion: "success"})
			r.a.cfg.Agents["fake"].Env["VERDICT_JSON"] = `{"verdict":"APPROVE","summary":"ok"}`
			r.tick(t)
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

func TestReviewRerunWaitsForTheRunToComplete(t *testing.T) {
	const other = "Build OCI (GNOME, x86_64)"
	for name, v := range map[string]string{
		"unnamed": rerunVerdict(redJob),
		"named":   strings.Replace(rerunVerdict(redJob), `"checks":[`, `"checks":["`+other+`",`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			plog := filepath.Join(t.TempDir(), "prompts")
			r, sha := blockedRig(t, v, redJob, plog)
			red := CheckRun{ID: 2, Name: redJob, Status: "completed", Conclusion: "failure"}
			setCheck(r, sha, red, CheckRun{ID: 3, Name: other, Status: "in_progress"})
			r.fk.rerun403 = true
			for range 2 {
				r.clearBackoff(t)
				r.tick(t)
			}
			if b := r.bead(t, 7); reruns(r) != 0 || b.Decisions != 0 || b.Escalated || rerunTried(b, sha) {
				t.Fatalf("the re-run was spent on a run still in progress: %+v", b)
			}
			setCheck(r, sha, red, CheckRun{ID: 3, Name: other, Status: "completed", Conclusion: "success"})
			r.fk.rerun403 = false
			for range 3 {
				r.clearBackoff(t)
				r.tick(t)
			}
			if b := r.bead(t, 7); reruns(r) != 1 || b.Decisions != 0 || b.Escalated {
				t.Fatalf("%d re-runs after the run completed, want 1: %+v", reruns(r), b)
			}
			noFixRound(t, r, plog)
		})
	}
}

func TestReviewRerunNoLongerNeeded(t *testing.T) {
	for _, conclusion := range []string{"success", "skipped", "neutral"} {
		t.Run(conclusion, func(t *testing.T) {
			r, sha := blockedRig(t, rerunVerdict(redJob), redJob, filepath.Join(t.TempDir(), "prompts"))
			setCheck(r, sha, CheckRun{ID: 3, Name: redJob, Status: "completed", Conclusion: conclusion})
			r.tick(t)
			if b := r.bead(t, 7); b.Decisions != 0 || b.ReviewSHA != sha {
				t.Fatalf("no fresh review: %+v", b)
			}
			r.tick(t)
			if b := r.bead(t, 7); !b.Escalated || reruns(r) != 0 {
				t.Fatalf("the decider did not rule on the second review: %+v", b)
			}
		})
	}
}

func TestReviewRerunIgnoresTheOldFailure(t *testing.T) {
	for _, check := range []string{redJob, redPaC} {
		for _, then := range []string{"new check", "same check", "nothing"} {
			t.Run(check+"/"+then, func(t *testing.T) {
				plog := filepath.Join(t.TempDir(), "prompts")
				r, sha := blockedRig(t, rerunVerdict(check), check, plog)
				old := CheckRun{ID: 2, Name: check, Status: "completed", Conclusion: "failure", CompletedAt: "2026-12-22T10:00:00Z"}
				setCheck(r, sha, old)
				r.tick(t)
				for range 2 {
					r.clearBackoff(t)
					r.tick(t)
				}
				b := r.bead(t, 7)
				if reruns(r) != 1 || b.Decisions != 0 || b.Escalated {
					t.Fatalf("the old failure was read as the re-run's: %+v", b)
				}
				want := "failed again after its re-run"
				switch then {
				case "new check":
					setCheck(r, sha, old, CheckRun{ID: 3, Name: check, Status: "completed", Conclusion: "failure"})
				case "same check":
					old.CompletedAt = "2026-12-22T10:20:00Z"
					setCheck(r, sha, old)
				case "nothing":
					want = "reported no new result"
					past := func() {
						b := r.bead(t, 7)
						n := neededAt(b, sha)
						n.Since = time.Now().Add(-2 * plumbStart).Unix()
						b.ReviewNeeds, b.BackoffUntil = n.String(), 0
						if err := r.a.store.Save(b); err != nil {
							t.Fatal(err)
						}
					}
					if check == redJob {
						past()
						r.tick(t)
						if b := r.bead(t, 7); b.Escalated || time.Since(time.Unix(neededAt(b, sha).Since, 0)) > plumbStart {
							t.Fatalf("did not wait for the run, or not for its results after it: %+v", b)
						}
						setCheck(r, sha, old)
					}
					past()
				}
				r.clearBackoff(t)
				r.tick(t)
				data, _ := os.ReadFile(plog)
				if b := r.bead(t, 7); !b.Escalated || !strings.Contains(string(data), want) {
					t.Fatalf("the decider was not told %q: %+v", want, b)
				}
				if n := reruns(r); n != 1 {
					t.Fatalf("%d re-runs, want 1", n)
				}
				noFixRound(t, r, plog)
			})
		}
	}
}

func TestSuppliedBlockerIsReviewedAgain(t *testing.T) {
	for name, v := range map[string]string{
		"metadata": `{"verdict":"REQUEST_CHANGES","summary":"The title names the wrong unit.","needs":"metadata"}`,
		"proof":    `{"verdict":"REQUEST_CHANGES","summary":"No boot proof.","needs":"proof"}`,
		"rerun":    `{"verdict":"REQUEST_CHANGES","summary":"Re-run it.","needs":"rerun","checks":["nope"]}`,
	} {
		for _, rulingsLeft := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%v", name, rulingsLeft), func(t *testing.T) {
				plog := filepath.Join(t.TempDir(), "prompts")
				r, sha := blockedRig(t, v, redJob, plog)
				r.tick(t)
				b := r.bead(t, 7)
				if !b.Escalated {
					t.Fatalf("not escalated: %+v", b)
				}
				if rulingsLeft {
					b.Decisions = 0
					if err := r.a.store.Save(b); err != nil {
						t.Fatal(err)
					}
				}
				r.a.cfg.Agents["fake"].Env["VERDICT_JSON"] = `{"verdict":"APPROVE","summary":"ok"}`
				r.fk.mu.Lock()
				r.fk.issues[7].Labels = []Label{{"hive/actionable"}}
				r.fk.mu.Unlock()
				r.tick(t)
				if b := r.bead(t, 7); b.Verdict != "APPROVE" || b.ReviewSHA != sha || b.ReviewNeeds != "" || b.Escalated {
					t.Fatalf("no fresh review of the head: %+v", b)
				}
				noFixRound(t, r, plog)
			})
		}
	}
}

func TestLabelRemovalKeepsAnApproval(t *testing.T) {
	r, sha := blockedRig(t, `{"verdict":"REQUEST_CHANGES","summary":"title","needs":"metadata"}`, redJob, filepath.Join(t.TempDir(), "prompts"))
	r.tick(t)
	b := r.bead(t, 7)
	b.Verdict, b.VerdictBody = "APPROVE", "the decider's"
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.fk.mu.Lock()
	r.fk.issues[7].Labels = []Label{{"hive/actionable"}}
	r.fk.mu.Unlock()
	r.tick(t)
	if b := r.bead(t, 7); b.VerdictBody != "the decider's" || b.ReviewSHA != sha {
		t.Fatalf("the approval was dropped: %+v", b)
	}
}

func TestGateRecheckReviewsABlockerAgain(t *testing.T) {
	r, _ := blockedRig(t, `{"verdict":"REQUEST_CHANGES","summary":"title","needs":"metadata"}`, redJob, filepath.Join(t.TempDir(), "prompts"))
	r.tick(t)
	b := r.bead(t, 7)
	b.LastError, b.BackoffUntil = "MERGE refused: CI is failing", 0
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.a.cfg.Agents["fake"].Env["VERDICT_JSON"] = `{"verdict":"APPROVE","summary":"ok"}`
	r.tick(t)
	if b := r.bead(t, 7); b.Verdict != "APPROVE" {
		t.Fatalf("no fresh review: %+v", b)
	}
}

func TestEditedPRIsReviewedBeforeARuling(t *testing.T) {
	edit := func(r *rig) {
		r.fk.mu.Lock()
		defer r.fk.mu.Unlock()
		for _, p := range r.fk.prs {
			p.Title = "fix: the right unit"
		}
	}
	for _, state := range []string{"reviewed", "proof added", "ruling due", "parked"} {
		t.Run(state, func(t *testing.T) {
			needs := "metadata"
			if state == "proof added" {
				needs = "proof"
			}
			r, sha := blockedRig(t, `{"verdict":"REQUEST_CHANGES","summary":"The title names the wrong unit.","needs":"`+needs+`"}`, redJob, filepath.Join(t.TempDir(), "prompts"))
			switch state {
			case "ruling due":
				b := r.bead(t, 7)
				b.Stage, b.DecideWhy, b.LastError = StNeedsHuman, noPushHelps+": x", errLimit.Error()
				if err := r.a.store.Save(b); err != nil {
					t.Fatal(err)
				}
			case "parked":
				r.tick(t)
			}
			edit(r)
			r.a.cfg.Agents["fake"].Env["VERDICT_JSON"] = `{"verdict":"APPROVE","summary":"ok"}`
			r.clearBackoff(t)
			r.tick(t)
			b := r.bead(t, 7)
			if state == "parked" {
				if !b.Escalated || b.Verdict != "REQUEST_CHANGES" {
					t.Fatalf("an edit took the item from a person: %+v", b)
				}
				return
			}
			if b.Verdict != "APPROVE" || b.ReviewSHA != sha || b.Decisions != 0 || b.Escalated {
				t.Fatalf("the edited PR was not reviewed again: %+v", b)
			}
		})
	}
}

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

func TestReviewNeverRerunsADispatchedRun(t *testing.T) {
	plog := filepath.Join(t.TempDir(), "prompts")
	r, sha := blockedRig(t, rerunVerdict(redJob), redJob, plog)
	r.fk.runs[0].Event = "workflow_dispatch"
	r.tick(t)
	if n := reruns(r); n != 0 {
		t.Fatalf("%d re-runs of a dispatched run", n)
	}
	b := r.bead(t, 7)
	data, _ := os.ReadFile(plog)
	if !b.Escalated || rerunTried(b, sha) || !strings.Contains(string(data), "a dispatched run") {
		t.Fatalf("the decider was not told why there is no re-run: %+v", b)
	}
	noFixRound(t, r, plog)
}

func TestSettle(t *testing.T) {
	for _, c := range []struct{ answer, verdict, kind string }{
		{`{"verdict":"APPROVE"}`, "APPROVE", ""},
		{`{"verdict":"APPROVE","needs":"rerun","checks":["x"]}`, "REQUEST_CHANGES", "rerun"},
		{`{"verdict":"APPROVE","needs":"proof"}`, "REQUEST_CHANGES", "proof"},
		{`{"verdict":"APPROVE","needs":"metadata"}`, "REQUEST_CHANGES", "metadata"},
		{`{"verdict":"REQUEST_CHANGES","needs":"magic"}`, "REQUEST_CHANGES", ""},
		{`{"verdict":"REQUEST_CHANGES","needs":"proof","comments":[{"body":" "}]}`, "REQUEST_CHANGES", "proof"},
		{`{"verdict":"APPROVE","needs":"proof","comments":[{"body":"a defect"}]}`, "REQUEST_CHANGES", ""},
	} {
		var v verdict
		if err := json.Unmarshal([]byte(c.answer), &v); err != nil {
			t.Fatal(err)
		}
		var n reviewNeeds
		if s := v.settle(&PRState{}); s != "" {
			if err := json.Unmarshal([]byte(s), &n); err != nil {
				t.Fatal(err)
			}
		}
		if v.Verdict != c.verdict || n.Kind != c.kind {
			t.Errorf("%s: got %s needs %q, want %s needs %q", c.answer, v.Verdict, n.Kind, c.verdict, c.kind)
		}
	}
}

func TestReviewRerunAfterACIRuling(t *testing.T) {
	r, sha := blockedRig(t, rerunVerdict(redJob), redJob, filepath.Join(t.TempDir(), "prompts"))
	b := r.bead(t, 7)
	b.CIHandledSHA = sha
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.tick(t)
	if b := r.bead(t, 7); !b.Escalated || reruns(r) != 0 {
		t.Fatalf("%d re-runs: %+v", reruns(r), b)
	}
}

func TestReviewRerunWaitsWhenTheRunCannotBeRead(t *testing.T) {
	r, sha := blockedRig(t, rerunVerdict(redJob), redJob, filepath.Join(t.TempDir(), "prompts"))
	r.fk.runErr = true
	r.tick(t)
	if b := r.bead(t, 7); reruns(r) != 0 || rerunTried(b, sha) || b.Escalated {
		t.Fatalf("%d re-runs of an unread run: %+v", reruns(r), b)
	}
	r.fk.runErr = false
	r.clearBackoff(t)
	r.tick(t)
	if n := reruns(r); n != 1 {
		t.Fatalf("%d re-runs once the run could be read, want 1", n)
	}
}

func TestNeededAt(t *testing.T) {
	b := &Bead{Verdict: "REQUEST_CHANGES", ReviewSHA: "a", ReviewNeeds: reviewNeeds{Kind: "proof"}.String()}
	if n := neededAt(b, "a"); n == nil || n.Kind != "proof" {
		t.Fatalf("the reviewed head: %+v", n)
	}
	if n := neededAt(b, "b"); n != nil {
		t.Fatalf("a new head has the old head's blocker: %+v", n)
	}
	b.Verdict = "APPROVE"
	if n := neededAt(b, "a"); n != nil {
		t.Fatalf("an approved head has a blocker: %+v", n)
	}
}

func TestReviewRerunOfARunThatIsGone(t *testing.T) {
	r, _ := blockedRig(t, rerunVerdict(redJob), redJob, filepath.Join(t.TempDir(), "prompts"))
	r.fk.runs, r.fk.rerun403 = nil, true
	r.tick(t)
	if b := r.bead(t, 7); !b.Escalated {
		t.Fatalf("waits for a run that is gone: %+v", b)
	}
}

func TestReviewRerunOfTwoJobsOfOneRun(t *testing.T) {
	const other = "Build OCI (GNOME, x86_64)"
	v := strings.Replace(rerunVerdict(redJob), `"checks":[`, `"checks":["`+other+`",`, 1)
	r, sha := blockedRig(t, v, redJob, filepath.Join(t.TempDir(), "prompts"))
	setCheck(r, sha, CheckRun{ID: 2, Name: redJob, Status: "completed", Conclusion: "failure"},
		CheckRun{ID: 3, Name: other, Status: "completed", Conclusion: "failure"})
	r.tick(t)
	if n := reruns(r); n != 1 {
		t.Fatalf("%d re-runs of one run, want 1", n)
	}
	setCheck(r, sha, CheckRun{ID: 4, Name: redJob, Status: "completed", Conclusion: "success"})
	r.clearBackoff(t)
	r.tick(t)
	if b := r.bead(t, 7); neededAt(b, sha) == nil || !neededAt(b, sha).Rerun || b.Escalated {
		t.Fatalf("a check that has not reported was read as green: %+v", b)
	}
}
