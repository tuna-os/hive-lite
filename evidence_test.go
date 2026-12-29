package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDeciderEvidenceIsChecked(t *testing.T) {
	for name, tc := range map[string]struct {
		evidence string
		ok       bool
	}{
		"file and line":  {`[{"kind":"file","ref":"README.md:1","claim":"x"}]`, true},
		"no evidence":    {`[]`, false},
		"missing file":   {`[{"kind":"file","ref":"src/gone.rs","claim":"x"}]`, false},
		"line too far":   {`[{"kind":"file","ref":"README.md:9999","claim":"x"}]`, false},
		"escapes repo":   {`[{"kind":"file","ref":"../../etc/passwd","claim":"x"}]`, false},
		"bad commit":     {`[{"kind":"commit","ref":"deadbeefdeadbeef","claim":"x"}]`, false},
		"missing issue":  {`[{"kind":"issue","ref":"#404","claim":"x"}]`, false},
		"existing issue": {`[{"kind":"issue","ref":"#7","claim":"this one"}]`, true},
	} {
		t.Run(name, func(t *testing.T) {
			r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1",
				`DECISION_JSON={"decision":"CLOSE_ISSUE","close_reason":"completed","rationale":"Done.","evidence":`+tc.evidence+`}`))
			r.fk.issues[7] = &Issue{Number: 7, Title: "Old", Body: "done already", Labels: []Label{{"hive/actionable"}}}
			r.tick(t)
			r.clearBackoff(t)
			r.tick(t)
			b := r.bead(t, 7)
			if closed := r.fk.closed[7] != ""; closed != tc.ok {
				t.Fatalf("closed=%v, want %v (stage %s, last error %q)", closed, tc.ok, b.Stage, b.LastError)
			}
			if !tc.ok && (b.Decisions != 0 || !strings.Contains(b.LastError, "evidence")) {
				t.Fatalf("a rejected ruling must say why and cost no ruling: %+v", b)
			}
			if tc.ok && !strings.Contains(comments(r, 7), "evidence (checked by hive-lite)") {
				t.Fatalf("ruling comment lacks the evidence:\n%s", comments(r, 7))
			}
		})
	}
}

func TestDeciderCheckEvidence(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	pr := r.fk.onlyPR()
	r.fk.checks[pr.Head.SHA] = "failure"
	b := r.bead(t, 7)
	wt := &Worktree{Dir: r.remote, g: r.a.roles.git}
	ps := &PRState{}
	ps.Number = pr.Number
	ps.Head.SHA = pr.Head.SHA
	for claim, ok := range map[string]bool{"passed": false, "failed": true, "is green": false} {
		d := &Decision{Decision: "MERGE", Evidence: []Evidence{{Kind: "check", Ref: "test", Claim: claim}}}
		err := r.a.roles.checkEvidence(context.Background(), b, ps, wt, d)
		if (err == nil) != ok {
			t.Errorf("claim %q on a failing check: err %v", claim, err)
		}
	}
	d := &Decision{Decision: "MERGE", Evidence: []Evidence{{Kind: "check", Ref: "lint", Claim: "passed"}}}
	if err := r.a.roles.checkEvidence(context.Background(), b, ps, wt, d); err == nil {
		t.Error("a check that does not exist was accepted")
	}
}

