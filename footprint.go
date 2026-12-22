package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
)

// The memory and CPU footprint of hive-lite's own agent runs
// (tuna-os/hive-lite#137), so agent CLIs can be compared on real work. A
// small shell loop inside the sandbox samples /proc and the sandbox's cgroup
// into a file in the run's HOME; the daemon reads it when the launch ends.

const (
	footprintFile     = ".hive-lite-footprint" // in the run's HOME
	footprintMaxBytes = 256 << 10              // about 10 hours of samples
	footprintMaxKB    = 1 << 34                // 16 TiB: more memory than any sandbox has
	footprintMaxCores = 1024
	footprintDays     = 21 // how far back the report goes
)

// footprintScript starts the sampler, then becomes the agent ("$@"). $0 is
// the sample file: a variable of the script could shadow one the agent gets.
// Only the sampler's own subshell has its output closed, and it is detached,
// so the agent has no child it did not start (unless the agent is PID 1). It
// uses shell builtins and sleep only: the time is /proc's boot time plus
// uptime. It ends by itself once the agent ($$) is gone.
const footprintScript = `( (
bt=0
while read -r k v _; do case $k in btime) bt=$v; break;; esac; done </proc/stat
while :; do
  rss=0 cpu=0 up=0
  for p in /proc/[0-9]*/status; do
    while read -r k v _; do case $k in VmRSS:) rss=$((rss + v)); break;; esac; done <"$p"
  done
  while read -r k v _; do case $k in usage_usec) cpu=$v; break;; esac; done </sys/fs/cgroup/cpu.stat
  read -r up _ </proc/uptime
  echo "$((bt + ${up%.*})) $rss $cpu" >>"$0"
  sleep 5
  kill -0 $$ || exit
done
) &) </dev/null >/dev/null 2>&1
exec "$@"`

// footprintCommand wraps an agent's command in the sampler; file is the
// sample file as the sandbox sees it.
func footprintCommand(file string, command []string) []string {
	return append([]string{"/bin/sh", "-c", footprintScript, file}, command...)
}

// sampled says whether this launch records its footprint. Engine local does
// not: its /proc shows the whole host.
func (l *watchLauncher) sampled(command []string) bool {
	return l.home != "" && len(command) > 0 && l.s.cfg.containerized() && !l.s.cfg.Sandbox.NoFootprint
}

// sample wraps one launch's command, and returns the new command and what to
// call when the launch is over.
func (l *watchLauncher) sample(command []string) ([]string, func()) {
	file, start := filepath.Join(l.home, footprintFile), time.Now()
	_ = os.RemoveAll(file) // a corrective retry runs in the same HOME
	return footprintCommand(path.Join(sandboxHome, footprintFile), command), func() {
		l.foot.add(readFootprint(file, int64(time.Since(start).Seconds())+60))
	}
}

// footSample is one line of the sample file.
type footSample struct {
	at    int64 // unix time
	rssKB int64 // sum over the sandbox's processes
	cpuUS int64 // CPU time the sandbox has used; 0: not readable
}

// readFootprint reads a launch's samples. The agent can write the file, or
// put something else in its place, so nothing about it is trusted.
func readFootprint(file string, maxWall int64) []footSample {
	f, err := os.OpenFile(file, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return nil
	}
	b, err := io.ReadAll(io.LimitReader(f, footprintMaxBytes))
	if err != nil {
		return nil
	}
	return parseFootprint(b, maxWall)
}

// parseFootprint keeps the lines that can be true: three whole numbers, time
// and CPU that never go back, a span of at most maxWall seconds.
func parseFootprint(b []byte, maxWall int64) []footSample {
	var out []footSample
	var cpu footSample // the last sample with a CPU figure
	lines := strings.Split(string(b), "\n")
	for _, ln := range lines[:len(lines)-1] { // what follows the last newline is cut off or empty
		var n [3]int64
		fs := strings.Fields(ln)
		ok := len(fs) == len(n)
		for i := 0; ok && i < len(n); i++ {
			u, err := strconv.ParseUint(fs[i], 10, 63)
			n[i], ok = int64(u), err == nil
		}
		s := footSample{n[0], n[1], n[2]}
		if !ok || s.at == 0 || s.rssKB == 0 || s.rssKB > footprintMaxKB {
			continue
		}
		if len(out) > 0 && (s.at < out[len(out)-1].at || s.at-out[0].at > maxWall) {
			continue
		}
		if s.cpuUS > 0 {
			if cpu.cpuUS > 0 && (s.cpuUS < cpu.cpuUS || (s.cpuUS-cpu.cpuUS)/1e6/footprintMaxCores > s.at-cpu.at) {
				continue
			}
			cpu = s
		}
		out = append(out, s)
	}
	return out
}

// Footprint is what a run's launches used, taken together.
type Footprint struct {
	PeakRSSMiB, MedianRSSMiB float64
	CPUSec                   float64 // 0: not measured
	PeakCPUPct               float64 // of one core, between two samples
	WallSec                  float64 // between the first and the last sample
	Samples                  int

	rssKB []int64 // every sample, for the median
}

