package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	proofCheck = "proof-gate"
	greenURL   = "https://github.com/o/r/actions/runs/42"
	staleLine  = "Proof: https://github.com/o/r/actions/runs/7"
	dispatched = "POST /actions/workflows/vm.yml/dispatches"

	cleanVM   = "on:\n  pull_request:\n  workflow_dispatch:\njobs:\n  vm:\n    steps:\n      - run: just e2e\n"
	publishVM = "on:\n  workflow_dispatch:\n    inputs:\n      publish:\n        type: boolean\n        default: true\njobs:\n  vm:\n    steps:\n      - run: podman push x\n"
)

func proofRig(t *testing.T, conclusion string) (*rig, *fakePR) {
	t.Helper()
	return proofRigWith(t, conclusion, map[string]string{"vm.yml": cleanVM})
}

func proofRigWith(t *testing.T, conclusion string, workflows map[string]string) (*rig, *fakePR) {
	t.Helper()
	r := newRig(t, "auto-merge")
	setWorkflows(t, r, "main", workflows)
	r.a.cfg.E2EProof = map[string]*E2EProof{"O/r": {Check: proofCheck, Workflow: "vm.yml", Prefix: "Proof:"}}
	r.fk.required = []string{"test", proofCheck}
	r.fk.issues[8] = &Issue{Number: 8, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.syncHeads(t, r.remote, "")
	pr := r.fk.onlyPR()
	setGate(r, pr, conclusion)
	return r, pr
}

func setWorkflows(t *testing.T, r *rig, branch string, files map[string]string) {
	t.Helper()
	if len(files) == 0 {
		return
	}
	dir := filepath.Join(t.TempDir(), "wf")
	sh(t, filepath.Dir(dir), "git", "clone", "-q", "-b", branch, r.remote, dir)
	wf := filepath.Join(dir, ".github", "workflows")
	if err := os.MkdirAll(wf, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, src := range files {
		if err := os.WriteFile(filepath.Join(wf, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sh(t, dir, "git", "add", ".")
	sh(t, dir, "git", "-c", "user.name=h", "-c", "user.email=h@h", "commit", "-qm", "workflows")
	sh(t, dir, "git", "push", "-q", "origin", branch)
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

func wantProofPark(t *testing.T, r *rig) {
	t.Helper()
	b := r.bead(t, 8)
	if b.Stage != StNeedsHuman {
		t.Fatalf("not parked: %+v", b)
	}
	for _, want := range []string{proofCheck, "vm.yml", "Proof:"} {
		if !strings.Contains(b.LastError, want) {
			t.Fatalf("the reason does not name %q: %q", want, b.LastError)
		}
	}
}

func TestE2EProofGateAloneStartsNoFixRound(t *testing.T) {
	for name, set := range map[string]func(t *testing.T, r *rig, pr *fakePR){
		"the run at the head failed": func(_ *testing.T, r *rig, pr *fakePR) {
			r.fk.runs = []WorkflowRun{e2eRun(pr.Head.SHA, "completed", "failure")}
		},
		"dispatch is off": func(*testing.T, *rig, *fakePR) {},
		"the head is in a fork": func(t *testing.T, r *rig, pr *fakePR) {
			r.a.cfg.E2EProof["O/r"].Dispatch = true
			pr.Head.Repo.FullName = "contributor/r"
			sh(t, r.remote, "git", "update-ref", fmt.Sprintf("refs/pull/%d/head", pr.Number), pr.Head.SHA)
		},
		"red despite the line for a green run": func(_ *testing.T, r *rig, pr *fakePR) {
			r.fk.runs = []WorkflowRun{e2eRun(pr.Head.SHA, "completed", "success")}
			pr.Body += "\n\nProof: " + greenURL
		},
		"another check is red on the base too": func(_ *testing.T, r *rig, pr *fakePR) {
			r.fk.required = []string{"test", proofCheck, "casks"}
			casks := CheckRun{ID: 3, Name: "casks", Status: "completed", Conclusion: "failure"}
			r.fk.checkRuns[pr.Head.SHA] = append(r.fk.checkRuns[pr.Head.SHA], casks)
			r.fk.checkRuns["main"] = []CheckRun{casks}
		},
	} {
		for _, decider := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, decider: %v", name, decider), func(t *testing.T) {
				t.Setenv("DECISION_JSON", `{"decision":"ESCALATE","rationale":"run it","evidence":[{"kind":"file","ref":"README.md","claim":"the file"}]}`)
				r, pr := proofRig(t, "failure")
				set(t, r, pr)
				before := pr.Body
				if decider {
					withDecider(r)
				}
				r.tick(t)
				if n := roleRuns(t, r, "worker"); n != 1 {
					t.Fatalf("%d worker runs, want no fix round", n)
				}
				if got := roleRuns(t, r, "decider") > 0; got != decider {
					t.Fatalf("asked the decider: %v, want %v", got, decider)
				}
				if !decider {
					wantProofPark(t, r)
				}
				if pr.Merged || pr.Body != before {
					t.Fatalf("merged %v, body %q", pr.Merged, pr.Body)
				}
			})
		}
	}
}

func TestE2EProofGateIsLeftOutOfTheCIFeedback(t *testing.T) {
	plog := filepath.Join(t.TempDir(), "prompts")
	t.Setenv("PROMPT_LOG", plog)
	r, pr := proofRig(t, "failure")
	r.fk.checkRuns[pr.Head.SHA][0].Conclusion = "failure"
	if err := os.WriteFile(plog, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r.tick(t)
	if n := roleRuns(t, r, "worker"); n != 2 {
		t.Fatalf("%d worker runs, want a fix round for the other check", n)
	}
	got, err := os.ReadFile(plog)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "#### test (failure)") || strings.Contains(string(got), "#### "+proofCheck) {
		t.Fatalf("want only the other check in the feedback:\n%s", got)
	}
}

func TestE2EProofParkEndsWhenTheGatePasses(t *testing.T) {
	for _, required := range [][]string{{"test", proofCheck}, {"test"}} {
		t.Run(strings.Join(required, "+"), func(t *testing.T) {
			r, pr := proofRig(t, "failure")
			r.fk.required = required
			for range 12 {
				r.clearBackoff(t)
				r.tick(t)
			}
			wantProofPark(t, r)
			if n := r.wrote("DELETE /issues/8/labels/"); n != 0 || pr.Merged || roleRuns(t, r, "worker") != 1 {
				t.Fatalf("left its place with the gate red: %d labels removed, merged %v", n, pr.Merged)
			}
			setGate(r, pr, "success")
			for i := 0; i < 6 && !pr.Merged; i++ {
				r.clearBackoff(t)
				r.tick(t)
			}
			if !pr.Merged || roleRuns(t, r, "worker") != 1 {
				t.Fatalf("not merged once the gate passed: %+v", r.bead(t, 8))
			}
		})
	}
}

func TestE2EProofDeciderCannotMergeOverARedGate(t *testing.T) {
	t.Setenv("DECISION_JSON", `{"decision":"MERGE","rationale":"fine","evidence":[{"kind":"file","ref":"README.md","claim":"the file"}]}`)
	r, pr := proofRig(t, "failure")
	r.fk.required = []string{"test"}
	withDecider(r)
	for range 12 {
		r.clearBackoff(t)
		r.tick(t)
	}
	if !strings.Contains(r.bead(t, 8).LastError, `MERGE refused: the E2E proof check "`+proofCheck+`" has not passed`) || pr.Merged || r.wrote("PUT /pulls/") != 0 {
		t.Fatalf("merged %v over a red gate: %+v", pr.Merged, r.bead(t, 8))
	}
}

var unprovenGates = map[string]*CheckRun{
	"never reported": nil,
	"queued":         {ID: 2, Name: proofCheck, Status: "queued"},
	"cancelled":      {ID: 2, Name: proofCheck, Status: "completed", Conclusion: "cancelled"},
	"skipped":        {ID: 2, Name: proofCheck, Status: "completed", Conclusion: "skipped"},
	"neutral":        {ID: 2, Name: proofCheck, Status: "completed", Conclusion: "neutral"},
}

var gateRules = map[string][]string{
	"required":        {"test", proofCheck},
	"not required":    {"test"},
	"no rules at all": nil,
}

// setRules also drops the governor's cached copy of the old rules.
func setRules(r *rig, required []string) {
	r.fk.mu.Lock()
	r.fk.required = required
	r.fk.mu.Unlock()
	f := r.a.gov.forge
	f.reqMu.Lock()
	defer f.reqMu.Unlock()
	f.req = nil
}

func replaceGate(r *rig, pr *fakePR, gate *CheckRun) {
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	runs := []CheckRun{{ID: 1, Name: "test", Status: "completed", Conclusion: "success"}}
	if gate != nil {
		runs = append(runs, *gate)
	}
	r.fk.checkRuns[pr.Head.SHA] = runs
}

func TestE2EProofDeciderMergeNeedsAPassingGate(t *testing.T) {
	merge := &Decision{Decision: "MERGE", Rationale: "x", Agent: "fake"}
	for rule, required := range gateRules {
		for name, gate := range unprovenGates {
			t.Run(rule+", "+name, func(t *testing.T) {
				r, pr := proofRig(t, "failure")
				setRules(r, required)
				replaceGate(r, pr, gate)
				b := r.bead(t, 8)
				err := r.a.gov.applyDecision(context.Background(), b, nil, &pr.PRState, merge)
				if err == nil || !strings.Contains(err.Error(), proofCheck) || pr.Merged || b.Verdict == "APPROVE" {
					t.Fatalf("err %v, merged %v, verdict %q", err, pr.Merged, b.Verdict)
				}
				setGate(r, pr, "success")
				if err := r.a.gov.applyDecision(context.Background(), b, nil, &pr.PRState, merge); err != nil || !pr.Merged {
					t.Fatalf("not merged over a passing gate: %v", err)
				}
			})
		}
	}
}

func TestE2EProofAutoMergeNeedsAPassingGate(t *testing.T) {
	gates := map[string]*CheckRun{
		"red on the base too": {ID: 2, Name: proofCheck, Status: "completed", Conclusion: "failure"},
	}
	for name, gate := range unprovenGates {
		gates[name] = gate
	}
	for _, rule := range []string{"not required", "no rules at all"} {
		for name, gate := range gates {
			for _, decider := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, %s, decider: %v", rule, name, decider), func(t *testing.T) {
					t.Setenv("DECISION_JSON", `{"decision":"MERGE","rationale":"fine","evidence":[{"kind":"file","ref":"README.md","claim":"the file"}]}`)
					r, pr := proofRig(t, "success")
					setRules(r, gateRules[rule])
					replaceGate(r, pr, gate)
					if name == "red on the base too" {
						r.fk.checkRuns["main"] = []CheckRun{*gate}
					}
					if decider {
						withDecider(r)
					}
					for range 6 {
						r.clearBackoff(t)
						r.tick(t)
					}
					if name == "never reported" {
						if b := r.bead(t, 8); b.Stage != StMergeReady || roleRuns(t, r, "decider") != 0 {
							t.Fatalf("no time for the gate to report: %+v", b)
						}
					}
					for range 6 {
						r.elapse(t, 2*time.Hour)
						r.clearBackoff(t)
						r.tick(t)
					}
					if pr.Merged || r.wrote("PUT /pulls/") != 0 {
						t.Fatal("merged without a passing gate")
					}
					if n := roleRuns(t, r, "worker"); n != 1 {
						t.Fatalf("%d worker runs, want no fix round", n)
					}
					if got := roleRuns(t, r, "decider") > 0; got != decider {
						t.Fatalf("asked the decider: %v, want %v", got, decider)
					}
					if b := r.bead(t, 8); b.Stage != StNeedsHuman {
						t.Fatalf("not parked: %+v", b)
					}
					if !decider && name != "queued" {
						wantProofPark(t, r)
						how := map[string]string{"never reported": "the gate never reported", "skipped": "the gate ended as skipped", "neutral": "the gate ended as neutral"}[name]
						if b := r.bead(t, 8); !strings.Contains(b.LastError, how) {
							t.Fatalf("the reason does not say %q: %q", how, b.LastError)
						}
					}
					setGate(r, pr, "success")
					for i := 0; i < 6 && !pr.Merged; i++ {
						r.clearBackoff(t)
						r.tick(t)
					}
					if !decider && name != "queued" && !pr.Merged {
						t.Fatalf("not merged once the gate passed: %+v", r.bead(t, 8))
					}
				})
			}
		}
	}
}

