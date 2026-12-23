// hive-lite: a small, deterministic AI software factory ("code decides,
// agents work"). One binary: forge adapter, governor loop, merge gate,
// SQLite ledger, sandbox launcher (crux agentstep + podman) and a local
// policy proxy for model credentials.
package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html/template"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
)

const usage = `hive-lite — deterministic AI software factory

  hive-lite init   [-dir .]          write hive.toml and .hive/facts.md templates
  hive-lite run    [-config hive.toml]  run the control loop, proxy and status server
  hive-lite status [-config hive.toml]  mode, load, leases, beads, spend
  hive-lite hold    <owner/repo#N>   add the hold label to an issue or PR
  hive-lite release <owner/repo#N>   remove it
  hive-lite audit  [-tail 50]        proxy and forge-write audit log
  hive-lite tune   [-config hive.toml]  what each limit on agents at once got done
  hive-lite footprint [-config hive.toml]  memory and CPU of agent runs, by day and agent
  hive-lite review -repo o/r -sha <commit> -checklist <path> -exclude claude,gemini
                                     independent security review of a commit; JSON on stdout
  hive-lite review-file -report <review.json> -gate <issue> -private-from low|medium|high|critical
                                     file a saved review's findings; blocking ones go to draft advisories
  hive-lite pause  merge|close|all [why]  stop that class of write until resume
  hive-lite resume merge|close|all
`

func main() {
	log.SetFlags(log.LstdFlags | log.LUTC)
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	if cmd == netnsListenCmd && len(args) == 1 { // hive-lite's own helper (private_run.go)
		if err := netnsListen(args[0]); err != nil {
			log.Fatal(err)
		}
		return
	}
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	cfgPath := fs.String("config", envDefault("HIVE_LITE_CONFIG", "hive.toml"), "config file")
	dir := fs.String("dir", ".", "init: target directory")
	n := fs.Int("tail", 50, "audit: rows")
	var rq CommitReviewRequest
	fs.StringVar(&rq.Repo, "repo", "", "review: owner/name")
	fs.StringVar(&rq.SHA, "sha", "", "review: the full commit SHA")
	fs.StringVar(&rq.Checklist, "checklist", "", "review: the checklist's path in the repository")
	exclude := fs.String("exclude", "", "review: model families that wrote the code, comma-separated")
	report := fs.String("report", "", "review-file: the saved report of a review")
	gate := fs.Int("gate", 0, "review-file: the gate issue's number")
	bar := fs.String("private-from", "", "review-file: the repository's blocking bar; findings of this severity or more are filed privately")
	_ = fs.Parse(args)
	var err error
	switch cmd {
	case "init":
		err = cmdInit(*dir)
	case "run":
		err = cmdRun(*cfgPath)
	case "status":
		err = cmdStatus(*cfgPath)
	case "hold", "release":
		err = cmdHold(*cfgPath, cmd == "hold", fs.Args())
	case "audit":
		err = cmdAudit(*cfgPath, *n)
	case "tune":
		err = cmdTune(*cfgPath)
	case "footprint":
		err = cmdFootprint(*cfgPath)
	case "review":
		rq.Exclude = strings.Split(*exclude, ",")
		err = cmdReview(*cfgPath, rq, os.Stdout)
	case "review-file":
		err = cmdReviewFile(*cfgPath, *report, *gate, *bar, os.Stdout)
	case "pause", "resume":
		err = cmdPause(*cfgPath, cmd == "pause", fs.Args())
	case "contributors":
		err = cmdContributors(*cfgPath, fs.Args())
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		log.Fatal(err)
	}
}

func envDefault(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

type app struct {
	cfg     *Config
	store   *Store
	gh      *GH
	forge   *Forge
	proxy   *Proxy
	roles   *Roles
	gov     *Governor
	intake  *Intake
	secscan *SecurityScan
	contrib *ContributeHub
	start   time.Time
}

func open(cfgPath string, withForge bool) (*app, error) {
	cfg, err := loadConfig(cfgPath)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, err
	}
	st, err := openStore(filepath.Join(cfg.DataDir, "hive.db"))
	if err != nil {
		return nil, err
	}
	a := &app{cfg: cfg, store: st, start: time.Now()}
	if withForge {
		if a.gh, err = newGH(cfg); err != nil {
			return nil, err
		}
		a.forge = &Forge{gh: a.gh, cfg: cfg, store: st}
	}
	return a, nil
}