// add takes in one launch's samples.
func (f *Footprint) add(ss []footSample) {
	if len(ss) == 0 {
		return
	}
	var prev footSample
	for _, s := range ss {
		f.rssKB = append(f.rssKB, s.rssKB)
		if s.cpuUS == 0 {
			continue
		}
		if prev.cpuUS > 0 {
			used := float64(s.cpuUS-prev.cpuUS) / 1e6
			f.CPUSec += used
			if dt := s.at - prev.at; dt > 0 {
				f.PeakCPUPct = max(f.PeakCPUPct, 100*used/float64(dt))
			}
		}
		prev = s
	}
	f.WallSec += float64(ss[len(ss)-1].at - ss[0].at)
	f.Samples = len(f.rssKB)
	mib := make([]float64, len(f.rssKB))
	for i, kb := range f.rssKB {
		mib[i] = float64(kb) / 1024
	}
	f.PeakRSSMiB, f.MedianRSSMiB = slices.Max(mib), median(mib)
}

// median sorts v; 0 for none.
func median(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	slices.Sort(v)
	return (v[(len(v)-1)/2] + v[len(v)/2]) / 2
}

// p90 sorts v and takes the nearest rank; 0 for none.
func p90(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	slices.Sort(v)
	return v[(9*len(v)+9)/10-1]
}

// SaveFootprint records a run's footprint, if it has one.
func (s *Store) SaveFootprint(runID string, f Footprint) error {
	if f.Samples == 0 {
		return nil
	}
	_, err := s.db.Exec(`INSERT OR REPLACE INTO run_footprints (run_id, peak_rss_mib, median_rss_mib, cpu_sec, peak_cpu_pct, samples, wall_sec) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		runID, f.PeakRSSMiB, f.MedianRSSMiB, f.CPUSec, f.PeakCPUPct, f.Samples, f.WallSec)
	return err
}

// FootprintDay is one agent's runs on one UTC day. It is served in public:
// aggregates and agent names only.
type FootprintDay struct {
	Day           string  `json:"day"`
	Agent         string  `json:"agent"`
	Runs          int     `json:"runs"`
	PeakRSSMedian float64 `json:"peak_rss_mib_median"`
	PeakRSSP90    float64 `json:"peak_rss_mib_p90"`
	MedianRSS     float64 `json:"median_rss_mib_median"`
	CPUSecMedian  float64 `json:"cpu_sec_median"` // over the runs with a CPU figure; 0: none
	MeanCores     float64 `json:"mean_cores"`     // likewise
}

// FootprintDays aggregates the last footprintDays UTC days, today included,
// by day and agent.
func (s *Store) FootprintDays(now time.Time) ([]FootprintDay, error) {
	rows, err := s.db.Query(`SELECT date(r.started_at, 'unixepoch') AS day, r.agent_cli, f.peak_rss_mib, f.median_rss_mib, f.cpu_sec, f.wall_sec
		FROM run_footprints f JOIN runs r ON r.id = f.run_id WHERE r.started_at >= ? ORDER BY day, r.agent_cli`,
		startOfDayUTC(now).AddDate(0, 0, 1-footprintDays).Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []FootprintDay{}
	var peak, med, cpu []float64
	var cpuSum, wallSum float64
	flush := func() { // completes the last row of out
		if len(out) == 0 {
			return
		}
		d := &out[len(out)-1]
		d.Runs = len(peak)
		d.PeakRSSMedian, d.PeakRSSP90, d.MedianRSS, d.CPUSecMedian = round2(median(peak)), round2(p90(peak)), round2(median(med)), round2(median(cpu))
		if wallSum > 0 {
			d.MeanCores = round2(cpuSum / wallSum)
		}
		peak, med, cpu, cpuSum, wallSum = nil, nil, nil, 0, 0
	}
	for rows.Next() {
		var day, agent string
		var p, m, c, w float64
		if err := rows.Scan(&day, &agent, &p, &m, &c, &w); err != nil {
			return nil, err
		}
		if n := len(out); n == 0 || out[n-1].Day != day || out[n-1].Agent != agent {
			flush()
			out = append(out, FootprintDay{Day: day, Agent: agent})
		}
		peak, med = append(peak, p), append(med, m)
		if c > 0 {
			cpu, cpuSum, wallSum = append(cpu, c), cpuSum+c, wallSum+w
		}
	}
	flush()
	return out, rows.Err()
}

func round2(v float64) float64 { return math.Round(100*v) / 100 }

func (a *app) footprintJSON(w http.ResponseWriter, _ *http.Request) {
	days, err := a.store.FootprintDays(time.Now())
	if err != nil {
		log.Printf("footprint: %v", err)
		http.Error(w, "store", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(days)
}

func cmdFootprint(cfgPath string) error {
	a, err := open(cfgPath, false)
	if err != nil {
		return err
	}
	defer a.store.Close()
	days, err := a.store.FootprintDays(time.Now())
	if err != nil {
		return err
	}
	return printFootprint(os.Stdout, days)
}

func printFootprint(out io.Writer, days []FootprintDay) error {
	w := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "DAY (UTC)\tAGENT\tRUNS\tPEAK RSS MiB (median)\tPEAK RSS MiB (p90)\tMEDIAN RSS MiB\tCPU s (median)\tMEAN CORES")
	for _, d := range days {
		fmt.Fprintf(w, "%s\t%s\t%d\t%.0f\t%.0f\t%.0f\t%.1f\t%.2f\n", d.Day, d.Agent, d.Runs, d.PeakRSSMedian, d.PeakRSSP90, d.MedianRSS, d.CPUSecMedian, d.MeanCores)
	}
	return w.Flush()
}
