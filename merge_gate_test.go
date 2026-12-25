package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAutoMergeHappyPathAndNoSpam(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}

	r.tick(t)
	pr := r.fk.onlyPR()
	if pr == nil || pr.Head.Ref != "hive-lite/7" || !strings.Contains(pr.Body, "Closes #7") || pr.Title != "docs: append a line" {
		t.Fatalf("PR: %+v", pr)
	}
	if b := r.bead(t, 7); b.Stage != StPROpen || b.AuthorAgent != "fake" {
		t.Fatalf("bead after worker: %+v", b)
	}
	r.fk.syncHeads(t, r.remote, "pending")
	r.tick(t)
	if b := r.bead(t, 7); b.ReviewSHA != "" {
		t.Fatal("reviewed before CI finished")
	}
	r.fk.syncHeads(t, r.remote, "success")
	r.tick(t)
	if b := r.bead(t, 7); b.Verdict != "APPROVE" {
		t.Fatalf("verdict: %+v", b)
	}
	r.tick(t)
	r.tick(t)
	if !pr.Merged {
		t.Fatalf("not merged; bead %+v", r.bead(t, 7))
	}
	if b := r.bead(t, 7); b.Stage != StMerged {
		t.Fatalf("stage %s", b.Stage)
	}
	want := []string{"POST /pulls", "POST /pulls/101/reviews", "PUT /pulls/101/merge"}
	if strings.Join(r.fk.writes, ",") != strings.Join(want, ",") {
		t.Fatalf("forge writes:\n got %v\nwant %v", r.fk.writes, want)
	}
	if len(r.fk.comments[7]) != 0 {
		t.Fatalf("issue spam: %+v", r.fk.comments[7])
	}
	rows, _ := r.a.store.AuditTail(10)
	if len(rows) != 3 || rows[0].Decision != "ALLOW" {
		t.Fatalf("audit: %+v", rows)
	}
	runs, _ := r.a.store.Runs(10)
	if len(runs) != 2 || runs[0].Role != "reviewer" || runs[1].Role != "worker" {
		t.Fatalf("runs: %+v", runs)
	}
}

