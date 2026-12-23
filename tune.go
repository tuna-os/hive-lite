package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

const (
	tuneSettle   = 15 * time.Minute
	tuneWindow   = time.Hour
	tuneKeep     = 7 * 24 * time.Hour
	tuneSamples  = 6
	tuneBusy     = 0.5
	tuneGain     = 1.05
	tuneSure     = 1.5
	tuneCutEvery = 10 * time.Minute
	tuneCalm     = 5 * time.Minute
	tuneMaxGap   = 10 * time.Minute
)

type TuneConfig struct {
	Enabled    bool    `toml:"enabled"`
	Min        int     `toml:"min_parallel"`
	Max        int     `toml:"max_parallel"`
	Step       int     `toml:"step"`
	IOHigh     float64 `toml:"io_pressure_high"`
	MemHigh    float64 `toml:"memory_pressure_high"`
	OpenPRs    bool    `toml:"open_prs"`
	CIWaitHigh float64 `toml:"ci_wait_high_min"`
}

func (c *Config) tuneDefaults() {
	t := &c.Tune
	if t.Max == 0 {
		t.Max = c.Governor.MaxParallel
	}
	if t.Min == 0 {
		t.Min = max(1, min(t.Max, c.Governor.MaxParallel)/2)
	}
	if t.Step == 0 {
		t.Step = 2
	}
	if t.IOHigh == 0 {
		t.IOHigh = 60
	}
	if t.MemHigh == 0 {
		t.MemHigh = 10
	}
	if t.CIWaitHigh == 0 {
		t.CIWaitHigh = 15
	}
}

func (t *TuneConfig) validate() error {
	if t.OpenPRs && !(t.CIWaitHigh > 0) {
		return fmt.Errorf("[tune].ci_wait_high_min %v: must be above 0", t.CIWaitHigh)
	}
	if !t.Enabled {
		return nil
	}
	if t.Min < 1 || t.Max < t.Min {
		return fmt.Errorf("[tune]: need 1 <= min_parallel (%d) <= max_parallel (%d)", t.Min, t.Max)
	}
	if t.Step < 1 {
		return fmt.Errorf("[tune].step %d: must be >= 1", t.Step)
	}
	for n, v := range map[string]float64{"io_pressure_high": t.IOHigh, "memory_pressure_high": t.MemHigh} {
		if !(v > 0 && v <= 100) {
			return fmt.Errorf("[tune].%s %v: must be above 0 and at most 100", n, v)
		}
	}
	return nil
}

type tuneSample struct {
	At      time.Time
	Limit   int
	Busy    float64
	Running float64
	Done    float64
	Merged  float64
	IO      float64
}

type tuner struct {
	cfg      TuneConfig
	store    *Store
	pressure func() (io, mem float64, err error)
	output   func(from, to time.Time) (done, merged float64, err error)

	target int
	limit  int

	from               time.Time
	last               time.Time
	ticks, busy        int
	running, io        float64
	lastCut, calmSince time.Time
	blind              bool
}

func newTuner(cfg *Config, store *Store) *tuner {
	if !cfg.Tune.Enabled {
		return nil
	}
	t := &tuner{cfg: cfg.Tune, store: store, pressure: hostPressure, output: store.tuneOutput}
	start := cfg.Governor.MaxParallel
	if n, ok := store.tuneTarget(); ok {
		start = n
	}
	t.target = min(max(start, t.cfg.Min), t.cfg.Max)
	t.limit = t.target
	return t
}

func (t *tuner) set(now time.Time, target, limit int, why string) {
	if target == t.target && limit == t.limit {
		return
	}
	log.Printf("tune: %d agents at once (was %d, aiming for %d): %s", limit, t.limit, target, why)
	t.target, t.limit = target, limit
	t.store.addTuneEvent(now, target, limit, why)
	t.restart(now)
}

func (t *tuner) restart(now time.Time) {
	t.from = now.Add(tuneSettle)
	t.ticks, t.busy, t.running, t.io = 0, 0, 0, 0
}

