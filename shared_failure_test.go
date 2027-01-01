package main

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// sharedRig has PRs for issues 7 and 8, which change different files.
func sharedRig(t *testing.T, env ...string) (*rig, map[int]*fakePR, string) {
	t.Helper()
	plog := filepath.Join(t.TempDir(), "prompts")
	r := newRig(t, "auto-merge", append(env, "PROMPT_LOG="+plog)...)
	for _, n := range []int{7, 8} {
		r.fk.issues[n] = &Issue{Number: n, Title: "x", Labels: []Label{{"hive/actionable"}}}
	}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "")
	prs := map[int]*fakePR{}
	for _, pr := range r.fk.prs {
		for _, n := range []int{7, 8} {
			if pr.Head.Ref == branchFor(n) {
				prs[n] = pr
				pr.files = []string{fmt.Sprintf("pkg/file%d.go", n)}
			}
		}
	}
	if len(prs) != 2 {
		t.Fatalf("want two PRs, got %d", len(prs))
	}
	return r, prs, plog
}

func failSailfin(r *rig, prs map[int]*fakePR, logs map[int]string) {
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	r.fk.checkRuns = map[string][]CheckRun{"main": {{ID: 1, Name: "sailfin:tuna", Status: "completed", Conclusion: "success"}}}
	for n, pr := range prs {
		c := CheckRun{ID: int64(n), Name: "sailfin:tuna", Status: "completed", Conclusion: "failure",
			DetailsURL: fmt.Sprintf("https://github.com/o/r/actions/runs/%d00/job/%d", n, n)}
		c.Output.Text = logs[n]
		r.fk.checkRuns[pr.Head.SHA] = []CheckRun{c}
	}
}

func rerunCount(r *rig) int {
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	return strings.Count(strings.Join(r.fk.writes, "\n"), "/rerun-failed-jobs")
}

// Runner noise differs between PRs; the failure lines do not.
func sailfinLog(n int) string {
	return fmt.Sprintf("checkout refs/pull/%d/merge\n##[error]mirror refused the layer after %d seconds\n##[error]Process completed with exit code 1.", n, n*3)
}

func variableFailureLog(pr, seconds, pid, attempt int, step string) string {
	return fmt.Sprintf("checkout refs/pull/%d/merge\n##[error]The test process timed out after %ds; foreground pid %d 'explorer', test attempt %d, last step %s, waiting for browser shutdown.\n##[error]Process completed with exit code 1.",
		pr, seconds, pid, attempt, step)
}

func TestNearlySharedFailureIsRerunBeforeAFixRound(t *testing.T) {
	r, prs, plog := sharedRig(t)
	failSailfin(r, prs, map[int]string{
		7: variableFailureLog(7, 903, 1016, 2693, "close-blocker"),
		8: variableFailureLog(8, 900, 5232, 2919, "restore-app"),
	})
	r.tick(t)
	for _, n := range []int{7, 8} {
		if b := r.bead(t, n); b.Retries != 0 || b.Decisions != 0 || !rerunTried(b, prs[n].Head.SHA) {
			t.Fatalf("#%d: want a re-run and no worker or decider: %+v", n, b)
		}
	}
	if got := rerunCount(r); got != 2 {
		t.Fatalf("want one re-run per head, got %d", got)
	}

	r.clearBackoff(t)
	r.tick(t)
	p, _ := os.ReadFile(plog)
	for _, n := range []int{7, 8} {
		if b := r.bead(t, n); b.Retries != 1 || b.Decisions != 0 || b.Stage == StWaiting {
			t.Fatalf("#%d: want a fix round after the failed re-run, not a tracking wait or ruling: %+v", n, b)
		}
	}
	if strings.Contains(string(p), "also failed on PR #") {
		t.Fatalf("a worker was told of a nearly shared failure: %q", p)
	}
	r.fk.mu.Lock()
	for _, issue := range r.fk.issues {
		if strings.HasPrefix(issue.Title, "Shared CI failure on ") {
			r.fk.mu.Unlock()
			t.Fatalf("opened a tracking issue for a nearly shared failure: %+v", issue)
		}
	}
	r.fk.mu.Unlock()
	if got := rerunCount(r); got != 2 {
		t.Fatalf("re-ran a head twice: %d re-runs", got)
	}
}

func TestUnlikeNearlySharedFailuresAreNotRerun(t *testing.T) {
	for name, modify := range map[string]func(map[int]*fakePR, map[int]string){
		"two differing words": func(_ map[int]*fakePR, logs map[int]string) {
			logs[8] = strings.ReplaceAll(variableFailureLog(8, 900, 5232, 2919, "restore-app"),
				"foreground pid", "background pid")
		},
		"short differing line": func(_ map[int]*fakePR, logs map[int]string) {
			logs[7], logs[8] = "##[error]disk full", "##[error]disk failed"
		},
		"shared file": func(prs map[int]*fakePR, _ map[int]string) {
			prs[8].files = prs[7].files
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, prs, _ := sharedRig(t)
			logs := map[int]string{
				7: variableFailureLog(7, 903, 1016, 2693, "close-blocker"),
				8: variableFailureLog(8, 900, 5232, 2919, "restore-app"),
			}
			modify(prs, logs)
			failSailfin(r, prs, logs)
			r.tick(t)
			for _, n := range []int{7, 8} {
				if b := r.bead(t, n); b.Retries != 1 || rerunCount(r) != 0 {
					t.Fatalf("#%d: want a fix round and no re-run: %d re-runs, %+v", n, rerunCount(r), b)
				}
			}
		})
	}
}

