package main

// Review quorum for guarded PRs (James, 2026-12-20: "These guarded merges
// should totally be hive-mergeable with enough reviews"). A PR that changes
// a guarded path (governor.guarded_paths), or that the workflow safety check
// flags (workflows.go), used to wait for a person. It now merges once all of
// these hold on its exact head:
//
//   - CI is green;
//   - governor.guarded_reviews independent reviews approve it, each told what is guarded and why, and asked to check for weakened
//     guardrails, exposed secrets and new permissions (and, for a workflow
//     change, to weigh each of the safety check's findings);
//   - the decider rules MERGE.
//
// Paths in governor.guarded_paths_owner_only still wait for a person.
// Reviews need not come from distinct model families (James, 2026-12-21:
// "we dont need 2 model family reviews just 2 review it can be repeat
// models. since llms are non deterministic"): a new family is preferred while
// one is free, and a repeat run of the same model fills the rest.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"
)

// quorumN is how many approvals a guarded PR needs, or 0
// when the quorum is off (a person merges guarded PRs).
func (c *Config) quorumN() int {
	return max(c.Governor.GuardedReviews, 0)
}

// agentFamily is the agent's model family: its family setting, else a guess
// from its name, model, command and provider. "" when it cannot be told:
// such an agent does not count toward a quorum.
func agentFamily(a *Agent) string {
	if a == nil {
		return ""
	}
	if a.Family != "" {
		return strings.ToLower(strings.TrimSpace(a.Family))
	}
	s := strings.ToLower(a.Name + " " + a.Model + " " + strings.Join(a.Cmd, " "))
	has := func(words ...string) bool {
		for _, w := range words {
			if strings.Contains(s, w) {
				return true
			}
		}
		return false
	}
	p := strings.ToLower(a.Provider)
	switch {
	case has("gemini") || p == "google" || p == "gemini":
		return "gemini"
	case has("codex", "gpt-", "openai") || p == "openai":
		return "openai"
	case has("muse", "llama") || p == "meta":
		return "meta"
	case has("ergo", "nova") || p == "amazon":
		return "amazon"
	case has("claude", "opus", "sonnet", "haiku") || a.Backend == "claude" || strings.HasPrefix(p, "anthropic"):
		return "claude"
	}
	return ""
}

// pathsFor are the path prefixes of "owner/repo:path" entries for repo.
func pathsFor(entries []string, repo string) []string {
	var out []string
	for _, e := range entries {
		if r, path, ok := strings.Cut(e, ":"); ok && strings.EqualFold(r, repo) {
			out = append(out, path)
		}
	}
	return out
}

// gateState is what a PR's head needs before hive-lite may merge it.
type gateState struct {
	hit       string   // the first guarded file it changes, or ""
	ownerOnly bool     // hit is an owner-only path: only a person merges
	touched   bool     // it changes workflow files
	findings  []string // the workflow safety check's findings
}

// quorum: the PR merges only by review quorum (n > 0) or by a person.
func (s gateState) quorum(n int) bool {
	return n > 0 && !s.ownerOnly && (s.hit != "" || len(s.findings) > 0)
}

// guardedHit names the first guarded file a PR changes (an owner-only one
// before any other), or "".
func guardedHit(ctx context.Context, cfg *Config, forge *Forge, repo string, pr *PRState) (hit string, ownerOnly bool, err error) {
	owner := pathsFor(cfg.Governor.GuardedPathsOwnerOnly, repo)
	guarded := pathsFor(cfg.Governor.GuardedPaths, repo)
	if len(owner) == 0 && len(guarded) == 0 {
		return "", false, nil
	}
	files, err := forge.PRFiles(ctx, repo, pr.Number)
	if err != nil {
		return "", false, err
	}
	for _, f := range files {
		for _, p := range owner {
			if strings.HasPrefix(f, p) {
				return f, true, nil
			}
		}
	}
	for _, f := range files {
		for _, p := range guarded {
			if strings.HasPrefix(f, p) {
				return f, false, nil
			}
		}
	}
	return "", false, nil
}

