package main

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

type E2EProof struct {
	Check    string `toml:"check"`
	Workflow string `toml:"workflow"`
	Prefix   string `toml:"prefix"`
	Dispatch bool   `toml:"dispatch"`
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

const proofSettle = 2 * time.Minute

type proofState int

const (
	proofNone proofState = iota
	proofAdded
	proofRunning
	proofMissing
)

// proofGateName is the gate's usual name, for a repo without an e2e_proof entry.
const proofGateName = "e2e-proof-gate"

const parkProof = "only the E2E proof gate"

const proofRefused = "MERGE refused: the E2E proof check"

func (p *E2EProof) split(failed []CheckRun) (others []CheckRun, found bool) {
	if p == nil {
		return failed, false
	}
	for _, c := range failed {
		if c.Name == p.Check {
			found = true
		} else {
			others = append(others, c)
		}
	}
	return others, found
}

// passes wants a success at the head. A gate that is missing, running, skipped or neutral has proved nothing.
func (p *E2EProof) passes(ci CI) bool {
	found := false
	for _, c := range ci.Checks {
		if c.Name != p.Check {
			continue
		}
		if c.Status != "completed" || c.Conclusion != "success" {
			return false
		}
		found = true
	}
	return found
}

// proofGate falls back to a check with the gate's usual name when the repo has no e2e_proof entry. Without an
// entry nothing says that every PR needs the gate, so there an absent, skipped or neutral one asks for nothing.
func (c *Config) proofGate(repo string, checks []CheckRun) *E2EProof {
	if p := c.e2eProof(repo); p != nil {
		return p
	}
	for _, r := range checks {
		if r.Name == proofGateName && r.Conclusion != "skipped" && r.Conclusion != "neutral" {
			return &E2EProof{Check: proofGateName}
		}
	}
	return nil
}

func (p *E2EProof) configured() bool { return p.Workflow != "" }

func (g *Governor) unproven(repo string, ci CI) bool {
	p := g.cfg.proofGate(repo, ci.Checks)
	return p != nil && !g.cfg.requiredChecksOnly(repo) && !p.passes(ci)
}

// proofRed does not ask whether the gate is red on the base branch too: a pass is needed all the same.
func (g *Governor) proofRed(repo string, ci CI) bool {
	if !g.unproven(repo, ci) {
		return false
	}
	_, red := g.cfg.proofGate(repo, ci.Checks).split(ci.HeadFailures)
	return red
}

// labelUnproven: a label can ask for the proof too, whatever the config says.
func labelUnproven(labels []Label, ci CI) bool {
	return (hasLabel(labels, "needs-e2e") || hasLabel(labels, "e2e-proof-required")) && !(&E2EProof{Check: proofGateName}).passes(ci)
}

// missingProof names the gate that the PR needs, by the config or by a label, and that has not passed. "" is none.
func (g *Governor) missingProof(repo string, labels []Label, ci CI) string {
	switch {
	case g.unproven(repo, ci):
		return g.cfg.proofGate(repo, ci.Checks).Check
	case labelUnproven(labels, ci):
		return proofGateName
	}
	return ""
}

// mayQueue: GitHub's queue enforces only the required checks, so hive-lite keeps an unproven PR out of it.
func (g *Governor) mayQueue(repo string, pr *PRState, ci CI) bool {
	return g.missingProof(repo, pr.Labels, ci) == ""
}

// queueable reads the PR's checks for mayQueue. Unreadable checks prove nothing: a gate that the config or a label
// asks for then counts as not passed. This holds in advisory mode too: GitHub's queue merges in any mode.
func (g *Governor) queueable(ctx context.Context, b *Bead, pr *PRState) bool {
	ci, err := g.forge.CIState(ctx, b.Repo, pr.Base.Ref, pr.Head.SHA)
	if err != nil {
		ci = CI{}
	}
	return g.mayQueue(b.Repo, pr, ci)
}

// leaveQueue takes the PR out of the merge queue and says whether it did. An item that did not wait on the queue,
// such as one parked for a person, keeps its stage and reason.
func (g *Governor) leaveQueue(ctx context.Context, b *Bead, pr *PRState) bool {
	if err := g.forge.Dequeue(ctx, b.Repo, pr.Number); err != nil {
		log.Printf("%s: PR #%d is in the merge queue without a passing E2E proof gate; taking it out: %v", b.ID, pr.Number, err)
		return false
	}
	log.Printf("%s: PR #%d taken out of the merge queue: nothing shows that its E2E proof gate passed at %s", b.ID, pr.Number, short(pr.Head.SHA))
	if b.Stage == StMergeReady {
		b.Stage = StPROpen
	}
	if strings.HasPrefix(b.LastError, queuedPrefix) {
		b.LastError = ""
	}
	return true
}

// keepUnprovenOut takes an unproven PR out of the merge queue, whoever put it there, and says whether the caller may
// go on. It may not while GitHub could still merge the PR. It asks GitHub each time: a person's enqueue leaves no mark.
func (g *Governor) keepUnprovenOut(ctx context.Context, b *Bead, pr *PRState) bool {
	if g.queueable(ctx, b, pr) {
		return true
	}
	in, open, head, err := g.forge.QueueState(ctx, b.Repo, pr.Number)
	switch {
	case err != nil:
		log.Printf("%s: is PR #%d in the merge queue without a passing E2E proof gate: %v", b.ID, pr.Number, err)
		return false
	case !in:
		return open
	case head != pr.Head.SHA: // the PR as listed is old: the next tick judges the new head
		return false
	}
	return g.leaveQueue(ctx, b, pr)
}

func (g *Governor) parkUnproven(ctx context.Context, b *Bead, pr *PRState, ci CI) {
	b.BackoffUntil = 0
	g.park(ctx, b, nil, pr, g.proofNeeds(ctx, g.cfg.proofGate(b.Repo, ci.Checks), b.Repo, pr))
}

func proofParked(lastErr string) bool {
	return strings.HasPrefix(lastErr, parkProof+" ") || strings.Contains(lastErr, proofRefused+" ")
}

// proofKeepsPark: only a pass ends a park over the gate. Any other park waits only while the gate is red:
// once released, the PR still needs the pass at the merge gate.
func (g *Governor) proofKeepsPark(b *Bead, pr *PRState, ci CI) bool {
	return g.proofRed(b.Repo, ci) || !g.mayQueue(b.Repo, pr, ci) && proofParked(b.LastError)
}

// silence says how the gate ended at the head without a verdict, or "" when it is red.
func (p *E2EProof) silence(ci CI) string {
	if _, red := p.split(ci.HeadFailures); red {
		return ""
	}
	for _, c := range ci.Checks {
		switch {
		case c.Name != p.Check || c.Status == "expected" || c.Conclusion == "success":
		case c.Status != "completed":
			return "has not finished"
		default:
			return "ended as " + c.Conclusion
		}
	}
	return "never reported"
}

func (g *Governor) proofNeeds(ctx context.Context, p *E2EProof, repo string, pr *PRState) string {
	sha, prefix := short(pr.Head.SHA), strings.TrimSpace(p.Prefix)
	ci, err := g.forge.CIState(ctx, repo, pr.Base.Ref, pr.Head.SHA)
	if err == nil && p.passes(ci) {
		reads := "a green E2E run and the proof line"
		if p.configured() {
			reads = fmt.Sprintf("a green run of %s and the %q line", p.Workflow, prefix)
		}
		return fmt.Sprintf("an old failed run of the E2E proof gate %q blocks the merge at %s, though its latest run passes: re-run the old one. The gate reads %s in the PR description, so a code change cannot fix it", p.Check, sha, reads)
	}
	if !p.configured() {
		how := "is red"
		if err == nil {
			how = cmp.Or(p.silence(ci), how)
		}
		return fmt.Sprintf("%s %q holds this PR at %s, and a CI fix round cannot change it: the gate %s at this head, and it needs a green E2E run at this head and the proof line in the PR description. hive-lite's config has no [e2e_proof.%q] entry, so it can neither look for that run nor write that line: add the entry, or do both by hand and re-run the gate", parkProof, p.Check, sha, how, repo)
	}
	need := fmt.Sprintf("it needs a green run of %s at this head, and hive-lite then adds the %q line to the PR description", p.Workflow, prefix)
	if err == nil {
		if how := p.silence(ci); how != "" {
			need = fmt.Sprintf("the gate %s at this head, and it has to run there and pass. It reads a green run of %s and the %q line in the PR description", how, p.Workflow, prefix)
		}
	}
	if runs, err := g.forge.RunsAt(ctx, repo, p.Workflow, pr.Head.SHA); err == nil {
		state := "there is no finished run at this head, and hive-lite did not start one"
		for _, r := range runs {
			if r.Status != "completed" {
				continue
			}
			if r.Conclusion == "success" && r.HTMLURL != "" {
				state = fmt.Sprintf("%s is green at this head: check that the PR description has its %q line, then re-run the gate", r.HTMLURL, prefix)
				break
			}
			state = fmt.Sprintf("the run %s at this head ended as %s", r.HTMLURL, r.Conclusion)
		}
		need += "; " + state
	}
	return fmt.Sprintf("%s %q holds this PR at %s, and a CI fix round cannot change it: %s", parkProof, p.Check, sha, need)
}

func (g *Governor) proofHolds(ctx context.Context, p *E2EProof, repo string, pr *PRState, ci CI) bool {
	switch {
	case ci.State == "failure":
		others, found := p.split(ci.Failed)
		others, _ = g.forge.splitOnBase(ctx, repo, pr.Base.Ref, others)
		return found && len(others) == 0
	case ci.State == "success" && ci.HeadState == "failure" && !g.cfg.requiredChecksOnly(repo):
		others, found := p.split(ci.HeadFailures)
		return found && (len(others) == 0 || len(g.forge.notOnBase(ctx, repo, pr.Base.Ref, others)) == 0)
	}
	return false
}

func (p *E2EProof) markedOverProof(b *Bead, sha string) bool {
	names := refusedChecks(b, sha)
	return len(names) > 0 && !slices.ContainsFunc(names, func(n string) bool { return n != p.Check })
}

func (p *E2EProof) unsettled(ci CI) bool {
	found := false
	for _, c := range ci.Checks {
		if c.Name != p.Check {
			continue
		}
		if c.Status != "completed" || c.Conclusion == "pending" {
			return true
		}
		found = true
	}
	return !found
}

func forgeRefused(err error) bool {
	var he *HTTPError
	return errors.As(err, &he) && he.Status < 500 && he.Status != 408 && he.Status != 429 &&
		!strings.Contains(strings.ToLower(he.Body), "rate limit")
}

func (p *E2EProof) lineRE() *regexp.Regexp {
	return regexp.MustCompile(`(?im)^[ \t]*` + regexp.QuoteMeta(strings.TrimSpace(p.Prefix)) + `[^\r\n]*`)
}

func (p *E2EProof) carry(old, body string) string {
	re := p.lineRE()
	body = strings.TrimSpace(re.ReplaceAllString(body, ""))
	for _, l := range re.FindAllString(old, -1) {
		body += "\n\n" + anyClosingRE.ReplaceAllString(strings.TrimSpace(l), "Refs $1")
	}
	return body
}

// dropped are the proof lines of body that carry does not keep: old has none like them.
func (p *E2EProof) dropped(old, body string) (lines []string) {
	re := p.lineRE()
	kept := map[string]bool{}
	for _, l := range re.FindAllString(old, -1) {
		kept[anyClosingRE.ReplaceAllString(strings.TrimSpace(l), "Refs $1")] = true
	}
	for _, l := range re.FindAllString(body, -1) {
		if l = strings.TrimSpace(l); !kept[anyClosingRE.ReplaceAllString(l, "Refs $1")] {
			lines = append(lines, l)
		}
	}
	return lines
}

// asksForLine says whether a direction has a proof line that a rewrite of the PR's description would drop. A list
// or quote mark, or a code mark, may stand before it. A prefix that the code mark closes again, with no URL after
// it, is prose about the line. Only a whole line of the description with something after the prefix is kept.
func (p *E2EProof) asksForLine(direction, description string) bool {
	prefix := strings.TrimSpace(p.Prefix)
	re := regexp.MustCompile("(?im)^[ \t]*(?:(?:[-*+>]|[0-9]+[.)])[ \t]+)*([`\"']*)(" + regexp.QuoteMeta(prefix) + "([^\r\n]*))")
	return slices.ContainsFunc(re.FindAllStringSubmatch(direction, -1), func(m []string) bool {
		closing := []byte(m[1])
		slices.Reverse(closing)
		rest := strings.TrimSpace(m[3])
		if len(closing) > 0 && rest != "" && rest[0] == closing[0] && !strings.HasPrefix(strings.TrimLeft(rest, " \t`\"'<["), "http") {
			return false
		}
		line := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(m[2]), string(closing)))
		return strings.EqualFold(line, prefix) || len(p.dropped(description, line)) > 0
	})
}