func TestSharedFailureIsRerunBeforeAFixRound(t *testing.T) {
	for _, passes := range []bool{true, false} {
		t.Run(fmt.Sprintf("passes %v", passes), func(t *testing.T) {
			r, prs, plog := sharedRig(t)
			failSailfin(r, prs, map[int]string{7: sailfinLog(7), 8: sailfinLog(8)})
			r.tick(t)
			for _, n := range []int{7, 8} {
				if b := r.bead(t, n); b.Retries != 0 || b.Decisions != 0 || !rerunTried(b, prs[n].Head.SHA) {
					t.Fatalf("#%d: want a re-run and no worker or decider: %+v", n, b)
				}
			}
			if got := rerunCount(r); got != 2 {
				t.Fatalf("want one re-run per head, got %d", got)
			}
			if passes {
				r.fk.mu.Lock()
				for _, pr := range prs {
					r.fk.checkRuns[pr.Head.SHA][0].Conclusion = "success"
				}
				r.fk.mu.Unlock()
			}
			r.clearBackoff(t)
			r.tick(t)
			if got := rerunCount(r); got != 2 {
				t.Fatalf("re-ran a head twice: %d re-runs", got)
			}
			p, _ := os.ReadFile(plog)
			for _, n := range []int{7, 8} {
				b := r.bead(t, n)
				if b.Retries != 0 || b.Decisions != 0 {
					t.Fatalf("#%d: want no fix round: %+v", n, b)
				}
				if _, waits := mainBreakageWaitIssue(b.WaitThen); waits == passes {
					t.Fatalf("#%d: waits for a tracking issue: %v: %+v", n, waits, b)
				}
				if note := fmt.Sprintf("also failed on PR #%d", prs[n].Number); strings.Contains(string(p), note) {
					t.Fatalf("a worker was told that %s", note)
				}
			}
		})
	}
}

func TestSharedFailureWaitsForItsRunToEnd(t *testing.T) {
	r, prs, _ := sharedRig(t)
	r.fk.runs = []WorkflowRun{{ID: 700, Status: "in_progress"}, {ID: 800, Status: "in_progress"}}
	failSailfin(r, prs, map[int]string{7: sailfinLog(7), 8: sailfinLog(8)})
	r.tick(t)
	if b := r.bead(t, 7); b.Retries != 0 || rerunCount(r) != 0 {
		t.Fatalf("want no fix round and no re-run yet: %d re-runs, %+v", rerunCount(r), b)
	}
	r.fk.mu.Lock()
	r.fk.runs[0].Status, r.fk.runs[1].Status = "completed", "completed"
	r.fk.mu.Unlock()
	r.clearBackoff(t)
	r.tick(t)
	if got := rerunCount(r); got != 2 {
		t.Fatalf("want one re-run per head, got %d", got)
	}
}

func TestSharedFailureThatPointsAtThePRIsFixedAtOnce(t *testing.T) {
	r, prs, _ := sharedRig(t)
	log := "##[error]pkg/file7.go:3: undefined: x"
	failSailfin(r, prs, map[int]string{7: log, 8: log})
	r.tick(t)
	if b := r.bead(t, 7); b.Retries != 1 {
		t.Fatalf("#7 changes the file the log names: want a fix round at once: %+v", b)
	}
	if b := r.bead(t, 8); b.Retries != 0 || rerunCount(r) != 1 {
		t.Fatalf("#8: want only a re-run: %d re-runs, %+v", rerunCount(r), b)
	}
}

func TestSharedFailureThatCannotBeRerunGoesToTheDecider(t *testing.T) {
	r, prs, _ := sharedRig(t, `DECISION_JSON={"decision":"ESCALATE","reason":"r"}`)
	withDecider(r)
	r.fk.rerun403 = true
	failSailfin(r, prs, map[int]string{7: sailfinLog(7), 8: sailfinLog(8)})
	r.tick(t)
	for n, other := range map[int]int{7: 8, 8: 7} {
		b := r.bead(t, n)
		if b.Retries != 0 || !strings.Contains(b.DecideWhy+b.LastError, fmt.Sprintf("also failed on PR #%d", prs[other].Number)) {
			t.Fatalf("#%d: want the decider asked, with the other PR named: %+v", n, b)
		}
	}
}

func TestUnlikeFailuresAreNotShared(t *testing.T) {
	for name, change := range map[string]func(map[int]*fakePR, map[int]string){
		"another signature": func(_ map[int]*fakePR, logs map[int]string) { logs[8] = "##[error]the disk is full" },
		"a shared file":     func(prs map[int]*fakePR, _ map[int]string) { prs[8].files = prs[7].files },
	} {
		t.Run(name, func(t *testing.T) {
			r, prs, _ := sharedRig(t)
			logs := map[int]string{7: sailfinLog(7), 8: sailfinLog(8)}
			change(prs, logs)
			failSailfin(r, prs, logs)
			r.tick(t)
			if b := r.bead(t, 7); b.Retries != 1 || rerunCount(r) != 0 {
				t.Fatalf("want a fix round and no re-run: %d re-runs, %+v", rerunCount(r), b)
			}
		})
	}
}

