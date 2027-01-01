package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"
	"time"
)

type FollowUp struct {
	Repo        string `json:"repo"`
	Title       string `json:"title"`
	Body        string `json:"body"`
	Actionable  bool   `json:"actionable"`
	Fingerprint string `json:"fingerprint,omitempty"`

	labels []string
	fix    string // the unpushed change made for its findings: not posted (handFix)
}

type Decision struct {
	Decision    string     `json:"decision"`
	Direction   string     `json:"direction"`
	CloseReason string     `json:"close_reason"`
	KeepOpen    bool       `json:"keep_issue_open"`
	Who         string     `json:"who,omitempty"`
	DoneProbe   *DoneProbe `json:"done_probe,omitempty"`
	Until       string     `json:"until,omitempty"`
	Then        string     `json:"then,omitempty"`
	WaitsOn     []string   `json:"waits_on,omitempty"`
	FollowUps   []FollowUp `json:"follow_ups,omitempty"`
	// Post is the report an ESCALATE asks the owner to post upstream.
	Post         *UpstreamPost `json:"post,omitempty"`
	Rationale    string        `json:"rationale"`
	Evidence     []Evidence    `json:"evidence"`
	Run          *RunSpec      `json:"run,omitempty"`
	Base         string        `json:"base,omitempty"`
	InputFiles   *InputSpec    `json:"input_files,omitempty"`
	Agent        string        `json:"-"`
	RunID        string        `json:"-"`
	waitDeadline time.Time     `json:"-"`
	waitRun      int64         `json:"-"`
	// watch is what the run read, for the park of an ESCALATE.
	watch *CommentMark
}

