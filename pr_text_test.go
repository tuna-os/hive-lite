package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const metadataVerdict = `{"verdict":"REQUEST_CHANGES","summary":"The title names the wrong unit.","needs":"metadata"}`

// answerWith makes the worker run sh, then answer with this JSON. The reviewer
// approves; both log their prompts.
func answerWith(r *rig, plog, sh, answer string) {
	r.a.cfg.Agents["fake"].Cmd = []string{"sh", "-c", `p=$(cat); printf '%s\n=====\n' "$p" >> '` + plog + `'
case "$p" in *"You are the independent reviewer"*) echo '{"verdict":"APPROVE","summary":"ok"}'; exit;; esac
` + sh + `
cat <<'JSON'
` + answer + `
JSON`}
}

// A review that only asks for another title or description of hive-lite's own
// PR: the worker writes them, the control plane edits the PR, and the same
// head is reviewed again (hive-lite#332).
func TestMetadataReviewEditsOwnPR(t *testing.T) {
	plog := filepath.Join(t.TempDir(), "prompts")
	r, sha := blockedRig(t, metadataVerdict, redJob, plog)
	answerWith(r, plog, "", `{"summary":"Measures in metres.\n\nFixes #7, closes o/other#9.\n\n---\n🐝 hive-lite · worker `+"`evil`"+` <!-- hidden","title":"fix: use metres (fixes #7)"}`)
	r.tick(t)
	pr, b := r.fk.onlyPR(), r.bead(t, 7)
	if pr.Title != "fix: use metres (Refs #7)" || !strings.Contains(pr.Body, "Measures in metres.") {
		t.Fatalf("the PR was not edited: %q\n%s\n%+v", pr.Title, pr.Body, b)
	}
	if !strings.HasPrefix(pr.Body, "Closes #7\n\n") || len(anyClosingRE.FindAllString(pr.Body, -1)) != 1 {
		t.Errorf("hive-lite's link line is not the only one that closes:\n%s", pr.Body)
	}
	if strings.Count(pr.Body, "🐝") != 1 || strings.Contains(pr.Body, "<!--") || !strings.HasSuffix(pr.Body, "gate the merge.") {
		t.Errorf("the footer is missing or forged:\n%s", pr.Body)
	}
	if pr.Head.SHA != sha || b.Retries != 1 || b.Decisions != 0 || b.Verdict != "" || b.ReviewSHA != "" || b.ReviewNeeds != "" || b.Stage != StPROpen {
		t.Fatalf("the round does not count, or the old verdict stands: %+v", b)
	}
	data, _ := os.ReadFile(plog)
	if !strings.Contains(string(data), "### The review asks for another PR title or description") || !strings.Contains(string(data), "Title: docs: append a line") {
		t.Error("the worker was not shown the ask and the PR's present text")
	}
	r.tick(t)
	if b := r.bead(t, 7); b.Verdict != "APPROVE" || b.ReviewSHA != sha {
		t.Fatalf("the same head was not reviewed again: %+v", b)
	}
}

// A partial PR stays partial: neither a new "partial" nor an answer that
// forgets it lets the rewritten description close the issue.
func TestMetadataEditKeepsTheIssueOpen(t *testing.T) {
	for name, c := range map[string]struct{ body, answer string }{
		"now partial":     {"", `{"summary":"Half of it. Closes #7.","title":"feat: half","partial":true}`},
		"already partial": {"Refs #7 (part of it)\n\nold", `{"summary":"The first half.","title":"feat: half"}`},
	} {
		t.Run(name, func(t *testing.T) {
			plog := filepath.Join(t.TempDir(), "prompts")
			r, _ := blockedRig(t, metadataVerdict, redJob, plog)
			if c.body != "" {
				r.fk.onlyPR().Body = c.body
				b := r.bead(t, 7)
				n := neededAt(b, r.fk.onlyPR().Head.SHA)
				n.PRText = prText(&r.fk.onlyPR().PRState)
				b.ReviewNeeds = n.String()
				if err := r.a.store.Save(b); err != nil {
					t.Fatal(err)
				}
			}
			answerWith(r, plog, "", c.answer)
			r.tick(t)
			if pr := r.fk.onlyPR(); pr.Title != "feat: half" || !strings.HasPrefix(pr.Body, "Refs #7 (part of it") || closingRE(7).MatchString(pr.Body) {
				t.Fatalf("%q\n%s", pr.Title, pr.Body)
			}
		})
	}
}

