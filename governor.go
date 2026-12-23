package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Governor struct {
	cfg   *Config
	store *Store
	forge *Forge
	roles *Roles

	contrib *ContributeHub

	kick chan struct{}
	mu   sync.Mutex
	jobs map[string]*Job

	tune      *tuner
	tuneCI    *ciTuner
	tuned     int
	unslotted int

	triedLeft map[string]bool
	covered   map[string]bool

	lastTick, tickTook time.Time
	tickDur            time.Duration
	load               map[string]string
	tickErr            string
}

type Job struct {
	Bead    string    `json:"bead"`
	Role    string    `json:"role"`
	Why     string    `json:"why"`
	Started time.Time `json:"started"`
}

func newGovernor(cfg *Config, store *Store, forge *Forge, roles *Roles) *Governor {
	g := &Governor{cfg: cfg, store: store, forge: forge, roles: roles, kick: make(chan struct{}, 1),
		jobs: map[string]*Job{}, load: map[string]string{}, triedLeft: map[string]bool{}, covered: map[string]bool{},
		tune: newTuner(cfg, store), tuneCI: newCITuner(cfg, store)}
	if g.tune != nil {
		g.tuned = g.tune.limit
	}
	return g
}

func (g *Governor) maxParallel() int {
	if g.tune != nil {
		return g.tuned
	}
	return g.cfg.Governor.MaxParallel
}

func (g *Governor) Loop(ctx context.Context) {
	t := time.NewTicker(time.Duration(g.cfg.Forge.PollIntervalSec) * time.Second)
	defer t.Stop()
	for {
		g.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-g.kick:
		}
	}
}

func (g *Governor) Poke() {
	select {
	case g.kick <- struct{}{}:
	default:
	}
}

type candidate struct {
	bead    *Bead
	issue   *Issue
	pr      *PRState
	role    string
	fb      *Feedback
	covered bool
	upkeep  bool
}

func (g *Governor) Tick(ctx context.Context) {
	start := time.Now()
	type result struct {
		c   []candidate
		err error
	}
	results := make([]result, len(g.cfg.Forge.Repos))
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for i, repo := range g.cfg.Forge.Repos {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if g.forge.Renamed(ctx, repo) {
				return
			}
			c, err := g.reconcile(ctx, repo)
			results[i] = result{c, err}
		}()
	}
	wg.Wait()
	var cands []candidate
	var errs []string
	quota := false
	for i, r := range results {
		switch {
		case errors.Is(r.err, errQuota):
			quota = true
		case r.err != nil:
			log.Printf("%s: %v", g.cfg.Forge.Repos[i], r.err)
			errs = append(errs, g.cfg.Forge.Repos[i]+": "+r.err.Error())
		}
		cands = append(cands, r.c...)
	}
	if quota {
		errs = append([]string{"github quota exhausted (shared App installation); waiting for reset"}, errs...)
	}
	go g.roles.probeCooled(ctx)
	since, _ := g.store.StageSince()
	rank(cands, since)
	spent, _ := g.store.SpendSince(startOfDayUTC(time.Now()))
	overBudget := g.cfg.Governor.BudgetUSDDaily > 0 && spent >= g.cfg.Governor.BudgetUSDDaily
	g.mu.Lock()
	g.unslotted = 0
	g.mu.Unlock()
	dispatched := 0
	for _, c := range cands {
		if overBudget {
			break
		}
		if g.dispatch(ctx, c, cands...) {
			dispatched++
		}
	}
	if g.tuneCI != nil {
		g.tuneCI.run(ctx, g.forge, time.Now())
	}
	if g.tune != nil {
		g.mu.Lock()
		running, waiting := len(g.jobs), g.unslotted
		g.mu.Unlock()
		g.tune.tick(time.Now(), running, waiting)
		g.mu.Lock()
		g.tuned = g.tune.limit
		g.mu.Unlock()
	}
	g.mergeGate(ctx)
	g.mu.Lock()
	g.lastTick, g.tickDur = start, time.Since(start)
	g.tickErr = ""
	if len(errs) > 0 {
		g.tickErr = errs[0]
	}
	g.mu.Unlock()
	if len(cands) > 0 || overBudget {
		log.Printf("tick: %d candidates, %d dispatched, spend today $%.2f%s (%s)", len(cands), dispatched, spent,
			map[bool]string{true: " OVER BUDGET", false: ""}[overBudget], time.Since(start).Round(time.Millisecond))
	}
}

func (c candidate) kind() string {
	if c.role == "worker" && c.fb != nil {
		return "fix"
	}
	return c.role
}

func (g *Governor) running(id string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.jobs[id] != nil
}

type covers struct {
	g     *Governor
	repo  string
	asked map[int]coverAnswer
}

type coverAnswer struct {
	covered bool
	err     error
}

func (c *covers) ask(ctx context.Context, issue int) (bool, error) {
	if a, ok := c.asked[issue]; ok {
		return a.covered, a.err
	}
	covered, err := c.g.forge.OpenPRCovers(ctx, c.repo, issue)
	c.asked[issue] = coverAnswer{covered, err}
	id := beadID(c.repo, issue)
	if err != nil {
		log.Printf("%s: waits: does an open PR cover it: %v", id, err)
		return covered, err
	}
	c.g.mu.Lock()
	was := c.g.covered[id]
	if covered {
		c.g.covered[id] = true
	} else {
		delete(c.g.covered, id)
	}
	c.g.mu.Unlock()
	if covered && !was {
		log.Printf("%s: waits: an open PR covers it", id)
	}
	return covered, nil
}

func (c *covers) freesSlot(ctx context.Context, issue int) bool {
	covered, err := c.ask(ctx, issue)
	return covered && err == nil
}

func (c *covers) count() int {
	n := 0
	for _, a := range c.asked {
		if a.covered && a.err == nil {
			n++
		}
	}
	return n
}

func (g *Governor) reconcile(ctx context.Context, repo string) ([]candidate, error) {
	issues, err := g.forge.ActionableIssues(ctx, repo)
	if err != nil {
		return nil, err
	}
	prs, all, err := g.forge.OpenPRs(ctx, repo)
	if err != nil {
		return nil, err
	}
	follows, err := g.reconcileBundles(ctx, repo, issues, prs)
	if err != nil {
		return nil, err
	}
	if adopted, err := g.store.Beads("repo = ? AND pr_number > 0 AND stage IN (?, ?, ?, ?, ?)", repo, StPROpen, StFixing, StMergeReady, StNeedsHuman, StWaiting); err == nil {
		for _, b := range adopted {
			if prs[b.Issue] == nil && all[b.PR] != nil && !follows[b.Issue] {
				prs[b.Issue] = all[b.PR]
			}
		}
	}
	g.carryOnLeft(ctx, repo, prs, all)
	mainBreakages, err := g.groupMainBreakages(ctx, repo, issues, prs)
	if err != nil {
		log.Printf("%s: main-wide failure grouping: %v", repo, err)
		mainBreakages = nil
	}
	parked, sleeping := 0, 0
	now := time.Now().Unix()
	for issue := range prs {
		b, err := g.store.Bead(beadID(repo, issue))
		switch {
		case err != nil || b == nil:
		case b.Stage == StNeedsHuman && b.Escalated:
			parked++
		case b.Stage == StWaiting && b.WaitUntil > now:
			sleeping++
		case mainBreakages[issue] > 0:
			sleeping++
		}
	}
	load := "idle"
	g.tuneCI.used(repo, len(prs)-parked-sleeping)
	switch {
	case len(prs)-parked-sleeping >= g.openPRCap(repo):
		load = "drain"
	case len(prs) > 0:
		load = "busy"
	}

	queued, err := g.store.Beads("repo = ? AND stage IN (?, ?) AND pr_number IS NULL", repo, StActionable, StClaimed)
	if err != nil {
		return nil, err
	}
	room := g.cfg.queueCap(repo)
	cover := &covers{g: g, repo: repo, asked: map[int]coverAnswer{}}
	listed := map[int]*Issue{}
	for i := range issues {
		listed[issues[i].Number] = &issues[i]
	}
	for _, b := range queued {
		if g.running(b.ID) || follows[b.Issue] {
			room--
			continue
		}
		is := listed[b.Issue]
		switch {
		case is == nil && len(issues) < 100:
			b.Stage, b.LastError = StClosed, "the issue is closed or no longer labelled actionable"
		case is != nil && g.cfg.parkedFor(is.Labels):
			b.Stage, b.Escalated, b.LastError = StNeedsHuman, true, parkedByLabel
			b.DoneProbe = ""
		case prs[b.Issue] == nil && !(g.contrib != nil && g.store.Leased(b.ID)) && cover.freesSlot(ctx, b.Issue):
			continue
		default:
			room--
			continue
		}
		log.Printf("%s: leaves the queue: %s", b.ID, b.Stage)
		if err := g.store.Save(b); err != nil {
			return nil, err
		}
	}
	waiting := 0

	var out []candidate
	var named map[int]bool
	if g.cfg.bundleCap(repo) > 1 {
		named = namedByPRs(all)
	}
	seen := map[string]bool{}
	for i := range issues {
		is := &issues[i]
		if follows[is.Number] {
			continue
		}
		if hasLabel(is.Labels, g.cfg.Labels.Hold) {
			continue
		}
		if known, err := g.store.Bead(beadID(repo, is.Number)); err != nil {
			return out, err
		} else if known == nil {
			if g.cfg.parkedFor(is.Labels) {
				continue
			}
			if room <= 0 {
				waiting++
				continue
			}
			if prs[is.Number] != nil || !cover.freesSlot(ctx, is.Number) {
				room--
			}
		}
		b, err := g.store.Ensure(repo, is.Number, is.Title, is.HTMLURL)
		if err != nil {
			return out, err
		}
		seen[b.ID] = true
		if g.running(b.ID) {
			continue
		}
		pr := prs[is.Number]
		if issue, ok := mainBreakages[is.Number]; ok {
			g.parkForMainBreakage(ctx, b, is, issue)
			if err := g.store.Save(b); err != nil {
				return out, err
			}
			continue
		}
		if c, ok := g.step(ctx, b, is, pr, load); ok && !g.guardedBundle(ctx, c) {
			c.covered = named[is.Number]
			wait := false
			if c.role == "worker" && c.pr == nil {
				byPR, err := cover.ask(ctx, is.Number)
				wait = byPR || err != nil
			}
			if !wait {
				out = append(out, c)
			}
		}
		if err := g.store.Save(b); err != nil {
			return out, err
		}
	}
	show := load
	if parked > 0 {
		show += fmt.Sprintf(" · %d PRs wait on a person (no slot held)", parked)
	}
	if sleeping > 0 {
		show += fmt.Sprintf(" · %d PRs wait on a ruling's date (no slot held)", sleeping)
	}
	if waiting > 0 {
		show += fmt.Sprintf(" · %d waiting for a queue slot", waiting)
	}
	if covered := cover.count(); covered > 0 {
		show += fmt.Sprintf(" · %d waiting for an open PR that covers it", covered)
	}
	g.mu.Lock()
	g.load[repo] = show
	g.mu.Unlock()

	open, err := g.store.Beads("repo = ? AND stage IN (?, ?, ?, ?, ?)", repo, StPROpen, StFixing, StMergeReady, StNeedsHuman, StWaiting)
	if err != nil {
		return out, err
	}
	for _, b := range open {
		if b.PR == 0 || prs[b.Issue] != nil || g.running(b.ID) || follows[b.Issue] {
			continue
		}
		p, err := g.forge.GetPR(ctx, repo, b.PR)
		if err != nil {
			continue
		}
		if p.Merged {
			b.Stage, b.WaitUntil, b.WaitThen = StMerged, 0, ""
			b.resetConflicts()
		} else if p.State == "closed" || p.Head.SHA == "" {
			b.Stage, b.LastError, b.PR, b.WaitUntil, b.WaitThen = StNeedsHuman, "PR closed without merge", 0, 0, ""
		}
		_ = g.store.Save(b)
	}
	return out, nil
}

