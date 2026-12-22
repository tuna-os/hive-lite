package main

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// what Pipelines-as-Code wrote into tuna-check on tuna-desktop#2127: the
// failing step's last lines are sccache's statistics, printed after the
// error (tuna-desktop#2141)
const pacSccacheText = `<ul>
<li><b>Namespace</b>: <a href="https://dashboard.is.not.configured">pac-tuna-os</a></li>
<li><b>PipelineRun:</b> <a href="https://dashboard.is.not.configured">tuna-check-k8q7f</a></li>
</ul>
<h4>Failure snippet:</h4>
task <b>check</b> has the status <b>"Failed"</b>:
<pre>Compile requests                   812
Cache hits                         790
Cache misses                        22
Cache timeouts                       0
Compile errors                       1
Non-cacheable calls                  0
</pre>`

// fakeKubectl puts a kubectl on PATH that lists one failed pod of
// tuna-check-k8q7f in pac-tuna-os and prints its log; every call is logged.
func fakeKubectl(t *testing.T, podLog string) (calls string) {
	t.Helper()
	dir := t.TempDir()
	calls = filepath.Join(dir, "calls")
	logf := filepath.Join(dir, "pod.log")
	os.WriteFile(logf, []byte(podLog), 0o644)
	script := `#!/bin/sh
echo "$*" >> ` + calls + `
case "$*" in
"get pods -n pac-tuna-os -l tekton.dev/pipelineRun=tuna-check-k8q7f "*) echo tuna-check-k8q7f-check-pod ;;
"logs -n pac-tuna-os tuna-check-k8q7f-check-pod "*) cat ` + logf + ` ;;
*) exit 1 ;;
esac
`
	os.WriteFile(filepath.Join(dir, "kubectl"), []byte(script), 0o755)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	setPacKube(t, kubeAPI{tokenPath: filepath.Join(dir, "no-token")}) // not in a cluster
	return calls
}

func setPacKube(t *testing.T, k kubeAPI) {
	t.Helper()
	old := pacKube
	pacKube = k
	t.Cleanup(func() { pacKube = old })
}

// fakeKubeAPI serves h over TLS as the in-cluster API server and takes every
// kubectl off PATH, as in the daemon image. Every request must be a GET with
// the service account's token.
func fakeKubeAPI(t *testing.T, h http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer sa-token" {
			t.Errorf("%s %s with Authorization %q", r.Method, r.URL, r.Header.Get("Authorization"))
		}
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	k := kubeAPI{server: srv.URL, tokenPath: filepath.Join(dir, "token"), caPath: filepath.Join(dir, "ca.crt")}
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := errors.Join(os.WriteFile(k.tokenPath, []byte("sa-token\n"), 0o600), os.WriteFile(k.caPath, ca, 0o600)); err != nil {
		t.Fatal(err)
	}
	setPacKube(t, k)
	t.Setenv("PATH", t.TempDir())
}

func sccacheCheck() CheckRun {
	c := CheckRun{Name: "Pipelines as Code CI / tuna-check", Status: "completed", Conclusion: "failure"}
	c.Output.Text = pacSccacheText
	return c
}

const pacPodsPath = "/api/v1/namespaces/pac-tuna-os/pods"

const pacPods = `{"items":[
{"metadata":{"name":"lint-pod"},"spec":{"containers":[{"name":"step-lint"}]},"status":{"phase":"Succeeded"}},
{"metadata":{"name":"check-pod"},"spec":{"initContainers":[{"name":"prepare"}],"containers":[{"name":"step-check"},{"name":"step-late"}]},"status":{"phase":"Failed"}}]}`