func TestE2EProofRedGateParksAtAHeadWhoseCIWasHandled(t *testing.T) {
	r, pr := proofRig(t, "failure")
	setRules(r, []string{"test"})
	b := r.bead(t, 8)
	b.Stage, b.PR, b.HeadSHA, b.ReviewSHA, b.Verdict, b.CIHandledSHA = StMergeReady, pr.Number, pr.Head.SHA, pr.Head.SHA, "APPROVE", pr.Head.SHA
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		r.tick(t)
	}
	wantProofPark(t, r)
	if n := roleRuns(t, r, "worker"); n != 1 || pr.Merged {
		t.Fatalf("%d worker runs, merged %v", n, pr.Merged)
	}
}

func TestE2EProofAutoMergeWaitsForALateGate(t *testing.T) {
	r, pr := proofRig(t, "success")
	setRules(r, []string{"test"})
	replaceGate(r, pr, nil)
	for range 6 {
		r.tick(t)
	}
	if b := r.bead(t, 8); pr.Merged || b.Stage != StMergeReady {
		t.Fatalf("merged %v before the gate reported: %+v", pr.Merged, b)
	}
	setGate(r, pr, "success")
	r.tick(t)
	if b := r.bead(t, 8); !pr.Merged || b.Escalated {
		t.Fatalf("not merged once the gate passed: %+v", b)
	}
}

