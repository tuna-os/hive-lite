package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/hivecommons/hive/crux/agentstep"
	"github.com/hivecommons/hive/crux/api"
	"github.com/hivecommons/hive/crux/kubejob"
	"github.com/hivecommons/hive/crux/sandbox"
)

type Sandbox struct {
	cfg   *Config
	proxy *Proxy

	tuneKube func(*kubejob.Launcher)
	idlePoll time.Duration
	// leasePoll is how often a run that waits for a target directory looks again.
	leasePoll time.Duration
	// stuck is what was last logged for each target directory that launches
	// keep taken.
	stuck sync.Map
}

const sandboxHome = "/home/lite"

var podmanHostEnv = []string{"PATH", "HOME", "USER", "XDG_RUNTIME_DIR", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "DBUS_SESSION_BUS_ADDRESS", "CONTAINER_HOST", "CONTAINERS_CONF", "CONTAINERS_STORAGE_CONF"}

type StepResult struct {
	Status     string
	Answer     json.RawMessage
	Out        string
	Cost       float64
	Usage      api.StepUsage
	Idle       bool
	Footprint  Footprint
	NotStarted bool
	Limited    bool
	Err        error
}

var lchown = os.Lchown

const watchdogMark = "watchdog: "

func (s *Sandbox) Run(ctx context.Context, runID, repo string, a *Agent, dir, prompt string, schema json.RawMessage, retries int) StepResult {
	return s.run(ctx, runID, repo, a, dir, prompt, schema, retries, runMode{})
}

type runMode struct {
	readOnly bool
	private  bool
}

