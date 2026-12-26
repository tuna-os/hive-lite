package main

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/hive/crux/api"
)

func TestUsageLimitWaitsWithoutUsingTries(t *testing.T) {
	r := newRig(t, "auto-merge", "WORKER_FAIL=API Error: 429 rate limit")
	r.fk.issues[4] = &Issue{Number: 4, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	b := r.bead(t, 4)
	if b.Retries != 0 || b.Stage != StActionable || b.BackoffUntil < time.Now().Add(50*time.Second).Unix() {
		t.Fatalf("after a usage limit: %+v", b)
	}
	if _, ok := r.a.roles.Cooling()["fake"]; !ok {
		t.Fatal("quota error did not cool the agent")
	}
	for i := 0; i < 5; i++ {
		r.clearBackoff(t)
		r.tick(t)
	}
	if runs, _ := r.a.store.Runs(10); len(runs) != 1 {
		t.Fatalf("ran while cooling: %d", len(runs))
	}
	if b := r.bead(t, 4); b.Retries != 0 || b.Escalated {
		t.Fatalf("a usage limit used up tries: %+v", b)
	}
	if len(r.fk.writes) != 0 {
		t.Fatalf("failures should not touch the forge: %v", r.fk.writes)
	}
}

func TestWorkerRunLimitPutsAgentLastForThatItem(t *testing.T) {
	for _, tc := range []struct {
		name, lastError string
		limit           func(r *rig, fake *Agent)
	}{
		{"timeout", api.StepTimeout, func(r *rig, _ *Agent) { r.a.cfg.Governor.RunTimeoutSec = 1 }},
		{"watchdog", "watchdog: no model traffic", func(r *rig, fake *Agent) {
			r.a.cfg.Governor.IdleTimeoutSec = 1
			r.a.roles.sb.idlePoll = 10 * time.Millisecond
			r.a.cfg.Providers = map[string]*Provider{"p": {Name: "p"}}
			fake.Provider = "p"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			ro := r.a.roles
			fake := r.a.cfg.Agents["fake"]
			other := *fake
			other.Name, other.Env, other.MaxParallel = "other", maps.Clone(fake.Env), 1
			r.a.cfg.Agents["other"] = &other
			r.a.cfg.Roles.Worker = []string{"fake", "other"}
			fake.Env["WORKER_TIMEOUT_MARKER"], fake.Env["WORKER_TIMEOUT_SECONDS"] = filepath.Join(t.TempDir(), "once"), "3"
			tc.limit(r, fake)
			r.fk.issues[4] = &Issue{Number: 4, Title: "x", Body: "make a change", Labels: []Label{{"hive/actionable"}}}

			round := func(busy bool) {
				t.Helper()
				if busy {
					release, ok := ro.tryAcquireAgentSlot(&other)
					if !ok {
						t.Fatal("other has no free slot")
					}
					defer release()
				}
				ro.coolMu.Lock()
				ro.used = map[string]time.Time{"fake": time.Now().Add(-time.Hour), "other": time.Now().Add(-5 * time.Minute)}
				ro.coolMu.Unlock()
				r.clearBackoff(t)
				r.tick(t)
				r.fk.syncHeads(t, r.remote, "failure")
			}
			round(true)
			if b := r.bead(t, 4); !strings.Contains(b.LastError, tc.lastError) {
				t.Fatalf("first round: %q, want %q", b.LastError, tc.lastError)
			}
			round(false)
			round(false)
			round(true)

			runs, err := r.a.store.ItemRuns(beadID("o/r", 4))
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, run := range runs {
				got = append(got, run.Agent)
			}
			if want := []string{"fake", "other", "other", "fake"}; !slices.Equal(got, want) {
				t.Fatalf("agents = %q, want %q", got, want)
			}
			ro.used = map[string]time.Time{"fake": time.Now().Add(-time.Hour), "other": time.Now()}
			if got, err := ro.workerOrder(r.bead(t, 4)); err != nil || !slices.Equal(got, []string{"fake", "other"}) {
				t.Fatalf("order after fake succeeded = %q, %v", got, err)
			}
		})
	}
}

func TestWorkerRunLimitTriesFallbackForThatItem(t *testing.T) {
	for _, tc := range []struct {
		name, lastError string
		limit           func(r *rig, fake *Agent)
	}{
		{"timeout", api.StepTimeout, func(r *rig, _ *Agent) { r.a.cfg.Governor.RunTimeoutSec = 1 }},
		{"watchdog", "watchdog: no model traffic", func(r *rig, fake *Agent) {
			r.a.cfg.Governor.IdleTimeoutSec = 1
			r.a.roles.sb.idlePoll = 10 * time.Millisecond
			r.a.cfg.Providers = map[string]*Provider{"p": {Name: "p"}}
			fake.Provider = "p"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			ro := r.a.roles
			fake := r.a.cfg.Agents["fake"]
			spare := *fake
			spare.Name, spare.Env, spare.Fallback, spare.MaxParallel = "spare", maps.Clone(fake.Env), true, 1
			r.a.cfg.Agents["spare"] = &spare
			r.a.cfg.Roles.Worker = []string{"fake", "spare"}
			fake.Env["WORKER_TIMEOUT_MARKER"], fake.Env["WORKER_TIMEOUT_SECONDS"] = filepath.Join(t.TempDir(), "once"), "3"
			tc.limit(r, fake)
			r.fk.issues[4] = &Issue{Number: 4, Title: "x", Body: "make a change", Labels: []Label{{"hive/actionable"}}}

			agents := func() (got []string) {
				t.Helper()
				runs, err := r.a.store.ItemRuns(beadID("o/r", 4))
				if err != nil {
					t.Fatal(err)
				}
				for _, run := range runs {
					got = append(got, run.Agent)
				}
				return got
			}
			wantOrder := func(when string, b *Bead, want ...string) {
				t.Helper()
				if got, err := ro.workerOrder(b); err != nil || !slices.Equal(got, want) {
					t.Fatalf("order %s = %q, %v; want %q", when, got, err, want)
				}
			}
			round := func() {
				t.Helper()
				r.clearBackoff(t)
				r.tick(t)
				r.fk.syncHeads(t, r.remote, "failure")
			}

			round()
			if b := r.bead(t, 4); !strings.Contains(b.LastError, tc.lastError) {
				t.Fatalf("first round: %q, want %q", b.LastError, tc.lastError)
			}
			if got := agents(); !slices.Equal(got, []string{"fake"}) {
				t.Fatalf("agents in the first round = %q, want only fake", got)
			}
			b := r.bead(t, 4)
			wantOrder("after the limit", b, "spare", "fake")
			wantOrder("for another item", &Bead{ID: beadID("o/r", 5)}, "fake")

			ro.cool = map[string]time.Time{"spare": time.Now().Add(time.Hour)}
			wantOrder("with the fallback cooling", b, "fake")
			ro.cool = map[string]time.Time{}

			spare.HomeFiles = []string{filepath.Join(t.TempDir(), "missing") + ":login"}
			wantOrder("with the fallback not set up", b, "fake")
			spare.HomeFiles = nil

			release, ok := ro.tryAcquireAgentSlot(&spare)
			if !ok {
				t.Fatal("spare has no free slot")
			}
			wantOrder("with the fallback full", b, "fake")
			release()

			r.a.cfg.Roles.InOrder = []string{"worker"}
			wantOrder("in listed order", b, "fake")
			r.a.cfg.Roles.InOrder = nil

			round()
			if got := agents(); !slices.Equal(got, []string{"fake", "spare"}) {
				t.Fatalf("agents = %q, want fake then spare", got)
			}

			release, ok = ro.tryAcquireAgentSlot(&spare)
			if !ok {
				t.Fatal("spare has no free slot")
			}
			round()
			release()
			if got := agents(); !slices.Equal(got, []string{"fake", "spare", "fake"}) {
				t.Fatalf("agents = %q, want fake again while spare is full", got)
			}
			wantOrder("after fake succeeded", r.bead(t, 4), "fake")
		})
	}
}

func TestAgentUsedStampedWhenRunEnds(t *testing.T) {
	r := newRig(t, "auto-merge", "WORKER_SLEEP=1", "WORKER_FAIL=boom")
	r.fk.issues[4] = &Issue{Number: 4, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	runs, err := r.a.store.Runs(10)
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs = %+v, %v; want one", runs, err)
	}
	r.a.roles.coolMu.Lock()
	used := r.a.roles.used["fake"]
	r.a.roles.coolMu.Unlock()
	if used.Unix() < runs[0].Started+1 {
		t.Fatalf("last used at %d, but the 1s run started at %d", used.Unix(), runs[0].Started)
	}
}

func TestQuotaGuardStopsCalling(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
		http.Error(w, `{"message":"API rate limit exceeded"}`, 403)
	}))
	defer srv.Close()
	t.Setenv("T", "x")
	cfg := &Config{}
	cfg.Forge.BaseURL, cfg.Forge.TokenEnv = srv.URL, "T"
	gh, _ := newGH(cfg)
	_ = gh.Do(context.Background(), "GET", "/x", nil, nil)
	for i := 0; i < 5; i++ {
		if err := gh.Do(context.Background(), "GET", "/x", nil, nil); err != errQuota {
			t.Fatalf("want errQuota, got %v", err)
		}
	}
	if s := gh.APIStats(); hits != 1 || s.Limited != 1 || s.Skipped != 5 {
		t.Fatalf("hits=%d stats=%+v", hits, s)
	}
}