func TestPRHoldWaitsForHuman(t *testing.T) {
	r := newRig(t, "pr-hold")
	r.fk.issues[3] = &Issue{Number: 3, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	pr := r.fk.onlyPR()
	if !hasLabel(pr.Labels, "hive/hold") {
		t.Fatal("pr-hold must label the PR")
	}
	r.fk.syncHeads(t, r.remote, "success")
	r.tick(t)
	r.tick(t)
	r.tick(t)
	if pr.Merged {
		t.Fatal("merged while held")
	}
	if r.bead(t, 3).Stage != StMergeReady {
		t.Fatalf("stage %s", r.bead(t, 3).Stage)
	}
	pr.Labels = nil
	r.tick(t)
	if !pr.Merged {
		t.Fatal("not merged after hold release")
	}
}

func TestMergeGateCancelledLegRerunsOncePerHead(t *testing.T) {
	t.Run("rerun-and-merge", func(t *testing.T) {
		r := withDecider(newRig(t, "auto-merge"))
		r.fk.required = []string{"test"}
		r.fk.runs = []WorkflowRun{{ID: 42, Status: "completed", Conclusion: "failure", Event: "pull_request", RunAttempt: 1}}
		r.fk.jobs = map[int64][]map[string]any{42: {
			{"id": 1, "name": "Recipe compliance", "conclusion": "failure"},
			{"id": 2, "name": "Recipe compliance (niri)", "conclusion": "cancelled"},
			{"id": 3, "name": "Recipe compliance (gnome)", "conclusion": "success"},
		}}
		r.fk.mergeRefuse = "Recipe compliance"
		pr := approvedPR(t, r)
		r.fk.syncHeads(t, r.remote, "unlisted-cancelled")
		r.tick(t)
		if n := strings.Count(strings.Join(r.fk.writes, "\n"), "POST /actions/runs/42/rerun-failed-jobs"); n != 1 {
			t.Fatalf("%d re-runs, want 1: %v", n, r.fk.writes)
		}
		if b := r.bead(t, 7); b.Retries != 0 || b.BackoffUntil != 0 || b.Stage != StPROpen {
			t.Fatalf("after merge-gate re-run: %+v", b)
		}
		r.fk.syncHeads(t, r.remote, "unlisted-pending")
		mergesBefore := strings.Count(strings.Join(r.fk.writes, "\n"), fmt.Sprintf("PUT /pulls/%d/merge", pr.Number))
		r.tick(t)
		if m := strings.Count(strings.Join(r.fk.writes, "\n"), fmt.Sprintf("PUT /pulls/%d/merge", pr.Number)); m != mergesBefore {
			t.Fatalf("retried merge while re-run was in progress: %v", r.fk.writes)
		}
		r.fk.mu.Lock()
		r.fk.mergeRefuse = ""
		r.fk.mu.Unlock()
		r.fk.syncHeads(t, r.remote, "success")
		r.tick(t)
		if b := r.bead(t, 7); b.Stage != StMerged {
			t.Fatalf("want merged after green re-run, got %+v", b)
		}
	})

	t.Run("second-cancellation-goes-to-decider", func(t *testing.T) {
		r := withDecider(newRig(t, "auto-merge"))
		r.fk.required = []string{"test"}
		r.fk.runs = []WorkflowRun{{ID: 42, Status: "completed", Conclusion: "failure", Event: "pull_request", RunAttempt: 1}}
		r.fk.jobs = map[int64][]map[string]any{42: {
			{"id": 1, "name": "Recipe compliance", "conclusion": "failure"},
			{"id": 2, "name": "Recipe compliance (niri)", "conclusion": "cancelled"},
			{"id": 3, "name": "Recipe compliance (gnome)", "conclusion": "success"},
		}}
		r.fk.mergeRefuse = "Recipe compliance"
		approvedPR(t, r)
		r.fk.syncHeads(t, r.remote, "unlisted-cancelled")
		r.tick(t)
		r.tick(t)
		if n := strings.Count(strings.Join(r.fk.writes, "\n"), "rerun-failed-jobs"); n != 1 {
			t.Fatalf("%d re-runs, want 1", n)
		}
		r.tick(t)
		if b := r.bead(t, 7); b.Decisions != 1 || b.Retries != 0 {
			t.Fatalf("want decider ruling after second cancellation, got %+v", b)
		}
	})

	t.Run("real-failure-gets-fix-round", func(t *testing.T) {
		r := withDecider(newRig(t, "auto-merge"))
		r.fk.required = []string{"test"}
		r.fk.runs = []WorkflowRun{{ID: 42, Status: "completed", Conclusion: "failure", Event: "pull_request", RunAttempt: 1}}
		r.fk.jobs = map[int64][]map[string]any{42: {
			{"id": 1, "name": "Recipe compliance", "conclusion": "failure"},
			{"id": 2, "name": "Recipe compliance (niri)", "conclusion": "cancelled"},
			{"id": 3, "name": "Recipe compliance (gnome)", "conclusion": "failure"},
		}}
		r.fk.mergeRefuse = "Recipe compliance"
		approvedPR(t, r)
		r.fk.syncHeads(t, r.remote, "unlisted-cancelled")
		r.tick(t)
		if strings.Contains(strings.Join(r.fk.writes, "\n"), "rerun-failed-jobs") {
			t.Fatal("re-ran a merge-gate failure with a real failing leg")
		}
		r.tick(t)
		if b := r.bead(t, 7); b.Retries != 1 || b.Decisions != 0 {
			t.Fatalf("want CI fix round (retries=1, decisions=0), got %+v", b)
		}
	})
}

func TestDeciderMergesApprovedPRWithoutCI(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", `DECISION_JSON={"decision":"MERGE","rationale":"Sound change; the repo has no CI.","evidence":[{"kind":"file","ref":"README.md:1","claim":"the readme the issue is about"}]}`))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "")
	pr := r.fk.onlyPR()
	r.fk.mu.Lock()
	pr.CreatedAt = time.Now().Add(-time.Hour)
	r.fk.mu.Unlock()
	r.tick(t)
	r.tick(t)
	r.tick(t)
	if !pr.Merged || r.bead(t, 7).Stage != StMerged {
		t.Fatalf("not merged: %+v", r.bead(t, 7))
	}
}

func TestDeciderCannotMergeRedCI(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "failure")
	pr := r.fk.onlyPR()
	b := r.bead(t, 7)
	if err := r.a.gov.applyDecision(context.Background(), b, nil, &pr.PRState, &Decision{Decision: "MERGE", Rationale: "x", Agent: "fake"}); err == nil || pr.Merged {
		t.Fatalf("merged on red CI: %v", err)
	}
}

func TestMergeQueueEnqueuesOnce(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.mq = true
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success")
	r.tick(t)
	r.tick(t)
	r.tick(t)
	pr := r.fk.onlyPR()
	if len(r.fk.queued) != 1 || r.fk.queued[0] != "PR_node101@"+pr.Head.SHA {
		t.Fatalf("queued: %v", r.fk.queued)
	}
	if b := r.bead(t, 7); !queued(b, pr.Head.SHA) {
		t.Fatalf("not marked queued: %+v", b)
	}
	r.fk.mu.Lock()
	pr.Merged, pr.State = true, "closed"
	r.fk.mu.Unlock()
	r.tick(t)
	if b := r.bead(t, 7); b.Stage != StMerged {
		t.Fatalf("stage %s", b.Stage)
	}
}

