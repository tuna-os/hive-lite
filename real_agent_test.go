package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRealFailureAfterRerunGetsFixRound(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	r.fk.runs = []WorkflowRun{{ID: 42, Status: "completed", Conclusion: "failure", Event: "pull_request", RunAttempt: 1}}
	r.fk.jobs = map[int64][]map[string]any{42: {
		{"id": 1, "name": "test", "conclusion": "failure"},
		{"id": 2, "name": "test (niri)", "conclusion": "cancelled"},
		{"id": 3, "name": "test (gnome)", "conclusion": "success"},
	}}
	r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "cancelled-leg")
	r.tick(t)
	if n := strings.Count(strings.Join(r.fk.writes, "\n"), "rerun-failed-jobs"); n != 1 {
		t.Fatalf("%d re-runs, want 1", n)
	}
	r.fk.mu.Lock()
	r.fk.runs[0].Status, r.fk.runs[0].Conclusion = "completed", "failure"
	r.fk.jobs[42][1]["conclusion"] = "failure"
	r.fk.mu.Unlock()
	r.tick(t)
	if n := strings.Count(strings.Join(r.fk.writes, "\n"), "rerun-failed-jobs"); n != 1 {
		t.Fatalf("%d re-runs, want 1", n)
	}
	if b := r.bead(t, 8); b.Decisions != 0 || b.Retries != 1 {
		t.Fatalf("want fix round (retries=1, decisions=0), got %+v", b)
	}
}

func TestRealFailureAmongCancelledGetsFixRound(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.runs = []WorkflowRun{{ID: 42, Status: "completed", Conclusion: "failure", Event: "pull_request", RunAttempt: 1}}
	r.fk.jobs = map[int64][]map[string]any{42: {
		{"id": 1, "name": "test", "conclusion": "failure"},
		{"id": 2, "name": "test (niri)", "conclusion": "cancelled"},
		{"id": 3, "name": "test (gnome)", "conclusion": "failure"},
	}}
	r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "cancelled-leg")
	r.tick(t)
	if strings.Contains(strings.Join(r.fk.writes, "\n"), "rerun-failed-jobs") {
		t.Fatal("re-ran a run with a real failure")
	}
	if b := r.bead(t, 8); b.Retries != 1 {
		t.Fatalf("no fix round: %+v", b)
	}
}

func TestRealClaudeThroughProxy(t *testing.T) {
	if os.Getenv("LITE_REAL_CLAUDE") == "" || os.Getenv("CLAUDE_CODE_OAUTH_TOKEN") == "" {
		t.Skip("set LITE_REAL_CLAUDE=1 and CLAUDE_CODE_OAUTH_TOKEN")
	}
	r := newRig(t, "auto-merge")
	r.realClaude(t)
	r.fk.issues[1] = &Issue{Number: 1, Title: "Add CONTRIBUTING.md", Body: "Create CONTRIBUTING.md with one sentence asking people to open an issue first.", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	pr := r.fk.onlyPR()
	if pr == nil {
		runs, _ := r.a.store.Runs(5)
		t.Fatalf("no PR: %+v", runs)
	}
	t.Logf("PR %q\n%s", pr.Title, pr.Body)
	t.Logf("file: %s", sh(t, r.remote, "git", "show", "hive-lite/1:CONTRIBUTING.md"))
	r.fk.syncHeads(t, r.remote, "success")
	r.tick(t)
	b := r.bead(t, 1)
	t.Logf("verdict %s:\n%s", b.Verdict, b.VerdictBody)
	rows, _ := r.a.store.AuditTail(50)
	for _, a := range rows {
		t.Logf("audit %s %s %s %s", a.Decision, a.Method, a.Path, a.Reason)
	}
	if b.Verdict == "" {
		t.Fatal("no verdict")
	}
}

func TestRealClaudePodman(t *testing.T) {
	img := os.Getenv("LITE_REAL_PODMAN_IMAGE")
	if img == "" || os.Getenv("CLAUDE_CODE_OAUTH_TOKEN") == "" {
		t.Skip("set LITE_REAL_PODMAN_IMAGE and CLAUDE_CODE_OAUTH_TOKEN")
	}
	r := newRig(t, "auto-merge")
	r.realClaude(t)
	r.a.cfg.Sandbox.Engine, r.a.cfg.Sandbox.Image = "podman", img
	r.a.cfg.Sandbox.ProxyHost = "169.254.1.2"
	r.fk.issues[1] = &Issue{Number: 1, Title: "Add CONTRIBUTING.md", Body: "Create CONTRIBUTING.md with one sentence asking people to open an issue first.", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	runs, _ := r.a.store.Runs(5)
	pr := r.fk.onlyPR()
	if pr == nil {
		t.Fatalf("no PR: %+v", runs)
	}
	t.Logf("PR %q: %s", pr.Title, sh(t, r.remote, "git", "show", "hive-lite/1:CONTRIBUTING.md"))
}

func TestRealClaudePodmanRust(t *testing.T) {
	img := os.Getenv("LITE_REAL_PODMAN_IMAGE")
	if img == "" || os.Getenv("CLAUDE_CODE_OAUTH_TOKEN") == "" {
		t.Skip("set LITE_REAL_PODMAN_IMAGE and CLAUDE_CODE_OAUTH_TOKEN")
	}
	cache := os.Getenv("LITE_REAL_CACHE")
	if cache == "" {
		cache = t.TempDir()
	}
	r := newRig(t, "auto-merge")
	r.realClaude(t)
	r.a.cfg.Sandbox.Engine, r.a.cfg.Sandbox.Image = "podman", img
	r.a.cfg.Sandbox.ProxyHost = "169.254.1.2"
	r.a.cfg.Sandbox.CacheDir = cache
	r.a.cfg.Sandbox.MemoryMB = 8192
	r.fk.issues[1] = &Issue{Number: 1, Title: "Add a tiny Rust crate", Body: "Add a Rust library crate at the repository root: Cargo.toml (package name lite-probe, edition 2021, no dependencies) and src/lib.rs with `pub fn add(a: i32, b: i32) -> i32` and a unit test for it. Run `cargo test` and finish only when it passes. Do not commit a Cargo.lock or target/.", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	if pr := r.fk.onlyPR(); pr == nil {
		runs, _ := r.a.store.Runs(5)
		t.Fatalf("no PR: %+v", runs)
	}
	sh(t, r.remote, "git", "show", "hive-lite/1:Cargo.toml")
	target := filepath.Join(cache, "target", "o_r")
	t.Cleanup(func() { os.RemoveAll(target) })
	var built []string
	_ = filepath.WalkDir(target, func(p string, d fs.DirEntry, err error) error {
		if err == nil && strings.Contains(strings.ReplaceAll(d.Name(), "_", "-"), "lite-probe") {
			built = append(built, p)
		}
		return nil
	})
	if len(built) == 0 {
		t.Fatalf("no build output in the shared cache %s", cache)
	}
}
