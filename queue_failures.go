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

// maxQueueFailures is how often the merge queue may reject one change over
// failed checks before the decider sees why; a merge of the base into the branch
// is no new change. After the first rejection the PR is queued again, unless it
// is the likely cause (see queueCause).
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
// checks since its last change, with the time and merge commit of the last one.
// A merge of base into the branch keeps the count: hive-lite's own update of a
// likely culprit would otherwise start it again each time.
func (f *Forge) queueFailures(ctx context.Context, repo, base string, pr int) (n int, at time.Time, commit string, err error) {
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
							Commit *timelineCommit `json:"commit"`
						} `json:"nodes"`
					} `json:"timelineItems"`
				} `json:"pullRequest"`
			} `json:"repository"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	q := `query($owner: String!, $name: String!, $number: Int!) { repository(owner: $owner, name: $name) { pullRequest(number: $number) { timelineItems(last: 20, itemTypes: [REMOVED_FROM_MERGE_QUEUE_EVENT, PULL_REQUEST_COMMIT, HEAD_REF_FORCE_PUSHED_EVENT]) { nodes { __typename ... on PullRequestCommit { commit { message parents(first: 2) { totalCount } } } ... on RemovedFromMergeQueueEvent { reason createdAt beforeCommit { oid } } } } } } }`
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
			if !e.Commit.merges(base) {
				n, at, commit = 0, time.Time{}, ""
			}
			continue
		}
		if strings.EqualFold(e.Reason, "failed_checks") && e.BeforeCommit != nil {
			n, at, commit = n+1, e.CreatedAt, e.BeforeCommit.Oid
		}
	}
	return n, at, commit, nil
}

type timelineCommit struct {
	Message string `json:"message"`
	Parents struct {
		TotalCount int `json:"totalCount"`
	} `json:"parents"`
}

// merges says whether the commit is a merge of base, by GitHub's update of a
// branch or by hive-lite (mergeMessage, a conflict round).
func (c *timelineCommit) merges(base string) bool {
	return c != nil && c.Parents.TotalCount > 1 &&
		(strings.HasPrefix(c.Message, "Merge branch '"+base+"' into ") || strings.HasPrefix(c.Message, "Merge "+base+" into "))
}

// realFailure says whether the check ran and failed. A cancelled or stale run
// says nothing about the code: the queue cancels runs as it tears a group down.
func realFailure(c CheckRun) bool {
	return c.Status == "completed" && (c.Conclusion == "failure" || c.Conclusion == "timed_out" || c.Conclusion == "startup_failure")
}

func realFailures(runs []CheckRun) []CheckRun {
	var out []CheckRun
	for _, c := range latestRuns(runs) {
		if realFailure(c) {
			out = append(out, c)
		}
	}
	return out
}

type queueBlame int

const (
	blameUnknown queueBlame = iota // the commit ahead has not said yet
	blameOthers                    // queueing the PR again is right
	blameThisPR
)

// queueCause says whether the PR is the likely cause of the failed merge group
// at commit, by the same checks on the group or base commit just ahead. With an
// error nothing was compared, so it says nothing about the PR.
func (f *Forge) queueCause(ctx context.Context, repo, base string, pr int, commit string) (queueBlame, error) {
	runs, err := f.CheckRuns(ctx, repo, commit)
	if err != nil {
		return blameUnknown, err
	}
	failed := failedCheckNames(realFailures(runs))
	if len(failed) == 0 {
		return blameOthers, nil // nothing to compare
	}
	parent, runs, err := f.commitAhead(ctx, repo, pr, commit)
	if err != nil {
		return blameUnknown, err
	}
	// A name can belong to several apps: one failed run of it is a failure, and
	// else one unfinished run may still make it one.
	seen, red, running, green := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, c := range latestRuns(runs) {
		seen[c.Name] = true
		switch {
		case c.Status != "completed":
			running[c.Name] = true
		case realFailure(c):
			red[c.Name] = true
		case c.Conclusion == "success" || c.Conclusion == "neutral" || c.Conclusion == "skipped":
			green[c.Name] = true
		}
	}
	var wait, missing, unsettled bool
	for _, name := range failed {
		switch {
		case red[name]:
		case running[name]:
			wait = true
		case green[name]:
			return blameThisPR, nil
		default: // no such run, or a cancelled one
			unsettled = true
			missing = missing || !seen[name]
		}
	}
	if wait {
		return blameUnknown, nil
	}
	if !unsettled {
		return blameOthers, nil
	}
	onBase, err := f.onBranch(ctx, repo, base, parent)
	switch {
	case err != nil:
		return blameUnknown, err
	case onBase:
		return blameThisPR, nil // the base has no such failure
	case missing:
		return blameUnknown, nil
	}
	return blameOthers, nil // cancelled in the group ahead: nothing to compare
}

// commitAhead is the commit just ahead of the merge group at commit, with its
// check runs. That is the first parent, except in a queue that rebases: there the
// PR's own earlier commits come first. Unlike a group's head they have no check
// runs, and they keep the message and author of the PR's commits.
func (f *Forge) commitAhead(ctx context.Context, repo string, pr int, commit string) (string, []CheckRun, error) {
	c, err := f.gitCommit(ctx, repo, commit)
	if err != nil {
		return "", nil, err
	}
	var own map[commitIdentity]bool
	for {
		if len(c.Parents) == 0 {
			return "", nil, fmt.Errorf("commit %s has no parent", commit)
		}
		commit = c.Parents[0].SHA
		runs, err := f.CheckRuns(ctx, repo, commit)
		if err != nil || len(runs) > 0 {
			return commit, runs, err
		}
		if c, err = f.gitCommit(ctx, repo, commit); err != nil {
			return "", nil, err
		}
		if own == nil {
			if own, err = f.commitIdentities(ctx, repo, pr); err != nil {
				return "", nil, err
			}
		}
		if !own[c.Commit] {
			return commit, nil, nil
		}
		delete(own, c.Commit) // each is rebased once
	}
}

// commitIdentity is what a rebase keeps of a commit.
type commitIdentity struct {
	Message string `json:"message"`
	Author  struct {
		Email string `json:"email"`
		Date  string `json:"date"`
	} `json:"author"`
}

type gitCommit struct {
	Commit  commitIdentity `json:"commit"`
	Parents []struct {
		SHA string `json:"sha"`
	} `json:"parents"`
}

func (f *Forge) gitCommit(ctx context.Context, repo, sha string) (c gitCommit, err error) {
	err = f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/commits/%s", repo, urlPathEscape(sha)), nil, &c)
	return c, err
}

// commitIdentities are those of the PR's commits. GitHub rebases at most 100, so
// one page holds all that a queue can rebase.
func (f *Forge) commitIdentities(ctx context.Context, repo string, pr int) (map[commitIdentity]bool, error) {
	var cs []gitCommit
	if err := f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/pulls/%d/commits?per_page=100", repo, pr), nil, &cs); err != nil {
		return nil, err
	}
	out := map[commitIdentity]bool{}
	for _, c := range cs {
		out[c.Commit] = true
	}
	return out, nil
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
// the merge queue at commit, so that its own CI runs on the current base. It
// answers as leftQueue does. The PR is queued again only where its branch holds
// the base already: its CI has run there, so an update would show nothing new.
// Where the branch cannot be updated, the PR is parked.
func (g *Governor) updateQueueCause(ctx context.Context, b *Bead, p *PRState, commit string) (hold, again bool) {
	requeue := func() (bool, bool) {
		log.Printf("%s: PR #%d likely broke the merge queue, but holds its base already: queueing it once more", b.ID, p.Number)
		return false, true
	}
	if p.Head.Repo == nil || !strings.EqualFold(p.Head.Repo.FullName, b.Repo) {
		g.parkQueueCause(ctx, b, p, commit, "its branch is on a fork that hive-lite does not push to")
		return true, false
	}
	n, err := g.forge.BehindBy(ctx, b.Repo, p.Base.Ref, p.Head.SHA)
	if err != nil {
		return retryQueueCause(b, p, err)
	}
	if n == 0 {
		return requeue()
	}
	err = g.forge.UpdateBranch(ctx, b.Repo, p.Number, p.Head.SHA)
	var he *HTTPError
	refused := ""
	if errors.As(err, &he) && he.Status == 422 {
		refused = strings.ToLower(he.Body)
	}
	switch {
	case err == nil:
		log.Printf("%s: PR #%d likely broke the merge queue: updated the branch instead of queueing it again", b.ID, p.Number)
		b.LastError = queueCauseMark + p.Head.SHA
		b.BackoffUntil = time.Now().Add(time.Minute).Unix()
	case errors.Is(err, errConflict):
		g.gateConflict(ctx, b, p)
	case strings.Contains(refused, "no new commits"):
		return requeue()
	case refused != "" && !strings.Contains(refused, "expected head sha"): // a moved head is read again
		g.parkQueueCause(ctx, b, p, commit, "GitHub refused the update of its branch: "+trunc(he.Body, 300))
	default:
		return retryQueueCause(b, p, err)
	}
	return true, false
}

// retryQueueCause holds the PR over a request that may pass on a later tick. An
// item that makes no progress for stallAfter is parked as any other.
func retryQueueCause(b *Bead, p *PRState, err error) (hold, again bool) {
	log.Printf("%s: PR #%d left the merge queue; trying again: %v", b.ID, p.Number, err)
	b.BackoffUntil = time.Now().Add(time.Minute).Unix()
	return true, false
}

func (g *Governor) parkQueueCause(ctx context.Context, b *Bead, p *PRState, commit, cannot string) {
	why := fmt.Sprintf("%s and is the likely cause, at merge commit %s: %s failed there. It is not queued again, as that would fail the groups behind it, and its base cannot be merged in: %s", queueFailedWhy, commit, g.queueFailedNames(ctx, b.Repo, commit), cannot)
	log.Printf("%s: PR #%d: %s", b.ID, p.Number, why)
	b.BackoffUntil = 0
	g.park(ctx, b, nil, p, why)
}

func (g *Governor) queueFailedNames(ctx context.Context, repo, commit string) string {
	if runs, err := g.forge.CheckRuns(ctx, repo, commit); err == nil {
		if failed := failedCheckNames(realFailures(runs)); len(failed) > 0 {
			return strings.Join(failed, ", ")
		}
	}
	return "unknown"
}

// leftQueue acts on a PR that hive-lite queued at this head and that is no
// longer in the queue: hold says not to queue it now (it is parked, its branch
// was updated, or GitHub or the commit ahead is still to be heard), again says
// to queue it once more without waiting.
func (g *Governor) leftQueue(ctx context.Context, b *Bead, p *PRState) (hold, again bool) {
	if b.LastError == queueCauseMark+p.Head.SHA {
		return true, false
	}
	var sha string
	var since int64
	if n, _ := fmt.Sscanf(b.LastError, queuedPrefix+"%s since %d", &sha, &since); n != 2 || sha != p.Head.SHA {
		return false, false
	}
	n, at, commit, err := g.forge.queueFailures(ctx, b.Repo, p.Base.Ref, p.Number)
	if err != nil {
		return retryQueueCause(b, p, err)
	}
	if n == 0 || at.Unix() < since {
		return false, false
	}
	if n < maxQueueFailures {
		blame, err := g.forge.queueCause(ctx, b.Repo, p.Base.Ref, p.Number, commit)
		if err != nil { // the wait is for a check, not for a request that failed
			return retryQueueCause(b, p, err)
		}
		if blame == blameUnknown && time.Since(at) < queueCauseWait {
			return true, false
		}
		if blame != blameOthers {
			return g.updateQueueCause(ctx, b, p, commit)
		}
		log.Printf("%s: PR #%d failed its checks in the merge queue: queueing it once more", b.ID, p.Number)
		return false, true
	}
	why := fmt.Sprintf("%s %d times with no new change, last at merge commit %s: %s failed there although the PR's own checks pass. Queueing it again helps only if that failure is flaky", queueFailedWhy, n, commit, g.queueFailedNames(ctx, b.Repo, commit))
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
	return r.failLogs(ctx, b.Repo, realFailures(runs))
}
