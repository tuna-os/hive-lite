package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestCancelledLegRerunsOncePerHead(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	r.fk.runs = []WorkflowRun{{ID: 42, Status: "completed", Conclusion: "failure", Event: "pull_request", RunAttempt: 1}}
	r.fk.jobs = map[int64][]map[string]any{42: {
		{"id": 1, "name": "test", "conclusion": "failure"},
		{"id": 2, "name": "test (niri)", "conclusion": "cancelled"},
		{"id": 3, "name": "test (gnome)", "conclusion": "success"},
	}}
	r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "cancelled-leg")
	r.tick(t)
	if n := strings.Count(strings.Join(r.fk.writes, "\n"), "POST /actions/runs/42/rerun-failed-jobs"); n != 1 {
		t.Fatalf("%d re-runs, want 1: %v", n, r.fk.writes)
	}
	if b := r.bead(t, 8); b.Retries != 0 {
		t.Fatalf("a fix round ran for a cancelled leg: %+v", b)
	}
	r.tick(t)
	if n := strings.Count(strings.Join(r.fk.writes, "\n"), "rerun-failed-jobs"); n != 1 {
		t.Fatalf("%d re-runs, want 1", n)
	}
	if b := r.bead(t, 8); b.Stage == StFixing || b.Retries != 0 || b.Decisions != 1 {
		t.Fatalf("second cancellation was not ruled on by the decider: %+v", b)
	}
}

func TestFailFastAndPaginatedJobsGetFixRound(t *testing.T) {
	t.Run("fail-fast", func(t *testing.T) {
		r := newRig(t, "auto-merge")
		r.fk.runs = []WorkflowRun{{ID: 42, Status: "completed", Conclusion: "failure", Event: "pull_request", RunAttempt: 1}}
		r.fk.jobs = map[int64][]map[string]any{42: {
			{"id": 1, "name": "test (gnome)", "conclusion": "failure"},
			{"id": 2, "name": "test (niri)", "conclusion": "cancelled"},
		}}
		r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
		r.tick(t)
		r.fk.syncHeads(t, r.remote, "cancelled-leg")
		r.tick(t)
		if strings.Contains(strings.Join(r.fk.writes, "\n"), "rerun-failed-jobs") {
			t.Fatal("re-ran a fail-fast failure")
		}
		if b := r.bead(t, 8); b.Retries != 1 {
			t.Fatalf("no fix round: %+v", b)
		}
	})

	t.Run("page-2-failure", func(t *testing.T) {
		r := newRig(t, "auto-merge")
		r.fk.runs = []WorkflowRun{{ID: 42, Status: "completed", Conclusion: "failure", Event: "pull_request", RunAttempt: 1}}
		jobs := []map[string]any{
			{"id": 1, "name": "test", "conclusion": "failure"},
			{"id": 2, "name": "test (niri)", "conclusion": "cancelled"},
		}
		for i := 3; i <= 100; i++ {
			jobs = append(jobs, map[string]any{"id": i, "name": fmt.Sprintf("test (leg-%d)", i), "conclusion": "success"})
		}
		jobs = append(jobs, map[string]any{"id": 101, "name": "test (leg-101)", "conclusion": "failure"})
		r.fk.jobs = map[int64][]map[string]any{42: jobs}
		r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
		r.tick(t)
		r.fk.syncHeads(t, r.remote, "cancelled-leg")
		r.tick(t)
		if strings.Contains(strings.Join(r.fk.writes, "\n"), "rerun-failed-jobs") {
			t.Fatal("re-ran a run whose real failure is on page 2")
		}
		if b := r.bead(t, 8); b.Retries != 1 {
			t.Fatalf("no fix round: %+v", b)
		}
	})
}

func TestRunRulingDispatchesAndRulesOnTheResult(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	run := `{"decision":"RUN","run":{"workflow":"check.yml","ref":"main","inputs":{"publish":"false"},"dispatch":true},"rationale":"Measure it.","evidence":[{"kind":"file","ref":".github/workflows/check.yml","claim":"the workflow"}]}`
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "PROMPT_LOG="+log, "DECISION_JSON="+run))
	dir := filepath.Join(t.TempDir(), "wf")
	sh(t, filepath.Dir(dir), "git", "clone", "-q", r.remote, dir)
	os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755)
	os.WriteFile(filepath.Join(dir, ".github", "workflows", "check.yml"), []byte("on:\n  workflow_dispatch:\n    inputs:\n      publish:\n        default: 'true'\njobs: {}\n"), 0o644)
	sh(t, dir, "git", "add", ".")
	sh(t, dir, "git", "-c", "user.name=h", "-c", "user.email=h@h", "commit", "-qm", "wf")
	sh(t, dir, "git", "push", "-q", "origin", "main")
	r.fk.issues[7] = &Issue{Number: 7, Title: "Measure it", Body: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.clearBackoff(t)
	r.tick(t)
	b := r.bead(t, 7)
	if b.Plumb == "" || len(r.fk.runs) != 1 || !strings.Contains(strings.Join(r.fk.writes, "\n"), "POST /actions/workflows/check.yml/dispatches") {
		t.Fatalf("no dispatch: %+v writes %v", b, r.fk.writes)
	}
	r.clearBackoff(t)
	r.tick(t)
	if b := r.bead(t, 7); b.Plumb == "" || b.RunsUsed != 1 || b.Decisions != 0 {
		t.Fatalf("left the run early: %+v", b)
	}
	r.fk.mu.Lock()
	r.fk.runs[0].Status, r.fk.runs[0].Conclusion = "completed", "failure"
	r.fk.mu.Unlock()
	r.clearBackoff(t)
	r.tick(t)
	p, _ := os.ReadFile(log)
	parts := strings.Split(string(p), "=====")
	var last string
	for _, x := range parts {
		if strings.Contains(x, "You decide on behalf of the maintainer") {
			last = x
		}
	}
	if !strings.Contains(last, "finished: failure") || !strings.Contains(last, "assertion failed") || !strings.Contains(last, "report") {
		t.Fatalf("the decider did not get the run's result:\n%s", last)
	}
	if c := r.fk.comments[7]; len(c) != 1 || !strings.Contains(c[0].Body, statusMarker) || r.fk.edits < 2 {
		t.Fatalf("want one status comment, edited: %d edits\n%s", r.fk.edits, comments(r, 7))
	}
}

func TestDispatchReusesARecentRun(t *testing.T) {
	ago := func(d time.Duration) string { return time.Now().Add(-d).UTC().Format(time.RFC3339) }
	spec := RunSpec{Workflow: "check.yml", Ref: "main", Dispatch: true}
	onPR := RunSpec{Workflow: "check.yml", Ref: "work-7", Dispatch: true}
	inputs := RunSpec{Workflow: "check.yml", Ref: "main", Dispatch: true, Inputs: map[string]string{"publish": "false"}}
	run := func(status, conclusion, event, sha string, age time.Duration) WorkflowRun {
		return WorkflowRun{ID: 77, Status: status, Conclusion: conclusion, Event: event, HeadSHA: sha, CreatedAt: ago(age)}
	}
	for name, tc := range map[string]struct {
		spec     RunSpec
		run      WorkflowRun
		lastSpec string
		reuse    bool
	}{
		"in progress":             {spec, run("in_progress", "", "workflow_dispatch", "old", time.Hour), "", true},
		"failed":                  {spec, run("completed", "failure", "workflow_dispatch", "main", time.Hour), "", true},
		"cancelled":               {spec, run("completed", "cancelled", "workflow_dispatch", "main", time.Hour), "", false},
		"too old":                 {spec, run("completed", "success", "workflow_dispatch", "main", 4*time.Hour), "", false},
		"a push run":              {spec, run("completed", "success", "push", "main", time.Hour), "", false},
		"with inputs":             {inputs, run("in_progress", "", "workflow_dispatch", "main", time.Hour), "", false},
		"asked again":             {spec, run("completed", "failure", "workflow_dispatch", "main", time.Hour), runSpecKey(spec), false},
		"PR head, same commit":    {onPR, run("in_progress", "", "workflow_dispatch", "work-7", time.Hour), "", true},
		"PR head, another commit": {onPR, run("in_progress", "", "workflow_dispatch", "old", time.Hour), "", false},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, "auto-merge", "WORKER_NOCHANGE=1")
			r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
			r.tick(t)
			b := r.bead(t, 7)
			b.RunsLastSpec = tc.lastSpec
			r.fk.runs = []WorkflowRun{tc.run}
			s := tc.spec
			if err := r.a.gov.startRun(context.Background(), b, &Decision{Decision: "RUN", Run: &s, RunID: "test"}); err != nil {
				t.Fatal(err)
			}
			started := strings.Contains(strings.Join(r.fk.writes, "\n"), "/dispatches")
			var p plumbing
			if err := json.Unmarshal([]byte(b.Plumb), &p); err != nil {
				t.Fatal(err)
			}
			if started == tc.reuse || (p.RunID == 77) != tc.reuse || (p.Reused != "") != tc.reuse {
				t.Fatalf("reuse %v, but started a run: %v, and wait for %+v", tc.reuse, started, p)
			}
			if tc.reuse && tc.run.HeadSHA == "old" && !strings.Contains(p.Reused, "commit old, while main was at main") {
				t.Fatalf("the decider is not told that the run is of another commit: %s", p.Reused)
			}
			if tc.reuse && tc.run.Status == "completed" {
				b.BackoffUntil = 0
				if _, ok := r.a.gov.followRun(context.Background(), b, r.fk.issues[7], nil); !ok || !strings.Contains(b.DecideWhy, "No new run was started") || b.RunsLastSpec != runSpecKey(spec) {
					t.Fatalf("the result did not go back to the decider: %+v", b)
				}
			}
		})
	}
}

