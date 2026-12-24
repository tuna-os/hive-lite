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

type Proxy struct {
	cfg   *Config
	store *Store
	mu    sync.Mutex
	runs  map[string]*grant
}

type grant struct {
	runID, repo string
	prov        *Provider
	last        atomic.Int64
	inFlight    atomic.Int64
	starting    atomic.Bool
	private     bool
	limited     atomic.Bool
}

func newProxy(cfg *Config, store *Store) *Proxy {
	return &Proxy{cfg: cfg, store: store, runs: map[string]*grant{}}
}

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

func (g *grant) hold() { g.starting.Store(true) }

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
	g.started()
	if g.prov.Name != provName {
		deny(g.runID, g.repo, "run is not granted provider "+provName)
		return
	}
	if !canonical(path, r.URL.RawPath) {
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
		FlushInterval: -1,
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
