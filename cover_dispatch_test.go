package main

import (
	"strings"
	"testing"
	"time"
)

// workRig is a repo whose issue 6 is actionable and has a timeline (refer).
func workRig(t *testing.T) *rig {
	t.Helper()
	r := newRig(t, "auto-merge")
	r.fk.issues[6] = &Issue{Number: 6, Title: "x", Body: "please", State: "open", Labels: []Label{{"hive/actionable"}}}
	r.fk.events = map[int][]map[string]any{6: {}}
	r.fk.commitAt = map[string]time.Time{}
	return r
}

// queueBehind adds actionable issue n.
func (r *rig) queueBehind(n int) {
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	r.fk.issues[n] = &Issue{Number: n, Title: "y", Body: "please", State: "open", Labels: []Label{{"hive/actionable"}}}
}

func (r *rig) workerRuns(t *testing.T) int {
	t.Helper()
	runs, err := r.a.store.Runs(100)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, run := range runs {
		if run.Role == "worker" {
			n++
		}
	}
	return n
}

// An actionable issue that someone's live open PR closes gets no worker run,
// shows as waiting, and is worked once that PR is closed or stale
// (hanthor/dotfiles#538 duplicated the maintainer's #517).
func TestNoWorkerWhileLivePRCovers(t *testing.T) {
	for name, release := range map[string]func(r *rig, pr *fakePR){
		"closed": func(r *rig, pr *fakePR) {
			pr.State = "closed"
			r.fk.events[6][0]["source"].(map[string]any)["issue"].(map[string]any)["state"] = "closed"
		},
		"stale": func(r *rig, pr *fakePR) { r.fk.commitAt[pr.Head.SHA] = time.Now().Add(-10 * day) },
	} {
		t.Run(name, func(t *testing.T) {
			r := workRig(t)
			pr := r.refer(20, "Closes #6", time.Hour)
			for range 2 {
				r.tick(t)
				if n := r.workerRuns(t); n != 0 {
					t.Fatalf("%d worker runs beside a live PR that closes the issue", n)
				}
				if b := r.bead(t, 6); b.Stage != StActionable || b.Retries != 0 {
					t.Fatalf("the wait moved the item: %+v", b)
				}
				if l := r.a.status().Load["o/r"]; !strings.Contains(l, "1 waiting for an open PR that covers it") {
					t.Fatalf("load %q", l)
				}
			}
			r.fk.mu.Lock()
			release(r, pr)
			r.fk.mu.Unlock()
			r.tick(t)
			if n := r.workerRuns(t); n != 1 {
				t.Fatalf("%d worker runs once the PR was %s, want 1", n, name)
			}
			if l := r.a.status().Load["o/r"]; strings.Contains(l, "covers it") {
				t.Fatalf("load %q", l)
			}
		})
	}
}

// Once the covering PR is one its author left, it is carried on instead of a
// second PR being opened for the same fix.
func TestCoveringPRIsCarriedOnOnceLeft(t *testing.T) {
	r := workRig(t)
	pr := r.refer(20, "Closes #6", time.Hour)
	pr.Title, pr.Base.Ref, pr.User, pr.UpdatedAt = "feat: x", "main", User{"boss"}, time.Now()
	sh(t, r.remote, "git", "update-ref", "refs/pull/20/head", "main")
	r.tick(t)
	if n := r.workerRuns(t); n != 0 {
		t.Fatalf("%d worker runs beside a live PR", n)
	}
	r.fk.mu.Lock()
	r.fk.commitAt[pr.Head.SHA], pr.UpdatedAt = time.Now().Add(-10*day), time.Now().Add(-10*day)
	r.fk.mu.Unlock()
	r.tick(t)
	if b := r.bead(t, 6); b.AuthorAgent != "adopted:boss" || b.PR == 0 {
		t.Fatalf("not carried on: %+v", b)
	}
}

// GitHub has not said yet whether the PR conflicts: no worker starts on a guess.
func TestNoWorkerWhileCoverUnknown(t *testing.T) {
	r := workRig(t)
	pr := r.refer(20, "Closes #6", time.Hour)
	pr.MergeableState = "unknown"
	r.tick(t)
	if n := r.workerRuns(t); n != 0 {
		t.Fatalf("%d worker runs before the cover check could answer", n)
	}
	r.fk.mu.Lock()
	pr.MergeableState = "dirty"
	r.fk.mu.Unlock()
	r.tick(t)
	if n := r.workerRuns(t); n != 1 {
		t.Fatalf("%d worker runs beside a conflicting PR, want 1", n)
	}
}

