package main

import (
	"fmt"
	"strings"
	"testing"
)

func flakyRig(t *testing.T, env ...string) (*rig, map[int]*fakePR) {
	t.Helper()
	r, prs, _ := sharedRig(t, append(env, `DECISION_JSON={"decision":"ESCALATE","reason":"r"}`)...)
	r.a.cfg.Agents["fake"].Env["WORKER_NOCHANGE"] = "1"
	return r, prs
}

// A CI-only round without a change gets the one re-run of its head before a
// decider or a person hears of it, though no other PR fails the check.
func TestUnchangedCIRoundIsRerunOnceBeforeARuling(t *testing.T) {
	for _, decider := range []string{"on", "spent", "off"} {
		for _, passes := range []bool{true, false} {
			t.Run(fmt.Sprintf("decider %s, passes %v", decider, passes), func(t *testing.T) {
				r, prs := flakyRig(t)
				if decider != "off" {
					withDecider(r)
				}
				spent := 0
				if decider == "spent" {
					spent = r.a.cfg.Governor.MaxDecisions
					b := r.bead(t, 7)
					b.Decisions = spent
					if err := r.a.store.Save(b); err != nil {
						t.Fatal(err)
					}
				}
				failChecks(r, prs, map[int]map[string]string{7: {"e2e": sailfinLog(7)}})
				r.tick(t)
				if b := r.bead(t, 7); b.Retries != 1 || rerunCount(r) != 0 {
					t.Fatalf("want a fix round first: %d re-runs, %+v", rerunCount(r), b)
				}
				r.clearBackoff(t)
				r.tick(t)
				b := r.bead(t, 7)
				if rerunCount(r) != 1 || b.Retries != 1 || b.Decisions != spent || b.Escalated || b.DecideWhy != "" {
					t.Fatalf("want a re-run and no ruling: %d re-runs, %+v", rerunCount(r), b)
				}
				if passes {
					r.fk.mu.Lock()
					r.fk.checkRuns[prs[7].Head.SHA][0].Conclusion = "success"
					r.fk.mu.Unlock()
				}
				r.clearBackoff(t)
				r.tick(t)
				b = r.bead(t, 7)
				if rerunCount(r) != 1 || b.Retries != 1 {
					t.Fatalf("want no second re-run or worker: %d re-runs, %+v", rerunCount(r), b)
				}
				if passes {
					if b.Decisions != spent || b.Escalated || strings.Contains(b.LastError, errNoChange.Error()) {
						t.Fatalf("want the result dropped and no ruling: %+v", b)
					}
					return
				}
				if decider == "on" && b.Decisions == 0 && b.DecideWhy == "" || decider != "on" && !b.Escalated {
					t.Fatalf("want a ruling or an escalation: %+v", b)
				}
				if said := b.DecideWhy + b.LastError + fmt.Sprint(r.fk.comments); !strings.Contains(said, "also failed after a re-run") {
					t.Fatalf("want the failed re-run named: %+v", b)
				}
			})
		}
	}
}

func setConclusion(r *rig, sha, name, conclusion string) {
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	for i, c := range r.fk.checkRuns[sha] {
		if c.Name == name {
			r.fk.checkRuns[sha][i].Conclusion = conclusion
		}
	}
}

// A red check that is not required only stops the merge gate, which gives it the
// same one re-run and no second worker.
func TestRefusedMergeIsRerunOnceBeforeARuling(t *testing.T) {
	for _, decider := range []string{"on", "spent", "off"} {
		for _, passes := range []bool{true, false} {
			t.Run(fmt.Sprintf("decider %s, passes %v", decider, passes), func(t *testing.T) {
				r, prs := flakyRig(t)
				r.fk.required = []string{"test"}
				if decider != "off" {
					withDecider(r)
				}
				spent := 0
				if decider == "spent" {
					spent = r.a.cfg.Governor.MaxDecisions
					b := r.bead(t, 7)
					b.Decisions = spent
					if err := r.a.store.Save(b); err != nil {
						t.Fatal(err)
					}
				}
				failChecks(r, prs, map[int]map[string]string{7: {"e2e": sailfinLog(7), "test": ""}})
				sha := prs[7].Head.SHA
				setConclusion(r, sha, "test", "success")
				for i := 0; i < 6 && rerunCount(r) == 0; i++ {
					r.ticks(t, 1)
				}
				b := r.bead(t, 7)
				if rerunCount(r) != 1 || b.Retries != 1 || b.Decisions != spent || b.Escalated || b.DecideWhy != "" {
					t.Fatalf("want a re-run and no ruling: %d re-runs, %+v", rerunCount(r), b)
				}
				if passes {
					setConclusion(r, sha, "e2e", "success")
				}
				for range 8 {
					r.clearBackoff(t)
					r.tick(t)
					if b = r.bead(t, 7); b.Stage == StMerged || b.Escalated || b.DecideWhy != "" {
						break
					}
				}
				if rerunCount(r) != 1 || b.Retries != 1 {
					t.Fatalf("want no second re-run or worker: %d re-runs, %+v", rerunCount(r), b)
				}
				if passes {
					if b.Stage != StMerged || b.Decisions != spent {
						t.Fatalf("want the PR merged and no ruling: %+v", b)
					}
					return
				}
				if decider == "on" && b.DecideWhy == "" || decider != "on" && !b.Escalated {
					t.Fatalf("want a ruling or an escalation: %+v", b)
				}
				if said := b.DecideWhy + b.LastError; !strings.Contains(said, "also failed after a re-run") {
					t.Fatalf("want the failed re-run named: %+v", b)
				}
				if decider != "on" {
					// A park that a green required check undid would start over.
					r.clearBackoff(t)
					r.ticks(t, 4)
					if b = r.bead(t, 7); !b.Escalated || b.Retries != 1 {
						t.Fatalf("want it to stay escalated: %+v", b)
					}
				}
			})
		}
	}
}

