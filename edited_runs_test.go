package main

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	gateWF      = "on:\n  pull_request:\n    types: [opened, synchronize, edited]\njobs: {}\n"
	gateWFPaths = "on:\n  pull_request:\n    types: [opened, synchronize, edited]\n    paths: [docs/**]\njobs: {}\n"
	described   = `{"summary":"Corrected the text.","description":"Appends a line. Proven on this head."}`
)

func editedRig(t *testing.T, wf, script, answer string) (*rig, *fakePR) {
	t.Helper()
	r := newRig(t, "auto-merge")
	setWorkflows(t, r, "main", map[string]string{"gate.yml": wf})
	pr := approvedPR(t, r)
	r.setGateRun(pr, 5, "completed", "failure")
	conflictWorker(t, r, "", "")
	r.a.cfg.Agents["conflict"].Cmd = []string{"sh", "-c", "cat >/dev/null\n" + script + "\ncat <<'END'\n" + answer + "\nEND"}
	b := r.bead(t, 7)
	b.Stage, b.CIHandledSHA, b.BackoffUntil = StPROpen, "", 0
	b.Direction, b.DirectionPending = "Correct the description.", true
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	return r, pr
}

func (r *rig) setGateRun(pr *fakePR, id int64, status, conclusion string) {
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	r.fk.runs = append(r.fk.runs, WorkflowRun{ID: id, Status: status, Conclusion: conclusion, HeadSHA: pr.Head.SHA, Event: "pull_request"})
	if status == "completed" {
		r.fk.checkRuns = map[string][]CheckRun{pr.Head.SHA: {{ID: id, Name: "gate", Status: status, Conclusion: conclusion}}}
	}
}

func (r *rig) ageEdit(t *testing.T, d time.Duration) {
	t.Helper()
	b := r.bead(t, 7)
	w := b.editedAt(b.HeadSHA)
	if w == nil {
		t.Fatalf("waits for no run of the edit: %+v", b)
	}
	if _, err := r.a.store.db.Exec(`UPDATE beads SET backoff_until = 0, edit_wait = json_set(edit_wait, '$.at', ?)`, w.At-int64(d.Seconds())); err != nil {
		t.Fatal(err)
	}
}

func (r *rig) idles(t *testing.T, when string) {
	t.Helper()
	workers, reviews := roleRuns(t, r, "worker"), roleRuns(t, r, "reviewer")
	r.clearBackoff(t)
	r.tick(t)
	b := r.bead(t, 7)
	if roleRuns(t, r, "worker") != workers || roleRuns(t, r, "reviewer") != reviews || b.Stage != StPROpen || b.DecideWhy != "" {
		t.Fatalf("%s: acted on the check that read the old description: %+v", when, b)
	}
}

func TestEditWaitsForItsOwnRun(t *testing.T) {
	for _, old := range []string{"failure", "success"} {
		t.Run("old gate "+old, func(t *testing.T) {
			r, pr := editedRig(t, gateWF, ":", described)
			r.fk.runs = nil
			r.setGateRun(pr, 5, "completed", old)
			r.tick(t)
			if !strings.Contains(pr.Body, "Proven on this head.") {
				t.Fatalf("not edited:\n%s", pr.Body)
			}
			r.idles(t, "no run yet, after the delay")
			r.setGateRun(pr, 9, "in_progress", "")
			r.idles(t, "the run has no result yet")
			r.fk.runs = r.fk.runs[:1]
			r.setGateRun(pr, 9, "completed", "success")
			r.clearBackoff(t)
			r.tick(t)
			r.tick(t)
			if b := r.bead(t, 7); b.EditWait != "" || b.Verdict != "APPROVE" || b.ReviewSHA != pr.Head.SHA {
				t.Fatalf("not reviewed after the run: %+v", b)
			}
		})
	}
}

func TestEditWhoseRunNeverStarts(t *testing.T) {
	r, _ := editedRig(t, gateWF, ":", described)
	r.tick(t)
	r.ageEdit(t, editedStart+time.Minute)
	r.tick(t)
	if b := r.bead(t, 7); !b.Escalated || !strings.Contains(b.LastError, "no run of gate.yml") || b.EditWait != "" {
		t.Fatalf("the old result was used, or nobody was told: %+v", b)
	}
}

func TestEditWhoseWorkflowSkipsThePR(t *testing.T) {
	r, pr := editedRig(t, gateWFPaths, ":", described)
	r.fk.runs = nil
	r.fk.checkRuns[pr.Head.SHA][0].Conclusion = "success"
	r.tick(t)
	r.idles(t, "the path filter may still match")
	r.ageEdit(t, editedStart+time.Minute)
	r.tick(t)
	r.tick(t)
	if b := r.bead(t, 7); b.Escalated || b.Verdict != "APPROVE" {
		t.Fatalf("held by a workflow that its paths filter keeps off the PR: %+v", b)
	}
}