// wireRoles sets up what an agent run needs, and none of the loops.
func (a *app) wireRoles() {
	a.proxy = newProxy(a.cfg, a.store)
	sb := &Sandbox{cfg: a.cfg, proxy: a.proxy}
	a.roles = &Roles{cfg: a.cfg, store: a.store, forge: a.forge, git: &Git{cfg: a.cfg, gh: a.gh}, sb: sb, cool: a.store.Cooling()}
}

func (a *app) wire() {
	a.wireRoles()
	a.gov = newGovernor(a.cfg, a.store, a.forge, a.roles)
	a.intake = newIntake(a.cfg, a.store, a.forge, a.roles)
	a.secscan = &SecurityScan{cfg: a.cfg, store: a.store, forge: a.forge, roles: a.roles}
	if a.contrib = newContributeHub(a.cfg, a.store, a.forge, a.gh, a.roles.git); a.contrib != nil {
		a.gov.contrib = a.contrib
		a.contrib.kick = a.gov.Poke
		a.contrib.busy = a.gov.running
	}
}

func cmdRun(cfgPath string) error {
	a, err := open(cfgPath, true)
	if err != nil {
		return err
	}
	defer a.store.Close()
	a.wire()
	if err := a.store.ClearLeases(); err != nil { // nothing can be running at start
		return err
	}
	pruneRuns(a.cfg.DataDir)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	servers := []*http.Server{
		{Addr: a.cfg.Listen, Handler: a.routes(), ReadHeaderTimeout: 10 * time.Second},
		{Addr: a.cfg.Proxy.Listen, Handler: a.proxy, ReadHeaderTimeout: 10 * time.Second},
	}
	if a.contrib != nil && a.cfg.Contribute.Listen != "" {
		m := http.NewServeMux()
		a.contrib.routes(m)
		a.publicPages(m)
		servers = append(servers, &http.Server{Addr: a.cfg.Contribute.Listen, Handler: m, ReadHeaderTimeout: 10 * time.Second})
	}
	if a.contrib != nil {
		go a.contrib.Loop(ctx)
	}
	for _, s := range servers {
		go func() {
			if err := s.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
				log.Fatal(err)
			}
		}()
	}
	go a.roles.sb.Prewarm(ctx)
	go a.roles.sb.ReapLoop(ctx)
	log.Printf("hive-lite: mode=%s engine=%s repos=%d status=%s proxy=%s", a.cfg.mode(), a.cfg.Sandbox.Engine, len(a.cfg.Forge.Repos), a.cfg.Listen, a.cfg.Proxy.Listen)
	log.Printf("hive-lite: admits issues labelled %q", a.cfg.admissionLabels())
	log.Printf("hive-lite: carry-on of stale PRs: %s", a.cfg.carryOnStatus())
	go a.intake.Loop(ctx)
	go (&AdvisoryTriage{cfg: a.cfg, store: a.store, forge: a.forge, roles: a.roles}).Loop(ctx)
	go a.secscan.Loop(ctx)
	go (&Plumber{cfg: a.cfg, store: a.store, forge: a.forge, roles: a.roles}).Loop(ctx)
	a.gov.Loop(ctx)
	for _, s := range servers {
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = s.Shutdown(sctx)
		cancel()
	}
	return nil
}

// ---- status ----

type statusView struct {
	Mode       string            `json:"mode"`
	Engine     string            `json:"engine"`
	Started    time.Time         `json:"started"`
	LastTick   time.Time         `json:"last_tick"`
	TickMS     int64             `json:"tick_ms"`
	TickErr    string            `json:"tick_error,omitempty"`
	Load       map[string]string `json:"load"`
	SpendToday float64           `json:"spend_today_usd"`
	Budget     float64           `json:"budget_usd_daily"`
	Cooling    []string          `json:"cooling"`
	Pauses     []string          `json:"pauses"`
	Intake     map[string]int    `json:"intake,omitempty"`
	// IntakeRepos: every verdict kept, per repo (the backlog's progress).
	IntakeRepos map[string]map[string]int `json:"intake_repos,omitempty"`
	// Covered: the open issues parked as covered by a PR (the daemon's only).
	Covered   *coveredCounts `json:"covered,omitempty"`
	Jobs      []Job          `json:"jobs"`
	Beads     []*Bead        `json:"beads"`
	Runs      []Run          `json:"runs"`
	API       APIStats       `json:"github_api"`
	Pipeline  []StageCount   `json:"pipeline"`
	DoneToday map[string]int `json:"done_24h"` // beads that reached merged / closed in the last 24 h
	Held      map[string]int `json:"held"`     // open beads of repos not worked now (held or out of the config)
	Agents    []AgentState   `json:"agents"`
	Parallel  int            `json:"parallel"` // agents allowed at once now
}

