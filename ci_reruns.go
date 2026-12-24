package main

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"slices"
	"strings"
	"time"
)

func (g *Governor) rerunRuns(ctx context.Context, b *Bead, pr *PRState, ids []int64, why string) bool {
	ok := true
	for _, id := range ids {
		if err := g.forge.Rerun(ctx, "", b.Repo, id); err != nil {
			log.Printf("%s: re-run of run %d: %v", b.ID, id, err)
			ok = false
		}
	}
	if !ok {
		return false
	}
	markRerun(b, pr.Head.SHA)
	log.Printf("%s: PR #%d: %s: re-ran %v", b.ID, pr.Number, why, ids)
	return true
}

func (g *Governor) stuckHolds(b *Bead, sha string, ci CI) bool {
	if len(ci.Stuck) == 0 {
		return false
	}
	if ci.State != "success" {
		return ci.State == "pending"
	}
	if n := neededAt(b, sha); n != nil {
		var runs []int64
		for _, c := range ci.Checks {
			if slices.Contains(n.Checks, c.Name) {
				ids, _, _ := rerunTargets([]CheckRun{c}, g.cfg.PaC().Prefix)
				runs = append(runs, ids...)
			}
		}
		return n.Kind == "rerun" && slices.ContainsFunc(ci.Stuck, func(c CheckRun) bool {
			ids, _, _ := rerunTargets([]CheckRun{c}, g.cfg.PaC().Prefix)
			return slices.Contains(n.Checks, c.Name) || len(ids) == 1 && slices.Contains(runs, ids[0])
		})
	}
	if b.Verdict != "APPROVE" || b.ReviewSHA != sha {
		return false
	}
	return rerunTried(b, sha) || !g.cfg.requiredChecksOnly(b.Repo)
}

func (g *Governor) clearStuck(ctx context.Context, b *Bead, pr *PRState, ci CI) bool {
	sha := pr.Head.SHA
	if rerunTried(b, sha) || b.StuckMark == rerunMark(sha) {
		return false
	}
	cancelled := b.StuckMark == cancelMark(sha)
	var open, over []int64
	var pipelines []string
	seen := map[int64]bool{}
	for _, c := range ci.Stuck {
		ids, names, _ := rerunTargets([]CheckRun{c}, g.cfg.PaC().Prefix)
		pipelines = append(pipelines, names...)
		for _, id := range ids {
			if seen[id] {
				continue
			}
			seen[id] = true
			run, err := g.forge.Run(ctx, b.Repo, id)
			switch {
			case forgeRefused(err):
			case err != nil:
				return true
			case run.Event == "workflow_dispatch":
			case run.Status == "completed":
				over = append(over, id)
			default:
				open = append(open, id)
			}
		}
	}
	wait := false
	if len(open) > 0 && !cancelled {
		log.Printf("%s: PR #%d: %q is stuck: cancelling runs %v", b.ID, pr.Number, ci.Stuck[0].Name, open)
		for _, id := range open {
			if err := g.forge.CancelRun(ctx, b.Repo, id); err != nil {
				log.Printf("%s: cancel run %d: %v", b.ID, id, err)
				continue
			}
			wait = true
		}
		b.StuckMark = cancelMark(sha)
	}
	if !wait && (cancelled || len(over)+len(pipelines) > 0) {
		for _, c := range ci.HeadFailures {
			if c.Conclusion != "cancelled" {
				continue
			}
			pipelines = append(pipelines, pacInfraOnly([]CheckRun{c}, g.cfg.PaC().Prefix)...)
			if ids, _, _ := rerunTargets([]CheckRun{c}, g.cfg.PaC().Prefix); len(ids) == 1 && !seen[ids[0]] {
				seen[ids[0]] = true
				over = append(over, g.forge.CancelledOnly(ctx, b.Repo, []CheckRun{c})...)
			}
		}
		slices.Sort(pipelines)
		for _, id := range over {
			wait = g.rerunRuns(ctx, b, pr, []int64{id}, "a check is stuck") || wait
		}
		for _, n := range slices.Compact(pipelines) {
			wait = g.retestPaC(ctx, b, pr, []string{n}, "stuck") || wait
		}
	}
	if wait {
		if b.CIHandledSHA == sha {
			b.CIHandledSHA = ""
		}
		b.BackoffUntil = time.Now().Add(stuckWait).Unix()
	}
	return wait
}

var pacInfraRE = regexp.MustCompile(`PipelineRunTimeout|TaskRunCancelled|PipelineRunCancelled|TaskRunTimeout|\bEvicted\b|ExceededNodeResources`)