func TestDeciderOutageDoesNotSpendRulings(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Body: "y", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.clearBackoff(t)
	r.a.gh.mu.Lock()
	r.a.gh.pausedUntil = time.Now().Add(time.Hour)
	r.a.gh.mu.Unlock()
	b := r.bead(t, 7)
	b.Stage, b.DecideWhy = StNeedsHuman, "stuck"
	r.a.store.Save(b)
	c := candidate{bead: b, issue: r.fk.issues[7], role: "decider"}
	r.a.gov.dispatch(context.Background(), c)
	for len(r.a.gov.Jobs()) > 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if b := r.bead(t, 7); b.Decisions != 0 || b.DecideWhy == "" {
		t.Fatalf("outage spent a ruling: %+v", b)
	}
}

func TestOutageKinds(t *testing.T) {
	for _, c := range []struct {
		res  StepResult
		want bool
	}{
		{StepResult{Status: api.StepCancelled, Err: errors.New("cancelled")}, true},
		{StepResult{Status: api.StepBackendError, Err: errors.New("x")}, true},
		{StepResult{Idle: true, Status: api.StepSucceeded, Err: errors.New("watchdog")}, true},
		{StepResult{Err: errors.New("never started")}, true},
		{StepResult{Status: api.StepTimeout, Err: errors.New("timeout")}, false},
		{StepResult{Status: api.StepSchemaMismatch, Err: errors.New("bad json")}, false},
	} {
		if got := outage(c.res); got != c.want {
			t.Errorf("outage(%+v) = %v", c.res, got)
		}
	}
}

