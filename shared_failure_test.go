package main

import (
	"fmt"
	"os"
	"path/filepath"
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
				note := fmt.Sprintf("also fails on PR #%d", prs[n].Number)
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
		if b.Retries != 0 || !strings.Contains(b.DecideWhy+b.LastError, fmt.Sprintf("also fails on PR #%d", prs[other].Number)) {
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
