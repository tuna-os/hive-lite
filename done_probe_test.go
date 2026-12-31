package main

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func probeRig(t *testing.T, who, probe string) (*rig, func() int, string) {
	t.Helper()
	log := filepath.Join(t.TempDir(), "prompts")
	if probe != "" {
		probe = `,"done_probe":` + probe
	}
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "PROMPT_LOG="+log,
		`DECISION_JSON={"decision":"ESCALATE","who":"`+who+`","rationale":"Only a person can do it."`+probe+`}`))
	r.a.cfg.Governor.Maintainer = "boss"
	r.fk.issues[7] = &Issue{Number: 7, Title: "An owner step", Body: "x", State: "open", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.clearBackoff(t)
	r.tick(t)
	if b := r.bead(t, 7); !b.Escalated || b.Stage != StNeedsHuman {
		t.Fatalf("not escalated: %+v", b)
	}
	rulings := func() (n int) {
		if err := r.a.store.db.QueryRow(`SELECT count(*) FROM runs WHERE role = 'decider'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	return r, rulings, log
}

func probeDue(t *testing.T, r *rig) {
	t.Helper()
	b := r.bead(t, 7)
	var p pendingProbe
	if err := json.Unmarshal([]byte(b.DoneProbe), &p); err != nil {
		t.Fatalf("no probe on the bead: %q: %v", b.DoneProbe, err)
	}
	p.Checked = time.Now().Add(-2 * probeEvery).Unix()
	j, _ := json.Marshal(p)
	b.DoneProbe = string(j)
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
}

func TestDoneProbePassTakesTheItemOffTheQueue(t *testing.T) {
	for _, who := range []string{whoOwner, whoOperator} {
		t.Run(who, func(t *testing.T) {
			r, rulings, log := probeRig(t, who, `{"kind":"pr_merged","repo":"O/R","number":41}`)
			r.fk.prs[41] = &fakePR{PRState: PRState{PR: PR{Number: 41}, State: "open"}}
			if !strings.Contains(comments(r, 7), "`o/r#41` is merged") {
				t.Fatalf("the escalation does not say what hive-lite checks:\n%s", comments(r, 7))
			}
			probeDue(t, r)
			r.tick(t)
			if n := rulings(); n != 1 || !r.bead(t, 7).Escalated {
				t.Fatalf("an open PR passed: %d rulings", n)
			}
			r.fk.mu.Lock()
			r.fk.prs[41].Merged, r.fk.prs[41].State = true, "closed"
			r.fk.writes = nil
			r.fk.mu.Unlock()
			r.tick(t)
			if n := rulings(); n != 1 {
				t.Fatalf("polled before the interval passed: %d rulings", n)
			}
			b := r.bead(t, 7)
			b.countConflict(true)
			b.countConflict(false)
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
			probeDue(t, r)
			r.tick(t)
			if n := rulings(); n != 2 {
				t.Fatalf("%d rulings after the pass, want 2", n)
			}
			writes := strings.Join(r.fk.writes, "\n")
			if !strings.Contains(writes, "DELETE /issues/7/labels/") || !strings.Contains(writes, "DELETE /issues/7/assignees") {
				t.Fatalf("not taken off the queue:\n%s", writes)
			}
			if p, _ := os.ReadFile(log); !strings.Contains(string(p), doneProbeWhy) || !strings.Contains(string(p), "`o/r#41` is merged") {
				t.Fatal("the decider was not told the result")
			}
			if len(r.fk.closed) != 0 || r.fk.issues[7].State != "open" {
				t.Fatalf("a probe closed an issue: %v", r.fk.closed)
			}
			if b := r.bead(t, 7); !b.Escalated || b.DoneProbe != "" {
				t.Fatalf("want it parked without the spent probe: %+v", b)
			}
			if b := r.bead(t, 7); b.ConflictRounds != 0 || b.ConflictUnproven != 0 || b.ConflictTotal != 2 || b.ConflictRuns != 2 {
				t.Fatalf("conflict rounds %d, unproven %d, total %d, runs %d; want 0, 0, 2, 2", b.ConflictRounds, b.ConflictUnproven, b.ConflictTotal, b.ConflictRuns)
			}
			r.a.store.db.Exec(`UPDATE beads SET stage_since = ?`, time.Now().Add(-3*probeEvery).Unix())
			r.tick(t)
			if n := rulings(); n != 2 {
				t.Fatalf("a spent probe fired again: %d rulings", n)
			}
		})
	}
}