// failChecks fails the named checks of each PR's head, with these logs. All
// other checks pass.
func failChecks(r *rig, prs map[int]*fakePR, logs map[int]map[string]string) {
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	r.fk.checkRuns = map[string][]CheckRun{"main": {{ID: 1, Name: "test", Status: "completed", Conclusion: "success"}}}
	for n, pr := range prs {
		runs := []CheckRun{}
		for i, name := range slices.Sorted(maps.Keys(logs[n])) {
			c := CheckRun{ID: int64(n*100 + i), Name: name, Status: "completed", Conclusion: "failure",
				DetailsURL: fmt.Sprintf("https://github.com/o/r/actions/runs/%d00/job/%d", n, n*100+i)}
			c.Output.Text = logs[n][name]
			runs = append(runs, c)
		}
		if len(runs) == 0 {
			runs = []CheckRun{{ID: int64(n), Name: "test", Status: "completed", Conclusion: "success"}}
		}
		r.fk.checkRuns[pr.Head.SHA] = runs
	}
}

// The other PR's failure still counts when its check no longer shows it: after
// its re-run, or after its fix round moved its head or it closed.
func TestSharedFailureOutlastsThePeersRerun(t *testing.T) {
	for name, after := range map[string]func(*rig, *fakePR){
		"queued": func(r *rig, pr *fakePR) {
			c := &r.fk.checkRuns[pr.Head.SHA][0]
			c.Status, c.Conclusion = "queued", ""
		},
		"passed":   func(r *rig, pr *fakePR) { r.fk.checkRuns[pr.Head.SHA][0].Conclusion = "success" },
		"closed":   func(r *rig, pr *fakePR) { pr.State = "closed" },
		"new head": func(*rig, *fakePR) {},
	} {
		t.Run(name, func(t *testing.T) {
			r, prs, _ := sharedRig(t)
			if name != "new head" {
				r.a.cfg.Agents["fake"].Env["WORKER_NOCHANGE"] = "1"
			}
			failChecks(r, prs, map[int]map[string]string{7: {"sailfin:tuna": sailfinLog(7)}})
			r.tick(t)
			r.fk.syncHeads(t, r.remote, "")
			head := prs[8].Head.SHA
			r.fk.mu.Lock()
			after(r, prs[7])
			c := CheckRun{ID: 8, Name: "sailfin:tuna", Status: "completed", Conclusion: "failure", DetailsURL: "https://github.com/o/r/actions/runs/800/job/8"}
			c.Output.Text = sailfinLog(8)
			r.fk.checkRuns[head] = []CheckRun{c}
			r.fk.mu.Unlock()
			r.clearBackoff(t)
			r.tick(t)
			if b := r.bead(t, 8); b.Retries != 0 || !rerunTried(b, head) {
				t.Fatalf("#8: want a re-run and no worker: %+v", b)
			}
		})
	}
}

func TestSharedFailureDoesNotHoldBackTheOtherFailures(t *testing.T) {
	for _, refused := range []bool{false, true} {
		t.Run(fmt.Sprintf("refused %v", refused), func(t *testing.T) {
			r, prs, plog := sharedRig(t, `DECISION_JSON={"decision":"ESCALATE","reason":"r"}`)
			withDecider(r)
			r.fk.rerun403 = refused
			failChecks(r, prs, map[int]map[string]string{
				7: {"sailfin:tuna": sailfinLog(7), "unit": "--- FAIL: TestOnlyHere"},
				8: {"sailfin:tuna": sailfinLog(8)},
			})
			r.tick(t)
			if b := r.bead(t, 7); b.Retries != 1 || b.Decisions != 0 || rerunTried(b, prs[7].Head.SHA) {
				t.Fatalf("#7 has a failure of its own: want a fix round at once: %+v", b)
			}
			p, _ := os.ReadFile(plog)
			if want := fmt.Sprintf("sailfin:tuna also failed on PR #%d", prs[8].Number); !strings.Contains(string(p), want) || strings.Contains(string(p), "unit also failed on") {
				t.Fatalf("want the prompt to name only the shared check: %q missing or too much", want)
			}
		})
	}
}

// A required check that only collects results fails the same way on every PR.
// The job behind it says whether the failure is the PR's own.
func TestSharedGateWithItsOwnJobBehindIsFixedAtOnce(t *testing.T) {
	for _, refused := range []bool{false, true} {
		t.Run(fmt.Sprintf("refused mark %v", refused), func(t *testing.T) {
			r, prs, _ := sharedRig(t)
			r.fk.required = []string{"gate"}
			gate := "##[error]a needed job failed"
			failChecks(r, prs, map[int]map[string]string{
				7: {"gate": gate, "unit": "--- FAIL: TestOnlyHere"},
				8: {"gate": gate},
			})
			if refused {
				b := r.bead(t, 7)
				b.LastError = refusedCIMark(prs[7].Head.SHA, []string{"gate"})
				if err := r.a.store.Save(b); err != nil {
					t.Fatal(err)
				}
			}
			r.tick(t)
			if b := r.bead(t, 7); b.Retries != 1 || rerunTried(b, prs[7].Head.SHA) {
				t.Fatalf("#7: want a fix round at once: %+v", b)
			}
			if b := r.bead(t, 8); b.Retries != 0 || !rerunTried(b, prs[8].Head.SHA) {
				t.Fatalf("#8: want only a re-run: %+v", b)
			}
		})
	}
}

