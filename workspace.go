package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

type Git struct {
	cfg *Config
	gh  *GH
	mu  sync.Map
}

var errNoChange = errors.New("the agent made no change")

func (g *Git) command(ctx context.Context, dir string, args ...string) (*exec.Cmd, error) {
	pre := []string{"-c", "safe.directory=*", "-c", "user.name=" + g.cfg.Commit.Name, "-c", "user.email=" + g.cfg.Commit.Email}
	if args[0] == "fetch" || args[0] == "push" || args[0] == "clone" || args[0] == "ls-remote" {
		var owner string
		for _, a := range args {
			if repo, ok := strings.CutPrefix(a, g.cfg.Forge.GitURL+"/"); ok {
				owner, _, _ = strings.Cut(repo, "/")
			}
		}
		tok, err := g.gh.TokenFor(ctx, owner)
		if err != nil {
			return nil, err
		}
		pre = append(pre, "-c", "http.extraheader=AUTHORIZATION: basic "+base64.StdEncoding.EncodeToString([]byte("x-access-token:"+tok)))
	}
	gitDir, worktree := pinnedGitDir(dir)
	if worktree {
		pre = append(pre, worktreeGitConfig...)
	}
	cmd := exec.CommandContext(ctx, "git", append(pre, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if worktree {
		cmd.Env = append(cmd.Env, "GIT_DIR="+gitDir, "GIT_WORK_TREE="+dir)
	}
	return cmd, nil
}

func (g *Git) run(ctx context.Context, dir string, args ...string) (string, error) {
	cmd, err := g.command(ctx, dir, args...)
	if err != nil {
		return "", err
	}
	b, err := cmd.CombinedOutput()
	if err != nil {
		err = fmt.Errorf("git %s: %v: %s", args[0], err, tail(strings.TrimSpace(string(b)), 400))
		if args[0] == "fetch" || args[0] == "push" || args[0] == "clone" {
			err = pushErr(err, string(b))
		}
		return string(b), err
	}
	return string(b), nil
}

const headFileSize = "8m"

const emptyTree = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

func (g *Git) runHead(ctx context.Context, dir string, limit int, args ...string) (out string, cut bool, err error) {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	cmd, err := g.command(ctx, dir, append([]string{"-c", "core.bigFileThreshold=" + headFileSize}, args...)...)
	if err != nil {
		return "", false, err
	}
	cmd.Env = append(cmd.Env, "GIT_ATTR_SOURCE="+emptyTree)
	var stderr tailBuf
	cmd.Stderr = &stderr
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return "", false, err
	}
	if err := cmd.Start(); err != nil {
		return "", false, fmt.Errorf("git %s: %w", args[0], err)
	}
	b, readErr := io.ReadAll(io.LimitReader(pipe, int64(limit)+1))
	if cut = len(b) > limit; cut || readErr != nil {
		stop()
	}
	err = cmd.Wait()
	if cut {
		return string(b[:limit]), true, nil
	}
	if err = errors.Join(readErr, err); err != nil {
		return "", false, fmt.Errorf("git %s: %w: %s", args[0], err, tail(strings.TrimSpace(stderr.String()), 400))
	}
	return string(b), false, nil
}

var netDownRE = regexp.MustCompile(`unable to access .*(Connection timed out|Could not resolve host|Failed to connect|Connection refused|Operation timed out)`)

var pushQueuedRE = regexp.MustCompile(`(?i)added to a merge queue|queued for merging cannot be updated`)

var pushMovedRE = regexp.MustCompile(`(?m)^\s*! \[rejected\].*\((non-fast-forward|fetch first)\)`)

var errHeadMoved = errors.New("the branch moved during the run")

func pushErr(err error, out string) error {
	if err != nil && netDownRE.MatchString(out) {
		return fmt.Errorf("%w: %w", errForgeDown, err)
	}
	if err != nil && pushQueuedRE.MatchString(out) {
		return fmt.Errorf("%w: %w", errQueued, err)
	}
	if err != nil && pushMovedRE.MatchString(out) {
		return fmt.Errorf("%w: %w", errHeadMoved, err)
	}
	return err
}

func (g *Git) remote(repo string) string { return g.cfg.Forge.GitURL + "/" + repo + ".git" }

func (g *Git) lockMirror(dir string) (unlock func()) {
	m, _ := g.mu.LoadOrStore(dir, &sync.Mutex{})
	m.(*sync.Mutex).Lock()
	return m.(*sync.Mutex).Unlock
}

func (g *Git) runInMirror(ctx context.Context, dir string, args ...string) (string, error) {
	defer g.lockMirror(dir)()
	return g.run(ctx, dir, args...)
}

func (g *Git) mirror(ctx context.Context, repo string) (string, error) {
	dir := filepath.Join(g.cfg.DataDir, "mirrors", repo+".git")
	defer g.lockMirror(dir)()
	if _, err := os.Stat(filepath.Join(dir, "HEAD")); err != nil {
		if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
			return "", err
		}
		if _, err := g.run(ctx, filepath.Dir(dir), "clone", "--bare", g.remote(repo), dir); err != nil {
			return "", err
		}
	}
	_, err := g.run(ctx, dir, "fetch", "--prune", "--force", g.remote(repo), "+refs/heads/*:refs/heads/*")
	return dir, err
}