func (g *Governor) step(ctx context.Context, b *Bead, is *Issue, pr *PRState, load string) (candidate, bool) {
	gc := g.cfg.Governor
	proof := g.e2eProof(ctx, b, pr)
	if proof == proofAdded {
		return candidate{}, false
	}
	if b.Plumb != "" {
		return g.followRun(ctx, b, is, pr)
	}
	if g.contrib != nil && g.store.Leased(b.ID) {
		return candidate{}, false
	}
	needsHuman := g.cfg.parkedFor(is.Labels)
	if !(b.Stage == StNeedsHuman && b.Escalated && needsHuman) {
		b.MergeWait = ""
	}
	if b.Stage == StWaiting {
		if issue, ok := mainBreakageWaitIssue(b.WaitThen); ok {
			if needsHuman || time.Now().Unix() < b.WaitUntil {
				return candidate{}, false
			}
			dependency, err := g.forge.GetIssue(ctx, b.Repo, issue)
			if err != nil {
				log.Printf("%s: check main-wide breakage issue #%d: %v", b.ID, issue, err)
				b.WaitUntil = time.Now().Add(mainBreakageRecheck).Unix()
				return candidate{}, false
			}
			if dependency.State != "closed" {
				b.WaitUntil = time.Now().Add(mainBreakageRecheck).Unix()
				return candidate{}, false
			}
			b.WaitUntil, b.WaitThen = 0, ""
			b.Stage = StPROpen
			b.LastError = fmt.Sprintf("main-wide breakage issue #%d closed; checking this item again", issue)
			log.Printf("%s: main-wide breakage issue #%d closed: resuming", b.ID, issue)
		} else {
			if needsHuman || time.Now().Unix() < b.WaitUntil {
				return candidate{}, false
			}
			why := fmt.Sprintf("the wait until %s ended; check what you noted:\n%s",
				time.Unix(b.WaitUntil, 0).UTC().Format(time.RFC3339), b.WaitThen)
			b.WaitUntil, b.WaitThen, b.BackoffUntil = 0, "", 0
			log.Printf("%s: wait ended: back to the decider", b.ID)
			if b.Decisions >= gc.MaxDecisions || !g.deciderOn() {
				g.escalate(ctx, b, why)
				return candidate{}, false
			}
			b.Stage, b.DecideWhy, b.LastError = StNeedsHuman, why, ""
			return candidate{bead: b, issue: is, pr: pr, role: "decider"}, true
		}
	}
	if g.addMissedLabel(ctx, b) {
		return candidate{}, false
	}
	if b.Stage == StNeedsHuman && b.Escalated && needsHuman {
		if !g.queued(b) {
			if hasLabel(is.Labels, g.cfg.Labels.NeedsHuman) && g.cfg.Governor.Maintainer != "" {
				g.queue(ctx, b, whoOwner, true)
			} else if hasLabel(is.Labels, g.cfg.Labels.Operator) && g.cfg.Governor.OperatorProject != "" {
				g.queue(ctx, b, whoOperator, true)
			}
		}
		g.fixProbeComment(ctx, b, is)
		if c := g.maintainerAnswer(ctx, b, is); c != nil {
			_ = g.unlabel(ctx, "", b, is)
			g.queue(ctx, b, "", false)
			log.Printf("%s: %s answered: out of the queue", b.ID, c.User.Login)
			_ = g.store.RestartStage(b.ID)
			b.Retries, b.Escalated, b.BackoffUntil, b.Decisions, b.RunsUsed, b.MalformedNoChange = 0, false, 0, 0, 0, 0
			b.resetConflicts()
			b.DirectedNoChangeSHA = ""
			g.store.ForgetConflicts(b.ID)
			b.DecideWhy = fmt.Sprintf(answeredWhy+" (%s, issuecomment-%d); rule on that answer:\n%s", c.User.Login, c.ID, trunc(c.Body, 3000))
			b.LastError = b.DecideWhy
			g.store.SetCommentMark(b.Repo, b.Issue, operatorRetryMark, CommentMark{})
			if g.deciderOn() {
				return candidate{bead: b, issue: is, pr: pr, role: "decider"}, true
			}
			needsHuman = false
		} else if strings.HasPrefix(b.DecideWhy, unansweredWhy) && g.deciderOn() {
			if time.Now().Unix() < b.BackoffUntil {
				return candidate{}, false
			}
			return candidate{bead: b, issue: is, pr: pr, role: "decider"}, true
		} else if why := g.probeReleased(ctx, b, is); why != "" {
			g.queue(ctx, b, "", false)
			_ = g.store.RestartStage(b.ID)
			b.Retries, b.Escalated, b.BackoffUntil, b.Decisions, b.RunsUsed, b.MalformedNoChange = 0, false, 0, 0, 0, 0
			b.ConflictRounds, b.ConflictUnproven = 0, 0
			g.store.ForgetConflicts(b.ID)
			b.DecideWhy, b.LastError = why, why
			g.store.SetCommentMark(b.Repo, b.Issue, operatorRetryMark, CommentMark{})
			g.store.SetCommentMark(b.Repo, b.Issue, escalationMarker, CommentMark{})
			return candidate{bead: b, issue: is, pr: pr, role: "decider"}, true
		} else if g.operatorRetryDue(b, is) {
			b.DecideWhy = unansweredWhy + "; rule again on the state of today. If the old obstacle is still there, prefer a step that agents can take (DIRECT, RUN, WAIT_UNTIL or CLOSE_ISSUE). ESCALATE again only if a person must act. The earlier reason:\n" + trunc(b.LastError, 3000)
			b.Retries, b.BackoffUntil, b.Decisions, b.RunsUsed, b.MergedOpenRounds, b.MalformedNoChange = 0, 0, 0, 0, 0, 0
			b.ConflictRounds, b.ConflictUnproven = 0, 0
			g.store.ForgetConflicts(b.ID)
			return candidate{bead: b, issue: is, pr: pr, role: "decider"}, true
		} else if pr != nil && quorumParked(b.parkedWhy()) && g.unparkForQuorum(ctx, b, is, pr) {
			needsHuman = false
		} else if pr != nil && (b.MergeWait != "" || mergeOnly(b.LastError)) {
			return g.keepMergeable(ctx, b, is, pr)
		} else if !gateParked(b.LastError) || pr == nil {
			return candidate{}, false
		}
	}
	if b.Stage == StActionable && pr == nil && !needsHuman && b.Decisions == 0 && b.Direction == "" && b.DecideWhy == "" &&
		g.deciderOn() && g.cfg.Intake.Decision != "" && hasLabel(is.Labels, g.cfg.Intake.Decision) {
		b.Stage, b.DecideWhy = StNeedsHuman, triageDecision
	}
	if (b.Stage == StPROpen || b.Stage == StFixing || b.Stage == StMergeReady) && pr != nil && !g.running(b.ID) {
		coolingWait := b.LastError == errLimit.Error() || strings.HasPrefix(b.LastError, errLimit.Error()+":")
		if d := g.store.InStageFor(b.ID); d > stallAfter && !coolingWait {
			why := fmt.Sprintf("stalled in %s for %s with no progress", b.Stage, d.Round(time.Minute))
			if b.LastError != "" {
				why += "; last error: " + b.LastError
			}
			log.Printf("%s: %s", b.ID, why)
			return g.park(ctx, b, is, pr, why)
		}
	}
	if b.Stage == StNeedsHuman && b.Escalated && !needsHuman {
		b.DirectedNoChangeSHA = ""
	}
	reviewAgain := false
	if b.Stage == StNeedsHuman && !needsHuman && pr != nil {
		if n := neededAt(b, pr.Head.SHA); n != nil && (b.Escalated || strings.HasPrefix(b.DecideWhy, noPushHelps) && n.edited(pr)) {
			dropBlocker(b, pr)
			b.DecideWhy = ""
			if !b.Escalated {
				b.Stage, b.LastError = StPROpen, ""
			}
			reviewAgain = true
		}
	}
	capRetry := b.Escalated && !needsHuman && strings.Contains(b.LastError, parkConflictCap)
	if b.Stage == StNeedsHuman && b.DecideWhy == "" && g.deciderOn() && b.Decisions < gc.MaxDecisions && decidable(b) && !capRetry && !reviewAgain {
		b.DecideWhy = "it was parked for a human: " + b.LastError
	}
	if b.Stage == StNeedsHuman && b.DecideWhy != "" && g.deciderOn() {
		if time.Now().Unix() < b.BackoffUntil {
			return candidate{}, false
		}
		return candidate{bead: b, issue: is, pr: pr, role: "decider"}, true
	}
	if b.Stage == StNeedsHuman && b.Escalated && needsHuman && pr != nil && gateParked(b.LastError) && time.Now().Unix() >= b.BackoffUntil {
		b.BackoffUntil = time.Now().Add(gateRecheck).Unix()
		if ci, err := g.forge.CIState(ctx, b.Repo, pr.Head.SHA); err == nil && ci.State == "success" &&
			!(strings.HasPrefix(b.LastError, parkStuck+" ") && g.stuckHolds(b, pr.Head.SHA, ci)) {
			if err := g.unlabel(ctx, "", b, is); err == nil {
				why, _, _ := strings.Cut(b.LastError, "\n")
				log.Printf("%s: parked PR #%d passes the merge gate now: back in the pipeline", b.ID, pr.Number)
				b.Retries, b.Escalated, b.LastError, b.BackoffUntil, b.Decisions, b.DecideWhy, b.RunsUsed, b.MalformedNoChange = 0, false, "", 0, 0, "", 0, 0
				b.Stage, needsHuman = StPROpen, false
				dropBlocker(b, pr)
				g.status(ctx, "", b, fmt.Sprintf(
					"🐝 hive-lite: the required checks pass now on %s, so this PR goes back into the pipeline (review, then the merge gate). It was parked because: %s", short(pr.Head.SHA), why), "")
				g.queue(ctx, b, "", false)
			}
		}
	}
	if b.Stage == StNeedsHuman && b.Escalated && !needsHuman {
		b.Retries, b.Escalated, b.LastError, b.BackoffUntil, b.Decisions, b.RunsUsed, b.MalformedNoChange = 0, false, "", 0, 0, 0, 0
		b.resetConflicts()
		b.MergedOpenRounds = 0
		g.store.ForgetConflicts(b.ID)
		b.Direction, b.DirectionPending = "", false
		if assigned(is, g.cfg.Governor.Maintainer) {
			g.queue(ctx, b, "", false)
		}
		b.Stage = StActionable
		if pr != nil {
			b.Stage = StPROpen
		}
	}
	if b.Stage == StClosed && !needsHuman && pr == nil && g.store.InStageFor(b.ID) > reopenGrace {
		log.Printf("%s: reopened: starting again", b.ID)
		totalRuns := b.RunsTotal
		*b = Bead{ID: b.ID, Ref: b.Ref, Title: b.Title, Repo: b.Repo, Issue: b.Issue, Stage: StActionable, RunsTotal: totalRuns}
	}
	if b.Stage == StMerged && !needsHuman && b.PR != 0 {
		if !strings.HasPrefix(b.LastError, mergedOpenMark) {
			b.LastError = fmt.Sprintf("%s%d", mergedOpenMark, b.PR)
			b.BackoffUntil = time.Now().Add(nextPartGrace).Unix()
			return candidate{}, false
		}
		if time.Now().Unix() < b.BackoffUntil {
			return candidate{}, false
		}
		if g.deciderOn() {
			merged := b.PR
			if b.MergedOpenRounds < maxMergedOpenRounds {
				b.MergedOpenRounds++
				b.Decisions, b.Retries = 0, 0
			}
			b.RunsUsed, b.RunsLastSpec = 0, ""
			b.PR, b.HeadSHA = 0, ""
			b.Direction, b.DirectionPending = "", false
			return g.park(ctx, b, is, nil, fmt.Sprintf("PR #%d merged and the issue is still open: is anything left to do (DIRECT), something to run or wait for, or is it done (CLOSE_ISSUE)?", merged))
		}
		log.Printf("%s: PR #%d merged and the issue is still open: next part", b.ID, b.PR)
		totalRuns := b.RunsTotal
		*b = Bead{ID: b.ID, Ref: b.Ref, Title: b.Title, Repo: b.Repo, Issue: b.Issue,
			Stage: StActionable, LastError: fmt.Sprintf("%s%d", nextPartMark, b.PR), RunsTotal: totalRuns}
	}
	if needsHuman || b.Stage == StNeedsHuman || b.Stage == StWaiting || b.Stage == StMerged || b.Stage == StClosed {
		return candidate{}, false
	}
	if time.Now().Unix() < b.BackoffUntil {
		return candidate{}, false
	}
	if pr == nil {
		if b.PR != 0 {
			if p, err := g.forge.GetPR(ctx, b.Repo, b.PR); err == nil && p.Merged {
				b.Stage = StMerged

				b.resetConflicts()
				return candidate{}, false
			}
		}
		if b.Stage != StActionable && b.Stage != StClaimed {
			b.Stage = StActionable
			b.PR, b.HeadSHA = 0, ""
		}
		malformedReport := b.MalformedNoChange == 1
		if b.Retries > 0 && alreadyDone(b) && g.deciderOn() {
			return g.park(ctx, b, is, pr, alreadyDoneWhy+"the worker reports the issue is already satisfied on the default branch and made no change: "+b.LastError)
		}
		if b.Retries > 0 && strings.Contains(b.LastError, errNoChange.Error()) && !malformedReport && g.deciderOn() {
			if b.Direction != "" {
				g.escalate(ctx, b, "the worker made no change after the decider's ruling: "+b.LastError)
				return candidate{}, false
			}
			if b.Decisions < gc.MaxDecisions {
				return g.park(ctx, b, is, pr, "the worker made no change: "+b.LastError)
			}
		}
		if b.Retries >= gc.MaxRetries && !malformedReport {
			return g.park(ctx, b, is, pr, "the worker failed "+fmt.Sprint(b.Retries)+" times: "+b.LastError)
		}
		if load == "drain" {
			return candidate{}, false
		}
		return candidate{bead: b, issue: is, role: "worker"}, true
	}

	b.PR = pr.Number
	if g.roles.headLags(b.ID, pr.Head.SHA) {
		return candidate{}, false
	}
	if g.contrib != nil && g.store.ConflictPushed(b.ID, pr.Number, pr.Head.SHA) {
		b.countConflict(true)
	}
	if pr.Head.SHA != b.HeadSHA {
		b.HeadSHA = pr.Head.SHA
		if strings.Contains(b.LastError, errNoChange.Error()) || reviewFails(b.LastError) > 0 {
			b.LastError, b.MalformedNoChange = "", 0
		}
	}
	if b.ConflictUnproven > 0 {
		if p, err := g.forge.GetPR(ctx, b.Repo, pr.Number); err == nil && p.Head.SHA == pr.Head.SHA && p.mergesCleanly() {
			b.proveConflicts()
		}
	}
	if b.Stage == StActionable || b.Stage == StClaimed {
		b.Stage = StPROpen
	}
	inQueue := sync.OnceValue(func() bool { return g.inMergeQueue(ctx, b, pr) })
	if b.Stage == StMergeReady && queued(b, pr.Head.SHA) && inQueue() {
		return candidate{}, false
	}
	fix := func(fb *Feedback) (candidate, bool) {
		if inQueue() {
			return candidate{}, false
		}
		malformedReport := b.MalformedNoChange == 1
		directed := ""
		if b.DirectionPending {
			directed = directedNoChangeWhy(pr.Head.SHA)
		}
		if fb.Why == "conflict" && b.ConflictRounds >= gc.MaxRetries {
			why := fmt.Sprintf("%d %s: the PR keeps conflicting with its base (last head %s)", b.ConflictRounds, parkConflictCap, short(pr.Head.SHA))
			if conflictNoChange(b, pr.Head.SHA) {
				why += "; the last round made no change: " + b.LastError
			}
			g.escalate(ctx, b, why)
			return candidate{}, false
		}
		if limit := conflictTotalFactor * gc.MaxRetries; fb.Why == "conflict" && b.ConflictTotal >= limit {
			g.escalate(ctx, b, fmt.Sprintf("%d %s: that is the limit for one PR, also when rounds resolve the conflict and the base then moves on (last head %s)", b.ConflictTotal, parkConflictCap, short(pr.Head.SHA)))
			return candidate{}, false
		}
		ran := b.Retries > 0 || conflictNoChange(b, pr.Head.SHA)
		if ran && b.DirectionPending && !malformedReport && strings.Contains(b.LastError, errNoChange.Error()) {
			b.DirectedNoChangeSHA = pr.Head.SHA
		}
		if ran && alreadyDone(b) && g.deciderOn() {
			return g.park(ctx, b, is, pr, alreadyDoneWhy+directed+"the worker reports this PR's head already satisfies the feedback ("+fb.Why+") and made no change: "+b.LastError)
		}
		if ran && strings.Contains(b.LastError, errNoChange.Error()) && !malformedReport && g.deciderOn() {
			why := directed + fmt.Sprintf("the fix round made no change (last feedback: %s): %s", fb.Why, b.LastError)
			if fb.Why == "review" && fb.Verdict != "" {
				why += "\n\nLast review:\n" + trunc(fb.Verdict, 3000)
			}
			return g.park(ctx, b, is, pr, why)
		}
		if fb.Why == "conflict" && g.contrib != nil {
			if n := g.store.ConflictUnpushed(b.ID, pr.Number, pr.Head.SHA); n >= gc.MaxRetries {
				return g.park(ctx, b, is, pr, fmt.Sprintf("%d conflict rounds went to the PR's author and ended without a push: the PR still conflicts with its base (last head %s)", n, short(pr.Head.SHA)))
			}
		}
		maxTries := gc.MaxRetries
		if fb.Why == "conflict" {
			maxTries *= 2
		}
		if b.Retries >= maxTries && !malformedReport {
			why := fmt.Sprintf("%d fix rounds did not converge (last feedback: %s)", b.Retries, fb.Why)
			if fb.Why == "review" && fb.Verdict != "" {
				why += "\n\nLast review:\n" + trunc(fb.Verdict, 3000)
			}
			return g.park(ctx, b, is, pr, why)
		}
		if g.contrib != nil && g.contrib.fix(ctx, b, pr, fb) {
			return candidate{}, false
		}
		b.Stage = StFixing
		return candidate{bead: b, issue: is, pr: pr, role: "worker", fb: fb}, true
	}
	conflictRound := func(why string) (candidate, bool) {
		if inQueue() {
			return candidate{}, false
		}
		log.Printf("%s: PR #%d conflicts with its base%s: conflict round", b.ID, pr.Number, why)
		if strings.HasPrefix(b.LastError, errBaseMerged) && b.Retries >= gc.MaxRetries {
			return g.park(ctx, b, is, pr, fmt.Sprintf("%s (%d rounds at %s)", errBaseMerged, b.Retries, short(pr.Head.SHA)))
		}
		g.markConflict(b, pr.Head.SHA)
		return fix(&Feedback{Why: "conflict"})
	}
	ciFix := func(failed []CheckRun) (candidate, bool) {
		own, onBase := g.forge.splitOnBase(ctx, b.Repo, pr.Base.Ref, failed)
		if len(onBase) > 0 && len(own) == 0 {
			names := make([]string, len(onBase))
			for i, c := range onBase {
				names[i] = c.Name
			}
			b.CIHandledSHA = pr.Head.SHA
			return g.park(ctx, b, is, pr, fmt.Sprintf("CI check %s fail on the head and also fail on %s, the PR's base branch: the PR cannot fix them", strings.Join(names, ", "), pr.Base.Ref))
		}
		if len(onBase) > 0 {
			failed = own
		}
		updated, err := g.updateStale(ctx, b, pr)
		if errors.Is(err, errConflict) {
			return conflictRound(", so GitHub refused to update its branch")
		}
		if updated {
			return candidate{}, false
		}
		return fix(&Feedback{Why: "ci", Checks: failed})
	}
	if conflicted(b, pr.Head.SHA) || conflictNoChange(b, pr.Head.SHA) {
		return fix(&Feedback{Why: "conflict"})
	}
	if names := refusedChecks(b, pr.Head.SHA); len(names) > 0 && b.CIHandledSHA != pr.Head.SHA {
		if inQueue() || g.awaitProof(ctx, b, pr, proof) {
			return candidate{}, false
		}
		return ciFix(g.matchingFailedChecks(ctx, b.Repo, pr.Head.SHA, names))
	}
	if b.DirectionPending {
		return fix(&Feedback{Why: "decision", Verdict: b.Direction})
	}
	if hr, err := g.forge.HumanChangesRequest(ctx, b.Repo, pr.Number); err == nil && hr != nil && hr.ID != b.HumanReviewID {
		return fix(&Feedback{Why: "human", Human: hr})
	}
	ci, err := g.forge.CIState(ctx, b.Repo, pr.Head.SHA)
	if err != nil {
		return candidate{}, false
	}
	if (ci.State == "pending" || ci.State == "none") && !anyReported(ci.Checks) {
		if p, err := g.forge.GetPR(ctx, b.Repo, pr.Number); err == nil && p.MergeableState == "dirty" {
			return conflictRound(" and has no checks")
		}
	}
	if g.stuckHolds(b, pr.Head.SHA, ci) {
		if inQueue() || g.awaitProof(ctx, b, pr, proof) {
			return candidate{}, false
		}
		b.Stage = StPROpen
		if g.clearStuck(ctx, b, pr, ci) {
			return candidate{}, false
		}
		if ci.State == "success" && neededAt(b, pr.Head.SHA) == nil && !g.cfg.requiredChecksOnly(b.Repo) {
			red := slices.DeleteFunc(slices.Clone(ci.HeadFailures), func(c CheckRun) bool { return c.Conclusion == "pending" })
			ci.Failed = g.forge.notOnBase(ctx, b.Repo, red)
		}
		if len(ci.Failed) == 0 || b.CIHandledSHA == pr.Head.SHA {
			beside := "nothing else runs there"
			if len(ci.Failed) > 0 {
				names := make([]string, len(ci.Failed))
				for i, c := range ci.Failed {
					names[i] = c.Name
				}
				beside = "what failed beside it was already acted on at this head (" + strings.Join(names, ", ") + ")"
			}
			c := ci.Stuck[0]
			g.escalate(ctx, b, fmt.Sprintf("%s %q has been %s since %s on %s and hive-lite could not clear it, and %s: re-run or cancel its workflow run, or check that its runners exist", parkStuck, c.Name, c.Status, c.Since, short(pr.Head.SHA), beside))
			return candidate{}, false
		}
		ci.State = "failure"
	} else if ci.State == "failure" && b.StuckMark == cancelMark(pr.Head.SHA) && b.CIHandledSHA != pr.Head.SHA {
		if inQueue() || g.awaitProof(ctx, b, pr, proof) || g.clearStuck(ctx, b, pr, ci) {
			return candidate{}, false
		}
	}
	if ci.State == "failure" && b.CIHandledSHA != pr.Head.SHA {
		if p, err := g.forge.GetPR(ctx, b.Repo, pr.Number); err == nil && p.MergeableState == "dirty" {
			return conflictRound(" and its checks failed")
		}
	}
	switch ci.State {
	case "pending":
		b.Stage = StPROpen
		if name := missingRequired(ci); name != "" && g.store.InStageFor(b.ID) > requiredGrace {
			if p, err := g.forge.GetPR(ctx, b.Repo, pr.Number); err == nil && p.MergeableState == "dirty" {
				return conflictRound(fmt.Sprintf(" and %q never reported", name))
			}
			g.escalate(ctx, b, fmt.Sprintf("%s %q never reported on %s while every other check finished; the branch rule may name a check no workflow runs any more", parkNoRequired, name, short(pr.Head.SHA)))
		}
		return candidate{}, false
	case "failure":
		if b.CIHandledSHA != pr.Head.SHA {
			if inQueue() || g.awaitProof(ctx, b, pr, proof) {
				return candidate{}, false
			}
			if ids := g.forge.CancelledOnly(ctx, b.Repo, ci.Failed); len(ids) > 0 {
				if rerunTried(b, pr.Head.SHA) {
					if g.deciderOn() && b.Decisions < gc.MaxDecisions {
						b.CIHandledSHA = pr.Head.SHA
						return g.park(ctx, b, is, pr, "CI failed again after hive-lite re-ran the cancelled jobs on this head")
					}
				} else if g.rerunRuns(ctx, b, pr, ids, "CI failed only through cancelled jobs") {
					return candidate{}, false
				}
			}
			if names := pacInfraOnly(ci.Failed, g.cfg.PaC().Prefix); len(names) > 0 {
				if rerunTried(b, pr.Head.SHA) {
					if g.deciderOn() && b.Decisions < gc.MaxDecisions {
						b.CIHandledSHA = pr.Head.SHA
						return g.park(ctx, b, is, pr, "CI failed again through the cluster (cancelled or timed out) after hive-lite re-ran "+strings.Join(names, ", ")+" on this head")
					}
				} else if g.retestPaC(ctx, b, pr, names, "ended by the cluster") {
					return candidate{}, false
				}
			}
			return ciFix(ci.Failed)
		}
		return candidate{}, false
	}
	if n := neededAt(b, pr.Head.SHA); n != nil {
		if c, ok, review := g.supplyNeeds(ctx, b, is, pr, n); !review {
			return c, ok
		}
	}
	if b.ReviewSHA != pr.Head.SHA {
		b.Stage = StPROpen
		if n := reviewFails(b.LastError); n >= gc.MaxRetries {
			return g.park(ctx, b, is, pr, "the review did not complete: "+b.LastError)
		}
		return candidate{bead: b, issue: is, pr: pr, role: "reviewer"}, true
	}
	if b.Verdict == "REQUEST_CHANGES" {
		return fix(&Feedback{Why: "review", Verdict: b.VerdictBody})
	}
	if ci.State == "none" {
		b.Stage = StPROpen
		if !pr.CreatedAt.IsZero() && time.Since(pr.CreatedAt) > noCIGrace {
			return g.park(ctx, b, is, pr, parkNoCI+", and hive-lite auto-merges only on green CI: rule whether to merge it")
		}
		return candidate{}, false
	}
	if rerunTried(b, pr.Head.SHA) && !ci.Idle {
		b.Stage = StPROpen
		return candidate{}, false
	}
	if awaitsProof(b, pr.Head.SHA) {
		if g.awaitProof(ctx, b, pr, proof) {
			return candidate{}, false
		}
		b.LastError = ""
	}
	b.Stage = StMergeReady
	return candidate{}, false
}