func TestE2EProofAutoMergeIgnoresTheGateWhereOnlyRequiredChecksCount(t *testing.T) {
	r, pr := proofRig(t, "success")
	r.a.cfg.Governor.RequiredChecksOnly = []string{"o/r"}
	setRules(r, []string{"test"})
	replaceGate(r, pr, nil)
	for range 6 {
		r.tick(t)
	}
	if !pr.Merged {
		t.Fatalf("not merged: %+v", r.bead(t, 8))
	}
}

func TestE2EProofParkOutlastsAGateWithoutAPass(t *testing.T) {
	refused := fmt.Sprintf("decider: "+proofRefused+" %q has not passed at this head", proofCheck)
	for rule, required := range gateRules {
		for name, gate := range unprovenGates {
			for _, why := range []string{"", refused} {
				t.Run(fmt.Sprintf("%s, %s, refused ruling: %v", rule, name, why != ""), func(t *testing.T) {
					r, pr := proofRig(t, "failure")
					r.tick(t)
					wantProofPark(t, r)
					setRules(r, required)
					if why != "" {
						b := r.bead(t, 8)
						b.LastError = why
						if err := r.a.store.Save(b); err != nil {
							t.Fatal(err)
						}
					}
					replaceGate(r, pr, gate)
					for range 4 {
						r.clearBackoff(t)
						r.tick(t)
					}
					if b := r.bead(t, 8); b.Stage != StNeedsHuman || !b.Escalated || pr.Merged || r.wrote("DELETE /issues/8/labels/") != 0 {
						t.Fatalf("released without a passing gate: %+v", b)
					}
					setGate(r, pr, "success")
					for i := 0; i < 6 && !pr.Merged; i++ {
						r.clearBackoff(t)
						r.tick(t)
					}
					if !pr.Merged {
						t.Fatalf("not merged once the gate passed: %+v", r.bead(t, 8))
					}
				})
			}
		}
	}
}

