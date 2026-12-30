package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"
)

// A shared failure that is still red after its re-run is most likely no PR's
// own, such as a new advisory. It is tracked in one issue for the repository,
// and the PRs that fail it wait for that issue instead of each getting a worker.

// collectsOnly tells whether c only reports that another job failed: its log has
// no line but wrappers, and it ran in the same workflow run as a shared job
// behind it.
func (g *Governor) collectsOnly(ctx context.Context, repo string, c CheckRun, behind []CheckRun, shared []sharedFailure) bool {
	prefix := g.cfg.PaC().Prefix
	run, _, _ := rerunTargets([]CheckRun{c}, prefix)
	if len(run) != 1 || !isEvidence(c) || !slices.ContainsFunc(behind, func(j CheckRun) bool {
		ids, _, _ := rerunTargets([]CheckRun{j}, prefix)
		return slices.Equal(ids, run) && isShared(shared, j.Name)
	}) {
		return false
	}
	wrapped := false
	for _, l := range strings.Split(g.forge.CheckLogTail(ctx, repo, c, signedLog), "\n") {
		l = plainLine(l)
		switch {
		case strings.Contains(l, "Process completed with exit code") || wrapperLineRE.MatchString(l):
			wrapped = true
		case marksFailure(l) || strings.HasPrefix(l, "##[error]") || strings.HasPrefix(l, "[failure]"):
			return false
		}
	}
	return wrapped
}

func isShared(shared []sharedFailure, check string) bool {
	return slices.ContainsFunc(shared, func(s sharedFailure) bool { return s.Check == check })
}

// sharedCause picks the failure to track: a job behind a gate before the gate,
// and the same one for every PR.
func sharedCause(shared []sharedFailure, behind []CheckRun) sharedFailure {
	rank := func(s sharedFailure) int {
		if slices.ContainsFunc(behind, func(c CheckRun) bool { return c.Name == s.Check }) {
			return 0
		}
		return 1
	}
	return slices.MinFunc(shared, func(a, b sharedFailure) int {
		if d := rank(a) - rank(b); d != 0 {
			return d
		}
		return strings.Compare(a.Check, b.Check)
	})
}

// trackSharedFailure makes the item wait for the issue that tracks the shared
// cause. nil lets the fix round go ahead: for the item that fixes such a cause,
// and once an item's wait for this cause has ended.
func (s *itemStep) trackSharedFailure(ctx context.Context, shared []sharedFailure, behind []CheckRun) *outcome {
	g, b, pr := s.g, s.b, s.pr
	if g.cfg.mode() == "advisory" || strings.Contains(s.issue.Body, mainBreakageIssueMarker) {
		return nil
	}
	cause := sharedCause(shared, behind)
	retry := func(err error) *outcome {
		log.Printf("%s: PR #%d: track the shared failure: %v", b.ID, pr.Number, err)
		b.BackoffUntil = time.Now().Add(time.Minute).Unix()
		return rest()
	}
	n, err := g.store.trackedFailure(b.Repo, pr.Number, cause)
	if err != nil {
		return retry(err)
	}
	if n > 0 {
		is, err := g.forge.GetIssue(ctx, b.Repo, n)
		if isNotFound(err) || err == nil && is.State == "closed" {
			return nil
		}
		if err != nil {
			return retry(err)
		}
	} else if n, err = g.sharedFailureIssue(ctx, b, pr, cause); err != nil {
		return retry(err)
	}
	if err := g.store.trackFailure(b.Repo, pr.Number, cause, n); err != nil {
		return retry(err)
	}
	log.Printf("%s: PR #%d: a shared failure is red after its re-run: waiting for issue #%d: %s", b.ID, pr.Number, n, peersNote(shared))
	g.parkOnIssue(ctx, b, s.issue, n,
		fmt.Sprintf("waiting for shared CI failure issue #%d to close", n),
		fmt.Sprintf("Other PRs fail CI in the same way, also after a re-run. The failure is tracked in issue #%d; this item waits for it to close.", n))
	return rest()
}