func (t *tuner) tick(now time.Time, running, waiting int) {
	if t.last.IsZero() || now.Sub(t.last) > tuneMaxGap {
		t.restart(now)
		t.calmSince = time.Time{}
	}
	t.last = now

	disk, mem, err := t.pressure()
	if err != nil {
		if !t.blind {
			log.Printf("tune: cannot read host pressure, holding at %d: %v", t.limit, err)
		}
		t.blind = true
		t.restart(now)
		t.calmSince = time.Time{}
		return
	}
	t.blind = false

	if disk >= t.cfg.IOHigh || mem >= t.cfg.MemHigh {
		t.calmSince = time.Time{}
		if cut := max(t.cfg.Min, t.limit*3/4); cut < t.limit && now.Sub(t.lastCut) >= tuneCutEvery {
			t.lastCut = now
			t.set(now, t.target, cut, fmt.Sprintf("host under pressure (disk %.0f%%, memory %.0f%%)", disk, mem))
		}
	} else if t.limit < t.target {
		if disk > t.cfg.IOHigh*0.6 || mem > t.cfg.MemHigh*0.6 {
			t.calmSince = time.Time{}
		} else if t.calmSince.IsZero() {
			t.calmSince = now
		} else if now.Sub(t.calmSince) >= tuneCalm {
			t.calmSince = now
			t.set(now, t.target, min(t.target, t.limit+t.cfg.Step), "host calm again")
		}
	}

	if t.limit < t.target || now.Before(t.from) {
		return
	}
	t.ticks++
	t.running += float64(running)
	t.io += disk
	if waiting > 0 {
		t.busy++
	}
	if now.Sub(t.from) < tuneWindow {
		return
	}
	n := float64(t.ticks)
	s := tuneSample{At: now, Limit: t.limit, Busy: float64(t.busy) / n, Running: t.running / n, IO: t.io / n}
	if s.Done, s.Merged, err = t.output(t.from, now); err == nil {
		err = t.store.addTuneSample(s)
	}
	if err != nil {
		log.Printf("tune: sample lost: %v", err)
		t.restart(now)
		return
	}
	samples, err := t.store.tuneSamples(now.Add(-tuneKeep))
	if err != nil {
		log.Printf("tune: %v", err)
		t.restart(now)
		return
	}
	if next, why := t.cfg.next(t.target, s.Busy >= tuneBusy, samples); next != t.target {
		t.set(now, next, next, why)
		return
	}
	t.restart(now)
	t.from = now
}

func (c TuneConfig) next(cur int, busy bool, samples []tuneSample) (int, string) {
	sum, sq, n := map[int]float64{}, map[int]float64{}, map[int]int{}
	for _, s := range samples {
		if s.Busy >= tuneBusy {
			sum[s.Limit] += s.Done
			sq[s.Limit] += s.Done * s.Done
			n[s.Limit]++
		}
	}
	mean := func(l int) float64 { return sum[l] / float64(max(1, n[l])) }
	known := func(l int) bool { return n[l] >= tuneSamples }
	if !busy || !known(cur) {
		return cur, ""
	}
	up, down := min(c.Max, cur+c.Step), max(c.Min, cur-c.Step)
	errSq := func(l int) float64 {
		k := float64(n[l])
		return max(0, sq[l]/k-mean(l)*mean(l)) / max(1, k-1)
	}
	earns := func(hi, lo int) bool {
		gain := mean(hi) - mean(lo)
		return gain > mean(lo)*(tuneGain-1) && gain > tuneSure*math.Sqrt(errSq(hi)+errSq(lo))
	}
	if down < cur && known(down) && !earns(cur, down) {
		return down, fmt.Sprintf("%d finished %.1f runs/h, %d finished %.1f: the extra agents add too little", cur, mean(cur), down, mean(down))
	}
	if up > cur && !known(up) {
		return up, fmt.Sprintf("work is waiting; trying %d", up)
	}
	if up > cur && earns(up, cur) {
		return up, fmt.Sprintf("%d finished %.1f runs/h, %d finished %.1f", up, mean(up), cur, mean(cur))
	}
	if down < cur && !known(down) {
		return down, fmt.Sprintf("checking whether %d finishes as much", down)
	}
	return cur, ""
}

func hostPressure() (disk, mem float64, err error) {
	var v [2]float64
	for i, n := range []string{"io", "memory"} {
		b, err := os.ReadFile(filepath.Join("/proc/pressure", n))
		if err != nil {
			return 0, 0, err
		}
		if v[i], err = parsePressure(string(b)); err != nil {
			return 0, 0, fmt.Errorf("/proc/pressure/%s: %w", n, err)
		}
	}
	return v[0], v[1], nil
}