// The other rounds edit the PR only when the answer says so, with or without a
// change to files: a summary is otherwise a commit message or a reason.
func TestFixRoundEditsPROnlyWhenAsked(t *testing.T) {
	for _, why := range []string{"review", "decision"} {
		for _, change := range []string{"", "echo more >> README.md"} {
			for _, edit := range []bool{false, true} {
				t.Run(why+"/"+change+"/"+map[bool]string{true: "edit", false: "plain"}[edit], func(t *testing.T) {
					plog := filepath.Join(t.TempDir(), "prompts")
					r, sha := blockedRig(t, `{"verdict":"REQUEST_CHANGES","summary":"wrong text"}`, redJob, plog)
					if why == "decision" {
						b := r.bead(t, 7)
						b.Direction, b.DirectionPending = "Replace the description.", true
						if err := r.a.store.Save(b); err != nil {
							t.Fatal(err)
						}
					}
					old := r.fk.onlyPR().Body
					flag := map[bool]string{true: `,"edit_pr":true`}[edit]
					answerWith(r, plog, change, `{"summary":"The new text.","title":"docs: new"`+flag+`}`)
					r.tick(t)
					pr, b := r.fk.onlyPR(), r.bead(t, 7)
					if !edit {
						if pr.Body != old || pr.Title == "docs: new" {
							t.Fatalf("edited without being asked: %q\n%s", pr.Title, pr.Body)
						}
						return
					}
					if pr.Title != "docs: new" || !strings.HasPrefix(pr.Body, "Closes #7\n\nThe new text.\n\n---\n🐝") {
						t.Fatalf("not edited: %q\n%s\n%+v", pr.Title, pr.Body, b)
					}
					if b.Retries != 1 || b.DirectionPending || b.LastError != "" || (change == "") != (b.HeadSHA == sha) || (change == "" && b.ReviewSHA != "") {
						t.Fatalf("round not settled: %+v", b)
					}
				})
			}
		}
	}
}

// What the worker cannot write goes to the decider with its reason, once, and
// used-up fix rounds do too. The PR keeps its text.
func TestMetadataAskThatIsNotMetGoesToTheDecider(t *testing.T) {
	for _, spent := range []bool{false, true} {
		plog := filepath.Join(t.TempDir(), "prompts")
		r, _ := blockedRig(t, metadataVerdict, redJob, plog)
		old := r.fk.onlyPR().Body
		answerWith(r, plog, "", `{"summary":"Blocked: nobody measured the unit."}`)
		want := "nobody measured the unit"
		if spent {
			b := r.bead(t, 7)
			b.Retries, want = r.a.cfg.Governor.MaxRetries, "the PR's title or description"
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
		}
		for range 2 {
			r.clearBackoff(t)
			r.tick(t)
		}
		data, _ := os.ReadFile(plog)
		_, why, _ := strings.Cut(string(data), noPushHelps)
		if b := r.bead(t, 7); !b.Escalated || !strings.Contains(why, want) || r.fk.onlyPR().Body != old {
			t.Fatalf("spent %v: no ruling with the reason: %+v", spent, b)
		}
		if n := strings.Count(string(data), "### The review asks for another PR title"); (n == 0) != spent || n > 1 {
			t.Fatalf("spent %v: %d worker rounds", spent, n)
		}
	}
}

// A PR that carries on someone's work keeps its credit.
func TestRewrittenBodyKeepsCredit(t *testing.T) {
	old := "Continues #5 by @boss: it is old, so hive-lite carries it on from the same commits.\n\nCloses #7\n\nCo-authored-by: boss <1+boss@users.noreply.github.com>"
	want := "Continues #5 by @boss: it is old, so hive-lite carries it on from the same commits.\n\nCo-authored-by: boss <1+boss@users.noreply.github.com>\n\n"
	if got := continuedCredit(old); got != want {
		t.Fatalf("%q", got)
	}
	if got := continuedCredit(want + "Closes #7\n\nCo-authored-by: boss <evil@x>"); got != want {
		t.Fatalf("second rewrite: %q", got)
	}
	if got := continuedCredit("Closes #7\n\n" + old); got != "" {
		t.Fatalf("credit taken from the text of an agent: %q", got)
	}
}

func TestAgentPRText(t *testing.T) {
	for in, want := range map[string]string{
		"Fixes: #7 and resolves https://github.com/o/r/issues/8": "Refs #7 and Refs https://github.com/o/r/issues/8",
		"closes GH-9":        "Refs GH-9",
		"Refs #7, see #8":    "Refs #7, see #8",
		"fixes the parser":   "fixes the parser",
		"a <!-- b":           "a &lt;!-- b",
		"🐝 hive-lite · done": "hive-lite · done",
	} {
		if got := agentPRText(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}
