package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFixNoChangeParksForDecider(t *testing.T) {
	plog := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", "PROMPT_LOG="+plog))
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	pr := r.fk.onlyPR()
	r.fk.checks[pr.Head.SHA] = "failure"
	r.a.cfg.Agents["fake"].Env["WORKER_NOCHANGE"] = "1"
	marker := filepath.Join(t.TempDir(), "second-ran")
	second := *r.a.cfg.Agents["fake"]
	second.Name = "second"
	r.a.cfg.Agents["second"] = &second
	r.a.cfg.Agents["fake"].Cmd = []string{"sh", "-c", "cat >/dev/null; touch " + marker + `; echo more >> README.md; echo '{"summary":"x"}'`}
	r.a.cfg.Roles.Worker = []string{"fake", "second"}
	b := r.bead(t, 7)
	b.BackoffUntil, b.CIHandledSHA = 0, "none"
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.tick(t)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("fallback worker ran after a no-change fix round")
	}
	b = r.bead(t, 7)
	if b.Retries != 1 || !strings.Contains(b.LastError, "A or B?") {
		t.Fatalf("worker's reason not kept: %+v", b)
	}
	r.clearBackoff(t)
	r.tick(t)
	b = r.bead(t, 7)
	p, _ := os.ReadFile(plog)
	if b.Decisions != 1 || b.Direction == "" || !strings.Contains(string(p), "A or B?") || !strings.Contains(string(p), "(last feedback: ci)") {
		t.Fatalf("decider not asked at once with the worker's reason: %+v", b)
	}
	b.Stage, b.HeadSHA, b.DecideWhy = StPROpen, "old", ""
	b.LastError = errNoChange.Error()
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.fk.checks[pr.Head.SHA] = "success"
	r.tick(t)
	if b := r.bead(t, 7); strings.Contains(b.LastError, errNoChange.Error()) {
		t.Fatalf("stale no-change kept: %q", b.LastError)
	}
}

func TestMalformedNoChangeReportGetsOneRetry(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_COUNT", "0")
	plog := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", "PROMPT_LOG="+plog))
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	agent := filepath.Join(t.TempDir(), "worker.sh")
	script := `#!/bin/sh
p=$(cat)
printf '%s\n=====\n' "$p" >> "$PROMPT_LOG"
case "$p" in
*"previous response was a malformed no-change report"*)
  echo "implemented change" >> README.md
  echo '{"summary":"Implemented the requested change."}'
  ;;
*)
  printf '%s\n' '{"summary":"## Inline reply from the notification\n\nRemoves stale retry logic."}'
  ;;
esac
`
	if err := os.WriteFile(agent, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	r.a.cfg.Agents["fake"].Cmd = []string{agent}

	r.tick(t)
	b := r.bead(t, 7)
	if b.Stage == StNeedsHuman || b.Decisions != 0 {
		t.Fatalf("malformed report was sent to the decider: %+v", b)
	}

	r.clearBackoff(t)
	r.tick(t)
	b = r.bead(t, 7)
	if pr := r.fk.onlyPR(); pr == nil || b.PR == 0 || b.Decisions != 0 {
		t.Fatalf("corrective retry did not publish without a ruling: bead=%+v pr=%+v", b, pr)
	}
	prompts, err := os.ReadFile(plog)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(prompts), "previous response was a malformed no-change report") {
		t.Fatalf("retry prompt did not require a change or structured reason:\n%s", prompts)
	}
	if got := strings.Count(string(prompts), "=====\n"); got != 2 {
		t.Fatalf("worker got %d prompts, want exactly one retry (2 total):\n%s", got, prompts)
	}
}

func TestMalformedFixNoChangeGetsOneRetry(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_COUNT", "0")
	plog := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", "PROMPT_LOG="+plog))
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	pr := r.fk.onlyPR()
	r.fk.checks[pr.Head.SHA] = "failure"
	baseSHA := pr.Head.SHA
	agent := filepath.Join(t.TempDir(), "worker.sh")
	script := `#!/bin/sh
p=$(cat)
printf '%s\n=====\n' "$p" >> "$PROMPT_LOG"
case "$p" in
*"previous response was a malformed no-change report"*)
  echo "implemented fix" >> README.md
  echo '{"summary":"Implemented the requested fix."}'
  ;;
*)
  echo '{"summary":"Puts four real documents on trial."}'
  ;;
esac
`
	if err := os.WriteFile(agent, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	r.a.cfg.Agents["fake"].Cmd = []string{agent}
	b := r.bead(t, 7)
	b.BackoffUntil, b.CIHandledSHA = 0, "none"
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}

	r.tick(t)
	b = r.bead(t, 7)
	if b.Stage == StNeedsHuman || b.Decisions != 0 {
		t.Fatalf("malformed fix report was sent to the decider: %+v", b)
	}
	r.clearBackoff(t)
	r.tick(t)
	b = r.bead(t, 7)
	if b.Decisions != 0 || b.HeadSHA == baseSHA {
		t.Fatalf("fix retry did not publish without a ruling: bead=%+v pr=%+v", b, r.fk.onlyPR())
	}
	prompts, err := os.ReadFile(plog)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(prompts), "=====\n"); got != 3 || !strings.Contains(string(prompts), "previous response was a malformed no-change report") {
		t.Fatalf("fix retry prompt was not bounded and explicit (got %d):\n%s", got, prompts)
	}
}