func (g *Governor) baseMergedLoop(ctx context.Context, b *Bead) bool {
	if !strings.HasPrefix(b.LastError, errBaseMerged) || b.Retries < g.cfg.Governor.MaxRetries {
		return false
	}
	why := fmt.Sprintf("%s (%d rounds)", errBaseMerged, b.Retries)
	if g.deciderOn() && b.Decisions < g.cfg.Governor.MaxDecisions {
		b.Stage, b.DecideWhy, b.LastError = StNeedsHuman, why, why
		return true
	}
	g.escalate(ctx, b, why)
	return true
}

func queuedMark(sha string) string {
	return fmt.Sprintf("in merge queue @%s since %d", sha, time.Now().Unix())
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
	if n, _ := fmt.Sscanf(b.LastError, "in merge queue @%s since %d", &at, &ts); n != 2 || at != sha {
		return false
	}
	return time.Since(time.Unix(ts, 0)) < 45*time.Minute
}

const (
	maxMergedOpenRounds = 8
	mergedOpenMark      = "merged, issue still open: PR #"
	nextPartMark        = "next part after PR #"
)

var nextPartGrace = 15 * time.Minute

var mergeRetryWait = 10 * time.Minute

func nextPartAfter(b *Bead) int {
	n, _ := strconv.Atoi(strings.TrimPrefix(b.LastError, nextPartMark))
	if !strings.HasPrefix(b.LastError, nextPartMark) {
		return 0
	}
	return n
}

