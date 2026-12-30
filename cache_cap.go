package main

import (
	"context"
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// capCache keeps cache_dir at or under cache_max_gb. Free target directories go
// first, the least recently used before the others. The shared caches are
// emptied only if that is not enough and no run holds a lease.
func (s *Sandbox) capCache(ctx context.Context) {
	cache, limit := s.cfg.Sandbox.CacheDir, int64(s.cfg.Sandbox.CacheMaxGB*(1<<30))
	if cache == "" || limit <= 0 {
		return
	}
	size := diskUsage(cache)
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

	used := map[string]time.Time{} // by slot; zero without a lease file
	targets, _ := os.ReadDir(filepath.Join(cache, "target"))
	for _, e := range targets {
		used[strings.TrimSuffix(e.Name(), "@pruned")] = time.Time{}
	}
	leases, _ := os.ReadDir(filepath.Join(cache, "leases"))
	for _, e := range leases {
		if fi, err := e.Info(); err == nil {
			used[e.Name()] = fi.ModTime()
		}
	}
	var slots []string
	for slot := range used {
		slots = append(slots, slot)
	}
	slices.SortFunc(slots, func(a, b string) int { return used[a].Compare(used[b]) })

	busy := false
	for _, slot := range slots {
		if size <= limit {
			return
		}
		t, err := s.trySlot(ctx, cache, slot)
		if t == nil {
			if err != nil {
				log.Printf("sandbox: capping %s: %v", cache, err)
			}
			busy = true
			continue
		}
		n := diskUsage(t.target) + diskUsage(t.target+"@pruned")
		if err := removeTarget(t.target); err != nil {
			log.Printf("sandbox: capping %s: %v", cache, err)
		} else if n > 0 {
			size -= n
			log.Printf("sandbox: removed %s to keep %s under its limit", t.target, cache)
		}
		// Looking is no use of the directory: its age is put back.
		_ = os.Chtimes(t.lock.Name(), t.used, t.used)
		_ = t.lock.Close()
	}
	// The build cache first, the toolchains last: they cost the most to get back.
	for _, name := range []string{"gobuild", "gomod", "gopath", "cargo", "rustup"} {
		if size <= limit || busy {
			break
		}
		// The directory stays, with its owner.
		dir := filepath.Join(cache, name)
		n := diskUsage(dir)
		es, _ := os.ReadDir(dir)
		for _, e := range es {
			if err := removeTree(filepath.Join(dir, e.Name())); err != nil {
				log.Printf("sandbox: capping %s: %v", cache, err)
			}
		}
		size -= n - diskUsage(dir)
		log.Printf("sandbox: emptied %s to keep %s under its limit", dir, cache)
	}
	if size > limit {
		log.Printf("sandbox: %s is still %d MiB over its limit; runs hold what is left or it cannot be removed", cache, (size-limit)>>20)
	}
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
		seen[st.Ino] = !d.IsDir() && st.Nlink > 1
		total += st.Blocks * 512
		return nil
	})
	return total
}