func TestMalformedNoChangeSummary(t *testing.T) {
	for _, tc := range []struct {
		name, summary string
		want          bool
	}{
		{"gtk-office-suite#1395", "This PR pins LibreOffice's line breaks for the slide-3 titles in DejaVu Sans and makes three CI repairs. The repairs should let the decks render lab get past its image build and measure this deck again.", true},
		{"gtk-office-suite#1406", "Refs #1406 (stays open for tier C).", true},
		{"this change", "This change lets the render lab build its image.", true},
		{"this pull request also", "This pull request also moves the font setup.", true},
		{"closes", "Closes #12.", true},
		{"several refs", "Refs #12, #13", true},
		{"pins", "Pins the line breaks.", true},
		{"heading", "## Adds a thing", true},
		{"conventional commit", "fix(ci): build the image", true},
		{"body with headings", "The slide-3 titles broke one word early.\n\n## What changed\n\nThe line breaks follow LibreOffice.", true},
		{"body with a bold heading", "The slide-3 titles broke one word early.\n\n**Changes:**\n\nThe line breaks follow LibreOffice.", true},
		{"body with bullets", "The slide-3 titles broke one word early.\n\n- Pins the line breaks.\n- Makes three CI repairs.", true},
		{"body with a later this PR", "The slide-3 titles broke one word early.\n\nThis PR pins the line breaks.", true},
		{"body with a trailer and this PR", "The slide-3 titles now break where LibreOffice breaks them.\n\nThis PR also pins the image.\n\nCloses #12", true},
		{"bold this PR", "**This PR** pins the line breaks.", true},
		{"all-bold this PR", "**This PR pins the line breaks.**", true},
		{"this PR, then bullets", "The titles broke early.\n\nThis PR:\n\n- Updates the line breaks.\n- Fixes the image build.", true},
		{"refs another repo", "Refs tuna-os/gtk-office-suite#1406", true},
		{"closes in another repo", "Closes tuna-os/x#12.", true},
		{"closes a URL", "Closes https://github.com/tuna-os/x/issues/12", true},
		{"refs, stays open", "Refs #1406. Stays open for tier C.", true},
		{"refs, dash, stays open", "Refs #1406 — stays open for tier C.", true},
		{"two trailers", "Refs #12\nCloses #13", true},
		{"body with update bullets", "The titles broke early.\n\n- Updates the line breaks.\n- Fixes the image build.", true},
		{"body with change bullets", "The titles broke early.\n\n1. Changes the font.\n2. **Bumps** the image.", true},
		{"changes, then bullets", "The titles broke early.\n\nChanges:\n\n- Updates the line breaks.\n- Fixes the image build.", true},

		{"already implemented", "Already implemented in commit 1f7ce74 on main.", false},
		{"no code change", "No code change: tools/render-lab/baseline-real.json still marks the deck as failing.", false},
		{"made no changes", "The targeted workflow and release tests pass (34 tests). The advisory is open. I made no changes because upgrading a security-sensitive dependency is a maintainer's call.", false},
		{"question", "Unclear what is wanted: A or B?", false},
		{"question with a trailer", "Which baseline is right, A or B?\n\nRefs #12", false},
		{"options", "The issue names two designs.\n\n- Add a flag\n- Remove the check", false},
		{"no change, with headings", "I made no change.\n\n## Tests\n\nThe suite passes on this head.", false},
		{"this PR needs", "This PR needs the font package from the base image first.", false},
		{"this PR's head", "This PR's head passes the check named in the feedback.", false},
		{"this change would", "This change would break the public API.", false},
		{"trailer, then a reason", "Refs #12: the failing check is a runner outage.", false},
		{"reason that ends in refs", "The CI runner lost its disk during the build. A re-run fixes it.\n\nRefs #12", false},
		{"reason with a tests heading", "The CI runner lost its disk during the build.\n\n## Tests\n\nThe suite passes on this head.", false},
		{"blocked", "This PR adds the lab, but the run is blocked on a runner.", false},
		{"belongs elsewhere", "This change belongs in tuna-os/hive-crux, not in this repository.", false},
		{"builds cleanly", "This PR builds cleanly on this head; the failing job is a runner outage.", false},
		{"works", "This PR works as intended. The failing check lost its runner.", false},
		{"breaks the API", "This change breaks the public API, so I left the tree as it is.", false},
		{"lacks", "This PR lacks the font package; it is built in another repo.", false},
		{"duplicates", "This PR duplicates #12, which covers the same files.", false},
		{"touches only", "This PR touches only docs; the failing test is unrelated to it.", false},
		{"lags", "This branch lags main; the failing test is fixed there.", false},
		{"addresses", "This PR addresses every review comment; the red check is a flake.", false},
		{"unknown verb", "This PR mirrors the one in tuna-os/hive-crux.", false},
		{"changes only", "This PR changes only docs; the lab job reads none of them.", false},
		{"only adds", "This PR only adds docs; the lab job reads none of them.", false},
		{"makes no", "This PR makes no sense without the base image from tuna-os/images.", false},
		{"updates belong", "This change: updates belong in tuna-os/hive-crux.", false},
		{"fixes, but the check is flaky", "This PR fixes every review comment; the red check is a flake.", false},
		{"adds, but the failure is elsewhere", "This PR adds docs; the failing test is in another package.", false},
		{"removes, but left alone", "This change removes the public API, so I left the tree as it is.", false},
		{"quotes the PR", "The feedback quotes the description:\n\n> This PR removes the guard.\n\nThe guard is still in place on this head.", false},
		{"reason that ends in closes", "The CI runner lost its disk during the build. A re-run fixes it.\n\nCloses #12", false},
		{"reason that ends in fixes", "Fixing this needs a token I do not have.\n\nFixes #12", false},
		{"plain reason with a trailer", "The package mirror is down until Monday.\n\nCloses #12", false},
		{"trailer with a reason in brackets", "Refs #12 (the package mirror is down until Monday).", false},
		{"trailer that stays open for a reason", "Refs #12. Stays open because the package mirror is down.", false},
		{"changes: none", "The CI runner lost its disk during the build.\n\n## Changes\n\nNone.", false},
		{"what changed: nothing", "The CI runner lost its disk during the build.\n\n## What changed\n\nNothing.", false},
		{"changes: none, plain reason", "The package mirror is down until Monday.\n\n**Changes:**\n\n- _None_", false},
		{"changes: empty", "The package mirror is down until Monday.\n\n## Changes\n\n## Tests\n\nThe suite passes.", false},
		{"test plan", "The CI runner lost its disk during the build.\n\n## Test plan\n\nRe-run the job.", false},
		{"test plan, plain reason", "The package mirror is down until Monday.\n\n## Test plan\n\nBuild the image on Monday.", false},
		{"options as changes", "The issue names two designs and does not pick one:\n\n- Adds a flag\n- Removes the check", false},
		{"options as changes, no colon", "The issue names two designs.\n\n- Adds a flag\n- Removes the check", false},
		{"options joined by or", "The issue leaves this open.\n\n- Adds a flag, or\n- Removes the check", false},
		{"bullets about something else", "The nightly job does this on each run:\n\n- Removes the cache\n- Updates the image", false},
		{"bullets with nouns", "The rest is owned by the infra team.\n\n- Updates to the image need admin rights\n- Changes in the runner pool need a token", false},
		{"noun at line start", "The failing check is outside the diff.\n\nRemoves of the cache need admin rights.", false},
		{"one bullet", "The package mirror is down until Monday.\n\n- Removes the cache on each run", false},
		{"body with only a trailer", "The slide-3 titles now break where LibreOffice breaks them.\n\nThe image builds again.\n\nCloses #12", false},
		{"opens with a noun", "Pins in the lock file need a release of tuna-os/images first.", false},
		{"empty", "", false},
	} {
		if got := malformedNoChangeSummary(tc.summary); got != tc.want {
			t.Errorf("%s: malformedNoChangeSummary(%q) = %v, want %v", tc.name, tc.summary, got, tc.want)
		}
	}
}