// stageLabels name the pipeline stages for people.
var stageLabels = map[string]string{
	StActionable: "queued", StClaimed: "worker running", StPROpen: "PR open, in review",
	StFixing: "fixing", StMergeReady: "merge queue", StNeedsHuman: "needs a person",
}

// pipeRow is one row of the pipeline chart, ready to draw.
type pipeRow struct {
	Label         string
	Moving, Stuck int
	MovPct        float64 // bar width: 75% of the cell for the widest bar
	StuckPct      float64
	Oldest        string // how long the longest-waiting bead has been in the stage
	Tip           string
}

func pipeRows(p []StageCount) []pipeRow {
	most := 1
	for _, c := range p {
		most = max(most, c.Moving, c.Stuck)
	}
	rows := make([]pipeRow, 0, len(p))
	for _, c := range p {
		r := pipeRow{Label: stageLabels[c.Stage], Moving: c.Moving, Stuck: c.Stuck,
			MovPct: 75 * float64(c.Moving) / float64(most), StuckPct: 75 * float64(c.Stuck) / float64(most)} // 75: room for the count and the wait
		if c.Oldest != 0 {
			r.Oldest = waited(time.Since(time.Unix(c.Oldest, 0)))
		}
		r.Tip = fmt.Sprintf("%s: %d moving, %d stuck", r.Label, c.Moving, c.Stuck)
		if r.Oldest != "" {
			r.Tip += "; longest wait " + r.Oldest
		}
		if len(c.Beads) > 0 {
			r.Tip += "\nstuck: " + strings.Join(c.Beads, ", ")
			if c.Stuck > len(c.Beads) {
				r.Tip += fmt.Sprintf(" and %d more", c.Stuck-len(c.Beads))
			}
		}
		rows = append(rows, r)
	}
	return rows
}

// printPipeline draws the pipeline as a text pyramid: moving to the left of
// the stage name, stuck to the right, so a clog shows as a long right bar.
func printPipeline(p []StageCount, done map[string]int) {
	if len(p) == 0 {
		return
	}
	const w = 20
	bar := func(pct float64) string {
		n := int(pct*w/100 + 0.5)
		if pct > 0 && n == 0 {
			n = 1
		}
		return strings.Repeat("█", n)
	}
	fmt.Printf("\n%-10s%24s  %-18s  %s\n", "pipeline", "moving (<6h)", "stage", "stuck (≥6h)")
	for _, r := range pipeRows(p) {
		oldest := ""
		if r.Stuck > 0 {
			oldest = "  longest " + r.Oldest
		}
		fmt.Printf("          %*s %3d  %-18s  %-3d %s%s\n", w, bar(r.MovPct), r.Moving, r.Label, r.Stuck, bar(r.StuckPct), oldest)
	}
	fmt.Printf("          last 24 h: %d merged, %d closed\n", done[StMerged], done[StClosed])
}

func (a *app) status() statusView {
	v := statusView{Mode: a.cfg.mode(), Engine: a.cfg.Sandbox.Engine, Started: a.start, Budget: a.cfg.Governor.BudgetUSDDaily}
	v.SpendToday, _ = a.store.SpendSince(startOfDayUTC(time.Now()))
	v.Beads, _ = a.store.Beads("issue != 0 AND (stage != ? OR updated_at > ?)", StMerged, time.Now().Add(-48*time.Hour).Unix())
	v.Runs, _ = a.store.Runs(20)
	v.Pipeline, v.DoneToday, v.Held, _ = a.store.Pipeline(time.Now(), time.Now().Add(-24*time.Hour), a.cfg.Forge.Repos)
	if a.gov != nil {
		a.gov.mu.Lock()
		v.LastTick, v.TickMS, v.TickErr = a.gov.lastTick, a.gov.tickDur.Milliseconds(), a.gov.tickErr
		v.Load = map[string]string{}
		v.Parallel = a.gov.maxParallel()
		for k, l := range a.gov.load {
			v.Load[k] = l
		}
		a.gov.mu.Unlock()
		v.Jobs = a.gov.Jobs()
		v.API = a.gh.APIStats()
		for n := range a.roles.Cooling() {
			v.Cooling = append(v.Cooling, n)
		}
		v.Agents = a.roles.Agents()
		v.Pauses = a.store.Pauses()
	}
	v.Intake = a.store.TriageCounts(time.Now().Add(-24 * time.Hour))
	v.IntakeRepos = a.store.TriageByRepo()
	if a.intake != nil {
		v.Covered = a.intake.coveredCounts()
	}
	return v
}