func TestOwnerItemWithoutAProbeStillWaits(t *testing.T) {
	for name, probe := range map[string]string{
		"none":       "",
		"disallowed": `{"kind":"pr_merged","repo":"someone/else","number":41}`,
	} {
		t.Run(name, func(t *testing.T) {
			r, rulings, _ := probeRig(t, whoOwner, probe)
			other := r.fk.addRepo("someone/else")
			other.prs[41] = &fakePR{PRState: PRState{PR: PR{Number: 41}, State: "closed", Merged: true}}
			if b := r.bead(t, 7); b.DoneProbe != "" {
				t.Fatalf("probe kept: %s", b.DoneProbe)
			}
			ownerQueued(t, r, 7)
			r.a.store.db.Exec(`UPDATE beads SET stage_since = ?`, time.Now().Add(-30*24*time.Hour).Unix())
			r.tick(t)
			if n := rulings(); n != 1 || !r.bead(t, 7).Escalated {
				t.Fatalf("the owner's item was ruled on: %d rulings", n)
			}
		})
	}
}

func TestMechanicalEscalationDropsAnOldProbe(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Body: "y", Labels: []Label{{"hive/actionable"}}}
	b, _ := r.a.store.Ensure("o/r", 7, "x", "u")
	b.DoneProbe = `{"kind":"pr_merged","repo":"o/r","number":41}`
	r.a.gov.escalate(context.Background(), b, "3 fix rounds did not converge")
	if !b.Escalated || b.DoneProbe != "" {
		t.Fatalf("the old probe stayed: %+v", b)
	}
}

func TestCheckDoneProbe(t *testing.T) {
	cfg := &Config{}
	cfg.Forge.Repos, cfg.Forge.PeerRepos = []string{"tuna-os/ci"}, []string{"peer-org/app"}
	digest := "@sha256:" + strings.Repeat("a", 64)
	for _, tc := range []struct {
		name string
		p    DoneProbe
		ok   bool
	}{
		{"pr", DoneProbe{Kind: probePRMerged, Repo: "tuna-os/ci", Number: 5}, true},
		{"peer issue", DoneProbe{Kind: probeIssueClosed, Repo: "peer-org/app", Number: 5}, true},
		{"workflow", DoneProbe{Kind: probeWorkflow, Repo: "tuna-os/ci", Workflow: "org-drift-check.yml"}, true},
		{"tag", DoneProbe{Kind: probeManifestRefused, Image: "ghcr.io/tuna-os/brussels-winblues:latest"}, true},
		{"digest", DoneProbe{Kind: probeManifestPresent, Image: "ghcr.io/peer-org/a/b" + digest}, true},
		{"no kind", DoneProbe{Repo: "tuna-os/ci", Number: 5}, false},
		{"a command", DoneProbe{Kind: "exec", Repo: "tuna-os/ci", Number: 5}, false},
		{"unmanaged repo", DoneProbe{Kind: probePRMerged, Repo: "tuna-os/secret", Number: 5}, false},
		{"no repo", DoneProbe{Kind: probePRMerged, Number: 5}, false},
		{"no number", DoneProbe{Kind: probeIssueClosed, Repo: "tuna-os/ci"}, false},
		{"workflow path", DoneProbe{Kind: probeWorkflow, Repo: "tuna-os/ci", Workflow: "../../x.yml"}, false},
		{"unmanaged owner", DoneProbe{Kind: probeManifestPresent, Image: "ghcr.io/evil/x:1"}, false},
		{"owner prefix", DoneProbe{Kind: probeManifestPresent, Image: "ghcr.io/tuna-os-evil/x:1"}, false},
		{"other registry", DoneProbe{Kind: probeManifestRefused, Image: "quay.io/tuna-os/x:1"}, false},
		{"registry suffix", DoneProbe{Kind: probeManifestRefused, Image: "ghcr.io.evil.com/tuna-os/x:1"}, false},
		{"url", DoneProbe{Kind: probeManifestPresent, Image: "https://ghcr.io/tuna-os/x:1"}, false},
		{"traversal", DoneProbe{Kind: probeManifestPresent, Image: "ghcr.io/tuna-os/../evil/x:1"}, false},
		{"query", DoneProbe{Kind: probeManifestPresent, Image: "ghcr.io/tuna-os/x?y=z:1"}, false},
		{"no tag", DoneProbe{Kind: probeManifestRefused, Image: "ghcr.io/tuna-os/x"}, false},
		{"flatpark", DoneProbe{Kind: probeFlatparkPR, App: "org.tunaos.Quickcast"}, true},
		{"flatpark, someone else's app", DoneProbe{Kind: probeFlatparkPR, App: "org.mozilla.firefox"}, false},
		{"flatpark, app prefix", DoneProbe{Kind: probeFlatparkPR, App: "org.tunaosevil.App"}, false},
		{"flatpark, traversal", DoneProbe{Kind: probeFlatparkPR, App: "org.tunaos.x/../../y"}, false},
		{"flatpark, dots", DoneProbe{Kind: probeFlatparkPR, App: "org.tunaos..."}, false},
		{"flatpark, no app", DoneProbe{Kind: probeFlatparkPR}, false},
		{"flatpark opens no other kind", DoneProbe{Kind: probePRMerged, Repo: flatparkRepo, Number: 5}, false},
		{"upstream", DoneProbe{Kind: probeUpstreamIssue, Repo: "flatpak/flatpak", Phrase: "portal fails"}, true},
		{"upstream PR", DoneProbe{Kind: probeUpstreamPR, Repo: "flatpak/flatpak", Phrase: "portal fails"}, true},
		{"upstream PR, no phrase", DoneProbe{Kind: probeUpstreamPR, Repo: "o/r"}, false},
		{"upstream, dotted name", DoneProbe{Kind: probeUpstreamIssue, Repo: "o/.github", Phrase: "x y"}, true},
		{"upstream, no repo", DoneProbe{Kind: probeUpstreamIssue, Phrase: "portal fails"}, false},
		{"upstream, no owner", DoneProbe{Kind: probeUpstreamIssue, Repo: "flatpak", Phrase: "portal fails"}, false},
		{"upstream, a URL", DoneProbe{Kind: probeUpstreamIssue, Repo: "https://github.com/o/r", Phrase: "portal fails"}, false},
		{"upstream, a path", DoneProbe{Kind: probeUpstreamIssue, Repo: "o/r/issues", Phrase: "portal fails"}, false},
		{"upstream, traversal", DoneProbe{Kind: probeUpstreamIssue, Repo: "o/..", Phrase: "portal fails"}, false},
		{"upstream, a query", DoneProbe{Kind: probeUpstreamIssue, Repo: "o/r?x=1", Phrase: "portal fails"}, false},
		{"upstream, no phrase", DoneProbe{Kind: probeUpstreamIssue, Repo: "o/r", Phrase: "  "}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if why := checkDoneProbe(cfg, &tc.p); (why == "") != tc.ok {
				t.Fatalf("refusal %q, want ok=%v", why, tc.ok)
			}
		})
	}
}

