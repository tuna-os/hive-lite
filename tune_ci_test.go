package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func testCITuner(t *testing.T) *ciTuner {
	t.Helper()
	c := &Config{Tune: TuneConfig{OpenPRs: true}}
	c.Forge.Repos = []string{"o/Big", "o/small", "o/idle"}
	c.Governor.MaxOpenPRs = 5
	c.Governor.MaxOpenPRsRepo = map[string]int{"o/Big": 25}
	c.tuneDefaults()
	ct := newCITuner(c, testTuner(t, 2, 1, 2).store)
	ct.used("o/Big", 20)
	ct.used("o/small", 3)
	return ct
}

func ciWaits(minutes float64) []ciLoad {
	w := make([]ciWait, 20)
	for i := range w {
		w[i].Min = minutes
	}
	return []ciLoad{{Repo: "o/small", Jobs: 40, Waits: w[:5]}, {Repo: "o/Big", Jobs: 280, Waits: w}, {Repo: "o/idle"}}
}

func TestCITunerCutsTheHeaviestRepoAndGivesBack(t *testing.T) {
	ct := testCITuner(t)
	g := &Governor{cfg: ct.cfg, tuneCI: ct}
	now := tuneT0
	ct.apply(now, ciWaits(25))
	if got := g.openPRCap("o/big"); got != 16 { // 4/5 of the 20 in use, not of 25
		t.Fatalf("cap %d, want 16", got)
	}
	if g.openPRCap("o/small") != 5 || g.openPRCap("o/idle") != 5 {
		t.Fatal("a repo that is not the heaviest was cut")
	}
	ct.apply(now.Add(10*time.Minute), ciWaits(25))
	if got := g.openPRCap("o/Big"); got != 16 {
		t.Fatalf("cut again before the first cut could show: %d", got)
	}
	if again := newCITuner(ct.cfg, ct.store); again.caps["o/big"] != 16 {
		t.Fatalf("not kept over a restart: %v", again.caps)
	}
	now = now.Add(time.Hour)
	ct.apply(now, ciWaits(10)) // between the two thresholds: hold
	if got := g.openPRCap("o/Big"); got != 16 {
		t.Fatalf("moved to %d at a middling wait", got)
	}
	for i := 0; i < 20; i++ {
		now = now.Add(time.Hour)
		ct.apply(now, ciWaits(1))
	}
	if got := g.openPRCap("o/Big"); got != 25 || len(ct.caps) != 0 || len(ct.store.tuneCaps()) != 0 {
		t.Fatalf("cap %d, want the configured 25 and nothing kept: %v", got, ct.store.tuneCaps())
	}
}

func TestCITunerFloorThenNextRepo(t *testing.T) {
	ct := testCITuner(t)
	g := &Governor{cfg: ct.cfg, tuneCI: ct}
	for i := 0; i < 40; i++ {
		ct.used("o/Big", g.openPRCap("o/Big"))
		ct.used("o/small", min(3, g.openPRCap("o/small")))
		ct.apply(tuneT0.Add(time.Duration(i)*time.Hour), ciWaits(60))
	}
	if b, s := g.openPRCap("o/Big"), g.openPRCap("o/small"); b != 8 || s != ciFloor {
		t.Fatalf("caps %d and %d, want a third of 25 and the floor %d", b, s, ciFloor)
	}
	ct.cfg.Governor.MaxOpenPRsRepo["o/small"] = 1 // lower than the floor: it stays the most
	if g.openPRCap("o/small") != 1 {
		t.Fatal("the floor raised a configured cap")
	}
}

// 2026-12-22: tuna-desktop sat at 2 of 25 for hours, and one slot per half hour
// would have taken it most of a day to come back.
func TestCITunerRecoversFromAnOldDeepCut(t *testing.T) {
	ct := testCITuner(t)
	ct.store.setTuneCap("o/big", 2)
	ct = newCITuner(ct.cfg, ct.store)
	g := &Governor{cfg: ct.cfg, tuneCI: ct}
	if got := g.openPRCap("o/Big"); got != 8 {
		t.Fatalf("cap %d after a restart, want at least a third of 25", got)
	}
	for i := 1; i <= 4; i++ {
		ct.apply(tuneT0.Add(time.Duration(i)*ciChangeEvery), ciWaits(6)) // under half of 15
	}
	if got := g.openPRCap("o/Big"); got != 25 {
		t.Fatalf("cap %d two hours into a short queue, want 25", got)
	}
}

