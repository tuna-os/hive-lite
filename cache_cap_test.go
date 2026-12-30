package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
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

	// A run may be using what is recent in the shared caches. Nothing that may
	// go gets the cache under the limit, so the warm directory stays.
	limit(0.5)
	check("a run holds a lease", recentBin, true)
	check("a run holds a lease", heldBin, true)
	check("a run holds a lease", shared, true)

	held.release()
	limit(1.5)
	check("no run", recentBin, false)
	check("no run", heldBin, false)
	check("no run", shared, true)
	limit(0.5)
	check("no run, still over", shared, false)
	check("no run, still over", filepath.Join(cache, "gobuild"), true)

	next, _ := lease("o/old")
	next.release()
}

// capTest is a sandbox on an empty cache, with helpers that fill and check it.
type capTest struct {
	t     *testing.T
	s     *Sandbox
	cache string
}

func newCapTest(t *testing.T) capTest {
	cfg := &Config{}
	cfg.Sandbox.CacheDir = t.TempDir()
	return capTest{t, &Sandbox{cfg: cfg, leasePoll: time.Millisecond}, cfg.Sandbox.CacheDir}
}

// put writes a file of 1 MiB, last modified age ago. path is under the cache
// unless it is absolute.
func (c capTest) put(path string, age time.Duration) string {
	c.t.Helper()
	if !filepath.IsAbs(path) {
		path = filepath.Join(c.cache, path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		c.t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, 1<<20), 0o644); err != nil {
		c.t.Fatal(err)
	}
	c.age(path, age)
	return path
}

func (c capTest) age(path string, age time.Duration) {
	c.t.Helper()
	at := time.Now().Add(-age)
	if err := os.Chtimes(path, at, at); err != nil {
		c.t.Fatal(err)
	}
}

// target leases a repo's target directory and fills it. A released one was
// last used age ago.
func (c capTest) target(repo string, age time.Duration) (*targetLease, string) {
	c.t.Helper()
	l, err := c.s.cacheEnv(context.Background(), repo, map[string]string{})
	if err != nil {
		c.t.Fatal(err)
	}
	bin := c.put(filepath.Join(l.target, "bin"), 0)
	l.release()
	c.age(l.lock.Name(), age)
	return l, bin
}

func (c capTest) hold(repo string) *targetLease {
	c.t.Helper()
	l, err := c.s.cacheEnv(context.Background(), repo, map[string]string{})
	if err != nil {
		c.t.Fatal(err)
	}
	c.t.Cleanup(l.release)
	return l
}

func (c capTest) reap(mib float64) {
	c.s.cfg.Sandbox.CacheMaxGB = mib / 1024
	c.s.Reap(context.Background())
}

func (c capTest) check(want bool, paths ...string) {
	c.t.Helper()
	for _, path := range paths {
		if !filepath.IsAbs(path) {
			path = filepath.Join(c.cache, path)
		}
		if _, err := os.Lstat(path); (err == nil) != want {
			c.t.Errorf("%s exists = %v, want %v", path, err == nil, want)
		}
	}
}

func TestCapTrimsStaleGoBuildWhileRunsHold(t *testing.T) {
	c := newCapTest(t)
	c.hold("o/held")
	_, warm := c.target("o/warm", time.Minute)
	_, idle := c.target("o/idle", 48*time.Hour)
	oldest := c.put("gobuild/00/a-d", 96*time.Hour)
	// A cached executable is a directory.
	exe := filepath.Dir(c.put("gobuild/01/b-d/tool", 0))
	c.age(exe, 72*time.Hour)
	old := c.put("gobuild/02/c-a", 48*time.Hour)
	recent := c.put("gobuild/03/d-d", time.Hour)

	c.reap(4.5) // 6 MiB
	c.check(false, oldest, exe)
	c.check(true, old, recent, warm, idle)
	if size := diskUsage(c.cache); size > 9<<19 {
		t.Errorf("cache is %d bytes, over its limit", size)
	}

	// The recent entry alone is over this limit, so the warm directory stays.
	c.reap(0.5)
	c.check(false, old, idle)
	c.check(true, recent, warm)
}

func TestCapKeepsWarmTargetWhenSharedCachesAreTheExcess(t *testing.T) {
	c := newCapTest(t)
	_, warm := c.target("o/warm", time.Minute)
	mod := c.put("gomod/m/a", 0)
	c.put("gomod/m/b", 0)

	c.reap(1.5)
	c.check(false, mod)
	c.check(true, warm)
}

func TestCapKeepsWhatIsNotFetchedAgain(t *testing.T) {
	c := newCapTest(t)
	settings := filepath.Join(c.cache, "rustup", "settings.toml")
	c.put(settings, 0)
	if err := os.WriteFile(settings, []byte("default_toolchain = \"stable-x86_64\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	keep := []string{settings,
		c.put("rustup/toolchains/stable-x86_64/bin/rustc", 0),
		c.put("rustup/update-hashes/stable-x86_64", 0),
		c.put("cargo/bin/cargo-nextest", 0),
		c.put("gopath/bin/tool", 0),
	}
	gone := []string{
		c.put("rustup/toolchains/1.90.0-x86_64/bin/rustc", 0),
		c.put("rustup/update-hashes/1.90.0-x86_64", 0),
		c.put("rustup/downloads/part", 0),
		c.put("cargo/registry/crate", 0),
		c.put("cargo/git/repo", 0),
		c.put("gopath/pkg/sumdb", 0),
		c.put("gomod/m/a", 0),
		c.put("gobuild/00/a-d", 0),
	}

	c.reap(0.5)
	c.check(true, keep...)
	c.check(false, gone...)
}

// Agents write the shared caches, so a link in one must not lead the cleanup
// out of it.
func TestCapDoesNotFollowLinks(t *testing.T) {
	c := newCapTest(t)
	outside := t.TempDir()
	kept := c.put(filepath.Join(outside, "a-d"), 96*time.Hour)
	for _, link := range []string{"gobuild/00", "cargo/registry", "gopath/pkg", "rustup/toolchains", "rustup/downloads"} {
		path := filepath.Join(c.cache, link)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, path); err != nil {
			t.Fatal(err)
		}
	}
	c.put("gomod/m/a", 0)

	c.reap(0.001)
	c.check(true, kept)
}

func TestLeaseSaysWhenTheCacheIsBeingCapped(t *testing.T) {
	c := newCapTest(t)
	gate, err := lockGate(c.cache, syscall.LOCK_EX)
	if gate == nil {
		t.Fatal("no gate: ", err)
	}
	defer func() { _ = gate.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = c.s.cacheEnv(ctx, "o/r", map[string]string{})
	if err == nil || !strings.Contains(err.Error(), "being capped") {
		t.Errorf("err = %v, want it to say that the cache is being capped", err)
	}
}
