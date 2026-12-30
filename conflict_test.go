package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/hive/crux/api"
)

func TestConflictRoundAfterWorkerTimeout(t *testing.T) {
	r := newRig(t, "auto-merge")
	b := &Bead{ID: beadID("o/r", 1), Repo: "o/r"}
	r.a.store.Ensure("o/r", 1, "t", "u")
	run := &Run{ID: "run1", Bead: b.ID, Role: "worker", Agent: "fake", Status: api.StepTimeout}
	if err := errors.Join(r.a.store.StartRun(run), r.a.store.FinishRun(run)); err != nil {
		t.Fatal(err)
	}
	p, err := r.a.roles.workerPrompt(context.Background(), b, &Issue{Number: 1, Title: "t"}, &PRState{PR: PR{Number: 2}}, &Feedback{Why: "conflict", Conflicts: []string{"a.go"}}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(p, "previous attempt hit the run timeout") || strings.Contains(p, "smaller slice") {
		t.Fatalf("conflict round after a timeout:\n%s", p)
	}
}

func TestDeciderMergingGuardedPRResetsConflictRounds(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	r.a.cfg.Governor.GuardedPaths = []string{"o/r:README.md"}
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	pr := r.fk.onlyPR()
	if pr == nil {
		t.Fatal("worker did not open a PR")
	}
	r.fk.syncHeads(t, r.remote, "success")
	b := r.bead(t, 7)
	b.ConflictRounds = 2
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < r.a.cfg.quorumN(); i++ {
		if err := r.a.store.AddApproval(b.ID, pr.Head.SHA, fmt.Sprintf("reviewer-%d", i), fmt.Sprintf("family-%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.a.gov.applyDecision(context.Background(), b, nil, &pr.PRState, &Decision{Decision: "MERGE", Rationale: "Approved.", Agent: "fake"}); err != nil {
		t.Fatal(err)
	}
	if !pr.Merged || b.Stage != StMerged {
		t.Fatalf("guarded PR was not merged: %+v", b)
	}
	if b.ConflictRounds != 0 {
		t.Fatalf("conflict rounds after merge = %d, want 0", b.ConflictRounds)
	}
}

func TestConflictRoundMergesBaseIn(t *testing.T) {
	r := newRig(t, "auto-merge")
	pr := approvedPR(t, r)
	oldHead := pr.Head.SHA
	mainTip := r.pushToMain(t, "README.md", "a line someone else landed")
	r.fk.conflict = true
	for i := 0; i < 4 && strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)) == oldHead; i++ {
		r.tick(t)
	}
	ps := parents(t, r.remote, pr.Head.Ref)
	if len(ps) != 2 || ps[0] != oldHead || ps[1] != mainTip {
		t.Fatalf("want a merge commit of %s and %s, got parents %v", oldHead, mainTip, ps)
	}
	readme := sh(t, r.remote, "git", "show", pr.Head.Ref+":README.md")
	if strings.Contains(readme, "<<<<<<<") || !strings.Contains(readme, "a line someone else landed") {
		t.Fatalf("README after the conflict round:\n%s", readme)
	}
	if b := r.bead(t, 7); b.Stage == StNeedsHuman || b.Escalated {
		t.Fatalf("escalated: %+v", b)
	}
	for _, w := range r.fk.writes {
		if strings.Contains(w, "--force") {
			t.Fatal("force push")
		}
	}
	r.fk.conflict = false
	r.fk.syncHeads(t, r.remote, "success")
	r.tick(t)
	r.tick(t)
	if b := r.bead(t, 7); b.Stage != StMerged {
		t.Fatalf("stage %s, last error %q", b.Stage, b.LastError)
	}
}

func TestConflictInOneTableRowMergesByWord(t *testing.T) {
	const row = "| P-1 | Tiling works | pass | cargo:one | The first proof covers tiling. The last proof covers closing. | none |\n"
	const head = "# Ledger\n\n| ID | What | Status | Tests | Notes | Owner |\n|---|---|---|---|---|---|\n"
	edit := func(old, new string) string { return head + strings.Replace(row, old, new, 1) }
	for _, c := range []struct{ name, ours, theirs, want string }{
		{"different sentences", edit("covers tiling.", "covers tiling. Ours adds this."), edit("cargo:one", "cargo:one, cargo:two"),
			head + strings.Replace(strings.Replace(row, "covers tiling.", "covers tiling. Ours adds this.", 1), "cargo:one", "cargo:one, cargo:two", 1)},
		{"the same words", edit("| pass |", "| partial |"), edit("| pass |", "| fail |"), ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			ctx := context.Background()
			dir := filepath.Join(t.TempDir(), "c")
			sh(t, "", "git", "clone", "-q", r.remote, dir)
			commit := func(branch, text string) {
				if err := os.WriteFile(filepath.Join(dir, "LEDGER.md"), []byte(text), 0o644); err != nil {
					t.Fatal(err)
				}
				sh(t, dir, "git", "add", "-A")
				sh(t, dir, "git", "-c", "user.name=x", "-c", "user.email=x@x", "commit", "-qm", branch)
				sh(t, dir, "git", "push", "-q", "origin", "HEAD:refs/heads/"+branch)
			}
			sh(t, dir, "git", "checkout", "-q", "main")
			commit("main", head+row)
			sh(t, dir, "git", "checkout", "-q", "-b", "pr")
			commit("pr", c.ours)
			sh(t, dir, "git", "checkout", "-q", "main")
			commit("main", c.theirs)
			wt, err := r.a.roles.git.Checkout(ctx, "o/r", "pr", "words")
			if err != nil {
				t.Fatal(err)
			}
			defer wt.Remove()
			conflicts, err := wt.MergeIn(ctx, "main")
			if err != nil {
				t.Fatal(err)
			}
			got, _ := os.ReadFile(filepath.Join(wt.Dir, "LEDGER.md"))
			if c.want == "" {
				if len(conflicts) != 1 || !strings.Contains(string(got), "<<<<<<<") {
					t.Fatalf("a real conflict must stay: %v\n%s", conflicts, got)
				}
				return
			}
			if len(conflicts) != 0 || string(got) != c.want {
				t.Fatalf("conflicts %v\n got %q\nwant %q", conflicts, got, c.want)
			}
		})
	}
}

func TestCleanConflictRoundNeedsNoAgent(t *testing.T) {
	r := newRig(t, "auto-merge")
	pr := approvedPR(t, r)
	oldHead := pr.Head.SHA
	mainTip := r.pushToMain(t, "OTHER.md", "unrelated")
	r.fk.conflict = true
	count := func() int {
		rs, _ := r.a.store.Runs(1000)
		return len(rs)
	}
	before := count()
	for i := 0; i < 4 && strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)) == oldHead; i++ {
		r.tick(t)
	}
	if ps := parents(t, r.remote, pr.Head.Ref); len(ps) != 2 || ps[1] != mainTip {
		t.Fatalf("parents %v", ps)
	}
	if after := count(); after != before {
		t.Fatalf("a clean merge ran an agent: %d -> %d runs", before, after)
	}
}

func TestConflictRoundAcceptsOursWhenTreeMatchesBranch(t *testing.T) {
	r := newRig(t, "auto-merge")
	ctx := context.Background()

	branchDir := filepath.Join(t.TempDir(), "branch")
	sh(t, filepath.Dir(branchDir), "git", "clone", "-q", r.remote, branchDir)
	if err := os.WriteFile(filepath.Join(branchDir, "README.md"), []byte("branch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sh(t, branchDir, "git", "add", "README.md")
	sh(t, branchDir, "git", "-c", "user.name=b", "-c", "user.email=b@b", "commit", "-qm", "branch change")
	sh(t, branchDir, "git", "push", "-q", "origin", "HEAD:refs/heads/feature")

	baseDir := filepath.Join(t.TempDir(), "base")
	sh(t, filepath.Dir(baseDir), "git", "clone", "-q", r.remote, baseDir)
	if err := os.WriteFile(filepath.Join(baseDir, "README.md"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sh(t, baseDir, "git", "add", "README.md")
	sh(t, baseDir, "git", "-c", "user.name=b", "-c", "user.email=b@b", "commit", "-qm", "base change")
	sh(t, baseDir, "git", "push", "-q", "origin", "main")
	mainTip := strings.TrimSpace(sh(t, baseDir, "git", "rev-parse", "HEAD"))

	aborted, err := r.a.roles.git.Checkout(ctx, "o/r", "feature", "aborted")
	if err != nil {
		t.Fatal(err)
	}
	defer aborted.Remove()
	if _, err := aborted.MergeIn(ctx, "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.a.roles.git.run(ctx, aborted.Dir, "merge", "--abort"); err != nil {
		t.Fatal(err)
	}
	if _, err := aborted.Accept(ctx, nil); err == nil {
		t.Fatal("Accept after aborting the merge succeeded")
	}
	if got := aborted.Head(ctx); got != aborted.Base {
		t.Fatalf("HEAD moved after aborted merge: %q, want %q", got, aborted.Base)
	}

	plain, err := r.a.roles.git.Checkout(ctx, "o/r", "feature", "plain")
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Remove()
	if _, err := plain.Accept(ctx, nil); !errors.Is(err, errNoChange) {
		t.Fatalf("outside merge, empty change error = %v, want %v", err, errNoChange)
	}

	wt, err := r.a.roles.git.Checkout(ctx, "o/r", "feature", "conflict")
	if err != nil {
		t.Fatal(err)
	}
	defer wt.Remove()
	conflicts, err := wt.MergeIn(ctx, "main")
	if err != nil || len(conflicts) != 1 || conflicts[0] != "README.md" {
		t.Fatalf("MergeIn = %v, %v; want README.md conflict", conflicts, err)
	}

	marked, err := r.a.roles.git.Checkout(ctx, "o/r", "feature", "markers")
	if err != nil {
		t.Fatal(err)
	}
	defer marked.Remove()
	if _, err := marked.MergeIn(ctx, "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := marked.Accept(ctx, nil); err == nil || !strings.Contains(err.Error(), "conflict markers left in: README.md") {
		t.Fatalf("Accept with unresolved markers = %v", err)
	}

	if err := os.WriteFile(filepath.Join(wt.Dir, "README.md"), []byte("branch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := r.a.roles.git.run(ctx, wt.Dir, "add", "README.md"); err != nil {
		t.Fatal(err)
	}
	tree, err := r.a.roles.git.run(ctx, wt.Dir, "write-tree")
	if err != nil {
		t.Fatal(err)
	}
	baseTree := strings.TrimSpace(sh(t, wt.Dir, "git", "rev-parse", wt.Base+"^{tree}"))
	if strings.TrimSpace(tree) != baseTree {
		t.Fatalf("resolved tree %s differs from branch tree %s", strings.TrimSpace(tree), baseTree)
	}
	if _, err := wt.Accept(ctx, nil); err != nil {
		t.Fatalf("Accept branch-side resolution: %v", err)
	}
	if err := wt.Commit(ctx, "merge base"); err != nil {
		t.Fatal(err)
	}
	gotParents := strings.Fields(sh(t, wt.Dir, "git", "log", "-1", "--format=%P", "HEAD"))
	if len(gotParents) != 2 || gotParents[0] != wt.Base || gotParents[1] != mainTip {
		t.Fatalf("merge parents = %v, want %s %s", gotParents, wt.Base, mainTip)
	}
}

func TestStaleConflictAddsNoEmptyMerge(t *testing.T) {
	r := newRig(t, "auto-merge")
	pr := approvedPR(t, r)
	oldHead := pr.Head.SHA
	r.pushToMain(t, "OTHER.md", "unrelated")
	r.fk.conflict = true
	for i := 0; i < 4 && strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)) == oldHead; i++ {
		r.tick(t)
	}
	merged := strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref))
	if merged == oldHead {
		t.Fatal("no conflict round")
	}
	r.fk.syncHeads(t, r.remote, "success")
	for i := 0; i < 6; i++ {
		r.tick(t)
		r.clearBackoff(t)
	}
	if now := strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)); now != merged {
		t.Fatalf("a stale conflict pushed again: %s -> %s (parents %v)", merged, now, parents(t, r.remote, pr.Head.Ref))
	}
	r.fk.conflict = false
	r.tick(t)
	r.clearBackoff(t)
	r.tick(t)
	if b := r.bead(t, 7); b.Stage != StMerged {
		t.Fatalf("stage %s, last error %q", b.Stage, b.LastError)
	}
}

func TestConflictedPRWithNoChecksGetsConflictRound(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.required = []string{"Lint"}
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "")
	pr := r.fk.onlyPR()
	oldHead := pr.Head.SHA
	mainTip := r.pushToMain(t, "README.md", "a line someone else landed")
	r.fk.conflict = true
	for i := 0; i < 4 && strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)) == oldHead; i++ {
		r.tick(t)
	}
	if ps := parents(t, r.remote, pr.Head.Ref); len(ps) != 2 || ps[1] != mainTip {
		t.Fatalf("want the base merged in, got parents %v; bead %+v", ps, r.bead(t, 7))
	}
}

func TestConflictedPRWithOnlyAnOutsideCheckGetsConflictRound(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.required = []string{"Lint"}
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "matrix-no-lint")
	pr := r.fk.onlyPR()
	oldHead := pr.Head.SHA
	mainTip := r.pushToMain(t, "README.md", "a line someone else landed")
	r.fk.conflict = true
	b := r.bead(t, 7)
	if _, err := r.a.store.db.Exec(`UPDATE beads SET stage_since = ? WHERE id = ?`, time.Now().Add(-2*time.Hour).Unix(), b.ID); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4 && strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)) == oldHead; i++ {
		r.tick(t)
	}
	if ps := parents(t, r.remote, pr.Head.Ref); len(ps) != 2 || ps[1] != mainTip {
		t.Fatalf("want the base merged in, got parents %v; bead %+v", ps, r.bead(t, 7))
	}
}

