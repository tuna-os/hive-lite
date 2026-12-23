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
	"sync/atomic"
	"syscall"
	"time"

	"github.com/hivecommons/hive/crux/agentstep"
	"github.com/hivecommons/hive/crux/api"
	"github.com/hivecommons/hive/crux/kubejob"
	"github.com/hivecommons/hive/crux/sandbox"
)

// Sandbox runs one agent step (spec §5.1, §7.3, §7.5) through Crux's
// agentstep service, off the shelf: crux owns the per-CLI flags, the prompt
// file, result parsing, the schema-checked answer with a corrective retry,
// output scrubbing, the wall-clock deadline and the transcript. With engine
// podman the launcher is crux's PodmanLauncher (--cap-drop=all,
// no-new-privileges, keep-id userns, pids limit, credential env names never
// passed) with a read-only rootfs and the worktree as the only writable
// mount besides a per-run HOME. hive-lite adds the proxy grant and the idle
// watchdog.
type Sandbox struct {
	cfg   *Config
	proxy *Proxy

	tuneKube func(*kubejob.Launcher) // tests point the launcher at a fake API server
	idlePoll time.Duration           // how often the idle watchdog looks; 0 is 5s
}

const sandboxHome = "/home/lite"

var podmanHostEnv = []string{"PATH", "HOME", "USER", "XDG_RUNTIME_DIR", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "DBUS_SESSION_BUS_ADDRESS", "CONTAINER_HOST", "CONTAINERS_CONF", "CONTAINERS_STORAGE_CONF"}

type StepResult struct {
	Status string          // crux step status
	Answer json.RawMessage // schema-valid answer (status succeeded)
	Out    string          // transcript tail, scrubbed by crux
	Cost   float64
	Usage  api.StepUsage
	Idle   bool // killed by the idle watchdog
	// Footprint: the memory and CPU the run used (footprint.go); Samples is 0
	// when none was recorded.
	Footprint Footprint
	// NotStarted: the cluster never started the session's container
	// (waiting_for_node, job_never_started, job_start_stalled), so the run
	// says nothing about the agent.
	NotStarted bool
	// Limited: the vendor's last answer to the run, through the proxy, was a
	// 429. Unlike the transcript, no text the agent read can feign it.
	Limited bool
	Err     error
}

// watchdogMark starts the error, and so the stored detail, of a run the idle
// watchdog killed: its status is any backend failure's, backend_error.
const watchdogMark = "watchdog: "

// retries is crux's RetryOnMismatch: a corrective attempt reruns the whole
// agent, so the worker passes 0 (its product is the worktree, the JSON is
// only the PR text) and the reviewer 1 (its product is the verdict).
func (s *Sandbox) Run(ctx context.Context, runID, repo string, a *Agent, dir, prompt string, schema json.RawMessage, retries int) StepResult {
	return s.run(ctx, runID, repo, a, dir, prompt, schema, retries, runMode{})
}

// runMode is how a run differs from a worker's.
type runMode struct {
	readOnly bool // the checkout is mounted read-only
	// private: the prompt is undisclosed. What the run writes goes to a
	// directory of its own that is deleted with it, transcript included, and
	// the shared build cache, which other models' runs read, is not mounted.
	// Under podman it has no network but the model (private_run.go); on kube
	// it is refused, and engine local, which only tests use for it, has no
	// walls at all.
	private bool
}

