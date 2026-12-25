package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestWaitRefs(t *testing.T) {
	b := &Bead{Repo: "o/r", Issue: 7, PR: 9, WaitThen: "Check #7, PR #9 and #12 (again #12), O/R#12, ci#161, " +
		"x/y#3 and GNOME/mutter!5177. Run 51000 at beta.5 counts for nothing."}
	want := []waitRef{{"o/r", 12}, {"o/ci", 161}, {"x/y", 3}}
	if got := b.waitRefs(); !slices.Equal(got, want) {
		t.Fatalf("refs %v, want %v", got, want)
	}
}

func TestWaitEndsWhenEverythingItNamesIsClosed(t *testing.T) {
	old := time.Now().Add(-30 * 24 * time.Hour).UTC().Format(time.RFC3339)
	for _, tt := range []struct {
		name, note string
		closed     []int
		closedAt   string
		want       bool
	}{
		{"all closed", "see whether #20 and #21 landed", []int{20, 21}, "", true},
		{"one open", "see whether #20 and #21 landed", []int{20}, "", false},
		{"closed before the wait", "measure a week after #20", []int{20}, old, false},
		{"names nothing", "measure next week", nil, "", false},
		{"unknown issue", "see #99", nil, "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1",
				`DECISION_JSON={"decision":"CLOSE_ISSUE","close_reason":"completed","rationale":"Done.","evidence":[{"kind":"file","ref":"README.md","claim":"verified"}]}`))
			r.fk.issues[7] = &Issue{Number: 7, Title: "wait", Body: "x", Labels: []Label{{"hive/actionable"}}}
			r.tick(t)
			for _, n := range []int{20, 21} {
				r.fk.issues[n] = &Issue{Number: n, Title: fmt.Sprintf("blocker %d", n), ClosedAt: tt.closedAt}
			}
			for _, n := range tt.closed {
				r.fk.closed[n] = "completed"
			}
			b := r.bead(t, 7)
			b.Stage, b.WaitThen, b.WaitUntil = StWaiting, tt.note, time.Now().Add(72*time.Hour).Unix()
			b.LastError, b.DecideWhy = "", ""
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
			if err := r.a.store.setStageSince(b.ID, time.Now().Add(-24*time.Hour)); err != nil {
				t.Fatal(err)
			}
			r.clearBackoff(t)
			r.tick(t)
			if got := r.bead(t, 7).Stage != StWaiting; got != tt.want {
				t.Fatalf("woke = %v, want %v: %+v", got, tt.want, r.bead(t, 7))
			}
			if tt.want && !strings.Contains(comments(r, 7), "Done.") {
				t.Fatalf("the decider was not asked:\n%s", comments(r, 7))
			}
		})
	}
}

func TestWaitRefsAreReadHourlyAndAFewPerTick(t *testing.T) {
	g := newRig(t, "auto-merge").a.gov
	now := time.Now()
	g.lastTick = now.Add(-time.Second)
	for i := range waitRefsPerTick {
		if !g.waitRefsDue(fmt.Sprint(i), now) {
			t.Fatalf("wait %d is not read", i)
		}
	}
	if g.waitRefsDue("next", now) {
		t.Fatal("more waits read than a tick may")
	}
	g.lastTick = now.Add(time.Minute)
	if !g.waitRefsDue("next", now.Add(time.Minute)) || g.waitRefsDue("0", now.Add(time.Minute)) {
		t.Fatal("want the next wait read, and the first left alone for an hour")
	}
}
