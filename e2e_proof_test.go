package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	proofCheck = "proof-gate"
	greenURL   = "https://github.com/o/r/actions/runs/42"
	staleLine  = "Proof: https://github.com/o/r/actions/runs/7"
)

// proofRig is an open PR of issue 8 whose required checks passed, except the
// proof gate, which ended with conclusion.
func proofRig(t *testing.T, conclusion string) (*rig, *fakePR) {
	t.Helper()
	r := newRig(t, "auto-merge")
	r.a.cfg.E2EProof = map[string]*E2EProof{"O/r": {Check: proofCheck, Workflow: "vm.yml", Prefix: "Proof:"}}
	r.fk.required = []string{"test", proofCheck}
	r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "")
	pr := r.fk.onlyPR()
	setGate(r, pr, conclusion)
	return r, pr
}

func setGate(r *rig, pr *fakePR, conclusion string) {
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	r.fk.checkRuns = map[string][]CheckRun{pr.Head.SHA: {
		{ID: 1, Name: "test", Status: "completed", Conclusion: "success"},
		{ID: 2, Name: proofCheck, Status: "completed", Conclusion: conclusion},
	}}
}

func e2eRun(sha, status, conclusion string) WorkflowRun {
	return WorkflowRun{ID: 42, Status: status, Conclusion: conclusion, HTMLURL: greenURL, HeadSHA: sha, Event: "pull_request"}
}

func (r *rig) wrote(prefix string) int {
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	n := 0
	for _, w := range r.fk.writes {
		if strings.HasPrefix(w, prefix) {
			n++
		}
	}
	return n
}

// escape-hatch#557: the E2E run at the head was green, and the PR waited until
// a person wrote its URL into the description. Now the line is written once,
// no fix round is spent, and the PR merges when the gate passes.
func TestE2EProofLineAddedOnceForGreenRunAtHead(t *testing.T) {
	r, pr := proofRig(t, "failure")
	r.fk.runs = []WorkflowRun{e2eRun(pr.Head.SHA, "completed", "success")}
	before := pr.Body
	r.tick(t)
	r.tick(t)
	if want := before + "\n\nProof: " + greenURL; pr.Body != want {
		t.Fatalf("body = %q, want %q", pr.Body, want)
	}
	if n := r.wrote("PATCH /pulls/"); n != 1 {
		t.Fatalf("the description was edited %d times, want once", n)
	}
	if n := roleRuns(t, r, "worker"); n != 1 {
		t.Fatalf("%d worker runs, want only the first: the line needs no fix round", n)
	}
	setGate(r, pr, "success") // the edit re-ran the gate
	r.clearBackoff(t)
	r.tick(t) // review
	r.tick(t) // merge
	if !pr.Merged {
		t.Fatalf("not merged: %+v", r.bead(t, 8))
	}
	if n := r.wrote("PATCH /pulls/"); n != 1 {
		t.Fatalf("the description was edited %d times, want once", n)
	}
}

// Only a successful run at the current head is a proof.
func TestE2EProofLineNeedsAGreenRunAtHead(t *testing.T) {
	for name, run := range map[string]func(sha string) WorkflowRun{
		"green at an older head": func(string) WorkflowRun { return e2eRun("0ld5ea", "completed", "success") },
		"failed at the head":     func(sha string) WorkflowRun { return e2eRun(sha, "completed", "failure") },
		"cancelled at the head":  func(sha string) WorkflowRun { return e2eRun(sha, "completed", "cancelled") },
		"still running":          func(sha string) WorkflowRun { return e2eRun(sha, "in_progress", "") },
	} {
		t.Run(name, func(t *testing.T) {
			r, pr := proofRig(t, "failure")
			r.fk.runs = []WorkflowRun{run(pr.Head.SHA)}
			pr.Body += "\n\n" + staleLine
			before := pr.Body
			r.tick(t)
			if pr.Body != before || r.wrote("PATCH /pulls/") != 0 {
				t.Fatalf("the description was edited: %q", pr.Body)
			}
		})
	}
}

// A line from an older head is replaced by the run at the new one, whoever
// wrote it, and a second one goes.
func TestE2EProofLineReplacesAStaleOne(t *testing.T) {
	r, pr := proofRig(t, "failure")
	r.fk.runs = []WorkflowRun{e2eRun(pr.Head.SHA, "completed", "success")}
	pr.Body = "Intro.\r\n" + staleLine + "\r\nCloses #8\n" + staleLine
	r.tick(t)
	if want := "Intro.\r\nProof: " + greenURL + "\r\nCloses #8\n"; pr.Body != want {
		t.Fatalf("body = %q, want %q", pr.Body, want)
	}
}

// The line is for a PR that only the proof gate holds.
func TestE2EProofLineOnlyWhenTheGateAloneHolds(t *testing.T) {
	r, pr := proofRig(t, "failure")
	r.fk.runs = []WorkflowRun{e2eRun(pr.Head.SHA, "completed", "success")}
	r.fk.checkRuns[pr.Head.SHA][0].Conclusion = "failure"
	before := pr.Body
	r.tick(t)
	if pr.Body != before {
		t.Fatalf("another required check fails, and the line was written: %q", pr.Body)
	}
}

// The gate fails from the first minute and the E2E run takes an hour: a fix
// round meanwhile would move the head and start it all again.
func TestE2EProofWaitsForTheRunInProgress(t *testing.T) {
	r, pr := proofRig(t, "failure")
	r.fk.runs = []WorkflowRun{e2eRun(pr.Head.SHA, "in_progress", "")}
	r.tick(t)
	if n := roleRuns(t, r, "worker"); n != 1 {
		t.Fatalf("%d worker runs, want no fix round while the E2E run is going", n)
	}
	r.fk.runs[0] = e2eRun(pr.Head.SHA, "completed", "failure")
	r.tick(t)
	if n := roleRuns(t, r, "worker"); n != 2 {
		t.Fatalf("%d worker runs, want a fix round once the E2E run failed", n)
	}
}