func (s *Sandbox) run(ctx context.Context, runID, repo string, a *Agent, dir, prompt string, schema json.RawMessage, retries int, m runMode) StepResult {
	if m.private && s.cfg.Sandbox.Engine == "kube" {
		return StepResult{Err: errors.New("a private run needs engine podman: a pod's log and network are the cluster's")}
	}
	if m.readOnly {
		if fi, err := os.Lstat(filepath.Join(dir, ".crux")); err == nil && !fi.IsDir() {
			return StepResult{Err: errors.New("the repository's .crux is not a directory")}
		}
	}
	home, runDir := filepath.Join(s.cfg.DataDir, "homes", runID), filepath.Join(s.cfg.DataDir, "runs", runID)
	var base string
	if m.private {
		var err error
		base, err = s.privateBase(runID)
		if err != nil {
			return StepResult{Err: err}
		}
		home, runDir = filepath.Join(base, "home"), filepath.Join(base, "run")
		defer func() { _ = removeTree(base) }()
	}
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o700); err != nil {
		return StepResult{Err: err}
	}
	defer os.RemoveAll(home)
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		return StepResult{Err: err}
	}

	homeIn := home
	if s.cfg.containerized() {
		homeIn = sandboxHome
	}
	env := map[string]string{
		"HOME": homeIn, "LANG": "C.UTF-8", "TERM": "dumb", "CI": "1", "GIT_TERMINAL_PROMPT": "0",
		"PATH": os.Getenv("PATH"),
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
		"DISABLE_AUTOUPDATER":                      "1",
		"GIT_CONFIG_COUNT":                         "1", "GIT_CONFIG_KEY_0": "safe.directory", "GIT_CONFIG_VALUE_0": "*",
	}
	if s.cfg.Sandbox.Engine == "podman" {
		for _, k := range []string{"PATH", "HOME", "TMPDIR"} {
			delete(env, k)
		}
	}
	if s.cfg.Sandbox.Engine == "kube" {
		delete(env, "PATH")
		delete(env, "TMPDIR")
	}
	var lease *targetLease
	if !m.private {
		var err error
		if lease, err = s.cacheEnv(ctx, repo, env); err != nil {
			return StepResult{Err: err}
		}
		defer lease.release()
	}
	for k, v := range a.Env {
		env[k] = v
	}
	env["HIVE_LITE_HOME"] = homeIn
	walled := m.private && s.cfg.Sandbox.Engine == "podman"
	if walled {
		if err := emptyDir(filepath.Join(dir, ".crux")); err != nil {
			return StepResult{Err: err}
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, ".crux", "steps"), 0o755); err != nil {
		return StepResult{Err: err}
	}
	if m.private {
		if err := os.Chmod(filepath.Join(dir, ".crux"), 0o700); err != nil {
			return StepResult{Err: err}
		}
	}
	_ = s.own(filepath.Join(dir, ".crux"))
	defer func() { _ = removeTree(filepath.Join(dir, ".crux")) }()
	var deps []sandbox.Mount
	if walled {
		var err error
		if deps, err = s.fetch(ctx, runID, dir, base, home, env); err != nil {
			return StepResult{Err: err}
		}
	}
	var g *grant
	var gate http.Handler
	if a.Provider != "" {
		prov := s.cfg.Providers[a.Provider]
		tok, gr, revoke := s.proxy.Grant(runID, repo, prov)
		defer revoke()
		g = gr
		g.private = m.private
		base := s.proxy.BaseURL(prov)
		if walled {
			base = "http://" + s.privateAddr() + "/p/" + prov.Name
			gate = privateGate(s.proxy, tok, prov.Name)
		}
		if err := s.credentials(a, base, home, tok, env); err != nil {
			return StepResult{Err: err}
		}
	}
	if err := copyHomeFiles(a, home); err != nil {
		return StepResult{Err: err}
	}
	if a.Backend == "process" && len(schema) > 0 {
		if err := writeSchema(home, schema); err != nil {
			return StepResult{Err: err}
		}
		env["HIVE_LITE_SCHEMA"] = path.Join(homeIn, schemaFile)
	}
	if err := s.own(home); err != nil {
		return StepResult{Err: err}
	}
	if walled && gate == nil {
		return StepResult{Err: errors.New("a private run needs a provider: nothing but the proxy can be reached")}
	}
	l := &watchLauncher{s: s, g: g, home: home, lease: lease, readOnly: m.readOnly, gate: gate, deps: deps}
	host := agentstep.Host{
		Run: runID, RunDir: runDir, Workspace: dir, Env: env,
		Image: s.cfg.Sandbox.Image, Network: s.cfg.Sandbox.Network,
		EnvAllowlist: podmanHostEnv,
		Launcher:     l, Timeout: s.cfg.runTimeout(),
	}
	req := api.StepRequest{
		Prompt: prompt, Backend: a.Backend, Model: a.Model, Command: a.Cmd,
		OutputSchema: schema, RetryOnMismatch: retries,
	}
	step, err := agentstep.Run(ctx, host, req)
	res := StepResult{Status: step.Status, Answer: step.Answer, Out: transcriptTail(runDir, step), Idle: l.idleKill.Load(), NotStarted: l.notStarted != nil}
	res.Usage, res.Footprint = step.Usage, l.foot
	res.Limited = g != nil && g.limited.Load()
	res.Cost = step.Usage.CostUSD
	if res.Cost == 0 {
		u := step.Usage
		res.Cost = (float64(u.InputTokens)+0.1*float64(u.CacheReadTokens)+1.25*float64(u.CacheCreationTokens))/1e6*a.PriceInMTok +
			float64(u.OutputTokens)/1e6*a.PriceOutMTk
	}
	switch {
	case err != nil && step.Status == "":
		res.Err = err
	case res.Idle:
		res.Err = fmt.Errorf(watchdogMark+"no model traffic for %ds (in-flight requests: %d)", s.cfg.Governor.IdleTimeoutSec, l.idleKillInFlight.Load())
	case res.NotStarted:
		res.Err = l.notStarted
	case step.Status == api.StepSucceeded || step.Status == api.StepSchemaMismatch:
	default:
		res.Err = fmt.Errorf("%s: %s", step.Status, step.Reason)
	}
	return res
}