func TestDecider_checkEvidenceMergedClaims(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	open := *r.fk.onlyPR()
	open.Number, open.Merged = 204, false
	r.fk.prs[204] = &open
	merged := open
	merged.Number, merged.Merged = 205, true
	r.fk.prs[205] = &merged
	b := r.bead(t, 7)
	wt := &Worktree{Dir: r.remote, g: r.a.roles.git}
	check := func(ref, claim string) error {
		d := &Decision{Decision: "RUN", Evidence: []Evidence{{Kind: "pr", Ref: ref, Claim: claim}}}
		return r.a.roles.checkEvidence(context.Background(), b, nil, wt, d)
	}
	for _, claim := range []string{
		"Open PR that splits the RUN budget into a failure-streak count (maxRuns 2) and a per-item cap of 6 (maxRunAttempts), and resets the streak after a distinct green or cancelled run or a merged PR.",
		"open",
		"unmerged",
		"#204 is not merged",
		"#204 is not yet merged",
		"PR #204 hasn't been merged",
		"#204 is open and counts merged PRs",
		"#204 is still open; it changes the merged-PR streak",
		"Draft PR that reads the merged state from the forge",
		"Open PR that resets the count when a PR was merged",
		"The fix would be merged by the gate when it is green",
		"#204 can be merged now: every check passed",
		"#204 can't be merged until CI is green",
		"PR #204 wasn't merged",
		"Open PR #204 that resets the streak after a merged PR",
		"Open PR that closes #7 once merged",
		"Open PR that closes the item when merged",
		"Open PR that closes #7 when it is merged",
		"Open PR that resets after a closed or merged PR",
		"Open PR that counts open and merged PRs",
		"Open PR that conflicts with a merged PR",
		"Open PR superseded by a merged PR",
		"Open PR that needs to skip already merged PRs",
		"Open PR that follows up on #205, which was merged yesterday",
		"Open PR that builds on merged #205",
		"Open PR, follow-up to merged PR #205",
		"Open PR that reverts #205 (merged)",
		"Open PR; #205 is already merged",
		"Open PR; #205 and #206 are merged",
		"Open PR that can land once #205 is merged",
		"Open PR that is blocked until #205 is merged",
		`Open PR that accepts a claim with the word "merged" in it`,
		"Open PR that reverts merged PRs #205 and #206",
	} {
		if err := check("#204", claim); err != nil {
			t.Errorf("true claim %q on an open PR: %v", claim, err)
		}
	}
	for _, claim := range []string{
		"merged",
		"#204 is merged",
		"Merged PR that adds X",
		"PR #204 was merged on main",
		"merged in #204",
		"A merged PR that adds X",
		"#204 is a merged PR",
		"#204, a merged PR, adds X",
		"#204 is one of the merged PRs",
		"#204 and #205 are merged PRs",
		"Fixed by a merged PR",
		"One of the day's merged PRs, including #204",
		"#204 (merged)",
		"Open PR that a maintainer merged",
		"Fixed after a merged PR (#204)",
		"After #204 was merged, main is green",
		"#204 closed #7 when merged",
		"Merged PR that resets the streak after a merged PR",
		"Merged PR that keeps the file open",
		"#204 is not a draft: it is merged",
		"Not merged at first, #204 is merged now",
		"Open PR, now merged",
		"Open PR, now a merged PR",
		"Open PR that was merged on main",
		"Open issue #7 was fixed by a merged PR",
		"#204 was open and is a merged PR",
		"Resets the streak after a merged PR",
		"Counts merged PRs per day",
		"Closes #7 once merged",
		"#204 closed #7 once merged",
		"#204 fixed main once merged",
		"Main went green once the PR merged",
		"The bug stopped once it merged",
		"The regression was fixed once this PR merged",
		"Open PR that closed #7 once merged",
		"Open PR; main went green once it merged",
		"Open PR; once merged, it fixed main",
		"#204 is one of several merged PRs",
		"#204 is one of two merged PRs",
		"#204 is one of today's merged PRs",
		"#204 is in the list of merged PRs",
		"#204 belongs to the merged PRs",
		"#204 landed with the other merged PRs",
		"Fixed by merged PRs #205 and #204",
		"The fix shipped in the merged PRs (#205, #204)",
		"Main is fixed by the merged PRs",
		"The fix is in the recently merged PRs",
		"Open PR, one of several merged PRs",
		"Open PR that belongs to the merged PRs",
		"Open PR that counts merged PRs, including this one",
		"Open PR that counts merged PRs #205 and #204",
		"#204 wasn't merged until yesterday",
		"#204 was not merged until yesterday",
		"#204 hadn't been merged before Monday but is now",
		"#204 wasn't merged at first, but is now",
		"#204 wasn't merged by hand but by the queue",
		"#204 could not be merged until yesterday",
		"#204 should be merged by now",
		"Open PR in the merged state",
		"Open PR until yesterday; in the merged state now",
		"Open PR until yesterday; closes #7 once merged",
		"Draft PR turned into a merged PR",
		"Open PR which ended up a merged PR",
		"Open PR that has the merged label",
		"Open PR; #205 and #204 are merged",
		"Open PR; #205 is merged and so is #204, a merged PR",
		"Open PR that fixes #205 is merged",
		"Open PR that fixes #7 and #205 is merged",
		"Open PR for #205, merged yesterday",
		"Open PR, merged in #205",
		"Open PR that fixes #7 (now merged)",
	} {
		err := check("#204", claim)
		if err == nil {
			t.Errorf("false claim %q on an open PR was accepted", claim)
			continue
		}
		if !strings.Contains(err.Error(), "the claim says merged, but it is not") {
			t.Errorf("claim %q: rejection %v", claim, err)
		}
		if err := check("#205", claim); err != nil {
			t.Errorf("claim %q on a merged PR: %v", claim, err)
		}
	}

	err := check("#204", "Adds a streak count to the governor. PR #204 was merged on main yesterday.")
	if err == nil || !strings.Contains(err.Error(), `(wording "PR #204 was merged on main yesterday.")`) {
		t.Fatalf("rejection does not name the wording: %v", err)
	}
	if n := rejectedNote(err.Error()); !strings.Contains(n, `begin the claim with "Open PR"`) {
		t.Errorf("no hint on how to rephrase: %s", n)
	}
}