func TestNoFixRoundWhileInMergeQueue(t *testing.T) {
	enqueue := func(t *testing.T, r *rig) {
		r.tick(t)
		if len(r.fk.queued) != 1 {
			t.Fatalf("not enqueued: %v", r.fk.queued)
		}
	}
	change := func(t *testing.T, r *rig, f func(b *Bead)) {
		b := r.bead(t, 7)
		f(b)
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
	}
	oldMark := func(b *Bead) {
		b.LastError = fmt.Sprintf("in merge queue @%s since %d", b.HeadSHA, time.Now().Add(-time.Hour).Unix())
	}
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, r *rig, pr *fakePR)
	}{
		{"a non-required check fails", func(t *testing.T, r *rig, pr *fakePR) {
			enqueue(t, r)
			r.fk.checks[pr.Head.SHA] = "matrix"
		}},
		{"a required check fails after the mark expired", func(t *testing.T, r *rig, pr *fakePR) {
			enqueue(t, r)
			change(t, r, oldMark)
			r.fk.checks[pr.Head.SHA] = "matrix-lint-red"
		}},
		{"a person enqueued it", func(t *testing.T, r *rig, pr *fakePR) {
			r.fk.inQueue[pr.Number] = true
			r.fk.checks[pr.Head.SHA] = "matrix"
		}},
		{"a person enqueued it over requested changes", func(t *testing.T, r *rig, pr *fakePR) {
			r.fk.inQueue[pr.Number] = true
			change(t, r, func(b *Bead) { b.Stage, b.Verdict = StPROpen, "REQUEST_CHANGES" })
		}},
		{"a person enqueued it over a ruling", func(t *testing.T, r *rig, pr *fakePR) {
			r.fk.inQueue[pr.Number] = true
			change(t, r, func(b *Bead) { b.Stage, b.Direction, b.DirectionPending = StPROpen, "Say it better.", true })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			r.fk.mq = true
			r.fk.required = []string{"Lint"}
			r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
			r.tick(t)
			r.fk.syncHeads(t, r.remote, "matrix-green")
			r.tick(t)
			pr := r.fk.onlyPR()
			head := pr.Head.SHA
			tip := func() string { return strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)) }
			tc.setup(t, r, pr)
			for i := 0; i < 4; i++ {
				r.tick(t)
				r.clearBackoff(t)
			}
			if tip() != head {
				t.Fatal("a fix round pushed to the queued branch")
			}
			if b := r.bead(t, 7); b.Stage != StMergeReady || b.Retries != 0 || b.ConflictRounds != 0 || b.Decisions != 0 || !queued(b, head) {
				t.Fatalf("bead does not wait on the queue: %+v", b)
			}
			r.fk.inQueue[pr.Number] = false
			for i := 0; i < 4 && tip() == head; i++ {
				r.tick(t)
			}
			if tip() == head {
				t.Fatalf("no fix round after GitHub dropped the PR: %+v", r.bead(t, 7))
			}
		})
	}
}

func TestMergeQueueAnswers(t *testing.T) {
	r := newRig(t, "auto-merge")
	pr := approvedPR(t, r)
	b, ctx := r.bead(t, 7), context.Background()
	head := &pr.PRState
	b.Stage, b.LastError = StPROpen, ""
	if r.a.gov.inMergeQueue(ctx, b, head) || b.LastError != "" {
		t.Fatalf("a PR outside the queue: %+v", b)
	}
	pr.Merged, pr.State = true, "closed"
	if !r.a.gov.inMergeQueue(ctx, b, head) || b.Stage == StMerged {
		t.Fatalf("a merged PR: %+v", b)
	}
	r.fk.queueErr = true
	b.LastError = ""
	if r.a.gov.inMergeQueue(ctx, b, head) {
		t.Fatal("no answer and no mark must not hold the PR")
	}
	b.LastError = queuedMark(pr.Head.SHA)
	if !r.a.gov.inMergeQueue(ctx, b, head) {
		t.Fatal("no answer: a fresh mark must hold the PR")
	}
}

