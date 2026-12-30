package main

import (
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	gateWF      = "on:\n  pull_request:\n    types: [opened, synchronize, edited]\njobs: {}\n"
	gateWFPaths = "on:\n  pull_request:\n    types: [opened, synchronize, edited]\n    paths: [docs/**]\njobs: {}\n"
	labeledWF   = "on:\n  pull_request:\n    types: [synchronize, labeled, edited]\njobs: {}\n"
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
	r.clearBackoff(t)
	r.tick(t)
	r.tick(t)
	if b := r.bead(t, 7); b.Escalated || b.EditWait != "" || b.Verdict != "APPROVE" {
		t.Fatalf("held by a workflow that its paths filter keeps off the PR: %+v", b)
	}
}

func TestEditWhoseFilteredRunIsLate(t *testing.T) {
	for name, filter := range map[string]string{
		"paths match":       "paths: [README.md]",
		"branches match":    "branches: [ma*]",
		"filter not parsed": "paths: *shared",
	} {
		t.Run(name, func(t *testing.T) {
			r, pr := editedRig(t, strings.Replace(gateWFPaths, "paths: [docs/**]", filter, 1), ":", described)
			r.fk.runs = nil
			r.fk.checkRuns[pr.Head.SHA][0].Conclusion = "success"
			r.tick(t)
			r.idles(t, "no run yet")
			reviews := roleRuns(t, r, "reviewer")
			r.ageEdit(t, editedStart+time.Minute)
			r.tick(t)
			r.setGateRun(pr, 9, "in_progress", "")
			r.tick(t)
			if b := r.bead(t, 7); !b.Escalated || !strings.Contains(b.LastError, "no run of gate.yml") || roleRuns(t, r, "reviewer") != reviews {
				t.Fatalf("a late run was taken for a run that the filter skips: %+v", b)
			}
		})
	}
}

func TestEditIsNotMixedUpWithAnEarlierEvent(t *testing.T) {
	event := func(name string) func(*rig, *fakePR) {
		return func(r *rig, pr *fakePR) {
			r.fk.events = map[int][]map[string]any{pr.Number: {{"event": name, "created_at": time.Now().UTC().Format(time.RFC3339)}}}
		}
	}
	for name, tc := range map[string]struct {
		wf      string
		earlier func(*rig, *fakePR)
	}{
		"push": {gateWF, func(r *rig, _ *fakePR) { r.fk.runs = nil }},
		"body edit": {gateWF, func(r *rig, pr *fakePR) {
			r.fk.bodyEdits = map[int][]time.Time{pr.Number: {pr.CreatedAt, time.Now()}}
		}},
		"title edit":     {gateWF, event("renamed")},
		"label":          {labeledWF, event("labeled")},
		"history unread": {gateWF, func(r *rig, _ *fakePR) { r.fk.editsLost = true }},
	} {
		for _, second := range []string{"", "failure", "success"} {
			t.Run(name+", then "+second, func(t *testing.T) {
				r, pr := editedRig(t, tc.wf, ":", described)
				tc.earlier(r, pr)
				r.tick(t)
				r.setGateRun(pr, 9, "completed", "success")
				r.idles(t, "the only new run may be about the earlier event")
				if second != "" {
					r.setGateRun(pr, 10, "completed", second)
				}
				if second == "success" && name != "history unread" {
					r.clearBackoff(t)
					r.tick(t)
					r.tick(t)
					if b := r.bead(t, 7); b.Verdict != "APPROVE" {
						t.Fatalf("both runs passed, so the edit's run passed: %+v", b)
					}
					return
				}
				r.idles(t, "one of the new runs may be about the earlier event")
				r.ageEdit(t, editedStart+time.Minute)
				r.tick(t)
				if b := r.bead(t, 7); !b.Escalated || !strings.Contains(b.LastError, "cannot tell") {
					t.Fatalf("a run of an earlier event was used: %+v", b)
				}
			})
		}
	}
}