func TestEditOfAConflictingPRDoesNotWait(t *testing.T) {
	r, _ := editedRig(t, gateWF, ":", described)
	r.tick(t)
	r.fk.conflict = true
	r.clearBackoff(t)
	r.tick(t)
	if b := r.bead(t, 7); b.EditWait != "" {
		t.Fatalf("GitHub starts no run on a conflicting PR: %+v", b)
	}
}

func TestEditWhoseRunIsStuckIsCleared(t *testing.T) {
	r, pr := editedRig(t, gateWF, ":", described)
	r.tick(t)
	r.setGateRun(pr, 9, "queued", "")
	r.fk.checkRuns[pr.Head.SHA] = append(r.fk.checkRuns[pr.Head.SHA], CheckRun{ID: 9, Name: "gate", Status: "queued",
		StartedAt: time.Now().Add(-2 * requiredGrace).UTC().Format(time.RFC3339), DetailsURL: "https://github.com/o/r/actions/runs/9/job/1"})
	r.idles(t, "stuck")
	if r.wrote("POST /actions/runs/9/cancel") != 1 {
		t.Fatalf("the stuck run was not cancelled: %v", r.fk.writes)
	}
	c := &r.fk.checkRuns[pr.Head.SHA][1]
	c.Status, c.Conclusion = "completed", "cancelled"
	r.idles(t, "cancelled")
	if r.wrote("POST /actions/runs/9/rerun-failed-jobs") != 1 || r.bead(t, 7).EditWait == "" {
		t.Fatalf("the cancelled run was not repeated: %v", r.fk.writes)
	}
}

func TestOneEditPerRoundAndBeforeThePush(t *testing.T) {
	for name, script := range map[string]string{"with a commit": "echo more >> README.md", "without a commit": ":"} {
		t.Run(name, func(t *testing.T) {
			r, pr := editedRig(t, gateWF, script, strings.Replace(described, "}", `,"partial":true}`, 1))
			head := func() string { return strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)) }
			old, edits := head(), 0
			r.fk.onEdit = func() {
				if edits++; head() != old {
					t.Error("edited after the push: the push's checks read the old description")
				}
			}
			r.tick(t)
			if edits != 1 || !strings.HasPrefix(pr.Body, "Refs #7\n\nAppends a line.") {
				t.Fatalf("%d edits, body\n%s", edits, pr.Body)
			}
			if b := r.bead(t, 7); (head() != old) != (b.EditWait == "") {
				t.Fatalf("wrong head to wait on: %+v", b)
			}
		})
	}
}

func TestRefusedPushKeepsTheOldDescription(t *testing.T) {
	r, pr := editedRig(t, gateWF, "echo more >> README.md", described)
	old := pr.Body
	if err := os.WriteFile(filepath.Join(r.remote, "hooks", "pre-receive"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	r.tick(t)
	if b := r.bead(t, 7); pr.Body != old || r.wrote("PATCH /pulls/") != 2 || !b.DirectionPending {
		t.Fatalf("describes a change that was not pushed: %+v\n%s", b, pr.Body)
	}
}

func TestEditedTriggers(t *testing.T) {
	const pull, target = "pull_request", "pull_request_target"
	for name, tc := range map[string]struct {
		src  string
		want map[string]bool
	}{
		"default types":    {"on:\n  pull_request:\n  issues:\n    types: [edited]\njobs: {}", nil},
		"short forms":      {"on: [push, pull_request]\njobs: {}", nil},
		"flow list":        {"on:\n  pull_request:\n    types: [opened, edited]\n", map[string]bool{pull: false}},
		"long flow list":   {"on:\n  pull_request:\n    types: [opened,\n      edited]\n", map[string]bool{pull: false}},
		"block list, CRLF": {"on:\r\n  pull_request:\r\n    types:\r\n      - opened # x\r\n      - \"edited\"\r\n    branches: [main]\r\n", map[string]bool{pull: true}},
		"flat block list":  {"'on':\n  pull_request_target:\n    types:\n    - edited\n    paths-ignore: [x]\n", map[string]bool{target: true}},
		"flow map":         {"on: {push: {}, pull_request: {types: [edited]}, issues: {types: [opened]}}\njobs: {}", map[string]bool{pull: false}},
		"other event":      {"on: {pull_request: {types: [opened]}, issues: {types: [edited]}}\n", nil},
		"both, scalar":     {"on:\n  pull_request_target:\n    types: edited\n  pull_request:\n    branches: [a]\n    types: edited\n", map[string]bool{pull: true, target: false}},
		"commented out":    {"on:\n  pull_request:\n    # types: [edited]\n", nil},
		"in a job":         {"on:\n  push:\njobs:\n  pull_request:\n    types: [edited]\n", nil},
	} {
		if got := editedTriggers(tc.src); !maps.Equal(got, tc.want) {
			t.Errorf("%s: got %v, want %v", name, got, tc.want)
		}
	}
}