func TestMalformedFixThisPRGetsOneRetry(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "failure")
	const report = "This PR pins the line breaks and makes three CI repairs."
	prompts := malformedWorker(t, r, report, report)
	for i := 0; i < 8 && len(prompts()) < 2; i++ {
		r.clearBackoff(t)
		r.tick(t)
		if b := r.bead(t, 7); b.Decisions != 0 {
			t.Fatalf("a malformed report spent a ruling: %+v", b)
		}
	}
	for i := 0; i < 3; i++ {
		r.clearBackoff(t)
		r.tick(t)
	}
	p := prompts()
	if len(p) != 2 || strings.Contains(p[0], "## Required correction") || !strings.Contains(p[1], "## Required correction") {
		t.Fatalf("%d fix rounds, want the first and one corrective retry: %+v", len(p), r.bead(t, 7))
	}
	if b := r.bead(t, 7); b.Stage != StNeedsHuman || !b.Escalated || b.Decisions != 0 || !strings.Contains(b.LastError, "after its one retry") {
		t.Fatalf("not escalated after the one retry: %+v", b)
	}
}

func TestMalformedNoChangeEchoReachesDecider(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	prompts := malformedWorker(t, r, "## Adds a thing",
		"My earlier malformed no-change report was wrong. The work is blocked: the render lab cannot run here.")
	r.tick(t)
	r.clearBackoff(t)
	r.tick(t)
	r.clearBackoff(t)
	r.tick(t)
	if b := r.bead(t, 7); b.Decisions != 1 || b.Direction == "" {
		t.Fatalf("blocked report did not reach the decider: %+v", b)
	}
	if n := len(prompts()); n != 2 {
		t.Fatalf("%d worker runs before the ruling, want 2", n)
	}
	r.tick(t)
	if p := prompts(); len(p) != 3 || strings.Contains(p[2], "## Required correction") {
		t.Fatalf("after the ruling the worker was treated as malformed (%d runs)", len(p))
	}
}

func TestMalformedNoChangeRetryIsBounded(t *testing.T) {
	for _, tc := range []struct {
		name    string
		retries int
	}{{"first try", 0}, {"at the retry cap", 2}} {
		t.Run(tc.name, func(t *testing.T) {
			r := withDecider(newRig(t, "auto-merge"))
			if tc.retries > 0 && tc.retries != r.a.cfg.Governor.MaxRetries-1 {
				t.Fatalf("max_retries is %d: the case must start one below it", r.a.cfg.Governor.MaxRetries)
			}
			r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
			prompts := malformedWorker(t, r, "## Adds a thing", "## Adds a thing")
			b, err := r.a.store.Ensure("o/r", 7, "x", "")
			if err != nil {
				t.Fatal(err)
			}
			b.Retries = tc.retries
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 6; i++ {
				r.clearBackoff(t)
				r.tick(t)
			}
			p := prompts()
			if len(p) != 2 || strings.Contains(p[0], "## Required correction") || !strings.Contains(p[1], "## Required correction") {
				t.Fatalf("%d worker runs, want the first and one corrective retry", len(p))
			}
			if b := r.bead(t, 7); b.Stage != StNeedsHuman || !b.Escalated || b.Decisions != 0 || !strings.Contains(b.LastError, "after its one retry") {
				t.Fatalf("not escalated after the one retry: %+v", b)
			}
		})
	}
}

