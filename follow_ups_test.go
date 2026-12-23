package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestDeciderFilesCrossRepoFollowUps(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1"))
	r.a.cfg.Forge.PeerRepos = []string{"o/other"}
	other := r.fk.addRepo("o/other")
	r.fk.issues[7] = &Issue{Number: 7, Title: "Split work", Body: "needs o/other", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.clearBackoff(t)

	r.a.cfg.Agents["fake"].Env["DECISION_JSON"] = `{"decision":"CLOSE_ISSUE","close_reason":"completed","rationale":"Move to unmanaged.","evidence":[{"kind":"file","ref":"README.md:1","claim":"the file"}],"follow_ups":[{"repo":"o/unmanaged","title":"Bad","body":"nope","actionable":true}]}`
	r.tick(t)
	if b := r.bead(t, 7); b.Stage == StClosed || !strings.Contains(b.LastError, "o/unmanaged") {
		t.Fatalf("unmanaged repo was not refused: %+v", b)
	}
	if len(other.issues) != 0 {
		t.Fatalf("unexpected issues in o/other: %d", len(other.issues))
	}
	r.clearBackoff(t)

	r.a.cfg.Agents["fake"].Env["DECISION_JSON"] = `{"decision":"CLOSE_ISSUE","close_reason":"completed","rationale":"No evidence.","follow_ups":[{"repo":"o/other","title":"Part A","body":"Do A","actionable":true}]}`
	r.tick(t)
	if b := r.bead(t, 7); b.Stage == StClosed || !strings.Contains(b.LastError, "no evidence") {
		t.Fatalf("missing evidence was not refused: %+v", b)
	}
	if len(other.issues) != 0 {
		t.Fatalf("unexpected issues in o/other: %d", len(other.issues))
	}
	r.clearBackoff(t)

	var eleven []FollowUp
	for i := 0; i < 11; i++ {
		eleven = append(eleven, FollowUp{Repo: "o/other", Title: fmt.Sprintf("Item %d", i), Body: "body"})
	}
	if err := r.a.gov.applyDecision(context.Background(), r.bead(t, 7), nil, nil, &Decision{
		Decision: "CLOSE_ISSUE", CloseReason: "completed", Rationale: "Too many.", FollowUps: eleven, Agent: "fake",
	}); err == nil || len(other.issues) != 0 {
		t.Fatalf("11 follow-ups were not refused: err=%v issues=%d", err, len(other.issues))
	}

	r.a.cfg.Agents["fake"].Env["DECISION_JSON"] = `{"decision":"CLOSE_ISSUE","close_reason":"completed","rationale":"Work moved to o/other.","evidence":[{"kind":"file","ref":"README.md:1","claim":"the file"}],"follow_ups":[{"repo":"o/other","title":"Part A","body":"Do A","actionable":true},{"repo":"o/other","title":"Part B","body":"Do B","actionable":false}]}`
	r.tick(t)
	if b := r.bead(t, 7); b.Stage != StClosed {
		t.Fatalf("source issue not closed: %+v", b)
	}
	if len(other.issues) != 2 {
		t.Fatalf("want 2 follow-up issues in o/other, got %d", len(other.issues))
	}
	var gotA, gotB *Issue
	for _, is := range other.issues {
		if is.Title == "Part A" {
			gotA = is
		} else if is.Title == "Part B" {
			gotB = is
		}
	}
	if gotA == nil || gotB == nil {
		t.Fatalf("missing filed issues: %+v", other.issues)
	}
	if !hasLabel(gotA.Labels, r.a.cfg.Intake.Actionable) {
		t.Fatalf("Part A missing %s: %+v", r.a.cfg.Intake.Actionable, gotA.Labels)
	}
	if len(gotB.Labels) != 0 {
		t.Fatalf("Part B should have no labels: %+v", gotB.Labels)
	}
	for _, is := range []*Issue{gotA, gotB} {
		if !strings.Contains(is.Body, "o/r#7") {
			t.Fatalf("follow-up #%d does not link back to source: %q", is.Number, is.Body)
		}
		if !strings.Contains(is.Body, "hive-lite:follow-up fp=") {
			t.Fatalf("follow-up #%d missing fingerprint marker: %q", is.Number, is.Body)
		}
	}
	srcComments := comments(r, 7)
	for _, want := range []string{fmt.Sprintf("o/other#%d", gotA.Number), fmt.Sprintf("o/other#%d", gotB.Number)} {
		if !strings.Contains(srcComments, want) {
			t.Fatalf("source comment missing %q:\n%s", want, srcComments)
		}
	}

	if _, err := r.a.store.db.Exec(`DELETE FROM follow_ups`); err != nil {
		t.Fatal(err)
	}
	retry := &Decision{
		Decision:  "DIRECT",
		Direction: "noop",
		Rationale: "Retry same follow-ups.",
		FollowUps: []FollowUp{
			{Repo: "o/other", Title: "Part A", Body: "Do A", Actionable: true},
			{Repo: "o/other", Title: "Part B", Body: "Do B", Actionable: false},
		},
		Agent: "fake",
	}
	if err := r.a.gov.applyDecision(context.Background(), r.bead(t, 7), nil, nil, retry); err != nil {
		t.Fatalf("retry failed: %v", err)
	}
	if len(other.issues) != 2 {
		t.Fatalf("retry created duplicate issues: got %d, want 2", len(other.issues))
	}
}

func TestDeciderFollowUpsWithKeepOpenAndEscalate(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	r.a.cfg.Forge.PeerRepos = []string{"o/other"}
	other := r.fk.addRepo("o/other")
	pr := approvedPR(t, r)
	b := r.bead(t, 7)
	if err := r.a.gov.applyDecision(context.Background(), b, nil, &pr.PRState, &Decision{
		Decision:  "MERGE",
		KeepOpen:  true,
		Rationale: "Land this part and track the rest in o/other.",
		FollowUps: []FollowUp{{Repo: "o/other", Title: "Other half", Body: "Do rest", Actionable: true}},
		Agent:     "fake",
	}); err != nil {
		t.Fatalf("merge with follow_ups: %v", err)
	}
	if !pr.Merged || !strings.Contains(pr.Body, "Refs #7") || strings.Contains(pr.Body, "Closes #7") {
		t.Fatalf("PR did not stay Refs #7 on merge: merged=%v body=%q", pr.Merged, pr.Body)
	}
	if len(other.issues) != 1 {
		t.Fatalf("want 1 follow-up in o/other, got %d", len(other.issues))
	}

	r2 := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1",
		`DECISION_JSON={"decision":"ESCALATE","rationale":"Needs maintainer sign-off.","follow_ups":[{"repo":"o/other","title":"Follow-on","body":"Do after","actionable":false}]}`))
	r2.a.cfg.Forge.PeerRepos = []string{"o/other"}
	r2.a.cfg.Governor.Maintainer = "hanthor"
	other2 := r2.fk.addRepo("o/other")
	r2.fk.issues[8] = &Issue{Number: 8, Title: "Cross-repo", Body: "body", Labels: []Label{{"hive/actionable"}}}
	r2.tick(t)
	r2.clearBackoff(t)
	r2.tick(t)
	b2 := r2.bead(t, 8)
	if b2.Stage != StNeedsHuman || !b2.Escalated || !hasLabel(r2.fk.issues[8].Labels, r2.a.cfg.Labels.NeedsHuman) {
		t.Fatalf("maintainer queue bypassed: %+v", b2)
	}
	if len(other2.issues) != 1 {
		t.Fatalf("want 1 follow-up from ESCALATE, got %d", len(other2.issues))
	}
	c := comments(r2, 8)
	if !strings.Contains(c, "@hanthor") || !strings.Contains(c, "o/other#101") {
		t.Fatalf("escalation comment missing queue mention or follow-up link:\n%s", c)
	}
}

