package main

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestAPRTheMergeQueueRejectsTwiceIsParkedWithTheReason(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.mq = true
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success")
	r.tick(t)
	r.tick(t)
	pr := r.fk.onlyPR()
	commit := strings.Repeat("c", 40)
	failed := []CheckRun{{ID: 5, Name: "queue-tests", Status: "completed", Conclusion: "failure"}}
	ahead := strings.Repeat("a", 40) // the group just ahead fails too: not this PR's doing
	r.fk.checkRuns = map[string][]CheckRun{commit: failed, ahead: failed}
	r.fk.parents = map[string]string{commit: ahead}
	push := map[string]any{"__typename": "PullRequestCommit"}
	reject := func() {
		t.Helper()
		r.fk.inQueue[pr.Number] = false
		r.fk.queueEvents = append(r.fk.queueEvents, map[string]any{"__typename": "RemovedFromMergeQueueEvent", "reason": "failed_checks",
			"createdAt": time.Now().Add(time.Second).UTC().Format(time.RFC3339), "beforeCommit": map[string]any{"oid": commit}})
	}
	// A rejection of an older head does not count.
	reject()
	r.fk.queueEvents = append(r.fk.queueEvents, push)
	if len(r.fk.queued) != 1 {
		t.Fatalf("not enqueued: %v", r.fk.queued)
	}
	r.tick(t)
	if b := r.bead(t, 7); b.Stage != StMergeReady || len(r.fk.queued) != 1 {
		t.Fatalf("acted on a rejection of an older head: %+v, queued %v", b, r.fk.queued)
	}
	reject()
	r.tick(t)
	if b := r.bead(t, 7); b.Stage != StMergeReady || len(r.fk.queued) != 2 {
		t.Fatalf("want the PR queued again at once: %+v, queued %v", b, r.fk.queued)
	}
	r.tick(t)
	time.Sleep(1100 * time.Millisecond)
	reject()
	r.tick(t)
	b := r.bead(t, 7)
	if !strings.HasPrefix(b.LastError, queueFailedWhy+" 2 times") || !strings.Contains(b.LastError, "queue-tests failed") || len(r.fk.queued) != 2 {
		t.Fatalf("want it parked with the failed check: %+v, queued %v", b, r.fk.queued)
	}
	if m := queueFailedCommitRE.FindStringSubmatch(b.LastError); m == nil || m[1] != commit {
		t.Fatalf("the merge commit cannot be read back from %q", b.LastError)
	}
}

func queueRun(conclusion string) []CheckRun {
	c := CheckRun{ID: 5, Name: "queue-tests", Status: "completed", Conclusion: conclusion}
	if conclusion == "" {
		c.Status = "in_progress"
	}
	return []CheckRun{c}
}

func inApp(runs []CheckRun, slug string) []CheckRun {
	runs[0].ID, runs[0].App = 6, &struct {
		ID   int64  `json:"id"`
		Slug string `json:"slug"`
	}{Slug: slug}
	return runs
}

