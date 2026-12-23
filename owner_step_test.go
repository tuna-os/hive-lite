package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// signBase signs with a repository secret. signEnv, like tromso#734, reads the
// same secret from an environment that has none until the owner moves it there.
const signBase = `name: Sign
on:
  push:
    branches: [main]
permissions:
  contents: read
jobs:
  sign:
    runs-on: ubuntu-latest
    steps:
      - run: ./sign.sh
        env:
          TUNAOS_SB_CERT: ${{ secrets.TUNAOS_SB_CERT }}
`

var signEnv = strings.Replace(signBase, "    runs-on: ubuntu-latest\n", "    runs-on: ubuntu-latest\n    environment: secure-boot-signing\n", 1)

const (
	moveSecret   = "Move TUNAOS_SB_CERT into the secure-boot-signing environment."
	breaksMain   = `"owner_step":{"step":"` + moveSecret + `","main_works_without":false}`
	mainWorks    = `"owner_step":{"step":"` + moveSecret + `","main_works_without":true}`
	mergeRuling  = `{"decision":"MERGE","rationale":"The owner says the step is done.","evidence":[{"kind":"file","ref":"README.md","claim":"the file"}]}`
	escalateMore = `{"decision":"ESCALATE","who":"owner","rationale":"He asked which key."}`
	directRuling = `{"decision":"DIRECT","direction":"Keep the old name.","rationale":"He wants the old name.","evidence":[{"kind":"file","ref":"README.md","claim":"the file"}]}`
)

// signRig: issue 7 asks for the signing change. The worker's and the
// reviewer's answers each carry the extra JSON fields given.
func signRig(t *testing.T, worker, reviewer string) *rig {
	t.Helper()
	r := withDecider(newRig(t, "auto-merge", "DECISION_JSON="+mergeRuling))
	r.a.cfg.Governor.AllowWorkflows, r.a.cfg.DenyPaths = true, []string{}
	r.a.cfg.Governor.Maintainer = "boss"
	dir := filepath.Join(t.TempDir(), "wf")
	sh(t, filepath.Dir(dir), "git", "clone", "-q", r.remote, dir)
	os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755)
	os.WriteFile(filepath.Join(dir, ".github", "workflows", "sign.yml"), []byte(signBase), 0o644)
	sh(t, dir, "git", "add", ".")
	sh(t, dir, "git", "-c", "user.name=h", "-c", "user.email=h@h", "commit", "-qm", "sign")
	sh(t, dir, "git", "push", "-q", "origin", "main")
	r.a.cfg.Agents["fake"].Cmd = []string{"sh", "-c", `p=$(cat)
case "$p" in
*"You are the security reviewer"*) echo '{"verdict":"APPROVE","summary":"signing is safe"}' ;;
*"You are the independent reviewer"*) echo "{\"verdict\":\"APPROVE\",\"summary\":\"looks right\"$REVIEWER_MORE}" ;;
*) printf '%s' "$SIGN" > .github/workflows/sign.yml; echo "{\"summary\":\"Signing reads the key from the environment.\",\"title\":\"ci: sign from the environment\"$WORKER_MORE}" ;;
esac`}
	env := r.a.cfg.Agents["fake"].Env // the decider's too
	env["SIGN"] = signEnv
	for k, v := range map[string]string{"WORKER_MORE": worker, "REVIEWER_MORE": reviewer} {
		if v != "" {
			env[k] = "," + v
		}
	}
	r.fk.issues[7] = &Issue{Number: 7, Title: "Sign from the environment", Body: "x", Labels: []Label{{"hive/actionable"}}}
	return r
}

// settle ticks until nothing more should happen, with CI green on every head.
func (r *rig) settle(t *testing.T) {
	t.Helper()
	for i := 0; i < 6; i++ {
		r.fk.syncHeads(t, r.remote, "success")
		r.clearBackoff(t)
		r.tick(t)
	}
}