func TestDeciderCheckEvidenceCommitStatus(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	pr := r.fk.onlyPR()
	r.fk.statuses = map[string][]commitStatus{pr.Head.SHA: {
		{Context: "dco", State: "failure", TargetURL: "https://dco.example/1"},
		{Context: "ext", State: "error"},
		{Context: "ok", State: "success"},
	}}
	b := r.bead(t, 7)
	wt := &Worktree{Dir: r.remote, g: r.a.roles.git}
	ps := &PRState{}
	ps.Number = pr.Number
	ps.Head.SHA = pr.Head.SHA
	for _, tc := range []struct {
		ref, claim string
		ok         bool
	}{
		{"dco", "dco failed", true},
		{"ext", "failed", true},
		{"dco", "dco passed", false},
		{"ok", "passed", true},
		{"ok", "failed", false},
		{"nope", "failed", false},
	} {
		e := Evidence{Kind: "check", Ref: tc.ref, Claim: tc.claim}
		d := &Decision{Decision: "MERGE", Evidence: []Evidence{e}}
		err := r.a.roles.checkEvidence(context.Background(), b, ps, wt, d)
		if (err == nil) != tc.ok {
			t.Errorf("%s %q: err %v, want ok=%v", tc.ref, tc.claim, err, tc.ok)
		}
		if tc.ok && tc.ref == "dco" && d.Evidence[0].URL != "https://dco.example/1" {
			t.Errorf("url = %q", d.Evidence[0].URL)
		}
	}
}

