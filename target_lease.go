package main

import (
	"context"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/hivecommons/hive/crux/kubejob"
)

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
}

// dirs are what a run may write under cache_dir.
func (t *targetLease) dirs() []string {
	var dirs []string
	for _, d := range sharedCaches {
		dirs = append(dirs, filepath.Join(t.cache, d))
	}
	return append(dirs, t.target)
}

func (t *targetLease) write() error {
	if err := t.lock.Truncate(0); err != nil {
		return err
	}
	_, err := t.lock.WriteAt([]byte(strings.Join(t.live, "\n")), 0)
	return err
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
		_ = t.lock.Close()
	}
}

// leaseTarget takes the first of the repo's target directories that nobody
// holds and nothing may still build in. A released directory is leased again
// and is still warm.
func (s *Sandbox) leaseTarget(ctx context.Context, cache, repo string) (*targetLease, error) {
	leases := filepath.Join(cache, "leases")
	if err := os.MkdirAll(leases, 0o700); err != nil {
		return nil, err
	}
	base := strings.NewReplacer("/", "_").Replace(repo)
	for n := 0; ; n++ {
		slot := base
		if n > 0 {
			slot += "@" + strconv.Itoa(n) // no repo name has an @
		}
		f, err := os.OpenFile(filepath.Join(leases, slot), os.O_RDWR|os.O_CREATE, 0o600)
		if err != nil {
			return nil, err
		}
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			_ = f.Close()
			if errors.Is(err, syscall.EWOULDBLOCK) {
				continue
			}
			return nil, err
		}
		b, err := io.ReadAll(f)
		if err != nil {
			_ = f.Close()
			return nil, err
		}
		t := &targetLease{cache: cache, target: filepath.Join(cache, "target", slot), lock: f}
		// Whoever noted these no longer holds the lock, so they are leftovers.
		for _, name := range strings.Fields(string(b)) {
			if err := s.stopLaunch(ctx, name); err != nil {
				log.Printf("sandbox: %s stays taken: %v", t.target, err)
				t.live = append(t.live, name)
			}
		}
		if err := t.write(); err != nil || len(t.live) > 0 {
			t.release()
			if err != nil {
				return nil, err
			}
			continue
		}
		return t, nil
	}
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