// RemoteTip returns the commit that branch points to in repo now.
func (g *Git) RemoteTip(ctx context.Context, repo, branch string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ref := "refs/heads/" + branch
	out, err := g.run(ctx, g.cfg.DataDir, "ls-remote", g.remote(repo), ref)
	if err != nil {
		return "", err
	}
	for line := range strings.Lines(out) {
		if f := strings.Fields(line); len(f) == 2 && f[1] == ref {
			return f[0], nil
		}
	}
	return "", fmt.Errorf("%s has no branch %s", repo, branch)
}

type Worktree struct {
	g           *Git
	Dir, Base   string
	mirror      string
	mergeParent string
	merged      map[string]string // the submodules of the index as git merged it
	Target      string            // the branch that a new PR from here merges into
	Conflicts   []string
	conflictSum string
	mergedTip   string // the base's tip that MergeIn found already merged in
	inputsNote  string // the prompt's list of the input files downloaded for this checkout
}

var errForgeDown = fmt.Errorf("%w: the forge is unreachable", errInfra)

func (g *Git) Checkout(ctx context.Context, repo, ref, name string) (*Worktree, error) {
	mirror, err := g.mirror(ctx, repo)
	if err != nil {
		return nil, fmt.Errorf("%w: mirror: %w", errForgeDown, err)
	}
	dir := filepath.Join(g.cfg.DataDir, "work", name)
	unpinGitDir(dir)
	if err := removeTree(dir); err != nil {
		return nil, fmt.Errorf("clear the old worktree: %w", err)
	}
	_, _ = g.runInMirror(ctx, mirror, "worktree", "unlock", dir)
	_, _ = g.runInMirror(ctx, mirror, "worktree", "prune")
	if _, err := g.runInMirror(ctx, mirror, "worktree", "add", "--force", "--detach", dir, ref); err != nil {
		return nil, err
	}
	if err := pinGitDir(dir); err != nil {
		return nil, err
	}
	w := &Worktree{g: g, Dir: dir, mirror: mirror}
	sha, err := g.run(ctx, dir, "rev-parse", "HEAD")
	w.Base = strings.TrimSpace(sha)
	return w, err
}

