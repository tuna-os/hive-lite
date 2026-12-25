package main

import (
	"bytes"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestReviewReport(t *testing.T) {
	st, err := openStore(t.TempDir() + "/hive.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	base := startOfDayUTC(now).Unix()
	n := 0
	run := func(issue int, role string, start, sec int64, status, detail string) {
		t.Helper()
		b, err := st.Ensure("o/r", issue, "t", beadID("o/r", issue))
		if err != nil {
			t.Fatal(err)
		}
		n++
		_, err = st.db.Exec(`INSERT INTO runs (id, bead_id, role, agent_cli, started_at, finished_at, status, detail, tokens_in, tokens_out, est_cost_usd)
			VALUES (?, ?, ?, 'a', ?, ?, ?, ?, ?, ?, ?)`, n, b.ID, role, base+start, base+start+sec, status, detail, 10*sec, sec, float64(sec)/100)
		if err != nil {
			t.Fatal(err)
		}
	}
	// A single review, 20 minutes after the worker ended.
	run(1, "worker", 0, 600, "succeeded", "")
	run(1, "reviewer", 1500, 300, "succeeded", "")
	// A review, a fix round, a re-review. The decider run does not end a round.
	run(2, "worker", 0, 600, "succeeded", "")
	run(2, "reviewer", 900, 300, "succeeded", "")
	run(2, "decider", 1300, 50, "succeeded", "")
	run(2, "worker", 2000, 100, "succeeded", "")
	run(2, "reviewer", 2200, 100, "succeeded", "")
	// A quorum round with its security review: one round.
	run(3, "worker", 0, 600, "succeeded", "")
	run(3, "reviewer", 1800, 200, "succeeded", "")
	run(3, "reviewer", 2000, 200, "succeeded", "")
	run(3, "reviewer", 2200, 200, "succeeded", "")
	// A failed and a void review are no round.
	run(4, "worker", 0, 600, "succeeded", "")
	run(4, "reviewer", 700, 60, "timeout", "boom")
	run(4, "reviewer", 800, 60, "succeeded", voidRunDetail)
	// Review runs carry the head, and the one that records the verdict says so.
	// A person's push or a base update: a re-review of a new head, 10h later.
	run(5, "worker", 0, 600, "succeeded", "")
	run(5, "reviewer", 900, 300, "succeeded", "reviewed a, verdict")
	run(5, "reviewer", 36900, 100, "succeeded", "reviewed b, verdict")
	// The verdict is cleared, so the same head is reviewed again.
	run(6, "worker", 0, 600, "succeeded", "")
	run(6, "reviewer", 900, 300, "succeeded", "reviewed a, verdict")
	run(6, "reviewer", 4000, 100, "succeeded", "reviewed a, verdict")
	// A quorum that waits for its second reviewer is one round, whatever a
	// worker does in between. A failed worker run does not move the wait.
	run(7, "worker", 0, 600, "succeeded", "")
	run(7, "worker", 700, 100, "failed", "boom")
	run(7, "reviewer", 1500, 100, "succeeded", "reviewed a")
	run(7, "worker", 1700, 100, "succeeded", "")
	run(7, "reviewer", 2200, 200, "succeeded", "reviewed a, verdict")
	// The head moves before the quorum is complete: the next run is a re-review.
	run(8, "worker", 0, 600, "succeeded", "")
	run(8, "reviewer", 900, 300, "succeeded", "reviewed a")
	run(8, "reviewer", 1300, 100, "succeeded", "reviewed b, verdict")
	// A repository scan.
	run(intakeIssue, "reviewer", 100, 900, "succeeded", "")

	days, err := st.ReviewDays(now)
	if err != nil {
		t.Fatal(err)
	}
	want := []ReviewDay{{
		Day: "2026-12-25", Repo: "o/r",
		// Items 1, 2, 3, 5, 6, 7, 8 waited 20, 10, 30, 10, 10, 30 and 10 minutes.
		Items: 7, FirstReviewMin: 10, RoundsPerItem: 1.57,
		First:  ReviewCost{Rounds: 7, Sec: 300, Tokens: 3300, Cost: 3},
		Later:  ReviewCost{Rounds: 4, Sec: 100, Tokens: 1100, Cost: 1},
		Failed: 1, Void: 1,
	}}
	if !slices.Equal(days, want) {
		t.Fatalf("got  %+v\nwant %+v", days, want)
	}
	if old, err := st.ReviewDays(now.AddDate(0, 0, reviewReportDays)); err != nil || len(old) != 0 {
		t.Fatalf("past the window: %+v, %v", old, err)
	}
	var out bytes.Buffer
	if err := printReviews(&out, days); err != nil || !strings.Contains(out.String(), "o/r") {
		t.Fatalf("output: %q, %v", out.String(), err)
	}
}

// wantRounds checks what the report counts for the one item of a rig.
func wantRounds(t *testing.T, r *rig, first, later, void int) {
	t.Helper()
	days, err := r.a.store.ReviewDays(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var got [3]int
	for _, d := range days {
		got[0], got[1], got[2] = got[0]+d.First.Rounds, got[1]+d.Later.Rounds, got[2]+d.Void
	}
	if want := [3]int{first, later, void}; got != want {
		t.Fatalf("first, later, void: got %v, want %v (%+v)", got, want, days)
	}
}

// reviewAgain clears the verdict, as a ruling does, so that the same head is
// reviewed once more.
func reviewAgain(t *testing.T, r *rig) {
	t.Helper()
	b := r.bead(t, 7)
	b.Stage, b.Verdict, b.ReviewSHA, b.BackoffUntil = StPROpen, "", "", 0
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	if err := r.a.store.ClearApprovals(b.ID, r.fk.onlyPR().Head.SHA); err != nil {
		t.Fatal(err)
	}
	r.tick(t)
}

func TestReviewReportCountsAReviewOfTheSameHead(t *testing.T) {
	r := newRig(t, "auto-merge")
	openedPR(t, r)
	r.tick(t)
	wantRounds(t, r, 1, 0, 0)
	reviewAgain(t, r)
	wantRounds(t, r, 1, 1, 0)
}

func TestReviewReportQuorum(t *testing.T) {
	for name, second := range map[string]string{
		"approved": `{"verdict":"APPROVE","summary":"ok"}`,
		"refused":  `{"verdict":"REQUEST_CHANGES","summary":"fix it"}`,
	} {
		t.Run(name, func(t *testing.T) {
			r, _ := quorumRig(t, []string{"rev-void:openai", "rev-a:claude", "rev-b:gemini"}, quorumMerge)
			r.a.cfg.Governor.GuardedPaths = []string{"o/r:README.md"}
			r.a.cfg.Roles.InOrder = append(r.a.cfg.Roles.InOrder, "reviewer")
			r.a.cfg.Agents["rev-void"].Env = map[string]string{"VERDICT_JSON": `{"verdict":"REQUEST_CHANGES","summary":" "}`}
			r.a.cfg.Agents["rev-b"].Env = map[string]string{"VERDICT_JSON": second}
			openedPR(t, r)
			r.tick(t)
			wantRounds(t, r, 1, 0, 1)
			reviewAgain(t, r)
			wantRounds(t, r, 1, 1, 2)
		})
	}
}
