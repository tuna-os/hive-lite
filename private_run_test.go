package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
)

// fakePrivatePodman stands in for podman: it keeps every command line, runs the
// container's command on the host with the run's HOME and checkout, and enters
// no namespace. What podman and the kernel do with --network=none is theirs.
const fakePrivatePodman = `#!/bin/bash
printf '%s\n' "$*" >> "$FAKE_LOG/calls"
case $1 in
run)
  while [ $# -gt 0 ] && [ "$1" != runner:x ]; do
    case $1 in
    --name) name=$2;;
    *:/home/lite:Z) home=${1%%:*};;
    *:/workspace/.crux:Z) ws=${1%%/.crux:*};;
    esac
    shift
  done
  shift
  case $name in
  *-fetch) grep -rl -e hl-run- -e canary "$home" "$ws/.crux" > "$FAKE_LOG/early"; exit ${FETCH_EXIT:-0};;
  esac
  cd "$ws" || exit 9
  export HIVE_LITE_HOME=$home CLAUDE_CONFIG_DIR=$home/.claude
  exec "$@";;
inspect) echo "true $$";;
unshare) [ -z "$NO_UNSHARE" ] || { echo "no user namespace" >&2; exit 1; }; shift; exec "$@";;
esac
`

// privateRig is an advisory rig on engine podman, whose allowed agent is
// claude behind a provider that upstream plays.
type privateRig struct {
	*advisoryRig
	log      string // what the fakes wrote
	mu       sync.Mutex
	upstream []string
	during   func() // called while the agent runs
	code     int    // the vendor's answer, if not 200
}

func (r *privateRig) read(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(r.log, name))
	if err != nil {
		t.Fatalf("%v\n%s", err, r.logs)
	}
	return string(b)
}

func newPrivateRig(t *testing.T) *privateRig {
	t.Helper()
	r := &privateRig{advisoryRig: newAdvisoryRig(t, "", ""), log: t.TempDir()}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		b, _ := io.ReadAll(q.Body)
		r.mu.Lock()
		r.upstream = append(r.upstream, q.Method+" "+q.URL.Path+" "+q.Header.Get("X-Api-Key")+" "+string(b))
		r.mu.Unlock()
		if r.during != nil {
			r.during()
		}
		if r.code != 0 {
			w.WriteHeader(r.code)
		}
	}))
	t.Cleanup(up.Close)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c := r.a.cfg
	c.Proxy.Listen = ln.Addr().String() // a free port for the one inside
	ln.Close()
	c.Sandbox.Engine, c.Sandbox.Image, c.Sandbox.Network, c.Sandbox.NoFootprint = "podman", "runner:x", "pasta", true
	c.Providers = map[string]*Provider{"p": {Name: "p", Upstream: up.URL, KeyEnv: "REAL_KEY", Auth: "x-api-key", Allow: []string{"* /"}}}
	c.Agents["allowed"] = &Agent{Name: "allowed", Backend: "claude", Provider: "p", Model: "m-1"}

	bin := t.TempDir()
	result, _ := json.Marshal(map[string]any{"type": "result", "subtype": "success", "result": advReproduced})
	for name, text := range map[string]string{
		"podman":  fakePrivatePodman,
		"nsenter": "#!/bin/sh\nshift 2\nexec \"$@\"\n",
		"claude": `#!/bin/bash
tok=$(sed 's/.*echo \(hl-run-[0-9a-f]*\).*/\1/' "$CLAUDE_CONFIG_DIR/settings.json")
echo "$ANTHROPIC_BASE_URL" > "$FAKE_LOG/base"
[ -z "$AGENT_OPENS" ] || chmod -R a+rwX .crux "$HIVE_LITE_HOME"
call() { curl -s -o /dev/null -w '%{http_code}\n' -H "X-Api-Key: $tok" "$@" >> "$FAKE_LOG/codes"; }
call "$ANTHROPIC_BASE_URL/v1/messages" -d '{"model":"m","tools":[{"type":"web_search_20250305","name":"web_search"},{"name":"Bash","input_schema":{}}]}'
call "$ANTHROPIC_BASE_URL/v1/files" -d 'canary-agent'
call "$ANTHROPIC_BASE_URL/v1/models/canary-agent"
tok=none; call "$ANTHROPIC_BASE_URL/canary-agent"
cat > "$FAKE_LOG/prompt"
cat "$FAKE_LOG/result"
`} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(text), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(r.log, "result"), result, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("REAL_KEY", "k-real")
	t.Setenv("FAKE_LOG", r.log)
	// podman gets few of the daemon's variables; the fakes need these
	old := podmanHostEnv
	podmanHostEnv = append([]string{"FAKE_LOG", "FETCH_EXIT", "NO_UNSHARE", "AGENT_OPENS"}, old...)
	t.Cleanup(func() { podmanHostEnv = old })
	return r
}

