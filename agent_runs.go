package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"slices"
	"sort"
	"time"

	"github.com/hivecommons/hive/crux/api"
)

const sandboxEnv = `Your environment: a container with git, Rust (cargo, clippy, rustfmt; a
rust-toolchain.toml pin installs itself), gcc/clang, pkg-config with the GTK 4, libadwaita, GStreamer
and WebKitGTK headers, Go, Node, Python, just, headless LibreOffice (soffice), xvfb-run, ImageMagick
and poppler. Build caches are kept between runs, so cargo builds are usually incremental. No other
run builds in your CARGO_TARGET_DIR while yours lasts, so leave it as set; it may start cold. There is no
podman, KVM or GPU, and no CI artifacts but those an "Input files" section lists.
A build in a root or CARGO_HOME of your own sees all of the host's cores and none of the limits here:
set CARGO_BUILD_JOBS=4, CARGO_PROFILE_DEV_DEBUG=0 and CARGO_PROFILE_TEST_DEBUG=0 there, and build only
the packages you need. Twenty links at once do not fit in this container's memory and stall the host.
`

func (r *Roles) envNote() string {
	if !r.cfg.containerized() {
		return ""
	}
	return "\n" + sandboxEnv
}

func (r *Roles) runLimits() string {
	limit, idleNote := r.cfg.Governor.RunTimeoutSec, ""
	if idle := r.cfg.Governor.IdleTimeoutSec; idle > 0 && idle < limit {
		idleNote = fmt.Sprintf(", and as soon as it makes no model request for %s, as happens while one long command runs", inWords(idle))
		limit = min(limit, idle)
	}
	return fmt.Sprintf(`
## Run limits
hive-lite stops this run without warning after %s in total%s. Nothing that a stopped run did is published, so do not count on any of its work being kept. These limits come before any instruction to run a check until it passes.
- Keep every single command under %s: start any that may be long with `+"`timeout %d <command>`"+`.
- Keep the whole run under %s, with time left to finish the change and write the summary.
- When a suite is too long, run the part that matters: the one failing test or mutant, or the package you changed. Skip a step that cannot fit, and name it in the summary as what CI must confirm.
`, inWords(r.cfg.Governor.RunTimeoutSec), idleNote, inWords(limit), max(1, limit*4/5), inWords(r.cfg.Governor.RunTimeoutSec))
}

func inWords(sec int) string {
	n, unit := sec, "second"
	if sec%60 == 0 {
		n, unit = sec/60, "minute"
	}
	if n != 1 {
		unit += "s"
	}
	return fmt.Sprintf("%d %s", n, unit)
}

func (r *Roles) order(role string, names []string) []string {
	var main, spare []string
	for _, n := range names {
		a := r.cfg.Agents[n]
		if ok, _ := r.cfg.ready(a); !ok || r.cooling(n) {
			continue
		}
		if a.Fallback {
			spare = append(spare, n)
		} else {
			main = append(main, n)
		}
	}
	if len(main) == 0 {
		main = spare
	}
	if !slices.Contains(r.cfg.Roles.InOrder, role) {
		r.coolMu.Lock()
		sort.SliceStable(main, func(i, j int) bool { return r.used[main[i]].Before(r.used[main[j]]) })
		r.coolMu.Unlock()
	}
	full := map[string]bool{}
	for _, n := range main {
		full[n] = r.agentFull(r.cfg.Agents[n])
	}
	sort.SliceStable(main, func(i, j int) bool { return !full[main[i]] && full[main[j]] })
	return main
}

func (r *Roles) agentFull(a *Agent) bool {
	return a.MaxParallel > 0 && len(r.agentSlot(a)) >= a.MaxParallel
}

