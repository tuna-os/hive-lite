package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// maxQueueFailures is how often the merge queue may reject one head over
// failed checks before the decider sees why. After the first rejection the PR
// is queued again, unless it is the likely cause (see queueCause).
const maxQueueFailures = 2

const queueFailedWhy = "the merge queue rejected the PR"

// queueCauseWait is how long leftQueue waits for the checks of the commit
// ahead of a failed merge group before it takes the PR for the cause.
var queueCauseWait = 15 * time.Minute

// queueCauseMark, with the head, says that the head is not to be queued again:
// the branch was updated, and the new head is still to come.
const queueCauseMark = "likely broke the merge queue: branch updated onto its base @"

var queueFailedCommitRE = regexp.MustCompile(`^` + queueFailedWhy + ` .* at merge commit ([0-9a-f]{40}): `)

// queueFailures reports how often the merge queue dropped the PR over failed
// checks since its last commit, with the time and merge commit of the last one.
func (f *Forge) queueFailures(ctx context.Context, repo string, pr int) (n int, at time.Time, commit string, err error) {
	owner, name, _ := strings.Cut(repo, "/")
	var out struct {
		Data struct {
			Repository struct {
				PullRequest *struct {
					TimelineItems struct {
						Nodes []struct {
							Typename     string    `json:"__typename"`
							Reason       string    `json:"reason"`
							CreatedAt    time.Time `json:"createdAt"`
							BeforeCommit *struct {
								Oid string `json:"oid"`
							} `json:"beforeCommit"`
						} `json:"nodes"`
					} `json:"timelineItems"`
				} `json:"pullRequest"`
			} `json:"repository"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	q := `query($owner: String!, $name: String!, $number: Int!) { repository(owner: $owner, name: $name) { pullRequest(number: $number) { timelineItems(last: 20, itemTypes: [REMOVED_FROM_MERGE_QUEUE_EVENT, PULL_REQUEST_COMMIT, HEAD_REF_FORCE_PUSHED_EVENT]) { nodes { __typename ... on RemovedFromMergeQueueEvent { reason createdAt beforeCommit { oid } } } } } } }`
	if err := f.gh.Do(ctx, "POST", "/graphql", map[string]any{"query": q, "variables": map[string]any{"owner": owner, "name": name, "number": pr}}, &out); err != nil {
		return 0, at, "", err
	}
	if len(out.Errors) > 0 {
		return 0, at, "", errors.New(out.Errors[0].Message)
	}
	p := out.Data.Repository.PullRequest
	if p == nil {
		return 0, at, "", fmt.Errorf("no PR #%d in %s", pr, repo)
	}
	for _, e := range p.TimelineItems.Nodes {
		if e.Typename != "RemovedFromMergeQueueEvent" {
			n, at, commit = 0, time.Time{}, ""
			continue
		}
		if strings.EqualFold(e.Reason, "failed_checks") && e.BeforeCommit != nil {
			n, at, commit = n+1, e.CreatedAt, e.BeforeCommit.Oid
		}
	}
	return n, at, commit, nil
}

type queueBlame int

const (
	blameUnknown queueBlame = iota // the commit ahead has not said yet
	blameOthers                    // queueing the PR again is right
	blameThisPR
)

// queueCause says whether the PR is the likely cause of the failed merge group
// at commit, by the same checks on its first parent: the group or base commit
// just ahead.
func (f *Forge) queueCause(ctx context.Context, repo, base, commit string) (queueBlame, error) {
	runs, err := f.CheckRuns(ctx, repo, commit)
	if err != nil {
		return blameUnknown, err
	}
	failed := failedCheckNames(latestRuns(runs))
	if len(failed) == 0 {
		return blameOthers, nil // nothing to compare
	}
	parent, err := f.firstParent(ctx, repo, commit)
	if err != nil {
		return blameUnknown, err
	}
	if runs, err = f.CheckRuns(ctx, repo, parent); err != nil {
		return blameUnknown, err
	}
	// A name can belong to several apps: one failed run of it is a failure.
	red, green := map[string]bool{}, map[string]bool{}
	for _, c := range latestRuns(runs) {
		switch {
		case c.Status != "completed":
		case c.Conclusion == "failure" || c.Conclusion == "timed_out":
			red[c.Name] = true
		case c.Conclusion == "success" || c.Conclusion == "neutral" || c.Conclusion == "skipped":
			green[c.Name] = true
		}
	}
	var unsettled []string
	for _, name := range failed {
		switch {
		case red[name]:
		case green[name]:
			return blameThisPR, nil
		default:
			unsettled = append(unsettled, name)
		}
	}
	if len(unsettled) == 0 {
		return blameOthers, nil
	}
	onBase, err := f.onBranch(ctx, repo, base, parent)
	if err != nil || !onBase {
		return blameUnknown, err
	}
	return blameThisPR, nil
}

func (f *Forge) firstParent(ctx context.Context, repo, sha string) (string, error) {
	var c struct {
		Parents []struct {
			SHA string `json:"sha"`
		} `json:"parents"`
	}
	if err := f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/commits/%s", repo, urlPathEscape(sha)), nil, &c); err != nil {
		return "", err
	}
	if len(c.Parents) == 0 {
		return "", fmt.Errorf("commit %s has no parent", sha)
	}
	return c.Parents[0].SHA, nil
}

// onBranch says whether branch holds the commit sha.
func (f *Forge) onBranch(ctx context.Context, repo, branch, sha string) (bool, error) {
	var c struct {
		AheadBy *int `json:"ahead_by"`
	}
	err := f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/compare/%s...%s", repo, url.PathEscape(branch), url.PathEscape(sha)), nil, &c)
	return c.AheadBy != nil && *c.AheadBy == 0, err
}

// updateQueueCause merges the base into the branch of a PR that likely broke
// the merge queue, so that its own CI runs on the current base, and says
// whether the head is now held back from the queue. It is not where the branch
// cannot be updated: a fork, or a branch that holds its base already.
func (g *Governor) updateQueueCause(ctx context.Context, b *Bead, p *PRState) bool {
	if p.Head.Repo == nil || !strings.EqualFold(p.Head.Repo.FullName, b.Repo) {
		return false
	}
	if n, err := g.forge.BehindBy(ctx, b.Repo, p.Base.Ref, p.Head.SHA); err != nil || n == 0 {
		return false
	}
	err := g.forge.UpdateBranch(ctx, b.Repo, p.Number, p.Head.SHA)
	if errors.Is(err, errConflict) {
		g.gateConflict(ctx, b, p)
		return true
	}
	if err != nil {
		log.Printf("%s: PR #%d likely broke the merge queue; update-branch: %v", b.ID, p.Number, err)
		return false
	}
	log.Printf("%s: PR #%d likely broke the merge queue: updated the branch instead of queueing it again", b.ID, p.Number)
	b.LastError = queueCauseMark + p.Head.SHA
	b.BackoffUntil = time.Now().Add(time.Minute).Unix()
	return true
}

// leftQueue acts on a PR that hive-lite queued at this head and that is no
// longer in the queue: hold says not to queue it now (the decider has it, its
// branch was updated, or the commit ahead is still to be heard), again says to
// queue it once more without waiting.
func (g *Governor) leftQueue(ctx context.Context, b *Bead, p *PRState) (hold, again bool) {
	if b.LastError == queueCauseMark+p.Head.SHA {
		return true, false
	}
	var sha string
	var since int64
	if n, _ := fmt.Sscanf(b.LastError, queuedPrefix+"%s since %d", &sha, &since); n != 2 || sha != p.Head.SHA {
		return false, false
	}
	n, at, commit, err := g.forge.queueFailures(ctx, b.Repo, p.Number)
	if err != nil {
		log.Printf("%s: why PR #%d left the merge queue: %v", b.ID, p.Number, err)
		return false, false
	}
	if n == 0 || at.Unix() < since {
		return false, false
	}
	if n < maxQueueFailures {
		blame, err := g.forge.queueCause(ctx, b.Repo, p.Base.Ref, commit)
		if err != nil {
			log.Printf("%s: did PR #%d break the merge queue: %v", b.ID, p.Number, err)
		}
		if blame == blameUnknown && time.Since(at) < queueCauseWait {
			return true, false
		}
		if blame != blameOthers && g.updateQueueCause(ctx, b, p) {
			return true, false
		}
		log.Printf("%s: PR #%d failed its checks in the merge queue: queueing it once more", b.ID, p.Number)
		return false, true
	}
	names := []string{"unknown"}
	if runs, err := g.forge.CheckRuns(ctx, b.Repo, commit); err == nil {
		if failed := failedCheckNames(latestRuns(runs)); len(failed) > 0 {
			names = failed
		}
	}
	why := fmt.Sprintf("%s %d times at this head, last at merge commit %s: %s failed there although the PR's own checks pass. Queueing it again helps only if that failure is flaky", queueFailedWhy, n, commit, strings.Join(names, ", "))
	log.Printf("%s: PR #%d: %s", b.ID, p.Number, why)
	b.BackoffUntil = 0
	g.park(ctx, b, nil, p, why)
	return true, false
}

// queueFailLogs is the log of the checks that failed in the merge queue, when
// that is what the decider was asked about.
func (r *Roles) queueFailLogs(ctx context.Context, b *Bead) string {
	m := queueFailedCommitRE.FindStringSubmatch(b.DecideWhy)
	if m == nil {
		return ""
	}
	runs, err := r.forge.CheckRuns(ctx, b.Repo, m[1])
	if err != nil {
		return ""
	}
	var failed []CheckRun
	for _, c := range latestRuns(runs) {
		if len(failedCheckNames([]CheckRun{c})) > 0 {
			failed = append(failed, c)
		}
	}
	return r.failLogs(ctx, b.Repo, failed)
}