func TestDeciderWaitsOutUsageLimit(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", "WORKER_FAIL=boom"))
	until := time.Now().Add(2 * time.Hour)
	r.a.roles.coolMu.Lock()
	r.a.roles.cool["judge"] = until
	r.a.roles.coolMu.Unlock()
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Body: "y", Labels: []Label{{"hive/actionable"}}}
	for i := 0; i < 5; i++ {
		r.tick(t)
		if b := r.bead(t, 7); b.DecideWhy == "" {
			r.clearBackoff(t)
		}
	}
	b := r.bead(t, 7)
	if b.DecideWhy == "" || b.Escalated || b.Decisions != 0 || b.BackoffUntil < until.Unix()-1 {
		t.Fatalf("a usage limit cost a ruling or did not wait for it: %+v", b)
	}
}

func TestShutdownCostsNoTry(t *testing.T) {
	r := newRig(t, "auto-merge", "WORKER_SLEEP=5")
	r.fk.issues[4] = &Issue{Number: 4, Title: "x", Labels: []Label{{"hive/actionable"}}}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(700 * time.Millisecond); cancel() }()
	r.a.gov.Tick(ctx)
	deadline := time.Now().Add(10 * time.Second)
	for r.a.gov.running(r.bead(t, 4).ID) && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	b := r.bead(t, 4)
	if b.Retries != 0 || b.Stage != StActionable || !strings.Contains(b.LastError, "restart") {
		t.Fatalf("after a shutdown: %+v", b)
	}
}

