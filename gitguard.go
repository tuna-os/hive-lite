package main

// An agent writes freely in its worktree, so nothing the daemon later does on
// the host may take instructions from it: not which repository it is, not which
// programs git runs.

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// pinnedGitDirs maps a worktree to the git directory it had when the daemon
// created it, before any agent ran there.
var pinnedGitDirs sync.Map

// worktreeGitConfig turns off the settings that make git start a program or
// look into a repository inside the worktree.
var worktreeGitConfig = []string{"-c", "core.fsmonitor=false", "-c", "core.hooksPath=" + os.DevNull, "-c", "diff.ignoreSubmodules=all"}

func pinGitDir(dir string) error {
	gd := readGitDir(dir)
	if gd == "" {
		return fmt.Errorf("%s is not a linked worktree", dir)
	}
	pinnedGitDirs.Store(filepath.Clean(dir), gd)
	return nil
}

func unpinGitDir(dir string) {
	pinnedGitDirs.Delete(filepath.Clean(dir))
	submoduleHeads.Delete(filepath.Clean(dir))
}

func pinnedGitDir(dir string) (string, bool) {
	v, ok := pinnedGitDirs.Load(filepath.Clean(dir))
	if !ok {
		return "", false
	}
	return v.(string), true
}

func readGitDir(dir string) string {
	b, err := os.ReadFile(filepath.Join(dir, ".git"))
	if err != nil {
		return ""
	}
	gd, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "gitdir: ")
	if !ok || !filepath.IsAbs(gd) {
		return ""
	}
	return gd
}

// scrubWorktree removes what an agent may have left to speak for git: it puts
// the worktree's own .git file back and removes every repository below it.
// A directory that the daemon did not check out is left alone.
func scrubWorktree(dir string) error {
	gd, ok := pinnedGitDir(dir)
	if !ok {
		return nil
	}
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	top := filepath.Join(filepath.Clean(dir), ".git")
	err := filepath.WalkDir(filepath.Clean(dir), func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			// git, running as the same user, cannot enter it either.
			if errors.Is(err, fs.ErrPermission) || errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if !strings.EqualFold(d.Name(), ".git") || p == top {
			return nil
		}
		noteSubmoduleHead(filepath.Clean(dir), gd, p)
		if err := removeTree(p); err != nil {
			return err
		}
		if d.IsDir() {
			return fs.SkipDir
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("remove repositories left in %s: %w", dir, err)
	}
	if fi, err := os.Lstat(top); err != nil || !fi.Mode().IsRegular() || readGitDir(dir) != gd {
		if err := removeTree(top); err != nil {
			return fmt.Errorf("restore %s: %w", top, err)
		}
		if err := os.WriteFile(top, []byte("gitdir: "+gd+"\n"), 0o644); err != nil {
			return fmt.Errorf("restore %s: %w", top, err)
		}
	}
	return nil
}
