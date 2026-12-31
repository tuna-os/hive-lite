package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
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

// write writes a file. path is under the cache unless it is absolute.
func (c capTest) write(path, content string) {
	c.t.Helper()
	if !filepath.IsAbs(path) {
		path = filepath.Join(c.cache, path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		c.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		c.t.Fatal(err)
	}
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
	c.write(settings, "default_toolchain = \"stable-x86_64\"\n")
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
// out of it, neither while a run holds a lease nor when none does.
func TestCapDoesNotFollowLinks(t *testing.T) {
	links := []string{
		"gobuild", "gobuild/00", "gomod", "gopath", "gopath/pkg", "cargo", "cargo/registry", "cargo/git",
		"rustup", "rustup/toolchains", "rustup/downloads", "rustup/tmp",
	}
	for _, link := range links {
		for _, held := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s held=%v", link, held), func(t *testing.T) {
				c := newCapTest(t)
				c.put("filler", 0) // over the limit, and nothing removes it
				var lease *targetLease
				if held {
					lease = c.hold("o/held")
				}
				// Whatever the link stands for, outside has something to lose.
				outside := t.TempDir()
				var kept []string
				for _, path := range []string{"a-d", "00/a-d", "m/a", "pkg/a", "registry/a", "git/a", "downloads/a", "tmp/a", "toolchains/1.90.0/a"} {
					kept = append(kept, c.put(filepath.Join(outside, path), 96*time.Hour))
				}
				c.write(filepath.Join(outside, "settings.toml"), "default_toolchain = \"stable\"\n")
				path := filepath.Join(c.cache, link)
				// The lease has made the shared caches.
				if err := os.RemoveAll(path); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, path); err != nil {
					t.Fatal(err)
				}
				if link == "rustup/toolchains" {
					c.write(filepath.Join(c.cache, "rustup", "settings.toml"), "default_toolchain = \"stable\"\n")
				}

				c.reap(0.000001)
				c.check(true, kept...)
				lease.release()
			})
		}
	}
}

// Without knowing the default toolchain, none may go: rustup does not install
// it again unasked.
func TestCapKeepsToolchainsWithoutKnownDefault(t *testing.T) {
	for name, settings := range map[string]string{
		"no settings.toml": "",
		"no default":       "version = \"12\"\n",
		"empty default":    "default_toolchain = \"\"\n",
		"unreadable":       "default_toolchain = \n",
	} {
		t.Run(name, func(t *testing.T) {
			c := newCapTest(t)
			if settings != "" {
				c.write("rustup/settings.toml", settings)
			}
			kept := c.put("rustup/toolchains/stable-x86_64/bin/rustc", 0)
			mod := c.put("gomod/m/a", 0)

			c.reap(0.000001)
			c.check(true, kept)
			c.check(false, mod)
		})
	}
}

// Agents write settings.toml, so the daemon reads no more of it than rustup
// ever writes. A file that only starts well must not be taken for the whole.
func TestCapKeepsToolchainsWithOversizedSettings(t *testing.T) {
	c := newCapTest(t)
	c.write("rustup/settings.toml", "default_toolchain = \"stable\"\n#"+strings.Repeat("x", rustupSettingsMax))
	kept := c.put("rustup/toolchains/1.80-x86_64/bin/rustc", 0)
	mod := c.put("gomod/m/a", 0)

	c.reap(0.000001)
	c.check(true, kept)
	c.check(false, mod)
}

// A TOML decoder takes memory with the square of a dotted key's length: a small
// settings.toml would be enough to exhaust the daemon's.
func TestCapReadsHostileSettingsInLittleMemory(t *testing.T) {
	c := newCapTest(t)
	c.write("rustup/settings.toml", "default_toolchain = \"stable\"\n"+strings.Repeat("a.", 8<<10)+"a = 1\n")
	old := c.put("rustup/toolchains/1.80-x86_64/bin/rustc", 0)

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	c.reap(0.000001)
	runtime.ReadMemStats(&after)
	if got := (after.TotalAlloc - before.TotalAlloc) >> 20; got > 32 {
		t.Errorf("capping allocated %d MiB", got)
	}
	c.check(false, old)
}