func TestE2EProofOtherParksDoNotWaitForAnAbsentGate(t *testing.T) {
	r, pr := proofRig(t, "failure")
	r.tick(t)
	wantProofPark(t, r)
	setRules(r, []string{"test"})
	b := r.bead(t, 8)
	b.LastError = parkNoRequired + ` "test" never reported`
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.clearBackoff(t)
	r.tick(t)
	if b := r.bead(t, 8); !b.Escalated {
		t.Fatalf("released over a red gate: %+v", b)
	}
	replaceGate(r, pr, nil)
	r.clearBackoff(t)
	r.tick(t)
	if b := r.bead(t, 8); b.Escalated {
		t.Fatalf("a park for another reason was not released: %+v", b)
	}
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
	setGate(r, pr, "success")
	r.clearBackoff(t)
	r.tick(t)
	r.tick(t)
	if !pr.Merged {
		t.Fatalf("not merged: %+v", r.bead(t, 8))
	}
	if n := r.wrote("PATCH /pulls/"); n != 1 {
		t.Fatalf("the description was edited %d times, want once", n)
	}
}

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

func TestE2EProofLineReplacesAStaleOne(t *testing.T) {
	r, pr := proofRig(t, "failure")
	r.fk.runs = []WorkflowRun{e2eRun(pr.Head.SHA, "completed", "success")}
	pr.Body = "Intro.\r\n" + staleLine + "\r\nCloses #8\n" + staleLine
	r.tick(t)
	if want := "Intro.\r\nProof: " + greenURL + "\r\nCloses #8\n"; pr.Body != want {
		t.Fatalf("body = %q, want %q", pr.Body, want)
	}
}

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