func TestMalformedNoChangeStateMovesOn(t *testing.T) {
	malformed := fmt.Errorf("%w; %w", errNoChange, errMalformedNoChange)
	r := withDecider(newRig(t, "auto-merge"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	for _, tc := range []struct {
		from, want int
		err        error
		escalated  bool
	}{
		{0, 1, malformed, false},
		{1, 2, malformed, true},
		{2, 2, malformed, true},
		{1, 0, errNoChange, false},
		{2, 0, errNoChange, false},
		{0, 0, errors.New("crash"), false},
		{1, 2, errors.New("crash"), false},
		{2, 2, errors.New("crash"), false},
	} {
		b := &Bead{ID: "o/r#7", Repo: "o/r", Issue: 7, Stage: StActionable, MalformedNoChange: tc.from}
		r.a.gov.countMalformed(context.Background(), b, "worker", tc.err)
		if b.MalformedNoChange != tc.want || b.Escalated != tc.escalated {
			t.Errorf("%d after %q: state %d escalated %v, want %d %v", tc.from, tc.err, b.MalformedNoChange, b.Escalated, tc.want, tc.escalated)
		}
	}
}

func TestMalformedNoChangeAfterRefusedMergeGetsOneRetry(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	r.fk.required = []string{"test"}
	r.fk.runs = []WorkflowRun{{ID: 42, Status: "completed", Conclusion: "failure", Event: "pull_request", RunAttempt: 1}}
	r.fk.jobs = map[int64][]map[string]any{42: {{"id": 1, "name": "Recipe compliance", "conclusion": "failure"}}}
	r.fk.mergeRefuse = "Recipe compliance"
	approvedPR(t, r)
	r.fk.syncHeads(t, r.remote, "unlisted-cancelled")
	prompts := malformedWorker(t, r, "## Adds a thing", "## Adds a thing")
	for i := 0; i < 8 && len(prompts()) < 2; i++ {
		r.clearBackoff(t)
		r.tick(t)
		if b := r.bead(t, 7); b.Decisions != 0 {
			t.Fatalf("a malformed report spent a ruling: %+v", b)
		}
	}
	p := prompts()
	if len(p) != 2 || strings.Contains(p[0], "## Required correction") || !strings.Contains(p[1], "## Required correction") {
		t.Fatalf("%d fix rounds, want the first and one corrective retry: %+v", len(p), r.bead(t, 7))
	}
	for i := 0; i < 3; i++ {
		r.clearBackoff(t)
		r.tick(t)
	}
	if b := r.bead(t, 7); len(prompts()) != 2 || b.Stage != StNeedsHuman || !b.Escalated || b.Decisions != 0 {
		t.Fatalf("not escalated after the one retry (%d runs): %+v", len(prompts()), b)
	}
}

func TestFixPushClearsNoChange(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	pr := r.fk.onlyPR()
	r.fk.syncHeads(t, r.remote, "failure")
	b := r.bead(t, 7)
	b.BackoffUntil, b.CIHandledSHA, b.LastError = 0, "none", errNoChange.Error()
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.tick(t)
	if b := r.bead(t, 7); strings.Contains(b.LastError, errNoChange.Error()) || b.HeadSHA == pr.Head.SHA {
		t.Fatalf("fix push did not clear LastError: %+v", b)
	}
}

// directedIssueNoChange leaves issue 7, which has no PR, after a worker run that
// changed nothing under the decider's DIRECT.
func directedIssueNoChange(t *testing.T) *rig {
	t.Helper()
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "WORKER_NOCHANGE_ALWAYS=1"))
	r.pushToMain(t, ".github/workflows/lab.yml", "on:\n  workflow_dispatch:\njobs: {}")
	r.fk.issues[7] = &Issue{Number: 7, Title: "Do the thing", Body: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.clearBackoff(t)
	r.tick(t)
	if b := r.bead(t, 7); b.Decisions != 1 || b.Stage != StActionable || b.Direction == "" {
		t.Fatalf("after ruling: %+v", b)
	}
	r.tick(t)
	if b := r.bead(t, 7); b.Retries != 1 || !strings.Contains(b.LastError, errNoChange.Error()) {
		t.Fatalf("the ruling's round did not end without a change: %+v", b)
	}
	return r
}

// A decider that only answers DIRECT ends in an escalation, with no further
// worker run.
func TestNoChangeAfterRulingEscalates(t *testing.T) {
	r := directedIssueNoChange(t)
	workers := roleRuns(t, r, "worker")
	r.clearBackoff(t)
	r.tick(t)
	b := r.bead(t, 7)
	if b.Stage != StNeedsHuman || b.Escalated || b.Decisions != 1 {
		t.Fatalf("not sent to the decider first: %+v", b)
	}
	for _, want := range []string{"made no change under the decider's DIRECT ruling", "already merged in #41"} {
		if !strings.Contains(b.DecideWhy, want) {
			t.Fatalf("the decider is not told %q: %q", want, b.DecideWhy)
		}
	}
	if note := rejectedNote(b.LastError); !strings.Contains(note, "DIRECT") || !strings.Contains(note, "CLOSE_ISSUE") || strings.Contains(note, "MERGE") {
		t.Fatalf("the decider is not told why, or what to rule instead: %q", note)
	}
	for i := 0; i < 8; i++ {
		r.clearBackoff(t)
		r.tick(t)
	}
	if b := r.bead(t, 7); b.Stage != StNeedsHuman || !b.Escalated || roleRuns(t, r, "worker") != workers || roleRuns(t, r, "decider") != 1+maxDeciderRejections {
		t.Fatalf("still looping: %d worker runs, want %d; %d decider runs; %+v", roleRuns(t, r, "worker"), workers, roleRuns(t, r, "decider"), b)
	}
}

func TestNoChangeAfterDirectOnAnIssueTakesOtherRulings(t *testing.T) {
	const evidence = `"evidence":[{"kind":"file","ref":"README.md","claim":"the file"}]}`
	for _, tc := range []struct {
		name, decision string
		ok             func(r *rig, b *Bead) bool
	}{
		{"CLOSE_ISSUE", `{"decision":"CLOSE_ISSUE","rationale":"Done.",` + evidence,
			func(r *rig, b *Bead) bool { return b.Stage == StClosed }},
		{"RUN", `{"decision":"RUN","run":{"workflow":"lab.yml","ref":"main","dispatch":true},"rationale":"A run settles it.",` + evidence,
			func(r *rig, b *Bead) bool { return b.Plumb != "" && b.RunsUsed == 1 && b.DirectedNoChangeSHA == "" }},
		{"WAIT_UNTIL", `{"decision":"WAIT_UNTIL","until":"` + time.Now().Add(48*time.Hour).UTC().Format(time.RFC3339) + `","then":"look again","rationale":"Not yet.",` + evidence,
			func(r *rig, b *Bead) bool { return b.Stage == StWaiting }},
		{"ESCALATE", `{"decision":"ESCALATE","who":"operator","rationale":"Run it on the lab host.",` + evidence,
			func(r *rig, b *Bead) bool {
				return b.Escalated && strings.Contains(b.LastError, "Run it on the lab host.")
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := directedIssueNoChange(t)
			r.a.cfg.Agents["judge"].Env["DECISION_JSON"] = tc.decision
			r.clearBackoff(t)
			r.tick(t)
			if b := r.bead(t, 7); !tc.ok(r, b) {
				t.Fatalf("%s not applied: %+v", tc.name, b)
			}
		})
	}
}

// What is new since the worker's run lets the decider DIRECT again.
func TestNoChangeAfterDirectOnAnIssueMayBeDirectedOnNewFacts(t *testing.T) {
	escalated := func(t *testing.T) *rig {
		r := directedIssueNoChange(t)
		for i := 0; i < 8; i++ {
			r.clearBackoff(t)
			r.tick(t)
		}
		if b := r.bead(t, 7); !b.Escalated {
			t.Fatalf("not escalated: %+v", b)
		}
		return r
	}
	directed := func(t *testing.T, r *rig) {
		t.Helper()
		for i := 0; i < 3; i++ {
			r.clearBackoff(t)
			r.tick(t)
			if b := r.bead(t, 7); b.Stage == StActionable && !b.Escalated && b.DirectedNoChangeSHA == "" {
				return
			}
		}
		t.Fatalf("DIRECT still refused: %+v", r.bead(t, 7))
	}
	t.Run("the issue's text changed", func(t *testing.T) {
		r := escalated(t)
		r.fk.mu.Lock()
		r.fk.issues[7].Body = "y"
		r.fk.mu.Unlock()
		directed(t, r)
	})
	t.Run("the label was removed", func(t *testing.T) {
		r := escalated(t)
		r.fk.mu.Lock()
		r.fk.issues[7].Labels = []Label{{"hive/actionable"}}
		r.fk.mu.Unlock()
		r.tick(t)
		if b := r.bead(t, 7); b.DirectedNoChangeSHA != "" || b.Escalated {
			t.Fatalf("mark kept: %+v", b)
		}
	})
	t.Run("a wait ended", func(t *testing.T) {
		r := directedIssueNoChange(t)
		r.a.cfg.Agents["judge"].Env["DECISION_JSON"] = `{"decision":"WAIT_UNTIL","until":"` + time.Now().Add(48*time.Hour).UTC().Format(time.RFC3339) + `","then":"look again","rationale":"Not yet.","evidence":[{"kind":"file","ref":"README.md","claim":"the file"}]}`
		r.clearBackoff(t)
		r.tick(t)
		delete(r.a.cfg.Agents["judge"].Env, "DECISION_JSON")
		b := r.bead(t, 7)
		b.WaitUntil = time.Now().Add(-time.Minute).Unix()
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
		directed(t, r)
	})
}

func TestNoChangeAfterLastRulingEscalates(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "WORKER_NOCHANGE_ALWAYS=1"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Do the thing", Body: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.clearBackoff(t)
	r.tick(t)
	b := r.bead(t, 7)
	if b.Direction == "" {
		t.Fatalf("no direction: %+v", b)
	}
	b.Decisions = r.a.cfg.Governor.MaxDecisions
	r.a.store.Save(b)
	r.tick(t)
	r.clearBackoff(t)
	r.tick(t)
	if b := r.bead(t, 7); b.Stage != StNeedsHuman || !b.Escalated {
		t.Fatalf("not escalated on the last ruling: %+v", b)
	}
}

func TestNoChangeDoesNotBurnFallbackWorkers(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "PROMPT_LOG="+log))
	r.a.cfg.Agents["fake2"] = r.a.cfg.Agents["fake"]
	r.a.cfg.Roles.Worker = []string{"fake", "fake2"}
	r.fk.issues[7] = &Issue{Number: 7, Title: "Do the thing", Body: "A or B", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	p, _ := os.ReadFile(log)
	if n := strings.Count(string(p), "Do the thing"); n != 1 {
		t.Fatalf("worker prompts after one no-change round: %d, want 1", n)
	}
}

