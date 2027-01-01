package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"regexp"
	"slices"
	"strings"
	"time"
)

const queuedPrefix = "in merge queue @"

const mergeRefusedMark = "merge: "

func queuedMark(sha string) string {
	return fmt.Sprintf(queuedPrefix+"%s since %d", sha, time.Now().Unix())
}

func (g *Governor) inMergeQueue(ctx context.Context, b *Bead, pr *PRState) bool {
	in, open, head, err := g.forge.QueueState(ctx, b.Repo, pr.Number)
	if err != nil {
		log.Printf("%s: is PR #%d in the merge queue: %v", b.ID, pr.Number, err)
		return queued(b, pr.Head.SHA)
	}
	if !in {
		return !open
	}
	if head == pr.Head.SHA {
		if !g.queueable(ctx, b, pr) && g.leaveQueue(ctx, b, pr) {
			return false
		}
		b.Stage = StMergeReady
		if !queued(b, head) {
			b.LastError = queuedMark(head)
		}
	}
	return true
}

func queued(b *Bead, sha string) bool {
	var at string
	var ts int64
	if n, _ := fmt.Sscanf(b.LastError, queuedPrefix+"%s since %d", &at, &ts); n != 2 || at != sha {
		return false
	}
	return time.Since(time.Unix(ts, 0)) < 45*time.Minute
}

var mergeRetryWait = 10 * time.Minute

const refusedCIMarkPrefix = "required check failed @"

func refusedCIMark(sha string, names []string) string {
	return refusedCIMarkPrefix + sha + ": " + strings.Join(names, "; ")
}

func refusedChecks(b *Bead, sha string) []string {
	rest, ok := strings.CutPrefix(b.LastError, refusedCIMarkPrefix+sha+": ")
	if !ok || rest == "" {
		return nil
	}
	return strings.Split(rest, "; ")
}

var noCIGrace = 30 * time.Minute

