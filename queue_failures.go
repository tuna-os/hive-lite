package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"
	"time"
)

// maxQueueFailures is how often the merge queue may reject one head over
// failed checks before the decider sees why. The first rejection may be a
// flaky check, so the PR is queued again at once.
const maxQueueFailures = 2

const queueFailedWhy = "the merge queue rejected the PR"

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

// leftQueue acts on a PR that hive-lite queued at this head and that is no
// longer in the queue: parked says the decider has it now, again says to queue
// it once more without waiting.
func (g *Governor) leftQueue(ctx context.Context, b *Bead, p *PRState) (parked, again bool) {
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
