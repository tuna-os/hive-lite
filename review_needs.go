package main

import (
	"context"
	"crypto/sha256"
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
	// Old is what had failed when the re-run started, check run ID to completion
	// time: the same again is no result of the re-run.
	Old map[int64]string `json:"old,omitempty"`
	// Since is when the re-run started, or was last seen running.
	Since int64 `json:"since,omitempty"`
	// PRText is a digest of the title and description that a proof or
	// metadata blocker was found in: an edit there may have supplied it.
	PRText string `json:"pr_text,omitempty"`
}

// settle reads a verdict's "needs". A blocker is never an approval, so an
// APPROVE that names one becomes REQUEST_CHANGES. A verdict that also names a
// defect (a comment) is work for a push first, and its needs are dropped.
// It returns the bead's review_needs: "" for an ordinary verdict. pr is the PR
// as the reviewer saw it.
func (v *verdict) settle(pr *PRState) string {
	if v.Needs != "rerun" && v.Needs != "proof" && v.Needs != "metadata" {
		return ""
	}
	v.Verdict = "REQUEST_CHANGES"
	for _, c := range v.Comments {
		if strings.TrimSpace(c.Body) != "" {
			return ""
		}
	}
	n := reviewNeeds{Kind: v.Needs, Checks: v.Checks}
	if n.Kind != "rerun" {
		n.PRText = prText(pr)
	}
	return n.String()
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

func prText(pr *PRState) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(pr.Title+"\x00"+pr.Body)))
}

// edited: the PR's title or description changed since the review.
func (n *reviewNeeds) edited(pr *PRState) bool {
	return n.PRText != "" && n.PRText != prText(pr)
}

// dropBlocker forgets a non-code blocker found on the PR's head, so that the
// head is reviewed again: what it asked for can arrive without a push. It
// approves nothing, and leaves every other verdict alone.
func dropBlocker(b *Bead, pr *PRState) {
	if pr != nil && neededAt(b, pr.Head.SHA) != nil {
		b.Verdict, b.ReviewSHA, b.ReviewNeeds = "", "", ""
	}
}

// noPushHelps starts the reason the decider gets for a non-code blocker.
const noPushHelps = "the review found no defect in the code and blocks on something no push can supply"