func conflictMark(sha string) string { return "merge conflict @" + sha }

const (
	evidenceRejectMark   = "decider: evidence rejected ("
	waitRejectMark       = "decider: wait rejected ("
	runRefRejectMark     = "decider: RUN ref rejected ("
	maxDeciderRejections = 3
)

func evidenceRejections(lastErr string) int {
	var n int
	if _, err := fmt.Sscanf(lastErr, evidenceRejectMark+"%d):", &n); err != nil {
		return 0
	}
	return n
}

func evidenceRejected(err error) bool {
	if errors.Is(err, errInfra) {
		return false
	}
	if errors.Is(err, errRerunRefused) {
		return true
	}
	m := err.Error()
	return strings.Contains(m, directRefused) || strings.Contains(m, noRunToWait) || strings.Contains(m, "evidence does not check out: ") || strings.Contains(m, "the ruling cites no evidence")
}

func waitRejected(err error) bool {
	return !errors.Is(err, errInfra) && strings.Contains(err.Error(), "wait refused: ")
}

func waitRejections(lastErr string) int {
	var n int
	if _, err := fmt.Sscanf(lastErr, waitRejectMark+"%d):", &n); err != nil {
		return 0
	}
	return n
}

func runRefRejections(lastErr string) int {
	var n int
	if _, err := fmt.Sscanf(lastErr, runRefRejectMark+"%d):", &n); err != nil {
		return 0
	}
	return n
}

func deciderRejections(lastErr string) int {
	return max(evidenceRejections(lastErr), waitRejections(lastErr), runRefRejections(lastErr))
}

func runRefRejected(err error) bool {
	return errors.Is(err, errRunRefRejected) && !errors.Is(err, errInfra)
}

const reviewFailMark = "review failed ("

func reviewFails(lastErr string) int {
	var n int
	if _, err := fmt.Sscanf(lastErr, reviewFailMark+"%d):", &n); err != nil {
		return 0
	}
	return n
}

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