func TestE2EProofWaitsForTheRunInProgress(t *testing.T) {
	r, pr := proofRig(t, "failure")
	r.fk.runs = []WorkflowRun{e2eRun(pr.Head.SHA, "in_progress", "")}
	r.tick(t)
	if n := roleRuns(t, r, "worker"); n != 1 {
		t.Fatalf("%d worker runs, want no fix round while the E2E run is going", n)
	}
	r.fk.runs[0] = e2eRun(pr.Head.SHA, "completed", "failure")
	r.tick(t)
	if n := roleRuns(t, r, "worker"); n != 1 {
		t.Fatalf("%d worker runs, want no fix round once the E2E run failed", n)
	}
	wantProofPark(t, r)
}

func TestE2EProofDispatchesOncePerHead(t *testing.T) {
	for _, allowed := range []bool{true, false} {
		r, pr := proofRig(t, "failure")
		r.a.cfg.E2EProof["O/r"].Dispatch = allowed
		r.fk.runs = []WorkflowRun{e2eRun("0ld5ea", "completed", "success")}
		r.tick(t)
		n := r.wrote(dispatched)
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
		if n := r.wrote(dispatched); n != 1 {
			t.Fatalf("%d dispatches at one head, want 1", n)
		}
	}
}

func TestE2EProofDispatchKeepsThePublishRule(t *testing.T) {
	for _, tc := range []struct {
		name         string
		workflows    map[string]string
		allowPublish bool
		want         int
	}{
		{"publishes nothing", map[string]string{"vm.yml": cleanVM}, false, 1},
		{"a publish input left at its default", map[string]string{"vm.yml": publishVM}, false, 0},
		{"publishing allowed", map[string]string{"vm.yml": publishVM}, true, 1},
		{"publishes in a step", map[string]string{"vm.yml": cleanVM + "      - run: podman push x\n"}, false, 0},
		{"publishes in a workflow it calls", map[string]string{
			"vm.yml":   "on:\n  workflow_dispatch:\njobs:\n  vm:\n    uses: ./.github/workflows/push.yml\n",
			"push.yml": "on: workflow_call\njobs:\n  p:\n    steps:\n      - run: podman push x\n"}, false, 0},
		{"no workflow_dispatch", map[string]string{"vm.yml": "on: pull_request\njobs: {}\n"}, true, 0},
		{"no such file", nil, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := proofRigWith(t, "failure", tc.workflows)
			r.a.cfg.E2EProof["O/r"].Dispatch = true
			r.a.cfg.Governor.AllowPublish = tc.allowPublish
			r.tick(t)
			if n := r.wrote(dispatched); n != tc.want {
				t.Fatalf("%d dispatches, want %d", n, tc.want)
			}
		})
	}
}

func TestE2EProofDispatchReadsTheWorkflowAtTheHead(t *testing.T) {
	r, _ := proofRigWith(t, "failure", map[string]string{"vm.yml": publishVM})
	r.a.cfg.E2EProof["O/r"].Dispatch = true
	setWorkflows(t, r, "main", map[string]string{"vm.yml": cleanVM})
	r.tick(t)
	if n := r.wrote(dispatched); n != 0 {
		t.Fatalf("%d dispatches of a workflow that publishes at the PR's head", n)
	}
}

