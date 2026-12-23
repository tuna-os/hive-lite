package main

// The E2E proof line. A repository may require a check that passes only when
// the PR's description names a green end-to-end run ("<prefix> <run url>").
// No agent can know that URL, so once such a check is all that holds a PR,
// hive-lite looks the run up through the API and writes the line itself.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

// E2EProof is one repository's proof gate ([e2e_proof."owner/name"]).
type E2EProof struct {
	Check    string `toml:"check"`    // the required check that wants the line
	Workflow string `toml:"workflow"` // the E2E workflow, a file name in .github/workflows
	Prefix   string `toml:"prefix"`   // what the line starts with, its colon included
	// Dispatch: hive-lite may start the workflow (workflow_dispatch, no
	// inputs) on a head that has no run of it, once per head. Never when the
	// PR changes a workflow, nor, without governor.allow_publish, when the
	// workflow would publish.
	Dispatch bool `toml:"dispatch"`
}

func (p *E2EProof) validate() error {
	switch {
	case p.Check == "":
		return errors.New("check is empty")
	case !workflowFileRE.MatchString(p.Workflow):
		return errors.New("workflow must be a file name in .github/workflows")
	case strings.TrimSpace(p.Prefix) == "" || strings.ContainsAny(p.Prefix, "\r\n"):
		return errors.New("prefix must be one non-empty line")
	}
	return nil
}

// proofSettle is how long the forge gets to act on hive-lite's edit or
// dispatch (the gate runs again, the run shows up) before the PR is looked at
// again.
const proofSettle = 2 * time.Minute

type proofState int

const (
	proofNone    proofState = iota // nothing to do here: the usual path goes on
	proofAdded                     // the line was written just now
	proofRunning                   // a run is going, or an outage hides the answer: look again
	proofMissing                   // the workflow has not tested the head
)

// proofHolds: the proof check is all that holds the PR. A check that fails on
// the base too is left out as the code that acts on the failure leaves it out:
// the merge gate (notOnBase) and the CI fix round (splitOnBase).
func (g *Governor) proofHolds(ctx context.Context, p *E2EProof, repo string, pr *PRState, ci CI) bool {
	split := func(failed []CheckRun) (others []CheckRun, found bool) {
		for _, c := range failed {
			if c.Name == p.Check {
				found = true
			} else {
				others = append(others, c)
			}
		}
		return others, found
	}
	switch {
	case ci.State == "failure":
		others, found := split(ci.Failed)
		others, _ = g.forge.splitOnBase(ctx, repo, pr.Base.Ref, others)
		return found && len(others) == 0
	case ci.State == "success" && ci.HeadState == "failure" && !g.cfg.requiredChecksOnly(repo):
		others, found := split(ci.HeadFailures)
		return found && (len(others) == 0 || len(g.forge.notOnBase(ctx, repo, others)) == 0)
	}
	return false // pending, green, or red only on checks that hold nothing here
}

// markedOverProof: the merge gate ordered a CI fix round at sha over the proof
// check alone.
func (p *E2EProof) markedOverProof(b *Bead, sha string) bool {
	names := refusedChecks(b, sha)
	return len(names) > 0 && !slices.ContainsFunc(names, func(n string) bool { return n != p.Check })
}

// unsettled: the proof check runs again, or its result cannot be read (without
// the branch rules CIState reports no checks).
func (p *E2EProof) unsettled(ci CI) bool {
	found := false
	for _, c := range ci.Checks {
		if c.Name != p.Check {
			continue
		}
		if c.Status != "completed" || c.Conclusion == "pending" { // pending: a commit status
			return true
		}
		found = true
	}
	return !found
}

// forgeRefused: GitHub answered no (a missing permission, a bad request), and
// asking again changes nothing. An outage, a timeout and a rate limit pass.
func forgeRefused(err error) bool {
	var he *HTTPError
	return errors.As(err, &he) && he.Status < 500 && he.Status != 408 && he.Status != 429 &&
		!strings.Contains(strings.ToLower(he.Body), "rate limit")
}