// Neither item is saved after startRun, as while the rest of its ruling is
// still applied: the second must see the first one's wait anyway.
func TestItemsAskingAtOnceStartOneRun(t *testing.T) {
	for name, inputs := range map[string]map[string]string{"no inputs": nil, "inputs": {"sound_only": "true"}} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, "auto-merge", "WORKER_NOCHANGE=1")
			for _, n := range []int{7, 8} {
				r.fk.issues[n] = &Issue{Number: n, Title: "x", Labels: []Label{{"hive/actionable"}}}
			}
			r.tick(t)
			beads := []*Bead{r.bead(t, 7), r.bead(t, 8)}
			start := make(chan struct{})
			errs := make(chan error, len(beads))
			for _, b := range beads {
				go func() {
					<-start
					spec := RunSpec{Workflow: "check.yml", Ref: "main", Dispatch: true, Inputs: inputs}
					errs <- r.a.gov.startRun(context.Background(), b, &Decision{Decision: "RUN", Run: &spec, RunID: "test"})
				}()
			}
			close(start)
			for range beads {
				if err := <-errs; err != nil {
					t.Fatal(err)
				}
			}
			if n := strings.Count(strings.Join(r.fk.writes, "\n"), "/dispatches"); n != 1 {
				t.Fatalf("started %d runs, want 1", n)
			}
			shared := 0
			for _, b := range beads {
				var p plumbing
				if err := json.Unmarshal([]byte(b.Plumb), &p); err != nil || p.Workflow != "check.yml" {
					t.Fatalf("%s does not wait for the run: %q", b.ID, b.Plumb)
				}
				if p.Reused != "" {
					shared++
				}
			}
			if shared != 1 {
				t.Fatalf("%d items share the other's run, want 1", shared)
			}
		})
	}
}

func TestRunsAreSharedByTheirInputs(t *testing.T) {
	sound := map[string]string{"sound_only": "true"}
	now := time.Now().Unix()
	for name, tc := range map[string]struct {
		asked, waited map[string]string
		runID, since  int64
		share         bool
	}{
		"same inputs, run known":          {sound, sound, 77, now - 600, true},
		"same inputs, run not listed yet": {sound, sound, 0, now - 3, true},
		"no inputs, other run has some":   {nil, sound, 77, now - 600, false},
		"no inputs, other not listed yet": {nil, sound, 0, now - 3, false},
		"inputs, other run has none":      {sound, nil, 77, now - 600, false},
		"same inputs, too old":            {sound, sound, 77, now - 4*3600, false},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, "auto-merge", "WORKER_NOCHANGE=1")
			for _, n := range []int{7, 8} {
				r.fk.issues[n] = &Issue{Number: n, Title: "x", Labels: []Label{{"hive/actionable"}}}
			}
			r.tick(t)
			spec := RunSpec{Workflow: "check.yml", Ref: "main", Dispatch: true, Inputs: tc.waited}
			other := r.bead(t, 8)
			j, _ := json.Marshal(plumbing{RunSpec: spec, Since: tc.since, RunID: tc.runID})
			other.Plumb = string(j)
			if err := r.a.store.Save(other); err != nil {
				t.Fatal(err)
			}
			r.fk.runs = []WorkflowRun{{ID: 77, Status: "in_progress", Event: "workflow_dispatch", HeadSHA: "main", CreatedAt: time.Unix(tc.since, 0).UTC().Format(time.RFC3339)}}
			b := r.bead(t, 7)
			spec.Inputs = tc.asked
			if err := r.a.gov.startRun(context.Background(), b, &Decision{Decision: "RUN", Run: &spec, RunID: "test"}); err != nil {
				t.Fatal(err)
			}
			started := strings.Contains(strings.Join(r.fk.writes, "\n"), "/dispatches")
			var p plumbing
			if err := json.Unmarshal([]byte(b.Plumb), &p); err != nil {
				t.Fatal(err)
			}
			if started == tc.share || (p.Reused != "") != tc.share || tc.share && (p.RunID != tc.runID || p.Since != tc.since) {
				t.Fatalf("share %v, but started a run: %v, and wait for %+v", tc.share, started, p)
			}
		})
	}
}

// Three items share a run, its result answers none of them, and each asks for
// the same run again: that takes one new run, not three.
func TestItemsAskingAgainStartOneRun(t *testing.T) {
	r := newRig(t, "auto-merge", "WORKER_NOCHANGE=1")
	for _, n := range []int{7, 8, 9} {
		r.fk.issues[n] = &Issue{Number: n, Title: "x", Labels: []Label{{"hive/actionable"}}}
	}
	r.tick(t)
	spec := RunSpec{Workflow: "check.yml", Ref: "main", Dispatch: true}
	old := time.Now().Add(-time.Hour).Unix()
	r.fk.runs = []WorkflowRun{{ID: 77, Status: "completed", Conclusion: "failure", Event: "workflow_dispatch", HeadSHA: "main", CreatedAt: time.Unix(old, 0).UTC().Format(time.RFC3339)}}
	beads := []*Bead{r.bead(t, 7), r.bead(t, 8), r.bead(t, 9)}
	j, _ := json.Marshal(plumbing{RunSpec: spec, Since: old, RunID: 77})
	for _, b := range beads {
		b.Plumb, b.Stage = string(j), StNeedsHuman
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
	}
	ask := func(b *Bead) plumbing {
		s := spec
		if err := r.a.gov.startRun(context.Background(), b, &Decision{Decision: "RUN", Run: &s, RunID: "test"}); err != nil {
			t.Fatal(err)
		}
		var p plumbing
		if err := json.Unmarshal([]byte(b.Plumb), &p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	// The first one asks again while the others still wait for the old run.
	for i, b := range beads {
		b.BackoffUntil = 0
		if _, ok := r.a.gov.followRun(context.Background(), b, r.fk.issues[7+i], nil); !ok {
			t.Fatalf("%s got no result", b.ID)
		}
		if p := ask(b); p.RunID == 77 || p.Since <= old || (p.Reused != "") != (i > 0) {
			t.Fatalf("%s waits for %+v", b.ID, p)
		}
	}
	if n := strings.Count(strings.Join(r.fk.writes, "\n"), "/dispatches"); n != 1 {
		t.Fatalf("started %d runs, want 1", n)
	}
}

func TestRunDropsInputsThatRepeatTheDefault(t *testing.T) {
	dir := t.TempDir()
	wf := filepath.Join(dir, ".github", "workflows")
	os.MkdirAll(wf, 0o755)
	os.WriteFile(filepath.Join(wf, "ci.yml"), []byte(`on:
  workflow_dispatch:
    inputs:
      core_only:
        type: boolean
        default: false # a measurement
      sound_only:
        default: 'false'
      shards:
        description: "default: 9"
        default: 5
      flavor:
        type: string
      publish:
        default: false
jobs: {}
`), 0o644)
	for _, tc := range []struct{ in, want map[string]string }{
		{map[string]string{"core_only": "false", "sound_only": "false", "shards": "5"}, nil},
		{map[string]string{"core_only": "false", "sound_only": "true"}, map[string]string{"sound_only": "true"}},
		{map[string]string{"shards": "9", "flavor": ""}, map[string]string{"shards": "9", "flavor": ""}},
		{map[string]string{"publish": "false"}, map[string]string{"publish": "false"}},
	} {
		tc.in["publish"] = "false"
		if tc.want == nil {
			tc.want = map[string]string{}
		}
		tc.want["publish"] = "false"
		spec := RunSpec{Workflow: "ci.yml", Dispatch: true, Inputs: tc.in}
		if why := checkRun(&spec, dir, "main", nil, false, pacConf{Prefix: defaultPaCPrefix}); why != "" || !maps.Equal(spec.Inputs, tc.want) {
			t.Errorf("got %v (%s), want %v", spec.Inputs, why, tc.want)
		}
	}
}

func TestGreenRunRefreshesRunBudget(t *testing.T) {
	run := `{"decision":"RUN","run":{"workflow":"check.yml","ref":"main","inputs":{"publish":"false"},"dispatch":true},"rationale":"Measure it.","evidence":[{"kind":"file","ref":".github/workflows/check.yml","claim":"the workflow"}]}`
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "DECISION_JSON="+run))
	dir := filepath.Join(t.TempDir(), "wf")
	sh(t, filepath.Dir(dir), "git", "clone", "-q", r.remote, dir)
	os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755)
	os.WriteFile(filepath.Join(dir, ".github", "workflows", "check.yml"), []byte("on:\n  workflow_dispatch:\n    inputs:\n      publish:\n        default: 'true'\njobs: {}\n"), 0o644)
	sh(t, dir, "git", "add", ".")
	sh(t, dir, "git", "-c", "user.name=h", "-c", "user.email=h@h", "commit", "-qm", "wf")
	sh(t, dir, "git", "push", "-q", "origin", "main")
	issue := &Issue{Number: 7, Title: "Measure it", Body: "x", Labels: []Label{{"hive/actionable"}}}
	r.fk.issues[7] = issue
	r.tick(t)
	b := r.bead(t, 7)
	r.fk.runs = []WorkflowRun{{ID: 77, Status: "completed", Conclusion: "success", HTMLURL: "https://example/run"}}
	p, _ := json.Marshal(plumbing{RunSpec: RunSpec{Workflow: "check.yml", Ref: "main", Dispatch: true,
		Inputs: map[string]string{"publish": "false"}}, Since: time.Now().Unix(), RunID: 77})
	b.RunsUsed, b.RunsTotal, b.Plumb, b.Stage, b.BackoffUntil = maxRuns, maxRuns, string(p), StNeedsHuman, 0
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.a.gov.followRun(context.Background(), b, issue, nil); !ok {
		t.Fatal("finished green RUN did not return to the decider")
	}
	r.clearBackoff(t)
	r.tick(t)
	b = r.bead(t, 7)
	if b.Plumb == "" || b.RunsUsed != 1 || b.RunsTotal != maxRuns+1 || b.Escalated ||
		!strings.Contains(strings.Join(r.fk.writes, "\n"), "POST /actions/workflows/check.yml/dispatches") {
		t.Fatalf("green run did not refresh the budget for a follow-up RUN: %+v", b)
	}
	b.RunsTotal = 1
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	complete := func(id int64, workflow, conclusion string, used int) {
		t.Helper()
		spec := RunSpec{Workflow: workflow, Ref: "main", Dispatch: true, Inputs: map[string]string{"publish": "false"}}
		run := WorkflowRun{ID: id, Status: "completed", Conclusion: conclusion, HTMLURL: "https://example/run"}
		r.fk.runs = []WorkflowRun{run}
		p, _ := json.Marshal(plumbing{RunSpec: spec, Since: time.Now().Unix(), RunID: id})
		b.RunsUsed, b.RunsTotal, b.Plumb, b.Stage, b.BackoffUntil = used, b.RunsTotal+1, string(p), StNeedsHuman, 0
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
		if _, ok := r.a.gov.followRun(context.Background(), b, issue, nil); !ok {
			t.Fatalf("run %d did not return to the decider", id)
		}
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
		b = r.bead(t, 7)
	}
	complete(78, "different.yml", "timed_out", 1)
	if b.RunsUsed != 1 {
		t.Fatalf("timed-out RUN refreshed the failure budget: %+v", b)
	}
	complete(79, "startup.yml", "startup_failure", 1)
	if b.RunsUsed != 1 {
		t.Fatalf("startup-failed RUN refreshed the failure budget: %+v", b)
	}
	noStart := plumbing{RunSpec: RunSpec{Workflow: "not-started.yml", Ref: "main", Dispatch: true,
		Inputs: map[string]string{"publish": "false"}},
		Since: time.Now().Add(-plumbStart - time.Minute).Unix()}
	r.fk.runs = nil
	p, _ = json.Marshal(noStart)
	b.RunsUsed, b.RunsTotal, b.Plumb = 2, b.RunsTotal+1, string(p)
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.a.gov.followRun(context.Background(), b, issue, nil); !ok || b.RunsUsed != 2 {
		t.Fatalf("dispatch that started no run refreshed the failure budget: %+v", b)
	}
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	complete(80, "not-started.yml", "success", 2)
	if b.RunsUsed != 2 {
		t.Fatalf("repeated identical RUN spec refreshed the failure budget: %+v", b)
	}
	if _, err := r.a.roles.Decide(context.Background(), b, issue, nil); err == nil ||
		!strings.Contains(err.Error(), "2 RUNs in this failure streak") {
		t.Fatalf("third RUN with the same spec was not refused: %v", err)
	}
	b.RunsUsed, b.RunsTotal = 0, maxRunAttempts
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	if _, err := r.a.roles.Decide(context.Background(), b, issue, nil); err == nil ||
		!strings.Contains(err.Error(), "6 total RUNs") {
		t.Fatalf("per-item RUN loop guard did not refuse another RUN: %v", err)
	}
}