func endedByCluster(c CheckRun) bool {
	return c.Conclusion == "cancelled" || c.Conclusion == "timed_out" ||
		pacInfraRE.MatchString(c.Output.Title+"\n"+c.Output.Summary+"\n"+c.Output.Text)
}

func pacInfraOnly(failed []CheckRun, prefix string) []string {
	var names []string
	for _, c := range failed {
		n, ok := strings.CutPrefix(c.Name, prefix)
		if !ok || n == "" {
			return nil
		}
		if !endedByCluster(c) {
			return nil
		}
		if !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	return names
}

func (g *Governor) retestPaC(ctx context.Context, b *Bead, pr *PRState, names []string, why string) bool {
	var posted []string
	for _, n := range names {
		if err := g.forge.Comment(ctx, "", b.Repo, pr.Number, "/retest "+n); err != nil {
			log.Printf("%s: /retest %s on #%d: %v", b.ID, n, pr.Number, err)
			continue
		}
		posted = append(posted, n)
	}
	if len(posted) == 0 {
		return false
	}
	markRerun(b, pr.Head.SHA)
	log.Printf("%s: PR #%d: Pipelines-as-Code %s: %s: posted /retest", b.ID, pr.Number, strings.Join(posted, ", "), why)
	return true
}

func (g *Governor) refusedCheckRuns(ctx context.Context, repo, sha string, names []string) (failed []CheckRun, pending bool, err error) {
	runs, err := g.forge.CheckRuns(ctx, repo, sha)
	if err != nil {
		return nil, false, err
	}
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	seen := map[string]bool{}
	for _, c := range runs {
		if !want[c.Name] {
			continue
		}
		switch {
		case c.Status != "completed":
			pending = true
		case (c.Conclusion == "failure" || c.Conclusion == "timed_out" || c.Conclusion == "cancelled") && !seen[c.Name]:
			seen[c.Name] = true
			failed = append(failed, c)
		}
	}
	for i, c := range failed {
		if c.Conclusion != "cancelled" {
			continue
		}
		for _, r := range runs {
			if r.Name == c.Name && r.Status == "completed" && (r.Conclusion == "failure" || r.Conclusion == "timed_out") {
				failed[i] = r
				break
			}
		}
	}
	return failed, pending, nil
}

func (g *Governor) matchingFailedChecks(ctx context.Context, repo, sha string, names []string) []CheckRun {
	if out, _, err := g.refusedCheckRuns(ctx, repo, sha, names); err == nil && len(out) > 0 {
		return out
	}
	out := make([]CheckRun, 0, len(names))
	for _, n := range names {
		out = append(out, CheckRun{Name: n, Status: "completed", Conclusion: "failure"})
	}
	return out
}

const branchUpdatedMark = "branch updated onto its base: "

func (g *Governor) updateStale(ctx context.Context, b *Bead, pr *PRState, failed []CheckRun) (bool, error) {
	if strings.HasPrefix(b.LastError, branchUpdatedMark) || pr.Base.Ref == "" ||
		pr.Head.Repo == nil || !strings.EqualFold(pr.Head.Repo.FullName, b.Repo) {
		return false, nil
	}
	n, err := g.forge.BehindBy(ctx, b.Repo, pr.Base.Ref, pr.Head.SHA)
	if err != nil || n == 0 {
		return false, nil
	}
	if done, err := g.forge.UpdatedOnto(ctx, b.Repo, pr.Base.Ref, pr.Head.SHA); err != nil || done {
		return false, nil
	}
	if g.prsOwnFailure(ctx, b, pr, failed) {
		return false, nil
	}
	if err := g.forge.UpdateBranch(ctx, b.Repo, pr.Number, pr.Head.SHA); err != nil {
		log.Printf("%s: PR #%d is %d behind %s; update-branch: %v", b.ID, pr.Number, n, pr.Base.Ref, err)
		return false, err
	}
	b.LastError = fmt.Sprintf("%s%d commits of %s merged into %s after CI failed", branchUpdatedMark, n, pr.Base.Ref, short(pr.Head.SHA))
	b.BackoffUntil = time.Now().Add(time.Minute).Unix()
	log.Printf("%s: PR #%d: CI failed %d commits behind %s: updated the branch", b.ID, pr.Number, n, pr.Base.Ref)
	return true, nil
}

func rerunMark(sha string) string { return "rerun@" + sha }

func markRerun(b *Bead, sha string) {
	b.CIHandledSHA, b.StuckMark = rerunMark(sha), rerunMark(sha)
}

func cancelMark(sha string) string { return "cancel@" + sha }

func rerunTried(b *Bead, sha string) bool { return b.CIHandledSHA == rerunMark(sha) }

const parkStuck = "the check"

const stuckWait = 10 * time.Minute
