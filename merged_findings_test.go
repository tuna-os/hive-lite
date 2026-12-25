package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const openFinding = "FINDING-438: the map is written before it is made"

// reviewedWithFindings: the PR of issue #7 is reviewed with REQUEST_CHANGES.
func reviewedWithFindings(t *testing.T, plog string) (*rig, *fakePR) {
	t.Helper()
	r := withDecider(newRig(t, "auto-merge", "PROMPT_LOG="+plog,
		`VERDICT_JSON={"verdict":"REQUEST_CHANGES","summary":"`+openFinding+`"}`))
	grace := nextPartGrace
	nextPartGrace = 0
	t.Cleanup(func() { nextPartGrace = grace })
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success")
	r.tick(t)
	if b := r.bead(t, 7); b.Verdict != "REQUEST_CHANGES" {
		t.Fatalf("not reviewed: %+v", b)
	}
	return r, r.fk.onlyPR()
}

func followUpIssues(r *rig) (out []*Issue) {
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	for _, is := range r.fk.issues {
		if followUpFpRE.MatchString(is.Body) {
			out = append(out, is)
		}
	}
	return out
}

// nextRoundOnFindings: the merged PR's findings go to a worker, without a ruling.
func nextRoundOnFindings(t *testing.T, r *rig, pr *fakePR, plog string) {
	t.Helper()
	before, rulings := r.bead(t, 7), roleRuns(t, r, "decider")
	if err := os.WriteFile(plog, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	r.setPR(func() { pr.Merged, pr.State, r.fk.inQueue[pr.Number] = true, "closed", false })
	var b *Bead
	for range 5 {
		r.clearBackoff(t)
		r.tick(t)
		if b = r.bead(t, 7); b.PR != 0 && b.PR != pr.Number {
			break
		}
	}
	if b.PR == 0 || b.PR == pr.Number || b.Escalated {
		t.Fatalf("no follow-up PR: %+v", b)
	}
	if n := roleRuns(t, r, "decider") - rulings; n != 0 || b.Decisions != before.Decisions || b.MergedOpenRounds != before.MergedOpenRounds {
		t.Fatalf("%d decider runs, decisions %d, merged open rounds %d: %+v", n, b.Decisions, b.MergedOpenRounds, b)
	}
	prompts, err := os.ReadFile(plog)
	if err != nil {
		t.Fatal(err)
	}
	first, _, _ := strings.Cut(string(prompts), "\n=====\n")
	for _, want := range []string{openFinding, "still apply", "## Objective"} {
		if !strings.Contains(first, want) {
			t.Fatalf("the worker's prompt lacks %q:\n%s", want, first)
		}
	}
	if b.MergedFindings != "" {
		t.Fatalf("the findings stay after their PR is open: %q", b.MergedFindings)
	}
	if f := followUpIssues(r); len(f) != 0 {
		t.Fatalf("a follow-up issue for an open issue: %+v", f[0])
	}
}

func TestMergedWithFindingsIssueOpen(t *testing.T) {
	t.Run("merged by hand", func(t *testing.T) {
		plog := filepath.Join(t.TempDir(), "prompts")
		r, pr := reviewedWithFindings(t, plog)
		nextRoundOnFindings(t, r, pr, plog)
	})
	t.Run("the fix round's push was refused: the PR was queued", func(t *testing.T) {
		plog := filepath.Join(t.TempDir(), "prompts")
		r, pr := reviewedWithFindings(t, plog)
		hook := filepath.Join(r.remote, "hooks", "pre-receive")
		if err := os.WriteFile(hook, []byte("#!/bin/sh\necho 'branch is queued for merging cannot be updated' >&2\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		r.setPR(func() { r.fk.inQueue[pr.Number] = true })
		r.clearBackoff(t)
		r.tick(t)
		if b := r.bead(t, 7); !queued(b, pr.Head.SHA) {
			t.Fatalf("the push was not refused: %+v", b)
		}
		if err := os.Remove(hook); err != nil {
			t.Fatal(err)
		}
		nextRoundOnFindings(t, r, pr, plog)
	})
}

func TestMergedWithFindingsIssueClosed(t *testing.T) {
	r, pr := reviewedWithFindings(t, filepath.Join(t.TempDir(), "prompts"))
	rulings := roleRuns(t, r, "decider")
	r.setPR(func() {
		pr.Merged, pr.State = true, "closed"
		r.fk.closed[7] = "completed"
	})
	for range 4 {
		r.clearBackoff(t)
		r.tick(t)
	}
	filed := followUpIssues(r)
	if len(filed) != 1 {
		t.Fatalf("%d follow-up issues, want 1: %+v", len(filed), r.bead(t, 7))
	}
	for _, want := range []string{openFinding, pr.HTMLURL} {
		if !strings.Contains(filed[0].Body, want) {
			t.Fatalf("the follow-up lacks %q:\n%s", want, filed[0].Body)
		}
	}
	if !hasLabel(filed[0].Labels, r.a.cfg.Intake.Actionable) {
		t.Fatalf("not actionable: %+v", filed[0].Labels)
	}
	if n := roleRuns(t, r, "decider") - rulings; n != 0 {
		t.Fatalf("%d decider runs", n)
	}
	// A restart between the filing and the save of the item: the issue's marker holds.
	b := r.bead(t, 7)
	b.Verdict, b.ReviewSHA, b.VerdictBody = "REQUEST_CHANGES", pr.Head.SHA, openFinding
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	if _, err := r.a.store.db.Exec(`DELETE FROM follow_ups`); err != nil {
		t.Fatal(err)
	}
	r.tick(t)
	if n := len(followUpIssues(r)); n != 1 {
		t.Fatalf("%d follow-up issues after a restart", n)
	}
}

func TestMergedApprovedFilesNothing(t *testing.T) {
	for _, closed := range []bool{false, true} {
		t.Run(map[bool]string{false: "issue open", true: "issue closed"}[closed], func(t *testing.T) {
			r := withDecider(newRig(t, "auto-merge"))
			grace := nextPartGrace
			nextPartGrace = 0
			t.Cleanup(func() { nextPartGrace = grace })
			pr := approvedPR(t, r)
			rulings := roleRuns(t, r, "decider")
			r.setPR(func() {
				pr.Merged, pr.State = true, "closed"
				if closed {
					r.fk.closed[7] = "completed"
				}
			})
			for range 3 {
				r.clearBackoff(t)
				r.tick(t)
			}
			if f := followUpIssues(r); len(f) != 0 {
				t.Fatalf("a follow-up for an approved PR: %+v", f[0])
			}
			b := r.bead(t, 7)
			if b.MergedFindings != "" {
				t.Fatalf("findings on an approved PR: %q", b.MergedFindings)
			}
			if asked := roleRuns(t, r, "decider") > rulings; asked == closed {
				t.Fatalf("decider asked = %v with the issue closed = %v: %+v", asked, closed, b)
			}
		})
	}
}