func TestRunConclusionFailureClassification(t *testing.T) {
	for conclusion, wantFailed := range map[string]bool{
		"success":         false,
		"cancelled":       false,
		"failure":         true,
		"timed_out":       true,
		"startup_failure": true,
		"neutral":         true,
		"":                true,
	} {
		if got := runConclusionFailed(conclusion); got != wantFailed {
			t.Errorf("runConclusionFailed(%q) = %t, want %t", conclusion, got, wantFailed)
		}
	}
}

func TestFailedRunDispatchConsumesRunBudget(t *testing.T) {
	r := newRig(t, "auto-merge", "WORKER_NOCHANGE=1")
	b := &Bead{ID: beadID("missing/repo", 7), Repo: "missing/repo", Issue: 7, Stage: StNeedsHuman}
	d := &Decision{Decision: "RUN", Run: &RunSpec{Workflow: "check.yml", Ref: "main", Dispatch: true}, RunID: "test"}
	if err := r.a.gov.applyDecision(context.Background(), b, &Issue{Number: 7}, nil, d); err == nil {
		t.Fatal("dispatch to a missing repository succeeded")
	}
	if b.RunsUsed != 1 || b.RunsTotal != 1 {
		t.Fatalf("failed dispatch did not consume the RUN guard: %+v", b)
	}
}

func TestRunThatPublishesIsRefused(t *testing.T) {
	dir := t.TempDir()
	wf := filepath.Join(dir, ".github", "workflows")
	os.MkdirAll(wf, 0o755)
	os.WriteFile(filepath.Join(wf, "gated.yml"), []byte("on:\n  workflow_dispatch:\n    inputs:\n      publish:\n        type: boolean\n      flavor:\n        type: string\njobs:\n  b:\n    steps:\n      - run: podman push x\n"), 0o644)
	os.WriteFile(filepath.Join(wf, "ungated.yml"), []byte("on:\n  workflow_dispatch:\njobs:\n  b:\n    uses: ./.github/workflows/push.yml\n"), 0o644)
	os.WriteFile(filepath.Join(wf, "push.yml"), []byte("on: workflow_call\njobs:\n  p:\n    steps:\n      - uses: docker/build-push-action@v6\n        with:\n          push: true\n"), 0o644)
	os.WriteFile(filepath.Join(wf, "nightly.yml"), []byte("on:\n  schedule:\n    - cron: '0 3 * * *'\njobs: {}\n"), 0o644)
	pr := &PRState{}
	pr.Head.Ref = "hive-lite/7"
	for _, tc := range []struct {
		spec RunSpec
		ok   bool
	}{
		{RunSpec{Workflow: "gated.yml", Dispatch: true, Inputs: map[string]string{"publish": "false", "flavor": "base"}}, true},
		{RunSpec{Workflow: "gated.yml", Dispatch: true, Inputs: map[string]string{"flavor": "base"}}, false},
		{RunSpec{Workflow: "gated.yml", Dispatch: true, Inputs: map[string]string{"publish": "true"}}, false},
		{RunSpec{Workflow: "gated.yml", Dispatch: true, Inputs: map[string]string{"publish": "false", "flavor": "release"}}, false},
		{RunSpec{Workflow: "gated.yml", Dispatch: true, Inputs: map[string]string{"publish": "false", "nope": "x"}}, false},
		{RunSpec{Workflow: "ungated.yml", Dispatch: true}, false},
		{RunSpec{Workflow: "nightly.yml", Dispatch: true}, false},
		{RunSpec{Workflow: "nightly.yml"}, true},
		{RunSpec{Workflow: "nightly.yml", Ref: "hive-lite/7"}, true},
		{RunSpec{Workflow: "nightly.yml", Ref: "other"}, false},
		{RunSpec{Workflow: "../../etc/passwd"}, false},
		{RunSpec{Workflow: "missing.yml"}, false},
	} {
		spec := tc.spec
		if why := checkRun(&spec, dir, "main", pr, false, pacConf{Prefix: defaultPaCPrefix}); (why == "") != tc.ok {
			t.Errorf("%+v: ok=%v want %v (%s)", tc.spec, why == "", tc.ok, why)
		}
	}
}

func TestRunRefusalWithoutOpenPRExplainsAllowedRef(t *testing.T) {
	dir := t.TempDir()
	wf := filepath.Join(dir, ".github", "workflows")
	os.MkdirAll(wf, 0o755)
	os.WriteFile(filepath.Join(wf, "nightly.yml"), []byte("on:\n  schedule:\n    - cron: '0 3 * * *'\njobs: {}\n"), 0o644)

	spec := RunSpec{Workflow: "nightly.yml", Ref: "work-branch"}
	why := checkRun(&spec, dir, "main", nil, false, pacConf{Prefix: defaultPaCPrefix})
	if !strings.Contains(why, "no open PR") || !strings.Contains(why, `only the default branch "main" is allowed`) {
		t.Fatalf("refusal did not explain the no-PR rule: %s", why)
	}
}

func TestRefusedRunRefIsFedToNextDeciderWithoutSpendingRuling(t *testing.T) {
	t.Setenv("GIT_CONFIG_VALUE_1", "all")
	run := `{"decision":"RUN","run":{"workflow":"check.yml","ref":"hive-lite/152-prune-experiment-testing","dispatch":false},"rationale":"Check the work branch.","evidence":[{"kind":"file","ref":".github/workflows/check.yml","claim":"the workflow"}]}`
	retry := `{"decision":"DIRECT","direction":"Append one line to README.md.","rationale":"A small change can proceed.","evidence":[{"kind":"file","ref":"README.md","claim":"the project readme"}]}`
	log := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "PROMPT_LOG="+log, "DECISION_JSON="+run, "DECISION_RETRY_JSON="+retry))
	second := *r.a.cfg.Agents["judge"]
	second.Name = "judge2"
	r.a.cfg.Agents["judge2"] = &second
	r.a.cfg.Roles.Decider = []string{"judge", "judge2"}
	r.a.cfg.Roles.InOrder = append(r.a.cfg.Roles.InOrder, "decider")

	dir := filepath.Join(t.TempDir(), "wf")
	sh(t, filepath.Dir(dir), "git", "clone", "-q", r.remote, dir)
	os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755)
	os.WriteFile(filepath.Join(dir, ".github", "workflows", "check.yml"), []byte("on:\n  schedule:\n    - cron: '0 3 * * *'\njobs: {}\n"), 0o644)
	sh(t, dir, "git", "add", ".")
	sh(t, dir, "git", "-c", "user.name=h", "-c", "user.email=h@h", "commit", "-qm", "workflow")
	sh(t, dir, "git", "push", "-q", "origin", "main")

	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Body: "y", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	beforeDecisions := r.bead(t, 7).Decisions
	r.clearBackoff(t)
	r.tick(t)

	prompts, _ := os.ReadFile(log)
	parts := strings.Split(string(prompts), "=====\n")
	var secondPrompt string
	for _, p := range parts {
		if strings.Contains(p, "The previous decider's RUN was refused by hive-lite") {
			secondPrompt = p
		}
	}
	if !strings.Contains(secondPrompt, "no open PR is available") ||
		!strings.Contains(secondPrompt, "only the default branch \"main\" is allowed") {
		t.Fatalf("the refusal was not fed to the next decider in the same call:\n%s", prompts)
	}
	if b := r.bead(t, 7); b.Decisions != beforeDecisions+1 || b.Direction != "Append one line to README.md." {
		t.Fatalf("the rejected ref spent a ruling or the next ruling was lost: %+v", b)
	}
}