func pacInfraOnly(failed []CheckRun, prefix string) []string {
	var names []string
	for _, c := range failed {
		n, ok := strings.CutPrefix(c.Name, prefix)
		if !ok || n == "" {
			return nil
		}
		out := c.Output.Title + "\n" + c.Output.Summary + "\n" + c.Output.Text
		if c.Conclusion != "cancelled" && !(c.Conclusion == "timed_out" || pacInfraRE.MatchString(out)) {
			return nil
		}
		if !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	return names
}

func (g *Governor) retestPaC(ctx context.Context, b *Bead, pr *PRState, names []string, why string) bool {
	for _, n := range names {
		if err := g.forge.Comment(ctx, "", b.Repo, pr.Number, "/retest "+n); err != nil {
			log.Printf("%s: /retest %s on #%d: %v", b.ID, n, pr.Number, err)
			return false
		}
	}
	markRerun(b, pr.Head.SHA)
	log.Printf("%s: PR #%d: Pipelines-as-Code %s: %s: posted /retest", b.ID, pr.Number, strings.Join(names, ", "), why)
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

func (g *Governor) updateStale(ctx context.Context, b *Bead, pr *PRState) (bool, error) {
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

func (g *Governor) markConflict(b *Bead, sha string) {
	b.LastError = conflictMark(sha)
}

func conflicted(b *Bead, sha string) bool { return b.LastError == conflictMark(sha) }

func conflictNoChange(b *Bead, sha string) bool {
	return strings.HasPrefix(b.LastError, conflictMark(sha)+": ") && strings.Contains(b.LastError, errNoChange.Error())
}

var noCIGrace = 30 * time.Minute

func (g *Governor) deciderOn() bool {
	return g.cfg.mode() != "advisory" && len(g.cfg.Roles.Decider) > 0
}

const parkedByLabel = "parked: the issue is labelled needs-human"

func decidable(b *Bead) bool {
	return b.LastError != "PR closed without merge" && b.LastError != "advisory proposal posted" && b.LastError != parkedByLabel
}

func (g *Governor) park(ctx context.Context, b *Bead, is *Issue, pr *PRState, why string) (candidate, bool) {
	if g.splitBundle(ctx, b, why) {
		return candidate{}, false
	}
	if !g.deciderOn() || b.Decisions >= g.cfg.Governor.MaxDecisions {
		if g.deciderOn() {
			why = fmt.Sprintf("%s (after %d rulings by the decider)", why, b.Decisions)
		}
		g.escalate(ctx, b, why)
		return candidate{}, false
	}
	b.Stage, b.DecideWhy, b.LastError = StNeedsHuman, why, why
	return candidate{bead: b, issue: is, pr: pr, role: "decider"}, true
}

func (g *Governor) applyDecision(ctx context.Context, b *Bead, is *Issue, pr *PRState, d *Decision) error {
	if why := checkFollowUps(g.cfg, d); why != "" {
		return errors.New("follow_ups refused: " + why)
	}
	var (
		ci       CI
		touched  bool
		quorum   bool
		filed    []filedFollowUp
		blockers []blocker
		closeNow = d.Decision != "CLOSE_ISSUE" || !g.store.Paused("close")
	)
	if d.Decision == "MERGE" {
		if pr == nil {
			return errors.New("MERGE without an open PR")
		}
		var err error
		ci, err = g.forge.CIState(ctx, b.Repo, pr.Head.SHA)
		if err != nil {
			return err
		}
		if ci.State == "failure" {
			return errors.New("MERGE refused: CI is failing")
		}
		gs, err := g.roles.gate(ctx, b.Repo, pr)
		if err != nil {
			return err
		}
		touched, quorum = gs.touched, gs.quorum(g.cfg.quorumN())
		if gs.hit != "" && !quorum {
			return fmt.Errorf("MERGE refused: PR #%d changes the guarded path %s; a person merges it: %w", pr.Number, gs.hit, errGuarded)
		}
		if len(gs.findings) > 0 && !quorum {
			return errors.New("MERGE refused: workflow safety check: " + strings.Join(gs.findings, "; "))
		}
	}
	if d.Decision == "WAIT_UNTIL" {
		var err error
		if blockers, err = g.admitBlockers(ctx, b, d); err != nil {
			return err
		}
	}
	if closeNow {
		var err error
		if filed, err = g.fileFollowUps(ctx, b, d); err != nil {
			return err
		}
	}
	if b.DecideWhy == triageDecision && d.Decision != "ESCALATE" {
		_ = g.forge.RemoveLabel(ctx, d.RunID, b.Repo, b.Issue, g.cfg.Intake.Decision)
	}
	if b.Decisions == 0 && b.ExtraRuling == extraDirected {
		b.ExtraRuling = ""
	}
	b.Decisions++
	rejectedBefore := b.LastError
	if strings.HasPrefix(b.DecideWhy, alreadyDoneWhy) && d.Decision != "DIRECT" && d.Decision != "RUN" && d.Decision != "WAIT_UNTIL" {
		b.Decisions--
	}
	if evidenceRejections(b.LastError) > 0 {
		b.LastError = ""
	}
	what := map[string]string{
		"DIRECT":      "go ahead, as directed",
		"MERGE":       "merge",
		"CLOSE_ISSUE": "close",
		"RUN":         "run CI and rule on the result",
		"WAIT_UNTIL":  "wait until " + waitDate(d.Until),
		"ESCALATE":    "a person is needed",
	}[d.Decision]
	body := fmt.Sprintf("🐝 **hive-lite ruled, on the maintainer's behalf: %s.** %s", what, d.Rationale)
	if ev := formatEvidence(d.Evidence); ev != "" {
		body += "\n\n" + ev
	}
	if d.Decision == "DIRECT" {
		body += "\n\n<details><summary>direction to the worker</summary>\n\n" + d.Direction + "\n</details>"
	}
	if d.Decision == "WAIT_UNTIL" {
		body += "\n\n<details><summary>what to check on " + waitDate(d.Until) + "</summary>\n\n" + strings.TrimSpace(d.Then) + "\n</details>"
		body += formatBlockers(blockers)
	}
	if d.Decision == "RUN" && d.Run != nil {
		how := "waits for the next run of"
		if d.Run.Dispatch {
			how = "dispatches"
		}
		in, _ := json.Marshal(d.Run.Inputs)
		body += fmt.Sprintf("\n\nhive-lite %s `%s` on `%s`", how, d.Run.Workflow, d.Run.Ref)
		if len(d.Run.Inputs) > 0 {
			body += fmt.Sprintf(" with inputs `%s`", in)
		}
		body += "."
	}
	body += formatFollowUps(filed)
	if d.Decision == "WAIT_UNTIL" {
		body += fmt.Sprintf("\n\n<sub>decider `%s` · uses no ruling</sub>", d.Agent)
	} else {
		body += fmt.Sprintf("\n\n<sub>decider `%s` · ruling %d of %d</sub>", d.Agent, b.Decisions, g.cfg.Governor.MaxDecisions)
	}
	statusBody := ""
	defer func() {
		g.store.SetRunPosted(d.RunID, body)
		if statusBody != "" {
			g.status(ctx, d.RunID, b, strings.Replace(statusBody, d.Rationale, sentences(d.Rationale, 2), 1), "")
		}
	}()
	unpark := func() {
		if b.Escalated || (is != nil && g.cfg.parkedFor(is.Labels)) {
			if err := g.unlabel(ctx, d.RunID, b, is); err == nil {
				b.Escalated = false
			}
		}
	}
	if d.KeepOpen && pr != nil && d.Decision != "CLOSE_ISSUE" && d.Decision != "ESCALATE" {
		if err := g.forge.KeepIssueOpen(ctx, d.RunID, b.Repo, pr.Number, b.Issue); err != nil {
			log.Printf("%s: keep issue open: %v", b.ID, err)
		}
	}
	switch d.Decision {
	case "MERGE":
		baseMerged := strings.HasPrefix(b.LastError, errBaseMerged)
		b.Direction, b.DirectionPending, b.BackoffUntil = "", false, 0
		if !baseMerged {
			b.Retries = 0
		}
		if quorum {
			n := g.cfg.quorumN()
			if !quorumMet(g.store, b, pr.Head.SHA, n) {
				b.Stage, b.Verdict, b.ReviewSHA, b.DecideWhy = StPROpen, "", "", ""
				statusBody = body + fmt.Sprintf("\n\nIt changes a guarded path or a workflow, so it merges once %d independent reviews approve this head and the decider rules MERGE again.", n)
				unpark()
				log.Printf("%s: decider MERGE of a guarded PR: to its review quorum first", b.ID)
				return nil
			}
			if err := g.store.AddApproval(b.ID, pr.Head.SHA, deciderAgent, ""); err != nil {
				return err
			}
			statusBody = body
			unpark()
			b.Verdict, b.ReviewSHA, b.DecideWhy = "APPROVE", pr.Head.SHA, ""
			if ci.State != "success" {
				b.Stage = StPROpen
				return nil
			}
			if g.store.Paused("merge") {
				b.Stage, b.LastError = StMergeReady, "merges are paused"
				return nil
			}
			if err := g.forge.Merge(ctx, b.Repo, pr.Number, pr.Head.SHA, g.cfg.Governor.MergeMethod); errors.Is(err, errQueued) {
				b.Stage, b.LastError = StMergeReady, queuedMark(pr.Head.SHA)
			} else if errors.Is(err, errConflict) {
				b.Stage = StPROpen
				g.markConflict(b, pr.Head.SHA)
			} else if err != nil {
				b.Stage = StPROpen
				return fmt.Errorf("merge: %w", err)
			} else {
				b.Stage = StMerged
				b.resetConflicts()
				log.Printf("%s: decider merged guarded PR #%d on its review quorum", b.ID, pr.Number)
			}
			return nil
		}
		if touched && (b.Verdict != "APPROVE" || b.ReviewSHA != pr.Head.SHA) {
			b.Stage, b.Verdict, b.ReviewSHA, b.DecideWhy = StPROpen, "", "", ""
			statusBody = body + "\n\nIt changes a workflow, so it merges once the reviewer and the workflow security review approve this head."
			unpark()
			log.Printf("%s: decider MERGE of a workflow change: to the reviews first", b.ID)
			return nil
		}
		b.Verdict, b.ReviewSHA, b.DecideWhy = "APPROVE", pr.Head.SHA, ""
		b.VerdictBody = "✅ approved by hive-lite's decider on the maintainer's behalf: " + d.Rationale
		statusBody = body
		unpark()
		if ci.State == "pending" {
			b.Stage = StPROpen
			return nil
		}
		if g.store.Paused("merge") {
			b.Stage, b.LastError = StMergeReady, "merges are paused"
			return nil
		}
		err := g.forge.Merge(ctx, b.Repo, pr.Number, pr.Head.SHA, g.cfg.Governor.MergeMethod)
		if errors.Is(err, errQueued) {
			b.Stage, b.LastError = StMergeReady, queuedMark(pr.Head.SHA)
			log.Printf("%s: decider enqueued PR #%d", b.ID, pr.Number)
			return nil
		}
		if errors.Is(err, errConflict) {
			if baseMerged {
				g.escalate(ctx, b, fmt.Sprintf("%s: the decider ruled MERGE but GitHub still refuses it", errBaseMerged))
				return nil
			}
			b.Stage = StPROpen
			g.markConflict(b, pr.Head.SHA)
			log.Printf("%s: PR #%d conflicts with its base: conflict round", b.ID, pr.Number)
			return nil
		}
		if err != nil {
			b.Stage = StPROpen
			return fmt.Errorf("merge: %w", err)
		}
		b.Stage = StMerged

		b.resetConflicts()
		log.Printf("%s: decider merged PR #%d", b.ID, pr.Number)
	case "CLOSE_ISSUE":
		reason := d.CloseReason
		if reason != "completed" {
			reason = "not_planned"
		}
		if g.store.Paused("close") {
			_ = g.forge.Comment(ctx, d.RunID, b.Repo, b.Issue, strings.Replace(body,
				"hive-lite ruled, on the maintainer's behalf: close.", "hive-lite proposes closing this. Closes are paused, so a person decides.", 1))
			b.Decisions, b.DecideWhy = g.cfg.Governor.MaxDecisions, ""
			g.escalate(ctx, b, "closes are paused: the decider proposes closing this ("+reason+"); a person decides")
			return nil
		}
		_ = g.forge.Comment(ctx, d.RunID, b.Repo, b.Issue, body)
		if pr != nil {
			if err := g.forge.ClosePR(ctx, d.RunID, b.Repo, pr.Number); err != nil {
				return err
			}
		}
		if err := g.forge.CloseIssue(ctx, d.RunID, b.Repo, b.Issue, reason); err != nil {
			return err
		}
		unpark()
		b.Stage, b.DecideWhy, b.Direction, b.DirectionPending = StClosed, "", "", false
	case "RUN":
		b.Decisions--
		b.RunsUsed, b.RunsTotal = b.RunsUsed+1, b.RunsTotal+1
		if err := g.startRun(ctx, b, d); err != nil {
			if errors.Is(err, errRerunRefused) {
				b.RunsUsed--
				b.RunsTotal--
				if evidenceRejections(rejectedBefore) > 0 {
					b.LastError = rejectedBefore
				}
			}
			return err
		}
		statusBody = body
		unpark()
	case "WAIT_UNTIL":
		until, why := checkWaitUntil(d, time.Now())
		if why != "" {
			return errors.New("wait refused: " + why)
		}
		b.Decisions--
		wasEscalated := b.Escalated
		unpark()
		if wasEscalated {
			g.queue(ctx, b, "", false)
		}
		statusBody = body
		b.Stage = StWaiting
		b.WaitUntil = until.Unix()
		b.WaitThen = strings.TrimSpace(d.Then)
		b.DecideWhy, b.Direction, b.DirectionPending, b.BackoffUntil = "", "", false, 0
		b.LastError = "waiting until " + until.UTC().Format("2006-01-02 15:04 UTC") + ": " + trunc(b.WaitThen, 120)
		log.Printf("%s: WAIT_UNTIL %s", b.ID, until.UTC().Format(time.RFC3339))
	case "ESCALATE":
		b.Decisions = g.cfg.Governor.MaxDecisions
		continuing := strings.HasPrefix(b.DecideWhy, answeredWhy) || strings.HasPrefix(b.DecideWhy, unansweredWhy)
		why := deciderEscalated + d.Rationale
		if pr != nil && d.who() == whoOwner && strings.HasSuffix(b.DecideWhy, guardedAsk) {
			why += "\n\nThe PR is approved and changes a guarded path: " + ownerMerges
		}
		if d.DoneProbe != nil || !strings.HasPrefix(b.DecideWhy, unansweredWhy) {
			g.setProbe(b, d.DoneProbe, d.who())
		}
		b.DecideWhy = ""
		wasEscalated := b.Escalated
		g.escalateWith(ctx, b, d.who(), why, formatFollowUps(filed), continuing)
		if wasEscalated && len(filed) > 0 {
			_ = g.forge.Comment(ctx, d.RunID, b.Repo, b.Issue, strings.TrimSpace(formatFollowUps(filed)))
		}
	default:
		statusBody = body
		unpark()
		b.Direction, b.DecideWhy, b.Retries, b.BackoffUntil, b.LastError, b.MalformedNoChange = d.Direction, "", 0, 0, "", 0
		b.Stage = StActionable
		if pr != nil {
			b.Stage, b.DirectionPending = StPROpen, true
			if b.ExtraRuling == pr.Head.SHA && b.Decisions >= g.cfg.Governor.MaxDecisions {
				b.ExtraRuling = extraDirected
			}
		}
	}
	return nil
}

const deciderEscalated = "the decider escalated: "

const (
	whoOwner    = "owner"
	whoOperator = "operator"
)

func (d *Decision) who() string {
	if d.Who == whoOperator {
		return whoOperator
	}
	return whoOwner
}

func (g *Governor) escalate(ctx context.Context, b *Bead, why string) {
	who := whoOwner
	if g.deciderOn() {
		who = whoOperator
	}
	if !b.Escalated {
		b.DoneProbe = ""
	}
	g.escalateWith(ctx, b, who, why, "", false)
}

func (g *Governor) escalateWith(ctx context.Context, b *Bead, who, why, extra string, continuing bool) {
	if g.splitBundle(ctx, b, why) {
		return
	}
	b.Stage, b.LastError, b.DecideWhy, b.MergeWait = StNeedsHuman, why, "", ""
	probe := probeNote(b)
	m := g.store.CommentMark(b.Repo, b.Issue, escalationMarker)
	mWho, mWhy, _ := strings.Cut(m.Key, "\x00")
	mWhy, mProbe, _ := strings.Cut(mWhy, "\x00")
	parked := b.Escalated
	if parked {
		if mProbe == probe {
			return
		}
		who = cmp.Or(mWho, who)
	} else {
		log.Printf("%s: %s: %s", b.ID, escalationLog(who), trunc(firstLine(why), 200))
	}
	label := g.cfg.Labels.NeedsHuman
	if who == whoOperator {
		label = g.cfg.Labels.Operator
	}
	body := fmt.Sprintf("🐝 hive-lite needs a human here: %s\n\nRemove the `%s` label to let it try again.", why, label)
	if who == whoOperator {
		body = fmt.Sprintf("🐝 hive-lite needs an operator here: %s\n\nAny maintainer with write access can do this; it is not the owner's call.", why)
		if g.cfg.mode() != "advisory" {
			if board := g.queue(ctx, b, whoOperator, true); board != "" {
				body += " It is on the [" + g.cfg.Governor.OperatorProject + "](" + board + ") board."
			}
		}
		body += fmt.Sprintf(" **Comment with your answer** (the decider takes it from there), or remove the `%s` label to let hive-lite try again.", label)
	} else if m := g.cfg.Governor.Maintainer; m != "" && g.cfg.mode() != "advisory" {
		board := g.queue(ctx, b, whoOwner, true)
		body = fmt.Sprintf("@%s 🙋 **hive-lite needs you here.** %s\n\nThis is in your queue", m, why)
		if board != "" {
			body += " ([" + g.cfg.Governor.QueueProject + "](" + board + "))"
		}
		if mergeOnly(why) {
			body += ". " + mergeWaitHelp(label)
		} else {
			body += fmt.Sprintf(". No agent touches it until you act: **comment with your answer** (the decider takes it from there), or remove the `%s` label to let hive-lite try again.", label)
		}
	}
	if !parked {
		body += extra
	}
	if probe != "" {
		body += "\n\n" + probe
	}
	if b.VerdictBody != "" && b.PostedReviewSHA != b.ReviewSHA {
		body += "\n\n<details><summary>last review</summary>\n\n" + b.VerdictBody + "\n</details>"
	}
	if !parked && g.cfg.mode() != "advisory" && g.forge.AddLabel(ctx, "", b.Repo, b.Issue, label) == nil {
		b.Escalated = true
	}
	key := who + "\x00" + why
	if probe != "" {
		key += "\x00" + probe
	}
	same := parked || m.ID != 0 && mWho == who &&
		(continuing || (escalationClass(mWhy) == escalationClass(why) && time.Since(time.Unix(m.At, 0)) < escalationWindow))
	body = escalationMarker + "\n" + body
	switch {
	case same && mWhy == why && mProbe == probe:
	case same:
		body += fmt.Sprintf("\n\n<sub>escalated again %s</sub>", time.Now().UTC().Format("2006-01-02 15:04 UTC"))
		if id, err := g.forge.UpsertComment(ctx, "", b.Repo, b.Issue, escalationMarker, body); err == nil {
			g.store.SetCommentMark(b.Repo, b.Issue, escalationMarker, CommentMark{ID: id, At: time.Now().Unix(), Key: key})
		} else if m.ID != 0 {
			log.Printf("%s: edit the escalation comment: %v", b.ID, err)
			g.store.SetCommentMark(b.Repo, b.Issue, escalationMarker, CommentMark{ID: m.ID, At: time.Now().Unix(), Key: m.Key})
		}
	default:
		if id, err := g.forge.post(ctx, "", b.Repo, b.Issue, body); err == nil {
			g.store.SetCommentMark(b.Repo, b.Issue, escalationMarker, CommentMark{ID: id, At: time.Now().Unix(), Key: key})
		}
	}
	if g.cfg.mode() == "advisory" {
		b.Escalated = false
	}
}

func escalationLog(who string) string {
	if who == whoOperator {
		return "needs an operator"
	}
	return "needs the owner"
}

const answeredWhy = "the maintainer answered on the issue after it was escalated"

const unansweredWhy = "no operator answered the escalation"

const operatorRetryMark = "operator-retry"

const (
	operatorRetryAfter = 24 * time.Hour
	operatorRetryMax   = 7 * 24 * time.Hour
)

func (g *Governor) operatorRetryDue(b *Bead, is *Issue) bool {
	if !g.deciderOn() || g.running(b.ID) || b.LastError == parkedByLabel || b.DecideWhy != "" ||
		hasLabel(is.Labels, g.cfg.Labels.NeedsHuman) || !hasLabel(is.Labels, g.cfg.Labels.Operator) {
		return false
	}
	m := g.store.CommentMark(b.Repo, b.Issue, operatorRetryMark)
	n, _ := strconv.Atoi(m.Key)
	wait := operatorRetryMax
	if n < 3 {
		wait = operatorRetryAfter << n
	}
	if g.store.InStageFor(b.ID) < wait || time.Since(time.Unix(m.At, 0)) < wait {
		return false
	}
	g.store.SetCommentMark(b.Repo, b.Issue, operatorRetryMark, CommentMark{At: time.Now().Unix(), Key: strconv.Itoa(n + 1)})
	log.Printf("%s: no operator answered in %s: the decider rules again", b.ID, wait)
	return true
}

const (
	statusMarker     = "<!-- hive-lite:status -->"
	escalationMarker = "<!-- hive-lite:escalation -->"
	escalationWindow = 24 * time.Hour
)

func escalationClass(why string) string {
	if i := strings.IndexAny(why, ":("); i > 0 {
		why = why[:i]
	}
	return strings.TrimSpace(trunc(why, 80))
}

func (g *Governor) status(ctx context.Context, runID string, b *Bead, detail, next string) {
	if next == "" {
		next = nextStep(b)
	}
	var s strings.Builder
	fmt.Fprintf(&s, "%s\n🐝 **hive-lite status** · stage `%s`", statusMarker, stageName(b.Stage))
	if b.PR != 0 && b.PR != b.Issue {
		fmt.Fprintf(&s, " · PR #%d", b.PR)
		if b.HeadSHA != "" {
			if ci, err := g.forge.CIState(ctx, b.Repo, b.HeadSHA); err == nil && ci.State != "" {
				fmt.Fprintf(&s, " · CI `%s` on %s", ci.State, short(b.HeadSHA))
			}
		}
	}
	fmt.Fprintf(&s, " · updated %s\n\n%s", time.Now().UTC().Format("2006-01-02 15:04 UTC"), strings.TrimSpace(detail))
	if v, dw := g.store.TriageNote(b.ID); v == "ACTIONABLE" && dw != "" && !strings.Contains(detail, dw) {
		fmt.Fprintf(&s, "\n\n**Done when** (triage): %s", dw)
	}
	fmt.Fprintf(&s, "\n\n**Next:** %s", next)
	if u := g.cfg.Contribute.PublicURL; u != "" {
		fmt.Fprintf(&s, "\n\n<sub>[every ruling and run on this item](%s)</sub>", itemURL(u, b))
	}
	if _, err := g.forge.UpsertComment(ctx, runID, b.Repo, b.Issue, statusMarker, s.String()); err != nil {
		log.Printf("%s: status comment: %v", b.ID, err)
	}
}

func sentences(s string, n int) string {
	s = strings.TrimSpace(s)
	for i, c := 0, 0; i < len(s)-1; i++ {
		if (s[i] == '.' || s[i] == '!' || s[i] == '?') && (s[i+1] == ' ' || s[i+1] == '\n') {
			if c++; c == n {
				return s[:i+1]
			}
		}
	}
	return s
}

func itemURL(base string, b *Bead) string {
	return fmt.Sprintf("%s/items/%s/%d", strings.TrimRight(base, "/"), b.Repo, b.Issue)
}

func stageName(st string) string {
	if _, name, ok := strings.Cut(st, "-"); ok {
		return name
	}
	return st
}

func nextStep(b *Bead) string {
	switch {
	case b.Plumb != "":
		return "hive-lite waits for the run, then the decider rules again with its result."
	case b.Stage == StActionable:
		return "a worker takes it."
	case b.Stage == StPROpen && b.DirectionPending:
		return "a worker reworks the PR to follow the ruling."
	case b.Stage == StPROpen:
		return "review and CI, then the merge gate."
	case b.Stage == StFixing:
		return "a fix round on the PR."
	case b.Stage == StWaiting:
		return "it rests until " + time.Unix(b.WaitUntil, 0).UTC().Format("2006-01-02") + ", then the decider looks again."
	case b.Stage == StMergeReady:
		return "it merges once CI or the merge queue lets it."
	case b.Stage == StMerged:
		return "nothing: merged."
	case b.Stage == StClosed:
		return "nothing: closed."
	case b.Stage == StNeedsHuman:
		return "a person (see the escalation comment)."
	}
	return "hive-lite picks it up on its next pass."
}

func (g *Governor) unlabel(ctx context.Context, runID string, b *Bead, is *Issue) error {
	var err error
	for _, l := range []string{g.cfg.Labels.NeedsHuman, g.cfg.Labels.Operator} {
		if is != nil && !hasLabel(is.Labels, l) && !(b.Escalated && !g.cfg.parkedFor(is.Labels)) {
			continue
		}
		if e := g.forge.RemoveLabel(ctx, runID, b.Repo, b.Issue, l); e != nil {
			err = e
		}
	}
	return err
}

const followUpMarker = "<!-- hive-lite:follow-up fp=%s -->"

var (
	followUpFpRE    = regexp.MustCompile(`<!-- hive-lite:follow-up fp=([a-z0-9._:-]+) -->`)
	followUpCleanRE = regexp.MustCompile(`[^a-z0-9._:-]+`)
)

type filedFollowUp struct {
	Repo       string
	Number     int
	Title      string
	Actionable bool
	Existed    bool
}

func followUpFP(srcRepo string, srcIssue int, targetRepo string, f FollowUp) string {
	if raw := strings.TrimSpace(f.Fingerprint); raw != "" {
		if fp := trunc(followUpCleanRE.ReplaceAllString(strings.ToLower(raw), "-"), 120); fp != "" {
			return fp
		}
	}
	sum := sha256.Sum256([]byte(strings.ToLower(srcRepo) + "#" + strconv.Itoa(srcIssue) + "\x00" + strings.ToLower(targetRepo) + "\x00" + strings.TrimSpace(f.Title)))
	prefix := followUpCleanRE.ReplaceAllString(strings.ToLower(srcRepo), "-")
	return trunc(fmt.Sprintf("%s-%d-%s", prefix, srcIssue, hex.EncodeToString(sum[:6])), 120)
}

func (g *Governor) fileFollowUps(ctx context.Context, b *Bead, d *Decision) ([]filedFollowUp, error) {
	if len(d.FollowUps) == 0 {
		return nil, nil
	}
	openByRepo := map[string]map[string]int{}
	seen := map[string]bool{}
	var filed []filedFollowUp
	for _, f := range d.FollowUps {
		targetRepo, ok := g.cfg.managedRepo(f.Repo)
		if !ok {
			return nil, fmt.Errorf("follow_ups refused: repo %q is not in this spoke's or a peer spoke's roster", f.Repo)
		}
		title := trunc(strings.TrimSpace(f.Title), 200)
		fp := followUpFP(b.Repo, b.Issue, targetRepo, f)
		key := strings.ToLower(targetRepo) + "\x00" + fp
		if seen[key] {
			continue
		}
		seen[key] = true

		if existing := g.store.FollowUp(targetRepo, fp); existing > 0 {
			filed = append(filed, filedFollowUp{Repo: targetRepo, Number: existing, Title: title, Actionable: f.Actionable, Existed: true})
			continue
		}
		if existing := g.store.FollowUp(b.Repo, fp); existing > 0 {
			filed = append(filed, filedFollowUp{Repo: b.Repo, Number: existing, Title: title, Actionable: f.Actionable, Existed: true})
			continue
		}

		fps, ok := openByRepo[targetRepo]
		if !ok {
			is, err := g.forge.OpenIssues(ctx, targetRepo, 2)
			if err != nil {
				return nil, fmt.Errorf("%w: listing open issues in %s: %w", errInfra, targetRepo, err)
			}
			fps = map[string]int{}
			for _, item := range is {
				for _, m := range followUpFpRE.FindAllStringSubmatch(item.Body, -1) {
					fps[m[1]] = item.Number
				}
			}
			openByRepo[targetRepo] = fps
		}
		if existing := fps[fp]; existing > 0 {
			g.store.SetFollowUp(targetRepo, fp, existing, b.Repo, b.Issue)
			filed = append(filed, filedFollowUp{Repo: targetRepo, Number: existing, Title: title, Actionable: f.Actionable, Existed: true})
			continue
		}

		body := fmt.Sprintf("%s\n\n---\n🐝 Follow-up from %s#%d (filed by hive-lite decider `%s`).\n"+followUpMarker,
			strings.TrimSpace(f.Body), b.Repo, b.Issue, d.Agent, fp)
		var labels []string
		if f.Actionable && g.cfg.Intake.Actionable != "" {
			labels = []string{g.cfg.Intake.Actionable}
		}
		n, err := g.forge.CreateIssue(ctx, d.RunID, targetRepo, title, body, labels)
		var he *HTTPError
		if err != nil && !strings.EqualFold(targetRepo, b.Repo) && errors.As(err, &he) && (he.Status == 410 || (he.Status == 403 && strings.Contains(strings.ToLower(he.Body), "repository was archived"))) {
			body = fmt.Sprintf("This belongs in %s, which cannot take issues (issues turned off or repository archived), so it is tracked here.\n\n%s", targetRepo, body)
			if n, err = g.forge.CreateIssue(ctx, d.RunID, b.Repo, title, body, labels); err == nil {
				g.store.SetFollowUp(b.Repo, fp, n, b.Repo, b.Issue)
				filed = append(filed, filedFollowUp{Repo: b.Repo, Number: n, Title: title, Actionable: f.Actionable})
				continue
			}
		}
		if err != nil {
			return nil, fmt.Errorf("creating follow-up in %s: %w", targetRepo, err)
		}
		fps[fp] = n
		g.store.SetFollowUp(targetRepo, fp, n, b.Repo, b.Issue)
		filed = append(filed, filedFollowUp{Repo: targetRepo, Number: n, Title: title, Actionable: f.Actionable})
	}
	return filed, nil
}

func (g *Governor) admitBlockers(ctx context.Context, b *Bead, d *Decision) ([]blocker, error) {
	bs, why := blockerRefs(g.cfg, b, d)
	if why != "" {
		return nil, errors.New("wait refused: " + why)
	}
	admit := make([]bool, len(bs))
	for i := range bs {
		bl := &bs[i]
		is, err := g.forge.GetIssue(ctx, bl.Repo, bl.Number)
		switch {
		case isNotFound(err):
			return nil, fmt.Errorf("wait refused: waits_on %s#%d: no such issue", bl.Repo, bl.Number)
		case err != nil:
			return nil, fmt.Errorf("%w: reading %s#%d: %w", errInfra, bl.Repo, bl.Number, err)
		case is.State == "closed":
			return nil, fmt.Errorf("wait refused: waits_on %s#%d is already closed", bl.Repo, bl.Number)
		case is.PullRequest != nil:
			bl.Note = "a pull request"
		case !g.cfg.mayAdmit(is.Labels) || hasLabel(is.Labels, g.cfg.Intake.Decision):
			bl.Note = "not queued: its labels hold it or leave it to a person"
		case slices.ContainsFunc(g.cfg.admissionLabels(), func(l string) bool { return hasLabel(is.Labels, l) }):
			bl.Note = "already queued"
		default:
			admit[i], bl.Note = true, "queued for an agent now"
		}
	}
	for i, bl := range bs {
		if !admit[i] {
			continue
		}
		if err := g.forge.AddLabel(ctx, d.RunID, bl.Repo, bl.Number, g.cfg.Intake.Actionable); err != nil {
			return nil, fmt.Errorf("queueing %s#%d: %w", bl.Repo, bl.Number, err)
		}
	}
	return bs, nil
}

func formatBlockers(bs []blocker) string {
	if len(bs) == 0 {
		return ""
	}
	var s strings.Builder
	s.WriteString("\n\n**Waits on:**\n")
	for _, bl := range bs {
		fmt.Fprintf(&s, "- %s#%d (%s)\n", bl.Repo, bl.Number, bl.Note)
	}
	return strings.TrimRight(s.String(), "\n")
}

func formatFollowUps(filed []filedFollowUp) string {
	if len(filed) == 0 {
		return ""
	}
	var s strings.Builder
	s.WriteString("\n\n**Follow-up issues filed:**\n")
	for _, f := range filed {
		note := "for a person"
		if f.Actionable {
			note = "actionable"
		}
		if f.Existed {
			note += ", already filed"
		}
		fmt.Fprintf(&s, "- %s#%d — %s (%s)\n", f.Repo, f.Number, f.Title, note)
	}
	return strings.TrimRight(s.String(), "\n")
}

func (g *Governor) dispatch(ctx context.Context, c candidate, peers ...candidate) bool {
	fresh := c.role == "worker" && c.fb == nil
	if fresh && g.store.bundleState(c.bead.ID) == "open" {
		return false
	}
	g.mu.Lock()
	if full := len(g.jobs) >= g.maxParallel(); full || g.jobs[c.bead.ID] != nil {
		if full && g.jobs[c.bead.ID] == nil {
			g.unslotted++
		}
		g.mu.Unlock()
		return false
	}
	if c.role == "decider" {
		n := 0
		for _, j := range g.jobs {
			if j.Role == "decider" {
				n++
			}
		}
		if n >= max(1, g.maxParallel()/2) {
			g.mu.Unlock()
			return false
		}
	}
	j := &Job{Bead: c.bead.ID, Role: c.role, Started: time.Now()}
	if c.fb != nil {
		j.Why = c.fb.Why
	}
	g.jobs[c.bead.ID] = j
	g.mu.Unlock()

	b := c.bead
	prevStage := b.Stage
	b.OwnerRole, b.Lease = c.role, time.Now().Add(3*g.cfg.runTimeout()).Unix()
	if c.role == "worker" && c.fb == nil {
		b.Stage = StClaimed
	}
	_ = g.store.Save(b)
	log.Printf("%s: dispatch %s %s", b.ID, c.kind(), j.Why)
	if fresh {
		g.openBundle(c, peers)
	}
	go func() {
		var err error
		endUpkeep := func() {}
		if c.upkeep {
			endUpkeep = beginUpkeep(b)
		}
		switch c.role {
		case "reviewer":
			err = g.roles.Review(ctx, b, c.issue, c.pr)
		case "decider":
			var d *Decision
			if d, err = g.roles.Decide(ctx, b, c.issue, c.pr); err == nil {
				err = g.applyDecision(ctx, b, c.issue, c.pr, d)
			}
		default:
			err = g.roles.Work(ctx, b, c.issue, c.pr, c.fb)
		}
		b.OwnerRole, b.Lease = "", 0
		if err == nil && c.role == "worker" {
			b.MalformedNoChange = 0
		}
		if err != nil && ctx.Err() != nil {
			b.LastError = "interrupted by a restart: " + err.Error()
			if b.Stage == StClaimed {
				b.Stage = StActionable
			} else if c.role == "reviewer" {
				b.Stage = prevStage
			}
			log.Printf("%s: %s interrupted by shutdown", b.ID, c.kind())
		} else if err != nil && c.role == "decider" && evidenceRejected(err) {
			n := deciderRejections(b.LastError) + 1
			b.LastError = fmt.Sprintf("%s%d): %s", evidenceRejectMark, n, err.Error())
			b.BackoffUntil = time.Now().Add(time.Minute).Unix()
			if n >= maxDeciderRejections {
				b.DecideWhy = ""
				g.escalate(ctx, b, b.LastError)
			}
			log.Printf("%s: decider's evidence rejected (%d in a row): %v", b.ID, n, err)
		} else if err != nil && c.role == "decider" && waitRejected(err) {
			n := deciderRejections(b.LastError) + 1
			b.LastError = fmt.Sprintf("%s%d): %s", waitRejectMark, n, err.Error())
			b.BackoffUntil = time.Now().Add(time.Minute).Unix()
			if n >= maxDeciderRejections {
				b.DecideWhy = ""
				g.escalate(ctx, b, b.LastError)
			}
			log.Printf("%s: decider's wait rejected (%d in a row): %v", b.ID, n, err)
		} else if err != nil && c.role == "decider" && runRefRejected(err) {
			n := deciderRejections(b.LastError) + 1
			b.LastError = fmt.Sprintf("%s%d): %s", runRefRejectMark, n, err.Error())
			b.BackoffUntil = time.Now().Add(time.Minute).Unix()
			if n >= maxDeciderRejections {
				b.DecideWhy = ""
				g.escalate(ctx, b, b.LastError)
			}
			log.Printf("%s: decider's RUN ref rejected (%d in a row): %v", b.ID, n, err)
		} else if err != nil && c.role == "decider" {
			b.LastError = "decider: " + err.Error()
			b.BackoffUntil = time.Now().Add(5 * time.Minute).Unix()
			if until := g.roles.CoolUntil(g.cfg.Roles.Decider); errors.Is(err, errLimit) && !until.IsZero() {
				b.BackoffUntil = until.Unix()
			}
			if !errors.Is(err, errInfra) && !errors.Is(err, errQuota) {
				b.Decisions++
			}
			if errors.Is(err, errGuarded) {
				b.DecideWhy = ""
				g.escalateWith(ctx, b, whoOwner, b.LastError, "", false)
			} else if b.Decisions >= g.cfg.Governor.MaxDecisions {
				b.DecideWhy = ""
				g.escalate(ctx, b, b.LastError)
			}
			log.Printf("%s: decider failed: %v", b.ID, err)
		} else if errors.Is(err, errForgeDown) {
			b.LastError, b.BackoffUntil = err.Error(), time.Now().Add(2*time.Minute).Unix()
			if b.Stage == StClaimed {
				b.Stage = StActionable
			} else if c.role == "reviewer" {
				b.Stage = prevStage
			}
			log.Printf("%s: %s waits: %v", b.ID, c.kind(), err)
		} else if errors.Is(err, errQueued) && c.role == "worker" && c.pr != nil {
			b.Stage, b.LastError, b.BackoffUntil = StMergeReady, queuedMark(c.pr.Head.SHA), 0
			log.Printf("%s: PR #%d is in the merge queue: the %s round was not pushed", b.ID, c.pr.Number, c.kind())
		} else if errors.Is(err, errLimit) {
			b.LastError = err.Error()
			names := g.cfg.Roles.Worker
			if c.role == "reviewer" {
				names = g.cfg.Roles.Reviewer
			}
			until := g.roles.CoolUntil(names)
			if until.IsZero() {
				until = time.Now().Add(5 * time.Minute)
			}
			b.BackoffUntil = until.Unix()
			if b.Stage == StClaimed {
				b.Stage = StActionable
			} else if c.role == "reviewer" {
				b.Stage = prevStage
			}
			log.Printf("%s: %s waits for a usage limit until %s: %v", b.ID, c.kind(), until.UTC().Format("15:04Z"), err)
		} else if err != nil {
			prevFails := reviewFails(b.LastError)
			b.LastError = err.Error()
			if c.role == "reviewer" {
				b.LastError = fmt.Sprintf("%s%d): %s", reviewFailMark, prevFails+1, err.Error())
			}
			tries := 0
			if c.role == "worker" && c.fb != nil && c.fb.Why == "conflict" && !errors.Is(err, errInfra) && !errors.Is(err, errQuota) {
				b.countConflict(false)
				tries = b.ConflictRounds
				if errors.Is(err, errNoChange) {
					b.LastError = conflictMark(c.pr.Head.SHA) + ": " + b.LastError
				}
			} else {
				b.Retries++
				tries = b.Retries
			}
			b.BackoffUntil = time.Now().Add(time.Duration(1<<min(tries-1, 6)) * time.Minute).Unix()
			if b.Stage == StClaimed {
				b.Stage = StActionable
			} else if c.role == "reviewer" {
				b.Stage = prevStage
			}
			log.Printf("%s: %s failed: %v", b.ID, c.kind(), err)
			if c.role == "worker" {
				g.countMalformed(ctx, b, c.kind(), err)
			}
		}
		endUpkeep()
		if err := g.store.Save(b); err != nil {
			log.Printf("%s: save: %v", b.ID, err)
		}
		g.mu.Lock()
		delete(g.jobs, b.ID)
		g.mu.Unlock()
		g.Poke()
	}()
	return true
}

func (g *Governor) countMalformed(ctx context.Context, b *Bead, kind string, err error) {
	switch {
	case errors.Is(err, errMalformedNoChange) && b.MalformedNoChange == 0:
		b.MalformedNoChange = 1
	case errors.Is(err, errMalformedNoChange):
		b.MalformedNoChange = 2
		who := "worker"
		if kind == "fix" {
			who = "fix worker"
		}
		g.escalate(ctx, b, "the "+who+" returned a malformed no-change report after its one retry: "+b.LastError)
	case errors.Is(err, errNoChange):
		b.MalformedNoChange = 0
	case b.MalformedNoChange == 1:
		b.MalformedNoChange = 2
	}
}

func (g *Governor) mergeGate(ctx context.Context) {
	mode := g.cfg.mode()
	if mode == "advisory" {
		return
	}
	for _, repo := range g.cfg.Forge.Repos {
		ready, err := g.store.Beads("repo = ? AND stage = ?", repo, StMergeReady)
		if err != nil || len(ready) == 0 {
			continue
		}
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
			ci, err := g.forge.CIState(ctx, repo, p.Head.SHA)
			if err != nil {
				continue
			}
			headState := ci.HeadState
			if ci.State == "success" && g.cfg.requiredChecksOnly(repo) {
				headState = "success"
			}
			if headState == "failure" {
				names := failedCheckNames(g.forge.notOnBase(ctx, repo, ci.HeadFailures))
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
			if ci.State != "success" || headState != "success" || (rerunTried(b, p.Head.SHA) && !ci.Idle) {
				continue
			}
			if hasLabel(p.Labels, "needs-e2e") || hasLabel(p.Labels, "e2e-proof-required") {
				passed := false
				for _, check := range ci.Checks {
					if check.Name == "e2e-proof-gate" && check.Status == "completed" && check.Conclusion == "success" {
						passed = true
						break
					}
				}
				if !passed {
					continue
				}
			}
			if queued(b, p.Head.SHA) {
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
			if err := g.forge.Merge(ctx, repo, b.PR, p.Head.SHA, g.cfg.Governor.MergeMethod); errors.Is(err, errQueued) {
				log.Printf("%s: PR #%d enqueued in the merge queue", b.ID, b.PR)
				b.LastError = queuedMark(p.Head.SHA)
			} else if errors.Is(err, errConflict) {
				log.Printf("%s: PR #%d conflicts with its base: conflict round", b.ID, b.PR)
				if g.baseMergedLoop(ctx, b) {
					_ = g.store.Save(b)
					continue
				}
				if !strings.HasPrefix(b.LastError, errBaseMerged) {
					b.Retries = 0
				}
				b.Stage, b.BackoffUntil = StPROpen, 0
				g.markConflict(b, p.Head.SHA)
			} else if err != nil && g.handleMergeRefusal(ctx, b, p, err) {
			} else if err != nil {
				log.Printf("%s: merge: %v", b.ID, err)
				b.LastError = "merge: " + err.Error()
				b.BackoffUntil = time.Now().Add(mergeRetryWait).Unix()
			} else {
				log.Printf("%s: merged PR #%d", b.ID, b.PR)
				b.Stage = StMerged

				b.resetConflicts()
			}
			_ = g.store.Save(b)
			break
		}
	}
}

var requiredCheckRefusalRE = regexp.MustCompile(`(?i)required status check "([^"]+)" is failing`)

func refusedRequiredChecks(err error) []string {
	var he *HTTPError
	if !errors.As(err, &he) || (he.Status != 405 && he.Status != 422) {
		return nil
	}
	msg := he.Body
	var body struct {
		Message string `json:"message"`
	}
	if json.Unmarshal([]byte(he.Body), &body) == nil && body.Message != "" {
		msg = body.Message
	} else {
		msg = strings.ReplaceAll(msg, `\"`, `"`)
	}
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

func (g *Governor) Jobs() []Job {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []Job
	for _, j := range g.jobs {
		out = append(out, *j)
	}
	sortStable(out, func(a, b Job) bool { return a.Started.Before(b.Started) })
	return out
}

func sortStable[T any](s []T, less func(a, b T) bool) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && less(s[j], s[j-1]); j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

func formatEvidence(ev []Evidence) string {
	if len(ev) == 0 {
		return ""
	}
	var s strings.Builder
	s.WriteString("<details><summary>evidence (checked by hive-lite)</summary>\n\n")
	for _, e := range ev {
		ref := "`" + e.Ref + "`"
		if e.URL != "" {
			ref = "[" + e.Ref + "](" + e.URL + ")"
		}
		fmt.Fprintf(&s, "- %s %s: %s\n", e.Kind, ref, strings.ReplaceAll(e.Claim, "\n", " "))
	}
	s.WriteString("\n</details>")
	return s.String()
}

const parkNoCI = "the reviewer approved, but the repo reports no CI on this PR"

var gateRecheck = 10 * time.Minute

const parkConflictCap = "conflict rounds did not converge"

const conflictTotalFactor = 3

const parkNoRequired = "the required check"

const requiredGrace = time.Hour

const parkStuck = "the check"

const stuckWait = 10 * time.Minute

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
		strings.HasPrefix(lastErr, parkStuck+" ") ||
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

const triageDecision = "triage found that this issue needs the maintainer's decision before any work (its question is in the Discussion). Make that decision on their behalf: DIRECT the first slice, CLOSE_ISSUE if it is not wanted or already done, RUN if a CI run would settle it, ESCALATE only if it truly needs the person"

func (g *Governor) guarded(ctx context.Context, b *Bead, pr *PRState, hit string) {
	why := fmt.Sprintf("PR #%d changes the guarded path %s: only a person merges it", pr.Number, hit)
	if g.deciderOn() && b.Decisions < g.cfg.Governor.MaxDecisions {
		b.Stage, b.LastError = StNeedsHuman, why
		b.DecideWhy = why + guardedAsk
		return
	}
	g.escalateWith(ctx, b, whoOwner, why+"; "+ownerMerges, "", false)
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
	g.escalateWith(ctx, b, whoOwner, fmt.Sprintf("PR #%d changes %s and its review quorum approved it, but no decider ruling is left to merge it; %s", pr.Number, what, ownerMerges), "", false)
}

const extraDirected = "directed"

func (g *Governor) extraRuling(b *Bead, pr *PRState, gs gateState) {
	b.ExtraRuling, b.Decisions = pr.Head.SHA, g.cfg.Governor.MaxDecisions-1
	why := quorumWhy(pr, gs, g.cfg.quorumN()) + ". The item's rulings were used up; this is one more, for this approved head only"
	b.Stage, b.LastError, b.DecideWhy = StNeedsHuman, why, why
	log.Printf("%s: rulings used up, but the quorum approved %s and CI is green: one more ruling", b.ID, short(pr.Head.SHA))
}

var errGuarded = errors.New("guarded path")

func assigned(is *Issue, login string) bool {
	for _, u := range is.Assignees {
		if login != "" && strings.EqualFold(u.Login, login) {
			return true
		}
	}
	return false
}

const stallAfter = 6 * time.Hour

const reopenGrace = 10 * time.Minute

const (
	maxWait   = 30 * 24 * time.Hour
	waitGrace = 12 * time.Hour
)

func checkWaitUntil(d *Decision, now time.Time) (time.Time, string) {
	u := strings.TrimSpace(d.Until)
	if u == "" {
		return time.Time{}, `WAIT_UNTIL needs "until" (RFC 3339)`
	}
	t, err := time.Parse(time.RFC3339, u)
	if err != nil {
		return time.Time{}, fmt.Sprintf("until %q is not RFC 3339: %v", u, err)
	}
	if !t.After(now) {
		return time.Time{}, fmt.Sprintf("until %s is not in the future", t.UTC().Format(time.RFC3339))
	}
	deadline := d.waitDeadline
	if deadline.IsZero() {
		deadline = now.Add(maxWait + waitGrace)
	}
	if t.After(deadline) {
		return time.Time{}, fmt.Sprintf("until %s is more than 30 days ahead", t.UTC().Format(time.RFC3339))
	}
	if strings.TrimSpace(d.Then) == "" {
		return time.Time{}, `WAIT_UNTIL needs "then" (what to check when the date arrives)`
	}
	return t, ""
}

func waitDate(until string) string {
	if t, err := time.Parse(time.RFC3339, strings.TrimSpace(until)); err == nil {
		return t.UTC().Format("2006-01-02 15:04 UTC")
	}
	return strings.TrimSpace(until)
}

func rank(cands []candidate, since map[string]int64) {
	order := map[string]int{"decider": 0, "fix": 1, "reviewer": 2, "worker": 3}
	sortStable(cands, func(a, b candidate) bool {
		if ka, kb := order[a.kind()], order[b.kind()]; ka != kb {
			return ka < kb
		}
		return since[a.bead.ID] < since[b.bead.ID]
	})
}

const (
	alreadyDoneMark = "the agent reports the change is already present"
	alreadyDoneWhy  = "WORKER CLAIM TO VERIFY (not evidence): verify it in the code at the PR head or the default branch, then CLOSE_ISSUE (no PR), MERGE (green CI and review at the head) or RUN (only a red check the diff cannot cause is left: re-run it), or DIRECT if the claim is wrong. "
)

func alreadyDone(b *Bead) bool { return strings.Contains(b.LastError, alreadyDoneMark) }

func directedNoChangeWhy(sha string) string {
	return "the worker made no change under the decider's DIRECT ruling (head " + sha + "): "
}

const directRefused = "DIRECT refused: the worker already made no change under your last DIRECT ruling at this head"

func refuseDirect(b *Bead, pr *PRState) bool {
	rerunRefused := evidenceRejections(b.LastError) > 0 && strings.Contains(b.LastError, errRerunRefused.Error())
	return pr != nil && !rerunRefused && b.DirectedNoChangeSHA != "" && b.DirectedNoChangeSHA == pr.Head.SHA
}