func TestCITunerIgnoresAHandfulOfJobs(t *testing.T) {
	ct := testCITuner(t)
	ct.apply(tuneT0, []ciLoad{{Repo: "o/Big", Jobs: 3, Waits: []ciWait{{90, false}, {90, false}, {90, false}}}})
	if len(ct.caps) != 0 {
		t.Fatalf("cut on three jobs: %v", ct.caps)
	}
}

// 2026-12-22: with the heavy repos at their least, tuna-auth was cut from 5 PRs
// to 2 for 2 of several hundred jobs.
func TestCITunerLeavesRepoWithFewJobsAlone(t *testing.T) {
	ct := testCITuner(t)
	g := &Governor{cfg: ct.cfg, tuneCI: ct}
	loads := ciWaits(60)
	for i := range loads {
		loads[i].Jobs = map[string]int{"o/Big": 95, "o/small": 5}[loads[i].Repo]
	}
	for i := range 10 {
		ct.used("o/Big", g.openPRCap("o/Big"))
		ct.used("o/small", 5)
		ct.apply(tuneT0.Add(time.Duration(i)*time.Hour), loads)
	}
	if b, s := g.openPRCap("o/Big"), g.openPRCap("o/small"); b != 8 || s != 5 {
		t.Fatalf("caps %d and %d, want 8 and the configured 5", b, s)
	}
}

func TestOpenPRCapWithoutTheTuner(t *testing.T) {
	ct := testCITuner(t)
	ct.cfg.Tune.OpenPRs = false
	if newCITuner(ct.cfg, ct.store) != nil {
		t.Fatal("runs while off")
	}
	if g := (&Governor{cfg: ct.cfg}); g.openPRCap("o/Big") != 25 {
		t.Fatal("the configured cap changed")
	}
}

func TestHostedLoadCountsOnlyGitHubsRunners(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	at := func(m int) string { return now.Add(time.Duration(m) * time.Minute).Format(time.RFC3339) }
	job := func(status, label string, created, started, runner int) string {
		return fmt.Sprintf(`{"status":%q,"labels":[%q],"created_at":%q,"started_at":%q,"runner_id":%d}`, status, label, at(created), at(started), runner)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/gone/"):
			http.Error(w, "gone", http.StatusNotFound)
		case strings.HasSuffix(r.URL.Path, "/runs/1/jobs"):
			fmt.Fprintf(w, `{"jobs":[%s]}`, strings.Join([]string{
				job("queued", "ubuntu-24.04", -30, -30, 0),
				job("in_progress", "ubuntu-latest", -30, -10, 7),
				job("completed", "ubuntu-latest", -300, -290, 7), // long ago
				job("in_progress", "ubuntu-latest", -5, -400, 7), // a re-run
				job("queued", "self-hosted", -99, -99, 0),
				job("queued", "runs-on=1/runner=kvm-amd64", -99, -99, 0),
			}, ","))
		case r.URL.Query().Get("status") == "in_progress":
			fmt.Fprint(w, `{"workflow_runs":[{"id":1}]}`)
		default:
			fmt.Fprint(w, `{"workflow_runs":[]}`)
		}
	}))
	defer srv.Close()
	r := newRig(t, "pr-hold")
	r.a.gh.api = srv.URL
	l, err := r.a.forge.hostedLoad(t.Context(), []string{"o/gone", "o/r"}, now) // o/gone cannot be read
	if err != nil {
		t.Fatal(err)
	}
	n, err := r.a.forge.hostedJobs(t.Context(), "o/r")
	if err != nil {
		t.Fatal(err)
	}
	if len(l) != 1 || n != 3 || fmt.Sprint(l[0].Waits) != "[{30 true} {20 false}]" {
		t.Fatalf("%+v and %d jobs, want 3 jobs and waits 30 and 20", l, n)
	}
}

func TestMedianWaitCountsWaitingJobsAsAtLeast(t *testing.T) {
	d := func(m float64) ciWait { return ciWait{m, false} }
	s := func(m float64) ciWait { return ciWait{m, true} }
	for _, c := range []struct {
		name string
		w    []ciWait
		want float64
	}{
		{"none", nil, 0},
		{"all started", []ciWait{d(1), d(9), d(5)}, 5},
		{"a burst just joined a slow queue", []ciWait{s(1), s(1), s(1), s(1), s(1), s(1), d(25), d(27), d(29)}, 27},
		{"nothing has started", []ciWait{s(40), s(3), s(35)}, 40},
		{"short queue", []ciWait{d(0), d(0), d(1), s(1)}, 0},
	} {
		if got := medianWait(c.w); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