func TestRefusedRunRefEscalatesAfterBoundedRetries(t *testing.T) {
	t.Setenv("GIT_CONFIG_VALUE_1", "all")
	run := `{"decision":"RUN","run":{"workflow":"check.yml","ref":"bad-branch","dispatch":false},"rationale":"Check the work branch.","evidence":[{"kind":"file","ref":"README.md","claim":"the repository"}]}`
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "DECISION_JSON="+run))
	r.a.cfg.Governor.MaxDecisions = 3

	dir := filepath.Join(t.TempDir(), "wf")
	sh(t, filepath.Dir(dir), "git", "clone", "-q", r.remote, dir)
	wf := filepath.Join(dir, ".github", "workflows")
	if err := os.MkdirAll(wf, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wf, "check.yml"), []byte("on:\n  schedule:\n    - cron: '0 3 * * *'\njobs: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sh(t, dir, "git", "add", ".")
	sh(t, dir, "git", "-c", "user.name=h", "-c", "user.email=h@h", "commit", "-qm", "workflow")
	sh(t, dir, "git", "push", "-q", "origin", "main")

	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Body: "y", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	for attempt := 1; attempt <= maxDeciderRejections; attempt++ {
		r.clearBackoff(t)
		r.tick(t)
		b := r.bead(t, 7)
		if b.Decisions != 0 {
			t.Fatalf("refusal %d spent a ruling: %+v", attempt, b)
		}
		if attempt < maxDeciderRejections && (b.Escalated || !strings.Contains(b.LastError, "RUN ref rejected")) {
			t.Fatalf("refusal %d was not tracked for bounded retry: %+v", attempt, b)
		}
	}
	if b := r.bead(t, 7); !b.Escalated {
		t.Fatalf("the ref rejection did not escalate after %d attempts: %+v", maxDeciderRejections, b)
	}
}

func TestDeciderFeedbackDoesNotMislabelNonRefusal(t *testing.T) {
	run := `{"decision":"RUN","run":{"workflow":"check.yml","ref":"main","dispatch":false},"rationale":"Check the default branch.","evidence":[{"kind":"file","ref":"README.md","claim":"the repository"}]}`
	log := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "PROMPT_LOG="+log, "DECISION_JSON="+run))
	second := *r.a.cfg.Agents["judge"]
	second.Name = "judge2"
	r.a.cfg.Agents["judge2"] = &second
	r.a.cfg.Roles.Decider = []string{"judge", "judge2"}
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Body: "y", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	b := r.bead(t, 7)
	b.RunsUsed = maxRuns
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.clearBackoff(t)
	r.tick(t)

	prompts, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	var retryPrompt string
	for _, prompt := range strings.Split(string(prompts), "=====\n") {
		if strings.Contains(prompt, "The previous decider's RUN was refused by hive-lite") {
			retryPrompt = prompt
		}
	}
	if !strings.Contains(retryPrompt, "this item has had its "+strconv.Itoa(maxRuns)+" RUNs") ||
		!strings.Contains(retryPrompt, "Correct the RUN or choose a different decision.") {
		t.Fatalf("feedback did not explain the run-limit refusal:\n%s", prompts)
	}
	if strings.Contains(retryPrompt, "using only a ref explicitly allowed above") {
		t.Fatalf("non-refusal feedback incorrectly asked for a different ref:\n%s", retryPrompt)
	}
}

func TestRunWaitTakesTheRunInProgress(t *testing.T) {
	r := newRig(t, "auto-merge")
	old := time.Now().Add(-20 * time.Minute).UTC().Format(time.RFC3339)
	r.fk.runs = []WorkflowRun{{ID: 7, Status: "in_progress", CreatedAt: old}, {ID: 6, Status: "completed", Conclusion: "failure", CreatedAt: old}}
	p := plumbing{RunSpec: RunSpec{Workflow: "ci.yml", Ref: "main"}, Since: time.Now().Unix()}
	run, err := r.a.forge.FindRun(context.Background(), "o/r", p)
	if err != nil || run == nil || run.ID != 7 {
		t.Fatalf("want the run in progress, got %+v %v", run, err)
	}
	r.fk.runs[0].Status = "completed"
	if run, _ := r.a.forge.FindRun(context.Background(), "o/r", p); run != nil {
		t.Fatalf("a run finished before the ruling is not the one waited for: %+v", run)
	}
}

func TestRunUsesNoRuling(t *testing.T) {
	run := `{"decision":"RUN","run":{"workflow":"check.yml","dispatch":false},"rationale":"Measure it.","evidence":[{"kind":"file","ref":".github/workflows/check.yml","claim":"the workflow"}]}`
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "DECISION_JSON="+run))
	dir := filepath.Join(t.TempDir(), "wf")
	sh(t, filepath.Dir(dir), "git", "clone", "-q", r.remote, dir)
	os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755)
	os.WriteFile(filepath.Join(dir, ".github", "workflows", "check.yml"), []byte("on:\n  schedule:\n    - cron: '0 3 * * *'\njobs: {}\n"), 0o644)
	sh(t, dir, "git", "add", ".")
	sh(t, dir, "git", "-c", "user.name=h", "-c", "user.email=h@h", "commit", "-qm", "wf")
	sh(t, dir, "git", "push", "-q", "origin", "main")
	r.fk.issues[7] = &Issue{Number: 7, Title: "Measure it", Body: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	b := r.bead(t, 7)
	b.Decisions = r.a.cfg.Governor.MaxDecisions - 1
	r.a.store.Save(b)
	finish := func() {
		r.fk.mu.Lock()
		r.fk.runs = []WorkflowRun{{ID: int64(900 + len(r.fk.writes)), Status: "completed", Conclusion: "failure", CreatedAt: time.Now().Add(time.Minute).UTC().Format(time.RFC3339)}}
		r.fk.mu.Unlock()
	}
	r.clearBackoff(t)
	r.tick(t)
	if b := r.bead(t, 7); b.Plumb == "" || b.RunsUsed != 1 || b.Decisions != r.a.cfg.Governor.MaxDecisions-1 {
		t.Fatalf("RUN used a ruling: %+v", b)
	}
	for i := 0; i < 3; i++ {
		finish()
		r.clearBackoff(t)
		r.tick(t)
	}
	b = r.bead(t, 7)
	if b.RunsUsed != maxRuns || b.RunsTotal != maxRuns || !strings.Contains(b.LastError, "run refused: this item has had its 2 RUNs in this failure streak") {
		t.Fatalf("want two RUNs then a refusal: %+v", b)
	}
}

func TestRunMayPublishWhenAllowed(t *testing.T) {
	dir := t.TempDir()
	wf := filepath.Join(dir, ".github", "workflows")
	os.MkdirAll(wf, 0o755)
	os.WriteFile(filepath.Join(wf, "build.yml"), []byte("on:\n  workflow_dispatch:\n    inputs:\n      publish:\n        type: boolean\njobs:\n  b:\n    steps:\n      - run: podman push x\n"), 0o644)
	ok := RunSpec{Workflow: "build.yml", Dispatch: true, Inputs: map[string]string{"publish": "true"}}
	if why := checkRun(&ok, dir, "main", nil, true, pacConf{Prefix: defaultPaCPrefix}); why != "" {
		t.Fatalf("an allowed publish was refused: %s", why)
	}
	if why := checkRun(&ok, dir, "main", nil, false, pacConf{Prefix: defaultPaCPrefix}); why == "" {
		t.Fatal("a publish was allowed without allow_publish")
	}
	bad := RunSpec{Workflow: "build.yml", Dispatch: true, Inputs: map[string]string{"nope": "1"}}
	if why := checkRun(&bad, dir, "main", nil, true, pacConf{Prefix: defaultPaCPrefix}); why == "" {
		t.Fatal("an undeclared input passed")
	}
}

func TestRunRerunsThePRsOwnRun(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	run := `{"decision":"RUN","run":{"workflow":"check.yml","ref":"main","dispatch":false,"rerun":true},"rationale":"Re-run the cancelled check.","evidence":[{"kind":"file","ref":".github/workflows/check.yml","claim":"the workflow"}]}`
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "PROMPT_LOG="+log, "DECISION_JSON="+run))
	dir := filepath.Join(t.TempDir(), "wf")
	sh(t, filepath.Dir(dir), "git", "clone", "-q", r.remote, dir)
	os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755)
	os.WriteFile(filepath.Join(dir, ".github", "workflows", "check.yml"), []byte("on: [push, pull_request]\njobs: {}\n"), 0o644)
	sh(t, dir, "git", "add", ".")
	sh(t, dir, "git", "-c", "user.name=h", "-c", "user.email=h@h", "commit", "-qm", "wf")
	sh(t, dir, "git", "push", "-q", "origin", "main")
	old := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	r.fk.runs = []WorkflowRun{{ID: 42, Status: "completed", Conclusion: "cancelled", Event: "push", RunAttempt: 1, CreatedAt: old}}
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Body: "y", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.clearBackoff(t)
	r.tick(t)
	if !strings.Contains(strings.Join(r.fk.writes, "\n"), "POST /actions/runs/42/rerun-failed-jobs") {
		t.Fatalf("no rerun: %v", r.fk.writes)
	}
	r.clearBackoff(t)
	r.tick(t)
	if b := r.bead(t, 7); b.Plumb == "" {
		t.Fatalf("stopped waiting before the new attempt finished: %+v", b)
	}
	r.fk.mu.Lock()
	r.fk.runs[0].Status, r.fk.runs[0].Conclusion = "completed", "success"
	r.fk.mu.Unlock()
	r.clearBackoff(t)
	r.tick(t)
	if p, _ := os.ReadFile(log); !strings.Contains(string(p), "run 42") || !strings.Contains(string(p), "finished: success") {
		t.Fatal("the decider did not get the re-run's result")
	}
	if !strings.Contains(deciderRules, "satisfies a PR's required check") {
		t.Fatal("the decider is not told a dispatched run does not count for the PR")
	}
}

