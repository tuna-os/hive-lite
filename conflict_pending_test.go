package main

import "testing"

// A check that no rule requires can run for hours. An approved PR that conflicts must not wait
// for it: the conflict round makes a new head, which needs its own run.
func TestApprovedPRThatConflictsDoesNotWaitForRunningChecks(t *testing.T) {
	for _, tt := range []struct {
		name, state string
		want        bool
	}{
		{"conflict", "dirty", true},
		{"no conflict", "clean", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			r.fk.required = []string{"test"}
			pr := approvedPR(t, r)
			sha := pr.Head.SHA
			r.fk.checkRuns = map[string][]CheckRun{sha: {
				{ID: 1, Name: "test", Status: "completed", Conclusion: "success"},
				{ID: 2, Name: "long build", Status: "in_progress"},
			}}
			b := r.bead(t, 7)
			b.Stage = StMergeReady
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
			pr.MergeableState = tt.state
			r.tick(t)
			b = r.bead(t, 7)
			if got := conflicted(b, sha) || b.Stage == StFixing || b.HeadSHA != sha; got != tt.want {
				t.Fatalf("conflict round = %v, want %v: stage %s, error %q", got, tt.want, b.Stage, b.LastError)
			}
			if r.fk.merges != 0 {
				t.Fatal("merged while a check was running")
			}
		})
	}
}
