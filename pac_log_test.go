package main

import (
	"context"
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
	return calls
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