// queuedRig is a rig with one approved PR per issue, all in the merge queue.
func queuedRig(t *testing.T, issues ...int) (*rig, map[int]*fakePR) {
	t.Helper()
	r := newRig(t, "auto-merge")
	r.fk.mq = true
	for _, n := range issues {
		r.fk.issues[n] = &Issue{Number: n, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	}
	for i := 0; i < 20 && len(r.fk.queued) < len(issues); i++ {
		r.tick(t)
		r.fk.syncHeads(t, r.remote, "success")
	}
	if len(r.fk.queued) != len(issues) {
		t.Fatalf("not all enqueued: %v", r.fk.queued)
	}
	prs := map[int]*fakePR{}
	for _, n := range issues {
		for _, pr := range r.fk.prs {
			if pr.Head.Ref == branchFor(n) {
				prs[n] = pr
			}
		}
	}
	r.fk.behind = 1
	r.fk.queueEventsBy = map[int][]map[string]any{}
	r.fk.parents = map[string]string{}
	r.fk.messages, r.fk.prCommits = map[string]string{}, map[int][]string{}
	r.fk.onBase = map[string]bool{}
	r.fk.checkRuns = map[string][]CheckRun{}
	return r, prs
}

func (r *rig) rejectFromQueue(pr *fakePR, group, parent string) {
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	r.fk.inQueue[pr.Number] = false
	r.fk.parents[group] = parent
	r.fk.queueEventsBy[pr.Number] = append(r.fk.queueEventsBy[pr.Number], map[string]any{"__typename": "RemovedFromMergeQueueEvent", "reason": "failed_checks",
		"createdAt": time.Now().Add(time.Second).UTC().Format(time.RFC3339), "beforeCommit": map[string]any{"oid": group}})
}

func TestTheFirstQueueRejectionLooksAtTheCommitAhead(t *testing.T) {
	group, parent := strings.Repeat("c", 40), strings.Repeat("a", 40)
	other := func(conclusion string) []CheckRun {
		c := queueRun(conclusion)
		c[0].ID, c[0].Name = 6, "other"
		return c
	}
	for name, c := range map[string]struct {
		group, parent   []CheckRun
		onBase, expired bool
		update, again   bool
	}{
		"failed ahead too":                  {parent: queueRun("failure"), again: true},
		"timed out ahead too":               {parent: queueRun("timed_out"), again: true},
		"passed ahead":                      {parent: queueRun("success"), update: true},
		"base without that check":           {onBase: true, update: true},
		"base that failed it too":           {parent: queueRun("failure"), onBase: true, again: true},
		"running ahead":                     {parent: queueRun("")},
		"missing ahead":                     {},
		"running ahead for too long":        {parent: queueRun(""), expired: true, update: true},
		"missing ahead for too long":        {expired: true, update: true},
		"running on base":                   {parent: queueRun(""), onBase: true},
		"running on base for too long":      {parent: queueRun(""), onBase: true, expired: true, update: true},
		"cancelled leg beside the failure":  {group: append(queueRun("failure"), other("cancelled")...), parent: append(queueRun("failure"), other("success")...), again: true},
		"stale leg beside the failure":      {group: append(queueRun("failure"), other("stale")...), parent: append(queueRun("failure"), other("success")...), again: true},
		"group that was only cancelled":     {group: queueRun("cancelled"), parent: queueRun("success"), again: true},
		"cancelled ahead":                   {parent: queueRun("cancelled"), again: true},
		"cancelled on base":                 {parent: queueRun("cancelled"), onBase: true, update: true},
		"one app passed, one still running": {parent: append(queueRun("success"), inApp(queueRun(""), "y")...)},
	} {
		t.Run(name, func(t *testing.T) {
			if c.expired {
				expireQueueCauseWait(t)
			}
			r, prs := queuedRig(t, 7)
			r.fk.checkRuns[group] = queueRun("failure")
			if c.group != nil {
				r.fk.checkRuns[group] = c.group
			}
			if c.parent != nil {
				r.fk.checkRuns[parent] = c.parent
			}
			r.fk.onBase[parent] = c.onBase
			r.rejectFromQueue(prs[7], group, parent)
			r.ticks(t, 3)
			wantQueued, wantUpdates := 1, 0
			if c.again {
				wantQueued = 2
			}
			if c.update {
				wantUpdates = 1
			}
			if len(r.fk.queued) != wantQueued || len(r.fk.branchUpdates) != wantUpdates {
				t.Fatalf("queued %v, updates %v; want %d and %d: %+v", r.fk.queued, r.fk.branchUpdates, wantQueued, wantUpdates, r.bead(t, 7))
			}
		})
	}
}

func expireQueueCauseWait(t *testing.T) {
	old := queueCauseWait
	queueCauseWait = -time.Hour
	t.Cleanup(func() { queueCauseWait = old })
}

func (r *rig) ticks(t *testing.T, n int) {
	t.Helper()
	for range n {
		r.tick(t)
		r.clearBackoff(t)
	}
}

// likelyCulprit is a queued PR that the merge queue has just rejected although
// the check passed on the commit ahead.
func likelyCulprit(t *testing.T) (*rig, *fakePR) {
	t.Helper()
	group, parent := strings.Repeat("c", 40), strings.Repeat("a", 40)
	r, prs := queuedRig(t, 7)
	r.fk.checkRuns[group], r.fk.checkRuns[parent] = queueRun("failure"), queueRun("success")
	r.rejectFromQueue(prs[7], group, parent)
	return r, prs[7]
}

func TestAFailedRequestDoesNotQueueTheLikelyCulprit(t *testing.T) {
	for name, c := range map[string]struct{ fail, heal func(*fakeGH) }{
		"update-branch 502": {func(f *fakeGH) { f.updateFail = &HTTPError{Status: 502, Body: "bad gateway"} }, func(f *fakeGH) { f.updateFail = nil }},
		"update-branch 500": {func(f *fakeGH) { f.updateFail = &HTTPError{Status: 500, Body: "server error"} }, func(f *fakeGH) { f.updateFail = nil }},
		"moved head": {func(f *fakeGH) {
			f.updateFail = &HTTPError{Status: 422, Body: "expected head sha didn't match current head ref."}
		}, func(f *fakeGH) { f.updateFail = nil }},
		"compare":  {func(f *fakeGH) { f.compareFail = true }, func(f *fakeGH) { f.compareFail = false }},
		"timeline": {func(f *fakeGH) { f.queueEventsErr = true }, func(f *fakeGH) { f.queueEventsErr = false }},
	} {
		for _, mark := range []string{"fresh", "expired"} {
			t.Run(name+", "+mark+" mark", func(t *testing.T) {
				r, pr := likelyCulprit(t)
				if mark == "expired" {
					b := r.bead(t, 7)
					b.LastError = fmt.Sprintf("%s%s since %d", queuedPrefix, pr.Head.SHA, time.Now().Add(-time.Hour).Unix())
					if err := r.a.store.Save(b); err != nil {
						t.Fatal(err)
					}
				}
				c.fail(r.fk)
				r.ticks(t, 3)
				if len(r.fk.queued) != 1 || len(r.fk.branchUpdates) != 0 {
					t.Fatalf("want it held: queued %v, updates %v: %+v", r.fk.queued, r.fk.branchUpdates, r.bead(t, 7))
				}
				c.heal(r.fk)
				r.ticks(t, 2)
				if len(r.fk.queued) != 1 || len(r.fk.branchUpdates) != 1 {
					t.Fatalf("want the update tried again: queued %v, updates %v: %+v", r.fk.queued, r.fk.branchUpdates, r.bead(t, 7))
				}
			})
		}
	}
}

func TestALikelyCulpritThatCannotBeUpdatedIsParked(t *testing.T) {
	for name, c := range map[string]struct {
		setup func(*fakeGH, *fakePR)
		want  string
	}{
		"fork": {func(_ *fakeGH, pr *fakePR) {
			pr.Head.Repo = &struct {
				FullName string `json:"full_name"`
			}{"someone/r"}
		}, "on a fork"},
		"refused": {func(f *fakeGH, _ *fakePR) { f.updateFail = &HTTPError{Status: 422, Body: "a rule forbids the update"} }, "a rule forbids the update"},
	} {
		t.Run(name, func(t *testing.T) {
			r, pr := likelyCulprit(t)
			c.setup(r.fk, pr)
			r.ticks(t, 3)
			b := r.bead(t, 7)
			if len(r.fk.queued) != 1 || b.Stage != StNeedsHuman || !strings.Contains(b.LastError, c.want) || !strings.Contains(b.LastError, "queue-tests") {
				t.Fatalf("want it parked: queued %v: %+v", r.fk.queued, b)
			}
			if !queueFailedCommitRE.MatchString(b.LastError) {
				t.Fatalf("the merge commit cannot be read back from %q", b.LastError)
			}
		})
	}
}

func TestARefusalForNothingToMergeQueuesAgain(t *testing.T) {
	r, _ := likelyCulprit(t)
	r.fk.updateFail = &HTTPError{Status: 422, Body: "There are no new commits on the base branch."}
	r.ticks(t, 3)
	if len(r.fk.queued) != 2 {
		t.Fatalf("queued %v: %+v", r.fk.queued, r.bead(t, 7))
	}
}

func TestAConflictInTheUpdateGoesToAConflictRound(t *testing.T) {
	r, _ := likelyCulprit(t)
	r.fk.updateFail = &HTTPError{Status: 422, Body: "merge conflict between base and head"}
	r.ticks(t, 1)
	if b := r.bead(t, 7); len(r.fk.queued) != 1 || b.Stage == StMergeReady || b.Stage == StNeedsHuman {
		t.Fatalf("queued %v: %+v", r.fk.queued, b)
	}
}

// Its own CI has run on the current base, so there is nothing to learn from an
// update: it is queued once more, and the second rejection parks it.
func TestALikelyCulpritThatHoldsItsBaseIsQueuedAgain(t *testing.T) {
	r, _ := likelyCulprit(t)
	r.fk.behind = 0
	r.ticks(t, 3)
	if len(r.fk.queued) != 2 || len(r.fk.branchUpdates) != 0 {
		t.Fatalf("queued %v, updates %v: %+v", r.fk.queued, r.fk.branchUpdates, r.bead(t, 7))
	}
}

func TestTheBranchUpdateKeepsTheRejectionCount(t *testing.T) {
	r, pr := likelyCulprit(t)
	old := pr.Head.SHA
	r.ticks(t, 1)
	if len(r.fk.branchUpdates) != 1 {
		t.Fatalf("no update: %+v", r.bead(t, 7))
	}
	// What GitHub does next: the base is merged into the branch.
	clone := t.TempDir()
	sh(t, clone, "git", "clone", "-q", r.remote, ".")
	sh(t, clone, "git", "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "base moves")
	sh(t, clone, "git", "push", "-q", "origin", "main")
	sh(t, clone, "git", "checkout", "-q", pr.Head.Ref)
	sh(t, clone, "git", "-c", "user.name=t", "-c", "user.email=t@t", "merge", "-q", "--no-ff", "-m", "Merge branch 'main' into "+pr.Head.Ref, "main")
	sh(t, clone, "git", "push", "-q", "origin", pr.Head.Ref)
	r.fk.behind = 0
	for i := 0; i < 20 && len(r.fk.queued) < 2; i++ {
		r.fk.syncHeads(t, r.remote, "success")
		r.ticks(t, 1)
	}
	if pr.Head.SHA == old || len(r.fk.queued) != 2 {
		t.Fatalf("the new head is not queued: %v: %+v", r.fk.queued, r.bead(t, 7))
	}
	r.rejectFromQueue(pr, strings.Repeat("d", 40), strings.Repeat("a", 40))
	r.fk.checkRuns[strings.Repeat("d", 40)] = queueRun("failure")
	r.ticks(t, 3)
	b := r.bead(t, 7)
	if len(r.fk.queued) != 2 || len(r.fk.branchUpdates) != 1 || !strings.HasPrefix(b.LastError, queueFailedWhy+" 2 times") {
		t.Fatalf("want it parked: queued %v, updates %v: %+v", r.fk.queued, r.fk.branchUpdates, b)
	}
}

func TestOnlyABaseMergeKeepsTheRejectionCount(t *testing.T) {
	r := newRig(t, "auto-merge")
	rejected := map[string]any{"__typename": "RemovedFromMergeQueueEvent", "reason": "failed_checks", "createdAt": "2026-01-01T00:00:00Z", "beforeCommit": map[string]any{"oid": "x"}}
	for name, c := range map[string]struct {
		next map[string]any
		want int
	}{
		"GitHub's update":       {commitEvent("Merge branch 'main' into feature", 2), 1},
		"hive-lite's merge":     {commitEvent("Merge main into hive-lite/7\n\nRefs: #7", 2), 1},
		"a commit":              {commitEvent("fix: a thing", 1), 0},
		"a commit so named":     {commitEvent("Merge main into hive-lite/7", 1), 0},
		"a fix that merged":     {commitEvent("fix: address ci feedback", 2), 0},
		"another branch merged": {commitEvent("Merge branch 'dev' into feature", 2), 0},
		"force push":            {map[string]any{"__typename": "HeadRefForcePushedEvent"}, 0},
	} {
		r.fk.queueEvents = []map[string]any{rejected, c.next}
		n, _, _, err := r.a.gov.forge.queueFailures(context.Background(), "o/r", "main", 1)
		if err != nil || n != c.want {
			t.Errorf("%s: %d rejections, want %d (%v)", name, n, c.want, err)
		}
	}
}

func TestAWaitForTheCommitAheadOutlastsTheQueuedMark(t *testing.T) {
	group, parent := strings.Repeat("c", 40), strings.Repeat("a", 40)
	r, prs := queuedRig(t, 7)
	r.fk.checkRuns[group], r.fk.checkRuns[parent] = queueRun("failure"), queueRun("")
	r.rejectFromQueue(prs[7], group, parent)
	b := r.bead(t, 7)
	b.LastError = fmt.Sprintf("%s%s since %d", queuedPrefix, prs[7].Head.SHA, time.Now().Add(-time.Hour).Unix())
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.tick(t)
	if len(r.fk.queued) != 1 || len(r.fk.branchUpdates) != 0 {
		t.Fatalf("want it to wait: queued %v, updates %v", r.fk.queued, r.fk.branchUpdates)
	}
	r.fk.checkRuns[parent] = queueRun("failure")
	r.tick(t)
	if len(r.fk.queued) != 2 {
		t.Fatalf("want it queued once the check ahead failed: %v", r.fk.queued)
	}
}

// rebaseOnto makes parent the commit ahead of the PR's group as a queue that
// rebases does: the PR's earlier commits lie between it and the group's head.
func (r *rig) rebaseOnto(pr *fakePR, group, parent string) {
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	own := fmt.Sprintf("%040x", 0xf000+pr.Number)
	r.fk.prCommits[pr.Number] = []string{"feat: first of " + pr.NodeID, "fix: second of " + pr.NodeID}
	r.fk.messages[own] = r.fk.prCommits[pr.Number][0]
	r.fk.messages[group] = r.fk.prCommits[pr.Number][1]
	r.fk.parents[group], r.fk.parents[own] = own, parent
}

func TestOnlyTheFirstPROfABrokenQueueChainIsHeld(t *testing.T) {
	for _, method := range []string{"squash", "rebase"} {
		t.Run(method, func(t *testing.T) {
			r, prs := queuedRig(t, 7, 8, 9)
			main := strings.Repeat("a", 40)
			groups := []string{strings.Repeat("1", 40), strings.Repeat("2", 40), strings.Repeat("3", 40)}
			r.fk.onBase[main] = true
			r.fk.checkRuns[main] = queueRun("success")
			ahead := main
			for i, n := range []int{7, 8, 9} {
				r.fk.checkRuns[groups[i]] = queueRun("failure")
				r.rejectFromQueue(prs[n], groups[i], ahead)
				if method == "rebase" {
					r.rebaseOnto(prs[n], groups[i], ahead)
				}
				ahead = groups[i]
			}
			r.ticks(t, 4)
			if !slices.Equal(r.fk.branchUpdates, []int{prs[7].Number}) {
				t.Fatalf("want one update of PR #%d: %v", prs[7].Number, r.fk.branchUpdates)
			}
			count := map[string]int{}
			for _, q := range r.fk.queued {
				id, _, _ := strings.Cut(q, "@")
				count[id]++
			}
			for n, want := range map[int]int{7: 1, 8: 2, 9: 2} {
				if got := count[prs[n].NodeID]; got != want {
					t.Fatalf("issue #%d enqueued %d times, want %d: %v", n, got, want, r.fk.queued)
				}
			}
		})
	}
}

// Nothing was compared when a request failed, however long ago the removal was.
func TestAFailedReadOfTheCommitAheadIsNotEvidence(t *testing.T) {
	group, parent := strings.Repeat("c", 40), strings.Repeat("a", 40)
	own := func(pr *fakePR) string { return fmt.Sprintf("%040x", 0xf000+pr.Number) }
	for name, path := range map[string]func(*fakePR) string{
		"checks of the group":       func(*fakePR) string { return group + "/check-runs" },
		"the group's commit":        func(*fakePR) string { return "/commits/" + group },
		"checks of the parent":      func(*fakePR) string { return parent + "/check-runs" },
		"checks of an own commit":   func(pr *fakePR) string { return own(pr) + "/check-runs" },
		"an own commit":             func(pr *fakePR) string { return "/commits/" + own(pr) },
		"the PR's commits":          func(pr *fakePR) string { return fmt.Sprintf("/pulls/%d/commits", pr.Number) },
		"is the parent on the base": func(*fakePR) string { return "..." + parent },
	} {
		t.Run(name, func(t *testing.T) {
			expireQueueCauseWait(t)
			r, prs := queuedRig(t, 7)
			pr := prs[7]
			r.fk.checkRuns[group] = queueRun("failure")
			if name != "is the parent on the base" { // the base is asked only about a check that is not there
				r.fk.checkRuns[parent] = queueRun("failure")
			}
			r.rejectFromQueue(pr, group, parent)
			r.rebaseOnto(pr, group, parent)
			r.fk.failPath = path(pr)
			r.ticks(t, 3)
			if len(r.fk.queued) != 1 || len(r.fk.branchUpdates) != 0 {
				t.Fatalf("want it held: queued %v, updates %v: %+v", r.fk.queued, r.fk.branchUpdates, r.bead(t, 7))
			}
			r.fk.failPath = ""
			r.ticks(t, 2)
			if name == "is the parent on the base" {
				if len(r.fk.branchUpdates) != 1 {
					t.Fatalf("want the update: queued %v: %+v", r.fk.queued, r.bead(t, 7))
				}
			} else if len(r.fk.queued) != 2 || len(r.fk.branchUpdates) != 0 {
				t.Fatalf("want it queued again: queued %v, updates %v: %+v", r.fk.queued, r.fk.branchUpdates, r.bead(t, 7))
			}
		})
	}
}
