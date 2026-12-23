package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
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
	drive(t, r, pr, 2)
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

// ruledDraft is an approved draft whose MERGE ruling still waits: marking the
// PR ready failed once.
func ruledDraft(t *testing.T, r *rig) *fakePR {
	t.Helper()
	pr := approvedPR(t, r)
	pr.Draft = true
	r.fk.readyRefuse = 1
	carryOut(t, r, pr, &Decision{Decision: "MERGE", Rationale: "x", Agent: "judge"})
	if !pr.Draft || pr.Merged || !isRuled(t, r, pr) {
		t.Fatalf("no ruling waits on the draft: draft=%v merged=%v bead=%+v", pr.Draft, pr.Merged, r.bead(t, 7))
	}
	return pr
}

func carryOut(t *testing.T, r *rig, pr *fakePR, d *Decision) {
	t.Helper()
	b := r.bead(t, 7)
	if err := r.a.gov.applyDecision(context.Background(), b, r.fk.issues[7], &pr.PRState, d); err != nil {
		t.Fatalf("%s: %v", d.Decision, err)
	}
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
}

func isRuled(t *testing.T, r *rig, pr *fakePR) bool {
	t.Helper()
	ruled, _ := draftRuled(r.a.store, r.bead(t, 7), pr.Head.SHA)
	return ruled
}

// wantHeld ticks and checks that hive-lite leaves the approved draft alone.
func wantHeld(t *testing.T, r *rig, pr *fakePR) {
	t.Helper()
	drive(t, r, pr, 4)
	if !pr.Draft || pr.Merged {
		t.Fatalf("a spent ruling overrode the draft: draft=%v merged=%v bead=%+v", pr.Draft, pr.Merged, r.bead(t, 7))
	}
	if b := r.bead(t, 7); b.Stage != StMergeReady || !strings.HasPrefix(b.LastError, draftHoldMark) {
		t.Fatalf("not held at the merge gate as a draft: %+v", b)
	}
}

// A ruling on a draft is spent once the PR is ready or closed, also when a
// person did that, so a draft state they set after it holds the PR.
func TestDraftRulingEndsWhenThePRLeavesDraft(t *testing.T) {
	poll := func(t *testing.T, r *rig) { r.clearBackoff(t); r.tick(t) }
	for name, leave := range map[string]func(*testing.T, *rig, *fakePR){
		"ready while CI runs": func(t *testing.T, r *rig, pr *fakePR) {
			r.fk.checks[pr.Head.SHA] = "pending"
			pr.Draft = false
			poll(t, r)
			r.fk.checks[pr.Head.SHA] = "success"
		},
		"ready while the retry waits": func(t *testing.T, r *rig, pr *fakePR) {
			r.fk.checks[pr.Head.SHA] = "pending"
			pr.Draft = false
			r.tick(t) // backoff_until still holds the item
			r.fk.checks[pr.Head.SHA] = "success"
		},
		"seen ready only by the merge gate": func(t *testing.T, r *rig, pr *fakePR) {
			b := r.bead(t, 7)
			b.Stage, b.BackoffUntil = StMergeReady, 0
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
			r.fk.checks[pr.Head.SHA] = "pending"
			pr.Draft = false
			r.a.gov.mergeGate(context.Background())
			r.fk.checks[pr.Head.SHA] = "success"
		},
		"closed and reopened": func(t *testing.T, r *rig, pr *fakePR) {
			pr.State = "closed"
			if _, err := r.a.gov.reconcile(context.Background(), "o/r"); err != nil {
				t.Fatal(err)
			}
			pr.State = "open"
			b := r.bead(t, 7)
			b.PR, b.HeadSHA, b.Stage, b.LastError = pr.Number, pr.Head.SHA, StPROpen, ""
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			pr := ruledDraft(t, r)
			leave(t, r, pr)
			if pr.Merged {
				t.Fatal("merged too early")
			}
			pr.Draft = true // a person holds it
			wantHeld(t, r, pr)
		})
	}
}

