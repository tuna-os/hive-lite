package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/hive/crux/api"
)

func TestLastFixRoundIsReviewed(t *testing.T) {
	r := newRig(t, "auto-merge", "RC_FIRST=3", "RC_COUNT="+filepath.Join(t.TempDir(), "n"))
	r.fk.issues[6] = &Issue{Number: 6, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	pr := r.fk.onlyPR()
	for i := 0; i < 12 && !pr.Merged; i++ {
		r.fk.syncHeads(t, r.remote, "success")
		r.clearBackoff(t)
		r.tick(t)
	}
	if b := r.bead(t, 6); !pr.Merged || b.Stage != StMerged {
		t.Fatalf("3rd fix head not reviewed and merged: %+v", b)
	}
}

func TestWorkerFailureBackoff(t *testing.T) {
	r := newRig(t, "auto-merge", "WORKER_FAIL=boom")
	r.fk.issues[4] = &Issue{Number: 4, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	if b := r.bead(t, 4); b.Retries != 1 || b.BackoffUntil <= time.Now().Unix() || b.Stage != StActionable {
		t.Fatalf("after failure: %+v", b)
	}
	r.tick(t)
	if runs, _ := r.a.store.Runs(10); len(runs) != 1 {
		t.Fatalf("ran during backoff: %d", len(runs))
	}
}

func TestWorkerTimeoutRetryUsesDifferentAgentAndSmallerSlice(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.a.cfg.Governor.RunTimeoutSec = 1
	marker := filepath.Join(t.TempDir(), "timeout-once")
	fake := r.a.cfg.Agents["fake"]
	fake.Env["WORKER_TIMEOUT_MARKER"] = marker
	fake.Env["WORKER_TIMEOUT_SECONDS"] = "3"
	otherPrompt := filepath.Join(t.TempDir(), "other-prompt.log")
	other := *fake
	other.Name = "other"
	other.Env = maps.Clone(fake.Env)
	delete(other.Env, "WORKER_TIMEOUT_MARKER")
	delete(other.Env, "WORKER_TIMEOUT_SECONDS")
	other.Env["PROMPT_LOG"] = otherPrompt
	r.a.cfg.Agents["other"] = &other
	r.a.cfg.Roles.Worker = []string{"fake", "other"}
	r.a.roles.cool = map[string]time.Time{"other": time.Now().Add(time.Hour)}
	r.fk.issues[4] = &Issue{Number: 4, Title: "x", Body: "make a change", Labels: []Label{{"hive/actionable"}}}

	r.tick(t)
	b := r.bead(t, 4)
	if !strings.Contains(b.LastError, api.StepTimeout) {
		t.Fatalf("first round did not time out: %q", b.LastError)
	}
	r.a.roles.coolMu.Lock()
	timeouts := r.a.roles.broken["fake"]
	delete(r.a.roles.cool, "other")
	r.a.roles.coolMu.Unlock()
	if timeouts != 1 {
		t.Fatalf("timeout failure count for fake = %d, want 1", timeouts)
	}

	r.clearBackoff(t)
	r.tick(t)
	prompt, err := os.ReadFile(otherPrompt)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(prompt), "previous attempt hit the run timeout") ||
		!strings.Contains(string(prompt), "smaller") ||
		!strings.Contains(string(prompt), "partial") {
		t.Fatalf("retry prompt does not ask for a smaller partial slice:\n%s", prompt)
	}
}

func TestFixRoundAfterWorkerTimeoutAsksForAFocusedChange(t *testing.T) {
	const note = "previous attempt hit the run timeout"
	r := newRig(t, "auto-merge")
	r.a.cfg.Roles.InOrder = []string{"worker"}
	r.fk.issues[4] = &Issue{Number: 4, Title: "x", Body: "make a change", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "failure")

	dir := t.TempDir()
	plog := filepath.Join(dir, "prompts")
	fake := r.a.cfg.Agents["fake"]
	other := *fake
	other.Name, other.Env = "other", maps.Clone(fake.Env)
	r.a.cfg.Agents["other"] = &other
	r.a.cfg.Roles.Worker = []string{"fake", "other"}
	r.a.cfg.Governor.RunTimeoutSec = 1
	fake.Env["PROMPT_LOG"] = plog
	fake.Env["WORKER_TIMEOUT_MARKER"], fake.Env["WORKER_TIMEOUT_SECONDS"] = filepath.Join(dir, "timeout-once"), "3"

	for range 3 {
		r.clearBackoff(t)
		r.tick(t)
		r.fk.syncHeads(t, r.remote, "failure")
	}
	runs, err := r.a.store.ItemRuns(beadID("o/r", 4))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, run := range runs {
		got = append(got, run.Agent+" "+run.Status)
	}
	if want := []string{"fake succeeded", "fake timeout", "other succeeded", "fake succeeded", "fake succeeded"}; !slices.Equal(got, want) {
		t.Fatalf("runs = %q, want %q", got, want)
	}
	data, err := os.ReadFile(plog)
	if err != nil {
		t.Fatal(err)
	}
	prompts := strings.Split(strings.TrimSuffix(string(data), "\n=====\n"), "\n=====\n")
	if len(prompts) != 3 {
		t.Fatalf("%d fix prompts, want 3", len(prompts))
	}
	for i, want := range []bool{false, true, false} {
		if !strings.Contains(prompts[i], "### Failing CI") || strings.Contains(prompts[i], note) != want {
			t.Errorf("fix round %d: timeout note = %v, want %v:\n%s", i+1, !want, want, prompts[i])
		}
	}
	if strings.Contains(prompts[1], "smaller slice") || !strings.Contains(prompts[1], "address the feedback with a focused change") {
		t.Errorf("the note does not fit a fix round:\n%s", prompts[1])
	}
}

func TestWorkerPromptStatesRunLimits(t *testing.T) {
	r := newRig(t, "auto-merge")
	var c CheckRun
	c.Name, c.Conclusion = "mutation testing", "failure"
	ciRound := &Feedback{Why: "ci", Checks: []CheckRun{c}}
	for _, tc := range []struct {
		name      string
		run, idle int
		want      []string
		not       string
	}{
		{"deployed", 3600, 600, []string{"60 minutes in total", "under 10 minutes", "`timeout 480 "}, "seconds"},
		{"from config", 1800, 90, []string{"30 minutes in total", "under 90 seconds", "`timeout 72 "}, "10 minutes"},
		{"run shorter than idle", 300, 600, []string{"5 minutes in total", "under 5 minutes", "`timeout 240 "}, "10 minutes"},
		{"watchdog off", 3600, -1, []string{"60 minutes in total", "`timeout 2880 "}, "model request"},
	} {
		r.a.cfg.Governor.RunTimeoutSec, r.a.cfg.Governor.IdleTimeoutSec = tc.run, tc.idle
		for round, fb := range map[string]*Feedback{"fresh": nil, "ci": ciRound} {
			t.Run(tc.name+"/"+round, func(t *testing.T) {
				p, err := r.a.roles.workerPrompt(context.Background(), &Bead{ID: beadID("o/r", 1), Repo: "o/r"}, &Issue{Number: 1, Title: "t"}, &PRState{PR: PR{Number: 2}}, fb, t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				_, sec, ok := strings.Cut(p, "## Run limits\n")
				sec, _, _ = strings.Cut(sec, "\n## ")
				if !ok {
					t.Fatalf("no run limits in the prompt:\n%s", p)
				}
				for _, w := range append(tc.want, "every single command", "the one failing test or mutant", "in the summary", "CI must confirm") {
					if !strings.Contains(sec, w) {
						t.Errorf("run limits lack %q:\n%s", w, sec)
					}
				}
				if strings.Contains(sec, tc.not) {
					t.Errorf("run limits say %q:\n%s", tc.not, sec)
				}
				if fb != nil && !strings.Contains(p, "cannot finish within the run limits") {
					t.Errorf("the CI round does not refer to the run limits:\n%s", p)
				}
			})
		}
	}
}

func TestPRLabelsInOneWrite(t *testing.T) {
	r := newRig(t, "pr-hold")
	r.a.cfg.Labels.PR = []string{"hive-pause/school"}
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	pr := r.fk.onlyPR()
	if pr == nil || !hasLabel(pr.Labels, "hive-pause/school") || !hasLabel(pr.Labels, "hive/hold") {
		t.Fatalf("PR labels: %+v", pr)
	}
	want := []string{"POST /pulls", "POST /issues/101/labels"}
	if strings.Join(r.fk.writes, ",") != strings.Join(want, ",") {
		t.Fatalf("forge writes: %v", r.fk.writes)
	}
}

func TestWorkerPromptDescribesSandbox(t *testing.T) {
	r := newRig(t, "auto-merge")
	if r.a.roles.envNote() != "" {
		t.Fatal("local engine got the runner image's description")
	}
	r.a.cfg.Sandbox.Engine = "podman"
	note := r.a.roles.envNote()
	for _, want := range []string{"cargo", "libadwaita", "soffice", "no\\npodman"} {
		if !strings.Contains(note, strings.ReplaceAll(want, "\\n", "\n")) {
			t.Errorf("env note lacks %q", want)
		}
	}
	if !strings.Contains(workerRules, "let the PR's CI run it") {
		t.Error("worker rules do not ask for the part it can do")
	}
}

func TestPartialPRLeavesIssueOpenAndContinues(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r := newRig(t, "auto-merge", "WORKER_PARTIAL=1", "PROMPT_LOG="+log)
	defer func(g time.Duration) { nextPartGrace = g }(nextPartGrace)
	nextPartGrace = 0
	pr := approvedPR(t, r)
	if strings.Contains(pr.Body, "Closes #7") || !strings.Contains(pr.Body, "Refs #7") {
		t.Fatalf("a partial PR closes the issue:\n%s", pr.Body)
	}
	first := pr.Number
	for i := 0; i < 4 && r.bead(t, 7).Stage != StMerged; i++ {
		r.tick(t)
	}
	if b := r.bead(t, 7); b.Stage != StMerged {
		t.Fatalf("not merged: %+v", b)
	}
	for i := 0; i < 3 && r.bead(t, 7).PR == first; i++ {
		r.tick(t)
		r.clearBackoff(t)
	}
	b := r.bead(t, 7)
	if b.PR == first || b.PR == 0 || b.Stage == StMerged {
		t.Fatalf("no next part: %+v", b)
	}
	p, _ := os.ReadFile(log)
	if !strings.Contains(string(p), fmt.Sprintf("the last was #%d", first)) {
		t.Fatal("the next part's prompt does not name the merged PR")
	}
}

func TestNoFixRoundWhileGitHubLagsAPush(t *testing.T) {
	r := newRig(t, "auto-merge", `VERDICT_JSON={"verdict":"REQUEST_CHANGES","summary":"no"}`)
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success")
	b := r.bead(t, 7)
	if b.PR == 0 {
		t.Fatal("no PR")
	}
	old := r.fk.prs[b.PR].Head.SHA
	b.Stage, b.ReviewSHA, b.Verdict, b.VerdictBody = StPROpen, old, "REQUEST_CHANGES", "fix it"
	b.HeadSHA = "f00dfeedf00dfeedf00dfeedf00dfeedf00dfeed"
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.a.roles.notePush(b.ID, b.HeadSHA)
	r.tick(t)
	if b := r.bead(t, 7); b.Retries != 0 || b.Stage == StFixing || b.HeadSHA != "f00dfeedf00dfeedf00dfeedf00dfeedf00dfeed" {
		t.Fatalf("acted on GitHub's stale head: stage %s retries %d head %s", b.Stage, b.Retries, b.HeadSHA)
	}
}

func TestSummaryThatKeepsIssueOpenIsPartial(t *testing.T) {
	for summary, want := range map[string]bool{
		"Refs #222 (not Closes), because the verbs stay open.":               true,
		"Adds the script half of step 2. The issue stays open for the rest.": true,
		"This is partial work and does not close the issue.":                 true,
		"Slice 1 of #2537: the signer, no UI yet.":                           true,
		"Fixes the parser and adds a regression test.":                       false,
		"Refs #9 for context.":                                               false,
	} {
		if got := keepsOpen(summary, 222); got != want && !(strings.Contains(summary, "2537") && got) {
			t.Errorf("keepsOpen(%q) = %v, want %v", summary, got, want)
		}
	}
	r := newRig(t, "auto-merge")
	r.a.cfg.Agents["fake"].Cmd = []string{"sh", "-c", `cat >/dev/null; echo x >> README.md; echo '{"summary":"Closes #7 in part: the rest stays open.","title":"docs: x"}'`}
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	pr := r.fk.onlyPR()
	if pr == nil || strings.Contains(pr.Body, "Closes #7") || !strings.Contains(pr.Body, "Refs #7") {
		t.Fatalf("PR body: %+v", pr)
	}
}

func TestNoSummaryDoesNotCloseTheIssue(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.a.cfg.Agents["fake"].Cmd = []string{"sh", "-c", `cat >/dev/null; echo x >> README.md; echo '{"title":"feat: a slice"}'`}
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	pr := r.fk.onlyPR()
	if pr == nil || strings.Contains(pr.Body, "Closes #7") || !strings.Contains(pr.Body, "Refs #7") {
		t.Fatalf("PR body: %+v", pr)
	}
	if !strings.Contains(reviewerRules, "everything the issue asks") {
		t.Error("the reviewer is not told to check a Closes claim against the issue")
	}
}

func TestCommitMessageNeverClosesTheIssue(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.a.cfg.Agents["fake"].Cmd = []string{"sh", "-c", "cat >/dev/null; echo x >> README.md; echo '{\"summary\":\"Partial. The PR must say Refs #7, not `Closes #7`.\",\"partial\":true}'"}
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	msg := sh(t, r.remote, "git", "log", "-1", "--format=%B", "hive-lite/7")
	if closingRE(7).MatchString(msg) {
		t.Fatalf("commit message would close #7:\n%s", msg)
	}
}

func TestWorkerTrailerCreatesCommitWithoutFileChanges(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.a.cfg.Agents["fake"].Cmd = []string{"sh", "-c", `cat >/dev/null; echo '{"summary":"No file changes needed.","trailers":["Soak-After: 7d"]}'`}
	r.fk.issues[7] = &Issue{Number: 7, Title: "x", Labels: []Label{{"hive/actionable"}}}

	r.tick(t)

	pr := r.fk.onlyPR()
	if pr == nil {
		t.Fatalf("no PR was created: %+v", r.bead(t, 7))
	}
	msg := sh(t, r.remote, "git", "log", "-1", "--format=%B", "hive-lite/7")
	if !strings.Contains(msg, "Soak-After: 7d") {
		t.Fatalf("commit message lacks worker trailer:\n%s", msg)
	}
	if changed := sh(t, r.remote, "git", "show", "--format=", "--name-only", "hive-lite/7"); strings.TrimSpace(changed) != "" {
		t.Fatalf("trailer-only commit changed files: %s", changed)
	}
}

func TestValidateWorkerTrailers(t *testing.T) {
	for _, tc := range []struct {
		name    string
		trailer string
		valid   bool
	}{
		{"well-formed", "Soak-After: 7d", true},
		{"multiple lines", "Soak-After: 7d\nCloses: #7", false},
		{"issue closing", "Closes: #7", false},
		{"empty value", "Soak-After:   ", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateWorkerTrailers([]string{tc.trailer}, []int{7})
			if (err == nil) != tc.valid {
				t.Fatalf("validateWorkerTrailers(%q) error = %v, valid = %v", tc.trailer, err, tc.valid)
			}
		})
	}
}

func TestOpenPRAdoptsExisting(t *testing.T) {
	r := newRig(t, "auto-merge")
	ctx := context.Background()
	other := &fakePR{}
	other.Number, other.State, other.Title = 50, "open", "other base"
	other.Head.Ref, other.Base.Ref = "hive-lite/7", "dev"
	r.fk.prs[50] = other
	old := &fakePR{}
	old.Number, old.State, old.Title, old.Body = 51, "open", "old", "Closes #7"
	old.Head.Ref, old.Base.Ref = "hive-lite/7", "main"
	old.Head.Repo = &struct {
		FullName string `json:"full_name"`
	}{"o/r"}
	r.fk.prs[51] = old
	p, err := r.a.forge.OpenPR(ctx, "", "o/r", "hive-lite/7", "main", "new", "Refs #7")
	if err != nil || p.Number != 51 {
		t.Fatalf("want adopted #51, got %v %v", p.Number, err)
	}
	if old.Title != "new" || old.Body != "Refs #7" || other.Title != "other base" {
		t.Fatalf("title/body not rewritten: %q %q", old.Title, old.Body)
	}
	if _, err := r.a.forge.OpenPR(ctx, "", "o/r", "hive-lite/7", "release", "x", "y"); err != nil {
		t.Fatalf("a new base is a new PR: %v", err)
	}
}

func TestOpenPRAdoptsOtherBase(t *testing.T) {
	for _, tc := range []struct {
		name          string
		list, patch   bool
		fork          bool
		wantAdopt     bool
		wantErrSubstr string
	}{
		{name: "adopt", wantAdopt: true},
		{name: "list fails", list: true, wantErrSubstr: "listing open PRs failed"},
		{name: "patch fails", patch: true, wantErrSubstr: "updating it failed"},
		{name: "fork PR", fork: true, wantErrSubstr: "no open PR from"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			old := &fakePR{}
			old.Number, old.State, old.Title = 51, "open", "old"
			old.Head.Ref, old.Base.Ref = "hive-lite/7", "dev"
			name := "o/r"
			if tc.fork {
				name = "someone/r"
			}
			old.Head.Repo = &struct {
				FullName string `json:"full_name"`
			}{name}
			r.fk.prs[51] = old
			r.fk.force422 = true
			r.fk.listPRsErr, r.fk.patchPRErr = tc.list, tc.patch
			p, err := r.a.forge.OpenPR(context.Background(), "", "o/r", "hive-lite/7", "main", "new", "Refs #7")
			if tc.wantAdopt {
				if err != nil || p.Number != 51 || old.Base.Ref != "main" || old.Title != "new" {
					t.Fatalf("not adopted: %v %v base=%s title=%s", p.Number, err, old.Base.Ref, old.Title)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErrSubstr) || !strings.Contains(err.Error(), "already exists") {
				t.Fatalf("err should name the cause %q: %v", tc.wantErrSubstr, err)
			}
			var he *HTTPError
			if !errors.As(err, &he) || he.Status != 422 {
				t.Fatalf("422 not reachable with errors.As: %v", err)
			}
		})
	}
}

func TestFixRoundWithoutDiffRewritesClosesToRefs(t *testing.T) {
	r := newRig(t, "auto-merge", `VERDICT_JSON={"verdict":"REQUEST_CHANGES","summary":"partial: use Refs #7"}`)
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success")
	pr := r.fk.onlyPR()
	if !strings.Contains(pr.Body, "Closes #7") {
		t.Fatalf("setup: %s", pr.Body)
	}
	r.a.cfg.Agents["fake"].Cmd = []string{"sh", "-c", `cat >/dev/null; echo '{"summary":"Refs #7 (does not close it).","partial":true}'`}
	b := r.bead(t, 7)
	b.Stage, b.ReviewSHA, b.Verdict, b.VerdictBody = StPROpen, pr.Head.SHA, "REQUEST_CHANGES", "say Refs #7"
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.tick(t)
	if strings.Contains(r.fk.onlyPR().Body, "Closes #7") || !strings.Contains(r.fk.onlyPR().Body, "Refs #7") {
		t.Fatalf("still closes: %s (bead %+v)", r.fk.onlyPR().Body, r.bead(t, 7))
	}
	r.a.cfg.Agents["fake"].Cmd = []string{"sh", "-c", `p=$(cat); case "$p" in *"independent reviewer"*) echo '{"verdict":"APPROVE","summary":"ok"}';; *) echo '{"summary":"x"}';; esac`}
	r.clearBackoff(t)
	r.tick(t)
	if b := r.bead(t, 7); b.Verdict != "APPROVE" || strings.Contains(b.LastError, "no change") {
		t.Fatalf("not re-reviewed: %+v", b)
	}
}

func TestFixRoundWithDiffRewritesClosesToRefs(t *testing.T) {
	r := newRig(t, "auto-merge", `VERDICT_JSON={"verdict":"REQUEST_CHANGES","summary":"partial: use Refs #7"}`)
	r.fk.issues[7] = &Issue{Number: 7, Title: "Add a line", Body: "please", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "success")
	pr := r.fk.onlyPR()
	r.a.cfg.Agents["fake"].Cmd = []string{"sh", "-c", `cat >/dev/null; echo "more $(date +%N)" >> README.md; echo '{"summary":"Refs #7 (does not close it).","partial":true}'`}
	b := r.bead(t, 7)
	b.Stage, b.ReviewSHA, b.Verdict, b.VerdictBody = StPROpen, pr.Head.SHA, "REQUEST_CHANGES", "say Refs #7"
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.tick(t)
	if strings.Contains(r.fk.onlyPR().Body, "Closes #7") || !strings.Contains(r.fk.onlyPR().Body, "Refs #7") {
		t.Fatalf("still closes: %s (bead %+v)", r.fk.onlyPR().Body, r.bead(t, 7))
	}
}

func TestWorkerTemplateListsEverySchemaField(t *testing.T) {
	_, tail, ok := strings.Cut(workerRules, "Your final message must be only this JSON object:")
	if !ok {
		t.Fatal("worker rules lack the final-message template")
	}
	var tmpl map[string]any
	if err := json.NewDecoder(strings.NewReader(tail)).Decode(&tmpl); err != nil {
		t.Fatalf("the template is not JSON: %v", err)
	}
	var schema struct {
		Properties map[string]any `json:"properties"`
	}
	if err := json.Unmarshal(workerSchema, &schema); err != nil {
		t.Fatal(err)
	}
	if _, ok := schema.Properties["already_done"]; !ok {
		t.Fatal("the worker schema lacks already_done")
	}
	for f := range schema.Properties {
		if _, ok := tmpl[f]; !ok {
			t.Errorf("the final-message template lacks %q", f)
		}
	}
	if tmpl["already_done"] == true {
		t.Error("the template must not claim already_done by default")
	}
}

func TestWorkerPromptCIFixPaCCheck(t *testing.T) {
	r := newRig(t, "advisory")
	var c CheckRun
	c.Name = "Pipelines as Code CI / x"
	c.Conclusion = "failure"
	c.App = &struct {
		ID   int64  `json:"id"`
		Slug string `json:"slug"`
	}{ID: 6177391, Slug: "konflux-utah"}
	c.Output.Summary = "failed"
	c.Output.Text = strings.Repeat("x", 50000) + "<pre>PACMARKER-7f3 ``` boom</pre>"
	ro := &Roles{cfg: r.a.cfg, forge: r.a.forge, store: r.a.store}
	p, err := ro.workerPrompt(context.Background(), &Bead{Repo: "o/r"}, &Issue{Number: 1, Title: "t"}, &PRState{PR: PR{Number: 2}}, &Feedback{Why: "ci", Checks: []CheckRun{c}}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	i := strings.Index(p, "Failing CI")
	if i < 0 {
		t.Fatal("no CI section")
	}
	sec := p[i:]
	m := strings.Index(sec, "PACMARKER-7f3")
	u := strings.Index(sec, "<untrusted>")
	if m < 0 || u < 0 || u > m || m > strings.LastIndex(sec, "</untrusted>") {
		t.Fatalf("marker not inside <untrusted>: %q", sec[:min(len(sec), 600)])
	}
	if strings.Contains(sec, "``` boom") || len(p) > 40000 {
		t.Fatalf("not fenced or not bounded (%d bytes)", len(p))
	}
	if !strings.Contains(sec, ".tekton") {
		t.Fatal("no pointer to .tekton/")
	}
	if strings.Contains(sec, "find the failing step in .github/workflows") {
		t.Fatal("still points at .github/workflows")
	}
}

func TestWorkerRulesSplitIndependentChanges(t *testing.T) {
	for _, want := range []string{
		"independent changes go in separate, sequential PRs",
		`do one and set "partial": true`,
		"over 200 changed lines (additions+deletions)",
		"split it, or say in the summary why it cannot be split",
		"Upstream syncs and generated files are exempt",
		"Neither rule applies to a fix round of an open PR, or to a PR that takes on several issues together",
	} {
		if !strings.Contains(workerRules, want) {
			t.Errorf("worker rules lack %q", want)
		}
	}
}
