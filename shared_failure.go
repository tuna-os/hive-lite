package main

import (
	"context"
	"fmt"
	"log"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
)

// sharedFailure is a failed check that other open PRs fail in the same way.
type sharedFailure struct {
	Check string
	PRs   []int
}

// maxSharedPeers bounds how many other PRs are named for one check.
const maxSharedPeers = 5

var digitsRE = regexp.MustCompile(`\d+`)

// failureSignature signs the lines of a check's log that mark a failure. The
// rest of a log names its own PR, and its timings differ from run to run.
func (g *Governor) failureSignature(ctx context.Context, repo string, c CheckRun) string {
	text := strings.TrimSpace(g.forge.CheckLog(ctx, repo, c))
	if text == "" {
		text = strings.TrimSpace(c.Output.Summary)
	}
	var lines []string
	for _, l := range strings.Split(text, "\n") {
		// Every failed step of GitHub Actions ends with this line.
		l = plainLine(l)
		marked := marksFailure(l) || strings.HasPrefix(l, "##[error]") || strings.HasPrefix(l, "[failure]")
		if !marked || strings.Contains(l, "Process completed with exit code") {
			continue
		}
		l = mainBreakageDateTime.ReplaceAllString(strings.ToLower(l), "<time>")
		l = digitsRE.ReplaceAllString(mainBreakageSHA.ReplaceAllString(l, "<sha>"), "<n>")
		if !slices.Contains(lines, l) {
			lines = append(lines, l)
		}
	}
	if len(lines) == 0 {
		return mainBreakageTextSignature(text)
	}
	return mainBreakageTextSignature(strings.Join(lines, "\n"))
}

// sharedFailures finds the failed checks that another open PR into the same base,
// with no changed file in common with this one, fails with the same signature.
// What cannot be read is not shared.
func (g *Governor) sharedFailures(ctx context.Context, b *Bead, pr *PRState, failed []CheckRun) []sharedFailure {
	_, all, err := g.forge.OpenPRs(ctx, b.Repo)
	if err != nil {
		return nil
	}
	own, err := g.forge.PRFiles(ctx, b.Repo, pr.Number)
	if err != nil || len(own) == 0 {
		return nil
	}
	found := make([]sharedFailure, len(failed))
	sigs := make([]string, len(failed))
	for _, n := range slices.Sorted(maps.Keys(all)) {
		peer := all[n]
		if n == pr.Number || peer.Base.Ref != pr.Base.Ref || peer.Head.SHA == pr.Head.SHA {
			continue
		}
		runs, err := g.forge.CheckRuns(ctx, b.Repo, peer.Head.SHA)
		if err != nil {
			continue
		}
		var files []string
		for _, r := range latestRuns(runs) {
			i := slices.IndexFunc(failed, func(c CheckRun) bool { return c.Name == r.Name })
			if i < 0 || r.Conclusion != "failure" || len(found[i].PRs) >= maxSharedPeers {
				continue
			}
			if files == nil {
				if files, err = g.forge.PRFiles(ctx, b.Repo, n); err != nil || len(files) == 0 ||
					slices.ContainsFunc(files, func(f string) bool { return slices.Contains(own, f) }) {
					break
				}
			}
			if sigs[i] == "" {
				sigs[i] = g.failureSignature(ctx, b.Repo, failed[i])
			}
			if sigs[i] != "" && g.failureSignature(ctx, b.Repo, r) == sigs[i] {
				found[i].Check = r.Name
				found[i].PRs = append(found[i].PRs, n)
			}
		}
	}
	return slices.DeleteFunc(found, func(s sharedFailure) bool { return len(s.PRs) == 0 })
}

// peersNote names the other PRs for each shared check. Check names are untrusted.
func peersNote(shared []sharedFailure) string {
	var out []string
	for _, s := range shared {
		prs := make([]string, len(s.PRs))
		for i, n := range s.PRs {
			prs[i] = fmt.Sprintf("PR #%d", n)
		}
		out = append(out, fmt.Sprintf("%s also fails on %s", checkName(s.Check), strings.Join(prs, ", ")))
	}
	return strings.Join(out, "; ")
}

// retrySharedFailure holds back the fix round of a failure that other PRs share:
// the PR may not have caused it. It re-runs the checks once per head, and asks
// the decider when they cannot be re-run. nil lets the fix round go ahead.
func (s *itemStep) retrySharedFailure(ctx context.Context, failed []CheckRun, shared []sharedFailure) *outcome {
	g, b, pr := s.g, s.b, s.pr
	sha := pr.Head.SHA
	if len(shared) == 0 || rerunTried(b, sha) || b.StuckMark == rerunMark(sha) || g.prsOwnFailure(ctx, b, pr, failed) {
		return nil
	}
	note := peersNote(shared)
	ids, pipelines, cannot := rerunTargets(failed, g.cfg.PaC().Prefix)
	if cannot == "" {
		// GitHub refuses to re-run the jobs of a run that still goes.
		for _, id := range ids {
			if run, err := g.forge.Run(ctx, b.Repo, id); err == nil && run.Status != "" && run.Status != "completed" {
				return rest()
			}
		}
		rerun := false
		for _, id := range ids {
			rerun = g.rerunRuns(ctx, b, pr, []int64{id}, "other PRs fail the same way") || rerun
		}
		if len(pipelines) > 0 {
			rerun = g.retestPaC(ctx, b, pr, pipelines, "other PRs fail the same way") || rerun
		}
		if rerun {
			// A refused check is no longer acted on, and the old result is not read again at once.
			b.LastError, b.BackoffUntil = "", time.Now().Add(time.Minute).Unix()
			log.Printf("%s: PR #%d: no fix round before the re-run: %s", b.ID, pr.Number, note)
			return rest()
		}
	}
	if !g.deciderOn() || b.Decisions >= g.cfg.Governor.MaxDecisions {
		return nil
	}
	b.CIHandledSHA = sha
	return decided(g.park(ctx, b, s.issue, pr, fmt.Sprintf("CI failed on %s, which the PR may not have caused: with the same failure signature and no changed file in common, %s. hive-lite could not re-run it", short(sha), note)))
}
