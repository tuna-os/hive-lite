package main

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// reviewNeeds is what a REQUEST_CHANGES verdict waits for when no push to the
// branch can supply it. A worker has no forge access, so a fix round for one
// ends in "no change": five did in six hours (hive-lite#283). It blocks the
// merge like any other REQUEST_CHANGES.
type reviewNeeds struct {
	Kind   string   `json:"kind"`             // rerun | proof | metadata
	Checks []string `json:"checks,omitempty"` // rerun: the names of the checks
	Rerun  bool     `json:"rerun,omitempty"`  // the re-run this review asked for has started
}

// settle reads a verdict's "needs". A blocker is never an approval, so an
// APPROVE that names one becomes REQUEST_CHANGES. A verdict that also names a
// defect (a comment) is work for a push first, and its needs are dropped.
// It returns the bead's review_needs: "" for an ordinary verdict.
func (v *verdict) settle() string {
	if v.Needs != "rerun" && v.Needs != "proof" && v.Needs != "metadata" {
		return ""
	}
	v.Verdict = "REQUEST_CHANGES"
	for _, c := range v.Comments {
		if strings.TrimSpace(c.Body) != "" {
			return ""
		}
	}
	return reviewNeeds{Kind: v.Needs, Checks: v.Checks}.String()
}

func (n reviewNeeds) String() string {
	j, _ := json.Marshal(n)
	return string(j)
}

// neededAt is the non-code blocker of the review of head sha, or nil.
func neededAt(b *Bead, sha string) *reviewNeeds {
	var n reviewNeeds
	if b.Verdict != "REQUEST_CHANGES" || b.ReviewSHA != sha || b.ReviewNeeds == "" ||
		json.Unmarshal([]byte(b.ReviewNeeds), &n) != nil {
		return nil
	}
	return &n
}

// noPushHelps starts the reason the decider gets for a non-code blocker.
const noPushHelps = "the review found no defect in the code and blocks on something no push can supply"

// supplyNeeds acts on a review's non-code blocker without a worker. Checks to
// re-run get one re-run per head, and when they pass the head is reviewed
// again; everything else is the decider's. review reports that the caller
// must have the head reviewed again now.
func (g *Governor) supplyNeeds(ctx context.Context, b *Bead, is *Issue, pr *PRState, n *reviewNeeds) (c candidate, ok, review bool) {
	b.Stage = StPROpen
	decide := func(what string) (candidate, bool, bool) {
		c, ok := g.park(ctx, b, is, pr, fmt.Sprintf("%s: %s. A worker cannot clear this, so rule RUN, MERGE or ESCALATE unless files must change after all.\n\nLast review:\n%s",
			noPushHelps, what, trunc(b.VerdictBody, 3000)))
		return c, ok, false
	}
	switch n.Kind {
	case "proof":
		return decide("a build, boot or test proof")
	case "metadata":
		return decide("the PR's title or description")
	}
	asked := strings.Join(n.Checks, ", ")
	if len(n.Checks) == 0 {
		return decide("a re-run of CI, with no check named")
	}
	runs, err := g.forge.CheckRuns(ctx, b.Repo, pr.Head.SHA)
	if err != nil {
		return candidate{}, false, false // the next tick reads them again
	}
	var failed []CheckRun
	found, pending := map[string]bool{}, false
	for _, r := range latestRuns(runs) {
		if !slices.Contains(n.Checks, r.Name) {
			continue
		}
		found[r.Name] = true
		switch {
		case r.Status != "completed":
			pending = true
		case r.Conclusion != "success" && r.Conclusion != "skipped" && r.Conclusion != "neutral":
			failed = append(failed, r)
		}
	}
	for _, name := range n.Checks {
		if !found[name] {
			return decide(fmt.Sprintf("a re-run of %q, which is no check on the head", name))
		}
	}
	// spent: this head had its re-run (rerunMark), or a ruling on its CI
	spent := rerunTried(b, pr.Head.SHA) || b.CIHandledSHA == pr.Head.SHA
	started := func() {
		n.Rerun = true
		b.ReviewNeeds, b.CIHandledSHA = n.String(), rerunMark(pr.Head.SHA)
	}
	switch {
	case pending:
		if !spent {
			started() // someone else's run counts as the head's re-run
		}
		return candidate{}, false, false
	case n.Rerun && len(failed) == 0:
		b.Verdict, b.ReviewSHA, b.ReviewNeeds = "", "", "" // the re-run approves nothing
		return candidate{}, false, true
	case n.Rerun:
		return decide("a re-run of " + asked + ", which failed again after its re-run on this head")
	case spent:
		return decide("a re-run of " + asked + ", but this head already had its one re-run")
	case len(failed) == 0:
		return decide("a re-run of " + asked + ", which did not fail on the head")
	}
	ids, pipelines, why := rerunTargets(failed, g.cfg.PaC().Prefix)
	if why != "" {
		return decide("a re-run of " + asked + ", but " + why)
	}
	started() // also when GitHub refuses: one try per head
	if (len(ids) > 0 && !g.rerunRuns(ctx, b, pr, ids, "the review asks for a re-run of "+asked)) ||
		(len(pipelines) > 0 && !g.retestPaC(ctx, b, pr, pipelines, "the review asks for a re-run")) {
		return decide("a re-run of " + asked + ", which GitHub refused to start")
	}
	b.BackoffUntil = time.Now().Add(time.Minute).Unix() // until the new runs replace the failed ones
	return candidate{}, false, false
}

// rerunTargets splits failed checks into the Actions runs and the
// Pipelines-as-Code pipelines that re-run them. why names a check that is
// neither.
func rerunTargets(failed []CheckRun, prefix string) (ids []int64, pipelines []string, why string) {
	for _, c := range failed {
		if p, ok := strings.CutPrefix(c.Name, prefix); ok && p != "" {
			if !slices.Contains(pipelines, p) {
				pipelines = append(pipelines, p)
			}
			continue
		}
		m := runURLRE.FindStringSubmatch(c.DetailsURL)
		if m == nil {
			return nil, nil, fmt.Sprintf("%q is neither an Actions job nor a Pipelines-as-Code check", c.Name)
		}
		if id, _ := strconv.ParseInt(m[1], 10, 64); !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids, pipelines, ""
}
