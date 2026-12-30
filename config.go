package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

type Config struct {
	Forge struct {
		Type            string   `toml:"type"`
		BaseURL         string   `toml:"base_url"`
		GitURL          string   `toml:"git_url"`
		Repos           []string `toml:"repos"`
		PeerRepos       []string `toml:"peer_repos"`
		PeerConfigs     []string `toml:"peer_configs"`
		PollIntervalSec int      `toml:"poll_interval_sec"`
		TokenEnv        string   `toml:"token_env"`
		AppID           int64    `toml:"app_id"`
		InstallationID  int64    `toml:"installation_id"`
		// Installations names the App installation of each account that
		// installation_id does not cover.
		Installations  map[string]int64 `toml:"installations"`
		KeyFile        string           `toml:"key_file"`
		WebhookSecret  string           `toml:"webhook_secret_env"`
		PaCAppID       int64            `toml:"pac_app_id"`
		PaCCheckPrefix string           `toml:"pac_check_prefix"`
	} `toml:"forge"`

	Labels struct {
		Actionable string   `toml:"actionable"`
		Hold       string   `toml:"hold"`
		NeedsHuman string   `toml:"needs_human"`
		Operator   string   `toml:"operator"`
		First      string   `toml:"first"`
		GoodEnough string   `toml:"good_enough"`
		PR         []string `toml:"pr"`
	} `toml:"labels"`

	Governor struct {
		AutonomyMode          string         `toml:"autonomy_mode"`
		MaxOpenPRs            int            `toml:"max_open_prs"`
		MaxOpenPRsRepo        map[string]int `toml:"max_open_prs_repo"`
		BundleMaxRepo         map[string]int `toml:"bundle_max_repo"`
		RequiredChecksOnly    []string       `toml:"required_checks_only"`
		MaxQueued             int            `toml:"max_queued"`
		MaxParallel           int            `toml:"max_parallel"`
		RunTimeoutSec         int            `toml:"run_timeout_sec"`
		IdleTimeoutSec        int            `toml:"idle_timeout_sec"`
		MaxRetries            int            `toml:"max_retries"`
		MaxDecisions          int            `toml:"max_decisions"`
		Maintainer            string         `toml:"maintainer"`
		QueueProject          string         `toml:"queue_project"`
		OperatorProject       string         `toml:"operator_project"`
		AllowPublish          bool           `toml:"allow_publish"`
		AllowWorkflows        bool           `toml:"allow_workflows"`
		GuardedPaths          []string       `toml:"guarded_paths"`
		GuardedReviews        int            `toml:"guarded_reviews"`
		GuardedPathsOwnerOnly []string       `toml:"guarded_paths_owner_only"`
		BudgetUSDDaily        float64        `toml:"budget_usd_daily"`
		MergeMethod           string         `toml:"merge_method"`
		// BatchSize above 1 tests approved PRs that share files together, at
		// most this many, and lands them with one merge commit (batch.go).
		BatchSize    int    `toml:"batch_size"`
		PostReviews  string `toml:"post_reviews"`
		EarlyReview  bool   `toml:"early_review"`
		ProbeAfter   string `toml:"probe_after"`
		CarryOnAfter string `toml:"carry_on_after"`
	} `toml:"governor"`

	Tune TuneConfig `toml:"tune"`

	Roles struct {
		Worker   []string `toml:"worker"`
		Reviewer []string `toml:"reviewer"`
		Decider  []string `toml:"decider"`
		Triager  []string `toml:"triager"`
		Scanner  []string `toml:"scanner"`
		Security []string `toml:"security"`
		InOrder  []string `toml:"in_order"`
		// Plumber diagnoses clogs; unset, the deciders and then the reviewers do.
		Plumber []string `toml:"plumber"`
	} `toml:"roles"`

	Intake struct {
		Triage              bool     `toml:"triage"`
		TriageMaintainer    bool     `toml:"triage_maintainer_only"`
		ScanHours           int      `toml:"scan_hours"`
		ScanBelow           int      `toml:"scan_below"`
		MaxFindings         int      `toml:"max_findings"`
		Parallel            int      `toml:"parallel"`
		Actionable          string   `toml:"actionable_label"`
		Decision            string   `toml:"decision_label"`
		Covered             string   `toml:"covered_label"`
		CoveredStaleDays    int      `toml:"covered_stale_days"`
		SkipLabels          []string `toml:"skip_labels"`
		BacklogPerTick      int      `toml:"backlog_per_tick"`
		FocusRepos          []string `toml:"focus_repos"`
		Decisions           []string `toml:"decisions"`
		SecurityScanHours   int      `toml:"security_scan_hours"`
		SecurityRepos       []string `toml:"security_repos"`
		SecurityPrivateFrom string   `toml:"security_private_from"`
		SecurityFullDays    int      `toml:"security_full_days"`
		SecurityMaxFindings int      `toml:"security_max_findings"`
		SecurityOSV         bool     `toml:"security_osv"`
	} `toml:"intake"`

	Advisories AdvisoryConfig `toml:"advisories"`

	E2EProof map[string]*E2EProof `toml:"e2e_proof"`

	Plumber struct {
		Repo     string   `toml:"repo"`
		Branch   string   `toml:"branch"`
		Dir      string   `toml:"dir"`
		Hours    int      `toml:"hours"`
		Logs     []string `toml:"logs"`
		Stores   []string `toml:"stores"`
		Test     []string `toml:"test"`
		MaxLines int      `toml:"max_lines"`
		// Areas filed only when an item is blocked; [] files them like any other.
		QuietAreas []string `toml:"quiet_areas"`
	} `toml:"plumber"`

	Contribute struct {
		Enabled   bool   `toml:"enabled"`
		Listen    string `toml:"listen"`
		HiveName  string `toml:"hive_name"`
		PublicURL string `toml:"public_url"`
	} `toml:"contribute"`

	Agents    map[string]*Agent    `toml:"agents"`
	Providers map[string]*Provider `toml:"providers"`

	Sandbox struct {
		Engine      string  `toml:"engine"`
		Image       string  `toml:"image"`
		Network     string  `toml:"network"`
		ProxyHost   string  `toml:"proxy_host"`
		MemoryMB    int64   `toml:"memory_mb"`
		CacheDir    string  `toml:"cache_dir"`
		CacheMaxGB  float64 `toml:"cache_max_gb"` // 0: no limit
		CPUs        float64 `toml:"cpus"`
		NoFootprint bool    `toml:"no_footprint"`
		UID         uint32  `toml:"uid"`
		GID         uint32  `toml:"gid"`
		Kube        struct {
			Claim          string   `toml:"claim"`
			CacheClaim     string   `toml:"cache_claim"`
			Node           string   `toml:"node"`
			ServiceAccount string   `toml:"service_account"`
			PriorityClass  string   `toml:"priority_class"`
			Tolerate       []string `toml:"tolerate"`
		} `toml:"kube"`
	} `toml:"sandbox"`

	Proxy struct {
		Listen string `toml:"listen"`
	} `toml:"proxy"`

	Facts struct {
		Path     string `toml:"path"`
		MaxItems int    `toml:"max_items"`
	} `toml:"facts"`

	DenyPaths []string            `toml:"deny_paths"`
	Verify    map[string][]string `toml:"verify"`

	Commit struct {
		Name  string `toml:"name"`
		Email string `toml:"email"`
	} `toml:"commit"`

	DataDir string `toml:"data_dir"`
	Listen  string `toml:"listen"`
}

