package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"time"
)

// The second tuner ([tune].open_prs) keeps the queue for GitHub's hosted
// runners short. Those runners are one pool for the whole organization. Once
// it is full, another open PR adds waiting time and conflicts, not merges. So
// while jobs wait too long, the repo that puts the most jobs on the pool gets
// fewer PR slots; they come back, a fifth of the cap at a time, when the wait
// is under half the limit. A cap
// never goes above what max_open_prs and max_open_prs_repo say, and open PRs
// go on as before: only new ones wait.

const (
	ciSampleEvery = 10 * time.Minute
	ciChangeEvery = 30 * time.Minute // a new cap needs time to show in the queue
	ciRunsPerRepo = 6                // runs per repo whose jobs are read
	ciRunsCounted = 50               // runs per repo read to count its jobs, when a cut is due
	ciRunsListed  = 60               // they are spread over this many: GitHub lists the newest first
	ciMinJobs     = 8                // fewer jobs than this say nothing about the pool
	ciMinShare    = 0.1              // a repo with less of the jobs than this is not the cause: never cut it
	ciFloor       = 2                // PR slots a repo always keeps (or its cap, if lower)
)

// ciLeast is the number of PR slots a repo keeps however long the queue is: a
// third of its configured cap, at least ciFloor. On 2026-12-22 tuna-desktop
// went from 25 to 2 while 52 items waited, and the queue stayed as long: most
// of its jobs came from PRs that hive-lite had not opened.
func ciLeast(most int) int { return min(most, max(ciFloor, most/3)) }

// ciLoad is what one repo asks of the hosted pool now.
type ciLoad struct {
	Repo  string
	Jobs  int // hosted jobs queued or running; filled in only when a cut is due
	Waits []ciWait
}

// ciWait is one job's wait for a runner. Still: it is waiting yet, so the wait
// is at least this long.
type ciWait struct {
	Min   float64
	Still bool
}

// medianWait is the median wait, counting jobs that still wait as "at least so
// long" (the Kaplan-Meier estimate). Taking their wait so far as final would
// call a long queue short whenever many jobs have just joined it. When over
// half outlast every wait seen, the longest wait seen is the answer.
func medianWait(waits []ciWait) float64 {
	w := slices.Clone(waits)
	slices.SortFunc(w, func(a, b ciWait) int {
		if c := cmp.Compare(a.Min, b.Min); c != 0 {
			return c
		}
		if a.Still == b.Still {
			return 0
		} else if b.Still {
			return -1
		}
		return 1
	})
	left := 1.0
	for i, x := range w {
		if x.Still {
			continue
		}
		left *= 1 - 1/float64(len(w)-i)
		if left <= 0.5 {
			return x.Min
		}
	}
	if len(w) == 0 {
		return 0
	}
	return w[len(w)-1].Min
}

type ciTuner struct {
	high  float64 // minutes
	cfg   *Config
	store *Store

	mu         sync.Mutex
	caps       map[string]int // only repos below their configured cap
	inUse      map[string]int // PR slots taken, from the last reconcile
	busy       bool
	lastSample time.Time
	lastChange time.Time
}

func newCITuner(cfg *Config, store *Store) *ciTuner {
	if !cfg.Tune.OpenPRs {
		return nil
	}
	return &ciTuner{high: cfg.Tune.CIWaitHigh, cfg: cfg, store: store, caps: store.tuneCaps(), inUse: map[string]int{}}
}

// openPRCap is repo's PR cap now: the configured one, or less while CI is full.
func (g *Governor) openPRCap(repo string) int {
	n := g.cfg.openPRCap(repo)
	if g.tuneCI == nil {
		return n
	}
	g.tuneCI.mu.Lock()
	defer g.tuneCI.mu.Unlock()
	if c, ok := g.tuneCI.caps[strings.ToLower(repo)]; ok {
		return min(n, max(c, ciLeast(n)))
	}
	return n
}

func (t *ciTuner) used(repo string, n int) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.inUse[strings.ToLower(repo)] = n
	t.mu.Unlock()
}