// The daemon image ships no kubectl: in a cluster the failed pod's log comes
// from the Kubernetes API, with the daemon's service account (#242).
func TestPaCCheckLogReadsTheKubernetesAPIWithoutKubectl(t *testing.T) {
	fakeKubeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch q := r.URL.Query(); {
		case r.URL.Path == pacPodsPath && q.Get("labelSelector") == "tekton.dev/pipelineRun=tuna-check-k8q7f":
			fmt.Fprint(w, pacPods)
		case r.URL.Path == pacPodsPath+"/check-pod/log" && q.Get("container") == "step-check":
			fmt.Fprint(w, "+ cargo test\n"+strings.Repeat("   Compiling filler v0.1.0\n", 1000)+
				"error: test foo failed\n"+strings.Repeat("Cache hits 790\n", 1000))
		case r.URL.Path == pacPodsPath+"/check-pod/log" && q.Get("container") == "step-late":
			w.WriteHeader(http.StatusBadRequest) // never started: the other steps still count
		case r.URL.Path == pacPodsPath+"/check-pod/log" && q.Get("container") == "prepare":
		default:
			t.Errorf("unexpected read of %s", r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	captureLog(t)
	got := (&Forge{}).CheckLogTail(context.Background(), "o/r", sccacheCheck(), 4000)
	if !strings.Contains(got, "error: test foo failed") || len(got) > 4000 {
		t.Fatalf("the failed pod's error is missing (%d bytes):\n%s", len(got), got)
	}
	if strings.Contains(got, "sa-token") {
		t.Fatal("the service account's token is in the log text")
	}
}

// A cluster log that cannot be read leaves the check's text, and the daemon
// says why, once per check.
func TestPaCCheckLogSaysWhyTheClusterLogIsMissing(t *testing.T) {
	forbidden := func(w http.ResponseWriter, msg string) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprintf(w, `{"kind":"Status","message":%q}`, msg)
	}
	for name, tc := range map[string]struct {
		api  http.HandlerFunc // nil: not in a cluster, no kubectl
		want string
	}{
		"no kubectl": {nil, "executable file not found"},
		"pods forbidden": {func(w http.ResponseWriter, r *http.Request) {
			forbidden(w, "pods is forbidden")
		}, "HTTP 403: pods is forbidden"},
		"logs forbidden": {func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == pacPodsPath {
				fmt.Fprint(w, pacPods)
				return
			}
			forbidden(w, "pods/log is forbidden")
		}, "HTTP 403: pods/log is forbidden"},
		"pruned run": {func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"items":[]}`)
		}, "no failed pod"},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.api != nil {
				fakeKubeAPI(t, tc.api)
			} else {
				setPacKube(t, kubeAPI{tokenPath: filepath.Join(t.TempDir(), "no-token")})
				t.Setenv("PATH", t.TempDir())
			}
			logged := captureLog(t)
			f, c := &Forge{}, sccacheCheck()
			for range 2 {
				if got := f.CheckLogTail(context.Background(), "o/r", c, 4000); !strings.Contains(got, "Compile errors") || strings.Contains(got, "forbidden") {
					t.Fatalf("want the check's text alone, got:\n%s", got)
				}
			}
			if s := logged.String(); strings.Count(s, "\n") != 1 || !strings.Contains(s, tc.want) || !strings.Contains(s, "tuna-check-k8q7f") {
				t.Fatalf("want one line with %q, logged:\n%s", tc.want, s)
			}
			// another check gets its own line
			c.ID++
			f.CheckLogTail(context.Background(), "o/r", c, 4000)
			if s := logged.String(); strings.Count(s, "\n") != 2 {
				t.Fatalf("want a line for the second check, logged:\n%s", s)
			}
		})
	}
}

func TestPaCRunFromCheckText(t *testing.T) {
	if ns, n := pacRun(pacSccacheText); ns != "pac-tuna-os" || n != "tuna-check-k8q7f" {
		t.Fatalf("finished check: %q %q", ns, n)
	}
	queued := `PipelineRun <b>[tuna-check-k8q7f](https://dashboard.is.not.configured)</b> has been queued in namespace <b>pac-tuna-os</b><br><br>`
	if ns, n := pacRun(queued); ns != "pac-tuna-os" || n != "tuna-check-k8q7f" {
		t.Fatalf("queued check: %q %q", ns, n)
	}
	if ns, n := pacRun("no run here"); ns != "" || n != "" {
		t.Fatalf("no run: %q %q", ns, n)
	}
}

// A PaC check whose text holds no error line gets the failed pod's log from
// the cluster, so the worker and the decider see the error; a check whose
// text already shows the error, or a cluster with no kubectl, keeps the text.
func TestPaCCheckLogReadsTheClusterWhenTheSnippetHasNoError(t *testing.T) {
	var noise strings.Builder
	for i := 0; i < 400; i++ {
		noise.WriteString("   Compiling crate-filler v0.1.0\n")
	}
	podLog := "[check] + cargo build --workspace\n" + noise.String() +
		"[check] error[E0425]: cannot find value `blur_radius` in this scope\n" +
		"[check]   --> shell/src/overview.rs:212:9\n" +
		"[check] error: could not compile `tuna-shell` (lib) due to 1 previous error\n" +
		"[check] + sccache --show-stats\n[check] Compile requests 812\n"
	calls := fakeKubectl(t, podLog)
	f := &Forge{}
	c := CheckRun{Name: "Pipelines as Code CI / tuna-check", Status: "completed", Conclusion: "failure"}
	c.Output.Text = pacSccacheText
	got := f.CheckLog(context.Background(), "tuna-os/tuna-desktop", c)
	if !strings.Contains(got, "could not compile `tuna-shell`") {
		t.Fatalf("the cluster log's error is missing:\n%s", got)
	}
	// the snippet already has the error: no cluster read
	os.Remove(calls)
	c.Output.Text = pacSccacheText + "\nerror: linking failed"
	if got := f.CheckLog(context.Background(), "tuna-os/tuna-desktop", c); !strings.Contains(got, "linking failed") {
		t.Fatalf("lost the snippet: %s", got)
	}
	if _, err := os.Stat(calls); err == nil {
		t.Fatal("read the cluster for a snippet that already shows the error")
	}
	// no kubectl: the text, as before
	t.Setenv("PATH", t.TempDir())
	c.Output.Text = pacSccacheText
	if got := f.CheckLog(context.Background(), "tuna-os/tuna-desktop", c); !strings.Contains(got, "Compile errors") {
		t.Fatalf("without kubectl the check text must stay: %s", got)
	}
}

func TestPaCCheckLogTailKeepsEarlierFailureMarkerFromTriggeringClusterRead(t *testing.T) {
	calls := fakeKubectl(t, "cluster-only failure")
	text := pacSccacheText + "\nerror: build failed\n" + strings.Repeat("noise\n", 1000)
	c := CheckRun{Name: "Pipelines as Code CI / tuna-check", Status: "completed", Conclusion: "failure"}
	c.Output.Text = text

	got := (&Forge{}).CheckLogTail(context.Background(), "o/r", c, 4000)
	if len(got) > 4000 || !strings.HasSuffix(got, "noise\nnoise") || strings.Contains(got, "cluster-only failure") {
		t.Fatalf("unexpected check log: %s", got)
	}
	if _, err := os.Stat(calls); err == nil {
		t.Fatal("read the cluster even though the full check text has a failure marker")
	}
}

// The decider sees the failed checks' error lines, not only their names.
func TestDeciderPromptCarriesFailLogs(t *testing.T) {
	cfg := &Config{}
	cfg.defaults()
	pr := &PRState{State: "open"}
	pr.Number, pr.Head.Ref, pr.Base.Ref = 9, "hive-lite/1", "main"
	in := deciderInput{Repo: "o/r", Issue: &Issue{Number: 1, Title: "x"}, PR: pr, CI: &CI{State: "failure"},
		FailLogs: "#### Pipelines as Code CI / tuna-check (failure)\n```\nerror[E0425]: cannot find value `blur_radius`\n```\n"}
	if p := deciderPrompt(cfg, in); !strings.Contains(p, "cannot find value `blur_radius`") {
		t.Fatal("the decider's prompt lacks the failed check's log")
	}
}

func TestTailBufKeepsTheEnd(t *testing.T) {
	var b tailBuf
	chunk := strings.Repeat("x", 1<<20)
	for i := 0; i < 9; i++ {
		b.Write([]byte(chunk))
	}
	b.Write([]byte("THE END"))
	s := b.String()
	if len(s) != pacLogMax || !strings.HasSuffix(s, "THE END") {
		t.Fatalf("len %d, tail %q", len(s), s[len(s)-10:])
	}
}

// mesonPodLog is the log of a gtk-office-suite-test pod: the test failures,
// then more than 12 KB of skipped tests, the summary and sccache's statistics
// (#254).
func mesonPodLog() string {
	var b strings.Builder
	for i := range 300 {
		fmt.Fprintf(&b, "%3d/300 suite / test-%d   OK   0.10s\n", i+1, i)
	}
	b.WriteString(` 13/300 office:ui / test-ruler        FAIL            0.31s   killed by signal 6 SIGABRT
# Start of ruler tests
**
ERROR:../tests/ruler.c:212:test_ruler_drag: assertion failed (width == 40): (39 == 40)
Bail out! ERROR:../tests/ruler.c:212:test_ruler_drag: assertion failed (width == 40): (39 == 40)
`)
	for i := range 300 {
		fmt.Fprintf(&b, "%3d/300 office:a11y / test-needs-display-%d   SKIP   0.01s   exit status 77\n", i+1, i)
	}
	b.WriteString("Ok:                 299\nExpected Fail:      0\nFail:               1\nSkipped:            300\n" +
		"Full log written to /workspace/build/meson-logs/testlog.txt\n+ sccache --show-stats\n" + sccacheStats)
	return b.String()
}

const sccacheStats = "Compile requests                   812\nCache hits                         790\nCompile errors                       0\n"

// A test runner's failure far before the end of the pod's log reaches the
// worker (CheckLog) and the decider (failLogs), read either way (#254). The
// check's own text holds only the runner's summary, which names no test: it
// must not stop the cluster read.
func TestPaCCheckLogShowsTestRunnerFailureBeforeLongSummary(t *testing.T) {
	c := sccacheCheck()
	c.Output.Text += "\n<pre>Ok: 299\nExpected Fail: 0\nFail: 1\nSkipped: 300\ntest result: FAILED. 41 passed; 1 failed</pre>"
	for name, setup := range map[string]func(*testing.T){
		"kubernetes API": func(t *testing.T) {
			fakeKubeAPI(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == pacPodsPath {
					fmt.Fprint(w, pacPods)
				} else if r.URL.Query().Get("container") == "step-check" {
					fmt.Fprint(w, mesonPodLog())
				}
			})
		},
		"kubectl": func(t *testing.T) {
			const prefix = "[pod/tuna-check-k8q7f-check-pod/step-check] "
			fakeKubectl(t, prefix+strings.ReplaceAll(strings.TrimSpace(mesonPodLog()), "\n", "\n"+prefix))
		},
	} {
		t.Run(name, func(t *testing.T) {
			setup(t)
			f := &Forge{}
			for role, got := range map[string]string{
				"worker":  f.CheckLog(context.Background(), "o/r", c),
				"decider": (&Roles{forge: f}).failLogs(context.Background(), "o/r", []CheckRun{c}),
			} {
				for _, want := range []string{"office:ui / test-ruler ", "ERROR:../tests/ruler.c:212:test_ruler_drag: assertion failed", "Compile requests"} {
					if !strings.Contains(got, want) {
						t.Errorf("%s: %q is missing (%d bytes):\n%s", role, want, len(got), got)
					}
				}
			}
		})
	}
}

// skipReports are the forms a step's list of explained skips takes; the words
// in the reasons ("exit code", "Error:") tell of no failure (#267).
var skipReports = map[string]string{
	"list under its count": "10 skipped test(s), all explained:\n  test-needs-display-1: needs a display (exit code 77)\n  test-needs-display-2: Error: no display",
	"list above its count": "Skips:\n  test-needs-display-2: Error: no display\n10 skipped test(s), all explained",
	"bulleted list":        "Skipped tests:\n- test-needs-display-2: Error: no display\n* test-net: fatal: no network",
	"exit code 77":         "test-needs-display-1: needs a display (exit code 77)",
	"status first":         "SKIP: test-needs-display-2: Error: no display\n[SKIPPED] test-net: fatal: no network",
	"meson":                " 13/300 office:a11y / test-needs-display-1   SKIP   0.01s   Error: no display",
	"TAP":                  "ok 3 - /ruler/drag # SKIP Error: no display",
	"colored":              "\x1b[33mSKIP\x1b[0m test-needs-display-2: Error: no display",
}

// A snippet that holds only a skip report and sccache's statistics shows no
// failure: the worker and the decider get the failing test from the cluster.
func TestPaCCheckLogReadsTheClusterWhenTheSnippetHasOnlyExplainedSkips(t *testing.T) {
	for name, report := range skipReports {
		t.Run(name, func(t *testing.T) {
			calls := fakeKubectl(t, mesonPodLog())
			c := sccacheCheck()
			c.Output.Text = strings.Replace(pacSccacheText, "<pre>", "<pre>"+report+"\n+ sccache --show-stats\n", 1)
			f := &Forge{}
			for role, read := range map[string]func() string{
				"worker":  func() string { return f.CheckLog(context.Background(), "o/r", c) },
				"decider": func() string { return (&Roles{forge: f}).failLogs(context.Background(), "o/r", []CheckRun{c}) },
			} {
				os.Remove(calls)
				got := read()
				if _, err := os.Stat(calls); err != nil {
					t.Errorf("%s: the cluster was not read", role)
				}
				for _, want := range []string{"office:ui / test-ruler ", "ERROR:../tests/ruler.c:212:test_ruler_drag: assertion failed"} {
					if !strings.Contains(got, want) {
						t.Errorf("%s: %q is missing (%d bytes):\n%s", role, want, len(got), got)
					}
				}
			}
			// an unreadable cluster leaves the check's text
			captureLog(t)
			t.Setenv("PATH", t.TempDir())
			if got := f.CheckLog(context.Background(), "o/r", c); !strings.Contains(got, "Compile requests") {
				t.Errorf("lost the check's text:\n%s", got)
			}
		})
	}
}

// A real error still stops the cluster read, also next to a skip report.
func TestShowsFailure(t *testing.T) {
	for _, l := range []string{
		"error[E0425]: cannot find value `skip` in this scope",
		"src/skip.rs:10:5: error: expected `;`",
		"skip.c:10:5: error: expected ';'",
		"FAILED: src/ruler.o",
		"FAILED tests/test_ruler.py::test_drag - assert 39 == 40",
		"--- FAIL: TestRuler (0.00s)",
		"make: the command ended with exit code 2",
		"error: 2 skipped test(s) without a reason",
		"ERROR:../tests/ruler.c:212:test_ruler_drag: assertion failed (width == 40)",
		"thread 'ruler::tests::drag' panicked at src/ruler.rs:10:5:",
	} {
		if !showsFailure(l) {
			t.Errorf("%q alone shows a failure", l)
		}
		for name, report := range skipReports {
			for _, text := range []string{l + "\n" + report + "\n" + sccacheStats, report + "\n" + l + "\n" + sccacheStats} {
				if !showsFailure(text) {
					t.Errorf("%s: the failure is missed in:\n%s", name, text)
				}
			}
		}
	}
	// that a test failed, without the reason, is not enough
	for _, l := range []string{
		"Fail:               1",
		"test result: FAILED. 41 passed; 1 failed; 0 ignored",
		" 13/300 office:ui / test-ruler   FAIL   0.31s   killed by signal 6 SIGABRT",
		"not ok 3 - known bug # TODO fix the ruler",
	} {
		if showsFailure(l) {
			t.Errorf("%q does not say why a test failed", l)
		}
	}
}

func TestFailureExcerptKeepsTestRunnerFailures(t *testing.T) {
	before := strings.Repeat("  1/300 suite / test-a   OK   0.10s\n", 200)
	after := strings.Repeat("  2/300 suite / test-b   SKIP   0.01s\n", 300) + sccacheStats
	for _, mark := range []string{
		" 13/300 suite / test-x        FAIL            0.31s   killed by signal 6 SIGABRT",
		" 14/300 suite / test-x        TIMEOUT        30.02s   killed by signal 15 SIGTERM",
		"ERROR:../tests/x.c:212:test_y: assertion failed (a == b)",
		"Bail out! ERROR:../tests/x.c:212:test_y: assertion failed (a == b)",
		"(test-x:42): Gtk-ERROR **: 09:53:46.123: no display",
		"not ok 7 - /ruler/drag",
		"    not ok 2 /ruler/subtest",
		"Fail:               1",
		"test ruler::tests::drag ... FAILED",
		"thread 'ruler::tests::drag' panicked at src/ruler.rs:10:5:",
		"thread 'ruler::tests::drag' (4242) panicked at src/ruler.rs:10:5:",
		"test result: FAILED. 41 passed; 1 failed; 0 ignored",
		"test result: \x1b[31mFAILED\x1b[0m. 41 passed; 1 failed; 0 ignored",
		"        FAIL [   0.103s] office ruler::tests::drag",
		"\x1b[31;1m     SIGABRT\x1b[0m [   0.103s] (13/300) office ruler::tests::drag",
	} {
		for _, prefix := range []string{"", "2026-12-20T02:37:00.1234567Z ", "[pod/run-test-pod/step-test] "} {
			got := failureExcerpt(before+prefix+mark+"\n"+after, 4000)
			if !strings.Contains(got, prefix+mark+"\n") || len(got) > 4000 {
				t.Errorf("%q: %d bytes, kept=%v", prefix+mark, len(got), strings.Contains(got, mark))
			}
		}
	}
}

// Lines that report no failure are no markers: an excerpt of them would be
// noise. With no marker at all, the tail gets the whole budget.
func TestFailureExcerptWithoutMarkerIsATailOfTheWholeBudget(t *testing.T) {
	for _, l := range []string{
		"  2/300 suite / test-b   SKIP   0.01s",
		"  3/300 suite / test-c   EXPECTEDFAIL   0.01s   exit status 1",
		"Expected Fail:      0",
		"Expected Fail:      3",
		"Fail:               0",
		"Timeout:            0",
		"Compile errors                       0",
		"not ok 3 - known bug # TODO fix the ruler",
		"ok 7 - /ruler/drag",
		"test result: ok. 42 passed; 0 failed; 0 ignored",
		"        PASS [   0.103s] office ruler::tests::drag",
		"        SLOW [> 60.000s] office ruler::tests::drag",
	} {
		log := l + "\n" + strings.Repeat("filler\n", 200) + strings.Repeat("x", 80) + "\n" + strings.Repeat("filler line\n", 1000)
		for _, budget := range []int{4000, 12000} {
			got := failureExcerpt(log, budget)
			if strings.Contains(got, l) || len(got) > budget || len(got) < budget-10 || !strings.HasSuffix(log, strings.TrimPrefix(got, "…")) {
				t.Errorf("%q: want a tail of %d bytes, got %d:\n%s", l, budget, len(got), trunc(got, 200))
			}
		}
	}
}