// When the leases cannot be listed, a run may hold one.
func TestCapKeepsSharedCachesWhenLeasesCannotBeListed(t *testing.T) {
	c := newCapTest(t)
	c.write("leases", "not a directory")
	mod := c.put("gomod/m/a", 0)

	c.reap(0.000001)
	c.check(true, mod)
}

func TestCapMeasuresCacheDirBehindLink(t *testing.T) {
	c := newCapTest(t)
	link := filepath.Join(t.TempDir(), "cache")
	if err := os.Symlink(c.cache, link); err != nil {
		t.Fatal(err)
	}
	c.s.cfg.Sandbox.CacheDir = link
	mod := c.put("gomod/m/a", 0)

	c.reap(0.5)
	c.check(false, mod)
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

// An interrupted removal is finished by the next reap, also when the cache is
// under its limit or has none.
func TestReapRemovesLeftoverTrash(t *testing.T) {
	for name, mib := range map[string]float64{"under the limit": 1000, "limit off": 0} {
		t.Run(name, func(t *testing.T) {
			c := newCapTest(t)
			left := c.put("trash/123/m/a", 0)

			c.reap(mib)
			c.check(false, left, "trash")
		})
	}
}

// A removal that stops partway must leave no half of a cache entry or toolchain
// where the tools would take it for a whole one.
func TestCapLeavesNoPartialTreeWhenRemovalFails(t *testing.T) {
	c := newCapTest(t)
	c.write("rustup/settings.toml", "default_toolchain = \"stable\"\n")
	c.put("gomod/m@v1/a", 0)
	c.put("gomod/m@v1/b", 0)
	c.put("rustup/toolchains/1.90.0/bin/rustc", 0)
	c.put("rustup/toolchains/1.90.0/lib/std", 0)
	c.put("rustup/update-hashes/1.90.0", 0)
	real := removeTrash
	t.Cleanup(func() { removeTrash = real })
	removeTrash = func(dir string) error {
		// One file goes, then the removal stops.
		err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				return errors.Join(os.Remove(p), fs.SkipAll)
			}
			return err
		})
		return errors.Join(errors.New("stopped"), err)
	}

	c.reap(0.000001)
	c.check(false, "gomod/m@v1", "rustup/toolchains/1.90.0", "rustup/update-hashes/1.90.0")
	if size := diskUsage(filepath.Join(c.cache, "trash")); size < 1<<20 {
		t.Errorf("trash holds %d bytes, want what was not removed", size)
	}

	removeTrash = real
	c.reap(1000)
	c.check(false, "trash")
}

// Go makes module directories read-only, which a user other than root cannot
// move to another directory.
func TestCapRemovesReadOnlyModuleDir(t *testing.T) {
	c := newCapTest(t)
	c.put("gomod/m@v1/a", 0)
	dir := filepath.Join(c.cache, "gomod", "m@v1")
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

	c.reap(0.000001)
	c.check(false, dir, "trash/m@v1")
	if size := diskUsage(c.cache); size >= 1<<20 {
		t.Errorf("cache still holds %d bytes", size)
	}
}

func TestCapDoesNotFollowTrashLink(t *testing.T) {
	for name, mib := range map[string]float64{"over the limit": 0.000001, "limit off": 0} {
		t.Run(name, func(t *testing.T) {
			c := newCapTest(t)
			outside := t.TempDir()
			kept := c.put(filepath.Join(outside, "123", "a"), 0)
			if err := os.Symlink(outside, filepath.Join(c.cache, "trash")); err != nil {
				t.Fatal(err)
			}
			mod := c.put("gomod/m/a", 0)

			c.reap(mib)
			c.check(true, kept)
			c.check(mib == 0, mod)
			if fi, err := os.Lstat(filepath.Join(c.cache, "trash")); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
				t.Error("trash is still a link")
			}
		})
	}
}