// run samples in the background when a sample is due, so a tick never waits.
func (t *ciTuner) run(ctx context.Context, f *Forge, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.busy || now.Sub(t.lastSample) < ciSampleEvery {
		return
	}
	t.busy, t.lastSample = true, now
	var repos []string
	for _, r := range t.cfg.Forge.Repos {
		if _, cut := t.caps[strings.ToLower(r)]; cut || t.inUse[strings.ToLower(r)] > 0 {
			repos = append(repos, r)
		}
	}
	go func() {
		loads, err := f.hostedLoad(ctx, repos, now)
		if err != nil {
			log.Printf("tune: reading the CI queue: %v", err)
		} else if t.cutDue(now, loads) {
			// Which repo loads the pool most decides who is cut. A few runs
			// are too rough for that (they differ tenfold), so count.
			for i := range loads {
				if loads[i].Jobs, err = f.hostedJobs(ctx, loads[i].Repo); err != nil {
					log.Printf("tune: counting CI jobs, no cut: %v", err)
					break
				}
			}
			if err == nil {
				t.apply(now, loads)
			}
		} else {
			t.apply(now, loads)
		}
		t.mu.Lock()
		t.busy = false
		t.mu.Unlock()
	}()
}

// poolWait is the median wait over all the jobs read.
func poolWait(loads []ciLoad) float64 {
	var waits []ciWait
	for _, l := range loads {
		waits = append(waits, l.Waits...)
	}
	if len(waits) < ciMinJobs {
		return 0 // next to nothing runs: the pool cannot be full of our jobs
	}
	return medianWait(waits)
}

func (t *ciTuner) cutDue(now time.Time, loads []ciLoad) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return now.Sub(t.lastChange) >= ciChangeEvery && poolWait(loads) > t.high
}

// apply moves the caps by one sample.
func (t *ciTuner) apply(now time.Time, loads []ciLoad) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if now.Sub(t.lastChange) < ciChangeEvery {
		return
	}
	wait := poolWait(loads)
	switch {
	case wait > t.high:
		slices.SortStableFunc(loads, func(a, b ciLoad) int { return cmp.Compare(b.Jobs, a.Jobs) })
		all := 0
		for _, l := range loads {
			all += l.Jobs
		}
		for _, l := range loads {
			if float64(l.Jobs) < ciMinShare*float64(all) {
				break // sorted: the rest have even less
			}
			k := strings.ToLower(l.Repo)
			most := t.cfg.openPRCap(l.Repo)
			cur := most
			if c, ok := t.caps[k]; ok {
				cur = min(cur, max(c, ciLeast(most)))
			}
			// Slots nobody uses are no load: cut from what is in use.
			next := max(ciLeast(most), min(cur, t.inUse[k])*4/5)
			if l.Jobs == 0 || next >= cur {
				continue
			}
			t.move(now, l.Repo, cur, next, fmt.Sprintf("CI jobs wait %.0f min, and this repo has the most (%d)", wait, l.Jobs))
			break
		}
	case wait < t.high/2:
		for _, r := range t.cfg.Forge.Repos {
			if c, ok := t.caps[strings.ToLower(r)]; ok {
				most := t.cfg.openPRCap(r)
				c = max(c, ciLeast(most))
				t.move(now, r, c, min(most, c+max(1, most/5)), fmt.Sprintf("CI jobs wait %.0f min", wait))
			}
		}
	}
}

// move sets repo's cap; at the configured one it is dropped. The caller holds mu.
func (t *ciTuner) move(now time.Time, repo string, from, to int, why string) {
	log.Printf("tune: %s: %d open PRs at most (was %d): %s", repo, to, from, why)
	t.lastChange = now
	k := strings.ToLower(repo)
	if to >= t.cfg.openPRCap(repo) {
		delete(t.caps, k)
		to = 0
	} else {
		t.caps[k] = to
	}
	t.store.setTuneCap(k, to)
}

// hostedLoad reads the load of each repo. One that cannot be read is left out;
// with the quota gone, or none readable, there is no sample.
func (f *Forge) hostedLoad(ctx context.Context, repos []string, now time.Time) (out []ciLoad, err error) {
	var last error
	for _, repo := range repos {
		l, err := f.repoLoad(ctx, repo, now)
		if errors.Is(err, errQuota) || ctx.Err() != nil {
			return nil, err
		}
		if err != nil {
			last = err
			log.Printf("tune: %v", err)
			continue
		}
		out = append(out, l)
	}
	if len(out) == 0 {
		return nil, last
	}
	return out, nil
}