// supplyNeeds acts on a review's non-code blocker without a worker. Checks to
// re-run get one re-run per head, and when they pass the head is reviewed
// again, as it is when the PR's text changed. A contributor is asked to edit
// their own PR; for hive-lite's own PR a fix round (fix) writes the new text
// and the control plane edits the PR (editPR). Everything else is the
// decider's. review reports that the caller must have the head reviewed again
// now.
func (g *Governor) supplyNeeds(ctx context.Context, b *Bead, is *Issue, pr *PRState, n *reviewNeeds, fix func(*Feedback) (candidate, bool)) (c candidate, ok, review bool) {
	b.Stage = StPROpen
	if n.edited(pr) {
		dropBlocker(b, pr)
		return candidate{}, false, true
	}
	options := "A worker cannot clear this, so rule RUN, MERGE or ESCALATE unless files must change after all."
	decide := func(what string) (candidate, bool, bool) {
		c, ok := g.park(ctx, b, is, pr, fmt.Sprintf("%s: %s. %s\n\nLast review:\n%s",
			noPushHelps, what, options, trunc(b.VerdictBody, 3000)))
		return c, ok, false
	}
	switch n.Kind {
	case "proof":
		return decide("a build, boot or test proof")
	case "metadata":
		if g.contrib != nil && b.Retries < g.cfg.Governor.MaxRetries && g.contrib.fix(ctx, b, pr, &Feedback{Why: "metadata", Verdict: b.VerdictBody}) {
			return candidate{}, false, false
		}
		what := "the PR's title or description"
		if !g.roles.ownPR(b, pr) || g.cfg.mode() == "advisory" {
			return decide(what)
		}
		options = "A worker can write a new title and description, which hive-lite puts on the PR: DIRECT that with what they must say, or rule RUN, MERGE or ESCALATE."
		if b.Retries > 0 && strings.Contains(b.LastError, errNoChange.Error()) {
			return decide(what + ", which the fix round did not supply (" + trunc(b.LastError, 1800) + ")")
		}
		if b.Retries >= g.cfg.Governor.MaxRetries {
			return decide(fmt.Sprintf("%s, after %d fix rounds", what, b.Retries))
		}
		c, ok := fix(&Feedback{Why: "metadata", Verdict: b.VerdictBody})
		return c, ok, false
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
	var again []string // failed, and not the failure from before the re-run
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
			if at, old := n.Old[r.ID]; !old || at != r.CompletedAt {
				again = append(again, r.Name)
			}
		}
	}
	missing := ""
	for _, name := range n.Checks {
		if !found[name] {
			missing = name
		}
	}
	if missing != "" && !n.Rerun {
		return decide(fmt.Sprintf("a re-run of %q, which is no check on the head", missing))
	}
	ids, pipelines, why := rerunTargets(failed, g.cfg.PaC().Prefix)
	if !pending {
		// GitHub refuses to re-run a run whose other jobs still go, and a
		// re-run's jobs report only as the run gets to them
		var dispatched bool
		if pending, dispatched, err = g.forge.runStates(ctx, b.Repo, ids); err != nil {
			return candidate{}, false, false
		}
		if dispatched {
			why = "it failed in a dispatched run (workflow_dispatch), which may publish and gates no PR: hive-lite does not repeat one for a review"
		}
	}
	// spent: this head had its re-run (rerunMark), or a ruling on its CI
	spent := rerunTried(b, pr.Head.SHA) || b.CIHandledSHA == pr.Head.SHA
	switch {
	case pending:
		if n.Rerun {
			n.Since = time.Now().Unix()
			b.ReviewNeeds = n.String()
		}
		return candidate{}, false, false
	case n.Rerun && len(again) > 0:
		return decide("a re-run of " + asked + ": " + strings.Join(again, ", ") + " failed again after its re-run on this head")
	case n.Rerun && (len(failed) > 0 || missing != ""):
		if time.Since(time.Unix(n.Since, 0)) <= plumbStart {
			return candidate{}, false, false // still the results from before the re-run
		}
		return decide(fmt.Sprintf("a re-run of %s, which hive-lite asked for and which reported no new result within %s", asked, plumbStart))
	case len(failed) == 0 && (n.Rerun || !spent):
		// green now, whoever re-ran it: that approves nothing, so the head is
		// reviewed again, once
		markRerun(b, pr.Head.SHA)
		dropBlocker(b, pr)
		return candidate{}, false, true
	case len(failed) == 0:
		return decide("a re-run of " + asked + ", which does not fail on the head")
	case spent:
		return decide("a re-run of " + asked + ", but this head already had its one re-run")
	case why != "":
		return decide("a re-run of " + asked + ", but " + why)
	}
	n.Rerun, n.Since, n.Old = true, time.Now().Unix(), map[int64]string{}
	for _, c := range failed {
		n.Old[c.ID] = c.CompletedAt
	}
	// also when GitHub refuses: one try per head
	b.ReviewNeeds = n.String()
	markRerun(b, pr.Head.SHA)
	if (len(ids) > 0 && !g.rerunRuns(ctx, b, pr, ids, "the review asks for a re-run of "+asked)) ||
		(len(pipelines) > 0 && !g.retestPaC(ctx, b, pr, pipelines, "the review asks for a re-run")) {
		return decide("a re-run of " + asked + ", which GitHub refused to start")
	}
	b.BackoffUntil = time.Now().Add(time.Minute).Unix() // nothing new to see before that
	return candidate{}, false, false
}

// runStates: one of the Actions runs is still going; one was dispatched, by a
// person or by a RUN. A run that is gone is neither.
func (f *Forge) runStates(ctx context.Context, repo string, ids []int64) (unfinished, dispatched bool, err error) {
	for _, id := range ids {
		run, err := f.Run(ctx, repo, id)
		if isNotFound(err) {
			continue
		}
		if err != nil {
			return false, false, err
		}
		unfinished = unfinished || run.Status != "completed"
		dispatched = dispatched || run.Event == "workflow_dispatch"
	}
	return unfinished, dispatched, nil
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