func TestAgentOrderSpreadsAndFallsBack(t *testing.T) {
	r := newRig(t, "auto-merge")
	tok := filepath.Join(t.TempDir(), "tok")
	os.WriteFile(tok, []byte("x"), 0o600)
	r.a.cfg.Providers = map[string]*Provider{"b": {Name: "b", KeyEnv: "LITE_TEST_UNSET_KEY"}}
	r.a.cfg.Agents = map[string]*Agent{
		"a": {Name: "a"}, "b": {Name: "b", Provider: "b"},
		"c":    {Name: "c", HomeFiles: []string{tok + ":.c/tok"}},
		"d":    {Name: "d", HomeFiles: []string{"/nonexistent/tok:.d/tok"}},
		"free": {Name: "free", Fallback: true},
	}
	ro := r.a.roles
	names := []string{"a", "b", "c", "d", "free"}
	ro.used = map[string]time.Time{"a": time.Now(), "c": time.Now().Add(-time.Hour)}
	if got := strings.Join(ro.order("worker", names), ","); got != "c,a" {
		t.Errorf("order %q, want c,a (b has no key, d no login, free is a fallback)", got)
	}
	ro.cool["a"], ro.cool["c"] = time.Now().Add(time.Hour), time.Now().Add(time.Hour)
	if got := strings.Join(ro.order("worker", names), ","); got != "free" {
		t.Errorf("all main agents cooling: order %q, want free", got)
	}
	t.Setenv("LITE_TEST_UNSET_KEY", "k")
	if got := strings.Join(ro.order("worker", names), ","); got != "b" {
		t.Errorf("b set up: order %q, want b", got)
	}
	states := map[string]string{}
	r.a.cfg.Roles.Worker = names
	for _, s := range ro.Agents() {
		states[s.Name] = s.State
	}
	if states["a"] != "cooling" || !strings.Contains(states["d"], "is missing") || states["b"] != "ready" {
		t.Errorf("agent states %v", states)
	}
}

func TestLimitReset(t *testing.T) {
	now := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	for in, want := range map[string]time.Duration{
		"Individual quota reached. Resets in 26h23m47s.": 26*time.Hour + 23*time.Minute + 47*time.Second,
		"limit hit, resets in 2d 3h":                     51 * time.Hour,
		"Claude AI usage limit reached|1797560000":       time.Unix(1797560000, 0).Sub(now),
		"resets in 30s":  time.Minute,
		"Resets in 400h": 8 * 24 * time.Hour,
		"API error 429: Subscription quota exhausted. Your usage window resets at 2026-12-21T00:00:00Z.":                                                   72 * time.Hour,
		"You’ve hit your usage limit. Upgrade to Plus to continue using Codex (https://chatgpt.com/explore/plus), or try again at Jan 14th, 2027 6:44 PM.": 8 * 24 * time.Hour,
		"You've hit your monthly spend limit · raise it at clau.de/usage-credits · your weekly limit resets 3pm (UTC)":                                     15 * time.Hour,
		`Kiro API error: {"__type":"ServiceQuotaExceededException","message":"You have reached the limit.","reason":"MONTHLY_REQUEST_COUNT"}`:              8 * 24 * time.Hour,
	} {
		if got := limitReset(in, now).Sub(now); got != want {
			t.Errorf("%q: %v, want %v", in, got, want)
		}
	}
	if !limitReset("rate limited", now).IsZero() {
		t.Error("no reset in the message must give zero")
	}
	soon := time.Date(2026, 12, 18, 3, 0, 0, 0, time.Local)
	if got := limitReset("or try again at Dec 18th, 2026 3:30 PM.", soon); !got.Equal(time.Date(2026, 12, 18, 15, 30, 0, 0, time.Local)) {
		t.Errorf("codex try again at: %v", got)
	}
	if got := limitReset("your weekly limit resets 3pm (UTC)", time.Date(2026, 12, 21, 20, 55, 0, 0, time.UTC)); !got.Equal(time.Date(2026, 12, 22, 15, 0, 0, 0, time.UTC)) {
		t.Errorf("a clock time already past today: %v, want tomorrow 15:00", got)
	}
	late := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	if got := limitReset("reason: MONTHLY_REQUEST_COUNT", late); !got.Equal(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("a monthly limit late in the month: %v, want the 1st", got)
	}
}