func cmdStatus(cfgPath string) error {
	cfg, err := loadConfig(cfgPath)
	if err != nil {
		return err
	}
	defer printAdvisories(cfg)
	// Ask the running daemon first (it knows jobs and load); else read the DB.
	if resp, err := http.Get("http://" + strings.Replace(cfg.Listen, "0.0.0.0", "127.0.0.1", 1) + "/api/status"); err == nil {
		defer resp.Body.Close()
		var v statusView
		if json.NewDecoder(resp.Body).Decode(&v) == nil {
			printStatus(v)
			return nil
		}
	}
	a, err := open(cfgPath, false)
	if err != nil {
		return err
	}
	defer a.store.Close()
	fmt.Println("(daemon not reachable; from the database)")
	printStatus(a.status())
	return nil
}

func printStatus(v statusView) {
	budget := "no cap"
	if v.Budget > 0 {
		budget = fmt.Sprintf("$%.2f", v.Budget)
	}
	fmt.Printf("mode %s · engine %s · last tick %s (%dms) · spend today $%.2f / %s\n",
		v.Mode, v.Engine, ago(v.LastTick), v.TickMS, v.SpendToday, budget)
	for r, l := range v.Load {
		fmt.Printf("  %s: %s\n", r, l)
	}
	if v.API.Requests > 0 {
		hrs := time.Since(v.API.Since).Hours()
		fmt.Printf("github api: %d requests (%.0f/h), %d were free 304s, %d rate-limited, %d skipped; quota %d/%d\n",
			v.API.Requests, float64(v.API.Requests)/max(hrs, 1.0/60), v.API.NotModified, v.API.Limited, v.API.Skipped, v.API.Remaining, v.API.Limit)
	}
	if v.TickErr != "" {
		fmt.Println("tick error:", v.TickErr)
	}
	if len(v.Cooling) > 0 {
		fmt.Println("cooling:", strings.Join(v.Cooling, ", "))
	}
	if len(v.Agents) > 0 {
		fmt.Println("\ninference")
		for _, ag := range v.Agents {
			st := ag.State
			if !ag.Until.IsZero() {
				st += " until " + ag.Until.Local().Format("Mon 15:04")
			}
			used := "never used"
			if !ag.LastUsed.IsZero() {
				used = "last used " + ago(ag.LastUsed)
			}
			fb := ""
			if ag.Fallback {
				fb = " (fallback)"
			}
			fmt.Printf("  %-12s %-28s %s · %s%s\n", ag.Name, strings.Join(ag.Roles, ", "), st, used, fb)
		}
	}
	for _, p := range v.Pauses {
		fmt.Println("⏸ PAUSED " + p)
	}
	if len(v.Intake) > 0 {
		var parts []string
		for _, k := range []string{"ACTIONABLE", "NEEDS_DECISION", "CLOSE", "SKIP", "COVERED", "FAILED", "FILED"} {
			if v.Intake[k] > 0 {
				parts = append(parts, fmt.Sprintf("%s %d", strings.ToLower(k), v.Intake[k]))
			}
		}
		fmt.Println("\nintake, 24h: " + strings.Join(parts, " · "))
	}
	if len(v.IntakeRepos) > 0 {
		fmt.Println("intake verdicts by repo, all time (close: a done, b duplicate, c obsolete, d unactionable, e low value)")
		for _, repo := range slices.Sorted(maps.Keys(v.IntakeRepos)) {
			fmt.Printf("  %-32s %s\n", repo, verdictLine(v.IntakeRepos[repo]))
		}
	}
	if c := v.Covered; c != nil {
		fmt.Printf("covered by a PR: %d issues · %d with a live PR · %d skipped or held · %d with no live PR confirmed\n",
			c.Total, c.Live, c.Held, c.Unconfirmed)
	}
	printPipeline(v.Pipeline, v.DoneToday)
	for r, n := range v.Held {
		fmt.Printf("          not counted: %s is held or out of the config (%d open items, frozen)\n", r, n)
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "\nBEAD\tSTAGE\tPR\tRETRIES\tVERDICT\tLEASE\tLAST ERROR")
	for _, b := range v.Beads {
		lease := "-"
		if b.OwnerRole != "" {
			lease = b.OwnerRole
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\t%s\t%s\n", b.ID, b.Stage, prNum(b.PR), b.Retries, dash(b.Verdict), lease, trunc(b.LastError, 60))
	}
	w.Flush()
}

func prNum(n int) string {
	if n == 0 {
		return "-"
	}
	return "#" + strconv.Itoa(n)
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func ago(t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	return time.Since(t).Round(time.Second).String() + " ago"
}

func cmdHold(cfgPath string, hold bool, args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: hive-lite hold|release owner/repo#N")
	}
	repo, num, ok := strings.Cut(args[0], "#")
	n, err := strconv.Atoi(num)
	if !ok || err != nil {
		return fmt.Errorf("ref %q: want owner/repo#N", args[0])
	}
	a, err := open(cfgPath, true)
	if err != nil {
		return err
	}
	defer a.store.Close()
	ctx := context.Background()
	path := fmt.Sprintf("/repos/%s/issues/%d/labels", repo, n)
	if hold {
		return a.forge.write(ctx, "", "POST", path, repo, map[string]any{"labels": []string{a.cfg.Labels.Hold}}, nil)
	}
	return a.forge.write(ctx, "", "DELETE", path+"/"+urlPathEscape(a.cfg.Labels.Hold), repo, nil, nil)
}

// cmdPause writes to the store the daemon reads, so it takes effect on the
// next tick with no restart, and a restart does not lift it.
func cmdPause(cfgPath string, pause bool, args []string) error {
	if len(args) < 1 || !slices.Contains([]string{"merge", "close", "all"}, args[0]) {
		return errors.New("want merge, close or all")
	}
	a, err := open(cfgPath, false)
	if err != nil {
		return err
	}
	defer a.store.Close()
	if !pause {
		return a.store.Resume(args[0])
	}
	why := strings.Join(args[1:], " ")
	if why == "" {
		why = "paused by a person"
	}
	return a.store.Pause(args[0], why)
}

// cmdReview does one review-only run in this process (commit_review.go) and
// prints its report. It may run beside the daemon, which holds the proxy's
// port, so it serves its own run's model traffic on a free one.
func cmdReview(cfgPath string, q CommitReviewRequest, out io.Writer) error {
	a, err := open(cfgPath, true)
	if err != nil {
		return err
	}
	defer a.store.Close()
	host, _, err := net.SplitHostPort(a.cfg.Proxy.Listen)
	if err != nil {
		return fmt.Errorf("proxy.listen: %w", err)
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
	if err != nil {
		return err
	}
	a.cfg.Proxy.Listen = ln.Addr().String()
	a.wireRoles()
	srv := &http.Server{Handler: a.proxy, ReadHeaderTimeout: 10 * time.Second}
	defer srv.Close()
	go func() { _ = srv.Serve(ln) }()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	rep, err := a.roles.ReviewCommit(ctx, q)
	if rep == nil {
		return err
	}
	// a report that could not be saved is still printed: it was a whole run
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return errors.Join(err, enc.Encode(rep))
}

func cmdAudit(cfgPath string, n int) error {
	a, err := open(cfgPath, false)
	if err != nil {
		return err
	}
	defer a.store.Close()
	rows, err := a.store.AuditTail(n)
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "TIME\tDECISION\tMETHOD\tPATH\tREPO\tRUN\tREASON")
	for _, r := range rows {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", time.Unix(r.TS, 0).UTC().Format("01-02 15:04:05"), r.Decision, r.Method, trunc(r.Path, 60), r.Repo, dash(r.Run), trunc(r.Reason, 60))
	}
	return w.Flush()
}

// ---- HTTP ----

func (a *app) routes() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		a.gov.mu.Lock()
		last := a.gov.lastTick
		a.gov.mu.Unlock()
		if !last.IsZero() && time.Since(last) > 5*time.Duration(a.cfg.Forge.PollIntervalSec)*time.Second+a.cfg.runTimeout() {
			http.Error(w, "control loop stalled", http.StatusServiceUnavailable)
			return
		}
		io.WriteString(w, "ok\n")
	})
	m.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(a.status())
	})
	m.HandleFunc("POST /webhook", a.webhook)
	a.publicPages(m)
	if a.contrib != nil && a.cfg.Contribute.Listen == "" {
		a.contrib.routes(m)
	}
	m.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = page.Execute(w, a.status())
	})
	return m
}