func TestGitHubProbes(t *testing.T) {
	r := newRig(t, "auto-merge")
	since := time.Now().Add(-time.Hour)
	at := func(d time.Duration) string { return since.Add(d).UTC().Format(time.RFC3339) }
	r.fk.prs[1] = &fakePR{PRState: PRState{PR: PR{Number: 1}, State: "closed", Merged: true}}
	r.fk.prs[2] = &fakePR{PRState: PRState{PR: PR{Number: 2}, State: "closed"}}
	r.fk.issues[3], r.fk.issues[4], r.fk.issues[5] = &Issue{Number: 3}, &Issue{Number: 4}, &Issue{Number: 5, PullRequest: &struct{}{}}
	r.fk.closed[3], r.fk.closed[5] = "completed", "completed"
	ok := WorkflowRun{Status: "completed", Conclusion: "success", Event: "schedule", CreatedAt: at(time.Minute)}
	with := func(f func(*WorkflowRun)) WorkflowRun { w := ok; f(&w); return w }
	failed := with(func(w *WorkflowRun) { w.Conclusion, w.CreatedAt = "failure", at(2*time.Minute) })
	running := with(func(w *WorkflowRun) { w.Status, w.Conclusion, w.CreatedAt = "in_progress", "", at(2*time.Minute) })
	old := with(func(w *WorkflowRun) { w.CreatedAt = at(-time.Minute) })
	rerun := with(func(w *WorkflowRun) { w.CreatedAt, w.StartedAt = at(-time.Hour), at(3*time.Minute) })
	fork := with(func(w *WorkflowRun) { w.Event = "pull_request" })
	behind := func(n int, noise WorkflowRun, last ...WorkflowRun) []WorkflowRun {
		return append(slices.Repeat([]WorkflowRun{noise}, n), last...)
	}
	noDate := with(func(w *WorkflowRun) { w.StartedAt = "soon" })
	pr := func(n int) DoneProbe { return DoneProbe{Kind: probePRMerged, Repo: "o/r", Number: n} }
	issue := func(n int) DoneProbe { return DoneProbe{Kind: probeIssueClosed, Repo: "o/r", Number: n} }
	wf := DoneProbe{Kind: probeWorkflow, Repo: "o/r", Workflow: "drift.yml"}
	for _, tc := range []struct {
		name       string
		p          DoneProbe
		runs       []WorkflowRun
		runsErr    bool
		done, fail bool
	}{
		{name: "merged", p: pr(1), done: true},
		{name: "closed without merge", p: pr(2)},
		{name: "no such PR", p: pr(99), fail: true},
		{name: "issue closed", p: issue(3), done: true},
		{name: "issue open", p: issue(4)},
		{name: "a PR is no issue", p: issue(5), fail: true},
		{name: "run succeeded", p: wf, runs: []WorkflowRun{ok, old}, done: true},
		{name: "no run", p: wf},
		{name: "only a run from before", p: wf, runs: []WorkflowRun{old}},
		{name: "the latest failed", p: wf, runs: []WorkflowRun{failed, ok}},
		{name: "the latest is running", p: wf, runs: []WorkflowRun{running, ok}},
		{name: "an old run re-run", p: wf, runs: []WorkflowRun{failed, rerun}, done: true},
		{name: "a PR's run", p: wf, runs: []WorkflowRun{fork}},
		{name: "an old run re-run, on a later page", p: wf, runs: behind(120, old, rerun), done: true},
		{name: "a run behind pages of PR runs", p: wf, runs: behind(250, fork, ok), done: true},
		{name: "the latest is a failed re-run on a later page", p: wf,
			runs: behind(120, ok, with(func(w *WorkflowRun) { *w = rerun; w.Conclusion = "failure" }))},
		{name: "too many runs to tell", p: wf, runs: behind(1200, ok), fail: true},
		{name: "a run without a date", p: wf, runs: []WorkflowRun{ok, noDate}, fail: true},
		{name: "runs unreadable", p: wf, runsErr: true, fail: true},
		{name: "unmanaged", p: DoneProbe{Kind: probePRMerged, Repo: "x/y", Number: 1}, fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r.fk.mu.Lock()
			r.fk.runs, r.fk.runsErr = tc.runs, tc.runsErr
			r.fk.writes = nil
			r.fk.mu.Unlock()
			done, detail, err := r.a.forge.runProbe(context.Background(), pendingProbe{DoneProbe: tc.p, Since: since.Unix()})
			if done != tc.done || (err != nil) != tc.fail {
				t.Fatalf("done=%v (%s) err=%v, want done=%v fail=%v", done, detail, err, tc.done, tc.fail)
			}
			if len(r.fk.writes) != 0 {
				t.Fatalf("a probe wrote: %v", r.fk.writes)
			}
		})
	}
}

