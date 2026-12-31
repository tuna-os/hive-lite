package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var (
	oldSub = strings.Repeat("1", 40)
	newSub = strings.Repeat("2", 40)
	thrSub = strings.Repeat("3", 40)
)

// submoduleTree checks out a worktree whose base holds the gitlink sub at oldSub.
func submoduleTree(t *testing.T) (*rig, *Worktree) {
	t.Helper()
	r := newRig(t, "auto-merge")
	seed := filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(r.remote))), "seed")
	// The repository's own wish to hide the submodule must not hide it from the daemon.
	os.WriteFile(filepath.Join(seed, ".gitmodules"), []byte("[submodule \"sub\"]\n\tpath = sub\n\turl = ../sub\n\tignore = all\n"), 0o644)
	sh(t, seed, "git", "add", ".gitmodules")
	sh(t, seed, "git", "update-index", "--add", "--cacheinfo", "160000,"+oldSub+",sub")
	sh(t, seed, "git", "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "sub")
	sh(t, seed, "git", "push", "-q", r.remote, "main")
	wt, err := r.a.roles.git.Checkout(context.Background(), "o/r", "main", "sub")
	if err != nil {
		t.Fatal(err)
	}
	return r, wt
}

func stageSub(t *testing.T, wt *Worktree, sha string) {
	t.Helper()
	if _, err := wt.g.run(context.Background(), wt.Dir, "update-index", "--cacheinfo", "160000,"+sha+",sub"); err != nil {
		t.Fatal(err)
	}
}