func TestConflictNoChangeParksForDecider(t *testing.T) {
	const escalate = `DECISION_JSON={"decision":"ESCALATE","who":"operator","rationale":"A person must pick a side."}`
	for name, tc := range map[string]struct {
		approved bool
		script   string
	}{
		"approved, merge left untouched":  {true, ""},
		"no checks, merge left untouched": {false, ""},
		"approved, merge aborted":         {true, "git merge --abort"},
	} {
		t.Run(name, func(t *testing.T) {
			plog := filepath.Join(t.TempDir(), "prompts")
			r := withDecider(newRig(t, "auto-merge", escalate, "PROMPT_LOG="+plog))
			var pr *fakePR
			if tc.approved {
				pr = approvedPR(t, r)
			} else {
				r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
				r.tick(t)
				pr = r.fk.onlyPR()
			}
			conflictWorker(t, r, tc.script, "I made no change: both sides rewrote the line, A or B?")
			head := strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref))
			r.pushToMain(t, "README.md", "a conflicting line on main")
			r.fk.conflict = true
			if !tc.approved {
				r.fk.syncHeads(t, r.remote, "")
			}
			before := roleRuns(t, r, "worker")
			for i := 0; i < 6 && r.bead(t, 7).ConflictRounds == 0; i++ {
				r.clearBackoff(t)
				r.tick(t)
			}
			if b := r.bead(t, 7); b.ConflictRounds != 1 || b.Retries != 0 || b.Decisions != 0 || !strings.Contains(b.LastError, "A or B?") {
				t.Fatalf("after the no-change conflict round: %+v", b)
			}
			for i := 0; i < 5; i++ {
				r.clearBackoff(t)
				r.tick(t)
			}
			b := r.bead(t, 7)
			if n := roleRuns(t, r, "worker") - before; n != 1 || b.ConflictRounds != 1 {
				t.Fatalf("%d conflict workers at one head, want 1: %+v", n, b)
			}
			if n := roleRuns(t, r, "decider"); n != 1 || b.Stage != StNeedsHuman {
				t.Fatalf("%d decider runs, want 1: %+v", n, b)
			}
			p, _ := os.ReadFile(plog)
			if !strings.Contains(string(p), "(last feedback: conflict)") || !strings.Contains(string(p), "A or B?") {
				t.Fatalf("the decider did not get the worker's reason:\n%s", p)
			}
			if now := strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)); now != head {
				t.Fatalf("the head moved from %s to %s", short(head), short(now))
			}
		})
	}
}