func TestUpstreamIssueProbe(t *testing.T) {
	since := time.Now().Add(-time.Hour)
	const url = "https://github.com/up/stream/issues/9"
	issue := func(login, title string, at time.Duration) *Issue {
		return &Issue{Number: 9, Title: title, State: "open", User: User{login}, HTMLURL: url,
			CreatedAt: since.Add(at).UTC().Format(time.RFC3339)}
	}
	asPR := issue("boss", "Portal fails on boot", time.Minute)
	asPR.PullRequest = &struct{}{}
	for _, tc := range []struct {
		name       string
		is         *Issue
		kind       string
		maintainer string
		private    bool
		noPrivate  bool
		done, fail bool
	}{
		{name: "posted", is: issue("Boss", "bug: portal FAILS on boot", time.Minute), maintainer: "boss", done: true},
		{name: "by someone else", is: issue("eve", "Portal fails on boot", time.Minute), maintainer: "boss"},
		{name: "older than the escalation", is: issue("boss", "Portal fails on boot", -time.Minute), maintainer: "boss"},
		{name: "without the phrase", is: issue("boss", "Portal works", time.Minute), maintainer: "boss"},
		{name: "a pull request", is: asPR, maintainer: "boss"},
		{name: "a pull request for upstream_pr", is: asPR, kind: probeUpstreamPR, maintainer: "boss", done: true},
		{name: "an issue for upstream_pr", is: issue("boss", "Portal fails on boot", time.Minute), kind: probeUpstreamPR, maintainer: "boss"},
		{name: "nothing yet", maintainer: "boss"},
		{name: "no maintainer set", is: issue("boss", "Portal fails on boot", time.Minute), fail: true},
		{name: "a private repo", is: issue("boss", "Portal fails on boot", time.Minute), maintainer: "boss", private: true, fail: true},
		{name: "visibility not told", is: issue("boss", "Portal fails on boot", time.Minute), maintainer: "boss", noPrivate: true, fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			r.a.cfg.Governor.Maintainer = tc.maintainer
			up := r.fk.addRepo("up/stream")
			up.private, up.noPrivate = tc.private, tc.noPrivate
			if tc.is != nil {
				up.issues[tc.is.Number] = tc.is
			}
			p := DoneProbe{Kind: cmp.Or(tc.kind, probeUpstreamIssue), Repo: "up/stream", Phrase: "portal fails"}
			done, detail, err := r.a.forge.runProbe(context.Background(), pendingProbe{DoneProbe: p, Since: since.Unix()})
			if done != tc.done || (err != nil) != tc.fail {
				t.Fatalf("done=%v (%s) err=%v, want done=%v fail=%v", done, detail, err, tc.done, tc.fail)
			}
			if done && !strings.Contains(detail, url) {
				t.Fatalf("the detail does not name the issue: %q", detail)
			}
			if len(up.writes) != 0 {
				t.Fatalf("a probe wrote: %v", up.writes)
			}
		})
	}
}