func TestAlreadyMergedConflictRoundsAreBounded(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.required = []string{"Lint"}
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "")
	pr := r.fk.onlyPR()
	oldHead := pr.Head.SHA
	r.pushToMain(t, "README.md", "a line someone else landed")
	r.fk.conflict = true
	for i := 0; i < 4 && strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)) == oldHead; i++ {
		r.tick(t)
	}
	r.fk.syncHeads(t, r.remote, "")
	for i := 0; i < 3*r.a.cfg.Governor.MaxRetries+6; i++ {
		r.clearBackoff(t)
		r.tick(t)
		if b := r.bead(t, 7); b.Stage == StNeedsHuman || b.Escalated {
			if b.Retries < r.a.cfg.Governor.MaxRetries {
				t.Fatalf("parked after %d retries: %+v", b.Retries, b)
			}
			if !strings.Contains(b.LastError+b.DecideWhy, "already merged in") {
				t.Fatalf("reason does not say the base is merged in: %+v", b)
			}
			return
		}
	}
	t.Fatalf("conflict rounds never parked: %+v", r.bead(t, 7))
}

func TestMergeGateAlreadyMergedConflictIsBounded(t *testing.T) {
	r := newRig(t, "auto-merge")
	pr := approvedPR(t, r)
	r.pushToMain(t, "README.md", "a line someone else landed")
	oldHead := pr.Head.SHA
	r.fk.conflict = true
	for i := 0; i < 4 && strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)) == oldHead; i++ {
		r.tick(t)
	}
	r.fk.syncHeads(t, r.remote, "success")
	mergesBefore := r.fk.merges
	for i := 0; i < 3*r.a.cfg.Governor.MaxRetries+8; i++ {
		r.clearBackoff(t)
		r.tick(t)
		if b := r.bead(t, 7); b.Stage == StNeedsHuman || b.Escalated {
			if !strings.Contains(b.LastError+b.DecideWhy, "already merged in") {
				t.Fatalf("reason does not say the base is merged in: %+v", b)
			}
			if n := r.fk.merges - mergesBefore; n > 2*r.a.cfg.Governor.MaxRetries+2 {
				t.Fatalf("%d merge attempts before parking; want a bounded number", n)
			}
			return
		}
	}
	t.Fatalf("conflict rounds never parked: %+v", r.bead(t, 7))
}

func TestDeciderMergeAlreadyMergedConflictEscalates(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success")
	pr := r.fk.onlyPR()
	r.fk.conflict = true
	b := r.bead(t, 7)
	b.LastError = errBaseMerged + " (3 rounds at abc)"
	if err := r.a.gov.applyDecision(context.Background(), b, nil, &pr.PRState, &Decision{Decision: "MERGE", Rationale: "x", Agent: "fake"}); err != nil {
		t.Fatal(err)
	}
	if b.Stage != StNeedsHuman || !strings.Contains(b.LastError, "already merged in") {
		t.Fatalf("not escalated: %+v", b)
	}
}

func TestMergeGateAlreadyMergedConflictParksForDecider(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	pr := approvedPR(t, r)
	r.pushToMain(t, "README.md", "a line someone else landed")
	oldHead := pr.Head.SHA
	r.fk.conflict = true
	for i := 0; i < 4 && strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)) == oldHead; i++ {
		r.tick(t)
	}
	r.fk.syncHeads(t, r.remote, "success")
	for i := 0; i < 3*r.a.cfg.Governor.MaxRetries+8; i++ {
		r.clearBackoff(t)
		r.tick(t)
		if b := r.bead(t, 7); b.Stage == StNeedsHuman || b.Escalated {
			if b.Escalated {
				t.Fatalf("paged a person with the decider on: %+v", b)
			}
			if !strings.Contains(b.LastError+b.DecideWhy, "already merged in") {
				t.Fatalf("reason missing: %+v", b)
			}
			return
		}
	}
	t.Fatalf("never parked: %+v", r.bead(t, 7))
}

func TestConflictedPRWithFailedChecksGetsConflictRound(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.required = []string{"Lint"}
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "failure")
	pr := r.fk.onlyPR()
	oldHead := pr.Head.SHA
	mainTip := r.pushToMain(t, "README.md", "a line someone else landed")
	r.fk.conflict = true
	for i := 0; i < 4 && strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)) == oldHead; i++ {
		r.tick(t)
	}
	if ps := parents(t, r.remote, pr.Head.Ref); len(ps) != 2 || ps[1] != mainTip {
		t.Fatalf("want the base merged in, got parents %v; bead %+v", ps, r.bead(t, 7))
	}
}

func TestCommitLogIsBounded(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 20000; i++ {
		fmt.Fprintf(&b, "%07x a commit subject long enough to matter in a prompt, number %d\n", i, i)
	}
	got := commitLog(b.String())
	if len(got) > commitLogBytes+100 {
		t.Fatalf("commit list is %d bytes, want at most about %d", len(got), commitLogBytes)
	}
	if !strings.HasPrefix(got, "0000000 ") || !strings.Contains(got, "older commits not shown") {
		t.Fatalf("want the newest commits and a note of what was left out:\n%s", got[len(got)-200:])
	}
	if small := "abc1234 one commit\n"; commitLog(small) != small {
		t.Fatal("a short list changed")
	}
}

func TestConflictRoundsAcrossMergeGateResetsAreBounded(t *testing.T) {
	r := newRig(t, "auto-merge")
	pr := approvedPR(t, r)
	max := r.a.cfg.Governor.MaxRetries
	r.fk.conflict = true
	for i := 0; i < max+3; i++ {
		head := strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref))
		r.pushToMain(t, "README.md", fmt.Sprintf("base moved again %d", i))
		for j := 0; j < 6 && strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)) == head; j++ {
			r.clearBackoff(t)
			r.tick(t)
			if b := r.bead(t, 7); b.Stage == StNeedsHuman || b.Escalated {
				if !strings.Contains(b.LastError+b.DecideWhy, fmt.Sprintf("%d conflict rounds", max)) {
					t.Fatalf("park reason lacks the round count: %+v", b)
				}
				parkedHead := strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref))
				if !strings.Contains(b.LastError+b.DecideWhy, "last head "+short(parkedHead)) {
					t.Fatalf("park reason lacks the last head SHA %s: %+v", short(parkedHead), b)
				}
				if b.ConflictRounds != max {
					t.Fatalf("conflict rounds = %d, want %d", b.ConflictRounds, max)
				}
				return
			}
		}
		r.fk.syncHeads(t, r.remote, "success")
		r.tick(t)
	}
	t.Fatalf("conflict rounds never parked: %+v", r.bead(t, 7))
}

