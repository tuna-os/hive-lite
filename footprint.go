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

const (
	footprintFile     = ".hive-lite-footprint"
	footprintMaxBytes = 256 << 10
	footprintMaxKB    = 1 << 34
	footprintMaxCores = 1024
	footprintDays     = 21
)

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

func footprintCommand(file string, command []string) []string {
	return append([]string{"/bin/sh", "-c", footprintScript, file}, command...)
}

func (l *watchLauncher) sampled(command []string) bool {
	return l.home != "" && len(command) > 0 && l.s.cfg.containerized() && !l.s.cfg.Sandbox.NoFootprint
}

func (l *watchLauncher) sample(command []string) ([]string, func()) {
	file, start := filepath.Join(l.home, footprintFile), time.Now()
	_ = os.RemoveAll(file)
	return footprintCommand(path.Join(sandboxHome, footprintFile), command), func() {
		l.foot.add(readFootprint(file, int64(time.Since(start).Seconds())+60))
	}
}

type footSample struct {
	at    int64
	rssKB int64
	cpuUS int64
}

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

func parseFootprint(b []byte, maxWall int64) []footSample {
	var out []footSample
	var cpu footSample
	lines := strings.Split(string(b), "\n")
	for _, ln := range lines[:len(lines)-1] {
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

type Footprint struct {
	PeakRSSMiB, MedianRSSMiB float64
	CPUSec                   float64
	PeakCPUPct               float64
	WallSec                  float64
	Samples                  int

	rssKB []int64
}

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

func median(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	slices.Sort(v)
	return (v[(len(v)-1)/2] + v[len(v)/2]) / 2
}

func p90(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	slices.Sort(v)
	return v[(9*len(v)+9)/10-1]
}

func (s *Store) SaveFootprint(runID string, f Footprint) error {
	if f.Samples == 0 {
		return nil
	}
	_, err := s.db.Exec(`INSERT OR REPLACE INTO run_footprints (run_id, peak_rss_mib, median_rss_mib, cpu_sec, peak_cpu_pct, samples, wall_sec) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		runID, f.PeakRSSMiB, f.MedianRSSMiB, f.CPUSec, f.PeakCPUPct, f.Samples, f.WallSec)
	return err
}

type FootprintDay struct {
	Day           string  `json:"day"`
	Agent         string  `json:"agent"`
	Runs          int     `json:"runs"`
	PeakRSSMedian float64 `json:"peak_rss_mib_median"`
	PeakRSSP90    float64 `json:"peak_rss_mib_p90"`
	MedianRSS     float64 `json:"median_rss_mib_median"`
	CPUSecMedian  float64 `json:"cpu_sec_median"`
	MeanCores     float64 `json:"mean_cores"`
}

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
	flush := func() {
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
