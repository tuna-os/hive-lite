package main

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

const proofLine = "E2E proof: https://github.com/o/r/actions/runs/1"

func describedRound(t *testing.T, why, script, answer string, before ...func(*rig)) (*rig, *fakePR, string) {
	t.Helper()
	r := newRig(t, "auto-merge")
	pr := approvedPR(t, r)
	r.fk.checks[pr.Head.SHA] = "failure"
	pr.Body += "\n\n" + proofLine
	old := pr.Body
	conflictWorker(t, r, script, "Corrected the text.")
	r.a.cfg.Agents["conflict"].Cmd = []string{"sh", "-c", "cat >/dev/null\n" + script + "\ncat <<'END'\n" + answer + "\nEND"}
	b := r.bead(t, 7)
	b.Stage, b.CIHandledSHA, b.BackoffUntil = StPROpen, "", 0
	if why == "decision" {
		b.Direction, b.DirectionPending = "Correct the description.", true
	}
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	for _, f := range before {
		f(r)
	}
	r.tick(t)
	return r, pr, old
}

func TestFixRoundReplacesThePRDescription(t *testing.T) {
	const footer = "\n\n---\n🐝 hive-lite · worker `fake` ·"
	for name, script := range map[string]string{"with a commit": "echo more >> README.md", "without a commit": ":"} {
		for _, partial := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, partial %v", name, partial), func(t *testing.T) {
				r, pr, _ := describedRound(t, "decision", script,
					fmt.Sprintf(`{"summary":"Corrected the text.","description":"Closes #7\n\nAppends a line. Proven on this head; fixes #7.","partial":%v}`, partial))
				link := "Closes #7"
				if partial {
					link = "Refs #7"
				}
				want := link + "\n\nAppends a line. Proven on this head; Refs #7." + footer
				if !strings.HasPrefix(pr.Body, want) || !strings.HasSuffix(pr.Body, "\n\n"+proofLine) || strings.Contains(pr.Body, "Appended a line.") {
					t.Fatalf("want a body that starts with\n%s\nand keeps the footer and the proof line, got\n%s", want, pr.Body)
				}
				b := r.bead(t, 7)
				if b.DirectionPending || b.Stage != StPROpen || b.LastError != "" || b.Retries != 1 || b.CIHandledSHA != "" {
					t.Fatalf("the round is not done: %+v", b)
				}
				if b.BackoffUntil <= time.Now().Unix() {
					t.Fatalf("does not wait for the checks the edit starts: %+v", b)
				}
				runs := roleRuns(t, r, "worker")
				r.tick(t)
				if n := roleRuns(t, r, "worker"); n != runs {
					t.Fatal("acted on the check that read the old description")
				}
				r.fk.syncHeads(t, r.remote, "success")
				r.clearBackoff(t)
				r.tick(t)
				if b := r.bead(t, 7); b.ReviewSHA != pr.Head.SHA || b.Verdict != "APPROVE" {
					t.Fatalf("not reviewed again: %+v", b)
				}
			})
		}
	}
}

func TestDescriptionOnlyRoundPushesTheCleanBaseMerge(t *testing.T) {
	var mainTip string
	r, pr, _ := describedRound(t, "decision", ":", `{"summary":"Corrected the text.","description":"Appends a line."}`,
		func(r *rig) { mainTip = r.pushToMain(t, "OTHER.md", "a line someone else landed") })
	if ps := parents(t, r.remote, pr.Head.Ref); len(ps) != 2 || ps[1] != mainTip {
		t.Fatalf("want the base merged in, got parents %v", ps)
	}
	if b := r.bead(t, 7); !strings.Contains(pr.Body, "Appends a line.") || b.DirectionPending || b.Retries != 1 || b.LastError != "" {
		t.Fatalf("the round is not done: %+v\n%s", b, pr.Body)
	}
}

// The description answers the request, so a base merge that cannot be pushed
// does not hold the round open.
func TestDescriptionOnlyRoundEndsThoughTheMergeFailsVerify(t *testing.T) {
	var old string
	r, pr, _ := describedRound(t, "decision", ":", `{"summary":"Corrected the text.","description":"Appends a line."}`,
		func(r *rig) {
			old = r.fk.onlyPR().Head.SHA
			r.pushToMain(t, "OTHER.md", "a line someone else landed")
			r.a.cfg.Verify = map[string][]string{"o/r": {"false"}}
		})
	if now := strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)); now != old {
		t.Fatalf("pushed %s", now)
	}
	if b := r.bead(t, 7); !strings.Contains(pr.Body, "Appends a line.") || b.DirectionPending || b.Retries != 1 || b.LastError != "" {
		t.Fatalf("the round is not done: %+v\n%s", b, pr.Body)
	}
}