func TestMalformedConflictNoChangeGetsOneRetry(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	approvedPR(t, r)
	prompts := malformedWorker(t, r, "## Adds a thing", "## Adds a thing")
	r.pushToMain(t, "README.md", "a conflicting line on main")
	r.fk.conflict = true
	for i := 0; i < 8; i++ {
		r.clearBackoff(t)
		r.tick(t)
	}
	p := prompts()
	if len(p) != 2 || strings.Contains(p[0], "## Required correction") || !strings.Contains(p[1], "## Required correction") || !strings.Contains(p[1], "Resolve the merge conflicts") {
		t.Fatalf("%d conflict rounds, want the first and one corrective retry: %+v", len(p), r.bead(t, 7))
	}
	if b := r.bead(t, 7); !b.Escalated || b.Decisions != 0 || b.ConflictRounds != 2 || !strings.Contains(b.LastError, "after its one retry") {
		t.Fatalf("not escalated after the one retry: %+v", b)
	}
}

func TestConflictNoChangeAtTheCapSkipsTheDecider(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	approvedPR(t, r)
	conflictWorker(t, r, "", "I made no change: A or B?")
	r.pushToMain(t, "README.md", "a conflicting line on main")
	r.fk.conflict = true
	max := r.a.cfg.Governor.MaxRetries
	b := r.bead(t, 7)
	b.ConflictRounds = max - 1
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6; i++ {
		r.clearBackoff(t)
		r.tick(t)
	}
	b = r.bead(t, 7)
	if !b.Escalated || b.ConflictRounds != max || roleRuns(t, r, "decider") != 0 {
		t.Fatalf("not with a person at the conflict cap: %+v", b)
	}
	for _, want := range []string{fmt.Sprintf("%d conflict rounds", max), "A or B?"} {
		if !strings.Contains(b.LastError, want) {
			t.Fatalf("reason lacks %q: %+v", want, b)
		}
	}
}

func TestFixNoChangeEscalatesWhenRulingsExhausted(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", `VERDICT_JSON={"verdict":"REQUEST_CHANGES","summary":"fix it"}`))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success")
	pr := r.fk.onlyPR()
	b := r.bead(t, 7)
	b.Stage, b.ReviewSHA, b.Verdict, b.VerdictBody = StPROpen, pr.Head.SHA, "REQUEST_CHANGES", "fix it"
	b.HeadSHA, b.Retries, b.LastError, b.Decisions = pr.Head.SHA, 1, "the agent made no change", r.a.cfg.Governor.MaxDecisions
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.tick(t)
	if b := r.bead(t, 7); b.Stage != StNeedsHuman || !b.Escalated {
		t.Fatalf("not escalated: %+v", b)
	}
}

func TestWorkerAlreadyDoneIsVerifiedNotEscalated(t *testing.T) {
	closeJSON := `{"decision":"CLOSE_ISSUE","close_reason":"completed","rationale":"Verified in README.md.","evidence":[{"kind":"file","ref":"README.md","claim":"the file"}]}`
	for _, shape := range []string{"direction", "review", "ci"} {
		t.Run(shape, func(t *testing.T) {
			plog := filepath.Join(t.TempDir(), "prompts")
			r := withDecider(newRig(t, "auto-merge", "PROMPT_LOG="+plog, "DECISION_JSON="+closeJSON))
			r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
			if shape != "direction" {
				r.tick(t)
				pr := r.fk.onlyPR()
				r.fk.checks[pr.Head.SHA] = "failure"
			}
			r.a.cfg.Agents["fake"].Env["WORKER_ALREADY_DONE"] = "1"
			if shape == "direction" {
				r.tick(t)
				b := r.bead(t, 7)
				b.Direction, b.Decisions, b.BackoffUntil = "Do the thing.", 1, 0
				if err := r.a.store.Save(b); err != nil {
					t.Fatal(err)
				}
				r.clearBackoff(t)
				r.tick(t)
				r.verifyAlreadyDone(t, plog, 1)
				return
			}
			b := r.bead(t, 7)
			b.BackoffUntil, b.CIHandledSHA = 0, "none"
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
			r.tick(t)
			if b := r.bead(t, 7); !strings.Contains(b.LastError, alreadyDoneMark) {
				t.Fatalf("claim not kept: %+v", b)
			}
			r.clearBackoff(t)
			r.tick(t)
			r.verifyAlreadyDone(t, plog, 0)
		})
	}
}