func (g *Governor) sharedFailureIssue(ctx context.Context, b *Bead, pr *PRState, cause sharedFailure) (int, error) {
	sum := sha256.Sum256([]byte(strings.ToLower(b.Repo) + "\x00" + pr.Base.Ref + "\x00" + cause.Check + "\x00" + cause.Signature))
	fp := "shared-failure-" + hex.EncodeToString(sum[:])
	// The main-breakage marker also keeps this issue's own PR from waiting.
	marker := mainBreakageIssueMarker + fp + " -->"
	name := strings.ReplaceAll(inUntrusted(cause.Check), "@", "@\u200b")
	title := trunc(fmt.Sprintf("Shared CI failure on %s: %s", b.Repo, strings.Join(strings.Fields(name), " ")), 200)
	var body strings.Builder
	fmt.Fprintf(&body, "Check %s fails with the same signature on PRs into %s that share no changed file, and stayed red after a re-run, so the cause is likely outside those PRs. Fix the cause here; hive-lite resumes the waiting items when this issue closes.\n\nFailure signature: `%s`\n\nPRs seen failing:\n",
		codeSpan(cause.Check), codeSpan(pr.Base.Ref), cause.Signature[:16])
	for _, n := range append([]int{pr.Number}, cause.PRs...) {
		fmt.Fprintf(&body, "- #%d\n", n)
	}
	fmt.Fprintf(&body, "\n%s", marker)
	return g.trackingIssue(ctx, b.Repo, fp, marker, title, body.String(), false, b.Issue)
}

// freshCI ends a wait for a shared failure: the old results say nothing now.
// It merges the base in when the PR is behind it, and else re-runs the red
// checks once. It tells whether fresh CI is on its way.
func (g *Governor) freshCI(ctx context.Context, b *Bead, pr *PRState) bool {
	sha := pr.Head.SHA
	if rerunTried(b, sha) {
		b.CIHandledSHA = ""
	}
	if b.StuckMark == rerunMark(sha) {
		b.StuckMark = ""
	}
	// A conflict is left to the steps that resolve it.
	if updated, err := g.updateStale(ctx, b, pr, nil); err != nil || updated {
		return updated
	}
	ci, err := g.forge.CIState(ctx, b.Repo, pr.Base.Ref, sha)
	if err != nil {
		return false
	}
	red, _ := g.cfg.proofGate(b.Repo, ci.HeadFailures).split(ci.HeadFailures)
	ids, pipelines, cannot := rerunTargets(red, g.cfg.PaC().Prefix)
	if cannot != "" {
		log.Printf("%s: PR #%d: no fresh run: %s", b.ID, pr.Number, cannot)
		return false
	}
	if _, dispatched, err := g.forge.runStates(ctx, b.Repo, ids); err != nil || dispatched {
		return false
	}
	rerun := false
	for _, id := range ids {
		rerun = g.rerunRuns(ctx, b, pr, []int64{id}, "the shared failure's issue closed") || rerun
	}
	if len(pipelines) > 0 {
		rerun = g.retestPaC(ctx, b, pr, pipelines, "the shared failure's issue closed") || rerun
	}
	if rerun {
		b.BackoffUntil = time.Now().Add(time.Minute).Unix()
	}
	return rerun
}

// trackedFailure is the issue the PR waited on for this cause, or 0.
func (s *Store) trackedFailure(repo string, pr int, cause sharedFailure) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COALESCE(MAX(issue), 0) FROM failure_tracked WHERE repo = ? AND pr = ? AND check_name = ? AND signature = ?`,
		repo, pr, cause.Check, cause.Signature).Scan(&n)
	return n, err
}

func (s *Store) trackFailure(repo string, pr int, cause sharedFailure, issue int) error {
	_, err := s.db.Exec(`INSERT OR REPLACE INTO failure_tracked (repo, pr, check_name, signature, issue) VALUES (?, ?, ?, ?, ?)`,
		repo, pr, cause.Check, cause.Signature, issue)
	return err
}

// tracksFailureIn tells whether the issue the PR waited on tracks a shared failure.
func (s *Store) tracksFailureIn(repo string, pr, issue int) bool {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM failure_tracked WHERE repo = ? AND pr = ? AND issue = ?`, repo, pr, issue).Scan(&n)
	return err == nil && n > 0
}