func TestBrokenAgentRestsSoFallbackRuns(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.a.roles.cool = map[string]time.Time{}
	for i := 0; i < brokenAfter; i++ {
		if r.a.roles.cooling("fake") {
			t.Fatalf("resting after %d failures", i)
		}
		r.a.roles.noteBroken("fake", true)
	}
	if !r.a.roles.cooling("fake") {
		t.Fatal("still ready after repeated backend failures")
	}
	r.a.roles.noteBroken("other", true)
	r.a.roles.noteBroken("other", false)
	r.a.roles.noteBroken("other", true)
	r.a.roles.noteBroken("other", true)
	if r.a.roles.cooling("other") {
		t.Fatal("a success did not clear the failure count")
	}
}

func TestCoolingSurvivesRestart(t *testing.T) {
	r := newRig(t, "auto-merge", "WORKER_FAIL=usage limit reached. Resets in 16h26m44s.")
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	if !r.a.roles.cooling("fake") {
		t.Fatal("the limit did not cool the agent")
	}
	again := &Roles{cfg: r.a.cfg, store: r.a.store, cool: r.a.store.Cooling()}
	if !again.cooling("fake") {
		t.Fatal("a restart forgot the usage limit")
	}
}

func TestStallSweepWaitsForCoolingBackoff(t *testing.T) {
	tests := []struct {
		name      string
		stage     string
		lastErr   string
		role      string
		direction bool
	}{
		{
			name:      "fixing",
			stage:     StFixing,
			lastErr:   errLimit.Error() + ": every worker agent is cooling down",
			role:      "worker",
			direction: true,
		},
		{
			name:    "pr-open quorum",
			stage:   StPROpen,
			lastErr: errLimit.Error() + ": review quorum: 1 of 2 approvals on abc1234 (have: claude); waiting for a free reviewer",
			role:    "reviewer",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := withDecider(newRig(t, "auto-merge"))
			issue := &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
			r.fk.issues[7] = issue
			r.tick(t)
			r.fk.syncHeads(t, r.remote, "success")
			pr := r.fk.onlyPR()
			if pr == nil {
				t.Fatal("no PR")
			}

			b := r.bead(t, 7)
			b.Stage, b.LastError, b.BackoffUntil = tt.stage, tt.lastErr, time.Now().Add(time.Hour).Unix()
			b.Decisions = r.a.cfg.Governor.MaxDecisions
			b.DirectionPending = tt.direction
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
			if _, err := r.a.store.db.Exec(`UPDATE beads SET stage_since = ? WHERE id = ?`, time.Now().Add(-7*time.Hour).Unix(), b.ID); err != nil {
				t.Fatal(err)
			}

			c, ok := r.a.gov.step(context.Background(), b, issue, &pr.PRState, "")
			if ok || b.Stage != tt.stage || b.Escalated || b.Decisions != r.a.cfg.Governor.MaxDecisions {
				t.Fatalf("cooling wait was swept: candidate=%+v ok=%v bead=%+v", c, ok, b)
			}

			b.BackoffUntil = 0
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
			c, ok = r.a.gov.step(context.Background(), b, issue, &pr.PRState, "")
			if !ok || c.role != tt.role || b.Stage != tt.stage || b.Escalated || b.Decisions != r.a.cfg.Governor.MaxDecisions {
				t.Fatalf("did not resume normally after cooldown: candidate=%+v ok=%v bead=%+v", c, ok, b)
			}
		})
	}

	t.Run("no backoff", func(t *testing.T) {
		r := withDecider(newRig(t, "auto-merge"))
		issue := &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
		r.fk.issues[7] = issue
		r.tick(t)
		r.fk.syncHeads(t, r.remote, "success")
		pr := r.fk.onlyPR()
		if pr == nil {
			t.Fatal("no PR")
		}
		b := r.bead(t, 7)
		b.Stage, b.LastError, b.BackoffUntil = StPROpen, "stuck", 0
		b.Decisions = r.a.cfg.Governor.MaxDecisions
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
		if _, err := r.a.store.db.Exec(`UPDATE beads SET stage_since = ? WHERE id = ?`, time.Now().Add(-7*time.Hour).Unix(), b.ID); err != nil {
			t.Fatal(err)
		}

		c, ok := r.a.gov.step(context.Background(), b, issue, &pr.PRState, "")
		if ok || b.Stage != StNeedsHuman || !b.Escalated || b.Decisions != r.a.cfg.Governor.MaxDecisions || !strings.Contains(b.LastError, "stalled in "+StPROpen) {
			t.Fatalf("genuinely stalled PR was not swept: candidate=%+v ok=%v bead=%+v", c, ok, b)
		}
	})
}