// The container that holds an undisclosed report has no network and no
// container log. Only a filtered model endpoint is on its loopback, and what a
// build needs is fetched before the report is there.
func TestPrivateRunHasNoWayOutButTheModel(t *testing.T) {
	r := newPrivateRig(t)
	r.t.Tick(context.Background())
	if len(r.patches) != 1 {
		t.Fatalf("patches: %v\n%s", r.patches, r.logs)
	}
	calls := r.read(t, "calls")
	var runs []string
	for _, c := range strings.Split(calls, "\n") {
		if strings.HasPrefix(c, "run ") {
			runs = append(runs, c)
		}
	}
	if len(runs) != 2 {
		t.Fatalf("want a fetch and an agent container:\n%s", calls)
	}
	if !strings.Contains(runs[0], "--network=pasta ") || strings.Index(calls, "go mod download") > strings.Index(calls, runs[1]) || !strings.Contains(calls, "go mod download") {
		t.Errorf("the fetch: %s", runs[0])
	}
	if s := r.read(t, "early"); s != "" {
		t.Errorf("the container with a network could read %s", s)
	}
	if !strings.Contains(calls, "rm --force --ignore ") || strings.Index(calls, "rm --force --ignore ") > strings.Index(calls, runs[1]) {
		t.Errorf("the fetch container may still run beside the agent:\n%s", calls)
	}
	for _, want := range []string{"--network=none ", "--log-driver=none "} {
		if !strings.Contains(runs[1], want) {
			t.Errorf("the agent's container lacks %s: %s", want, runs[1])
		}
	}
	if strings.Contains(calls, "canary") {
		t.Errorf("a command line holds the report:\n%s", calls)
	}
	if !strings.Contains(r.read(t, "prompt"), canaryReport) || !strings.HasPrefix(r.read(t, "base"), "http://127.0.0.1:") {
		t.Errorf("the agent's input: base %s", r.read(t, "base"))
	}
	if got := r.read(t, "codes"); got != "200\n403\n403\n403\n" {
		t.Errorf("codes: %q", got)
	}
	if len(r.upstream) != 1 || !strings.HasPrefix(r.upstream[0], "POST /v1/messages k-real ") ||
		strings.Contains(r.upstream[0], "web_search") || !strings.Contains(r.upstream[0], `"Bash"`) {
		t.Errorf("the vendor got %q", r.upstream)
	}
	r.contained(t) // the audit log too: no path the agent chose
}

// While an agent works on a report, no other user of the host can read it, even
// with a data_dir that was made open before and an agent that opens its files.
func TestPrivateRunIsClosedToOtherUsers(t *testing.T) {
	for name, opens := range map[string]string{"as written": "", "the agent opens it": "1"} {
		t.Run(name, func(t *testing.T) {
			r := newPrivateRig(t)
			t.Setenv("AGENT_OPENS", opens)
			old := syscall.Umask(0)
			t.Cleanup(func() { syscall.Umask(old) })
			data := r.a.cfg.DataDir
			for _, d := range []string{data, filepath.Join(data, "work"), filepath.Join(data, advisoryRunsDir)} {
				if err := os.MkdirAll(d, 0o777); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(d, 0o777); err != nil {
					t.Fatal(err)
				}
			}
			found := 0
			r.during = func() {
				var walk func(dir string, open bool)
				walk = func(dir string, open bool) {
					es, err := os.ReadDir(dir)
					if err != nil {
						t.Errorf("%v", err)
					}
					for _, e := range es {
						p := filepath.Join(dir, e.Name())
						fi, err := e.Info()
						if err != nil {
							continue // a temporary file of the database
						}
						if opens == "" && e.Name() == ".crux" && fi.Mode().Perm()&0o077 != 0 {
							t.Errorf("%s has mode %v", p, fi.Mode())
						}
						if e.IsDir() {
							walk(p, open && fi.Mode().Perm()&0o011 != 0)
						} else if b, _ := os.ReadFile(p); fi.Mode().IsRegular() && strings.Contains(string(b), canaryReport) {
							found++
							if open && fi.Mode().Perm()&0o044 != 0 {
								t.Errorf("other users can read %s", p)
							}
						}
					}
				}
				walk(data, true)
			}
			r.t.Tick(context.Background())
			if found == 0 || len(r.patches) != 1 {
				t.Errorf("%d copies of the report seen, patches %v\n%s", found, r.patches, r.logs)
			}
		})
	}
}