// run is Run; m.readOnly mounts dir read-only in a container, all but .crux,
// where crux puts the prompt and answer files.
func (s *Sandbox) run(ctx context.Context, runID, repo string, a *Agent, dir, prompt string, schema json.RawMessage, retries int, m runMode) StepResult {
	if m.private && s.cfg.Sandbox.Engine == "kube" {
		return StepResult{Err: errors.New("a private run needs engine podman: a pod's log and network are the cluster's")}
	}
	if m.readOnly {
		// .crux is mounted writable: a link the repository put there would
		// mount its target
		if fi, err := os.Lstat(filepath.Join(dir, ".crux")); err == nil && !fi.IsDir() {
			return StepResult{Err: errors.New("the repository's .crux is not a directory")}
		}
	}
	home, runDir := filepath.Join(s.cfg.DataDir, "homes", runID), filepath.Join(s.cfg.DataDir, "runs", runID)
	if m.private {
		base, err := s.privateBase(runID)
		if err != nil {
			return StepResult{Err: err}
		}
		home, runDir = filepath.Join(base, "home"), filepath.Join(base, "run")
		defer func() { _ = removeTree(base) }() // a module cache in HOME is read-only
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
		// the worktree's objects belong to the daemon; let the agent read them
		"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "safe.directory", "GIT_CONFIG_VALUE_0": "*",
	}
	if s.cfg.Sandbox.Engine == "podman" {
		// crux hands env to podman by name (--env K), so podman itself runs
		// with these values: anything podman reads (PATH, HOME, XDG_*,
		// TMPDIR, CONTAINERS_*) must not be set here. The agent finds its
		// per-run config through CLAUDE_CONFIG_DIR instead.
		for _, k := range []string{"PATH", "HOME", "TMPDIR"} {
			delete(env, k)
		}
	}
	if s.cfg.Sandbox.Engine == "kube" {
		// a Job's env is literal: the daemon's PATH and TMPDIR would replace
		// the image's
		delete(env, "PATH")
		delete(env, "TMPDIR")
	}
	var cache string
	if !m.private {
		var err error
		if cache, err = s.cacheEnv(repo, env); err != nil {
			return StepResult{Err: err}
		}
	}
	for k, v := range a.Env {
		env[k] = v
	}
	// a CLI that finds its login under HOME (agy) is told where HOME is: under
	// podman, HOME itself cannot be passed (podman would read it)
	env["HIVE_LITE_HOME"] = homeIn
	walled := m.private && s.cfg.Sandbox.Engine == "podman"
	if walled { // the agent before may have left the report there, read-only
		if err := emptyDir(filepath.Join(dir, ".crux")); err != nil {
			return StepResult{Err: err}
		}
	}
	// crux writes the prompt under <workspace>/.crux; it must be readable by
	// the agent and must never be committed.
	if err := os.MkdirAll(filepath.Join(dir, ".crux", "steps"), 0o755); err != nil {
		return StepResult{Err: err}
	}
	if m.private { // crux makes the files in it group-readable
		if err := os.Chmod(filepath.Join(dir, ".crux"), 0o700); err != nil {
			return StepResult{Err: err}
		}
	}
	_ = s.own(filepath.Join(dir, ".crux"))
	defer func() { _ = removeTree(filepath.Join(dir, ".crux")) }()
	if walled { // before the run's token and the prompt exist
		if err := s.fetch(ctx, runID, dir, home, env); err != nil {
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
	l := &watchLauncher{s: s, g: g, home: home, cache: cache, readOnly: m.readOnly, gate: gate}
	host := agentstep.Host{
		Run: runID, RunDir: runDir, Workspace: dir, Env: env,
		Image: s.cfg.Sandbox.Image, Network: s.cfg.Sandbox.Network,
		// host vars podman itself needs; crux gives them to the podman
		// process only, never to the container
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
	// Prefer the backend's own cost figure (claude reports it, cache
	// included); else estimate from the price table, cache reads at 10%
	// and cache writes at 125% of the input price.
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
		// crux's step has only "command exited -1" for it
		res.Err = l.notStarted
	case step.Status == api.StepSucceeded || step.Status == api.StepSchemaMismatch:
	default:
		res.Err = fmt.Errorf("%s: %s", step.Status, step.Reason)
	}
	return res
}

// credentials wires a run token into the agent. claude reads it through an
// apiKeyHelper in the per-run HOME (crux never passes *TOKEN*/*KEY* env names
// into a container, and that is the point). Other backends get the base URL
// through the env names their provider expects. base is where the agent finds
// the proxy.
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
		// skip first-run onboarding (both the legacy and config-dir locations)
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

// own hands a path to the local-engine agent uid (podman keep-id needs nothing).
func (s *Sandbox) own(path string) error {
	if s.cfg.Sandbox.Engine != "local" || s.cfg.Sandbox.UID == 0 {
		return nil
	}
	return filepath.WalkDir(path, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return os.Lchown(p, int(s.cfg.Sandbox.UID), int(s.cfg.Sandbox.GID))
	})
}

// watchLauncher adapts crux's launch to the configured engine and runs the
// idle watchdog: polled every 5s, it kills a run whose model traffic (seen
// by the proxy) has been silent for idle_timeout_sec. On the kube engine the
// silence counts from the start of the agent's container, not of the Job:
// until then kubejob's schedule timeout and start grace bound the wait.
type watchLauncher struct {
	s                *Sandbox
	g                *grant
	home             string
	cache            string       // shared build cache, mounted at the same path
	readOnly         bool         // the workspace is mounted read-only
	gate             http.Handler // a private podman run: all it can reach
	idleKill         atomic.Bool
	idleKillInFlight atomic.Int64
	notStarted       error // why the last launch's container never started
	foot             Footprint
}

func (l *watchLauncher) Run(ctx context.Context, spec sandbox.LaunchSpec) (sandbox.Result, error) {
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
			// podman puts a tmpfs on a read-only container's /tmp, and what a
			// build writes there counts against memory_mb: 11 of 12 GB when
			// claude was OOM-killed (2026-12-21). Keep it on disk, in the
			// run's HOME, which is deleted with the run.
			spec.Mounts = append(spec.Mounts, sandbox.Mount{Source: filepath.Join(l.home, ".tmp"), Target: "/tmp"})
		}
		// A worktree's .git names its metadata in the repo's mirror by host
		// path; without the mirror git fails in the run ("not a git
		// repository") and the agent cannot log, diff or run checks. The
		// mirror goes in read-only at the same path: the agent reads history,
		// the daemon alone commits. Concurrent runs share it (:z).
		gd := gitCommonDir(spec.Workspace)
		if gd != "" {
			spec.Mounts = append(spec.Mounts, sandbox.Mount{Source: gd, Target: gd, ReadOnly: true, Shared: true})
		}
		if l.home != "" {
			if err := makeTmp(l.home, gd, l.cache); err != nil {
				return sandbox.Result{}, err
			}
		}
		// crux mounts VenvEntryDir read-write at the same path with the
		// shared SELinux label (:z), which is what a cache used by
		// concurrent runs needs; a plain Mount gets :Z, private to the
		// newest container, and would lock the others out mid-build.
		spec.VenvEntryDir = l.cache
		if l.readOnly {
			spec.Mounts = append(spec.Mounts, sandbox.Mount{Source: spec.Workspace, Target: sandbox.DefaultWorkspaceMount, ReadOnly: true})
			spec = cruxDirOnly(spec)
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
			spec = cruxDirOnly(spec) // kubeLauncher added the read-only checkout
		}
		res, err := lr.Run(ctx, spec)
		if fe := (*sandbox.FailError)(nil); errors.As(err, &fe) {
			l.notStarted = fe
		}
		return res, err
	}
	return l.local(ctx, spec)
}

