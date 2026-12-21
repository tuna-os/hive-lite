package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// #168: a PR's title, description and draft state must follow its diff, and
// only on PRs hive-lite owns.

func TestGuardedDraftMergesOnItsQuorumAndRuling(t *testing.T) {
	for _, ruledFirst := range []bool{false, true} {
		r, _ := quorumRig(t, []string{"rev-claude:claude", "rev-gemini:gemini"}, quorumMerge)
		r.a.cfg.Governor.GuardedPaths = []string{"o/r:README.md"}
		pr := openedPR(t, r)
		pr.Draft, pr.Body = true, "Do not merge\n\nCloses #7"
		if ruledFirst { // a MERGE before the quorum sends the head to its reviews
			b := r.bead(t, 7)
			if err := r.a.gov.applyDecision(context.Background(), b, nil, &pr.PRState, &Decision{Decision: "MERGE", Rationale: "x", Agent: "judge"}); err != nil {
				t.Fatal(err)
			}
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
			if !pr.Draft || pr.Merged {
				t.Fatalf("one ruling bypassed the quorum: draft=%v merged=%v", pr.Draft, pr.Merged)
			}
		}
		drive(t, r, pr, 8)
		if !pr.Merged || pr.Draft || strings.Contains(pr.Body, "Do not merge") {
			t.Fatalf("ruled first %v: guarded draft: merged=%v draft=%v body=%q bead=%+v", ruledFirst, pr.Merged, pr.Draft, pr.Body, r.bead(t, 7))
		}
		if as, _ := r.a.store.Approvals(beadID("o/r", 7), pr.Head.SHA); len(as) != 3 {
			t.Fatalf("want two reviews and the decider's ruling: %+v", as)
		}
	}
}

func TestDraftWithoutARulingSaysWhyItWaits(t *testing.T) {
	r := newRig(t, "auto-merge")
	pr := approvedPR(t, r)
	pr.Draft = true
	r.tick(t)
	if b := r.bead(t, 7); pr.Merged || b.Stage != StMergeReady || !strings.Contains(b.LastError, "PR #101 is a draft") {
		t.Fatalf("the wait has no visible reason: %+v", b)
	}
	pr.Draft = false // a person marks it ready
	r.tick(t)
	if b := r.bead(t, 7); !pr.Merged || b.LastError != "" {
		t.Fatalf("not merged once ready, or the reason stayed: %+v", b)
	}
}

func TestContributorsDraftIsLeftAlone(t *testing.T) {
	const title, body = "experiment: my fix (draft, #302)", "Do not merge until I test on hardware.\n\nCloses #7"
	for name, disown := range map[string]func(*rig, *fakePR, *Bead){
		"fork":        func(r *rig, pr *fakePR, b *Bead) { pr.Head.Repo.FullName = "alice/r" },
		"branch":      func(r *rig, pr *fakePR, b *Bead) { pr.Head.Ref = "fix-7" },
		"contributor": func(r *rig, pr *fakePR, b *Bead) { b.AuthorAgent = "contributor:alice" },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			pr := approvedPR(t, r)
			b := r.bead(t, 7)
			pr.Draft, pr.Title, pr.Body = true, title, body
			disown(r, pr, b)
			err := r.a.gov.applyDecision(context.Background(), b, r.fk.issues[7], &pr.PRState, &Decision{Decision: "MERGE", Rationale: "x", Agent: "judge"})
			if err == nil || !strings.Contains(err.Error(), "MERGE refused") {
				t.Errorf("a MERGE of a contributor's draft was not refused: %v", err)
			}
			b.Stage, b.Verdict, b.ReviewSHA = StMergeReady, "APPROVE", pr.Head.SHA
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
			r.a.gov.mergeGate(context.Background())
			if !pr.Draft || pr.Merged || pr.Title != title || pr.Body != body {
				t.Fatalf("a contributor's draft was changed: draft=%v merged=%v title=%q body=%q", pr.Draft, pr.Merged, pr.Title, pr.Body)
			}
			if b := r.bead(t, 7); !strings.Contains(b.LastError, "its author") {
				t.Fatalf("the wait has no visible reason: %+v", b)
			}
		})
	}
}

