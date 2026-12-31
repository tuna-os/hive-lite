package main

// A run's checkout inside a submodule is recorded nowhere but in the repository
// that scrubWorktree removes. That repository is the agent's, so its commit is
// read as plain files: git never runs in it.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
)

// allSubmodules makes a diff of the index or of commits show submodule moves,
// which worktreeGitConfig and a .gitmodules file would hide. Such a diff does
// not look into the worktree.
const allSubmodules = "--ignore-submodules=none"

// submoduleHeads maps a worktree to what the scrubs found below it: the path of
// each repository and its HEAD's commit, or "" when that cannot be read.
var submoduleHeads sync.Map

var commitIDRE = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// noteSubmoduleHead keeps the HEAD of the repository at dotGit, below dir.
func noteSubmoduleHead(dir, gitDir, dotGit string) {
	rel, err := filepath.Rel(dir, filepath.Dir(dotGit))
	if err != nil {
		return
	}
	heads := map[string]string{}
	if v, ok := submoduleHeads.Load(dir); ok {
		heads = maps.Clone(v.(map[string]string))
	}
	heads[filepath.ToSlash(rel)] = readHead(dotGit, dir, gitDir)
	submoduleHeads.Store(dir, heads)
}

// readHead returns the commit of the repository at dotGit, reading nothing
// outside roots.
func readHead(dotGit string, roots ...string) string {
	repo := dotGit
	if fi, err := os.Lstat(dotGit); err != nil {
		return ""
	} else if !fi.IsDir() {
		gd, ok := strings.CutPrefix(readWithin(dotGit, roots), "gitdir: ")
		if !ok {
			return ""
		}
		if repo = gd; !filepath.IsAbs(gd) {
			repo = filepath.Join(filepath.Dir(dotGit), gd)
		}
	}
	head := readWithin(filepath.Join(repo, "HEAD"), roots)
	if ref, ok := strings.CutPrefix(head, "ref: "); ok {
		if !strings.HasPrefix(ref, "refs/") || !filepath.IsLocal(ref) {
			return ""
		}
		if head = readWithin(filepath.Join(repo, ref), roots); head == "" {
			for line := range strings.Lines(readWithin(filepath.Join(repo, "packed-refs"), roots)) {
				if id, name, _ := strings.Cut(strings.TrimSpace(line), " "); name == ref {
					head = id
				}
			}
		}
	}
	if !commitIDRE.MatchString(head) {
		return ""
	}
	return head
}

// readWithin returns the trimmed content of the regular file at path, or ""
// when it is not below one of roots. No symlink leads out of a root.
func readWithin(path string, roots []string) string {
	for _, dir := range roots {
		rel, err := filepath.Rel(dir, path)
		if err != nil || !filepath.IsLocal(rel) {
			continue
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			return ""
		}
		defer root.Close()
		// A named pipe must not block the daemon.
		f, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			return ""
		}
		defer f.Close()
		if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
			return ""
		}
		b, err := io.ReadAll(io.LimitReader(f, 1<<20))
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(b))
	}
	return ""
}

// noteMerged keeps the submodule commits that the index holds after git merged
// alone: a run starts from these, not from those of w.Base. A submodule in
// conflict has none. Where the index cannot be listed, none is kept, and a
// checkout that differs from the index is then refused.
func (w *Worktree) noteMerged(ctx context.Context) {
	w.merged = map[string]string{}
	out, err := w.g.run(ctx, w.Dir, "ls-files", "-s", "-z")
	if err != nil {
		return
	}
	for _, entry := range strings.Split(out, "\x00") {
		meta, path, _ := strings.Cut(entry, "\t")
		if f := strings.Fields(meta); len(f) == 3 && f[0] == "160000" && f[2] == "0" {
			w.merged[path] = f[1]
		}
	}
}

// startCommit returns the commit that the index held for the submodule at path
// before the run, or "" when it held none.
func (w *Worktree) startCommit(ctx context.Context, path string) (string, error) {
	if w.mergeParent != "" {
		return w.merged[path], nil
	}
	commit, _, err := w.gitlink(ctx, path, "ls-tree", "-z", w.Base, "--")
	return commit, err
}

