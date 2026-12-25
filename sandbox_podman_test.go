package main

import (
	"context"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/hive/crux/sandbox"
)

const (
	requirePodmanEnv = "LITE_REQUIRE_PODMAN"
)

// podmanTestImages are the same image (busybox 1.37, by digest) in three registries: each limits
// anonymous pulls per address, and GitHub's runners share theirs.
var podmanTestImages = []string{
	"mirror.gcr.io/library/busybox@sha256:5b0da975d434fb4475a57a353c505122dffbe8b066b7414a3a4391e20bc41028",
	"public.ecr.aws/docker/library/busybox@sha256:5b0da975d434fb4475a57a353c505122dffbe8b066b7414a3a4391e20bc41028",
	"docker.io/library/busybox@sha256:5b0da975d434fb4475a57a353c505122dffbe8b066b7414a3a4391e20bc41028",
}

// needPodman returns the test image that podman has or can pull.
func needPodman(t *testing.T) string {
	t.Helper()
	missing := t.Skipf
	if os.Getenv(requirePodmanEnv) != "" {
		missing = t.Fatalf
	}
	if _, err := exec.LookPath("podman"); err != nil {
		missing("podman is not available (%s=1 makes this a failure): %v", requirePodmanEnv, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	for _, image := range podmanTestImages {
		if exec.CommandContext(ctx, "podman", "image", "exists", image).Run() == nil {
			return image
		}
	}
	var errs []string
	for _, image := range podmanTestImages {
		// Podman retries for up to two minutes, so one bad registry must not use up the time.
		pull, stop := context.WithTimeout(ctx, 50*time.Second)
		out, err := exec.CommandContext(pull, "podman", "pull", "-q", image).CombinedOutput()
		stop()
		if err == nil {
			return image
		}
		errs = append(errs, fmt.Sprintf("%s: %v: %s", image, err, out))
	}
	missing("no registry has the test image (%s=1 makes this a failure):\n%s", requirePodmanEnv, strings.Join(errs, "\n"))
	return ""
}

func treeOf(t *testing.T, root string) map[string]string {
	t.Helper()
	tree := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Name() == ".crux" {
			return filepath.SkipDir
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		var b []byte
		if fi.Mode().IsRegular() {
			if b, err = os.ReadFile(p); err != nil {
				return err
			}
		}
		tree[p] = fi.Mode().String() + " " + string(b)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

// The kube mounts stay covered by their arguments only (TestReadOnlySessionMounts).
func TestPodmanReadOnlyMountInRealContainer(t *testing.T) {
	image := needPodman(t)
	data := t.TempDir()
	ws, home := filepath.Join(data, "work", "x"), filepath.Join(data, "homes", "x")
	for _, d := range []string{filepath.Join(ws, "sub"), filepath.Join(ws, ".crux"), home} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"seed.txt", "sub/seed.txt"} {
		if err := os.WriteFile(filepath.Join(ws, f), []byte("seeded "+f+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	before := treeOf(t, ws)

	var c Config
	c.DataDir = data
	c.Sandbox.Engine, c.Sandbox.Image = "podman", image
	l := &watchLauncher{s: &Sandbox{cfg: &c}, home: home, readOnly: true}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	run := func(script string) (sandbox.Result, error) {
		return l.Run(ctx, sandbox.LaunchSpec{
			Image: image, Workspace: ws, NetworkMode: sandbox.NetworkModeNone,
			EnvAllowlist: podmanHostEnv, Command: []string{"/bin/sh", "-c", script},
		})
	}

	for _, f := range []string{"seed.txt", "sub/seed.txt"} {
		if res, err := run("cat /workspace/" + f); err != nil || res.Stdout != "seeded "+f+"\n" {
			t.Fatalf("the container cannot read /workspace/%s: %v: %q %s", f, err, res.Stdout, res.Stderr)
		}
	}
	// The same user can write to the writable .crux mount, so a refusal below comes from the mount.
	if res, err := run("echo ok > /workspace/.crux/probe"); err != nil {
		t.Fatalf("the container cannot write to /workspace/.crux: %v: %s", err, res.Stderr)
	}
	if b, err := os.ReadFile(filepath.Join(ws, ".crux", "probe")); err != nil || string(b) != "ok\n" {
		t.Fatalf("the write to /workspace/.crux is not on the host: %v: %q", err, b)
	}
	for name, script := range map[string]string{
		"create":              "echo x > /workspace/new.txt",
		"create in a subdir":  "echo x > /workspace/sub/new.txt",
		"change":              "echo x >> /workspace/seed.txt",
		"change in a subdir":  "echo x >> /workspace/sub/seed.txt",
		"delete":              "rm -f /workspace/seed.txt",
		"delete in a subdir":  "rm -f /workspace/sub/seed.txt",
		"rename over a file":  "mv -f /workspace/seed.txt /workspace/sub/seed.txt",
		"make a subdirectory": "mkdir /workspace/newdir",
	} {
		if res, err := run(script); err == nil || !strings.Contains(res.Stderr, "Read-only file system") {
			t.Errorf("%s: want a read-only file system error, got %v: %q", name, err, res.Stderr)
		}
	}
	if after := treeOf(t, ws); !maps.Equal(before, after) {
		t.Errorf("the files on the host changed:\nbefore %q\nafter  %q", before, after)
	}
}

// The kube mounts stay covered by their arguments only.
func TestPodmanInputsMountInRealContainer(t *testing.T) {
	image := needPodman(t)
	data := t.TempDir()
	ws, home := filepath.Join(data, "work", "x"), filepath.Join(data, "homes", "x")
	in := filepath.Join(data, "inputs", "x")
	for _, d := range []string{ws, home, filepath.Join(in, "1-logs")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	seeded := []string{"top.txt", "1-logs/log.txt"}
	for _, f := range seeded {
		if err := os.WriteFile(filepath.Join(in, f), []byte("seeded "+f+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	before := treeOf(t, in)

	var c Config
	c.DataDir = data
	c.Sandbox.Engine, c.Sandbox.Image = "podman", image
	// A worker's workspace is writable, so only the inputs mount refuses the writes below.
	l := &watchLauncher{s: &Sandbox{cfg: &c}, home: home}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	run := func(script string) (sandbox.Result, error) {
		return l.Run(ctx, sandbox.LaunchSpec{
			Image: image, Workspace: ws, NetworkMode: sandbox.NetworkModeNone,
			EnvAllowlist: podmanHostEnv, Command: []string{"/bin/sh", "-c", script},
		})
	}

	for _, f := range seeded {
		p := filepath.Join(in, f)
		if res, err := run("cat " + p); err != nil || res.Stdout != "seeded "+f+"\n" {
			t.Fatalf("the container cannot read %s: %v: %q %s", p, err, res.Stdout, res.Stderr)
		}
	}
	// The same user can write to the writable workspace, so a refusal below comes from the mount.
	if res, err := run("echo ok > /workspace/probe"); err != nil {
		t.Fatalf("the container cannot write to /workspace: %v: %s", err, res.Stderr)
	}
	if b, err := os.ReadFile(filepath.Join(ws, "probe")); err != nil || string(b) != "ok\n" {
		t.Fatalf("the write to /workspace is not on the host: %v: %q", err, b)
	}
	for name, script := range map[string]string{
		"create":              "echo x > new.txt",
		"create in a subdir":  "echo x > 1-logs/new.txt",
		"change":              "echo x >> top.txt",
		"change in a subdir":  "echo x >> 1-logs/log.txt",
		"delete":              "rm -f top.txt",
		"delete in a subdir":  "rm -f 1-logs/log.txt",
		"rename over a file":  "mv -f top.txt 1-logs/log.txt",
		"make a subdirectory": "mkdir newdir",
	} {
		if res, err := run("cd " + in + " && " + script); err == nil || !strings.Contains(res.Stderr, "Read-only file system") {
			t.Errorf("%s: want a read-only file system error, got %v: %q", name, err, res.Stderr)
		}
	}
	if after := treeOf(t, in); !maps.Equal(before, after) {
		t.Errorf("the input files on the host changed:\nbefore %q\nafter  %q", before, after)
	}
}