// A line that only says that a command failed reads alike for unrelated causes.
func TestFailuresUnderTheSameWrapperAreNotShared(t *testing.T) {
	r, prs, _ := sharedRig(t)
	wrapper := "\nerror: Recipe `test` failed on line 12 with exit code 1\n##[error]Process completed with exit code 1."
	failSailfin(r, prs, map[int]string{7: "AssertionError in alpha" + wrapper, 8: "src/b.ts(3,1): error TS2345: bad" + wrapper})
	r.tick(t)
	for _, n := range []int{7, 8} {
		if b := r.bead(t, n); b.Retries != 1 || rerunCount(r) != 0 {
			t.Fatalf("#%d: want a fix round and no re-run: %d re-runs, %+v", n, rerunCount(r), b)
		}
	}
}

func TestWrapperLinesAreNotSigned(t *testing.T) {
	r, _, _ := sharedRig(t)
	g := r.a.gov
	sig := func(log string) string {
		c := CheckRun{ID: 5, Name: "test", Conclusion: "failure"}
		c.Output.Text = log
		return g.failureSignature(t.Context(), "o/r", c)
	}
	for _, line := range []string{
		"error: Recipe `test` failed with exit code 1",
		"error: Recipe `test` failed on line 12 with exit code 1",
		"##[error]Recipe `test` failed with exit code 2",
		" ELIFECYCLE  Command failed with exit code 1.",
		"error Command failed with exit code 1.",
		"##[error]Command failed with exit code 1.\n##[error]ELIFECYCLE Command failed with exit code 1.",
		"npm ERR! code ELIFECYCLE\nnpm ERR! errno 1\nnpm ERR! app@1.0.0 test: `jest`\nnpm ERR! Exit status 1\nnpm ERR!\nnpm ERR! Failed at the app@1.0.0 test script.\nnpm ERR! This is probably not a problem with npm. There is likely additional logging output above.\nnpm ERR! A complete log of this run can be found in:\nnpm ERR!     /root/.npm/_logs/2026-12-25-debug.log",
		"npm error Lifecycle script `test` failed with error:\nnpm error code 1\nnpm error path /w/app\nnpm error workspace app@1.0.0\nnpm error location /w/app\nnpm error command failed\nnpm error command sh -c jest",
		"make: *** [Makefile:3: test] Error 1",
		"##[error]make[2]: *** [test] Error 2",
		"error: make: *** [test] Error 2",
		"##[error]FAIL",
		"##[error]exit status 1",
		"error: exit status 2",
	} {
		if got := sig(line); got != "" {
			t.Errorf("%q is signed", line)
		}
	}
	for _, line := range []string{
		"npm ERR! code ERESOLVE",
		"error: Recipe `test` could not be run",
		"##[error]FAIL: TestX",
		"error: exit status 1: the disk is full",
	} {
		if got := sig(line); got == "" {
			t.Errorf("%q is not signed", line)
		}
	}
}

// A renamed file is shared under its old name, and a list that may be cut off
// cannot show that two PRs are unrelated.
func TestPRsThatMayShareAFileAreNotUnrelated(t *testing.T) {
	long := make([]string, maxPRFiles)
	for i := range long {
		long[i] = fmt.Sprintf("gen/%d.go", i)
	}
	for name, change := range map[string]func(map[int]*fakePR){
		"renamed": func(prs map[int]*fakePR) {
			prs[8].files = []string{"pkg/moved.go"}
			prs[8].renamed = map[string]string{"pkg/moved.go": "pkg/file7.go"}
		},
		"cut off": func(prs map[int]*fakePR) { prs[8].files = long },
	} {
		t.Run(name, func(t *testing.T) {
			r, prs, _ := sharedRig(t)
			change(prs)
			failSailfin(r, prs, map[int]string{7: sailfinLog(7), 8: sailfinLog(8)})
			r.tick(t)
			for _, n := range []int{7, 8} {
				if b := r.bead(t, n); b.Retries != 1 || rerunCount(r) != 0 {
					t.Fatalf("#%d: want a fix round and no re-run: %d re-runs, %+v", n, rerunCount(r), b)
				}
			}
		})
	}
}

// A check that turns green during the wait leaves no wait to report.
func TestSharedFailureThatPassesDuringTheWaitDropsItsStatus(t *testing.T) {
	r, prs, _ := sharedRig(t)
	r.fk.runs = []WorkflowRun{{ID: 700, Status: "in_progress"}, {ID: 800, Status: "in_progress"}}
	failSailfin(r, prs, map[int]string{7: sailfinLog(7), 8: sailfinLog(8)})
	r.tick(t)
	if b := r.bead(t, 7); !strings.HasPrefix(b.LastError, sharedWaitMark) {
		t.Fatalf("want a wait: %+v", b)
	}
	r.fk.mu.Lock()
	for _, pr := range prs {
		r.fk.checkRuns[pr.Head.SHA][0].Conclusion = "success"
	}
	r.fk.mu.Unlock()
	r.clearBackoff(t)
	r.tick(t)
	if b := r.bead(t, 7); strings.HasPrefix(b.LastError, sharedWaitMark) {
		t.Fatalf("the check passed: %+v", b)
	}
}