func TestE2EProofNoDispatchWhenThePRChangesAWorkflow(t *testing.T) {
	r, pr := proofRig(t, "failure")
	r.a.cfg.E2EProof["O/r"].Dispatch = true
	r.a.cfg.Governor.AllowPublish = true
	setWorkflows(t, r, pr.Head.Ref, map[string]string{"vm.yml": cleanVM + "      - run: echo more\n"})
	r.a.roles.pushed = nil
	r.fk.syncHeads(t, r.remote, "")
	setGate(r, pr, "failure")
	r.tick(t)
	if n := r.wrote(dispatched); n != 0 {
		t.Fatalf("%d dispatches of a workflow the PR changes", n)
	}
}

func TestE2EProofDispatchError(t *testing.T) {
	for code, wait := range map[int]bool{502: true, 429: true, 403: false, 422: false} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			r, _ := proofRig(t, "failure")
			r.a.cfg.E2EProof["O/r"].Dispatch = true
			r.fk.dispatchCode = code
			r.tick(t)
			if n := r.wrote(dispatched); n != 1 {
				t.Fatalf("%d dispatches, want 1", n)
			}
			if !wait {
				if n := roleRuns(t, r, "worker"); n != 1 {
					t.Fatalf("%d worker runs, want no fix round after a refusal", n)
				}
				wantProofPark(t, r)
				return
			}
			if n := roleRuns(t, r, "worker"); n != 1 {
				t.Fatalf("%d worker runs, want no fix round over an outage", n)
			}
			r.fk.dispatchCode = 0
			r.tick(t)
			if n := r.wrote(dispatched); n != 1 {
				t.Fatalf("asked again at once: %d dispatches", n)
			}
			r.clearBackoff(t)
			r.tick(t)
			if n := r.wrote(dispatched); n != 2 || roleRuns(t, r, "worker") != 1 {
				t.Fatalf("%d dispatches and %d worker runs, want 2 and 1", n, roleRuns(t, r, "worker"))
			}
		})
	}
}

func TestE2EProofDispatchOnlyAtTheCheckedHead(t *testing.T) {
	for name, change := range map[string]func(r *rig, pr *fakePR){
		"a push since the PRs were listed": func(r *rig, pr *fakePR) {
			r.fk.listPRs = []PRState{pr.PRState}
			pr.Head.SHA = "ne3head"
		},
		"the repository cannot be fetched": func(r *rig, _ *fakePR) {
			if err := os.Rename(r.remote, r.remote+".off"); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, pr := proofRig(t, "failure")
			r.a.cfg.E2EProof["O/r"].Dispatch = true
			change(r, pr)
			r.tick(t)
			b := r.bead(t, 8)
			if n := r.wrote(dispatched); n != 0 || roleRuns(t, r, "worker") != 1 || b.BackoffUntil <= time.Now().Unix() {
				t.Fatalf("%d dispatches, %d worker runs, want a wait: %+v", n, roleRuns(t, r, "worker"), b)
			}
		})
	}
}

func TestE2EProofNoDispatchForAFork(t *testing.T) {
	r, pr := proofRig(t, "failure")
	r.a.cfg.E2EProof["O/r"].Dispatch = true
	pr.Head.Repo.FullName = "contributor/r"
	sh(t, r.remote, "git", "update-ref", fmt.Sprintf("refs/pull/%d/head", pr.Number), pr.Head.SHA)
	r.tick(t)
	if n := r.wrote(dispatched); n != 0 {
		t.Fatalf("%d dispatches for a fork's PR", n)
	}
	if n := roleRuns(t, r, "worker"); n != 1 {
		t.Fatalf("%d worker runs, want no fix round", n)
	}
	wantProofPark(t, r)
}

func TestE2EProofNoLineWhenTheHeadMoved(t *testing.T) {
	r, pr := proofRig(t, "failure")
	r.fk.runs = []WorkflowRun{e2eRun(pr.Head.SHA, "completed", "success")}
	r.fk.listPRs = []PRState{pr.PRState}
	pr.Head.SHA = "ne3head"
	before := pr.Body
	r.tick(t)
	if n := r.wrote("PATCH /pulls/"); n != 0 || pr.Body != before {
		t.Fatalf("%d edits, body = %q, want %q", n, pr.Body, before)
	}
	if n := roleRuns(t, r, "worker"); n != 1 {
		t.Fatalf("%d worker runs, want no fix round", n)
	}
}

