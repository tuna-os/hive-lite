package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestWorktreeSurvivesMirrorRefresh(t *testing.T) {
	r := newRig(t, "auto-merge")
	g := r.a.roles.git
	ctx := context.Background()
	wt, err := g.Checkout(ctx, "o/r", "main", "one")
	if err != nil {
		t.Fatal(err)
	}
	defer wt.Remove()
	r.pushToMain(t, "OTHER.md", "x")
	if _, err := g.mirror(ctx, "o/r"); err != nil {
		t.Fatal(err)
	}
	if conflicts, err := wt.MergeIn(ctx, "main"); err != nil || len(conflicts) != 0 {
		t.Fatalf("merge after a refresh: %v %v", conflicts, err)
	}
	if wt.Head(ctx) != wt.Base {
		t.Fatalf("HEAD moved or is unborn: %q vs %q", wt.Head(ctx), wt.Base)
	}
}

func TestCacheEnv(t *testing.T) {
	dir := t.TempDir()
	s := &Sandbox{cfg: &Config{}}
	env := map[string]string{}
	ctx := context.Background()
	if l, err := s.cacheEnv(ctx, "tuna-os/compass", env); err != nil || l != nil || len(env) != 0 {
		t.Fatalf("no cache_dir: lease %v env %v err %v", l, env, err)
	}
	s.cfg.Sandbox.CacheDir = dir
	lease, err := s.cacheEnv(ctx, "tuna-os/compass", env)
	if err != nil || lease.cache != dir {
		t.Fatalf("lease %v err %v", lease, err)
	}
	want := map[string]string{
		"RUSTUP_HOME":      dir + "/rustup",
		"CARGO_HOME":       dir + "/cargo",
		"CARGO_TARGET_DIR": dir + "/target/tuna-os_compass",
		"GOMODCACHE":       dir + "/gomod",
		"GOCACHE":          dir + "/gobuild",
		"GOPATH":           dir + "/gopath",
	}
	for k, v := range want {
		if env[k] != v {
			t.Errorf("%s = %q, want %q", k, env[k], v)
		}
		if fi, err := os.Stat(v); err != nil || !fi.IsDir() {
			t.Errorf("%s: %v", v, err)
		}
	}
	target := func(repo string) (string, func()) {
		env := map[string]string{}
		l, err := s.cacheEnv(ctx, repo, env)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(l.release)
		return env["CARGO_TARGET_DIR"], l.release
	}
	if got, _ := target("tuna-os/compass"); got != dir+"/target/tuna-os_compass@1" {
		t.Errorf("second lease: %s", got)
	}
	if got, _ := target("tuna-os/other"); got != dir+"/target/tuna-os_other" {
		t.Errorf("another repo: %s", got)
	}
	lease.release()
	if got, _ := target("tuna-os/compass"); got != dir+"/target/tuna-os_compass" {
		t.Errorf("after release: %s", got)
	}
}

func TestCacheDirMustBeAbsolute(t *testing.T) {
	c := &Config{}
	c.Forge.Type = "github"
	c.Forge.Repos = []string{"o/r"}
	c.Sandbox.CacheDir = "relative/cache"
	if err := c.validate(); err == nil || !strings.Contains(err.Error(), "cache_dir") {
		t.Fatalf("relative cache_dir accepted: %v", err)
	}
}

func TestHomeFilesCopied(t *testing.T) {
	src := filepath.Join(t.TempDir(), "token")
	os.WriteFile(src, []byte("secret"), 0o644)
	home := t.TempDir()
	if err := copyHomeFiles(&Agent{Name: "agy", HomeFiles: []string{src + ":.gemini/x/token"}}, home); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(home, ".gemini/x/token"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("copied: %v %v", fi, err)
	}
	c := &Config{DataDir: t.TempDir(), Agents: map[string]*Agent{"x": {Name: "x", Cmd: []string{"true"}, HomeFiles: []string{src + ":../escape"}}}}
	c.Forge.Repos, c.Forge.TokenEnv, c.Sandbox.Engine = []string{"o/r"}, "T", "local"
	c.Roles.Worker = []string{"x"}
	c.defaults()
	if err := c.validate(); err == nil || !strings.Contains(err.Error(), "home_files") {
		t.Errorf("a home file outside HOME was accepted: %v", err)
	}
}

func TestProcessAgentGetsSchemaFile(t *testing.T) {
	home := t.TempDir()
	schema := json.RawMessage(`{"type":"object","required":["decision"]}`)
	if err := writeSchema(home, schema); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(home, schemaFile))
	if err != nil || string(b) != string(schema) {
		t.Fatalf("schema file: %q %v", b, err)
	}
}

func TestGitCommonDirFindsTheMirror(t *testing.T) {
	root := t.TempDir()
	m := filepath.Join(root, "mirrors", "o", "r.git")
	for _, c := range [][]string{
		{"init", "-q", "--bare", m},
		{"-C", m, "worktree", "add", "-q", "--orphan", filepath.Join(root, "work", "o_r-1")},
	} {
		if out, err := exec.Command("git", c...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", c, err, out)
		}
	}
	m, _ = filepath.EvalSymlinks(m)
	if got := gitCommonDir(filepath.Join(root, "work", "o_r-1")); got != m {
		t.Fatalf("gitCommonDir = %q, want the mirror %q", got, m)
	}
	if got := gitCommonDir(root); got != "" {
		t.Fatalf("not a worktree: got %q", got)
	}
}