func TestSpentUpstreamProbeIsRemembered(t *testing.T) {
	r := newRig(t, "auto-merge")
	b, _ := r.a.store.Ensure("o/r", 7, "x", "u")
	p := DoneProbe{Kind: probeUpstreamIssue, Repo: "up/stream", Phrase: "portal fails on boot"}
	r.a.store.SetCommentMark(b.Repo, b.Issue, spentProbesMark, CommentMark{Key: p.key()})
	r.a.gov.setProbe(b, &p, whoOwner)
	if b.DoneProbe != "" {
		t.Fatalf("a spent probe was set again: %s", b.DoneProbe)
	}
}

func TestFlatparkProbe(t *testing.T) {
	const app = "org.tunaos.Quickcast"
	ours := []string{"registry/" + app + "/flatpark.yml"}
	open := func(n int, title string, files ...string) *fakePR {
		return &fakePR{PRState: PRState{PR: PR{Number: n, Title: title}, State: "open"}, files: files}
	}
	many := map[int]*fakePR{}
	for n := 2; n < 130; n++ {
		many[n] = open(n, "feat: another app")
	}
	many[1] = open(1, "feat: add Quickcast ("+app+")", ours...)
	closed := open(1, app, ours...)
	closed.State = "closed"
	for _, tc := range []struct {
		name       string
		prs        map[int]*fakePR
		published  bool
		listErr    bool
		done, fail bool
	}{
		{name: "no PR"},
		{name: "open", prs: map[int]*fakePR{1: open(1, "feat: add Quickcast ("+app+")", ours...)}, done: true},
		{name: "open, on a later page", prs: many, done: true},
		{name: "merged", published: true, done: true},
		{name: "closed without merge", prs: map[int]*fakePR{1: closed}},
		{name: "only mentions the app", prs: map[int]*fakePR{1: open(1, "docs: like "+app, "docs/x.md")}},
		{name: "an app with a longer id", prs: map[int]*fakePR{1: open(1, app+"2", "registry/"+app+"2/flatpark.yml")}},
		{name: "unreadable", listErr: true, fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			fp := r.fk.addRepo(flatparkRepo)
			fp.listPRs, fp.listPRsErr = []PRState{}, tc.listErr
			for _, n := range slices.Backward(slices.Sorted(maps.Keys(tc.prs))) {
				if tc.prs[n].State == "open" {
					fp.listPRs = append(fp.listPRs, tc.prs[n].PRState)
				}
			}
			if tc.prs != nil {
				fp.prs = tc.prs
			}
			fp.dirs = map[string]bool{"registry/" + app: tc.published}
			done, detail, err := r.a.forge.runProbe(context.Background(), pendingProbe{DoneProbe: DoneProbe{Kind: probeFlatparkPR, App: app}})
			if done != tc.done || (err != nil) != tc.fail {
				t.Fatalf("done=%v (%s) err=%v, want done=%v fail=%v", done, detail, err, tc.done, tc.fail)
			}
			if len(fp.writes) != 0 {
				t.Fatalf("a probe wrote: %v", fp.writes)
			}
		})
	}
}

func nextRuling(r *rig, who, probe string) {
	if probe != "" {
		probe = `,"done_probe":` + probe
	}
	r.a.cfg.Agents["judge"].Env["DECISION_JSON"] = `{"decision":"ESCALATE","who":"` + who + `","rationale":"Only a person can do it."` + probe + `}`
}

