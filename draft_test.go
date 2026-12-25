package main

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDeciderMergeReadiesItsOwnDraft(t *testing.T) {
	const merge = `DECISION_JSON={"decision":"MERGE","rationale":"Sound.","evidence":[{"kind":"file","ref":"README.md:1","claim":"the readme"}]}`
	ruled := func(t *testing.T, branch string) (*rig, *fakePR) {
		r := withDecider(newRig(t, "auto-merge", merge))
		pr := approvedPR(t, r)
		r.fk.mu.Lock()
		pr.Draft, pr.NodeID, pr.Merged, pr.State = true, "PR_7", false, "open"
		if branch != "" {
			pr.Head.Ref = branch
		}
		r.fk.mu.Unlock()
		b := r.bead(t, 7)
		b.Stage, b.DecideWhy = StNeedsHuman, "rule on it"
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
		return r, pr
	}
	const staleTitle, staleBody = "ci(ohio): experiment (draft, #302)", "Do not merge"
	stale := func(r *rig, pr *fakePR, body string) {
		r.fk.mu.Lock()
		defer r.fk.mu.Unlock()
		pr.Title, pr.Body = staleTitle, body
	}
	t.Run("stale text is rewritten from the branch before the merge", func(t *testing.T) {
		r, pr := ruled(t, "")
		stale(r, pr, staleBody)
		r.tick(t)
		if pr.Draft || pr.Title != "docs: append a line" || strings.Contains(pr.Body, staleBody) {
			t.Fatalf("draft %v, %q\n%s\n%+v", pr.Draft, pr.Title, pr.Body, r.bead(t, 7))
		}
		if !strings.HasPrefix(pr.Body, "Closes #7\n\n") || !strings.Contains(pr.Body, "- `README.md`") || !strings.Contains(pr.Body, footerMark) {
			t.Fatalf("not the branch's text:\n%s", pr.Body)
		}
		for range 6 {
			r.clearBackoff(t)
			r.tick(t)
		}
		if !pr.Merged {
			t.Fatalf("not merged: %+v", r.bead(t, 7))
		}
	})
	t.Run("current text is left as it is", func(t *testing.T) {
		r, pr := ruled(t, "")
		title, body := pr.Title, pr.Body
		r.tick(t)
		if pr.Draft || pr.Title != title || pr.Body != body {
			t.Fatalf("draft %v, %q\n%s", pr.Draft, pr.Title, pr.Body)
		}
	})
	t.Run("an issue kept open stays referenced, and bundled issues keep their links", func(t *testing.T) {
		r, pr := ruled(t, "")
		stale(r, pr, "Closes #7\nCloses #8\n\nDo not merge until the experiment ends.")
		if _, err := r.a.store.Ensure("o/r", 8, "y", "o/r#8"); err != nil {
			t.Fatal(err)
		}
		if err := r.a.store.OpenBundle(beadID("o/r", 7), []string{beadID("o/r", 8)}); err != nil {
			t.Fatal(err)
		}
		if err := r.a.gov.readyOwnDraft(t.Context(), &Decision{KeepOpen: true}, r.bead(t, 7), &pr.PRState); err != nil {
			t.Fatal(err)
		}
		if pr.Draft || !strings.HasPrefix(pr.Body, "Refs #7\nCloses #8\n\n") {
			t.Fatalf("draft %v:\n%s", pr.Draft, pr.Body)
		}
	})
	t.Run("text corrected during the ruling is not overwritten", func(t *testing.T) {
		r, pr := ruled(t, "")
		stale(r, pr, staleBody)
		seen := pr.PRState
		r.fk.mu.Lock()
		pr.Title, pr.Body = "docs: corrected", "Written by the operator."
		r.fk.mu.Unlock()
		if err := r.a.gov.readyOwnDraft(t.Context(), &Decision{}, r.bead(t, 7), &seen); err != nil {
			t.Fatal(err)
		}
		if pr.Draft || pr.Title != "docs: corrected" || pr.Body != "Written by the operator." {
			t.Fatalf("draft %v, %q\n%s", pr.Draft, pr.Title, pr.Body)
		}
	})
	t.Run("a stale title leaves the body", func(t *testing.T) {
		r, pr := ruled(t, "")
		stale(r, pr, "Closes #7\n\nAppends a line.")
		if err := r.a.gov.readyOwnDraft(t.Context(), &Decision{}, r.bead(t, 7), &pr.PRState); err != nil {
			t.Fatal(err)
		}
		if pr.Draft || pr.Title != "docs: append a line" || pr.Body != "Closes #7\n\nAppends a line." {
			t.Fatalf("draft %v, %q\n%s", pr.Draft, pr.Title, pr.Body)
		}
	})
	t.Run("a stale body leaves the title", func(t *testing.T) {
		r, pr := ruled(t, "")
		stale(r, pr, staleBody)
		r.fk.mu.Lock()
		pr.Title = "feat: add draft mode"
		r.fk.mu.Unlock()
		if err := r.a.gov.readyOwnDraft(t.Context(), &Decision{}, r.bead(t, 7), &pr.PRState); err != nil {
			t.Fatal(err)
		}
		if pr.Draft || pr.Title != "feat: add draft mode" || !strings.Contains(pr.Body, "- `README.md`") {
			t.Fatalf("draft %v, %q\n%s", pr.Draft, pr.Title, pr.Body)
		}
	})
	t.Run("text that cannot be refreshed keeps the PR a draft", func(t *testing.T) {
		r, pr := ruled(t, "")
		stale(r, pr, staleBody)
		unknown := pr.PRState
		unknown.Head.SHA = strings.Repeat("0", 40)
		err := r.a.gov.readyOwnDraft(t.Context(), &Decision{}, r.bead(t, 7), &unknown)
		if err == nil || !strings.Contains(err.Error(), "refresh the text") || !pr.Draft || pr.Body != staleBody {
			t.Fatalf("draft %v, err %v", pr.Draft, err)
		}
	})
	t.Run("ready, a wait for its checks, then the merge", func(t *testing.T) {
		r, pr := ruled(t, "")
		r.tick(t)
		if b := r.bead(t, 7); pr.Draft || pr.Merged || b.Stage != StPROpen || b.BackoffUntil <= time.Now().Unix() {
			t.Fatalf("draft %v, merged %v: %+v", pr.Draft, pr.Merged, b)
		}
		for range 3 {
			r.clearBackoff(t)
			r.tick(t)
		}
		if !pr.Merged {
			t.Fatalf("not merged: %+v", r.bead(t, 7))
		}
	})
	t.Run("a red check that readiness started holds the merge", func(t *testing.T) {
		r, pr := ruled(t, "")
		r.tick(t)
		r.fk.syncHeads(t, r.remote, "failure")
		r.clearBackoff(t)
		r.tick(t)
		if pr.Merged {
			t.Fatal("merged on red checks")
		}
	})
	t.Run("a step of the owner that holds the PR comes first", func(t *testing.T) {
		r, pr := ruled(t, "")
		b := r.bead(t, 7)
		b.declareStep(byReviewer, "fake", pr.Head.SHA, &ownerStep{Step: moveSecret})
		r.fk.mu.Lock()
		r.fk.mq, r.fk.dequeueErr, r.fk.inQueue[pr.Number] = true, true, true
		r.fk.mu.Unlock()
		if err := r.a.gov.applyDecision(t.Context(), b, r.fk.issues[7], &pr.PRState, &Decision{Decision: "MERGE", Rationale: "Sound.", Agent: "fake"}); err != nil {
			t.Fatal(err)
		}
		if r.fk.runQueue(); !pr.Draft || pr.Merged {
			t.Fatalf("draft %v, merged %v without the owner's answer: %+v", pr.Draft, pr.Merged, b)
		}
	})
	t.Run("someone else's draft stays a draft", func(t *testing.T) {
		r, pr := ruled(t, "their-branch")
		stale(r, pr, staleBody)
		b := r.bead(t, 7)
		if err := r.a.gov.readyOwnDraft(t.Context(), &Decision{}, b, &pr.PRState); err == nil || !pr.Draft || pr.Title != staleTitle || pr.Body != staleBody {
			t.Fatalf("draft %v, err %v, %q\n%s", pr.Draft, err, pr.Title, pr.Body)
		}
	})
}