func TestE2EProofLineDespiteACheckRedOnTheBase(t *testing.T) {
	for name, required := range map[string][]string{
		"no rule names the gate or the check": {"test"},
		"rules name the gate only":            {"test", proofCheck},
		"rules name both":                     {"test", proofCheck, "casks"},
	} {
		for _, onBase := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, red on the base: %v", name, onBase), func(t *testing.T) {
				r, pr := proofRig(t, "failure")
				r.fk.required = required
				casks := CheckRun{ID: 3, Name: "casks", Status: "completed", Conclusion: "failure"}
				r.fk.checkRuns[pr.Head.SHA] = append(r.fk.checkRuns[pr.Head.SHA], casks)
				if onBase {
					r.fk.checkRuns["main"] = []CheckRun{casks}
				}
				r.fk.runs = []WorkflowRun{e2eRun(pr.Head.SHA, "completed", "success")}
				for range 3 {
					r.tick(t)
				}
				want := onBase || len(required) == 2
				if got := strings.Contains(pr.Body, greenURL); got != want {
					t.Fatalf("line written: %v, want %v (%q)", got, want, pr.Body)
				}
				if n := roleRuns(t, r, "worker"); want && n != 1 {
					t.Fatalf("%d worker runs, want no fix round", n)
				}
			})
		}
	}
}

func TestE2EProofMarkWithoutAFailingGateStartsNoFixRound(t *testing.T) {
	for name, change := range map[string]func(r *rig, pr *fakePR){
		"the checks cannot be read": func(r *rig, _ *fakePR) { r.fk.checksErr = true },
		"the rules cannot be read":  func(r *rig, _ *fakePR) { r.fk.rulesErr, r.a.forge.req = true, nil },
		"the gate passes by now":    func(r *rig, pr *fakePR) { setGate(r, pr, "success") },
	} {
		t.Run(name, func(t *testing.T) {
			r, pr := proofRig(t, "failure")
			r.fk.required = []string{"test"}
			r.fk.runs = []WorkflowRun{e2eRun(pr.Head.SHA, "completed", "success")}
			b := r.bead(t, 8)
			b.Stage, b.PR, b.HeadSHA, b.ReviewSHA, b.Verdict = StPROpen, pr.Number, pr.Head.SHA, pr.Head.SHA, "APPROVE"
			b.LastError = refusedCIMark(pr.Head.SHA, []string{proofCheck})
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
			change(r, pr)
			r.tick(t)
			if n := roleRuns(t, r, "worker"); n != 1 {
				t.Fatalf("%d worker runs, want no fix round", n)
			}
		})
	}
}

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

