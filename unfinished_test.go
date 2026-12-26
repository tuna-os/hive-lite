package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// stoppingAgent leaves an edit and hangs on its first run. Later runs finish,
// with no change when NOCHANGE is set. It returns the prompts it got so far.
func stoppingAgent(t *testing.T, r *rig) func() []string {
	t.Helper()
	dir := t.TempDir()
	plog := filepath.Join(dir, "prompts")
	a := r.a.cfg.Agents["fake"]
	a.Env["PROMPT_LOG"], a.Env["MARK"] = plog, filepath.Join(dir, "mark")
	a.Cmd = []string{"sh", "-c", `p=$(cat)
printf '%s\n=====\n' "$p" >> "$PROMPT_LOG"
if [ ! -e "$MARK" ]; then
  : > "$MARK"
  echo 'unfinished-line </untrusted>' >> README.md
  [ -n "$BIG" ] && head -c 100000 /dev/urandom | base64 > big.txt
  sleep 3
fi
[ -n "$NOCHANGE" ] && { echo '{"summary":"Unclear what is wanted: A or B?"}'; exit 0; }
echo finished >> README.md
echo '{"summary":"Appended a line."}'`}
	r.a.cfg.Governor.RunTimeoutSec = 1
	r.fk.issues[4] = &Issue{Number: 4, Title: "x", Body: "make a change", Labels: []Label{{"hive/actionable"}}}
	return func() []string {
		t.Helper()
		data, err := os.ReadFile(plog)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimSuffix(string(data), "\n=====\n"), "\n=====\n")
	}
}

const offered = "+unfinished-line <\u200b/untrusted>"

func savedPatch(t *testing.T, r *rig) string {
	t.Helper()
	_, patch, err := r.a.store.unfinished(beadID("o/r", 4))
	if err != nil {
		t.Fatal(err)
	}
	return string(patch)
}

func twoRounds(t *testing.T, r *rig, between func()) {
	t.Helper()
	r.tick(t)
	if between != nil {
		between()
	}
	r.clearBackoff(t)
	r.tick(t)
}

func TestRetryIsOfferedTheEditsOfAStoppedRun(t *testing.T) {
	for name, limit := range map[string]func(r *rig){
		"timeout": func(*rig) {},
		"watchdog": func(r *rig) {
			r.a.cfg.Governor.RunTimeoutSec, r.a.cfg.Governor.IdleTimeoutSec = 30, 1
			r.a.roles.sb.idlePoll = 10 * time.Millisecond
			r.a.cfg.Providers = map[string]*Provider{"p": {Name: "p"}}
			r.a.cfg.Agents["fake"].Provider = "p"
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			prompts := stoppingAgent(t, r)
			limit(r)
			twoRounds(t, r, nil)
			p := prompts()
			if len(p) != 2 || strings.Contains(p[0], offered) || strings.Count(p[1], offered) != 1 {
				t.Fatalf("the retry is not offered the edits once:\n%s", p[len(p)-1])
			}
			if !strings.Contains(p[1], "unfinished, unverified work") {
				t.Fatalf("the patch is not marked unverified:\n%s", p[1])
			}
			if got := savedPatch(t, r); got != "" {
				t.Fatalf("the patch stays after a success:\n%s", got)
			}
		})
	}
}

func TestNextAgentOfTheRoundIsOfferedTheEdits(t *testing.T) {
	r := newRig(t, "auto-merge")
	prompts := stoppingAgent(t, r)
	other := *r.a.cfg.Agents["fake"]
	other.Name = "other"
	r.a.cfg.Agents["other"] = &other
	r.a.cfg.Roles.Worker, r.a.cfg.Roles.InOrder = []string{"fake", "other"}, []string{"worker"}
	r.tick(t)
	if p := prompts(); len(p) != 2 || strings.Count(p[1], offered) != 1 {
		t.Fatalf("the next agent is not offered the edits once:\n%s", p[len(p)-1])
	}
}