// checkoutSub leaves a repository at sub whose HEAD is sha, as a checkout inside
// the submodule does, and scrubs the worktree as the end of a run does.
func checkoutSub(t *testing.T, wt *Worktree, files map[string]string) {
	t.Helper()
	for name, content := range files {
		p := filepath.Join(wt.Dir, "sub", name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := scrubWorktree(wt.Dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(wt.Dir, "sub", ".git")); err == nil {
		t.Fatal("the repository in the submodule survived")
	}
}

func committedSub(t *testing.T, wt *Worktree) string {
	t.Helper()
	ctx := context.Background()
	if err := wt.Commit(ctx, "bump"); err != nil {
		t.Fatal(err)
	}
	out, err := wt.g.run(ctx, wt.Dir, "rev-parse", "HEAD:sub")
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(out)
}

func TestStagedSubmoduleBumpIsAccepted(t *testing.T) {
	_, wt := submoduleTree(t)
	stageSub(t, wt, newSub)
	files, err := wt.Accept(context.Background(), nil)
	if err != nil || strings.Join(files, " ") != "sub" {
		t.Fatalf("Accept = %v, %v; want sub", files, err)
	}
	if got := committedSub(t, wt); got != newSub {
		t.Fatalf("committed %s, want %s", got, newSub)
	}
}

func TestSubmoduleUnderDeniedPathIsRefused(t *testing.T) {
	for _, deny := range []string{"sub", "sub/"} {
		t.Run(deny, func(t *testing.T) {
			_, wt := submoduleTree(t)
			stageSub(t, wt, newSub)
			os.WriteFile(filepath.Join(wt.Dir, "other"), []byte("x\n"), 0o644)
			_, err := wt.Accept(context.Background(), []string{deny})
			if err == nil || !strings.Contains(err.Error(), "denied path: sub") {
				t.Fatalf("Accept = %v; want a denied path", err)
			}
		})
	}
}

func TestSubmoduleBumpShowsInDiffs(t *testing.T) {
	_, wt := submoduleTree(t)
	ctx := context.Background()
	stageSub(t, wt, newSub)
	os.WriteFile(filepath.Join(wt.Dir, "other"), []byte("x\n"), 0o644)
	if _, err := wt.Accept(ctx, nil); err != nil {
		t.Fatal(err)
	}
	staged := wt.Diff(ctx)
	committedSub(t, wt)
	ranged, _ := wt.RangeDiff(ctx, "main")
	for name, d := range map[string]string{"Diff": staged, "RangeDiff": ranged} {
		if !strings.Contains(d, "-Subproject commit "+oldSub) || !strings.Contains(d, "+Subproject commit "+newSub) {
			t.Errorf("%s does not show the submodule bump:\n%s", name, d)
		}
	}
}

func TestSubmoduleCheckoutSurvivesTheScrub(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"detached":   {".git/HEAD": newSub + "\n"},
		"branch":     {".git/HEAD": "ref: refs/heads/x\n", ".git/refs/heads/x": newSub + "\n"},
		"packed ref": {".git/HEAD": "ref: refs/heads/x\n", ".git/packed-refs": "# pack-refs\n" + newSub + " refs/heads/x\n"},
		"gitfile":    {".git": "gitdir: meta\n", "meta/HEAD": newSub + "\n"},
	} {
		t.Run(name, func(t *testing.T) {
			_, wt := submoduleTree(t)
			checkoutSub(t, wt, files)
			got, err := wt.Accept(context.Background(), nil)
			if err != nil || !strings.Contains(" "+strings.Join(got, " ")+" ", " sub ") {
				t.Fatalf("Accept = %v, %v; want sub", got, err)
			}
			if got := committedSub(t, wt); got != newSub {
				t.Fatalf("committed %s, want %s", got, newSub)
			}
		})
	}
}

func TestSubmoduleCheckoutIsCheckedAgainstDeniedPaths(t *testing.T) {
	_, wt := submoduleTree(t)
	checkoutSub(t, wt, map[string]string{".git/HEAD": newSub + "\n"})
	if _, err := wt.Accept(context.Background(), []string{"sub"}); err == nil || !strings.Contains(err.Error(), "denied path: sub") {
		t.Fatalf("Accept = %v; want a denied path", err)
	}
}

func TestSubmoduleCheckoutThatCannotBeRecordedIsRefused(t *testing.T) {
	outside := t.TempDir()
	os.WriteFile(filepath.Join(outside, "HEAD"), []byte(newSub+"\n"), 0o644)
	for name, c := range map[string]struct {
		staged string
		files  map[string]string
	}{
		"no commit id":          {files: map[string]string{".git/HEAD": "--upload-pack=x\n"}},
		"ref outside":           {files: map[string]string{".git/HEAD": "ref: ../../x\n"}},
		"git dir outside":       {files: map[string]string{".git": "gitdir: " + outside + "\n"}},
		"disagrees with staged": {staged: thrSub, files: map[string]string{".git/HEAD": newSub + "\n"}},
	} {
		t.Run(name, func(t *testing.T) {
			_, wt := submoduleTree(t)
			if c.staged != "" {
				stageSub(t, wt, c.staged)
			}
			checkoutSub(t, wt, c.files)
			_, err := wt.Accept(context.Background(), nil)
			var refused refusedChange
			if !errors.As(err, &refused) || errors.Is(err, errNoChange) ||
				!strings.Contains(err.Error(), "submodule sub") || !namesBothWays(err.Error()) {
				t.Fatalf("Accept = %v; want a refusal that names the submodule", err)
			}
		})
	}
}

func TestSubmoduleCheckoutThatMovesNothingIsIgnored(t *testing.T) {
	_, wt := submoduleTree(t)
	ctx := context.Background()
	// Initialised at the recorded commit.
	checkoutSub(t, wt, map[string]string{".git/HEAD": oldSub + "\n"})
	if _, err := wt.Accept(ctx, nil); !errors.Is(err, errNoChange) {
		t.Fatalf("Accept = %v; want no change", err)
	}
	// A staged move wins over a checkout that was left behind.
	stageSub(t, wt, newSub)
	checkoutSub(t, wt, map[string]string{".git/HEAD": oldSub + "\n"})
	if _, err := wt.Accept(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if got := committedSub(t, wt); got != newSub {
		t.Fatalf("committed %s, want %s", got, newSub)
	}
}

func TestResetForgetsASubmoduleCheckout(t *testing.T) {
	_, wt := submoduleTree(t)
	ctx := context.Background()
	checkoutSub(t, wt, map[string]string{".git/HEAD": newSub + "\n"})
	wt.Reset(ctx)
	if _, err := wt.Accept(ctx, nil); !errors.Is(err, errNoChange) {
		t.Fatalf("Accept = %v; want no change", err)
	}
}

// conflictedSubmodule merges a branch that moved sub elsewhere than the
// worktree's base did, which git leaves to the agent.
func conflictedSubmodule(t *testing.T, ignore bool) *Worktree {
	t.Helper()
	_, wt := submoduleTree(t)
	ctx := context.Background()
	git := func(args ...string) {
		t.Helper()
		if _, err := wt.g.run(ctx, wt.Dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	if !ignore {
		os.WriteFile(filepath.Join(wt.Dir, ".gitmodules"), []byte("[submodule \"sub\"]\n\tpath = sub\n\turl = ../sub\n"), 0o644)
		git("commit", "-qam", "show sub")
	}
	start := wt.Head(ctx)
	stageSub(t, wt, thrSub)
	git("commit", "-qm", "theirs")
	git("update-ref", "refs/heads/moved", "HEAD")
	git("reset", "-q", "--hard", start)
	stageSub(t, wt, newSub)
	git("commit", "-qm", "ours")
	wt.Base = wt.Head(ctx)
	os.MkdirAll(filepath.Join(wt.Dir, "sub"), 0o755)
	conflicts, err := wt.MergeIn(ctx, "moved")
	if err != nil || strings.Join(conflicts, " ") != "sub" {
		t.Fatalf("MergeIn = %v, %v; want a conflict in sub", conflicts, err)
	}
	return wt
}

func TestConflictedSubmodule(t *testing.T) {
	resolved := strings.Repeat("4", 40)
	for _, ignore := range []bool{true, false} {
		for name, head := range map[string]string{"another commit": resolved, "ours": newSub, "theirs": thrSub} {
			t.Run(fmt.Sprintf("checkout of %s, ignore=%v", name, ignore), func(t *testing.T) {
				wt := conflictedSubmodule(t, ignore)
				checkoutSub(t, wt, map[string]string{".git/HEAD": head + "\n"})
				if _, err := wt.Accept(context.Background(), nil); err != nil {
					t.Fatal(err)
				}
				if got := committedSub(t, wt); got != head {
					t.Fatalf("committed %s, want %s", got, head)
				}
			})
		}
		for name, files := range map[string]map[string]string{
			"left alone":          nil,
			"unreadable checkout": {".git/HEAD": "x\n"},
		} {
			t.Run(fmt.Sprintf("%s, ignore=%v", name, ignore), func(t *testing.T) {
				wt := conflictedSubmodule(t, ignore)
				if files != nil {
					checkoutSub(t, wt, files)
				}
				_, err := wt.Accept(context.Background(), nil)
				var refused refusedChange
				if !errors.As(err, &refused) || errors.Is(err, errNoChange) ||
					!strings.Contains(err.Error(), "submodule sub") || !namesBothWays(err.Error()) {
					t.Fatalf("Accept = %v; want a refusal that names the submodule", err)
				}
			})
		}
	}
	t.Run("removed", func(t *testing.T) {
		wt := conflictedSubmodule(t, true)
		os.RemoveAll(filepath.Join(wt.Dir, "sub"))
		if files, err := wt.Accept(context.Background(), nil); err != nil || strings.Join(files, " ") != "sub" {
			t.Fatalf("Accept = %v, %v; want sub", files, err)
		}
	})
}

func showsBump(text string) bool {
	return strings.Contains(text, "-Subproject commit "+oldSub) && strings.Contains(text, "+Subproject commit "+newSub)
}

func TestSubmoduleBumpIsInTheUnpushedFix(t *testing.T) {
	for _, merging := range []bool{false, true} {
		t.Run(fmt.Sprintf("merging=%v", merging), func(t *testing.T) {
			_, wt := submoduleTree(t)
			ctx := context.Background()
			parent := wt.Head(ctx)
			if merging {
				// A base that moved on, merged with the bump on top.
				if _, err := wt.g.run(ctx, wt.Dir, "commit", "-q", "--allow-empty", "-m", "theirs"); err != nil {
					t.Fatal(err)
				}
				wt.g.run(ctx, wt.Dir, "update-ref", "refs/heads/moved", "HEAD")
				wt.g.run(ctx, wt.Dir, "reset", "-q", "--hard", parent)
				wt.g.run(ctx, wt.Dir, "commit", "-q", "--allow-empty", "-m", "ours")
				wt.Base = wt.Head(ctx)
				if _, err := wt.MergeIn(ctx, "moved"); err != nil {
					t.Fatal(err)
				}
			}
			stageSub(t, wt, newSub)
			if err := wt.Commit(ctx, "bump"); err != nil {
				t.Fatal(err)
			}
			if fix := wt.roundFix(ctx, "bead", parent, merging); !showsBump(fix) {
				t.Fatalf("roundFix does not show the submodule bump:\n%s", fix)
			}
		})
	}
}

func TestSubmoduleBumpIsKeptOfAStoppedRun(t *testing.T) {
	for name, leave := range map[string]func(*testing.T, *Worktree){
		"staged": func(t *testing.T, wt *Worktree) { stageSub(t, wt, newSub) },
		"checkout": func(t *testing.T, wt *Worktree) {
			checkoutSub(t, wt, map[string]string{".git/HEAD": newSub + "\n"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, wt := submoduleTree(t)
			ctx := context.Background()
			leave(t, wt)
			b := &Bead{ID: "o/r#1"}
			r.a.roles.keepUnfinished(ctx, b, wt, "")
			wt.Reset(ctx)
			note, err := r.a.roles.unfinishedNote(ctx, b, wt, "")
			if err != nil || !showsBump(note) {
				t.Fatalf("unfinishedNote = %q, %v; want the submodule bump", note, err)
			}
		})
	}
}

func TestSecurityScanShowsASubmoduleBump(t *testing.T) {
	_, wt := submoduleTree(t)
	ctx := context.Background()
	since := wt.Head(ctx)
	stageSub(t, wt, newSub)
	committedSub(t, wt)
	text, ok, err := (&SecurityScan{}).change(ctx, wt, since)
	if err != nil || !ok || !showsBump(text) || !strings.Contains(text, "M\tsub") {
		t.Fatalf("change = %q, %v, %v; want the submodule bump", text, ok, err)
	}
}

// namesBothWays says whether a refusal gives the way that works where the index
// is read-only, beside the one that writes it.
func namesBothWays(text string) bool {
	return strings.Contains(text, "git init -q 'sub' && echo <commit> > 'sub'/.git/HEAD") &&
		strings.Contains(text, "git update-index --cacheinfo")
}

// The podman and kube sandboxes mount the git directory, and so the index,
// read-only: the advice of a refusal must work there.
func TestSubmoduleAdviceWorksWithAReadOnlyIndex(t *testing.T) {
	_, wt := submoduleTree(t)
	ctx := context.Background()
	checkoutSub(t, wt, map[string]string{".git": "gitdir: " + t.TempDir() + "\n"})
	_, err := wt.Accept(ctx, nil)
	if err == nil {
		t.Fatal("Accept of an unreadable checkout succeeded")
	}
	_, advice, _ := strings.Cut(err.Error(), "`")
	advice, _, ok := strings.Cut(advice, "`")
	if !ok {
		t.Fatalf("no command in %q", err)
	}
	wt.Reset(ctx)
	gd, _ := pinnedGitDir(wt.Dir)
	if err := os.Chmod(gd, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(gd, 0o700)
	sh(t, wt.Dir, "sh", "-c", strings.ReplaceAll(advice, "<commit>", newSub))
	if err := scrubWorktree(wt.Dir); err != nil {
		t.Fatal(err)
	}
	os.Chmod(gd, 0o700)
	if _, err := wt.Accept(ctx, nil); err != nil {
		t.Fatalf("Accept after %q = %v", advice, err)
	}
	if got := committedSub(t, wt); got != newSub {
		t.Fatalf("committed %s, want %s", got, newSub)
	}
}

// mergedSubmodule merges a branch that moved sub to thrSub, which git does
// alone, and that conflicts only in the file f.
func mergedSubmodule(t *testing.T) *Worktree {
	t.Helper()
	_, wt := submoduleTree(t)
	ctx := context.Background()
	git := func(args ...string) {
		t.Helper()
		if _, err := wt.g.run(ctx, wt.Dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(content string) {
		os.WriteFile(filepath.Join(wt.Dir, "f"), []byte(content), 0o644)
		git("add", "f")
		git("commit", "-qm", content)
	}
	start := wt.Head(ctx)
	stageSub(t, wt, thrSub)
	commit("theirs\n")
	git("update-ref", "refs/heads/moved", "HEAD")
	git("reset", "-q", "--hard", start)
	commit("ours\n")
	wt.Base = wt.Head(ctx)
	os.MkdirAll(filepath.Join(wt.Dir, "sub"), 0o755)
	conflicts, err := wt.MergeIn(ctx, "moved")
	if err != nil || strings.Join(conflicts, " ") != "f" {
		t.Fatalf("MergeIn = %v, %v; want a conflict in f", conflicts, err)
	}
	return wt
}

func TestSubmoduleThatGitMerged(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct{ staged, head, want string }{
		"checkout of the PR's side":    {head: oldSub, want: oldSub},
		"checkout of another commit":   {head: newSub, want: newSub},
		"checkout of the merged":       {head: thrSub, want: thrSub},
		"staged, stale checkout stays": {staged: newSub, head: thrSub, want: newSub},
	} {
		// A retry works on the merge that Reset makes again.
		for _, reset := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, reset=%v", name, reset), func(t *testing.T) {
				wt := mergedSubmodule(t)
				if reset {
					wt.Reset(ctx)
				}
				os.WriteFile(filepath.Join(wt.Dir, "f"), []byte("both\n"), 0o644)
				if c.staged != "" {
					stageSub(t, wt, c.staged)
				}
				checkoutSub(t, wt, map[string]string{".git/HEAD": c.head + "\n"})
				if _, err := wt.Accept(ctx, nil); err != nil {
					t.Fatal(err)
				}
				if got := committedSub(t, wt); got != c.want {
					t.Fatalf("committed %s, want %s", got, c.want)
				}
			})
		}
	}
	// Taking the base branch's move out is a change under a denied path.
	t.Run("denied", func(t *testing.T) {
		wt := mergedSubmodule(t)
		os.WriteFile(filepath.Join(wt.Dir, "f"), []byte("both\n"), 0o644)
		checkoutSub(t, wt, map[string]string{".git/HEAD": oldSub + "\n"})
		if _, err := wt.Accept(ctx, []string{"sub"}); err == nil || !strings.Contains(err.Error(), "denied path: sub") {
			t.Fatalf("Accept = %v; want a denied path", err)
		}
	})
}

// The base branch removed sub: a checkout there puts it back.
func TestSubmoduleThatTheMergeRemoved(t *testing.T) {
	for name, head := range map[string]string{"the PR's side": oldSub, "another commit": newSub} {
		t.Run(name, func(t *testing.T) {
			_, wt := submoduleTree(t)
			ctx := context.Background()
			git := func(args ...string) {
				t.Helper()
				if _, err := wt.g.run(ctx, wt.Dir, args...); err != nil {
					t.Fatal(err)
				}
			}
			start := wt.Head(ctx)
			git("rm", "-q", "--cached", "sub")
			git("commit", "-qm", "theirs")
			git("update-ref", "refs/heads/moved", "HEAD")
			git("reset", "-q", "--hard", start)
			git("commit", "-q", "--allow-empty", "-m", "ours")
			wt.Base = wt.Head(ctx)
			if _, err := wt.MergeIn(ctx, "moved"); err != nil {
				t.Fatal(err)
			}
			checkoutSub(t, wt, map[string]string{".git/HEAD": head + "\n"})
			if _, err := wt.Accept(ctx, nil); err != nil {
				t.Fatal(err)
			}
			if got := committedSub(t, wt); got != head {
				t.Fatalf("committed %s, want %s", got, head)
			}
		})
	}
}