// body is the description with one proof line, naming a run in green (newest
// first). It is returned as it was when it has that already.
func (p *E2EProof) body(old string, green []string) string {
	prefix := strings.TrimSpace(p.Prefix)
	want := prefix + " " + green[0]
	re := regexp.MustCompile(`(?im)^[ \t]*` + regexp.QuoteMeta(prefix) + `[^\r\n]*`)
	lines := re.FindAllString(old, -1)
	switch {
	case len(lines) == 0 && strings.TrimSpace(old) == "":
		return want
	case len(lines) == 0:
		return strings.TrimRight(old, " \t\r\n") + "\n\n" + want
	case len(lines) == 1 && slices.ContainsFunc(green, func(u string) bool { return strings.TrimSpace(lines[0]) == prefix+" "+u }):
		return old
	}
	first := true
	return re.ReplaceAllStringFunc(old, func(string) string {
		if !first {
			return ""
		}
		first = false
		return want
	})
}

// RunsAt lists the workflow's runs on exactly sha, newest first. A 404 is an
// empty list: GitHub has never run this workflow.
func (f *Forge) RunsAt(ctx context.Context, repo, workflow, sha string) ([]WorkflowRun, error) {
	var r struct {
		Runs []WorkflowRun `json:"workflow_runs"`
	}
	q := fmt.Sprintf("/repos/%s/actions/workflows/%s/runs?per_page=100&head_sha=%s", repo, url.PathEscape(workflow), url.QueryEscape(sha))
	if err := f.gh.Do(ctx, "GET", q, nil, &r); err != nil && !isNotFound(err) {
		return nil, err
	}
	return slices.DeleteFunc(r.Runs, func(w WorkflowRun) bool { return w.HeadSHA != sha }), nil
}

// e2eProof writes the proof line of a PR that only the proof gate holds, when
// a run of the E2E workflow passed at the PR's head. Otherwise it says what
// the head lacks; awaitProof acts on that.
func (g *Governor) e2eProof(ctx context.Context, b *Bead, pr *PRState) proofState {
	p := g.cfg.e2eProof(b.Repo)
	if p == nil || pr == nil || g.cfg.mode() == "advisory" || g.roles.headLags(b.ID, pr.Head.SHA) {
		return proofNone
	}
	// A refusal (a missing permission) leaves the PR to the usual path; after
	// an outage the next tick asks again.
	failed := func(what string, err error) proofState {
		log.Printf("%s: PR #%d: E2E proof: %s: %v", b.ID, pr.Number, what, err)
		if forgeRefused(err) {
			return proofNone
		}
		return proofRunning
	}
	ci, err := g.forge.CIState(ctx, b.Repo, pr.Head.SHA)
	if err != nil {
		return failed("reading CI", err)
	}
	if !g.proofHolds(ctx, p, b.Repo, pr, ci) {
		marked := p.markedOverProof(b, pr.Head.SHA)
		switch {
		case !marked && !awaitsProof(b, pr.Head.SHA):
			return proofNone
		case p.unsettled(ci) && (marked || ci.State != "failure"):
			return proofRunning
		case !marked || slices.Contains(failedCheckNames(ci.HeadFailures), p.Check):
			return proofNone
		}
		// The check's newest run passed. If an older one that failed is still
		// on the head, GitHub may have refused the merge over that one
		// (refusedCheckRuns), and trying again would meet the same refusal.
		old, _, err := g.refusedCheckRuns(ctx, b.Repo, pr.Head.SHA, []string{p.Check})
		if err != nil {
			return failed("reading the check's runs", err)
		}
		if len(old) > 0 {
			return proofNone
		}
		return proofRunning // the mark is out of date
	}
	runs, err := g.forge.RunsAt(ctx, b.Repo, p.Workflow, pr.Head.SHA)
	if err != nil {
		return failed("reading the runs of "+p.Workflow, err)
	}
	var green []string
	running, tested := false, false
	for _, r := range runs {
		switch {
		case r.Status != "completed":
			running = true
		case r.Conclusion == "success" && r.HTMLURL != "":
			green = append(green, r.HTMLURL)
		case r.Conclusion != "cancelled" && r.Conclusion != "skipped" || r.Event == "workflow_dispatch":
			tested = true // it failed, or it was dispatched here before: not again
		}
	}
	switch {
	case len(green) > 0:
	case running:
		return proofRunning
	case tested:
		return proofNone
	default:
		return proofMissing
	}
	if p.body(pr.Body, green) == pr.Body {
		return proofNone // the gate fails with its proof in place
	}
	// the list this tick read may be older than a person's edit or a push
	now, err := g.forge.GetPR(ctx, b.Repo, pr.Number)
	if err != nil {
		return failed("reading the PR", err)
	}
	if now.Head.SHA != pr.Head.SHA {
		return proofRunning
	}
	body := p.body(now.Body, green)
	if body == now.Body {
		return proofNone
	}
	if err := g.forge.write(ctx, "", "PATCH", fmt.Sprintf("/repos/%s/pulls/%d", b.Repo, pr.Number), b.Repo, map[string]string{"body": body}, nil); err != nil {
		return failed("editing the description", err)
	}
	pr.Body = body
	log.Printf("%s: PR #%d: %q is all that holds it: added the green run at %s to the description", b.ID, pr.Number, p.Check, short(pr.Head.SHA))
	b.BackoffUntil = max(b.BackoffUntil, time.Now().Add(proofSettle).Unix())
	if len(refusedChecks(b, pr.Head.SHA)) > 0 || awaitsProof(b, pr.Head.SHA) {
		b.LastError = "" // the merge gate looks at the check afresh
	}
	return proofAdded
}