var errProofLine = errors.New("DIRECT refused over a proof line")

// proofLineRefusal tells the decider why its direction cannot be carried out, and what can.
func (p *E2EProof) proofLineRefusal(b *Bead, pr *PRState) string {
	prefix := strings.TrimSpace(p.Prefix)
	run := "no PR is open, so there is no head to prove yet"
	rulings := "DIRECT the other work, with the gate only in prose, WAIT_UNTIL or ESCALATE"
	switch {
	case pr == nil:
	case b.RunsUsed >= maxRuns || b.RunsTotal >= maxRunAttempts:
		run = "no RUNs remain"
	case pr.Head.Repo != nil && strings.EqualFold(pr.Head.Repo.FullName, b.Repo):
		run = ""
		rulings = fmt.Sprintf("RUN %s on the PR's head branch %q (\"dispatch\": true) while RUNs remain, %s", p.Workflow, pr.Head.Ref, rulings)
	default:
		run = "the PR's head branch is in a fork, so no RUN can be dispatched on it"
	}
	if run != "" {
		run = " Here " + run + "."
	}
	return fmt.Sprintf("the direction has a line that starts with %q, and neither an agent nor a ruling can write the proof line: hive-lite removes it from their text. hive-lite adds it itself, from a green run of %s at the PR's current head; an older run does not count.%s Rule again without that line: %s",
		prefix, p.Workflow, run, rulings)
}

