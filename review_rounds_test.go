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
