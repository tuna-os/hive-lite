package main

import (
	"strings"
	"testing"
	"time"
)

// A PR its author left (same repo, untouched for two days, naming its
// issue) becomes that issue's item: hive-lite continues it on its own
// branch with the author credited and closes the original. Fresh PRs, bot
// PRs, held PRs and PRs that name no issue are left alone.
func TestLeftPRsAreCarriedOn(t *testing.T) {
	r := newRig(t, "auto-merge")
	old := time.Now().Add(-72 * time.Hour)
	sh(t, r.remote, "git", "update-ref", "refs/pull/55/head", "main")
	add := func(n int, login, ref, body string, updated time.Time, labels ...string) {
		p := &fakePR{PRState: PRState{PR: PR{Number: n, Title: "feat: thing " + ref, Body: body}, State: "open"}}
		p.Head.Ref, p.Head.SHA, p.Base.Ref = ref, "abc", "main"
		p.Head.Repo = &struct {
			FullName string `json:"full_name"`
		}{"o/r"}
		p.User, p.UpdatedAt = User{login}, updated
		for _, l := range labels {
			p.Labels = append(p.Labels, Label{l})
		}
		r.fk.prs[n] = p
	}
	for _, n := range []int{7, 8, 9, 10, 11} {
		r.fk.issues[n] = &Issue{Number: n, Title: "issue", Body: "x", State: "open"}
	}
	add(55, "boss", "feat/x", "Does the thing.\n\nCloses #7", old)
	add(56, "boss", "feat/y", "Closes #8", time.Now())                // fresh: its author may be on it
	add(57, "renovate[bot]", "renovate/z", "Closes #9", old)          // a bot's
	add(58, "boss", "feat/w", "Closes #10", old, r.a.cfg.Labels.Hold) // held
	add(59, "boss", "feat/v", "no issue named here", old)             // nothing to attach it to
	r.a.cfg.Governor.MaxOpenPRs = 1                                   // under the cap: carry on
	r.tick(t)

	b := r.bead(t, 7)
	if b.PR == 0 || b.PR == 55 || b.AuthorAgent != "adopted:boss" || b.Stage != StPROpen {
		t.Fatalf("the left PR was not carried on: %+v", b)
	}
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	np := r.fk.prs[b.PR]
	if np == nil || np.Head.Ref != "hive-lite/7" || !strings.Contains(np.Body, "Continues #55") ||
		!strings.Contains(np.Body, "Closes #7") || !strings.Contains(np.Body, "Co-authored-by: boss") {
		t.Fatalf("continuation PR: %+v", np)
	}
	if r.fk.prs[55].State != "closed" {
		t.Fatal("the original stays open beside its continuation")
	}
	if !hasLabel(r.fk.issues[7].Labels, r.a.cfg.Labels.Actionable) {
		t.Fatalf("the issue is not in the pipeline: %v", r.fk.issues[7].Labels)
	}
	for _, n := range []int{56, 57, 58, 59} {
		if r.fk.prs[n].State != "open" {
			t.Errorf("PR #%d was taken over", n)
		}
	}
}

func TestLeftPRIssue(t *testing.T) {
	for body, want := range map[string]int{
		"Closes #12":             12,
		"fixes #3 and refs #4":   3,
		"Refs #9: part of it":    9,
		"see #5":                 0,
		"Closes tuna-os/other#5": 0,
		"":                       0,
	} {
		if got, _ := leftPRIssue(body); got != want {
			t.Errorf("%q: %d, want %d", body, got, want)
		}
	}
}

func TestLeftDoesNotTreatSuffixedHiveLiteBranchAsOwned(t *testing.T) {
	r := newRig(t, "auto-merge")
	p := &PRState{}
	p.Head.Ref = "hive-lite/152-prune-experiment-testing"
	p.Head.Repo = &struct {
		FullName string `json:"full_name"`
	}{"o/r"}
	p.UpdatedAt = time.Now().Add(-72 * time.Hour)
	p.User.Login = "contributor"
	if !r.a.gov.left("o/r", p, time.Now()) {
		t.Fatal("a suffixed hive-lite branch should remain eligible for carry-on")
	}
}

// A carried-on PR is one of hive-lite's: at the repo's PR cap nothing more is
// carried on (tunaOS reached 6 against its cap of 3 on 2026-12-19).
func TestCarryOnRespectsPRCap(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.a.cfg.Governor.MaxOpenPRs = 1
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t) // hive-lite opens its own PR: the repo is at its cap
	if r.bead(t, 7).PR == 0 {
		t.Fatal("setup: no PR of hive-lite's")
	}
	sh(t, r.remote, "git", "update-ref", "refs/pull/55/head", "main")
	p := &fakePR{PRState: PRState{PR: PR{Number: 55, Title: "feat: x", Body: "Closes #8"}, State: "open"}}
	p.Head.Ref, p.Head.SHA, p.Base.Ref = "feat/x", "abc", "main"
	p.Head.Repo = &struct {
		FullName string `json:"full_name"`
	}{"o/r"}
	p.User, p.UpdatedAt = User{"boss"}, time.Now().Add(-72*time.Hour)
	r.fk.mu.Lock()
	r.fk.issues[8] = &Issue{Number: 8, Title: "issue", Body: "x", State: "open"}
	r.fk.prs[55] = p
	r.fk.mu.Unlock()
	r.tick(t)
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	if r.fk.prs[55].State != "open" {
		t.Fatal("a left PR was carried on at the PR cap")
	}
}