// Past maxOwnFailureLogs checks, one that points at the PR still counts.
func TestManySharedFailuresThatPointAtThePRAreFixedAtOnce(t *testing.T) {
	r, prs, _ := sharedRig(t)
	logs := map[string]string{}
	for i := range maxOwnFailureLogs + 1 {
		logs[fmt.Sprintf("build-%d", i)] = sailfinLog(1)
	}
	logs["build-0"] = "##[error]pkg/file7.go:3: undefined: x"
	failChecks(r, prs, map[int]map[string]string{7: logs, 8: logs})
	r.tick(t)
	if b := r.bead(t, 7); b.Retries != 1 {
		t.Fatalf("#7 changes the file a log names: want a fix round at once: %+v", b)
	}
}

func TestSharedFailureOfADispatchedRunIsNotRepeated(t *testing.T) {
	r, prs, _ := sharedRig(t)
	for _, id := range []int64{700, 800} {
		r.fk.runs = append(r.fk.runs, WorkflowRun{ID: id, Status: "completed", Event: "workflow_dispatch"})
	}
	failSailfin(r, prs, map[int]string{7: sailfinLog(7), 8: sailfinLog(8)})
	r.tick(t)
	if b := r.bead(t, 7); b.Retries != 1 || rerunCount(r) != 0 {
		t.Fatalf("want a fix round and no re-run: %d re-runs, %+v", rerunCount(r), b)
	}
}

func TestSharedFailureStopsWaitingForARunThatNeverEnds(t *testing.T) {
	r, prs, _ := sharedRig(t)
	r.fk.runs = []WorkflowRun{{ID: 700, Status: "waiting"}, {ID: 800, Status: "waiting"}}
	failSailfin(r, prs, map[int]string{7: sailfinLog(7), 8: sailfinLog(8)})
	r.tick(t)
	if b := r.bead(t, 7); b.Retries != 0 || !strings.HasPrefix(b.LastError, sharedWaitMark) || b.BackoffUntil == 0 {
		t.Fatalf("want a wait that says why: %+v", b)
	}
	if _, err := r.a.store.db.Exec(`UPDATE failure_waits SET at = at - ?`, int(sharedWait.Seconds())); err != nil {
		t.Fatal(err)
	}
	r.clearBackoff(t)
	r.tick(t)
	if b := r.bead(t, 7); b.Retries != 1 || rerunCount(r) != 0 || strings.HasPrefix(b.LastError, sharedWaitMark) {
		t.Fatalf("want a fix round after %s: %d re-runs, %+v", sharedWait, rerunCount(r), b)
	}
}

// The merge gate's refused checks and the branch update are kept in LastError.
func TestSharedFailureWaitKeepsWhatLastErrorHolds(t *testing.T) {
	for name, mark := range map[string]func(sha string) string{
		"refused checks": func(sha string) string { return refusedCIMark(sha, []string{"sailfin:tuna"}) },
		"branch updated": func(string) string { return branchUpdatedMark + "1 commit" },
	} {
		t.Run(name, func(t *testing.T) {
			r, prs, _ := sharedRig(t)
			r.fk.runs = []WorkflowRun{{ID: 700, Status: "waiting"}, {ID: 800, Status: "waiting"}}
			failSailfin(r, prs, map[int]string{7: sailfinLog(7), 8: sailfinLog(8)})
			want := mark(prs[7].Head.SHA)
			b := r.bead(t, 7)
			b.LastError = want
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
			r.tick(t)
			if b := r.bead(t, 7); b.LastError != want || b.Retries != 0 || b.BackoffUntil == 0 {
				t.Fatalf("want a wait that keeps %q: %+v", want, b)
			}
		})
	}
}

// A commit status has no log, and its description reads alike for unrelated
// failures. Neither has a check whose text marks no failure.
func TestFailuresWithoutALogAreNotShared(t *testing.T) {
	for name, fail := range map[string]func(r *rig, sha string){
		"commit status": func(r *rig, sha string) {
			r.fk.statuses[sha] = []commitStatus{{Context: "ci/ext", State: "failure", Description: "Your tests failed"}}
		},
		"summary only": func(r *rig, sha string) {
			c := CheckRun{ID: 5, Name: "ext", Status: "completed", Conclusion: "failure", DetailsURL: "https://github.com/o/r/actions/runs/500/job/5"}
			c.Output.Summary = "Error: your tests failed"
			r.fk.checkRuns[sha] = []CheckRun{c}
		},
		"no failure line": func(r *rig, sha string) {
			c := CheckRun{ID: 5, Name: "ext", Status: "completed", Conclusion: "failure", DetailsURL: "https://github.com/o/r/actions/runs/500/job/5"}
			c.Output.Text = "See the dashboard for details."
			r.fk.checkRuns[sha] = []CheckRun{c}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, prs, _ := sharedRig(t, `DECISION_JSON={"decision":"ESCALATE","reason":"r"}`)
			withDecider(r)
			r.fk.mu.Lock()
			r.fk.statuses, r.fk.checkRuns = map[string][]commitStatus{}, map[string][]CheckRun{}
			for _, pr := range prs {
				r.fk.checkRuns[pr.Head.SHA] = []CheckRun{}
				fail(r, pr.Head.SHA)
			}
			r.fk.mu.Unlock()
			r.tick(t)
			for _, n := range []int{7, 8} {
				if b := r.bead(t, n); b.Retries != 1 || b.Decisions != 0 || b.DecideWhy != "" || rerunCount(r) != 0 {
					t.Fatalf("#%d: want a fix round at once: %d re-runs, %+v", n, rerunCount(r), b)
				}
			}
		})
	}
}