func TestRefusedRerunCostsNoRulingAndIsToldToTheDecider(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	run := `{"decision":"RUN","run":{"workflow":"check.yml","ref":"main","dispatch":false,"rerun":true},"rationale":"Re-run it.","evidence":[{"kind":"file","ref":".github/workflows/check.yml","claim":"the workflow"}]}`
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "PROMPT_LOG="+log, "DECISION_JSON="+run))
	dir := filepath.Join(t.TempDir(), "wf")
	sh(t, filepath.Dir(dir), "git", "clone", "-q", r.remote, dir)
	os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755)
	os.WriteFile(filepath.Join(dir, ".github", "workflows", "check.yml"), []byte("on: [push, pull_request]\njobs: {}\n"), 0o644)
	sh(t, dir, "git", "add", ".")
	sh(t, dir, "git", "-c", "user.name=h", "-c", "user.email=h@h", "commit", "-qm", "wf")
	sh(t, dir, "git", "push", "-q", "origin", "main")
	old := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	r.fk.runs = []WorkflowRun{{ID: 42, Status: "completed", Conclusion: "failure", Event: "push", RunAttempt: 1, CreatedAt: old}}
	r.fk.rerun403 = true
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Body: "y", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.clearBackoff(t)
	r.tick(t)
	b := r.bead(t, 7)
	if b.RunsUsed != 0 || b.Decisions != 0 || b.Escalated || b.Plumb != "" || b.DecideWhy == "" || !strings.Contains(b.LastError, "re-run of check.yml was refused by GitHub") {
		t.Fatalf("a refused re-run was counted or lost: %+v", b)
	}
	r.clearBackoff(t)
	r.tick(t)
	p, _ := os.ReadFile(log)
	if !strings.Contains(string(p), "that run cannot be re-run") || !strings.Contains(string(p), "Asking for the same re-run again will be refused again") {
		t.Fatalf("the decider was not told its re-run was refused: %.2000s", p)
	}
	b = r.bead(t, 7)
	if b.Escalated || !strings.HasPrefix(b.LastError, "decider: evidence rejected (2)") || b.RunsUsed != 0 || b.Decisions != 0 {
		t.Fatalf("second refusal not counted in a row: %+v", b)
	}
	r.clearBackoff(t)
	r.tick(t)
	b = r.bead(t, 7)
	if !b.Escalated || b.RunsUsed != 0 || b.Decisions != 0 {
		t.Fatalf("third refusal did not escalate: %+v", b)
	}
}

func TestRunReportShowsSuccessfulLogsAndArtifacts(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.runs = []WorkflowRun{{ID: 77, Status: "completed", Conclusion: "success", HTMLURL: "https://example/run"}}
	run := r.fk.runs[0]
	rep := r.a.forge.RunReport(context.Background(), "o/r", &run)
	if !strings.Contains(rep, "assertion failed: wanted green") {
		t.Fatalf("no log tail for a successful job:\n%s", rep)
	}
	if !strings.Contains(rep, "idle wakeups/s: 41") {
		t.Fatalf("no artifact text:\n%s", rep)
	}
}

func TestDeciderSeesWhyItsRunCouldNotStart(t *testing.T) {
	n := rejectedNote(`decider: dispatch actions-security.yml: github: HTTP 422: {"message":"Invalid Argument - failed to parse workflow: Invalid dependency lockfile"}`)
	if !strings.Contains(n, "failed to parse workflow") || !strings.Contains(n, "DIRECT") {
		t.Fatalf("note: %q", n)
	}
}

func TestDeciderPromptStatesAllowedRunRefs(t *testing.T) {
	r := newRig(t, "auto-merge")
	now := time.Date(2026, 12, 21, 11, 56, 33, 0, time.UTC)
	baseOnly := deciderPrompt(r.a.cfg, deciderInput{
		Repo: "o/r", Issue: &Issue{Number: 1}, Base: "testing", Now: now,
	})
	if !strings.Contains(baseOnly, "No open PR") ||
		!strings.Contains(baseOnly, "RUN is limited to the default branch `testing`") {
		t.Fatalf("prompt did not explain the no-PR RUN ref rule:\n%s", baseOnly)
	}

	pr := &PRState{}
	pr.Number, pr.Head.Ref, pr.Base.Ref = 2, "hive-lite/152-prune-experiment-testing", "main"
	withPR := deciderPrompt(r.a.cfg, deciderInput{
		Repo: "o/r", Issue: &Issue{Number: 1}, Base: "testing", PR: pr, Now: now,
	})
	if !strings.Contains(withPR, "Head branch: hive-lite/152-prune-experiment-testing") ||
		!strings.Contains(withPR, "RUN may use only the default branch `testing` or this exact PR head ref") {
		t.Fatalf("prompt did not name the only allowed refs:\n%s", withPR)
	}
}

func TestDeciderToldRunCap(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", "PROMPT_LOG="+log))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "matrix")
	pr := r.fk.onlyPR()
	prompt := func(used int) string {
		os.Remove(log)
		b := r.bead(t, 7)
		b.RunsUsed = used
		_, _ = r.a.roles.Decide(context.Background(), b, r.fk.issues[7], &pr.PRState)
		raw, _ := os.ReadFile(log)
		for _, p := range strings.Split(string(raw), "=====") {
			if strings.Contains(p, "You decide on behalf of the maintainer") {
				return p
			}
		}
		t.Fatalf("no decider prompt at RunsUsed=%d", used)
		return ""
	}
	if p := prompt(1); !strings.Contains(p, "RUNs used: 1 of 2") || strings.Contains(p, "No RUNs remain") {
		t.Fatalf("open prompt:\n%s", p)
	}
	if p := prompt(maxRuns); !strings.Contains(p, "RUNs used: 2 of 2") || !strings.Contains(p, "No RUNs remain") {
		t.Fatalf("spent prompt:\n%s", p)
	}
	if !strings.Contains(deciderRules, "At most 2 RUNs that fail") || !strings.Contains(deciderRules, "6 RUNs total") {
		t.Fatal("deciderRules omits the RUN cap")
	}
}

func TestRunRetestsPipelinesAsCodeCheck(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	pr := r.fk.onlyPR()
	b := r.bead(t, 7)
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, ".tekton"), 0o755)
	os.WriteFile(filepath.Join(dir, ".tekton", "lint.yaml"), []byte("kind: PipelineRun\nmetadata:\n  name: tunaos-lint\n  annotations:\n    a: b\nspec: {}\n"), 0o644)
	spec := RunSpec{Workflow: ".tekton/lint.yaml"}
	if why := checkRun(&spec, dir, "main", &pr.PRState, false, pacConf{Prefix: defaultPaCPrefix}); why != "" || spec.Check != "tunaos-lint" {
		t.Fatalf("PaC target: refused %q, check %q", why, spec.Check)
	}
	if why := checkRun(&RunSpec{Workflow: ".tekton/missing.yaml"}, dir, "main", &pr.PRState, false, pacConf{Prefix: defaultPaCPrefix}); why == "" {
		t.Fatal("a missing .tekton file was accepted")
	}
	ctx := context.Background()
	r.fk.checks[pr.Head.SHA] = "pac-old"
	if err := r.a.gov.startRun(ctx, b, &Decision{Run: &spec}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(comments(r, b.PR), "/retest tunaos-lint") {
		t.Fatalf("no /retest comment on the PR: %s", comments(r, b.PR))
	}
	var p plumbing
	json.Unmarshal([]byte(b.Plumb), &p)
	if !p.PaC || p.MinID != 5 {
		t.Fatalf("plumbing %+v", p)
	}
	if res, _, _ := r.a.gov.followPaC(ctx, b, p); res != "" {
		t.Fatalf("the old failed check ended the wait: %s", res)
	}
	r.fk.checks[pr.Head.SHA] = "pac-new"
	if res, failed, _ := r.a.gov.followPaC(ctx, b, p); !strings.Contains(res, "tunaos-lint: completed success") || failed {
		t.Fatalf("the re-run's result: %q", res)
	}
}

func TestIsPaCCheckConfigurable(t *testing.T) {
	byApp := CheckRun{Name: "other", App: &struct {
		ID   int64  `json:"id"`
		Slug string `json:"slug"`
	}{ID: 42}}
	byName := CheckRun{Name: "Tekton / lint"}
	none := pacConf{Prefix: "Tekton / "}
	if isPaCCheck(byApp, "", none) {
		t.Error("no app id set: a check was recognized by its app")
	}
	if !isPaCCheck(byName, "", none) || !isPaCCheck(byName, "lint", none) {
		t.Error("a check with the configured prefix was not recognized")
	}
	if isPaCCheck(CheckRun{Name: "Pipelines as Code CI / lint"}, "", none) {
		t.Error("the default prefix matched a custom-prefix config")
	}
	withApp := pacConf{AppID: 42, Prefix: "Tekton / "}
	if !isPaCCheck(byApp, "", withApp) {
		t.Error("app id set: a check by that app was not recognized")
	}
	var c Config
	if c.PaC().Prefix != defaultPaCPrefix || c.PaC().AppID != 0 {
		t.Errorf("defaults: %+v", c.PaC())
	}
}

