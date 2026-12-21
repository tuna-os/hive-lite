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
