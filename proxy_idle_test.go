package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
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