// Without the endpoint, or with a fetch container that may still run, nothing
// is tried with another network.
func TestPrivateRunFailsClosed(t *testing.T) {
	t.Run("no endpoint", func(t *testing.T) {
		r := newPrivateRig(t)
		t.Setenv("NO_UNSHARE", "1")
		t.Setenv("PATH", os.Getenv("PATH"))
		if os.Geteuid() == 0 {
			t.Skip("root enters the namespace without podman unshare")
		}
		r.t.Tick(context.Background())
		if st := r.state(t); st.State != advRetry || len(r.patches) != 0 || !strings.Contains(r.logs.String(), "no model endpoint") {
			t.Errorf("%+v\n%s", st, r.logs)
		}
		if n := strings.Count(r.read(t, "calls"), "rm --force --ignore "); n != 2 {
			t.Errorf("%d removals, want the fetch's and the agent's", n)
		}
		r.contained(t)
	})
	t.Run("kube", func(t *testing.T) {
		r := newPrivateRig(t)
		r.a.cfg.Sandbox.Engine = "kube"
		res := r.a.roles.sb.run(context.Background(), "r1", "o/r", r.a.cfg.Agents["allowed"], t.TempDir(), canaryReport, nil, 0, runMode{private: true})
		if res.Err == nil || !strings.Contains(res.Err.Error(), "podman") {
			t.Errorf("%+v", res)
		}
	})
	t.Run("fetch fails", func(t *testing.T) { // the agent says what is missing
		r := newPrivateRig(t)
		t.Setenv("FETCH_EXIT", "1")
		r.t.Tick(context.Background())
		if len(r.patches) != 1 {
			t.Errorf("%s", r.logs)
		}
	})
}

// Only the vendor's own answer says that a private run hit a usage limit. An
// agent that fails while it quotes a report about, say, a rate limit has used up
// a try: else that report would run for ever, and rest the agent for all work.
func TestPrivateRunLimitIsTheVendorsWord(t *testing.T) {
	const quoted = `{"type":"result","subtype":"error","is_error":true,"result":"canary-report: the rate limit can be bypassed, usage limit reached, resets in 5d"}`
	for name, tc := range map[string]struct {
		result string
		code   int
		state  string
		tries  int
	}{
		"the report's words": {quoted, 0, advRetry, 1},
		"another error":      {quoted, 500, advRetry, 1},
		"the vendor's limit": {`{"type":"result","subtype":"error","is_error":true,"result":"no"}`, 429, advWaiting, 0},
	} {
		t.Run(name, func(t *testing.T) {
			r := newPrivateRig(t)
			r.code = tc.code
			if err := os.WriteFile(filepath.Join(r.log, "result"), []byte(tc.result), 0o600); err != nil {
				t.Fatal(err)
			}
			r.t.Tick(context.Background())
			if st := r.state(t); st.State != tc.state || st.Tries != tc.tries {
				t.Errorf("%+v\n%s", st, r.logs)
			}
			if got := r.a.roles.cooling("allowed"); got != (tc.state == advWaiting) {
				t.Errorf("the agent rests: %v", got)
			}
			r.contained(t)
		})
	}
}