func TestCheckoutOutageCostsNoTry(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.a.cfg.Forge.GitURL = filepath.Join(t.TempDir(), "unreachable")
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Body: "y", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	if b := r.bead(t, 7); b.Retries != 0 || !strings.Contains(b.LastError, "mirror") {
		t.Fatalf("an outage cost a try: %+v", b)
	}
}

func TestDecidersTakeAtMostHalfTheSlots(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	r.a.cfg.Governor.MaxParallel = 4
	g := r.a.gov
	g.mu.Lock()
	g.jobs["a"] = &Job{Bead: "a", Role: "decider"}
	g.jobs["b"] = &Job{Bead: "b", Role: "decider"}
	g.mu.Unlock()
	b := &Bead{ID: "o/r#9", Repo: "o/r", Issue: 9}
	if g.dispatch(context.Background(), candidate{bead: b, issue: &Issue{Number: 9}, role: "decider"}) {
		t.Fatal("a third decider took a slot from delivery")
	}
}

func TestPushOutageIsForgeDown(t *testing.T) {
	for _, out := range []string{
		"fatal: unable to access 'https://github.com/tuna-os/ci.git/': Connection timed out after 300041 milliseconds",
		"fatal: unable to access 'https://github.com/o/r.git/': Could not resolve host: github.com",
		"fatal: unable to access 'https://github.com/o/r.git/': Failed to connect to github.com port 443",
	} {
		if !errors.Is(pushErr(errors.New("exit status 128"), out), errForgeDown) {
			t.Errorf("not an outage: %s", out)
		}
	}
	if errors.Is(pushErr(errors.New("exit status 1"), "! [rejected] main -> main (non-fast-forward)"), errForgeDown) {
		t.Error("a rejected push is not an outage")
	}
}