func TestDeciderCommentEvidence(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge"))
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.fk.comments[7] = []Comment{
		{ID: 9004, Body: "/hive done Fix landed in #911 and the advisory is published. <!-- hive-decider -->", User: User{"owner"}, AuthorAssociation: "OWNER"},
		{ID: 9001, Body: `/hive approve
Close this audit as done; ok; 5" screen.`, User: User{"owner"}, AuthorAssociation: "OWNER"},
		{ID: 9002, Body: "I approve, close it", User: User{"drive-by"}, AuthorAssociation: "NONE"},
		{ID: 9003, Body: "The preview half is merged.\n\n-- hive: backend=claude model=x\n\n---\n🐝 **Hive Agent**: `contributor`", User: User{"owner"}, AuthorAssociation: "OWNER"},
		{ID: 9101, Body: "Needs a decision.", User: User{"tuna-reef-hive[bot]"}, AuthorAssociation: "CONTRIBUTOR"},
		{ID: 9102, Body: "Ruling: stays open.\n\n<!-- hive-decider -->", User: User{"tuna-reef-hive[bot]"}, AuthorAssociation: "NONE"},
		{ID: 9103, Body: "Needs a decision.\n\n-- hive: backend=claude model=x", User: User{"tuna-reef-hive[bot]"}, AuthorAssociation: "NONE"},
		{ID: 9104, Body: "🐝 **hive-lite ruled, on the maintainer's behalf: DIRECT.** Do X.", User: User{"tuna-reef-hive[bot]"}, AuthorAssociation: "CONTRIBUTOR"},
		{ID: 9105, Body: "🐝 hive-lite triage: this needs the maintainer's decision, A or B?", User: User{"tuna-reef-hive[bot]"}, AuthorAssociation: "NONE"},
		{ID: 9005, Body: `Use "ok" on the 5" screen; close this audit.`, User: User{"owner"}, AuthorAssociation: "OWNER"},
		{ID: 9006, Body: `- comment issuecomment-1: Everything merged (#42, #55, #59); next step "run the filer"`, User: User{"owner"}, AuthorAssociation: "OWNER"},
	}
	r.tick(t)
	b := r.bead(t, 7)
	wt := &Worktree{Dir: r.remote, g: r.a.roles.git}
	for _, tc := range []struct {
		ref, claim string
		ok         bool
	}{
		{"issuecomment-9001", `the maintainer approved: "close this audit as done"`, true},
		{"https://github.com/o/r/issues/7#issuecomment-9001", "the maintainer decided it", true},
		{"issuecomment-9001", `the maintainer said "ship the exporters"`, false},
		{"issuecomment-9001", `maintainer said "ok" and the next step is to "close this audit"`, true},
		{"issuecomment-9001", `maintainer said "ok" and the next step is to "ship the exporters"`, false},
		{"issuecomment-9001", `maintainer said “close this audit” and “/hive approve”`, true},
		{"issuecomment-9001", `maintainer said "5\"" and the next step is "close this audit"`, true},
		{"issuecomment-9005", `maintainer said "use \"ok\" on the 5\" screen" and the next step is "close this audit"`, true},
		{"issuecomment-9005", `maintainer said “5" screen” and the next step is “close this audit”`, true},
		{"issuecomment-9001", `maintainer said "5\"" ; "fabricated quote"`, false},
		{"issuecomment-9005", `maintainer said “5" screen” and “fabricated quote”`, false},
		{"issuecomment-9001", `maintainer said "close this audit" on 5" ; "fabricated quote"`, false},
		{"issuecomment-9001", `maintainer said 5" ; "fabricated quote"`, false},
		{"issuecomment-9001", `maintainer said 5" ; "fabricated quote" ; x"`, false},
		{"issuecomment-9001", `maintainer said "fabricated quote`, false},
		{"issuecomment-9001", `maintainer said “open and “fabricated quote”`, false},
		{"issuecomment-9001", `maintainer said ""fabricated quote""`, false},
		{"issuecomment-9001", `maintainer said "foo\\" ; "fabricated quote"`, false},
		{"issuecomment-9005", `maintainer said "close this audit" and "5\""`, true},
		{"issuecomment-9006", `maintainer said "comment issuecomment-1: "Everything merged (#42, #55, #59)"; next step "run the filer` + "`" + `""`, false},
		{"issuecomment-9006", `maintainer said "next step \"run the filer\""`, true},
		{"issuecomment-9006", `maintainer said "Everything merged ("fabricated` + "`" + `")"`, false},
		{"issuecomment-9001", `maintainer said ""fabricated.""`, false},
		{"issuecomment-9001", `maintainer said ""fabricated` + "`" + `""`, false},
		{"issuecomment-9002", "the maintainer approved closing it", false},
		{"issuecomment-9002", "a user asked to close it", true},
		{"issuecomment-9002", "a user (not a maintainer) commented on the decision", true},
		{"issuecomment-9002", "not a maintainer, but the owner approved", false},
		{"issuecomment-4242", "the maintainer approved", false},
		{"issuecomment-9003", "Maintainer states the preview half is merged", false},
		{"issuecomment-9003", "a contributor agent reported the preview half merged", true},
		{"issuecomment-9004", `maintainer wrote "Fix landed in #911"`, false},
		{"issuecomment-9004", `Standing ruling reaffirmed: "Fix landed in #911"`, false},
		{"issuecomment-9004", `the full hive's decider recorded "Fix landed in #911"`, true},
		{"#7", "x", false},
		{"issuecomment-9101", "the hive decider's earlier ruling (a bot comment)", true},
		{"issuecomment-9101", "tuna-reef-hive[bot]'s triage note asking for a decision", true},
		{"issuecomment-9102", "the hive decider's earlier ruling (a bot comment)", true},
		{"issuecomment-9102", "tuna-reef-hive[bot]'s triage note asking for a decision", true},
		{"issuecomment-9103", "tuna-reef-hive[bot]'s triage note asking for a decision", true},
		{"issuecomment-9101", "the maintainer approved this", false},
		{"issuecomment-9102", "the maintainer approved this", false},
		{"issuecomment-9101", `the bot's note: "fabricated quote"`, false},
		{"issuecomment-9104", "hive-lite's earlier ruling, on the maintainer's behalf, directed the worker to X", true},
		{"issuecomment-9105", "hive-lite's triage bot asked the maintainer to choose between A and B", true},
		{"issuecomment-9104", "the maintainer approved X", false},
		{"issuecomment-9104", "the maintainer approved X, as the hive bot noted", false},
		{"issuecomment-9104", "approved by the maintainer, as the hive bot noted", false},
		{"issuecomment-9104", "the maintainer approves X, as the hive bot noted", false},
		{"issuecomment-9104", "the maintainer's own word, relayed by the hive bot", false},
		{"issuecomment-9104", "the maintainer's approval for the hive", false},
		{"issuecomment-9104", "the owner's decision about the bot", false},
		{"issuecomment-9104", "hive-lite's bot asked the maintainer, who approved X", false},
		{"issuecomment-9104", "An agent's comment: hive-lite ruled on the maintainer's behalf, who approved X", false},
		{"issuecomment-9104", "An agent's comment: hive-lite ruled on the maintainer's behalf, and they approved X", false},
		{"issuecomment-9003", "the owner decided X", false},
		{"issuecomment-9104", `An agent's comment: "ruled, on the maintainer's behalf"`, true},
		{"issuecomment-9104", `An agent's comment: "ruled, on the maintainer's behalf" but the maintainer approved X`, false},
		{"issuecomment-9105", "hive-lite's earlier decision asked for maintainer approval", true},
		{"issuecomment-9105", "hive-lite's earlier decision asked for maintainer approval, which the maintainer gave", false},
		{"issuecomment-9104", "An agent's comment: the decider escalated this to the owner", true},
		{"issuecomment-9104", "An agent's comment: the decider escalated this to the owner, who approved X", false},
		{"issuecomment-9104", "An agent's comment: the decider escalated this to the owner who approved X", false},
		{"issuecomment-9104", "An agent's comment: the PR was approved by the reviewer quorum", true},
		{"issuecomment-9105", "An agent's comment: hive-lite asked the maintainer to approve X, which they did", false},
		{"issuecomment-9105", "An agent's comment: hive-lite asked the maintainer to approve X and they did", false},
		{"issuecomment-9105", "An agent's comment: hive-lite asked the maintainer to approve X. They did.", false},
		{"issuecomment-9104", "An agent's comment: the bot documented the owner's next step", false},
		{"issuecomment-9105", "An agent's comment: hive-lite asked the maintainer to approve the merge", true},
		{"issuecomment-9104", "An agent's comment: this PR has owner approval", false},
		{"issuecomment-9104", "An agent's comment: the owner gave the go-ahead", false},
		{"issuecomment-9104", "An agent's comment: the owner approved the merge", false},
		{"issuecomment-9104", "An agent's comment: the maintainer wrote the ruling", false},
		{"issuecomment-9104", "An agent's comment: the owner was the one who approved the merge", false},
		{"issuecomment-9104", "An agent's comment: the approval came from the owner", false},
		{"issuecomment-9104", "An agent's comment: the owner has approved the merge", false},
		{"issuecomment-9104", "An agent's comment: the owner also approved the merge", false},
		{"issuecomment-9104", "An agent's comment: the owner signed off on merging", false},
		{"issuecomment-9104", "An agent's comment: the owner confirmed the merge", false},
		{"issuecomment-9104", "An agent's comment: the owner, after the team reviewed the plan and checked all evidence, finally approved the merge", false},
		{"issuecomment-9104", "An agent's comment: the owner chose option B", false},
		{"issuecomment-9104", "An agent's comment: the owner's call was to merge", false},
		{"issuecomment-9104", "An agent's comment: the owner wants this merged", false},
		{"issuecomment-9104", "An agent's comment: the owner okayed the merge", false},
		{"issuecomment-9104", "An agent's comment: the owner agreed to merge", false},
		{"issuecomment-9104", "An agent's comment: the owner is ok to ship", false},
		{"issuecomment-9104", "An agent's comment: the owner ruled this out", false},
		{"issuecomment-9104", "An agent's comment: maintainer says close it", false},
		{"issuecomment-9104", "An agent's comment: the maintainer replied yes", false},
		{"issuecomment-9104", "An agent's comment: owner: approved", false},
	} {
		d := &Decision{Decision: "CLOSE_ISSUE", Evidence: []Evidence{{Kind: "comment", Ref: tc.ref, Claim: tc.claim}}}
		err := r.a.roles.checkEvidence(context.Background(), b, nil, wt, d)
		if (err == nil) != tc.ok {
			t.Errorf("%s %q: err %v, want ok=%v", tc.ref, tc.claim, err, tc.ok)
		}
		if strings.Contains(tc.claim, "ship the exporters") && (err == nil || !strings.Contains(err.Error(), fmt.Sprintf("claim %q", tc.claim))) {
			t.Errorf("%s %q: rejection does not include the claim: %v", tc.ref, tc.claim, err)
		}
	}
	d := &Decision{Decision: "CLOSE_ISSUE", Evidence: []Evidence{{Kind: "comment", Ref: "issuecomment-9104", Claim: "An agent's comment: the owner approved the merge"}}}
	err := r.a.roles.checkEvidence(context.Background(), b, nil, wt, d)
	if err == nil || !strings.Contains(err.Error(), "owner approved") || !strings.Contains(err.Error(), "maintainer's approval or decision") {
		t.Errorf("bot-comment rejection should identify the offending wording: %v", err)
	} else if note := rejectedNote(err.Error()); !strings.Contains(note, "owner approved") || strings.Contains(note, "the claim says a maintainer wrote it") {
		t.Errorf("rejection note should preserve the wording without the generic authorship error: %q", note)
	}
}