// repoLoad reads the waits in a few of repo's unfinished runs.
func (f *Forge) repoLoad(ctx context.Context, repo string, now time.Time) (ciLoad, error) {
	l := ciLoad{Repo: repo}
	for _, status := range []string{"in_progress", "queued"} {
		runs, err := f.unfinishedRuns(ctx, repo, status)
		if err != nil {
			return ciLoad{}, err
		}
		n := min(len(runs), ciRunsPerRepo/2)
		for i := range n {
			jobs, err := f.ciJobs(ctx, repo, runs[i*(len(runs)-1)/max(1, n-1)])
			if err != nil {
				return ciLoad{}, err
			}
			for _, j := range jobs {
				if w, ok := j.waited(now); ok && j.hosted() {
					l.Waits = append(l.Waits, w)
				}
			}
		}
	}
	return l, nil
}

// hostedJobs counts repo's hosted jobs that are queued or running.
func (f *Forge) hostedJobs(ctx context.Context, repo string) (int, error) {
	count, read := 0, 0
	for _, status := range []string{"in_progress", "queued"} {
		runs, err := f.unfinishedRuns(ctx, repo, status)
		if err != nil {
			return 0, err
		}
		for _, id := range runs {
			if read++; read > ciRunsCounted {
				return count, nil
			}
			jobs, err := f.ciJobs(ctx, repo, id)
			if err != nil {
				return 0, err
			}
			for _, j := range jobs {
				if j.hosted() && (j.Status == "queued" || j.Status == "in_progress") {
					count++
				}
			}
		}
	}
	return count, nil
}

func (f *Forge) unfinishedRuns(ctx context.Context, repo, status string) ([]int64, error) {
	var pg struct {
		Runs []struct {
			ID int64 `json:"id"`
		} `json:"workflow_runs"`
	}
	if err := f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/actions/runs?status=%s&per_page=%d", repo, status, ciRunsListed), nil, &pg); err != nil {
		return nil, fmt.Errorf("%s: %w", repo, err)
	}
	var ids []int64
	for _, r := range pg.Runs {
		ids = append(ids, r.ID)
	}
	return ids, nil
}

func (f *Forge) ciJobs(ctx context.Context, repo string, run int64) ([]hostedJob, error) {
	var pg struct {
		Jobs []hostedJob `json:"jobs"`
	}
	if err := f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/actions/runs/%d/jobs?per_page=100", repo, run), nil, &pg); err != nil {
		return nil, fmt.Errorf("%s: %w", repo, err)
	}
	return pg.Jobs, nil
}

type hostedJob struct {
	Status  string    `json:"status"`
	Created time.Time `json:"created_at"`
	Started time.Time `json:"started_at"`
	Runner  int64     `json:"runner_id"`
	Labels  []string  `json:"labels"`
}

// hosted: the job asks for one of GitHub's own runners.
func (j hostedJob) hosted() bool {
	return slices.ContainsFunc(j.Labels, func(l string) bool {
		l = strings.ToLower(l)
		return strings.HasPrefix(l, "ubuntu-") || strings.HasPrefix(l, "windows-") || strings.HasPrefix(l, "macos-")
	}) && !slices.Contains(j.Labels, "self-hosted")
}

// waited is how many minutes the job waited for a runner. A job that got its
// runner long ago says nothing about the queue now, and a re-run job can
// carry a start from before it was created.
func (j hostedJob) waited(now time.Time) (ciWait, bool) {
	if j.Created.IsZero() {
		return ciWait{}, false
	}
	if j.Status == "queued" {
		return ciWait{max(0, now.Sub(j.Created).Minutes()), true}, true
	}
	if j.Runner == 0 || j.Started.Before(j.Created) || now.Sub(j.Started) > time.Hour {
		return ciWait{}, false
	}
	return ciWait{j.Started.Sub(j.Created).Minutes(), false}, true
}

// ---- store ----

func (s *Store) tuneCaps() map[string]int {
	out := map[string]int{}
	rows, err := s.db.Query(`SELECT repo, cap FROM tune_caps`)
	if err != nil {
		log.Printf("tune: %v", err)
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var r string
		var n int
		if rows.Scan(&r, &n) == nil {
			out[r] = n
		}
	}
	return out
}

// setTuneCap keeps repo's cap over a restart; 0 forgets it.
func (s *Store) setTuneCap(repo string, n int) {
	q, args := `INSERT OR REPLACE INTO tune_caps (repo, cap) VALUES (?, ?)`, []any{repo, n}
	if n == 0 {
		q, args = `DELETE FROM tune_caps WHERE repo = ?`, args[:1]
	}
	if _, err := s.db.Exec(q, args...); err != nil {
		log.Printf("tune: %v", err)
	}
}