func TestEscalationCommentFollowsTheProbe(t *testing.T) {
	const pr41, pr42 = `{"kind":"pr_merged","repo":"o/r","number":41}`, `{"kind":"pr_merged","repo":"o/r","number":42}`
	const says41, says42, checks = "`o/r#41` is merged", "`o/r#42` is merged", "hive-lite checks about hourly"
	unanswered := func(t *testing.T, r *rig) {
		r.a.store.db.Exec(`UPDATE beads SET stage_since = ?`, time.Now().Add(-25*time.Hour).Unix())
	}
	answered := func(t *testing.T, r *rig) {
		r.a.store.db.Exec(`UPDATE beads SET stage_since = ?`, time.Now().Add(-time.Hour).Unix())
		r.fk.mu.Lock()
		r.fk.comments[7] = append(r.fk.comments[7], Comment{ID: 78, Body: "Look again.", User: User{"boss"}, AuthorAssociation: "OWNER", CreatedAt: time.Now()})
		r.fk.issues[7].UpdatedAt = time.Now().UTC().Format(time.RFC3339)
		r.fk.mu.Unlock()
	}
	for _, tc := range []struct {
		name          string
		who           string
		first, second string
		again         func(*testing.T, *rig)
		has, hasNot   string
		edits         int
	}{
		{"unanswered, another probe", whoOperator, pr41, pr42, unanswered, says42, says41, 1},
		{"unanswered, a first probe", whoOperator, "", pr42, unanswered, says42, says41, 1},
		{"unanswered, the same probe", whoOperator, pr41, pr41, unanswered, says41, says42, 0},
		{"unanswered, no word on the probe", whoOperator, pr41, "", unanswered, says41, says42, 0},
		{"unanswered, a refused probe", whoOperator, pr41, `{"kind":"pr_merged","repo":"x/y","number":1}`, unanswered, "Only a person", checks, 1},
		{"answered, another probe", whoOwner, pr41, pr42, answered, says42, says41, 1},
		{"answered, no probe", whoOwner, pr41, "", answered, "Only a person", checks, 1},
		{"answered, the same probe", whoOwner, pr41, pr41, answered, says41, says42, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, rulings, _ := probeRig(t, tc.who, tc.first)
			for _, n := range []int{41, 42} {
				r.fk.prs[n] = &fakePR{PRState: PRState{PR: PR{Number: n}, State: "open"}}
			}
			nextRuling(r, tc.who, tc.second)
			tc.again(t, r)
			edits, posted := r.fk.edits, strings.Count(comments(r, 7), escalationMarker)
			r.tick(t)
			if n := rulings(); n != 2 || !r.bead(t, 7).Escalated {
				t.Fatalf("%d rulings, want 2: %+v", n, r.bead(t, 7))
			}
			all := comments(r, 7)
			if !strings.Contains(all, tc.has) || strings.Contains(all, tc.hasNot) {
				t.Fatalf("want %q and not %q in:\n%s", tc.has, tc.hasNot, all)
			}
			if (r.bead(t, 7).DoneProbe != "") != strings.Contains(all, checks) {
				t.Fatalf("the comment and the bead disagree: %q\n%s", r.bead(t, 7).DoneProbe, all)
			}
			if n := strings.Count(all, escalationMarker); posted != 1 || n != 1 {
				t.Fatalf("%d escalation comments, then %d", posted, n)
			}
			if n := r.fk.edits - edits; tc.edits == 0 && strings.Contains(all, "escalated again") || tc.edits > 0 && n == 0 {
				t.Fatalf("%d edits:\n%s", n, all)
			}
		})
	}
}

func TestNextStepAfterAPassedProbeIsANewEscalation(t *testing.T) {
	r, rulings, _ := probeRig(t, whoOwner, `{"kind":"pr_merged","repo":"o/r","number":41}`)
	r.fk.prs[41] = &fakePR{PRState: PRState{PR: PR{Number: 41}, State: "closed", Merged: true}}
	r.a.cfg.Agents["judge"].Env["DECISION_JSON"] = `{"decision":"ESCALATE","who":"owner","rationale":"Now set the secret."}`
	probeDue(t, r)
	r.tick(t)
	all := comments(r, 7)
	if rulings() != 2 || strings.Count(all, escalationMarker) != 2 || !strings.Contains(all, "Now set the secret.") || !strings.Contains(all, "Only a person can do it.") {
		t.Fatalf("want a second escalation comment:\n%s", all)
	}
}