func (r *Roles) Decide(ctx context.Context, b *Bead, issue *Issue, pr *PRState) (*Decision, error) {
	ref, err := r.forge.DefaultBranch(ctx, b.Repo)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errInfra, err)
	}
	base, itemBase, baseGone := ref, "", ""
	if pr != nil {
		if ref, err = r.git.PRRef(ctx, b.Repo, pr); err != nil {
			return nil, err
		}
		if pr.Base.Ref != base {
			itemBase = pr.Base.Ref
		}
	} else if set, err := r.store.Base(b.ID); err != nil {
		return nil, fmt.Errorf("%w: %w", errInfra, err)
	} else if set != "" {
		if itemBase, err = r.forge.checkBase(ctx, b.Repo, set); errors.Is(err, errBase) {
			baseGone = set
		} else if err != nil {
			return nil, err
		}
		if itemBase != "" {
			ref = "refs/heads/" + itemBase
		}
	}
	wt, err := r.git.Checkout(ctx, b.Repo, ref, strings.NewReplacer("/", "_", "#", "-").Replace(b.ID)+"-decide")
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errInfra, err)
	}
	defer wt.Remove()
	in := deciderInput{Repo: b.Repo, Issue: issue, Facts: facts(r.cfg, wt.Dir), Why: b.DecideWhy, Retries: b.Retries,
		Decisions: b.Decisions, RunsUsed: b.RunsUsed, RunsTotal: b.RunsTotal, Direction: b.Direction, DirectionInputs: b.DirectionInputs, LastError: b.LastError, RefusedChange: b.RefusedChange,
		Steps: b.stepsToRule(), Base: base, ItemBase: itemBase, BaseGone: baseGone, PR: pr, VerdictBody: b.VerdictBody, ReviewSHA: b.ReviewSHA, MergedFindings: b.MergedFindings, Now: time.Now()}
	if refuseDirect(b, pr) && !strings.Contains(in.Why, directedNoChangeWhy(directedAt(pr))) {
		where := "at this head"
		if pr == nil {
			where = "on this issue"
		}
		in.Why = directedNoChangeWhy(directedAt(pr)) + "another DIRECT " + where + " is refused.\n\nSince then: " + in.Why
	}
	if cs, err := r.forge.IssueComments(ctx, b.Repo, issue.Number); err == nil {
		in.Comments = cs
	}
	if pr != nil {
		in.Diff, in.Commits = wt.RangeDiff(ctx, pr.Base.Ref)
		if ci, err := r.forge.CIState(ctx, b.Repo, pr.Base.Ref, pr.Head.SHA); err == nil {
			in.CI = &ci
			failed := ci.Failed
			if len(failed) > 0 {
				behind := r.forge.behindGate(ctx, b.Repo, pr.Base.Ref, failed, ci.HeadFailures)
				failed = gateLast(withDescriptions(behind, r.cfg.PaC()), failed)
			}
			in.FailLogs = r.failLogs(ctx, b.Repo, failed)
		}
		if runs, err := r.forge.CheckRuns(ctx, b.Repo, pr.Head.SHA); err == nil {
			in.Checks = latestRuns(runs)
		}
		in.FailLogs += r.queueFailLogs(ctx, b)
	}
	watch := parkState(ctx, r.forge, r.store, b, issue) // before the follow-ups are shown
	if in.Related, err = r.relatedNote(ctx, b); err != nil {
		return nil, fmt.Errorf("%w: related issues: %w", errInfra, err)
	}
	prompt := deciderPrompt(r.cfg, in)
	var errs []string
	infra := true
	allRunRefRejections := true
	for _, name := range r.order("decider", r.cfg.Roles.Decider) {
		if r.cooling(name) {
			continue
		}
		res, runID := r.step(ctx, b, "decider", r.cfg.Agents[name], wt.Dir, prompt, deciderSchema)
		if res.Err != nil && !outage(res) && !errors.Is(res.Err, errLimit) {
			infra = false
		}
		var d Decision
		if res.Err == nil && (res.Status != "succeeded" || json.Unmarshal(res.Answer, &d) != nil || d.Decision == "") {
			res.Err = fmt.Errorf("no valid decision (%s)", res.Status)
			infra = false
		}
		if res.Err == nil && d.Decision == "DIRECT" && strings.TrimSpace(d.Direction) == "" {
			res.Err = errors.New("DIRECT without a direction")
			infra = false
		}
		if res.Err == nil && d.Decision == "DIRECT" && refuseDirect(b, pr) {
			refused := directRefused
			if pr == nil {
				refused = directRefusedOnIssue
			}
			res.Err = errors.New(refused)
			infra = false
			prompt += rejectedNote(refused)
		}
		if p := r.cfg.e2eProof(b.Repo); res.Err == nil && d.Decision == "DIRECT" && p != nil {
			var description string
			if pr != nil {
				description = pr.Body
			}
			if p.asksForLine(d.Direction, description) {
				res.Err = fmt.Errorf("%w: %s", errProofLine, p.proofLineRefusal(b, pr))
				infra = false
				prompt += rejectedNote(res.Err.Error())
			}
		}
		if res.Err == nil {
			if err := r.forge.checkInputs(ctx, &d); err != nil {
				res.Err = err
				infra = infra && errors.Is(err, errInfra)
				prompt += rejectedNote(err.Error())
			}
		}
		if res.Err == nil && d.Decision == "RUN" {
			why := checkRun(d.Run, wt.Dir, base, pr, r.cfg.Governor.AllowPublish, r.cfg.PaC())
			if b.RunsTotal >= maxRunAttempts {
				why = fmt.Sprintf("this item has had its %d total RUNs; rule on what they showed", maxRunAttempts)
			} else if b.RunsUsed >= maxRuns {
				why = fmt.Sprintf("this item has had its %d RUNs in this failure streak; rule on what they showed", maxRuns)
			}
			if why == "" {
				var err error
				if d.waitRun, why, err = r.forge.runToWait(ctx, b.Repo, *d.Run, base, pr, r.cfg.PaC()); err != nil {
					res.Err = fmt.Errorf("%w: looking up the run of %s to wait for: %w", errInfra, d.Run.Workflow, err)
				}
			}
			if why != "" {
				refRefusal := !isPaC(d.Run.Workflow, r.cfg.PaC().Prefix) &&
					why == runRefRefusal(d.Run.Ref, base, pr)
				res.Err = fmt.Errorf("run refused: %s", why)
				if refRefusal {
					res.Err = fmt.Errorf("%w: %w", errRunRefRejected, res.Err)
				}
				infra = false
				prompt += "\nThe previous decider's RUN was refused by hive-lite: " + why + ". "
				if refRefusal {
					prompt += "Rule again, using only a ref explicitly allowed above.\n"
				} else {
					prompt += "Correct the RUN or choose a different decision.\n"
				}
			}
		}
		if res.Err == nil && d.Decision == "WAIT_UNTIL" {
			d.waitDeadline = in.Now.Add(maxWait + waitGrace)
			_, why := checkWaitUntil(&d, time.Now())
			if why == "" {
				_, why = blockerRefs(r.cfg, b, &d)
			}
			if why != "" {
				res.Err = errors.New("wait refused: " + why)
				infra = false
			}
		}
		if res.Err == nil {
			if why := checkFollowUps(r.cfg, &d); why != "" {
				res.Err = errors.New("follow_ups refused: " + why)
				infra = false
			}
		}
		if res.Err == nil {
			if why := checkPost(&d); why != "" {
				res.Err = errors.New("post refused: " + why)
				infra = false
				prompt += rejectedNote(res.Err.Error())
			}
		}
		if res.Err == nil {
			if _, err := r.forge.checkRulingBase(ctx, b, pr, &d); err != nil {
				res.Err = err
				infra = infra && errors.Is(err, errInfra)
				prompt += rejectedNote(err.Error())
			}
		}
		if res.Err == nil {
			if err := r.checkEvidence(ctx, b, pr, wt, &d); err != nil {
				res.Err = err
				infra = infra && errors.Is(err, errInfra)
			}
		}
		if res.Err != nil {
			allRunRefRejections = allRunRefRejections && errors.Is(res.Err, errRunRefRejected)
			errs = append(errs, name+": "+res.Err.Error())
			continue
		}
		d.Agent, d.RunID, d.watch = name, runID, &watch
		log.Printf("%s: decider %s: %s", b.ID, name, d.Decision)
		return &d, nil
	}
	if len(errs) == 0 {
		return nil, fmt.Errorf("%w: every decider agent is cooling down", errLimit)
	}
	if allRunRefRejections {
		return nil, fmt.Errorf("%w: %s", errRunRefRejected, strings.Join(errs, "; "))
	}
	if infra {
		return nil, fmt.Errorf("%w: %s", errInfra, strings.Join(errs, "; "))
	}
	return nil, errors.New(strings.Join(errs, "; "))
}

