package main

import (
	"context"
	"log"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

type Intake struct {
	cfg   *Config
	store *Store
	forge *Forge
	roles *Roles

	mu      sync.Mutex
	running map[string]bool
	lists   map[string]issueList
	prs     map[string]prList
	drained map[string]time.Time
	recheck map[string]time.Time // when to next ask whether a covered issue may be released
	covered map[string][]coveredIssue
	rr      int
	self    string
	kick    func()
}

type prList struct {
	at   time.Time
	nums map[int]bool
}

type coveredIssue struct {
	num  int
	held bool
}

type issueList struct {
	at     time.Time
	issues []Issue
}

const (
	listTTL      = 15 * time.Minute
	coverRecheck = 24 * time.Hour
	failedRetry  = 6 * time.Hour
	intakeIssue  = 0
)

var trackerTitleRE = regexp.MustCompile(`(?i)\[epic\]|\[owner\]|\bmeta:|\btracker\b|\btracking\b|\bumbrella\b|\broadmap\b|^dependency dashboard$`)

func newIntake(cfg *Config, store *Store, forge *Forge, roles *Roles) *Intake {
	return &Intake{cfg: cfg, store: store, forge: forge, roles: roles, running: map[string]bool{}, lists: map[string]issueList{},
		prs: map[string]prList{}, drained: map[string]time.Time{}, recheck: map[string]time.Time{}, covered: map[string][]coveredIssue{}}
}

func (in *Intake) on() bool { return in.cfg.Intake.Triage || in.cfg.Intake.ScanHours > 0 }

func (in *Intake) Loop(ctx context.Context) {
	if !in.on() {
		return
	}
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		in.Tick(ctx, false)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (in *Intake) Tick(ctx context.Context, wait bool) {
	var wg sync.WaitGroup
	for tries := 0; tries < len(in.cfg.Forge.Repos); tries++ {
		in.mu.Lock()
		busy := len(in.running)
		in.mu.Unlock()
		if busy >= in.cfg.Intake.Parallel || ctx.Err() != nil {
			break
		}
		key, job := in.next(ctx)
		if job == nil {
			continue
		}
		in.mu.Lock()
		in.running[key] = true
		in.mu.Unlock()
		wg.Add(1)
		go func() {
			defer wg.Done()
			job()
			in.mu.Lock()
			delete(in.running, key)
			in.mu.Unlock()
		}()
	}
	for n := 0; in.cfg.Intake.Triage && n < in.cfg.Intake.BacklogPerTick && ctx.Err() == nil; n++ {
		in.mu.Lock()
		busy := len(in.running)
		in.mu.Unlock()
		if busy >= in.cfg.Intake.Parallel {
			break
		}
		key, job := in.backlogNext(ctx)
		if job == nil {
			break
		}
		in.mu.Lock()
		in.running[key] = true
		in.mu.Unlock()
		wg.Add(1)
		go func() {
			defer wg.Done()
			job()
			in.mu.Lock()
			delete(in.running, key)
			in.mu.Unlock()
		}()
	}
	if wait {
		wg.Wait()
	}
}

func (in *Intake) next(ctx context.Context) (string, func()) {
	repos := in.cfg.Forge.Repos
	in.mu.Lock()
	repo := repos[in.rr%len(repos)]
	in.rr++
	in.mu.Unlock()
	if in.forge.Renamed(ctx, repo) {
		return "", nil
	}
	issues, err := in.list(ctx, repo)
	if err != nil {
		log.Printf("%s: intake: %v", repo, err)
		return "", nil
	}
	if in.cfg.Intake.Triage {
		if is := in.candidate(ctx, repo, issues); is != nil {
			key := beadID(repo, is.Number)
			return key, func() { in.triage(ctx, repo, is, issues, false) }
		}
	}
	if in.scanDue(repo, issues) {
		key := repo + "#scan"
		in.mu.Lock()
		busy := in.running[key]
		in.mu.Unlock()
		if !busy {
			return key, func() { in.scan(ctx, repo, issues) }
		}
	}
	return "", nil
}

func (in *Intake) list(ctx context.Context, repo string) ([]Issue, error) {
	in.mu.Lock()
	l, ok := in.lists[repo]
	in.mu.Unlock()
	if ok && time.Since(l.at) < listTTL {
		return l.issues, nil
	}
	is, err := in.forge.OpenIssues(ctx, repo, 5)
	if err != nil {
		return nil, err
	}
	var covered []coveredIssue
	for i := range is {
		if hasLabel(is[i].Labels, in.cfg.Intake.Covered) {
			covered = append(covered, coveredIssue{is[i].Number, !in.untriaged(&is[i]) && !in.backlogOK(&is[i])})
		}
	}
	in.mu.Lock()
	in.lists[repo] = issueList{time.Now(), is}
	in.covered[repo] = covered
	in.mu.Unlock()
	return is, nil
}

type coveredCounts struct {
	Total       int `json:"total"`
	Live        int `json:"live"`
	Held        int `json:"held"`
	Unconfirmed int `json:"unconfirmed"`
}

func (in *Intake) coveredCounts() *coveredCounts {
	var c coveredCounts
	for _, repo := range in.cfg.Forge.Repos {
		in.mu.Lock()
		issues := in.covered[repo]
		in.mu.Unlock()
		for _, is := range issues {
			c.Total++
			verdict, _, at := in.store.Triage(beadID(repo, is.num))
			switch {
			case verdict == "COVERED" && time.Since(at) < coverRecheck:
				c.Live++
			case verdict == "SKIP" || is.held:
				c.Held++
			default:
				c.Unconfirmed++
			}
		}
	}
	if c.Total == 0 {
		return nil
	}
	return &c
}

func (in *Intake) forget(repo string) {
	in.mu.Lock()
	delete(in.lists, repo)
	in.mu.Unlock()
}

func (in *Intake) candidate(ctx context.Context, repo string, issues []Issue) *Issue {
	timelines := 0
	for i := range issues {
		is := &issues[i]
		id := beadID(repo, is.Number)
		in.mu.Lock()
		busy := in.running[id]
		in.mu.Unlock()
		if busy || !in.untriaged(is) {
			continue
		}
		covered := hasLabel(is.Labels, in.cfg.Intake.Covered)
		// What keeps the covered label on a SKIP verdict keeps it here too.
		releasable := covered && in.cfg.mayUncover(is.Labels)
		if !in.triageAuthor(is) {
			if releasable {
				in.release(ctx, repo, is, &timelines)
			}
			continue
		}
		if in.securityFinding(ctx, repo, is) {
			continue
		}
		verdict, updated, at := in.store.Triage(id)
		switch {
		case verdict == "":
		case verdict == "FAILED":
			if time.Since(at) < failedRetry {
				continue
			}
		case verdict == "COVERED":
			if time.Since(at) < coverRecheck {
				continue
			}
		case updated == is.UpdatedAt:
			if releasable && verdict == "SKIP" {
				in.release(ctx, repo, is, &timelines)
			}
			continue
		}
		if covered {
			if timelines >= 5 {
				continue
			}
			timelines++
			open, err := in.forge.OpenPRCovers(ctx, repo, is.Number)
			if err != nil {
				continue
			}
			if open {
				in.store.SetTriage(id, repo, is.Number, is.UpdatedAt, "COVERED", "an open PR refers to it")
				continue
			}
		}
		if trackerTitleRE.MatchString(is.Title) {
			in.store.SetTriage(id, repo, is.Number, is.UpdatedAt, "SKIP", "tracker title")
			if releasable {
				if err := in.uncover(ctx, repo, is); err != nil {
					log.Printf("%s: intake: releasing it: %v", id, err)
				}
			}
			continue
		}
		return is
	}
	return nil
}

// release takes the covered label off an issue that no triage will take it off,
// when no live PR covers it.
func (in *Intake) release(ctx context.Context, repo string, is *Issue, timelines *int) {
	id := beadID(repo, is.Number)
	in.mu.Lock()
	next := in.recheck[id]
	in.mu.Unlock()
	if *timelines >= 5 || time.Now().Before(next) {
		return
	}
	*timelines++
	live, err := in.forge.OpenPRCovers(ctx, repo, is.Number)
	wait := coverRecheck
	if err == nil && !live {
		err, wait = in.uncover(ctx, repo, is), 0
	}
	if err != nil {
		// Not at once: errors that last must not use up every lookup.
		log.Printf("%s: intake: releasing it: %v", id, err)
		wait = listTTL
	}
	in.mu.Lock()
	in.recheck[id] = time.Now().Add(wait)
	in.mu.Unlock()
}

// uncover removes the covered label and keeps a stored SKIP valid for the
// updated_at that the removal gives the issue.
func (in *Intake) uncover(ctx context.Context, repo string, is *Issue) error {
	id := beadID(repo, is.Number)
	now, err := in.forge.GetIssue(ctx, repo, is.Number)
	if err != nil {
		return err
	}
	// The list may be old: what changed since is for the next one to judge.
	if now.UpdatedAt != is.UpdatedAt {
		in.forget(repo)
		return nil
	}
	if err := in.forge.RemoveLabel(ctx, "", repo, is.Number, in.cfg.Intake.Covered); err != nil {
		return err
	}
	defer in.forget(repo)
	if verdict, updated, _ := in.store.Triage(id); verdict != "SKIP" || updated != is.UpdatedAt {
		return nil
	}
	if now, err = in.forge.GetIssue(ctx, repo, is.Number); err != nil {
		return err
	}
	return in.store.touchTriage(id, now.UpdatedAt)
}

// triageAuthor reports whether intake may triage the issue on its own. With
// triage_maintainer_only, only the governor's maintainer counts, and never a bot.
func (in *Intake) triageAuthor(is *Issue) bool {
	if !in.cfg.Intake.TriageMaintainer {
		return true
	}
	m, u := in.cfg.Governor.Maintainer, is.User.Login
	return m != "" && strings.EqualFold(m, u) && !strings.HasSuffix(strings.ToLower(u), "[bot]")
}

func (in *Intake) untriaged(is *Issue) bool {
	c := in.cfg
	for _, l := range is.Labels {
		n := strings.ToLower(l.Name)
		if strings.HasPrefix(n, "stage/") && l.Name != c.Intake.Covered && l.Name != c.Intake.Decision {
			return false
		}
		if l.Name == c.Labels.Actionable || l.Name == c.Labels.Hold || l.Name == c.Labels.NeedsHuman || l.Name == c.Labels.Operator ||
			slices.Contains(c.Intake.SkipLabels, n) {
			return false
		}
	}
	return true
}

func (in *Intake) securityFinding(ctx context.Context, repo string, is *Issue) bool {
	if slices.ContainsFunc(in.cfg.admissionLabels(), func(l string) bool { return hasLabel(is.Labels, l) }) {
		return false
	}
	filed, err := in.store.SecurityIssue(repo, is.Number)
	if err != nil {
		log.Printf("%s: intake: is it a security finding? It waits: %v", beadID(repo, is.Number), err)
		return true
	}
	if filed || !filedMarkerRE.MatchString(is.Body) {
		return filed
	}
	self, err := in.login(ctx)
	if err != nil {
		log.Printf("%s: intake: it has a security finding's marker, and waits until hive-lite can tell its own login: %v", beadID(repo, is.Number), bare(err))
		return true
	}
	return strings.EqualFold(is.User.Login, self)
}

func (in *Intake) login(ctx context.Context) (string, error) {
	in.mu.Lock()
	self := in.self
	in.mu.Unlock()
	if self != "" {
		return self, nil
	}
	self, err := in.forge.gh.self(ctx)
	if err != nil {
		return "", err
	}
	in.mu.Lock()
	in.self = self
	in.mu.Unlock()
	return self, nil
}

// mayUncover reports whether an issue with these labels may lose the covered
// label without a verdict that admits or closes it. Advisory mode removes none.
func (c *Config) mayUncover(ls []Label) bool {
	return c.mode() != "advisory" && c.mayAdmit(ls)
}

func (c *Config) mayAdmit(ls []Label) bool {
	for _, l := range ls {
		n := strings.ToLower(l.Name)
		if l.Name == c.Labels.Hold || l.Name == c.Labels.NeedsHuman || l.Name == c.Labels.Operator ||
			strings.Contains(n, "needs-human") || strings.Contains(n, "needs-operator") ||
			slices.Contains(c.Intake.SkipLabels, n) || slices.Contains(neverClose, n) {
			return false
		}
	}
	return true
}

func beadBusy(b *Bead) bool {
	if b.Escalated {
		return true
	}
	switch b.Stage {
	case StClaimed, StFixing, StPROpen, StMergeReady, StNeedsHuman, StWaiting:
		return true
	}
	return false
}

func (in *Intake) openPRs(ctx context.Context, repo string) (map[int]bool, error) {
	in.mu.Lock()
	l, ok := in.prs[repo]
	in.mu.Unlock()
	if ok && time.Since(l.at) < 5*time.Minute {
		return l.nums, nil
	}
	mine, _, err := in.forge.OpenPRs(ctx, repo)
	if err != nil {
		return nil, err
	}
	nums := map[int]bool{}
	for n := range mine {
		nums[n] = true
	}
	in.mu.Lock()
	in.prs[repo] = prList{time.Now(), nums}
	in.mu.Unlock()
	return nums, nil
}

func (in *Intake) insider(is *Issue) bool {
	login := is.User.Login
	if strings.HasSuffix(login, "[bot]") {
		return true
	}
	m := in.cfg.Governor.Maintainer
	return m != "" && strings.EqualFold(login, m)
}

func (in *Intake) intakeBead(repo string) (*Bead, error) {
	id := beadID(repo, intakeIssue)
	if b, err := in.store.Bead(id); err != nil || b != nil {
		return b, err
	}
	b, err := in.store.Ensure(repo, intakeIssue, "intake (triage and scans)", id)
	if err != nil {
		return nil, err
	}
	b.Stage = StClosed
	return b, in.store.Save(b)
}
