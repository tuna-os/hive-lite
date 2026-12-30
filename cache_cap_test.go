package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestReapKeepsCacheUnderItsLimit(t *testing.T) {
	cache := t.TempDir()
	cfg := &Config{}
	cfg.Sandbox.CacheDir = cache
	s := &Sandbox{cfg: cfg, leasePoll: time.Millisecond}
	put := func(path string) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, make([]byte, 1<<20), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	lease := func(repo string) (*targetLease, string) {
		t.Helper()
		l, err := s.cacheEnv(context.Background(), repo, map[string]string{})
		if err != nil {
			t.Fatal(err)
		}
		return l, put(filepath.Join(l.target, "bin"))
	}
	check := func(when, path string, want bool) {
		t.Helper()
		if _, err := os.Stat(path); (err == nil) != want {
			t.Errorf("%s: %s exists = %v, want %v", when, path, err == nil, want)
		}
	}
	limit := func(mib float64) { cfg.Sandbox.CacheMaxGB = mib / 1024; s.Reap(context.Background()) }

	old, oldBin := lease("o/old")
	old.release()
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(old.lock.Name(), past, past); err != nil {
		t.Fatal(err)
	}
	recent, recentBin := lease("o/recent")
	recent.release()
	held, heldBin := lease("o/held")
	shared := put(filepath.Join(cache, "gobuild", "00", "obj"))

	limit(0)
	check("no limit", oldBin, true)

	// 4 MiB of files: the least recently used directory is enough.
	limit(3.5)
	check("least recently used first", oldBin, false)
	check("least recently used first", recentBin, true)
	check("least recently used first", shared, true)

	// A run may be writing to the shared caches while it holds its lease.
	limit(0.5)
	check("a run holds a lease", recentBin, false)
	check("a run holds a lease", heldBin, true)
	check("a run holds a lease", shared, true)

	held.release()
	limit(1.5)
	check("no run", heldBin, false)
	check("no run", shared, true)
	limit(0.5)
	check("no run, still over", shared, false)
	check("no run, still over", filepath.Join(cache, "gobuild"), true)

	next, _ := lease("o/old")
	next.release()
}
