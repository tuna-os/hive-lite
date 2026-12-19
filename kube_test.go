package main

import (
	"path/filepath"
	"testing"

	"github.com/hivecommons/hive/crux/kubejob"
	"github.com/hivecommons/hive/crux/sandbox"
)

// engine = "kube" runs a session as a Kubernetes Job (tuna-os/hive#378):
// the paths the podman engine bind-mounts become subPath mounts of the
// spoke's data and cache claims, at the same absolute paths, and the
// session gets the sandbox's CPU and memory as limits on a pinned node.
func TestKubeLauncherMapsMountsToClaims(t *testing.T) {
	data, cache := "/var/home/me/.local/share/hive-lite/reef", "/home/me/.cache/hive-lite/build"
	var c Config
	c.DataDir = data
	c.Sandbox.Engine, c.Sandbox.Image, c.Sandbox.CacheDir = "kube", "runner:x", cache
	c.Sandbox.CPUs, c.Sandbox.MemoryMB = 2, 8192
	c.Sandbox.Kube.Claim, c.Sandbox.Kube.CacheClaim, c.Sandbox.Kube.Node = "reef-data", "hive-lite-cache", "karnataka"
	l := &watchLauncher{s: &Sandbox{cfg: &c}, home: filepath.Join(data, "homes", "r1"), cache: filepath.Join(cache, "o-r")}
	lr, err := l.kubeLauncher(sandbox.LaunchSpec{Workspace: filepath.Join(data, "work", "o-r-7")})
	if err != nil {
		t.Fatal(err)
	}
	o := lr.Options
	if o.WorkspaceClaim != "reef-data" || o.WorkspaceClaimMount != data || o.NodeSelector["kubernetes.io/hostname"] != "karnataka" {
		t.Fatalf("options: %+v", o)
	}
	if o.Resources.Limits["cpu"] != "2" || o.Resources.Limits["memory"] != "8192Mi" {
		t.Fatalf("limits: %+v", o.Resources)
	}
	want := map[string]kubejob.VolumeMount{
		sandboxHome:                 {Claim: "reef-data", MountPath: sandboxHome, SubPath: "homes/r1"},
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