// A fail-fast matrix cancels the siblings of the job that failed, and a
// cancelled job says nothing about the PR.
func TestSharedFailureBesideCancelledSiblingsIsRerun(t *testing.T) {
	for name, siblings := range map[string]int{"one": 1, "more than are compared": maxSharedChecks} {
		for _, required := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, required %v", name, required), func(t *testing.T) {
				r, prs, _ := sharedRig(t)
				checks := map[string]string{"sailfin:tuna": sailfinLog(1)}
				for i := range siblings {
					checks[fmt.Sprintf("sailfin:arm-%d", i)] = "##[error]The operation was canceled."
				}
				if required {
					r.fk.required = slices.Sorted(maps.Keys(checks))
				}
				failChecks(r, prs, map[int]map[string]string{7: checks, 8: checks})
				r.fk.mu.Lock()
				for _, pr := range prs {
					for i, c := range r.fk.checkRuns[pr.Head.SHA] {
						if c.Name != "sailfin:tuna" {
							r.fk.checkRuns[pr.Head.SHA][i].Conclusion = "cancelled"
						}
					}
				}
				r.fk.mu.Unlock()
				r.tick(t)
				for _, n := range []int{7, 8} {
					if b := r.bead(t, n); b.Retries != 0 || !rerunTried(b, prs[n].Head.SHA) {
						t.Fatalf("#%d: want a re-run and no worker: %+v", n, b)
					}
				}
			})
		}
	}
}

func TestSharedTimeoutIsRerun(t *testing.T) {
	r, prs, _ := sharedRig(t)
	failSailfin(r, prs, map[int]string{7: sailfinLog(7), 8: sailfinLog(8)})
	r.fk.mu.Lock()
	for _, pr := range prs {
		r.fk.checkRuns[pr.Head.SHA][0].Conclusion = "timed_out"
	}
	r.fk.mu.Unlock()
	r.tick(t)
	for _, n := range []int{7, 8} {
		if b := r.bead(t, n); b.Retries != 0 || !rerunTried(b, prs[n].Head.SHA) {
			t.Fatalf("#%d: want a re-run and no worker: %+v", n, b)
		}
	}
}

// failLater makes #8 fail the check that #7 fails, after #7's first tick.
func failLater(r *rig, prs map[int]*fakePR) {
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	c := CheckRun{ID: 8, Name: "sailfin:tuna", Status: "completed", Conclusion: "failure", DetailsURL: "https://github.com/o/r/actions/runs/800/job/8"}
	c.Output.Text = sailfinLog(8)
	r.fk.checkRuns[prs[8].Head.SHA] = []CheckRun{c}
}

// A worker that made no change on this head is not sent again after the re-run:
// the decider is asked.
func TestSharedFailureKeepsTheNoChangeResult(t *testing.T) {
	for name, env := range map[string][]string{
		"no change":    nil,
		"already done": {`WORKER_ANSWER={"summary":"It is already there.","already_done":true}`},
	} {
		for _, waits := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, waits %v", name, waits), func(t *testing.T) {
				r, prs, _ := sharedRig(t, `DECISION_JSON={"decision":"ESCALATE","reason":"r"}`)
				withDecider(r)
				for k, v := range map[string]string{"WORKER_NOCHANGE": "1"} {
					r.a.cfg.Agents["fake"].Env[k] = v
				}
				for _, e := range env {
					k, v, _ := strings.Cut(e, "=")
					r.a.cfg.Agents["fake"].Env[k] = v
				}
				failChecks(r, prs, map[int]map[string]string{7: {"sailfin:tuna": sailfinLog(7)}})
				r.tick(t)
				if b := r.bead(t, 7); b.Retries != 1 || !strings.Contains(b.LastError, errNoChange.Error()) {
					t.Fatalf("#7: want a fix round without a change: %+v", b)
				}
				if waits {
					r.fk.runs = []WorkflowRun{{ID: 700, Status: "waiting"}}
				}
				failLater(r, prs)
				r.clearBackoff(t)
				r.tick(t)
				if waits {
					r.fk.mu.Lock()
					r.fk.runs[0].Status = "completed"
					r.fk.mu.Unlock()
					r.clearBackoff(t)
					r.tick(t)
				}
				if b := r.bead(t, 7); !rerunTried(b, prs[7].Head.SHA) || !strings.Contains(b.LastError, errNoChange.Error()) {
					t.Fatalf("#7: want a re-run that keeps the result: %+v", b)
				}
				r.clearBackoff(t)
				r.tick(t)
				if b := r.bead(t, 7); b.Retries != 1 || b.Stage != StWaiting {
					t.Fatalf("#7: want a wait for the tracking issue and no second worker: %+v", b)
				}
			})
		}
	}
}

