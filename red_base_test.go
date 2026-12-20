package main

import (
	"fmt"
	"strings"
	"testing"
)

// A main-wide breakage is filed once per repo and base, and every PR it holds
// up waits on that issue instead of each going to the decider and an
// operator (hive-lite#148). Once the base is green, a PR's failures are its
// own again and get a fix round.
func TestRedBaseFiledOnceAndPRsWait(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.fk.issues[9] = &Issue{Number: 9, Title: "y", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.mu.Lock()
	if len(r.fk.prs) != 2 {
		r.fk.mu.Unlock()
		t.Fatalf("want 2 PRs, got %d", len(r.fk.prs))
	}
	for _, p := range r.fk.prs {
		p.Base.Ref = "v4"
	}
	r.fk.checks["v4"] = "build-red"
	r.fk.mu.Unlock()
	r.fk.syncHeads(t, r.remote, "build-red")
	r.tick(t)
	r.clearBackoff(t)
	r.tick(t) // still red: no second issue
	var filed []*Issue
	r.fk.mu.Lock()
	for _, is := range r.fk.issues {
		if strings.HasPrefix(is.Title, "CI is red on v4") {
			filed = append(filed, is)
		}
	}
	r.fk.mu.Unlock()
	if len(filed) != 1 || filed[0].Title != "CI is red on v4: build" || !hasLabel(filed[0].Labels, "hive/actionable") {
		t.Fatalf("want one actionable red-base issue, got %+v", filed)
	}
	for _, n := range []int{8, 9} {
		b := r.bead(t, n)
		if b.Decisions != 0 || b.Retries != 0 || b.Escalated || !strings.HasPrefix(b.LastError, redBaseMark) ||
			!strings.Contains(b.LastError, fmt.Sprintf("#%d", filed[0].Number)) {
			t.Fatalf("#%d did not wait on the red base: %+v", n, b)
		}
	}
	r.fk.mu.Lock()
	r.fk.checks["v4"] = "success" // main fixed
	r.fk.mu.Unlock()
	r.clearBackoff(t)
	r.tick(t)
	for _, n := range []int{8, 9} {
		if b := r.bead(t, n); b.Retries != 1 || b.Decisions != 0 {
			t.Fatalf("#%d: a failure of its own after the base turned green got no fix round: %+v", n, b)
		}
	}
}
