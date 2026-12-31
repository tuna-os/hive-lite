package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hivecommons/hive/crux/kubejob"
)

// extraTargetIdle is how long an extra target directory goes unleased before it
// is removed. A repo's first one is kept, so that its builds stay warm.
const extraTargetIdle = 24 * time.Hour

// errCapping says that no lease is given while the cache is being capped.
var errCapping = errors.New("the cache is being capped")

// sharedCaches are the caches under cache_dir that all runs write to at once.
var sharedCaches = []string{"rustup", "cargo", "gomod", "gobuild", "gopath"}

// targetLease is one holder's claim on a target directory. Cargo locks a target
// directory while it builds and writes the binaries there, so two runs must not
// have the same one at once.
//
// The claim is a file lock, which other daemons on the same cache_dir see and
// which ends with this process. The file also names the containers or Jobs that
// may still build in the directory, as those do not end with the process. It is
// under cache_dir/leases, which no run has mounted.
type targetLease struct {
	cache, target string
	lock          *os.File
	live          []string
	used          time.Time // when it was last leased or released, before this lease
}

// dirs are what a run may write under cache_dir.
func (t *targetLease) dirs() []string {
	var dirs []string
	for _, d := range sharedCaches {
		dirs = append(dirs, filepath.Join(t.cache, d))
	}
	return append(dirs, t.target)
}

// write replaces the note in place. It truncates only once the new one is
// written, so that a full disk does not lose the old one. Every name ends with a
// newline, so that bytes left over from a longer note are read as entries of
// their own.
func (t *targetLease) write() error {
	var b strings.Builder
	for _, name := range t.live {
		b.WriteString(name + "\n")
	}
	if _, err := t.lock.WriteAt([]byte(b.String()), 0); err != nil {
		return err
	}
	return t.lock.Truncate(int64(b.Len()))
}

// use notes a launch before it starts.
func (t *targetLease) use(name string) error {
	t.live = append(t.live, name)
	return t.write()
}

// forget drops a launch that is known to be over.
func (t *targetLease) forget(name string) error {
	t.live = slices.DeleteFunc(t.live, func(n string) bool { return n == name })
	return t.write()
}

// release gives up the lock. It closes the file without unlocking it, so that a
// local run's process that still has it open keeps the directory.
func (t *targetLease) release() {
	if t != nil {
		now := time.Now()
		_ = os.Chtimes(t.lock.Name(), now, now) // idle from here on
		_ = t.lock.Close()
	}
}

// maxTargets is how many target directories a repo can have: one for each run
// at the configured parallelism, and one so that a launch that cannot be
// cleared does not stop the repo.
func (s *Sandbox) maxTargets() int {
	n := max(s.cfg.Governor.MaxParallel, 1)
	if s.cfg.Tune.Enabled {
		n = max(n, s.cfg.Tune.Max)
	}
	return n + 1
}

// leaseTarget takes the first of the repo's target directories that nobody
// holds and nothing may still build in. A released directory is leased again
// and is still warm. While all of them are taken, it waits for one, at most as
// long as a run lasts.
func (s *Sandbox) leaseTarget(ctx context.Context, cache, repo string) (*targetLease, error) {
	if err := os.MkdirAll(filepath.Join(cache, "leases"), 0o700); err != nil {
		return nil, err
	}
	base := strings.NewReplacer("/", "_").Replace(repo)
	if base == "" {
		base = "@probe" // an agent's probe; no repo name has an @
	}
	poll := s.leasePoll
	if poll <= 0 {
		poll = 5 * time.Second
	}
	limit := s.maxTargets()
	expired := time.After(s.cfg.runTimeout())
	for waiting := false; ; waiting = true {
		t, err := s.tryRepo(ctx, cache, base, limit)
		if t != nil || err != nil && !errors.Is(err, errCapping) {
			return t, err
		}
		taken := fmt.Sprintf("all %d target directories of %s are taken", limit, repo)
		if err != nil {
			taken = fmt.Sprintf("no target directory for %s: %v", repo, err)
		}
		if !waiting {
			log.Printf("sandbox: %s, waiting for one", taken)
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("%s: %w", taken, ctx.Err())
		case <-expired:
			return nil, errors.New(taken)
		case <-time.After(poll):
		}
	}
}