func TestEditIsNotHeldByARunFromBeforeIt(t *testing.T) {
	for _, status := range []string{"queued", "in_progress"} {
		t.Run(status, func(t *testing.T) {
			r, pr := editedRig(t, gateWF, ":", described)
			r.fk.runs = nil
			r.setGateRun(pr, 5, status, "")
			r.tick(t)
			r.idles(t, "only the run from before the edit")
			if b := r.bead(t, 7); b.editedAt(pr.Head.SHA) == nil {
				t.Fatalf("a run from before the edit ended the wait: %+v", b)
			}
			r.setGateRun(pr, 9, "completed", "success")
			r.clearBackoff(t)
			r.tick(t)
			if b := r.bead(t, 7); len(b.editWait().Runs) != 0 || b.Escalated {
				t.Fatalf("held by the run from before the edit: %+v", b)
			}
		})
	}
}

func TestEditAfterAnEventBetweenCommitAndPush(t *testing.T) {
	r, pr := editedRig(t, labeledWF, ":", described)
	sec, err := strconv.ParseInt(strings.TrimSpace(sh(t, r.remote, "git", "show", "-s", "--format=%ct", pr.Head.SHA)), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	// The label's own run is on the head from before the push; run 5 is the push's.
	r.fk.runs = append(r.fk.runs, WorkflowRun{ID: 4, Status: "completed", Conclusion: "success", HeadSHA: parents(t, r.remote, pr.Head.Ref)[0], Event: "pull_request"})
	r.fk.events = map[int][]map[string]any{pr.Number: {{"event": "labeled", "created_at": time.Unix(sec+1, 0).UTC().Format(time.RFC3339)}}}
	r.tick(t)
	r.setGateRun(pr, 9, "completed", "success")
	r.idles(t, "one new run, and the label may have started it")
	r.ageEdit(t, editedStart+time.Minute)
	r.tick(t)
	if b := r.bead(t, 7); !b.Escalated || !strings.Contains(b.LastError, "cannot tell") {
		t.Fatalf("a run that may be about the label was used: %+v", b)
	}
}

// The first edit goes out with a push: of the worker's commit, or of the base
// merge alone. A later edit on the new head must not count it again.
func TestEditAfterAPushedEdit(t *testing.T) {
	for name, script := range map[string]string{"with a commit": "echo more >> README.md", "with the base merge alone": ":"} {
		t.Run(name, func(t *testing.T) {
			r, pr := editedRig(t, gateWF, script, described)
			if script == ":" {
				r.pushToMain(t, "OTHER.md", "a line someone else landed")
			}
			old := pr.Head.SHA
			r.tick(t)
			r.fk.syncHeads(t, r.remote, "")
			if pr.Head.SHA == old {
				t.Fatal("the round pushed nothing")
			}
			r.setGateRun(pr, 9, "completed", "success")
			r.a.cfg.Agents["conflict"].Cmd = []string{"sh", "-c", "cat >/dev/null; echo '" + strings.Replace(described, "Appends", "Adds", 1) + "'"}
			for _, id := range []int64{12, 15} {
				b := r.bead(t, 7)
				b.Stage, b.Direction, b.DirectionPending = StPROpen, "Correct it again.", true
				if err := r.a.store.Save(b); err != nil {
					t.Fatal(err)
				}
				r.clearBackoff(t)
				r.tick(t)
				r.idles(t, "no run of this edit")
				r.setGateRun(pr, id, "completed", "success")
				r.clearBackoff(t)
				r.tick(t)
				r.tick(t)
				if b := r.bead(t, 7); b.Verdict != "APPROVE" || b.ReviewSHA != pr.Head.SHA {
					t.Fatalf("an edit before the push, or one that has its run, counts as owed: %+v", b)
				}
				r.a.cfg.Agents["conflict"].Cmd[2] = strings.Replace(r.a.cfg.Agents["conflict"].Cmd[2], "Adds", "Writes", 1)
			}
		})
	}
}

func TestEditOfAConflictingPRWaitsForTargetRuns(t *testing.T) {
	r, pr := editedRig(t, strings.Replace(gateWF, "pull_request:", "pull_request_target:", 1), ":", described)
	r.fk.runs[0].Event = "pull_request_target"
	r.tick(t)
	r.fk.conflict = true
	r.idles(t, "GitHub starts pull_request_target runs on a conflicting PR")
	if b := r.bead(t, 7); b.editedAt(pr.Head.SHA) == nil {
		t.Fatalf("the wait was dropped: %+v", b)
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
			if b := r.bead(t, 7); (head() != old) != (b.editedAt(b.HeadSHA) == nil) {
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

func TestEditOfTheTitleWaitsForItsOwnRun(t *testing.T) {
	for name, tc := range map[string]struct{ script, answer string }{
		"title and text, no commit": {":", `{"summary":"The new text.","title":"docs: new","edit_pr":true}`},
		"title and text, commit":    {"echo more >> README.md", `{"summary":"The new text.","title":"docs: new","edit_pr":true}`},
		"title only":                {":", `{"summary":"Appended a line.","title":"docs: new","edit_pr":true}`},
	} {
		t.Run(name, func(t *testing.T) {
			r, pr := editedRig(t, gateWF, tc.script, tc.answer)
			r.tick(t)
			if tc.script != ":" {
				r.fk.syncHeads(t, r.remote, "")
				r.setGateRun(pr, 7, "completed", "success")
				b := r.bead(t, 7)
				if b.editWait().Renames != 1 {
					t.Fatalf("the title edit before the push is not remembered: %+v", b)
				}
				r.a.cfg.Agents["conflict"].Cmd[2] = strings.NewReplacer("echo more >> README.md", ":", "docs: new", "docs: newer").Replace(r.a.cfg.Agents["conflict"].Cmd[2])
				b.Stage, b.Direction, b.DirectionPending = StPROpen, "Correct it again.", true
				if err := r.a.store.Save(b); err != nil {
					t.Fatal(err)
				}
				r.clearBackoff(t)
				r.tick(t)
			}
			if !strings.HasPrefix(pr.Title, "docs: new") {
				t.Fatalf("not edited: %q", pr.Title)
			}
			r.idles(t, "no run of this edit")
			r.setGateRun(pr, 9, "completed", "success")
			r.clearBackoff(t)
			r.tick(t)
			r.tick(t)
			if b := r.bead(t, 7); b.Verdict != "APPROVE" || b.ReviewSHA != pr.Head.SHA {
				t.Fatalf("its own new title counts as an earlier event: %+v", b)
			}
		})
	}
}

// Without a types list, GitHub starts pull_request and pull_request_target runs only for opened,
// synchronize and reopened, not for edited: a wait on such a workflow would never end.
// https://docs.github.com/en/actions/reference/workflows-and-actions/events-that-trigger-workflows#pull_request
func TestEditedTriggers(t *testing.T) {
	const pull, target = "pull_request", "pull_request_target"
	for name, tc := range map[string]struct {
		src  string
		want map[string]string
	}{
		"default types":    {"on:\n  pull_request:\n  issues:\n    types: [edited]\njobs: {}", nil},
		"short forms":      {"on: [push, pull_request]\njobs: {}", nil},
		"scalar form":      {"on: pull_request\njobs: {}", nil},
		"block list form":  {"on:\n  - pull_request\n  - pull_request_target\njobs: {}", nil},
		"default, target":  {"on:\n  pull_request_target:\n    branches: [main]\njobs: {}", nil},
		"flow list":        {"on:\n  pull_request:\n    types: [opened, edited]\n", map[string]string{pull: "opened edited"}},
		"long flow list":   {"on:\n  pull_request:\n    types: [opened,\n      edited]\n", map[string]string{pull: "opened edited"}},
		"block list, CRLF": {"on:\r\n  pull_request:\r\n    types:\r\n      - opened # x\r\n      - \"edited\"\r\n    branches: [main]\r\n", map[string]string{pull: "opened edited"}},
		"flat block list":  {"'on':\n  pull_request_target:\n    types:\n    - edited\n    paths-ignore: [x]\n", map[string]string{target: "edited"}},
		"flow map":         {"on: {push: {}, pull_request: {types: [edited]}, issues: {types: [opened]}}\njobs: {}", map[string]string{pull: "edited"}},
		"other event":      {"on: {pull_request: {types: [opened]}, issues: {types: [edited]}}\n", nil},
		"both, scalar":     {"on:\n  pull_request_target:\n    types: edited\n  pull_request:\n    branches: [a]\n    types: edited\n", map[string]string{pull: "edited", target: "edited"}},
		"commented out":    {"on:\n  pull_request:\n    # types: [edited]\n", nil},
		"in a job":         {"on:\n  push:\njobs:\n  pull_request:\n    types: [edited]\n", nil},
		"alias":            {"on:\n  pull_request: *shared\n", map[string]string{pull: ""}},
		"alias of types":   {"on:\n  pull_request:\n    types: *shared\n", map[string]string{pull: ""}},
	} {
		got := map[string]string{}
		for event, tr := range editedTriggers(tc.src) {
			got[event] = strings.Join(tr.types, " ")
		}
		if !maps.Equal(got, tc.want) {
			t.Errorf("%s: got %v, want %v", name, got, tc.want)
		}
	}
}

func TestFilterExcludes(t *testing.T) {
	files := []string{"README.md", "docs/a/b.md", "src/x.go"}
	for conf, want := range map[string]bool{
		"":                                                 false,
		"branches: [main]":                                 false,
		"branches: main":                                   false,
		"branches: ['release/**']":                         true,
		"branches:\n  - dev\n  - 'v[0-9]+'":                true,
		"branches:\n  - '**'\n  - '!main'":                 true,
		"branches: ['!main', '**']":                        false,
		"branches: ['!main']":                              false,
		"branches-ignore: [ma?in]":                         true,
		"branches-ignore: [dev]":                           false,
		"paths: ['*.go']":                                  true,
		"paths: ['**.go']":                                 false,
		"paths: ['**/x.go', web/**]":                       false,
		"paths: ['**/README.md']":                          false,
		"paths: ['docs/*']":                                true,
		"paths: ['docs/**/*.md']":                          false,
		"paths: [web/**, '!web/x']":                        true,
		"paths: ['src/**', '!src/x.go']":                   true,
		"paths: [READMEXmd]":                               true,
		"paths: [README.md":                                false,
		"paths: *shared":                                   false,
		"paths:\n  - *shared":                              false,
		"paths: ['a[']":                                    false,
		"paths: [\"a\\tb\"]":                               false,
		"paths-ignore: ['docs/**', '*.md']":                false,
		"paths-ignore: ['docs/**', '*.md', 'src/**']":      true,
		"paths-ignore:\n- docs/**\n- '*'\ntypes: [edited]": false,
		"branches: [dev]\npaths: *shared":                  true,
		"branches: [main]\npaths: [web/**]":                true,
		"{types: [edited], paths: [web/**]}":               true,
		"{paths: web/**, types: [edited]}":                 true,
	} {
		if got := filterExcludes(conf, "main", files); got != want {
			t.Errorf("%q: excluded %v, want %v", conf, got, want)
		}
	}
	// In a GitHub filter "?" is zero or one, and "+" one or more, of the preceding character; "?" is
	// not a wildcard for one character. What GitHub does not document must never exclude the PR.
	// https://docs.github.com/en/actions/reference/workflows-and-actions/workflow-syntax#filter-pattern-cheat-sheet
	for pattern, want := range map[string]bool{
		`m?in`:        true,
		`mai?n`:       false,
		`mainx?`:      false,
		`ma+in`:       false,
		`main+x`:      true,
		`[a-m]ain`:    false,
		`[a-l]ain`:    true,
		`[lm]?[a-z]+`: false,
		`main\+`:      true,
		`\*main`:      true,
		`mai\n`:       false,
		`ma\sn`:       false,
		`[*]ain`:      false,
		`[^x]ain`:     false,
		`[A-z]x`:      false,
		`x+?main`:     false,
		`x]`:          false,
		`?x`:          false,
	} {
		if got := filterExcludes("branches: ['"+pattern+"']", "main", files); got != want {
			t.Errorf("branch pattern %q: excluded %v, want %v", pattern, got, want)
		}
	}
	if filterExcludes("paths: [web/**]", "main", nil) {
		t.Error("excluded although the changed files are not known")
	}
}
