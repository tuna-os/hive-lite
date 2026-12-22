package main

// The E2E proof line. A repository may require a check that passes only when
// the PR's description names a green end-to-end run ("<prefix> <run url>").
// No agent can know that URL, so once such a check is all that holds a PR,
// hive-lite looks the run up through the API and writes the line itself.

import (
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
	// inputs) on a head that has no run of it, once per head.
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
	proofRunning                   // no green run yet, and one is going
	proofMissing                   // the workflow has not tested the head
)

// holds: the proof check is all that holds the PR. advisory: the repo's checks
// that no branch rule requires hold nothing.
func (p *E2EProof) holds(ci CI, advisory bool) bool {
	failed := ci.Failed
	switch {
	case ci.State == "success" && ci.HeadState == "failure" && !advisory:
		failed = ci.HeadFailures
	case ci.State != "failure":
		return false
	}
	return len(failed) > 0 && !slices.ContainsFunc(failed, func(c CheckRun) bool { return c.Name != p.Check })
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
	ci, err := g.forge.CIState(ctx, b.Repo, pr.Head.SHA)
	if err != nil || !p.holds(ci, g.cfg.requiredChecksOnly(b.Repo)) {
		return proofNone
	}
	// A refusal (a missing permission) leaves the PR to the usual path; after
	// an outage the next tick asks again.
	failed := func(what string, err error) proofState {
		log.Printf("%s: PR #%d: E2E proof: %s: %v", b.ID, pr.Number, what, err)
		var he *HTTPError
		if errors.As(err, &he) && he.Status < 500 {
			return proofNone
		}
		return proofRunning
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
	dropRefusedMark(b, pr.Head.SHA)
	return proofAdded
}

// awaitProof reports whether the PR waits for a run of the E2E workflow at its
// head instead of getting a fix round, which would move the head and start
// that run over. It dispatches a missing run where the repo's config allows.
func (g *Governor) awaitProof(ctx context.Context, b *Bead, pr *PRState, st proofState) bool {
	switch st {
	case proofRunning:
	case proofMissing:
		p := g.cfg.e2eProof(b.Repo)
		if !p.Dispatch || pr.Head.Repo == nil || !strings.EqualFold(pr.Head.Repo.FullName, b.Repo) {
			return false // a fork's branch is not ours to dispatch on
		}
		if err := g.forge.Dispatch(ctx, "", b.Repo, RunSpec{Workflow: p.Workflow, Ref: pr.Head.Ref}); err != nil {
			log.Printf("%s: PR #%d: E2E proof: dispatch %s: %v", b.ID, pr.Number, p.Workflow, err)
			return false
		}
		log.Printf("%s: PR #%d: no run of %s at %s: dispatched it", b.ID, pr.Number, p.Workflow, short(pr.Head.SHA))
		b.BackoffUntil = max(b.BackoffUntil, time.Now().Add(proofSettle).Unix())
	default:
		return false
	}
	b.Stage = StPROpen
	dropRefusedMark(b, pr.Head.SHA)
	return true
}

// dropRefusedMark takes off the merge gate's order for a CI fix round at sha:
// it would outlive the proof check's failure.
func dropRefusedMark(b *Bead, sha string) {
	if len(refusedChecks(b, sha)) > 0 {
		b.LastError = ""
	}
}
