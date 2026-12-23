package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hivecommons/hive/crux/sandbox"
)

// A podman session's /tmp is a directory of its run on disk: podman's own is
// a tmpfs, charged to the session's memory.
func TestPodmanSessionTmpIsOnDisk(t *testing.T) {
	bin, home := t.TempDir(), t.TempDir()
	args := filepath.Join(bin, "args")
	if err := os.WriteFile(filepath.Join(bin, "podman"), []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" >> "+args+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	var c Config
	c.Sandbox.Engine, c.Sandbox.Image = "podman", "runner:x"
	l := &watchLauncher{s: &Sandbox{cfg: &c}, home: home}
	_, err := l.Run(context.Background(), sandbox.LaunchSpec{Name: "s", Image: "runner:x", Workspace: t.TempDir(), Command: []string{"true"}})
	got, rerr := os.ReadFile(args)
	if rerr != nil {
		t.Fatalf("podman was not run: %v %v", err, rerr)
	}
	tmp := filepath.Join(home, ".tmp")
	if !strings.Contains(string(got), tmp+":/tmp") {
		t.Fatalf("no %s on /tmp:\n%s", tmp, got)
	}
	if st, err := os.Stat(tmp); err != nil || !st.IsDir() {
		t.Fatalf("%s: %v", tmp, err)
	}
}

// A corrective retry runs in the HOME that the agent before had: a link it left
// at .tmp, or on the way to a mount point, must not make podman mount, or the
// daemon change, another directory of the host.
func TestPodmanSessionTmpIsNoLink(t *testing.T) {
	bin, mirror := t.TempDir(), t.TempDir()
	args := filepath.Join(bin, "args")
	if err := os.WriteFile(filepath.Join(bin, "podman"), []byte("#!/bin/sh\necho ran >> "+args+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	var c Config
	c.Sandbox.Engine, c.Sandbox.Image = "podman", "runner:x"
	rel, err := filepath.Rel("/tmp", mirror)
	if err != nil || strings.HasPrefix(rel, "..") {
		t.Skip("the test's directory is not under /tmp")
	}
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, ".git"), []byte("gitdir: "+mirror+"/worktrees/x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, link := range []string{".tmp", filepath.Join(".tmp", strings.Split(rel, "/")[0])} {
		home, host := t.TempDir(), t.TempDir()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(home, link)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(host, filepath.Join(home, link)); err != nil {
			t.Fatal(err)
		}
		l := &watchLauncher{s: &Sandbox{cfg: &c}, home: home}
		_, err := l.Run(context.Background(), sandbox.LaunchSpec{Name: "s", Image: "runner:x", Workspace: ws, Command: []string{"true"}})
		if _, ran := os.Stat(args); err == nil || ran == nil {
			t.Errorf("%s: podman ran with a link: %v", link, err)
		}
		if es, _ := os.ReadDir(host); len(es) != 0 {
			t.Errorf("%s: the daemon wrote through the link: %v", link, es)
		}
		_ = os.Remove(args)
	}
}
