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
	// A repository scan.
	run(intakeIssue, "reviewer", 100, 900, "succeeded", "")

	days, err := st.ReviewDays(now)
	if err != nil {
		t.Fatal(err)
	}
	want := []ReviewDay{{
		Day: "2026-12-25", Repo: "o/r",
		// Items 1, 2, 3 waited 1800-600, 1200-600 and 2400-600 seconds.
		Items: 3, FirstReviewMin: 20, RoundsPerItem: 1.33,
		First:  ReviewCost{Rounds: 3, Sec: 300, Tokens: 3300, Cost: 3},
		Later:  ReviewCost{Rounds: 1, Sec: 100, Tokens: 1100, Cost: 1},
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