var errRunRefRejected = errors.New("RUN ref rejected")

// failLogChecks is how many failed checks' logs failLogs gives.
const failLogChecks = 3

func (r *Roles) failLogs(ctx context.Context, repo string, failed []CheckRun) string {
	const budget = 4000
	var s strings.Builder
	for i, c := range failed {
		if i == failLogChecks {
			break
		}
		if lg := r.forge.CheckLogTail(ctx, repo, c, budget); lg != "" {
			fmt.Fprintf(&s, "#### %s (%s)\n```\n%s\n```\n", checkName(c.Name), c.Conclusion, inUntrusted(fence(lg)))
		}
	}
	return s.String()
}

const maxFollowUps = 10

func checkFollowUps(cfg *Config, d *Decision) string {
	if len(d.FollowUps) == 0 {
		return ""
	}
	if d.Decision == "RUN" {
		return "RUN cannot file follow-up issues; rule DIRECT, MERGE, CLOSE_ISSUE, WAIT_UNTIL, or ESCALATE"
	}
	if len(d.FollowUps) > maxFollowUps {
		return fmt.Sprintf("too many follow-up issues (%d, max %d)", len(d.FollowUps), maxFollowUps)
	}
	for i, f := range d.FollowUps {
		if _, ok := cfg.managedRepo(f.Repo); !ok {
			return fmt.Sprintf("repo %q is not in this spoke's or a peer spoke's roster", f.Repo)
		}
		if strings.TrimSpace(f.Title) == "" {
			return fmt.Sprintf("follow_ups[%d] has an empty title", i)
		}
		if strings.TrimSpace(f.Body) == "" {
			return fmt.Sprintf("follow_ups[%d] has an empty body", i)
		}
	}
	return ""
}

type blocker struct {
	Repo   string
	Number int
	Note   string
}

func blockerRefs(cfg *Config, b *Bead, d *Decision) ([]blocker, string) {
	if len(d.WaitsOn) > maxFollowUps {
		return nil, fmt.Sprintf("too many issues in waits_on (%d, max %d)", len(d.WaitsOn), maxFollowUps)
	}
	var out []blocker
	for _, ref := range d.WaitsOn {
		m := refRE.FindStringSubmatch(strings.TrimSpace(ref))
		if m == nil {
			return nil, fmt.Sprintf(`waits_on %q is not a reference like "owner/repo#123"`, ref)
		}
		repo, ok := cfg.managedRepo(firstNonEmpty(m[1], b.Repo))
		if !ok {
			return nil, fmt.Sprintf("waits_on: repo %q is not in this spoke's or a peer spoke's roster", m[1])
		}
		n, err := strconv.Atoi(m[2])
		if err != nil {
			return nil, fmt.Sprintf("waits_on %q has no valid issue number", ref)
		}
		if strings.EqualFold(repo, b.Repo) && n == b.Issue {
			return nil, "waits_on names the item itself"
		}
		if bl := (blocker{Repo: repo, Number: n}); !slices.Contains(out, bl) {
			out = append(out, bl)
		}
	}
	return out, ""
}
