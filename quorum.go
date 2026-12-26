package main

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

func (c *Config) quorumN() int {
	return max(c.Governor.GuardedReviews, 0)
}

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

func pathsFor(entries []string, repo string) []string {
	var out []string
	for _, e := range entries {
		if r, path, ok := strings.Cut(e, ":"); ok && strings.EqualFold(r, repo) {
			out = append(out, path)
		}
	}
	return out
}

type gateState struct {
	hit       string
	ownerOnly bool
	touched   bool
	findings  []string
}

func (s gateState) quorum(n int) bool {
	return n > 0 && !s.ownerOnly && (s.hit != "" || len(s.findings) > 0)
}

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

func (r *Roles) gate(ctx context.Context, repo string, pr *PRState) (gateState, error) {
	var s gateState
	var err error
	if s.hit, s.ownerOnly, err = guardedHit(ctx, r.cfg, r.forge, repo, pr); err != nil {
		return s, err
	}
	s.touched, s.findings, err = r.WorkflowGate(ctx, repo, pr)
	return s, err
}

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
		for _, c := range pool {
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
			r.store.VoidRun(runID)
			res.Err = fmt.Errorf("no valid verdict (%s)", res.Status)
		}
		if res.Err != nil {
			failed[name] = true
			errs = append(errs, name+": "+res.Err.Error())
			limited = limited && errors.Is(res.Err, errLimit)
			continue
		}
		r.store.ReviewedRun(runID, sha)
		key := name
		if runs[name] > 0 {
			key = fmt.Sprintf("%s#%d", name, runs[name]+1)
		}
		if err := r.reportStep(ctx, b, byReviewer, key, pr, v.OwnerStep); err != nil {
			return err
		}
		needs := v.settle(pr)
		body := formatVerdict(v, name)
		log.Printf("%s: quorum reviewer %s (%s): %s", b.ID, name, fam, v.Verdict)
		if v.Verdict != "APPROVE" {
			_ = r.store.ClearApprovals(b.ID, sha)
			// "rerun" and "proof" start no fix round: a re-run of CI or the decider
			// answers them. "metadata" starts one, for the PR's text.
			if m := b.ruling(pr.Number); m != nil && (needs == "" || v.Needs == "metadata") {
				m.Refusals++
				b.setRuling(m)
			}
			b.ReviewSHA, b.Verdict, b.VerdictBody, b.ReviewNeeds = sha, v.Verdict, body, needs
			r.store.VerdictRecorded(b.ID)
			if r.cfg.Governor.PostReviews == "all" {
				if err := r.forge.PostReview(ctx, runID, b.Repo, pr.Number, sha, body); err == nil {
					b.PostedReviewSHA = sha
				}
			}
			return nil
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
	if m := b.ruling(pr.Number); m != nil {
		m.Refusals = 0
		b.setRuling(m)
	}
	r.store.VerdictRecorded(b.ID)
	if err := r.forge.PostReview(ctx, "", b.Repo, pr.Number, sha, body); err != nil {
		log.Printf("%s: post review: %v", b.ID, err)
	} else {
		b.PostedReviewSHA = sha
	}
	return nil
}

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

func approvalAgent(row string) string {
	name, _, _ := strings.Cut(row, "#")
	return name
}

const deciderAgent = "decider"

func deciderMerged(st *Store, b *Bead, sha string) bool {
	as, _ := st.Approvals(b.ID, sha)
	for _, a := range as {
		if a.Agent == deciderAgent {
			return true
		}
	}
	return false
}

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

func quorumParked(lastErr string) bool {
	return strings.Contains(lastErr, "changes the guarded path") || strings.Contains(lastErr, "MERGE refused: workflow safety check")
}

// quorumDeadlock hands an item to an operator, not to a third fix round, when its
// quorum keeps refusing what the decider ruled to merge. It reports whether that
// was due. The count stands until the item is parked, so that an escalation which
// did not park it (a bundle that did not split) is tried again.
func (g *Governor) quorumDeadlock(ctx context.Context, b *Bead, pr *PRState) bool {
	m := b.ruling(pr.Number)
	if m == nil || m.Refusals < maxMergeRefusals {
		return false
	}
	why := fmt.Sprintf("%s on %s: a person decides between the two", quorumDeadlockWhy, short(pr.Head.SHA))
	g.escalateWith(ctx, b, whoOperator, why, nil, false)
	if b.Stage == StNeedsHuman {
		m.Refusals = 0
		b.setRuling(m)
	}
	return true
}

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
	if _, err := keepIfMerged(ctx, g.forge, b); err != nil {
		log.Printf("%s: stays parked: %v", b.ID, err)
		return false
	}
	if err := g.unlabel(ctx, "", b, is); err != nil {
		return false
	}
	log.Printf("%s: parked guarded PR #%d goes to its review quorum", b.ID, pr.Number)
	b.Retries, b.Escalated, b.LastError, b.BackoffUntil, b.Decisions, b.DecideWhy, b.RunsUsed, b.MalformedNoChange = 0, false, "", 0, 0, "", 0, 0
	b.Stage = StPROpen
	b.reviewAgain()
	g.status(ctx, "", b, fmt.Sprintf(
		"🐝 hive-lite: guarded PRs now merge by review quorum, so this PR goes back into the pipeline: %d independent reviews of %s, then the decider rules.", n, short(pr.Head.SHA)), "")
	g.queue(ctx, b, "", false)
	return true
}