func TestTrackedControlFilesAreNotTheWorkersAnswer(t *testing.T) {
	r := newRig(t, "auto-merge", "RC_FIRST=1", "RC_COUNT="+filepath.Join(t.TempDir(), "review-count"))
	dir := filepath.Join(t.TempDir(), "main")
	sh(t, filepath.Dir(dir), "git", "clone", "-q", r.remote, dir)
	os.MkdirAll(filepath.Join(dir, ".hive"), 0o755)
	os.WriteFile(filepath.Join(dir, prTitlePath), []byte("old leftover title\n"), 0o644)
	os.WriteFile(filepath.Join(dir, prBodyPath), []byte("old leftover body\n"), 0o644)
	sh(t, dir, "git", "add", ".")
	sh(t, dir, "git", "-c", "user.name=h", "-c", "user.email=h@h", "commit", "-qm", "leftovers")
	sh(t, dir, "git", "push", "-q", "origin", "main")

	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	pr := r.fk.onlyPR()
	title, body, head := pr.Title, pr.Body, ""
	r.fk.syncHeads(t, r.remote, "success")
	head = pr.Head.SHA
	r.tick(t) // reviewer requests changes
	r.tick(t) // an ordinary code fix round
	r.fk.syncHeads(t, r.remote, "success")
	if pr.Head.SHA == head {
		t.Fatal("the fix round pushed nothing")
	}
	if pr.Title != title || pr.Body != body {
		t.Fatalf("tracked files the worker never touched became the PR text: title=%q body=%q", pr.Title, pr.Body)
	}
}

func TestFixRoundTextClosesNoOtherIssue(t *testing.T) {
	r := newRig(t, "auto-merge", "RC_FIRST=1", "RC_COUNT="+filepath.Join(t.TempDir(), "review-count"), "WORKER_PR_TEXT=1",
		"WORKER_PR_TITLE=fix: proof (closes #7, fixes tuna-os/ohio#8)",
		"WORKER_PR_BODY=Fixes tuna-os/ohio#7 and fixes https://github.com/o/r/issues/300 and resolves O/R#7")
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	pr := r.fk.onlyPR()
	r.fk.syncHeads(t, r.remote, "success")
	r.tick(t)
	r.tick(t)
	if want := "fix: proof (Refs #7, Refs tuna-os/ohio#8)"; pr.Title != want {
		t.Errorf("title %q, want %q", pr.Title, want)
	}
	if want := "Refs tuna-os/ohio#7 and Refs https://github.com/o/r/issues/300 and resolves #7"; !strings.HasPrefix(pr.Body, want) {
		t.Errorf("body %q, want prefix %q", pr.Body, want)
	}
}

func TestNeutralizeClosing(t *testing.T) {
	for in, want := range map[string]string{
		"Closes #7":                           "Closes #7",
		"closes: o/r#7":                       "closes #7",
		"Fixes GH-7, resolved GH-8":           "Fixes #7, Refs GH-8",
		"fix https://github.com/O/R/issues/7": "fix #7",
		"Fixes https://github.com/x/r/issues/7#issuecomment-1": "Refs https://github.com/x/r/issues/7#issuecomment-1",
		"Fixes x/r#7":                  "Refs x/r#7",
		"Fixed #70":                    "Refs #70",
		"prefixes #8, fixes the proof": "prefixes #8, fixes the proof",
	} {
		if got := neutralizeClosing(in, "o/r", 7); got != want {
			t.Errorf("neutralizeClosing(%q) = %q, want %q", in, got, want)
		}
	}
	if got := neutralizeClosing("Closes #7", "o/r", 0); got != "Refs #7" {
		t.Errorf("no own issue: %q", got)
	}
}

// The gate may carry out a ruling long after it was made: the ruling's
// keep_issue_open must still hold when the stale body had no link.
func TestRuledDraftKeepsItsIssueOpenWhenTheGateReadiesIt(t *testing.T) {
	r := newRig(t, "auto-merge")
	pr := approvedPR(t, r)
	pr.Draft, pr.Body = true, "> Do not merge"
	r.fk.readyRefuse = 1
	r.fk.patchPRErr = true
	b := r.bead(t, 7)
	if err := r.a.gov.applyDecision(context.Background(), b, r.fk.issues[7], &pr.PRState, &Decision{Decision: "MERGE", Rationale: "x", Agent: "judge", KeepOpen: true}); err != nil {
		t.Fatalf("a failed PR edit must leave the ruling to the merge gate: %v", err)
	}
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	if !pr.Draft || pr.Merged || !strings.HasPrefix(b.LastError, draftHoldMark) {
		t.Fatalf("not waiting to retry: draft=%v merged=%v bead=%+v", pr.Draft, pr.Merged, b)
	}
	r.fk.patchPRErr = false
	drive(t, r, pr, 6)
	if !pr.Merged || closingRE(7).MatchString(pr.Body) || !strings.Contains(pr.Body, "Refs #7") {
		t.Fatalf("merged=%v body=%q", pr.Merged, pr.Body)
	}
}