type Agent struct {
	Name        string            `toml:"-"`
	Backend     string            `toml:"backend"`
	Model       string            `toml:"model"`
	Cmd         []string          `toml:"cmd"`
	Provider    string            `toml:"provider"`
	PriceInMTok float64           `toml:"price_in_mtok"`
	PriceOutMTk float64           `toml:"price_out_mtok"`
	Env         map[string]string `toml:"env"`
	HomeFiles   []string          `toml:"home_files"`
	MaxParallel int               `toml:"max_parallel"`
	Fallback    bool              `toml:"fallback"`
	Family      string            `toml:"family"`
}

func (c *Config) ready(a *Agent) (bool, string) {
	if p := c.Providers[a.Provider]; p != nil && p.KeyEnv != "" && os.Getenv(p.KeyEnv) == "" {
		return false, "not set up: " + p.KeyEnv + " is not set in the daemon"
	}
	for _, hf := range a.HomeFiles {
		src, _, _ := strings.Cut(hf, ":")
		if _, err := os.Stat(expandHome(src)); err != nil {
			return false, "not set up: " + src + " is missing (log in to the CLI on the host)"
		}
	}
	return true, ""
}

func expandHome(p string) string {
	if rest, ok := strings.CutPrefix(p, "~/"); ok {
		h, _ := os.UserHomeDir()
		return filepath.Join(h, rest)
	}
	return p
}

