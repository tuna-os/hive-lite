package main

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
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
`

const (
	capKeep   = 30 * 24 * time.Hour
	capWindow = 7 * 24 * time.Hour
)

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
	if _, err := tx.Exec(`DELETE FROM cap_time WHERE hour < ?`, now.Add(-capKeep).Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) addQueued(bead string) {
	if _, err := s.db.Exec(`INSERT INTO queued (bead_id, at) VALUES (?, ?) ON CONFLICT(bead_id) DO NOTHING`, bead, time.Now().Unix()); err != nil {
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
	var out []capRow
	for _, repo := range cfg.Forge.Repos {
		r := capRow{Repo: repo, PRCap: cfg.openPRCap(repo), QueueCap: cfg.queueCap(repo)}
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
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM beads WHERE repo = ? AND issue != 0 AND stage = ? AND stage_since >= ? AND stage_since < ?`,
			repo, StMerged, from.Unix(), to.Unix()).Scan(&merged); err != nil {
			return nil, err
		}
		r.Merged = float64(merged) / (to.Sub(from).Hours() / 24)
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
	fmt.Printf("last %s · max_parallel = %d\n", window, cfg.Governor.MaxParallel)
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
		fmt.Fprintf(w, "%s\t%d\t%d\t%.1f\t%.1f\t%.1f\t%.1f\t%.1f\t%.1f\t%s\t%d\t%s\n", r.Repo, r.PRCap, r.QueueCap,
			r.Observed.Hours(), r.OpenPRs.Hours(), r.Queue.Hours(), r.Slots.Hours(), r.Waiting, r.Merged, wait, r.Started, r.boundBy())
	}
	return w.Flush()
}