// So does an "already done" answer, whose failed re-run the ruling hears of too.
func TestRefusedMergeAlreadyDoneHearsOfTheFailedRerun(t *testing.T) {
	r, prs := flakyRig(t)
	r.a.cfg.Agents["fake"].Env["WORKER_ALREADY_DONE"] = "1"
	r.fk.required = []string{"test"}
	withDecider(r)
	failChecks(r, prs, map[int]map[string]string{7: {"e2e": sailfinLog(7), "test": ""}})
	setConclusion(r, prs[7].Head.SHA, "test", "success")
	var b *Bead
	for range 10 {
		r.tick(t)
		r.clearBackoff(t)
		if b = r.bead(t, 7); b.DecideWhy != "" {
			break
		}
	}
	if b.Retries != 1 || rerunCount(r) != 1 || !strings.HasPrefix(b.DecideWhy, alreadyDoneWhy+failedAfterRerun) {
		t.Fatalf("want a re-run, then the ruling: %d re-runs, %+v", rerunCount(r), b)
	}
}

// The E2E proof gate is no flake: it is never re-run.
func TestRefusedMergeNeverRerunsTheProofGate(t *testing.T) {
	for name, checks := range map[string]map[string]string{
		"with another check": {"e2e": sailfinLog(7), "e2e-proof-gate": "no proof", "test": ""},
		"alone":              {"e2e-proof-gate": "no proof", "test": ""},
	} {
		t.Run(name, func(t *testing.T) {
			r, prs := flakyRig(t)
			r.fk.required = []string{"test"}
			failChecks(r, prs, map[int]map[string]string{7: checks})
			setConclusion(r, prs[7].Head.SHA, "test", "success")
			// Its own workflow run.
			r.fk.mu.Lock()
			for i, c := range r.fk.checkRuns[prs[7].Head.SHA] {
				if c.Name == "e2e-proof-gate" {
					r.fk.checkRuns[prs[7].Head.SHA][i].DetailsURL = "https://github.com/o/r/actions/runs/900/job/9"
				}
			}
			r.fk.mu.Unlock()
			r.ticks(t, 8)
			r.fk.mu.Lock()
			writes := strings.Join(r.fk.writes, "\n")
			r.fk.mu.Unlock()
			if strings.Contains(writes, "/actions/runs/900/rerun") {
				t.Fatalf("re-ran the proof gate:\n%s", writes)
			}
		})
	}
}

// The one re-run of a head covers its cancelled runs too.
func TestUnchangedCIRoundRerunsCancelledRunsToo(t *testing.T) {
	r, prs := flakyRig(t)
	withDecider(r)
	failChecks(r, prs, map[int]map[string]string{7: {"e2e": sailfinLog(7), "lint": ""}})
	sha := prs[7].Head.SHA
	setConclusion(r, sha, "lint", "cancelled")
	r.fk.mu.Lock()
	r.fk.checkRuns[sha][1].DetailsURL = "https://github.com/o/r/actions/runs/800/job/8"
	r.fk.mu.Unlock()
	r.tick(t)
	r.clearBackoff(t)
	r.ticks(t, 1)
	r.fk.mu.Lock()
	writes := strings.Join(r.fk.writes, "\n")
	r.fk.mu.Unlock()
	for _, want := range []string{"/actions/runs/700/rerun-failed-jobs", "/actions/runs/800/rerun-failed-jobs"} {
		if strings.Count(writes, want) != 1 {
			t.Fatalf("want one %s:\n%s", want, writes)
		}
	}
	// A job that is cancelled again is a failed re-run, which the ruling hears of.
	setConclusion(r, sha, "e2e", "success")
	r.ticks(t, 1)
	if b := r.bead(t, 7); b.Retries != 1 || !strings.Contains(b.DecideWhy+b.LastError+fmt.Sprint(r.fk.comments), "re-ran") {
		t.Fatalf("want the re-run named and no second worker: %+v", b)
	}
}