func TestRejectedNoteForRefusedRerun(t *testing.T) {
	err := fmt.Errorf("%w: re-run of %s was refused by GitHub: %s", errRerunRefused, "check.yml", `{"message":"This workflow run cannot be retried"}`)
	last := fmt.Sprintf("%s%d): %s", evidenceRejectMark, 1, err.Error())
	note := rejectedNote(last)
	if !strings.Contains(note, "Asking for the same re-run again will be refused again") {
		t.Errorf("note lacks the refused-re-run text: %q", note)
	}
	if strings.Contains(note, "Your last ruling was a RUN that hive-lite refused") {
		t.Errorf("older run-refused branch matched first: %q", note)
	}
}

func TestPaCInfraFailureRetestsOncePerHead(t *testing.T) {
	for _, state := range []string{"pac-cancelled", "pac-evicted"} {
		t.Run(state, func(t *testing.T) {
			r := withDecider(newRig(t, "auto-merge"))
			r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
			r.tick(t)
			r.fk.syncHeads(t, r.remote, state)
			pr := r.fk.onlyPR().Number
			r.tick(t)
			if got := comments(r, pr); strings.Count(got, "/retest tunaos-lint") != 1 {
				t.Fatalf("want one /retest on the PR, got %q", got)
			}
			if b := r.bead(t, 8); b.Retries != 0 || b.Stage == StFixing || b.Decisions != 0 {
				t.Fatalf("an infra failure spent a fix round or a ruling: %+v", b)
			}
			r.tick(t)
			if got := comments(r, pr); strings.Count(got, "/retest") != 1 {
				t.Fatalf("re-ran twice on one head: %q", got)
			}
			if b := r.bead(t, 8); b.Retries != 0 || b.Decisions != 1 {
				t.Fatalf("a second infra failure was not ruled on: %+v", b)
			}
		})
	}
	t.Run("real failure", func(t *testing.T) {
		r := withDecider(newRig(t, "auto-merge"))
		r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
		r.tick(t)
		r.fk.syncHeads(t, r.remote, "pac-old")
		r.tick(t)
		if got := comments(r, r.fk.onlyPR().Number); strings.Contains(got, "/retest") {
			t.Fatalf("re-ran a real failure: %q", got)
		}
		if b := r.bead(t, 8); b.Retries != 1 {
			t.Fatalf("a real PaC failure got no fix round: %+v", b)
		}
	})
}

func TestWaitForARunThatNothingStartsIsRefused(t *testing.T) {
	wait := func(ref string) string {
		return fmt.Sprintf(`{"decision":"RUN","run":{"workflow":"ci.yml","ref":%q,"dispatch":false},"rationale":"Wait for CI.","evidence":[{"kind":"file","ref":"README.md","claim":"the changed file"}]}`, ref)
	}
	old := time.Now().Add(-20 * time.Minute).UTC().Format(time.RFC3339)
	rule := func(t *testing.T, ref, status string) *rig {
		t.Helper()
		r := noChangeAfterDirect(t, "WORKER_NOCHANGE", "WORKER_NOCHANGE_ALWAYS")
		r.fk.runs = []WorkflowRun{{ID: 42, Status: status, Event: "pull_request", HeadSHA: r.fk.onlyPR().Head.SHA, RunAttempt: 1, CreatedAt: old}}
		if status == "completed" {
			r.fk.runs[0].Conclusion = "success"
		}
		r.a.cfg.Agents["judge"].Env["DECISION_JSON"] = wait(ref)
		r.clearBackoff(t)
		r.tick(t)
		return r
	}
	t.Run("finished on the PR head: refused", func(t *testing.T) {
		r := rule(t, "hive-lite/8", "completed")
		b := r.bead(t, 8)
		if b.Plumb != "" || b.Decisions != 1 || b.RunsUsed != 0 || b.RunsTotal != 0 || b.Escalated || b.DecideWhy == "" {
			t.Fatalf("parked on a run that nothing starts, or the refusal cost a ruling: %+v", b)
		}
		note := rejectedNote(b.LastError)
		for _, want := range []string{"no run of ci.yml is in progress", "only with a new push", `"rerun": true`, ".tekton/"} {
			if !strings.Contains(note, want) {
				t.Errorf("the decider is not told %q: %q", want, note)
			}
		}
		for i := 1; i < maxDeciderRejections; i++ {
			r.clearBackoff(t)
			r.tick(t)
		}
		if b := r.bead(t, 8); !b.Escalated || b.Decisions != 1 {
			t.Fatalf("the refusals are not bounded: %+v", b)
		}
	})
	t.Run("in progress on the PR head: waits and reports it", func(t *testing.T) {
		r := rule(t, "hive-lite/8", "in_progress")
		r.clearBackoff(t)
		r.tick(t)
		b := r.bead(t, 8)
		if !strings.Contains(b.Plumb, `"run_id":42`) || b.RunsUsed != 1 {
			t.Fatalf("not waiting for the run in progress: %+v", b)
		}
		r.fk.runs[0].Status, r.fk.runs[0].Conclusion = "completed", "failure"
		b.BackoffUntil = 0
		if _, ok := r.a.gov.followRun(context.Background(), b, r.fk.issues[8], nil); !ok || !strings.Contains(b.DecideWhy, "run 42") || !strings.Contains(b.DecideWhy, "finished: failure") {
			t.Fatalf("the run's result did not reach the decider: %+v", b)
		}
	})
	t.Run("the default branch: waits for the next one", func(t *testing.T) {
		if b := rule(t, "main", "completed").bead(t, 8); b.Plumb == "" || b.LastError != "waiting for a run of ci.yml" || strings.Contains(b.Plumb, "run_id") {
			t.Fatalf("a wait for the next run on main was refused, or took the finished one: %+v", b)
		}
	})
	for _, ref := range []string{"hive-lite/8", "main"} {
		t.Run("ends before the first look on "+ref+": reported", func(t *testing.T) {
			r := rule(t, ref, "in_progress")
			r.fk.runs[0].Status, r.fk.runs[0].Conclusion = "completed", "failure"
			b := r.bead(t, 8)
			b.BackoffUntil = 0
			if _, ok := r.a.gov.followRun(context.Background(), b, r.fk.issues[8], nil); !ok || !strings.Contains(b.DecideWhy, "run 42") || !strings.Contains(b.DecideWhy, "finished: failure") {
				t.Fatalf("the result of the run waited for is lost: %+v", b)
			}
		})
	}
	t.Run("never run on the PR head: refused", func(t *testing.T) {
		r := noChangeAfterDirect(t, "WORKER_NOCHANGE", "WORKER_NOCHANGE_ALWAYS")
		r.fk.noRuns = true
		r.a.cfg.Agents["judge"].Env["DECISION_JSON"] = wait("hive-lite/8")
		r.clearBackoff(t)
		r.tick(t)
		if b := r.bead(t, 8); b.Plumb != "" || b.Decisions != 1 || !strings.Contains(b.LastError, noRunToWait) {
			t.Fatalf("a wait for a workflow GitHub never ran: %+v", b)
		}
	})
	t.Run("the lookup fails: an outage, ruled on again", func(t *testing.T) {
		r := noChangeAfterDirect(t, "WORKER_NOCHANGE", "WORKER_NOCHANGE_ALWAYS")
		r.fk.runs = []WorkflowRun{{ID: 42, Status: "in_progress", Event: "pull_request", HeadSHA: r.fk.onlyPR().Head.SHA, RunAttempt: 1, CreatedAt: old}}
		r.fk.runsErr = true
		r.a.cfg.Agents["judge"].Env["DECISION_JSON"] = wait("hive-lite/8")
		r.clearBackoff(t)
		r.tick(t)
		if b := r.bead(t, 8); b.Plumb != "" || b.Decisions != 1 || b.RunsTotal != 0 || b.Escalated || b.DecideWhy == "" {
			t.Fatalf("waiting without knowing for which run, or the outage cost a ruling: %+v", b)
		}
		r.fk.runsErr = false
		r.clearBackoff(t)
		r.tick(t)
		if b := r.bead(t, 8); !strings.Contains(b.Plumb, `"run_id":42`) {
			t.Fatalf("not waiting for the run once the lookup works: %+v", b)
		}
	})
}

func TestRunWaitOnAPRHeadTakesOnlyARunOfThatHead(t *testing.T) {
	const superseded = "aaaaaaaaaaaaaaaa"
	old := time.Now().Add(-20 * time.Minute).UTC().Format(time.RFC3339)
	run := func(id int64, sha string) WorkflowRun {
		return WorkflowRun{ID: id, Status: "in_progress", Event: "pull_request", HeadSHA: sha, RunAttempt: 1, CreatedAt: old}
	}
	rule := func(t *testing.T, ref string, runs func(head string) []WorkflowRun) *Bead {
		t.Helper()
		r := noChangeAfterDirect(t, "WORKER_NOCHANGE", "WORKER_NOCHANGE_ALWAYS")
		r.fk.runs = runs(r.fk.onlyPR().Head.SHA)
		r.a.cfg.Agents["judge"].Env["DECISION_JSON"] = fmt.Sprintf(`{"decision":"RUN","run":{"workflow":"ci.yml","ref":%q,"dispatch":false},"rationale":"Wait for CI.","evidence":[{"kind":"file","ref":"README.md","claim":"the changed file"}]}`, ref)
		r.clearBackoff(t)
		r.tick(t)
		return r.bead(t, 8)
	}
	onlyOld := func(string) []WorkflowRun { return []WorkflowRun{run(41, superseded)} }
	t.Run("only a superseded commit's run: refused", func(t *testing.T) {
		b := rule(t, "hive-lite/8", onlyOld)
		if b.Plumb != "" || b.RunsTotal != 0 || !strings.Contains(b.LastError, noRunToWait+"no run of ci.yml is in progress on hive-lite/8") {
			t.Fatalf("waits for a run of a superseded commit: %+v", b)
		}
	})
	t.Run("both: takes the head's", func(t *testing.T) {
		b := rule(t, "hive-lite/8", func(head string) []WorkflowRun { return []WorkflowRun{run(41, superseded), run(42, head)} })
		if !strings.Contains(b.Plumb, `"run_id":42`) {
			t.Fatalf("not waiting for the head's run: %+v", b)
		}
	})
	t.Run("the default branch: any run in progress", func(t *testing.T) {
		if b := rule(t, "main", onlyOld); !strings.Contains(b.Plumb, `"run_id":41`) {
			t.Fatalf("not waiting for the run in progress on main: %+v", b)
		}
	})
	t.Run("a wait saved without a run id", func(t *testing.T) {
		r := newRig(t, "auto-merge")
		r.fk.runs = []WorkflowRun{run(41, superseded)}
		pr := &PRState{}
		pr.Head.Ref, pr.Head.SHA, pr.Base.Ref = "hive-lite/8", "bbbbbbbbbbbbbbbb", "main"
		p, _ := json.Marshal(plumbing{RunSpec: RunSpec{Workflow: "ci.yml", Ref: "hive-lite/8"}, Since: time.Now().Unix()})
		b := &Bead{ID: beadID("o/r", 8), Repo: "o/r", Issue: 8, Stage: StNeedsHuman, Plumb: string(p)}
		if _, done := r.a.gov.followRun(context.Background(), b, &Issue{Number: 8}, pr); done || strings.Contains(b.Plumb, "run_id") {
			t.Fatalf("took a run of a superseded commit: %+v", b)
		}
	})
}