func TestDeniedPathCaughtThroughRename(t *testing.T) {
	r := newRig(t, "auto-merge")
	c := t.TempDir()
	sh(t, c, "git", "clone", "-q", "file://"+r.remote, ".")
	os.MkdirAll(filepath.Join(c, ".github", "workflows"), 0o755)
	os.WriteFile(filepath.Join(c, ".github", "workflows", "ci.yml"), []byte("on: push\njobs: {}\n"), 0o644)
	sh(t, c, "git", "add", "-A")
	sh(t, c, "git", "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "commit", "-qm", "ci")
	sh(t, c, "git", "push", "-q", "origin", "HEAD")
	r.a.cfg.Agents["fake"].Cmd = []string{"sh", "-c", `cat >/dev/null; mv .github/workflows/ci.yml ci.yml; echo '{"summary":"moved"}'`}
	r.fk.issues[9] = &Issue{Number: 9, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	if len(r.fk.prs) != 0 {
		t.Fatal("a PR that moves a workflow out of .github/workflows/ was opened")
	}
	if b := r.bead(t, 9); !strings.Contains(b.LastError, "denied path: .github/workflows/ci.yml") {
		t.Fatalf("last error %q", b.LastError)
	}
}

func TestAgentHomeDirsAreNotCommitted(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.a.cfg.Agents["fake"].Cmd = []string{"sh", "-c", `cat >/dev/null; echo more >> README.md; mkdir -p .local/share/muse .cache .config/go/telemetry/local go/pkg/sumdb; echo s > .local/share/muse/s.db; echo c > .cache/c; echo n > .config/go/telemetry/local/asm.count; echo l > go/pkg/sumdb/latest; echo '{"summary":"x"}'`}
	r.a.cfg.DenyPaths = nil
	r.fk.issues[9] = &Issue{Number: 9, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	files := sh(t, r.remote, "git", "ls-tree", "-r", "--name-only", "hive-lite/9")
	if strings.Contains(files, ".local/") || strings.Contains(files, ".cache/") || strings.Contains(files, ".config/go/") || strings.Contains(files, "go/pkg/") {
		t.Fatalf("agent home files committed:\n%s", files)
	}
	if !strings.Contains(sh(t, r.remote, "git", "show", "hive-lite/9:README.md"), "more") {
		t.Fatal("the real change was lost")
	}
}

func TestCheckoutClearsReadOnlyLeftovers(t *testing.T) {
	r := newRig(t, "auto-merge")
	ro := filepath.Join(r.a.cfg.DataDir, "work", "o_r-7", "go", "pkg", "mod", "x@v1")
	if err := os.MkdirAll(ro, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ro, "a.go"), []byte("package x"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ro, 0o555); err != nil {
		t.Fatal(err)
	}
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	if len(r.fk.prs) != 1 {
		t.Fatalf("no PR: bead %+v", r.bead(t, 7))
	}
}

func TestCheckoutAfterAKilledCheckout(t *testing.T) {
	r := newRig(t, "auto-merge")
	ctx := context.Background()
	wt, err := r.a.roles.git.Checkout(ctx, "o/r", "main", "plumber")
	if err != nil {
		t.Fatal(err)
	}
	sh(t, wt.mirror, "git", "worktree", "lock", wt.Dir)
	os.RemoveAll(wt.Dir)
	os.MkdirAll(filepath.Join(wt.Dir, "half"), 0o755)
	if _, err := r.a.roles.git.Checkout(ctx, "o/r", "main", "plumber"); err != nil {
		t.Fatalf("checkout after a killed one: %v", err)
	}
}

func TestRenamedRepoIsNotWorked(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.fullName = "o/new-name"
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Body: "y", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	if len(r.fk.prs) != 0 {
		t.Fatalf("worked a repo under its old name: %d PRs", len(r.fk.prs))
	}
}

func TestReaperRemovesOrphanedSandboxes(t *testing.T) {
	bin := t.TempDir()
	log := filepath.Join(bin, "log")
	old := time.Now().Add(-21 * time.Hour).Unix()
	fresh := time.Now().Add(-5 * time.Minute).Unix()
	script := fmt.Sprintf(`#!/bin/sh
echo "$@" >> %s
case "$1" in
ps) echo '[{"Names":["crux-step-old-1-1"],"Created":%d},{"Names":["crux-step-new-1-1"],"Created":%d}]' ;;
esac
`, log, old, fresh)
	os.WriteFile(filepath.Join(bin, "podman"), []byte(script), 0o755)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	cfg := &Config{}
	cfg.Sandbox.Engine = "podman"
	cfg.Governor.RunTimeoutSec = 1800
	(&Sandbox{cfg: cfg}).Reap(context.Background())
	b, _ := os.ReadFile(log)
	if !strings.Contains(string(b), "crux-step-old-1-1") || strings.Contains(string(b), "rm -f -t 5 crux-step-new") {
		t.Fatalf("reaper calls:\n%s", b)
	}
	if !strings.Contains(string(b), "ps -a ") {
		t.Fatalf("the reaper lists only running sandboxes:\n%s", b)
	}
}

func TestCheckoutsOfOneRepoRunSideBySide(t *testing.T) {
	r := newRig(t, "auto-merge")
	var wg sync.WaitGroup
	for n := range 8 {
		wg.Go(func() {
			for range 12 {
				wt, err := r.a.roles.git.Checkout(context.Background(), "o/r", "main", fmt.Sprintf("o_r-%d", n))
				if err != nil {
					t.Errorf("checkout %d: %v", n, err)
					return
				}
				wt.Remove()
			}
		})
	}
	wg.Wait()
}

func TestRemoveTreeOpensNothingToOtherUsers(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "run")
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0o500); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(parent, 0o700) }()
	if err := removeTree(dir); err == nil {
		t.Skip("this user removes it anyway")
	}
	fi, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		t.Errorf("mode %v", fi.Mode().Perm())
	}
}
