package main

import (
	"bytes"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// kdeIssues are three small related issues and one unrelated one.
func kdeIssues(r *rig) {
	for n, title := range map[int]string{7: "fix(kde): panel overlaps the dock", 8: "fix(kde): clock font too small", 9: "fix(kde): tray icon blurry", 20: "Lifafa: quick reply"} {
		r.fk.issues[n] = &Issue{Number: n, Title: title, Body: "Small.", Labels: []Label{{"hive/actionable"}}}
	}
}

// bundleRig has bundling on for o/r and one worker at a time, so the first
// dispatch (issue 7, the longest waiting) forms the bundle.
func bundleRig(t *testing.T, env ...string) *rig {
	t.Helper()
	r := newRig(t, "auto-merge", env...)
	r.a.cfg.Governor.BundleMaxRepo = map[string]int{"o/r": 3}
	r.a.cfg.Governor.MaxParallel = 1
	kdeIssues(r)
	delete(r.fk.issues, 20)
	for i, n := range []int{7, 8, 9} {
		if _, err := r.a.store.Ensure("o/r", n, r.fk.issues[n].Title, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := r.a.store.db.Exec(`UPDATE beads SET stage_since = ? WHERE issue = ?`, time.Now().Add(time.Duration(i-10)*time.Hour).Unix(), n); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &buf
}

func (r *rig) openPRs() []*fakePR {
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	var out []*fakePR
	for _, p := range r.fk.prs {
		if p.State == "open" {
			out = append(out, p)
		}
	}
	return out
}

// bundledPR ticks once and returns the PR that took on all three issues.
func bundledPR(t *testing.T, r *rig) *fakePR {
	t.Helper()
	r.tick(t)
	prs := r.openPRs()
	if len(prs) != 1 {
		t.Fatalf("want one PR for the bundle, got %d", len(prs))
	}
	return prs[0]
}

// wantSingles checks that every issue is queued on its own again and that
// nothing was parked or handed to a person.
func wantSingles(t *testing.T, r *rig) {
	t.Helper()
	for _, n := range []int{7, 8, 9} {
		if b := r.bead(t, n); b.Stage != StActionable || b.PR != 0 || b.Escalated || b.Retries != 0 || b.DecideWhy != "" || b.OwnerRole != "" || b.Lease != 0 {
			t.Errorf("#%d is not a fresh single issue: %+v", n, b)
		}
		if st := r.a.store.bundleState(beadID("o/r", n)); st != "split" {
			t.Errorf("#%d: bundle state %q, want split", n, st)
		}
		if ls := r.fk.issues[n].Labels; len(ls) != 1 {
			t.Errorf("#%d: labels %v", n, ls)
		}
	}
}

func TestBundleOffByDefault(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.a.cfg.Governor.MaxParallel = 3
	kdeIssues(r)
	delete(r.fk.issues, 20)
	r.tick(t)
	if n := len(r.openPRs()); n != 3 {
		t.Fatalf("bundling is off: want 3 PRs, got %d", n)
	}
}

// Three related small issues share one PR; it closes them all, the
// companions follow the lead to merged, and the log counts the issues.
func TestBundleOnePRClosesAll(t *testing.T) {
	plog := filepath.Join(t.TempDir(), "prompts")
	r := bundleRig(t, "PROMPT_LOG="+plog)
	r.a.cfg.Governor.MaxParallel = 3 // free slots must not start a companion's own worker
	out := captureLog(t)
	pr := bundledPR(t, r)
	for _, n := range []int{7, 8, 9} {
		if !closingRE(n).MatchString(pr.Body) {
			t.Errorf("the PR does not close #%d:\n%s", n, pr.Body)
		}
	}
	if pr.Head.Ref != "hive-lite/7" {
		t.Errorf("head %s, want the lead's branch", pr.Head.Ref)
	}
	if msg := sh(t, r.remote, "git", "log", "-1", "--format=%B", "hive-lite/7"); !strings.Contains(msg, "Refs: #7, #8, #9") || strings.Contains(strings.ToLower(msg), "closes #") {
		t.Errorf("commit message:\n%s", msg)
	}
	r.fk.syncHeads(t, r.remote, "success")
	r.tick(t) // review; the companions follow
	for _, n := range []int{8, 9} {
		if b := r.bead(t, n); b.Stage != StPROpen || b.PR != pr.Number {
			t.Fatalf("#%d does not follow the lead: %+v", n, b)
		}
	}
	for i := 0; i < 3; i++ {
		r.tick(t)
	}
	if !pr.Merged || len(r.fk.prs) != 1 {
		t.Fatalf("merged %v, PRs %d", pr.Merged, len(r.fk.prs))
	}
	for _, n := range []int{7, 8, 9} {
		if b := r.bead(t, n); b.Stage != StMerged || b.PR != pr.Number {
			t.Errorf("#%d: %+v", n, b)
		}
	}
	if want := fmt.Sprintf("bundle merged: PR #%d closes 3 of 3 issues (#7, #8, #9)", pr.Number); !strings.Contains(out.String(), want) {
		t.Errorf("log lacks %q:\n%s", want, out)
	}
	data, _ := os.ReadFile(plog)
	for _, p := range strings.Split(string(data), "\n=====\n") {
		if strings.TrimSpace(p) != "" && (!strings.Contains(p, "Also in this PR: issue #8") || !strings.Contains(p, "Also in this PR: issue #9")) {
			t.Errorf("a prompt lacks the companions:\n%s", trunc(p, 400))
		}
	}
	if !strings.Contains(string(data), `"not_done"`) || !strings.Contains(string(data), "Check each issue it says it closes") {
		t.Error("the bundle's instructions are missing")
	}
}

// A bundle that keeps failing review or CI goes back to single issues: none
// is parked, none reaches the decider or a person, and each gets its own PR.
func TestBundleSplitsAfterRepeatedFailure(t *testing.T) {
	for _, tc := range []struct{ name, checks string }{{"review", "success"}, {"ci", "failure"}} {
		t.Run(tc.name, func(t *testing.T) {
			r := bundleRig(t, "RC_FIRST=99", "RC_COUNT="+filepath.Join(t.TempDir(), "n"))
			r.a.cfg.Roles.Decider = []string{"fake"}
			pr := bundledPR(t, r)
			rounds := 0
			for i := 0; i < 20 && pr.State == "open"; i++ {
				r.fk.syncHeads(t, r.remote, tc.checks)
				r.clearBackoff(t)
				r.tick(t)
				rounds = max(rounds, r.bead(t, 7).Retries)
			}
			if pr.State != "closed" || pr.Merged {
				t.Fatalf("the shared PR is still %s", pr.State)
			}
			if rounds != r.a.cfg.Governor.MaxRetries {
				t.Errorf("split after %d rounds, want %d", rounds, r.a.cfg.Governor.MaxRetries)
			}
			wantSingles(t, r)
			r.a.cfg.Governor.MaxParallel = 3
			for i := 0; i < 5 && len(r.openPRs()) < 3; i++ {
				r.clearBackoff(t)
				r.tick(t)
			}
			prs := r.openPRs()
			if len(prs) != 3 {
				t.Fatalf("want a PR for each issue, got %d", len(prs))
			}
			for _, p := range prs {
				if n := len(namedByPRs(map[int]*PRState{1: &p.PRState})); n != 1 {
					t.Errorf("a single PR names %d issues:\n%s", n, p.Body)
				}
			}
		})
	}
}

// The worker fails before there is a PR: the issues are worked alone, and
// the failure does not count against the lead.
func TestBundleSplitsWhenTheWorkerFails(t *testing.T) {
	r := bundleRig(t, "WORKER_NOCHANGE=1")
	r.a.cfg.Roles.Decider = []string{"fake"}
	r.tick(t)
	r.a.cfg.Agents["fake"].Env["WORKER_NOCHANGE"] = ""
	r.fk.issues[7].Labels = append(r.fk.issues[7].Labels, Label{"hive/hold"}) // keep the queue still
	r.fk.issues[8].Labels = append(r.fk.issues[8].Labels, Label{"hive/hold"})
	r.fk.issues[9].Labels = append(r.fk.issues[9].Labels, Label{"hive/hold"})
	r.tick(t)
	for _, n := range []int{7, 8, 9} {
		r.fk.issues[n].Labels = r.fk.issues[n].Labels[:1]
	}
	wantSingles(t, r)
}

// An outage is nobody's failure: the issues are freed and may share a PR
// again on the next try.
func TestBundleSurvivesAnOutage(t *testing.T) {
	r := bundleRig(t, "WORKER_FAIL=usage limit reached")
	r.tick(t)
	if b := r.bead(t, 8); b.Stage != StClaimed {
		t.Fatalf("the companion was not claimed: %+v", b)
	}
	r.tick(t)
	for _, n := range []int{8, 9} {
		if b := r.bead(t, n); b.Stage != StActionable || b.LastError != "" {
			t.Fatalf("#%d is not free: %+v", n, b)
		}
		if st := r.a.store.bundleState(beadID("o/r", n)); st != "" {
			t.Fatalf("#%d: bundle state %q", n, st)
		}
	}
	r.a.cfg.Agents["fake"].Env["WORKER_FAIL"] = ""
	r.a.roles.coolMu.Lock()
	r.a.roles.cool = map[string]time.Time{}
	r.a.roles.coolMu.Unlock()
	r.clearBackoff(t)
	if pr := bundledPR(t, r); !closingRE(9).MatchString(pr.Body) {
		t.Fatalf("not bundled again:\n%s", pr.Body)
	}
}

// After a restart a companion is not free (a contributor could take it)
// until the governor has seen whether the lead got its PR out.
func TestBundleAcrossARestart(t *testing.T) {
	for _, pushed := range []bool{false, true} {
		t.Run(fmt.Sprintf("pr=%v", pushed), func(t *testing.T) {
			r := bundleRig(t)
			if pushed {
				bundledPR(t, r)
				b := r.bead(t, 7) // the daemon died before it saved the PR
				b.PR, b.Stage = 0, StClaimed
				_ = r.a.store.Save(b)
			} else if err := r.a.store.OpenBundle("o/r#7", []string{"o/r#8", "o/r#9"}); err != nil {
				t.Fatal(err)
			}
			if err := r.a.store.ClearLeases(); err != nil {
				t.Fatal(err)
			}
			if b := r.bead(t, 8); b.Stage != StClaimed {
				t.Fatalf("the companion is free before the first tick: %+v", b)
			}
			r.a.cfg.Governor.MaxParallel = 0 // look at the reconcile alone
			r.fk.syncHeads(t, r.remote, "pending")
			r.tick(t)
			b := r.bead(t, 8)
			if pushed && (b.Stage != StPROpen || b.PR == 0) || !pushed && b.Stage != StActionable {
				t.Fatalf("after the first tick: %+v", b)
			}
		})
	}
}

// not_done leaves an issue out of the PR, and frees it at once.
func TestBundleWorkerLeavesOneOut(t *testing.T) {
	r := bundleRig(t)
	agent := filepath.Join(t.TempDir(), "agent.sh")
	os.WriteFile(agent, []byte("#!/bin/sh\ncat >/dev/null\necho x >> README.md\necho '{\"summary\":\"Did two. fixes #9 later\",\"title\":\"fix(kde): two\",\"not_done\":[9]}'\n"), 0o755)
	r.a.cfg.Agents["fake"].Cmd = []string{agent}
	pr := bundledPR(t, r)
	if !closingRE(7).MatchString(pr.Body) || !closingRE(8).MatchString(pr.Body) || closingRE(9).MatchString(pr.Body) || strings.Contains(pr.Body, "Refs #9 (part") {
		t.Fatalf("want #7 and #8 closed and #9 left open:\n%s", pr.Body)
	}
	if b := r.bead(t, 9); b.Stage != StActionable || r.a.store.bundleState("o/r#9") != "split" {
		t.Fatalf("#9 is not free: %+v", b)
	}
	if b := r.bead(t, 8); b.Stage == StActionable {
		t.Fatalf("#8 left the bundle: %+v", b)
	}
}

func TestLeftOpen(t *testing.T) {
	b, two := &Bead{Issue: 7}, []int{8, 9}
	for _, tc := range []struct {
		others []int
		ans    workerAnswer
		want   string
	}{
		{nil, workerAnswer{Summary: "done"}, "[]"},
		{nil, workerAnswer{Summary: "done", Partial: true}, "[7]"},
		{nil, workerAnswer{Summary: "done", NotDone: []int{7}}, "[]"}, // not a bundle: only partial counts
		{two, workerAnswer{Summary: "done"}, "[]"},
		{two, workerAnswer{Summary: "done", Partial: true}, "[7 8 9]"}, // it does not say which
		{two, workerAnswer{Summary: "#8 stays open", Partial: true, NotDone: []int{8}}, "[8]"},
		{two, workerAnswer{Summary: "Refs #9"}, "[9]"},
	} {
		if got := fmt.Sprint(leftOpen(b, tc.others, tc.ans)); got != tc.want {
			t.Errorf("%+v: %s, want %s", tc.ans, got, tc.want)
		}
	}
}

// A person's hold, or closing one of the issues, takes the bundle apart
// instead of merging what they stopped.
func TestBundleSplitsWhenAPersonStopsAnIssue(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func(r *rig)
	}{
		{"companion held", func(r *rig) {
			r.fk.issues[8].Labels = append(r.fk.issues[8].Labels, Label{"hive/hold"})
		}},
		{"lead held", func(r *rig) { r.fk.issues[7].Labels = append(r.fk.issues[7].Labels, Label{"hive/hold"}) }},
		{"companion parked", func(r *rig) {
			r.fk.issues[9].Labels = append(r.fk.issues[9].Labels, Label{"needs-human"})
		}},
		{"companion closed", func(r *rig) { r.fk.closed[8] = "not_planned" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := bundleRig(t)
			pr := bundledPR(t, r)
			r.fk.syncHeads(t, r.remote, "success")
			tc.stop(r)
			r.tick(t)
			if pr.State != "closed" || pr.Merged {
				t.Fatalf("the shared PR is %s", pr.State)
			}
			for _, n := range []int{7, 8, 9} {
				if b := r.bead(t, n); b.Stage != StActionable || b.PR != 0 {
					t.Errorf("#%d: %+v", n, b)
				}
			}
		})
	}
}

// The merge queue merges on GitHub's side and closes the issues before
// hive-lite hears of it: that is a merge, not a person closing them.
func TestBundleMergedByTheQueue(t *testing.T) {
	r := bundleRig(t)
	pr := bundledPR(t, r)
	r.fk.syncHeads(t, r.remote, "pending")
	r.tick(t)
	r.fk.mu.Lock()
	pr.Merged, pr.State = true, "closed"
	r.fk.closed[7], r.fk.closed[8], r.fk.closed[9] = "completed", "completed", "completed"
	r.fk.mu.Unlock()
	r.tick(t)
	r.tick(t)
	for _, n := range []int{7, 8, 9} {
		if b := r.bead(t, n); b.Stage != StMerged {
			t.Errorf("#%d: %+v", n, b)
		}
	}
	if st := r.a.store.bundleState("o/r#8"); st != "merged" {
		t.Errorf("bundle state %q", st)
	}
}

// A person closes the shared PR: every issue starts over, alone.
func TestBundlePRClosedByAPerson(t *testing.T) {
	r := bundleRig(t)
	pr := bundledPR(t, r)
	r.fk.syncHeads(t, r.remote, "pending")
	r.tick(t)
	r.fk.mu.Lock()
	pr.State = "closed"
	r.fk.mu.Unlock()
	r.a.cfg.Governor.MaxParallel = 0
	r.tick(t)
	r.tick(t)
	wantSingles(t, r)
}

// A bundle that turns out to change a guarded path never gets to a review.
func TestBundleTouchingAGuardedPathSplits(t *testing.T) {
	r := bundleRig(t)
	r.a.cfg.Governor.GuardedPaths = []string{"o/r:README.md"} // what the fake worker changes
	pr := bundledPR(t, r)
	r.fk.syncHeads(t, r.remote, "success")
	r.tick(t)
	if pr.State != "closed" || len(pr.reviews) != 0 {
		t.Fatalf("PR %s with %d reviews", pr.State, len(pr.reviews))
	}
	wantSingles(t, r)
}

// GitHub refuses to close the PR: nothing is parked and nothing is half
// split; a later tick finishes it.
func TestBundleSplitWaitsForGitHub(t *testing.T) {
	r := bundleRig(t)
	r.a.cfg.Roles.Decider = []string{"fake"}
	pr := bundledPR(t, r)
	r.fk.syncHeads(t, r.remote, "failure")
	b := r.bead(t, 7)
	b.Retries, b.HeadSHA = r.a.cfg.Governor.MaxRetries, pr.Head.SHA
	_ = r.a.store.Save(b)
	r.fk.patchPRErr = true
	r.tick(t)
	if b := r.bead(t, 7); b.Escalated || b.Decisions != 0 || b.PR != pr.Number || r.a.store.bundleState("o/r#8") != "open" {
		t.Fatalf("half split or parked: %+v", b)
	}
	r.fk.patchPRErr = false
	r.tick(t)
	if pr.State != "closed" {
		t.Fatal("the PR is still open")
	}
	wantSingles(t, r)
}

func TestOpenBundleNeedsFreeCompanions(t *testing.T) {
	r := bundleRig(t)
	b := r.bead(t, 9)
	b.Stage = StPROpen
	_ = r.a.store.Save(b)
	if err := r.a.store.OpenBundle("o/r#7", []string{"o/r#8", "o/r#9"}); err == nil {
		t.Fatal("bundled an issue that has moved on")
	}
	if b := r.bead(t, 8); b.Stage != StActionable || r.a.store.bundleState("o/r#7") != "" {
		t.Fatalf("a refused bundle left traces: %+v", b)
	}
}

func TestPickBundle(t *testing.T) {
	r := newRig(t, "auto-merge")
	cfg := r.a.cfg
	cfg.Governor.GuardedPaths = []string{"o/r:deploy/"}
	mk := func(n int, title, body string, labels ...string) candidate {
		is := &Issue{Number: n, Title: title, Body: body}
		for _, l := range labels {
			is.Labels = append(is.Labels, Label{l})
		}
		return candidate{bead: &Bead{ID: beadID("o/r", n), Repo: "o/r", Issue: n, Stage: StActionable}, issue: is, role: "worker"}
	}
	pick := func(c candidate, peers ...candidate) string {
		var ns []int
		for _, p := range r.a.gov.pickBundle(c, append([]candidate{c}, peers...)) {
			ns = append(ns, p.bead.Issue)
		}
		return fmt.Sprint(ns)
	}
	lead := mk(1, "fix(kde): panel gap", "In src/kde/panel.rs the gap is wrong.", "area/shell")
	if got := pick(lead, mk(2, "fix(kde): clock", "")); got != "[]" {
		t.Fatalf("off, but picked %s", got)
	}
	cfg.Governor.BundleMaxRepo = map[string]int{"O/R": 3}

	// the most related first (a shared directory and the scope), then the
	// lowest number, at most two companions
	if got := pick(lead, mk(5, "fix(kde): clock", ""), mk(3, "fix(kde): tray", ""), mk(4, "fix(kde): dock", "See src/kde/dock.rs."), mk(2, "Unrelated work elsewhere", "")); got != "[4 3]" {
		t.Errorf("picked %s, want [4 3]", got)
	}
	cfg.Governor.BundleMaxRepo["O/R"] = 2
	if got := pick(lead, mk(5, "fix(kde): clock", ""), mk(3, "fix(kde): tray", "")); got != "[3]" {
		t.Errorf("cap 2: picked %s", got)
	}
	cfg.Governor.BundleMaxRepo["O/R"] = 3
	if got := pick(lead, mk(3, "Panel hides behind windows", "", "area/shell")); got != "[3]" {
		t.Errorf("label and title word: picked %s", got)
	}
	if got := pick(lead, mk(3, "Lock screen wallpaper", "", "area/shell")); got != "[]" {
		t.Errorf("an area label alone is not enough: picked %s", got)
	}

	near := func(change func(c *candidate)) candidate {
		c := mk(3, "fix(kde): tray", "")
		change(&c)
		return c
	}
	for name, c := range map[string]candidate{
		"long":              near(func(c *candidate) { c.issue.Body = strings.Repeat("x", bundleBody+1) }),
		"task list":         near(func(c *candidate) { c.issue.Body = strings.Repeat("- [ ] step\n", 4) }),
		"security label":    near(func(c *candidate) { c.issue.Labels = []Label{{"security"}} }),
		"security text":     near(func(c *candidate) { c.issue.Body = "leaks the API token" }),
		"guarded path":      near(func(c *candidate) { c.issue.Body = "edit deploy/x" }),
		"workflow":          near(func(c *candidate) { c.issue.Body = "edit .github/workflows/a.yml" }),
		"feature label":     near(func(c *candidate) { c.issue.Labels = []Label{{"enhancement"}} }),
		"feature title":     near(func(c *candidate) { c.issue.Title = "feat(kde): tray" }),
		"epic":              near(func(c *candidate) { c.issue.Labels = []Label{{"epic"}} }),
		"partly done":       near(func(c *candidate) { c.issue.Labels = []Label{{"hive/partially-addressed"}} }),
		"covered label":     near(func(c *candidate) { c.issue.Labels = []Label{{"stage/040-covered-by-pr"}} }),
		"held":              near(func(c *candidate) { c.issue.Labels = []Label{{"hive/hold"}} }),
		"parked":            near(func(c *candidate) { c.issue.Labels = []Label{{"needs-human"}} }),
		"has a PR":          near(func(c *candidate) { c.pr = &PRState{} }),
		"named by a PR":     near(func(c *candidate) { c.covered = true }),
		"failed before":     near(func(c *candidate) { c.bead.Retries = 1 }),
		"ruled on":          near(func(c *candidate) { c.bead.Direction = "x" }),
		"next part":         near(func(c *candidate) { c.bead.LastError = nextPartMark + "4" }),
		"another repo":      near(func(c *candidate) { c.bead.Repo = "o/other" }),
		"a fix round":       near(func(c *candidate) { c.fb = &Feedback{Why: "ci"} }),
		"for the decider":   near(func(c *candidate) { c.role = "decider" }),
		"split once before": mk(6, "fix(kde): tray", ""),
	} {
		if name == "split once before" {
			for _, n := range []int{6, 66} {
				if _, err := r.a.store.Ensure("o/r", n, "x", ""); err != nil {
					t.Fatal(err)
				}
			}
			if err := r.a.store.OpenBundle("o/r#66", []string{"o/r#6"}); err != nil {
				t.Fatal(err)
			}
			_ = r.a.store.EndBundle("o/r#66", "split")
		}
		if got := pick(lead, c); got != "[]" {
			t.Errorf("%s: picked as a companion", name)
		}
		if name != "another repo" && pick(c, lead) != "[]" {
			t.Errorf("%s: took a companion", name)
		}
	}
}

func TestTitleScope(t *testing.T) {
	for title, want := range map[string]string{
		"fix(kde): x": "kde", "[render-real] decks are amber": "render-real", "Tables: match Calc": "tables", "bootc-migrate: keeps the tag": "bootc-migrate",
		"fix: x": "", "Release MSIX is NotSigned": "", "Snapper": "",
	} {
		if got := titleScope(title); got != want {
			t.Errorf("%q: %q, want %q", title, got, want)
		}
	}
}

func TestBundleMaxRepoValidated(t *testing.T) {
	r := newRig(t, "auto-merge")
	for _, tc := range []struct {
		m  map[string]int
		ok bool
	}{{nil, true}, {map[string]int{"o/r": 3}, true}, {map[string]int{"o/r": 0}, true}, {map[string]int{"o/r": 4}, false}, {map[string]int{"r": 2}, false}} {
		r.a.cfg.Governor.BundleMaxRepo = tc.m
		if err := r.a.cfg.validate(); (err == nil) != tc.ok {
			t.Errorf("%v: %v", tc.m, err)
		}
	}
}

// A person who names an issue in an open PR has it in hand.
func TestNamedByPRs(t *testing.T) {
	got := namedByPRs(map[int]*PRState{1: {PR: PR{Title: "x", Body: "Closes #4\nRefs #5, see #6"}}})
	if !got[4] || !got[5] || got[6] {
		t.Fatalf("%v", got)
	}
}

// A fix round that rewrites a bundle's PR body keeps the PR's link to every
// issue it works, and closes none the worker left out.
func TestBundleFixRoundTextKeepsEveryLink(t *testing.T) {
	for _, tc := range []struct {
		name, change, answer string
		open                 int
	}{
		{"text only", "", `{"summary":"Rewrote the description."}`, 0},
		{"with code", "echo y >> README.md", `{"summary":"Fixed it and rewrote the description."}`, 0},
		{"one left out", "", `{"summary":"Rewrote the description.","not_done":[9]}`, 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := bundleRig(t, "RC_FIRST=1", "RC_COUNT="+filepath.Join(t.TempDir(), "n"))
			pr := bundledPR(t, r)
			r.fk.syncHeads(t, r.remote, "success")
			r.tick(t) // reviewer requests changes
			agent := filepath.Join(t.TempDir(), "agent.sh")
			os.WriteFile(agent, []byte("#!/bin/sh\ncat >/dev/null\nmkdir -p .hive\n"+tc.change+
				"\necho 'New text. Closes #8. Fixes #300.' > "+prBodyPath+"\necho '"+tc.answer+"'\n"), 0o755)
			r.a.cfg.Agents["fake"].Cmd = []string{agent}
			r.tick(t) // the fix round
			if !strings.Contains(pr.Body, "New text.") || closingRE(300).MatchString(pr.Body) {
				t.Fatalf("the body was not rewritten:\n%s", pr.Body)
			}
			for _, n := range []int{7, 8, 9} {
				if got, want := closingRE(n).MatchString(pr.Body), n != tc.open; got != want {
					t.Errorf("closes #%d: %v, want %v:\n%s", n, got, want, pr.Body)
				}
			}
		})
	}
}

// A no-change round that writes a new title and says the work is partial
// does both: the title changes and the PR stops closing the issue.
func TestFixRoundTitleAndPartialBothApply(t *testing.T) {
	r := newRig(t, "auto-merge", "RC_FIRST=1", "RC_COUNT="+filepath.Join(t.TempDir(), "n"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	pr := r.fk.onlyPR()
	r.fk.syncHeads(t, r.remote, "success")
	r.tick(t) // reviewer requests changes
	agent := filepath.Join(t.TempDir(), "agent.sh")
	os.WriteFile(agent, []byte("#!/bin/sh\ncat >/dev/null\nmkdir -p .hive\necho 'docs: first part' > "+prTitlePath+
		"\necho '{\"summary\":\"Only the first part.\",\"partial\":true}'\n"), 0o755)
	r.a.cfg.Agents["fake"].Cmd = []string{agent}
	r.tick(t) // the fix round
	if pr.Title != "docs: first part" || closingRE(7).MatchString(pr.Body) || !strings.Contains(pr.Body, "Refs #7") {
		t.Fatalf("title %q, body:\n%s", pr.Title, pr.Body)
	}
}