type Provider struct {
	Name     string   `toml:"-"`
	Upstream string   `toml:"upstream"`
	KeyEnv   string   `toml:"key_env"`
	Auth     string   `toml:"auth"`
	Allow    []string `toml:"allow"`

	NoTraining bool `toml:"no_training"`
}

func loadConfig(path string) (*Config, error) {
	c := &Config{}
	md, err := toml.DecodeFile(path, c)
	if err != nil {
		return nil, err
	}
	if und := md.Undecoded(); len(und) > 0 {
		return nil, fmt.Errorf("%s: unknown keys %v", path, und)
	}
	if err := c.loadPeerRepos(path, md); err != nil {
		return nil, err
	}
	c.defaults()
	return c, c.validate()
}

func (c *Config) loadPeerRepos(path string, md toml.MetaData) error {
	read := func(p string) ([]string, error) {
		var peer struct {
			Forge struct {
				Repos []string `toml:"repos"`
			} `toml:"forge"`
		}
		if _, err := toml.DecodeFile(p, &peer); err != nil {
			return nil, err
		}
		return peer.Forge.Repos, nil
	}
	for _, p := range c.Forge.PeerConfigs {
		repos, err := read(p)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return fmt.Errorf("forge.peer_configs %s: %w", p, err)
		}
		c.Forge.PeerRepos = append(c.Forge.PeerRepos, repos...)
	}
	if !md.IsDefined("forge", "peer_configs") && !md.IsDefined("forge", "peer_repos") {
		if abs, err := filepath.Abs(path); err == nil && filepath.Base(abs) == "hive.toml" && filepath.Base(filepath.Dir(filepath.Dir(abs))) == "hive-lite" {
			matches, _ := filepath.Glob(filepath.Join(filepath.Dir(filepath.Dir(abs)), "*", "hive.toml"))
			for _, m := range matches {
				if m == abs {
					continue
				}
				if repos, err := read(m); err == nil {
					c.Forge.PeerRepos = append(c.Forge.PeerRepos, repos...)
				}
			}
		}
	}
	return nil
}