func TestNoChangeAfterDirectIsNotDirectedAgain(t *testing.T) {
	const retest = `{"decision":"RUN","run":{"workflow":".tekton/lint.yaml","dispatch":false},"rationale":"The diff cannot cause it: re-run the check.","evidence":[{"kind":"file","ref":"README.md","claim":"the changed file"}]}`
	for name, env := range map[string][]string{
		"no change":    {"WORKER_NOCHANGE", "WORKER_NOCHANGE_ALWAYS"},
		"already done": {"WORKER_ALREADY_DONE"},
	} {
		t.Run(name+", then RUN", func(t *testing.T) {
			r := noChangeAfterDirect(t, env...)
			workers := roleRuns(t, r, "worker")
			r.clearBackoff(t)
			r.tick(t)
			b := r.bead(t, 8)
			if b.Decisions != 1 || b.DecideWhy == "" || b.Stage != StNeedsHuman || b.Escalated {
				t.Fatalf("a second DIRECT at the same head went through: %+v", b)
			}
			if note := rejectedNote(b.LastError); !strings.Contains(note, "DIRECT") || !strings.Contains(note, "RUN") {
				t.Fatalf("the decider is not told why, or what to rule instead: %q", note)
			}
			r.a.cfg.Agents["judge"].Env["DECISION_JSON"] = retest
			r.clearBackoff(t)
			r.tick(t)
			b = r.bead(t, 8)
			if b.LastError != "waiting for the re-run of .tekton/lint.yaml" || b.Escalated || b.Decisions != 1 || b.RunsUsed != 1 || b.RunsTotal != 1 {
				t.Fatalf("not waiting for the re-run: %+v", b)
			}
			if got := comments(r, b.PR); strings.Count(got, "/retest tunaos-lint") != 2 {
				t.Fatalf("want the automatic /retest and the ruled one, got %q", got)
			}
			if n := roleRuns(t, r, "worker"); n != workers {
				t.Fatalf("%d more worker runs at the same head", n-workers)
			}
		})
	}
	t.Run("only DIRECT: a person, no worker", func(t *testing.T) {
		r := noChangeAfterDirect(t, "WORKER_NOCHANGE", "WORKER_NOCHANGE_ALWAYS")
		workers := roleRuns(t, r, "worker")
		for i := 0; i < 8; i++ {
			r.clearBackoff(t)
			r.tick(t)
		}
		if b := r.bead(t, 8); !b.Escalated || roleRuns(t, r, "worker") != workers || roleRuns(t, r, "decider") != 1+maxDeciderRejections {
			t.Fatalf("still looping: %d worker runs, want %d; %d decider runs; %+v", roleRuns(t, r, "worker"), workers, roleRuns(t, r, "decider"), b)
		}
	})
	t.Run("a new head may be directed", func(t *testing.T) {
		r := noChangeAfterDirect(t, "WORKER_NOCHANGE", "WORKER_NOCHANGE_ALWAYS")
		r.clearBackoff(t)
		r.tick(t)
		dir := filepath.Join(t.TempDir(), "human")
		sh(t, filepath.Dir(dir), "git", "clone", "-q", "-b", "hive-lite/8", r.remote, dir)
		sh(t, dir, "git", "-c", "user.name=h", "-c", "user.email=h@h", "commit", "-q", "--allow-empty", "-m", "push")
		sh(t, dir, "git", "push", "-q", "origin", "hive-lite/8")
		r.fk.syncHeads(t, r.remote, "pac-old")
		r.clearBackoff(t)
		r.tick(t)
		if b := r.bead(t, 8); b.Decisions != 2 || !b.DirectionPending {
			t.Fatalf("DIRECT refused on a new head: %+v", b)
		}
	})
	t.Run("GitHub refused the re-run", func(t *testing.T) {
		r := noChangeAfterDirect(t, "WORKER_NOCHANGE", "WORKER_NOCHANGE_ALWAYS")
		r.clearBackoff(t)
		r.tick(t)
		b := r.bead(t, 8)
		b.LastError = evidenceRejectMark + "2): " + errRerunRefused.Error() + ": re-run of ci.yml was refused by GitHub: cannot be retried"
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
		r.clearBackoff(t)
		r.tick(t)
		if b := r.bead(t, 8); b.Decisions != 2 || !b.DirectionPending {
			t.Fatalf("no way left to start CI again: %+v", b)
		}
	})
}

