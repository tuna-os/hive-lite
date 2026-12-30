package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/hivecommons/hive/crux/kubejob"
	"github.com/hivecommons/hive/crux/sandbox"
)

func TestOverlappingRunsGetTheirOwnCargoTarget(t *testing.T) {
	cfg := &Config{DataDir: t.TempDir()}
	cfg.Sandbox.Engine, cfg.Sandbox.CacheDir = "local", t.TempDir()
	cfg.Governor.RunTimeoutSec = 60
	s := &Sandbox{cfg: cfg}
	out := t.TempDir()

	// Each run notes its target directory, then stays until `peers` runs have,
	// so that all of them hold theirs at once. The verify command does the same.
	script := func(name, peers, exit string) []string {
		return []string{"sh", "-c", `cat >/dev/null 2>&1 </dev/null
echo "$CARGO_TARGET_DIR" > "` + out + `/` + name + `"
i=0; while [ "$(ls "` + out + `" | wc -l)" -lt ` + peers + ` ] && [ $i -lt 200 ]; do sleep 0.05; i=$((i+1)); done
echo "{}"
exit ` + exit}
	}
	target := func(name string) string {
		b, err := os.ReadFile(filepath.Join(out, name))
		if err != nil {
			t.Fatalf("%s did not run: %v", name, err)
		}
		return strings.TrimSpace(string(b))
	}
	run := func(name, peers, exit string) {
		a := &Agent{Name: name, Backend: "process", Cmd: script(name, peers, exit)}
		res := s.Run(context.Background(), name, "o/r", a, t.TempDir(), "p", json.RawMessage(`{"type":"object"}`), 0)
		if res.Err != nil && exit == "0" {
			t.Error(name, res.Err)
		}
	}
	overlap := func(names ...string) {
		var wg sync.WaitGroup
		for _, n := range names {
			wg.Add(1)
			go func() {
				defer wg.Done()
				run(n, "2", "0")
			}()
		}
		wg.Wait()
	}

	overlap("a", "b")
	a, b := target("a"), target("b")
	if a == b {
		t.Fatalf("overlapping runs share CARGO_TARGET_DIR %s", a)
	}
	for _, p := range [][2]string{{a, b}, {b, a}} {
		if strings.HasPrefix(p[0]+"/", p[1]+"/") {
			t.Errorf("target %s is inside %s", p[0], p[1])
		}
	}

	// Released slots are reused, also after a failed run, so builds stay warm.
	os.RemoveAll(out)
	os.MkdirAll(out, 0o755)
	run("failed", "1", "1")
	run("next", "1", "0")
	warm := filepath.Join(cfg.Sandbox.CacheDir, "target", "o_r")
	for _, n := range []string{"failed", "next"} {
		if got := target(n); got != warm {
			t.Errorf("%s: target %s, want the released %s", n, got, warm)
		}
	}

	// A verify beside another item's run does not build in that run's directory.
	os.RemoveAll(out)
	os.MkdirAll(out, 0o755)
	cfg.Verify = map[string][]string{"o/r": script("verify", "2", "0")}
	r := &Roles{cfg: cfg, sb: s}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		run("other", "2", "0")
	}()
	if err := r.verify(context.Background(), "o/r", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if v, o := target("verify"), target("other"); v == o {
		t.Fatalf("verify and another run share CARGO_TARGET_DIR %s", v)
	}
}

// outlivingPodman stands in for podman. As with a real one, the container it starts
// is not part of the client: killing the client leaves it running until
// "podman rm". With a file "exit" in its directory a run ends by itself, and
// with "stuck" a removal fails.
const outlivingPodman = `#!/bin/sh
d="$FAKE_PODMAN"
case "$1" in
run)
	name=unnamed
	while [ $# -gt 0 ]; do
		case "$1" in
		--name) name=$2; shift ;;
		-v) echo "$2" >> "$d/volumes" ;;
		esac
		shift
	done
	# What is running when this one starts, and where this one builds.
	echo "$CARGO_TARGET_DIR $(ls "$d/up" | wc -l)" >> "$d/runs"
	[ -e "$d/exit" ] && exit 0
	setsid sleep 60 </dev/null >/dev/null 2>&1 &
	echo $! > "$d/up/$name"
	sleep 60 </dev/null >/dev/null 2>&1
	;;
rm)
	[ -e "$d/stuck" ] && exit 125
	for name; do :; done
	[ -e "$d/up/$name" ] && kill "$(cat "$d/up/$name")" && rm "$d/up/$name"
	exit 0
	;;
esac
`