func (c *Config) defaults() {
	if c.Plumber.Dir == "" {
		c.Plumber.Dir = "lite"
	}
	if c.Plumber.QuietAreas == nil {
		c.Plumber.QuietAreas = []string{"evidence", "pr-text"}
	}
	if c.Plumber.MaxLines == 0 {
		c.Plumber.MaxLines = 400
	}
	f := &c.Forge
	if f.Type == "" {
		f.Type = "github"
	}
	if f.BaseURL == "" {
		f.BaseURL = "https://api.github.com"
	}
	f.BaseURL = strings.TrimRight(f.BaseURL, "/")
	if f.PaCCheckPrefix == "" {
		f.PaCCheckPrefix = defaultPaCPrefix
	}
	if f.GitURL == "" {
		f.GitURL = "https://github.com"
	}
	f.GitURL = strings.TrimRight(f.GitURL, "/")
	if f.PollIntervalSec <= 0 {
		f.PollIntervalSec = 60
	}
	l := &c.Labels
	if l.Actionable == "" {
		l.Actionable = "hive/actionable"
	}
	if l.Hold == "" {
		l.Hold = "hive/hold"
	}
	if l.NeedsHuman == "" {
		l.NeedsHuman = "needs-human"
	}
	if l.Operator == "" {
		l.Operator = "hive-lite/needs-operator"
	}
	if l.First == "" {
		l.First = "hive-lite/first"
	}
	if l.GoodEnough == "" {
		l.GoodEnough = "hive-lite/good-enough"
	}
	g := &c.Governor
	if g.AutonomyMode == "" {
		g.AutonomyMode = "pr-hold"
	}
	if g.MaxOpenPRs <= 0 {
		g.MaxOpenPRs = 3
	}
	if g.MaxQueued <= 0 {
		g.MaxQueued = g.MaxOpenPRs + 2
	}
	if g.MaxParallel <= 0 {
		g.MaxParallel = 2
	}
	c.tuneDefaults()
	if g.RunTimeoutSec <= 0 {
		g.RunTimeoutSec = 600
	}
	if g.ProbeAfter == "" {
		g.ProbeAfter = "2h"
	}
	if g.CarryOnAfter == "" {
		g.CarryOnAfter = "48h"
	}
	if g.IdleTimeoutSec == 0 {
		g.IdleTimeoutSec = 120
	}
	if g.MaxRetries <= 0 {
		g.MaxRetries = 3
	}
	if g.MaxDecisions <= 0 {
		g.MaxDecisions = 3
	}
	if g.MergeMethod == "" {
		g.MergeMethod = "squash"
	}
	if g.GuardedReviews == 0 {
		g.GuardedReviews = 2
	}
	if g.PostReviews == "" {
		g.PostReviews = "final"
	}
	if len(c.Roles.Reviewer) == 0 {
		c.Roles.Reviewer = c.Roles.Worker
	}
	if len(c.Roles.Triager) == 0 {
		c.Roles.Triager = c.Roles.Worker
	}
	if len(c.Roles.Scanner) == 0 {
		c.Roles.Scanner = c.Roles.Worker
	}
	if len(c.Roles.Security) == 0 && c.Intake.SecurityScanHours > 0 {
		c.Roles.Security = c.Roles.Reviewer
	}
	in := &c.Intake
	if in.SecurityFullDays <= 0 {
		in.SecurityFullDays = 30
	}
	if in.SecurityMaxFindings <= 0 {
		in.SecurityMaxFindings = 5
	}
	if in.ScanBelow <= 0 {
		in.ScanBelow = 5
	}
	if in.MaxFindings <= 0 {
		in.MaxFindings = 3
	}
	if in.Parallel <= 0 {
		in.Parallel = 2
	}
	if in.BacklogPerTick == 0 {
		in.BacklogPerTick = 2
	}
	if in.CoveredStaleDays == 0 {
		in.CoveredStaleDays = 3
	}
	if in.Actionable == "" {
		in.Actionable = c.Labels.Actionable
		if in.Triage || in.ScanHours > 0 {
			in.Actionable = "stage/010-actionable"
		}
	}
	if in.Decision == "" {
		in.Decision = "stage/045-needs-decision"
	}
	if in.Covered == "" {
		in.Covered = "stage/040-covered-by-pr"
	}
	if in.SkipLabels == nil {
		in.SkipLabels = []string{"tracking", "roadmap", "epic", "hold", "blocked", "do-not-merge", "duplicate", "wontfix", "question", "discussion"}
	}
	for n, a := range c.Agents {
		a.Name = n
		if a.Backend == "" && len(a.Cmd) > 0 {
			a.Backend = "process"
		}
	}
	for n, p := range c.Providers {
		p.Name = n
		p.Upstream = strings.TrimRight(p.Upstream, "/")
		if p.Auth == "" {
			p.Auth = "x-api-key"
		}
		if len(p.Allow) == 0 {
			p.Allow = []string{"POST /v1/messages", "GET /v1/models"}
		}
	}
	s := &c.Sandbox
	if s.Engine == "" {
		s.Engine = "podman"
	}
	if s.Network == "" {
		s.Network = "pasta:--map-host-loopback,169.254.1.2"
	}
	if s.ProxyHost == "" {
		s.ProxyHost = "169.254.1.2"
		if s.Engine == "local" {
			s.ProxyHost = "127.0.0.1"
		}
	}
	if s.MemoryMB == 0 {
		s.MemoryMB = 4096
	}
	if c.Proxy.Listen == "" {
		c.Proxy.Listen = "127.0.0.1:3108"
	}
	if c.Facts.Path == "" {
		c.Facts.Path = ".hive/facts.md"
	}
	if c.Facts.MaxItems <= 0 {
		c.Facts.MaxItems = 25
	}
	if c.DenyPaths == nil {
		c.DenyPaths = []string{".github/workflows/"}
		if c.Governor.AllowWorkflows {
			c.DenyPaths = []string{}
		}
	}
	if c.Commit.Name == "" {
		c.Commit.Name = "hive-lite"
	}
	if c.Commit.Email == "" {
		c.Commit.Email = "hive-lite@users.noreply.github.com"
	}
	if c.DataDir == "" {
		c.DataDir = "/var/lib/hive-lite"
	}
	if c.Listen == "" {
		c.Listen = "127.0.0.1:3107"
	}
}