func TestDirectStaysRefusedAtTheHeadAfterOtherRulings(t *testing.T) {
	const evidence = `"evidence":[{"kind":"file","ref":"README.md","claim":"the changed file"}]}`
	rule := func(t *testing.T, r *rig, decision string) *Bead {
		t.Helper()
		if decision == "" {
			delete(r.a.cfg.Agents["judge"].Env, "DECISION_JSON")
		} else {
			r.a.cfg.Agents["judge"].Env["DECISION_JSON"] = decision
		}
		r.clearBackoff(t)
		r.tick(t)
		return r.bead(t, 8)
	}
	start := func(t *testing.T) (*rig, int) {
		r := noChangeAfterDirect(t, "WORKER_NOCHANGE", "WORKER_NOCHANGE_ALWAYS")
		return r, roleRuns(t, r, "worker")
	}
	run := func(t *testing.T, r *rig) {
		t.Helper()
		old := time.Now().Add(-20 * time.Minute).UTC().Format(time.RFC3339)
		r.fk.runs = []WorkflowRun{{ID: 42, Status: "in_progress", Event: "pull_request", HeadSHA: r.fk.onlyPR().Head.SHA, RunAttempt: 1, CreatedAt: old}}
		b := rule(t, r, `{"decision":"RUN","run":{"workflow":"ci.yml","ref":"hive-lite/8","dispatch":false},"rationale":"Wait for CI.",`+evidence)
		if b.Plumb == "" || b.RunsUsed != 1 {
			t.Fatalf("no RUN under way: %+v", b)
		}
		r.fk.runs[0].Status, r.fk.runs[0].Conclusion = "completed", "failure"
	}
	refused := func(t *testing.T, r *rig, b *Bead, workers int, why string) {
		t.Helper()
		if b.Decisions != 1 || b.Stage != StNeedsHuman || b.Escalated || !strings.Contains(b.DecideWhy, why) || !strings.Contains(b.LastError, directRefused) {
			t.Fatalf("DIRECT at the same head was not refused at no ruling: %+v", b)
		}
		if note := rejectedNote(b.LastError); !strings.Contains(note, "A DIRECT ruling was refused") {
			t.Fatalf("the decider is not told why: %q", note)
		}
		if n := roleRuns(t, r, "worker"); n != workers {
			t.Fatalf("%d more worker runs at the same head", n-workers)
		}
	}
	t.Run("RUN", func(t *testing.T) {
		r, workers := start(t)
		run(t, r)
		log := filepath.Join(t.TempDir(), "prompts")
		r.a.cfg.Agents["judge"].Env["PROMPT_LOG"] = log
		refused(t, r, rule(t, r, ""), workers, "the ci.yml run you asked for")
		if p, err := os.ReadFile(log); err != nil || !strings.Contains(string(p), "another DIRECT at this head is refused") {
			t.Fatalf("the decider is not told before it rules (%v): %s", err, p)
		}
		refused(t, r, rule(t, r, ""), workers, "the ci.yml run you asked for")
	})
	t.Run("WAIT_UNTIL", func(t *testing.T) {
		r, workers := start(t)
		b := rule(t, r, fmt.Sprintf(`{"decision":"WAIT_UNTIL","until":%q,"then":"look at CI","rationale":"Wait.",`+evidence, time.Now().Add(48*time.Hour).UTC().Format(time.RFC3339)))
		if b.Stage != StWaiting {
			t.Fatalf("not waiting: %+v", b)
		}
		b.WaitUntil = time.Now().Unix() - 1
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
		refused(t, r, rule(t, r, ""), workers, "check what you noted")
	})
	t.Run("rejected evidence", func(t *testing.T) {
		r, workers := start(t)
		run(t, r)
		b := rule(t, r, `{"decision":"CLOSE_ISSUE","close_reason":"completed","rationale":"Done.","evidence":[{"kind":"file","ref":"no/such/file","claim":"x"}]}`)
		if evidenceRejections(b.LastError) != 1 {
			t.Fatalf("the evidence was not rejected: %+v", b)
		}
		refused(t, r, rule(t, r, ""), workers, "the ci.yml run you asked for")
	})
	t.Run("a person takes the label off: DIRECT again", func(t *testing.T) {
		r, _ := start(t)
		run(t, r)
		var b *Bead
		for i := 0; i < maxDeciderRejections; i++ {
			b = rule(t, r, "")
		}
		if !b.Escalated {
			t.Fatalf("the refusals did not reach a person: %+v", b)
		}
		r.fk.mu.Lock()
		r.fk.issues[8].Labels = []Label{{"hive/actionable"}}
		r.fk.mu.Unlock()
		if b = rule(t, r, ""); b.Decisions != 2 || !b.DirectionPending {
			t.Fatalf("DIRECT still refused after a person's reset: %+v", b)
		}
	})
	t.Run("a person answers: DIRECT again", func(t *testing.T) {
		r, _ := start(t)
		run(t, r)
		for i := 0; i < maxDeciderRejections; i++ {
			rule(t, r, "")
		}
		r.a.cfg.Governor.Maintainer = "boss"
		r.fk.mu.Lock()
		at := time.Now().Add(10 * time.Minute)
		c := Comment{ID: 99, Body: "Try it once more.", CreatedAt: at, AuthorAssociation: "OWNER"}
		c.User.Login = "boss"
		r.fk.comments[8] = append(r.fk.comments[8], c)
		r.fk.issues[8].UpdatedAt = at.UTC().Format(time.RFC3339)
		r.fk.mu.Unlock()
		if b := rule(t, r, ""); b.Decisions != 1 || !b.DirectionPending || b.Escalated {
			t.Fatalf("DIRECT still refused after a person's answer: %+v", b)
		}
	})
}

func TestRunOnAlreadyDoneClaimKeepsTheRulingCount(t *testing.T) {
	r := noChangeAfterDirect(t, "WORKER_ALREADY_DONE")
	r.a.cfg.Agents["judge"].Env["DECISION_JSON"] = fmt.Sprintf(`{"decision":"WAIT_UNTIL","until":%q,"then":"look again","rationale":"Wait.","evidence":[{"kind":"file","ref":"README.md","claim":"the changed file"}]}`,
		time.Now().Add(24*time.Hour).UTC().Format(time.RFC3339))
	r.clearBackoff(t)
	r.tick(t)
	if b := r.bead(t, 8); b.Stage != StWaiting || b.Decisions != 1 {
		t.Fatalf("want waiting with 1 ruling used: %+v", b)
	}
}
