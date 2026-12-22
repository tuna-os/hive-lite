package kubejob

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/hivecommons/hive/crux/sandbox"
)

// sandboxUpPod has its sandbox (PodReadyToStartContainers is True, set before
// the images are pulled) but its kick container has not started.
const sandboxUpPod = `{"items":[{"metadata":{"name":"hive-kick-deps-1-abcde"},"spec":{"nodeName":"node-a"},"status":{"phase":"Pending","conditions":[{"type":"PodScheduled","status":"True"},{"type":"PodReadyToStartContainers","status":"True"}],"containerStatuses":[{"name":"kick","state":{"waiting":{"reason":"ContainerCreating"}}}]}}]}`

// OnAgentStarted fires once, when the kick container runs: not when the Job
// is created (OnStarted), the pod is placed, or its sandbox is up.
func TestOnAgentStartedFiresWhenTheKickContainerRuns(t *testing.T) {
	api := newFakeAPI()
	api.statuses = []string{statusPending, statusPending, statusPending, statusPending, statusPending, statusPending, statusComplete}
	api.podLists = []string{unschedulablePod, sickPod, sandboxUpPod, runningPod}
	srv := httptest.NewServer(api.handler(t))
	defer srv.Close()
	var firedAt []int
	l := newLauncher(srv, Options{OnAgentStarted: func() {
		api.mu.Lock()
		defer api.mu.Unlock()
		firedAt = append(firedAt, api.podListGets)
	}})
	if _, err := l.Run(context.Background(), specFor(preflightWorkspace)); err != nil {
		t.Fatal(err)
	}
	if len(firedAt) != 1 || firedAt[0] != 4 {
		t.Fatalf("OnAgentStarted fired after pod reads %v, want once, after the 4th (running)", firedAt)
	}
}

// A caller that waits for the agent has the start grace cover all of that
// wait: a pod whose sandbox is up but whose container never starts fails by
// its own reason, not at the kick timeout.
func TestOnAgentStartedKeepsTheStartGraceUntilTheAgentRuns(t *testing.T) {
	for name, tc := range map[string]struct{ events, want string }{
		"silent":  {scheduledOnly, sandbox.FailReasonJobNeverStarted},
		"pulling": {pulling, sandbox.FailReasonJobStartStalled},
	} {
		t.Run(name, func(t *testing.T) {
			api := newFakeAPI()
			api.statuses = []string{statusPending}
			api.podLists = []string{sandboxUpPod}
			api.eventLists = []string{tc.events}
			srv := httptest.NewServer(api.handler(t))
			defer srv.Close()
			l := newLauncher(srv, Options{StartGrace: 2 * time.Minute, OnAgentStarted: func() { t.Error("no agent started") }})
			l.Breaker = NewNodeBreaker()
			l.Now = steppingClock()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, err := l.Run(ctx, specFor(preflightWorkspace))
			var fe *sandbox.FailError
			if !errors.As(err, &fe) || fe.Reason != tc.want {
				t.Fatalf("Run error = %v, want %s", err, tc.want)
			}
		})
	}
}