func (s *Sandbox) credentials(a *Agent, base, home, tok string, env map[string]string) error {
	switch a.Backend {
	case "claude":
		env["ANTHROPIC_BASE_URL"] = base
		inside := filepath.Join(home, ".claude")
		if s.cfg.containerized() {
			inside = sandboxHome + "/.claude"
		}
		env["CLAUDE_CONFIG_DIR"] = inside
		settings := map[string]any{"apiKeyHelper": "echo " + tok}
		b, _ := json.Marshal(settings)
		if err := os.WriteFile(filepath.Join(home, ".claude", "settings.json"), b, 0o600); err != nil {
			return err
		}
		ob := []byte(`{"hasCompletedOnboarding":true}`)
		_ = os.WriteFile(filepath.Join(home, ".claude.json"), ob, 0o600)
		return os.WriteFile(filepath.Join(home, ".claude", ".claude.json"), ob, 0o600)
	case "codex":
		env["OPENAI_BASE_URL"] = base + "/v1"
		return os.WriteFile(filepath.Join(home, "hive-lite-token"), []byte(tok), 0o600)
	default:
		env["HIVE_LITE_BASE_URL"] = base
		return os.WriteFile(filepath.Join(home, "hive-lite-token"), []byte(tok), 0o600)
	}
}

func (s *Sandbox) own(path string) error {
	if s.cfg.Sandbox.Engine != "local" || s.cfg.Sandbox.UID == 0 {
		return nil
	}
	return filepath.WalkDir(path, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return lchown(p, int(s.cfg.Sandbox.UID), int(s.cfg.Sandbox.GID))
	})
}

type watchLauncher struct {
	s                *Sandbox
	g                *grant
	home             string
	lease            *targetLease
	readOnly         bool
	gate             http.Handler
	deps             []sandbox.Mount // downloaded dependencies, under home
	crux             string          // replaces the workspace's .crux as the writable one
	idleKill         atomic.Bool
	idleKillInFlight atomic.Int64
	notStarted       error
	foot             Footprint
}

// Run launches spec. Under a lease it notes the launch first and drops the note
// once the launch is known to be over: killing the podman client on a timeout,
// by the watchdog or at a cancel leaves the container running.
func (l *watchLauncher) Run(ctx context.Context, spec sandbox.LaunchSpec) (res sandbox.Result, err error) {
	// Before the daemon or a later agent reads the worktree again.
	defer func() { err = errors.Join(err, scrubWorktree(spec.Workspace)) }()
	// A local run's processes hold the lease's lock themselves.
	if l.lease == nil || !l.s.cfg.containerized() {
		return l.launch(ctx, spec)
	}
	if err := l.lease.use(spec.Name); err != nil {
		return sandbox.Result{}, err
	}
	res, err = l.launch(ctx, spec)
	over := err == nil
	if !over && l.s.cfg.Sandbox.Engine == "podman" {
		serr := l.s.stopLaunch(ctx, spec.Name)
		if over = serr == nil; !over {
			log.Printf("sandbox: %s stays taken: %v", l.lease.target, serr)
		}
	}
	if over {
		if ferr := l.lease.forget(spec.Name); ferr != nil {
			log.Printf("sandbox: %s: %v", l.lease.target, ferr)
		}
	}
	return res, err
}

