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

// Config is hive.toml. Internal tracking (stages, claims, retries, verdicts,
// runs, spend, audit) lives in hive-lite's SQLite; the forge only carries what
// a human acts on: the labels people set, the PRs, a final review, and a
// needs-human escalation.
type Config struct {
	Forge struct {
		Type            string   `toml:"type"`     // github (forgejo: not yet)
		BaseURL         string   `toml:"base_url"` // REST API
		GitURL          string   `toml:"git_url"`  // clone/push base
		Repos           []string `toml:"repos"`
		PeerRepos       []string `toml:"peer_repos"`   // other spokes' repos (follow-up issues only)
		PeerConfigs     []string `toml:"peer_configs"` // other spokes' hive.toml files (read for their repos)
		PollIntervalSec int      `toml:"poll_interval_sec"`
		TokenEnv        string   `toml:"token_env"` // PAT auth
		AppID           int64    `toml:"app_id"`    // App auth (preferred)
		InstallationID  int64    `toml:"installation_id"`
		KeyFile         string   `toml:"key_file"`
		WebhookSecret   string   `toml:"webhook_secret_env"`
		// Pipelines-as-Code checks: the GitHub app behind them (0: recognize
		// them by name prefix only) and the prefix of their check names.
		PaCAppID       int64  `toml:"pac_app_id"`
		PaCCheckPrefix string `toml:"pac_check_prefix"` // default "Pipelines as Code CI / "
	} `toml:"forge"`

	Labels struct {
		Actionable string `toml:"actionable"`
		Hold       string `toml:"hold"`
		NeedsHuman string `toml:"needs_human"`
		// Operator: the label for work a person must do that is not the
		// owner's call (an admin merge, a VM test,
		// host access). It stays off the owner's queue and board.
		Operator string `toml:"operator"`
		// Extra labels put on every PR hive-lite opens, in the same write as
		// the hold label. Beside a full hive on the same App, its pause label
		// (hive-pause/<hive>) keeps the hive from adopting hive-lite's PRs.
		PR []string `toml:"pr"`
	} `toml:"labels"`

	Governor struct {
		AutonomyMode string `toml:"autonomy_mode"` // advisory | pr-hold | auto-merge
		MaxOpenPRs   int    `toml:"max_open_prs"`  // per repo; at or above it the repo drains
		// MaxOpenPRsRepo overrides max_open_prs for one repo ("owner/name").
		MaxOpenPRsRepo map[string]int `toml:"max_open_prs_repo"`
		// BundleMaxRepo turns bundling on for one repo ("owner/name" = 2 or
		// 3): a worker on a small issue takes up to that many related small
		// issues, its own included, into one PR (bundle.go). Off for a repo
		// that is not listed.
		BundleMaxRepo map[string]int `toml:"bundle_max_repo"`
		// RequiredChecksOnly lists repos ("owner/name") whose branch rules
		// are the whole merge bar: a check they do not require is advisory
		// and never holds a merge. In every other repo each check reported
		// on the head must be green.
		RequiredChecksOnly []string `toml:"required_checks_only"`
		MaxQueued          int      `toml:"max_queued"` // per repo: issues admitted but not yet started (default max_open_prs + 2)
		MaxParallel        int      `toml:"max_parallel"`
		RunTimeoutSec      int      `toml:"run_timeout_sec"`
		IdleTimeoutSec     int      `toml:"idle_timeout_sec"` // no model traffic for this long kills a run; <0 off
		MaxRetries         int      `toml:"max_retries"`
		MaxDecisions       int      `toml:"max_decisions"` // decider rulings per issue before a human gets it (default 3)
		// Maintainer: the GitHub login an escalation is assigned to and
		// @-mentions: their queue. Empty: label and comment only.
		Maintainer string `toml:"maintainer"`
		// QueueProject: the title of the org project board that lists every
		// queued item (created on first use). Empty: no board.
		QueueProject string `toml:"queue_project"`
		// OperatorProject: the board for operator escalations, if any.
		// Empty: operator items go on no board (never the owner's).
		OperatorProject string `toml:"operator_project"`
		// AllowPublish: a RUN may dispatch a run that publishes (the maintainer,
		// 2026-12-18: "hive-lite can publish without my approval"). Off by
		// default: RUN then refuses any run that publishes. The dispatch of
		// an E2E workflow (e2e_proof.go) keeps the same rule.
		AllowPublish bool `toml:"allow_publish"`
		// AllowWorkflows: agents may change .github/workflows/ (the maintainer,
		// 2026-12-18), behind the workflow safety check (workflows.go). Off by
		// default: workflows are then a denied path. deny_paths still wins.
		AllowWorkflows bool `toml:"allow_workflows"`
		// GuardedPaths: "owner/repo:path" prefixes of guardrails (hive-lite's
		// own, now that its code goes through its own pipeline). A PR that
		// changes one merges only by review quorum (guarded_reviews) or,
		// with the quorum off, by a person. The decider may cut the guarded
		// change out instead.
		GuardedPaths []string `toml:"guarded_paths"`
		// GuardedReviews: a PR that changes a guarded path, or that the
		// workflow safety check flags, merges without a person once this many
		// independent reviews (a model may repeat) approve its exact head, CI is
		// green and the decider rules MERGE (quorum.go). Default 2; below 0
		// turns the quorum off, and such PRs wait for a person again.
		GuardedReviews int `toml:"guarded_reviews"`
		// GuardedPathsOwnerOnly: "owner/repo:path" prefixes that only a
		// person merges, quorum or not. Good candidates: hive-lite's
		// credential proxy ("tuna-os/hive-lite:proxy.go") and a cluster's
		// sops rules ("tuna-os/cluster:.sops.yaml").
		GuardedPathsOwnerOnly []string `toml:"guarded_paths_owner_only"`
		BudgetUSDDaily        float64  `toml:"budget_usd_daily"` // 0 = unlimited
		MergeMethod           string   `toml:"merge_method"`
		// PostReviews: "final" posts the reviewer's verdict once, when it
		// approves or when the bead escalates; "all" posts every verdict.
		PostReviews string `toml:"post_reviews"`
		// ProbeAfter: a cooldown with more than this left gets a probe about
		// hourly ("Reply with exactly: OK"); a success clears it. A Go
		// duration, default "2h"; a huge value turns probing off.
		ProbeAfter string `toml:"probe_after"`
		// CarryOnAfter: how long a person's PR that names an issue sits
		// untouched before hive-lite continues it on its own branch and
		// CLOSES the original (stale.go). A Go duration, default "48h";
		// "off" leaves such PRs alone.
		CarryOnAfter string `toml:"carry_on_after"`
	} `toml:"governor"`

	// Tune lets hive-lite choose max_parallel itself (tune.go). Off by default.
	Tune TuneConfig `toml:"tune"`

	// Roles name agents in fallback order.
	Roles struct {
		Worker   []string `toml:"worker"`
		Reviewer []string `toml:"reviewer"`
		// Decider: rules on the maintainer's behalf wherever hive-lite would
		// otherwise park work for a human. Empty: park for a human, as before.
		Decider []string `toml:"decider"`
		// Triager and Scanner work the top of the funnel (intake.go).
		// Empty: the worker's agents.
		Triager []string `toml:"triager"`
		Scanner []string `toml:"scanner"`
		// Security runs the scheduled security scans (security_scan.go).
		// Empty: the reviewer's agents.
		Security []string `toml:"security"`
		// InOrder names roles that try their agents in the order listed,
		// the next one only while the earlier ones cool down or are not set
		// up, instead of spreading work least recently used first. A worker
		// that hit a run limit on an item keeps its place here too.
		InOrder []string `toml:"in_order"`
	} `toml:"roles"`

	// Intake feeds the pipeline: it triages issues nobody has staged and
	// scans repos that are running out of work (intake.go).
	Intake struct {
		Triage      bool   `toml:"triage"`
		ScanHours   int    `toml:"scan_hours"`       // per repo; 0: no scans
		ScanBelow   int    `toml:"scan_below"`       // scan only a repo with fewer open actionable issues (default 5)
		MaxFindings int    `toml:"max_findings"`     // issues one scan may open (default 3)
		Parallel    int    `toml:"parallel"`         // intake runs at once (default 2)
		Actionable  string `toml:"actionable_label"` // what triage and scans set (default stage/010-actionable; labels.actionable when both are off)
		Decision    string `toml:"decision_label"`   // a person must decide (default stage/045-needs-decision)
		Covered     string `toml:"covered_label"`    // re-triaged once no live PR covers it (default stage/040-covered-by-pr)
		// CoveredStaleDays: how many days a PR covers an issue after its last
		// commit or human comment (forge.go, livePRCovers; default 3; below 0:
		// any open PR that refers to the issue covers it, however old).
		CoveredStaleDays int      `toml:"covered_stale_days"`
		SkipLabels       []string `toml:"skip_labels"`
		// BacklogPerTick: issues that already carry a stage label (from the
		// full hive, or an agent) but have no hive-lite verdict, judged per
		// intake tick, after new issues (default 2; below 0: none).
		BacklogPerTick int `toml:"backlog_per_tick"`
		// FocusRepos: repos whose backlog is judged first, in this order.
		FocusRepos []string `toml:"focus_repos"`
		// Decisions: the maintainer's project-wide decisions triage weighs
		// (an issue resting on a dropped plan is obsolete), one line each.
		Decisions []string `toml:"decisions"`
		// The scheduled security scan (security_scan.go). Off unless
		// security_scan_hours is above 0, and then only for security_repos.
		SecurityScanHours   int      `toml:"security_scan_hours"`   // between two scans of a repo; 0: off
		SecurityRepos       []string `toml:"security_repos"`        // the repos scanned, each also in forge.repos
		SecurityPrivateFrom string   `toml:"security_private_from"` // the blocking bar, no default: low | medium | high | critical
		SecurityFullDays    int      `toml:"security_full_days"`    // between two scans of the whole tree (default 30)
		SecurityMaxFindings int      `toml:"security_max_findings"` // new findings one scan may file (default 5)
	} `toml:"intake"`

	// Advisories: triage of undisclosed security advisories (advisory.go). Off
	// while its list of agents is empty.
	Advisories AdvisoryConfig `toml:"advisories"`

	// E2EProof: "owner/name" -> the required check that wants the URL of a
	// green end-to-end run in the PR's description (e2e_proof.go). Off for a
	// repo that is not listed.
	E2EProof map[string]*E2EProof `toml:"e2e_proof"`

	// Plumber: hive-lite's self-improvement loop (plumber.go). On one spoke
	// only, the one whose roster holds hive-lite's own source repo.
	Plumber struct {
		Repo     string   `toml:"repo"`      // hive-lite's source repo, e.g. owner/hive-lite
		Branch   string   `toml:"branch"`    // its branch, e.g. feat/hive-lite; fixes merge into it
		Dir      string   `toml:"dir"`       // the source dir in it (default lite)
		Hours    int      `toml:"hours"`     // between passes (default 1)
		Logs     []string `toml:"logs"`      // every spoke's log, this one's included
		Stores   []string `toml:"stores"`    // the other spokes' databases, read only
		Test     []string `toml:"test"`      // go test arguments for the gate (default -race ./...)
		MaxLines int      `toml:"max_lines"` // the largest change it may ship (default 400)
	} `toml:"plumber"`

	// Contribute: the full hive's contributor relay protocol (contribute.go),
	// opt-in. Off unless enabled.
	Contribute struct {
		Enabled  bool   `toml:"enabled"`
		Listen   string `toml:"listen"`    // where relays connect (behind a TLS proxy); empty: the status listener
		HiveName string `toml:"hive_name"` // shown to contributors
		// PublicURL is where contributors reach this spoke, such as
		// https://hive.example.org; invites print it.
		PublicURL string `toml:"public_url"`
	} `toml:"contribute"`

	Agents    map[string]*Agent    `toml:"agents"`
	Providers map[string]*Provider `toml:"providers"`

	Sandbox struct {
		Engine    string `toml:"engine"` // podman | kube | local
		Image     string `toml:"image"`
		Network   string `toml:"network"`    // podman --network
		ProxyHost string `toml:"proxy_host"` // how a sandbox reaches the proxy
		MemoryMB  int64  `toml:"memory_mb"`
		// CacheDir is a host directory shared by every run for build caches
		// (rustup toolchains, cargo crates, per-repo target dirs). Empty: none.
		CacheDir string  `toml:"cache_dir"`
		CPUs     float64 `toml:"cpus"`
		// NoFootprint stops recording each run's memory and CPU (footprint.go).
		NoFootprint bool `toml:"no_footprint"`
		// local engine only: run agents as this uid/gid (0 = unchanged)
		UID uint32 `toml:"uid"`
		GID uint32 `toml:"gid"`
		// Kube: engine "kube" runs each session as a Kubernetes Job in the
		// daemon's namespace (tuna-os/hive#378), bounded by its quota.
		Kube struct {
			Claim          string `toml:"claim"`           // PVC holding data_dir, mounted at data_dir in the daemon
			CacheClaim     string `toml:"cache_claim"`     // PVC holding cache_dir, mounted at cache_dir
			Node           string `toml:"node"`            // nodeSelector kubernetes.io/hostname (the claims are node-local)
			ServiceAccount string `toml:"service_account"` // for the session pods (none: the namespace default)
			PriorityClass  string `toml:"priority_class"`  // for the session pods; must exist (none: the cluster default)
			// Tolerate lists taint keys the session pods accept, for a node that keeps other pods off.
			Tolerate []string `toml:"tolerate"`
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
	Verify    map[string][]string `toml:"verify"` // repo -> command run in the sandbox after the worker

	Commit struct {
		Name  string `toml:"name"`
		Email string `toml:"email"`
	} `toml:"commit"`

	DataDir string `toml:"data_dir"` // hive.db, mirrors, worktrees, transcripts
	Listen  string `toml:"listen"`   // status + webhook HTTP
}

// Agent is one crux agentstep backend: claude or codex (crux builds the CLI
// flags and parses the result) or process (Cmd, prompt on stdin).
type Agent struct {
	Name        string            `toml:"-"`
	Backend     string            `toml:"backend"`
	Model       string            `toml:"model"`
	Cmd         []string          `toml:"cmd"`
	Provider    string            `toml:"provider"`       // credentials come through this proxy provider
	PriceInMTok float64           `toml:"price_in_mtok"`  // USD per 1M input tokens, for the budget
	PriceOutMTk float64           `toml:"price_out_mtok"` // USD per 1M output tokens
	Env         map[string]string `toml:"env"`            // fixed, non-secret
	// HomeFiles are "host path:path under HOME" copied (0600) into each
	// run's private HOME: the login of a CLI that holds its own credentials
	// and cannot go through the proxy (agy). The agent can read them.
	HomeFiles []string `toml:"home_files"`
	// MaxParallel caps concurrent runs for this agent; zero means unlimited.
	MaxParallel int `toml:"max_parallel"`
	// Fallback agents run only when every other agent of the role is
	// cooling down or not set up (a free tier, say).
	Fallback bool `toml:"fallback"`
	// Family: the model family (claude, gemini, openai, meta, amazon, ...)
	// for a guarded PR's review quorum, which needs approvals from distinct
	// families. Empty: guessed from the name, model, command and provider
	// (agentFamily); an agent whose family cannot be told is not counted.
	Family string `toml:"family"`
}

// ready says whether an agent can run now, and if not, what is missing:
// the daemon env var of its provider's key, or a home file.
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

// Provider is an upstream model API the proxy fronts. Real keys live only in
// the daemon's environment; a sandbox gets a per-run token.
type Provider struct {
	Name     string `toml:"-"`
	Upstream string `toml:"upstream"` // https://api.anthropic.com
	KeyEnv   string `toml:"key_env"`  // daemon env var with the real key
	Auth     string `toml:"auth"`     // x-api-key | bearer | anthropic-oauth
	// Allow lists "METHOD /path-prefix" a sandbox may call.
	Allow []string `toml:"allow"`
	// NoTraining: the operator's word that this is a paid account whose vendor
	// does not train on inputs. [advisories] needs it.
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

// loadPeerRepos reads [forge].repos from any configured peer_configs (or
// sibling hive-lite/*/hive.toml files when neither peer_configs nor
// peer_repos is set), so a spoke knows the other spoke's roster.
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
		// With intake off nothing here sets the stage label: one on the forge
		// is another hive's, and must not admit work (#297).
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
	for _, n := range slices.Concat(c.Roles.Worker, c.Roles.Reviewer, c.Roles.Decider, c.Roles.Triager, c.Roles.Scanner, c.Roles.Security) {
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

// validateAgent checks one agent's settings. At start only the agents a role
// names are checked; a review-only run may pick any of them.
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

// probeAfter is the cooldown length that earns a probe; a bad value is the default.
func (c *Config) probeAfter() time.Duration {
	if d, err := time.ParseDuration(c.Governor.ProbeAfter); err == nil && d > 0 {
		return d
	}
	return 2 * time.Hour
}

// carryOnAfter is how long a PR sits untouched before hive-lite takes it
// over (stale.go); 0 when it takes over none.
func (c *Config) carryOnAfter() time.Duration {
	if c.mode() == "advisory" {
		return 0
	}
	v := c.Governor.CarryOnAfter
	if v == "" {
		return 48 * time.Hour
	}
	d, _ := time.ParseDuration(v) // "off", and anything validate refuses: 0
	return max(d, 0)
}

// carryOnStatus is carry-on's part of the startup log.
func (c *Config) carryOnStatus() string {
	if d := c.carryOnAfter(); d > 0 {
		return fmt.Sprintf("on after %s: an untouched PR that names an issue is continued on a hive-lite/ branch and the original is closed ([governor] carry_on_after = \"off\" stops this)", d)
	}
	return "off"
}

func (c *Config) mode() string { return c.Governor.AutonomyMode }

// containerized: agents run in the runner image (podman or a Kubernetes
// Job), with HOME at sandboxHome.
func (c *Config) containerized() bool {
	return c.Sandbox.Engine == "podman" || c.Sandbox.Engine == "kube"
}

// openPRCap is the PR cap for repo: its own max_open_prs_repo entry, else
// max_open_prs.
func (c *Config) openPRCap(repo string) int {
	for r, n := range c.Governor.MaxOpenPRsRepo {
		if strings.EqualFold(r, repo) && n > 0 {
			return n
		}
	}
	return c.Governor.MaxOpenPRs
}

// bundleCap is how many issues one PR may take on in repo; below 2 is off.
func (c *Config) bundleCap(repo string) int {
	for r, n := range c.Governor.BundleMaxRepo {
		if strings.EqualFold(r, repo) {
			return min(n, bundleMost)
		}
	}
	return 0
}

// requiredChecksOnly reports whether repo's non-required checks are advisory.
func (c *Config) requiredChecksOnly(repo string) bool {
	return slices.ContainsFunc(c.Governor.RequiredChecksOnly, func(r string) bool { return strings.EqualFold(r, repo) })
}

// e2eProof is repo's proof gate, or nil.
func (c *Config) e2eProof(repo string) *E2EProof {
	for r, p := range c.E2EProof {
		if strings.EqualFold(r, repo) {
			return p
		}
	}
	return nil
}

// queueCap is how many not-yet-started issues repo admits: max_queued, or
// for a repo with its own PR cap, that cap + 2.
func (c *Config) queueCap(repo string) int {
	for r, n := range c.Governor.MaxOpenPRsRepo {
		if strings.EqualFold(r, repo) && n > 0 {
			return n + 2
		}
	}
	return c.Governor.MaxQueued
}

// managedRepo returns the canonical "owner/name" from this spoke's or a peer
// spoke's roster, or ("", false) when repo is not managed.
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

// allManagedRepos returns the deduplicated list of repos in this spoke's and
// peer spokes' rosters.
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

// parkedFor: the labels park the item for a person, the owner's
// needs-human or the operator's label.
func (c *Config) parkedFor(ls []Label) bool {
	return hasLabel(ls, c.Labels.NeedsHuman) || hasLabel(ls, c.Labels.Operator)
}