func TestE2EProofLineClearsTheRefusedCheckMark(t *testing.T) {
	r, pr := proofRig(t, "failure")
	r.fk.required = []string{"test"}
	r.fk.runs = []WorkflowRun{e2eRun(pr.Head.SHA, "in_progress", "")}
	r.tick(t)
	r.tick(t)
	if b := r.bead(t, 8); len(refusedChecks(b, pr.Head.SHA)) == 0 {
		t.Fatalf("not marked: %+v", b)
	}
	r.tick(t)
	if b := r.bead(t, 8); len(refusedChecks(b, pr.Head.SHA)) > 0 || roleRuns(t, r, "worker") != 1 {
		t.Fatalf("no wait for the run in progress: %+v", b)
	}
	r.tick(t)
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

func (r *rig) elapse(t *testing.T, d time.Duration) {
	t.Helper()
	if _, err := r.a.store.db.Exec(`UPDATE beads SET stage_since = stage_since - ?`, int64(d.Seconds())); err != nil {
		t.Fatal(err)
	}
}

func TestE2EProofMergeRefusedOverTheOldGateRun(t *testing.T) {
	for name, tc := range map[string]struct {
		old      string
		required []string
	}{
		"rules name the gate":      {"failure", []string{"test", proofCheck}},
		"no rule names the gate":   {"failure", []string{"test"}},
		"the old run is cancelled": {"cancelled", []string{"test", proofCheck}},
	} {
		t.Run(name, func(t *testing.T) {
			r, pr := proofRig(t, tc.old)
			r.fk.required = tc.required
			r.fk.mergeRefuse = proofCheck
			r.fk.runs = []WorkflowRun{e2eRun(pr.Head.SHA, "completed", "success")}
			for range 4 {
				r.tick(t)
			}
			if !strings.Contains(pr.Body, greenURL) {
				t.Fatalf("no line: %q", pr.Body)
			}
			passBesideOldRun(r, pr)
			for range 16 {
				r.clearBackoff(t)
				r.tick(t)
			}
			if n := r.wrote("PUT /pulls/"); n != 1 {
				t.Fatalf("%d merge attempts, want 1: %+v", n, r.bead(t, 8))
			}
			if n := roleRuns(t, r, "worker"); n != 1 {
				t.Fatalf("%d worker runs, want no fix round", n)
			}
			if b := r.bead(t, 8); b.Stage != StNeedsHuman || !strings.Contains(b.LastError, proofCheck) {
				t.Fatalf("not parked over the old run: %+v", b)
			}
		})
	}
}

func passBesideOldRun(r *rig, pr *fakePR) {
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	r.fk.checkRuns[pr.Head.SHA] = append(r.fk.checkRuns[pr.Head.SHA],
		CheckRun{ID: 3, Name: proofCheck, Status: "completed", Conclusion: "success"})
}

func TestE2EProofWaitIsBounded(t *testing.T) {
	for name, set := range map[string]func(r *rig, pr *fakePR){
		"a run that never ends": func(r *rig, pr *fakePR) {
			r.fk.runs = []WorkflowRun{e2eRun(pr.Head.SHA, "waiting", "")}
		},
		"a dispatch that never gets through": func(r *rig, _ *fakePR) {
			r.a.cfg.E2EProof["O/r"].Dispatch = true
			r.fk.dispatchCode = 502
		},
		"an edit that never gets through": func(r *rig, pr *fakePR) {
			r.fk.runs = []WorkflowRun{e2eRun(pr.Head.SHA, "completed", "success")}
			r.fk.patchPRErr = true
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, pr := proofRig(t, "failure")
			r.fk.required = []string{"test"}
			set(r, pr)
			for range 10 {
				r.tick(t)
				r.clearBackoff(t)
				r.elapse(t, 2*time.Hour)
			}
			b := r.bead(t, 8)
			if b.Stage != StNeedsHuman || !strings.Contains(b.LastError, "stalled in "+StPROpen) {
				t.Fatalf("still waiting after 20h: %+v", b)
			}
			if n := roleRuns(t, r, "worker"); n != 1 {
				t.Fatalf("%d worker runs, want no fix round", n)
			}
		})
	}
}

func TestE2EProofWaitEnds(t *testing.T) {
	for name, tc := range map[string]struct {
		change  func(r *rig, pr *fakePR)
		workers int
		merged  bool
	}{
		"the gate passes beside its old run": {passBesideOldRun, 1, true},
		"the E2E run fails": {func(r *rig, pr *fakePR) {
			r.fk.runs[0] = e2eRun(pr.Head.SHA, "completed", "failure")
		}, 1, false},
		"a person asks for changes": {func(_ *rig, pr *fakePR) {
			pr.reviews = append(pr.reviews, Review{ID: 99, State: "CHANGES_REQUESTED", Body: "please rename it", User: User{"james"}, AuthorAssociation: "OWNER"})
		}, 2, false},
	} {
		t.Run(name, func(t *testing.T) {
			r, pr := proofRig(t, "failure")
			r.fk.required = []string{"test"}
			r.fk.runs = []WorkflowRun{e2eRun(pr.Head.SHA, "in_progress", "")}
			for range 6 {
				r.tick(t)
			}
			if b := r.bead(t, 8); b.Stage != StPROpen || roleRuns(t, r, "worker") != 1 {
				t.Fatalf("not waiting: %+v", b)
			}
			tc.change(r, pr)
			for range 3 {
				r.tick(t)
			}
			if n := roleRuns(t, r, "worker"); n != tc.workers || pr.Merged != tc.merged {
				t.Fatalf("%d worker runs, merged %v, want %d and %v: %+v", n, pr.Merged, tc.workers, tc.merged, r.bead(t, 8))
			}
		})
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
