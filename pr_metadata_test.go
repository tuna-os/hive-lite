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

// scriptAgent makes every agent run from here on the given shell script.
func (r *rig) scriptAgent(t *testing.T, script string) {
	t.Helper()
	agent := filepath.Join(t.TempDir(), "agent.sh")
	if err := os.WriteFile(agent, []byte("#!/bin/sh\ncat >/dev/null\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	r.a.cfg.Agents["fake"].Cmd = []string{agent}
}

// headFiles lists the files ref tracks in the remote.
func headFiles(t *testing.T, r *rig, ref string) string {
	t.Helper()
	return "\n" + sh(t, r.remote, "git", "ls-tree", "-r", "--name-only", ref)
}

// A control file committed to a PR's branch (before stage dropped them) can
// be removed by a fix round, alone or beside other edits.
func TestFixRoundRemovesCommittedControlFile(t *testing.T) {
	for _, tc := range []struct{ name, change, readme string }{
		{"only the deletion", "", ""},
		{"with a code change", "echo fixed-too >> README.md", "fixed-too"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, "auto-merge", "RC_FIRST=1", "RC_COUNT="+filepath.Join(t.TempDir(), "n"))
			r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
			r.tick(t)
			pr := r.fk.onlyPR()
			dir := filepath.Join(t.TempDir(), "pr")
			sh(t, filepath.Dir(dir), "git", "clone", "-q", "-b", pr.Head.Ref, r.remote, dir)
			if err := os.WriteFile(filepath.Join(dir, prBodyPath), []byte("stray body\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			sh(t, dir, "git", "add", ".")
			sh(t, dir, "git", "-c", "user.name=h", "-c", "user.email=h@h", "commit", "-qm", "stray")
			sh(t, dir, "git", "push", "-q", "origin", pr.Head.Ref)
			r.fk.syncHeads(t, r.remote, "success")
			title, body := pr.Title, pr.Body
			r.tick(t) // reviewer requests changes

			r.scriptAgent(t, "rm "+prBodyPath+"\n"+tc.change+"\necho '{\"summary\":\"Removed the leftover control file.\"}'")
			r.tick(t) // the fix round
			if files := headFiles(t, r, pr.Head.Ref); strings.Contains(files, "\n"+prBodyPath+"\n") {
				t.Errorf("the deletion was not pushed; the PR head holds:%s", files)
			}
			if readme := sh(t, r.remote, "git", "show", pr.Head.Ref+":README.md"); !strings.Contains(readme, tc.readme) {
				t.Errorf("the code change was not pushed:\n%s", readme)
			}
			if b := r.bead(t, 7); b.Stage != StPROpen || b.LastError != "" {
				t.Errorf("stage=%s err=%q", b.Stage, b.LastError)
			}
			if pr.Title != title || pr.Body != body {
				t.Errorf("the PR text changed: title=%q body=%q", pr.Title, pr.Body)
			}
		})
	}
}

func TestFirstRoundCommitsNoControlFiles(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.scriptAgent(t, "mkdir -p .hive\necho first-round >> README.md\necho 'docs: stray' > "+prTitlePath+"\necho 'stray body' > "+prBodyPath+
		"\necho '{\"summary\":\"Added a line.\"}'")
	r.tick(t)
	pr := r.fk.onlyPR()
	if pr == nil {
		t.Fatalf("no PR: %+v", r.bead(t, 7))
	}
	if readme := sh(t, r.remote, "git", "show", pr.Head.Ref+":README.md"); !strings.Contains(readme, "first-round") {
		t.Errorf("the README change is missing:\n%s", readme)
	}
	if files := headFiles(t, r, pr.Head.Ref); strings.Contains(files, prTitlePath) || strings.Contains(files, prBodyPath) {
		t.Errorf("a control file was committed:%s", files)
	}
}

const resolveReadme = "sed -i '/^<<<<<<< /d;/^=======$/d;/^>>>>>>> /d' README.md\n"

// conflictRound ticks until the PR's branch moves, and checks that it moved
// to a merge of mainTip.
func conflictRound(t *testing.T, r *rig, pr *fakePR, mainTip string) {
	t.Helper()
	oldHead := pr.Head.SHA
	r.fk.conflict = true
	for i := 0; i < 4 && strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)) == oldHead; i++ {
		r.tick(t)
	}
	if ps := parents(t, r.remote, pr.Head.Ref); len(ps) != 2 || ps[0] != oldHead || ps[1] != mainTip {
		t.Fatalf("want a merge commit of %s and %s, got parents %v; bead %+v", oldHead, mainTip, ps, r.bead(t, 7))
	}
}

func TestConflictRoundCommitsNoControlFile(t *testing.T) {
	r := newRig(t, "auto-merge")
	pr := approvedPR(t, r)
	mainTip := r.pushToMain(t, "README.md", "a line someone else landed")
	r.scriptAgent(t, resolveReadme+"mkdir -p .hive\necho 'stray body' > "+prBodyPath+"\necho '{\"summary\":\"Kept both sides.\"}'")
	conflictRound(t, r, pr, mainTip)
	if files := headFiles(t, r, pr.Head.Ref); strings.Contains(files, prBodyPath) {
		t.Errorf("the merge commit holds the control file:%s", files)
	}
}

// A control file the base branch itself added is not the worker's: dropping
// it from the merge would delete it from the base when the PR merges.
func TestMergeKeepsTheBasesOwnControlFile(t *testing.T) {
	for _, conflict := range []bool{false, true} {
		r := newRig(t, "auto-merge")
		pr := approvedPR(t, r)
		mainTip := r.pushToMain(t, prBodyPath, "the base's own file")
		if conflict {
			mainTip = r.pushToMain(t, "README.md", "a line someone else landed")
		}
		conflictRound(t, r, pr, mainTip)
		if files := headFiles(t, r, pr.Head.Ref); !strings.Contains(files, "\n"+prBodyPath+"\n") {
			t.Errorf("conflict %v: the merge dropped the base's file:%s", conflict, files)
		}
	}
}
