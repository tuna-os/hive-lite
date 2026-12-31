package main

import (
	"context"
	"encoding/hex"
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
)

// removeTrash deletes what is in the trash. Tests replace it.
var removeTrash = removeTree

// capCache keeps cache_dir at or under cache_max_gb, as far as runs allow:
//
//  1. Old build cache entries go, the oldest first, also while runs work.
//  2. Free target directories go, the least recently used first. If all of them
//     together are not enough and no run holds a lease, the shared caches are
//     emptied before them.
//  3. If it cannot get under the limit, a recently used target directory stays:
//     removing it would only make the next build cold.
func (s *Sandbox) capCache(ctx context.Context) {
	cache, limit := s.cfg.Sandbox.CacheDir, int64(s.cfg.Sandbox.CacheMaxGB*(1<<30))
	if cache == "" {
		return
	}
	// What an interrupted removal left goes first, with or without a limit. A
	// link in the trash's place is removed, not followed.
	if err := removeTrash(filepath.Join(cache, "trash")); err != nil {
		log.Printf("sandbox: capping %s: %v", cache, err)
	}
	if limit <= 0 {
		return
	}
	// cache_dir may be a link, which diskUsage would not follow.
	dir, err := filepath.EvalSymlinks(cache)
	if err != nil {
		log.Printf("sandbox: capping %s: %v", cache, err)
		return
	}
	size := diskUsage(dir)
	if size <= limit {
		return
	}
	// Older than this, no run that works now has used it: Go notes a use in the
	// entry's mtime when that is an hour old, and no step outlasts runTimeout.
	size -= trimGoBuild(cache, size-limit, time.Now().Add(-s.cfg.runTimeout()-2*time.Hour))
	if size <= limit {
		return
	}
	// No lease is taken while this is held. A busy gate is tried again at the
	// next reap.
	gate, err := lockGate(cache, syscall.LOCK_EX)
	if gate == nil {
		if err != nil {
			log.Printf("sandbox: capping %s: %v", cache, err)
		}
		return
	}
	defer func() { _ = gate.Close() }()

	free, busy := s.lockFreeTargets(ctx, cache)
	var freeable int64
	for _, f := range free {
		freeable += f.size
	}
	// Looking is no use of a directory: its age is put back.
	defer func() {
		for _, f := range free {
			_ = os.Chtimes(f.lock.Name(), f.used, f.used)
			_ = f.lock.Close()
		}
	}()

	if !busy {
		size = emptyShared(cache, size, limit+freeable)
	}
	hopeless := size-freeable > limit
	for _, f := range free {
		if size <= limit {
			break
		}
		if f.size == 0 || hopeless && time.Since(f.used) < extraTargetIdle {
			continue
		}
		if err := removeTarget(f.target); err != nil {
			log.Printf("sandbox: capping %s: %v", cache, err)
			continue
		}
		size -= f.size
		log.Printf("sandbox: removed %s to keep %s under its limit", f.target, cache)
	}
	if size > limit {
		log.Printf("sandbox: %s is still %d MiB over its limit; runs may use what is left or it cannot be removed", cache, (size-limit)>>20)
	}
}

type freeTarget struct {
	*targetLease
	size int64
}