func TestRegistryProbes(t *testing.T) {
	for _, tc := range []struct {
		name            string
		token, manifest int
		present         bool
		refused, fail   bool
	}{
		{name: "public", token: 200, manifest: 200, present: true},
		{name: "manifest 401", token: 200, manifest: 401, refused: true},
		{name: "manifest 403", token: 200, manifest: 403, refused: true},
		{name: "manifest 404", token: 200, manifest: 404, refused: true},
		{name: "token 401", token: 401, refused: true},
		{name: "token 403", token: 403, refused: true},
		{name: "manifest 500", token: 200, manifest: 500, fail: true},
		{name: "manifest 429", token: 200, manifest: 429, fail: true},
		{name: "manifest redirect", token: 200, manifest: 302, fail: true},
		{name: "token 500", token: 500, fail: true},
		{name: "token timeout", token: 0, fail: true},
		{name: "manifest timeout", token: 200, manifest: 0, fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			answer := func(w http.ResponseWriter, q *http.Request, code int) {
				if code == 0 {
					<-q.Context().Done()
					return
				}
				if code == 302 {
					w.Header().Set("Location", "/elsewhere")
				}
				w.WriteHeader(code)
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
				auth := q.Header.Get("Authorization")
				if strings.Contains(auth, "t0k-forge") || q.Method != "GET" && q.Method != "HEAD" {
					t.Errorf("not an anonymous read: %s %q", q.Method, auth)
				}
				switch q.URL.Path {
				case "/token":
					if s := q.URL.Query().Get("scope"); s != "repository:o/img:pull" {
						t.Errorf("scope %q", s)
					}
					answer(w, q, tc.token)
					if tc.token == 200 {
						_, _ = w.Write([]byte(`{"token":"anon"}`))
					}
				case "/v2/o/img/manifests/v1":
					if auth != "Bearer anon" {
						t.Errorf("authorization %q", auth)
					}
					answer(w, q, tc.manifest)
				default:
					t.Errorf("unexpected request %s", q.URL)
				}
			}))
			defer srv.Close()
			r.a.forge.registry = srv.URL
			for kind, want := range map[string]bool{probeManifestPresent: tc.present, probeManifestRefused: tc.refused} {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				if tc.token == 0 || tc.token == 200 && tc.manifest == 0 {
					cancel()
					ctx, cancel = context.WithTimeout(context.Background(), 200*time.Millisecond)
				}
				done, detail, err := r.a.forge.runProbe(ctx, pendingProbe{DoneProbe: DoneProbe{Kind: kind, Image: "ghcr.io/o/img:v1"}})
				cancel()
				if done != want || (err != nil) != tc.fail {
					t.Errorf("%s: done=%v (%s) err=%v, want done=%v fail=%v", kind, done, detail, err, want, tc.fail)
				}
			}
		})
	}
}

func TestDoneProbeErrorKeepsTheItemParked(t *testing.T) {
	r, rulings, _ := probeRig(t, whoOwner, `{"kind":"workflow_succeeded","repo":"o/r","workflow":"drift.yml"}`)
	r.fk.mu.Lock()
	r.fk.runsErr = true
	r.fk.mu.Unlock()
	probeDue(t, r)
	r.tick(t)
	if b := r.bead(t, 7); rulings() != 1 || !b.Escalated || b.DoneProbe == "" {
		t.Fatalf("an error took it off the queue: %+v", b)
	}
	ownerQueued(t, r, 7)
}

func TestFailedUnlabelKeepsThePassedProbe(t *testing.T) {
	for _, who := range []string{whoOwner, whoOperator} {
		t.Run(who, func(t *testing.T) {
			r, rulings, _ := probeRig(t, who, `{"kind":"pr_merged","repo":"o/r","number":41}`)
			r.fk.prs[41] = &fakePR{PRState: PRState{PR: PR{Number: 41}, State: "closed", Merged: true}}
			before := r.bead(t, 7)
			r.fk.mu.Lock()
			r.fk.removeLabelFailures, r.fk.writes = 1, nil
			r.fk.mu.Unlock()
			probeDue(t, r)
			r.tick(t)
			b := r.bead(t, 7)
			if rulings() != 1 || !b.Escalated || b.DoneProbe == "" || b.LastError != before.LastError || len(r.a.gov.spentProbes(b)) != 0 {
				t.Fatalf("want it parked with its probe: %d rulings, %+v", rulings(), b)
			}
			if w := strings.Join(r.fk.writes, "\n"); strings.Contains(w, "/assignees") {
				t.Fatalf("a parked item left its person's queue:\n%s", w)
			}
			r.tick(t)
			if n := rulings(); n != 1 {
				t.Fatalf("%d rulings before the next turn", n)
			}
			probeDue(t, r)
			r.tick(t)
			if b := r.bead(t, 7); rulings() != 2 || len(r.a.gov.spentProbes(b)) != 1 {
				t.Fatalf("the retry did not release it once: %d rulings, %+v", rulings(), b)
			}
		})
	}
}

