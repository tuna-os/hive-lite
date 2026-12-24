package main

import (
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
	r.fk.checkRuns = map[string][]CheckRun{commit: {{ID: 5, Name: "queue-tests", Status: "completed", Conclusion: "failure"}}}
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