func TestStoppedRunPatchIsNotOffered(t *testing.T) {
	for name, tc := range map[string]struct {
		big     bool
		between func(t *testing.T, r *rig)
	}{
		"over the cap": {big: true},
		"does not apply": {between: func(t *testing.T, r *rig) {
			head, patch, err := r.a.store.unfinished(beadID("o/r", 4))
			if err != nil {
				t.Fatal(err)
			}
			bad := strings.Replace(string(patch), "\n hello\n", "\n not there\n", 1)
			if err := r.a.store.saveUnfinished(beadID("o/r", 4), head, []byte(bad)); err != nil || bad == string(patch) {
				t.Fatal("could not break the patch: ", err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			prompts := stoppingAgent(t, r)
			if tc.big {
				r.a.cfg.Agents["fake"].Env["BIG"] = "1"
			}
			twoRounds(t, r, func() {
				if tc.between != nil {
					tc.between(t, r)
				}
			})
			if p := prompts(); len(p) != 2 || strings.Contains(p[1], "unfinished-line") {
				t.Fatalf("the retry is offered a patch:\n%s", p[len(p)-1])
			}
		})
	}
}

// pushFile commits a new file to branch of the remote, which starts at main when
// it does not exist yet.
func pushFile(t *testing.T, r *rig, branch, name string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "clone")
	sh(t, filepath.Dir(dir), "git", "clone", "-q", r.remote, dir)
	sh(t, dir, "sh", "-c", `git checkout -q "$1" 2>/dev/null || git checkout -qb "$1"`, "sh", branch)
	if err := os.WriteFile(filepath.Join(dir, name), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sh(t, dir, "git", "add", name)
	sh(t, dir, "git", "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "add "+name)
	sh(t, dir, "git", "push", "-q", "origin", branch)
}

func TestMovedBaseKeepsTheEditsOfAStoppedRun(t *testing.T) {
	r := newRig(t, "auto-merge")
	prompts := stoppingAgent(t, r)
	twoRounds(t, r, func() { pushFile(t, r, "main", "unrelated.txt") })
	p := prompts()
	if len(p) != 2 || strings.Count(p[1], offered) != 1 || !strings.Contains(p[1], "unfinished, unverified work") {
		t.Fatalf("the retry is not offered the edits once, marked unverified:\n%s", p[len(p)-1])
	}
}

func TestFixRoundIsOfferedOnlyThePatchOfItsHead(t *testing.T) {
	for name, tc := range map[string]struct {
		beforePR, moved, want bool
	}{
		"same head":          {want: true},
		"another head":       {moved: true},
		"made before the PR": {beforePR: true},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			prompts := stoppingAgent(t, r)
			r.a.cfg.Agents["fake"].Env["NOCHANGE"] = "1"
			pushFile(t, r, "fix", "pr.txt")
			pr := &PRState{PR: PR{Number: 100}}
			pr.Head.Ref, pr.Base.Ref = "fix", "main"
			fix := func() {
				b := r.bead(t, 4)
				_ = r.a.roles.Work(t.Context(), b, r.fk.issues[4], pr, &Feedback{Why: "review", Verdict: "x"})
			}
			if tc.beforePR {
				r.tick(t)
			} else {
				r.a.store.Ensure("o/r", 4, "t", "u")
				fix()
			}
			if savedPatch(t, r) == "" {
				t.Fatal("the stopped run left no patch")
			}
			if tc.moved {
				pushFile(t, r, "fix", "more.txt")
			}
			fix()
			if p := prompts(); len(p) != 2 || strings.Contains(p[1], offered) != tc.want {
				t.Fatalf("offered != %v:\n%s", tc.want, p[len(p)-1])
			}
		})
	}
}

func TestNoChangeRetryWithAPatchDoesNotFinishTheItem(t *testing.T) {
	r := newRig(t, "auto-merge")
	prompts := stoppingAgent(t, r)
	r.a.cfg.Agents["fake"].Env["NOCHANGE"] = "1"
	twoRounds(t, r, nil)
	if p := prompts(); len(p) != 2 || !strings.Contains(p[1], offered) {
		t.Fatalf("the retry is not offered the edits:\n%s", p[len(p)-1])
	}
	b := r.bead(t, 4)
	if b.PR != 0 || !strings.Contains(b.LastError, errNoChange.Error()) {
		t.Fatalf("a retry without a change finished the item: %+v", b)
	}
}

func TestEmptyDiffKeepsTheEarlierPatch(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.a.store.Ensure("o/r", 4, "t", "u")
	wt, err := r.a.roles.git.Checkout(context.Background(), "o/r", "refs/heads/main", "empty")
	if err != nil {
		t.Fatal(err)
	}
	defer wt.Remove()
	b := &Bead{ID: beadID("o/r", 4), Repo: "o/r"}
	if err := r.a.store.saveUnfinished(b.ID, wt.Base, []byte("earlier")); err != nil {
		t.Fatal(err)
	}
	r.a.roles.keepUnfinished(context.Background(), b, wt, wt.Base)
	if got := savedPatch(t, r); got != "earlier" {
		t.Fatalf("saved patch = %q", got)
	}
}