func (g *Git) CheckoutCommit(ctx context.Context, repo, sha, name string) (*Worktree, error) {
	mirror, err := g.mirror(ctx, repo)
	if err != nil {
		return nil, fmt.Errorf("%w: mirror: %w", errForgeDown, err)
	}
	if _, err := g.run(ctx, mirror, "cat-file", "-e", sha+"^{commit}"); err != nil {
		if _, err := g.runInMirror(ctx, mirror, "fetch", g.remote(repo), sha); err != nil {
			return nil, fmt.Errorf("commit %s is not in %s: %w", sha, repo, err)
		}
	}
	w, err := g.Checkout(ctx, repo, sha, name)
	if err != nil {
		return nil, err
	}
	if w.Base != sha {
		w.Remove()
		return nil, fmt.Errorf("%s in %s is not a commit (it leads to %s)", sha, repo, w.Base)
	}
	return w, nil
}

func (g *Git) PRRef(ctx context.Context, repo string, pr *PRState) (string, error) {
	if pr.Head.Repo == nil || strings.EqualFold(pr.Head.Repo.FullName, repo) {
		return pr.Head.Ref, nil
	}
	mirror, err := g.mirror(ctx, repo)
	if err != nil {
		return "", fmt.Errorf("%w: mirror: %w", errForgeDown, err)
	}
	ref := fmt.Sprintf("refs/pull/%d/head", pr.Number)
	if _, err := g.runInMirror(ctx, mirror, "fetch", "--force", g.remote(repo), "+"+ref+":"+ref); err != nil {
		return "", fmt.Errorf("%w: fetch %s: %w", errForgeDown, ref, err)
	}
	return ref, nil
}

type prCommit struct{ Subject, Body string }

func (g *Git) PRChange(ctx context.Context, repo string, pr *PRState) (files []string, commits []prCommit, err error) {
	mirror, err := g.mirror(ctx, repo)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: mirror: %w", errForgeDown, err)
	}
	base, head := "refs/heads/"+pr.Base.Ref, pr.Head.SHA
	out, err := g.run(ctx, mirror, "diff", allSubmodules, "--name-only", "-z", "--no-renames", base+"..."+head)
	if err != nil {
		return nil, nil, err
	}
	files = strings.FieldsFunc(out, func(r rune) bool { return r == 0 })
	args := []string{"--literal-pathspecs", "log", "--no-merges", "--full-history", "--format=%s%x1f%b%x1e", base + ".." + head, "--"}
	if out, err = g.run(ctx, mirror, append(args, files[:min(len(files), 500)]...)...); err != nil {
		return nil, nil, err
	}
	for _, c := range strings.Split(out, "\x1e") {
		if subject, body, ok := strings.Cut(c, "\x1f"); ok {
			commits = append(commits, prCommit{strings.TrimSpace(subject), strings.TrimSpace(body)})
		}
	}
	return files, commits, nil
}

func (w *Worktree) Remove() {
	defer unpinGitDir(w.Dir)
	_ = scrubWorktree(w.Dir)
	_, _ = w.g.runInMirror(context.Background(), w.mirror, "worktree", "remove", "--force", w.Dir)
	_ = removeTree(w.Dir)
}

func (w *Worktree) Reset(ctx context.Context) {
	submoduleHeads.Delete(filepath.Clean(w.Dir))
	_, _ = w.g.run(ctx, w.Dir, "reset", "-q", "--hard", w.Base)
	_, _ = w.g.run(ctx, w.Dir, "clean", "-qfdx")
	if w.mergeParent != "" {
		_, _ = w.g.run(ctx, w.Dir, "merge", "--no-ff", "--no-commit", w.mergeParent)
		w.mergeWords(ctx)
		w.noteMerged(ctx)
	}
}

var errAlreadyMerged = errors.New("the base branch is already merged in")