func TestAgentOrderInOrderRole(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.a.cfg.Agents = map[string]*Agent{
		"claude-b": {Name: "claude-b"}, "gemini": {Name: "gemini"}, "muse": {Name: "muse"},
		"free": {Name: "free", Fallback: true},
	}
	r.a.cfg.Roles.InOrder = []string{"worker"}
	ro := r.a.roles
	names := []string{"claude-b", "gemini", "muse", "free"}
	ro.used = map[string]time.Time{"claude-b": time.Now(), "gemini": time.Now().Add(-time.Minute)}
	if got := strings.Join(ro.order("worker", names), ","); got != "claude-b,gemini,muse" {
		t.Errorf("in order: %q, want claude-b,gemini,muse", got)
	}
	if got := strings.Join(ro.order("reviewer", names), ","); got != "muse,gemini,claude-b" {
		t.Errorf("reviewer is not in_order, spreads LRU: %q", got)
	}
	ro.cool["claude-b"] = time.Now().Add(time.Hour)
	if got := strings.Join(ro.order("worker", names), ","); got != "gemini,muse" {
		t.Errorf("claude-b cooling: %q, want gemini,muse", got)
	}
}

func TestAgentMaxParallelConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hive.toml")
	config := `[forge]
repos = ["o/r"]
token_env = "TOKEN"

[roles]
worker = ["pilot"]

[agents.pilot]
backend = "process"
cmd = ["jcode-run", "--provider", "claude"]
max_parallel = 2

[sandbox]
engine = "local"
`
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := loadConfig(path)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if c.Agents["pilot"] == nil {
		t.Fatal("configured pilot agent was not loaded")
	}
	if got := c.Agents["pilot"].MaxParallel; got != 2 {
		t.Fatalf("agent max_parallel = %d, want 2", got)
	}

	config = strings.Replace(config, "max_parallel = 2", "max_parallel = -1", 1)
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig(path); err == nil || !strings.Contains(err.Error(), "max_parallel") {
		t.Fatalf("negative agents.pilot.max_parallel error = %v, want validation error", err)
	}
}

func TestAgentMaxParallelLimitsConcurrentRuns(t *testing.T) {
	r := &Roles{}
	a := &Agent{Name: "pilot", MaxParallel: 1}
	releaseFirst, err := r.acquireAgentSlot(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}

	acquired := make(chan struct{})
	go func() {
		release, err := r.acquireAgentSlot(context.Background(), a)
		if err == nil {
			defer release()
			close(acquired)
		}
	}()
	select {
	case <-acquired:
		t.Fatal("second run acquired the slot while the first run held it")
	case <-time.After(25 * time.Millisecond):
	}
	releaseFirst()
	select {
	case <-acquired:
	case <-time.After(time.Second):
		t.Fatal("second run did not acquire the slot after release")
	}
}