func TestFailedParkLabelIsAddedLater(t *testing.T) {
	for _, who := range []string{whoOwner, whoOperator} {
		t.Run(who, func(t *testing.T) {
			r, rulings, _ := probeRig(t, who, "")
			r.fk.prs[41] = &fakePR{PRState: PRState{PR: PR{Number: 41}, State: "closed", Merged: true}}
			nextRuling(r, who, `{"kind":"pr_merged","repo":"o/r","number":41}`)
			r.a.store.db.Exec(`UPDATE beads SET stage_since = ?`, time.Now().Add(-time.Hour).Unix())
			r.fk.mu.Lock()
			r.fk.comments[7] = append(r.fk.comments[7], Comment{ID: 78, Body: "Look again.", User: User{"boss"}, AuthorAssociation: "OWNER", CreatedAt: time.Now()})
			r.fk.issues[7].UpdatedAt = time.Now().UTC().Format(time.RFC3339)
			r.fk.addLabelFailures = 1
			r.fk.mu.Unlock()
			r.tick(t)
			if b := r.bead(t, 7); rulings() != 2 || b.Escalated || b.DoneProbe == "" || r.a.cfg.parkedFor(r.fk.issues[7].Labels) {
				t.Fatalf("want a ruling without its label: %d rulings, %+v", rulings(), b)
			}
			r.tick(t)
			label := r.a.cfg.Labels.NeedsHuman
			if who == whoOperator {
				label = r.a.cfg.Labels.Operator
			}
			if b := r.bead(t, 7); rulings() != 2 || !b.Escalated || b.Stage != StNeedsHuman || !hasLabel(r.fk.issues[7].Labels, label) {
				t.Fatalf("the label was not added: %+v %v", b, r.fk.issues[7].Labels)
			}
			probeDue(t, r)
			r.tick(t)
			if n := rulings(); n != 3 {
				t.Fatalf("the probe did not run: %d rulings", n)
			}
		})
	}
}

func TestFailedCommentEditIsMadeLater(t *testing.T) {
	const pr41 = `{"kind":"pr_merged","repo":"o/r","number":41}`
	for name, tc := range map[string]struct{ second, has, hasNot string }{
		"another probe": {`{"kind":"pr_merged","repo":"o/r","number":42}`, "`o/r#42` is merged", "`o/r#41` is merged"},
		"no probe":      {`{"kind":"pr_merged","repo":"x/y","number":1}`, "Only a person", "hive-lite checks about hourly"},
	} {
		t.Run(name, func(t *testing.T) {
			r, rulings, _ := probeRig(t, whoOperator, pr41)
			for _, n := range []int{41, 42} {
				r.fk.prs[n] = &fakePR{PRState: PRState{PR: PR{Number: n}, State: "open"}}
			}
			nextRuling(r, whoOperator, tc.second)
			r.a.store.db.Exec(`UPDATE beads SET stage_since = ?`, time.Now().Add(-25*time.Hour).Unix())
			r.fk.mu.Lock()
			r.fk.editFailures = 1
			r.fk.mu.Unlock()
			r.tick(t)
			r.tick(t)
			if all := comments(r, 7); rulings() != 2 || !strings.Contains(all, tc.hasNot) {
				t.Fatalf("want the old comment after the failed edit, %d rulings:\n%s", rulings(), all)
			}
			r.a.store.db.Exec(`UPDATE comment_marks SET at = at - 7200 WHERE marker = ?`, escalationMarker)
			r.tick(t)
			all := comments(r, 7)
			if !strings.Contains(all, tc.has) || strings.Contains(all, tc.hasNot) || strings.Count(all, escalationMarker) != 1 {
				t.Fatalf("want %q and not %q in one comment:\n%s", tc.has, tc.hasNot, all)
			}
			edits := r.fk.edits
			r.a.store.db.Exec(`UPDATE comment_marks SET at = at - 7200 WHERE marker = ?`, escalationMarker)
			r.tick(t)
			if rulings() != 2 || r.fk.edits != edits {
				t.Fatalf("%d rulings, %d more edits of a correct comment", rulings(), r.fk.edits-edits)
			}
		})
	}
}

func TestDeciderPromptLetsAnUpstreamProbeLeaveTheRoster(t *testing.T) {
	cfg := &Config{}
	cfg.Forge.Repos = []string{"o/r"}
	p := deciderPrompt(cfg, deciderInput{Repo: "o/r", Issue: &Issue{Number: 1}, Now: time.Now()})
	const want = "## Managed repositories (follow_ups and done_probe may target only these, except an upstream_issue or upstream_pr probe)\no/r\n"
	if !strings.Contains(p, want) {
		t.Fatalf("the roster heading forbids an upstream_issue probe:\n%s", p)
	}
}
