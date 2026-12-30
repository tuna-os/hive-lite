package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// hostileRepo makes dir a repository whose settings would create marker when git reads them.
func hostileRepo(t *testing.T, dir, marker string) {
	t.Helper()
	sh(t, dir, "git", "init", "-q")
	touch := "touch " + marker + "; false"
	sh(t, dir, "git", "config", "core.fsmonitor", touch)
	sh(t, dir, "git", "config", "filter.x.clean", touch)
	sh(t, dir, "git", "config", "filter.x.process", "")
	for _, h := range []string{"pre-commit", "post-commit", "post-merge", "post-checkout"} {
		if err := os.WriteFile(filepath.Join(dir, ".git", "hooks", h), []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAgentGitMetadataIsNeverRunOnTheHost(t *testing.T) {
	r := newRig(t, "auto-merge")
	ctx := context.Background()
	wt, err := r.a.roles.git.Checkout(ctx, "o/r", "main", "guard")
	if err != nil {
		t.Fatal(err)
	}
	mirrorCommon := gitCommonDir(wt.Dir)
	marker := filepath.Join(t.TempDir(), "ran")

	// The agent replaces the worktree's .git, and leaves a repository below it.
	if err := os.Remove(filepath.Join(wt.Dir, ".git")); err != nil {
		t.Fatal(err)
	}
	hostileRepo(t, wt.Dir, marker)
	nested := filepath.Join(wt.Dir, "nested")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	hostileRepo(t, nested, marker)
	os.WriteFile(filepath.Join(nested, ".gitattributes"), []byte("* filter=x\n"), 0o644)
	os.WriteFile(filepath.Join(nested, "f"), []byte("a\n"), 0o644)
	sh(t, nested, "git", "-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null", "-c", "filter.x.clean=cat",
		"-c", "user.name=a", "-c", "user.email=a@b", "commit", "-q", "--allow-empty", "-m", "n")
	os.Remove(marker)

	if got := gitCommonDir(wt.Dir); got != mirrorCommon {
		t.Fatalf("the agent chose the directory to mount: %q, want %q", got, mirrorCommon)
	}
	if err := scrubWorktree(wt.Dir); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "-A"}, {"status", "--porcelain"}, {"diff", "--cached", wt.Base}, {"commit", "-q", "--allow-empty", "-m", "c"}} {
		if _, err := r.a.roles.git.run(ctx, wt.Dir, args...); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the daemon ran a command the agent configured")
	}
	if _, err := os.Lstat(filepath.Join(nested, ".git")); err == nil {
		t.Fatal("a repository left below the worktree survived")
	}
	if fi, err := os.Lstat(filepath.Join(wt.Dir, ".git")); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf(".git was not restored: %v %v", fi, err)
	}
}

// Without the scrub, as when a killed container is still writing, the pinned
// repository and settings alone must hold.
func TestAReplacedGitDirIsIgnored(t *testing.T) {
	r := newRig(t, "auto-merge")
	ctx := context.Background()
	wt, err := r.a.roles.git.Checkout(ctx, "o/r", "main", "guard2")
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "ran")
	os.Remove(filepath.Join(wt.Dir, ".git"))
	hostileRepo(t, wt.Dir, marker)
	os.Remove(marker)
	os.WriteFile(filepath.Join(wt.Dir, "new"), []byte("x\n"), 0o644)
	for _, args := range [][]string{{"add", "-A"}, {"commit", "-q", "-m", "c"}} {
		if _, err := r.a.roles.git.run(ctx, wt.Dir, args...); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the daemon ran a command the agent configured")
	}
	if got := sh(t, wt.mirror, "git", "worktree", "list"); got == "" {
		t.Fatal("no worktrees")
	}
}