func (c *Config) validate() error {
	if err := c.Tune.validate(); err != nil {
		return err
	}
	if c.Forge.Type != "github" {
		return fmt.Errorf("forge.type %q: only github is implemented", c.Forge.Type)
	}
	if len(c.Forge.Repos) == 0 {
		return fmt.Errorf("forge.repos is empty")
	}
	if d := c.Sandbox.CacheDir; d != "" && !filepath.IsAbs(d) {
		return fmt.Errorf("sandbox.cache_dir %q: must be an absolute path", d)
	}
	if c.Sandbox.CacheMaxGB < 0 {
		return fmt.Errorf("sandbox.cache_max_gb must not be negative")
	}
	for _, r := range c.Forge.Repos {
		if strings.Count(r, "/") != 1 {
			return fmt.Errorf("forge.repos: %q is not owner/name", r)
		}
	}
	for _, r := range c.Forge.PeerRepos {
		if strings.Count(r, "/") != 1 {
			return fmt.Errorf("forge.peer_repos: %q is not owner/name", r)
		}
	}
	if c.Forge.AppID == 0 && c.Forge.TokenEnv == "" {
		return fmt.Errorf("forge: set app_id (+installation_id, key_file) or token_env")
	}
	if c.Forge.AppID != 0 && (c.Forge.InstallationID == 0 || c.Forge.KeyFile == "") {
		return fmt.Errorf("forge: app auth needs installation_id and key_file")
	}
	accounts := map[string]bool{}
	for a, id := range c.Forge.Installations {
		k := strings.ToLower(a)
		if c.Forge.AppID == 0 || a == "" || strings.Contains(a, "/") || id <= 0 || accounts[k] {
			return fmt.Errorf("forge.installations: %q: want one installation id above 0 per account name, with app_id set", a)
		}
		accounts[k] = true
	}
	switch c.Governor.AutonomyMode {
	case "advisory", "pr-hold", "auto-merge":
	default:
		return fmt.Errorf("governor.autonomy_mode %q: advisory | pr-hold | auto-merge", c.Governor.AutonomyMode)
	}
	if v := c.Governor.CarryOnAfter; v != "off" {
		if d, err := time.ParseDuration(v); err != nil || d <= 0 {
			return fmt.Errorf("governor.carry_on_after %q: a duration above 0, such as \"48h\", or \"off\"", v)
		}
	}
	switch c.Governor.PostReviews {
	case "final", "all":
	default:
		return fmt.Errorf("governor.post_reviews %q: final | all", c.Governor.PostReviews)
	}
	if len(c.Roles.Worker) == 0 {
		return fmt.Errorf("roles.worker is empty")
	}
	for _, r := range c.Governor.RequiredChecksOnly {
		if strings.Count(r, "/") != 1 {
			return fmt.Errorf("governor.required_checks_only: %q: want \"owner/name\"", r)
		}
	}
	for r, n := range c.Governor.BundleMaxRepo {
		if strings.Count(r, "/") != 1 || n < 0 || n > bundleMost {
			return fmt.Errorf("governor.bundle_max_repo: %q = %d: want \"owner/name\" = 0 to %d (0 or 1: off)", r, n, bundleMost)
		}
	}
	for r, p := range c.E2EProof {
		if strings.Count(r, "/") != 1 {
			return fmt.Errorf("e2e_proof: %q: want \"owner/name\"", r)
		}
		if err := p.validate(); err != nil {
			return fmt.Errorf("e2e_proof.%q: %w", r, err)
		}
	}
	for n, a := range c.Agents {
		if a.MaxParallel < 0 {
			return fmt.Errorf("agents.%s.max_parallel %d: must be >= 0 (0 means unlimited)", n, a.MaxParallel)
		}
	}
	for _, n := range slices.Concat(c.Roles.Worker, c.Roles.Reviewer, c.Roles.Decider, c.Roles.Triager, c.Roles.Scanner, c.Roles.Security, c.Roles.Plumber) {
		if err := c.validateAgent(n); err != nil {
			return err
		}
	}
	if err := c.validateAdvisories(); err != nil {
		return err
	}
	if err := c.validateSecurityScan(); err != nil {
		return err
	}
	switch c.Sandbox.Engine {
	case "podman":
		if c.Sandbox.Image == "" {
			return fmt.Errorf("sandbox.image is required for engine podman")
		}
	case "kube":
		if c.Sandbox.Image == "" || c.Sandbox.Kube.Claim == "" {
			return fmt.Errorf("sandbox.image and sandbox.kube.claim are required for engine kube")
		}
	case "local":
	default:
		return fmt.Errorf("sandbox.engine %q: podman | kube | local", c.Sandbox.Engine)
	}
	return nil
}