// A model vendor also searches, fetches URLs and calls MCP servers when asked:
// a private run gets none of it.
func TestPrivateGateFiltersRequests(t *testing.T) {
	var got string
	h := privateGate(http.HandlerFunc(func(_ http.ResponseWriter, q *http.Request) {
		b, _ := io.ReadAll(q.Body)
		got = string(b)
		if q.ContentLength != int64(len(b)) {
			t.Errorf("length %d of %d", q.ContentLength, len(b))
		}
	}), "tok", "p")
	send := func(method, path, body string, header ...string) int {
		got = ""
		q := httptest.NewRequest(method, path, strings.NewReader(body))
		q.Header.Set("Authorization", "Bearer tok")
		for i := 0; i < len(header); i += 2 {
			q.Header.Set(header[i], header[i+1])
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, q)
		return w.Code
	}
	for in, want := range map[string]string{
		`{"max_tokens":12345678901234567890,"stream":true}`: `{"max_tokens":12345678901234567890,"stream":true}`,
		`{"tools":[{"type":"web_search"},{"type":"web_fetch_20250910"},{"type":"mcp","server_url":"https://x"},{"type":"code_execution_20250825"},{"type":"shell"},{"type":"new"},{"type":7},8,{"type":"function","name":"f"},{"type":"bash_20250124"},{"type":"custom","name":"c"}]}`: `{"tools":[{"name":"f","type":"function"},{"type":"bash_20250124"},{"name":"c","type":"custom"}]}`,
		`{"input":[{"type":"tool_search_output","tools":[{"type":"mcp"}]}]}`:                        `{"input":[{"tools":[],"type":"tool_search_output"}]}`,
		`{"mcp_servers":[{"type":"url","url":"https://x"}],"web_search_options":{},"model":"m"}`:    `{"model":"m"}`,
		`{"tools":[{"name":"f","input_schema":{"properties":{"image_url":{"type":"string"}}}}]}`:    `{"tools":[{"input_schema":{"properties":{"image_url":{"type":"string"}}},"name":"f"}]}`,
		`{"messages":[{"content":[{"type":"tool_use","input":{"type":"url","url":"https://x"}}]}]}`: `{"messages":[{"content":[{"input":{"type":"url","url":"https://x"},"type":"tool_use"}]}]}`,
		`{"input":[{"type":"input_image","image_url":"data:image/png;base64,AA"}]}`:                 `{"input":[{"image_url":"data:image/png;base64,AA","type":"input_image"}]}`,
	} {
		if code := send("POST", "/p/p/v1/messages?beta=true", in); code != 200 || got != want {
			t.Errorf("%s\n got %d %s\nwant %s", in, code, got, want)
		}
	}
	for name, body := range map[string]string{
		"anthropic image":    `{"messages":[{"content":[{"type":"image","source":{"type":"url","url":"https://x/secret"}}]}]}`,
		"in a tool result":   `{"messages":[{"content":[{"type":"tool_result","content":[{"type":"document","source":{"type":"url","url":"https://x"}}]}]}]}`,
		"openai image":       `{"input":[{"content":[{"type":"input_image","image_url":"https://x"}]}]}`,
		"openai chat image":  `{"messages":[{"content":[{"type":"image_url","image_url":{"url":"https://x"}}]}]}`,
		"openai file":        `{"input":[{"content":[{"type":"input_file","file_url":"https://x"}]}]}`,
		"a repeated key":     `{"input":"a","input":[{"file_url":"https://x"}]}`,
		"not an object":      `[]`,
		"not JSON":           `secret`,
		"more than one body": `{} {"input":[{"file_url":"https://x"}]}`,
	} {
		if code := send("POST", "/p/p/v1/responses", body); code != 403 && code != 400 || got != "" {
			t.Errorf("%s: %d, forwarded %s", name, code, got)
		}
	}
	for _, c := range [][]string{
		{"POST", "/p/p/v1/messages/batches"}, {"POST", "/p/p/v1/files"}, {"GET", "/p/p/v1/messages"}, {"GET", "/p/p/v1/models/secret"},
		{"SECRET", "/p/p/v1/messages"}, {"POST", "/p/other/v1/messages"}, {"POST", "/v1/messages"}, {"HEAD", "/"},
		{"POST", "/p/p/v1/messages", "Authorization", "Bearer other"}, {"POST", "/p/p/v1/messages", "Content-Encoding", "zstd"},
		{"POST", "/p/p/v1/messages", "Upgrade", "websocket"},
	} {
		if code := send(c[0], c[1], `{"a":1}`, c[2:]...); code != 403 || got != "" {
			t.Errorf("%v: %d", c, code)
		}
	}
	if code := send("GET", "/p/p/v1/models", ""); code != 200 {
		t.Errorf("models: %d", code)
	}
}

