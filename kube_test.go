package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/hive/crux/kubejob"
	"github.com/hivecommons/hive/crux/sandbox"
)

// engine = "kube" runs a session as a Kubernetes Job (tuna-os/hive#378):
// the paths the podman engine bind-mounts become subPath mounts of the
// spoke's data and cache claims, at the same absolute paths, and the
// session gets the CPU and memory limits, with small requests, on a pinned
// node.
func TestKubeLauncherMapsMountsToClaims(t *testing.T) {
	data, cache := t.TempDir(), "/home/me/.cache/hive-lite/build"
	var c Config
	c.DataDir = data
	c.Sandbox.Engine, c.Sandbox.Image, c.Sandbox.CacheDir = "kube", "runner:x", cache
	c.Sandbox.CPUs, c.Sandbox.MemoryMB = 2, 8192
	c.Sandbox.Kube.Claim, c.Sandbox.Kube.CacheClaim, c.Sandbox.Kube.Node = "reef-data", "hive-lite-cache", "karnataka"
	c.Sandbox.Kube.Tolerate = []string{"example.org/slow-link"}
	c.Sandbox.Kube.PriorityClass = "sessions"
	l := &watchLauncher{s: &Sandbox{cfg: &c}, home: filepath.Join(data, "homes", "r1"), cache: filepath.Join(cache, "o-r")}
	lr, err := l.kubeLauncher(sandbox.LaunchSpec{Workspace: filepath.Join(data, "work", "o-r-7")})
	if err != nil {
		t.Fatal(err)
	}
	o := lr.Options
	if len(o.Tolerations) != 1 || o.Tolerations[0].Key != "example.org/slow-link" || o.Tolerations[0].Operator != "Exists" {
		t.Errorf("tolerations: %+v", o.Tolerations)
	}
	if o.WorkspaceClaim != "reef-data" || o.WorkspaceClaimMount != data || o.NodeSelector["kubernetes.io/hostname"] != "karnataka" {
		t.Fatalf("options: %+v", o)
	}
	if o.Resources.Requests["cpu"] != "500m" || o.Resources.Requests["memory"] != "1Gi" ||
		o.Resources.Limits["cpu"] != "2" || o.Resources.Limits["memory"] != "8192Mi" {
		t.Fatalf("resources: %+v", o.Resources)
	}
	if o.PriorityClassName != "sessions" {
		t.Fatalf("PriorityClassName = %q, want the configured sessions", o.PriorityClassName)
	}
	want := map[string]kubejob.VolumeMount{
		sandboxHome:                 {Claim: "reef-data", MountPath: sandboxHome, SubPath: "homes/r1"},
		"/tmp":                      {Claim: "reef-data", MountPath: "/tmp", SubPath: "homes/r1/.tmp"},
		filepath.Join(cache, "o-r"): {Claim: "hive-lite-cache", MountPath: filepath.Join(cache, "o-r"), SubPath: "o-r"},
	}
	for _, v := range o.ExtraVolumes {
		if w, ok := want[v.MountPath]; ok {
			if v != w {
				t.Errorf("mount %s: %+v, want %+v", v.MountPath, v, w)
			}
			delete(want, v.MountPath)
		}
	}
	if len(want) != 0 {
		t.Fatalf("missing mounts %v in %+v", want, o.ExtraVolumes)
	}
	if err := o.Validate(); err != nil {
		t.Fatal(err)
	}
	// a path on neither claim is refused, not silently left out
	l.cache = "/elsewhere/cache"
	if _, err := l.kubeLauncher(sandbox.LaunchSpec{Workspace: filepath.Join(data, "work", "x")}); err == nil {
		t.Fatal("a mount outside both claims was accepted")
	}
}

func TestKubeReaperSweepsOrphanedJobs(t *testing.T) {
	var deleted []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/jobs"):
			_, _ = w.Write([]byte(`{"items":[{"metadata":{"name":"crux-step-run-1-1-1-1700000000","creationTimestamp":"2026-12-21T15:00:00Z","labels":{"app.kubernetes.io/managed-by":"hive-kubejob","hive.kubestellar.io/agent":"crux-step-run-1-1-1"}},"status":{"ready":1}}]}`))
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/jobs/"):
			deleted = append(deleted, r.URL.Path)
			_, _ = w.Write([]byte(`{"kind":"Status","status":"Success"}`))
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/networkpolicies/"):
			_, _ = w.Write([]byte(`{"kind":"Status","status":"Success"}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := &Config{}
	cfg.Governor.RunTimeoutSec = 30 * 60
	l := &kubejob.Launcher{
		APIServer:  srv.URL,
		Namespace:  "hive-lite",
		HTTPClient: srv.Client(),
		Now:        func() time.Time { return time.Date(2026, 12, 21, 18, 0, 0, 0, time.UTC) },
	}
	(&Sandbox{cfg: cfg}).reapKube(context.Background(), l)
	if len(deleted) != 1 || !strings.HasSuffix(deleted[0], "/crux-step-run-1-1-1-1700000000") {
		t.Fatalf("reaper deletes = %v, want the old orphaned Job", deleted)
	}
}
