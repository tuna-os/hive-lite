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