func TestRunResultNamesASupersededCommit(t *testing.T) {
	const tested, head = "aaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbb"
	for name, tc := range map[string]struct {
		ref, sha string
		stale    bool
	}{
		"the head moved during the wait": {"hive-lite/8", tested, true},
		"still the head":                 {"hive-lite/8", head, false},
		"the default branch":             {"main", tested, false},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			r.fk.runs = []WorkflowRun{{ID: 42, Status: "completed", Conclusion: "failure", Event: "pull_request", HeadSHA: tc.sha}}
			pr := &PRState{}
			pr.Head.Ref, pr.Head.SHA, pr.Base.Ref = "hive-lite/8", head, "main"
			p, _ := json.Marshal(plumbing{RunSpec: RunSpec{Workflow: "ci.yml", Ref: tc.ref}, Since: time.Now().Unix(), RunID: 42})
			b := &Bead{ID: beadID("o/r", 8), Repo: "o/r", Issue: 8, Stage: StNeedsHuman, Plumb: string(p)}
			if _, ok := r.a.gov.followRun(context.Background(), b, &Issue{Number: 8}, pr); !ok || !strings.Contains(b.DecideWhy, "finished: failure") {
				t.Fatalf("the result did not reach the decider: %+v", b)
			}
			if told := strings.Contains(b.DecideWhy, tested[:10]) && strings.Contains(b.DecideWhy, head[:10]); told != tc.stale {
				t.Fatalf("names both commits: %v, want %v: %s", told, tc.stale, b.DecideWhy)
			}
		})
	}
}

func TestWaitOnAPRHeadEndsEarly(t *testing.T) {
	r := newRig(t, "auto-merge")
	old := time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339)
	r.fk.runs = []WorkflowRun{{ID: 42, Status: "completed", Conclusion: "success", Event: "pull_request", CreatedAt: old}}
	for _, tc := range []struct {
		ref  string
		age  time.Duration
		done bool
	}{
		{"hive-lite/7", plumbStart - time.Minute, false},
		{"hive-lite/7", plumbStart + time.Minute, true},
		{"main", plumbStart + time.Minute, false},
		{"main", plumbWait - time.Minute, false},
		{"main", plumbWait + time.Minute, true},
	} {
		p, _ := json.Marshal(plumbing{RunSpec: RunSpec{Workflow: "ci.yml", Ref: tc.ref}, Since: time.Now().Add(-tc.age).Unix()})
		b := &Bead{ID: beadID("o/r", 7), Repo: "o/r", Issue: 7, Stage: StNeedsHuman, RunsUsed: 1, Plumb: string(p)}
		_, done := r.a.gov.followRun(context.Background(), b, &Issue{Number: 7}, nil)
		if done != tc.done || (b.Plumb == "") != tc.done {
			t.Errorf("%s after %s: done %v, want %v: %+v", tc.ref, tc.age, done, tc.done, b)
		}
		if done && (b.RunsUsed != 1 || !strings.Contains(b.DecideWhy, "no run of ci.yml")) {
			t.Errorf("%s after %s: budget refreshed or no reason given: %+v", tc.ref, tc.age, b)
		}
	}
}

func TestWaitOnAPRHeadEndsEarlyWhenTheLookupFails(t *testing.T) {
	r := newRig(t, "auto-merge")
	pr := func(head, base string) *PRState {
		p := &PRState{}
		p.Number, p.Head.Ref, p.Base.Ref = 9, head, base
		return p
	}
	parked := func(ref string) *Bead {
		p, _ := json.Marshal(plumbing{RunSpec: RunSpec{Workflow: "ci.yml", Ref: ref}, Since: time.Now().Add(-plumbStart - time.Minute).Unix()})
		return &Bead{ID: beadID("o/r", 7), Repo: "o/r", Issue: 7, Stage: StNeedsHuman, RunsUsed: 1, Plumb: string(p)}
	}
	for _, tc := range []struct {
		name, ref string
		pr        *PRState
		done      bool
	}{
		{"the PR's head", "hive-lite/7", pr("hive-lite/7", "main"), true},
		{"the default branch", "main", pr("hive-lite/7", "main"), false},
		{"a fork's branch named like the base", "main", pr("main", "main"), false},
	} {
		r.fk.repoErr = true
		b := parked(tc.ref)
		if _, done := r.a.gov.followRun(context.Background(), b, &Issue{Number: 7}, tc.pr); done != tc.done || (b.Plumb == "") != tc.done {
			t.Errorf("%s: done %v, want %v: %+v", tc.name, done, tc.done, b)
		}
	}
	b := parked("hive-lite/7")
	if _, done := r.a.gov.followRun(context.Background(), b, &Issue{Number: 7}, nil); done {
		t.Fatalf("no PR and no default branch, yet the wait ended: %+v", b)
	}
	r.fk.repoErr, b.BackoffUntil = false, 0
	if _, done := r.a.gov.followRun(context.Background(), b, &Issue{Number: 7}, nil); !done {
		t.Fatalf("the next poll did not end the wait: %+v", b)
	}
	r.fk.noRuns = true
	b = parked("hive-lite/7")
	if _, done := r.a.gov.followRun(context.Background(), b, &Issue{Number: 7}, nil); !done {
		t.Fatalf("still waiting for a workflow GitHub never ran: %+v", b)
	}
}

func TestDeciderRulesRerunChecksWithRun(t *testing.T) {
	_, operator, ok := strings.Cut(deciderRules, `"operator":`)
	operator, _, ok2 := strings.Cut(operator, "an admin merge")
	if !ok || !ok2 || strings.Contains(operator, "re-running") {
		t.Errorf("re-running checks is still an operator's step: %q", operator)
	}
	_, direct, _ := strings.Cut(deciderRules, "- DIRECT: ")
	direct, _, _ = strings.Cut(direct, "- MERGE: ")
	for _, want := range []string{"already holds", "rule RUN", `".tekton/<file>.yaml"`, `"rerun": true`, "not DIRECT"} {
		if !strings.Contains(direct, want) {
			t.Errorf("the DIRECT rule lacks %q:\n%s", want, direct)
		}
	}
}

