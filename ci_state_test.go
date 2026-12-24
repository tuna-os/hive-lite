package main

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestCIFailureFixRound(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "failure")
	r.tick(t)
	b := r.bead(t, 8)
	if b.Retries != 1 || b.CIHandledSHA == "" {
		t.Fatalf("fix: %+v", b)
	}
	if n := strings.Count(sh(t, r.remote, "git", "log", "--oneline", "hive-lite/8"), "\n"); n != 3 {
		t.Fatalf("want init + work + fix commits, got %d", n)
	}
}

func TestCIRedOnBaseGoesToDecider(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", "PROMPT_LOG="+log))
	r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.onlyPR().Base.Ref = "v4"
	r.fk.requiredOn = map[string][]string{"v4": {"build"}} // one it does not require is forgiven, as on main
	r.fk.checks["v4"] = "build-red"
	r.fk.syncHeads(t, r.remote, "build-red")
	r.tick(t)
	b := r.bead(t, 8)
	pl, _ := os.ReadFile(log)
	if b.Retries != 0 || b.Stage == StFixing {
		t.Fatalf("a CI fix round ran for a check red on the base: %+v", b)
	}
	if !strings.Contains(string(pl), "build fail on the head and also fail on v4") {
		t.Fatalf("reason does not name the check and base:\n%s", pl)
	}
}