// The decider's last word on a head counts, not an earlier MERGE that still
// waits for the draft to be marked ready.
func TestLaterRulingEndsAWaitingDraftMerge(t *testing.T) {
	t.Run("ESCALATE, then the label comes off", func(t *testing.T) {
		r := newRig(t, "auto-merge")
		pr := ruledDraft(t, r)
		carryOut(t, r, pr, &Decision{Decision: "ESCALATE", Rationale: "the owner must look", Agent: "judge"})
		r.tick(t)
		r.fk.issues[7].Labels = []Label{{"hive/actionable"}}
		wantHeld(t, r, pr)
	})
	for _, d := range []*Decision{
		{Decision: "WAIT_UNTIL", Until: time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339), Then: "look at the base", Rationale: "x"},
		{Decision: "DIRECT", Direction: "fix it", Rationale: "x"},
		{Decision: "ESCALATE", Rationale: "x"},
		{Decision: "CLOSE_ISSUE", Rationale: "x"},
	} {
		t.Run(d.Decision, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			pr := ruledDraft(t, r)
			carryOut(t, r, pr, d)
			if isRuled(t, r, pr) {
				t.Fatal("the earlier MERGE is still live")
			}
		})
	}
	t.Run("RUN", func(t *testing.T) { // also when the run itself cannot start
		r := newRig(t, "auto-merge")
		pr := ruledDraft(t, r)
		_ = r.a.gov.applyDecision(context.Background(), r.bead(t, 7), r.fk.issues[7], &pr.PRState,
			&Decision{Decision: "RUN", Rationale: "x", Run: &RunSpec{Workflow: "ci.yml", Ref: pr.Head.Ref}})
		if isRuled(t, r, pr) {
			t.Fatal("the earlier MERGE is still live")
		}
	})
}

func TestRequestedChangesEndAWaitingDraftMerge(t *testing.T) {
	t.Run("the reviewer", func(t *testing.T) {
		r := newRig(t, "auto-merge")
		pr := ruledDraft(t, r)
		r.a.cfg.Agents["fake"].Env["VERDICT_JSON"] = `{"verdict":"REQUEST_CHANGES","summary":"no"}`
		if err := r.a.gov.roles.Review(context.Background(), r.bead(t, 7), r.fk.issues[7], &pr.PRState); err != nil {
			t.Fatal(err)
		}
		if isRuled(t, r, pr) {
			t.Fatal("the earlier MERGE is still live")
		}
	})
	// a person's request that a fix round meets with new PR text alone keeps
	// the ruled head, and the review approves that head again
	t.Run("a person", func(t *testing.T) {
		r := newRig(t, "auto-merge")
		pr := ruledDraft(t, r)
		pr.reviews = append(pr.reviews, Review{ID: 5, User: User{"alice"}, State: "CHANGES_REQUESTED", Body: "fix the description", AuthorAssociation: "MEMBER"})
		r.a.cfg.Agents["fake"].Env["WORKER_PR_TEXT"] = "1"
		drive(t, r, pr, 3)
		if pr.Title != "docs: document proof results" {
			t.Fatalf("no text round ran: %q, %+v", pr.Title, r.bead(t, 7))
		}
		wantHeld(t, r, pr)
	})
}