// gate reads both merge gates for a PR's head: guarded paths and the
// workflow safety check.
func (r *Roles) gate(ctx context.Context, repo string, pr *PRState) (gateState, error) {
	var s gateState
	var err error
	if s.hit, s.ownerOnly, err = guardedHit(ctx, r.cfg, r.forge, repo, pr); err != nil {
		return s, err
	}
	s.touched, s.findings, err = r.WorkflowGate(ctx, repo, pr)
	return s, err
}

// quorumBrief tells a quorum reviewer what is guarded, why, and what to
// check for.
func quorumBrief(repo string, s gateState, n int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "\n## This PR needs a review quorum: you are one of %d reviewers\n", n)
	if s.hit != "" {
		fmt.Fprintf(&b, "It changes %s, a guarded path of %s. The owner guards these paths because they are the\n"+
			"hive's guardrails: the code that sandboxes agents, holds or passes credentials, decides what\n"+
			"merges or publishes, and checks workflow changes. A bug or a loosened rule there weakens the\n"+
			"controls on every agent, so a person used to merge every such change.\n", s.hit, repo)
	}
	if s.touched {
		b.WriteString("It changes CI workflows (.github/workflows/ or .github/actions/).\n")
	}
	if len(s.findings) > 0 {
		b.WriteString("hive-lite's workflow safety check flagged it:\n")
		for _, f := range s.findings {
			b.WriteString("- " + f + "\n")
		}
		b.WriteString("Approve only if the issue needs each of these and it is as narrow as it can be (one job,\n" +
			"not the whole workflow; never with code or text from a fork under that token or secret).\n")
	}
	fmt.Fprintf(&b, "hive-lite merges it without a person only if %d independent reviews approve\n"+
		"this exact head, CI is green, and the decider rules MERGE. Besides the usual review, check\n"+
		"specifically for, and say in your summary what you found on each:\n"+
		"- weakened guardrails: a check, limit, denial, sandbox, allowlist or gate removed, loosened,\n"+
		"  bypassable, or failing open; a test of one deleted or weakened;\n"+
		"- secrets exposure: a token, key or credential that reaches an agent, a log, a comment, an\n"+
		"  artifact, a fork's code, or a place it did not reach before;\n"+
		"- new permissions: broader token scopes, write access, new secrets, triggers such as\n"+
		"  pull_request_target or workflow_run, or a new path for an agent to act outside its sandbox.\n"+
		"Request changes for any of these the issue does not clearly need.\n", n)
	return b.String()
}

