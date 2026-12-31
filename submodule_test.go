package main

import (
	"context"
	"errors"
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
				!strings.Contains(err.Error(), "submodule sub") || !strings.Contains(err.Error(), "git update-index --cacheinfo") {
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