func TestPushRefusedByMergeQueueCostsNoTry(t *testing.T) {
	for _, why := range []string{"ci", "conflict"} {
		t.Run(why, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			r.fk.mq = true
			pr := approvedPR(t, r)
			head := pr.Head.SHA
			if why == "ci" {
				r.fk.checks[head] = "failure"
			} else {
				r.pushToMain(t, "README.md", "a line someone else landed")
				b := r.bead(t, 7)
				b.Stage, b.LastError = StPROpen, conflictMark(head)
				if err := r.a.store.Save(b); err != nil {
					t.Fatal(err)
				}
			}
			tries := filepath.Join(t.TempDir(), "tries")
			hook := "#!/bin/sh\necho x >> " + tries + "\n" +
				"echo 'error: GH006: Protected branch update failed for refs/heads/" + pr.Head.Ref + ".' >&2\n" +
				"echo '- A pull request for this branch has been added to a merge queue. Branches that are queued for merging cannot be updated. To modify this branch, dequeue the associated pull request.' >&2\nexit 1\n"
			if err := os.WriteFile(filepath.Join(r.remote, "hooks", "pre-receive"), []byte(hook), 0o755); err != nil {
				t.Fatal(err)
			}
			r.tick(t)
			if n, _ := os.ReadFile(tries); string(n) != "x\n" {
				t.Fatalf("want one push, got %q: %+v", n, r.bead(t, 7))
			}
			r.fk.inQueue[pr.Number] = true
			for i := 0; i < 3; i++ {
				if b := r.bead(t, 7); b.Stage != StMergeReady || b.Retries != 0 || b.ConflictRounds != 0 || !queued(b, head) {
					t.Fatalf("the refused push is not a wait on the queue: %+v", b)
				}
				r.clearBackoff(t)
				r.tick(t)
			}
			if n, _ := os.ReadFile(tries); string(n) != "x\n" {
				t.Fatalf("pushed again to the queued branch: %q", n)
			}
		})
	}
}

func TestDeciderMergeClearsPendingDirection(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", `DECISION_JSON={"decision":"MERGE","keep_issue_open":true,"rationale":"Sound; part of the issue.","evidence":[{"kind":"file","ref":"README.md:1","claim":"the readme the issue is about"}]}`))
	pr := approvedPR(t, r)
	r.fk.mq = true
	b := r.bead(t, 7)
	b.Stage, b.DecideWhy, b.Decisions, b.Retries = StNeedsHuman, "3 rounds did not converge", 2, 3
	b.Direction, b.DirectionPending = "Edit the PR body.", true
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.tick(t)
	r.tick(t)
	r.tick(t)
	b = r.bead(t, 7)
	if b.Escalated || hasLabel(r.fk.issues[7].Labels, "hive/needs-human") || b.DirectionPending {
		t.Fatalf("escalated after a MERGE ruling: %+v\n%s", b, comments(r, 7))
	}
	if len(r.fk.queued) != 1 {
		t.Fatalf("queued: %v", r.fk.queued)
	}
	r.fk.mu.Lock()
	body := r.fk.prs[pr.Number].Body
	r.fk.mu.Unlock()
	if !strings.Contains(body, "Refs #7") || closingRE(7).MatchString(body) {
		t.Fatalf("keep_issue_open: body still closes the issue:\n%s", body)
	}
}

func TestKeepIssueOpenRegexp(t *testing.T) {
	re := closingRE(12)
	for in, want := range map[string]bool{"Closes #12": true, "fixes: #12": true, "Resolved #12": true, "Closes #123": false, "Refs #12": false} {
		if re.MatchString(in) != want {
			t.Errorf("%q: want %v", in, want)
		}
	}
}

func TestMergedAndClosedIssueIsDone(t *testing.T) {
	r := newRig(t, "auto-merge")
	defer func(g time.Duration) { nextPartGrace = g }(nextPartGrace)
	nextPartGrace = 0
	approvedPR(t, r)
	for i := 0; i < 4 && r.bead(t, 7).Stage != StMerged; i++ {
		r.tick(t)
	}
	r.fk.mu.Lock()
	delete(r.fk.issues, 7)
	r.fk.mu.Unlock()
	for i := 0; i < 3; i++ {
		r.tick(t)
		r.clearBackoff(t)
	}
	if b := r.bead(t, 7); b.Stage != StMerged {
		t.Fatalf("a closed issue started again: %+v", b)
	}
}

func TestDeciderMergeRetriesWhenBaseMoved(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", `DECISION_JSON={"decision":"MERGE","rationale":"Sound.","evidence":[{"kind":"file","ref":"README.md","claim":"x"}]}`))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success")
	r.fk.baseMoved = 2
	b := r.bead(t, 7)
	b.Stage, b.DecideWhy = StNeedsHuman, "test: rule on it"
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 8 && r.bead(t, 7).Stage != StMerged; i++ {
		r.tick(t)
		r.clearBackoff(t)
	}
	if b := r.bead(t, 7); b.Stage != StMerged || b.Decisions != 1 {
		t.Fatalf("want merged after one ruling, got stage %s decisions %d (%s)", b.Stage, b.Decisions, b.LastError)
	}
}