// quorumReview runs independent reviews of a guarded PR's head until n
// approve it or one asks for changes, preferring a family that has not
// reviewed it yet and otherwise repeating a model (each run is its own
// approval). Approvals are kept per head, so a run cut short resumes where
// it stopped. With no reviewer free, it waits (errLimit).
func (r *Roles) quorumReview(ctx context.Context, b *Bead, pr *PRState, dir, prompt string, n int) error {
	sha := pr.Head.SHA
	have, err := r.store.Approvals(b.ID, sha)
	if err != nil {
		return err
	}
	fams := map[string]bool{}
	got := 0
	runs := map[string]int{}
	for _, a := range have {
		if a.Family != "" {
			fams[a.Family] = true
			got++
			runs[approvalAgent(a.Agent)]++
		}
	}
	pool := r.order("reviewer", r.cfg.Roles.Reviewer)
	for _, name := range r.order("decider", r.cfg.Roles.Decider) {
		if !slices.Contains(pool, name) {
			pool = append(pool, name)
		}
	}
	var bodies []string
	failed := map[string]bool{}
	var errs []string
	limited := true
	for got < n {
		name := ""
		usable := func(c string) bool {
			return c != b.AuthorAgent && !failed[c] && agentFamily(r.cfg.Agents[c]) != "" && !r.cooling(c) && runs[c] < n
		}
		for _, c := range pool { // a family that has not reviewed this head first
			if usable(c) && !fams[agentFamily(r.cfg.Agents[c])] {
				name = c
				break
			}
		}
		for _, c := range pool {
			if name == "" && usable(c) {
				name = c
			}
		}
		if name == "" {
			break
		}
		fam := agentFamily(r.cfg.Agents[name])
		res, runID := r.step(ctx, b, "reviewer", r.cfg.Agents[name], dir, prompt, reviewerSchema)
		var v verdict
		if res.Err == nil && (res.Status != "succeeded" || json.Unmarshal(res.Answer, &v) != nil || v.void()) {
			res.Err = fmt.Errorf("no valid verdict (%s)", res.Status)
		}
		if res.Err != nil {
			failed[name] = true
			errs = append(errs, name+": "+res.Err.Error())
			limited = limited && errors.Is(res.Err, errLimit)
			continue
		}
		needs := v.settle(pr)
		body := formatVerdict(v, name)
		log.Printf("%s: quorum reviewer %s (%s): %s", b.ID, name, fam, v.Verdict)
		if v.Verdict != "APPROVE" {
			// the quorum starts over on this head: n fresh approvals or none
			_ = r.store.ClearApprovals(b.ID, sha)
			b.ReviewSHA, b.Verdict, b.VerdictBody, b.ReviewNeeds = sha, v.Verdict, body, needs
			if r.cfg.Governor.PostReviews == "all" {
				if err := r.forge.PostReview(ctx, runID, b.Repo, pr.Number, sha, body); err == nil {
					b.PostedReviewSHA = sha
				}
			}
			return nil
		}
		key := name
		if runs[name] > 0 {
			key = fmt.Sprintf("%s#%d", name, runs[name]+1)
		}
		if err := r.store.AddApproval(b.ID, sha, key, fam); err != nil {
			return err
		}
		runs[name]++
		got++
		fams[fam] = true
		bodies = append(bodies, body)
	}
	if got < n {
		var fl []string
		for f := range fams {
			fl = append(fl, f)
		}
		slices.Sort(fl)
		why := fmt.Sprintf("review quorum: %d of %d approvals on %s (have: %s); waiting for a free reviewer",
			got, n, short(sha), strings.Join(fl, ", "))
		if len(errs) > 0 && !limited {
			return errors.New(why + ": " + strings.Join(errs, "; "))
		}
		if len(errs) > 0 {
			why += ": " + strings.Join(errs, "; ")
		}
		return fmt.Errorf("%w: %s", errLimit, why)
	}
	var fl []string
	all, _ := r.store.Approvals(b.ID, sha)
	for _, a := range all {
		if a.Family != "" {
			fl = append(fl, fmt.Sprintf("`%s` (%s)", a.Agent, a.Family))
		}
	}
	body := fmt.Sprintf("🔐 **hive-lite review quorum: APPROVE** — %d independent reviews approved this head: %s. It merges once CI is green and the decider rules MERGE.",
		len(fl), strings.Join(fl, ", "))
	if len(bodies) > 0 {
		body += "\n\n---\n" + strings.Join(bodies, "\n\n---\n")
	}
	b.ReviewSHA, b.Verdict, b.VerdictBody = sha, "APPROVE", body
	if err := r.forge.PostReview(ctx, "", b.Repo, pr.Number, sha, body); err != nil {
		log.Printf("%s: post review: %v", b.ID, err)
	} else {
		b.PostedReviewSHA = sha
	}
	return nil
}

// quorumMet: n reviews approved sha (a repeated model counts once per run).
func quorumMet(st *Store, b *Bead, sha string, n int) bool {
	as, err := st.Approvals(b.ID, sha)
	if err != nil || n <= 0 {
		return false
	}
	got := 0
	for _, a := range as {
		if a.Family != "" && a.Agent != deciderAgent {
			got++
		}
	}
	return got >= n
}

// approvalAgent is the agent behind an approvals row: a repeat run of one
// model is stored as "name#2", "name#3", ...
func approvalAgent(row string) string {
	name, _, _ := strings.Cut(row, "#")
	return name
}