func (g *Governor) mergeGate(ctx context.Context) {
	mode := g.cfg.mode()
	if mode == "advisory" {
		return
	}
	for _, repo := range g.cfg.Forge.Repos {
		g.dequeueForSteps(ctx, repo)
		ready, err := g.store.Beads("repo = ? AND stage = ?", repo, StMergeReady)
		if err != nil || (len(ready) == 0 && g.cfg.Governor.BatchSize < 2) {
			continue
		}
		var batch []member
		for _, b := range ready {
			if g.running(b.ID) || b.BackoffUntil > time.Now().Unix() {
				continue
			}
			p, err := g.forge.GetPR(ctx, repo, b.PR)
			if err != nil || p.State != "open" || p.Draft || p.Head.SHA != b.HeadSHA || hasHold(g.cfg, p.Labels) {
				continue
			}
			if b.Verdict != "APPROVE" || b.ReviewSHA != p.Head.SHA {
				continue
			}
			gs, err := g.roles.gate(ctx, repo, p)
			if err != nil {
				continue
			}
			n := g.cfg.quorumN()
			if gs.hit != "" && !gs.quorum(n) {
				g.guarded(ctx, b, p, gs.hit)
				_ = g.store.Save(b)
				continue
			}
			if len(gs.findings) > 0 && !gs.quorum(n) {
				b.LastError = "workflow safety check: " + strings.Join(gs.findings, "; ")
				b.Stage, b.Verdict, b.VerdictBody, b.ReviewNeeds = StPROpen, "REQUEST_CHANGES", wfFindingsBody(gs.findings), ""
				_ = g.store.Save(b)
				continue
			}
			extra := false
			if gs.quorum(n) {
				var ready bool
				if ready, extra = g.quorumReady(ctx, b, p, gs); !ready && !extra {
					_ = g.store.Save(b)
					continue
				}
			}
			ci, err := g.forge.CIState(ctx, repo, p.Base.Ref, p.Head.SHA)
			if err != nil {
				ci = CI{}
			}
			if !g.mayQueue(repo, p, ci) {
				if in := g.inMergeQueue(ctx, b, p); in || b.Stage != StMergeReady {
					_ = g.store.Save(b)
					continue
				}
			}
			if err != nil {
				continue
			}
			headState := ci.HeadState
			if ci.State == "success" && g.cfg.requiredChecksOnly(repo) {
				headState = "success"
			}
			if headState == "failure" {
				names := failedCheckNames(g.forge.notOnBase(ctx, repo, p.Base.Ref, ci.HeadFailures))
				if g.proofRed(repo, ci) {
					proof := g.cfg.proofGate(repo, ci.Checks).Check
					if !slices.Contains(names, proof) {
						names = append(names, proof)
					}
					if len(names) == 1 && b.CIHandledSHA == p.Head.SHA {
						g.parkUnproven(ctx, b, p, ci)
						_ = g.store.Save(b)
						continue
					}
				}
				if len(names) > 0 {
					if g.inMergeQueue(ctx, b, p) {
						_ = g.store.Save(b)
						continue
					}
					if g.handleRefusedCheckNames(ctx, b, p, names) {
						_ = g.store.Save(b)
						continue
					}
					if extra && b.CIHandledSHA == p.Head.SHA {
						g.noRulingLeft(ctx, b, p, gs)
						_ = g.store.Save(b)
						continue
					}
					b.Stage, b.LastError, b.BackoffUntil = StPROpen, refusedCIMark(p.Head.SHA, names), 0
					_ = g.store.Save(b)
					continue
				}
				headState = "success"
			}
			// The conflict round makes a new head, so nothing that still runs at this one can lead to a merge.
			if headState == "pending" && p.MergeableState == "dirty" && !queued(b, p.Head.SHA) {
				log.Printf("%s: PR #%d is approved and conflicts with its base while checks still run: conflict round", b.ID, b.PR)
				g.gateConflict(ctx, b, p)
				_ = g.store.Save(b)
				continue
			}
			if ci.State != "success" || headState != "success" || (rerunTried(b, p.Head.SHA) && !ci.Idle) {
				continue
			}
			// A mark on an unproven PR is left from a queue that it is no longer in: the checks below take it, and never queue it again.
			if g.unproven(repo, ci) && !queued(b, p.Head.SHA) {
				if g.store.InStageFor(b.ID) > requiredGrace {
					g.parkUnproven(ctx, b, p, ci)
					_ = g.store.Save(b)
				}
				continue
			}
			if labelUnproven(p.Labels, ci) {
				continue
			}
			if g.holdForOwner(ctx, b) {
				_ = g.store.Save(b)
				continue
			}
			// A quorum has its own ruling.
			if ci.Ungated && !gs.quorum(n) && !ruledMerge(b, p.Head.SHA) && !queued(b, p.Head.SHA) {
				g.park(ctx, b, nil, p, fmt.Sprintf(ungatedWhy, p.Number, p.Base.Ref))
				_ = g.store.Save(b)
				continue
			}
			if queued(b, p.Head.SHA) {
				if g.inMergeQueue(ctx, b, p) {
					continue
				}
				if fresh, err := g.forge.GetPR(ctx, repo, b.PR); err == nil && fresh.Head.SHA == p.Head.SHA && fresh.MergeableState == "dirty" {
					log.Printf("%s: PR #%d left the merge queue with a conflict: conflict round", b.ID, b.PR)
					g.gateConflict(ctx, b, p)
					_ = g.store.Save(b)
					continue
				}
				hold, again := g.leftQueue(ctx, b, p)
				if hold {
					_ = g.store.Save(b)
				}
				if !again || g.unproven(repo, ci) {
					continue
				}
			} else if hold, _ := g.leftQueue(ctx, b, p); hold {
				_ = g.store.Save(b)
				continue
			}
			if extra {
				g.extraRuling(b, p, gs)
				_ = g.store.Save(b)
				continue
			}
			if g.store.Paused("merge") {
				continue
			}
			if g.mayBatch(ctx, repo, p, gs) {
				batch = append(batch, member{b, p})
				continue
			}
			if g.mergeNow(ctx, b, p) {
				break
			}
		}
		if g.cfg.Governor.BatchSize > 1 && !g.store.Paused("merge") {
			g.mergeBatch(ctx, repo, batch)
		}
	}
}

// mergeNow merges one PR that passed the gate. false: nothing was tried that
// should stop the next PR of this tick.
func (g *Governor) mergeNow(ctx context.Context, b *Bead, p *PRState) bool {
	if err := g.merge(ctx, b, b.PR, p.Head.SHA); errors.Is(err, errQueued) {
		log.Printf("%s: PR #%d enqueued in the merge queue", b.ID, b.PR)
		b.LastError = queuedMark(p.Head.SHA)
	} else if errors.Is(err, errConflict) {
		if !g.gateConflict(ctx, b, p) {
			_ = g.store.Save(b)
			return false
		}
	} else if err != nil && g.handleMergeRefusal(ctx, b, p, err) {
	} else if owners, ok := codeOwnerRefusal(err); ok {
		g.parkForCodeOwner(ctx, b, p, owners, err)
	} else if err != nil {
		log.Printf("%s: merge: %v", b.ID, err)
		b.LastError = mergeRefusedMark + err.Error()
		b.BackoffUntil = time.Now().Add(mergeRetryWait).Unix()
	} else {
		log.Printf("%s: merged PR #%d", b.ID, b.PR)
		b.Stage = StMerged

		b.resetConflicts()
	}
	_ = g.store.Save(b)
	return true
}

