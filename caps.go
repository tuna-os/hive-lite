package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

// How long each limit held work back, per repo: what a cap is changed on.
const capSchema = `
CREATE TABLE IF NOT EXISTS cap_time (
    hour INTEGER NOT NULL,
    repo TEXT NOT NULL,
    observed REAL NOT NULL,   -- seconds the repo was watched
    open_prs REAL NOT NULL,   -- seconds the open-PR cap held new work back
    queue REAL NOT NULL,      -- seconds the queue cap kept issues out
    slots REAL NOT NULL,      -- seconds max_parallel refused a run
    waiting REAL NOT NULL,    -- items held by any of the three, times seconds
    PRIMARY KEY (hour, repo)
);
-- When an issue without a PR entered the queue.
CREATE TABLE IF NOT EXISTS queued (
    bead_id TEXT PRIMARY KEY,
    at INTEGER NOT NULL
);
-- Each merge seen. An item's stage does not keep it: the item may go on to a next part.
CREATE TABLE IF NOT EXISTS merges (
    bead_id TEXT NOT NULL,
    repo TEXT NOT NULL,
    pr INTEGER NOT NULL,
    at INTEGER NOT NULL,
    PRIMARY KEY (bead_id, pr)
);
CREATE TABLE IF NOT EXISTS caps_since (id INTEGER PRIMARY KEY CHECK(id = 1), at INTEGER NOT NULL);
INSERT OR IGNORE INTO caps_since (id, at) VALUES (1, CAST(strftime('%s', 'now') AS INTEGER));
`

// A trigger sees every path that marks an item merged. It is made after migrate,
// which rebuilds beads and drops its triggers.
const mergeSeenSchema = `
CREATE TRIGGER IF NOT EXISTS merge_seen AFTER UPDATE OF stage ON beads
WHEN NEW.stage = '` + StMerged + `' AND OLD.stage != '` + StMerged + `' AND NEW.issue != 0
BEGIN
    INSERT OR IGNORE INTO merges (bead_id, repo, pr, at) VALUES (NEW.id, NEW.repo, COALESCE(NEW.pr_number, 0), NEW.stage_since);
END;
`

const (
	capKeep   = 30 * 24 * time.Hour
	capWindow = 7 * 24 * time.Hour

	// The queue cap can keep hundreds of issues out, so whether an open PR
	// covers one is asked rarely, and for a few of them in one tick.
	coverEvery = time.Hour
	coverAsks  = 10
)

type roomCover struct {
	at      time.Time
	covered bool
}

// waitsForRoom says whether only the queue cap keeps the issue out: no open PR
// covers it. An issue not asked about yet, or whose check fails, is not counted.
func (g *Governor) waitsForRoom(ctx context.Context, repo string, issue int, asks *int) bool {
	id := beadID(repo, issue)
	g.mu.Lock()
	a, known := g.roomCovers[id]
	g.mu.Unlock()
	if (!known || time.Since(a.at) >= coverEvery) && *asks < coverAsks {
		*asks++
		covered, err := g.forge.OpenPRCovers(ctx, repo, issue)
		if err != nil {
			log.Printf("%s: caps: does an open PR cover it: %v", id, err)
			return false
		}
		a, known = roomCover{time.Now(), covered}, true
		g.mu.Lock()
		g.roomCovers[id] = a
		g.mu.Unlock()
	}
	return known && !a.covered
}

// capSeen is what one tick saw of a repo: the items each limit held back.
type capSeen struct{ openPRs, queue, slots int }

// recordCaps credits what the last tick saw with the time until this one.
// A gap longer than a few ticks means the daemon stalled, and counts for nothing.
func (g *Governor) recordCaps(now time.Time, seen map[string]*capSeen) {
	dt := now.Sub(g.capAt)
	most := max(tuneMaxGap, 3*time.Duration(g.cfg.Forge.PollIntervalSec)*time.Second)
	if !g.capAt.IsZero() && dt > 0 && dt <= most {
		if err := g.store.addCapTime(now, dt, g.capSeen); err != nil {
			log.Printf("caps: %v", err)
		}
	}
	g.capAt, g.capSeen = now, seen
}

