package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

// Git runs as the daemon, never as an agent. A cached bare mirror per repo
// plus a fresh worktree per run keeps starts fast. Credentials are passed per
// invocation with -c, so they are never written into a repo's config where a
// sandbox could read them.
type Git struct {
	cfg *Config
	gh  *GH
	mu  sync.Map // repo -> *sync.Mutex
}

var errNoChange = errors.New("the agent made no change")

const (
	prTitlePath   = ".hive/pr-title.txt"
	prBodyPath    = ".hive/pr-body.md"
	prTitleMaxLen = 200
	prBodyMaxLen  = 60000
)

func (g *Git) run(ctx context.Context, dir string, args ...string) (string, error) {
	pre := []string{"-c", "safe.directory=*", "-c", "user.name=" + g.cfg.Commit.Name, "-c", "user.email=" + g.cfg.Commit.Email}
	if args[0] == "fetch" || args[0] == "push" || args[0] == "clone" {
		tok, err := g.gh.Token(ctx)
		if err != nil {
			return "", err
		}
		pre = append(pre, "-c", "http.extraheader=AUTHORIZATION: basic "+base64.StdEncoding.EncodeToString([]byte("x-access-token:"+tok)))
	}
	cmd := exec.CommandContext(ctx, "git", append(pre, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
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

// netDownRE: git could not reach the forge at all.
var netDownRE = regexp.MustCompile(`unable to access .*(Connection timed out|Could not resolve host|Failed to connect|Connection refused|Operation timed out)`)

// pushErr marks a git network failure as the forge being down: no agent's
// work was wrong, so it costs no try (tuna-os/ci#28's pushes timed out).
func pushErr(err error, out string) error {
	if err != nil && netDownRE.MatchString(out) {
		return fmt.Errorf("%w: %w", errForgeDown, err)
	}
	return err
}

func (g *Git) remote(repo string) string { return g.cfg.Forge.GitURL + "/" + repo + ".git" }

func (g *Git) mirror(ctx context.Context, repo string) (string, error) {
	m, _ := g.mu.LoadOrStore(repo, &sync.Mutex{})
	m.(*sync.Mutex).Lock()
	defer m.(*sync.Mutex).Unlock()
	dir := filepath.Join(g.cfg.DataDir, "mirrors", repo+".git")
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

// Worktree is one run's checkout.
type Worktree struct {
	g         *Git
	Dir, Base string // Base: the sha the run started from
	mirror    string
	// mergeParent is set while the worktree holds an unfinished merge of the
	// base branch (a conflict round): Commit then writes a two-parent merge
	// commit instead of squashing onto Base.
	mergeParent string
	Conflicts   []string // files left conflicted by MergeIn
}

// Checkout makes a fresh worktree of ref (a branch in the mirror).
// errForgeDown: the forge could not be reached for a checkout. No agent ran,
// so it costs the item no try (GitHub was unreachable 2026-12-18 19:56-20:09).
var errForgeDown = fmt.Errorf("%w: the forge is unreachable", errInfra)

func (g *Git) Checkout(ctx context.Context, repo, ref, name string) (*Worktree, error) {
	mirror, err := g.mirror(ctx, repo)
	if err != nil {
		return nil, fmt.Errorf("%w: mirror: %w", errForgeDown, err)
	}
	dir := filepath.Join(g.cfg.DataDir, "work", name)
	if err := removeTree(dir); err != nil {
		return nil, fmt.Errorf("clear the old worktree: %w", err)
	}
	// a checkout killed mid-way leaves its worktree locked, and prune
	// skips locked ones: unlock it first
	_, _ = g.run(ctx, mirror, "worktree", "unlock", dir)
	_, _ = g.run(ctx, mirror, "worktree", "prune")
	// Detached, not on a local branch: the mirror's fetch --prune of
	// refs/heads/* deletes any local branch the remote lacks, so a run
	// refreshing the mirror would orphan another run's HEAD mid-flight.
	if _, err := g.run(ctx, mirror, "worktree", "add", "--force", "--detach", dir, ref); err != nil {
		return nil, err
	}
	w := &Worktree{g: g, Dir: dir, mirror: mirror}
	sha, err := g.run(ctx, dir, "rev-parse", "HEAD")
	w.Base = strings.TrimSpace(sha)
	return w, err
}

// PRRef names a ref to check out a PR's head: its branch, or for a PR from
// a fork (a contributor's) GitHub's refs/pull/N/head, fetched into the
// mirror outside refs/heads so the mirror's prune leaves it alone.
func (g *Git) PRRef(ctx context.Context, repo string, pr *PRState) (string, error) {
	if pr.Head.Repo == nil || strings.EqualFold(pr.Head.Repo.FullName, repo) {
		return pr.Head.Ref, nil
	}
	mirror, err := g.mirror(ctx, repo)
	if err != nil {
		return "", fmt.Errorf("%w: mirror: %w", errForgeDown, err)
	}
	ref := fmt.Sprintf("refs/pull/%d/head", pr.Number)
	if _, err := g.run(ctx, mirror, "fetch", "--force", g.remote(repo), "+"+ref+":"+ref); err != nil {
		return "", fmt.Errorf("%w: fetch %s: %w", errForgeDown, ref, err)
	}
	return ref, nil
}

// prCommit is one commit of a PR's branch.
type prCommit struct{ Subject, Body string }

// PRChange reads what a PR on hive-lite's own branch changes: the files of
// its diff, and, newest first, the commits that touched them (not merges, nor
// a commit whose files the diff no longer holds).
func (g *Git) PRChange(ctx context.Context, repo string, pr *PRState) (files []string, commits []prCommit, err error) {
	mirror, err := g.mirror(ctx, repo)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: mirror: %w", errForgeDown, err)
	}
	base, head := "refs/heads/"+pr.Base.Ref, pr.Head.SHA
	out, err := g.run(ctx, mirror, "diff", "--name-only", "--no-renames", base+"..."+head)
	if err != nil {
		return nil, nil, err
	}
	files = strings.FieldsFunc(out, func(r rune) bool { return r == '\n' })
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
	_, _ = w.g.run(context.Background(), w.mirror, "worktree", "remove", "--force", w.Dir)
	_ = removeTree(w.Dir)
}

func (w *Worktree) Reset(ctx context.Context) {
	_, _ = w.g.run(ctx, w.Dir, "reset", "-q", "--hard", w.Base)
	_, _ = w.g.run(ctx, w.Dir, "clean", "-qfdx")
	if w.mergeParent != "" { // the next agent starts from the same half-done merge
		_, _ = w.g.run(ctx, w.Dir, "merge", "--no-ff", "--no-commit", w.mergeParent)
	}
}

// TakePRText reads the optional PR title/body channel and restores those
// control files to the checkout's base so they never become source changes. A
// file the base already tracks with the same text is not the worker's answer.
// A tracked file the worker deleted stays deleted: that is a source change, the
// way a fix round removes a control file that was committed by mistake.
func (w *Worktree) TakePRText(ctx context.Context) (string, string, error) {
	title, err := readPRTextFile(w.Dir, prTitlePath, prTitleMaxLen, true)
	if err != nil {
		return "", "", err
	}
	body, err := readPRTextFile(w.Dir, prBodyPath, prBodyMaxLen, false)
	if err != nil {
		return "", "", err
	}
	for _, path := range []string{prTitlePath, prBodyPath} {
		tracked, err := w.g.run(ctx, w.Dir, "ls-tree", "-r", w.Base, "--", path)
		if err != nil {
			return "", "", err
		}
		if strings.TrimSpace(tracked) == "" {
			if err := os.Remove(filepath.Join(w.Dir, path)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return "", "", err
			}
			continue
		}
		if _, err := os.Lstat(filepath.Join(w.Dir, path)); errors.Is(err, os.ErrNotExist) {
			continue // the worker deleted it
		}
		if strings.HasPrefix(strings.TrimSpace(tracked), "120000 ") {
			return "", "", fmt.Errorf("%s is a symlink in the PR base", path)
		}
		content, err := w.g.run(ctx, w.Dir, "show", w.Base+":"+path)
		if err != nil {
			return "", "", err
		}
		if path == prTitlePath && title == cleanPRText(content, prTitleMaxLen, true) {
			title = ""
		}
		if path == prBodyPath && body == cleanPRText(content, prBodyMaxLen, false) {
			body = ""
		}
		dest := filepath.Join(w.Dir, path)
		if err := ensurePRTextDir(w.Dir); err != nil {
			return "", "", err
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return "", "", err
		}
		if err := os.WriteFile(dest, []byte(content), 0o644); err != nil {
			return "", "", err
		}
	}
	return title, body, nil
}

func readPRTextFile(dir, path string, max int, firstLine bool) (string, error) {
	if err := ensurePRTextDir(dir); err != nil {
		return "", err
	}
	fullPath := filepath.Join(dir, path)
	info, err := os.Lstat(fullPath)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", path)
	}
	data, err := os.ReadFile(fullPath)
	if err != nil {
		return "", err
	}
	return cleanPRText(string(data), max, firstLine), nil
}

func cleanPRText(text string, max int, firstLine bool) string {
	text = strings.TrimSpace(text)
	if firstLine {
		text, _, _ = strings.Cut(text, "\n")
		text = strings.TrimSpace(text)
	}
	return truncatePRText(text, max)
}

func ensurePRTextDir(dir string) error {
	path := filepath.Join(dir, ".hive")
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New(".hive is not a regular directory")
	}
	return nil
}

func truncatePRText(s string, max int) string {
	runes := []rune(s)
	if len(runes) > max {
		runes = runes[:max]
	}
	return string(runes)
}

// MergeIn starts merging branch (the PR's base) into the worktree without
// committing. It reports the files left with conflicts; none means the merge
// is clean and Commit can finish it as is.
// errAlreadyMerged: the base is already in the branch, so there is nothing to merge.
var errAlreadyMerged = errors.New("the base branch is already merged in")

func (w *Worktree) MergeIn(ctx context.Context, branch string) ([]string, error) {
	sha, err := w.g.run(ctx, w.Dir, "rev-parse", "refs/heads/"+branch)
	if err != nil {
		return nil, fmt.Errorf("base branch %s: %w", branch, err)
	}
	tip := strings.TrimSpace(sha)
	if _, err := w.g.run(ctx, w.Dir, "merge-base", "--is-ancestor", tip, "HEAD"); err == nil {
		// GitHub can still report a conflict for a moment after the last
		// round pushed; a merge commit now would only add an empty one.
		return nil, errAlreadyMerged
	}
	w.mergeParent = tip
	_, mergeErr := w.g.run(ctx, w.Dir, "merge", "--no-ff", "--no-commit", w.mergeParent)
	out, err := w.g.run(ctx, w.Dir, "diff", "--name-only", "--diff-filter=U")
	if err != nil {
		return nil, err
	}
	w.Conflicts = strings.Fields(out)
	if mergeErr != nil && len(w.Conflicts) == 0 {
		return nil, fmt.Errorf("merge %s: %w", branch, mergeErr)
	}
	return w.Conflicts, nil
}

// conflictMarkers lists the given files that still hold conflict markers.
func (w *Worktree) conflictMarkers(ctx context.Context, files []string) []string {
	var left []string
	for _, f := range files {
		b, err := os.ReadFile(filepath.Join(w.Dir, f))
		if err != nil {
			continue // deleted while resolving: fine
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

// Accept stages the agent's change and enforces the path policy.
func (w *Worktree) Accept(ctx context.Context, deny []string) (files []string, err error) {
	if err := w.stage(ctx); err != nil {
		return nil, err
	}
	// --no-renames: a rename lists both paths, so moving a file out of a
	// denied path is caught (with renames on, only the new name shows)
	names, err := w.g.run(ctx, w.Dir, "diff", "--cached", "--name-only", "--no-renames", w.Base)
	if err != nil {
		return nil, err
	}
	files = strings.Fields(names)
	if len(files) == 0 {
		if w.mergeParent == "" {
			return nil, errNoChange
		}
		mergeHead, err := w.g.run(ctx, w.Dir, "rev-parse", "-q", "--verify", "MERGE_HEAD")
		if err != nil || strings.TrimSpace(mergeHead) != w.mergeParent {
			return nil, fmt.Errorf("merge was not resolved: %w", errNoChange)
		}
	}
	check := files
	if w.mergeParent != "" {
		// A merge brings in everything that landed on the base. Only files
		// that now differ from both parents are the agent's own resolution.
		fromBase, err := w.g.run(ctx, w.Dir, "diff", "--cached", "--name-only", "--no-renames", w.mergeParent)
		if err != nil {
			return nil, err
		}
		both := map[string]bool{}
		for _, f := range strings.Fields(fromBase) {
			both[f] = true
		}
		check = nil
		for _, f := range files {
			if both[f] {
				check = append(check, f)
			}
		}
		if left := w.conflictMarkers(ctx, w.Conflicts); len(left) > 0 {
			return files, fmt.Errorf("conflict markers left in: %s", strings.Join(left, ", "))
		}
	}
	for _, f := range check {
		for _, d := range deny {
			if strings.HasPrefix(f, d) {
				return files, fmt.Errorf("the agent changed a denied path: %s", f)
			}
		}
	}
	return files, nil
}

// Diff is the staged change against the run's base, for advisory comments.
func (w *Worktree) Diff(ctx context.Context) string {
	d, _ := w.g.run(ctx, w.Dir, "diff", "--cached", w.Base)
	return d
}

// RangeDiff is base...head for the reviewer.
func (w *Worktree) RangeDiff(ctx context.Context, base string) (diff, log string) {
	diff, _ = w.g.run(ctx, w.Dir, "diff", base+"...HEAD")
	log, _ = w.g.run(ctx, w.Dir, "log", "--format=%h %s", base+"..HEAD")
	return diff, log
}

// Commit squashes anything the agent committed plus the staged change into
// one commit on Base.
func (w *Worktree) Commit(ctx context.Context, msg string) error {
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
		// the index already matches the tree: end the merge state, then point
		// the branch at the merge commit
		if _, err := w.g.run(ctx, w.Dir, "merge", "--quit"); err != nil {
			return err
		}
		_, err = w.g.run(ctx, w.Dir, "update-ref", "HEAD", strings.TrimSpace(c))
		return err
	}
	if _, err := w.g.run(ctx, w.Dir, "reset", "-q", "--soft", w.Base); err != nil {
		return err
	}
	_, err := w.g.run(ctx, w.Dir, "commit", "-q", "--no-verify", "-m", msg)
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

// stage adds the agent's change. An agent's own state (pip --user under
// .local, muse's session store, tool caches) is never part of it: files new
// to the repo there are dropped, while a change to what the repo already
// tracks there counts. The PR text control files are dropped the same way,
// unless the base branch being merged in brought them.
func (w *Worktree) stage(ctx context.Context) error {
	if _, err := w.g.run(ctx, w.Dir, "add", "-A"); err != nil {
		return err
	}
	added, err := w.g.run(ctx, w.Dir, "diff", "--cached", "--name-only", "--no-renames", "--diff-filter=A", w.Base, "--", ".local", ".cache", ".config/go", "go/pkg")
	if err != nil {
		return err
	}
	names := strings.Fields(added)
	for _, path := range []string{prTitlePath, prBodyPath} {
		added, err := w.g.run(ctx, w.Dir, "diff", "--cached", "--name-only", "--no-renames", "--diff-filter=A", w.Base, "--", path)
		if err != nil {
			return err
		}
		if strings.TrimSpace(added) == "" {
			continue
		}
		if w.mergeParent != "" {
			fromBase, err := w.g.run(ctx, w.Dir, "ls-tree", w.mergeParent, "--", path)
			if err != nil {
				return err
			}
			if strings.TrimSpace(fromBase) != "" {
				continue
			}
		}
		names = append(names, path)
	}
	if len(names) > 0 {
		if _, err := w.g.run(ctx, w.Dir, append([]string{"rm", "--cached", "-q", "--"}, names...)...); err != nil {
			return err
		}
	}
	return nil
}

// removeTree deletes dir even when a tool left read-only directories in it
// (Go's module cache is 0555): os.RemoveAll alone fails on those.
func removeTree(dir string) error {
	if err := os.RemoveAll(dir); err == nil {
		return nil
	}
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(p, 0o755)
		}
		return nil
	})
	return os.RemoveAll(dir)
}