func (l *watchLauncher) launch(ctx context.Context, spec sandbox.LaunchSpec) (sandbox.Result, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	l.notStarted = nil
	if l.g != nil && l.s.cfg.Sandbox.Engine == "kube" {
		l.g.hold()
	}
	if idle := time.Duration(l.s.cfg.Governor.IdleTimeoutSec) * time.Second; l.g != nil && idle > 0 {
		poll := l.s.idlePoll
		if poll <= 0 {
			poll = 5 * time.Second
		}
		go func() {
			t := time.NewTicker(poll)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					if l.g.idle() > idle {
						l.idleKillInFlight.Store(l.g.inFlight.Load())
						l.idleKill.Store(true)
						cancel()
						return
					}
				}
			}
		}()
	}
	if l.gate != nil {
		addr := strings.Replace(l.s.privateAddr(), ":", "/", 1)
		spec.Command = append([]string{"bash", "-c", privateScript, "hive-lite-private", addr}, spec.Command...)
	}
	if l.sampled(spec.Command) {
		command, done := l.sample(spec.Command)
		defer done()
		spec.Command = command
	}
	if l.s.cfg.Sandbox.Engine == "podman" {
		spec.ReadOnly = true
		spec.MemoryLimit = l.s.cfg.Sandbox.MemoryMB << 20
		spec.CPUs = l.s.cfg.Sandbox.CPUs
		if l.home != "" {
			spec.Mounts = append(spec.Mounts, sandbox.Mount{Source: l.home, Target: sandboxHome})
			spec.Mounts = append(spec.Mounts, sandbox.Mount{Source: filepath.Join(l.home, ".tmp"), Target: "/tmp"})
		}
		spec.Mounts = append(spec.Mounts, l.deps...)
		gd := gitCommonDir(spec.Workspace)
		if gd != "" {
			spec.Mounts = append(spec.Mounts, sandbox.Mount{Source: gd, Target: gd, ReadOnly: true, Shared: true})
		}
		in, err := l.s.cfg.mountedInputs(spec.Workspace)
		if err != nil {
			return sandbox.Result{}, err
		}
		if in != "" {
			spec.Mounts = append(spec.Mounts, sandbox.Mount{Source: in, Target: in, ReadOnly: true})
		}
		var caches []string
		if l.lease != nil {
			caches = l.lease.dirs()
		}
		if l.home != "" {
			if err := makeTmp(l.home, append(caches, gd, in)...); err != nil {
				return sandbox.Result{}, err
			}
		}
		// Each by itself, not cache_dir: the other target directories stay out.
		for _, d := range caches {
			spec.Mounts = append(spec.Mounts, sandbox.Mount{Source: d, Target: d, Shared: true})
		}
		if l.readOnly {
			spec.Mounts = append(spec.Mounts, sandbox.Mount{Source: spec.Workspace, Target: sandbox.DefaultWorkspaceMount, ReadOnly: true})
			spec = cruxDirOnly(spec)
			if l.crux != "" {
				spec.Workspace = l.crux
			}
		}
		if l.gate != nil {
			return l.private(ctx, spec)
		}
		return sandbox.PodmanLauncher{Binary: "podman"}.Run(ctx, spec)
	}
	if l.s.cfg.Sandbox.Engine == "kube" {
		lr, err := l.kubeLauncher(spec)
		if err != nil {
			return sandbox.Result{}, err
		}
		if l.s.tuneKube != nil {
			l.s.tuneKube(lr)
		}
		if l.g != nil {
			lr.Options.OnAgentStarted = l.g.started
		}
		if l.readOnly {
			spec = cruxDirOnly(spec)
		}
		res, err := lr.Run(ctx, spec)
		if fe := (*sandbox.FailError)(nil); errors.As(err, &fe) {
			l.notStarted = fe
		}
		return res, err
	}
	return l.local(ctx, spec)
}