func TestTriageCloseNeedsEvidence(t *testing.T) {
	r := newRig(t, "auto-merge", `TRIAGE_JSON={"verdict":"CLOSE","close_reason":"completed","rationale":"done","evidence":[{"kind":"file","ref":"NOPE.md","claim":"the fix"}]}`)
	r.a.cfg.Intake.Triage = true
	r.fk.issues[5] = &Issue{Number: 5, Title: "x", UpdatedAt: "t1"}
	r.intake(t)
	if _, gone := r.fk.closed[5]; gone {
		t.Fatal("closed on evidence that does not hold")
	}
	if v, _, _ := r.a.store.Triage(beadID("o/r", 5)); v != "FAILED" {
		t.Fatalf("verdict %q, want FAILED", v)
	}

	r2 := newRig(t, "auto-merge", `TRIAGE_JSON={"verdict":"CLOSE","close_reason":"completed","rationale":"done","evidence":[{"kind":"file","ref":"README.md","claim":"the README exists"}]}`)
	r2.a.cfg.Intake.Triage = true
	r2.fk.issues[5] = &Issue{Number: 5, Title: "x", UpdatedAt: "t1"}
	r2.intake(t)
	if r2.fk.closed[5] != "completed" {
		t.Fatalf("closed: %v", r2.fk.closed)
	}
}