func TestPaCRunThatNeverStartedIsNotATestFailure(t *testing.T) {
	const noPod, withPod = `{"items":[{"status":{"podName":""}}]}`, `{"items":[{"status":{"podName":"lint-pod"}}]}`
	tekton := func(t *testing.T, taskRuns string) {
		fakeKubeAPI(t, func(w http.ResponseWriter, q *http.Request) {
			switch {
			case strings.HasSuffix(q.URL.Path, "/namespaces/pac-tuna-os/pipelineruns/tunaos-lint-x7"):
				fmt.Fprint(w, `{"status":{"completionTime":"2026-12-20T06:00:00Z"}}`)
			case strings.HasSuffix(q.URL.Path, "/taskruns") && taskRuns != "" && q.URL.Query().Get("labelSelector") == "tekton.dev/pipelineRun=tunaos-lint-x7":
				fmt.Fprint(w, taskRuns)
			case strings.HasSuffix(q.URL.Path, "/pods"):
				fmt.Fprint(w, `{"items":[]}`)
			default:
				w.WriteHeader(http.StatusForbidden)
			}
		})
	}
	for name, tc := range map[string]struct {
		taskRuns string
		never    bool
	}{
		"no pod":        {noPod, true},
		"no task":       {`{"items":[]}`, true},
		"a pod existed": {withPod, false},
		"no permission": {"", false},
	} {
		t.Run(name, func(t *testing.T) {
			r := withDecider(newRig(t, "auto-merge"))
			r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
			r.tick(t)
			path := os.Getenv("PATH")
			tekton(t, tc.taskRuns)
			t.Setenv("PATH", path)
			r.fk.syncHeads(t, r.remote, "pac-never-started")
			pr := r.fk.onlyPR()

			b := r.bead(t, 8)
			p, _ := json.Marshal(plumbing{RunSpec: RunSpec{Workflow: ".tekton/lint.yaml", Check: "tunaos-lint", Ref: pr.Head.Ref}, PaC: true, SHA: pr.Head.SHA, Since: time.Now().Unix()})
			b.Plumb, b.RunsUsed, b.RunsTotal = string(p), 1, 1
			r.a.gov.followRun(context.Background(), b, r.fk.issues[8], &pr.PRState)
			if spent := b.RunsUsed == 1; spent == tc.never || b.RunsTotal != 1 {
				t.Fatalf("never started %v, but RUNs used %d of %d", tc.never, b.RunsUsed, b.RunsTotal)
			}
			if told := strings.Contains(b.DecideWhy, neverStartedNote); told != tc.never {
				t.Fatalf("the decider is told %q", b.DecideWhy)
			}
			if c := (CheckRun{Name: "Pipelines as Code CI / tunaos-lint", Conclusion: "failure"}); r.a.forge.pacNeverStarted(context.Background(), "o/r", c) {
				t.Fatal("a plain failure counts as never started")
			}
			runs, _ := r.a.forge.CheckRuns(context.Background(), "o/r", pr.Head.SHA)
			if told := r.a.forge.CheckLog(context.Background(), "o/r", runs[0]) == neverStartedNote; told != tc.never {
				t.Fatalf("the fix worker is told %q", r.a.forge.CheckLog(context.Background(), "o/r", runs[0]))
			}
		})
	}
	stuck := func(t *testing.T) (*rig, *fakePR) {
		r := newRig(t, "auto-merge")
		r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
		r.tick(t)
		path := os.Getenv("PATH")
		tekton(t, noPod)
		t.Setenv("PATH", path)
		r.fk.syncHeads(t, r.remote, "pac-never-started")
		return r, r.fk.onlyPR()
	}
	t.Run("a merge refused over it is re-run, not sent to a worker", func(t *testing.T) {
		r, pr := stuck(t)
		b := r.bead(t, 8)
		b.LastError = refusedCIMark(pr.Head.SHA, []string{"Pipelines as Code CI / tunaos-lint"})
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
		r.tick(t)
		b = r.bead(t, 8)
		if n := strings.Count(comments(r, pr.Number), "/retest tunaos-lint"); n != 1 || b.CIHandledSHA != rerunMark(pr.Head.SHA) || b.LastError != "" {
			t.Fatalf("%d re-runs: %+v", n, b)
		}
	})
	t.Run("a /retest that cannot be posted goes to a person", func(t *testing.T) {
		r, _ := stuck(t)
		r.fk.refuseRetest = true
		r.tick(t)
		if b := r.bead(t, 8); b.Stage != StNeedsHuman || !strings.Contains(b.LastError, "could not post /retest") {
			t.Fatalf("not escalated: %+v", b)
		}
	})
	t.Run("without rulings left it goes to a person, not to a worker", func(t *testing.T) {
		r := newRig(t, "auto-merge")
		r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
		r.tick(t)
		path := os.Getenv("PATH")
		tekton(t, noPod)
		t.Setenv("PATH", path)
		r.fk.syncHeads(t, r.remote, "pac-never-started")
		for range 4 {
			r.clearBackoff(t)
			r.tick(t)
		}
		b := r.bead(t, 8)
		if n := strings.Count(comments(r, r.fk.onlyPR().Number), "/retest tunaos-lint"); n != 1 || b.Retries != 0 || !b.Escalated || !strings.Contains(b.LastError, neverStartedNote) {
			t.Fatalf("%d re-runs: %+v", n, b)
		}
	})
}

// An item at the per-item RUN cap may RUN again once its PR merged or a person
// acted on it (#564).
func TestSpentRunBudgetRefreshes(t *testing.T) {
	run := `{"decision":"RUN","run":{"workflow":"check.yml","ref":"main","dispatch":true},"rationale":"Measure it.","evidence":[{"kind":"file","ref":".github/workflows/check.yml","claim":"the workflow"}]}`
	setup := func(t *testing.T) *rig {
		r := withDecider(newRig(t, "auto-merge", "WORKER_PARTIAL=1", "DECISION_JSON="+run))
		dir := filepath.Join(t.TempDir(), "wf")
		sh(t, filepath.Dir(dir), "git", "clone", "-q", r.remote, dir)
		os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755)
		os.WriteFile(filepath.Join(dir, ".github", "workflows", "check.yml"), []byte("on:\n  workflow_dispatch:\njobs: {}\n"), 0o644)
		sh(t, dir, "git", "add", ".")
		sh(t, dir, "git", "-c", "user.name=h", "-c", "user.email=h@h", "commit", "-qm", "wf")
		sh(t, dir, "git", "push", "-q", "origin", "main")
		return r
	}
	dispatched := func(t *testing.T, r *rig) {
		t.Helper()
		b := r.bead(t, 7)
		if b.Plumb == "" || b.RunsTotal != 1 ||
			!strings.Contains(strings.Join(r.fk.writes, "\n"), "POST /actions/workflows/check.yml/dispatches") {
			t.Fatalf("the RUN was not dispatched: %+v", b)
		}
	}
	parked := func(t *testing.T, r *rig, labels ...Label) {
		t.Helper()
		r.fk.issues[7] = &Issue{Number: 7, Title: "Measure it", Body: "x", Labels: []Label{{"hive/actionable"}}}
		r.tick(t)
		b := r.bead(t, 7)
		r.fk.issues[7].Labels = append([]Label{{"hive/actionable"}}, labels...)
		b.Stage, b.Escalated, b.PR, b.Plumb, b.DecideWhy, b.LastError = StNeedsHuman, true, 0, "", "", "stuck"
		b.Decisions, b.RunsUsed, b.RunsTotal, b.BackoffUntil = 0, 0, maxRunAttempts, 0
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
		r.a.store.db.Exec(`UPDATE beads SET stage_since = ? WHERE id = ?`, time.Now().Add(-time.Hour).Unix(), b.ID)
	}

	merged := func(t *testing.T, r *rig) *Bead {
		t.Helper()
		g := nextPartGrace
		t.Cleanup(func() { nextPartGrace = g })
		nextPartGrace = 0
		approvedPR(t, r)
		for i := 0; i < 4 && r.bead(t, 7).Stage != StMerged; i++ {
			r.tick(t)
		}
		b := r.bead(t, 7)
		if b.Stage != StMerged {
			t.Fatalf("not merged: %+v", b)
		}
		return b
	}

	t.Run("merged PR", func(t *testing.T) {
		r := setup(t)
		b := merged(t, r)
		b.RunsTotal = maxRunAttempts
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 3 && r.bead(t, 7).Plumb == ""; i++ {
			r.clearBackoff(t)
			r.tick(t)
		}
		dispatched(t, r)
	})
	t.Run("merged PR with open findings", func(t *testing.T) {
		r := setup(t)
		b := merged(t, r)
		b.Verdict, b.ReviewSHA, b.VerdictBody, b.RunsTotal = "REQUEST_CHANGES", b.HeadSHA, openFinding, maxRunAttempts
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 3 && r.bead(t, 7).Stage == StMerged; i++ {
			r.clearBackoff(t)
			r.tick(t)
		}
		if b = r.bead(t, 7); b.MergedFindings == "" || b.RunsTotal != 0 {
			t.Fatalf("the next round keeps the spent RUN total: %+v", b)
		}
	})
	// The PR of an item that is parked for something else never reaches
	// continueAfterMerge: the ruling takes it off.
	for _, tc := range []struct {
		name   string
		probe  *DoneProbe
		rounds int
	}{
		{name: "merged while parked, operator retry"},
		{name: "merged while parked, done probe", probe: &DoneProbe{Kind: probePRMerged, Repo: "o/r", Number: 41}},
		{name: "merged while parked, merge bound reached", probe: &DoneProbe{Kind: probePRMerged, Repo: "o/r", Number: 41}, rounds: maxMergedOpenRounds},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := setup(t)
			pr := approvedPR(t, r)
			b := r.bead(t, 7)
			b.RunsTotal, b.MergedOpenRounds = maxRunAttempts, tc.rounds
			r.a.gov.setProbe(b, tc.probe, whoOperator)
			r.a.gov.escalateWith(context.Background(), b, whoOperator, deciderEscalated+"no RUNs left", nil, false)
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
			ownerMergesPR(t, r, pr)
			r.a.cfg.Agents["judge"].Env["DECISION_JSON"] = run
			if tc.probe == nil {
				parkedFor(t, r, 2*operatorRetryAfter)
			} else {
				parkedFor(t, r, 3*time.Hour)
				r.setPR(func() {
					r.fk.prs[41] = &fakePR{PRState: PRState{PR: PR{Number: 41}, State: "closed", Merged: true}}
				})
				probeDue(t, r)
			}
			for i := 0; i < 5 && r.bead(t, 7).Plumb == "" && !strings.Contains(r.bead(t, 7).LastError, "total RUNs"); i++ {
				r.look(t)
			}
			if tc.rounds == 0 {
				dispatched(t, r)
			} else if b = r.bead(t, 7); b.PR != 0 || b.Plumb != "" || b.RunsTotal != maxRunAttempts {
				t.Fatalf("a merge past the bound refreshed the RUN total: %+v", b)
			}
		})
	}
	t.Run("merged PR replaced by another", func(t *testing.T) {
		r := setup(t)
		pr := approvedPR(t, r)
		r.setPR(func() { pr.Merged, pr.State = true, "closed" })
		b := r.bead(t, 7)
		b.RunsUsed, b.RunsTotal = maxRuns, maxRunAttempts
		if err := leavePR(context.Background(), r.a.gov.forge, b, pr.Number+1); err != nil {
			t.Fatal(err)
		}
		if b.RunsUsed != 0 || b.RunsTotal != 0 || b.MergedOpenRounds != 1 {
			t.Fatalf("the merged PR left the spent RUN total: %+v", b)
		}
	})
	t.Run("maintainer answer", func(t *testing.T) {
		r := setup(t)
		r.a.cfg.Governor.Maintainer = "boss"
		parked(t, r, Label{r.a.cfg.Labels.NeedsHuman})
		r.says(t, "boss", "OWNER", "Measure it again.")
		r.tick(t)
		dispatched(t, r)
	})
	t.Run("park label removed", func(t *testing.T) {
		r := setup(t)
		parked(t, r)
		r.tick(t)
		dispatched(t, r)
	})
}