func (c *Config) validateAgent(n string) error {
	a := c.Agents[n]
	if a == nil {
		return fmt.Errorf("roles: unknown agent %q", n)
	}
	switch a.Backend {
	case "claude", "codex":
		if len(a.Cmd) > 0 {
			return fmt.Errorf("agents.%s: cmd is for backend process", n)
		}
	case "process":
		if len(a.Cmd) == 0 {
			return fmt.Errorf("agents.%s: backend process needs cmd", n)
		}
	default:
		return fmt.Errorf("agents.%s: backend %q: claude | codex | process", n, a.Backend)
	}
	if a.Provider != "" && c.Providers[a.Provider] == nil {
		return fmt.Errorf("agents.%s: unknown provider %q", n, a.Provider)
	}
	for _, hf := range a.HomeFiles {
		src, dst, ok := strings.Cut(hf, ":")
		if !ok || src == "" || dst == "" || filepath.IsAbs(dst) || strings.HasPrefix(filepath.Clean(dst), "..") {
			return fmt.Errorf("agents.%s: home_files %q: want \"host path:path under HOME\"", n, hf)
		}
	}
	return nil
}

func (c *Config) runTimeout() time.Duration {
	return time.Duration(c.Governor.RunTimeoutSec) * time.Second
}

func (c *Config) probeAfter() time.Duration {
	if d, err := time.ParseDuration(c.Governor.ProbeAfter); err == nil && d > 0 {
		return d
	}
	return 2 * time.Hour
}

func (c *Config) carryOnAfter() time.Duration {
	if c.mode() == "advisory" {
		return 0
	}
	v := c.Governor.CarryOnAfter
	if v == "" {
		return 48 * time.Hour
	}
	d, _ := time.ParseDuration(v)
	return max(d, 0)
}

func (c *Config) carryOnStatus() string {
	if d := c.carryOnAfter(); d > 0 {
		return fmt.Sprintf("on after %s: an untouched PR that names an issue is continued on a hive-lite/ branch and the original is closed ([governor] carry_on_after = \"off\" stops this)", d)
	}
	return "off"
}

func (c *Config) mode() string { return c.Governor.AutonomyMode }

func (c *Config) containerized() bool {
	return c.Sandbox.Engine == "podman" || c.Sandbox.Engine == "kube"
}

func (c *Config) openPRCap(repo string) int {
	for r, n := range c.Governor.MaxOpenPRsRepo {
		if strings.EqualFold(r, repo) && n > 0 {
			return n
		}
	}
	return c.Governor.MaxOpenPRs
}

func (c *Config) bundleCap(repo string) int {
	for r, n := range c.Governor.BundleMaxRepo {
		if strings.EqualFold(r, repo) {
			return min(n, bundleMost)
		}
	}
	return 0
}

func (c *Config) requiredChecksOnly(repo string) bool {
	return slices.ContainsFunc(c.Governor.RequiredChecksOnly, func(r string) bool { return strings.EqualFold(r, repo) })
}

func (c *Config) e2eProof(repo string) *E2EProof {
	for r, p := range c.E2EProof {
		if strings.EqualFold(r, repo) {
			return p
		}
	}
	return nil
}

func (c *Config) queueCap(repo string) int {
	for r, n := range c.Governor.MaxOpenPRsRepo {
		if strings.EqualFold(r, repo) && n > 0 {
			return n + 2
		}
	}
	return c.Governor.MaxQueued
}

func (c *Config) managedRepo(repo string) (string, bool) {
	repo = strings.TrimSpace(repo)
	for _, r := range c.Forge.Repos {
		if strings.EqualFold(r, repo) {
			return r, true
		}
	}
	for _, r := range c.Forge.PeerRepos {
		if strings.EqualFold(r, repo) {
			return r, true
		}
	}
	return "", false
}

func (c *Config) allManagedRepos() []string {
	seen := map[string]bool{}
	var out []string
	for _, r := range append(slices.Clone(c.Forge.Repos), c.Forge.PeerRepos...) {
		key := strings.ToLower(strings.TrimSpace(r))
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, r)
	}
	return out
}

func (c *Config) parkedFor(ls []Label) bool {
	return hasLabel(ls, c.Labels.NeedsHuman) || hasLabel(ls, c.Labels.Operator)
}
