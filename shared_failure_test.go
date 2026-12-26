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
				want := 1
				if passes {
					want = 0
				}
				if b := r.bead(t, n); b.Retries != want || b.Decisions != 0 {
					t.Fatalf("#%d: want %d fix rounds: %+v", n, want, b)
				}
				note := fmt.Sprintf("also failed on PR #%d", prs[n].Number)
				named := strings.Contains(string(p), note)
				if before, _, _ := strings.Cut(string(p), note); named && strings.LastIndex(before, "<untrusted>") < strings.LastIndex(before, "</untrusted>") {
					t.Fatalf("PR #%d is named outside the untrusted block", prs[n].Number)
				}
				if named == passes {
					t.Fatalf("prompt names PR #%d: %v", prs[n].Number, named)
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
	r, prs, _ := sharedRig(t)
	r.fk.required = []string{"gate"}
	gate := "##[error]a needed job failed"
	failChecks(r, prs, map[int]map[string]string{
		7: {"gate": gate, "unit": "--- FAIL: TestOnlyHere"},
		8: {"gate": gate},
	})
	r.tick(t)
	if b := r.bead(t, 7); b.Retries != 1 || rerunTried(b, prs[7].Head.SHA) {
		t.Fatalf("#7: want a fix round at once: %+v", b)
	}
	if b := r.bead(t, 8); b.Retries != 0 || !rerunTried(b, prs[8].Head.SHA) {
		t.Fatalf("#8: want only a re-run: %+v", b)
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
	if _, err := r.a.store.db.Exec(`UPDATE failure_sightings SET at = at - ?`, int(sharedWait.Seconds())); err != nil {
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