func TestStaleDraftText(t *testing.T) {
	for title, want := range map[string]bool{
		"ci(ohio): experiment (draft, #302)":           true,
		"feat: x [experiment #302]":                    true,
		"experiment: try the new base for #302":        true,
		"ci: experiment (#302)":                        true,
		"experiment: retry #7":                         false,
		"feat: draft mode (#7)":                        false,
		"feat: draft mode (draft, #7)":                 false,
		"feat: draft mode":                             false,
		"fix: x (#302)":                                false,
		"fix: keep drafts draft (follow-up to #302)":   false,
		"fix: mark a draft ready (#302)":               false,
		"docs: describe the experiment flag from #302": false,
		"feat(draft): keep the text (#302)":            false,
	} {
		if got := staleDraftPRTitle(title, 7); got != want {
			t.Errorf("staleDraftPRTitle(%q) = %v", title, got)
		}
	}
	for body, want := range map[string]bool{
		"Do not merge":  true,
		"DO NOT MERGE.": true,
		"Intro.\r\n\r\n**Do not merge.** An experiment.":             true,
		"**Do not merge this PR** until #3 lands.":                   true,
		"> [!WARNING]\n> Do not merge":                               true,
		"⚠️ Do not merge yet":                                        true,
		"## Do not merge":                                            true,
		"Do not merge this branch: it only measures.":                true,
		"Do not merge units with the same name.":                     false,
		"The rules:\n- Do not merge: entries with different arches.": false,
		"* Do not merge entries before sorting.\n+ Do not merge":     false,
		"1. Do not merge.":                                           false,
		"Do not merge: entries differ.":                              false,
		"Do not merge - entries differ.":                             false,
		"The log says:\n```\nDo not merge\n```\nOK":                  false,
		"<!--\nDo not merge until ready\n-->\nText":                  false,
	} {
		if got := holdNotice(body); got != want {
			t.Errorf("hold notice in %q = %v", body, got)
		}
	}
	got := branchTitle([]string{"draft.go"}, []prCommit{{Subject: "feat: add draft mode"}})
	if got != "feat: add draft mode" {
		t.Errorf("branchTitle = %q", got)
	}
}