// A covered issue holds no queue slot from the tick its PR is first seen, new
// or queued before: the next issue is admitted and worked in that same tick.
func TestCoveredIssueHoldsNoQueueSlot(t *testing.T) {
	for name, queued := range map[string]bool{"new": false, "queued before": true} {
		t.Run(name, func(t *testing.T) {
			r := workRig(t)
			r.a.cfg.Governor.MaxQueued = 1
			if queued {
				if _, err := r.a.store.Ensure("o/r", 6, "x", ""); err != nil {
					t.Fatal(err)
				}
			}
			r.refer(20, "Closes #6", time.Hour)
			r.queueBehind(7)
			r.tick(t)
			if b := r.bead(t, 7); b.PR == 0 {
				t.Fatalf("issue 7 was not worked: %+v", b)
			}
			if l := r.a.status().Load["o/r"]; strings.Contains(l, "queue slot") || !strings.Contains(l, "1 waiting for an open PR that covers it") {
				t.Fatalf("load %q", l)
			}
		})
	}
}

// The slot counts again in the tick the cover ends, and an issue the forge
// cannot answer for keeps its slot: neither lets the queue over its cap.
func TestUncoveredIssueHoldsItsQueueSlot(t *testing.T) {
	for name, change := range map[string]func(r *rig, pr *fakePR){
		"stale":   func(r *rig, pr *fakePR) { r.fk.commitAt[pr.Head.SHA] = time.Now().Add(-10 * day) },
		"unknown": func(r *rig, pr *fakePR) { pr.MergeableState = "unknown" },
	} {
		t.Run(name, func(t *testing.T) {
			r := workRig(t)
			r.a.cfg.Governor.MaxQueued = 1
			pr := r.refer(20, "Closes #6", time.Hour)
			r.tick(t)
			r.fk.mu.Lock()
			change(r, pr)
			r.fk.mu.Unlock()
			r.queueBehind(7)
			r.tick(t)
			if b, err := r.a.store.Bead(beadID("o/r", 7)); err != nil || b != nil {
				t.Fatalf("issue 7 was admitted over the cap: %+v %v", b, err)
			}
		})
	}
}

// While the repo's PR slots are full no worker would start anyway; a covered
// issue still shows as waiting for its PR and holds no queue slot.
func TestCoveredIssueShowsWhileDraining(t *testing.T) {
	r := workRig(t)
	r.a.cfg.Governor.MaxQueued = 1
	r.a.cfg.Governor.MaxOpenPRs = 1
	six := r.fk.issues[6]
	delete(r.fk.issues, 6)
	r.queueBehind(5)
	r.tick(t) // its PR takes the only slot
	r.fk.mu.Lock()
	r.fk.issues[6] = six
	r.fk.mu.Unlock()
	r.refer(20, "Closes #6", time.Hour)
	r.queueBehind(7)
	r.tick(t)
	l := r.a.status().Load["o/r"]
	if !strings.HasPrefix(l, "drain") || strings.Contains(l, "queue slot") || !strings.Contains(l, "1 waiting for an open PR that covers it") {
		t.Fatalf("load %q", l)
	}
	r.bead(t, 7) // admitted
}

// An issue a contributor works keeps its slot when their PR covers it.
func TestLeasedIssueHoldsItsQueueSlot(t *testing.T) {
	r := newContribRig(t)
	r.a.cfg.Governor.MaxQueued = 1
	r.a.gov.contrib = r.h
	r.queueBehind(6)
	r.fk.events, r.fk.commitAt = map[int][]map[string]any{6: {}}, map[string]time.Time{}
	if _, err := r.a.store.Ensure("o/r", 6, "y", ""); err != nil {
		t.Fatal(err)
	}
	if m := r.h.lease(r.contributor(t, "ann", "contributor", "tok")); m == nil {
		t.Fatal("not leased")
	}
	r.refer(20, "Closes #6", time.Hour)
	r.queueBehind(7)
	r.tick(t)
	if b, err := r.a.store.Bead(beadID("o/r", 7)); err != nil || b != nil {
		t.Fatalf("issue 7 was admitted over the cap: %+v %v", b, err)
	}
}

// Nor is a covered issue handed to a contributor.
func TestCoveredIssueIsNotLeased(t *testing.T) {
	r := newContribRig(t)
	r.fk.issues[6] = &Issue{Number: 6, Title: "x", State: "open", Labels: []Label{{"hive/actionable"}}}
	r.fk.events, r.fk.commitAt = map[int][]map[string]any{6: {}}, map[string]time.Time{}
	pr := r.refer(20, "Closes #6", time.Hour)
	if _, err := r.a.store.Ensure("o/r", 6, "x", ""); err != nil {
		t.Fatal(err)
	}
	c := r.contributor(t, "ann", "contributor", "tok")
	if m := r.h.lease(c); m != nil {
		t.Fatalf("leased beside a live PR: %+v", m)
	}
	r.fk.commitAt[pr.Head.SHA] = time.Now().Add(-10 * day)
	if m := r.h.lease(c); m == nil {
		t.Fatal("not leased once the PR was stale")
	}
}
