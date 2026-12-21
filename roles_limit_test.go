package main

import (
	"testing"
	"time"
)

// A 429 without a reset time pauses the agent briefly and longer only while it
// persists; a reset the backend names is kept as it is.
func TestLimitHitPauses(t *testing.T) {
	now := time.Now()
	r := &Roles{cool: map[string]time.Time{}}
	hit := func() time.Duration {
		until := r.limitHit("opus", time.Time{}, now)
		d := until.Sub(now)
		if again := r.limitHit("opus", time.Time{}, now.Add(time.Second)); !again.Equal(until) {
			t.Fatalf("a second run of the same burst moved the pause from %v to %v", until, again)
		}
		now = until.Add(time.Second)
		return d
	}
	for i, want := range []time.Duration{1, 2, 4, 8, 16, 30, 30} {
		if got := hit(); got != want*time.Minute {
			t.Fatalf("pause %d = %v, want %v", i+1, got, want*time.Minute)
		}
	}
	r.limitOver("opus")
	if got := hit(); got != time.Minute {
		t.Fatalf("pause after a success = %v, want 1m", got)
	}
	reset := now.Add(3 * time.Hour)
	if got := r.limitHit("opus", reset, now); !got.Equal(reset) {
		t.Fatalf("named reset = %v, want %v", got, reset)
	}
}