func TestMainWideFailureGroupedOnce(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_COUNT", "0")
	t.Run("same required failure creates one issue and waits for it to close", func(t *testing.T) {
		r := newRig(t, "auto-merge")
		r.fk.required = []string{"Lint"}
		r.fk.issues[7] = &Issue{Number: 7, Title: "first", Labels: []Label{{"hive/actionable"}}}
		r.fk.issues[8] = &Issue{Number: 8, Title: "second", Labels: []Label{{"hive/actionable"}}}
		r.tick(t)
		setMainBreakageChecks(t, r, "same failure", "same failure", "same failure")

		r.tick(t)
		var mainIssue *Issue
		for _, is := range r.fk.issues {
			if strings.Contains(is.Body, "<!-- hive-lite:main-breakage:") {
				mainIssue = is
			}
		}
		if mainIssue == nil || !hasLabel(mainIssue.Labels, r.a.cfg.Labels.Actionable) {
			t.Fatalf("no actionable main-breakage issue: %+v", mainIssue)
		}
		if strings.Count(mainIssue.Body, "#7") != 1 || strings.Count(mainIssue.Body, "#8") != 1 {
			t.Fatalf("main-breakage issue does not name both items:\n%s", mainIssue.Body)
		}
		for _, n := range []int{7, 8} {
			b := r.bead(t, n)
			if b.Stage != StWaiting || !strings.Contains(b.WaitThen, "main-breakage-issue:"+strconv.Itoa(mainIssue.Number)) {
				t.Fatalf("item #%d is not waiting on issue #%d: %+v", n, mainIssue.Number, b)
			}
			if b.Escalated || hasLabel(r.fk.issues[n].Labels, r.a.cfg.Labels.NeedsHuman) || hasLabel(r.fk.issues[n].Labels, r.a.cfg.Labels.Operator) {
				t.Fatalf("item #%d was separately escalated: %+v", n, b)
			}
		}
		count := 0
		for _, is := range r.fk.issues {
			if strings.Contains(is.Body, "<!-- hive-lite:main-breakage:") {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("got %d main-breakage issues, want one", count)
		}

		r.fk.closed[mainIssue.Number] = "completed"
		r.fk.checkRuns["main"][0].Conclusion = "success"
		for _, n := range []int{7, 8} {
			b := r.bead(t, n)
			b.WaitUntil = time.Now().Add(-time.Minute).Unix()
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
		}
		r.tick(t)
		for _, n := range []int{7, 8} {
			if b := r.bead(t, n); b.Stage == StWaiting {
				t.Fatalf("item #%d remained waiting after issue #%d closed: %+v", n, mainIssue.Number, b)
			}
		}
	})

	t.Run("different signatures still escalate separately", func(t *testing.T) {
		r := withDecider(newRig(t, "auto-merge",
			`DECISION_JSON={"decision":"ESCALATE","rationale":"Needs an operator.","evidence":[{"kind":"file","ref":"README.md","claim":"the file"}]}`))
		r.fk.required = []string{"Lint"}
		r.fk.issues[7] = &Issue{Number: 7, Title: "first", Labels: []Label{{"hive/actionable"}}}
		r.fk.issues[8] = &Issue{Number: 8, Title: "second", Labels: []Label{{"hive/actionable"}}}
		r.tick(t)
		setMainBreakageChecks(t, r, "main failure", "failure one", "failure two")
		r.tick(t)

		for _, n := range []int{7, 8} {
			for i := 0; i < 3 && !r.bead(t, n).Escalated; i++ {
				r.tick(t)
			}
			if b := r.bead(t, n); !b.Escalated || b.Stage != StNeedsHuman {
				t.Fatalf("item #%d did not escalate normally: %+v", n, b)
			}
		}
		for _, is := range r.fk.issues {
			if strings.Contains(is.Body, "<!-- hive-lite:main-breakage:") {
				t.Fatalf("different signatures shared issue #%d", is.Number)
			}
		}
	})

	t.Run("green main keeps normal escalation path", func(t *testing.T) {
		r := withDecider(newRig(t, "auto-merge",
			`DECISION_JSON={"decision":"ESCALATE","rationale":"Needs an operator.","evidence":[{"kind":"file","ref":"README.md","claim":"the file"}]}`))
		r.fk.required = []string{"Lint"}
		r.fk.issues[7] = &Issue{Number: 7, Title: "first", Labels: []Label{{"hive/actionable"}}}
		r.fk.issues[8] = &Issue{Number: 8, Title: "second", Labels: []Label{{"hive/actionable"}}}
		r.tick(t)
		setMainBreakageChecks(t, r, "", "same failure", "same failure")
		for _, n := range []int{7, 8} {
			b := r.bead(t, n)
			b.Retries = r.a.cfg.Governor.MaxRetries
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
		}
		r.tick(t)

		for _, n := range []int{7, 8} {
			for i := 0; i < 3 && !r.bead(t, n).Escalated; i++ {
				r.tick(t)
			}
			if b := r.bead(t, n); !b.Escalated || b.Stage != StNeedsHuman {
				t.Fatalf("item #%d did not escalate normally: %+v", n, b)
			}
		}
		for _, is := range r.fk.issues {
			if strings.Contains(is.Body, "<!-- hive-lite:main-breakage:") {
				t.Fatalf("green main created a breakage issue #%d", is.Number)
			}
		}
	})

	t.Run("same required commit status failure groups once", func(t *testing.T) {
		r := newRig(t, "auto-merge")
		r.fk.required = []string{"Lint"}
		r.fk.issues[7] = &Issue{Number: 7, Title: "first", Labels: []Label{{"hive/actionable"}}}
		r.fk.issues[8] = &Issue{Number: 8, Title: "second", Labels: []Label{{"hive/actionable"}}}
		r.tick(t)
		r.fk.syncHeads(t, r.remote, "")
		const description = "dependency repository is unavailable"
		r.fk.statuses = map[string][]commitStatus{"main": {
			{Context: "Lint", State: "failure", Description: description},
		}}
		for _, n := range []int{7, 8} {
			var pr *fakePR
			for _, candidate := range r.fk.prs {
				if candidate.Head.Ref == branchFor(n) {
					pr = candidate
					break
				}
			}
			if pr == nil {
				t.Fatalf("no PR for issue #%d", n)
			}
			state := "failure"
			if n == 8 {
				state = "error"
			}
			r.fk.statuses[pr.Head.SHA] = []commitStatus{
				{Context: "Lint", State: state, Description: description},
			}
		}

		r.tick(t)
		var mainIssue *Issue
		count := 0
		for _, is := range r.fk.issues {
			if strings.Contains(is.Body, "<!-- hive-lite:main-breakage:") {
				mainIssue = is
				count++
			}
		}
		if count != 1 || mainIssue == nil || !hasLabel(mainIssue.Labels, r.a.cfg.Labels.Actionable) {
			t.Fatalf("got %d actionable main-breakage issues, issue=%+v", count, mainIssue)
		}
		for _, n := range []int{7, 8} {
			b := r.bead(t, n)
			if b.Stage != StWaiting || b.WaitThen != mainBreakageWaitMark+strconv.Itoa(mainIssue.Number) {
				t.Fatalf("item #%d is not waiting on issue #%d: %+v", n, mainIssue.Number, b)
			}
		}
	})

	t.Run("rules read failure does not stop reconciliation", func(t *testing.T) {
		r := newRig(t, "auto-merge")
		r.fk.required = []string{"Lint"}
		r.fk.issues[7] = &Issue{Number: 7, Title: "first", Labels: []Label{{"hive/actionable"}}}
		r.fk.issues[8] = &Issue{Number: 8, Title: "second", Labels: []Label{{"hive/actionable"}}}
		r.tick(t)
		r.fk.rulesErr = true

		if _, err := r.a.gov.reconcile(context.Background(), "o/r"); err != nil {
			t.Fatalf("reconcile stopped on optional rules read failure: %v", err)
		}
		for _, n := range []int{7, 8} {
			b := r.bead(t, n)
			if b.Stage != StPROpen || b.Escalated {
				t.Fatalf("item #%d did not continue normally: %+v", n, b)
			}
		}
	})
}

func TestCIRedOnHeadOnlyStillFixed(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.onlyPR().Base.Ref = "v4"
	r.fk.checks["v4"] = "success"
	r.fk.syncHeads(t, r.remote, "build-red")
	r.tick(t)
	if b := r.bead(t, 8); b.Retries != 1 {
		t.Fatalf("no fix round for a head-only failure: %+v", b)
	}
}

func TestCIMixedKeepsOnlyHeadFailures(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.onlyPR().Base.Ref = "v4"
	r.fk.checks["v4"] = "build-red"
	r.fk.syncHeads(t, r.remote, "build-lint-red")
	ci, err := r.a.forge.CIState(context.Background(), "o/r", "", r.fk.onlyPR().Head.SHA)
	if err != nil || len(ci.Failed) != 2 {
		t.Fatalf("fixture: %+v %v", ci, err)
	}
	own, onBase := r.a.forge.splitOnBase(context.Background(), "o/r", "v4", ci.Failed)
	if len(own) != 1 || own[0].Name != "Lint" || len(onBase) != 1 || onBase[0].Name != "build" {
		t.Fatalf("split: own=%v base=%v", own, onBase)
	}
	if own, _ := r.a.forge.splitOnBase(context.Background(), "o/r", "nope", ci.Failed); len(own) != 2 {
		t.Fatalf("an unreadable/green base must keep every failure: %v", own)
	}
	r.tick(t)
	if b := r.bead(t, 8); b.Retries != 1 {
		t.Fatalf("mixed failure got no fix round: %+v", b)
	}
}

func TestCIReadsEveryCheckRunPage(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.checks["abc"] = "failure-on-page-2"
	ci, err := r.a.forge.CIState(context.Background(), "o/r", "", "abc")
	if err != nil || ci.State != "failure" || len(ci.Failed) != 1 || ci.Failed[0].Name != "Lint" {
		t.Fatalf("CI over two pages: %+v %v", ci, err)
	}
}

func TestCIUsesLatestRunOfEachCheck(t *testing.T) {
	r := newRig(t, "auto-merge")
	for mode, want := range map[string]string{"rerun-green": "success", "rerun-red": "failure"} {
		r.fk.checks["abc"+mode] = mode
		ci, err := r.a.forge.CIState(context.Background(), "o/r", "", "abc"+mode)
		if err != nil || ci.State != want {
			t.Errorf("%s: state %q (err %v), want %s", mode, ci.State, err, want)
		}
	}
}

func TestCIGatesOnRequiredChecks(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.required = []string{"Lint"}
	for mode, want := range map[string]string{"matrix": "success", "matrix-lint-red": "failure", "matrix-no-lint": "pending"} {
		r.fk.checks["sha-"+mode] = mode
		ci, err := r.a.forge.CIState(context.Background(), "o/r", "", "sha-"+mode)
		if err != nil || ci.State != want {
			t.Errorf("%s: state %q (err %v), want %s", mode, ci.State, err, want)
		}
		if mode == "matrix" && ci.HeadState != "failure" {
			t.Errorf("%s: head state %q, want failure", mode, ci.HeadState)
		}
	}
	r2 := newRig(t, "auto-merge")
	r2.fk.checks["m"] = "matrix"
	if ci, _ := r2.a.forge.CIState(context.Background(), "o/r", "", "m"); ci.State != "failure" {
		t.Errorf("without rules a failing check must block, got %s", ci.State)
	}
	r3 := newRig(t, "auto-merge")
	r3.fk.rulesErr = true
	r3.fk.checks["m"] = "success"
	if ci, _ := r3.a.forge.CIState(context.Background(), "o/r", "", "m"); ci.State != "pending" {
		t.Errorf("unreadable rules must be a wait, got %s", ci.State)
	}
}

func TestDeciderSeesCheckNamesAndRejection(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.required = []string{"hive-lite-test"}
	r.fk.checkRuns = map[string][]CheckRun{}
	r.fk.checkRuns["s"] = []CheckRun{{
		Name: "Pipelines as Code CI / hive-lite-test", Status: "completed", Conclusion: "cancelled",
	}}
	ci, err := r.a.forge.CIState(context.Background(), "o/r", "", "s")
	if err != nil {
		t.Fatal(err)
	}
	if ci.State != "pending" {
		t.Fatalf("missing required check state = %q, want pending", ci.State)
	}
	if n := ciNote(ci); !strings.Contains(n, "hive-lite-test: expected") ||
		strings.Contains(n, "cite a check by one of these exact names):\n- hive-lite-test") {
		t.Errorf("missing required check must be described as expected, not citeable:\n%s", n)
	}
	r2 := newRig(t, "auto-merge")
	r2.fk.checks["s"] = "success"
	ci, _ = r2.a.forge.CIState(context.Background(), "o/r", "", "s")
	if n := ciNote(ci); !strings.Contains(n, "- test: success") {
		t.Errorf("green check missing from the note:\n%s", n)
	}
	note := rejectedNote(`opus: evidence does not check out: check "CI": no check run of that name on 364747cdc`)
	if !strings.Contains(note, `check "CI": no check run of that name`) {
		t.Errorf("rejection note: %q", note)
	}
	if rejectedNote("merge: boom") != "" {
		t.Error("a note for an unrelated error")
	}
}

func TestFailureAlsoOnDefaultBranchDoesNotBlock(t *testing.T) {
	r := newRig(t, "auto-merge")
	ctx := context.Background()
	r.fk.checks["pr"] = "failure"
	r.fk.checks["main"] = "failure"
	if ci, err := r.a.forge.CIState(ctx, "o/r", "", "pr"); err != nil || ci.State != "success" {
		t.Fatalf("red on main too: state %q err %v", ci.State, err)
	}
	r.fk.checks["main"] = "success"
	if ci, _ := r.a.forge.CIState(ctx, "o/r", "", "pr"); ci.State != "failure" {
		t.Fatalf("green on main, red on the PR: state %q", ci.State)
	}
}

func TestMissingRequiredCheckStillSurfacesThePRsFailure(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.required = []string{"Lint"}
	r.fk.checks["pr"] = "matrix-no-lint-red"
	r.fk.checks["main"] = "matrix-no-lint"
	ci, err := r.a.forge.CIState(context.Background(), "o/r", "", "pr")
	if err != nil || ci.State != "failure" || len(ci.Failed) != 1 || ci.Failed[0].Name != "sailfin:tuna" {
		t.Fatalf("PR-caused failure hidden behind a missing required check: %+v err %v", ci, err)
	}
	r.fk.checks["main"] = "matrix-no-lint-red"
	if ci, _ := r.a.forge.CIState(context.Background(), "o/r", "", "pr"); ci.State != "pending" {
		t.Fatalf("a failure main shares must not block: %q", ci.State)
	}
}

func TestReviewerSeesChecksThatHaveNotPassed(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r := newRig(t, "auto-merge", "PROMPT_LOG="+log)
	r.fk.required = []string{"Lint"}
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "matrix")
	r.tick(t)
	b, _ := os.ReadFile(log)
	var review string
	for _, p := range strings.Split(string(b), "=====") {
		if strings.Contains(p, "independent reviewer") {
			review = p
		}
	}
	if review == "" || !strings.Contains(review, "- sailfin:tuna: failure") || strings.Contains(review, "- Lint: success") {
		t.Fatalf("reviewer prompt lacks the checks that have not passed:\n%s", review)
	}
	if !strings.Contains(reviewerRules, "names a CI check as its measurement") {
		t.Fatal("reviewer is not told to hold a PR whose own measurement failed")
	}
}

func TestDeciderSeesChecksThatHaveNotPassed(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", "PROMPT_LOG="+log))
	r.fk.required = []string{"Lint"}
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "matrix")
	pr := r.fk.onlyPR()
	if _, err := r.a.roles.Decide(context.Background(), r.bead(t, 7), r.fk.issues[7], &pr.PRState); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(log)
	var dec string
	for _, p := range strings.Split(string(b), "=====") {
		if strings.Contains(p, "You decide on behalf of the maintainer") {
			dec = p
		}
	}
	if !strings.Contains(dec, "Head branch: hive-lite/7") {
		t.Fatalf("decider prompt does not name the PR's head branch:\n%s", dec)
	}
	if !strings.Contains(dec, "- sailfin:tuna: failure") {
		t.Fatalf("decider prompt lacks the failed non-required check:\n%s", dec)
	}
	if !strings.Contains(deciderRules, "is not green CI") {
		t.Fatal("decider not told that a failed check is not green")
	}
}