var requiredCheckRefusalRE = regexp.MustCompile(`(?i)required status check "([^"]+)" is failing`)

// refusalMessage is GitHub's text of a refused merge, or "" for another error.
func refusalMessage(err error) string {
	var he *HTTPError
	var qr queueRefusal
	var msg string
	switch {
	case errors.As(err, &qr):
		msg = string(qr)
	case errors.As(err, &he) && (he.Status == 405 || he.Status == 422):
		msg = he.Body
		var body struct {
			Message string `json:"message"`
		}
		if json.Unmarshal([]byte(he.Body), &body) == nil && body.Message != "" {
			msg = body.Message
		} else {
			msg = strings.ReplaceAll(msg, `\"`, `"`)
		}
	}
	return msg
}

func refusedRequiredChecks(err error) []string {
	msg := refusalMessage(err)
	var names []string
	seen := map[string]bool{}
	for _, m := range requiredCheckRefusalRE.FindAllStringSubmatch(msg, -1) {
		if m[1] != "" && !seen[m[1]] {
			seen[m[1]] = true
			names = append(names, m[1])
		}
	}
	return names
}

func failedCheckNames(checks []CheckRun) []string {
	var names []string
	seen := map[string]bool{}
	for _, c := range checks {
		if c.Status != "completed" || c.Conclusion == "success" || c.Conclusion == "skipped" || c.Conclusion == "neutral" || seen[c.Name] {
			continue
		}
		seen[c.Name] = true
		names = append(names, c.Name)
	}
	return names
}

func (g *Governor) handleMergeRefusal(ctx context.Context, b *Bead, p *PRState, err error) bool {
	return g.handleRefusedCheckNames(ctx, b, p, refusedRequiredChecks(err))
}

func (g *Governor) handleRefusedCheckNames(ctx context.Context, b *Bead, p *PRState, names []string) bool {
	if len(names) == 0 {
		return false
	}
	failed, pending, cerr := g.refusedCheckRuns(ctx, b.Repo, p.Head.SHA, names)
	if cerr != nil {
		return false
	}
	if pending {
		b.Stage = StPROpen
		b.LastError = "waiting for re-run of " + strings.Join(names, ", ")
		if rerunTried(b, p.Head.SHA) {
			b.BackoffUntil = 0
		} else {
			b.BackoffUntil = time.Now().Add(time.Minute).Unix()
		}
		return true
	}
	if len(failed) == 0 {
		return false
	}
	// The re-run did not help: no second worker is sent for this head.
	if others, _ := g.cfg.proofGate(b.Repo, failed).split(failed); len(others) > 0 &&
		b.Retries > 0 && carriesNoChange(b) && rerunTried(b, p.Head.SHA) {
		why := failedAfterRerun + " the fix round made no change (last feedback: ci): " + b.LastError
		if alreadyDone(b) {
			why = alreadyDoneWhy + failedAfterRerun + " the worker reports this PR's head already fixes the failing CI and made no change: " + b.LastError
		}
		b.BackoffUntil = 0
		g.park(ctx, b, nil, p, why)
		return true
	}
	if ids := g.forge.CancelledOnly(ctx, b.Repo, failed); len(ids) > 0 {
		if b.CIHandledSHA != p.Head.SHA && !rerunTried(b, p.Head.SHA) {
			if g.rerunRuns(ctx, b, p, ids, "merge refused over cancelled check") {
				b.Stage, b.LastError, b.BackoffUntil = StPROpen, "", 0
				return true
			}
			return false
		}
		if rerunTried(b, p.Head.SHA) {
			if g.deciderOn() && b.Decisions < g.cfg.Governor.MaxDecisions {
				b.CIHandledSHA = p.Head.SHA
				b.BackoffUntil = 0
				g.park(ctx, b, nil, p, "CI failed again after hive-lite re-ran the cancelled jobs on this head")
				return true
			}
			if b.CIHandledSHA != p.Head.SHA {
				b.Stage, b.LastError, b.BackoffUntil = StPROpen, refusedCIMark(p.Head.SHA, names), 0
				return true
			}
		}
		return false
	}
	if b.Retries > 0 && g.rerunUnchanged(ctx, b, p, failed) {
		return true
	}
	if b.Retries > 0 && alreadyDone(b) && g.deciderOn() && b.Decisions < g.cfg.Governor.MaxDecisions {
		b.BackoffUntil = 0
		g.park(ctx, b, nil, p, alreadyDoneWhy+"the worker reports this PR's head already fixes the failing CI and made no change: "+b.LastError)
		return true
	}
	if b.Retries > 0 && strings.Contains(b.LastError, errNoChange.Error()) && b.MalformedNoChange != 1 && g.deciderOn() && b.Decisions < g.cfg.Governor.MaxDecisions {
		b.BackoffUntil = 0
		g.park(ctx, b, nil, p, "the fix round made no change (last feedback: ci): "+b.LastError)
		return true
	}
	if b.CIHandledSHA != p.Head.SHA {
		b.Stage, b.LastError, b.BackoffUntil = StPROpen, refusedCIMark(p.Head.SHA, names), 0
		return true
	}
	return false
}