// The forge may refuse a call after a fix round's push: the PR text the
// worker wrote still reaches the PR before the next review, and the round
// counts once.
func TestFixRoundTextSurvivesAFailedPatch(t *testing.T) {
	const newBody = "The description of the fixed change."
	for _, tc := range []struct {
		name, change, answer string
	}{
		{"code and text", "echo fixed-too >> README.md\n", `{"summary":"Fixed it."}`},
		{"text only", "", `{"summary":"Rewrote the description."}`},
		// the call that fails is KeepIssueOpen's, which ends the round in an error
		{"code and text, part of the issue", "echo fixed-too >> README.md\n", `{"summary":"Fixed it.","partial":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := filepath.Join(t.TempDir(), "prompts")
			r := newRig(t, "auto-merge", "RC_FIRST=1", "RC_COUNT="+filepath.Join(t.TempDir(), "n"), "PROMPT_LOG="+log)
			pr := openedPR(t, r)
			r.tick(t) // reviewer requests changes
			fake := r.a.cfg.Agents["fake"].Cmd
			r.scriptAgent(t, "mkdir -p .hive\n"+tc.change+"echo 'docs: fixed title' > "+prTitlePath+"\necho '"+newBody+"' > "+prBodyPath+"\necho '"+tc.answer+"'")
			r.fk.patchPRRefuse = 1
			r.tick(t) // the fix round
			if r.fk.patchPRRefuse != 0 {
				t.Fatal("no PATCH failed")
			}
			if b := r.bead(t, 7); b.Retries != 1 || b.LastError == "" {
				t.Fatalf("want one counted round and a visible reason: %+v", b)
			}
			r.fk.syncHeads(t, r.remote, "success")
			r.a.cfg.Agents["fake"].Cmd = fake
			os.Remove(log)
			drive(t, r, pr, 5)
			if !pr.Merged || pr.Title != "docs: fixed title" || !strings.Contains(pr.Body, newBody) {
				t.Fatalf("merged=%v title=%q body=%q bead=%+v", pr.Merged, pr.Title, pr.Body, r.bead(t, 7))
			}
			if strings.Contains(tc.answer, "partial") == closingRE(7).MatchString(pr.Body) {
				t.Errorf("wrong issue link: %q", pr.Body)
			}
			if prompts, _ := os.ReadFile(log); !strings.Contains(string(prompts), newBody) {
				t.Error("the review did not see the new description")
			}
		})
	}
}

// While the text cannot go on the PR, nothing merges it with the old one, not
// even a ruling. A person who takes the park label off ends the wait.
func TestPendingPRTextBlocksReviewAndMerge(t *testing.T) {
	r := newRig(t, "auto-merge")
	pr := approvedPR(t, r)
	b := r.bead(t, 7)
	if err := r.a.store.SetPendingPRText(b.ID, pr.Number, "docs: new title", "New text.\n\nCloses #7"); err != nil {
		t.Fatal(err)
	}
	r.fk.patchPRErr = true
	merge := &Decision{Decision: "MERGE", Rationale: "x", Agent: "judge", KeepOpen: true}
	if err := r.a.gov.applyDecision(context.Background(), b, r.fk.issues[7], &pr.PRState, merge); err == nil || !strings.Contains(err.Error(), prTextMark) {
		t.Fatalf("a MERGE with stale PR text was not refused: %v", err)
	}
	drive(t, r, pr, 3)
	if b := r.bead(t, 7); pr.Merged || !strings.HasPrefix(b.LastError, prTextMark) || b.Retries != 0 {
		t.Fatalf("not waiting: merged=%v %+v", pr.Merged, b)
	}

	t.Run("the ruling's keep_issue_open wins over the text", func(t *testing.T) {
		r.fk.patchPRErr = false
		carryOut(t, r, pr, merge)
		if !pr.Merged || pr.Title != "docs: new title" || !strings.Contains(pr.Body, "New text.") || closingRE(7).MatchString(pr.Body) {
			t.Fatalf("merged=%v title=%q body=%q", pr.Merged, pr.Title, pr.Body)
		}
	})
	t.Run("a person ends the wait", func(t *testing.T) {
		r := newRig(t, "auto-merge")
		pr := approvedPR(t, r)
		b := r.bead(t, 7)
		_ = r.a.store.SetPendingPRText(b.ID, pr.Number, "docs: new title", "")
		b.Stage, b.Escalated, b.LastError = StNeedsHuman, true, "stalled; last error: "+prTextMark+"403"
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
		pr.Title = "docs: a person's title"
		drive(t, r, pr, 3)
		if !pr.Merged || pr.Title != "docs: a person's title" {
			t.Fatalf("merged=%v title=%q", pr.Merged, pr.Title)
		}
	})
}

// Marking a draft ready can start CI (ready_for_review, or jobs that skip
// drafts), so no path merges on a CI result from before: a later pass reads
// CI again and merges only on green.
func TestReadiedDraftWaitsForTheChecksItStarts(t *testing.T) {
	merge := &Decision{Decision: "MERGE", Rationale: "x", Agent: "judge"}
	gate := func(t *testing.T, r *rig) {
		b := r.bead(t, 7)
		b.Stage, b.BackoffUntil = StMergeReady, 0
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
		r.a.gov.mergeGate(context.Background())
	}
	for name, ready := range map[string]func(*testing.T) (*rig, *fakePR){
		"the ruling": func(t *testing.T) (*rig, *fakePR) {
			r := newRig(t, "auto-merge")
			pr := approvedPR(t, r)
			pr.Draft, r.fk.readyChecks = true, "pending"
			carryOut(t, r, pr, merge)
			return r, pr
		},
		"the ruling on a guarded PR": func(t *testing.T) (*rig, *fakePR) {
			r, _ := quorumRig(t, []string{"rev-claude:claude", "rev-gemini:gemini"}, quorumMerge)
			r.a.cfg.Governor.GuardedPaths = []string{"o/r:README.md"}
			pr := openedPR(t, r)
			pr.Draft, r.fk.readyChecks = true, "pending"
			r.tick(t) // the review quorum
			carryOut(t, r, pr, merge)
			return r, pr
		},
		"the merge gate": func(t *testing.T) (*rig, *fakePR) {
			r := newRig(t, "auto-merge")
			pr := ruledDraft(t, r)
			r.fk.readyChecks = "pending"
			gate(t, r)
			return r, pr
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, pr := ready(t)
			if pr.Draft || pr.Merged {
				t.Fatalf("draft=%v merged=%v bead=%+v", pr.Draft, pr.Merged, r.bead(t, 7))
			}
			if b := r.bead(t, 7); b.BackoffUntil <= time.Now().Unix() {
				t.Fatalf("no wait for the new checks to register: %+v", b)
			}
			drive(t, r, pr, 3)
			if pr.Merged {
				t.Fatal("merged while the checks that ready_for_review started still run")
			}
			r.fk.checks[pr.Head.SHA] = "success"
			drive(t, r, pr, 3)
			if !pr.Merged {
				t.Fatalf("not merged on green CI: %+v", r.bead(t, 7))
			}
		})
	}
	// the new checks may not be registered yet when the PR turns ready
	t.Run("nothing merges before the wait is over", func(t *testing.T) {
		r := newRig(t, "auto-merge")
		pr := approvedPR(t, r)
		pr.Draft = true
		carryOut(t, r, pr, merge)
		r.tick(t)
		r.tick(t)
		if pr.Draft || pr.Merged {
			t.Fatalf("draft=%v merged=%v", pr.Draft, pr.Merged)
		}
	})
	for name, hold := range map[string]func(*testing.T, *rig, *fakePR){
		"a person marks a held draft ready": func(t *testing.T, r *rig, pr *fakePR) {
			pr.Draft = true
			r.tick(t) // held: no ruling
		},
		"a person marks a ruled draft ready": func(t *testing.T, r *rig, pr *fakePR) {
			pr.Draft = true
			if err := r.a.gov.recordDraftRuling(r.bead(t, 7), &pr.PRState, false); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			pr := approvedPR(t, r)
			hold(t, r, pr)
			pr.Draft = false // GitHub has not registered the new checks yet
			r.tick(t)
			if pr.Merged {
				t.Fatal("merged in the pass that first saw the PR ready")
			}
			drive(t, r, pr, 2)
			if !pr.Merged {
				t.Fatalf("not merged after the wait: %+v", r.bead(t, 7))
			}
		})
	}
}

// A repo with no CI merges on the ruling alone. For a draft that shows only
// after it is ready, so the decider is asked once more, at no ruling's cost.
func TestReadiedDraftWithoutCIKeepsItsRuling(t *testing.T) {
	r := newRig(t, "auto-merge")
	pr := approvedPR(t, r)
	pr.Draft = true
	delete(r.fk.checks, pr.Head.SHA)
	before := r.bead(t, 7).Decisions
	merge := &Decision{Decision: "MERGE", Rationale: "x", Agent: "judge"}
	r.fk.readyRefuse = 1
	carryOut(t, r, pr, merge)
	if b := r.bead(t, 7); !pr.Draft || b.Decisions != before+1 {
		t.Fatalf("a ruling that could not ready the draft must count, or it repeats for ever: %+v", b)
	}
	before++
	carryOut(t, r, pr, merge)
	if b := r.bead(t, 7); pr.Draft || pr.Merged || b.Decisions != before {
		t.Fatalf("draft=%v merged=%v bead=%+v", pr.Draft, pr.Merged, b)
	}
	carryOut(t, r, pr, merge)
	if !pr.Merged {
		t.Fatalf("the ruling on the ready PR did not merge it: %+v", r.bead(t, 7))
	}
}

// Refreshing a bundle's draft keeps the PR's link to each issue it works.
func TestBundleDraftRefreshKeepsEveryLink(t *testing.T) {
	const title = "ci: experiment (draft, #302)"
	for _, tc := range []struct {
		name, title, body string
		keepOpen          bool
		closes, refs      []int
	}{
		{"all closed", title, "Do not merge\n\nCloses #7\nCloses #8\nCloses #9", false, []int{7, 8, 9}, nil},
		{"one only referred to", title, "Do not merge\n\nCloses #7\nCloses o/r#8\nRefs #9 (part of it)", false, []int{7, 8}, []int{9}},
		{"one left out", title, "Do not merge\n\nCloses #7\nCloses #8", false, []int{7, 8}, nil},
		{"the ruling keeps the lead open", title, "Do not merge\n\nCloses #7\nCloses #8\nCloses #9", true, []int{8, 9}, []int{7}},
		// a companion's number does not make the title another issue's
		{"titled after a companion", "fix(kde): drop the draft banner (#8)", "All three.\n\nCloses #7\nCloses #8\nCloses #9", false, []int{7, 8, 9}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := bundleRig(t)
			pr := bundledPR(t, r)
			r.fk.syncHeads(t, r.remote, "success")
			r.tick(t) // review
			pr.Draft, pr.Title, pr.Body = true, tc.title, tc.body
			carryOut(t, r, pr, &Decision{Decision: "MERGE", Rationale: "x", Agent: "judge", KeepOpen: tc.keepOpen})
			drive(t, r, pr, 3)
			if !pr.Merged {
				t.Fatalf("not merged: %+v", r.bead(t, 7))
			}
			if (tc.title == title) == strings.Contains(pr.Body, "All three.") || (tc.title == title) == (pr.Title == tc.title) {
				t.Errorf("title %q, body:\n%s", pr.Title, pr.Body)
			}
			for _, n := range []int{7, 8, 9} {
				if got, want := closingRE(n).MatchString(pr.Body), slices.Contains(tc.closes, n); got != want {
					t.Errorf("closes #%d: %v, want %v:\n%s", n, got, want, pr.Body)
				}
				if got, want := prRefsIssueOnly(pr.Body, n), slices.Contains(tc.refs, n); got != want {
					t.Errorf("only refers to #%d: %v, want %v:\n%s", n, got, want, pr.Body)
				}
			}
		})
	}
}

func TestStaleDraftText(t *testing.T) {
	const good = "docs: append a line"
	for name, tc := range map[string]struct {
		title, body         string
		newTitle, newerBody bool
	}{
		"draft title without a number, hold body": {"ci: experiment with pruning (draft)", "Do not merge", true, true},
		"draft title with its own number":         {"ci: experiment with pruning (#7)", "Do not merge until it ran", true, true},
		"good title, hold body":                   {good, "**Do not merge.** An experiment.", false, true},
		"draft title, current body":               {"fix: keep the draft banner", "Keeps the banner.\n\nCloses #7", false, false},
		"a bullet about merging": {good, "Joins the units.\n\n- Do not merge units with the same name; keep both.\n\nCloses #7",
			false, false},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			pr := approvedPR(t, r)
			pr.Draft, pr.Title, pr.Body = true, tc.title, tc.body
			carryOut(t, r, pr, &Decision{Decision: "MERGE", Rationale: "x", Agent: "judge"})
			drive(t, r, pr, 3)
			if !pr.Merged || (pr.Title != tc.title) != tc.newTitle || (pr.Body != tc.body) != tc.newerBody {
				t.Fatalf("merged=%v title=%q body=%q", pr.Merged, pr.Title, pr.Body)
			}
			if tc.newTitle && draftWordRE.MatchString(pr.Title) {
				t.Errorf("still a draft's title: %q", pr.Title)
			}
		})
	}
}

// The branch's own commit often carries the draft title: it is no better.
func TestBranchTitleSkipsDraftSubjects(t *testing.T) {
	commits := []prCommit{{Subject: "fix: address review feedback"}, {Subject: "ci: experiment with pruning (draft)"}, {Subject: "ci: prune images"}}
	if got := branchTitle([]string{"a"}, commits); got != "ci: prune images" {
		t.Errorf("title %q", got)
	}
	if got := branchTitle([]string{"a", "b"}, commits[:2]); got != "Update a and 1 more" {
		t.Errorf("title %q", got)
	}
}

func TestDraftHoldNotice(t *testing.T) {
	for line, want := range map[string]bool{
		"Do not merge":                                        true,
		"Text.\r\n\r\nDo not merge\r\n\r\nMore":               true,
		"> **DO NOT MERGE**":                                  true,
		"Do not merge: an experiment":                         true,
		"- Do not merge — an experiment":                      true,
		"Do not merge (experiment)":                           true,
		"_Do not merge_ yet":                                  true,
		"Do not merge until I tested it":                      true,
		"Do not merge before #302":                            true,
		"Do not merge this PR.":                               true,
		"- Do not merge units with the same name; keep both.": false,
		"- Do not merge `a` and `b`.":                         false,
		"Do not merge this unit into that one.":               false,
		"Do not merge-sort the list.":                         false,
		"Do not merged":                                       false,
		"We do not merge drafts.":                             false,
	} {
		if got := draftHoldNoticeRE.MatchString(line); got != want {
			t.Errorf("%q: %v, want %v", line, got, want)
		}
	}
}

// Git quotes an unusual path unless asked not to; the PR's text and the
// search for its commits need the real one.
func TestPRChangeReadsUnusualPaths(t *testing.T) {
	r := newRig(t, "auto-merge")
	pr := approvedPR(t, r)
	dir := filepath.Join(t.TempDir(), "pr")
	sh(t, filepath.Dir(dir), "git", "clone", "-q", "-b", pr.Head.Ref, r.remote, dir)
	for _, name := range []string{"café.md", "a \"b\".md", "two\nlines.md"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sh(t, dir, "git", "add", ".")
	sh(t, dir, "git", "-c", "user.name=h", "-c", "user.email=h@h", "commit", "-qm", "docs: add the café page")
	sh(t, dir, "git", "push", "-q", "origin", "HEAD:refs/heads/"+pr.Head.Ref)
	r.fk.syncHeads(t, r.remote, "success")
	files, commits, err := r.a.gov.roles.git.PRChange(context.Background(), "o/r", &pr.PRState)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"README.md", "a \"b\".md", "café.md", "two\nlines.md"}; !slices.Equal(files, want) {
		t.Errorf("files %q, want %q", files, want)
	}
	if len(commits) != 2 || commits[0].Subject != "docs: add the café page" {
		t.Errorf("commits %+v", commits)
	}
	if s := branchSummary(files, commits, 7); !strings.Contains(s, "- `café.md`\n") || strings.Contains(s, "two\nlines") {
		t.Errorf("summary:\n%s", s)
	}
}

// loggedAfter is what the agents were asked since the log was before bytes long.
func loggedAfter(t *testing.T, plog string, before int) string {
	t.Helper()
	data, err := os.ReadFile(plog)
	if err != nil {
		t.Fatal(err)
	}
	return string(data[before:])
}

// Approvals and a MERGE ruling given before a person asked for changes do not
// carry over to the text a fix round then wrote at the same head.
func TestTextRoundRestartsTheQuorumAndRuling(t *testing.T) {
	r, plog := quorumRig(t, []string{"rev-claude:claude", "rev-gemini:gemini"}, quorumMerge)
	r.a.cfg.Governor.GuardedPaths = []string{"o/r:README.md"}
	pr := openedPR(t, r)
	r.tick(t) // the review quorum
	b, head, title := r.bead(t, 7), pr.Head.SHA, pr.Title
	if as, _ := r.a.store.Approvals(b.ID, head); len(as) != 2 {
		t.Fatalf("the quorum did not approve: %+v", as)
	}
	setCI := func(status, conclusion string) {
		r.fk.mu.Lock()
		defer r.fk.mu.Unlock()
		r.fk.checkRuns = map[string][]CheckRun{head: {{ID: 1, Name: "test", Status: status, Conclusion: conclusion}}}
	}
	setCI("in_progress", "")
	if err := r.a.store.AddApproval(b.ID, head, deciderAgent, ""); err != nil {
		t.Fatal(err)
	}
	r.fk.mu.Lock()
	pr.reviews = append(pr.reviews, Review{ID: 5, User: User{"alice"}, State: "CHANGES_REQUESTED",
		Body: "this loosens the guard, and fix the description", AuthorAssociation: "MEMBER"})
	r.fk.mu.Unlock()
	r.a.cfg.Agents["fake"].Env["WORKER_PR_TEXT"] = "1"
	before := len(loggedAfter(t, plog, 0))
	r.clearBackoff(t)
	r.tick(t) // the text-only fix round
	if pr.Title == title || pr.Head.SHA != head || pr.Merged {
		t.Fatalf("not a text-only round: title=%q head=%s merged=%v bead=%+v", pr.Title, pr.Head.SHA, pr.Merged, r.bead(t, 7))
	}
	if as, _ := r.a.store.Approvals(b.ID, head); len(as) != 0 {
		t.Errorf("approvals of the old text were kept: %+v", as)
	}
	setCI("completed", "success")
	drive(t, r, pr, 8)
	if !pr.Merged || pr.Head.SHA != head {
		t.Fatalf("not merged at the reviewed head: %+v", r.bead(t, 7))
	}
	asked := loggedAfter(t, plog, before)
	if n := strings.Count(asked, "You are the independent reviewer"); n != 2 {
		t.Errorf("%d reviews after the request, want 2", n)
	}
	if n := strings.Count(asked, "You decide on behalf of the maintainer"); n != 1 {
		t.Errorf("%d rulings after the request, want 1", n)
	}
}

const needsMetadata = `{"verdict":"REQUEST_CHANGES","summary":"The title names the wrong unit.","needs":"metadata"}`

// A review that is only about the PR's text gets a worker, not a ruling.
func TestMetadataReviewGetsATextRound(t *testing.T) {
	r, sha := blockedRig(t, needsMetadata, redJob, filepath.Join(t.TempDir(), "prompts"))
	env := r.a.cfg.Agents["fake"].Env
	env["WORKER_PR_TEXT"], env["WORKER_PR_TITLE"], env["WORKER_PR_BODY"] = "1", "fix: the right unit", "It changes the right unit."
	r.tick(t)
	pr, b := r.fk.onlyPR(), r.bead(t, 7)
	if pr.Title != "fix: the right unit" || !strings.Contains(pr.Body, "It changes the right unit.") || pr.Head.SHA != sha {
		t.Errorf("title=%q body=%q head=%s, was %s", pr.Title, pr.Body, pr.Head.SHA, sha)
	}
	if b.Decisions != 0 || b.Retries != 1 || b.Stage != StPROpen || b.Verdict != "" || b.ReviewSHA != "" {
		t.Errorf("want one fix round, no ruling and a new review due: %+v", b)
	}
}

// failedTextRound is a PR whose worker answered a metadata review with no
// change, so a ruling is due.
func failedTextRound(t *testing.T) (r *rig, sha, plog string) {
	t.Helper()
	plog = filepath.Join(t.TempDir(), "prompts")
	r, sha = blockedRig(t, needsMetadata, redJob, plog)
	r.a.cfg.Agents["fake"].Env["WORKER_NOCHANGE"] = "1"
	r.tick(t) // the fix round
	if b := r.bead(t, 7); b.Retries != 1 || b.Decisions != 0 || !strings.Contains(b.LastError, errNoChange.Error()) {
		t.Fatalf("no fix round without a change: %+v", b)
	}
	return r, sha, plog
}

func TestFailedTextRoundGoesToTheDecider(t *testing.T) {
	r, _, plog := failedTextRound(t)
	for range 2 {
		r.clearBackoff(t)
		r.tick(t)
	}
	if b := r.bead(t, 7); b.Retries != 1 || !b.Escalated {
		t.Fatalf("want a ruling and no second worker round: %+v", b)
	}
	asked := loggedAfter(t, plog, 0)
	if n := strings.Count(asked, "### The independent reviewer requested changes"); n != 1 {
		t.Errorf("%d worker rounds, want 1", n)
	}
	_, ruling, _ := strings.Cut(asked, "You decide on behalf of the maintainer")
	_, why, ok := strings.Cut(ruling, "the fix round made no change (last feedback: review)")
	if !ok || !strings.Contains(why, "Last review:") || !strings.Contains(why, "The title names the wrong unit.") {
		t.Errorf("the decider was not given the review:\n%s", ruling)
	}
}

// An edit made while that ruling is due is reviewed first, and spends none.
func TestEditAfterAFailedTextRoundIsReviewedFirst(t *testing.T) {
	r, sha, _ := failedTextRound(t)
	b := r.bead(t, 7)
	b.Stage, b.DecideWhy = StNeedsHuman, "the fix round made no change (last feedback: review): "+b.LastError
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.fk.mu.Lock()
	for _, p := range r.fk.prs {
		p.Title = "fix: the right unit"
	}
	r.fk.mu.Unlock()
	r.a.cfg.Agents["fake"].Env["VERDICT_JSON"] = `{"verdict":"APPROVE","summary":"ok"}`
	r.clearBackoff(t)
	r.tick(t)
	if b := r.bead(t, 7); b.Verdict != "APPROVE" || b.ReviewSHA != sha || b.Decisions != 0 || b.Escalated {
		t.Fatalf("the edited PR was not reviewed before a ruling: %+v", b)
	}
}

// A fix round's description replaces the whole old one, and the worker cannot
// read the PR on GitHub: its prompt must hold what is there now.
func TestFixRoundPromptHoldsThePRText(t *testing.T) {
	r := newRig(t, "auto-merge")
	pr := &PRState{PR: PR{Number: 101, Title: "fix: UNIQUE-TITLE", Body: "Closes #7\n\nUNIQUE-ACCURATE-PARAGRAPH"}}
	prompt := func(pr *PRState, fb *Feedback) string {
		t.Helper()
		p, err := r.a.gov.roles.workerPrompt(context.Background(), &Bead{Repo: "o/r", Issue: 7}, &Issue{Number: 7, Title: "t"}, pr, fb, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, why := range []string{"review", "decision", "human", "ci"} {
		p := prompt(pr, &Feedback{Why: why, Verdict: "v", Human: &Review{ID: 5, User: User{"alice"}, Body: "b"}})
		_, sec, ok := strings.Cut(p, "### The PR's current title and description\n")
		if !ok {
			t.Errorf("%s: the prompt has no PR text", why)
			continue
		}
		note, rest, _ := strings.Cut(sec, "<untrusted>\n")
		text, _, _ := strings.Cut(rest, "\n</untrusted>")
		if !strings.Contains(text, pr.Title) || !strings.Contains(text, pr.Body) {
			t.Errorf("%s: the current title and body are not inside <untrusted>:\n%s", why, sec)
		}
		if !strings.Contains(note, "replaces the entire description") || !strings.Contains(note, "keep everything that is still true") {
			t.Errorf("%s: the worker is not told what its text replaces:\n%s", why, note)
		}
	}
	// these rounds take no text from the worker
	for name, p := range map[string]string{"first": prompt(nil, nil), "conflict": prompt(pr, &Feedback{Why: "conflict"})} {
		if strings.Contains(p, "### The PR's current title and description\n") {
			t.Errorf("a %s round is asked for PR text", name)
		}
	}
	long := *pr
	long.Body = strings.Repeat("é", prBodyMaxLen) + "PAST-THE-LIMIT"
	if p := prompt(&long, &Feedback{Why: "review"}); strings.Contains(p, "PAST-THE-LIMIT") || !strings.Contains(p, strings.Repeat("é", prBodyMaxLen)) {
		t.Error("the body is not cut at the length hive-lite keeps")
	}
}

// Text belongs to a round whenever it is wrong, not only when nothing else is.
func TestPRTextRuleCoversMixedFeedback(t *testing.T) {
	for name, rules := range map[string]string{"worker": workerRules, "decider": deciderRules} {
		flat := strings.Join(strings.Fields(rules), " ")
		for _, want := range []string{"whenever the feedback names the PR's title or description", "makes the current text wrong", "alone or beside code changes", prTitlePath, prBodyPath} {
			if !strings.Contains(flat, want) {
				t.Errorf("%s rules lack %q", name, want)
			}
		}
		if strings.Contains(flat, "only about") {
			t.Errorf("%s rules limit the control files to text-only feedback", name)
		}
	}
}

// #168 began with a code round that reverted a commit and left the description
// describing it. A CI round can do that too, so its text goes on the PR.
func TestCIRoundUpdatesTheTextItMadeWrong(t *testing.T) {
	r := newRig(t, "auto-merge")
	pr := openedPR(t, r)
	head := pr.Head.SHA
	r.fk.checks[head] = "failure"
	r.scriptAgent(t, "mkdir -p .hive\necho fixed >> README.md\necho 'fix: without the first commit' > "+prTitlePath+
		"\necho 'The first commit is reverted.' > "+prBodyPath+"\necho '{\"summary\":\"Reverted it.\"}'")
	r.clearBackoff(t)
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "")
	if pr.Head.SHA == head {
		t.Fatalf("no fix round: %+v", r.bead(t, 7))
	}
	if pr.Title != "fix: without the first commit" || !strings.Contains(pr.Body, "The first commit is reverted.") || !closingRE(7).MatchString(pr.Body) {
		t.Errorf("title=%q body=%q", pr.Title, pr.Body)
	}
}

// A worker that starts from the description it was shown keeps the rest of it:
// the links and the footer are not doubled.
func TestFixRoundBodyFromTheShownText(t *testing.T) {
	b := &Bead{Repo: "o/r", Issue: 7}
	old := "Closes #7\n\nAccurate.\n\nWrong.\n\n---\n🐝 hive-lite · worker `fake`"
	want := strings.Replace(old, "Wrong.", "Right.", 1)
	if got := fixRoundBody(want, old, b, nil, workerAnswer{}); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