func makeTmp(home string, dirs ...string) error {
	root, err := os.OpenRoot(home)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := root.Mkdir(".tmp", 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	if fi, err := root.Lstat(".tmp"); err != nil {
		return err
	} else if !fi.IsDir() {
		return errors.New("the run's .tmp is not a directory")
	}
	for _, d := range dirs {
		for in, at := range map[string]string{"/tmp/": ".tmp", sandboxHome + "/": "."} {
			if rel, ok := strings.CutPrefix(d, in); ok {
				if err := root.MkdirAll(filepath.Join(at, rel), 0o700); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func cruxDirOnly(spec sandbox.LaunchSpec) sandbox.LaunchSpec {
	spec.Workspace = filepath.Join(spec.Workspace, ".crux")
	spec.WorkspaceMount = sandbox.DefaultWorkspaceMount + "/.crux"
	spec.WorkDir = sandbox.DefaultWorkspaceMount
	return spec
}

func (l *watchLauncher) kubeLauncher(spec sandbox.LaunchSpec) (*kubejob.Launcher, error) {
	c := l.s.cfg
	k := c.Sandbox.Kube
	if k.Claim == "" {
		return nil, errors.New("sandbox.kube.claim is required with engine = \"kube\"")
	}
	o := kubejob.Options{
		WorkspaceClaim:      k.Claim,
		WorkspaceClaimMount: c.DataDir,
		ServiceAccount:      k.ServiceAccount,
		TTLSeconds:          600,
		PriorityClassName:   k.PriorityClass,
		PodLabels:           map[string]string{"app.kubernetes.io/part-of": "hive-lite", "app.kubernetes.io/component": "session"},
		Resources:           kubejob.Resources{Requests: map[string]string{"cpu": "500m", "memory": "1Gi"}, Limits: map[string]string{}},
	}
	if c.Sandbox.CPUs > 0 {
		o.Resources.Limits["cpu"] = strconv.FormatFloat(c.Sandbox.CPUs, 'f', -1, 64)
		if c.Sandbox.CPUs < 0.5 {
			o.Resources.Requests["cpu"] = o.Resources.Limits["cpu"]
		}
	}
	if c.Sandbox.MemoryMB > 0 {
		o.Resources.Limits["memory"] = fmt.Sprintf("%dMi", c.Sandbox.MemoryMB)
		if c.Sandbox.MemoryMB < 1024 {
			o.Resources.Requests["memory"] = o.Resources.Limits["memory"]
		}
	}
	if k.Node != "" {
		o.NodeSelector = map[string]string{"kubernetes.io/hostname": k.Node}
	}
	for _, key := range k.Tolerate {
		o.Tolerations = append(o.Tolerations, kubejob.Toleration{Key: key, Operator: "Exists"})
	}
	mount := func(path string, ro bool) error {
		for _, cl := range []struct{ claim, root string }{{k.Claim, c.DataDir}, {k.CacheClaim, c.Sandbox.CacheDir}} {
			if cl.claim == "" || cl.root == "" {
				continue
			}
			if rel, err := filepath.Rel(cl.root, path); err == nil && rel != ".." && !strings.HasPrefix(rel, "../") {
				o.ExtraVolumes = append(o.ExtraVolumes, kubejob.VolumeMount{Claim: cl.claim, MountPath: path, ReadOnly: ro, SubPath: rel})
				return nil
			}
		}
		return fmt.Errorf("%s is on neither sandbox.kube claim", path)
	}
	if l.home != "" {
		rel, err := filepath.Rel(c.DataDir, l.home)
		if err != nil || strings.HasPrefix(rel, "..") {
			return nil, fmt.Errorf("the run's HOME %s is not under data_dir", l.home)
		}
		o.ExtraVolumes = append(o.ExtraVolumes, kubejob.VolumeMount{Claim: k.Claim, MountPath: sandboxHome, SubPath: rel})
		if err := os.MkdirAll(filepath.Join(l.home, ".tmp"), 0o700); err != nil {
			return nil, err
		}
		o.ExtraVolumes = append(o.ExtraVolumes, kubejob.VolumeMount{Claim: k.Claim, MountPath: "/tmp", SubPath: filepath.Join(rel, ".tmp")})
	}
	if l.readOnly {
		rel, err := filepath.Rel(c.DataDir, spec.Workspace)
		if err != nil || strings.HasPrefix(rel, "..") {
			return nil, fmt.Errorf("the checkout %s is not under data_dir", spec.Workspace)
		}
		o.ExtraVolumes = append(o.ExtraVolumes, kubejob.VolumeMount{Claim: k.Claim, MountPath: sandbox.DefaultWorkspaceMount, ReadOnly: true, SubPath: rel})
	}
	if gd := gitCommonDir(spec.Workspace); gd != "" {
		if err := mount(gd, true); err != nil {
			return nil, err
		}
	}
	if in, err := c.mountedInputs(spec.Workspace); err != nil {
		return nil, err
	} else if in != "" {
		if err := mount(in, true); err != nil {
			return nil, err
		}
	}
	if l.lease != nil {
		for _, d := range l.lease.dirs() {
			if err := mount(d, false); err != nil {
				return nil, err
			}
		}
	}
	return &kubejob.Launcher{Options: o}, nil
}

func (l *watchLauncher) local(ctx context.Context, spec sandbox.LaunchSpec) (sandbox.Result, error) {
	cmd := exec.CommandContext(ctx, spec.Command[0], spec.Command[1:]...)
	cmd.Dir = spec.Workspace
	for k, v := range spec.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	if l.lease != nil {
		cmd.ExtraFiles = []*os.File{l.lease.lock}
	}
	var so, se bytes.Buffer
	cmd.Stdout, cmd.Stderr = &so, &se
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if u := l.s.cfg.Sandbox.UID; u != 0 {
		cmd.SysProcAttr.Credential = &syscall.Credential{Uid: u, Gid: l.s.cfg.Sandbox.GID}
	}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 10 * time.Second
	if spec.OnStarted != nil {
		spec.OnStarted()
	}
	err := cmd.Run()
	res := sandbox.Result{Stdout: so.String(), Stderr: se.String(), ExitCode: -1}
	if cmd.ProcessState != nil {
		res.ExitCode = cmd.ProcessState.ExitCode()
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ctx.Err() == nil {
		err = nil
	}
	return res, err
}

func transcriptTail(runDir string, step api.Step) string {
	if step.TranscriptPath == "" {
		return step.Reason
	}
	b, err := os.ReadFile(filepath.Join(runDir, filepath.FromSlash(step.TranscriptPath)))
	if err != nil {
		return step.Reason
	}
	return tail(string(b), 8000)
}

func pruneRuns(dataDir string) {
	dir := filepath.Join(dataDir, "runs")
	es, _ := os.ReadDir(dir)
	for _, e := range es {
		if fi, err := e.Info(); err == nil && time.Since(fi.ModTime()) > 7*24*time.Hour {
			_ = os.RemoveAll(filepath.Join(dir, e.Name()))
		}
	}
}

func facts(cfg *Config, dir string) string {
	b, err := os.ReadFile(filepath.Join(dir, cfg.Facts.Path))
	if err != nil {
		return ""
	}
	var out []string
	for _, ln := range strings.Split(string(b), "\n") {
		t := strings.TrimSpace(ln)
		if strings.HasPrefix(t, "- ") || strings.HasPrefix(t, "* ") {
			out = append(out, t)
			if len(out) == cfg.Facts.MaxItems {
				break
			}
		}
	}
	return strings.Join(out, "\n")
}

func (s *Sandbox) Reap(ctx context.Context) {
	s.pruneTargets(ctx)
	s.capCache(ctx)
	if s.cfg.Sandbox.Engine == "kube" {
		s.reapKube(ctx, &kubejob.Launcher{})
		return
	}
	if s.cfg.Sandbox.Engine != "podman" {
		return
	}
	out, err := exec.CommandContext(ctx, "podman", "ps", "-a", "--filter", "name=crux-step-", "--format", "json").Output()
	if err != nil {
		return
	}
	var cs []struct {
		Names   []string `json:"Names"`
		Created int64    `json:"Created"`
	}
	if json.Unmarshal(out, &cs) != nil {
		return
	}
	limit := time.Now().Add(-(2*s.cfg.runTimeout() + 10*time.Minute)).Unix()
	for _, c := range cs {
		if len(c.Names) == 0 || c.Created == 0 || c.Created > limit {
			continue
		}
		if err := exec.CommandContext(ctx, "podman", "rm", "-f", "-t", "5", c.Names[0]).Run(); err == nil {
			log.Printf("sandbox: removed %s, left running since %s", c.Names[0], time.Unix(c.Created, 0).UTC().Format(time.RFC3339))
		}
	}
}

func (s *Sandbox) reapKube(ctx context.Context, launcher *kubejob.Launcher) {
	swept, err := launcher.SweepOrphans(ctx, kubejob.SweepOptions{
		MaxAge: 2*s.cfg.runTimeout() + 10*time.Minute,
	})
	if err != nil {
		log.Printf("sandbox: Kubernetes Job reaper failed: %v", err)
	}
	for _, job := range swept {
		log.Printf("sandbox: removed Kubernetes Job %s, left running for %s (%s)", job.Name, job.Age.Round(time.Second), job.Reason)
	}
}

func (s *Sandbox) ReapLoop(ctx context.Context) {
	t := time.NewTicker(10 * time.Minute)
	defer t.Stop()
	for {
		s.Reap(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *Sandbox) Prewarm(ctx context.Context) {
	if s.cfg.Sandbox.Engine != "podman" {
		return
	}
	start := time.Now()
	out, err := exec.CommandContext(ctx, "podman", "run", "--rm", "--userns=keep-id", "--read-only",
		"--network=none", "--entrypoint", "true", s.cfg.Sandbox.Image).CombinedOutput()
	if err != nil {
		log.Printf("sandbox prewarm failed: %v: %s", err, tail(string(out), 300))
		return
	}
	log.Printf("sandbox prewarm: %s ready in %s", s.cfg.Sandbox.Image, time.Since(start).Round(time.Millisecond))
}

// cacheEnv points env at the shared caches and leases the caller a target
// directory, which it holds until it releases the lease. Without a cache_dir
// the lease is nil.
func (s *Sandbox) cacheEnv(ctx context.Context, repo string, env map[string]string) (*targetLease, error) {
	dir := s.cfg.Sandbox.CacheDir
	if dir == "" {
		return nil, nil
	}
	lease, err := s.leaseTarget(ctx, dir, repo)
	if err != nil {
		return nil, err
	}
	if err := s.makeCacheDirs(lease); err != nil {
		lease.release()
		return nil, err
	}
	env["RUSTUP_HOME"] = filepath.Join(dir, "rustup")
	env["CARGO_HOME"] = filepath.Join(dir, "cargo")
	env["CARGO_TARGET_DIR"] = lease.target
	env["GOMODCACHE"] = filepath.Join(dir, "gomod")
	env["GOCACHE"] = filepath.Join(dir, "gobuild")
	env["GOFLAGS"] = "-modcacherw"
	env["GOPATH"] = filepath.Join(dir, "gopath")
	return lease, nil
}

// makeCacheDirs makes what the lease's holder writes to. A new target directory
// is handed to the user that local runs are started as; only the directory
// itself, as walking a warm one on every lease would be slow.
func (s *Sandbox) makeCacheDirs(lease *targetLease) error {
	_, err := os.Lstat(lease.target)
	fresh := errors.Is(err, fs.ErrNotExist)
	for _, d := range lease.dirs() {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	if !fresh || s.cfg.Sandbox.Engine != "local" || s.cfg.Sandbox.UID == 0 {
		return nil
	}
	if err := lchown(lease.target, int(s.cfg.Sandbox.UID), int(s.cfg.Sandbox.GID)); err != nil {
		_ = os.Remove(lease.target) // so that the next lease tries again
		return err
	}
	return nil
}

func copyHomeFiles(a *Agent, home string) error {
	for _, hf := range a.HomeFiles {
		src, dst, _ := strings.Cut(hf, ":")
		b, err := os.ReadFile(expandHome(src))
		if err != nil {
			return fmt.Errorf("agent %s: home file: %w", a.Name, err)
		}
		to := filepath.Join(home, filepath.Clean(dst))
		if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(to, b, 0o600); err != nil {
			return err
		}
	}
	return nil
}

const schemaFile = "answer-schema.json"

func writeSchema(home string, schema json.RawMessage) error {
	return os.WriteFile(filepath.Join(home, schemaFile), schema, 0o644)
}

func gitCommonDir(dir string) string {
	gd, ok := pinnedGitDir(dir)
	if !ok {
		gd = readGitDir(dir)
	}
	if wt := filepath.Dir(gd); filepath.Base(wt) == "worktrees" {
		return filepath.Dir(wt)
	}
	return ""
}
