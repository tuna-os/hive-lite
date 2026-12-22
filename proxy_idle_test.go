package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hivecommons/hive/crux/kubejob"
	"github.com/hivecommons/hive/crux/sandbox"
)

func TestProxyInFlightRequestDoesNotCountAsIdle(t *testing.T) {
	const idleTimeout = 25 * time.Millisecond
	releaseUpstream := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseUpstream) }) }
	upstreamStarted := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(upstreamStarted)
		<-releaseUpstream
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer func() {
		release()
		upstream.Close()
	}()

	r := newRig(t, "auto-merge", "REAL_KEY=secret")
	prov := &Provider{Name: "test", Upstream: upstream.URL, KeyEnv: "REAL_KEY", Allow: []string{"POST /v1/messages"}}
	tok, g, revoke := r.a.proxy.Grant("run1", "o/r", prov)
	defer revoke()
	proxy := httptest.NewServer(r.a.proxy)
	defer proxy.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, proxy.URL+"/p/test/v1/messages", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Api-Key", tok)
	responseDone := make(chan error, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			responseDone <- err
			return
		}
		defer resp.Body.Close()
		_, err = io.Copy(io.Discard, resp.Body)
		responseDone <- err
	}()

	select {
	case <-upstreamStarted:
	case <-time.After(time.Second):
		t.Fatal("proxy did not forward request")
	}
	time.Sleep(2 * idleTimeout)
	if got := g.idle(); got > idleTimeout {
		t.Fatalf("in-flight upstream request counted as idle for %s", got)
	}

	release()
	select {
	case err := <-responseDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("proxy response did not complete")
	}

	time.Sleep(2 * idleTimeout)
	if got := g.idle(); got <= idleTimeout {
		t.Fatalf("run without an in-flight request did not become idle: %s", got)
	}
}

// Pod lists a session's pod goes through on the kube engine.
const (
	podUnschedulable = `{"items":[{"metadata":{"name":"p"},"spec":{},"status":{"phase":"Pending","conditions":[{"type":"PodScheduled","status":"False","reason":"Unschedulable","message":"0/3 nodes are available: 3 Insufficient cpu."}]}}]}`
	// The pod's sandbox is up, so PodReadyToStartContainers is True, but the
	// kubelet is still pulling the runner image: no agent runs yet.
	podPulling = `{"items":[{"metadata":{"name":"p"},"spec":{"nodeName":"n1"},"status":{"phase":"Pending","conditions":[{"type":"PodScheduled","status":"True"},{"type":"PodReadyToStartContainers","status":"True"}],"containerStatuses":[{"name":"kick","state":{"waiting":{"reason":"ContainerCreating"}}}]}}]}`
	podRunning = `{"items":[{"metadata":{"name":"p"},"spec":{"nodeName":"n1"},"status":{"phase":"Running","conditions":[{"type":"PodScheduled","status":"True"},{"type":"PodReadyToStartContainers","status":"True"}],"containerStatuses":[{"name":"kick","state":{"running":{}}}]}}]}`
)

// fakeKube is an API server with one unfinished Job, whose pod is what pods
// says it is.
type fakeKube struct {
	pods          atomic.Value // the pod list served, a string
	jobs, deletes atomic.Int64
}