// says posts a comment by login on issue 7 after the escalation.
func (r *rig) says(t *testing.T, login, assoc, body string) {
	t.Helper()
	r.fk.mu.Lock()
	r.fk.commentID++
	r.fk.comments[7] = append(r.fk.comments[7], Comment{ID: 9000 + r.fk.commentID, Body: body, User: User{login}, AuthorAssociation: assoc, CreatedAt: time.Now().Add(time.Second)})
	r.fk.issues[7].UpdatedAt = time.Now().Add(time.Duration(4+r.fk.commentID) * time.Minute).UTC().Format(time.RFC3339)
	r.fk.mu.Unlock()
}

// ownerIssues are the open issues other than #7 that name the owner's step.
func (r *rig) ownerIssues() []*Issue {
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	var out []*Issue
	for n, is := range r.fk.issues {
		if n != 7 && strings.Contains(is.Body, moveSecret) {
			out = append(out, is)
		}
	}
	return out
}

// tromso#734: a workflow starts to read a secret from an environment that has
// none, and the PR says the owner must move the secret first. It was merged
// anyway, and signing broke for 40 hours before the owner was asked.
func TestOwnerStepThatMainNeedsHoldsTheMerge(t *testing.T) {
	for name, by := range map[string][2]string{
		"named by the worker":             {breaksMain, ""},
		"named by the reviewer":           {"", breaksMain},
		"the stricter of the two counts":  {mainWorks, breaksMain},
		"left out whether main works":     {`"owner_step":{"step":"` + moveSecret + `"}`, ""},
		"the reviewer cannot outvote him": {breaksMain, mainWorks},
	} {
		t.Run(name, func(t *testing.T) {
			r := signRig(t, by[0], by[1])
			r.settle(t)
			pr := r.fk.onlyPR()
			if pr.Merged || r.fk.merges != 0 {
				t.Fatal("merged before the owner did his step")
			}
			b := r.bead(t, 7)
			if b.Verdict != "APPROVE" || b.ReviewSHA != pr.Head.SHA || !b.Escalated || !hasLabel(r.fk.issues[7].Labels, "needs-human") {
				t.Fatalf("the PR is not finished, reviewed and in the owner's queue: %+v", b)
			}
			c := comments(r, 7)
			if strings.Count(c, "@boss") != 1 || !strings.Contains(c, moveSecret) {
				t.Fatalf("the owner was not asked once for the step:\n%s", c)
			}
			// agents and strangers do not answer for him
			r.says(t, "hive[bot]", "CONTRIBUTOR", "Done.")
			r.says(t, "drive-by", "NONE", "Done.")
			r.settle(t)
			if pr.Merged || strings.Count(comments(r, 7), "@boss") != 1 {
				t.Fatalf("someone else's comment counted, or he was asked again:\n%s", comments(r, 7))
			}
			r.says(t, "boss", "OWNER", "Done, the secret is in the environment.")
			r.settle(t)
			if !pr.Merged {
				t.Fatalf("not merged after the owner's answer: %+v\n%s", r.bead(t, 7), comments(r, 7))
			}
			if got := r.ownerIssues(); len(got) != 0 {
				t.Fatalf("filed a step that is done: %+v", got[0])
			}
		})
	}
}

// The done_probe of an earlier escalation says nothing about the owner's step:
// it neither shows in the request nor takes the item off his queue.
func TestOwnerStepDropsAnOldProbe(t *testing.T) {
	r := signRig(t, breaksMain, "")
	r.tick(t) // the PR is open
	b := r.bead(t, 7)
	b.DoneProbe = `{"kind":"pr_merged","repo":"o/r","number":41}`
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.settle(t)
	if b = r.bead(t, 7); !b.Escalated || !strings.HasPrefix(b.LastError, ownerStepWhy) {
		t.Fatalf("the PR does not wait for the owner: %+v", b)
	}
	if c := comments(r, 7); b.DoneProbe != "" || strings.Contains(c, "checks about hourly") {
		t.Fatalf("the old probe is still on the item: %q\n%s", b.DoneProbe, c)
	}
}