func (w *Worktree) MergeIn(ctx context.Context, branch string) ([]string, error) {
	sha, err := w.g.run(ctx, w.Dir, "rev-parse", "refs/heads/"+branch)
	if err != nil {
		return nil, fmt.Errorf("base branch %s: %w", branch, err)
	}
	tip := strings.TrimSpace(sha)
	if _, err := w.g.run(ctx, w.Dir, "merge-base", "--is-ancestor", tip, "HEAD"); err == nil {
		w.mergedTip = tip
		return nil, errAlreadyMerged
	}
	w.mergeParent = tip
	_, mergeErr := w.g.run(ctx, w.Dir, "merge", "--no-ff", "--no-commit", w.mergeParent)
	resolved := w.mergeWords(ctx)
	w.noteMerged(ctx)
	out, err := w.g.run(ctx, w.Dir, "diff", "--name-only", "--diff-filter=U")
	if err != nil {
		return nil, err
	}
	w.Conflicts = strings.Fields(out)
	if mergeErr != nil && len(w.Conflicts) == 0 && resolved == 0 {
		return nil, fmt.Errorf("merge %s: %w", branch, mergeErr)
	}
	w.conflictSum = w.sumConflicts()
	return w.Conflicts, nil
}

// MergeMoved fetches branch again and merges it into the commit that the round
// made. It returns errAlreadyMerged when that commit holds the branch's tip.
func (w *Worktree) MergeMoved(ctx context.Context, repo, branch string) ([]string, error) {
	ref := "refs/heads/" + branch
	if _, err := w.g.runInMirror(ctx, w.mirror, "fetch", "--force", w.g.remote(repo), "+"+ref+":"+ref); err != nil {
		return nil, fmt.Errorf("%w: fetch %s: %w", errForgeDown, ref, err)
	}
	w.Base, w.mergeParent, w.Conflicts = w.Head(ctx), "", nil
	w.Reset(ctx) // what the agent and verify left behind is not part of the merge
	return w.MergeIn(ctx, branch)
}

// CommitMerge records a merge that git resolved alone, and takes the result as
// the worktree's new base.
func (w *Worktree) CommitMerge(ctx context.Context, msg string) error {
	if err := w.Commit(ctx, msg); err != nil {
		return err
	}
	w.Base, w.mergeParent = w.Head(ctx), ""
	return nil
}