// tryRepo leases the first free one of a repo's target directories. While the
// cache is being capped, it returns errCapping.
func (s *Sandbox) tryRepo(ctx context.Context, cache, base string, limit int) (*targetLease, error) {
	gate, err := lockGate(cache, syscall.LOCK_SH)
	if gate == nil {
		if err == nil {
			err = errCapping
		}
		return nil, err
	}
	defer func() { _ = gate.Close() }()
	for n := range limit {
		slot := base
		if n > 0 {
			slot += "@" + strconv.Itoa(n)
		}
		t, err := s.trySlot(ctx, cache, slot)
		if t != nil || err != nil {
			return t, err
		}
	}
	return nil, nil
}

// trySlot leases one target directory. It returns neither a lease nor an error
// when the directory is taken.
func (s *Sandbox) trySlot(ctx context.Context, cache, slot string) (*targetLease, error) {
	f, err := os.OpenFile(filepath.Join(cache, "leases", slot), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, nil
		}
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	b, err := io.ReadAll(f)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	t := &targetLease{cache: cache, target: filepath.Join(cache, "target", slot), lock: f, used: fi.ModTime()}
	// Whoever noted these no longer holds the lock, so they are leftovers.
	var failed []string
	for _, name := range strings.Fields(string(b)) {
		if err := s.stopLaunch(ctx, name); err != nil {
			failed = append(failed, err.Error())
			t.live = append(t.live, name)
		}
	}
	// Said again only when it changes: a waiting run looks every few seconds.
	if msg := strings.Join(failed, "; "); msg != "" {
		if last, _ := s.stuck.Swap(t.target, msg); last != msg {
			log.Printf("sandbox: %s stays taken: %s", t.target, msg)
		}
	}
	if err := t.write(); err != nil || len(t.live) > 0 {
		// A failed attempt is no use of the directory: its age is put back, and
		// it is closed, not released.
		_ = os.Chtimes(f.Name(), fi.ModTime(), fi.ModTime())
		_ = f.Close()
		return nil, err
	}
	s.stuck.Delete(t.target)
	return t, nil
}

// pruneTargets removes the extra target directories that have been idle for
// extraTargetIdle. It holds each one's lock while it does, and keeps one that a
// launch may still build in.
func (s *Sandbox) pruneTargets(ctx context.Context) {
	cache := s.cfg.Sandbox.CacheDir
	if cache == "" {
		return
	}
	es, _ := os.ReadDir(filepath.Join(cache, "leases"))
	for _, e := range es {
		slot := e.Name()
		i := strings.LastIndex(slot, "@")
		if i < 0 {
			continue
		}
		if _, err := strconv.Atoi(slot[i+1:]); err != nil {
			continue // a first directory
		}
		dir := filepath.Join(cache, "target", slot)
		_, derr := os.Lstat(dir)
		_, terr := os.Lstat(dir + "@pruned")
		fi, err := e.Info()
		if err != nil || (derr != nil && terr != nil) || time.Since(fi.ModTime()) < extraTargetIdle {
			continue
		}
		t, err := s.trySlot(ctx, cache, slot)
		if err != nil {
			log.Printf("sandbox: pruning %s: %v", dir, err)
		}
		if t == nil {
			continue
		}
		// Leased and released since the look above: not idle after all.
		if time.Since(t.used) >= extraTargetIdle {
			if err := removeTarget(dir); err != nil {
				log.Printf("sandbox: pruning %s: %v", dir, err)
			} else {
				log.Printf("sandbox: removed %s, idle since %s", dir, t.used.UTC().Format(time.RFC3339))
			}
		}
		_ = t.lock.Close()
	}
}

// removeTarget removes a target directory, whose lock the caller holds, and
// what an interrupted removal of it left. It is renamed first, so that no lease
// finds half a cache.
func removeTarget(dir string) error {
	trash := dir + "@pruned"
	if err := removeTree(trash); err != nil {
		return err
	}
	if err := os.Rename(dir, trash); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	return removeTree(trash)
}

// stopLaunch ends a launch's container or Job, and succeeds only once nothing
// of it runs.
func (s *Sandbox) stopLaunch(ctx context.Context, name string) error {
	switch s.cfg.Sandbox.Engine {
	case "podman":
		return removeContainer(ctx, name)
	case "kube":
		l := &kubejob.Launcher{}
		if s.tuneKube != nil {
			s.tuneKube(l)
		}
		gone, err := l.Stop(ctx, name)
		if err == nil && !gone {
			err = errors.New("the Job or pod of " + name + " has not ended")
		}
		return err
	}
	return nil
}