// Once the re-run passes, the failure the worker could not fix is gone.
func TestSharedFailureThatPassesDropsTheNoChangeResult(t *testing.T) {
	r, prs, _ := sharedRig(t)
	r.a.cfg.Agents["fake"].Env["WORKER_NOCHANGE"] = "1"
	failChecks(r, prs, map[int]map[string]string{7: {"sailfin:tuna": sailfinLog(7)}})
	r.tick(t)
	failLater(r, prs)
	r.clearBackoff(t)
	r.tick(t)
	r.fk.mu.Lock()
	r.fk.checkRuns[prs[7].Head.SHA][0].Conclusion = "success"
	r.fk.mu.Unlock()
	r.clearBackoff(t)
	r.tick(t)
	if b := r.bead(t, 7); strings.Contains(b.LastError, errNoChange.Error()) {
		t.Fatalf("#7: the check passed: %+v", b)
	}
}

// The failure stays evidence when hive-lite itself moves the head: by a branch
// update, or by a conflict round.
func TestSharedFailureIsRecordedBeforeTheHeadMoves(t *testing.T) {
	for name, move := range map[string]func(*rig, *fakePR){
		"branch update":  func(r *rig, _ *fakePR) { r.fk.behind = 3 },
		"conflict round": func(r *rig, pr *fakePR) { r.fk.conflict, pr.MergeableState = true, "dirty" },
	} {
		t.Run(name, func(t *testing.T) {
			r, prs, _ := sharedRig(t)
			failChecks(r, prs, map[int]map[string]string{7: {"sailfin:tuna": sailfinLog(7)}})
			head := prs[7].Head.SHA
			r.fk.mu.Lock()
			move(r, prs[7])
			r.fk.mu.Unlock()
			r.tick(t)
			r.fk.mu.Lock()
			// The new head takes the failure off GitHub's list.
			delete(r.fk.checkRuns, head)
			r.fk.behind, r.fk.conflict, prs[7].MergeableState = 0, false, ""
			r.fk.mu.Unlock()
			r.fk.syncHeads(t, r.remote, "")
			failLater(r, prs)
			r.clearBackoff(t)
			r.tick(t)
			if b := r.bead(t, 8); b.Retries != 0 || !rerunTried(b, prs[8].Head.SHA) {
				t.Fatalf("#8: want a re-run and no worker: %+v", b)
			}
		})
	}
}

// A passed re-run for another reason says nothing about what a worker could not
// change, such as a review's finding.
func TestPassedRerunKeepsAnUnsharedNoChangeResult(t *testing.T) {
	r, prs, _ := sharedRig(t)
	failChecks(r, prs, map[int]map[string]string{})
	b := r.bead(t, 7)
	b.LastError, b.Retries = errNoChange.Error(), 1
	markRerun(b, prs[7].Head.SHA)
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.tick(t)
	if b := r.bead(t, 7); !strings.Contains(b.LastError, errNoChange.Error()) && b.Decisions == 0 && b.DecideWhy == "" {
		t.Fatalf("the result is gone: %+v", b)
	}
}

// Another PR's tick records this PR's failure too, maybe long before this PR
// has anything to wait for.
func TestSharedFailureWaitStartsWhenTheItemWaits(t *testing.T) {
	r, prs, _ := sharedRig(t)
	b := r.bead(t, 7)
	r.a.store.sawFailure(b.Repo, "main", "sailfin:tuna", "seen by a peer", nil, prs[7].Number, prs[7].Head.SHA)
	if _, err := r.a.store.db.Exec(`UPDATE failure_sightings SET at = at - ?`, int(2*sharedWait.Seconds())); err != nil {
		t.Fatal(err)
	}
	r.fk.runs = []WorkflowRun{{ID: 700, Status: "in_progress"}, {ID: 800, Status: "in_progress"}}
	failSailfin(r, prs, map[int]string{7: sailfinLog(7), 8: sailfinLog(8)})
	r.tick(t)
	if b := r.bead(t, 7); b.Retries != 0 || !strings.HasPrefix(b.LastError, sharedWaitMark) {
		t.Fatalf("want a wait: %+v", b)
	}
}

// A passed re-run says nothing about what else a round without a change had to
// answer, so no second worker is sent for it.
func TestPassedSharedRerunKeepsTheAnswerToAReview(t *testing.T) {
	for _, name := range []string{"carried by the CI round", "another round"} {
		t.Run(name, func(t *testing.T) {
			r, prs, _ := sharedRig(t, `DECISION_JSON={"decision":"ESCALATE","reason":"r"}`)
			withDecider(r)
			r.a.cfg.Agents["fake"].Env["WORKER_NOCHANGE"] = "1"
			b := r.bead(t, 7)
			if name == "another round" {
				b.LastError, b.Retries = "fake: "+errNoChange.Error(), 1
			} else {
				r.a.cfg.Governor.EarlyReview = true
				b.ReviewSHA, b.Verdict, b.VerdictBody = prs[7].Head.SHA, "REQUEST_CHANGES", "add a test"
			}
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
			failChecks(r, prs, map[int]map[string]string{7: {"sailfin:tuna": sailfinLog(7)}})
			if name != "another round" {
				r.tick(t)
				if b := r.bead(t, 7); b.Retries != 1 || !strings.Contains(b.LastError, errNoChange.Error()) {
					t.Fatalf("#7: want a fix round without a change: %+v", b)
				}
			}
			failLater(r, prs)
			r.clearBackoff(t)
			r.tick(t)
			if b := r.bead(t, 7); !rerunTried(b, prs[7].Head.SHA) {
				t.Fatalf("#7: want a re-run: %+v", b)
			}
			r.fk.mu.Lock()
			r.fk.checkRuns[prs[7].Head.SHA][0].Conclusion = "success"
			r.fk.mu.Unlock()
			r.clearBackoff(t)
			r.tick(t)
			b = r.bead(t, 7)
			if b.Retries != 1 || !strings.Contains(b.LastError, errNoChange.Error()) && b.Decisions == 0 && b.DecideWhy == "" {
				t.Fatalf("#7: want the result kept and no second worker: %+v", b)
			}
		})
	}
}

