package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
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