func TestFixRoundDeletesCommittedControlFile(t *testing.T) {
	for _, file := range []string{".hive/pr-title.txt", ".hive/pr-body.md"} {
		t.Run(file, func(t *testing.T) {
			dir := t.TempDir()
			asked := filepath.Join(dir, "asked")
			r := newRig(t, "auto-merge")
			r.a.cfg.Agents["fake"].Cmd = []string{"sh", "-c", `p=$(cat)
case "$p" in *"You are the independent reviewer"*)
  if [ -e '` + asked + `' ]; then echo '{"verdict":"APPROVE","summary":"ok"}'; else : > '` + asked + `'; echo '{"verdict":"REQUEST_CHANGES","summary":"remove the stray file"}'; fi
  exit;; esac
if [ -e ` + file + ` ]; then rm ` + file + `; else echo more >> README.md; mkdir -p .hive; echo stray > ` + file + `; fi
echo '{"summary":"Done.","title":"docs: append a line"}'`}
			r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
			r.tick(t)
			has := func() bool {
				return sh(t, r.remote, "git", "ls-tree", "--name-only", r.fk.onlyPR().Head.Ref, file) != ""
			}
			if !has() {
				t.Fatal("the first round did not commit the file")
			}
			for range 3 {
				r.fk.syncHeads(t, r.remote, "success")
				r.clearBackoff(t)
				r.tick(t)
				if !has() {
					break
				}
			}
			if b := r.bead(t, 7); has() || strings.Contains(b.LastError, errNoChange.Error()) {
				t.Fatalf("the deletion was not pushed: %+v", b)
			}
		})
	}
}
