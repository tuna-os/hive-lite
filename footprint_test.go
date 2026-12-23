package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/hive/crux/sandbox"
)

// The sampler must be invisible to the agent: same PID, argv, stdin, stdout
// and exit code, whether or not it can write its file.
func TestFootprintWrapperIsTransparent(t *testing.T) {
	dir := t.TempDir()
	for name, file := range map[string]string{"writable": filepath.Join(dir, "fp"), "unwritable": filepath.Join(dir, "missing", "fp")} {
		t.Run(name, func(t *testing.T) {
			agent := []string{"sh", "-c", `echo "$$"; cat; printf '<%s>' "$@"; exit 7`, "x", "a b", `it's "q" $HOME`, "", "*"}
			argv := footprintCommand(file, agent)
			cmd := exec.Command(argv[0], argv[1:]...)
			cmd.Stdin = strings.NewReader("from stdin\n")
			var out, errOut bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &errOut
			err := cmd.Run()
			var ee *exec.ExitError
			if !errors.As(err, &ee) || ee.ExitCode() != 7 {
				t.Fatalf("exit: %v, want status 7", err)
			}
			want := strconv.Itoa(cmd.Process.Pid) + "\nfrom stdin\n" + `<a b><it's "q" $HOME><><*>`
			if out.String() != want || errOut.Len() != 0 {
				t.Fatalf("stdout %q, want %q; stderr %q", out.String(), want, errOut.String())
			}
			if name == "unwritable" {
				return
			}
			var got []footSample
			for i := 0; i < 200 && len(got) == 0; i++ {
				time.Sleep(50 * time.Millisecond)
				got = readFootprint(file, 60)
			}
			if len(got) != 1 || got[0].rssKB <= 0 {
				t.Fatalf("samples: %+v, want the one taken at the start", got)
			}
			if d := time.Since(time.Unix(got[0].at, 0)); d.Abs() > 2*time.Minute {
				t.Fatalf("sample time is %s off", d)
			}
		})
	}
}

func TestFootprintParser(t *testing.T) {
	good := "100 1024 1000000\n105 4096 6000000\n110 2048 8500000\n"
	want := []footSample{{100, 1024, 1000000}, {105, 4096, 6000000}, {110, 2048, 8500000}}
	for name, c := range map[string]struct {
		in   string
		want []footSample
	}{
		"good": {good, want},
		"malformed lines": {"\nhello\n1 2\n100 1024 1000000\n101 0x10 1000001\n102 -5 1000002\n103 1.5 1000003\n104 1 2 3\n" +
			"104 99999999999999999999999 1000004\n105 4096 6000000\n110 2048 8500000\n", want},
		"absurd lines": {"0 5 5\n100 1024 1000000\n101 0 1000001\n101 999999999999999 1000001\n99 1 1000001\n999999 1 1000001\n" +
			"104 1 9000000000000000000\n104 1 5\n105 4096 6000000\n110 2048 8500000\n", want},
		"no newline at the end": {good + "115 20", want},
		"no CPU figure":         {"100 7 0\n105 8 0\n", []footSample{{100, 7, 0}, {105, 8, 0}}},
		"empty":                 {"", nil},
	} {
		if got := parseFootprint([]byte(c.in), 600); !slices.Equal(got, c.want) {
			t.Errorf("%s: %+v, want %+v", name, got, c.want)
		}
	}

	var f Footprint
	f.add(want)
	if f.Samples != 3 || f.PeakRSSMiB != 4 || f.MedianRSSMiB != 2 || f.CPUSec != 7.5 || f.PeakCPUPct != 100 || f.WallSec != 10 {
		t.Fatalf("one launch: %+v", f)
	}
	// a corrective retry is a new container: its counters start over
	f.add([]footSample{{200, 8192, 10}, {204, 3072, 8000010}})
	if f.Samples != 5 || f.PeakRSSMiB != 8 || f.MedianRSSMiB != 3 || f.CPUSec != 15.5 || f.PeakCPUPct != 200 || f.WallSec != 14 {
		t.Fatalf("two launches: %+v", f)
	}
	f.add(nil)
	if f.Samples != 5 {
		t.Fatalf("a launch without samples changed it: %+v", f)
	}
}