// lockFreeTargets leases every target directory that nobody holds, the least
// recently used first. busy says that one of them is taken.
func (s *Sandbox) lockFreeTargets(ctx context.Context, cache string) (free []freeTarget, busy bool) {
	slots := map[string]bool{}
	targets, _ := os.ReadDir(filepath.Join(cache, "target"))
	for _, e := range targets {
		slots[strings.TrimSuffix(e.Name(), "@pruned")] = true
	}
	leases, err := os.ReadDir(filepath.Join(cache, "leases"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		// A run may hold one of those that cannot be listed.
		log.Printf("sandbox: capping %s: %v", cache, err)
		busy = true
	}
	for _, e := range leases {
		slots[e.Name()] = true
	}
	for slot := range slots {
		t, err := s.trySlot(ctx, cache, slot)
		if t == nil {
			if err != nil {
				log.Printf("sandbox: capping %s: %v", cache, err)
			}
			busy = true
			continue
		}
		n := diskUsage(t.target) + diskUsage(t.target+"@pruned")
		if n == 0 {
			t.used = time.Time{}
		}
		free = append(free, freeTarget{t, n})
	}
	slices.SortFunc(free, func(a, b freeTarget) int { return a.used.Compare(b.used) })
	return free, busy
}

// trimGoBuild removes entries of the Go build cache last used before cutoff,
// the oldest first, until need bytes are freed, and returns what it freed. Runs
// may use the cache at the same time and may have put links in it, or in its
// place, so it works through a root that no link leads out of.
func trimGoBuild(cache string, need int64, cutoff time.Time) (freed int64) {
	top, err := os.OpenRoot(cache)
	if err != nil {
		return 0
	}
	defer func() { _ = top.Close() }()
	if !realDir(top, "gobuild") {
		return 0
	}
	root, err := top.OpenRoot("gobuild")
	if err != nil {
		return 0
	}
	defer func() { _ = root.Close() }()
	dir := filepath.Join(cache, "gobuild")
	type entry struct {
		path string
		at   time.Time
		size int64
	}
	var old []entry
	subs, _ := fs.ReadDir(root.FS(), ".")
	for _, sub := range subs {
		// Entries are under 00 to ff. An executable's is a directory.
		if _, err := hex.DecodeString(sub.Name()); err != nil || len(sub.Name()) != 2 || !sub.IsDir() {
			continue
		}
		es, _ := fs.ReadDir(root.FS(), sub.Name())
		for _, e := range es {
			fi, err := e.Info()
			if err != nil || !fi.ModTime().Before(cutoff) {
				continue
			}
			path := filepath.Join(sub.Name(), e.Name())
			old = append(old, entry{path, fi.ModTime(), diskUsage(filepath.Join(dir, path))})
		}
	}
	slices.SortFunc(old, func(a, b entry) int { return a.at.Compare(b.at) })
	n := 0
	for _, e := range old {
		if freed >= need {
			break
		}
		if err := root.RemoveAll(e.path); err != nil {
			log.Printf("sandbox: trimming %s: %v", dir, err)
			continue
		}
		freed += e.size
		n++
	}
	if n > 0 {
		log.Printf("sandbox: removed %d old entries, %d MiB, from %s", n, freed>>20, dir)
	}
	return freed
}

// emptyShared removes what runs fetch or build again from the shared caches,
// until size is at most target, and returns the new size. The caller makes sure
// that no run holds a lease. Installed tools (cargo/bin, gopath/bin) and the
// default Rust toolchain stay, as nothing brings them back.
func emptyShared(cache string, size, target int64) int64 {
	root, err := os.OpenRoot(cache)
	if err != nil {
		log.Printf("sandbox: capping %s: %v", cache, err)
		return size
	}
	defer func() { _ = root.Close() }()
	// The build cache first, the toolchains last: they cost the most to get back.
	for _, part := range []string{"gobuild", "gomod", "gopath/pkg", "cargo/registry", "cargo/git", "rustup"} {
		if size <= target {
			break
		}
		dir := filepath.Join(cache, part)
		if !realDir(root, part) {
			continue
		}
		// What could not be deleted is still in the trash: it is not freed.
		trash := filepath.Join(cache, "trash")
		n := diskUsage(dir) + diskUsage(trash)
		if part == "rustup" {
			emptyRustup(root, cache)
		} else {
			emptyCacheDir(root, cache, part)
		}
		if freed := n - diskUsage(dir) - diskUsage(trash); freed > 0 {
			size -= freed
			log.Printf("sandbox: removed %d MiB from %s to keep %s under its limit", freed>>20, dir, cache)
		}
	}
	return size
}

// emptyRustup removes the downloads and the toolchains other than the default
// one, which settings.toml names and which rustup does not install unasked. A
// repo's pinned toolchain is installed again when a run needs it. While no
// default is known, every toolchain stays.
func emptyRustup(root *os.Root, cache string) {
	def, err := rustupDefault(filepath.Join(cache, "rustup", "settings.toml"))
	if err != nil {
		log.Printf("sandbox: keeping %s: %v", filepath.Join(cache, "rustup"), err)
		return
	}
	emptyCacheDir(root, cache, "rustup/downloads")
	emptyCacheDir(root, cache, "rustup/tmp")
	if def == "" || !realDir(root, "rustup/toolchains") {
		return
	}
	es, _ := os.ReadDir(filepath.Join(cache, "rustup", "toolchains"))
	for _, e := range es {
		name := e.Name()
		// A link is a toolchain someone built: it cannot be fetched again.
		if !e.IsDir() || name == def || strings.HasPrefix(name, def+"-") {
			continue
		}
		// The hash goes first: an interruption then leaves a toolchain without
		// one, never a hash without its toolchain.
		if realDir(root, "rustup/update-hashes") {
			_ = os.Remove(filepath.Join(cache, "rustup", "update-hashes", name))
		}
		if err := discard(cache, filepath.Join(cache, "rustup", "toolchains", name)); err != nil {
			log.Printf("sandbox: capping %s: %v", cache, err)
		}
	}
}

// rustupSettingsMax is more than rustup ever writes to its settings.toml.
const rustupSettingsMax = 64 << 10

// rustupDefault is the default toolchain that the settings.toml at path names,
// and "" when there is no file or it names none. Agents write the file: it is
// neither followed nor waited for, and no more than rustupSettingsMax is read.
// It is not given to a TOML decoder, whose memory grows with the square of a
// dotted key's length. rustup writes the name as a quoted string above the first
// table; anything else is an error.
func rustupDefault(path string) (string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	if fi, err := f.Stat(); err != nil {
		return "", err
	} else if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", path)
	}
	b, err := io.ReadAll(io.LimitReader(f, rustupSettingsMax+1))
	if err != nil {
		return "", err
	}
	if len(b) > rustupSettingsMax {
		return "", fmt.Errorf("%s is over %d bytes", path, rustupSettingsMax)
	}
	for line := range strings.Lines(string(b)) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			break
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(key) != "default_toolchain" {
			continue
		}
		name, err := strconv.Unquote(strings.TrimSpace(value))
		if err != nil {
			return "", fmt.Errorf("%s: default_toolchain: %w", path, err)
		}
		return name, nil
	}
	return "", nil
}