// deciderAgent is the approvals row of a decider's MERGE ruling.
const deciderAgent = "decider"

// draftRulingAgent is the approvals row of a MERGE ruling on a draft that is
// not marked ready yet; draftKeepOpenAgent is one with keep_issue_open. They
// have no family, so they are no quorum approval.
const (
	draftRulingAgent   = "decider-draft"
	draftKeepOpenAgent = "decider-draft-keep-open"
)

// draftRuled: a MERGE ruling on the draft at sha still waits to be carried
// out, and whether the issue stays open after it.
func draftRuled(st *Store, b *Bead, sha string) (ruled, keepOpen bool) {
	keepOpen = approvedBy(st, b, sha, draftKeepOpenAgent)
	return keepOpen || approvedBy(st, b, sha, draftRulingAgent), keepOpen
}

// deciderMerged: the decider ruled MERGE on sha.
func deciderMerged(st *Store, b *Bead, sha string) bool { return approvedBy(st, b, sha, deciderAgent) }

func approvedBy(st *Store, b *Bead, sha, agent string) bool {
	as, _ := st.Approvals(b.ID, sha)
	for _, a := range as {
		if a.Agent == agent {
			return true
		}
	}
	return false
}

// quorumWhy is what the decider is asked about a guarded PR the quorum approved.
func quorumWhy(pr *PRState, s gateState, n int) string {
	what := "is flagged by the workflow safety check: " + strings.Join(s.findings, "; ")
	if s.hit != "" {
		what = "changes the guarded path " + s.hit
		if len(s.findings) > 0 {
			what += " and is flagged by the workflow safety check: " + strings.Join(s.findings, "; ")
		}
	}
	return fmt.Sprintf("PR #%d %s. %d independent reviews approved its head (%s), told what is guarded and asked to check for weakened guardrails, exposed secrets and new permissions. "+
		"Rule MERGE if CI is green, the issue's done-when needs the change and the reviews found nothing of the kind: hive-lite then merges it without a person. "+
		"If the done-when does not need the guarded change, DIRECT the worker to drop it; ESCALATE only for one of (a)-(g)",
		pr.Number, what, n, short(pr.Head.SHA))
}

// quorumParked: an escalation that only a guarded path or the workflow
// safety check caused, from before the quorum or with it off.
func quorumParked(lastErr string) bool {
	return strings.Contains(lastErr, "changes the guarded path") || strings.Contains(lastErr, "MERGE refused: workflow safety check")
}

// unparkForQuorum puts a PR parked by quorumParked back into the pipeline
// when a review quorum can merge it now: not an owner-only path, and the
// quorum on. It checks at most every gateRecheck.
func (g *Governor) unparkForQuorum(ctx context.Context, b *Bead, is *Issue, pr *PRState) bool {
	n := g.cfg.quorumN()
	if n == 0 || time.Now().Unix() < b.BackoffUntil {
		return false
	}
	b.BackoffUntil = time.Now().Add(gateRecheck).Unix()
	gs, err := g.roles.gate(ctx, b.Repo, pr)
	if err != nil || !gs.quorum(n) {
		return false
	}
	if err := g.unlabel(ctx, "", b, is); err != nil {
		return false
	}
	log.Printf("%s: parked guarded PR #%d goes to its review quorum", b.ID, pr.Number)
	b.Retries, b.Escalated, b.LastError, b.BackoffUntil, b.Decisions, b.DecideWhy, b.RunsUsed, b.MalformedNoChange = 0, false, "", 0, 0, "", 0, 0
	b.Stage, b.Verdict, b.ReviewSHA = StPROpen, "", ""
	g.status(ctx, "", b, fmt.Sprintf(
		"🐝 hive-lite: guarded PRs now merge by review quorum, so this PR goes back into the pipeline: %d independent reviews of %s, then the decider rules.", n, short(pr.Head.SHA)), "")
	g.queue(ctx, b, "", false)
	return true
}