func TestAgentMaxParallelZeroIsUnlimited(t *testing.T) {
	r := &Roles{}
	a := &Agent{Name: "pilot"}
	releaseFirst, err := r.acquireAgentSlot(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseFirst()
	releaseSecond, err := r.acquireAgentSlot(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	releaseSecond()
}

func TestAgentMaxParallelTryAcquireSkipsBusyAgent(t *testing.T) {
	r := &Roles{}
	busy := &Agent{Name: "busy", MaxParallel: 1}
	releaseBusy, ok := r.tryAcquireAgentSlot(busy)
	if !ok {
		t.Fatal("first run did not acquire the slot")
	}
	defer releaseBusy()

	if _, ok := r.tryAcquireAgentSlot(busy); ok {
		t.Fatal("second run acquired a full agent slot")
	}
	releaseFree, ok := r.tryAcquireAgentSlot(&Agent{Name: "free", MaxParallel: 1})
	if !ok {
		t.Fatal("busy agent prevented acquiring another agent's slot")
	}
	releaseFree()
}

func TestAgentOrderPutsFullAgentsLast(t *testing.T) {
	r := newRig(t, "auto-merge")
	seat := &Agent{Name: "seat", MaxParallel: 1}
	r.a.cfg.Agents = map[string]*Agent{"seat": seat, "luna": {Name: "luna"}, "sonnet": {Name: "sonnet"}}
	r.a.cfg.Roles.InOrder = []string{"reviewer"}
	ro := r.a.roles
	ro.used = map[string]time.Time{"luna": time.Now(), "sonnet": time.Now().Add(-time.Minute)}
	names := []string{"seat", "luna", "sonnet"}
	if got := strings.Join(ro.order("reviewer", names), ","); got != "seat,luna,sonnet" {
		t.Errorf("free seat: %q, want the listed order", got)
	}
	release, ok := ro.tryAcquireAgentSlot(seat)
	if !ok {
		t.Fatal("the seat is not free")
	}
	if got := strings.Join(ro.order("reviewer", names), ","); got != "luna,sonnet,seat" {
		t.Errorf("full seat, in order: %q, want luna,sonnet,seat", got)
	}
	if got := strings.Join(ro.order("decider", names), ","); got != "sonnet,luna,seat" {
		t.Errorf("full seat, least recently used first: %q, want sonnet,luna,seat", got)
	}
	if got := strings.Join(ro.order("reviewer", names[:1]), ","); got != "seat" {
		t.Errorf("only the full seat: %q, want it kept, to wait for", got)
	}
	release()
	if got := strings.Join(ro.order("reviewer", names), ","); got != "seat,luna,sonnet" {
		t.Errorf("released seat: %q, want the listed order", got)
	}
}

func TestAuthorReviewsLast(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	b := r.bead(t, 7)
	r.fk.syncHeads(t, r.remote, "success")
	fake := r.a.cfg.Agents["fake"]
	broken := func(n string) *Agent {
		a := *fake
		a.Name, a.Cmd = n, []string{"false"}
		return &a
	}
	r.a.cfg.Agents["r1"], r.a.cfg.Agents["r2"] = broken("r1"), broken("r2")
	r.a.cfg.Roles.Reviewer = []string{b.AuthorAgent, "r1", "r2"}
	r.a.cfg.Roles.InOrder = []string{"reviewer"}
	r.tick(t)
	rows, err := r.a.store.db.Query("SELECT agent_cli FROM runs WHERE role = 'reviewer' ORDER BY started_at, rowid")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		got = append(got, n)
	}
	if want := "r1,r2," + b.AuthorAgent; strings.Join(got, ",") != want {
		t.Errorf("reviewers tried: %v, want %s", got, want)
	}
}

func TestProbeClearsLongCooldown(t *testing.T) {
	for _, tc := range []struct {
		name, cmd string
		ready     bool
	}{
		{"works", `cat >/dev/null; echo '{"reply":"OK"}'`, true},
		{"limited", `cat >/dev/null; echo "usage limit reached. Resets in 16h"; exit 1`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			r.a.cfg.Agents["fake"].Cmd = []string{"sh", "-c", tc.cmd}
			until := time.Now().Add(140 * time.Hour)
			r.a.roles.cool["fake"] = until
			r.a.store.SetCooling("fake", until)
			r.a.roles.probeCooled(context.Background())
			if got := !r.a.roles.cooling("fake"); got != tc.ready {
				t.Fatalf("ready after probe = %v, want %v", got, tc.ready)
			}
			if got := len(r.a.store.Cooling()) == 0; got != tc.ready {
				t.Fatalf("store cleared = %v, want %v", got, tc.ready)
			}
			r.a.roles.cool["fake"] = until
			r.a.store.SetCooling("fake", until)
			r.a.cfg.Agents["fake"].Cmd = []string{"sh", "-c", `cat >/dev/null; echo '{"reply":"OK"}'`}
			r.a.roles.probeCooled(context.Background())
			if !r.a.roles.cooling("fake") {
				t.Fatal("probed twice within an hour")
			}
		})
	}
}

func TestProbeSkipsShortCooldown(t *testing.T) {
	r := newRig(t, "auto-merge")
	until := time.Now().Add(30 * time.Minute)
	r.a.roles.cool["fake"] = until
	r.a.roles.probeCooled(context.Background())
	if !r.a.roles.cooling("fake") {
		t.Fatal("a short cooldown was probed")
	}
}