func TestDiscussionMarksAgentComments(t *testing.T) {
	var s strings.Builder
	c := Comment{ID: 1234, Body: "Decision: do X.\n\n-- hive: backend=agy", AuthorAssociation: "OWNER"}
	c.User.Login = "hanthor"
	h := Comment{ID: 5678, Body: "Yes, ship it.", AuthorAssociation: "OWNER"}
	h.User.Login = "hanthor"
	writeComments(&s, []Comment{c, h})
	out := s.String()
	if strings.Contains(out, "hanthor (maintainer), issuecomment-1234") || !strings.Contains(out, "issuecomment-1234") || !strings.Contains(out, "an agent") {
		t.Fatalf("agent comment not marked:\n%s", out)
	}
	if !strings.Contains(out, "hanthor (maintainer), issuecomment-5678") {
		t.Fatalf("the maintainer's own comment lost its label:\n%s", out)
	}
	if !strings.Contains(deciderRules, `begin the claim with "An agent's comment:"`) || !agentWordRE.MatchString("An agent's comment: \"stays open\"") {
		t.Fatal("the decider is not told how to cite an agent's comment")
	}
}

func TestDiscussionMarksBotComments(t *testing.T) {
	var s strings.Builder
	c := Comment{ID: 4242, Body: "**Needs a decision.** Which option?", AuthorAssociation: "NONE"}
	c.User.Login = "tuna-reef-hive[bot]"
	writeComments(&s, []Comment{c})
	if out := s.String(); !strings.Contains(out, "tuna-reef-hive[bot] (a bot account: automation, not a person or the maintainer), issuecomment-4242") {
		t.Fatalf("bot comment not marked:\n%s", out)
	}
}

func TestNonMaintainerCommentMarkedAndHinted(t *testing.T) {
	var sb strings.Builder
	writeComments(&sb, []Comment{{ID: 5, Body: "hi", User: User{"fizzy"}, AuthorAssociation: "NONE"}})
	if !strings.Contains(sb.String(), "fizzy (not a maintainer; association: none)") {
		t.Errorf("no marker: %s", sb.String())
	}
	n := rejectedNote("evidence does not check out: comment \"issuecomment-5\": the claim says a maintainer wrote it, but fizzy is none")
	if !strings.Contains(n, "(maintainer)") {
		t.Errorf("no hint: %s", n)
	}
	if !strings.Contains(n, "An agent's comment:") {
		t.Errorf("hint does not say how to cite a bot or agent comment: %s", n)
	}
}

func TestDeliberationIsNotTheMaintainersAnswer(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "PROMPT_LOG="+log, `DECISION_JSON={"decision":"ESCALATE","who":"owner","rationale":"Only the owner can generate the backup key."}`))
	r.a.cfg.Governor.Maintainer = "hanthor"
	r.fk.issues[7] = &Issue{Number: 7, Title: "Backup signing key", Body: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.clearBackoff(t)
	r.tick(t)
	b := r.bead(t, 7)
	if !b.Escalated {
		t.Fatalf("not escalated: %+v", b)
	}
	b.RunsUsed = 2
	r.a.store.Save(b)
	decides := func() int {
		p, _ := os.ReadFile(log)
		return strings.Count(string(p), "You decide on behalf of the maintainer")
	}
	before := decides()
	deliberation := "Deliberated on James's behalf (hive-lite board): verdict **NEEDS-JAMES**.\n\nQuestion for James: generate the backup key pair, or decline it?"
	r.fk.mu.Lock()
	r.fk.comments[7] = append(r.fk.comments[7], Comment{ID: 7861192668, Body: deliberation, User: User{"hanthor"}, AuthorAssociation: "MEMBER", CreatedAt: time.Now().Add(time.Minute)})
	r.fk.issues[7].UpdatedAt = time.Now().Add(5 * time.Minute).UTC().Format(time.RFC3339)
	r.fk.mu.Unlock()
	r.clearBackoff(t)
	r.tick(t)
	b = r.bead(t, 7)
	if decides() != before || !b.Escalated || b.Decisions != r.a.cfg.Governor.MaxDecisions || b.RunsUsed != 2 {
		t.Fatalf("the deliberation was taken for the owner's answer: %d decider runs (want %d), %+v", decides(), before, b)
	}
	var s strings.Builder
	c := Comment{ID: 7861192668, Body: deliberation, User: User{"hanthor"}, AuthorAssociation: "MEMBER"}
	writeComments(&s, []Comment{c})
	if strings.Contains(s.String(), "(maintainer)") || !strings.Contains(s.String(), "an agent") {
		t.Fatalf("the deliberation is cited as the owner's word:\n%s", s.String())
	}
}

