package main

import (
	"crypto/rand"
	"encoding/hex"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	pathpkg "path"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Proxy is the local policy proxy for model traffic (spec §7.3). A sandbox
// never holds a provider key: it gets a per-run token and a base URL pointing
// here. The proxy checks the token and the method/path allowlist, swaps in
// the real key held in the daemon's memory, records the call in audit_log and
// forwards. Every request also feeds the run's idle watchdog.
//
// Forge writes do not pass through here: sandboxes have no forge access at
// all; the daemon pushes and calls the forge after the run (forge.write
// audits those).
type Proxy struct {
	cfg   *Config
	store *Store
	mu    sync.Mutex
	runs  map[string]*grant
}

type grant struct {
	runID, repo string
	prov        *Provider
	last        atomic.Int64 // unix nanos of last traffic
	inFlight    atomic.Int64
	starting    atomic.Bool // the agent's container does not run yet
	private     bool        // log nothing that the agent or the vendor wrote
	limited     atomic.Bool // the vendor's last answer was a 429
}

func newProxy(cfg *Config, store *Store) *Proxy {
	return &Proxy{cfg: cfg, store: store, runs: map[string]*grant{}}
}

// Grant issues a run token for prov. revoke must be called when the run ends.
func (p *Proxy) Grant(runID, repo string, prov *Provider) (tok string, g *grant, revoke func()) {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	tok = "hl-run-" + hex.EncodeToString(b)
	g = &grant{runID: runID, repo: repo, prov: prov}
	g.last.Store(time.Now().UnixNano())
	p.mu.Lock()
	p.runs[tok] = g
	p.mu.Unlock()
	return tok, g, func() {
		p.mu.Lock()
		delete(p.runs, tok)
		p.mu.Unlock()
	}
}

// hold stops the idle clock until started: a kube session's pod may wait
// minutes for a node or an image, and no agent is silent in that time.
func (g *grant) hold() { g.starting.Store(true) }

// started runs the idle clock from now: the agent's container runs.
func (g *grant) started() {
	g.last.Store(time.Now().UnixNano())
	g.starting.Store(false)
}

func (g *grant) idle() time.Duration {
	if g.starting.Load() || g.inFlight.Load() > 0 {
		return 0
	}
	return time.Since(time.Unix(0, g.last.Load()))
}

// BaseURL is what a sandbox uses for prov.
func (p *Proxy) BaseURL(prov *Provider) string {
	_, port, _ := net.SplitHostPort(p.cfg.Proxy.Listen)
	return "http://" + p.cfg.Sandbox.ProxyHost + ":" + port + "/p/" + prov.Name
}

func runToken(r *http.Request) string {
	if k := r.Header.Get("X-Api-Key"); k != "" {
		return k
	}
	a := r.Header.Get("Authorization")
	if t, ok := strings.CutPrefix(a, "Bearer "); ok {
		return t
	}
	return ""
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	g := p.runs[runToken(r)]
	p.mu.Unlock()
	var provName, path string
	root := false
	if rest, ok := strings.CutPrefix(r.URL.Path, "/p/"); ok {
		provName, path, _ = strings.Cut(rest, "/")
		path = "/" + path
	} else if g != nil {
		// A client that resolves some paths against the host root (muse
		// fetches /muse-code/models there) still carries its run token:
		// the token names the provider. The allowlist still applies, and
		// the path goes to the upstream's host root, not under its path
		// (api.meta.ai serves the catalog at /muse-code/models, not /v1/...).
		provName, path, root = g.prov.Name, r.URL.Path, true
	} else {
		http.NotFound(w, r)
		return
	}
	deny := func(runID, repo, why string) {
		p.store.Audit(runID, r.Method, "/p/"+provName+path, repo, "DENY", why)
		http.Error(w, "hive-lite proxy: "+why, http.StatusForbidden)
	}
	if g == nil {
		deny("", "", "unknown or expired run token")
		return
	}
	g.started() // whoever holds the run's token is running
	if g.prov.Name != provName {
		deny(g.runID, g.repo, "run is not granted provider "+provName)
		return
	}
	if !canonical(path, r.URL.RawPath) {
		// tuna-os/hive-lite#1: /v1/messages/../../admin passed a prefix
		// allowlist and reached the upstream with the real key
		deny(g.runID, g.repo, "path is not canonical (.., ., //, or an encoded slash)")
		return
	}
	if !allowed(g.prov.Allow, r.Method, path) {
		deny(g.runID, g.repo, "not in allowlist")
		return
	}
	key := os.Getenv(g.prov.KeyEnv)
	if key == "" {
		deny(g.runID, g.repo, "provider key "+g.prov.KeyEnv+" is not set in the daemon")
		return
	}
	up, err := url.Parse(g.prov.Upstream)
	if err != nil {
		deny(g.runID, g.repo, "bad upstream")
		return
	}
	p.store.Audit(g.runID, r.Method, "/p/"+provName+path, g.repo, "ALLOW", "forwarded to "+up.Host)
	rp := &httputil.ReverseProxy{
		FlushInterval: -1, // stream SSE as it comes
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(up)
			pr.Out.URL.Path = strings.TrimRight(up.Path, "/") + path
			if root {
				pr.Out.URL.Path = path
			}
			pr.Out.URL.RawPath = ""
			pr.Out.Host = up.Host
			pr.Out.Header.Del("X-Api-Key")
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("X-Forwarded-For")
			switch g.prov.Auth {
			case "bearer":
				pr.Out.Header.Set("Authorization", "Bearer "+key)
			case "anthropic-oauth":
				pr.Out.Header.Set("Authorization", "Bearer "+key)
				beta := pr.Out.Header.Get("Anthropic-Beta")
				if !strings.Contains(beta, "oauth-2025-04-20") {
					if beta != "" {
						beta += ","
					}
					pr.Out.Header.Set("Anthropic-Beta", beta+"oauth-2025-04-20")
				}
			default:
				pr.Out.Header.Set("X-Api-Key", key)
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			g.last.Store(time.Now().UnixNano())
			g.limited.Store(resp.StatusCode == http.StatusTooManyRequests)
			resp.Body = activityReader{resp.Body, g}
			return nil
		},
	}
	if g.private {
		// an error may quote the request or the vendor's answer
		rp.ErrorLog = log.New(io.Discard, "", 0)
		rp.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, _ error) {
			log.Print(advisoryLog + "a model request of a private run failed: " + up.Host + " gave no valid answer")
			w.WriteHeader(http.StatusBadGateway)
		}
	}
	g.inFlight.Add(1)
	defer g.inFlight.Add(-1)
	rp.ServeHTTP(w, r)
}

// activityReader marks the run live while a long response streams.
type activityReader struct {
	io.ReadCloser
	g *grant
}

func (a activityReader) Read(b []byte) (int, error) {
	n, err := a.ReadCloser.Read(b)
	if n > 0 {
		a.g.last.Store(time.Now().UnixNano())
	}
	return n, err
}

// canonical: the path is what path.Clean makes of it (no "..", ".", or
// empty segments; one trailing slash allowed) and carries no encoded slash
// or dot, so the path the allowlist checks is the path the upstream serves.
func canonical(p, raw string) bool {
	if p == "" || p[0] != '/' {
		return false
	}
	if l := strings.ToLower(raw); strings.Contains(l, "%2f") || strings.Contains(l, "%2e") || strings.Contains(l, "%5c") {
		return false
	}
	q := p
	if len(q) > 1 {
		q = strings.TrimSuffix(q, "/")
	}
	return pathpkg.Clean(q) == q
}

func allowed(rules []string, method, path string) bool {
	for _, rule := range rules {
		m, prefix, ok := strings.Cut(rule, " ")
		if ok && (m == "*" || strings.EqualFold(m, method)) && strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}