// Failure lines count however much of the log comes before or after them.
func TestLongLogsThatDifferAreNotShared(t *testing.T) {
	same := func(lines int) string {
		var s strings.Builder
		for i := range lines {
			fmt.Fprintf(&s, "error: dependency %c%c%c is deprecated and will be removed in a later release, see the notes\n", 'a'+i/676, 'a'+i/26%26, 'a'+i%26)
		}
		return s.String()
	}
	own := map[int]string{7: "--- FAIL: TestOnlySeven", 8: "--- FAIL: TestQuiteOther"}
	for name, log := range map[string]func(int) string{
		"differ at the end":   func(n int) string { return same(60) + own[n] },
		"differ at the start": func(n int) string { return own[n] + "\n" + same(200) },
	} {
		for _, actions := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, actions %v", name, actions), func(t *testing.T) {
				r, prs, _ := sharedRig(t)
				failSailfin(r, prs, map[int]string{7: log(7), 8: log(8)})
				if actions {
					r.fk.mu.Lock()
					r.fk.jobLogs = map[int64]string{7: log(7), 8: log(8)}
					for _, pr := range prs {
						c := &r.fk.checkRuns[pr.Head.SHA][0]
						c.Output.Text = ""
						c.App = &struct {
							ID   int64  `json:"id"`
							Slug string `json:"slug"`
						}{Slug: "github-actions"}
					}
					r.fk.mu.Unlock()
				}
				r.tick(t)
				for _, n := range []int{7, 8} {
					if b := r.bead(t, n); b.Retries != 1 || rerunCount(r) != 0 {
						t.Fatalf("#%d: want a fix round and no re-run: %d re-runs, %+v", n, rerunCount(r), b)
					}
				}
			})
		}
	}
}

// The result a shared re-run carries answers failed checks alone: any other fix
// round goes to a worker.
func TestSharedRerunResultDoesNotBlockOtherRounds(t *testing.T) {
	running := func(r *rig, sha string) {
		r.fk.required = []string{"test"}
		r.fk.checkRuns[sha] = append(r.fk.checkRuns[sha], CheckRun{ID: 9, Name: "extra", Status: "in_progress"})
	}
	review := func(b *Bead, sha string) {
		b.ReviewSHA, b.Verdict, b.VerdictBody = sha, "REQUEST_CHANGES", "add a test"
	}
	for name, set := range map[string]func(r *rig, pr *fakePR, b *Bead){
		"human review after a pass": func(_ *rig, pr *fakePR, _ *Bead) {
			pr.reviews = append(pr.reviews, Review{ID: 5, State: "CHANGES_REQUESTED", Body: "add a test", User: User{"boss"}, AuthorAssociation: "OWNER"})
		},
		"ruling after a pass": func(_ *rig, _ *fakePR, b *Bead) {
			b.Direction, b.DirectionPending = "add a test", true
		},
		"review while a check runs": func(r *rig, pr *fakePR, b *Bead) {
			running(r, pr.Head.SHA)
			review(b, pr.Head.SHA)
		},
		"description while a check runs": func(r *rig, pr *fakePR, b *Bead) {
			running(r, pr.Head.SHA)
			review(b, pr.Head.SHA)
			b.ReviewNeeds = reviewNeeds{Kind: "metadata"}.String()
		},
		"early review beside a repeat failure": func(r *rig, pr *fakePR, b *Bead) {
			r.a.cfg.Governor.EarlyReview = true
			r.fk.checkRuns[pr.Head.SHA][0].Conclusion = "failure"
			review(b, pr.Head.SHA)
		},
	} {
		for _, malformed := range []int{0, 1} {
			t.Run(fmt.Sprintf("%s, malformed %d", name, malformed), func(t *testing.T) {
				r, prs, plog := sharedRig(t, `DECISION_JSON={"decision":"ESCALATE","reason":"r"}`)
				withDecider(r)
				r.a.cfg.Agents["fake"].Env["WORKER_NOCHANGE"] = "1"
				failChecks(r, prs, map[int]map[string]string{})
				b := r.bead(t, 7)
				b.LastError = sharedRerunMark + "fake: " + errNoChange.Error() + "; " + ciOnlyMark
				b.Retries, b.MalformedNoChange = 1, malformed
				markRerun(b, prs[7].Head.SHA)
				r.fk.mu.Lock()
				set(r, prs[7], b)
				r.fk.mu.Unlock()
				if err := r.a.store.Save(b); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(plog, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				r.tick(t)
				b = r.bead(t, 7)
				if p, _ := os.ReadFile(plog); len(p) == 0 || b.Retries != 2 || b.Decisions != 0 || b.DecideWhy != "" {
					t.Fatalf("#7: want a fix round and no decider: %+v", b)
				}
				if strings.HasPrefix(b.LastError, sharedRerunMark) || b.MalformedNoChange != 0 || b.DirectedNoChangeSHA != "" {
					t.Fatalf("#7: the earlier result counts against this round: %+v", b)
				}
			})
		}
	}
}