// A step the default branch does not need holds nothing up, and outlives the
// issue that the merge closes.
func TestOwnerStepThatMainDoesNotNeedIsFiled(t *testing.T) {
	r := signRig(t, mainWorks, mainWorks)
	r.settle(t)
	pr := r.fk.onlyPR()
	if !pr.Merged || strings.Contains(comments(r, 7), "@boss") {
		t.Fatalf("a step the default branch does not need held the PR: %+v\n%s", r.bead(t, 7), comments(r, 7))
	}
	got := r.ownerIssues()
	if len(got) != 1 {
		t.Fatalf("want the owner's step filed as one issue, got %d", len(got))
	}
	if is := got[0]; !hasLabel(is.Labels, "needs-human") || hasLabel(is.Labels, "hive/actionable") || !strings.Contains(is.Body, "o/r#7") || !followUpFpRE.MatchString(is.Body) {
		t.Fatalf("not the owner's, or not linked to its source: %+v", is)
	}
}

// Only an answer the decider reads as a go releases the PR.
func TestOwnerStepNeedsAGo(t *testing.T) {
	t.Run("an answer that is a question", func(t *testing.T) {
		r := signRig(t, breaksMain, "")
		r.settle(t)
		r.a.cfg.Agents["fake"].Env["DECISION_JSON"] = escalateMore
		r.says(t, "boss", "OWNER", "Which key do you mean?")
		r.settle(t)
		if b := r.bead(t, 7); r.fk.onlyPR().Merged || !b.Escalated {
			t.Fatalf("a question released the PR: %+v", b)
		}
	})
	t.Run("the label taken off", func(t *testing.T) {
		r := signRig(t, breaksMain, "")
		r.settle(t)
		r.fk.mu.Lock()
		r.fk.issues[7].Labels = []Label{{"hive/actionable"}}
		r.fk.mu.Unlock()
		r.settle(t)
		if b := r.bead(t, 7); r.fk.onlyPR().Merged || !b.Escalated || !hasLabel(r.fk.issues[7].Labels, "needs-human") {
			t.Fatalf("a label taken off released the PR: %+v", b)
		}
		if c := comments(r, 7); strings.Count(c, "@boss") != 1 {
			t.Fatalf("he was pinged again:\n%s", c)
		}
	})
	t.Run("a MERGE ruling he was not asked about", func(t *testing.T) {
		r := signRig(t, breaksMain, "")
		r.tick(t)
		r.fk.syncHeads(t, r.remote, "success")
		r.tick(t) // both reviews
		pr, b := r.fk.onlyPR(), r.bead(t, 7)
		if err := r.a.gov.applyDecision(context.Background(), b, r.fk.issues[7], &pr.PRState, &Decision{Decision: "MERGE", Rationale: "ship it"}); err != nil {
			t.Fatal(err)
		}
		if pr.Merged || !b.Escalated || !strings.Contains(comments(r, 7), moveSecret) {
			t.Fatalf("a decider's MERGE went past the owner's step: %+v", b)
		}
	})
	t.Run("an answer that asks for a change", func(t *testing.T) {
		r := signRig(t, breaksMain, "")
		r.settle(t)
		r.a.cfg.Agents["fake"].Env["DECISION_JSON"] = directRuling
		r.a.cfg.Agents["fake"].Env["SIGN"] = signEnv + "# old name\n"
		r.says(t, "boss", "OWNER", "Keep the old name.")
		r.settle(t)
		if b := r.bead(t, 7); r.fk.onlyPR().Merged || !b.Escalated || b.HeadSHA != r.fk.onlyPR().Head.SHA || b.Retries == 0 {
			t.Fatalf("the reworked PR did not ask again: %+v", b)
		}
	})
	t.Run("without a decider his comment is the go", func(t *testing.T) {
		r := signRig(t, breaksMain, "")
		r.settle(t)
		r.a.cfg.Roles.Decider = nil
		r.settle(t)
		if r.fk.onlyPR().Merged {
			t.Fatal("merged before his answer")
		}
		r.a.cfg.Roles.Decider = []string{} // still off
		r.says(t, "boss", "OWNER", "Done.")
		r.settle(t)
		if !r.fk.onlyPR().Merged {
			t.Fatalf("stuck after his answer: %+v", r.bead(t, 7))
		}
	})
}