// publicPages are the read-only pages on both the status listener and the
// public contribute listener.
func (a *app) publicPages(m *http.ServeMux) {
	m.HandleFunc("GET /items/{owner}/{repo}/{n}", a.itemPage)
	m.HandleFunc("GET /footprint", a.footprintJSON)
}

// itemPage shows one item's history from the store: every run, and the full
// text of each ruling. GitHub's status comment shows only the latest, in
// short. Read-only, and only for public repos: the page may be served on
// the public contribute listener.
func (a *app) itemPage(w http.ResponseWriter, r *http.Request) {
	n, err := strconv.Atoi(r.PathValue("n"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	repo := r.PathValue("owner") + "/" + r.PathValue("repo")
	id := beadID(repo, n)
	b, err := a.store.Bead(id)
	if err != nil || b == nil || !a.forge.Public(r.Context(), repo) {
		http.NotFound(w, r)
		return
	}
	runs, err := a.store.ItemRuns(id)
	if err != nil {
		http.Error(w, "store", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = itemTmpl.Execute(w, map[string]any{"B": b, "Runs": runs})
}

var itemTmpl = template.Must(template.New("i").Funcs(template.FuncMap{"when": func(t int64) string { return time.Unix(t, 0).UTC().Format("2006-01-02 15:04 UTC") }}).Parse(`<!doctype html><html><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1"><title>{{.B.ID}} · hive-lite</title>
<style>:root{color-scheme:light dark;font:14px/1.45 system-ui,sans-serif}body{max-width:1000px;margin:2rem auto;padding:0 1rem}pre{white-space:pre-wrap}</style></head><body>
<h1>{{.B.ID}}</h1><p>{{.B.Title}} · stage <code>{{.B.Stage}}</code>{{if .B.PR}} · PR #{{.B.PR}}{{end}}</p>
{{range .Runs}}<h3>{{when .Started}} · {{.Role}} · {{.Agent}} · {{.Status}}</h3>{{if .Posted}}<pre>{{.Posted}}</pre>{{end}}
{{else}}<p>No runs yet.</p>{{end}}</body></html>`))

// webhook only triggers a tick: the payload is not trusted or parsed.
func (a *app) webhook(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 25<<20))
	if env := a.cfg.Forge.WebhookSecret; env != "" {
		mac := hmac.New(sha256.New, []byte(os.Getenv(env)))
		mac.Write(body)
		if !hmac.Equal([]byte("sha256="+hex.EncodeToString(mac.Sum(nil))), []byte(r.Header.Get("X-Hub-Signature-256"))) {
			http.Error(w, "bad signature", http.StatusUnauthorized)
			return
		}
	}
	a.gov.Poke()
	w.WriteHeader(http.StatusAccepted)
}

var page = template.Must(template.New("p").Funcs(template.FuncMap{"ago": ago, "pr": prNum, "unix": func(t int64) string { return ago(time.Unix(t, 0)) }, "pipe": pipeRows}).Parse(`<!doctype html><html><head><meta charset="utf-8"><meta http-equiv="refresh" content="10">
<meta name="viewport" content="width=device-width,initial-scale=1"><title>hive-lite</title>
<style>:root{color-scheme:light dark;font:14px/1.45 system-ui,sans-serif}body{max-width:1000px;margin:2rem auto;padding:0 1rem}
h1{font-size:1.3rem}h2{font-size:1rem;margin-top:1.6rem}table{border-collapse:collapse;width:100%}
td,th{text-align:left;padding:.3rem .5rem;border-bottom:1px solid #8884;vertical-align:top}.m{opacity:.65}.bad{color:#cf222e}code{font-size:.92em}
.pyr{--moving:#257de0;--stuck:#f47230;table-layout:fixed}.pyr td,.pyr th{border:0;padding:3px 0;vertical-align:middle}
.pyr th{font-weight:500;font-size:.85rem}.pyr .l{text-align:right}.pyr .c{text-align:center;width:11rem;padding:3px .6rem}
.pyr .cell{display:flex;align-items:center;gap:.4rem}.pyr .l .cell{flex-direction:row-reverse}
.pyr .bar{height:14px;min-width:0}.pyr .mv{background:var(--moving);border-radius:4px 0 0 4px}.pyr .st{background:var(--stuck);border-radius:0 4px 4px 0}
.pyr .n{font-variant-numeric:tabular-nums;font-size:.85rem;min-width:1.5em}.pyr .cell span{white-space:nowrap}.pyr .key{display:inline-block;width:.8em;height:.8em;border-radius:2px;vertical-align:-1px;margin:0 .3em}
.pyr tr:hover td{background:#8881}
@media (prefers-color-scheme:dark){.pyr{--moving:#338ced;--stuck:#e76624}}</style></head><body>
<h1>🐝 hive-lite <span class="m">· {{.Mode}} · {{.Engine}}</span></h1>
<p class="m">last tick {{ago .LastTick}} ({{.TickMS}} ms) · spend today ${{printf "%.2f" .SpendToday}}{{if .Budget}} / ${{printf "%.2f" .Budget}}{{end}}
{{range $r,$l := .Load}} · <code>{{$r}}</code> {{$l}}{{end}}{{range .Cooling}} · <span class="bad">{{.}} cooling</span>{{end}}</p>
{{if .TickErr}}<p class="bad">{{.TickErr}}</p>{{end}}
<h2>Pipeline</h2>{{with pipe .Pipeline}}<table class="pyr" aria-label="Beads per stage: moving (in the stage under 6 hours) and stuck (6 hours or more)">
<tr><th class="l">moving, under 6 h<span class="key" style="background:var(--moving)"></span></th><th class="c">stage</th><th><span class="key" style="background:var(--stuck)"></span>stuck, 6 h or more</th></tr>
{{range .}}<tr title="{{.Tip}}"><td class="l"><div class="cell"><div class="bar mv" style="width:{{printf "%.1f" .MovPct}}%"></div><span class="n">{{.Moving}}</span></div></td>
<td class="c">{{.Label}}</td><td><div class="cell"><div class="bar st" style="width:{{printf "%.1f" .StuckPct}}%"></div><span class="n">{{.Stuck}}</span>{{if .Stuck}}<span class="m">longest {{.Oldest}}</span>{{end}}</div></td></tr>{{end}}
</table>{{end}}<p class="m">last 24 h: {{index .DoneToday "060-merged"}} merged · {{index .DoneToday "070-closed"}} closed · hover a row for the stuck items{{range $r,$n := .Held}}<br>not counted: <code>{{$r}}</code> is held or out of the config ({{$n}} open items, frozen){{end}}</p>
{{range .Pauses}}<p class="bad"><b>⏸ PAUSED</b> {{.}}</p>{{end}}
<h2>Inference</h2><table><tr><th>agent</th><th>roles</th><th>state</th><th>last used</th></tr>
{{range .Agents}}<tr><td>{{.Name}}{{if .Fallback}} <span class="m">fallback</span>{{end}}</td><td>{{range $i,$r := .Roles}}{{if $i}}, {{end}}{{$r}}{{end}}</td><td{{if ne .State "ready"}} class="bad"{{end}}>{{.State}}{{if not .Until.IsZero}} until {{.Until.Local.Format "Mon 15:04"}}{{end}}</td><td class="m">{{if .LastUsed.IsZero}}never{{else}}{{ago .LastUsed}}{{end}}</td></tr>{{end}}</table>
<h2>Running</h2>{{if .Jobs}}<table>{{range .Jobs}}<tr><td>{{.Bead}}</td><td>{{.Role}} {{.Why}}</td><td>{{ago .Started}}</td></tr>{{end}}</table>{{else}}<p class="m">idle</p>{{end}}
<h2>Beads</h2>{{if .Beads}}<table><tr><th>bead</th><th>stage</th><th>PR</th><th>retries</th><th>verdict</th><th>last error</th></tr>
{{range .Beads}}<tr><td>{{.ID}} <span class="m">{{.Title}}</span></td><td>{{.Stage}}</td><td>{{pr .PR}}</td><td>{{.Retries}}</td><td>{{.Verdict}}</td><td class="m">{{.LastError}}</td></tr>{{end}}</table>{{else}}<p class="m">none</p>{{end}}
<h2>Recent runs</h2>{{if .Runs}}<table><tr><th>run</th><th>bead</th><th>role</th><th>agent</th><th>status</th><th>cost</th></tr>
{{range .Runs}}<tr><td class="m">{{.ID}}</td><td>{{.Bead}}</td><td>{{.Role}}</td><td>{{.Agent}}</td><td>{{.Status}} <span class="m">{{.Detail}}</span></td><td>${{printf "%.3f" .Cost}}</td></tr>{{end}}</table>{{end}}
</body></html>`))

// ---- init ----

const tomlTemplate = `# hive-lite configuration. Internal tracking lives in data_dir/hive.db;
# the forge only sees labels people set, PRs, one review, and escalations.

data_dir = "./.hive-lite"
listen   = "127.0.0.1:3107"

[forge]
type = "github"
repos = ["org/target-repo"]
poll_interval_sec = 60
token_env = "GITHUB_TOKEN"        # or app_id / installation_id / key_file

[labels]
actionable  = "hive/actionable"
hold        = "hive/hold"
needs_human = "needs-human"
operator    = "hive-lite/needs-operator" # work a person other than the owner can do

[governor]
autonomy_mode    = "advisory"     # advisory | pr-hold | auto-merge
max_open_prs     = 3
max_parallel     = 2
run_timeout_sec  = 600
idle_timeout_sec = 120
max_retries      = 3
budget_usd_daily = 25.0
post_reviews     = "final"        # final | all
carry_on_after   = "48h"          # outside advisory mode: a person's PR that names an issue and is untouched this long is continued by hive-lite and CLOSED; "off" leaves it alone

[roles]
worker   = ["claude"]
reviewer = ["claude"]

[agents.claude]
backend  = "claude"
model    = "claude-sonnet-5-5"
provider = "anthropic"
price_in_mtok  = 3.0
price_out_mtok = 15.0

[providers.anthropic]
upstream = "https://api.anthropic.com"
key_env  = "ANTHROPIC_API_KEY"    # held only by the daemon
auth     = "x-api-key"            # or anthropic-oauth for a CLAUDE_CODE_OAUTH_TOKEN

[sandbox]
engine = "podman"
image  = "ghcr.io/hivecommons/hive:v6-latest"

[proxy]
listen = "127.0.0.1:3108"
`

const factsTemplate = `# Project facts for hive-lite agents (max 25 bullets, injected verbatim).
# Change these only through reviewed pull requests.

- Run the test suite with the repository's documented command before finishing.
`

func cmdInit(dir string) error {
	for path, body := range map[string]string{"hive.toml": tomlTemplate, ".hive/facts.md": factsTemplate} {
		p := filepath.Join(dir, path)
		if _, err := os.Stat(p); err == nil {
			fmt.Println("exists, kept:", p)
			continue
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			return err
		}
		fmt.Println("wrote", p)
	}
	return nil
}

// waited is a wait as people say it: 45m, 22h, 2d 3h.
func waited(d time.Duration) string {
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		days := int(d.Hours()) / 24
		return fmt.Sprintf("%dd %dh", days, int(d.Hours())-24*days)
	}
}

// verdictLine shows one repo's triage verdicts, a CLOSE split by category.
func verdictLine(m map[string]int) string {
	var parts []string
	for _, k := range []string{"ACTIONABLE", "NEEDS_DECISION", "CLOSE", "SKIP", "COVERED", "FAILED"} {
		if m[k] == 0 {
			continue
		}
		p := fmt.Sprintf("%s %d", strings.ToLower(k), m[k])
		var cats []string
		for _, c := range []string{"done", "duplicate", "obsolete", "unactionable", "low_value"} {
			if n := m[k+"/"+c]; n > 0 {
				cats = append(cats, fmt.Sprintf("%s %d", closeCategories[c], n))
			}
		}
		if len(cats) > 0 {
			p += " (" + strings.Join(cats, ", ") + ")"
		}
		parts = append(parts, p)
	}
	return strings.Join(parts, " · ")
}