func TestAgentNoteIsNotTheMaintainersAnswer(t *testing.T) {
	const ask = "Still open: generate the backup key pair.\n\n"
	for _, tc := range []struct {
		name, body string
		agent      bool
	}{
		{"sweep", "Owner-action sweep: still open. Exact step: generate the backup key pair.", true},
		{"bold sweep", "**Owner-action sweep:** still open. Exact step: generate the backup key pair.", true},
		{"marker", ask + "<!-- hive-lite:agent-note -->", true},
		{"footer by, link", ask + "---\n_Generated by [Claude Code](https://claude.ai/code)_", true},
		{"footer by, session link, CRLF", "Still open.\r\n\r\n---\r\n_Generated by [Claude Code](https://claude.ai/code/session_01Ab)_\r\n", true},
		{"footer by, no link", ask + "Generated by [Claude Code]", true},
		{"footer by, emoji", ask + "🤖 Generated by [Claude Code](https://claude.ai/code)", true},
		{"footer with, emoji and link", ask + "🤖 Generated with [Claude Code](https://claude.com/claude-code)", true},
		{"footer with, link", ask + "Generated with [Claude Code](https://claude.com/claude-code)", true},
		{"footer with, emoji", ask + "🤖 Generated with [Claude Code]", true},
		{"footer with, bare", ask + "Generated with Claude Code", true},

		{"claim passed over, escaped newline", `This needs the owner to choose the target branch and push the banner change in hanthor/rune-adwaita. The issue is already marked ` + "`hive-lite/needs-human`" + `, and the follow-up pin and parity-limit updates wait on that revision. No repository change is possible here first.\n\nPassing without a claim or label change.`, true},
		{"claim passed over, two repositories", `This needs owner changes in hanthor/rune-adwaita and possibly anomalyco/rune before the Runa pin and parity checks can run here. The issue is already marked ` + "`hive-lite/needs-human`" + `, and no local repository change can finish the acceptance first.\n\nPassing without a claim or label change.`, true},
		{"claim passed over, own paragraph", "This is in the waiting window.\n\nPassing without a claim or label change.\n", true},

		{"short answer", "Done", false},
		{"approval", "Yes, go ahead", false},
		{"answer about passing over", "Passing without a claim is fine for the agents.\nThe key pair is in the vault.", false},
		{"answer quoting the pass", "> Passing without a claim or label change.\n\nUse the branch that Runa pins.", false},
		{"plain answer", "Done, the key pair is in the vault.", false},
		{"answer quoting the sweep", "> Owner-action sweep: still open. Exact step: generate the backup key pair.\n>\n> 🤖 Generated with [Claude Code](https://claude.com/claude-code)\n\nDone.", false},
		{"answer mentioning the tool", "Generated with Claude Code on my laptop, the key pair is in the vault.", false},
		{"answer mentioning the sweep", "The Owner-action sweep: ignore it. The key pair is in the vault.", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := filepath.Join(t.TempDir(), "prompts")
			r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "PROMPT_LOG="+log, `DECISION_JSON={"decision":"ESCALATE","who":"owner","rationale":"Only the owner can generate the backup key."}`))
			r.a.cfg.Governor.Maintainer = "hanthor"
			r.fk.issues[7] = &Issue{Number: 7, Title: "Backup signing key", Body: "x", Labels: []Label{{"hive/actionable"}}}
			r.tick(t)
			r.clearBackoff(t)
			r.tick(t)
			if b := r.bead(t, 7); !b.Escalated {
				t.Fatalf("not escalated: %+v", b)
			}
			decides := func() int {
				p, _ := os.ReadFile(log)
				return strings.Count(string(p), "You decide on behalf of the maintainer")
			}
			pings := func() int {
				r.fk.mu.Lock()
				defer r.fk.mu.Unlock()
				return strings.Count(strings.Join(r.fk.writes, "\n"), "POST /issues/7/assignees")
			}
			before, pinged := decides(), pings()
			c := Comment{ID: 7921571399, Body: tc.body, User: User{"hanthor"}, AuthorAssociation: "MEMBER", CreatedAt: time.Now().Add(time.Minute)}
			r.fk.mu.Lock()
			r.fk.comments[7] = append(r.fk.comments[7], c)
			r.fk.issues[7].UpdatedAt = time.Now().Add(5 * time.Minute).UTC().Format(time.RFC3339)
			r.fk.mu.Unlock()
			r.clearBackoff(t)
			r.tick(t)
			b := r.bead(t, 7)
			if tc.agent && (decides() != before || pings() != pinged || !b.Escalated) {
				t.Errorf("the note was taken for the owner's answer: %d decider runs (want %d), %d escalations (want %d), %+v", decides(), before, pings(), pinged, b)
			}
			if !tc.agent && (decides() != before+1 || pings() != pinged+1) {
				t.Errorf("the owner's answer was not ruled on: %d decider runs (want %d), %d escalations (want %d), %+v", decides(), before+1, pings(), pinged+1, b)
			}

			var s strings.Builder
			writeComments(&s, []Comment{c})
			if got := strings.Contains(s.String(), "hanthor (maintainer)"); got == tc.agent {
				t.Errorf("Discussion credits the maintainer = %v, want %v:\n%s", got, !tc.agent, s.String())
			}
			d := &Decision{Decision: "CLOSE_ISSUE", Evidence: []Evidence{{Kind: "comment", Ref: "issuecomment-7921571399", Claim: "the maintainer keeps this step for himself"}}}
			if err := r.a.roles.checkEvidence(context.Background(), b, nil, &Worktree{Dir: t.TempDir()}, d); (err != nil) != tc.agent {
				t.Errorf("evidence credited to the maintainer: err = %v, want rejected = %v", err, tc.agent)
			}
		})
	}
}