func TestFollowUpForRepoWithIssuesOffIsFiledInSource(t *testing.T) {
	testFollowUpUnavailableTarget(t, func(f *fakeGH) { f.issuesOff = true })
}

func TestFollowUpForArchivedRepoIsFiledInSource(t *testing.T) {
	testFollowUpUnavailableTarget(t, func(f *fakeGH) { f.archived = true })
}

func testFollowUpUnavailableTarget(t *testing.T, set func(*fakeGH)) {
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1"))
	r.a.cfg.Forge.PeerRepos = []string{"o/other"}
	set(r.fk.addRepo("o/other"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "Split work", Body: "needs o/other", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.clearBackoff(t)
	r.a.cfg.Agents["fake"].Env["DECISION_JSON"] = `{"decision":"CLOSE_ISSUE","close_reason":"completed","rationale":"Rest belongs in o/other.","evidence":[{"kind":"file","ref":"README.md:1","claim":"the file"}],"follow_ups":[{"repo":"o/other","title":"Part A","body":"Do A","actionable":true}]}`
	r.tick(t)
	if b := r.bead(t, 7); b.Stage != StClosed {
		t.Fatalf("the ruling did not go through: %+v", b)
	}
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	var got *Issue
	for _, is := range r.fk.issues {
		if is.Title == "Part A" {
			got = is
		}
	}
	if got == nil || !strings.Contains(got.Body, "This belongs in o/other") {
		t.Fatalf("follow-up not filed in the source repo with its real home: %+v", got)
	}
}

func TestFollowUpsWithWaitUntil(t *testing.T) {
	until := time.Now().Add(7 * 24 * time.Hour).UTC().Format(time.RFC3339)
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1",
		`DECISION_JSON={"decision":"WAIT_UNTIL","until":"`+until+`","then":"check the rollout issues landed","rationale":"The rest is in o/other.","evidence":[{"kind":"file","ref":"README.md:1","claim":"the file"}],"follow_ups":[{"repo":"o/other","title":"Roll out the schedule","body":"Do it here too","actionable":true}]}`))
	r.a.cfg.Forge.PeerRepos = []string{"o/other"}
	other := r.fk.addRepo("o/other")
	r.fk.issues[7] = &Issue{Number: 7, Title: "Roll out", Body: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.clearBackoff(t)
	r.tick(t)
	if b := r.bead(t, 7); b.Stage != StWaiting || b.Escalated {
		t.Fatalf("not waiting: %+v", b)
	}
	if len(other.issues) != 1 || !strings.Contains(comments(r, 7), "Roll out the schedule") {
		t.Fatalf("follow-up not filed with the wait: %d issues\n%s", len(other.issues), comments(r, 7))
	}
	if !strings.Contains(deciderRules, "CLOSE_ISSUE, WAIT_UNTIL or ESCALATE)") || !strings.Contains(checkFollowUps(r.a.cfg, &Decision{Decision: "RUN", FollowUps: []FollowUp{{}}}), "WAIT_UNTIL") {
		t.Fatal("the decider is not told follow_ups work with WAIT_UNTIL")
	}
}

func TestWaitUntilAdmitsItsBlockers(t *testing.T) {
	wait := func(refs ...string) string {
		on, _ := json.Marshal(refs)
		return fmt.Sprintf(`{"decision":"WAIT_UNTIL","until":%q,"then":"see if the blocker landed","rationale":"The blocker comes first.","evidence":[{"kind":"file","ref":"README.md:1","claim":"the file"}],"waits_on":%s}`,
			time.Now().Add(7*24*time.Hour).UTC().Format(time.RFC3339), on)
	}
	setup := func(t *testing.T, refs ...string) (*rig, *fakeGH) {
		r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "DECISION_JSON="+wait(refs...)))
		r.a.cfg.Forge.PeerRepos = []string{"o/other"}
		r.a.cfg.Intake.Actionable = "stage/010-actionable"
		other := r.fk.addRepo("o/other")
		r.fk.issues[7] = &Issue{Number: 7, Title: "Owner step", Body: "x", Labels: []Label{{"hive/actionable"}}}
		r.tick(t)
		r.clearBackoff(t)
		return r, other
	}
	posts := func(f *fakeGH, n int) (c int) {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, w := range f.writes {
			if strings.HasPrefix(w, "POST ") && strings.HasSuffix(w, fmt.Sprintf("/issues/%d/labels", n)) {
				c++
			}
		}
		return c
	}

	t.Run("labels each blocker once", func(t *testing.T) {
		r, other := setup(t, "#23", "o/r#23", "O/Other#5")
		r.fk.issues[23] = &Issue{Number: 23, Title: "Blocker here"}
		other.issues[5] = &Issue{Number: 5, Title: "Blocker there"}
		r.tick(t)
		if b := r.bead(t, 7); b.Stage != StWaiting || b.Escalated {
			t.Fatalf("not waiting: %+v", b)
		}
		if !hasLabel(r.fk.issues[23].Labels, "stage/010-actionable") || !hasLabel(other.issues[5].Labels, "stage/010-actionable") {
			t.Fatalf("blockers not admitted: %v %v", r.fk.issues[23].Labels, other.issues[5].Labels)
		}
		if c := comments(r, 7); !strings.Contains(c, "o/r#23") || !strings.Contains(c, "o/other#5") {
			t.Fatalf("the ruling does not name the blockers:\n%s", c)
		}
		var d Decision
		if err := json.Unmarshal([]byte(wait("#23", "o/other#5")), &d); err != nil {
			t.Fatal(err)
		}
		if err := r.a.gov.applyDecision(context.Background(), r.bead(t, 7), nil, nil, &d); err != nil {
			t.Fatal(err)
		}
		if a, b := posts(r.fk, 23), posts(other, 5); a+b > 2 || len(other.issues) != 1 || len(r.fk.issues) != 2 {
			t.Fatalf("labelled %d and %d times; issues %d and %d", a, b, len(r.fk.issues), len(other.issues))
		}
	})

	for name, label := range map[string]string{"held": "hold", "needs a person": "hive-lite/needs-human", "needs an operator": "hive-lite/needs-operator", "needs a decision": "stage/045-needs-decision", "tracker": "epic"} {
		t.Run("waits without a label: "+name, func(t *testing.T) {
			r, _ := setup(t, "#23")
			r.fk.issues[23] = &Issue{Number: 23, Title: "Blocker", Labels: []Label{{label}}}
			r.tick(t)
			if b := r.bead(t, 7); b.Stage != StWaiting {
				t.Fatalf("not waiting: %+v", b)
			}
			if len(r.fk.issues[23].Labels) != 1 || !strings.Contains(comments(r, 7), "not queued") {
				t.Fatalf("labels %v\n%s", r.fk.issues[23].Labels, comments(r, 7))
			}
		})
	}

	for name, tc := range map[string]struct{ ref, want string }{
		"outside the rosters": {"o/unmanaged#5", "o/unmanaged"},
		"closed":              {"#24", "closed"},
		"missing":             {"#99", "no such issue"},
		"the item itself":     {"#7", "itself"},
		"not a reference":     {"the other issue", "not a reference"},
	} {
		t.Run("refuses: "+name, func(t *testing.T) {
			r, other := setup(t, "#23", tc.ref)
			unmanaged := r.fk.addRepo("o/unmanaged")
			unmanaged.issues[5] = &Issue{Number: 5, Title: "Not ours"}
			r.fk.issues[23] = &Issue{Number: 23, Title: "Blocker"}
			r.fk.issues[24] = &Issue{Number: 24, Title: "Done"}
			r.fk.closed[24] = "completed"
			r.tick(t)
			b := r.bead(t, 7)
			if b.Stage == StWaiting || b.Decisions != 0 || !strings.Contains(b.LastError, "wait refused: ") || !strings.Contains(b.LastError, tc.want) {
				t.Fatalf("not refused: %+v", b)
			}
			if len(r.fk.issues[23].Labels)+len(r.fk.issues[24].Labels)+len(unmanaged.issues[5].Labels)+len(other.issues) != 0 {
				t.Fatal("a refused ruling wrote to the forge")
			}
		})
	}
}