// The agent can put anything where the sampler writes.
func TestFootprintFileIsUntrusted(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "good")
	if err := os.WriteFile(file, []byte("100 1024 5\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readFootprint(file, 60); len(got) != 1 {
		t.Fatalf("good file: %+v", got)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(dir, "fifo")
	sh(t, dir, "mkfifo", fifo)
	for _, p := range []string{link, fifo, dir, filepath.Join(dir, "none")} {
		if got := readFootprint(p, 60); got != nil {
			t.Errorf("%s was read: %+v", p, got)
		}
	}
	big := filepath.Join(dir, "big")
	line := "100 1024 5\n"
	if err := os.WriteFile(big, []byte(strings.Repeat(line, 2*footprintMaxBytes/len(line))), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readFootprint(big, 60); len(got) != footprintMaxBytes/len(line) {
		t.Fatalf("oversized file: %d samples, want only the first %d bytes' worth", len(got), footprintMaxBytes)
	}
}

// fakePodman logs its arguments, one per line, and plays the sampler: launch
// N appends the Nth of samples to the file in the run's HOME.
func fakePodman(t *testing.T, stdout string, samples ...string) (args string) {
	t.Helper()
	bin := t.TempDir()
	for i, s := range samples {
		if err := os.WriteFile(filepath.Join(bin, fmt.Sprint("s", i+1)), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	args = filepath.Join(bin, "args")
	script := `#!/bin/sh
[ "$1" = run ] || exit 0
printf '%s\n' "$@" >> ` + args + `
echo x >> ` + bin + `/n
n=$(wc -l < ` + bin + `/n)
for a in "$@"; do
  case $a in *:` + sandboxHome + `:Z) [ -f ` + bin + `/s$((n)) ] && cat ` + bin + `/s$((n)) >> "${a%%:*}/` + footprintFile + `" ;; esac
done
case "$*" in *" hang") exec sleep 30 ;; esac
echo '` + stdout + `'
`
	if err := os.WriteFile(filepath.Join(bin, "podman"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	return args
}

func TestFootprintLaunchesAreCombined(t *testing.T) {
	args := fakePodman(t, "", "100 1024 0\n105 3072 5000000\n", "200 2048 7\n203 2048 3000007\n")
	var c Config
	c.Sandbox.Engine = "podman"
	l := &watchLauncher{s: &Sandbox{cfg: &c}, home: t.TempDir()}
	spec := sandbox.LaunchSpec{Name: "s", Image: "runner:x", Workspace: t.TempDir(), Command: []string{"agent", "a b"}}
	for range 3 { // the third writes no samples: the second's must not count again
		if _, err := l.Run(context.Background(), spec); err != nil {
			t.Fatal(err)
		}
	}
	if f := l.foot; f.Samples != 4 || f.PeakRSSMiB != 3 || f.MedianRSSMiB != 2 || f.WallSec != 8 {
		t.Fatalf("footprint: %+v", f)
	}
	got, _ := os.ReadFile(args)
	if !strings.Contains(string(got), "\nrunner:x\n/bin/sh\n-c\n") || !strings.Contains(string(got), "\n"+sandboxHome+"/"+footprintFile+"\nagent\na b\n") {
		t.Fatalf("the sampler does not wrap the agent:\n%s", got)
	}
}

// A run that is killed (its deadline, the idle watchdog) still has a footprint.
func TestFootprintOfAKilledRun(t *testing.T) {
	fakePodman(t, "", "100 1024 0\n105 3072 5000000\n")
	var c Config
	c.Sandbox.Engine = "podman"
	home := t.TempDir()
	l := &watchLauncher{s: &Sandbox{cfg: &c}, home: home}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for ctx.Err() == nil && len(readFootprint(filepath.Join(home, footprintFile), 60)) < 2 {
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
	}()
	start := time.Now()
	_, _ = l.Run(ctx, sandbox.LaunchSpec{Name: "s", Image: "runner:x", Workspace: t.TempDir(), Command: []string{"hang"}})
	if d := time.Since(start); l.foot.Samples != 2 || d > 20*time.Second {
		t.Fatalf("footprint after %s: %+v", d, l.foot)
	}
}

func TestFootprintOffLeavesTheCommandAlone(t *testing.T) {
	args := fakePodman(t, "")
	var c Config
	c.Sandbox.Engine, c.Sandbox.NoFootprint = "podman", true
	spec := sandbox.LaunchSpec{Name: "s", Image: "runner:x", Workspace: t.TempDir(), Command: []string{"agent", "a b"}}
	if _, err := (&watchLauncher{s: &Sandbox{cfg: &c}, home: t.TempDir()}).Run(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	// the verify command has no per-run HOME to write to
	c.Sandbox.NoFootprint = false
	if _, err := (&watchLauncher{s: &Sandbox{cfg: &c}}).Run(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(args)
	if n := strings.Count(string(got), "\nrunner:x\nagent\na b\n"); n != 2 || strings.Contains(string(got), footprintFile) {
		t.Fatalf("command changed:\n%s", got)
	}

	// engine local: /proc shows the whole host, so nothing is recorded
	c.Sandbox.Engine = "local"
	home := t.TempDir()
	l := &watchLauncher{s: &Sandbox{cfg: &c}, home: home}
	res, err := l.Run(context.Background(), sandbox.LaunchSpec{Workspace: home, Command: []string{"/bin/sh", "-c", `tr '\0' ' ' < /proc/$PPID/cmdline`}})
	if err != nil || strings.Contains(res.Stdout, footprintFile) {
		t.Fatalf("local run is wrapped: %q %v", res.Stdout, err)
	}
	if es, _ := os.ReadDir(home); len(es) != 0 || l.foot.Samples != 0 {
		t.Fatalf("local run was sampled: %v %+v", es, l.foot)
	}
}

// A run's footprint reaches its row; a run without samples gets none.
func TestRunStepStoresTheFootprint(t *testing.T) {
	fakePodman(t, `{"ok":true}`, "100 1024 0\n105 3072 5000000\n110 2048 6000000\n")
	r := newRig(t, "advisory")
	r.a.cfg.Sandbox.Engine, r.a.cfg.Sandbox.Image = "podman", "runner:x"
	b, err := r.a.store.Ensure("o/r", 1, "x", "")
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		res, _ := r.a.roles.runStep(context.Background(), b, "worker", r.a.cfg.Agents["fake"], t.TempDir(), "p", probeSchema)
		if res.Err != nil {
			t.Fatal(res.Err)
		}
	}
	var n, samples int
	var peak, wall float64
	if err := r.a.store.db.QueryRow(`SELECT COUNT(*), MAX(f.samples), MAX(f.peak_rss_mib), MAX(f.wall_sec) FROM run_footprints f JOIN runs ON runs.id = f.run_id`).Scan(&n, &samples, &peak, &wall); err != nil {
		t.Fatal(err)
	}
	if n != 1 || samples != 3 || peak != 3 || wall != 10 {
		t.Fatalf("rows %d, samples %d, peak %v, wall %v", n, samples, peak, wall)
	}
}

func TestFootprintReport(t *testing.T) {
	r := newRig(t, "advisory")
	st := r.a.store
	b, err := st.Ensure("o/r", 1, "secret title", "")
	if err != nil {
		t.Fatal(err)
	}
	today := startOfDayUTC(time.Now())
	yesterday := today.AddDate(0, 0, -1)
	add := func(day time.Time, agent string, f Footprint) {
		t.Helper()
		run := &Run{ID: newRunID(), Bead: b.ID, Role: "worker", Agent: agent}
		if err := st.StartRun(run); err != nil {
			t.Fatal(err)
		}
		if _, err := st.db.Exec(`UPDATE runs SET started_at = ? WHERE id = ?`, day.Unix(), run.ID); err != nil {
			t.Fatal(err)
		}
		if err := st.SaveFootprint(run.ID, f); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i <= 10; i++ {
		add(yesterday, "pi", Footprint{PeakRSSMiB: float64(100 * i), MedianRSSMiB: float64(10 * i), CPUSec: float64(i), WallSec: 10, Samples: 3})
	}
	add(yesterday, "codex", Footprint{PeakRSSMiB: 50, MedianRSSMiB: 40, CPUSec: 30, WallSec: 60, Samples: 13})
	add(today, "pi", Footprint{PeakRSSMiB: 300, MedianRSSMiB: 90, CPUSec: 20, WallSec: 10, Samples: 3})
	// no CPU figure: its memory counts, its CPU is not taken for 0
	add(today, "pi", Footprint{PeakRSSMiB: 100, MedianRSSMiB: 70, WallSec: 10, Samples: 3})
	add(today.AddDate(0, 0, -21), "pi", Footprint{PeakRSSMiB: 1, MedianRSSMiB: 1, Samples: 1}) // too old

	want := []FootprintDay{
		{Day: yesterday.Format("2006-01-02"), Agent: "codex", Runs: 1, PeakRSSMedian: 50, PeakRSSP90: 50, MedianRSS: 40, CPUSecMedian: 30, MeanCores: 0.5},
		{Day: yesterday.Format("2006-01-02"), Agent: "pi", Runs: 10, PeakRSSMedian: 550, PeakRSSP90: 900, MedianRSS: 55, CPUSecMedian: 5.5, MeanCores: 0.55},
		{Day: today.Format("2006-01-02"), Agent: "pi", Runs: 2, PeakRSSMedian: 200, PeakRSSP90: 300, MedianRSS: 80, CPUSecMedian: 20, MeanCores: 2},
	}
	got, err := st.FootprintDays(time.Now())
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("aggregate (%v):\n got %+v\nwant %+v", err, got, want)
	}

	// the status listener and the public contributor listener serve the same
	public := http.NewServeMux()
	r.a.publicPages(public)
	for name, h := range map[string]http.Handler{"status": r.a.routes(), "contribute": public} {
		srv := httptest.NewServer(h)
		resp, err := http.Get(srv.URL + "/footprint")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		srv.Close()
		var rows []FootprintDay
		if err := json.Unmarshal(body, &rows); err != nil || !slices.Equal(rows, want) {
			t.Errorf("%s: /footprint %d (%v): %s", name, resp.StatusCode, err, body)
		}
		for _, leak := range []string{"o/r", "secret title"} {
			if strings.Contains(string(body), leak) {
				t.Errorf("%s: /footprint shows %q: %s", name, leak, body)
			}
		}
	}

	var out bytes.Buffer
	if err := printFootprint(&out, want); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "codex") || strings.Count(out.String(), "\n") != 4 {
		t.Fatalf("table:\n%s", out.String())
	}
}