const proofLineRule = `
## The proof line
Neither an agent nor a ruling can write the proof line: never put a line that starts with %q in "direction".
hive-lite removes such a line from an agent's text. It adds the line itself,
from a green run of %s at the PR's current head; an older run does not count. When that run is what is missing, RUN %[2]s on the PR's head branch
while RUNs remain. Mentioning the gate or the line in prose is fine.
`

func (p *E2EProof) body(old string, green []string) string {
	prefix := strings.TrimSpace(p.Prefix)
	want := prefix + " " + green[0]
	re := p.lineRE()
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

func (g *Governor) e2eProof(ctx context.Context, b *Bead, pr *PRState) proofState {
	p := g.cfg.e2eProof(b.Repo)
	if p == nil || pr == nil || g.cfg.mode() == "advisory" || g.roles.headLags(b.ID, pr.Head.SHA) {
		return proofNone
	}
	failed := func(what string, err error) proofState {
		log.Printf("%s: PR #%d: E2E proof: %s: %v", b.ID, pr.Number, what, err)
		if forgeRefused(err) {
			return proofNone
		}
		return proofRunning
	}
	ci, err := g.forge.CIState(ctx, b.Repo, pr.Base.Ref, pr.Head.SHA)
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
		old, _, err := g.refusedCheckRuns(ctx, b.Repo, pr.Head.SHA, []string{p.Check})
		if err != nil {
			return failed("reading the check's runs", err)
		}
		if len(old) > 0 {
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
			tested = true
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
		return proofNone
	}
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
		b.LastError = ""
	}
	return proofAdded
}

func (g *Governor) awaitProof(ctx context.Context, b *Bead, pr *PRState, st proofState) bool {
	switch st {
	case proofRunning:
	case proofMissing:
		p := g.cfg.e2eProof(b.Repo)
		if !p.Dispatch || pr.Head.Repo == nil || !strings.EqualFold(pr.Head.Repo.FullName, b.Repo) {
			return false
		}
		why, err := g.dispatchProof(ctx, b.Repo, pr, p)
		switch {
		case why != "" || forgeRefused(err):
			log.Printf("%s: PR #%d: E2E proof: %s is not dispatched: %s", b.ID, pr.Number, p.Workflow, cmp.Or(why, fmt.Sprint(err)))
			return false
		case err != nil:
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
	now, err := g.forge.GetPR(ctx, repo, pr.Number)
	if err != nil {
		return "", err
	}
	if now.State != "open" || now.Head.SHA != pr.Head.SHA {
		return "", errors.New("the PR changed meanwhile")
	}
	return "", g.forge.Dispatch(ctx, "", repo, spec)
}

func proofWaitMark(sha string) string { return "waiting for the E2E proof @" + sha }

func awaitsProof(b *Bead, sha string) bool { return b.LastError == proofWaitMark(sha) }