// With no run at the head, the workflow is dispatched there, once, and only
// where the configuration allows it.
func TestE2EProofDispatchesOncePerHead(t *testing.T) {
	for _, allowed := range []bool{true, false} {
		r, pr := proofRig(t, "failure")
		r.a.cfg.E2EProof["O/r"].Dispatch = allowed
		r.fk.runs = []WorkflowRun{e2eRun("0ld5ea", "completed", "success")}
		r.tick(t)
		n := r.wrote("POST /actions/workflows/vm.yml/dispatches")
		if !allowed {
			if n != 0 {
				t.Fatal("dispatched without leave")
			}
			continue
		}
		if n != 1 || roleRuns(t, r, "worker") != 1 {
			t.Fatalf("%d dispatches and %d worker runs, want 1 and 1", n, roleRuns(t, r, "worker"))
		}
		r.fk.runs[0].HeadSHA, r.fk.runs[0].Status, r.fk.runs[0].Conclusion = pr.Head.SHA, "completed", "cancelled"
		r.clearBackoff(t)
		r.tick(t)
		if n := r.wrote("POST /actions/workflows/vm.yml/dispatches"); n != 1 {
			t.Fatalf("%d dispatches at one head, want 1", n)
		}
	}
}

// An item that already waits for a person gets its line too, and keeps its
// place until the gate passes.
func TestE2EProofLineOnAParkedPR(t *testing.T) {
	r, pr := proofRig(t, "failure")
	b := r.bead(t, 8)
	b.Stage, b.Escalated, b.PR, b.LastError = StNeedsHuman, true, pr.Number, "3 fix rounds did not converge (last feedback: ci)"
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.fk.issues[8].Labels = append(r.fk.issues[8].Labels, Label{r.a.cfg.Labels.NeedsHuman})
	r.fk.runs = []WorkflowRun{e2eRun(pr.Head.SHA, "completed", "success")}
	r.tick(t)
	if !strings.HasSuffix(pr.Body, "\n\nProof: "+greenURL) {
		t.Fatalf("no line: %q", pr.Body)
	}
	if b := r.bead(t, 8); b.Stage != StNeedsHuman || !b.Escalated {
		t.Fatalf("left its place: %+v", b)
	}
}

// A gate the branch rules do not name stops the PR at the merge gate, which
// marks the head for a fix round. Neither the wait nor the line leaves that
// mark, or the round would still run once the gate is green.
func TestE2EProofLineClearsTheRefusedCheckMark(t *testing.T) {
	r, pr := proofRig(t, "failure")
	r.fk.required = []string{"test"}
	r.fk.runs = []WorkflowRun{e2eRun(pr.Head.SHA, "in_progress", "")}
	r.tick(t) // review
	r.tick(t) // merge-ready: the merge gate marks the head
	if b := r.bead(t, 8); len(refusedChecks(b, pr.Head.SHA)) == 0 {
		t.Fatalf("not marked: %+v", b)
	}
	r.tick(t)
	if b := r.bead(t, 8); len(refusedChecks(b, pr.Head.SHA)) > 0 || roleRuns(t, r, "worker") != 1 {
		t.Fatalf("no wait for the run in progress: %+v", b)
	}
	r.tick(t) // marked again
	r.fk.runs[0] = e2eRun(pr.Head.SHA, "completed", "success")
	r.tick(t)
	if b := r.bead(t, 8); !strings.Contains(pr.Body, greenURL) || len(refusedChecks(b, pr.Head.SHA)) > 0 {
		t.Fatalf("body %q, bead %+v", pr.Body, b)
	}
	setGate(r, pr, "success")
	r.clearBackoff(t)
	r.tick(t)
	if !pr.Merged || roleRuns(t, r, "worker") != 1 {
		t.Fatalf("not merged without a fix round: %+v", r.bead(t, 8))
	}
}

func TestE2EProofConfig(t *testing.T) {
	d := t.TempDir()
	if err := cmdInit(d); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(d, "hive.toml")
	base, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	load := func(section string) (*Config, error) {
		if err := os.WriteFile(path, []byte(string(base)+"\n"+section), 0o600); err != nil {
			t.Fatal(err)
		}
		return loadConfig(path)
	}
	c, err := load("[e2e_proof.\"o/r\"]\ncheck = \"gate\"\nworkflow = \"vm.yml\"\nprefix = \"Proof:\"\ndispatch = true\n")
	if err != nil {
		t.Fatal(err)
	}
	if p := c.e2eProof("O/R"); p == nil || *p != (E2EProof{"gate", "vm.yml", "Proof:", true}) || c.e2eProof("o/other") != nil {
		t.Fatalf("e2e_proof = %+v", p)
	}
	for _, bad := range []string{
		"[e2e_proof.\"r\"]\ncheck = \"gate\"\nworkflow = \"vm.yml\"\nprefix = \"Proof:\"\n",
		"[e2e_proof.\"o/r\"]\nworkflow = \"vm.yml\"\nprefix = \"Proof:\"\n",
		"[e2e_proof.\"o/r\"]\ncheck = \"gate\"\nworkflow = \"../vm.yml\"\nprefix = \"Proof:\"\n",
		"[e2e_proof.\"o/r\"]\ncheck = \"gate\"\nworkflow = \"vm.yml\"\n",
	} {
		if _, err := load(bad); err == nil {
			t.Errorf("accepted:\n%s", bad)
		}
	}
}