// makeTmp makes a run's /tmp, .tmp in its HOME, and in these two the mount
// points of the given directories, which are mounted at their own paths.
// podman would make a missing one as the container's root, and the daemon could
// not delete it with the run. An agent may have had this HOME before (a
// corrective retry): a link it left is not followed out of HOME.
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

// cruxDirOnly narrows a launch's writable workspace to its .crux directory;
// the caller mounts the whole workspace read-only around it. The container
// runtime sorts mounts by path, so the inner one is mounted last.
func cruxDirOnly(spec sandbox.LaunchSpec) sandbox.LaunchSpec {
	spec.Workspace = filepath.Join(spec.Workspace, ".crux")
	spec.WorkspaceMount = sandbox.DefaultWorkspaceMount + "/.crux"
	spec.WorkDir = sandbox.DefaultWorkspaceMount
	return spec
}

// kubeLauncher is crux's Job launcher for one run. Every path the podman
// engine bind-mounts (the run's HOME, the repo's mirror, the build cache)
// lies on the spoke's data or cache claim, so each becomes a subPath mount
// of that claim at the same absolute path: the worktree's .git keeps
// naming its mirror, and caches keep their places.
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
	// cpus and memory_mb are ceilings a build may reach, not what a session
	// holds: reserving them let one 12Gi session fill a 16Gi quota.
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
		// HOME is a per-run directory; the agent sees it at sandboxHome
		rel, err := filepath.Rel(c.DataDir, l.home)
		if err != nil || strings.HasPrefix(rel, "..") {
			return nil, fmt.Errorf("the run's HOME %s is not under data_dir", l.home)
		}
		o.ExtraVolumes = append(o.ExtraVolumes, kubejob.VolumeMount{Claim: k.Claim, MountPath: sandboxHome, SubPath: rel})
		// Its own /tmp beside it, as with podman: agents build there, and 34 GB
		// per session went into the container layer on the node's system disk.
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
	if l.cache != "" {
		if err := mount(l.cache, false); err != nil {
			return nil, err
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
		err = nil // a non-zero exit is the backend's outcome, not a launch failure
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

// pruneRuns drops run transcripts older than a week.
func pruneRuns(dataDir string) {
	dir := filepath.Join(dataDir, "runs")
	es, _ := os.ReadDir(dir)
	for _, e := range es {
		if fi, err := e.Info(); err == nil && time.Since(fi.ModTime()) > 7*24*time.Hour {
			_ = os.RemoveAll(filepath.Join(dir, e.Name()))
		}
	}
}

// facts reads .hive/facts.md from the worktree: at most max_items bullets,
// injected verbatim (spec §8).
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

// Prewarm starts the runner image once so the first real run does not pay
// podman's keep-id layer remap (~26 s for a multi-GB image on first use).
// Reap removes hive-lite sandboxes older than any run can be: twice the
// run timeout plus 10 minutes. Stopping hive-lite (a deploy, a restart)
// does not stop the podman containers it started, and an agent left behind
// can spin for a day: 52 of them held ~27 of 32 cores on 2026-12-19
// (tuna-os/hive#378). Both spokes reaping is harmless.
func (s *Sandbox) Reap(ctx context.Context) {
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

// ReapLoop reaps at start and every 10 minutes.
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

// cacheEnv points the build tools at the shared cache: one rustup and cargo
// home for every run (a toolchain pin or a crate downloads once) and a target
// dir per repo (later runs build incrementally). Cargo and rustup take their
// own file locks, so concurrent runs are safe. It returns the directory to
// mount, or "" without a cache_dir.
func (s *Sandbox) cacheEnv(repo string, env map[string]string) (string, error) {
	dir := s.cfg.Sandbox.CacheDir
	if dir == "" {
		return "", nil
	}
	target := filepath.Join(dir, "target", strings.NewReplacer("/", "_").Replace(repo))
	for _, d := range []string{filepath.Join(dir, "rustup"), filepath.Join(dir, "cargo"), target, filepath.Join(dir, "gomod"), filepath.Join(dir, "gobuild"), filepath.Join(dir, "gopath")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return "", err
		}
	}
	env["RUSTUP_HOME"] = filepath.Join(dir, "rustup")
	env["CARGO_HOME"] = filepath.Join(dir, "cargo")
	env["CARGO_TARGET_DIR"] = target
	// Go's caches too: shared, out of the worktree, and writable so they
	// can be cleaned (a module cache left in a worktree blocked its removal)
	env["GOMODCACHE"] = filepath.Join(dir, "gomod")
	env["GOCACHE"] = filepath.Join(dir, "gobuild")
	env["GOFLAGS"] = "-modcacherw"
	// and GOPATH, or $HOME/go (the worktree, under podman) gets pkg/sumdb
	env["GOPATH"] = filepath.Join(dir, "gopath")
	return dir, nil
}

// copyHomeFiles puts an agent's own login files into the run's HOME, 0600.
// The copy dies with the run; a CLI's token refresh in the sandbox does not
// reach the host's copy, which the host CLI keeps fresh.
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

// schemaFile is where a process agent finds the answer's JSON schema under
// its private HOME (HIVE_LITE_SCHEMA): a CLI that can enforce a schema
// (codex exec --output-schema) answers with the right keys, not its own.
const schemaFile = "answer-schema.json"

func writeSchema(home string, schema json.RawMessage) error {
	return os.WriteFile(filepath.Join(home, schemaFile), schema, 0o644)
}

// gitCommonDir is the repository a linked worktree at dir belongs to (the
// mirror), read from its .git file; "" when dir is not a linked worktree.
func gitCommonDir(dir string) string {
	b, err := os.ReadFile(filepath.Join(dir, ".git"))
	if err != nil {
		return ""
	}
	gd, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "gitdir: ")
	if !ok || !filepath.IsAbs(gd) {
		return ""
	}
	// <common>/worktrees/<name>
	if wt := filepath.Dir(gd); filepath.Base(wt) == "worktrees" {
		return filepath.Dir(wt)
	}
	return ""
}