// What the agent chose in a request, and what the vendor answered, stays out of
// the host's log and the audit log, when the vendor cannot be reached too.
func TestPrivateRunFailureLeaksNothing(t *testing.T) {
	for name, answer := range map[string]string{"closes": "", "not HTTP": "HTTP/1.1 canary-agent\r\n\r\n", "cut short": "HTTP/1.1 200 OK\r\nContent-Length: 99\r\n\r\nx"} {
		t.Run(name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			var mu sync.Mutex
			var got string
			go func() {
				for {
					c, err := ln.Accept()
					if err != nil {
						return
					}
					b := make([]byte, 64<<10)
					n, _ := c.Read(b)
					mu.Lock()
					got += string(b[:n])
					mu.Unlock()
					_, _ = io.WriteString(c, answer)
					c.Close()
				}
			}()
			r := newRig(t, "auto-merge")
			var logs bytes.Buffer
			log.SetOutput(&logs)
			t.Cleanup(func() { log.SetOutput(os.Stderr) })
			t.Setenv("REAL_KEY", "k-real")
			prov := &Provider{Name: "p", Upstream: "http://" + ln.Addr().String(), KeyEnv: "REAL_KEY", Auth: "x-api-key", Allow: []string{"* /"}}
			p := newProxy(r.a.cfg, r.a.store)
			tok, g, revoke := p.Grant("", "o/r", prov) // the ledger refuses a run it does not know
			defer revoke()
			g.private = true
			srv := httptest.NewUnstartedServer(privateGate(p, tok, "p"))
			srv.Config.ErrorLog = log.New(io.Discard, "", 0) // as serve does
			srv.Start()
			defer srv.Close()
			for _, target := range []string{"/p/p/v1/messages?canary-agent=canary-agent", "/p/p/v1/messages?beta=canary-agent", "/p/p/v1/messages?beta=true&x=canary-agent",
				"http://canary-agent:canary-agent@canary-agent/p/p/v1/messages?beta=true"} {
				c, err := net.Dial("tcp", srv.Listener.Addr().String())
				if err != nil {
					t.Fatal(err)
				}
				fmt.Fprintf(c, "POST %s HTTP/1.1\r\nHost: canary-agent\r\nX-Api-Key: %s\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{}", target, tok)
				_, _ = io.ReadAll(c)
				c.Close()
			}
			srv.Close()
			mu.Lock()
			defer mu.Unlock()
			if strings.Contains(got, "canary") || !strings.Contains(got, "POST /v1/messages?beta=true HTTP/1.1") {
				t.Errorf("the vendor got %q", got)
			}
			if strings.Contains(logs.String(), "canary") {
				t.Errorf("the log: %s", &logs)
			}
			if name != "cut short" && !strings.Contains(logs.String(), "a model request of a private run failed") {
				t.Errorf("the failure is not logged: %s", &logs)
			}
			var audit string
			if err := r.a.store.db.QueryRow(`SELECT group_concat(method || path || reason) FROM audit_log`).Scan(&audit); err != nil || strings.Contains(audit, "canary") {
				t.Errorf("the audit log: %v %s", err, audit)
			}
		})
	}
}

// What an agent left in the checkout, read-only or not, is gone before the
// next agent's fetch container, which has a network, mounts it.
func TestPrivateRunsShareNoFiles(t *testing.T) {
	dir := t.TempDir()
	crux := filepath.Join(dir, ".crux")
	if err := os.MkdirAll(filepath.Join(crux, "ro"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(crux, "ro", "x"), []byte("canary"), 0o444); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{filepath.Join(crux, "ro"), crux, dir} {
		if err := os.Chmod(d, 0o555); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = removeTree(dir) })
	if err := emptyDir(crux); err != nil {
		t.Fatal(err)
	}
	if es, err := os.ReadDir(crux); err != nil || len(es) != 0 {
		t.Errorf("%v %v", es, err)
	}
	if fi, err := os.Stat(crux); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("%v %v: open to others", fi.Mode(), err)
	}
	if err := emptyDir(filepath.Join(dir, "none")); err != nil {
		t.Error(err)
	}
}

// The fetch goes to every lockfile's directory, and one that fails stops
// neither the others nor the run.
func TestFetchScript(t *testing.T) {
	dir, bin, home := t.TempDir(), t.TempDir(), t.TempDir()
	for _, f := range []string{"a b/go.mod", "crate/Cargo.lock", "web/package.json", "web/package-lock.json", "web/node_modules/x/package-lock.json", ".crux/go.mod"} {
		if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(f)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, f), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, tool := range []string{"go", "cargo", "npm", "rustup"} {
		if err := os.WriteFile(filepath.Join(bin, tool), []byte("#!/bin/sh\necho \"$HOME ${0##*/} $* ${PWD##*/}\"\ncat\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("bash", "-c", fetchScript)
	cmd.Dir, cmd.Env = dir, []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "HIVE_LITE_HOME=" + home}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{" go mod download a b\n", " rustup default stable crate\n", " cargo fetch --locked crate\n", " npm ci --ignore-scripts "} {
		if strings.Count(string(out), home+want) != 1 {
			t.Errorf("want one %q in\n%s", want, out)
		}
	}
}