// recordSubmodules stages the submodule moves that a run made by a checkout
// alone. A move that the run staged is not overruled. A submodule in conflict is
// resolved by the checkout inside it, and refused without one. It must run
// before stage: git add fails on such a submodule, or leaves it unmerged.
func (w *Worktree) recordSubmodules(ctx context.Context) error {
	heads := map[string]string{}
	if v, ok := submoduleHeads.LoadAndDelete(filepath.Clean(w.Dir)); ok {
		heads = maps.Clone(v.(map[string]string))
	}
	unmerged, err := w.g.run(ctx, w.Dir, "ls-files", "-u", "-z")
	if err != nil {
		return errors.Join(errors.New("list submodules"), err)
	}
	for _, entry := range strings.Split(unmerged, "\x00") {
		meta, path, _ := strings.Cut(entry, "\t")
		if _, noted := heads[path]; noted || !strings.HasPrefix(meta, "160000 ") {
			continue
		}
		// Without its directory, git add records the removal.
		if fi, err := os.Lstat(filepath.Join(w.Dir, path)); err == nil && fi.IsDir() {
			heads[path] = ""
		}
	}
	for _, path := range slices.Sorted(maps.Keys(heads)) {
		head := heads[path]
		index, conflicted, err := w.gitlink(ctx, path, "ls-files", "-s", "-z", "--")
		if err != nil {
			return err
		}
		start, err := w.startCommit(ctx, path)
		if err != nil {
			return err
		}
		// A merge may have removed what w.Base holds: a checkout then adds it.
		base, _, err := w.gitlink(ctx, path, "ls-tree", "-z", w.Base, "--")
		if err != nil {
			return err
		}
		// Not a submodule, or a checkout that moved nothing.
		if !conflicted && (index == "" && start == "" && base == "" || head != "" && (head == index || head == start)) {
			continue
		}
		how := recordAdvice(path)
		switch {
		case conflicted && head == "":
			return refusedChange{fmt.Errorf("submodule %s is in a merge conflict, and no checkout inside it gives its commit; %s", path, how)}
		case head == "" && index != start:
		case head == "":
			return refusedChange{fmt.Errorf("submodule %s: the commit of the checkout inside it cannot be read; %s", path, how)}
		case !conflicted && index != start:
			return refusedChange{fmt.Errorf("submodule %s is checked out at %s, but another commit (%q) is staged; %s", path, head, index, how)}
		default:
			if _, err := w.g.run(ctx, w.Dir, "update-index", "--add", "--cacheinfo", "160000,"+head+","+path); err != nil {
				return err
			}
		}
	}
	return nil
}

// recordAdvice says how a run records a move of the submodule at path. The
// podman and kube sandboxes mount the index read-only, so the first way writes
// only the worktree.
func recordAdvice(path string) string {
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
	dir := quote(path)
	return fmt.Sprintf("record the move by leaving a repository at the submodule's path whose HEAD is the commit, with `rm -rf %s/.git && git init -q %s && echo <commit> > %s/.git/HEAD` (a clone there with that commit checked out works too). Where the index is writable, `git update-index --cacheinfo %s` also records it. A staged commit and a checkout must agree",
		dir, dir, dir, quote("160000,<commit>,"+path))
}

// gitlink returns the commit that the listing by args records for the submodule
// at path, or "" when path is none there. conflicted says that the listing is of
// an index that holds the submodule unmerged: then there is no one commit.
func (w *Worktree) gitlink(ctx context.Context, path string, args ...string) (commit string, conflicted bool, err error) {
	out, err := w.g.run(ctx, w.Dir, append(append([]string{"--literal-pathspecs"}, args...), path)...)
	if err != nil {
		return "", false, errors.Join(errors.New("list submodules"), err)
	}
	for _, entry := range strings.Split(out, "\x00") {
		meta, name, _ := strings.Cut(entry, "\t")
		f := strings.Fields(meta)
		if name != path || len(f) != 3 || f[0] != "160000" {
			continue
		}
		if f[1] == "commit" { // ls-tree: mode, type, commit
			return f[2], false, nil
		}
		if f[2] != "0" { // ls-files: mode, commit, stage
			return "", true, nil
		}
		return f[1], false, nil
	}
	return "", false, nil
}
