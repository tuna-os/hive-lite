package main

import (
	"fmt"
	"strings"
	"testing"
)

func TestStaleBranchUpdatedBeforeCIFixRound(t *testing.T) {
	updates := func(r *rig) int {
		r.fk.mu.Lock()
		defer r.fk.mu.Unlock()
		return strings.Count(strings.Join(r.fk.writes, "\n"), "PUT /pulls/")
	}
	t.Run("behind", func(t *testing.T) {
		r := newRig(t, "auto-merge")
		r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
		r.tick(t)
		r.fk.behind = 3
		r.fk.syncHeads(t, r.remote, "build-red")
		r.tick(t)
		b := r.bead(t, 8)
		if updates(r) != 1 || b.Retries != 0 || b.Stage == StFixing || !strings.HasPrefix(b.LastError, branchUpdatedMark) {
			t.Fatalf("want one update-branch and no fix round: writes %v bead %+v", r.fk.writes, b)
		}
		r.clearBackoff(t)
		r.tick(t)
		if b := r.bead(t, 8); updates(r) != 1 || b.Retries != 1 {
			t.Fatalf("want a fix round after the update: writes %v bead %+v", r.fk.writes, b)
		}
	})
	t.Run("up to date", func(t *testing.T) {
		r := newRig(t, "auto-merge")
		r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
		r.tick(t)
		r.fk.syncHeads(t, r.remote, "build-red")
		r.tick(t)
		if b := r.bead(t, 8); updates(r) != 0 || b.Retries != 1 {
			t.Fatalf("an up-to-date branch was updated or got no fix round: %+v", b)
		}
	})
	for _, file := range []string{"README.md", "other.txt"} {
		for _, refused := range []bool{false, true} {
			t.Run(fmt.Sprintf("conflicts/%s/refused checks %v", file, refused), func(t *testing.T) {
				r := newRig(t, "auto-merge")
				r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
				r.tick(t)
				main := r.pushToMain(t, file, "a line from main")
				r.fk.behind, r.fk.updateRefuse = 3, true
				r.fk.syncHeads(t, r.remote, "build-red")
				pr := r.fk.onlyPR()
				if refused {
					b := r.bead(t, 8)
					b.LastError = refusedCIMark(pr.Head.SHA, []string{"build"})
					_ = r.a.store.Save(b)
				}
				r.tick(t)
				b := r.bead(t, 8)
				if b.Retries != 0 || b.ConflictRounds != 1 {
					t.Fatalf("want a conflict round and no fix round, got %d fix and %d conflict rounds: %+v", b.Retries, b.ConflictRounds, b)
				}
				if ps := parents(t, r.remote, pr.Head.Ref); len(ps) != 2 || ps[1] != main {
					t.Fatalf("head's parents %v: main (%s) was not merged in", ps, main)
				}
			})
		}
	}
	t.Run("update fails for another reason", func(t *testing.T) {
		for _, fail := range []*HTTPError{
			{422, `{"message":"expected head sha didn't match current head ref."}`},
			{403, `{"message":"Resource not accessible by integration"}`},
			{502, `{"message":"Server Error"}`},
		} {
			r := newRig(t, "auto-merge")
			r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
			r.tick(t)
			r.fk.behind, r.fk.updateFail = 3, fail
			r.fk.syncHeads(t, r.remote, "build-red")
			r.tick(t)
			if b := r.bead(t, 8); b.Retries != 1 || b.ConflictRounds != 0 {
				t.Fatalf("%v: want a fix round and no conflict round: %+v", fail, b)
			}
		}
	})
	t.Run("conflict rounds stay bounded", func(t *testing.T) {
		r := newRig(t, "auto-merge")
		r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
		r.tick(t)
		r.fk.behind, r.fk.updateRefuse = 3, true
		r.fk.syncHeads(t, r.remote, "build-red")
		b := r.bead(t, 8)
		b.ConflictRounds = r.a.cfg.Governor.MaxRetries
		_ = r.a.store.Save(b)
		r.tick(t)
		if b := r.bead(t, 8); !b.Escalated || b.Retries != 0 || roleRuns(t, r, "worker") != 1 {
			t.Fatalf("used-up conflict rounds did not stop the PR: %+v", b)
		}
	})
	t.Run("mark lost", func(t *testing.T) {
		for _, lost := range []string{errLimit.Error() + ": every worker agent is cooling down", "interrupted by a restart: x"} {
			r := newRig(t, "auto-merge")
			r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
			r.tick(t)
			r.fk.behind = 3
			r.fk.syncHeads(t, r.remote, "build-red")
			b := r.bead(t, 8)
			b.LastError = lost
			_ = r.a.store.Save(b)
			r.fk.updated = map[string]bool{r.fk.onlyPR().Head.SHA: true}
			r.tick(t)
			if b := r.bead(t, 8); updates(r) != 0 || b.Retries != 1 {
				t.Fatalf("after %q: an updated head was updated again or got no fix round: writes %v bead %+v", lost, r.fk.writes, b)
			}
		}
	})
	t.Run("no change goes to the decider", func(t *testing.T) {
		r := newRig(t, "auto-merge")
		r.a.cfg.Roles.Decider = []string{"fake"}
		r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
		r.tick(t)
		r.fk.behind = 3
		r.fk.syncHeads(t, r.remote, "build-red")
		b := r.bead(t, 8)
		b.LastError, b.Retries = errNoChange.Error()+"; the agent said: the check is flaky", 1
		b.HeadSHA = r.fk.onlyPR().Head.SHA
		_ = r.a.store.Save(b)
		r.fk.updated = map[string]bool{b.HeadSHA: true}
		r.tick(t)
		if b := r.bead(t, 8); updates(r) != 0 || b.Decisions != 1 {
			t.Fatalf("a no-change round on an updated head did not reach the decider: writes %v bead %+v", r.fk.writes, b)
		}
	})
	for _, tc := range []struct {
		name, log string
		base      []string
		update    bool
	}{
		{"failure names a file only the PR changes", "FAIL README.md:3: bad link", []string{"go.mod"}, false},
		{"failure names a file the base changed", "go.mod:4: unknown block, see README.md", []string{"go.mod"}, true},
		{"both changed the file", "FAIL README.md:3: bad link", []string{"README.md"}, true},
		{"failure names no changed file", "timed out waiting for the display", []string{"go.mod"}, true},
		{"no log", "", []string{"go.mod"}, true},
		{"too many base changes to know", "FAIL README.md:3: bad link", baseFilesN(300), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
			r.tick(t)
			r.fk.behind, r.fk.baseFiles, r.fk.checkText = 3, tc.base, tc.log
			r.fk.syncHeads(t, r.remote, "build-red")
			r.tick(t)
			wantUpdates, wantFix := 0, 1
			if tc.update {
				wantUpdates, wantFix = 1, 0
			}
			if b := r.bead(t, 8); updates(r) != wantUpdates || b.Retries != wantFix {
				t.Fatalf("want %d updates and %d fix rounds: writes %v bead %+v", wantUpdates, wantFix, r.fk.writes, b)
			}
		})
	}
	// The log names a file only the PR changes: the check on the merge base decides.
	for _, tc := range []struct {
		name, onMergeBase, unreadable string
		update                        bool
	}{
		{"check also failed on the merge base", "failure", "", true},
		{"check passed on the merge base", "success", "", false},
		{"merge base checks cannot be read", "success", "/commits/mergebase/check-runs", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
			r.tick(t)
			r.fk.behind, r.fk.baseFiles, r.fk.checkText = 3, []string{"go.mod"}, "FAIL README.md:3: bad link"
			r.fk.failPath = tc.unreadable
			r.fk.checkRuns = map[string][]CheckRun{
				"mergebase": {{ID: 1, Name: "build", Status: "completed", Conclusion: tc.onMergeBase}},
				"main":      {{ID: 2, Name: "build", Status: "completed", Conclusion: "success"}},
			}
			r.fk.syncHeads(t, r.remote, "build-red")
			r.tick(t)
			wantUpdates, wantFix := 0, 1
			if tc.update {
				wantUpdates, wantFix = 1, 0
			}
			if b := r.bead(t, 8); updates(r) != wantUpdates || b.Retries != wantFix {
				t.Fatalf("want %d updates and %d fix rounds: writes %v bead %+v", wantUpdates, wantFix, r.fk.writes, b)
			}
		})
	}
}

func baseFilesN(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("gen/%d.txt", i)
	}
	return out
}

func TestNamesFile(t *testing.T) {
	for _, tc := range []struct {
		text, file string
		want       bool
	}{
		{"error in src/lib.rs:4", "src/lib.rs", true},
		{"/home/runner/work/x/x/src/lib.rs:4:1", "src/lib.rs", true},
		{"error in mysrc/lib.rs", "src/lib.rs", false},
		{"src/lib.rst is fine, src/lib.rs is not", "src/lib.rs", true},
		{"src/lib.rst", "src/lib.rs", false},
		{"docs/README.md", "README.md", false},
		{"./README.md", "README.md", false},
		{"README.md:3", "README.md", true},
		{"", "README.md", false},
	} {
		if got := namesFile(tc.text, tc.file); got != tc.want {
			t.Errorf("namesFile(%q, %q) = %v", tc.text, tc.file, got)
		}
	}
}