func TestDeciderMergeRetriesWhenHeadMoved(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", `DECISION_JSON={"decision":"MERGE","rationale":"Sound.","evidence":[{"kind":"file","ref":"README.md","claim":"x"}]}`))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success")
	r.fk.headMoved = 1
	b := r.bead(t, 7)
	b.Stage, b.DecideWhy = StNeedsHuman, "test: rule on it"
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.tick(t)
	if b := r.bead(t, 7); b.Decisions != 1 || b.Escalated {
		t.Fatalf("a moved head used up a ruling: decisions %d escalated %v (%s)", b.Decisions, b.Escalated, b.LastError)
	}
}

func TestMergeGateWaitsForEveryHeadCheck(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  *CheckRun
	}{
		{name: "missing"},
		{name: "queued", run: &CheckRun{Name: "optional", Status: "queued"}},
		{name: "in progress", run: &CheckRun{Name: "optional", Status: "in_progress"}},
		{name: "failed", run: &CheckRun{Name: "optional", Status: "completed", Conclusion: "failure"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			pr := approvedPR(t, r)
			r.fk.required = []string{"test"}
			r.a.forge.req = nil
			r.fk.checkRuns = map[string][]CheckRun{}
			if tc.run == nil {
				delete(r.fk.checks, pr.Head.SHA)
			} else {
				r.fk.checkRuns[pr.Head.SHA] = []CheckRun{
					{Name: "test", Status: "completed", Conclusion: "success"},
					*tc.run,
				}
			}
			b := r.bead(t, 7)
			b.Stage, b.HeadSHA, b.ReviewSHA, b.Verdict = StMergeReady, pr.Head.SHA, pr.Head.SHA, "APPROVE"
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}

			r.a.gov.mergeGate(context.Background())
			if pr.Merged {
				t.Fatalf("merged with %s check on the head", tc.name)
			}
		})
	}
}

func TestMergeGateAdvisoryChecks(t *testing.T) {
	done := func(name, conclusion string) CheckRun {
		return CheckRun{Name: name, Status: "completed", Conclusion: conclusion}
	}
	for _, tc := range []struct {
		name   string
		listed bool
		head   []CheckRun
		base   []CheckRun
		want   bool
	}{
		{name: "listed, advisory failed", listed: true, head: []CheckRun{done("test", "success"), done("lane", "failure")}, want: true},
		{name: "listed, advisory running", listed: true, head: []CheckRun{done("test", "success"), {Name: "lane", Status: "in_progress"}}, want: true},
		{name: "listed, required failed", listed: true, head: []CheckRun{done("test", "failure"), done("lane", "success")}},
		{name: "listed, required running", listed: true, head: []CheckRun{{Name: "test", Status: "in_progress"}, done("lane", "success")}},
		{name: "listed, required missing", listed: true, head: []CheckRun{done("lane", "success")}},
		{name: "not listed, red on base too", head: []CheckRun{done("test", "success"), done("lane", "failure")}, base: []CheckRun{done("lane", "failure")}, want: true},
		{name: "not listed, one of two red on base", head: []CheckRun{done("test", "success"), done("lane", "failure"), done("own", "failure")}, base: []CheckRun{done("lane", "failure")}},
		{name: "not listed, required red on base too", head: []CheckRun{done("test", "failure")}, base: []CheckRun{done("test", "failure")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			pr := approvedPR(t, r)
			if tc.listed {
				r.a.cfg.Governor.RequiredChecksOnly = []string{"O/R"}
			}
			r.fk.required = []string{"test"}
			r.a.forge.req = nil
			r.fk.checkRuns = map[string][]CheckRun{pr.Head.SHA: tc.head, "main": tc.base}
			b := r.bead(t, 7)
			b.Stage, b.HeadSHA, b.ReviewSHA, b.Verdict = StMergeReady, pr.Head.SHA, pr.Head.SHA, "APPROVE"
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
			r.a.gov.mergeGate(context.Background())
			if pr.Merged != tc.want {
				t.Fatalf("merged = %v, want %v (%s)", pr.Merged, tc.want, r.bead(t, 7).LastError)
			}
		})
	}
}