func (s *Store) addCapTime(now time.Time, dt time.Duration, seen map[string]*capSeen) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	sec := dt.Seconds()
	held := func(n int) float64 {
		if n > 0 {
			return sec
		}
		return 0
	}
	for repo, c := range seen {
		if _, err := tx.Exec(`INSERT INTO cap_time (hour, repo, observed, open_prs, queue, slots, waiting) VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(hour, repo) DO UPDATE SET observed = observed + excluded.observed, open_prs = open_prs + excluded.open_prs,
			queue = queue + excluded.queue, slots = slots + excluded.slots, waiting = waiting + excluded.waiting`,
			now.Truncate(time.Hour).Unix(), repo, sec, held(c.openPRs), held(c.queue), held(c.slots),
			float64(c.openPRs+c.queue+c.slots)*sec); err != nil {
			return err
		}
	}
	for _, q := range []string{`DELETE FROM cap_time WHERE hour < ?`, `DELETE FROM merges WHERE at < ?`} {
		if _, err := tx.Exec(q, now.Add(-capKeep).Unix()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) addQueued(bead string) {
	if _, err := s.db.Exec(`INSERT INTO queued (bead_id, at) VALUES (?, ?) ON CONFLICT(bead_id) DO NOTHING`, bead, time.Now().Unix()); err != nil {
		log.Printf("%s: caps: %v", bead, err)
	}
}

// restartQueued starts the queue wait again: an item that an open PR covers is
// not waiting for a worker. An item that has had one keeps its time.
func (s *Store) restartQueued(bead string) {
	if _, err := s.db.Exec(`UPDATE queued SET at = ? WHERE bead_id = ?
		AND NOT EXISTS (SELECT 1 FROM runs WHERE runs.bead_id = queued.bead_id AND role = 'worker')`, time.Now().Unix(), bead); err != nil {
		log.Printf("%s: caps: %v", bead, err)
	}
}

type capRow struct {
	Repo                            string
	Observed, OpenPRs, Queue, Slots time.Duration
	Waiting                         float64 // mean items held back
	Merged                          float64 // items per day
	Wait                            time.Duration
	Started                         int // items Wait is the median of
	PRCap, QueueCap                 int
	PRNow                           int // the open-PR cap [tune] open_prs holds, if lower
}

func (r capRow) boundBy() string {
	by, most := "-", time.Duration(0)
	for _, l := range []struct {
		name string
		d    time.Duration
	}{{"open-prs", r.OpenPRs}, {"queue", r.Queue}, {"slots", r.Slots}} {
		if l.d > most {
			by, most = l.name, l.d
		}
	}
	return by
}

// capReport reads the window [from, to) for every repo the config lists. The
// times are kept by the hour, so from rounds down to one.
func (s *Store) capReport(cfg *Config, from, to time.Time) ([]capRow, error) {
	var recorded int64
	if err := s.db.QueryRow(`SELECT at FROM caps_since`).Scan(&recorded); err != nil {
		return nil, err
	}
	// Merges are rated over the part of the window they were recorded in.
	since := max(from.Unix(), recorded, to.Add(-capKeep).Unix())
	days := max(to.Sub(time.Unix(since, 0)), time.Hour).Hours() / 24
	var tuned map[string]int
	if cfg.Tune.OpenPRs {
		tuned = s.tuneCaps()
	}
	var out []capRow
	for _, repo := range cfg.Forge.Repos {
		r := capRow{Repo: repo, PRCap: cfg.openPRCap(repo), QueueCap: cfg.queueCap(repo)}
		if c, ok := tuned[strings.ToLower(repo)]; ok {
			if n := min(r.PRCap, max(c, ciLeast(r.PRCap))); n < r.PRCap {
				r.PRNow = n
			}
		}
		var observed, open, queue, slots, waiting float64
		if err := s.db.QueryRow(`SELECT COALESCE(SUM(observed),0), COALESCE(SUM(open_prs),0), COALESCE(SUM(queue),0),
			COALESCE(SUM(slots),0), COALESCE(SUM(waiting),0) FROM cap_time WHERE repo = ? AND hour >= ? AND hour < ?`,
			repo, from.Truncate(time.Hour).Unix(), to.Unix()).Scan(&observed, &open, &queue, &slots, &waiting); err != nil {
			return nil, err
		}
		secs := func(v float64) time.Duration { return time.Duration(v * float64(time.Second)) }
		r.Observed, r.OpenPRs, r.Queue, r.Slots = secs(observed), secs(open), secs(queue), secs(slots)
		if observed > 0 {
			r.Waiting = waiting / observed
		}
		var merged int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM merges WHERE repo = ? AND at >= ? AND at <= ?`,
			repo, since, to.Unix()).Scan(&merged); err != nil {
			return nil, err
		}
		r.Merged = float64(merged) / days
		waits, err := s.queueWaits(repo, from, to)
		if err != nil {
			return nil, err
		}
		if n := len(waits); n > 0 {
			r.Started, r.Wait = n, (waits[(n-1)/2]+waits[n/2])/2
		}
		out = append(out, r)
	}
	return out, nil
}

// queueWaits is, sorted, how long each item whose first worker run started in
// the window had been queued.
func (s *Store) queueWaits(repo string, from, to time.Time) ([]time.Duration, error) {
	rows, err := s.db.Query(`SELECT MIN(r.started_at) - q.at FROM queued q
		JOIN beads b ON b.id = q.bead_id JOIN runs r ON r.bead_id = q.bead_id AND r.role = 'worker'
		WHERE b.repo = ? GROUP BY q.bead_id HAVING MIN(r.started_at) >= ? AND MIN(r.started_at) < ?`, repo, from.Unix(), to.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []time.Duration
	for rows.Next() {
		var sec sql.NullInt64
		if err := rows.Scan(&sec); err != nil {
			return nil, err
		}
		out = append(out, time.Duration(max(0, sec.Int64))*time.Second)
	}
	slices.Sort(out)
	return out, rows.Err()
}

// slotsLimit names what SLOTS H is measured against.
func (s *Store) slotsLimit(cfg *Config) string {
	if !cfg.Tune.Enabled {
		return fmt.Sprintf("max_parallel = %d", cfg.Governor.MaxParallel)
	}
	n, ok := s.tuneTarget()
	if !ok {
		n = cfg.Governor.MaxParallel
	}
	return fmt.Sprintf("[tune] sets the limit on agents at once (%d to %d), aiming for %d",
		cfg.Tune.Min, cfg.Tune.Max, min(max(n, cfg.Tune.Min), cfg.Tune.Max))
}

func cmdCaps(cfgPath string, window time.Duration) error {
	if window <= 0 {
		return fmt.Errorf("-window %s: must be above 0", window)
	}
	cfg, err := loadConfig(cfgPath)
	if err != nil {
		return err
	}
	db := filepath.Join(cfg.DataDir, "hive.db")
	if _, err := os.Stat(db); errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s: no database yet", db)
	}
	st, err := openStore(db)
	if err != nil {
		return err
	}
	defer st.Close()
	now := time.Now()
	rows, err := st.capReport(cfg, now.Add(-window), now)
	if err != nil {
		return err
	}
	fmt.Printf("last %s · %s\n", window, st.slotsLimit(cfg))
	return printCaps(os.Stdout, rows)
}

func printCaps(out io.Writer, rows []capRow) error {
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "REPO\tPR CAP\tQUEUE CAP\tWATCHED H\tOPEN-PR CAP H\tQUEUE CAP H\tSLOTS H\tWAITING\tMERGED/DAY\tQUEUE WAIT\tITEMS\tBOUND BY")
	for _, r := range rows {
		wait := "-"
		if r.Started > 0 {
			wait = r.Wait.Round(time.Minute).String()
		}
		prCap := strconv.Itoa(r.PRCap)
		if r.PRNow > 0 {
			prCap += fmt.Sprintf(" (now %d)", r.PRNow)
		}
		fmt.Fprintf(w, "%s\t%s\t%d\t%.1f\t%.1f\t%.1f\t%.1f\t%.1f\t%.1f\t%s\t%d\t%s\n", r.Repo, prCap, r.QueueCap,
			r.Observed.Hours(), r.OpenPRs.Hours(), r.Queue.Hours(), r.Slots.Hours(), r.Waiting, r.Merged, wait, r.Started, r.boundBy())
	}
	return w.Flush()
}
