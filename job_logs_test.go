package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTrimCleanupDropsPostJobLines(t *testing.T) {
	ts := "2026-01-01T00:00:00.0000000Z "
	in := ts + "build\n" + ts + "::error::emerge failed\n" + ts + "Post job cleanup.\n" + ts + "[command]/usr/bin/git version\n" + ts + "Cleaning up orphan processes\n"
	got := trimCleanup(in)
	if got != ts+"build\n"+ts+"::error::emerge failed" {
		t.Fatalf("got %q", got)
	}
	if trimCleanup("a\nb") != "a\nb" {
		t.Fatal("log without cleanup must be unchanged")
	}
}

func TestTrimCleanupKeepsEarlierMentions(t *testing.T) {
	in := "test output: Post job cleanup is mentioned here\n::error::real failure\n2026-01-01T00:00:00.0000000Z Post job cleanup.\nz"
	if got := trimCleanup(in); got != "test output: Post job cleanup is mentioned here\n::error::real failure" {
		t.Fatalf("got %q", got)
	}
}

func TestTrimCleanupKeepsEarlierExactMatch(t *testing.T) {
	in := "build output\nPost job cleanup.\n##[error]real failure\n2026-01-01T00:00:00.0000000Z Post job cleanup.\ncleanup"
	if got := trimCleanup(in); got != "build output\nPost job cleanup.\n##[error]real failure" {
		t.Fatalf("got %q", got)
	}
}

func TestTrimCleanupHeaderForms(t *testing.T) {
	ts := "2026-01-01T00:00:00.0000000Z "
	cause := ts + "build\n" + ts + "##[error]Process completed with exit code 1."
	for _, h := range []string{
		"Post job cleanup.",
		"##[group]Post job cleanup.",
		"Post Run actions/checkout@v4",
		"##[group]Post Run actions/checkout@v4",
		"##[group]Post Run ./.github/actions/setup",
	} {
		if got := trimCleanup(cause + "\n" + ts + h + "\n" + ts + "[command]/usr/bin/git version\n"); got != cause {
			t.Errorf("header %q: got %q", h, got)
		}
	}
	for _, l := range []string{
		"Post Run summary: 3 failed",
		"Post Run hooks failed in a/b",
		"see Post Run actions/checkout@v4",
		"##[group]Run actions/checkout@v4",
	} {
		in := ts + "build\n" + ts + l + "\n" + ts + "cause"
		if got := trimCleanup(in); got != in {
			t.Errorf("output line %q was taken for a header: got %q", l, got)
		}
	}
}

func TestJobLogDropsEveryPostStep(t *testing.T) {
	ts := "2026-01-01T00:00:00.0000000Z "
	var log strings.Builder
	for i := 0; i < 300; i++ {
		fmt.Fprintf(&log, "%scompiling unit %d\n", ts, i)
	}
	log.WriteString(ts + " * ERROR: cosmic-base/cosmic-files failed (compile phase):\n")
	log.WriteString(ts + "cannot find -lxkbcommon\n")
	log.WriteString(ts + "##[error]Process completed with exit code 1.\n")
	log.WriteString(ts + "Post job cleanup.\n")
	for i := 0; i < 40; i++ {
		fmt.Fprintf(&log, "%sbuildx cleanup: removing builder state and temporary files, part %d\n", ts, i)
	}
	log.WriteString(ts + "Post job cleanup.\n" + ts + "[command]/usr/bin/git version\n" + ts + "Cleaning up orphan processes\n")

	f := jobLogForgeWithLog(t, `[]`, log.String(), true)
	for _, budget := range []int{2500, 4000} {
		got := f.JobLog(context.Background(), "o/r", 7, budget)
		if !strings.Contains(got, "cannot find -lxkbcommon") || !strings.HasSuffix(got, "##[error]Process completed with exit code 1.") {
			t.Errorf("budget %d: the cause is missing:\n%s", budget, got)
		}
		for _, noise := range []string{"Post job cleanup.", "buildx cleanup", "/usr/bin/git version", "orphan processes"} {
			if strings.Contains(got, noise) {
				t.Errorf("budget %d: cleanup line %q kept", budget, noise)
			}
		}
	}
}