func (r *Roles) workerOrder(b *Bead) ([]string, error) {
	names := r.order("worker", r.cfg.Roles.Worker)
	if slices.Contains(r.cfg.Roles.InOrder, "worker") {
		return names, nil
	}
	last, err := r.lastWorkerRuns(b)
	if err != nil {
		return nil, err
	}
	hitLimit := func(n string) bool { return last[n].Status == api.StepTimeout || last[n].Watchdog }
	sort.SliceStable(names, func(i, j int) bool { return !hitLimit(names[i]) && hitLimit(names[j]) })
	if len(names) == 0 || slices.ContainsFunc(names, func(n string) bool { return !hitLimit(n) }) {
		return names, nil
	}
	// Every ready agent hit a run limit on b: a free fallback that did not goes
	// first. order gives the main agents only, so ask for the fallbacks alone.
	var fallbacks []string
	for _, n := range r.cfg.Roles.Worker {
		if r.cfg.Agents[n].Fallback && !slices.Contains(names, n) {
			fallbacks = append(fallbacks, n)
		}
	}
	fallbacks = slices.DeleteFunc(r.order("worker", fallbacks), func(n string) bool {
		return hitLimit(n) || r.agentFull(r.cfg.Agents[n])
	})
	return append(fallbacks, names...), nil
}

type AgentState struct {
	Name     string    `json:"name"`
	Roles    []string  `json:"roles"`
	State    string    `json:"state"`
	Until    time.Time `json:"cooling_until,omitzero"`
	LastUsed time.Time `json:"last_used,omitzero"`
	Fallback bool      `json:"fallback,omitempty"`
}