// awaitProof reports whether the PR waits for a run of the E2E workflow at its
// head instead of getting a fix round, which would move the head and start
// that run over. It dispatches a missing run where the repo's config allows.
// The PR stays in StPROpen for the whole wait, so the stall sweep bounds it.
func (g *Governor) awaitProof(ctx context.Context, b *Bead, pr *PRState, st proofState) bool {
	switch st {
	case proofRunning:
	case proofMissing:
		p := g.cfg.e2eProof(b.Repo)
		if !p.Dispatch || pr.Head.Repo == nil || !strings.EqualFold(pr.Head.Repo.FullName, b.Repo) {
			return false // a fork's branch is not ours to dispatch on
		}
		why, err := g.dispatchProof(ctx, b.Repo, pr, p)
		switch {
		case why != "" || forgeRefused(err):
			log.Printf("%s: PR #%d: E2E proof: %s is not dispatched: %s", b.ID, pr.Number, p.Workflow, cmp.Or(why, fmt.Sprint(err)))
			return false
		case err != nil: // GitHub may have taken it: a run shows by the next look
			log.Printf("%s: PR #%d: E2E proof: dispatch %s, asking again: %v", b.ID, pr.Number, p.Workflow, err)
		default:
			log.Printf("%s: PR #%d: no run of %s at %s: dispatched it", b.ID, pr.Number, p.Workflow, short(pr.Head.SHA))
		}
		b.BackoffUntil = max(b.BackoffUntil, time.Now().Add(proofSettle).Unix())
	default:
		return false
	}
	b.Stage = StPROpen
	if len(refusedChecks(b, pr.Head.SHA)) > 0 {
		b.LastError = proofWaitMark(pr.Head.SHA)
	}
	return true
}

// dispatchProof starts the E2E workflow on the PR's branch. why refuses that:
// the file there is the PR's own, and it runs with the repository's
// credentials, so it must pass a RUN's publish rule (checkDispatch) and be one
// this PR does not change, as no review or workflow safety check has passed
// the head yet.
func (g *Governor) dispatchProof(ctx context.Context, repo string, pr *PRState, p *E2EProof) (why string, err error) {
	touched, _, err := g.roles.WorkflowGate(ctx, repo, pr)
	if err != nil {
		return "", err
	}
	if touched {
		return "the PR changes workflow files", nil
	}
	files, err := g.roles.workflowsAt(ctx, repo, pr.Head.SHA)
	if err != nil {
		return "", err
	}
	src, ok := files[p.Workflow]
	if !ok {
		return "there is no such workflow at the PR's head", nil
	}
	spec := RunSpec{Workflow: p.Workflow, Ref: pr.Head.Ref, Dispatch: true}
	local := func(name string) string { return files[name] }
	if why := checkDispatch(spec, []byte(src), local, g.cfg.Governor.AllowPublish); why != "" {
		return why, nil
	}
	// a dispatch names a branch, not a commit: it must still be at the head
	// that was checked
	now, err := g.forge.GetPR(ctx, repo, pr.Number)
	if err != nil {
		return "", err
	}
	if now.State != "open" || now.Head.SHA != pr.Head.SHA {
		return "", errors.New("the PR changed meanwhile")
	}
	return "", g.forge.Dispatch(ctx, "", repo, spec)
}

// proofWaitMark replaces the merge gate's order for a CI fix round at sha while
// the PR waits. It keeps step from sending the PR back to the merge gate, which
// would only give the order again: each trip there and back is a new stage, and
// the stall sweep would never see how long the PR has waited.
func proofWaitMark(sha string) string { return "waiting for the E2E proof @" + sha }

func awaitsProof(b *Bead, sha string) bool { return b.LastError == proofWaitMark(sha) }