func jobLogForge(t *testing.T, annotations string, logOK bool) *Forge {
	return jobLogForgeWithLog(t, annotations, "build\nemerge failed\n2026-01-01T00:00:00.0000000Z Post job cleanup.\nnoise\n", logOK)
}

func jobLogForgeWithLog(t *testing.T, annotations, jobLog string, logOK bool) *Forge {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/check-runs/7/annotations"):
			if r.URL.Query().Get("per_page") != "100" {
				t.Errorf("annotations page size: %s", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(annotations))
		case strings.HasSuffix(r.URL.Path, "/actions/jobs/7/logs"):
			if !logOK {
				http.Error(w, "gone", 404)
				return
			}
			_, _ = w.Write([]byte(jobLog))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("FAKE_TOKEN", "t")
	cfg := &Config{}
	cfg.Forge.BaseURL, cfg.Forge.TokenEnv = srv.URL, "FAKE_TOKEN"
	gh, err := newGH(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return &Forge{gh: gh, cfg: cfg}
}

const testAnns = `[{"annotation_level":"notice","message":"fyi"},
{"annotation_level":"failure","title":"Build","message":"emerge cosmic-files failed","path":".github","start_line":1},
{"annotation_level":"warning","message":"slow","path":"a.go","start_line":9}]`

func TestJobLogAnnotationsAndTrimmedLog(t *testing.T) {
	f := jobLogForge(t, testAnns, true)
	got := f.JobLog(context.Background(), "o/r", 7, 1000)
	want := "Annotations:\n[failure] Build emerge cosmic-files failed\n[warning] slow (a.go:9)\n\nLog:\nbuild\nemerge failed"
	if got != want {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	c := CheckRun{ID: 7, App: &struct {
		ID   int64  `json:"id"`
		Slug string `json:"slug"`
	}{0, "github-actions"}}
	if got := f.CheckLog(context.Background(), "o/r", c); got != want {
		t.Fatalf("CheckLog got %q", got)
	}
}

func TestJobLogAnnotationsWhenLogFails(t *testing.T) {
	f := jobLogForge(t, testAnns, false)
	got := f.JobLog(context.Background(), "o/r", 7, 1000)
	if got != "Annotations:\n[failure] Build emerge cosmic-files failed\n[warning] slow (a.go:9)\n" {
		t.Fatalf("got %q", got)
	}
	if got := jobLogForge(t, `[]`, false).JobLog(context.Background(), "o/r", 7, 1000); got != "" {
		t.Fatalf("got %q", got)
	}
}

func TestJobLogBoundsHighVolumeAnnotations(t *testing.T) {
	var anns strings.Builder
	anns.WriteByte('[')
	for i := 0; i < 100; i++ {
		if i > 0 {
			anns.WriteByte(',')
		}
		fmt.Fprintf(&anns, `{"annotation_level":"failure","title":"failure %d","message":"%s"}`,
			i, strings.Repeat("x", 1000))
	}
	anns.WriteByte(']')

	f := jobLogForge(t, anns.String(), true)
	const budget = 2500
	got := f.JobLog(context.Background(), "o/r", 7, budget)
	if len(got) > budget {
		t.Fatalf("JobLog exceeded %d-byte budget: %d bytes", budget, len(got))
	}
	if !strings.Contains(got, "[failure] failure 0") || !strings.Contains(got, "Log:\nbuild\nemerge failed") {
		t.Fatalf("expected useful annotations and log within budget:\n%s", got)
	}
}

func TestJobLogKeepsFailureListedAfterWarnings(t *testing.T) {
	var anns strings.Builder
	anns.WriteByte('[')
	for i := 0; i < 25; i++ {
		fmt.Fprintf(&anns, `{"annotation_level":"warning","title":"warning %02d","message":"%s"},`,
			i, strings.Repeat("w", 900))
	}
	anns.WriteString(`{"annotation_level":"failure","title":"first","message":"cannot find -lxkbcommon"},`)
	anns.WriteString(`{"annotation_level":"failure","title":"second","message":"exit code 1"}]`)

	for _, logOK := range []bool{true, false} {
		f := jobLogForge(t, anns.String(), logOK)
		for _, budget := range []int{2500, 4000} {
			got := f.JobLog(context.Background(), "o/r", 7, budget)
			if len(got) > budget {
				t.Errorf("log %v, budget %d: got %d bytes", logOK, budget, len(got))
			}
			want := "Annotations:\n[failure] first cannot find -lxkbcommon\n[failure] second exit code 1\n[warning] warning 00 "
			if !strings.HasPrefix(got, want) {
				t.Errorf("log %v, budget %d: failures are not first:\n%s", logOK, budget, got)
			}
		}
	}
}

func TestFailLogsPreserveAnnotationsWithinBudget(t *testing.T) {
	var log strings.Builder
	log.WriteString("emerge cosmic-files failed\n")
	for i := 0; i < 5000; i++ {
		log.WriteString("noise\n")
	}
	f := jobLogForgeWithLog(t, testAnns, log.String(), true)
	r := &Roles{forge: f}
	app := &struct {
		ID   int64  `json:"id"`
		Slug string `json:"slug"`
	}{0, "github-actions"}
	got := r.failLogs(context.Background(), "o/r", []CheckRun{
		{ID: 7, Name: "cosmic-files", Status: "completed", Conclusion: "failure", App: app},
	})
	if !strings.Contains(got, "[failure] Build emerge cosmic-files failed") {
		t.Fatalf("failed check annotations were truncated:\n%s", got)
	}
}

func TestFailureExcerptKeepsEarlyError(t *testing.T) {
	var sb strings.Builder
	for i := 0; i < 50; i++ {
		fmt.Fprintf(&sb, "setup line %d\n", i)
	}
	sb.WriteString("[00:00:28] FAILURE kde-buildstream.bst:qt/qtdeclarative.bst: Running commands\n")
	sb.WriteString("/usr/lib/libexec/qlalr: error while loading shared libraries: libQt6Core.so.6\n")
	for i := 0; i < 400; i++ {
		fmt.Fprintf(&sb, "cleanup %d\n", i)
	}
	log := sb.String()
	if strings.Contains(tail(log, 2500), "FAILURE") {
		t.Fatal("fixture: tail should miss the error")
	}
	got := failureExcerpt(log, 2500)
	if !strings.Contains(got, "FAILURE kde-buildstream.bst:qt/qtdeclarative.bst") || !strings.Contains(got, "cleanup 399") {
		t.Fatalf("excerpt lacks error or tail:\n%s", got)
	}
	if len(got) > 2500 {
		t.Fatalf("over budget: %d", len(got))
	}
}

func TestFailureExcerptKeepsGradleWhatWentWrong(t *testing.T) {
	var sb strings.Builder
	for i := 0; i < 300; i++ {
		fmt.Fprintf(&sb, "> Task :compile%d\n", i)
	}
	sb.WriteString("FAILURE: Build failed with an exception.\n\n* What went wrong:\n")
	sb.WriteString("Execution failed for task ':spotlessFlexmarkCheck'.\n> The following files had format violations:\n")
	sb.WriteString("      docs/tunamail/device-verification.md\n          @@ -214,3 +214,4 @@\n          +\n")
	sb.WriteString("  Run './gradlew spotlessApply' to fix all violations.\n\n")
	sb.WriteString("* Try:\n> Run with --stacktrace option to get the stack trace.\n")
	for i := 0; i < 300; i++ {
		fmt.Fprintf(&sb, "cleanup %d\n", i)
	}
	log := sb.String()
	got := failureExcerpt(log, 2500)
	for _, want := range []string{"* What went wrong:", "device-verification.md", "Run './gradlew spotlessApply'", "cleanup 299"} {
		if !strings.Contains(got, want) {
			t.Fatalf("excerpt lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "--stacktrace") {
		t.Fatalf("excerpt runs past the * Try: line:\n%s", got)
	}
	if len(got) > 2500 {
		t.Fatalf("over budget: %d", len(got))
	}
}

func TestFailureExcerptOtherTools(t *testing.T) {
	for _, mark := range []string{"FAILED tests/test_a.py::test_x - assert 1 == 2", "error[E0308]: mismatched types", "--- FAIL: TestFoo (0.00s)", "npm ERR! code ELIFECYCLE"} {
		log := strings.Repeat("noise line\n", 50) + mark + "\n" + strings.Repeat("cleanup line\n", 500)
		if got := failureExcerpt(log, 2500); !strings.Contains(got, mark) || len(got) > 2500 {
			t.Errorf("%q: kept=%v len=%d", mark, strings.Contains(got, mark), len(got))
		}
	}
	log := strings.Repeat("noise\n", 50) + "=== short test summary info ===\nFAILED a.py::t - boom\nSKIPPED x\n=== 1 failed in 0.1s ===\n" + strings.Repeat("cleanup\n", 500)
	if got := failureExcerpt(log, 2500); !strings.Contains(got, "FAILED a.py::t - boom") || !strings.Contains(got, "SKIPPED x") {
		t.Errorf("pytest summary lost:\n%s", got)
	}
}

func TestCheckLogReadsPaCOutputText(t *testing.T) {
	var c CheckRun
	c.Name = "Pipelines as Code CI / tuna-check"
	c.App = &struct {
		ID   int64  `json:"id"`
		Slug string `json:"slug"`
	}{ID: 6177391, Slug: "konflux-utah"}
	c.Output.Summary = "Pipelines as Code CI/tuna-check has <b>failed</b>."
	c.Output.Text = "<ul><li><b>Namespace</b>: pac-tuna-os</li></ul><hr><h4>Task Statuses:</h4><pre>error[E0425]: cannot find value `x` in this scope<br>  --&gt; src/main.rs:3:5</pre>"
	got := (&Forge{}).CheckLog(context.Background(), "o/r", c)
	if !strings.Contains(got, "error[E0425]: cannot find value `x`") || !strings.Contains(got, "--> src/main.rs:3:5") || strings.Contains(got, "<pre>") {
		t.Fatalf("PaC check text not in the log: %q", got)
	}
}

func TestFailureExcerptTimestampedLog(t *testing.T) {
	var sb strings.Builder
	ts := func(s string) { sb.WriteString("2026-12-20T02:37:00.1234567Z " + s + "\n") }
	for i := 0; i < 300; i++ {
		ts(fmt.Sprintf("> Task :compile%d", i))
	}
	ts("* What went wrong:")
	ts("> The following files had format violations:")
	ts("  Run './gradlew spotlessApply' to fix all violations.")
	ts("")
	ts("* Try:")
	ts("> Run with --stacktrace option to get the stack trace.")
	for i := 0; i < 300; i++ {
		ts(fmt.Sprintf("cleanup %d", i))
	}
	got := failureExcerpt(sb.String(), 2500)
	if !strings.Contains(got, "spotlessApply") || strings.Contains(got, "--stacktrace") || len(got) > 2500 {
		t.Fatalf("gradle block wrong (len %d):\n%s", len(got), got)
	}
	sb.Reset()
	for i := 0; i < 50; i++ {
		ts("noise")
	}
	ts("=== short test summary info ===")
	ts("FAILED tests/a.py::t - boom")
	ts("=== 1 failed in 0.1s ===")
	ts("mid")
	ts("after-block-line")
	for i := 0; i < 500; i++ {
		ts("cleanup")
	}
	got = failureExcerpt(sb.String(), 2500)
	if !strings.Contains(got, "FAILED tests/a.py::t - boom") || strings.Contains(got, "after-block-line") {
		t.Fatalf("pytest block wrong:\n%s", got)
	}
}

func TestFailureExcerptManyMarkersWithinBudget(t *testing.T) {
	var sb strings.Builder
	for i := 0; i < 400; i++ {
		fmt.Fprintf(&sb, "error: problem %d\n", i)
		for j := 0; j < 6; j++ {
			sb.WriteString("noise\n")
		}
	}
	if got := failureExcerpt(sb.String(), 2500); len(got) > 2500 {
		t.Fatalf("over budget: %d", len(got))
	}
}

func goTestLog(before, after int, failures string) string {
	var sb strings.Builder
	ts := func(s string) { sb.WriteString("2026-12-25T01:53:40.1234567Z " + s + "\n") }
	noise := func(n int) {
		for i := 0; i < n; i++ {
			ts(fmt.Sprintf("2026/12/25 01:53:40 o/r#%d: worker failed: fake: backend_error: command exited 1", i))
			ts(fmt.Sprintf("2026/12/25 01:53:40 o/r#%d: decider failed: infrastructure: git worktree: exit status 128: fatal: invalid reference: feat/x", i))
		}
	}
	noise(before)
	for _, l := range strings.Split(failures, "\n") {
		ts(l)
	}
	noise(after)
	ts("FAIL")
	ts("FAIL\tgithub.com/tuna-os/hive-lite\t512.3s")
	ts("FAIL")
	ts("##[error]Process completed with exit code 1.")
	return sb.String()
}

func TestFailureExcerptNamesTheFailingGoTest(t *testing.T) {
	const msg = "needle_test.go:12: got 1, want 2"
	for name, c := range map[string]struct {
		failure string
		want    []string
	}{
		"test": {"--- FAIL: TestNeedle (0.01s)\n    " + msg, []string{"--- FAIL: TestNeedle (", msg}},
		"subtest": {"--- FAIL: TestNeedle (0.01s)\n    --- FAIL: TestNeedle/case (0.00s)\n        " + msg,
			[]string{"--- FAIL: TestNeedle/case", msg}},
	} {
		for _, at := range []int{5, 250, 480} {
			log := goTestLog(at, 700-at, c.failure)
			for _, annotations := range []string{"", "[failure] Process completed with exit code 1.\n"} {
				for _, budget := range []int{12000, 4000, 2500} {
					got := boundedJobLog(annotations, log, budget)
					if len(got) > budget {
						t.Errorf("%s at %d, budget %d: got %d bytes", name, at, budget, len(got))
					}
					for _, want := range c.want {
						if !strings.Contains(got, want) {
							t.Errorf("%s at %d, budget %d, annotations %v: lacks %q", name, at, budget, annotations != "", want)
						}
					}
				}
			}
		}
	}
}

func TestFailureExcerptNamesTheFirstOfManyGoTests(t *testing.T) {
	var fails []string
	for i := 0; i < 300; i++ {
		fails = append(fails, fmt.Sprintf("--- FAIL: TestNeedle%03d (0.01s)\n    needle_test.go:%d: got 1, want 2", i, i))
	}
	log := goTestLog(300, 300, strings.Join(fails, "\n"))
	for _, budget := range []int{12000, 4000, 2500} {
		got := failureExcerpt(log, budget)
		if len(got) > budget {
			t.Errorf("budget %d: got %d bytes", budget, len(got))
		}
		for _, want := range []string{"TestNeedle000 (", "needle_test.go:0:", "TestNeedle001 (", "TestNeedle002 ("} {
			if !strings.Contains(got, want) {
				t.Errorf("budget %d: lacks %q", budget, want)
			}
		}
	}
}