const ungatedWhy = "PR #%d is approved, but its base branch `%s` requires no checks, so nothing says which CI must be green there: rule whether to merge it"

const parkNoCI = "the reviewer approved, but the repo reports no CI on this PR"

var gateRecheck = 10 * time.Minute

const parkNoRequired = "the required check"

const requiredGrace = time.Hour

func missingRequired(ci CI) string {
	if !ci.Idle {
		return ""
	}
	for _, c := range ci.Checks {
		if c.Status == "expected" {
			return c.Name
		}
	}
	return ""
}

func gateParked(lastErr string) bool {
	return strings.Contains(lastErr, "(last feedback: ci)") || strings.HasPrefix(lastErr, parkNoCI) || strings.HasPrefix(lastErr, parkNoRequired+" ") ||
		strings.HasPrefix(lastErr, parkStuck+" ") || proofParked(lastErr) ||
		strings.Contains(lastErr, "MERGE refused: CI is failing")
}

func anyReported(checks []CheckRun) bool {
	for _, c := range checks {
		if c.Status != "expected" {
			return true
		}
	}
	return false
}

func (g *Governor) guarded(ctx context.Context, b *Bead, pr *PRState, hit string) {
	why := fmt.Sprintf("PR #%d changes the guarded path %s: only a person merges it", pr.Number, hit)
	if g.deciderOn() && b.Decisions < g.cfg.Governor.MaxDecisions {
		b.Stage, b.LastError = StNeedsHuman, why
		b.DecideWhy = why + guardedAsk
		return
	}
	g.escalateWith(ctx, b, whoOwner, why+"; "+ownerMerges, nil, false)
}

func (g *Governor) quorumReady(ctx context.Context, b *Bead, pr *PRState, gs gateState) (ready, extra bool) {
	n := g.cfg.quorumN()
	if !quorumMet(g.store, b, pr.Head.SHA, n) {
		b.Stage, b.Verdict, b.ReviewSHA = StPROpen, "", ""
		return false, false
	}
	if deciderMerged(g.store, b, pr.Head.SHA) {
		return true, false
	}
	if g.deciderOn() && b.Decisions < g.cfg.Governor.MaxDecisions {
		why := quorumWhy(pr, gs, n)
		b.Stage, b.LastError, b.DecideWhy = StNeedsHuman, why, why
		return false, false
	}
	if g.deciderOn() && b.ExtraRuling != extraDirected && b.ExtraRuling != pr.Head.SHA {
		return false, true
	}
	g.noRulingLeft(ctx, b, pr, gs)
	return false, false
}

func (g *Governor) noRulingLeft(ctx context.Context, b *Bead, pr *PRState, gs gateState) {
	what := gs.hit
	if what == "" {
		what = "a workflow the safety check flags"
	}
	g.escalateWith(ctx, b, whoOwner, fmt.Sprintf("PR #%d changes %s and its review quorum approved it, but no decider ruling is left to merge it; %s", pr.Number, what, ownerMerges), nil, false)
}

const extraDirected = "directed"

func (g *Governor) extraRuling(b *Bead, pr *PRState, gs gateState) {
	b.ExtraRuling, b.Decisions = pr.Head.SHA, g.cfg.Governor.MaxDecisions-1
	why := quorumWhy(pr, gs, g.cfg.quorumN()) + ". The item's rulings were used up; this is one more, for this approved head only"
	b.Stage, b.LastError, b.DecideWhy = StNeedsHuman, why, why
	log.Printf("%s: rulings used up, but the quorum approved %s and CI is green: one more ruling", b.ID, short(pr.Head.SHA))
}

var errGuarded = errors.New("guarded path")