// The step is filed whoever merges the PR, once, and a failure is tried again.
func TestOwnerStepFiledOnceWhoeverMerges(t *testing.T) {
	r := signRig(t, breaksMain, "")
	r.settle(t)
	r.fk.mu.Lock()
	pr := r.fk.onlyPR()
	pr.Merged, pr.State = true, "closed" // a person merges it by hand
	r.fk.issuesOff = true
	r.fk.mu.Unlock()
	r.settle(t)
	if got := r.ownerIssues(); len(got) != 0 || r.bead(t, 7).OwnerSteps == "" {
		t.Fatalf("the step was dropped when GitHub refused the issue: %v", got)
	}
	r.fk.mu.Lock()
	r.fk.issuesOff = false
	r.fk.mu.Unlock()
	steps := r.bead(t, 7).OwnerSteps
	r.settle(t)
	if got := r.ownerIssues(); len(got) != 1 || !strings.Contains(got[0].Body, "may not work until") {
		t.Fatalf("want one issue that says main needs it, got %v", got)
	}
	// a crash after GitHub took the issue and before the store knew it
	if _, err := r.a.store.db.Exec(`DELETE FROM follow_ups`); err != nil {
		t.Fatal(err)
	}
	b := r.bead(t, 7)
	b.PR, b.Stage, b.OwnerSteps = pr.Number, StMerged, steps
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.a.gov.fileOwnerSteps(context.Background())
	if got := r.ownerIssues(); len(got) != 1 || r.bead(t, 7).OwnerSteps != "" {
		t.Fatalf("filed twice: %v", got)
	}
}

func TestDeclareStep(t *testing.T) {
	holds, free := &ownerStep{Step: "a"}, &ownerStep{Step: "a", MainWorks: true}
	held := func(b *Bead) string { return b.openSteps(declaredStep.holds) }
	b := &Bead{}
	b.declareStep(byReviewer, "h1", holds)
	b.declareStep(byReviewer, "h1", free) // the quorum's second reviewer
	b.declareStep(byReviewer, "h1", &ownerStep{})
	b.declareStep(byReviewer, "h1", &ownerStep{Step: "b"})
	b.declareStep(byReviewer, "h2", nil)
	b.declareStep(byWorker, "h2", &ownerStep{}) // not the worker's to withdraw
	if got := held(b); got != "a\n\nb" {
		t.Fatalf("a hold got lost: %q", got)
	}
	b.declareStep(byReviewer, "h2", free)
	if got := held(b); got != "" || b.OwnerSteps == "" {
		t.Fatalf("a later head's report does not replace the earlier: %s", b.OwnerSteps)
	}
	b.declareStep(byReviewer, "h3", &ownerStep{})
	if b.OwnerSteps != "" {
		t.Fatalf("not withdrawn: %s", b.OwnerSteps)
	}
	b.declareStep(byWorker, "h4", holds)
	b.moveSteps("", stepSettled)
	b.declareStep(byReviewer, "h5", holds)
	if got := held(b); got != "" {
		t.Fatalf("the owner is asked again for a step he settled: %q", got)
	}
	b.declareStep(byReviewer, "h5", &ownerStep{Step: "c"})
	if got := held(b); got != "c" {
		t.Fatalf("a new step does not hold: %q", got)
	}
}
