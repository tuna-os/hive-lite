package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// trackers are the two kinds of tracker for a failing check, each with both PRs
// waiting on it.
var trackers = map[string]func(*testing.T) (*rig, *Issue){
	"shared failure": func(t *testing.T) (*rig, *Issue) {
		r, prs, _ := sharedRig(t)
		failChecks(r, prs, map[int]map[string]string{7: {"check-lint": sailfinLog(7)}, 8: {"check-lint": sailfinLog(8)}})
		r.fk.issues[3] = &Issue{Number: 3, Title: "older"}
		return r, waitOnShared(t, r)
	},
	"main breakage": func(t *testing.T) (*rig, *Issue) {
		r, prs, _ := sharedRig(t)
		r.fk.required = []string{"check-lint"}
		failChecks(r, prs, map[int]map[string]string{7: {"check-lint": sailfinLog(1)}, 8: {"check-lint": sailfinLog(1)}})
		main := CheckRun{ID: 1, Name: "check-lint", Status: "completed", Conclusion: "failure"}
		main.Output.Text = sailfinLog(1)
		r.fk.mu.Lock()
		r.fk.checkRuns["main"] = []CheckRun{main}
		r.fk.issues[3] = &Issue{Number: 3, Title: "older"}
		r.fk.mu.Unlock()
		r.tick(t)
		n, ok := mainBreakageWaitIssue(r.bead(t, 7).WaitThen)
		if !ok {
			t.Fatalf("#7: want a wait: %+v", r.bead(t, 7))
		}
		sum := sha256.Sum256([]byte("o/r\x00check-lint\x00" + mainBreakageTextSignature(sailfinLog(1))))
		if got := r.a.store.FollowUp("o/r", "main-breakage-"+hex.EncodeToString(sum[:])); got != n {
			t.Fatalf("want a main-breakage tracker, got #%d and #%d", got, n)
		}
		return r, r.fk.issues[n]
	},
}

// A tracker closed as anything but done would release its waiters while the
// check is still red.
func TestTriageKeepsATrackerOpen(t *testing.T) {
	for kind, tracker := range trackers {
		t.Run(kind, func(t *testing.T) {
			r, issue := tracker(t)
			v := &triageVerdict{Verdict: "CLOSE", Category: "duplicate", CloseReason: "not_planned", Rationale: "#3 covers it",
				Evidence: []Evidence{{Kind: "issue", Ref: "#3", Claim: "covers it"}}}
			// As when no item holds the tracker.
			if _, err := r.a.store.db.Exec(`DELETE FROM beads WHERE id = ?`, beadID("o/r", issue.Number)); err != nil {
				t.Fatal(err)
			}
			if err := r.a.intake.apply(t.Context(), "run", "o/r", issue, v, "fake"); err != nil {
				t.Fatal(err)
			}
			if reason, closed := r.fk.closed[issue.Number]; closed {
				t.Fatalf("want the tracker left open, closed as %q", reason)
			}
			if c := comments(r, issue.Number); c != "" {
				t.Fatalf("want no comment: %s", c)
			}
			wake(t, r)
			r.clearBackoff(t)
			r.tick(t)
			filed := 0
			for _, is := range r.fk.issues {
				if strings.Contains(is.Body, mainBreakageIssueMarker) {
					filed++
				}
			}
			if filed != 1 {
				t.Fatalf("want no second tracker, got %d", filed)
			}
			for _, n := range []int{7, 8} {
				if b := r.bead(t, n); b.Stage != StWaiting || b.Retries != 0 || b.Decisions != 0 {
					t.Fatalf("#%d: want it to go on waiting: %+v", n, b)
				}
			}
		})
	}
}

// Done, the cause is gone: triage closes the tracker, and the waits end.
func TestTriageClosesATrackerThatIsDone(t *testing.T) {
	r, issue := trackers["shared failure"](t)
	if _, err := r.a.store.db.Exec(`DELETE FROM beads WHERE id = ?`, beadID("o/r", issue.Number)); err != nil {
		t.Fatal(err)
	}
	v := &triageVerdict{Verdict: "CLOSE", Category: "done", CloseReason: "completed", Rationale: "fixed"}
	if err := r.a.intake.apply(t.Context(), "run", "o/r", issue, v, "fake"); err != nil {
		t.Fatal(err)
	}
	if got := r.fk.closed[issue.Number]; got != "completed" {
		t.Fatalf("closed: %q", got)
	}
}

