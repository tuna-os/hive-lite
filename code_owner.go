package main

// A merge that GitHub refuses until a code owner has reviewed the PR is that
// person's to clear: no retry and no ruling gets past it.

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"regexp"
	"strings"
	"time"
)

// codeOwnerWaits stands in the reason of such a park, and says which it is.
const codeOwnerWaits = "GitHub waits for a code owner's review"

var codeOwnerRE = regexp.MustCompile(`(?i)waiting on code owner review from ([^\n\\"{}]+)`)

// codeOwnerRefusal reports whether err refuses the merge only until a code owner
// has reviewed, and who GitHub names. A failing check that the refusal lists too
// is handled first, so that one is not this.
func codeOwnerRefusal(err error) (owners string, ok bool) {
	if len(refusedRequiredChecks(err)) > 0 {
		return "", false
	}
	m := codeOwnerRE.FindStringSubmatch(refusalMessage(err))
	if m == nil {
		return "", false
	}
	return strings.TrimRight(m[1], ". \r"), true
}

// parkForCodeOwner hands the approved PR to the owner. The reason ends with
// ownerMerges, so that the park is treated as every wait for his merge is.
func (g *Governor) parkForCodeOwner(ctx context.Context, b *Bead, p *PRState, owners string) {
	why := fmt.Sprintf("PR #%d is approved by hive-lite's review, but %s from `%s` before it merges. Once that review is given, hive-lite merges it; or %s",
		p.Number, codeOwnerWaits, owners, ownerMerges)
	// The approvals that are there now did not satisfy GitHub.
	seen, err := g.forge.lastApproval(ctx, b.Repo, p.Number, p.Head.SHA)
	if err != nil {
		log.Printf("%s: approvals of PR #%d: %v", b.ID, p.Number, err)
	}
	b.BackoffUntil = 0
	g.escalateWith(ctx, b, whoOwner, why, nil, false)
	if b.Stage == StNeedsHuman && b.LastError == why {
		b.setMergeWait(&mergeWait{Why: why, Head: p.Head.SHA, Since: time.Now().Unix(), Noted: p.Head.SHA, Approval: seen})
	}
}

// lastApproval is the ID of the newest approval a person gave the PR at sha, or 0.
func (f *Forge) lastApproval(ctx context.Context, repo string, pr int, sha string) (int64, error) {
	rs, err := allPages[Review](ctx, f.gh, fmt.Sprintf("/repos/%s/pulls/%d/reviews", repo, pr))
	if err != nil {
		return 0, err
	}
	var last int64
	for _, r := range rs {
		if r.State == "APPROVED" && r.CommitID == sha && !strings.HasSuffix(r.User.Login, "[bot]") {
			last = max(last, r.ID)
		}
	}
	return last, nil
}

// releaseApproved puts a PR that waits for a code owner's review back before the
// merge gate, once a person has approved the head that hive-lite's review
// approved. GitHub says at the merge whether that approval is enough.
func (g *Governor) releaseApproved(ctx context.Context, b *Bead, is *Issue, pr *PRState) bool {
	sha := pr.Head.SHA
	if !strings.Contains(b.parkedWhy(), codeOwnerWaits) || b.Verdict != "APPROVE" || b.ReviewSHA != sha {
		return false
	}
	mw := &mergeWait{}
	_ = json.Unmarshal([]byte(b.MergeWait), mw)
	last, err := g.forge.lastApproval(ctx, b.Repo, pr.Number, sha)
	if err != nil {
		log.Printf("%s: approvals of PR #%d: %v", b.ID, pr.Number, err)
		return false
	}
	if last <= mw.Approval {
		return false
	}
	if err := g.unlabel(ctx, "", b, is); err != nil {
		log.Printf("%s: PR #%d is approved, but the item stays parked: remove its label: %v", b.ID, pr.Number, err)
		return false
	}
	g.queue(ctx, b, "", false)
	b.Stage, b.Escalated, b.LastError, b.MergeWait, b.BackoffUntil = StMergeReady, false, "", "", 0
	log.Printf("%s: PR #%d has a person's approval: back to the merge gate", b.ID, pr.Number)
	return true
}