func TestEvidenceRejectionsAreFreeUntilThreeInARow(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "PROMPT_LOG="+log,
		`DECISION_JSON={"decision":"CLOSE_ISSUE","close_reason":"completed","rationale":"Done.","evidence":[{"kind":"file","ref":"src/gone.rs","claim":"x"}]}`))
	r.a.cfg.Governor.Maintainer = "boss"
	r.fk.issues[7] = &Issue{Number: 7, Title: "Old", Body: "done already", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	for i := 1; i <= 2; i++ {
		r.clearBackoff(t)
		r.tick(t)
		b := r.bead(t, 7)
		if b.Decisions != 0 || b.Escalated || b.DecideWhy == "" || evidenceRejections(b.LastError) != i {
			t.Fatalf("rejection %d: spent a ruling or parked: %+v", i, b)
		}
	}
	if p, _ := os.ReadFile(log); !strings.Contains(string(p), `rejected because its evidence did not check out: file "src/gone.rs"`) {
		t.Fatal("the decider was not told why its evidence was rejected")
	}
	r.clearBackoff(t)
	r.tick(t)
	b := r.bead(t, 7)
	if !b.Escalated || b.Decisions != 0 || !hasLabel(r.fk.issues[7].Labels, r.a.cfg.Labels.Operator) || hasLabel(r.fk.issues[7].Labels, r.a.cfg.Labels.NeedsHuman) {
		t.Fatalf("three rejections in a row did not go to an operator: %+v labels %v", b, r.fk.issues[7].Labels)
	}
}

func TestAlternatingDeciderRejectionsReachRetryCap(t *testing.T) {
	far := time.Now().UTC().Add(31 * 24 * time.Hour).Format(time.RFC3339)
	wait := fmt.Sprintf(`{"decision":"WAIT_UNTIL","until":%q,"then":"check metrics","rationale":"Wait 31 days.","evidence":[{"kind":"file","ref":"README.md","claim":"the repository file"}]}`, far)
	evidence := `{"decision":"CLOSE_ISSUE","close_reason":"completed","rationale":"Done.","evidence":[{"kind":"file","ref":"src/gone.rs","claim":"x"}]}`
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "DECISION_JSON="+wait))
	r.a.cfg.Governor.Maintainer = "boss"
	r.fk.issues[7] = &Issue{Number: 7, Title: "Old", Body: "done already", Labels: []Label{{"hive/actionable"}}}

	r.tick(t)
	for i, response := range []string{wait, evidence, wait} {
		r.a.cfg.Agents["fake"].Env["DECISION_JSON"] = response
		r.clearBackoff(t)
		r.tick(t)
		b := r.bead(t, 7)
		if i < 2 && (b.Decisions != 0 || b.Escalated || b.DecideWhy == "") {
			t.Fatalf("rejection %d prematurely spent a ruling or parked: %+v", i+1, b)
		}
	}

	b := r.bead(t, 7)
	if !b.Escalated || b.Decisions != 0 || !hasLabel(r.fk.issues[7].Labels, r.a.cfg.Labels.Operator) || hasLabel(r.fk.issues[7].Labels, r.a.cfg.Labels.NeedsHuman) {
		t.Fatalf("three alternating rejections did not go to an operator: %+v labels %v", b, r.fk.issues[7].Labels)
	}
}