func TestMergeGateRequiresE2EProofForLabelledPRs(t *testing.T) {
	for _, label := range []string{"needs-e2e", "e2e-proof-required"} {
		for _, tc := range []struct {
			name string
			run  *CheckRun
			want bool
		}{
			{name: "missing"},
			{name: "pending", run: &CheckRun{Name: "e2e-proof-gate", Status: "in_progress"}},
			{name: "failed", run: &CheckRun{Name: "e2e-proof-gate", Status: "completed", Conclusion: "failure"}},
			{name: "passed", run: &CheckRun{Name: "e2e-proof-gate", Status: "completed", Conclusion: "success"}, want: true},
		} {
			t.Run(label+"/"+tc.name, func(t *testing.T) {
				r := newRig(t, "auto-merge")
				pr := approvedPR(t, r)
				pr.Labels = append(pr.Labels, Label{Name: label})
				r.fk.checkRuns = map[string][]CheckRun{}
				r.fk.checkRuns[pr.Head.SHA] = []CheckRun{{Name: "test", Status: "completed", Conclusion: "success"}}
				if tc.run != nil {
					r.fk.checkRuns[pr.Head.SHA] = append(r.fk.checkRuns[pr.Head.SHA], *tc.run)
				}
				b := r.bead(t, 7)
				b.Stage, b.HeadSHA, b.ReviewSHA, b.Verdict = StMergeReady, pr.Head.SHA, pr.Head.SHA, "APPROVE"
				if err := r.a.store.Save(b); err != nil {
					t.Fatal(err)
				}

				r.a.gov.mergeGate(context.Background())
				if pr.Merged != tc.want {
					t.Fatalf("merged = %v, want %v", pr.Merged, tc.want)
				}
			})
		}
	}
}

func TestPauseMergeHoldsUntilResume(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	if err := r.a.store.Pause("merge", "test"); err != nil {
		t.Fatal(err)
	}
	st, err := openStore(filepath.Join(r.a.cfg.DataDir, "hive.db"))
	if err != nil {
		t.Fatal(err)
	}
	if !st.Paused("merge") || st.Paused("close") {
		t.Fatal("the pause did not survive a reopen, or spread to closes")
	}
	st.Close()
	r.tick(t)
	pr := r.fk.onlyPR()
	r.fk.syncHeads(t, r.remote, "success")
	for i := 0; i < 4; i++ {
		r.tick(t)
	}
	if pr.Merged {
		t.Fatal("merged while merges are paused")
	}
	if err := r.a.store.Resume("merge"); err != nil {
		t.Fatal(err)
	}
	r.tick(t)
	r.tick(t)
	if !pr.Merged {
		t.Fatalf("not merged after resume: %+v", r.bead(t, 7))
	}
}

func TestPauseCloseTurnsRulingIntoProposal(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1",
		`DECISION_JSON={"decision":"CLOSE_ISSUE","close_reason":"completed","rationale":"Already on main.","evidence":[{"kind":"file","ref":"README.md:1","claim":"the readme the issue is about"}]}`))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Old", Body: "done already", Labels: []Label{{"hive/actionable"}}}
	r.a.store.Pause("all", "test")
	r.tick(t)
	r.clearBackoff(t)
	r.tick(t)
	if _, closed := r.fk.closed[7]; closed {
		t.Fatal("closed while closes are paused")
	}
	if b := r.bead(t, 7); b.Stage != StNeedsHuman || !strings.Contains(comments(r, 7), "Closes are paused, so a person decides") {
		t.Fatalf("stage %s, comments %q", b.Stage, comments(r, 7))
	}
}

func TestRefusedMergeWaitsBeforeRetrying(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.ruleset = `Required status check \"Recipe compliance\" is failing.`
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success")
	r.tick(t)
	r.tick(t)
	for i := 0; i < 4; i++ {
		r.tick(t)
	}
	r.fk.mu.Lock()
	n := r.fk.merges
	r.fk.mu.Unlock()
	if n != 1 {
		t.Fatalf("%d merge attempts within the retry wait, want 1", n)
	}
	if b := r.bead(t, 7); !strings.HasPrefix(b.LastError, "merge: ") || b.BackoffUntil <= time.Now().Unix() {
		t.Fatalf("refusal not recorded with a wait: %+v", b)
	}
}

// A newer neutral run of the same name hides the failed one from hive-lite, but
// not from GitHub, whose merge queue refuses the PR.
func TestCheckThatTheMergeQueueRefusesIsFixed(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.mq = true
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success")
	head := r.fk.onlyPR().Head.SHA
	r.fk.mu.Lock()
	r.fk.checkRuns = map[string][]CheckRun{head: {
		{ID: 1, Name: "Ratchet", Status: "completed", Conclusion: "failure"},
		{ID: 2, Name: "Ratchet", Status: "completed", Conclusion: "neutral"},
	}}
	r.fk.enqueueRefuse = `Pull request has failing required statuses and Pull request Required status check "Ratchet" is failing.`
	r.fk.mu.Unlock()
	for i := 0; i < 6 && roleRuns(t, r, "worker") < 2; i++ {
		r.tick(t)
	}
	if n := roleRuns(t, r, "worker"); n != 2 || r.fk.merges != 1 {
		t.Fatalf("%d worker runs and %d refusals, want a fix round after the first refusal: %+v", n, r.fk.merges, r.bead(t, 7))
	}
}