func (w *Worktree) sumConflicts() string {
	h := sha256.New()
	for _, f := range w.Conflicts {
		b, err := os.ReadFile(filepath.Join(w.Dir, f))
		fmt.Fprintf(h, "%q %v %d\n", f, err == nil, len(b))
		h.Write(b)
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

func (w *Worktree) mergeWords(ctx context.Context) (resolved int) {
	out, err := w.g.run(ctx, w.Dir, "diff", "--name-only", "--diff-filter=U")
	if err != nil {
		return 0
	}
	for _, f := range strings.Fields(out) {
		if strings.HasSuffix(f, ".md") && w.mergeFileWords(ctx, f) {
			resolved++
		}
	}
	return resolved
}

func (w *Worktree) mergeFileWords(ctx context.Context, file string) bool {
	tmp, err := os.MkdirTemp("", "hive-lite-words-")
	if err != nil {
		return false
	}
	defer os.RemoveAll(tmp)
	var sides []string
	for _, stage := range []string{"2", "1", "3"} {
		text, err := w.g.run(ctx, w.Dir, "show", ":"+stage+":"+file)
		if err != nil || strings.Contains(text, wordsEOL) {
			return false
		}
		p := filepath.Join(tmp, stage)
		if err := os.WriteFile(p, []byte(splitWords(text)), 0o600); err != nil {
			return false
		}
		sides = append(sides, p)
	}
	if _, err := w.g.run(ctx, tmp, append([]string{"merge-file", "-q"}, sides...)...); err != nil {
		return false
	}
	merged, err := os.ReadFile(sides[0])
	if err != nil {
		return false
	}
	path := filepath.Join(w.Dir, file)
	if st, err := os.Lstat(path); err != nil || !st.Mode().IsRegular() {
		return false
	}
	if err := os.WriteFile(path, []byte(joinWords(string(merged))), 0o644); err != nil {
		return false
	}
	_, err = w.g.run(ctx, w.Dir, "add", "--", file)
	return err == nil
}

const wordsEOL = "\x01"

func splitWords(s string) string {
	s = strings.ReplaceAll(s, "\n", " "+wordsEOL+" ")
	return strings.ReplaceAll(s, " ", "\n") + "\n"
}

func joinWords(s string) string {
	s = strings.ReplaceAll(strings.TrimSuffix(s, "\n"), "\n", " ")
	return strings.ReplaceAll(s, " "+wordsEOL+" ", "\n")
}

func (w *Worktree) conflictMarkers(ctx context.Context, files []string) []string {
	var left []string
	for _, f := range files {
		b, err := os.ReadFile(filepath.Join(w.Dir, f))
		if err != nil {
			continue
		}
		for _, l := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(l, "<<<<<<< ") || strings.HasPrefix(l, ">>>>>>> ") {
				left = append(left, f)
				break
			}
		}
	}
	return left
}

func (w *Worktree) Accept(ctx context.Context, deny []string) (files []string, err error) {
	if err := w.recordSubmodules(ctx); err != nil {
		return nil, err
	}
	if err := w.stage(ctx); err != nil {
		return nil, err
	}
	names, err := w.g.run(ctx, w.Dir, "diff", allSubmodules, "--cached", "--name-only", "--no-renames", w.Base)
	if err != nil {
		return nil, err
	}
	files = strings.Fields(names)
	if len(files) == 0 && w.mergeParent == "" {
		return nil, errNoChange
	}
	if w.mergeParent != "" {
		mergeHead, err := w.g.run(ctx, w.Dir, "rev-parse", "-q", "--verify", "MERGE_HEAD")
		if err != nil || strings.TrimSpace(mergeHead) != w.mergeParent {
			if len(files) == 0 {
				return nil, fmt.Errorf("merge was not resolved: %w", errNoChange)
			}
			// Commit would record the base as merged while its changes are gone.
			if _, err := w.g.run(ctx, w.Dir, "merge-base", "--is-ancestor", w.mergeParent, "HEAD"); err != nil {
				return files, refusedChange{errors.New("merge was not resolved: the agent ended it")}
			}
		}
	}
	check := files
	if w.mergeParent != "" {
		fromBase, err := w.g.run(ctx, w.Dir, "diff", allSubmodules, "--cached", "--name-only", "--no-renames", w.mergeParent)
		if err != nil {
			return nil, err
		}
		// A base change that the agent took out equals the PR's head, so files lacks it.
		theirs, err := w.g.run(ctx, w.Dir, "diff", allSubmodules, "--name-only", "--no-renames", w.Base+"..."+w.mergeParent)
		if err != nil {
			return nil, err
		}
		changed := map[string]bool{}
		for _, f := range append(strings.Fields(theirs), files...) {
			changed[f] = true
		}
		check = nil
		for _, f := range strings.Fields(fromBase) {
			if changed[f] {
				check = append(check, f)
			}
		}
		if left := w.conflictMarkers(ctx, w.Conflicts); len(left) > 0 {
			err := fmt.Errorf("conflict markers left in: %s", strings.Join(left, ", "))
			if w.sumConflicts() == w.conflictSum {
				err = fmt.Errorf("%w: %w", err, errNoChange)
			}
			return files, refusedChange{err}
		}
	}
	for _, f := range check {
		for _, d := range deny {
			// f+"/" is for a submodule, which is listed as a file.
			if strings.HasPrefix(f+"/", d) {
				return files, refusedChange{fmt.Errorf("the agent changed a denied path: %s", f)}
			}
		}
	}
	return files, nil
}

func (w *Worktree) Diff(ctx context.Context) string {
	d, _ := w.g.run(ctx, w.Dir, "diff", allSubmodules, "--cached", w.Base)
	return d
}

func (w *Worktree) RangeDiff(ctx context.Context, base string) (diff, log string) {
	base = "refs/heads/" + base // a tag may have the same name
	diff, _ = w.g.run(ctx, w.Dir, "diff", allSubmodules, base+"...HEAD")
	log, _ = w.g.run(ctx, w.Dir, "log", "--format=%h %s", base+"..HEAD")
	return diff, log
}

func (w *Worktree) Commit(ctx context.Context, msg string) error {
	return w.commit(ctx, msg, false)
}

func (w *Worktree) CommitAllowEmpty(ctx context.Context, msg string) error {
	return w.commit(ctx, msg, true)
}

func (w *Worktree) commit(ctx context.Context, msg string, allowEmpty bool) error {
	if w.mergeParent != "" {
		if err := w.stage(ctx); err != nil {
			return err
		}
		tree, err := w.g.run(ctx, w.Dir, "write-tree")
		if err != nil {
			return err
		}
		c, err := w.g.run(ctx, w.Dir, "commit-tree", strings.TrimSpace(tree), "-p", w.Base, "-p", w.mergeParent, "-m", msg)
		if err != nil {
			return err
		}
		if _, err := w.g.run(ctx, w.Dir, "merge", "--quit"); err != nil {
			return err
		}
		_, err = w.g.run(ctx, w.Dir, "update-ref", "HEAD", strings.TrimSpace(c))
		return err
	}
	if _, err := w.g.run(ctx, w.Dir, "reset", "-q", "--soft", w.Base); err != nil {
		return err
	}
	args := []string{"commit", "-q", "--no-verify"}
	if allowEmpty {
		args = append(args, "--allow-empty")
	}
	args = append(args, "-m", msg)
	_, err := w.g.run(ctx, w.Dir, args...)
	return err
}

func (w *Worktree) Push(ctx context.Context, repo, branch string, force bool) error {
	args := []string{"push", w.g.remote(repo), "HEAD:refs/heads/" + branch}
	if force {
		args = append(args[:1], append([]string{"--force"}, args[1:]...)...)
	}
	_, err := w.g.run(ctx, w.Dir, args...)
	return err
}

func (w *Worktree) Head(ctx context.Context) string {
	s, _ := w.g.run(ctx, w.Dir, "rev-parse", "HEAD")
	return strings.TrimSpace(s)
}

func (w *Worktree) state(ctx context.Context) (string, error) {
	h := sha256.New()
	err := filepath.WalkDir(w.Dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			return err
		}
		if p == filepath.Join(w.Dir, ".crux") {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(w.Dir, p)
		if err != nil {
			return err
		}
		var content string
		switch {
		case fi.Mode()&fs.ModeSymlink != 0:
			content, err = os.Readlink(p)
		case fi.Mode().IsRegular():
			content, err = fileHash(p)
		}
		fmt.Fprintf(h, "%q %v %q\n", rel, fi.Mode(), content)
		return err
	})
	return fmt.Sprintf("%s %x", w.Head(ctx), h.Sum(nil)), err
}

func fileHash(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	_, err = io.Copy(h, f)
	return fmt.Sprintf("%x", h.Sum(nil)), err
}

func (w *Worktree) stage(ctx context.Context) error {
	if _, err := w.g.run(ctx, w.Dir, "add", "-A"); err != nil {
		return err
	}
	added, err := w.g.run(ctx, w.Dir, "diff", allSubmodules, "--cached", "--name-only", "--no-renames", "--diff-filter=A", w.Base, "--", ".local", ".cache", ".config/go", "go/pkg")
	if err != nil {
		return err
	}
	if names := strings.Fields(added); len(names) > 0 {
		if _, err := w.g.run(ctx, w.Dir, append([]string{"rm", "--cached", "-q", "--"}, names...)...); err != nil {
			return err
		}
	}
	return nil
}

func makeReadOnly(dir string) error {
	crux := filepath.Join(dir, ".crux")
	if err := os.Mkdir(crux, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == crux {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		return os.Chmod(p, fi.Mode().Perm()&^0o222)
	})
}

func removeTree(dir string) error {
	if err := os.RemoveAll(dir); err == nil {
		return nil
	}
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(p, 0o700)
		}
		return nil
	})
	return os.RemoveAll(dir)
}