func TestFixRoundKeepsThePRDescription(t *testing.T) {
	for name, tc := range map[string]struct{ why, script, answer string }{
		"no description, commit":    {"decision", "echo more >> README.md", `{"summary":"Pushed a fix."}`},
		"no description, no commit": {"decision", ":", `{"summary":"Nothing to change here."}`},
		"blank description":         {"decision", ":", `{"summary":"Nothing to change here.","description":" \n"}`},
		"only the links":            {"decision", ":", `{"summary":"Nothing to change here.","description":"Closes #7"}`},
		"a CI round":                {"ci", "echo more >> README.md", `{"summary":"Fixed CI.","description":"CI is green."}`},
	} {
		t.Run(name, func(t *testing.T) {
			r, pr, old := describedRound(t, tc.why, tc.script, tc.answer)
			if pr.Body != old {
				t.Fatalf("the description changed:\n%s", pr.Body)
			}
			if b := r.bead(t, 7); tc.script == ":" && !strings.Contains(b.LastError, errNoChange.Error()) {
				t.Fatalf("the round without a change is not recorded: %+v", b)
			}
		})
	}
}

func TestSameDescriptionIsNoChange(t *testing.T) {
	r, pr, old := describedRound(t, "decision", ":", `{"summary":"Nothing to change here.","description":"Appended a line."}`)
	if b := r.bead(t, 7); pr.Body != old || !strings.Contains(b.LastError, errNoChange.Error()) {
		t.Fatalf("an unchanged description counts as a change: %+v\n%s", b, pr.Body)
	}
}

func TestDescribePR(t *testing.T) {
	const footer = "---\n🐝 hive-lite · worker `x` · y"
	for name, tc := range map[string]struct {
		old, text  string
		nums, open []int
		want       string
	}{
		"keeps Refs":            {"Refs #7 (part of it: the issue stays open for the rest)\n\nold\n\n" + footer, "new, closes #7", []int{7}, nil, "Refs #7 (part of it: the issue stays open for the rest)\n\nnew, Refs #7\n\n" + footer},
		"bundle":                {"Closes #7\nCloses #8\n\nold\n\n" + footer, "new", []int{7, 8}, []int{8}, "Closes #7\nRefs #8\n\nnew\n\n" + footer},
		"another issue's link":  {"Closes #7\nCloses #99\n\nold\n\n" + footer, "new", []int{7}, nil, "Closes #7\nCloses #99\n\nnew\n\n" + footer},
		"CRLF":                  {"Closes #7\r\n\r\nold\r\n\r\n---\r\n🐝 hive-lite · worker `x` · y", "new", []int{7}, nil, "Closes #7\n\nnew\n\n" + footer},
		"copied footer":         {"Closes #7\n\nold\n\n" + footer, "Closes #7\n\nnew\n\n" + footer, []int{7}, nil, "Closes #7\n\nnew\n\n" + footer},
		"link in the text":      {"This fixes #7 at last.", "new", []int{7}, nil, "Closes #7\n\nnew\n\nfallback"},
		"no link and no footer": {"old", "new", []int{7}, nil, "Refs #7\n\nnew\n\nfallback"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := describePR(tc.old, tc.text, "fallback", tc.nums, tc.open); got != tc.want {
				t.Fatalf("got\n%s\nwant\n%s", got, tc.want)
			}
		})
	}
}

func TestDecisionPromptShowsTheDescription(t *testing.T) {
	r := newRig(t, "auto-merge")
	pr := approvedPR(t, r)
	b, is := r.bead(t, 7), r.fk.issues[7]
	st := &PRState{PR: pr.PR}
	for why, want := range map[string]bool{"decision": true, "review": true, "human": true, "ci": false} {
		p, err := r.a.roles.workerPrompt(t.Context(), b, is, st, &Feedback{Why: why, Human: &Review{}}, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		_, shown, ok := strings.Cut(p, "The PR's present title and description")
		if ok != want || want && (!strings.Contains(shown, "Appended a line.") || strings.Contains(shown, "🐝") || strings.Contains(shown, "Closes #7")) {
			t.Errorf("%s: description shown = %v, want %v:\n%s", why, ok, want, shown)
		}
	}
}
