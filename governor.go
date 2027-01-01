package main

import (
	"context"
	"errors"
	"fmt"
	"log"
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

	runLocks sync.Map // a *sync.Mutex for each repo, workflow and ref (startRun)
	lastWait sync.Map // the plumbing of the last run each item got a result of, by item ID (startRun)

	tune      *tuner
	tuneCI    *ciTuner
	tuned     int
	unslotted int

	triedLeft map[string]bool
	covered   map[string]bool
	waitRead  map[string]time.Time // when waitOver last read what a wait names

	lastTick, tickTook time.Time
	tickDur            time.Duration
	load               map[string]string
	tickErr            string

	// What this tick and the last saw of each repo's limits (caps.go).
	seeing, capSeen map[string]*capSeen
	capAt           time.Time
	roomCovers      map[string]roomCover

	batch batchState // batch.go
}

const movedHeadWait = 30 * time.Second

type Job struct {
	Bead    string    `json:"bead"`
	Role    string    `json:"role"`
	Why     string    `json:"why"`
	Started time.Time `json:"started"`
}

func newGovernor(cfg *Config, store *Store, forge *Forge, roles *Roles) *Governor {
	g := &Governor{cfg: cfg, store: store, forge: forge, roles: roles, kick: make(chan struct{}, 1),
		batch: batchState{skip: map[string]bool{}, bisect: map[string]*bisect{}},
		jobs:  map[string]*Job{}, load: map[string]string{}, triedLeft: map[string]bool{}, covered: map[string]bool{}, waitRead: map[string]time.Time{},
		roomCovers: map[string]roomCover{},
		tune:       newTuner(cfg, store), tuneCI: newCITuner(cfg, store)}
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

// overBudget reports whether today's runs have used up the daily budget.
func (g *Governor) overBudget() bool {
	spent, _ := g.store.SpendSince(startOfDayUTC(time.Now()))
	return g.cfg.Governor.BudgetUSDDaily > 0 && spent >= g.cfg.Governor.BudgetUSDDaily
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
	g.mu.Lock()
	g.seeing = map[string]*capSeen{}
	g.mu.Unlock()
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
	g.roles.probes.Add(1)
	go func() {
		defer g.roles.probes.Done()
		g.roles.probeCooled(ctx)
	}()
	since, _ := g.store.StageSince()
	rank(cands, since, g.cfg.Labels.First)
	spent, _ := g.store.SpendSince(startOfDayUTC(time.Now()))
	overBudget := g.overBudget()
	g.mu.Lock()
	g.unslotted = 0
	g.mu.Unlock()
	// Before the candidates: a ruling on the answer for a merged step is not
	// ranked among them, and would find every slot taken.
	g.fileOwnerSteps(ctx)
	dispatched := 0
	for _, c := range cands {
		if overBudget {
			break
		}
		refused := g.unslotted
		if g.dispatch(ctx, c, cands...) {
			dispatched++
		}
		if g.unslotted > refused {
			g.countRefused(c)
		}
	}
	g.leaveOut(overBudget)
	g.recordCaps(start, g.seeing)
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
	g.fileMergedFindings(ctx)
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
		is, off := listed[b.Issue], ""
		if is == nil {
			if off, err = g.offList(ctx, repo, b.Issue); err != nil {
				log.Printf("%s: keeps its place in the queue: %v", b.ID, err)
			}
		}
		switch {
		case off != "":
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
		g.store.unqueue(b.ID)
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
	stepped := map[string]bool{}
	seen := &capSeen{}
	var asks [2]int
	hub := sync.OnceValue(g.contrib.canTake)
	for i := range issues {
		is := &issues[i]
		if follows[is.Number] || hasLabel(is.Labels, g.cfg.Labels.Hold) {
			g.store.unqueue(beadID(repo, is.Number))
			continue
		}
		known, err := g.store.Bead(beadID(repo, is.Number))
		if err != nil {
			return out, err
		}
		if known == nil {
			if g.cfg.parkedFor(is.Labels) {
				continue
			}
			if room <= 0 {
				waiting++
				switch {
				case mainBreakages[is.Number] != 0:
				case prs[is.Number] != nil:
					// It waits for the room to be looked after.
					seen.queue++
				case load == "drain" && !hub():
					// The open-PR cap would still hold it.
				case g.waitsForRoom(ctx, repo, is.Number, &asks):
					seen.queue++
				}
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
		pr := prs[is.Number]
		if g.running(b.ID) {
			continue
		}
		if issue, ok := mainBreakages[is.Number]; ok {
			g.parkForMainBreakage(ctx, b, is, issue)
			g.store.unqueue(b.ID)
			if err := g.store.Save(b); err != nil {
				return out, err
			}
			continue
		}
		stepped[b.ID] = true
		otherRole := false
		if c, ok := g.step(ctx, b, is, pr, load); ok && !g.guardedBundle(ctx, c) {
			c.covered = named[is.Number]
			otherRole = c.role != "worker"
			wait := false
			if c.role == "worker" && c.pr == nil {
				byPR, err := cover.ask(ctx, is.Number)
				wait = byPR || err != nil
			}
			if !wait {
				out = append(out, c)
			}
		}
		if b.heldByPRCap {
			// Only what the cover check would let run waits for the cap.
			if byPR, err := cover.ask(ctx, is.Number); !byPR && err == nil {
				seen.openPRs++
			}
		}
		if !otherRole && !cover.asked[is.Number].covered && g.awaitsWorker(b, pr) {
			g.store.addQueued(b.ID)
		} else {
			g.store.unqueue(b.ID)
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
	if g.seeing != nil {
		g.seeing[repo] = seen
	}
	g.mu.Unlock()

	open, err := g.store.Beads("repo = ? AND stage IN (?, ?, ?, ?, ?)", repo, StPROpen, StFixing, StMergeReady, StNeedsHuman, StWaiting)
	if err != nil {
		return out, err
	}
	for _, b := range open {
		// GitHub's queue does not wait for a run, a hold or a lost label. A run may own b, so only the mark is saved.
		if pr := prs[b.Issue]; pr != nil && !stepped[b.ID] && !follows[b.Issue] {
			if mark := b.LastError; g.keepUnprovenOut(ctx, b, pr) && b.LastError != mark {
				if err := g.store.clearLastError(b.ID, mark); err != nil {
					log.Printf("%s: %v", b.ID, err)
				}
			}
		}
		if g.running(b.ID) || follows[b.Issue] {
			continue
		}
		if b.PR == 0 && (b.Stage == StNeedsHuman || b.Stage == StWaiting) && listed[b.Issue] == nil && prs[b.Issue] == nil {
			// A parked item without a PR has no other way out once its issue is closed by hand.
			if is, err := g.forge.GetIssue(ctx, repo, b.Issue); err == nil && is.State == "closed" {
				waited := b.Stage == StWaiting
				b.Stage, b.Escalated, b.DecideWhy, b.LastError = StClosed, false, "", "the issue is closed"
				b.WaitUntil, b.WaitThen = 0, ""
				log.Printf("%s: parked or waiting, but its issue is closed: %s", b.ID, b.Stage)
				if waited {
					g.status(ctx, "", b, "The issue is closed, so the wait is over.", "")
				}
				_ = g.store.Save(b)
			}
			continue
		}
		if b.PR != 0 && prs[b.Issue] != nil && listed[b.Issue] == nil {
			g.parkUnlisted(ctx, b.ID)
			continue
		}
		if b.PR == 0 || prs[b.Issue] != nil {
			continue
		}
		p, err := g.forge.GetPR(ctx, repo, b.PR)
		if err != nil {
			continue
		}
		if p.Merged {
			if !g.stepsBeforeMerged(b) {
				continue
			}
			b.mergedHead(p)
			// Steps on record are filed from StMerged; step then puts the item back in the queue.
			if b.OwnerSteps == "" && b.Stage == StNeedsHuman && b.Escalated && listed[b.Issue] != nil && !g.waitsForMergeOnly(b) && !b.leavesFindings() {
				continue
			}
			b.Stage, b.WaitUntil, b.WaitThen = StMerged, 0, ""
			b.resetConflicts()
		} else if p.State == "closed" || p.Head.SHA == "" {
			g.dropClosedPR(ctx, b)
		}
		_ = g.store.Save(b)
	}
	return out, nil
}

// dropClosedPR takes b's PR, closed without a merge, off the item. A wait stands
// with its note, and an item that was at work goes back to a worker. Any other
// one is left for pickUpClosedPR, or for the person who has it. None of this
// depends on the issue list, which an open issue can be missing from for a tick.
func (g *Governor) dropClosedPR(ctx context.Context, b *Bead) {
	pr := b.PR
	b.PR, b.HeadSHA, b.RefusedChange, b.UnpushedFix = 0, "", "", ""
	g.endPRSteps(b)
	b.clearVerdict()
	switch b.Stage {
	case StWaiting:
		// A wait for a tracking issue is its mark alone.
		if _, ok := mainBreakageWaitIssue(b.WaitThen); !ok {
			b.WaitThen += fmt.Sprintf(closedPRNote, pr)
		}
		g.status(ctx, "", b, fmt.Sprintf("PR %d was closed without a merge. The wait stands.", pr), "")
	case StPROpen, StFixing, StMergeReady:
		// The queue closes it if its issue is no longer to be worked on.
		b.Stage = StActionable
	default:
		// A proposal keeps its reason: the decider stays away from it.
		if b.LastError != advisoryPosted {
			b.LastError = closedPRWhy
		}
		b.Stage, b.WaitUntil, b.WaitThen = StNeedsHuman, 0, ""
	}
}

// awaitsWorker says whether the item has no PR and nothing but a worker is next.
func (g *Governor) awaitsWorker(b *Bead, pr *PRState) bool {
	return pr == nil && b.PR == 0 && (b.Stage == StActionable || b.Stage == StClaimed) &&
		!b.Escalated && b.DecideWhy == "" && b.Plumb == "" && !(g.contrib != nil && g.store.Leased(b.ID))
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
	if j.Why == "conflict" {
		log.Printf("%s: PR #%d conflicts with its base at %s%s: conflict round", b.ID, c.pr.Number, short(c.pr.Head.SHA), c.fb.Cause)
	}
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
			if err = g.roles.Review(ctx, b, c.issue, c.pr); err == nil {
				g.quorumDeadlock(ctx, b, c.pr)
			}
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
		firstMove := errors.Is(err, errHeadMoved) && c.role == "worker" && c.fb != nil && b.MovedHead != c.pr.Head.SHA
		if firstMove {
			b.MovedHead = c.pr.Head.SHA
		}
		if err != nil && c.role == "worker" && c.fb != nil && c.fb.Why == "conflict" {
			b.ConflictTurn = turnMark(c.pr.Number, turnFailed, c.pr.Head.SHA)
		}
		if err != nil && ctx.Err() != nil {
			b.LastError = "interrupted by a restart: " + err.Error()
			if b.Stage == StClaimed {
				b.Stage = StActionable
			} else if c.role == "reviewer" {
				b.Stage = prevStage
			}
			log.Printf("%s: %s interrupted by shutdown", b.ID, c.kind())
		} else if err != nil && c.role == "decider" && strings.HasPrefix(b.DecideWhy, mergedStepWhy) {
			// No escalation: the steps are still on record, and are filed when this goes on failing (ruleOnAnswer).
			b.BackoffUntil = time.Now().Add(5 * time.Minute).Unix()
			if !errors.Is(err, errInfra) && !errors.Is(err, errQuota) && !errors.Is(err, errLimit) {
				b.Retries++
			}
			if errors.Is(err, errTrackerClose) {
				b.LastError = "decider: " + err.Error() // for rejectedNote
			}
			log.Printf("%s: decider failed on the answer to a merged step: %v", b.ID, err)
		} else if err != nil && c.role == "decider" && evidenceRejected(err) {
			n := deciderRejections(b.LastError) + 1
			b.LastError = fmt.Sprintf("%s%d): %s", evidenceRejectMark, n, err.Error())
			b.BackoffUntil = time.Now().Add(time.Minute).Unix()
			if n >= maxDeciderRejections {
				g.giveUpRuling(ctx, b)
			}
			log.Printf("%s: decider's evidence rejected (%d in a row): %v", b.ID, n, err)
		} else if err != nil && c.role == "decider" && waitRejected(err) {
			n := deciderRejections(b.LastError) + 1
			b.LastError = fmt.Sprintf("%s%d): %s", waitRejectMark, n, err.Error())
			b.BackoffUntil = time.Now().Add(time.Minute).Unix()
			if n >= maxDeciderRejections {
				g.giveUpRuling(ctx, b)
			}
			log.Printf("%s: decider's wait rejected (%d in a row): %v", b.ID, n, err)
		} else if err != nil && c.role == "decider" && runRefRejected(err) {
			n := deciderRejections(b.LastError) + 1
			b.LastError = fmt.Sprintf("%s%d): %s", runRefRejectMark, n, err.Error())
			b.BackoffUntil = time.Now().Add(time.Minute).Unix()
			if n >= maxDeciderRejections {
				g.giveUpRuling(ctx, b)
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
				g.escalateGuarded(ctx, b, c.issue)
			} else if b.Decisions >= g.cfg.Governor.MaxDecisions {
				g.giveUpRuling(ctx, b)
			}
			log.Printf("%s: decider failed: %v", b.ID, err)
		} else if errors.Is(err, errInputs) && c.role == "worker" {
			b.DirectionPending = false
			g.park(ctx, b, c.issue, c.pr, "the worker did not start, because the files the ruling named are not usable: "+err.Error())
			log.Printf("%s: back to the ruling step: %v", b.ID, err)
		} else if errors.Is(err, errBase) && c.role == "worker" {
			g.park(ctx, b, c.issue, c.pr, "the item has no base branch to work on: "+baseRefusal(err))
			log.Printf("%s: back to the ruling step: %v", b.ID, err)
		} else if errors.Is(err, errBaseChanged) {
			b.Stage, b.LastError, b.BackoffUntil = StActionable, err.Error(), 0
			log.Printf("%s: starts again from its new base: %v", b.ID, err)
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
			where := "is in the merge queue"
			if errors.Is(err, errMergedPR) {
				where = "has merged"
			}
			log.Printf("%s: PR #%d %s: the %s round was not pushed", b.ID, c.pr.Number, where, c.kind())
		} else if firstMove {
			b.LastError, b.BackoffUntil = err.Error(), time.Now().Add(movedHeadWait).Unix()
			log.Printf("%s: PR #%d moved past %s during the %s round: it runs again on the new head", b.ID, c.pr.Number, short(c.pr.Head.SHA), c.kind())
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
				if c.role == "worker" && c.fb != nil && len(c.fb.Conflicts) > 0 && !errors.Is(err, errInfra) && !errors.Is(err, errQuota) {
					b.countConflict(false)
				}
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

// escalateGuarded asks the owner to merge what the decider may not. A park that
// was being ruled on again moves to them, with the old request's probe dropped.
func (g *Governor) escalateGuarded(ctx context.Context, b *Bead, is *Issue) {
	again := ruledAgain(b.DecideWhy)
	b.DecideWhy = ""
	if again {
		b.DoneProbe = ""
		if b.Escalated && hasLabel(is.Labels, g.cfg.Labels.Operator) {
			if err := g.handToOwner(ctx, b); err != nil {
				log.Printf("%s: hand the item to the owner: %v", b.ID, err)
			}
		}
	}
	g.escalateWith(ctx, b, whoOwner, b.LastError, nil, again)
}

// giveUpRuling parks b when the decider has failed to rule too often.
func (g *Governor) giveUpRuling(ctx context.Context, b *Bead) {
	why := b.LastError
	if b.StepHeld && b.rulingSteps() != "" {
		why = "no valid ruling: " + why
	}
	b.DecideWhy = ""
	g.escalate(ctx, b, why)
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

// rank orders the work by kind, then items labelled first (an issue that
// unblocks others), then the longest waiting.
func rank(cands []candidate, since map[string]int64, first string) {
	order := map[string]int{"decider": 0, "fix": 1, "reviewer": 2, "worker": 3}
	sortStable(cands, func(a, b candidate) bool {
		if ka, kb := order[a.kind()], order[b.kind()]; ka != kb {
			return ka < kb
		}
		fa, fb := a.issue != nil && hasLabel(a.issue.Labels, first), b.issue != nil && hasLabel(b.issue.Labels, first)
		if fa != fb {
			return fa
		}
		return since[a.bead.ID] < since[b.bead.ID]
	})
}