func (r *Roles) Agents() []AgentState {
	roles := map[string][]string{}
	for role, names := range map[string][]string{"worker": r.cfg.Roles.Worker, "reviewer": r.cfg.Roles.Reviewer, "decider": r.cfg.Roles.Decider,
		"triager": r.cfg.Roles.Triager, "scanner": r.cfg.Roles.Scanner, "security": r.cfg.Roles.Security, "plumber": r.cfg.Roles.Plumber} {
		for _, n := range names {
			roles[n] = append(roles[n], role)
		}
	}
	var out []AgentState
	for n, rs := range roles {
		a := r.cfg.Agents[n]
		if a == nil {
			continue
		}
		sort.Strings(rs)
		st := AgentState{Name: n, Roles: rs, State: "ready", Fallback: a.Fallback}
		if ok, why := r.cfg.ready(a); !ok {
			st.State = why
		}
		r.coolMu.Lock()
		st.LastUsed = r.used[n]
		if t := r.cool[n]; time.Now().Before(t) {
			st.State, st.Until = "cooling", t
		}
		r.coolMu.Unlock()
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func newRunID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return time.Now().UTC().Format("20060102-150405-") + hex.EncodeToString(b)
}

func (r *Roles) acquireAgentSlot(ctx context.Context, a *Agent) (func(), error) {
	if a.MaxParallel <= 0 {
		return func() {}, nil
	}
	slot := r.agentSlot(a)

	select {
	case slot <- struct{}{}:
		return func() { <-slot }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (r *Roles) agentSlot(a *Agent) chan struct{} {
	r.slotMu.Lock()
	defer r.slotMu.Unlock()
	if r.slots == nil {
		r.slots = make(map[string]chan struct{})
	}
	slot := r.slots[a.Name]
	if slot == nil {
		slot = make(chan struct{}, a.MaxParallel)
		r.slots[a.Name] = slot
	}
	return slot
}

func (r *Roles) tryAcquireAgentSlot(a *Agent) (func(), bool) {
	if a.MaxParallel <= 0 {
		return func() {}, true
	}
	slot := r.agentSlot(a)

	select {
	case slot <- struct{}{}:
		return func() { <-slot }, true
	default:
		return nil, false
	}
}

func (r *Roles) step(ctx context.Context, b *Bead, role string, a *Agent, dir, prompt string, schema json.RawMessage) (StepResult, string) {
	release, err := r.acquireAgentSlot(ctx, a)
	if err != nil {
		return StepResult{Err: err}, ""
	}
	defer release()
	return r.runStep(ctx, b, role, a, dir, prompt, schema)
}

func (r *Roles) tryStep(ctx context.Context, b *Bead, role string, a *Agent, dir, prompt string, schema json.RawMessage) (StepResult, string, bool) {
	release, ok := r.tryAcquireAgentSlot(a)
	if !ok {
		return StepResult{}, "", false
	}
	defer release()
	res, runID := r.runStep(ctx, b, role, a, dir, prompt, schema)
	return res, runID, true
}

func (r *Roles) noteUsed(name string) {
	r.coolMu.Lock()
	defer r.coolMu.Unlock()
	if r.used == nil {
		r.used = map[string]time.Time{}
	}
	r.used[name] = time.Now()
}

func (r *Roles) reviewStep(ctx context.Context, b *Bead, a *Agent, dir, prompt string, schema json.RawMessage) (StepResult, string) {
	release, err := r.acquireAgentSlot(ctx, a)
	if err != nil {
		return StepResult{Err: err}, ""
	}
	defer release()
	return r.record(ctx, b, "reviewer", a, dir, prompt, schema, runMode{readOnly: true})
}

func (r *Roles) runStep(ctx context.Context, b *Bead, role string, a *Agent, dir, prompt string, schema json.RawMessage) (StepResult, string) {
	return r.record(ctx, b, role, a, dir, prompt, schema, runMode{})
}

func (r *Roles) record(ctx context.Context, b *Bead, role string, a *Agent, dir, prompt string, schema json.RawMessage, m runMode) (StepResult, string) {
	retries := 0
	if role != "worker" {
		retries = 1
	}
	run := &Run{ID: newRunID(), Bead: b.ID, Role: role, Agent: a.Name, Private: m.private}
	// A private run tells of an undisclosed report, so nothing that the status
	// pages read may show it: not the agent's last use, not a footprint.
	if !m.private {
		r.noteUsed(a.Name)
	}
	if err := r.store.StartRun(run); err != nil {
		return StepResult{Err: err}, run.ID
	}
	if !m.private {
		defer r.noteUsed(a.Name)
	}
	res := r.sb.run(ctx, run.ID, b.Repo, a, dir, prompt, schema, retries, m)
	run.Cost, run.Status = res.Cost, res.Status
	run.TokIn, run.TokOut = res.Usage.InputTokens, res.Usage.OutputTokens
	run.TokCacheR, run.TokCacheW = res.Usage.CacheReadTokens, res.Usage.CacheCreationTokens
	if res.Err != nil {
		run.Exit, run.Detail = 1, res.Err.Error()
		if m.private {
			run.Detail = dash(res.Status)
		} else if !m.readOnly {
			run.Detail += " | " + tail(res.Out, 1200)
		}
		out := tail(res.Out, 4000) + " " + res.Err.Error()
		limited := quotaRE.MatchString(out)
		if m.private {
			out, limited = "", res.Limited
		}
		if !res.NotStarted && limited {
			until := r.limitHit(a.Name, limitReset(out, time.Now()), time.Now())
			r.store.SetCooling(a.Name, until)
			log.Printf("agent %s: usage limit, cooling until %s", a.Name, until.UTC().Format(time.RFC3339))
			res.Err = fmt.Errorf("%w: %w", errLimit, res.Err)
		} else if !m.private && !res.NotStarted && (res.Status == api.StepBackendError || res.Status == api.StepTimeout) {
			// A private run can fail for what is its own, such as its model
			// endpoint: that must not rest the agent for its other roles.
			r.noteBroken(a.Name, true)
		}
	} else {
		r.noteBroken(a.Name, false)
		r.limitOver(a.Name)
	}
	_ = r.store.FinishRun(run)
	if role == "worker" && (res.Status == api.StepSucceeded || res.Status == api.StepSchemaMismatch) {
		if err := r.store.dropUnfinished(b.ID); err != nil {
			log.Printf("%s: drop the edits of a stopped run: %v", b.ID, err)
		}
	}
	if m.private {
		return res, run.ID
	}
	if err := r.store.SaveFootprint(run.ID, res.Footprint); err != nil {
		log.Printf("run %s: footprint: %v", run.ID, err)
	}
	return res, run.ID
}