func TestDeciderMergePendingKeepsBaseMergedRounds(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "pending")
	pr := r.fk.onlyPR()
	b := r.bead(t, 7)
	b.LastError, b.Retries = errBaseMerged+" (3 rounds at abc)", r.a.cfg.Governor.MaxRetries
	if err := r.a.gov.applyDecision(context.Background(), b, nil, &pr.PRState, &Decision{Decision: "MERGE", Rationale: "x", Agent: "fake"}); err != nil {
		t.Fatal(err)
	}
	if b.Retries != r.a.cfg.Governor.MaxRetries || !strings.HasPrefix(b.LastError, errBaseMerged) {
		t.Fatalf("round budget reset: %+v", b)
	}
}

func TestMergedOpenIssueGoesToDeciderFirst(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", "WORKER_PARTIAL=1"))
	defer func(g time.Duration) { nextPartGrace = g }(nextPartGrace)
	nextPartGrace = 0
	approvedPR(t, r)
	for i := 0; i < 4 && r.bead(t, 7).Stage != StMerged; i++ {
		r.tick(t)
	}
	if b := r.bead(t, 7); b.Stage != StMerged {
		t.Fatalf("not merged: %+v", b)
	}
	for i := 0; i < 2; i++ {
		r.tick(t)
		r.clearBackoff(t)
	}
	b := r.bead(t, 7)
	if strings.HasPrefix(b.LastError, nextPartMark) || b.PR != 0 && b.Stage == StActionable && b.Decisions == 0 {
		t.Fatalf("a worker was dispatched before the decider ruled: %+v", b)
	}
	if b.Decisions == 0 && b.DecideWhy == "" && !strings.Contains(b.LastError, "merged and the issue is still open") {
		t.Fatalf("the decider was not asked: %+v", b)
	}
}

func TestMergedOpenIssueNeverBlindlyDispatchesWorker(t *testing.T) {
	for _, name := range []string{"after-direct", "budget-exhausted"} {
		t.Run(name, func(t *testing.T) {
			r := withDecider(newRig(t, "auto-merge", "WORKER_PARTIAL=1"))
			defer func(g time.Duration) { nextPartGrace = g }(nextPartGrace)
			nextPartGrace = 0
			approvedPR(t, r)
			for i := 0; i < 4 && r.bead(t, 7).Stage != StMerged; i++ {
				r.tick(t)
			}
			b := r.bead(t, 7)
			if b.Stage != StMerged {
				t.Fatalf("not merged: %+v", b)
			}
			if name == "after-direct" {
				b.Direction = "do the rest"
			} else {
				b.Decisions = r.a.cfg.Governor.MaxDecisions
				b.MergedOpenRounds = maxMergedOpenRounds
			}
			r.a.store.Save(b)
			for i := 0; i < 2; i++ {
				r.tick(t)
				r.clearBackoff(t)
			}
			b = r.bead(t, 7)
			if strings.HasPrefix(b.LastError, nextPartMark) {
				t.Fatalf("a worker was dispatched blindly: %+v", b)
			}
			if name == "budget-exhausted" && (b.Stage != StNeedsHuman || !b.Escalated || b.Decisions != r.a.cfg.Governor.MaxDecisions) {
				t.Fatalf("not escalated with the budget kept: %+v", b)
			}
			if name == "after-direct" && (b.PR != 0 || b.Stage == StPROpen || (b.Decisions == 0 && b.DecideWhy == "")) {
				t.Fatalf("a worker opened a PR or the decider was not asked: %+v", b)
			}
		})
	}
}

func TestRejectedNoteMergeRefused(t *testing.T) {
	n := rejectedNote("decider: MERGE refused: workflow safety check: .github/workflows/upstream-sync.yml grants new write permission: actions")
	if !strings.Contains(n, "MERGE that hive-lite refused") || !strings.Contains(n, "grants new write permission: actions") {
		t.Fatalf("note = %q", n)
	}
}

