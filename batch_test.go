package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type batchRig struct {
	*rig
	seed string
}

// newBatchRig has a main with two ten-line files, and batching on.
func newBatchRig(t *testing.T) *batchRig {
	r := &batchRig{rig: newRig(t, "auto-merge")}
	r.a.cfg.Governor.BatchSize = 5
	settle := batchSettle
	batchSettle = 0
	t.Cleanup(func() { batchSettle = settle })
	r.seed = t.TempDir()
	sh(t, r.seed, "git", "clone", "-q", r.remote, ".")
	r.commit(t, "main", map[string]string{"shared": lines(""), "other": lines("")})
	return r
}

// lines is ten lines, with the one named by edit ("3=x") replaced.
func lines(edit string) string {
	var s strings.Builder
	n, v, _ := strings.Cut(edit, "=")
	for i := range 10 {
		if fmt.Sprint(i) == n {
			fmt.Fprintln(&s, v)
		} else {
			fmt.Fprintf(&s, "line %d\n\n\n", i)
		}
	}
	return s.String()
}

func (r *batchRig) commit(t *testing.T, branch string, files map[string]string) {
	t.Helper()
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(r.seed, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sh(t, r.seed, "git", "add", ".")
	sh(t, r.seed, "git", "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "change")
	sh(t, r.seed, "git", "push", "-q", "--force", "origin", "HEAD:refs/heads/"+branch)
}

// approved opens a reviewed, green PR for issue n that edits file.
func (r *batchRig) approved(t *testing.T, n int, file, edit string) *fakePR {
	t.Helper()
	sh(t, r.seed, "git", "checkout", "-q", "-B", branchFor(n), "origin/main")
	r.commit(t, branchFor(n), map[string]string{file: lines(edit)})
	sha := strings.TrimSpace(sh(t, r.seed, "git", "rev-parse", "HEAD"))
	pr := &fakePR{files: []string{file}}
	pr.Number, pr.State, pr.NodeID, pr.Body = 200+n, "open", "PR", fmt.Sprintf("Closes #%d", n)
	pr.Head.Ref, pr.Head.SHA, pr.Base.Ref = branchFor(n), sha, "main"
	pr.Head.Repo = &struct {
		FullName string `json:"full_name"`
	}{"o/r"}
	r.fk.mu.Lock()
	r.fk.issues[n] = &Issue{Number: n, Title: "x", State: "open"}
	r.fk.prs[pr.Number] = pr
	r.fk.checks[sha] = "success"
	r.fk.mu.Unlock()
	b, err := r.a.store.Ensure("o/r", n, "x", "")
	if err != nil {
		t.Fatal(err)
	}
	b.PR, b.Stage, b.HeadSHA, b.ReviewSHA, b.Verdict = pr.Number, StMergeReady, sha, sha, "APPROVE"
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	return pr
}

func (r *batchRig) gate(t *testing.T, checks string) {
	t.Helper()
	r.fk.syncHeads(t, r.remote, "")
	if b := r.batchPR(); b != nil && checks != "" {
		r.fk.mu.Lock()
		r.fk.checks[b.Head.SHA] = checks
		r.fk.mu.Unlock()
	}
	r.a.gov.mergeGate(context.Background())
}

func (r *batchRig) batchPR() *fakePR {
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	for _, p := range r.fk.prs {
		if p.State == "open" && strings.HasPrefix(p.Head.Ref, batchPrefix) {
			return p
		}
	}
	return nil
}

func (r *batchRig) members(t *testing.T) []int {
	t.Helper()
	b := r.batchPR()
	if b == nil {
		return nil
	}
	m, ok := parseBatch(b.Body)
	if !ok {
		t.Fatalf("no marker in %q", b.Body)
	}
	return m.numbers
}

func TestBatchLandsPRsThatShareFiles(t *testing.T) {
	r := newBatchRig(t)
	a := r.approved(t, 1, "shared", "1=a")
	b := r.approved(t, 2, "shared", "8=b")
	c := r.approved(t, 3, "other", "1=c")

	r.gate(t, "")
	if got := r.members(t); !slices.Equal(got, []int{201, 202}) {
		t.Fatalf("members %v, writes %v", got, r.fk.writes)
	}
	batch := r.batchPR()
	if !strings.Contains(batch.Body, "Closes #1\nCloses #2") || a.Merged || b.Merged || c.Merged {
		t.Fatalf("body %q", batch.Body)
	}
	if ours, all, err := r.a.forge.OpenPRs(context.Background(), "o/r"); err != nil || all[batch.Number] != nil || len(ours) != 3 {
		t.Fatalf("the batch PR must be hidden from the sweeps: %v %v", all, err)
	}

	r.a.gov.batch = batchState{skip: map[string]bool{}, bisect: map[string]*bisect{}} // a restart
	r.gate(t, "pending")
	if batch.Merged {
		t.Fatal("merged before its checks passed")
	}
	r.gate(t, "success")
	if !batch.Merged || r.bead(t, 1).Stage != StMerged || r.bead(t, 2).Stage != StMerged || r.bead(t, 3).Stage != StMergeReady {
		t.Fatalf("batch merged=%v; writes %v", batch.Merged, r.fk.writes)
	}
	if out := sh(t, r.remote, "git", "for-each-ref", "refs/heads/"+batchPrefix); out != "" {
		t.Fatalf("branch left: %s", out)
	}
	r.gate(t, "")
	if !c.Merged {
		t.Fatal("the PR outside the group merges on its own")
	}
}

func TestBatchRedIsSplitUntilTheCulprit(t *testing.T) {
	r := newBatchRig(t)
	r.approved(t, 1, "shared", "1=a")
	bad := r.approved(t, 2, "shared", "8=b")

	r.gate(t, "")
	r.gate(t, "failure")
	if got := r.members(t); !slices.Equal(got, []int{201}) {
		t.Fatalf("first half: %v", got)
	}
	r.gate(t, "success")
	if r.bead(t, 1).Stage != StMerged {
		t.Fatalf("the good half lands: %v", r.fk.writes)
	}
	// The fake merge does not move main: move it, as the landing would.
	sh(t, r.seed, "git", "checkout", "-q", "-B", "main", "origin/main")
	r.commit(t, "main", map[string]string{"landed": "x\n"})
	r.gate(t, "") // build the other half
	if got := r.members(t); !slices.Equal(got, []int{202}) {
		t.Fatalf("other half: %v", got)
	}
	r.gate(t, "failure")
	got := r.bead(t, 2)
	if got.Stage != StPROpen || got.Verdict != "REQUEST_CHANGES" || !strings.Contains(got.VerdictBody, "test") || bad.Merged || r.batchPR() != nil {
		t.Fatalf("culprit: %+v", got)
	}
}

func TestBatchLeavesOutAConflict(t *testing.T) {
	r := newBatchRig(t)
	a := r.approved(t, 1, "shared", "1=a")
	b := r.approved(t, 2, "shared", "1=b")
	r.gate(t, "")
	if r.batchPR() != nil || !a.Merged || b.Merged {
		t.Fatalf("writes %v", r.fk.writes)
	}
}

func TestBatchRebuildsWhenItsProofIsVoid(t *testing.T) {
	for name, move := range map[string]func(t *testing.T, r *batchRig){
		"the base moved": func(t *testing.T, r *batchRig) {
			sh(t, r.seed, "git", "checkout", "-q", "-B", "main", "origin/main")
			r.commit(t, "main", map[string]string{"new": "x\n"})
		},
		"a push to the batch branch": func(t *testing.T, r *batchRig) {
			sh(t, r.seed, "git", "fetch", "-q", "origin")
			sh(t, r.seed, "git", "checkout", "-q", "--detach", "origin/"+batchPrefix+"main")
			r.commit(t, batchPrefix+"main", map[string]string{"sneaked": "x\n"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newBatchRig(t)
			r.approved(t, 1, "shared", "1=a")
			r.approved(t, 2, "shared", "8=b")
			r.gate(t, "")
			batch := r.batchPR()
			move(t, r)
			r.gate(t, "success")
			if batch.Merged {
				t.Fatal("merged a void proof")
			}
			r.gate(t, "success")
			if !batch.Merged {
				t.Fatalf("the rebuilt batch lands: %v", r.fk.writes)
			}
		})
	}
}

func TestBatchHeldOrExpired(t *testing.T) {
	r := newBatchRig(t)
	a := r.approved(t, 1, "shared", "1=a")
	r.approved(t, 2, "shared", "8=b")
	r.gate(t, "")
	batch := r.batchPR()
	batch.Labels = []Label{{r.a.cfg.Labels.Hold}}
	r.gate(t, "success")
	if batch.Merged || a.Merged {
		t.Fatal("a held batch freezes merging")
	}
	batch.Labels = nil
	ttl := batchTTL
	batchTTL = -time.Second
	t.Cleanup(func() { batchTTL = ttl })
	r.gate(t, "pending")
	r.gate(t, "")
	if batch.State != "closed" || !a.Merged {
		t.Fatalf("expired: its PRs merge one at a time: %v", r.fk.writes)
	}
}

func TestBatchOffOrNotAllowed(t *testing.T) {
	for name, set := range map[string]func(r *batchRig){
		"off":              func(r *batchRig) { r.a.cfg.Governor.BatchSize = 0 },
		"no merge commits": func(r *batchRig) { r.fk.noMergeCommit = true },
	} {
		t.Run(name, func(t *testing.T) {
			r := newBatchRig(t)
			a := r.approved(t, 1, "shared", "1=a")
			r.approved(t, 2, "shared", "8=b")
			set(r)
			r.gate(t, "")
			if r.batchPR() != nil || !a.Merged {
				t.Fatalf("writes %v", r.fk.writes)
			}
		})
	}
}

// A check that fails on the batch PR alone does not blame the PR.
func TestBatchRedOnTheSameTreeDoesNotBlame(t *testing.T) {
	r := newBatchRig(t)
	a := r.approved(t, 1, "shared", "1=a")
	b := r.approved(t, 2, "shared", "8=b")
	r.gate(t, "")
	r.gate(t, "failure") // split
	r.gate(t, "failure") // #1 alone, on the tree it passed
	r.gate(t, "")
	if got := r.bead(t, 1); got.Verdict != "APPROVE" || !a.Merged && !b.Merged {
		t.Fatalf("#1: %+v; writes %v", got, r.fk.writes)
	}
}
