package main

import (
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
	for name, c := range map[string]struct {
		parent          []CheckRun
		onBase, expired bool
		update, again   bool
	}{
		"failed ahead too":           {parent: queueRun("failure"), again: true},
		"passed ahead":               {parent: queueRun("success"), update: true},
		"base without that check":    {onBase: true, update: true},
		"base that failed it too":    {parent: queueRun("failure"), onBase: true, again: true},
		"running ahead":              {parent: queueRun("")},
		"missing ahead":              {},
		"running ahead for too long": {parent: queueRun(""), expired: true, update: true},
		"missing ahead for too long": {expired: true, update: true},
	} {
		t.Run(name, func(t *testing.T) {
			if c.expired {
				old := queueCauseWait
				queueCauseWait = -time.Hour
				t.Cleanup(func() { queueCauseWait = old })
			}
			r, prs := queuedRig(t, 7)
			r.fk.checkRuns[group] = queueRun("failure")
			if c.parent != nil {
				r.fk.checkRuns[parent] = c.parent
			}
			r.fk.onBase[parent] = c.onBase
			r.rejectFromQueue(prs[7], group, parent)
			for range 3 {
				r.tick(t)
				r.clearBackoff(t)
			}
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

func TestOnlyTheFirstPROfABrokenQueueChainIsHeld(t *testing.T) {
	r, prs := queuedRig(t, 7, 8, 9)
	main := strings.Repeat("a", 40)
	groups := []string{strings.Repeat("1", 40), strings.Repeat("2", 40), strings.Repeat("3", 40)}
	r.fk.onBase[main] = true
	r.fk.checkRuns[main] = queueRun("success")
	ahead := main
	for i, n := range []int{7, 8, 9} {
		r.fk.checkRuns[groups[i]] = queueRun("failure")
		r.rejectFromQueue(prs[n], groups[i], ahead)
		ahead = groups[i]
	}
	for range 4 {
		r.tick(t)
		r.clearBackoff(t)
	}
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
}