func TestMergedOpenGetsFreshRulingBudget(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", "WORKER_PARTIAL=1"))
	defer func(g time.Duration) { nextPartGrace = g }(nextPartGrace)
	nextPartGrace = 0
	approvedPR(t, r)
	for i := 0; i < 4 && r.bead(t, 7).Stage != StMerged; i++ {
		r.tick(t)
	}
	b := r.bead(t, 7)
	if b.Stage != StMerged {
		t.Fatalf("not merged: %+v", b)
	}
	b.Decisions = r.a.cfg.Governor.MaxDecisions
	r.a.store.Save(b)
	for i := 0; i < 2; i++ {
		r.tick(t)
		r.clearBackoff(t)
	}
	b = r.bead(t, 7)
	if b.Escalated || b.Stage == StNeedsHuman || strings.Contains(b.LastError, "rulings by the decider") {
		t.Fatalf("escalated without asking the decider: %+v", b)
	}
	if b.MergedOpenRounds != 1 {
		t.Fatalf("budget not granted once: %+v", b)
	}
}

func TestMergedOpenFreshBudgetIsBounded(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", "WORKER_PARTIAL=1"))
	defer func(g time.Duration) { nextPartGrace = g }(nextPartGrace)
	nextPartGrace = 0
	approvedPR(t, r)
	for i := 0; i < 4 && r.bead(t, 7).Stage != StMerged; i++ {
		r.tick(t)
	}
	b := r.bead(t, 7)
	if b.Stage != StMerged {
		t.Fatalf("not merged: %+v", b)
	}
	b.Decisions = r.a.cfg.Governor.MaxDecisions
	b.MergedOpenRounds = maxMergedOpenRounds
	b.RunsUsed, b.RunsTotal = maxRuns, 4
	r.a.store.Save(b)
	for i := 0; i < 2; i++ {
		r.tick(t)
		r.clearBackoff(t)
	}
	b = r.bead(t, 7)
	if b.Stage != StNeedsHuman || !b.Escalated || b.MergedOpenRounds != maxMergedOpenRounds ||
		b.RunsUsed != 0 || b.RunsTotal != 4 {
		t.Fatalf("loop not bounded: %+v", b)
	}
}

func TestRetrySignalResetsMergedOpenRounds(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	b := r.bead(t, 7)
	b.Stage, b.Escalated, b.MergedOpenRounds = StNeedsHuman, true, maxMergedOpenRounds
	b.Decisions = r.a.cfg.Governor.MaxDecisions
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.tick(t)
	if b = r.bead(t, 7); b.Escalated || b.MergedOpenRounds != 0 {
		t.Fatalf("the retry signal left the phase count: %+v", b)
	}
}

func TestRefusedCheckRunsBelieveGitHubOverNewerTwins(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.checkRuns = map[string][]CheckRun{
		"a": {
			{ID: 1, Name: "Unit Tests (no display)", Status: "completed", Conclusion: "failure"},
			{ID: 2, Name: "Unit Tests (no display)", Status: "completed", Conclusion: "skipped"},
		},
		"b": {
			{ID: 1, Name: "e2e-proof-gate", Status: "completed", Conclusion: "cancelled"},
			{ID: 2, Name: "e2e-proof-gate", Status: "completed", Conclusion: "success"},
		},
		"c": {
			{ID: 1, Name: "test", Status: "completed", Conclusion: "cancelled"},
			{ID: 2, Name: "test", Status: "completed", Conclusion: "failure"},
		},
	}
	ctx := context.Background()
	for sha, want := range map[string]string{"a": "failure", "b": "cancelled", "c": "failure"} {
		failed, pending, err := r.a.gov.refusedCheckRuns(ctx, "o/r", sha, []string{"Unit Tests (no display)", "e2e-proof-gate", "test"})
		if err != nil || pending || len(failed) != 1 || failed[0].Conclusion != want {
			t.Errorf("%s: failed %+v pending %v err %v, want one %s", sha, failed, pending, err, want)
		}
	}
}

// A MERGE ruling does not lift the hold label: pr-hold PRs, and any PR a
// person holds, wait for the label to be removed.
func TestDeciderMergeWaitsForTheHoldLabel(t *testing.T) {
	r := withDecider(newRig(t, "pr-hold"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "widgets break", Labels: []Label{{r.a.cfg.Labels.Actionable}}, UpdatedAt: "t1"}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success")
	b := r.bead(t, 7)
	pr := r.fk.prs[b.PR]
	if pr == nil || !hasHold(r.a.cfg, pr.Labels) {
		t.Fatalf("want a held PR: %+v", pr)
	}
	if err := r.a.gov.applyDecision(t.Context(), b, r.fk.issues[7], &pr.PRState, &Decision{Decision: "MERGE", Rationale: "Sound.", Agent: "fake"}); err != nil {
		t.Fatal(err)
	}
	if pr.Merged || b.Stage != StMergeReady || b.LastError != heldReason {
		t.Fatalf("merged=%v stage=%s err=%q", pr.Merged, b.Stage, b.LastError)
	}
}
