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

// Governor is the deterministic control loop (spec §7). Plain code selects,
// orders and assigns work; agents never pick their own.
type Governor struct {
	cfg   *Config
	store *Store
	forge *Forge
	roles *Roles

	contrib *ContributeHub // nil unless [contribute] is on

	kick chan struct{}
	mu   sync.Mutex
	jobs map[string]*Job // bead id -> running job

	tune      *tuner   // nil unless [tune] is on; used only by Tick
	tuneCI    *ciTuner // nil unless [tune].open_prs is on
	tuned     int      // the tuner's limit on agents at once (under mu)
	unslotted int      // items this tick that found every slot taken (under mu)

	triedLeft map[string]bool // left PRs already tried this start (stale.go)
	covered   map[string]bool // bead id -> a live open PR covered its issue when last asked: logs a change once (under mu)

	lastTick, tickTook time.Time
	tickDur            time.Duration
	load               map[string]string // repo -> idle | busy | drain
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

// maxParallel is how many agents may run at once now. The caller holds mu.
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

// candidate is a unit of work the tick decided on.
type candidate struct {
	bead  *Bead
	issue *Issue
	pr    *PRState
	role  string
	fb    *Feedback
	// covered: an open PR names the issue already (set where bundling is on)
	covered bool
	// upkeep: the item stays parked for the owner's merge (keepMergeable)
	upkeep bool
}

func (g *Governor) Tick(ctx context.Context) {
	start := time.Now()
	// Repos are polled in parallel (8 at a time); results are merged in
	// config order so selection stays deterministic.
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

// covers is one tick's answers to: does someone's live open PR cover this
// issue, by intake's rule (OpenPRCovers)? A worker run beside one would open a
// second PR for the same fix. Admission and dispatch ask the same thing, so
// each issue is asked about once per tick and both act on one answer. The next
// tick asks again, until the PR is closed or goes stale.
type covers struct {
	g     *Governor
	repo  string
	asked map[int]coverAnswer
}

type coverAnswer struct {
	covered bool
	err     error // the forge could not say: no run starts on a guess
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

// freesSlot says whether an issue that has not started holds no queue slot
// because a PR covers it. Without an answer it keeps its slot.
func (c *covers) freesSlot(ctx context.Context, issue int) bool {
	covered, err := c.ask(ctx, issue)
	return covered && err == nil
}

// count is how many issues wait for a PR that covers them.
func (c *covers) count() int {
	n := 0
	for _, a := range c.asked {
		if a.covered && a.err == nil {
			n++
		}
	}
	return n
}

// reconcile reads one repo from the forge and moves beads through the
// state machine; it returns the runs this tick wants.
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
	// a contributor's PR (from their fork) that an item has adopted is that
	// item's PR, though it is not on a hive-lite/ branch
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
	// A PR whose item waits on a person (escalated: needs-human or
	// needs-operator) holds no PR slot: one stuck item must not stop new
	// work (James, 2026-12-20; 5 of 7 slots waited on him).
	// A PR whose item sleeps on a WAIT_UNTIL ruling holds no slot either:
	// tunaOS (cap 3) merged nothing on 2026-12-21 while two of its slots
	// waited days for a base fix.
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

	// Admission: a repo takes at most max_queued issues that have not
	// started. The rest stay labelled on the forge and wait outside the
	// pipeline, so a backlog cannot pile up behind a repo whose PR slots are
	// full (tunaOS, capped at 3 PRs, once held 10 queued beads).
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
		case is == nil && len(issues) < 100: // closed or unlabelled (the list is one page)
			b.Stage, b.LastError = StClosed, "the issue is closed or no longer labelled actionable"
		case is != nil && g.cfg.parkedFor(is.Labels):
			// a person parked it: it waits on them, not in the queue
			b.Stage, b.Escalated, b.LastError = StNeedsHuman, true, parkedByLabel
			b.DoneProbe = "" // of an earlier escalation
		case prs[b.Issue] == nil && !(g.contrib != nil && g.store.Leased(b.ID)) && cover.freesSlot(ctx, b.Issue):
			continue // it waits on someone's PR, and holds no slot meanwhile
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
			continue // it shares another issue's PR, and moves with it
		}
		if hasLabel(is.Labels, g.cfg.Labels.Hold) {
			continue // hold on the issue: bypass entirely
		}
		if known, err := g.store.Bead(beadID(repo, is.Number)); err != nil {
			return out, err
		} else if known == nil {
			if g.cfg.parkedFor(is.Labels) {
				continue
			}
			if room <= 0 {
				waiting++
				continue // not admitted yet: no slot in the queue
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
	// What the status page says about the repo: the load, and why it drains.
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

	// Beads whose PR left the open list: merged or closed by a human.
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

// step derives one bead's stage from the forge and its own record.
func (g *Governor) step(ctx context.Context, b *Bead, is *Issue, pr *PRState, load string) (candidate, bool) {
	gc := g.cfg.Governor
	// Before all else, so that a parked PR and one whose RUN is the E2E run get
	// their line too. Only the wait that comes with it moves the item.
	proof := g.e2eProof(ctx, b, pr)
	if proof == proofAdded {
		return candidate{}, false
	}
	if b.Plumb != "" {
		return g.followRun(ctx, b, is, pr) // a RUN in flight: nothing else moves it
	}
	if g.contrib != nil && g.store.Leased(b.ID) {
		return candidate{}, false // a contributor holds it
	}
	needsHuman := g.cfg.parkedFor(is.Labels)
	if !(b.Stage == StNeedsHuman && b.Escalated && needsHuman) {
		b.MergeWait = "" // it no longer waits for the owner's merge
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
		// Parked for the owner or an operator: frozen until they act. Their comment is
		// their answer, and the decider takes it from there.
		if !g.queued(b) {
			// once per start: assignee and board (idempotent). An operator's
			// item never goes on the owner's board.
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
			// The answer is spent once the decider has it. The bead stays in
			// its stage, so without a fresh start a re-escalation would
			// find the same comment "after it was queued" and loop.
			_ = g.store.RestartStage(b.ID)
			b.Retries, b.Escalated, b.BackoffUntil, b.Decisions, b.RunsUsed, b.MalformedNoChange = 0, false, 0, 0, 0, 0
			b.resetConflicts()
			b.DirectedNoChangeSHA = "" // the answer may be to try again
			g.store.ForgetConflicts(b.ID)
			b.DecideWhy = fmt.Sprintf(answeredWhy+" (%s, issuecomment-%d); rule on that answer:\n%s", c.User.Login, c.ID, trunc(c.Body, 3000))
			b.LastError = b.DecideWhy
			g.store.SetCommentMark(b.Repo, b.Issue, operatorRetryMark, CommentMark{})
			if g.deciderOn() {
				return candidate{bead: b, issue: is, pr: pr, role: "decider"}, true
			}
			needsHuman = false
		} else if strings.HasPrefix(b.DecideWhy, unansweredWhy) && g.deciderOn() {
			// The retry below did not get its ruling yet (a usage limit, a restart).
			if time.Now().Unix() < b.BackoffUntil {
				return candidate{}, false
			}
			return candidate{bead: b, issue: is, pr: pr, role: "decider"}, true
		} else if why := g.probeReleased(ctx, b, is); why != "" {
			// The person's step is done, and nobody had to say so (done_probe.go).
			g.queue(ctx, b, "", false)
			_ = g.store.RestartStage(b.ID)
			b.Retries, b.Escalated, b.BackoffUntil, b.Decisions, b.RunsUsed, b.MalformedNoChange = 0, false, 0, 0, 0, 0
			b.ConflictRounds, b.ConflictUnproven = 0, 0 // ConflictTotal stays: a check is no person's word
			g.store.ForgetConflicts(b.ID)
			b.DecideWhy, b.LastError = why, why
			g.store.SetCommentMark(b.Repo, b.Issue, operatorRetryMark, CommentMark{})
			// That escalation is over: a next step gets its own comment, which
			// tells its person, and not a silent edit of this one.
			g.store.SetCommentMark(b.Repo, b.Issue, escalationMarker, CommentMark{})
			return candidate{bead: b, issue: is, pr: pr, role: "decider"}, true
		} else if g.operatorRetryDue(b, is) {
			// No operator came: the decider rules again on today's state. The
			// label stays until it does, and escalating again adds no comment.
			b.DecideWhy = unansweredWhy + "; rule again on the state of today. If the old obstacle is still there, prefer a step that agents can take (DIRECT, RUN, WAIT_UNTIL or CLOSE_ISSUE). ESCALATE again only if a person must act. The earlier reason:\n" + trunc(b.LastError, 3000)
			b.Retries, b.BackoffUntil, b.Decisions, b.RunsUsed, b.MergedOpenRounds, b.MalformedNoChange = 0, 0, 0, 0, 0, 0
			b.ConflictRounds, b.ConflictUnproven = 0, 0 // ConflictTotal stays: no person came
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
		// Triage said a person must decide first. The decider decides on
		// the maintainer's behalf; only what it escalates reaches them
		// (the maintainer, 2026-12-18).
		b.Stage, b.DecideWhy = StNeedsHuman, triageDecision
	}
	if (b.Stage == StPROpen || b.Stage == StFixing || b.Stage == StMergeReady) && pr != nil && !g.running(b.ID) {
		// The stall sweep: whatever keeps an item in a PR stage this long,
		// it gets a ruling (or a person). Parking changes the stage, so the
		// clock restarts and the sweep cannot loop.
		// A usage-limit wait must reach its normal retry path before being called stuck.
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
		b.DirectedNoChangeSHA = "" // a person took the label off: whoever takes the item now may try again
	}
	reviewAgain := false
	if b.Stage == StNeedsHuman && !needsHuman && pr != nil {
		if n := neededAt(b, pr.Head.SHA); n != nil && (b.Escalated || strings.HasPrefix(b.DecideWhy, noPushHelps) && n.edited(pr)) {
			// A person took the label off, or edited the PR before the ruling
			// on its text: what the review asked for may be there now, at the
			// same head. A reviewer looks again before anyone rules. (An edit
			// alone never unparks: the PR's author can make one.)
			dropBlocker(b, pr)
			b.DecideWhy = ""
			if !b.Escalated {
				b.Stage, b.LastError = StPROpen, ""
			}
			reviewAgain = true
		}
	}
	// A person who takes the label off an item at the conflict cap starts it
	// again (below) with a new round budget, which a ruling cannot give it.
	capRetry := b.Escalated && !needsHuman && strings.Contains(b.LastError, parkConflictCap)
	if b.Stage == StNeedsHuman && b.DecideWhy == "" && g.deciderOn() && b.Decisions < gc.MaxDecisions && decidable(b) && !capRetry && !reviewAgain {
		// parked for a human before the decider existed (or by an older
		// build): the decider takes it now
		b.DecideWhy = "it was parked for a human: " + b.LastError
	}
	if b.Stage == StNeedsHuman && b.DecideWhy != "" && g.deciderOn() {
		if time.Now().Unix() < b.BackoffUntil {
			return candidate{}, false
		}
		return candidate{bead: b, issue: is, pr: pr, role: "decider"}, true
	}
	if b.Stage == StNeedsHuman && b.Escalated && needsHuman && pr != nil && gateParked(b.LastError) && time.Now().Unix() >= b.BackoffUntil {
		// Parked only because the merge gate could not pass. The PR still
		// holds one of the repo's PR slots, so a parked PR whose gate now
		// passes goes back into the pipeline by itself instead of holding
		// the slot until someone notices (tunaOS PR #5820).
		b.BackoffUntil = time.Now().Add(gateRecheck).Unix()
		if ci, err := g.forge.CIState(ctx, b.Repo, pr.Head.SHA); err == nil && ci.State == "success" &&
			!(strings.HasPrefix(b.LastError, parkStuck+" ") && g.stuckHolds(b, pr.Head.SHA, ci)) { // else it would be parked again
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
		// A human removed the needs-human label: that is the retry signal.
		b.Retries, b.Escalated, b.LastError, b.BackoffUntil, b.Decisions, b.RunsUsed, b.MalformedNoChange = 0, false, "", 0, 0, 0, 0
		b.resetConflicts()
		b.MergedOpenRounds = 0 // a person said go on: a multi-part issue gets its phases again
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
		// closed, then reopened with the actionable label still on: more
		// to do, so start again. The grace keeps an issue list read just
		// before our own close from restarting it.
		log.Printf("%s: reopened: starting again", b.ID)
		totalRuns := b.RunsTotal
		*b = Bead{ID: b.ID, Ref: b.Ref, Title: b.Title, Repo: b.Repo, Issue: b.Issue, Stage: StActionable, RunsTotal: totalRuns}
	}
	if b.Stage == StMerged && !needsHuman && b.PR != 0 {
		// The PR merged but the issue is still open (a partial PR, or one
		// that did not close it): after a grace period for GitHub to close
		// it, start on the next part instead of holding the issue forever.
		if !strings.HasPrefix(b.LastError, mergedOpenMark) {
			b.LastError = fmt.Sprintf("%s%d", mergedOpenMark, b.PR)
			b.BackoffUntil = time.Now().Add(nextPartGrace).Unix()
			return candidate{}, false
		}
		if time.Now().Unix() < b.BackoffUntil {
			return candidate{}, false
		}
		if g.deciderOn() {
			// The issue may be left open on purpose (post-merge steps, a
			// wait, acceptance) or be done already: the decider rules before
			// any worker starts on a repo where the work may have merged.
			merged := b.PR
			// A merged PR ends one phase; this question starts another and
			// gets a fresh ruling budget, but only maxMergedOpenRounds times:
			// merge, still open, rule must reach a person in the end.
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
			// merged outside the merge gate (from the merge queue) before
			// GitHub closed the issue: done, not "start over"
			if p, err := g.forge.GetPR(ctx, b.Repo, b.PR); err == nil && p.Merged {
				b.Stage = StMerged

				b.resetConflicts()
				return candidate{}, false
			}
		}
		if b.Stage != StActionable && b.Stage != StClaimed {
			b.Stage = StActionable // PR gone (closed/deleted branch): start over
			b.PR, b.HeadSHA = 0, ""
		}
		malformedReport := b.MalformedNoChange == 1 // its one corrective retry is owed
		// "No change" normally needs a ruling, but a PR-description-shaped
		// response gets one bounded retry before it can reach the decider.
		if b.Retries > 0 && alreadyDone(b) && g.deciderOn() {
			return g.park(ctx, b, is, pr, alreadyDoneWhy+"the worker reports the issue is already satisfied on the default branch and made no change: "+b.LastError)
		}
		if b.Retries > 0 && strings.Contains(b.LastError, errNoChange.Error()) && !malformedReport && g.deciderOn() {
			if b.Direction != "" {
				// already ruled on, and the worker still has nothing to do: a
				// further ruling would only loop; only a person can go on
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
		return candidate{}, false // GitHub has not caught up with our push yet
	}
	if g.contrib != nil && g.store.ConflictPushed(b.ID, pr.Number, pr.Head.SHA) {
		b.countConflict(true)
	}
	if pr.Head.SHA != b.HeadSHA {
		b.HeadSHA = pr.Head.SHA // pushed by us or by a human
		if strings.Contains(b.LastError, errNoChange.Error()) || reviewFails(b.LastError) > 0 {
			b.LastError, b.MalformedNoChange = "", 0 // an earlier no-change or review failure does not carry over to a new head
		}
	}
	if b.ConflictUnproven > 0 {
		// Before main moves again: did the last conflict round do its job?
		if p, err := g.forge.GetPR(ctx, b.Repo, pr.Number); err == nil && p.Head.SHA == pr.Head.SHA && p.mergesCleanly() {
			b.proveConflicts()
		}
	}
	if b.Stage == StActionable || b.Stage == StClaimed {
		b.Stage = StPROpen
	}
	// asked at most once per step, and only before something that would push to
	// the branch, re-run its checks or spend a round or a ruling on it
	inQueue := sync.OnceValue(func() bool { return g.inMergeQueue(ctx, b, pr) })
	if b.Stage == StMergeReady && queued(b, pr.Head.SHA) && inQueue() {
		return candidate{}, false // in the merge queue at this head: GitHub merges it
	}
	fix := func(fb *Feedback) (candidate, bool) {
		if inQueue() {
			return candidate{}, false // GitHub refuses a push to a queued branch
		}
		malformedReport := b.MalformedNoChange == 1 // its one corrective retry is owed
		directed := ""
		if b.DirectionPending {
			directed = directedNoChangeWhy(pr.Head.SHA)
		}
		if fb.Why == "conflict" && b.ConflictRounds >= gc.MaxRetries {
			// No ruling clears this cap, so none is spent on it: MERGE and
			// DIRECT both came straight back here (tuna-desktop#2034).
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
		// a failed conflict round counts in ConflictRounds, not in Retries
		ran := b.Retries > 0 || conflictNoChange(b, pr.Head.SHA)
		if ran && b.DirectionPending && !malformedReport && strings.Contains(b.LastError, errNoChange.Error()) {
			b.DirectedNoChangeSHA = pr.Head.SHA // Decide refuses another DIRECT at this head
		}
		// A fix round that changed nothing says why: the decider rules on
		// that instead of the worker being re-dispatched blindly. PR-body-
		// shaped reports are the exception: they get one bounded retry.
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
			// the author's rounds that pushed nothing: ConflictRounds has none of them
			if n := g.store.ConflictUnpushed(b.ID, pr.Number, pr.Head.SHA); n >= gc.MaxRetries {
				return g.park(ctx, b, is, pr, fmt.Sprintf("%d conflict rounds went to the PR's author and ended without a push: the PR still conflicts with its base (last head %s)", n, short(pr.Head.SHA)))
			}
		}
		maxTries := gc.MaxRetries
		if fb.Why == "conflict" {
			// ConflictRounds caps these: used-up fix rounds must not stop one,
			// or the last fix is never reviewed. Retries still holds the rounds
			// an outage stopped or that had nothing to merge, so it stays a bound.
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
			return candidate{}, false // a contributor's PR: its author fixes it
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
	// ciFix hands a worker the checks that fail on the head only. A check that
	// also fails on the PR's base is not the PR's to fix: that goes to the
	// decider, with no round spent. Merge gating is untouched.
	ciFix := func(failed []CheckRun) (candidate, bool) {
		own, onBase := g.forge.splitOnBase(ctx, b.Repo, pr.Base.Ref, failed)
		if len(onBase) > 0 && len(own) == 0 {
			names := make([]string, len(onBase))
			for i, c := range onBase {
				names[i] = c.Name
			}
			if g.waitForRedBase(ctx, b, pr, names) {
				return candidate{}, false
			}
			b.CIHandledSHA = pr.Head.SHA // ruled on once; not again for this head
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
	// GitHub runs no pull_request workflows on a PR that conflicts with its
	// base: nothing reports on the head and CI would read pending forever.
	if (ci.State == "pending" || ci.State == "none") && !anyReported(ci.Checks) {
		if p, err := g.forge.GetPR(ctx, b.Repo, pr.Number); err == nil && p.MergeableState == "dirty" {
			return conflictRound(" and has no checks")
		}
	}
	// GitHub can leave a check queued for good, and CI then reads pending
	// forever: tuna-os/hive#428 waited 28 hours with a dozen red checks beside
	// four queued ones. Try to clear it (once per head), then act on what
	// failed. Also when this head's CI was ruled on before: the check may have
	// stuck since.
	if g.stuckHolds(b, pr.Head.SHA, ci) {
		if inQueue() || g.awaitProof(ctx, b, pr, proof) {
			return candidate{}, false
		}
		b.Stage = StPROpen
		if g.clearStuck(ctx, b, pr, ci) {
			return candidate{}, false
		}
		if ci.State == "success" && neededAt(b, pr.Head.SHA) == nil && !g.cfg.requiredChecksOnly(b.Repo) {
			// what the merge gate would act on if the stuck check let it
			red := slices.DeleteFunc(slices.Clone(ci.HeadFailures), func(c CheckRun) bool { return c.Conclusion == "pending" }) // a commit status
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
		ci.State = "failure" // for the paths below only: the merge gate reads CI itself
	} else if ci.State == "failure" && b.StuckMark == cancelMark(pr.Head.SHA) && b.CIHandledSHA != pr.Head.SHA {
		// The cancel landed. The jobs it ended get their re-run before anyone
		// is asked to fix what failed: they are not the change's failures.
		if inQueue() || g.awaitProof(ctx, b, pr, proof) || g.clearStuck(ctx, b, pr, ci) {
			return candidate{}, false
		}
	}
	// CI that tests the PR merged into its base (Pipelines-as-Code on the
	// tuna-os cluster) fails every check on a conflicting PR: "does not merge
	// cleanly". A CI fix round cannot help; the conflict comes first.
	// tunaOS#5872 had three CI fix rounds for a conflict on 2026-12-19.
	if ci.State == "failure" && b.CIHandledSHA != pr.Head.SHA {
		if p, err := g.forge.GetPR(ctx, b.Repo, pr.Number); err == nil && p.MergeableState == "dirty" {
			return conflictRound(" and its checks failed")
		}
	}
	switch ci.State {
	case "pending":
		b.Stage = StPROpen
		if name := missingRequired(ci); name != "" && g.store.InStageFor(b.ID) > requiredGrace {
			// A check from outside Actions (Pipelines-as-Code) reports on a
			// conflicting PR too, so anyReported above does not see that the
			// Actions checks can never come: tunaOS#6101 on 2026-12-23.
			if p, err := g.forge.GetPR(ctx, b.Repo, pr.Number); err == nil && p.MergeableState == "dirty" {
				return conflictRound(fmt.Sprintf(" and %q never reported", name))
			}
			// Every other check finished an hour ago and this one never
			// came: the branch rule likely names a job no workflow runs.
			// Only a person can change the rule, so no ruling is spent.
			g.escalate(ctx, b, fmt.Sprintf("%s %q never reported on %s while every other check finished; the branch rule may name a check no workflow runs any more", parkNoRequired, name, short(pr.Head.SHA)))
		}
		return candidate{}, false
	case "failure":
		if b.CIHandledSHA != pr.Head.SHA {
			if inQueue() || g.awaitProof(ctx, b, pr, proof) {
				return candidate{}, false
			}
			// a required check red only because a leg was cancelled needs a
			// re-run of the failed jobs, once per head, not a fix round
			if ids := g.forge.CancelledOnly(ctx, b.Repo, ci.Failed); len(ids) > 0 {
				if rerunTried(b, pr.Head.SHA) {
					if g.deciderOn() && b.Decisions < gc.MaxDecisions {
						b.CIHandledSHA = pr.Head.SHA // ruled on once; not again for this head
						return g.park(ctx, b, is, pr, "CI failed again after hive-lite re-ran the cancelled jobs on this head")
					}
				} else if g.rerunRuns(ctx, b, pr, ids, "CI failed only through cancelled jobs") {
					return candidate{}, false
				}
			}
			// a Pipelines-as-Code check cancelled or timed out by the
			// cluster (a k3s restart, a Kueue eviction, a full quota) tested
			// nothing: /retest it once per head, spending no fix round and
			// no RUN. 24 items got no-change fix rounds for exactly this on
			// 2026-12-20, and most then escalated.
			if names := pacInfraOnly(ci.Failed, g.cfg.PaC().Prefix); len(names) > 0 {
				if rerunTried(b, pr.Head.SHA) {
					if g.deciderOn() && b.Decisions < gc.MaxDecisions {
						b.CIHandledSHA = pr.Head.SHA // ruled on once; not again for this head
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
		// Retries also counts successful fix rounds, and LastError also holds
		// restarts, usage limits and merge-gate states; only the failure count
		// in the reviewer's own error mark means reviews kept failing.
		if n := reviewFails(b.LastError); n >= gc.MaxRetries {
			return g.park(ctx, b, is, pr, "the review did not complete: "+b.LastError)
		}
		return candidate{bead: b, issue: is, pr: pr, role: "reviewer"}, true
	}
	if b.Verdict == "REQUEST_CHANGES" {
		return fix(&Feedback{Why: "review", Verdict: b.VerdictBody})
	}
	// Approved, but the repo reports no CI at all: the merge gate needs green
	// CI, so without this the PR would wait forever. A grace period covers
	// checks that register a little after the push.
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
		b.LastError = "" // the wait is over: the merge gate looks again
	}
	b.Stage = StMergeReady
	return candidate{}, false
}

// baseMergedLoop: the last conflict round found the base already merged in and
// GitHub still refuses the merge. Once those rounds used up max_retries the
// bead goes to a person instead of cycling again. It reports
// whether it parked the bead.
func (g *Governor) baseMergedLoop(ctx context.Context, b *Bead) bool {
	if !strings.HasPrefix(b.LastError, errBaseMerged) || b.Retries < g.cfg.Governor.MaxRetries {
		return false
	}
	why := fmt.Sprintf("%s (%d rounds)", errBaseMerged, b.Retries)
	if g.deciderOn() && b.Decisions < g.cfg.Governor.MaxDecisions {
		// the decider can close a PR whose work already landed, merge it, or escalate
		b.Stage, b.DecideWhy, b.LastError = StNeedsHuman, why, why
		return true
	}
	g.escalate(ctx, b, why)
	return true
}

// queuedMark records "enqueued at this head, at this time" in last_error.
func queuedMark(sha string) string {
	return fmt.Sprintf("in merge queue @%s since %d", sha, time.Now().Unix())
}

// inMergeQueue asks GitHub whether the PR is in the merge queue, whoever put it
// there. If so, the bead waits in StMergeReady under a queue mark; the merge
// gate still checks everything before it merges or enqueues. A PR that merged
// or closed since the PR list was read also waits: the next tick sees it. When
// GitHub does not answer, hive-lite's own mark decides.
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

// queued: marked as enqueued at this head within the last 45 min. After that it
// is enqueued again: a queue run that failed drops the PR without telling us.
// Only inMergeQueue knows whether it is in the queue now.
func queued(b *Bead, sha string) bool {
	var at string
	var ts int64
	if n, _ := fmt.Sscanf(b.LastError, "in merge queue @%s since %d", &at, &ts); n != 2 || at != sha {
		return false
	}
	return time.Since(time.Unix(ts, 0)) < 45*time.Minute
}

// conflictMark records "GitHub refused to merge this head: it conflicts with
// the base" in last_error; step turns it into a conflict round.
// A merged PR whose issue stays open: the issue gets its next part after a
// grace period (GitHub closes an issue a few seconds after a closing merge).
const (
	// Fresh ruling budgets a merged-and-still-open issue gets. Each one needs a
	// merged PR, so it is progress, not a loop: with 2, three tuna-desktop issues
	// of many parts (#1204, #1733, #1902) stopped for a person after their third
	// merge on 2026-12-23.
	maxMergedOpenRounds = 8
	mergedOpenMark      = "merged, issue still open: PR #"
	nextPartMark        = "next part after PR #"
)

var nextPartGrace = 15 * time.Minute

// mergeRetryWait is how long a refused merge waits before it is tried again.
var mergeRetryWait = 10 * time.Minute

// nextPartAfter is the merged PR a new attempt follows on from, or 0.
func nextPartAfter(b *Bead) int {
	n, _ := strconv.Atoi(strings.TrimPrefix(b.LastError, nextPartMark))
	if !strings.HasPrefix(b.LastError, nextPartMark) {
		return 0
	}
	return n
}

func conflictMark(sha string) string { return "merge conflict @" + sha }

// evidenceRejectMark prefixes LastError after the decider's evidence was
// rejected, carrying the count in a row: "decider: evidence rejected (2): ...".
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

// evidenceRejected: the ruling failed only because its evidence did not
// check out, GitHub refused the re-run it asked for, it was a DIRECT the
// worker already had nothing to do under, or a RUN that waits on a PR's head
// for a run nothing starts (not an outage, not a bad ruling of another kind).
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

// reviewFailMark prefixes LastError after a failed review run, carrying the
// count of consecutive failures: "review failed (3): <error>".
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

// stuckHolds: the head has stuck checks and the PR waits for one of them. That
// is so while CI reads pending; when the required checks are green, for an
// approved head at the merge gate, which waits for every check on it, and for a
// review that waits for the re-run of a check.
func (g *Governor) stuckHolds(b *Bead, sha string, ci CI) bool {
	if len(ci.Stuck) == 0 {
		return false
	}
	if ci.State != "success" {
		return ci.State == "pending"
	}
	if n := neededAt(b, sha); n != nil {
		// a check it names, or a job of the same run: supplyNeeds waits for both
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
		return false // its review or fix round goes first
	}
	return rerunTried(b, sha) || !g.cfg.requiredChecksOnly(b.Repo)
}

// clearStuck tries to get the stuck checks of a head moving, in two steps, each
// once per head: it cancels their workflow runs that have not finished (GitHub
// re-runs only a finished run), and on a later look it re-runs what is still
// stuck and finished, with the jobs cancelled on the head, as that uses up the
// head's one re-run. With nothing to cancel it re-runs at once. It reports
// whether to wait for the result; that is news, so a head whose CI was handled
// before is no longer. StuckMark keeps each step to once per head all the same.
func (g *Governor) clearStuck(ctx context.Context, b *Bead, pr *PRState, ci CI) bool {
	sha := pr.Head.SHA
	if rerunTried(b, sha) || b.StuckMark == rerunMark(sha) {
		return false
	}
	cancelled := b.StuckMark == cancelMark(sha) // on an earlier look
	var open, over []int64
	var pipelines []string
	seen := map[int64]bool{}
	for _, c := range ci.Stuck {
		// one at a time: a check that is neither kind, or a run that cannot be
		// read, must not keep the others from their try
		ids, names, _ := rerunTargets([]CheckRun{c}, g.cfg.PaC().Prefix)
		pipelines = append(pipelines, names...)
		for _, id := range ids {
			if seen[id] {
				continue
			}
			seen[id] = true
			run, err := g.forge.Run(ctx, b.Repo, id)
			switch {
			case forgeRefused(err): // gone, or not ours to read
			case err != nil:
				return true // an outage: look again next tick
			case run.Event == "workflow_dispatch": // may publish, and gates no PR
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
		b.StuckMark = cancelMark(sha) // also when refused: one try per head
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
		// one at a time: a refused one does not undo the others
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

// pacInfraRE: what Pipelines-as-Code writes into a check the cluster ended
// before the change was tested: a timeout, a cancelled or evicted run.
var pacInfraRE = regexp.MustCompile(`PipelineRunTimeout|TaskRunCancelled|PipelineRunCancelled|TaskRunTimeout|\bEvicted\b|ExceededNodeResources`)

// pacInfraOnly returns the pipeline names of the failed checks when every one
// is a Pipelines-as-Code check the cluster ended (cancelled, timed out, or a
// timeout or eviction in its output); nil when any failure may be the
// change's own.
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

// retestPaC posts "/retest <pipeline>" for each name on the PR and marks the
// head as re-run, so a second failure there is not re-run again.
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
	// GitHub named these checks as failing, so believe it: every run of the
	// name counts, not only the newest. A newer skipped or successful run of
	// the same name (another workflow's job, a re-run) does not clear the
	// refusal: installer#638 and #625 had a newer skipped "Unit Tests (no
	// display)" beside the failed one, escape-hatch#487 a newer successful
	// "e2e-proof-gate" beside a cancelled one, and each retried the merge
	// every tick instead of getting a fix round or a re-run.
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
	// a real failure wins over a cancellation of the same name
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

// branchUpdatedMark starts last_error after hive-lite merged a PR's base into
// its head: the next CI failure gets a fix round, not a second update.
const branchUpdatedMark = "branch updated onto its base: "

// updateStale merges the base into a PR whose CI failed while it is behind
// its base, once per fix round: main has often fixed the failure since
// (gtk-office-suite#1337 and #1966, tunaOS#5128, tuna-desktop#365 and #1722
// were escalated on 2026-12-20, and updating the branch fixed them). The
// failing checks are already known not to be red on the base. It reports
// whether it updated the branch; then CI runs again on the new head.
// The head itself says whether it was updated already: last_error does not,
// as a usage limit, a restart or a no-change round overwrites it, and on
// 2026-12-21 that let 9 of 42 updates go onto a head that was itself an
// update (tuna-desktop#2181 got four in a row). None of the 9 fixed CI, and
// each one hid the worker's "no change" from the decider.
// The error is GitHub's refusal of the update: errConflict means the head
// needs a conflict round, as a CI fix would leave the conflict in place.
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
	b.BackoffUntil = time.Now().Add(time.Minute).Unix() // GitHub makes the new head
	log.Printf("%s: PR #%d: CI failed %d commits behind %s: updated the branch", b.ID, pr.Number, n, pr.Base.Ref)
	return true, nil
}

const (
	redBaseMark = "waiting for the base's CI: " // starts last_error while a PR waits on a red base
	redBaseWait = 30 * time.Minute              // how often a waiting PR looks at its base again
	redBaseMax  = 24 * time.Hour                // then the decider rules on it as before
)

// waitForRedBase parks a PR whose only CI failures are red on its base too:
// a main-wide breakage. One issue per repo, base and checks tracks the
// breakage (filed once, labelled actionable so hive-lite fixes main), and
// every PR it holds up waits on it, looking at the base again every
// redBaseWait, instead of each going to the decider and an operator
// (hive-lite#148: tuna-desktop's orca-speech, gtk-office-suite's validators
// on 2026-12-20). Once the base is green the PR's failures are its own again.
// After redBaseMax, or when no issue can be filed, it reports false and the
// decider rules as before.
func (g *Governor) waitForRedBase(ctx context.Context, b *Bead, pr *PRState, names []string) bool {
	since := time.Now().Unix()
	if rest, ok := strings.CutPrefix(b.LastError, redBaseMark); ok {
		if _, err := fmt.Sscanf(rest[strings.LastIndex(rest, " since ")+1:], "since %d", &since); err != nil {
			since = time.Now().Unix()
		}
	}
	if time.Since(time.Unix(since, 0)) > redBaseMax || g.cfg.mode() == "advisory" {
		return false
	}
	n := g.redBaseIssue(ctx, b, pr.Base.Ref, names)
	if n == 0 {
		return false
	}
	if !strings.HasPrefix(b.LastError, redBaseMark) {
		log.Printf("%s: PR #%d fails only checks red on %s too: waiting on #%d", b.ID, pr.Number, pr.Base.Ref, n)
	}
	b.Stage = StPROpen
	b.LastError = fmt.Sprintf("%s%s red on %s too, tracked in #%d; since %d", redBaseMark, strings.Join(names, ", "), pr.Base.Ref, n, since)
	b.BackoffUntil = time.Now().Add(redBaseWait).Unix()
	return true
}

// redBaseIssue is the open issue tracking checks red on base in b's repo,
// filed when there is none; 0 when it cannot be filed.
func (g *Governor) redBaseIssue(ctx context.Context, b *Bead, base string, names []string) int {
	names = slices.Sorted(slices.Values(names))
	h := sha256.Sum256([]byte(base + "\x00" + strings.Join(names, "\x00")))
	fp := "red-base-" + hex.EncodeToString(h[:8])
	if n := g.store.FollowUp(b.Repo, fp); n > 0 {
		if is, err := g.forge.GetIssue(ctx, b.Repo, n); err != nil || is.State != "closed" {
			return n
		}
	}
	title := trunc(fmt.Sprintf("CI is red on %s: %s", base, strings.Join(names, ", ")), 200)
	body := fmt.Sprintf("The %s check(s) fail on the head of `%s`, so every PR that targets it fails them too, through no fault of its own. hive-lite found this on #%d and parks such PRs until these checks pass on `%s` again.\n\n**Done when:** %s pass on `%s`.\n\n<!-- hive-lite:follow-up fp=%s -->",
		strings.Join(names, ", "), base, b.Issue, base, strings.Join(names, ", "), base, fp)
	n, err := g.forge.CreateIssue(ctx, "", b.Repo, title, body, []string{g.cfg.Labels.Actionable})
	if err != nil || n == 0 {
		log.Printf("%s: filing the red-base issue: %v", b.ID, err)
		return 0
	}
	g.store.SetFollowUp(b.Repo, fp, n, b.Repo, b.Issue)
	return n
}

// rerunMark records "the failed jobs of a cancelled CI run were re-run on this
// head" in ci_handled_sha: one re-run per head, and a fix
// round on the head (which sets it to the sha) still follows.
func rerunMark(sha string) string { return "rerun@" + sha }

// markRerun records that the head had its one re-run.
func markRerun(b *Bead, sha string) {
	b.CIHandledSHA, b.StuckMark = rerunMark(sha), rerunMark(sha)
}

// cancelMark records in stuck_mark that the stuck runs of this head were
// cancelled. It is not rerunMark: the head still has its one re-run.
func cancelMark(sha string) string { return "cancel@" + sha }

func rerunTried(b *Bead, sha string) bool { return b.CIHandledSHA == rerunMark(sha) }

// markConflict records a conflicting head. Rounds are counted (ConflictRounds)
// when they were pushed, or when hive-lite's worker ran and failed: a count the
// merge gate and decider never zero.
func (g *Governor) markConflict(b *Bead, sha string) {
	b.LastError = conflictMark(sha)
}

func conflicted(b *Bead, sha string) bool { return b.LastError == conflictMark(sha) }

// conflictNoChange: the last conflict round at this head made no change, and
// last_error holds the worker's reason behind the conflict mark. The head still
// conflicts. Marking it again (markConflict) would lose the reason and send the
// worker out once more (hive-lite#293).
func conflictNoChange(b *Bead, sha string) bool {
	return strings.HasPrefix(b.LastError, conflictMark(sha)+": ") && strings.Contains(b.LastError, errNoChange.Error())
}

// noCIGrace is how long an approved PR waits for CI to appear at all.
var noCIGrace = 30 * time.Minute

func (g *Governor) deciderOn() bool {
	return g.cfg.mode() != "advisory" && len(g.cfg.Roles.Decider) > 0
}

// decidable: parked beads the decider may take. A PR a person closed, and
// advisory proposals, are a person's call.
// parkedByLabel: the issue carries the needs-human label (a person's, or the
// decider's own escalation): it waits for the label to come off.
const parkedByLabel = "parked: the issue is labelled needs-human"

func decidable(b *Bead) bool {
	return b.LastError != "PR closed without merge" && b.LastError != "advisory proposal posted" && b.LastError != parkedByLabel
}

// park hands a stuck bead to the decider, which rules on the maintainer's
// behalf; a human gets it only when the decider is off, out of rulings, or
// itself escalates.
func (g *Governor) park(ctx context.Context, b *Bead, is *Issue, pr *PRState, why string) (candidate, bool) {
	if g.splitBundle(ctx, b, why) {
		return candidate{}, false // several issues in one PR: each goes on alone instead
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

// applyDecision carries out the decider's ruling. One comment records it on
// the issue: the maintainer reads rulings, not status updates.
func (g *Governor) applyDecision(ctx context.Context, b *Bead, is *Issue, pr *PRState, d *Decision) error {
	if why := checkFollowUps(g.cfg, d); why != "" {
		return errors.New("follow_ups refused: " + why)
	}
	var (
		ci       CI
		touched  bool
		quorum   bool // a guarded PR: it merges by review quorum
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
			return errors.New("MERGE refused: CI is failing") // the gate holds even for the decider
		}
		// a workflow change merges only past the workflow safety check and
		// with both reviews' approval of this head, a guarded one only with
		// its review quorum: the decider is no bypass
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
		_ = g.forge.RemoveLabel(ctx, d.RunID, b.Repo, b.Issue, g.cfg.Intake.Decision) // decided
	}
	if b.Decisions == 0 && b.ExtraRuling == extraDirected {
		b.ExtraRuling = "" // the budget was reset since
	}
	b.Decisions++
	rejectedBefore := b.LastError
	if strings.HasPrefix(b.DecideWhy, alreadyDoneWhy) && d.Decision != "DIRECT" && d.Decision != "RUN" && d.Decision != "WAIT_UNTIL" {
		// (RUN and WAIT_UNTIL give their ruling back below)
		b.Decisions-- // verifying a worker's "already done" claim uses no ruling unless it sends work back
	}
	if evidenceRejections(b.LastError) > 0 {
		b.LastError = "" // a ruling went through: the rejections in a row end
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
	// Rulings that keep work moving edit the item's status comment (posted
	// once the ruling is applied, so it shows where the item went); a close
	// and an escalation are new comments, for the record and the person.
	// The store keeps every ruling's full text (the item's page shows them);
	// the status comment shows the latest in short.
	statusBody := ""
	defer func() {
		g.store.SetRunPosted(d.RunID, body)
		if statusBody != "" {
			g.status(ctx, d.RunID, b, strings.Replace(statusBody, d.Rationale, sentences(d.Rationale, 2), 1), "")
		}
	}()
	// Any park label comes off on a ruling that moves the item, whoever put
	// it there: another spoke's leftover label kept school's worker off
	// escape-hatch#264 twice after a DIRECT.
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
		// A ruling to merge supersedes any earlier direction: nothing is left
		// for the worker unless the merge itself needs a conflict round.
		// A bead parked because the base is already merged in must not get a
		// fresh round budget: park left that reason in last_error.
		baseMerged := strings.HasPrefix(b.LastError, errBaseMerged)
		b.Direction, b.DirectionPending, b.BackoffUntil = "", false, 0
		if !baseMerged {
			b.Retries = 0
		}
		if quorum {
			n := g.cfg.quorumN()
			if !quorumMet(g.store, b, pr.Head.SHA, n) {
				// the decider is no bypass: the head goes to its review
				// quorum, and back to the decider once the quorum approves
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
				b.Stage = StPROpen // the merge gate merges it once CI is green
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
			// the gate passed but this head lacks both reviews: send it to
			// them, and the merge gate merges it once both approve. Refusing
			// spent two rulings on escape-hatch#238 (2026-12-19).
			b.Stage, b.Verdict, b.ReviewSHA, b.DecideWhy = StPROpen, "", "", ""
			statusBody = body + "\n\nIt changes a workflow, so it merges once the reviewer and the workflow security review approve this head."
			unpark()
			log.Printf("%s: decider MERGE of a workflow change: to the reviews first", b.ID)
			return nil
		}
		// The ruling is the maintainer's approval of this head.
		b.Verdict, b.ReviewSHA, b.DecideWhy = "APPROVE", pr.Head.SHA, ""
		b.VerdictBody = "✅ approved by hive-lite's decider on the maintainer's behalf: " + d.Rationale
		statusBody = body
		unpark()
		if ci.State == "pending" {
			b.Stage = StPROpen // the merge gate merges it once CI is green
			return nil
		}
		if g.store.Paused("merge") {
			// approved and recorded; the merge gate merges it after resume
			b.Stage, b.LastError = StMergeReady, "merges are paused"
			return nil
		}
		// green, or a repo with no CI at all: the ruling is the gate
		err := g.forge.Merge(ctx, b.Repo, pr.Number, pr.Head.SHA, g.cfg.Governor.MergeMethod)
		if errors.Is(err, errQueued) {
			b.Stage, b.LastError = StMergeReady, queuedMark(pr.Head.SHA) // GitHub merges it from the queue
			log.Printf("%s: decider enqueued PR #%d", b.ID, pr.Number)
			return nil
		}
		if errors.Is(err, errConflict) {
			// approved, but it conflicts with the base: a conflict round, then
			// the normal gate (CI and review of the merged head)
			if baseMerged {
				// a conflict round cannot help: the base is already in the head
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
			// a person reviews every close while closes are paused: the
			// ruling and its checked evidence become a proposal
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
		// a RUN gathers facts for the next ruling: it uses none (gtk-office-suite#3041)
		b.Decisions--
		b.RunsUsed, b.RunsTotal = b.RunsUsed+1, b.RunsTotal+1
		if err := g.startRun(ctx, b, d); err != nil {
			if errors.Is(err, errRerunRefused) {
				// GitHub's refusal to re-run is evidence for the next ruling,
				// not a started RUN.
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
		// WAIT_UNTIL rests until a date without using a ruling or the maintainer's board.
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
		b.Decisions = g.cfg.Governor.MaxDecisions // the decider's own call: no more rulings
		// re-ruling on a person's reply to an escalation and escalating
		// again continues that escalation: no new comment, no new ping
		// (about 14 items re-pinged in 3 minutes on 2026-12-20)
		continuing := strings.HasPrefix(b.DecideWhy, answeredWhy) || strings.HasPrefix(b.DecideWhy, unansweredWhy)
		why := deciderEscalated + d.Rationale
		if pr != nil && d.who() == whoOwner && strings.HasSuffix(b.DecideWhy, guardedAsk) {
			why += "\n\nThe PR is approved and changes a guarded path: " + ownerMerges
		}
		if d.DoneProbe != nil || !strings.HasPrefix(b.DecideWhy, unansweredWhy) { // unanswered: the old probe still holds
			g.setProbe(b, d.DoneProbe, d.who())
		}
		b.DecideWhy = ""
		wasEscalated := b.Escalated
		g.escalateWith(ctx, b, d.who(), why, formatFollowUps(filed), continuing)
		if wasEscalated && len(filed) > 0 {
			_ = g.forge.Comment(ctx, d.RunID, b.Repo, b.Issue, strings.TrimSpace(formatFollowUps(filed)))
		}
	default: // DIRECT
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

// deciderEscalated starts the reason of an item that an ESCALATE ruling parked.
const deciderEscalated = "the decider escalated: "

// Who an escalation is for. The owner gets only what needs him: his
// accounts and consoles, secrets and keys, org-admin settings, a product or
// policy call he has not made, hardware he holds, and words posted upstream
// in the project's name. Anything else a person must do is an operator's:
// any maintainer with write access can do it. An audit of the owner's queue
// on 2026-12-19 found 15 of 66 items truly his.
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

// escalate parks a bead for a person: one label and one comment, ever. These
// are hive-lite's own mechanical stops (a round cap, a check
// that never reports, a refused merge, a decider that keeps failing): an
// operator's work. Without a decider nothing sorts owner from operator, so
// the owner gets them as before.
func (g *Governor) escalate(ctx context.Context, b *Bead, why string) {
	who := whoOwner
	if g.deciderOn() {
		who = whoOperator
	}
	if !b.Escalated {
		b.DoneProbe = "" // of an earlier escalation
	}
	g.escalateWith(ctx, b, who, why, "", false)
}

// continuing: this re-escalates an item whose escalation a person answered,
// so it is the same episode however long ago it began.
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
		// Still the same escalation, to the same person, but its comment names
		// a check that hive-lite no longer runs, or lacks the one it runs.
		who = cmp.Or(mWho, who)
	} else {
		// one line per new escalation: escalations per hour are counted from
		// the log ("needs an operator" / "needs the owner")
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
	if !parked { // else the caller comments it
		body += extra
	}
	if probe != "" {
		body += "\n\n" + probe
	}
	if b.VerdictBody != "" && b.PostedReviewSHA != b.ReviewSHA {
		body += "\n\n<details><summary>last review</summary>\n\n" + b.VerdictBody + "\n</details>"
	}
	// Escalated means "a park label is on the issue": removing it is the
	// person's retry signal. Advisory mode cannot label, so there a parked
	// bead stays parked. GitHub creates a missing label on first use.
	if !parked && g.cfg.mode() != "advisory" && g.forge.AddLabel(ctx, "", b.Repo, b.Issue, label) == nil {
		b.Escalated = true
	}
	// One comment per escalation episode, so one notification and one ping.
	// The same item escalated again to the same person edits it: after
	// they answered (continuing), or within a day for the same reason
	// (tunaOS#4154 got two operator escalations 56 minutes apart). An
	// unchanged reason and probe are not even an edit.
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
		} else if m.ID != 0 { // the comment is as it was: fixProbeComment tries again an interval from now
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

// answeredWhy starts the decider's reason when a person replied to an escalation.
const answeredWhy = "the maintainer answered on the issue after it was escalated"

// unansweredWhy starts the decider's reason when nobody answered in time.
const unansweredWhy = "no operator answered the escalation"

// operatorRetryMark remembers how often an unanswered item was ruled on again.
const operatorRetryMark = "operator-retry"

// An item parked for an operator is ruled on again after a day without an
// answer, then after two, four and at most seven days. Hive-lite must run
// without anyone at the desk (the maintainer, 2026-12-22), and what blocked an
// item often clears by itself.
const (
	operatorRetryAfter = 24 * time.Hour
	operatorRetryMax   = 7 * 24 * time.Hour
)

// operatorRetryDue reports, once per wait, that an operator's item went
// unanswered long enough. The owner's items wait for the owner, and so does an
// item that a person parked by hand.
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

// escalationClass is what an escalation is about, without its details: the
// reason up to its first colon or parenthesis ("the decider escalated",
// "3 fix rounds did not converge").
func escalationClass(why string) string {
	if i := strings.IndexAny(why, ":("); i > 0 {
		why = why[:i]
	}
	return strings.TrimSpace(trunc(why, 80))
}

// status edits the item's one living status comment, creating it the first
// time: the stage, the latest event in short with its evidence, CI and the
// next step. Progress goes here, not into new comments: an edit notifies
// nobody. The history stays in the store, on the item's page.
// next says what happens now; empty, it follows from the bead.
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
	// triage's done-when lived in this comment before the pipeline took
	// the item: keep it in view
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

// sentences keeps the first n sentences of s.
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

// unlabel takes the park labels off the issue: those it carries, or both
// when the issue is not at hand.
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
		if existing := g.store.FollowUp(b.Repo, fp); existing > 0 { // filed here before: targetRepo has issues off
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
			// The target repo has issues turned off (tuna-os/athens, 2026-12-19:
			// brussels#287's ruling failed on it every tick). File the work in
			// the source repo, saying where it belongs, so it is still tracked.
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

// admitBlockers makes sure an agent can take each open issue a WAIT_UNTIL
// waits on: one that carries no admission label gets the intake one. An issue
// that is held or waits on a person keeps its labels; the wait stands. It
// reads every issue before it labels any, so a refused ruling writes nothing.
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

// dispatch starts c's run if a slot is free. peers are the tick's candidates,
// from which a small issue may take companions along (bundle.go).
func (g *Governor) dispatch(ctx context.Context, c candidate, peers ...candidate) bool {
	fresh := c.role == "worker" && c.fb == nil
	if fresh && g.store.bundleState(c.bead.ID) == "open" {
		return false // it went into another candidate's PR this tick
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
		// rulings rank first: a pile of them must not take every slot from
		// fixes, reviews and merges (80 decisions fed on 2026-12-18)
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
			// hive-lite is shutting down (a deploy or restart) and cut the
			// run short: not the item's fault, so it costs no try or ruling.
			b.LastError = "interrupted by a restart: " + err.Error()
			if b.Stage == StClaimed {
				b.Stage = StActionable
			} else if c.role == "reviewer" {
				b.Stage = prevStage
			}
			log.Printf("%s: %s interrupted by shutdown", b.ID, c.kind())
		} else if err != nil && c.role == "decider" && evidenceRejected(err) {
			// Evidence that does not check out costs no ruling: the decider
			// is asked again with the checker's message (rejectedNote), and
			// only maxDeciderRejections in a row reach a person. Each had
			// spent a ruling (spindle#112, tuna-remote#14, compass#558).
			n := deciderRejections(b.LastError) + 1
			b.LastError = fmt.Sprintf("%s%d): %s", evidenceRejectMark, n, err.Error())
			b.BackoffUntil = time.Now().Add(time.Minute).Unix()
			if n >= maxDeciderRejections {
				b.DecideWhy = ""
				g.escalate(ctx, b, b.LastError)
			}
			log.Printf("%s: decider's evidence rejected (%d in a row): %v", b.ID, n, err)
		} else if err != nil && c.role == "decider" && waitRejected(err) {
			// A refused WAIT_UNTIL is fed back to the decider without using a ruling.
			n := deciderRejections(b.LastError) + 1
			b.LastError = fmt.Sprintf("%s%d): %s", waitRejectMark, n, err.Error())
			b.BackoffUntil = time.Now().Add(time.Minute).Unix()
			if n >= maxDeciderRejections {
				b.DecideWhy = ""
				g.escalate(ctx, b, b.LastError)
			}
			log.Printf("%s: decider's wait rejected (%d in a row): %v", b.ID, n, err)
		} else if err != nil && c.role == "decider" && runRefRejected(err) {
			// A rejected ref costs no ruling, but repeated refusals reach an operator.
			n := deciderRejections(b.LastError) + 1
			b.LastError = fmt.Sprintf("%s%d): %s", runRefRejectMark, n, err.Error())
			b.BackoffUntil = time.Now().Add(time.Minute).Unix()
			if n >= maxDeciderRejections {
				b.DecideWhy = ""
				g.escalate(ctx, b, b.LastError)
			}
			log.Printf("%s: decider's RUN ref rejected (%d in a row): %v", b.ID, n, err)
		} else if err != nil && c.role == "decider" {
			// A failed ruling counts (the cap bounds what a stuck item costs);
			// an outage does not.
			b.LastError = "decider: " + err.Error()
			b.BackoffUntil = time.Now().Add(5 * time.Minute).Unix()
			if until := g.roles.CoolUntil(g.cfg.Roles.Decider); errors.Is(err, errLimit) && !until.IsZero() {
				b.BackoffUntil = until.Unix() // a subscription ran out: wait for it
			}
			if !errors.Is(err, errInfra) && !errors.Is(err, errQuota) {
				b.Decisions++
			}
			if errors.Is(err, errGuarded) {
				// a guarded PR is the owner's to merge: asking again repeats the MERGE
				b.DecideWhy = ""
				g.escalateWith(ctx, b, whoOwner, b.LastError, "", false)
			} else if b.Decisions >= g.cfg.Governor.MaxDecisions {
				b.DecideWhy = ""
				g.escalate(ctx, b, b.LastError)
			}
			log.Printf("%s: decider failed: %v", b.ID, err)
		} else if errors.Is(err, errForgeDown) {
			// The checkout could not reach the forge; no agent ran.
			b.LastError, b.BackoffUntil = err.Error(), time.Now().Add(2*time.Minute).Unix()
			if b.Stage == StClaimed {
				b.Stage = StActionable
			} else if c.role == "reviewer" {
				b.Stage = prevStage
			}
			log.Printf("%s: %s waits: %v", b.ID, c.kind(), err)
		} else if errors.Is(err, errQueued) && c.role == "worker" && c.pr != nil {
			// The PR entered the merge queue while the agent ran, so GitHub
			// refused the push: wait on the queue, and do not count a try.
			b.Stage, b.LastError, b.BackoffUntil = StMergeReady, queuedMark(c.pr.Head.SHA), 0
			log.Printf("%s: PR #%d is in the merge queue: the %s round was not pushed", b.ID, c.pr.Number, c.kind())
		} else if errors.Is(err, errLimit) {
			// A subscription ran out: wait for it, and do not count a try.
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
				b.countConflict(false) // it ran and failed; publish counts the pushed ones
				tries = b.ConflictRounds
				if errors.Is(err, errNoChange) {
					b.LastError = conflictMark(c.pr.Head.SHA) + ": " + b.LastError
				}
			} else {
				b.Retries++
				tries = b.Retries
			}
			// exponential backoff: 1, 2, 4 … minutes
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

// countMalformed moves b.MalformedNoChange on after a worker run that failed
// and counted as a try. Every such run leaves the "retry owed" state, so a
// malformed report buys at most one run past max_retries.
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
		b.MalformedNoChange = 0 // blocked or already done: the decider takes it as usual
	case b.MalformedNoChange == 1:
		b.MalformedNoChange = 2 // a crash or timeout uses the retry up
	}
}

// mergeGate merges at most one PR per repo per tick (spec §7.4).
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
				continue // a refused merge waits mergeRetryWait before asking again
			}
			p, err := g.forge.GetPR(ctx, repo, b.PR)
			if err != nil || p.State != "open" || p.Draft || p.Head.SHA != b.HeadSHA || hasHold(g.cfg, p.Labels) {
				continue // in pr-hold, waits here until a human removes the hold label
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
				continue // never merged past the workflow gate
			}
			extra := false // only a ruling past max_decisions is missing: asked for below, once CI is green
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
				headState = "success" // the repo's other checks are advisory
			}
			if headState == "failure" {
				names := failedCheckNames(g.forge.notOnBase(ctx, repo, ci.HeadFailures))
				if len(names) > 0 {
					if g.inMergeQueue(ctx, b, p) {
						_ = g.store.Save(b)
						continue // GitHub merges or drops it; a fix round could not push
					}
					if g.handleRefusedCheckNames(ctx, b, p, names) {
						_ = g.store.Save(b)
						continue
					}
					if extra && b.CIHandledSHA == p.Head.SHA {
						g.noRulingLeft(ctx, b, p, gs) // acted on at this head already: no fix round follows
						_ = g.store.Save(b)
						continue
					}
					b.Stage, b.LastError, b.BackoffUntil = StPROpen, refusedCIMark(p.Head.SHA, names), 0
					_ = g.store.Save(b)
					continue
				}
				headState = "success" // the base branch fails the same checks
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
				continue // in the merge queue at this head: GitHub merges it
			}
			if extra {
				g.extraRuling(b, p, gs)
				_ = g.store.Save(b)
				continue // never merged without the decider's MERGE
			}
			if g.store.Paused("merge") {
				continue // a person paused merges: approved PRs wait here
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
				// approved: only the conflict is left. Rounds that found the
				// base already merged in keep their count.
				if !strings.HasPrefix(b.LastError, errBaseMerged) {
					b.Retries = 0
				}
				b.Stage, b.BackoffUntil = StPROpen, 0
				g.markConflict(b, p.Head.SHA)
			} else if err != nil && g.handleMergeRefusal(ctx, b, p, err) {
				// handled (re-run, wait, decider park, or CI fix round)
			} else if err != nil {
				log.Printf("%s: merge: %v", b.ID, err)
				b.LastError = "merge: " + err.Error()
				// GitHub refused for a reason the next tick cannot change (a
				// failing required check, a ruleset): wait instead of asking
				// again every tick.
				b.BackoffUntil = time.Now().Add(mergeRetryWait).Unix()
			} else {
				log.Printf("%s: merged PR #%d", b.ID, b.PR)
				b.Stage = StMerged

				b.resetConflicts()
			}
			_ = g.store.Save(b)
			break // one merge per repo per tick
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

// handleMergeRefusal checks whether a refused merge was caused by a required
// check failing outside CIState's view (e.g. an unlisted ruleset check or a
// check dropped by notOnBase). Cancelled-only checks get one re-run per head
// (and go to the decider on a second cancellation); real failures go to a CI
// fix round instead of retrying the merge.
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
	// a malformed report owed its corrective retry goes to a CI fix round below, not to a ruling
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

// formatEvidence lists what a ruling rests on, each item checked by hive-lite.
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

// parkNoCI starts the reason for parking an approved PR in a repo with no CI.
const parkNoCI = "the reviewer approved, but the repo reports no CI on this PR"

// gateRecheck is how often a PR parked at the merge gate is checked again.
var gateRecheck = 10 * time.Minute

// parkConflictCap follows the round count in the reason for parking a PR that
// used up its conflict rounds.
const parkConflictCap = "conflict rounds did not converge"

// conflictTotalFactor times max_retries is the hard limit on a PR's conflict
// rounds. It includes the ones a mergeable head forgave, so a base that always
// moves on first cannot keep a PR in conflict rounds for good.
const conflictTotalFactor = 3

// parkNoRequired starts the reason for parking a PR whose required check
// never reports.
const parkNoRequired = "the required check"

// requiredGrace: how long a PR waits on a required check that never reports.
const requiredGrace = time.Hour

// parkStuck starts the reason for parking a PR whose check stays queued.
const parkStuck = "the check"

// stuckWait: how long a cancel or re-run of a stuck check gets to show.
const stuckWait = 10 * time.Minute

// missingRequired names a required check that has not reported while
// nothing else on the head is running.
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

// gateParked: the bead was parked only because the merge gate could not
// pass (CI red after the fix rounds, or no CI at all), not for a person's
// decision. These reasons are hive-lite's own wording.
func gateParked(lastErr string) bool {
	return strings.Contains(lastErr, "(last feedback: ci)") || strings.HasPrefix(lastErr, parkNoCI) || strings.HasPrefix(lastErr, parkNoRequired+" ") ||
		strings.HasPrefix(lastErr, parkStuck+" ") ||
		strings.Contains(lastErr, "MERGE refused: CI is failing")
}

// anyReported: some check has reported on the head, queued or done.
func anyReported(checks []CheckRun) bool {
	for _, c := range checks {
		if c.Status != "expected" {
			return true
		}
	}
	return false
}

// triageDecision is why the decider takes an issue triage left for a
// person's decision.
const triageDecision = "triage found that this issue needs the maintainer's decision before any work (its question is in the Discussion). Make that decision on their behalf: DIRECT the first slice, CLOSE_ISSUE if it is not wanted or already done, RUN if a CI run would settle it, ESCALATE only if it truly needs the person"

// guarded parks an approved PR that changes a guarded path a person must
// merge: an owner-only path, or any guarded path with the review quorum off
// (quorum.go). The decider rules first, because the guarded change may not
// be needed (hive-lite#2: one optional CI hunk sent a whole PR to the owner;
// dropping it let the rest merge). What is left is the owner's: he reserved
// guarded paths for himself (2026-12-19), so it is not an operator's merge
// (hive-lite#85).
func (g *Governor) guarded(ctx context.Context, b *Bead, pr *PRState, hit string) {
	why := fmt.Sprintf("PR #%d changes the guarded path %s: only a person merges it", pr.Number, hit)
	if g.deciderOn() && b.Decisions < g.cfg.Governor.MaxDecisions {
		b.Stage, b.LastError = StNeedsHuman, why
		b.DecideWhy = why + guardedAsk
		return
	}
	g.escalateWith(ctx, b, whoOwner, why+"; "+ownerMerges, "", false)
}

// quorumReady says whether a guarded PR the reviews approved may merge now:
// its review quorum approved this head and the decider ruled MERGE on it.
// Otherwise it sends the head back to its quorum, to the decider, or, with no
// ruling left, to the owner. extra: the item used up max_decisions but may get
// one more ruling at this head (extraRuling); the merge gate checks CI first.
func (g *Governor) quorumReady(ctx context.Context, b *Bead, pr *PRState, gs gateState) (ready, extra bool) {
	n := g.cfg.quorumN()
	if !quorumMet(g.store, b, pr.Head.SHA, n) {
		// approved before the quorum, or by one reviewer: review it again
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

// noRulingLeft gives the owner a PR its quorum approved when no decider ruling
// can merge it.
func (g *Governor) noRulingLeft(ctx context.Context, b *Bead, pr *PRState, gs gateState) {
	what := gs.hit
	if what == "" {
		what = "a workflow the safety check flags"
	}
	g.escalateWith(ctx, b, whoOwner, fmt.Sprintf("PR #%d changes %s and its review quorum approved it, but no decider ruling is left to merge it; %s", pr.Number, what, ownerMerges), "", false)
}

// extraDirected in Bead.ExtraRuling: the extra ruling was a DIRECT, so the
// item gets no other until its budget is reset.
const extraDirected = "directed"

// extraRuling asks the decider for one ruling past max_decisions on a head its
// quorum approved and the merge gate found green: the budget stops loops, and
// this PR has converged (hive-lite#305). Each head gets one, and none follows
// an extra ruling that was a DIRECT (quorumReady). The ruling is given back in
// b.Decisions, so what uses a ruling, and what does not (RUN, WAIT_UNTIL),
// stays as for any other.
func (g *Governor) extraRuling(b *Bead, pr *PRState, gs gateState) {
	b.ExtraRuling, b.Decisions = pr.Head.SHA, g.cfg.Governor.MaxDecisions-1
	why := quorumWhy(pr, gs, g.cfg.quorumN()) + ". The item's rulings were used up; this is one more, for this approved head only"
	b.Stage, b.LastError, b.DecideWhy = StNeedsHuman, why, why
	log.Printf("%s: rulings used up, but the quorum approved %s and CI is green: one more ruling", b.ID, short(pr.Head.SHA))
}

// errGuarded: a MERGE ruling on a PR that only the owner may merge.
var errGuarded = errors.New("guarded path")

// assigned: the login is among the issue's assignees.
func assigned(is *Issue, login string) bool {
	for _, u := range is.Assignees {
		if login != "" && strings.EqualFold(u.Login, login) {
			return true
		}
	}
	return false
}

// stallAfter: how long an item may sit in a PR stage before the stall sweep
// takes it.
const stallAfter = 6 * time.Hour

// reopenGrace: how old a close must be before a reopened issue restarts.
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

// rank orders a tick's candidates: feedback on open PRs first, since it
// unblocks work already in review; within a kind, whoever has waited
// longest in its stage, so no repo or old issue starves when slots are
// short.
func rank(cands []candidate, since map[string]int64) {
	order := map[string]int{"decider": 0, "fix": 1, "reviewer": 2, "worker": 3}
	sortStable(cands, func(a, b candidate) bool {
		if ka, kb := order[a.kind()], order[b.kind()]; ka != kb {
			return ka < kb
		}
		return since[a.bead.ID] < since[b.bead.ID]
	})
}

// A worker that made no change because the head already satisfies the task
// says so (already_done). That is a claim to verify, not a stuck worker.
const (
	alreadyDoneMark = "the agent reports the change is already present"
	alreadyDoneWhy  = "WORKER CLAIM TO VERIFY (not evidence): verify it in the code at the PR head or the default branch, then CLOSE_ISSUE (no PR), MERGE (green CI and review at the head) or RUN (only a red check the diff cannot cause is left: re-run it), or DIRECT if the claim is wrong. "
)

func alreadyDone(b *Bead) bool { return strings.Contains(b.LastError, alreadyDoneMark) }

// directedNoChangeWhy starts the decider's reason when the worker made no
// change under the decider's own DIRECT ruling, at this head. Another DIRECT
// there only buys another round like it (hive-lite#249: 10 such rounds on 5
// PRs whose one red check needed a re-run).
func directedNoChangeWhy(sha string) string {
	return "the worker made no change under the decider's DIRECT ruling (head " + sha + "): "
}

// directRefused is the error of such a DIRECT. It uses no ruling: the decider
// is asked again, as after evidence that does not check out.
const directRefused = "DIRECT refused: the worker already made no change under your last DIRECT ruling at this head"

// refuseDirect: the worker made no change under a DIRECT ruling, and the head
// is still the one that round ran on, whatever was ruled since (hive-lite#301:
// a RUN between them let the next DIRECT through). When GitHub has refused the
// re-run, a new commit is the way left to start CI: then DIRECT stays open.
func refuseDirect(b *Bead, pr *PRState) bool {
	rerunRefused := evidenceRejections(b.LastError) > 0 && strings.Contains(b.LastError, errRerunRefused.Error())
	return pr != nil && !rerunRefused && b.DirectedNoChangeSHA != "" && b.DirectedNoChangeSHA == pr.Head.SHA
}