func newFakeKube(t *testing.T, sb *Sandbox, pods string) *fakeKube {
	t.Helper()
	f := &fakeKube{}
	f.pods.Store(pods)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/jobs"):
			f.jobs.Add(1)
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{}`)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/jobs/"):
			_, _ = io.WriteString(w, `{"status":{"active":1}}`)
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/jobs/"):
			f.deletes.Add(1)
			_, _ = io.WriteString(w, `{}`)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pods"):
			_, _ = io.WriteString(w, f.pods.Load().(string))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/events"):
			_, _ = io.WriteString(w, `{"items":[]}`)
		default: // pod logs, service accounts
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	sb.cfg.Sandbox.Engine, sb.cfg.Sandbox.Image, sb.cfg.Sandbox.Kube.Claim = "kube", "runner:x", "data"
	sb.idlePoll = 10 * time.Millisecond
	sb.tuneKube = func(l *kubejob.Launcher) {
		l.APIServer, l.Namespace, l.HTTPClient = srv.URL, "hive-lite", srv.Client()
		l.Options.PollInterval = 10 * time.Millisecond
	}
	return f
}

// A session's pod may wait for a node or an image longer than
// idle_timeout_sec: no agent runs yet, so that is not silence. Once the
// agent's container runs, silence kills the run as on the other engines.
func TestWatchLauncherIdleClockStartsWithTheAgent(t *testing.T) {
	for name, waiting := range map[string]string{"unschedulable": podUnschedulable, "pulling the image": podPulling} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			const idle = time.Second
			cfg := &Config{DataDir: t.TempDir()}
			cfg.Governor.IdleTimeoutSec = 1
			sb := &Sandbox{cfg: cfg}
			kube := newFakeKube(t, sb, waiting)
			_, g, revoke := newProxy(cfg, nil).Grant("run1", "o/r", &Provider{Name: "test"})
			defer revoke()
			l := &watchLauncher{s: sb, g: g}
			done := make(chan error, 1)
			go func() {
				_, err := l.Run(context.Background(), sandbox.LaunchSpec{Name: "s", Image: "runner:x", Workspace: filepath.Join(cfg.DataDir, "work", "x"), Command: []string{"agent"}})
				done <- err
			}()
			select {
			case err := <-done:
				t.Fatalf("run ended before its agent started (idleKill %v): %v", l.idleKill.Load(), err)
			case <-time.After(2 * idle):
			}
			if kube.jobs.Load() != 1 {
				t.Fatalf("Jobs created = %d, want 1", kube.jobs.Load())
			}

			started := time.Now()
			kube.pods.Store(podRunning)
			select {
			case <-done:
			case <-time.After(10 * idle):
				t.Fatal("a started agent that went silent was not killed")
			}
			if !l.idleKill.Load() {
				t.Fatal("the run ended, but not by the idle watchdog")
			}
			if d := time.Since(started); d < idle {
				t.Fatalf("killed %s after its agent started, before the idle timeout", d)
			}
			if kube.deletes.Load() == 0 {
				t.Fatal("the killed session's Job was left running")
			}
		})
	}
}

// The local engine's process starts with the launch, so its clock runs from there.
func TestWatchLauncherLocalSilenceIsKilled(t *testing.T) {
	cfg := &Config{DataDir: t.TempDir()}
	cfg.Sandbox.Engine, cfg.Governor.IdleTimeoutSec = "local", 1
	_, g, revoke := newProxy(cfg, nil).Grant("run1", "o/r", &Provider{Name: "test"})
	defer revoke()
	l := &watchLauncher{s: &Sandbox{cfg: cfg, idlePoll: 10 * time.Millisecond}, g: g}
	start := time.Now()
	_, _ = l.Run(context.Background(), sandbox.LaunchSpec{Workspace: t.TempDir(), Command: []string{"/bin/sleep", "20"}})
	if d := time.Since(start); !l.idleKill.Load() || d > 10*time.Second {
		t.Fatalf("silent local run: idleKill %v after %s", l.idleKill.Load(), d)
	}
}

// A session no node takes is the cluster's failure: it is reported by its own
// reason, no fallback agent queues for the same nodes, and nothing counts
// against the agent.
func TestSessionThatNeverStartedIsNotBlamedOnTheAgent(t *testing.T) {
	r := newRig(t, "auto-merge")
	other := *r.a.cfg.Agents["fake"]
	other.Name = "other"
	r.a.cfg.Agents["other"] = &other
	r.a.cfg.Roles.Worker = []string{"fake", "other"}
	kube := newFakeKube(t, r.a.roles.sb, podUnschedulable)
	tune := r.a.roles.sb.tuneKube
	r.a.roles.sb.tuneKube = func(l *kubejob.Launcher) {
		tune(l)
		l.Options.ScheduleTimeout = 50 * time.Millisecond
	}
	r.fk.issues[4] = &Issue{Number: 4, Title: "x", Body: "make a change", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	b := r.bead(t, 4)
	if !strings.Contains(b.LastError, "waiting_for_node") || !strings.Contains(b.LastError, "Insufficient cpu") {
		t.Errorf("LastError = %q, want waiting_for_node and the scheduler's message", b.LastError)
	}
	if n := kube.jobs.Load(); n != 1 {
		t.Errorf("Jobs created = %d, want 1: a fallback agent would wait for the same nodes", n)
	}
	if n := r.a.roles.broken["fake"]; n != 0 {
		t.Errorf("%d failures counted against the agent, want none", n)
	}
}