func parsePressure(s string) (float64, error) {
	for _, line := range strings.Split(s, "\n") {
		if !strings.HasPrefix(line, "some ") {
			continue
		}
		for _, f := range strings.Fields(line) {
			if v, ok := strings.CutPrefix(f, "avg60="); ok {
				p, err := strconv.ParseFloat(v, 64)
				if err == nil && (math.IsNaN(p) || p < 0) {
					err = fmt.Errorf("avg60=%s", v)
				}
				return p, err
			}
		}
	}
	return 0, errors.New("no avg60")
}

func (s *Store) addTuneEvent(at time.Time, target, limit int, why string) {
	if _, err := s.db.Exec(`INSERT INTO tune_events (at, target, slots, why) VALUES (?, ?, ?, ?)`, at.Unix(), target, limit, why); err != nil {
		log.Printf("tune: %v", err)
	}
}

func (s *Store) tuneTarget() (int, bool) {
	var n int
	err := s.db.QueryRow(`SELECT target FROM tune_events ORDER BY id DESC LIMIT 1`).Scan(&n)
	return n, err == nil
}

func (s *Store) addTuneSample(t tuneSample) error {
	_, err := s.db.Exec(`INSERT INTO tune_samples (at, slots, busy, running, done, merged, io) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		t.At.Unix(), t.Limit, t.Busy, t.Running, t.Done, t.Merged, t.IO)
	return err
}

func (s *Store) tuneSamples(since time.Time) ([]tuneSample, error) {
	rows, err := s.db.Query(`SELECT at, slots, busy, running, done, merged, io FROM tune_samples WHERE at >= ? ORDER BY at`, since.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []tuneSample
	for rows.Next() {
		var t tuneSample
		var at int64
		if err := rows.Scan(&at, &t.Limit, &t.Busy, &t.Running, &t.Done, &t.Merged, &t.IO); err != nil {
			return nil, err
		}
		t.At = time.Unix(at, 0)
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) tuneOutput(from, to time.Time) (done, merged float64, err error) {
	h := to.Sub(from).Hours()
	if h <= 0 {
		return 0, 0, errors.New("empty window")
	}
	if err = s.db.QueryRow(`SELECT COUNT(*) FROM runs WHERE role = 'worker' AND status = 'succeeded' AND finished_at >= ? AND finished_at < ?`,
		from.Unix(), to.Unix()).Scan(&done); err != nil {
		return
	}
	err = s.db.QueryRow(`SELECT COUNT(*) FROM beads WHERE stage = ? AND stage_since >= ? AND stage_since < ?`,
		StMerged, from.Unix(), to.Unix()).Scan(&merged)
	return done / h, merged / h, err
}

func cmdTune(cfgPath string) error {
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
	samples, err := st.tuneSamples(time.Now().Add(-tuneKeep))
	if err != nil {
		return err
	}
	if !cfg.Tune.Enabled {
		fmt.Printf("tuning is off; max_parallel = %d\n", cfg.Governor.MaxParallel)
	} else if n, ok := st.tuneTarget(); ok {
		fmt.Printf("aiming for %d agents at once (%d to %d allowed)\n", n, cfg.Tune.Min, cfg.Tune.Max)
	}
	return printTune(os.Stdout, samples)
}

func printTune(out io.Writer, samples []tuneSample) error {
	type row struct{ n, busy, running, done, merged, io float64 }
	by := map[int]*row{}
	for _, s := range samples {
		r := by[s.Limit]
		if r == nil {
			r = &row{}
			by[s.Limit] = r
		}
		r.n++
		if s.Busy < tuneBusy {
			continue
		}
		r.busy++
		r.running += s.Running
		r.done += s.Done
		r.merged += s.Merged
		r.io += s.IO
	}
	var limits []int
	for l := range by {
		limits = append(limits, l)
	}
	sort.Ints(limits)
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "LIMIT\tHOURS\tBUSY HOURS\tRUNNING\tWORKER RUNS OK/H\tMERGED/H\tDISK PRESSURE %")
	for _, l := range limits {
		r := by[l]
		if r.busy == 0 {
			fmt.Fprintf(w, "%d\t%.0f\t0\t-\t-\t-\t-\n", l, r.n)
			continue
		}
		fmt.Fprintf(w, "%d\t%.0f\t%.0f\t%.1f\t%.1f\t%.1f\t%.0f\n", l, r.n, r.busy, r.running/r.busy, r.done/r.busy, r.merged/r.busy, r.io/r.busy)
	}
	return w.Flush()
}
