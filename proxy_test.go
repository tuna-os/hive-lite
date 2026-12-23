package main

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestAgentSeesNoForgeCredentials(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.a.cfg.Agents["fake"].Cmd = []string{"sh", "-c", `cat >/dev/null; env > leaked.txt; cat .git >> leaked.txt 2>/dev/null; echo '{"summary":"x"}'`}
	r.a.cfg.DenyPaths = nil
	r.fk.issues[9] = &Issue{Number: 9, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	leaked := sh(t, r.remote, "git", "show", "hive-lite/9:leaked.txt")
	if strings.Contains(leaked, "t0k-forge") || strings.Contains(leaked, "FAKE_TOKEN") {
		t.Fatalf("agent saw forge credentials:\n%s", leaked)
	}
}

func TestProxySwapsKeyAndAudits(t *testing.T) {
	var gotKey, gotPath string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey, gotPath = r.Header.Get("X-Api-Key"), r.URL.Path
		io.WriteString(w, `{"ok":true}`)
	}))
	defer up.Close()
	r := newRig(t, "auto-merge", "REAL_KEY=sk-real")
	prov := &Provider{Name: "anthropic", Upstream: up.URL, KeyEnv: "REAL_KEY", Auth: "x-api-key", Allow: []string{"POST /v1/messages"}}
	px := httptest.NewServer(r.a.proxy)
	defer px.Close()
	r.a.store.Ensure("o/r", 1, "x", "u")
	r.a.store.StartRun(&Run{ID: "run1", Bead: "o/r#1", Role: "worker", Agent: "x"})
	tok, _, revoke := r.a.proxy.Grant("run1", "o/r", prov)
	call := func(method, path, key string) int {
		req, _ := http.NewRequest(method, px.URL+"/p/anthropic"+path, strings.NewReader("{}"))
		req.Header.Set("X-Api-Key", key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if c := call("POST", "/v1/messages", tok); c != 200 || gotKey != "sk-real" || gotPath != "/v1/messages" {
		t.Fatalf("forward: %d key=%q path=%q", c, gotKey, gotPath)
	}
	if c := call("POST", "/v1/files", tok); c != 403 {
		t.Fatalf("allowlist: %d", c)
	}
	root := func(path, key string) int {
		req, _ := http.NewRequest("POST", px.URL+path, strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if c := root("/v1/messages", tok); c != 200 || gotKey != "sk-real" {
		t.Fatalf("root path with a run token: %d key=%q", c, gotKey)
	}
	if c := root("/v1/files", tok); c != 403 {
		t.Fatalf("root path outside the allowlist: %d", c)
	}
	if c := root("/v1/messages", "hl-run-bogus"); c != 404 {
		t.Fatalf("root path without a run token: %d", c)
	}
	if c := call("POST", "/v1/messages", "hl-run-bogus"); c != 403 {
		t.Fatalf("bad token: %d", c)
	}
	revoke()
	if c := call("POST", "/v1/messages", tok); c != 403 {
		t.Fatalf("revoked token: %d", c)
	}
	rows, _ := r.a.store.AuditTail(10)
	var allow, deny int
	for _, a := range rows {
		if a.Decision == "ALLOW" {
			allow++
		} else {
			deny++
		}
	}
	if allow != 2 || deny != 4 {
		t.Fatalf("audit allow=%d deny=%d: %+v", allow, deny, rows)
	}
}

func TestAppJWT(t *testing.T) {
	k, _ := rsa.GenerateKey(rand.Reader, 2048)
	j, err := appJWT(42, k, time.Unix(1_000_000, 0))
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(j, ".")
	c, _ := base64.RawURLEncoding.DecodeString(parts[1])
	if len(parts) != 3 || !strings.Contains(string(c), `"iss":"42"`) {
		t.Fatalf("jwt %s", c)
	}
}

func TestProxyRootPathSkipsUpstreamPath(t *testing.T) {
	var gotPath string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		io.WriteString(w, `{}`)
	}))
	defer up.Close()
	r := newRig(t, "auto-merge", "META_KEY=mk")
	prov := &Provider{Name: "meta", Upstream: up.URL + "/v1", KeyEnv: "META_KEY", Auth: "bearer",
		Allow: []string{"GET /muse-code/models", "POST /responses"}}
	px := httptest.NewServer(r.a.proxy)
	defer px.Close()
	r.a.store.Ensure("o/r", 1, "x", "u")
	r.a.store.StartRun(&Run{ID: "run1", Bead: "o/r#1", Role: "worker", Agent: "x"})
	tok, _, revoke := r.a.proxy.Grant("run1", "o/r", prov)
	defer revoke()
	do := func(method, path string) {
		req, _ := http.NewRequest(method, px.URL+path, strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("%s %s: %d", method, path, resp.StatusCode)
		}
	}
	do("GET", "/muse-code/models")
	if gotPath != "/muse-code/models" {
		t.Fatalf("root path forwarded to %q, want /muse-code/models", gotPath)
	}
	do("POST", "/p/meta/responses")
	if gotPath != "/v1/responses" {
		t.Fatalf("base-URL path forwarded to %q, want /v1/responses", gotPath)
	}
}

func TestProxyRefusesPathTraversal(t *testing.T) {
	hits := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		io.WriteString(w, `{}`)
	}))
	defer up.Close()
	r := newRig(t, "auto-merge", "X_KEY=k")
	prov := &Provider{Name: "x", Upstream: up.URL, KeyEnv: "X_KEY", Auth: "bearer", Allow: []string{"POST /v1/messages"}}
	px := httptest.NewServer(r.a.proxy)
	defer px.Close()
	r.a.store.Ensure("o/r", 1, "x", "u")
	r.a.store.StartRun(&Run{ID: "run1", Bead: "o/r#1", Role: "worker", Agent: "x"})
	tok, _, revoke := r.a.proxy.Grant("run1", "o/r", prov)
	defer revoke()
	status := func(path string) int {
		req, _ := http.NewRequest("POST", px.URL+path, strings.NewReader("{}"))
		req.URL.Opaque = path
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	for _, p := range []string{
		"/p/x/v1/messages/../../admin/keys",
		"/p/x/v1/messages/..%2f..%2fadmin",
		"/p/x/v1/messages%2F..%2F..%2Fadmin",
		"/p/x/v1/messages/./../admin",
		"/p/x/v1//messages",
		"/p/x/v1/messages/..",
	} {
		if s := status(p); s != http.StatusForbidden {
			t.Errorf("%s: %d, want 403", p, s)
		}
	}
	if hits != 0 {
		t.Fatalf("%d traversal requests reached the upstream", hits)
	}
	if s := status("/p/x/v1/messages"); s != 200 || hits != 1 {
		t.Fatalf("the allowed path: %d, hits %d", s, hits)
	}
}