func TestConflictCapSkipsTheDecider(t *testing.T) {
	for name, ruling := range map[string]string{
		"MERGE":  `DECISION_JSON={"decision":"MERGE","rationale":"The change is sound.","evidence":[{"kind":"file","ref":"README.md","claim":"the file it changes"}]}`,
		"DIRECT": `DECISION_JSON={"decision":"DIRECT","rationale":"Keep going.","direction":"Finish the change.","evidence":[{"kind":"file","ref":"README.md","claim":"the file it changes"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			r := withDecider(newRig(t, "auto-merge", ruling))
			pr := approvedPR(t, r)
			max := r.a.cfg.Governor.MaxRetries
			remoteHead := func() string { return strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)) }
			r.fk.conflict = true
			for i := 0; i < max+8 && !r.bead(t, 7).Escalated; i++ {
				head := remoteHead()
				r.pushToMain(t, "README.md", fmt.Sprintf("base moved again %d", i))
				for j := 0; j < 6 && remoteHead() == head && !r.bead(t, 7).Escalated; j++ {
					r.clearBackoff(t)
					r.tick(t)
				}
				if !r.bead(t, 7).Escalated {
					r.fk.syncHeads(t, r.remote, "success")
					r.tick(t)
				}
			}
			check := func() {
				t.Helper()
				b := r.bead(t, 7)
				if n := roleRuns(t, r, "decider"); n != 0 || b.Decisions != 0 {
					t.Fatalf("%d decider runs and %d rulings at the conflict cap, want none: %+v", n, b.Decisions, b)
				}
				if b.Stage != StNeedsHuman || !b.Escalated || b.ConflictRounds != max || !r.a.cfg.parkedFor(r.fk.issues[7].Labels) {
					t.Fatalf("not with a person at the conflict cap (labels %v): %+v", r.fk.issues[7].Labels, b)
				}
				for _, want := range []string{fmt.Sprintf("%d conflict rounds", max), "last head " + short(remoteHead())} {
					if !strings.Contains(b.LastError, want) {
						t.Fatalf("reason lacks %q: %+v", want, b)
					}
				}
			}
			check()
			for i := 0; i < 3; i++ {
				r.clearBackoff(t)
				r.tick(t)
			}
			check()

			r.fk.mu.Lock()
			r.fk.issues[7].Labels = []Label{{"hive/actionable"}}
			r.fk.mu.Unlock()
			r.clearBackoff(t)
			r.tick(t)
			if b := r.bead(t, 7); b.Escalated || b.Stage == StNeedsHuman || b.ConflictRounds >= max || roleRuns(t, r, "decider") != 0 {
				t.Fatalf("removing the label did not start the PR again: %+v", b)
			}
		})
	}
}

func TestFailedConflictRoundsAreBounded(t *testing.T) {
	r := newRig(t, "auto-merge", "CONFLICT_UNRESOLVED=1")
	pr := approvedPR(t, r)
	max := r.a.cfg.Governor.MaxRetries
	r.fk.conflict = true
	head := strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref))
	r.pushToMain(t, "README.md", "a conflicting line on main")
	for i := 0; i < 2*max+4; i++ {
		r.clearBackoff(t)
		r.tick(t)
		b := r.bead(t, 7)
		if b.Stage != StNeedsHuman || !b.Escalated {
			continue
		}
		if b.ConflictRounds != max {
			t.Fatalf("conflict rounds = %d, want %d", b.ConflictRounds, max)
		}
		if now := strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)); now != head {
			t.Fatalf("a failed round moved the head from %s to %s", short(head), short(now))
		}
		for _, want := range []string{fmt.Sprintf("%d conflict rounds", max), "last head " + short(head)} {
			if !strings.Contains(b.LastError+b.DecideWhy, want) {
				t.Fatalf("park reason lacks %q: %+v", want, b)
			}
		}
		return
	}
	t.Fatalf("failed conflict rounds never parked: %+v", r.bead(t, 7))
}

func TestPartlyResolvedConflictIsRetried(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	approvedPR(t, r)
	conflictWorker(t, r, "echo half >> README.md", "Kept both sides.")
	r.pushToMain(t, "README.md", "a conflicting line on main")
	r.fk.conflict = true
	for i := 0; i < 10 && !r.bead(t, 7).Escalated; i++ {
		r.clearBackoff(t)
		r.tick(t)
	}
	if b := r.bead(t, 7); !b.Escalated || b.ConflictRounds != r.a.cfg.Governor.MaxRetries || roleRuns(t, r, "decider") != 0 {
		t.Fatalf("failed rounds did not run to the cap: %+v", b)
	}
}

func TestConflictRoundsSpendNoFixRounds(t *testing.T) {
	r := newRig(t, "auto-merge", `VERDICT_JSON={"verdict":"REQUEST_CHANGES","summary":"still wrong"}`)
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	pr := r.fk.onlyPR()
	max := r.a.cfg.Governor.MaxRetries
	remoteHead := func() string { return strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)) }
	round := func(kind string, retries, conflicts int) {
		t.Helper()
		head := remoteHead()
		for i := 0; i < 6 && remoteHead() == head; i++ {
			r.clearBackoff(t)
			r.tick(t)
			if b := r.bead(t, 7); b.Stage == StNeedsHuman || b.Escalated {
				t.Fatalf("parked before %s round (want %d fix and %d conflict rounds): %+v", kind, retries, conflicts, b)
			}
		}
		if remoteHead() == head {
			t.Fatalf("no %s round pushed: %+v", kind, r.bead(t, 7))
		}
		if n := len(parents(t, r.remote, pr.Head.Ref)); (n == 2) != (kind == "conflict") {
			t.Fatalf("%s round pushed a commit with %d parents", kind, n)
		}
		if b := r.bead(t, 7); b.Retries != retries || b.ConflictRounds != conflicts {
			t.Fatalf("after a %s round: %d fix and %d conflict rounds counted, want %d and %d", kind, b.Retries, b.ConflictRounds, retries, conflicts)
		}
	}
	for i := 1; i <= max; i++ {
		r.fk.conflict = false
		r.fk.syncHeads(t, r.remote, "success")
		round("review", i, i-1)
		r.pushToMain(t, "README.md", fmt.Sprintf("base moved again %d", i))
		r.fk.conflict = true
		r.fk.syncHeads(t, r.remote, "")
		round("conflict", i, i)
	}
	r.fk.conflict = false
	r.fk.syncHeads(t, r.remote, "success")
	for i := 0; i < 4 && !r.bead(t, 7).Escalated; i++ {
		r.clearBackoff(t)
		r.tick(t)
	}
	b := r.bead(t, 7)
	if want := fmt.Sprintf("%d fix rounds did not converge (last feedback: review)", max); !b.Escalated || !strings.Contains(b.LastError, want) {
		t.Fatalf("not parked with %q: %+v", want, b)
	}
}

func TestFailedConflictRoundsSpendNoFixRounds(t *testing.T) {
	r := newRig(t, "auto-merge", "CONFLICT_UNRESOLVED=1")
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	max := r.a.cfg.Governor.MaxRetries
	r.pushToMain(t, "README.md", "a conflicting line on main")
	r.fk.conflict = true
	r.fk.syncHeads(t, r.remote, "")
	for i := 1; i <= max; i++ {
		r.clearBackoff(t)
		r.tick(t)
		b := r.bead(t, 7)
		if b.Retries != 0 || b.ConflictRounds != i || b.Escalated {
			t.Fatalf("after failed conflict round %d: %+v", i, b)
		}
		if wait := time.Until(time.Unix(b.BackoffUntil, 0)); wait > time.Minute<<(i-1) || wait < time.Minute<<(i-1)-30*time.Second {
			t.Fatalf("backoff after failed conflict round %d is %s", i, wait)
		}
	}
	r.clearBackoff(t)
	r.tick(t)
	if b := r.bead(t, 7); !b.Escalated || !strings.Contains(b.LastError, fmt.Sprintf("%d conflict rounds did not converge", max)) {
		t.Fatalf("not parked at the conflict cap: %+v", b)
	}
}

func TestConflictRoundsStayBoundedByRetries(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.pushToMain(t, "README.md", "a line someone else landed")
	r.fk.conflict = true
	r.fk.syncHeads(t, r.remote, "")
	b := r.bead(t, 7)
	b.Retries = 2 * r.a.cfg.Governor.MaxRetries
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.clearBackoff(t)
	r.tick(t)
	if b := r.bead(t, 7); !b.Escalated || b.ConflictRounds != 0 {
		t.Fatalf("not parked: %+v", b)
	}
}

func TestOvertakenConflictRoundsDoNotReachTheCap(t *testing.T) {
	r := newRig(t, "auto-merge")
	pr := approvedPR(t, r)
	for i := 1; i <= conflictTotalFactor*r.a.cfg.Governor.MaxRetries+1; i++ {
		if !overtaken(t, r, pr, i, "clean") {
			t.Fatalf("conflict round %d was not dispatched: %+v", i, r.bead(t, 7))
		}
		if n := mergeCommits(t, r, pr); n != i {
			t.Fatalf("%d conflict rounds pushed after %d conflicts", n, i)
		}
		b := r.bead(t, 7)
		if b.ConflictRounds != 0 || b.ConflictUnproven != 0 || b.ConflictTotal != 0 {
			t.Fatalf("resolved conflict round %d still counts: %+v", i, b)
		}
		if b.Stage == StNeedsHuman || b.Escalated || strings.Contains(b.LastError+b.DecideWhy, parkConflictCap) {
			t.Fatalf("parked after resolved conflict round %d: %+v", i, b)
		}
	}
}

func TestProvenConflictRoundsOnAMovingBaseAreBounded(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	pr := approvedPR(t, r)
	limit := conflictRunsFactor * r.a.cfg.Governor.MaxRetries
	for i := 1; i <= limit; i++ {
		if !overtaken(t, r, pr, i, "clean") {
			t.Fatalf("conflict round %d of %d was not dispatched: %+v", i, limit, r.bead(t, 7))
		}
		if b := r.bead(t, 7); b.ConflictRounds != 0 || b.ConflictTotal != 0 || b.ConflictRuns != i || b.Escalated {
			t.Fatalf("after proven conflict round %d: %+v", i, b)
		}
	}
	if overtaken(t, r, pr, limit+1, "clean") {
		t.Fatalf("a conflict round ran past the limit of %d: %+v", limit, r.bead(t, 7))
	}
	parked := func() {
		t.Helper()
		b := r.bead(t, 7)
		if b.Stage != StNeedsHuman || !b.Escalated || roleRuns(t, r, "decider") != 0 ||
			!strings.Contains(b.LastError, fmt.Sprintf("%d %s", limit, parkConflictCap)) || !strings.Contains(b.LastError, "the base keeps moving") {
			t.Fatalf("not with a person because the base keeps moving: %+v", b)
		}
	}
	parked()
	if _, err := r.a.store.db.Exec(`UPDATE beads SET stage_since = ?`, time.Now().Add(-operatorRetryMax-time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	r.clearBackoff(t)
	r.tick(t)
	parked()

	r.fk.mu.Lock()
	r.fk.issues[7].Labels = []Label{{"hive/actionable"}}
	r.fk.mu.Unlock()
	if !overtaken(t, r, pr, limit+2, "clean") {
		t.Fatalf("removing the label did not start the PR again: %+v", r.bead(t, 7))
	}
	if b := r.bead(t, 7); b.ConflictRuns != 1 {
		t.Fatalf("no fresh budget after the label came off: %+v", b)
	}
}

func TestOvertakenConflictRoundsHaveAHardLimit(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	pr := approvedPR(t, r)
	limit := conflictTotalFactor * r.a.cfg.Governor.MaxRetries
	for i := 1; i <= limit; i++ {
		if !overtaken(t, r, pr, i, "unknown") {
			t.Fatalf("conflict round %d of %d was not dispatched: %+v", i, limit, r.bead(t, 7))
		}
		b := r.bead(t, 7)
		if b.ConflictUnproven != 1 || b.ConflictTotal != i {
			t.Fatalf("unproven conflict round %d does not count: %+v", i, b)
		}
		b.ConflictRounds, b.ConflictUnproven = 0, 0
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
	}
	if overtaken(t, r, pr, limit+1, "unknown") {
		t.Fatalf("a conflict round ran past the hard limit of %d: %+v", limit, r.bead(t, 7))
	}
	b := r.bead(t, 7)
	if b.Stage != StNeedsHuman || !b.Escalated || roleRuns(t, r, "decider") != 0 || !strings.Contains(b.LastError, fmt.Sprintf("%d %s", limit, parkConflictCap)) {
		t.Fatalf("not with a person at the hard limit: %+v", b)
	}

	r.fk.mu.Lock()
	r.fk.issues[7].Labels = []Label{{"hive/actionable"}}
	r.fk.mu.Unlock()
	if !overtaken(t, r, pr, limit+2, "clean") {
		t.Fatalf("removing the label did not start the PR again: %+v", r.bead(t, 7))
	}
	if b := r.bead(t, 7); b.ConflictTotal != 0 || roleRuns(t, r, "decider") != 0 {
		t.Fatalf("no fresh budget after the label came off: %+v", b)
	}
}

func TestOnlyAMergeableHeadForgivesPushedConflictRounds(t *testing.T) {
	for state, want := range map[string]int{
		"clean": 1, "unstable": 1, "has_hooks": 1, "behind": 1, "blocked": 1,
		"": 2, "unknown": 2, "dirty": 2, "draft": 2,
	} {
		t.Run("state "+state, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			pr := approvedPR(t, r)
			b := r.bead(t, 7)
			b.countConflict(false)
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
			if !overtaken(t, r, pr, 1, state) {
				t.Fatalf("no conflict round: %+v", r.bead(t, 7))
			}
			total := want
			if state == "dirty" {
				total++
			}
			if b := r.bead(t, 7); b.ConflictRounds != want || b.ConflictTotal != total {
				t.Fatalf("%d rounds count of %d, want %d of %d: %+v", b.ConflictRounds, b.ConflictTotal, want, total, b)
			}
		})
	}
}

func TestConflictRoundsAreBoundedAcrossOperatorRetries(t *testing.T) {
	var buf syncBuf
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	r := withDecider(newRig(t, "auto-merge", `DECISION_JSON={"decision":"MERGE","rationale":"The change is sound.","evidence":[{"kind":"file","ref":"README.md","claim":"the file it changes"}]}`))
	pr := approvedPR(t, r)
	limit := conflictTotalFactor * r.a.cfg.Governor.MaxRetries
	pushed, proven, retries := 0, 0, 0
	unanswered := func() {
		t.Helper()
		at := time.Now().Add(-operatorRetryMax - time.Hour).Unix()
		for _, q := range []string{`UPDATE beads SET stage_since = ?`, `UPDATE comment_marks SET at = ? WHERE marker = '` + operatorRetryMark + `'`} {
			if _, err := r.a.store.db.Exec(q, at); err != nil {
				t.Fatal(err)
			}
		}
		r.clearBackoff(t)
		r.tick(t)
	}
	for i := 0; i < 3*limit && r.bead(t, 7).ConflictTotal < limit; i++ {
		state := ""
		if i%4 == 0 {
			state = "clean"
		}
		before := r.bead(t, 7)
		if overtaken(t, r, pr, i, state) {
			pushed++
			if state == "clean" {
				proven += before.ConflictUnproven + 1
			}
		} else if r.bead(t, 7).Escalated {
			retries++
			unanswered()
		} else {
			t.Fatalf("no round and not parked: %+v", r.bead(t, 7))
		}
	}
	if pushed-proven != limit || proven == 0 || retries == 0 {
		t.Fatalf("%d rounds pushed, %d proven, %d operator retries; want %d unproven and some of the others: %+v", pushed, proven, retries, limit, r.bead(t, 7))
	}
	if overtaken(t, r, pr, 3*limit, "clean") {
		t.Fatalf("a round ran past the hard limit: %+v", r.bead(t, 7))
	}
	parked := func() {
		t.Helper()
		if b := r.bead(t, 7); b.Stage != StNeedsHuman || !b.Escalated || b.ConflictTotal != limit || !strings.Contains(b.LastError, fmt.Sprintf("%d %s", limit, parkConflictCap)) {
			t.Fatalf("not parked at the hard limit: %+v", b)
		}
	}
	parked()
	if b := r.bead(t, 7); b.ConflictRuns != pushed {
		t.Fatalf("%d conflict rounds on record after %d pushed and %d operator retries", b.ConflictRuns, pushed, retries)
	}
	rulings, said := roleRuns(t, r, "decider"), comments(r, 7)
	for range 3 {
		unanswered()
		r.clearBackoff(t)
		r.tick(t)
	}
	parked()
	if n := roleRuns(t, r, "decider"); n != rulings || comments(r, 7) != said {
		t.Fatalf("%d more rulings at the hard limit, or a new comment:\n%s", n-rulings, comments(r, 7))
	}
	out := buf.String()
	if n := strings.Count(out, "dispatch fix conflict"); n != pushed {
		t.Fatalf("%d conflict dispatches for %d pushed heads:\n%s", n, pushed, out)
	}
	if n := strings.Count(out, ": conflict round"); n != pushed {
		t.Fatalf("%d conflict round lines for %d dispatches:\n%s", n, pushed, out)
	}
}

func TestEveryConflictEntryPointChecksTheCap(t *testing.T) {
	for name, enter := range map[string]func(t *testing.T, r *rig, pr *fakePR){
		"merge gate": func(t *testing.T, r *rig, pr *fakePR) { r.tick(t) },
		"decider MERGE": func(t *testing.T, r *rig, pr *fakePR) {
			b := r.bead(t, 7)
			if err := r.a.gov.applyDecision(context.Background(), b, nil, &pr.PRState, &Decision{Decision: "MERGE", Rationale: "x", Agent: "fake"}); err != nil {
				t.Fatal(err)
			}
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
		},
		"before the review": func(t *testing.T, r *rig, pr *fakePR) {
			b := r.bead(t, 7)
			b.Stage, b.Verdict, b.ReviewSHA = StPROpen, "", ""
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
			r.fk.behind = 1
			r.tick(t)
		},
		"no checks":   func(t *testing.T, r *rig, pr *fakePR) { delete(r.fk.checks, pr.Head.SHA); r.tick(t) },
		"checks fail": func(t *testing.T, r *rig, pr *fakePR) { r.fk.syncHeads(t, r.remote, "build-red"); r.tick(t) },
		"stale update": func(t *testing.T, r *rig, pr *fakePR) {
			r.fk.conflict, r.fk.behind, r.fk.updateRefuse = false, 1, true
			r.fk.syncHeads(t, r.remote, "build-red")
			r.tick(t)
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := withDecider(newRig(t, "auto-merge"))
			pr := approvedPR(t, r)
			b := r.bead(t, 7)
			b.ConflictTotal = conflictTotalFactor * r.a.cfg.Governor.MaxRetries
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
			r.pushToMain(t, "README.md", "a line from main")
			r.fk.conflict = true
			var buf syncBuf
			log.SetOutput(&buf)
			t.Cleanup(func() { log.SetOutput(os.Stderr) })
			runs := roleRuns(t, r, "worker")
			enter(t, r, pr)
			if b := r.bead(t, 7); b.Stage != StNeedsHuman || !b.Escalated || !strings.Contains(b.LastError, parkConflictCap) {
				t.Fatalf("not with a person: %+v", b)
			}
			if out := buf.String(); strings.Contains(out, ": conflict round") || roleRuns(t, r, "worker") != runs {
				t.Fatalf("a round past the cap was logged or run:\n%s", out)
			}
		})
	}
}

func TestAlreadyMergedConflictRoundCountsInTheTotal(t *testing.T) {
	r := newRig(t, "auto-merge")
	approvedPR(t, r)
	r.fk.conflict = true
	for i := 0; i < 4 && !strings.HasPrefix(r.bead(t, 7).LastError, errBaseMerged); i++ {
		r.tick(t)
	}
	if b := r.bead(t, 7); !strings.HasPrefix(b.LastError, errBaseMerged) || b.ConflictTotal != 1 || b.ConflictRounds != 0 {
		t.Fatalf("want one round in the total only: %+v", b)
	}
}

func TestConflictThatDropsAPRFromTheQueueIsFixedAtOnce(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.mq = true
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success")
	r.tick(t)
	r.tick(t)
	pr := r.fk.onlyPR()
	head := pr.Head.SHA
	if len(r.fk.queued) != 1 {
		t.Fatalf("not enqueued: %v", r.fk.queued)
	}
	r.fk.inQueue[pr.Number] = false
	r.tick(t)
	if b := r.bead(t, 7); b.Stage != StMergeReady || !queued(b, head) || len(r.fk.queued) != 1 {
		t.Fatalf("a dropped PR without a conflict does not wait: %+v, queued %v", b, r.fk.queued)
	}
	mainTip := r.pushToMain(t, "README.md", "a line someone else landed")
	r.fk.conflict = true
	for i := 0; i < 4 && strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)) == head; i++ {
		r.tick(t)
	}
	if ps := parents(t, r.remote, pr.Head.Ref); len(ps) != 2 || ps[1] != mainTip {
		t.Fatalf("want the base merged in, got parents %v; bead %+v", ps, r.bead(t, 7))
	}
}

const keepBothSides = `sed -i '/^<<<<<<< /d;/^=======$/d;/^>>>>>>> /d' README.md`

func staleFixRound(t *testing.T, why, file, script string, setup ...func(*rig)) (r *rig, pr *fakePR, oldHead, mainTip string, out *syncBuf) {
	t.Helper()
	r = newRig(t, "auto-merge")
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success")
	pr = r.fk.onlyPR()
	oldHead = pr.Head.SHA
	b := r.bead(t, 7)
	switch why {
	case "review":
		b.ReviewSHA, b.Verdict, b.VerdictBody = oldHead, "REQUEST_CHANGES", "add a test"
	case "decision":
		b.Direction, b.DirectionPending = "Add a test.", true
	case "human":
		pr.reviews = append(pr.reviews, Review{ID: 5, State: "CHANGES_REQUESTED", Body: "add a test", User: User{"boss"}, AuthorAssociation: "OWNER"})
	}
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	conflictWorker(t, r, script, "Fixed.")
	for _, f := range setup {
		f(r)
	}
	mainTip = r.pushToMain(t, file, "a line someone else landed")
	r.fk.conflict = true
	out = &syncBuf{}
	log.SetOutput(out)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	r.tick(t)
	return r, pr, oldHead, mainTip, out
}

func TestFixRoundOnAConflictedPRMergesTheBaseIn(t *testing.T) {
	for _, why := range []string{"review", "decision", "human"} {
		for _, c := range []struct{ name, file, script string }{
			{"clean merge", "OTHER.md", "echo fixed > FIX.md"},
			{"textual conflict", "README.md", "grep -q '^<<<<<<< ' README.md || exit 1\n" + keepBothSides + "\necho fixed > FIX.md"},
		} {
			t.Run(why+" "+c.name, func(t *testing.T) {
				r, pr, oldHead, mainTip, out := staleFixRound(t, why, c.file, c.script)
				if !strings.Contains(out.String(), "dispatch fix "+why) {
					t.Fatalf("no %s round:\n%s", why, out)
				}
				inHead := func() bool {
					return strings.Contains(sh(t, r.remote, "git", "rev-list", pr.Head.Ref), mainTip)
				}
				if !inHead() {
					t.Errorf("the %s round pushed a head without the base", why)
				}
				if b := r.bead(t, 7); b.Retries != 1 || b.ConflictRounds != 1 || b.ConflictTotal != 1 || b.ConflictUnproven != 1 {
					t.Errorf("want one fix round and one conflict resolution counted: %+v", b)
				}
				r.fk.conflict = !inHead()
				pr.MergeableState = "clean"
				r.fk.syncHeads(t, r.remote, "")
				r.clearBackoff(t)
				r.tick(t)
				if s := out.String(); strings.Contains(s, "dispatch fix conflict") || strings.Contains(s, ": conflict round") {
					t.Fatalf("a separate conflict round followed:\n%s", s)
				}
				if b := r.bead(t, 7); b.ConflictRounds != 0 || b.ConflictTotal != 0 {
					t.Errorf("a resolved conflict still counts: %+v", b)
				}
				files := sh(t, r.remote, "git", "ls-tree", "--name-only", pr.Head.Ref)
				readme := sh(t, r.remote, "git", "show", pr.Head.Ref+":"+c.file)
				if !strings.Contains(files, "FIX.md") || !strings.Contains(readme, "a line someone else landed") || strings.Contains(readme, "<<<<<<<") {
					t.Fatalf("files %s\n%s:\n%s", files, c.file, readme)
				}
				if first := sh(t, r.remote, "git", "rev-list", "--first-parent", pr.Head.Ref); !strings.Contains(first, oldHead) {
					t.Fatalf("the old head %s is not on the first-parent line:\n%s", oldHead, first)
				}
			})
		}
	}
}

// The clean base merge is hive-lite's own, so a worker that changes no file does
// not lose it, and the feedback stays to be answered on the head that has it (#522).
func TestFixRoundWithoutAChangePushesTheCleanBaseMerge(t *testing.T) {
	for _, why := range []string{"review", "decision", "human"} {
		t.Run(why, func(t *testing.T) {
			r, pr, oldHead, mainTip, out := staleFixRound(t, why, "OTHER.md", "true")
			if ps := parents(t, r.remote, pr.Head.Ref); len(ps) != 2 || ps[0] != oldHead || ps[1] != mainTip {
				t.Fatalf("want the base merged into %s, got parents %v:\n%s", oldHead, ps, out)
			}
			head := strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref))
			b := r.bead(t, 7)
			if b.HeadSHA != head || b.Stage != StPROpen || b.LastError != "" || b.Retries != 1 || b.DirectedNoChangeSHA != "" {
				t.Fatalf("want the merge recorded as the round's push: %+v", b)
			}
			if b.DirectionPending != (why == "decision") || b.HumanReviewID != 0 {
				t.Fatalf("the feedback counts as answered: %+v", b)
			}
		})
	}
}

// The open request keeps what hive-lite refused before: a base merge does not
// make that reason out of date.
func TestPushingTheCleanBaseMergeKeepsTheRefusedChange(t *testing.T) {
	const refused = "the agent changed a denied path: .github/workflows/x.yml"
	r, b, _, _ := noChangeDecision(t, "Nothing to do.")
	b.RefusedChange = refused
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.tick(t)
	if b := r.bead(t, 7); b.RefusedChange != refused || !b.DirectionPending || b.Retries != 1 {
		t.Fatalf("want the refusal kept while the request is open: %+v", b)
	}
}

// noChangeDecision has a pending direction on a PR whose base has moved cleanly,
// and a worker that answers it with summary and changes no file.
func noChangeDecision(t *testing.T, summary string) (r *rig, b *Bead, pr *fakePR, head string) {
	t.Helper()
	r = newRig(t, "auto-merge")
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success")
	pr = r.fk.onlyPR()
	head = pr.Head.SHA
	b = r.bead(t, 7)
	b.Direction, b.DirectionPending = "Add a test.", true
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	conflictWorker(t, r, "true", summary)
	r.pushToMain(t, "OTHER.md", "a line someone else landed")
	return r, b, pr, head
}

// A merge that fails verify is not pushed, and the ruling is told that the PR
// head lacks it, with the worker's reason. A DIRECT stays open on that head.
func TestFixRoundWithoutAChangeKeepsAMergeThatFailsVerify(t *testing.T) {
	const reason = "I made no change: blocked by a missing secret."
	for name, summary := range map[string]string{
		"blocked":      reason,
		"already done": reason + `", "already_done": true, "title": "x`,
	} {
		t.Run(name, func(t *testing.T) {
			r, _, pr, head := noChangeDecision(t, summary)
			judge := *r.a.cfg.Agents["fake"]
			judge.Name, judge.Cmd = "judge", []string{"false"} // the question stays on the bead
			r.a.cfg.Agents["judge"] = &judge
			r.a.cfg.Roles.Decider = []string{"judge"}
			r.a.cfg.Verify = map[string][]string{"o/r": {"false"}}
			r.tick(t)
			if now := strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)); now != head {
				t.Fatalf("pushed %s", now)
			}
			r.clearBackoff(t)
			r.tick(t)
			b := r.bead(t, 7)
			for _, want := range []string{"the fix round made no change", mergeNotPushed, verifyExited, reason} {
				if !strings.Contains(b.DecideWhy, want) {
					t.Errorf("the ruling is not told %q: %q", want, b.DecideWhy)
				}
			}
			if strings.HasPrefix(b.DecideWhy, alreadyDoneWhy) {
				t.Errorf("the head lacks the merge, so it satisfies nothing: %q", b.DecideWhy)
			}
			if b.DirectedNoChangeSHA != "" || roleRuns(t, r, "worker") != 2 {
				t.Errorf("want one fix run and DIRECT open at this head: %+v", b)
			}
		})
	}
}

// Without a decider the fix rounds run out, and the park still says why.
func TestSpentFixRoundsSayThatTheHeadLacksTheMerge(t *testing.T) {
	r, _, _, _ := noChangeDecision(t, "Nothing to do.")
	r.a.cfg.Verify = map[string][]string{"o/r": {"false"}}
	for i := 0; i <= r.a.cfg.Governor.MaxRetries; i++ {
		r.clearBackoff(t)
		r.tick(t)
	}
	if b := r.bead(t, 7); b.Stage != StNeedsHuman || !strings.Contains(b.LastError, "did not converge") || !strings.Contains(b.LastError, mergeNotPushed) {
		t.Fatalf("want the missing merge in the park: %+v", b)
	}
}

// A push that lost a race says nothing of the worker: the round runs again on
// the new head, and is not taken to a ruling as one that made no change.
func TestCleanBaseMergeOnAMovedHeadRunsAgain(t *testing.T) {
	r, _, pr, _ := noChangeDecision(t, "Nothing to do.")
	moveDuringRun(t, r, pr.Head.Ref, "true", "")
	w := r.a.cfg.Agents["conflict"]
	w.Cmd[2] = strings.Replace(w.Cmd[2], "echo resolved > README.md\n", "", 1)
	r.tick(t)
	if b := r.bead(t, 7); !strings.Contains(b.LastError, errHeadMoved.Error()) || strings.Contains(b.LastError, errNoChange.Error()) || !b.DirectionPending {
		t.Fatalf("want the moved head alone: %+v", b)
	}
}

func TestFixRoundOnAConflictedPRKeepsTheGuards(t *testing.T) {
	for _, c := range []struct{ name, file, script, want string }{
		{"markers left", "README.md", "echo fixed > FIX.md", "conflict markers left in: README.md"},
		{"denied path", "OTHER.md", "mkdir -p .github/workflows; echo x > .github/workflows/x.yml", "denied path"},
		{"denied path from the base taken out, clean merge", ".github/workflows/ci.yml", "rm .github/workflows/ci.yml; echo fixed > FIX.md", "denied path"},
		{"merge aborted", "README.md", "git merge --abort; echo fixed > FIX.md", "merge was not resolved"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, pr, oldHead, _, out := staleFixRound(t, "review", c.file, c.script)
			if now := strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)); now != oldHead {
				t.Fatalf("pushed %s:\n%s", now, out)
			}
			b := r.bead(t, 7)
			if !strings.Contains(b.LastError, c.want) || b.Retries != 1 {
				t.Fatalf("want %q: %+v", c.want, b)
			}
			if want := map[bool]int{true: 1}[c.file == "README.md"]; b.ConflictRounds != want {
				t.Fatalf("%d failed conflict rounds counted, want %d", b.ConflictRounds, want)
			}
		})
	}
}

// The worker's answer ends the script, ahead of the one that conflictWorker adds.
const claimsDone = `echo '{"summary":"The checkout already satisfies the ruling.","already_done":true}'; exit 0`

func TestFixRoundPushesTheBaseMergeThatSatisfiesTheFeedback(t *testing.T) {
	for _, why := range []string{"review", "decision", "human"} {
		t.Run(why, func(t *testing.T) {
			r, pr, oldHead, mainTip, out := staleFixRound(t, why, "OTHER.md", claimsDone, func(r *rig) { withDecider(r) })
			if ps := parents(t, r.remote, pr.Head.Ref); len(ps) != 2 || ps[0] != oldHead || ps[1] != mainTip {
				t.Fatalf("want the base merge pushed, got parents %v:\n%s", ps, out)
			}
			head := strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref))
			b := r.bead(t, 7)
			if b.Stage != StPROpen || b.HeadSHA != head || b.Retries != 1 || b.LastError != "" || b.Escalated || b.DecideWhy != "" {
				t.Fatalf("want a fix round that waits for the new head: %+v", b)
			}
			if b.DirectionPending || b.DirectedNoChangeSHA != "" {
				t.Fatalf("the direction still blocks: %+v", b)
			}
			// A claim resolves nothing that a person or the reviewer asked for.
			if b.HumanReviewID != 0 || why == "review" && (b.Verdict != "REQUEST_CHANGES" || b.ReviewSHA != oldHead) {
				t.Fatalf("the claim marked the review as answered: %+v", b)
			}
			if r.fk.merges != 0 || pr.Merged {
				t.Fatalf("merged: %d", r.fk.merges)
			}
		})
	}
}

func TestFixRoundDoesNotPushABaseMergeThatVerifyRefuses(t *testing.T) {
	r, pr, oldHead, _, out := staleFixRound(t, "decision", "OTHER.md", claimsDone, func(r *rig) {
		r.a.cfg.Verify = map[string][]string{"o/r": {"sh", "-c", "test ! -e OTHER.md"}}
	})
	if now := strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)); now != oldHead {
		t.Fatalf("pushed %s:\n%s", now, out)
	}
	b := r.bead(t, 7)
	if !strings.Contains(b.LastError, mergeNotPushed) || !strings.Contains(b.LastError, verifyExited) || !strings.Contains(b.LastError, "head plus `main`") || alreadyDone(b) {
		t.Fatalf("want the refusal, with the claim as one about head + base: %+v", b)
	}
}

// A claim made over an unfinished merge says nothing of the PR's head, so the
// ruling is not told that it does, and may DIRECT again there.
func TestClaimOverAnUnfinishedBaseMergeIsNotOneAboutTheHead(t *testing.T) {
	for name, c := range map[string]struct{ why, script string }{
		"review":        {"review", claimsDone},
		"decision":      {"decision", claimsDone},
		"human":         {"human", claimsDone},
		"conflict":      {"conflict", claimsDone},
		"merge aborted": {"decision", "git merge --abort; " + claimsDone},
	} {
		t.Run(name, func(t *testing.T) {
			r, pr, oldHead, _, out := staleFixRound(t, c.why, "README.md", c.script, func(r *rig) {
				judge := *r.a.cfg.Agents["fake"]
				judge.Name, judge.Cmd = "judge", []string{"false"} // the question stays on the bead
				r.a.cfg.Agents["judge"] = &judge
				r.a.cfg.Roles.Decider = []string{"judge"}
			})
			b := r.bead(t, 7)
			// A conflict round comes a tick later than the others: the review is first.
			for i := 0; i < 3 && b.DecideWhy == ""; i++ {
				r.clearBackoff(t)
				r.tick(t)
				b = r.bead(t, 7)
			}
			if now := strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)); now != oldHead {
				t.Fatalf("pushed %s:\n%s", now, out)
			}
			for _, want := range []string{"the fix round made no change", "head plus `main`"} {
				if !strings.Contains(b.DecideWhy, want) {
					t.Errorf("the ruling is not told %q: %q", want, b.DecideWhy)
				}
			}
			if strings.HasPrefix(b.DecideWhy, alreadyDoneWhy) || alreadyDone(b) || b.DirectedNoChangeSHA != "" {
				t.Errorf("taken as a claim about the head, DIRECT refused at %q: %q", b.DirectedNoChangeSHA, b.DecideWhy)
			}
		})
	}
}

// The corrected PR text answers the request, also with a claim and a base merge.
func TestDescriptionAnswerWithAClaimAndABaseMergeIsAnswered(t *testing.T) {
	for name, answer := range map[string]string{
		"description":  `{"summary":"Corrected.","description":"The corrected text of this PR.","already_done":true}`,
		"closing line": `{"summary":"Only a part.","partial":true,"already_done":true}`,
	} {
		t.Run(name, func(t *testing.T) {
			r, pr, _, mainTip, out := staleFixRound(t, "human", "OTHER.md", "echo '"+answer+"'; exit 0")
			if ps := parents(t, r.remote, pr.Head.Ref); len(ps) != 2 || ps[1] != mainTip {
				t.Fatalf("want the base merge pushed, got parents %v:\n%s", ps, out)
			}
			if b := r.bead(t, 7); b.HumanReviewID != 5 || b.LastError != "" {
				t.Fatalf("the request is not marked as answered: %+v\n%s", b, out)
			}
		})
	}
}

func TestWorkerPromptNamesABaseMergeThatIsNotOnThePR(t *testing.T) {
	r := newRig(t, "auto-merge")
	pr := &PRState{PR: PR{Number: 3}}
	pr.Base.Ref = "main"
	for _, c := range []struct {
		fb   Feedback
		want bool
	}{
		{Feedback{Why: "decision", Merged: true}, true},
		{Feedback{Why: "decision"}, false},
		{Feedback{Why: "decision", Merged: true, Conflicts: []string{"README.md"}}, false},
	} {
		got, err := r.a.roles.workerPrompt(t.Context(), &Bead{ID: "o/r#7", Repo: "o/r", Issue: 7}, &Issue{Number: 7}, pr, &c.fb, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(got, "not on the PR yet") != c.want {
			t.Errorf("%+v: want the note %v:\n%s", c.fb, c.want, got)
		}
	}
}

func TestFixRoundOnAConflictedPRChecksTheConflictCap(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success")
	b := r.bead(t, 7)
	b.ReviewSHA, b.Verdict, b.VerdictBody = r.fk.onlyPR().Head.SHA, "REQUEST_CHANGES", "add a test"
	b.ConflictTotal = conflictTotalFactor * r.a.cfg.Governor.MaxRetries
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.fk.conflict = true
	runs := roleRuns(t, r, "worker")
	r.tick(t)
	if b := r.bead(t, 7); !b.Escalated || !strings.Contains(b.LastError, parkConflictCap) || roleRuns(t, r, "worker") != runs {
		t.Fatalf("a fix round ran past the conflict cap: %+v", b)
	}
}

// The merge tree equals the PR's own for a base file the agent took out, so a
// comparison with the PR's head alone does not see it.
func TestAcceptSeesADeniedBaseFileTakenOutOfAMerge(t *testing.T) {
	r := newRig(t, "auto-merge")
	ctx := t.Context()
	pr := approvedPR(t, r)
	r.pushToMain(t, "README.md", "a line someone else landed")
	r.pushToMain(t, ".github/workflows/ci.yml", "on: push")
	wt, err := r.a.roles.git.Checkout(ctx, "o/r", pr.Head.Ref, "denied")
	if err != nil {
		t.Fatal(err)
	}
	defer wt.Remove()
	if conflicts, err := wt.MergeIn(ctx, "main"); err != nil || len(conflicts) != 1 {
		t.Fatalf("conflicts %v, %v", conflicts, err)
	}
	sh(t, wt.Dir, "sh", "-c", keepBothSides)
	if _, err := wt.Accept(ctx, r.a.cfg.DenyPaths); err != nil {
		t.Fatalf("the base's own change to a denied path was refused: %v", err)
	}
	if err := os.Remove(filepath.Join(wt.Dir, ".github/workflows/ci.yml")); err != nil {
		t.Fatal(err)
	}
	if _, err := wt.Accept(ctx, r.a.cfg.DenyPaths); err == nil || !strings.Contains(err.Error(), "denied path") {
		t.Fatalf("Accept = %v, want a denied path", err)
	}
}

func TestConflictOnAGreenUnreviewedHeadIsFixedBeforeTheReview(t *testing.T) {
	for name, guarded := range map[string]bool{"one review": false, "review quorum": true} {
		t.Run(name, func(t *testing.T) {
			r, _ := quorumRig(t, []string{"rev-claude:claude", "rev-gemini:gemini"}, quorumMerge)
			reviews := 1
			if guarded {
				r.a.cfg.Governor.GuardedPaths = []string{"o/r:README.md"}
				reviews = 2
			}
			pr := openedPR(t, r)
			oldHead := pr.Head.SHA
			mainTip := r.pushToMain(t, "README.md", "a line someone else landed")
			r.fk.conflict, r.fk.behind = true, 1
			out := &syncBuf{}
			log.SetOutput(out)
			t.Cleanup(func() { log.SetOutput(os.Stderr) })
			r.tick(t)
			if s := out.String(); !strings.Contains(s, "dispatch fix conflict") || strings.Contains(s, "dispatch reviewer") || roleRuns(t, r, "reviewer") != 0 {
				t.Fatalf("want a conflict round and no review:\n%s", s)
			}
			if ps := parents(t, r.remote, pr.Head.Ref); len(ps) != 2 || ps[0] != oldHead || ps[1] != mainTip {
				t.Fatalf("want a merge commit of %s and %s, got parents %v", oldHead, mainTip, ps)
			}
			if b := r.bead(t, 7); b.ConflictRounds != 1 || b.ConflictTotal != 1 || b.ConflictRuns != 1 {
				t.Fatalf("want one conflict round counted: %+v", b)
			}
			r.fk.conflict, r.fk.behind = false, 0
			r.fk.syncHeads(t, r.remote, "success")
			drive(t, r, pr, 6)
			if !pr.Merged || roleRuns(t, r, "reviewer") != reviews {
				t.Fatalf("merged %v after %d review runs, want %d:\n%s", pr.Merged, roleRuns(t, r, "reviewer"), reviews, out)
			}
			if n := strings.Count(out.String(), "dispatch reviewer"); n != 1 {
				t.Fatalf("%d review dispatches, want 1:\n%s", n, out)
			}
		})
	}
}

func TestReviewStartsWhenNoConflictIsKnown(t *testing.T) {
	for name, set := range map[string]func(r *rig, pr *fakePR){
		"empty state":  func(r *rig, pr *fakePR) { pr.MergeableState = "" },
		"failed GetPR": func(r *rig, pr *fakePR) { r.fk.prErr = pr.Number },
		"failed compare": func(r *rig, pr *fakePR) {
			r.fk.conflict, r.fk.behind, r.fk.compareFail = true, 1, true
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			pr := openedPR(t, r)
			set(r, pr)
			runs := roleRuns(t, r, "worker")
			r.tick(t)
			if b := r.bead(t, 7); b.Verdict != "APPROVE" || b.ReviewSHA != pr.Head.SHA || roleRuns(t, r, "worker") != runs {
				t.Fatalf("want a review and no conflict round: %+v", b)
			}
		})
	}
}

func TestReviewWaitsForGitHubToComputeAConflict(t *testing.T) {
	for name, guarded := range map[string]bool{"one review": false, "review quorum": true} {
		t.Run(name, func(t *testing.T) {
			r, _ := quorumRig(t, []string{"rev-claude:claude", "rev-gemini:gemini"}, quorumMerge)
			reviews := 1
			if guarded {
				r.a.cfg.Governor.GuardedPaths = []string{"o/r:README.md"}
				reviews = 2
			}
			pr := openedPR(t, r)
			oldHead := pr.Head.SHA
			mainTip := r.pushToMain(t, "README.md", "a line someone else landed")
			r.fk.conflict, r.fk.behind, r.fk.unknown = true, 1, 1
			out := &syncBuf{}
			log.SetOutput(out)
			t.Cleanup(func() { log.SetOutput(os.Stderr) })
			r.tick(t)
			if b := r.bead(t, 7); roleRuns(t, r, "reviewer") != 0 || b.ConflictTotal != 0 || b.Retries != 0 || b.LastError != "" {
				t.Fatalf("want a wait that costs nothing: %+v\n%s", b, out)
			}
			r.clearBackoff(t)
			r.tick(t)
			if s := out.String(); !strings.Contains(s, "mergeability is unknown") || !strings.Contains(s, "before its review: conflict round") || roleRuns(t, r, "reviewer") != 0 {
				t.Fatalf("want a conflict round and no review:\n%s", s)
			}
			if ps := parents(t, r.remote, pr.Head.Ref); len(ps) != 2 || ps[0] != oldHead || ps[1] != mainTip {
				t.Fatalf("want a merge commit of %s and %s, got parents %v", oldHead, mainTip, ps)
			}
			if b := r.bead(t, 7); b.ConflictRounds != 1 || b.ConflictTotal != 1 {
				t.Fatalf("want one conflict round counted: %+v", b)
			}
			r.fk.conflict, r.fk.behind = false, 0
			r.fk.syncHeads(t, r.remote, "success")
			drive(t, r, pr, 6)
			if n := strings.Count(out.String(), "dispatch reviewer"); !pr.Merged || n != 1 || roleRuns(t, r, "reviewer") != reviews {
				t.Fatalf("merged %v, %d review dispatches, %d review runs:\n%s", pr.Merged, n, roleRuns(t, r, "reviewer"), out)
			}
		})
	}
}

func TestReviewStartsWhenTheStateStaysUnknown(t *testing.T) {
	r := newRig(t, "auto-merge")
	pr := openedPR(t, r)
	pr.MergeableState = "unknown"
	out := &syncBuf{}
	log.SetOutput(out)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	for i := range unknownAsks {
		r.fk.behind = i // a moving base does not restart the bound
		r.tick(t)
		r.tick(t) // within the wait: GitHub is not asked again
		if b := r.bead(t, 7); b.ReviewSHA != "" || b.Retries != 0 || b.LastError != "" || b.ConflictTotal != 0 {
			t.Fatalf("ask %d: want a wait that costs nothing: %+v", i+1, b)
		}
		r.clearBackoff(t)
	}
	r.tick(t)
	if b := r.bead(t, 7); b.Verdict != "APPROVE" || b.ReviewSHA != pr.Head.SHA || b.ConflictTotal != 0 {
		t.Fatalf("want the review once the bound ends: %+v\n%s", b, out)
	}
	if s := out.String(); strings.Count(s, "waiting before the review") != unknownAsks || !strings.Contains(s, "reviewing anyway") {
		t.Fatalf("waits and giving up are not logged:\n%s", s)
	}
}

func TestUnknownStateKeepsTheCountOfFailedReviews(t *testing.T) {
	r := newRig(t, "auto-merge", "VERDICT_JSON={}")
	pr := openedPR(t, r)
	r.tick(t)
	pr.MergeableState = "unknown"
	r.clearBackoff(t)
	r.tick(t)
	if n := reviewFails(r.bead(t, 7).LastError); n != 1 {
		t.Fatalf("%d failed reviews after a wait, want 1", n)
	}
}

// noConflictRound fails when a stale conflict cost the PR anything before its review.
func noConflictRound(t *testing.T, r *rig, head string) *Bead {
	t.Helper()
	b := r.bead(t, 7)
	if pr := r.fk.onlyPR(); b.ConflictTotal != 0 || b.ConflictRuns != 0 || strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)) != head {
		t.Fatalf("a stale conflict started a round: %+v", b)
	}
	return b
}

func TestStaleConflictBeforeTheReviewDoesNotHoldIt(t *testing.T) {
	r := newRig(t, "auto-merge")
	pr := openedPR(t, r)
	head := pr.Head.SHA
	r.fk.conflict = true
	r.tick(t)
	if b := noConflictRound(t, r, head); b.ReviewSHA != head || b.Verdict != "APPROVE" {
		t.Fatalf("a stale conflict held the review: %+v", b)
	}
}

func TestStaleConflictWhileTheReviewWaitsForALimit(t *testing.T) {
	for name, guarded := range map[string]bool{"one review": false, "review quorum": true} {
		t.Run(name, func(t *testing.T) {
			r, _ := quorumRig(t, []string{"rev-claude:claude"})
			if guarded {
				r.a.cfg.Governor.GuardedPaths = []string{"o/r:README.md"}
			}
			r.a.roles.cool["rev-claude"] = time.Now().Add(time.Hour)
			pr := openedPR(t, r)
			head := pr.Head.SHA
			r.fk.conflict = true
			for i := 0; i < 8; i++ {
				r.clearBackoff(t)
				r.tick(t)
			}
			if b := noConflictRound(t, r, head); b.Retries != 0 || b.Escalated || b.Stage != StPROpen || !strings.HasPrefix(b.LastError, errLimit.Error()) {
				t.Fatalf("the review does not wait for the limit: %+v", b)
			}
			mainTip := r.pushToMain(t, "README.md", "a line someone else landed")
			r.fk.behind = 1
			r.clearBackoff(t)
			r.tick(t)
			if ps := parents(t, r.remote, pr.Head.Ref); len(ps) != 2 || ps[1] != mainTip {
				t.Fatalf("a real conflict on the same head got no round: parents %v, %+v", ps, r.bead(t, 7))
			}
		})
	}
}

func TestStaleConflictKeepsTheCountOfFailedReviews(t *testing.T) {
	r := newRig(t, "auto-merge", "VERDICT_JSON={}")
	pr := openedPR(t, r)
	head := pr.Head.SHA
	r.tick(t)
	if n := reviewFails(r.bead(t, 7).LastError); n != 1 {
		t.Fatalf("%d failed reviews, want 1", n)
	}
	r.fk.conflict = true
	for i := 0; i < r.a.cfg.Governor.MaxRetries; i++ {
		r.clearBackoff(t)
		r.tick(t)
	}
	if b := noConflictRound(t, r, head); !b.Escalated || !strings.Contains(b.LastError, "the review did not complete") {
		t.Fatalf("want it parked for its failed reviews: %+v", b)
	}
	if n := roleRuns(t, r, "reviewer"); n != r.a.cfg.Governor.MaxRetries {
		t.Fatalf("%d reviews ran, want %d", n, r.a.cfg.Governor.MaxRetries)
	}
}

func TestStaleConflictBeforeTheReviewCostsNoFixRound(t *testing.T) {
	r := newRig(t, "auto-merge", `VERDICT_JSON={"verdict":"REQUEST_CHANGES","summary":"add a test"}`)
	pr := openedPR(t, r)
	head := pr.Head.SHA
	b := r.bead(t, 7)
	b.Retries = r.a.cfg.Governor.MaxRetries - 1
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.fk.conflict = true
	r.tick(t)
	if b := noConflictRound(t, r, head); b.Verdict != "REQUEST_CHANGES" || b.Retries != r.a.cfg.Governor.MaxRetries-1 {
		t.Fatalf("want a review that costs no fix round: %+v", b)
	}
	out := &syncBuf{}
	log.SetOutput(out)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	r.clearBackoff(t)
	r.tick(t)
	if b := r.bead(t, 7); b.Escalated || !strings.Contains(out.String(), "dispatch fix review") {
		t.Fatalf("the last fix round did not run: %+v\n%s", b, out)
	}
}

func TestConflictAfterAStaleOneIsNotTakenForStale(t *testing.T) {
	r := newRig(t, "auto-merge")
	pr := openedPR(t, r)
	b := r.bead(t, 7)
	b.LastError, b.Retries = errBaseMerged, r.a.cfg.Governor.MaxRetries
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	mainTip := r.pushToMain(t, "README.md", "a line someone else landed")
	r.fk.conflict, r.fk.behind = true, 1
	r.tick(t)
	if ps := parents(t, r.remote, pr.Head.Ref); len(ps) != 2 || ps[1] != mainTip {
		t.Fatalf("want the base merged in, got parents %v; bead %+v", ps, r.bead(t, 7))
	}
}

func TestConflictOnAnUnreviewedHeadInTheQueueIsNotPushedTo(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.mq = true
	pr := openedPR(t, r)
	head := pr.Head.SHA
	r.pushToMain(t, "README.md", "a line someone else landed")
	r.fk.conflict, r.fk.behind, r.fk.inQueue[pr.Number] = true, 1, true
	runs := roleRuns(t, r, "worker")
	r.tick(t)
	if now := strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)); now != head || roleRuns(t, r, "worker") != runs || roleRuns(t, r, "reviewer") != 0 {
		t.Fatalf("a round or a review ran on a queued PR: head %s, want %s: %+v", now, head, r.bead(t, 7))
	}
}

// baseMovesDuringRun lands a change of file on main while the worker's nth run
// is under way, and returns the shell script that does it and the new main tip.
func baseMovesDuringRun(t *testing.T, r *rig, file, text string, nth int) (script, tip string) {
	t.Helper()
	tmp := t.TempDir()
	dir := filepath.Join(tmp, "moved")
	sh(t, tmp, "git", "clone", "-q", r.remote, dir)
	if err := os.WriteFile(filepath.Join(dir, file), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	sh(t, dir, "git", "add", ".")
	sh(t, dir, "git", "-c", "user.name=h", "-c", "user.email=h@h", "commit", "-qm", "base moved")
	runs := filepath.Join(tmp, "runs")
	script = fmt.Sprintf("echo run >> '%s'\n[ $(wc -l < '%s') -ne %d ] || git -C '%s' push -q origin HEAD:main || exit 1\n", runs, runs, nth, dir)
	return script, strings.TrimSpace(sh(t, dir, "git", "rev-parse", "HEAD"))
}

// movedBaseRound runs one round of kind why on a PR that conflicts with main
// in README.md. script makes the lines of the worker's script.
func movedBaseRound(t *testing.T, why string, script func(r *rig) string) (r *rig, pr *fakePR, oldHead string, out *syncBuf) {
	t.Helper()
	r = newRig(t, "auto-merge")
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success")
	pr = r.fk.onlyPR()
	oldHead = pr.Head.SHA
	b := r.bead(t, 7)
	switch why {
	case "conflict":
		r.fk.syncHeads(t, r.remote, "")
		delete(r.fk.checks, oldHead)
	case "review":
		b.ReviewSHA, b.Verdict, b.VerdictBody = oldHead, "REQUEST_CHANGES", "add a test"
	case "decision":
		b.Direction, b.DirectionPending = "Add a test.", true
	case "human":
		pr.reviews = append(pr.reviews, Review{ID: 5, State: "CHANGES_REQUESTED", Body: "add a test", User: User{"boss"}, AuthorAssociation: "OWNER"})
	}
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.pushToMain(t, "README.md", "landed before the run")
	conflictWorker(t, r, script(r), "Fixed.")
	r.fk.conflict = true
	out = &syncBuf{}
	log.SetOutput(out)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	r.tick(t)
	if !strings.Contains(out.String(), "dispatch fix "+why) {
		t.Fatalf("no %s round:\n%s", why, out)
	}
	return r, pr, oldHead, out
}

func TestRoundMergesABaseThatMovedDuringTheRun(t *testing.T) {
	for _, why := range []string{"conflict", "review", "decision", "human"} {
		for _, c := range []struct {
			name, file, text string
			runs             int
		}{
			{"same lines", "README.md", "hello\nmoved line\n", 2},
			{"another file", "OTHER.md", "moved line\n", 1},
		} {
			t.Run(why+" "+c.name, func(t *testing.T) {
				var tip string
				before := 0
				r, pr, oldHead, out := movedBaseRound(t, why, func(r *rig) string {
					var move string
					move, tip = baseMovesDuringRun(t, r, c.file, c.text, 1)
					before = roleRuns(t, r, "worker")
					return move + keepBothSides + "\necho fixed >> FIX.md"
				})
				if commits := sh(t, r.remote, "git", "rev-list", pr.Head.Ref); !strings.Contains(commits, tip) || !strings.Contains(commits, oldHead) {
					t.Fatalf("the pushed head lacks main's tip %s or the old head:\n%s\n%s", short(tip), commits, out)
				}
				if got := sh(t, r.remote, "git", "show", pr.Head.Ref+":"+c.file); !strings.Contains(got, "moved line") || strings.Contains(got, "<<<<<<<") {
					t.Fatalf("%s:\n%s", c.file, got)
				}
				if n := roleRuns(t, r, "worker") - before; n != c.runs {
					t.Fatalf("%d worker runs, want %d:\n%s", n, c.runs, out)
				}
				if !strings.Contains(out.String(), "main moved during the "+why+" round") {
					t.Fatalf("the log does not say that the base moved:\n%s", out)
				}
				retries := 1
				if why == "conflict" {
					retries = 0
				}
				if b := r.bead(t, 7); b.LastError != "" || b.Retries != retries || b.ConflictRounds != 1 || b.ConflictRuns != 1 || b.ConflictUnproven != 1 {
					t.Fatalf("want one pushed round counted: %+v", b)
				}
			})
		}
	}
}

func TestRoundPushesNoHeadItCannotMergeWithTheMovedBase(t *testing.T) {
	const moved = "hello\nmoved line\n"
	once := func(t *testing.T, what string) string {
		return fmt.Sprintf("if [ ! -e '%[1]s' ]; then touch '%[1]s'; %[2]s; else :; fi", filepath.Join(t.TempDir(), "done"), what)
	}
	for _, why := range []string{"conflict", "review"} {
		for _, c := range []struct {
			name, want string
			script     func(t *testing.T, r *rig) string
		}{
			{"markers left", "conflict markers left in: README.md", func(t *testing.T, r *rig) string {
				move, _ := baseMovesDuringRun(t, r, "README.md", moved, 1)
				return move + once(t, keepBothSides)
			}},
			{"verify fails on the merge", "verify exited", func(t *testing.T, r *rig) string {
				move, _ := baseMovesDuringRun(t, r, "OTHER.md", moved, 1)
				r.a.cfg.Verify = map[string][]string{"o/r": {"sh", "-c", "test ! -e OTHER.md"}}
				return move + keepBothSides + "\necho fixed >> FIX.md"
			}},
			{"denied path", "denied path", func(t *testing.T, r *rig) string {
				move, _ := baseMovesDuringRun(t, r, "README.md", moved, 1)
				return move + keepBothSides + "\n" + "[ ! -e FIX.md ] || { mkdir -p .github/workflows; echo x > .github/workflows/x.yml; }\necho fixed >> FIX.md"
			}},
		} {
			t.Run(why+" "+c.name, func(t *testing.T) {
				r, pr, oldHead, out := movedBaseRound(t, why, func(r *rig) string { return c.script(t, r) })
				if now := strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)); now != oldHead {
					t.Fatalf("pushed %s:\n%s", now, out)
				}
				if b := r.bead(t, 7); !strings.Contains(b.LastError, c.want) || b.ConflictUnproven != 0 || b.ConflictRounds != 1 {
					t.Fatalf("want %q and a failed round: %+v", c.want, b)
				}
			})
		}
	}
}

// secondRun makes a worker script that keeps both sides and adds FIX.md in the
// round's first run, while main moves on the same lines, and runs what after it.
func secondRun(t *testing.T, r *rig, what string) string {
	t.Helper()
	move, _ := baseMovesDuringRun(t, r, "README.md", "hello\nmoved line\n", 1)
	return move + fmt.Sprintf("if [ ! -e FIX.md ]; then %s; echo fixed >> FIX.md; else %s; fi", keepBothSides, what)
}

// The worker did the round's work; only the follow-up merge failed. Nothing may
// read that as a round without a change.
func TestUnresolvedMovedBaseIsNoRoundWithoutAChange(t *testing.T) {
	for _, why := range []string{"conflict", "review", "decision", "human"} {
		for _, c := range []struct{ name, second, want string }{
			{"markers untouched", ":", "conflict markers left in: README.md"},
			{"merge undone", "git reset -q --hard", "merge was not resolved"},
		} {
			t.Run(why+" "+c.name, func(t *testing.T) {
				r, pr, oldHead, out := movedBaseRound(t, why, func(r *rig) string {
					withDecider(r)
					return secondRun(t, r, c.second)
				})
				b := r.bead(t, 7)
				if !strings.Contains(b.LastError, c.want) || !strings.Contains(b.LastError, errBaseMoved.Error()) || strings.Contains(b.LastError, errNoChange.Error()) {
					t.Fatalf("last error %q, want %q after the base moved and no word of a round without a change\n%s", b.LastError, c.want, out)
				}
				if now := strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)); now != oldHead {
					t.Fatalf("pushed %s:\n%s", now, out)
				}
				ran := roleRuns(t, r, "worker")
				r.clearBackoff(t)
				r.tick(t)
				if b := r.bead(t, 7); b.DirectedNoChangeSHA != "" || b.Stage == StNeedsHuman || b.Decisions != 0 || roleRuns(t, r, "worker") == ran {
					t.Fatalf("want the round to run again, not a ruling: %+v\n%s", b, out)
				}
			})
		}
	}
}

func TestUsageLimitAfterTheBaseMovedIsWaitedOut(t *testing.T) {
	for _, why := range []string{"conflict", "review"} {
		t.Run(why, func(t *testing.T) {
			r, _, _, out := movedBaseRound(t, why, func(r *rig) string {
				return secondRun(t, r, "echo 'usage limit reached. Resets in 16h26m44s.'; exit 1")
			})
			b := r.bead(t, 7)
			if !strings.Contains(b.LastError, errBaseMoved.Error()) || time.Until(time.Unix(b.BackoffUntil, 0)) < 16*time.Hour {
				t.Fatalf("want a wait for the limit's reset after the base moved: %+v\n%s", b, out)
			}
			if err := r.a.store.setStageSince(b.ID, time.Now().Add(-stallAfter-time.Hour)); err != nil {
				t.Fatal(err)
			}
			r.tick(t)
			if b := r.bead(t, 7); b.Stage == StNeedsHuman {
				t.Fatalf("parked while it waits for the limit: %+v\n%s", b, out)
			}
		})
	}
}

func TestRoundEndsWhenTheBaseConflictsAgain(t *testing.T) {
	r, pr, oldHead, out := movedBaseRound(t, "conflict", func(r *rig) string {
		first, _ := baseMovesDuringRun(t, r, "README.md", "hello\nmoved line\n", 1)
		// The second move builds on the first, so it is made in the second run.
		dir := filepath.Join(t.TempDir(), "again")
		second := fmt.Sprintf("if [ -e FIX.md ]; then git clone -q '%[1]s' '%[2]s' && printf 'hello\\nother words\\n' > '%[2]s/README.md' && git -C '%[2]s' -c user.name=h -c user.email=h@h commit -qam again && git -C '%[2]s' push -q origin HEAD:main || exit 1; fi\n", r.remote, dir)
		return first + second + keepBothSides + "\necho fixed >> FIX.md"
	})
	if now := strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)); now != oldHead {
		t.Fatalf("pushed %s:\n%s", now, out)
	}
	if b := r.bead(t, 7); !strings.Contains(b.LastError, errBaseMoved.Error()) || b.ConflictRounds != 1 || b.ConflictUnproven != 0 {
		t.Fatalf("want a failed round because the base moved: %+v\n%s", b, out)
	}
}

// Git resolves the first merge alone; the base moves while verify runs.
func TestCleanConflictRoundFollowsABaseThatMovesDuringVerify(t *testing.T) {
	r := newRig(t, "auto-merge")
	pr := approvedPR(t, r)
	r.pushToMain(t, "OTHER.md", "unrelated")
	move, tip := baseMovesDuringRun(t, r, "README.md", "hello\nmoved line\n", 1)
	r.a.cfg.Verify = map[string][]string{"o/r": {"sh", "-c", move}}
	conflictWorker(t, r, keepBothSides, "Fixed.")
	r.fk.conflict = true
	old := pr.Head.SHA
	for i := 0; i < 4 && strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)) == old; i++ {
		r.tick(t)
	}
	if ps := parents(t, r.remote, pr.Head.Ref); len(ps) != 2 || ps[1] != tip {
		t.Fatalf("parents %v, want main's tip %s; bead %+v", ps, tip, r.bead(t, 7))
	}
}

// tromso#534: GitHub kept reporting a conflict at a head that already held its
// base, and each release gave that head a fresh batch of conflict rounds.
func TestAlreadyMergedRoundsAreBoundedPerHeadAcrossReleases(t *testing.T) {
	escalates := `DECISION_JSON={"decision":"ESCALATE","rationale":"Needs a person.","evidence":[{"kind":"file","ref":"README.md","claim":"the file"}]}`
	merges := `DECISION_JSON={"decision":"MERGE","rationale":"The change is sound.","evidence":[{"kind":"file","ref":"README.md","claim":"the file it changes"}]}`
	for name, c := range map[string]struct {
		decision, ci string
	}{
		"merge gate, no decider":       {"", "success"},
		"merge gate, decider ESCALATE": {escalates, "success"},
		"merge gate, decider MERGE":    {merges, "success"},
		"checks fail, no decider":      {"", "build-red"},
		"checks fail, decider":         {escalates, "build-red"},
	} {
		t.Run(name, func(t *testing.T) {
			var buf syncBuf
			log.SetOutput(&buf)
			t.Cleanup(func() { log.SetOutput(os.Stderr) })
			prompts := filepath.Join(t.TempDir(), "prompts")
			r := newRig(t, "auto-merge", "PROMPT_LOG="+prompts)
			if c.decision != "" {
				r = withDecider(newRig(t, "auto-merge", "PROMPT_LOG="+prompts, c.decision))
			}
			pr := approvedPR(t, r)
			max := r.a.cfg.Governor.MaxRetries
			remoteHead := func() string { return strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)) }
			rounds := func() int { return strings.Count(buf.String(), "dispatch fix conflict") }
			release := func() {
				r.fk.mu.Lock()
				r.fk.issues[7].Labels = []Label{{"hive/actionable"}}
				r.fk.mu.Unlock()
			}
			untilParked := func() {
				t.Helper()
				for i := 0; i < 6*max+8; i++ {
					r.clearBackoff(t)
					r.tick(t)
					if r.bead(t, 7).Escalated {
						return
					}
				}
				t.Fatalf("never parked, %d rounds: %+v", rounds(), r.bead(t, 7))
			}

			head := pr.Head.SHA
			r.fk.conflict = true
			r.fk.syncHeads(t, r.remote, c.ci)
			for cycle := range 3 {
				untilParked()
				if n := rounds(); n != max {
					t.Fatalf("%d conflict rounds at %s after %d releases, want %d", n, short(head), cycle, max)
				}
				said := r.bead(t, 7).LastError
				if c.decision != "" {
					asked, err := os.ReadFile(prompts)
					if err != nil {
						t.Fatal(err)
					}
					said = string(asked)
				}
				if !strings.Contains(said, errBaseMerged) || !strings.Contains(said, "unchanged head "+short(head)) {
					t.Errorf("the reason does not name the head and its state: %+v", r.bead(t, 7))
				}
				release()
			}
			if remoteHead() != head {
				t.Fatal("the head moved, so the test proves nothing")
			}

			// The base moves on: now a round has something to merge, and its push gives a new head.
			tip := r.pushToMain(t, "README.md", "a line someone else landed")
			r.fk.behind = 1
			for i := 0; i < 6 && remoteHead() == head; i++ {
				release()
				r.clearBackoff(t)
				r.tick(t)
			}
			if ps := parents(t, r.remote, pr.Head.Ref); len(ps) != 2 || ps[1] != tip {
				t.Fatalf("the moved base was not merged in: parents %v; %+v", ps, r.bead(t, 7))
			}
			r.fk.conflict, r.fk.behind, pr.MergeableState = false, 0, "clean"
			r.fk.syncHeads(t, r.remote, "")
			r.clearBackoff(t)
			r.tick(t)
			if b := r.bead(t, 7); b.ConflictRounds != 0 || b.ConflictUnproven != 0 || strings.HasPrefix(b.BaseMerged, pr.Head.SHA) {
				t.Fatalf("the round that merged and pushed spends a cap: %+v", b)
			}
		})
	}
}

// tuna-desktop#1045: the compare API said that the head was behind while git found
// the base in it, so the head's cap never held.
func TestAlreadyMergedRoundsAreBoundedWhateverTheCompareSays(t *testing.T) {
	for name, c := range map[string]struct {
		behind      int
		compareFail bool
		ci          string
		total       int // conflict rounds that earlier heads spent
	}{
		"merge gate, behind":                   {behind: 1, ci: "success"},
		"merge gate, compare fails":            {compareFail: true, ci: "success"},
		"checks fail, behind":                  {behind: 1, ci: "build-red"},
		"checks fail, compare fails":           {compareFail: true, ci: "build-red"},
		"behind, parked by the PR's total cap": {behind: 1, ci: "success", total: 1},
	} {
		t.Run(name, func(t *testing.T) {
			var buf syncBuf
			log.SetOutput(&buf)
			t.Cleanup(func() { log.SetOutput(os.Stderr) })
			r := newRig(t, "auto-merge")
			pr := approvedPR(t, r)
			head, max := pr.Head.SHA, r.a.cfg.Governor.MaxRetries
			rounds := func() int { return strings.Count(buf.String(), "dispatch fix conflict") }
			ticks := func() {
				for range 3*max + 4 {
					r.clearBackoff(t)
					r.tick(t)
				}
			}
			if c.total > 0 {
				if _, err := r.a.store.db.Exec(`UPDATE beads SET conflict_total = ?`, conflictTotalFactor*max-c.total); err != nil {
					t.Fatal(err)
				}
			}
			r.fk.conflict, r.fk.behind, r.fk.compareFail = true, c.behind, c.compareFail
			r.fk.syncHeads(t, r.remote, c.ci)
			want, reason := max, errBaseMerged
			if c.total > 0 {
				want, reason = c.total, parkConflictCap
			}
			for release := range 3 {
				ticks()
				if n := rounds(); n != want {
					t.Fatalf("%d conflict rounds at one head after %d releases, want %d: %+v", n, release, want, r.bead(t, 7))
				}
				if b := r.bead(t, 7); !b.Escalated || !strings.Contains(b.LastError, reason) {
					t.Fatalf("not parked for %q: %+v", reason, b)
				}
				want, reason = max, errBaseMerged // a release does not restart the head's count
				r.fk.mu.Lock()
				r.fk.issues[7].Labels = []Label{{"hive/actionable"}}
				r.fk.mu.Unlock()
			}
			if got := strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)); got != head {
				t.Fatal("the head moved, so the test proves nothing")
			}

			tip := r.pushToMain(t, "README.md", "a line someone else landed")
			ticks()
			if ps := parents(t, r.remote, pr.Head.Ref); len(ps) != 2 || ps[1] != tip {
				t.Fatalf("the moved base was not merged in: parents %v; %+v", ps, r.bead(t, 7))
			}
		})
	}
}

func TestBaseMergedCapHoldsWhenTheBaseTipIsUnknown(t *testing.T) {
	r := newRig(t, "auto-merge")
	pr := approvedPR(t, r)
	b := r.bead(t, 7)
	b.BaseMerged = fmt.Sprintf("%s %d", pr.Head.SHA, r.a.cfg.Governor.MaxRetries)
	if why := r.a.gov.baseMergedCap(context.Background(), b, &pr.PRState); why != "" {
		t.Fatalf("a record without a tip gets one round, which records it: %s", why)
	}
	gone := pr.PRState
	gone.Base.Ref = "gone"
	if why := r.a.gov.baseMergedCap(context.Background(), b, &gone); !strings.Contains(why, errBaseMerged) {
		t.Fatalf("a round may run though the base's tip is unknown: %q", why)
	}
}

func TestMergeWaitAlreadyMergedRoundsHonourTheHeadsCap(t *testing.T) {
	r := newRig(t, "auto-merge")
	pr := approvedPR(t, r)
	r.fk.conflict, pr.MergeableState = true, "dirty"
	b := r.bead(t, 7)
	b.Stage, b.Escalated, b.LastError = StNeedsHuman, true, "it changes a guarded path: "+ownerMerges
	tip := strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", "main"))
	for range r.a.cfg.Governor.MaxRetries {
		b.countBaseMerged(pr.Head.SHA, tip)
	}
	r.fk.behind = 1 // a stale compare
	if c, ok := r.a.gov.keepMergeable(context.Background(), b, r.fk.issues[7], &pr.PRState); ok {
		t.Fatalf("a %s round ran past the cap of its head", c.role)
	}
	if !strings.Contains(b.LastError, "unchanged head "+short(pr.Head.SHA)) {
		t.Fatalf("the note does not name the head: %s", b.LastError)
	}
}

// overlapRig has PR b approved, green and in the merge queue, and PR c of the same file
// dirty after another change landed on main. No tick has seen c as dirty yet.
func overlapRig(t *testing.T) (r *rig, b, c *fakePR) {
	t.Helper()
	r = newRig(t, "auto-merge")
	r.fk.mq = true
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.fk.issues[8] = &Issue{Number: 8, Title: "Add another line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	for _, pr := range r.fk.prs {
		switch n, _ := issueOfBranch(pr.Head.Ref); n {
		case 7:
			b = pr
		case 8:
			c = pr
		}
	}
	if b == nil || c == nil {
		t.Fatalf("want two PRs: %v", r.fk.prs)
	}
	r.fk.syncHeads(t, r.remote, "")
	r.fk.checks[b.Head.SHA] = "success"
	r.fk.checks[c.Head.SHA] = "pending"
	for i := 0; i < 4 && !r.fk.inQueue[b.Number]; i++ {
		r.tick(t)
	}
	if !r.fk.inQueue[b.Number] {
		t.Fatalf("B is not in the queue: %+v", r.bead(t, 7))
	}
	r.pushToMain(t, "README.md", "a line someone else landed")
	delete(r.fk.checks, c.Head.SHA)
	c.MergeableState = "dirty"
	return r, b, c
}

func remoteHead(t *testing.T, r *rig, pr *fakePR) string {
	t.Helper()
	return strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref))
}

func noRoundCounted(t *testing.T, b *Bead) {
	t.Helper()
	if b.ConflictRounds != 0 || b.ConflictTotal != 0 || b.ConflictRuns != 0 || b.Retries != 0 || b.Escalated || b.Stage == StNeedsHuman {
		t.Fatalf("a held round counted or parked: %+v", b)
	}
}

func TestConflictRoundWaitsForAnOverlappingPRInTheQueue(t *testing.T) {
	r, b, c := overlapRig(t)
	var buf syncBuf
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	head, runs := c.Head.SHA, roleRuns(t, r, "worker")
	// c has been in its stage for almost as long as parkStalled allows.
	if err := r.a.store.setStageSince(beadID("o/r", 8), time.Now().Add(-stallAfter+time.Minute)); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		r.tick(t)
	}
	if remoteHead(t, r, c) != head || roleRuns(t, r, "worker") != runs {
		t.Fatalf("a round started while B is in the queue:\n%s", buf.String())
	}
	noRoundCounted(t, r.bead(t, 8))
	want := fmt.Sprintf("waits for PR #%d", b.Number)
	if n := strings.Count(buf.String(), want); n != 1 {
		t.Fatalf("%q logged %d times:\n%s", want, n, buf.String())
	}
	if d := r.a.store.InStageFor(beadID("o/r", 8)); d > time.Hour {
		t.Fatalf("the hold leaves the item near parkStalled: in its stage for %s", d)
	}

	// B merges.
	dir := filepath.Join(t.TempDir(), "merge")
	sh(t, "", "git", "clone", "-q", r.remote, dir)
	sh(t, dir, "sh", "-c", "git -c user.name=x -c user.email=x@x merge -q --no-ff -m B origin/"+b.Head.Ref+
		" || { sed -i '/^<<<<<<< /d;/^=======$/d;/^>>>>>>> /d' README.md && git add README.md && git -c user.name=x -c user.email=x@x commit -qm B; }")
	sh(t, dir, "git", "push", "-q", "origin", "main")
	bLines := strings.Split(strings.TrimSpace(sh(t, r.remote, "git", "show", b.Head.SHA+":README.md")), "\n")
	b.Merged, b.State, r.fk.inQueue[b.Number] = true, "closed", false

	for i := 0; i < 4 && remoteHead(t, r, c) == head; i++ {
		r.tick(t)
	}
	if remoteHead(t, r, c) == head {
		t.Fatalf("no round after B merged:\n%s", buf.String())
	}
	readme := sh(t, r.remote, "git", "show", c.Head.Ref+":README.md")
	if !strings.Contains(readme, bLines[len(bLines)-1]) {
		t.Fatalf("C's new head lacks B's change:\n%s", readme)
	}
	if got := r.bead(t, 8); got.ConflictRuns != 1 {
		t.Fatalf("conflict runs = %d, want 1", got.ConflictRuns)
	}
}

func TestConflictRoundHoldEnds(t *testing.T) {
	for name, release := range map[string]func(t *testing.T, r *rig, b *fakePR){
		"B leaves the queue": func(t *testing.T, r *rig, b *fakePR) { r.fk.inQueue[b.Number] = false },
		"B is parked": func(t *testing.T, r *rig, b *fakePR) {
			bead := r.bead(t, 7)
			bead.Stage, bead.Escalated, bead.LastError = StNeedsHuman, true, "parked"
			if err := r.a.store.Save(bead); err != nil {
				t.Fatal(err)
			}
			r.fk.issues[7].Labels = append(r.fk.issues[7].Labels, Label{r.a.cfg.Labels.NeedsHuman})
		},
		"B gets a hold label": func(t *testing.T, r *rig, b *fakePR) { b.Labels = append(b.Labels, Label{r.a.cfg.Labels.Hold}) },
		"B is closed":         func(t *testing.T, r *rig, b *fakePR) { b.State, r.fk.inQueue[b.Number] = "closed", false },
		"the time limit ends": func(t *testing.T, r *rig, b *fakePR) {
			bead := r.bead(t, 8)
			f := strings.Fields(bead.ConflictHold)
			f[1] = fmt.Sprint(time.Now().Add(-conflictHoldMax).Unix())
			bead.ConflictHold = strings.Join(f, " ")
			if err := r.a.store.Save(bead); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, b, c := overlapRig(t)
			head := c.Head.SHA
			r.tick(t)
			r.tick(t)
			if remoteHead(t, r, c) != head {
				t.Fatal("the round was not held")
			}
			release(t, r, b)
			r.tick(t)
			if remoteHead(t, r, c) == head {
				t.Fatalf("no round: %+v", r.bead(t, 8))
			}
		})
	}
}

func TestConflictRoundStartsAtOnce(t *testing.T) {
	for name, setup := range map[string]func(r *rig, b, c *fakePR){
		"no file in common":           func(r *rig, b, c *fakePR) { b.files = []string{"OTHER.md"} },
		"the file list is unreadable": func(r *rig, b, c *fakePR) { r.fk.failPath = "/files" },
		"the file list is cut off": func(r *rig, b, c *fakePR) {
			b.files = []string{"README.md"}
			for i := range 299 {
				b.files = append(b.files, fmt.Sprintf("f%d", i))
			}
		},
		"B lacks the proof its label asks for": func(r *rig, b, c *fakePR) {
			b.Labels = append(b.Labels, Label{"needs-e2e"})
			unqueue(r, b, "")
		},
		"the forge refused to merge B": func(r *rig, b, c *fakePR) { unqueue(r, b, "merge: 405 review required") },
		"B broke the merge queue":      func(r *rig, b, c *fakePR) { unqueue(r, b, queueCauseMark+b.Head.SHA) },
	} {
		t.Run(name, func(t *testing.T) {
			r, b, c := overlapRig(t)
			setup(r, b, c)
			head := c.Head.SHA
			r.tick(t)
			if remoteHead(t, r, c) == head {
				t.Fatalf("no round: %+v", r.bead(t, 8))
			}
		})
	}
}

// B is ahead of C: it is approved and dirty too, or its checks run again.
func TestConflictRoundWaitsForAPRAhead(t *testing.T) {
	for name, setup := range map[string]func(r *rig, b, c *fakePR){
		"B is dirty too":       func(r *rig, b, c *fakePR) { b.MergeableState = "dirty" },
		"B's checks run again": func(r *rig, b, c *fakePR) { unqueue(r, b, ""); r.fk.checks[b.Head.SHA] = "pending" },
	} {
		t.Run(name, func(t *testing.T) {
			r, b, c := overlapRig(t)
			setup(r, b, c)
			head := c.Head.SHA
			r.tick(t)
			if remoteHead(t, r, c) != head {
				t.Fatalf("a round started: %+v", r.bead(t, 8))
			}
			noRoundCounted(t, r.bead(t, 8))
		})
	}
}

// unqueue puts B back as approved and merge-ready, out of the queue.
func unqueue(r *rig, b *fakePR, lastError string) {
	r.fk.inQueue[b.Number] = false
	bead, err := r.a.store.Bead(beadID("o/r", 7))
	if err != nil {
		panic(err)
	}
	bead.LastError = lastError
	if err := r.a.store.Save(bead); err != nil {
		panic(err)
	}
}

// The control for the unqueued cases of TestConflictRoundStartsAtOnce.
func TestAnApprovedGreenPROutsideTheQueueIsAboutToMerge(t *testing.T) {
	r, b, _ := overlapRig(t)
	unqueue(r, b, "")
	if !r.a.gov.aboutToMerge(context.Background(), r.bead(t, 7), "main") {
		t.Fatalf("B holds nothing: %+v", r.bead(t, 7))
	}
}

func TestConflictRoundWaitsForARenamedFile(t *testing.T) {
	r, b, c := overlapRig(t)
	b.files, b.renamed = []string{"NEW.md"}, map[string]string{"NEW.md": "README.md"}
	head := c.Head.SHA
	r.tick(t)
	if remoteHead(t, r, c) != head {
		t.Fatalf("a round started although B renames C's file: %+v", r.bead(t, 8))
	}
}

// A hold delays only the conflict round, not other work on the item.
func TestConflictHoldDelaysNoOtherWork(t *testing.T) {
	change := func(t *testing.T, r *rig, set func(*Bead)) {
		t.Helper()
		bead := r.bead(t, 8)
		set(bead)
		if err := r.a.store.Save(bead); err != nil {
			t.Fatal(err)
		}
	}
	for name, pend := range map[string]func(t *testing.T, r *rig, c *fakePR){
		"a person requests changes": func(t *testing.T, r *rig, c *fakePR) {
			rv := Review{ID: 99, State: "CHANGES_REQUESTED", AuthorAssociation: "OWNER", Body: "also this"}
			rv.User.Login = "owner"
			c.reviews = append(c.reviews, rv)
		},
		"the decider directs": func(t *testing.T, r *rig, c *fakePR) {
			change(t, r, func(b *Bead) { b.Direction, b.DirectionPending = "do it differently", true })
		},
		"the reviewer requests changes": func(t *testing.T, r *rig, c *fakePR) {
			change(t, r, func(b *Bead) { b.ReviewSHA, b.Verdict, b.VerdictBody = c.Head.SHA, "REQUEST_CHANGES", "fix it" })
		},
		"the review needs a re-run": func(t *testing.T, r *rig, c *fakePR) {
			change(t, r, func(b *Bead) {
				b.ReviewSHA, b.Verdict, b.ReviewNeeds = c.Head.SHA, "REQUEST_CHANGES", reviewNeeds{Kind: "rerun", Checks: []string{"ci"}}.String()
			})
		},
		"a check fails": func(t *testing.T, r *rig, c *fakePR) { r.fk.checks[c.Head.SHA] = "failure" },
		"a check was refused": func(t *testing.T, r *rig, c *fakePR) {
			change(t, r, func(b *Bead) { b.LastError = refusedCIMark(c.Head.SHA, []string{"ci"}) })
			r.fk.behind, r.fk.updateRefuse = 1, true
		},
	} {
		for _, held := range []bool{true, false} {
			when := " before any hold"
			if held {
				when = " during a hold"
			}
			t.Run(name+when, func(t *testing.T) {
				r, _, c := overlapRig(t)
				// The rig's worker resolves conflicts for a conflict round's prompt only.
				conflictWorker(t, r, "sed -i '/^<<<<<<< /d;/^=======$/d;/^>>>>>>> /d' README.md; echo done >> README.md", "done")
				var buf syncBuf
				log.SetOutput(&buf)
				t.Cleanup(func() { log.SetOutput(os.Stderr) })
				head, runs := c.Head.SHA, roleRuns(t, r, "worker")
				if held {
					r.tick(t)
					r.tick(t)
					if remoteHead(t, r, c) != head || roleRuns(t, r, "worker") != runs {
						t.Fatal("the round was not held")
					}
				}
				before := r.bead(t, 8).ConflictHold
				logged := strings.Count(buf.String(), "waits for PR")
				pend(t, r, c)
				r.tick(t)
				if roleRuns(t, r, "worker") != runs+1 || remoteHead(t, r, c) == head {
					t.Fatalf("no worker round: %+v", r.bead(t, 8))
				}
				// A round that starts is not logged or recorded as held.
				if got := r.bead(t, 8).ConflictHold; got != before || strings.Count(buf.String(), "waits for PR") != logged {
					t.Fatalf("a hold was recorded (%q, before %q):\n%s", got, before, buf.String())
				}
			})
		}
	}
}

func TestMergeWaitHoldDoesNotRepeatARefusedBranchUpdate(t *testing.T) {
	r, b, c := overlapRig(t)
	bead := r.bead(t, 8)
	bead.Stage, bead.Escalated, bead.LastError = StNeedsHuman, true, ownerMerges
	bead.ReviewSHA, bead.Verdict = c.Head.SHA, "APPROVE"
	if err := r.a.store.Save(bead); err != nil {
		t.Fatal(err)
	}
	if err := r.a.store.setStageSince(bead.ID, time.Now().Add(-2*mergeWaitUpdateStrict)); err != nil {
		t.Fatal(err)
	}
	r.fk.issues[8].Labels = append(r.fk.issues[8].Labels, Label{r.a.cfg.Labels.NeedsHuman})
	c.MergeableState = "behind"
	r.fk.behind, r.fk.updateRefuse = 1, true
	again := func() {
		t.Helper()
		bead := r.bead(t, 8)
		bead.MergeWait = strings.Replace(bead.MergeWait, `"until":`, `"was_until":`, 1)
		if err := r.a.store.Save(bead); err != nil {
			t.Fatal(err)
		}
		r.tick(t)
	}
	updates := func() (n int) {
		r.fk.mu.Lock()
		defer r.fk.mu.Unlock()
		for _, w := range r.fk.writes {
			if strings.Contains(w, "/update-branch") {
				n++
			}
		}
		return n
	}
	head := c.Head.SHA
	for range 3 {
		again()
	}
	if n := updates(); n != 1 || remoteHead(t, r, c) != head {
		t.Fatalf("%d branch updates while held, head moved: %v", n, remoteHead(t, r, c) != head)
	}
	want := fmt.Sprintf("after PR #%d, which changes the same files", b.Number)
	r.fk.mu.Lock()
	noted := slices.ContainsFunc(r.fk.comments[8], func(c Comment) bool { return strings.Contains(c.Body, want) })
	r.fk.mu.Unlock()
	if !noted {
		t.Fatalf("no comment says what the PR waits for: %+v", r.fk.comments[8])
	}
	b.files = []string{"OTHER.md"}
	again()
	if remoteHead(t, r, c) == head || updates() != 1 {
		t.Fatalf("no round, or another update: %d %+v", updates(), r.bead(t, 8))
	}
}

func TestMergeWaitConflictRoundWaitsForAnOverlappingPR(t *testing.T) {
	r, b, c := overlapRig(t)
	bead := r.bead(t, 8)
	bead.Stage, bead.Escalated, bead.LastError = StNeedsHuman, true, ownerMerges
	bead.ReviewSHA, bead.Verdict = c.Head.SHA, "APPROVE"
	if err := r.a.store.Save(bead); err != nil {
		t.Fatal(err)
	}
	r.fk.issues[8].Labels = append(r.fk.issues[8].Labels, Label{r.a.cfg.Labels.NeedsHuman})
	head := c.Head.SHA
	r.tick(t)
	if remoteHead(t, r, c) != head {
		t.Fatalf("a round started while B is in the queue: %+v", r.bead(t, 8))
	}
	b.files = []string{"OTHER.md"}
	bead = r.bead(t, 8)
	bead.MergeWait = strings.Replace(bead.MergeWait, `"until":`, `"was_until":`, 1)
	if err := r.a.store.Save(bead); err != nil {
		t.Fatal(err)
	}
	r.tick(t)
	if remoteHead(t, r, c) == head {
		t.Fatalf("no round: %+v", r.bead(t, 8))
	}
}