type podmanFake struct {
	t   *testing.T
	dir string
}

func newPodmanFake(t *testing.T) *podmanFake {
	t.Helper()
	bin, dir := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "podman"), []byte(outlivingPodman), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "up"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	// The launch hands podman the run's environment and the allowlist only.
	t.Setenv("FAKE_PODMAN", dir)
	old := podmanHostEnv
	podmanHostEnv = append(slices.Clone(old), "FAKE_PODMAN")
	t.Cleanup(func() {
		podmanHostEnv = old
		for _, n := range (&podmanFake{t, dir}).up() {
			b, _ := os.ReadFile(filepath.Join(dir, "up", n))
			_ = exec.Command("kill", strings.TrimSpace(string(b))).Run()
		}
	})
	return &podmanFake{t, dir}
}

func (p *podmanFake) up() []string {
	es, _ := os.ReadDir(filepath.Join(p.dir, "up"))
	var names []string
	for _, e := range es {
		names = append(names, e.Name())
	}
	return names
}

func (p *podmanFake) lines(file string) []string {
	b, _ := os.ReadFile(filepath.Join(p.dir, file))
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func (p *podmanFake) set(file string, on bool) {
	p.t.Helper()
	path := filepath.Join(p.dir, file)
	if !on {
		_ = os.Remove(path)
	} else if err := os.WriteFile(path, nil, 0o644); err != nil {
		p.t.Fatal(err)
	}
}

func podmanSandbox(t *testing.T, cache string) *Sandbox {
	cfg := &Config{DataDir: t.TempDir()}
	cfg.Sandbox.Engine, cfg.Sandbox.Image, cfg.Sandbox.CacheDir = "podman", "img", cache
	cfg.Governor.RunTimeoutSec = 3
	cfg.Verify = map[string][]string{"o/r": {"cargo", "test"}}
	return &Sandbox{cfg: cfg}
}

func processRun(t *testing.T, s *Sandbox, ctx context.Context) StepResult {
	a := &Agent{Name: "a", Backend: "process", Cmd: []string{"true"}}
	return s.Run(ctx, newRunID(), "o/r", a, t.TempDir(), "p", json.RawMessage(`{"type":"object"}`), 0)
}

// A run that is stopped, by any of these, leaves no container to build in the
// directory that the next run is given.
func TestKilledRunsContainerIsGoneBeforeItsTargetIsLeasedAgain(t *testing.T) {
	stops := map[string]func(t *testing.T, s *Sandbox){
		"timeout": func(t *testing.T, s *Sandbox) { processRun(t, s, context.Background()) },
		"cancel": func(t *testing.T, s *Sandbox) {
			s.cfg.Governor.RunTimeoutSec = 60
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go func() { // once the container is up
				for i := 0; i < 1000 && len((&podmanFake{dir: os.Getenv("FAKE_PODMAN")}).up()) == 0; i++ {
					time.Sleep(10 * time.Millisecond)
				}
				cancel()
			}()
			processRun(t, s, ctx)
		},
		"watchdog": func(t *testing.T, s *Sandbox) {
			s.cfg.Governor.RunTimeoutSec, s.cfg.Governor.IdleTimeoutSec = 60, 3
			s.idlePoll = 50 * time.Millisecond
			lease, err := s.cacheEnv(context.Background(), "o/r", map[string]string{})
			if err != nil {
				t.Fatal(err)
			}
			defer lease.release()
			l := &watchLauncher{s: s, g: &grant{}, lease: lease}
			l.g.last.Store(time.Now().UnixNano())
			_, _ = l.Run(context.Background(), sandbox.LaunchSpec{Image: "img", Name: "crux-step-w-1-1", Workspace: t.TempDir(),
				Command: []string{"true"}, EnvAllowlist: podmanHostEnv, Env: map[string]string{"CARGO_TARGET_DIR": lease.target}})
			if !l.idleKill.Load() {
				t.Fatal("the watchdog did not stop the run")
			}
		},
		"verify timeout": func(t *testing.T, s *Sandbox) {
			if err := (&Roles{cfg: s.cfg, sb: s}).verify(context.Background(), "o/r", t.TempDir()); err == nil {
				t.Fatal("verify did not time out")
			}
		},
	}
	for name, stop := range stops {
		t.Run(name, func(t *testing.T) {
			p := newPodmanFake(t)
			s := podmanSandbox(t, t.TempDir())
			stop(t, s)
			if up := p.up(); len(up) != 0 {
				t.Errorf("still running after the stop: %v", up)
			}
			p.set("exit", true)
			processRun(t, s, context.Background())
			runs := p.lines("runs")
			warm := filepath.Join(s.cfg.Sandbox.CacheDir, "target", "o_r") + " 0"
			if len(runs) != 2 || runs[0] != warm || runs[1] != warm {
				t.Errorf("runs (target, containers then running): %q, want twice %q", runs, warm)
			}
		})
	}
}

// A container that cannot be removed keeps its directory, also from a daemon
// that was started since, until it is gone.
func TestTargetStaysTakenWhileItsContainerMayRun(t *testing.T) {
	p := newPodmanFake(t)
	cache := t.TempDir()
	slot := filepath.Join(cache, "target", "o_r")
	p.set("stuck", true)
	processRun(t, podmanSandbox(t, cache), context.Background())
	if len(p.up()) != 1 {
		t.Fatalf("the fake container is not running: %v", p.up())
	}
	p.set("exit", true)
	restarted := podmanSandbox(t, cache)
	processRun(t, restarted, context.Background())
	if got := p.lines("runs"); len(got) != 2 || got[1] != slot+"@1 1" {
		t.Fatalf("runs = %q, want the second in %s@1", got, slot)
	}
	p.set("stuck", false)
	processRun(t, restarted, context.Background())
	if got := p.lines("runs"); len(got) != 3 || got[2] != slot+" 0" {
		t.Fatalf("runs = %q, want the third in %s with the old container removed", got, slot)
	}
}

// A new daemon removes the container that the old one left when it takes the
// directory, and leaves alone what a live daemon holds.
func TestNewDaemonAndOldContainers(t *testing.T) {
	p := newPodmanFake(t)
	cache := t.TempDir()
	ctx := context.Background()
	old := podmanSandbox(t, cache)
	lease, err := old.cacheEnv(ctx, "o/r", map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	if err := lease.use("crux-step-old-1-1"); err != nil {
		t.Fatal(err)
	}
	sleeper := exec.Command("setsid", "sleep", "60")
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sleeper.Process.Kill(); _ = sleeper.Wait() }()
	if err := os.WriteFile(filepath.Join(p.dir, "up", "crux-step-old-1-1"), fmt.Appendln(nil, sleeper.Process.Pid), 0o644); err != nil {
		t.Fatal(err)
	}

	other, err := podmanSandbox(t, cache).cacheEnv(ctx, "o/r", map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	if other.target == lease.target || len(p.up()) != 1 {
		t.Fatalf("a held target was taken (%s) or its container removed (%v)", other.target, p.up())
	}
	other.release()

	lease.release() // as the old daemon's death does: nothing was forgotten
	next, err := podmanSandbox(t, cache).cacheEnv(ctx, "o/r", map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	defer next.release()
	if next.target != lease.target || len(p.up()) != 0 {
		t.Fatalf("target %s, containers %v; want %s with its old container removed", next.target, p.up(), lease.target)
	}
}

// The local engine has no container to remove. A process that outlives its run
// keeps the directory instead.
func TestLocalProcessLeftBehindKeepsItsTarget(t *testing.T) {
	cfg := &Config{DataDir: t.TempDir()}
	cfg.Sandbox.Engine, cfg.Sandbox.CacheDir = "local", t.TempDir()
	cfg.Governor.RunTimeoutSec = 60
	s := &Sandbox{cfg: cfg}
	pid := filepath.Join(t.TempDir(), "pid")
	cfg.Verify = map[string][]string{"o/r": {"sh", "-c", "setsid sleep 60 </dev/null >/dev/null 2>&1 & echo $! > " + pid}}
	if err := (&Roles{cfg: cfg, sb: s}).verify(context.Background(), "o/r", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(pid)
	if err != nil {
		t.Fatal(err)
	}
	kill := func() { _ = exec.Command("kill", strings.TrimSpace(string(b))).Run() }
	defer kill()
	slot := filepath.Join(cfg.Sandbox.CacheDir, "target", "o_r")
	take := func() string {
		lease, err := s.cacheEnv(context.Background(), "o/r", map[string]string{})
		if err != nil {
			t.Fatal(err)
		}
		defer lease.release()
		return lease.target
	}
	if got := take(); got != slot+"@1" {
		t.Errorf("target %s while the process lives, want %s@1", got, slot)
	}
	kill()
	got := take()
	for i := 0; i < 100 && got != slot; i++ {
		time.Sleep(50 * time.Millisecond)
		got = take()
	}
	if got != slot {
		t.Errorf("target %s after the process ended, want %s", got, slot)
	}
}

// A run sees its own target directory and the shared caches, not the other
// targets.
func TestRunMountsOnlyItsOwnTarget(t *testing.T) {
	cache := t.TempDir()
	want := []string{}
	for _, d := range []string{"rustup", "cargo", "gomod", "gobuild", "gopath", "target/o_r@1"} {
		want = append(want, filepath.Join(cache, d))
	}
	t.Run("podman", func(t *testing.T) {
		p := newPodmanFake(t)
		p.set("exit", true)
		s := podmanSandbox(t, cache)
		held, err := s.cacheEnv(context.Background(), "o/r", map[string]string{})
		if err != nil {
			t.Fatal(err)
		}
		defer held.release()
		processRun(t, s, context.Background())
		var got []string
		for _, v := range p.lines("volumes") {
			part := strings.Split(v, ":")
			if part[0] == cache || strings.HasPrefix(part[0], cache+"/") {
				if part[1] != part[0] || part[2] != "z" {
					t.Errorf("mount %s", v)
				}
				got = append(got, part[0])
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("cache mounts %v, want %v", got, want)
		}
	})
	t.Run("kube", func(t *testing.T) {
		s := podmanSandbox(t, cache)
		c := s.cfg
		c.Sandbox.Engine, c.Sandbox.Kube.Claim, c.Sandbox.Kube.CacheClaim = "kube", "data", "cache"
		held, err := s.cacheEnv(context.Background(), "o/r", map[string]string{})
		if err != nil {
			t.Fatal(err)
		}
		defer held.release()
		lease, err := s.cacheEnv(context.Background(), "o/r", map[string]string{})
		if err != nil {
			t.Fatal(err)
		}
		defer lease.release()
		lr, err := (&watchLauncher{s: s, lease: lease}).kubeLauncher(sandbox.LaunchSpec{Workspace: filepath.Join(c.DataDir, "work", "x")})
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, v := range lr.Options.ExtraVolumes {
			if v.Claim == "cache" {
				if v.ReadOnly || filepath.Join(cache, v.SubPath) != v.MountPath {
					t.Errorf("mount %+v", v)
				}
				got = append(got, v.MountPath)
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("cache mounts %v, want %v", got, want)
		}
	})
}

// A Job or a terminating pod of an earlier launch keeps its directory.
func TestKubeTargetStaysTakenWhileItsPodRuns(t *testing.T) {
	var mu sync.Mutex
	job, phase := true, "Running"
	var deleted []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if sel := r.URL.Query().Get("labelSelector"); r.Method == http.MethodGet && !strings.Contains(sel, "hive.kubestellar.io/agent=crux-step-old-1-1") {
			t.Errorf("selector %q", sel)
		}
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/jobs") && job:
			_, _ = w.Write([]byte(`{"items":[{"metadata":{"name":"j1"},"status":{"active":1}}]}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pods") && phase != "":
			_, _ = w.Write([]byte(`{"items":[{"status":{"phase":"` + phase + `"}}]}`))
		case r.Method == http.MethodDelete:
			deleted = append(deleted, r.URL.Path)
			job = false
			_, _ = w.Write([]byte(`{}`))
		default:
			_, _ = w.Write([]byte(`{"items":[]}`))
		}
	}))
	defer srv.Close()
	s := podmanSandbox(t, t.TempDir())
	s.cfg.Sandbox.Engine = "kube"
	s.tuneKube = func(l *kubejob.Launcher) { l.APIServer, l.Namespace, l.HTTPClient = srv.URL, "ns", srv.Client() }
	take := func() *targetLease {
		lease, err := s.cacheEnv(context.Background(), "o/r", map[string]string{})
		if err != nil {
			t.Fatal(err)
		}
		return lease
	}
	first := take()
	if err := first.use("crux-step-old-1-1"); err != nil {
		t.Fatal(err)
	}
	first.release()
	for _, why := range []string{"its Job is unfinished", "its pod is terminating"} {
		next := take()
		if next.target == first.target {
			t.Errorf("leased while %s", why)
		}
		next.release()
	}
	if len(deleted) != 1 || !strings.HasSuffix(deleted[0], "/namespaces/ns/jobs/j1") {
		t.Errorf("deleted %v, want the orphaned Job", deleted)
	}
	mu.Lock()
	phase = "Failed"
	mu.Unlock()
	next := take()
	defer next.release()
	if next.target != first.target {
		t.Errorf("target %s once the pod ended, want %s", next.target, first.target)
	}
}

// Launches that cannot be cleared keep their directories, but must not make
// ever more of them.
func TestStuckContainersDoNotGrowTargets(t *testing.T) {
	p := newPodmanFake(t)
	cache := t.TempDir()
	s := podmanSandbox(t, cache)
	s.cfg.Governor.RunTimeoutSec, s.cfg.Governor.MaxParallel, s.leasePoll = 1, 1, 50*time.Millisecond
	p.set("stuck", true)
	var last StepResult
	for range 4 {
		last = processRun(t, s, context.Background())
	}
	dirs, err := filepath.Glob(filepath.Join(cache, "target", "*"))
	if err != nil || len(dirs) != 2 {
		t.Fatalf("target directories %v (%v), want max_parallel+1 = 2", dirs, err)
	}
	if last.Err == nil || !strings.Contains(last.Err.Error(), "all 2 target directories of o/r are taken") {
		t.Errorf("err = %v", last.Err)
	}
}

// With every directory taken, a lease waits for one, and no longer than its
// context. A tuner's higher limit raises the number of directories.
func TestLeaseWaitsForAFreeTarget(t *testing.T) {
	cfg := &Config{}
	cfg.Sandbox.Engine, cfg.Sandbox.CacheDir = "local", t.TempDir()
	cfg.Governor.RunTimeoutSec, cfg.Governor.MaxParallel = 60, 1
	cfg.Tune.Enabled, cfg.Tune.Max = true, 2
	s := &Sandbox{cfg: cfg, leasePoll: 10 * time.Millisecond}
	take := func(ctx context.Context) (*targetLease, error) { return s.cacheEnv(ctx, "o/r", map[string]string{}) }
	var held []*targetLease
	for range 3 {
		l, err := take(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer l.release()
		held = append(held, l)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if l, err := take(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lease %v err %v, want the context's end", l, err)
	}
	time.AfterFunc(100*time.Millisecond, held[1].release)
	l, err := take(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer l.release()
	if l.target != held[1].target {
		t.Errorf("target %s, want the released %s", l.target, held[1].target)
	}
}

// An extra directory that nobody has leased for a while is removed. The first
// one, a held one and one that a launch may still build in are kept.
func TestIdleExtraTargetsArePruned(t *testing.T) {
	p := newPodmanFake(t)
	cache := t.TempDir()
	s := podmanSandbox(t, cache)
	s.cfg.Governor.MaxParallel = 5
	var leases []*targetLease
	for range 6 {
		l, err := s.cacheEnv(context.Background(), "o/r", map[string]string{})
		if err != nil {
			t.Fatal(err)
		}
		defer l.release()
		leases = append(leases, l)
	}
	first, idle, held, stuck, recent, leftover := leases[0], leases[1], leases[2], leases[3], leases[4], leases[5]
	for _, l := range []*targetLease{stuck, leftover} {
		if err := l.use("crux-step-old-" + filepath.Base(l.target)); err != nil {
			t.Fatal(err)
		}
	}
	age := func(l *targetLease) {
		old := time.Now().Add(-48 * time.Hour)
		if err := os.Chtimes(filepath.Join(cache, "leases", filepath.Base(l.target)), old, old); err != nil {
			t.Fatal(err)
		}
	}
	check := func(when string, l *targetLease, want bool) {
		t.Helper()
		_, err := os.Stat(l.target)
		if got := err == nil; got != want {
			t.Errorf("%s: %s exists = %v, want %v", when, l.target, got, want)
		}
	}
	for _, l := range []*targetLease{first, idle, stuck, recent, leftover} {
		l.release()
	}
	for _, l := range []*targetLease{first, idle, held, stuck, leftover} {
		age(l)
	}
	// As an interrupted removal of idle's directory would have left.
	trash := idle.target + "@pruned"
	if err := os.MkdirAll(trash, 0o755); err != nil {
		t.Fatal(err)
	}
	p.set("stuck", true)
	s.Reap(context.Background())
	if _, err := os.Stat(trash); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("leftover of an interrupted removal: %v", err)
	}
	check("removals fail", first, true)
	check("removals fail", idle, false)
	check("removals fail", held, true)
	check("removals fail", stuck, true)
	check("removals fail", recent, true)
	check("removals fail", leftover, true)

	// Once the old container can be removed, the directory goes too.
	p.set("stuck", false)
	age(leftover)
	s.Reap(context.Background())
	check("removals work", leftover, false)
	check("removals work", first, true)
	check("removals work", held, true)

	// A release counts as a use, however long the lease lasted.
	age(held)
	held.release()
	s.Reap(context.Background())
	check("just released", held, true)
}

// A new directory is handed to the user that local runs are started as.
func TestNewLocalTargetIsOwnedByTheRunsUser(t *testing.T) {
	var owned []string
	old := lchown
	lchown = func(path string, uid, gid int) error {
		owned = append(owned, fmt.Sprintf("%s %d:%d", path, uid, gid))
		return nil
	}
	t.Cleanup(func() { lchown = old })
	cfg := &Config{}
	cfg.Sandbox.Engine, cfg.Sandbox.CacheDir = "local", t.TempDir()
	cfg.Sandbox.UID, cfg.Sandbox.GID = 1234, 5678
	s := &Sandbox{cfg: cfg}
	take := func() *targetLease {
		l, err := s.cacheEnv(context.Background(), "o/r", map[string]string{})
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	a, b := take(), take()
	a.release()
	b.release()
	take().release() // not new: it is not handed over again
	want := []string{a.target + " 1234:5678", b.target + " 1234:5678"}
	if !slices.Equal(owned, want) {
		t.Errorf("owned %v, want %v", owned, want)
	}
}

// What is left of the note after a launch is dropped is exactly the others.
func TestLeaseFileAfterForget(t *testing.T) {
	cfg := &Config{}
	cfg.Sandbox.Engine, cfg.Sandbox.CacheDir = "local", t.TempDir()
	cfg.Governor.RunTimeoutSec = 60
	l, err := (&Sandbox{cfg: cfg}).cacheEnv(context.Background(), "o/r", map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	defer l.release()
	check := func(want string) {
		t.Helper()
		b, err := os.ReadFile(l.lock.Name())
		if err != nil || string(b) != want {
			t.Errorf("lease file %q (%v), want %q", b, err, want)
		}
	}
	for _, step := range []struct {
		do         func(string) error
		name, want string
	}{
		{l.use, "a-long-launch-name", "a-long-launch-name\n"},
		{l.use, "b", "a-long-launch-name\nb\n"},
		{l.forget, "a-long-launch-name", "b\n"},
		{l.forget, "b", ""},
	} {
		if err := step.do(step.name); err != nil {
			t.Fatal(err)
		}
		check(step.want)
	}
}

// A note that cannot be written, as on a full disk, leaves the old one.
func TestFailedLeaseWriteKeepsTheNote(t *testing.T) {
	cfg := &Config{}
	cfg.Sandbox.Engine, cfg.Sandbox.CacheDir = "local", t.TempDir()
	cfg.Governor.RunTimeoutSec = 60
	l, err := (&Sandbox{cfg: cfg}).cacheEnv(context.Background(), "o/r", map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	defer l.release()
	if err := l.use("old"); err != nil {
		t.Fatal(err)
	}
	var lim syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &lim); err != nil {
		t.Fatal(err)
	}
	none := lim
	none.Cur = 0
	// The limit is the whole process's: nothing but the write runs under it, and
	// this test must not be parallel.
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &none); err != nil {
		t.Fatal(err)
	}
	werr := l.use("new")
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &lim); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(werr, syscall.EFBIG) {
		t.Errorf("err = %v, want the write refused", werr)
	}
	if b, err := os.ReadFile(l.lock.Name()); err != nil || string(b) != "old\n" {
		t.Errorf("lease file %q (%v), want %q", b, err, "old\n")
	}
}

// Finding a directory still taken is no use of it, and is said only once until
// the directory was leased again or the reason changes.
func TestFailedLeaseAttemptKeepsMtimeAndLogsOnce(t *testing.T) {
	p := newPodmanFake(t)
	cache := t.TempDir()
	s := podmanSandbox(t, cache)
	ctx := context.Background()
	var out bytes.Buffer
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	file := filepath.Join(cache, "leases", "o_r")
	leave := func() {
		t.Helper()
		l, err := s.cacheEnv(ctx, "o/r", map[string]string{})
		if err != nil {
			t.Fatal(err)
		}
		defer l.release()
		if err := l.use("crux-step-old-1-1"); err != nil {
			t.Fatal(err)
		}
	}
	attempts := func() {
		t.Helper()
		old := time.Now().Add(-48 * time.Hour).Truncate(time.Second)
		if err := os.Chtimes(file, old, old); err != nil {
			t.Fatal(err)
		}
		for range 3 {
			if l, err := s.trySlot(ctx, cache, "o_r"); l != nil || err != nil {
				t.Fatalf("lease %v err %v, want the directory taken", l, err)
			}
		}
		fi, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}
		if !fi.ModTime().Equal(old) {
			t.Errorf("mtime %s after failed attempts, want %s", fi.ModTime(), old)
		}
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	for round := 1; round <= 2; round++ {
		p.set("stuck", false)
		leave() // leases the directory, and leaves a launch noted
		p.set("stuck", true)
		attempts()
		if n := strings.Count(out.String(), "stays taken"); n != round {
			t.Errorf("round %d: logged %d times, want %d:\n%s", round, n, round, out.String())
		}
	}
	// A second launch keeps it too, which changes what is said.
	if err := os.WriteFile(file, []byte("crux-step-old-1-1\ncrux-step-old-2-1"), 0o600); err != nil {
		t.Fatal(err)
	}
	attempts()
	if n := strings.Count(out.String(), "stays taken"); n != 3 {
		t.Errorf("changed reason: logged %d times, want 3:\n%s", n, out.String())
	}
}

// The pass that deletes an orphaned Job leaves the directory as idle as it was,
// so the next one removes it once the pod has ended.
func TestPruneAfterOrphanedJob(t *testing.T) {
	var mu sync.Mutex
	job, phase := true, "Running"
	deletes := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/jobs") && job:
			_, _ = w.Write([]byte(`{"items":[{"metadata":{"name":"j1"},"status":{"active":1}}]}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pods"):
			_, _ = w.Write([]byte(`{"items":[{"status":{"phase":"` + phase + `"}}]}`))
		case r.Method == http.MethodDelete:
			deletes++
			job = false
			_, _ = w.Write([]byte(`{}`))
		default:
			_, _ = w.Write([]byte(`{"items":[]}`))
		}
	}))
	defer srv.Close()
	cache := t.TempDir()
	s := podmanSandbox(t, cache)
	s.cfg.Sandbox.Engine = "kube"
	s.tuneKube = func(l *kubejob.Launcher) { l.APIServer, l.Namespace, l.HTTPClient = srv.URL, "ns", srv.Client() }
	var leases []*targetLease
	for range 2 {
		l, err := s.cacheEnv(context.Background(), "o/r", map[string]string{})
		if err != nil {
			t.Fatal(err)
		}
		defer l.release()
		leases = append(leases, l)
	}
	extra := leases[1]
	if err := extra.use("crux-step-old-1-1"); err != nil {
		t.Fatal(err)
	}
	extra.release()
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(filepath.Join(cache, "leases", filepath.Base(extra.target)), old, old); err != nil {
		t.Fatal(err)
	}
	s.Reap(context.Background())
	if _, err := os.Stat(extra.target); err != nil || deletes != 1 {
		t.Fatalf("first pass: directory %v, %d deletes; want it kept and the Job deleted", err, deletes)
	}
	mu.Lock()
	phase = "Succeeded"
	mu.Unlock()
	s.Reap(context.Background())
	if _, err := os.Stat(extra.target); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("second pass: directory still there (%v)", err)
	}
}

// An agent's probe belongs to no repo.
func TestRunWithoutARepoLeasesATarget(t *testing.T) {
	cfg := &Config{DataDir: t.TempDir()}
	cfg.Sandbox.Engine, cfg.Sandbox.CacheDir = "local", t.TempDir()
	cfg.Governor.RunTimeoutSec = 60
	a := &Agent{Name: "a", Backend: "process", Cmd: []string{"sh", "-c", "echo '{}'"}}
	res := (&Sandbox{cfg: cfg}).Run(context.Background(), "probe", "", a, t.TempDir(), "p", json.RawMessage(`{"type":"object"}`), 0)
	if res.Err != nil {
		t.Fatal(res.Err)
	}
}

// A rewrite that stops before the truncate leaves the end of the longer note
// behind the new one. The names in the new one stay whole.
func TestLeaseNoteWithLeftoverTail(t *testing.T) {
	p := newPodmanFake(t)
	s := podmanSandbox(t, t.TempDir())
	path := filepath.Join(t.TempDir(), "note")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	read := func() []byte {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	// The dropped name is the shorter one, so the tail holds no whole copy of
	// the kept name.
	gone, kept := "crux-step-gone-1-1", "crux-step-kept-100-100"
	lease := &targetLease{lock: f}
	for _, name := range []string{gone, kept} {
		if err := lease.use(name); err != nil {
			t.Fatal(err)
		}
	}
	long := read()
	if err := lease.forget(gone); err != nil {
		t.Fatal(err)
	}
	short := read()

	slot := filepath.Join(s.cfg.Sandbox.CacheDir, "leases", "o_r")
	if err := os.MkdirAll(filepath.Dir(slot), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(slot, append(short, long[len(short):]...), 0o600); err != nil {
		t.Fatal(err)
	}
	// Nothing can be removed, so the note keeps every name that was read.
	p.set("stuck", true)
	if got, err := s.trySlot(context.Background(), s.cfg.Sandbox.CacheDir, "o_r"); err != nil || got != nil {
		t.Fatalf("trySlot = %v, %v; want the directory taken", got, err)
	}
	b, err := os.ReadFile(slot)
	if err != nil {
		t.Fatal(err)
	}
	if names := strings.Fields(string(b)); !slices.Contains(names, kept) {
		t.Errorf("names read: %q, want %s among them", names, kept)
	}
}