// emptyCacheDir removes what is in the directory rel of the cache. The directory
// stays, with its owner. Agents write the shared caches: a link on the way to
// rel must not lead the removal out.
func emptyCacheDir(root *os.Root, cache, rel string) {
	if !realDir(root, rel) {
		return
	}
	dir := filepath.Join(cache, rel)
	es, _ := os.ReadDir(dir)
	for _, e := range es {
		if err := discard(cache, filepath.Join(dir, e.Name())); err != nil {
			log.Printf("sandbox: capping %s: %v", cache, err)
		}
	}
}

// discard removes path, an entry of the cache that the tools trust by its name.
// It is renamed into the trash, which no run mounts, and deleted there, so that
// an interrupted removal leaves no half of it under that name. When the rename
// fails, the entry stays as it is.
func discard(cache, path string) error {
	trash := filepath.Join(cache, "trash")
	if err := os.Mkdir(trash, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	if fi, err := os.Lstat(trash); err != nil {
		return err
	} else if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", trash)
	}
	to, err := os.MkdirTemp(trash, "")
	if err != nil {
		return err
	}
	// Only root moves a read-only directory, as Go's module directories are, to
	// another parent. Lstat keeps the chmod off links.
	if fi, err := os.Lstat(path); err == nil && fi.IsDir() && fi.Mode()&0o200 == 0 {
		if err := os.Chmod(path, fi.Mode()|0o200); err != nil {
			log.Printf("sandbox: capping %s: %v", cache, err)
		}
	}
	if err := os.Rename(path, filepath.Join(to, filepath.Base(path))); err != nil {
		_ = os.Remove(to)
		return err
	}
	return removeTrash(to)
}

// lockGate takes cache_dir's gate without waiting: shared to take a lease,
// exclusive to cap the cache. It returns neither a file nor an error when the
// gate is taken.
func lockGate(cache string, how int) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(cache, "gate.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			err = nil
		}
		return nil, err
	}
	return f, nil
}

// diskUsage is the space the files under dir take on disk, a hard-linked file
// counted once. What cannot be read counts as nothing.
func diskUsage(dir string) int64 {
	var total int64
	seen := map[uint64]bool{}
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok || seen[st.Ino] {
			return nil
		}
		// Only these are met again. Agents decide how many other files there are.
		if !d.IsDir() && st.Nlink > 1 {
			seen[st.Ino] = true
		}
		total += st.Blocks * 512
		return nil
	})
	return total
}