func TestDeciderClosesATrackerOnlyAsCompleted(t *testing.T) {
	for _, reason := range []string{"", "not_planned", "completed"} {
		t.Run(fmt.Sprintf("reason %q", reason), func(t *testing.T) {
			r, issue := trackers["shared failure"](t)
			b, err := r.a.store.Ensure("o/r", issue.Number, issue.Title, "")
			if err != nil {
				t.Fatal(err)
			}
			d := &Decision{Decision: "CLOSE_ISSUE", CloseReason: reason, Rationale: "#3 covers it", RunID: "run"}
			err = r.a.gov.applyDecision(t.Context(), b, issue, nil, d)
			_, closed := r.fk.closed[issue.Number]
			if want := reason == "completed"; closed != want || (err == nil) != want {
				t.Fatalf("closed %v, want %v: %v", closed, want, err)
			}
		})
	}
}

// A ruling on the answer to a merged step closes issues on a path of its own.
func TestMergedStepRulingClosesATrackerOnlyAsCompleted(t *testing.T) {
	for _, reason := range []string{"", "not_planned", "completed"} {
		t.Run(fmt.Sprintf("reason %q", reason), func(t *testing.T) {
			r, issue := trackers["shared failure"](t)
			b, err := r.a.store.Ensure("o/r", issue.Number, issue.Title, "")
			if err != nil {
				t.Fatal(err)
			}
			b.DecideWhy = mergedStepWhy + " (boss)"
			d := &Decision{Decision: "CLOSE_ISSUE", CloseReason: reason, Rationale: "#3 covers it", RunID: "run",
				FollowUps: []FollowUp{{Repo: "o/r", Title: "more", Body: "more", Fingerprint: "more"}}}
			before := len(r.fk.issues)
			err = r.a.gov.applyDecision(t.Context(), b, issue, nil, d)
			_, closed := r.fk.closed[issue.Number]
			if want := reason == "completed"; closed != want || (err == nil) != want {
				t.Fatalf("closed %v, want %v: %v", closed, want, err)
			}
			if err != nil && (len(r.fk.issues) != before || strings.Contains(err.Error(), "WAIT_UNTIL")) {
				t.Fatalf("want nothing filed and no ruling that does not apply: %d issues, %v", len(r.fk.issues)-before, err)
			}
		})
	}
}

// The next decider run is told why its CLOSE_ISSUE was refused.
func TestDeciderIsToldWhyATrackerStaysOpen(t *testing.T) {
	const ruling = `{"decision":"CLOSE_ISSUE","close_reason":"not_planned","rationale":"#3 covers it","evidence":[{"kind":"file","ref":"README.md","claim":"the file"}]}`
	for name, tc := range map[string]struct {
		why, advice string
		merged      bool
	}{
		"open item":   {why: "it was parked", advice: "rule WAIT_UNTIL with it"},
		"merged step": {advice: "ESCALATE and name what is left", merged: true},
	} {
		t.Run(name, func(t *testing.T) {
			r := signRig(t, breaksMain, "")
			r.settle(t)
			env := r.a.cfg.Agents["fake"].Env
			env["DECISION_JSON"], env["PROMPT_LOG"] = ruling, filepath.Join(t.TempDir(), "prompts")
			r.a.cfg.Agents["fake"].Cmd[2] = strings.Replace(r.a.cfg.Agents["fake"].Cmd[2], "p=$(cat)", `p=$(cat); printf '%s' "$p" >> "$PROMPT_LOG"`, 1)
			r.fk.mu.Lock()
			r.fk.issues[7].Body = mainBreakageIssueMarker + "shared-failure-x -->"
			if r.fk.history == nil {
				r.fk.history = map[int]map[string]any{}
			}
			r.fk.history[7] = hiveWrote()
			if tc.merged {
				pr := r.fk.onlyPR()
				pr.Merged, pr.State = true, "closed"
			}
			r.fk.mu.Unlock()
			if tc.merged {
				r.says(t, "boss", "OWNER", "Done.")
			} else {
				b := r.bead(t, 7)
				b.Stage, b.DecideWhy, b.Decisions, b.Escalated = StNeedsHuman, tc.why, 0, false
				if err := r.a.store.Save(b); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				r.clearBackoff(t)
				r.tick(t)
			}
			if _, closed := r.fk.closed[7]; closed {
				t.Fatal("closed the tracker")
			}
			prompts, err := os.ReadFile(env["PROMPT_LOG"])
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"CLOSE_ISSUE that hive-lite refused: this issue tracks a failing check", tc.advice} {
				if !strings.Contains(string(prompts), want) {
					t.Fatalf("the decider was not told %q: %+v", want, r.bead(t, 7))
				}
			}
		})
	}
}
