package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hivecommons/hive/crux/sandbox"
)

const (
	netnsListenCmd  = "netns-listen"
	fetchTimeout    = 10 * time.Minute
	endpointTimeout = 2 * time.Minute
	gateMaxBody     = 64 << 20
)

const fetchScript = `export HOME="$HIVE_LITE_HOME"
each() { find . -name "$1" -not -path '*/node_modules/*' -not -path './.git/*' -not -path './.crux/*' -exec dirname {} \; ; }
each go.mod | while read -r d; do (cd "$d" && go mod download) </dev/null; done
each Cargo.lock | while read -r d; do
  (cd "$d" && { rustup show active-toolchain >/dev/null 2>&1 || rustup default stable; cargo fetch --locked; }) </dev/null
done
each package-lock.json | while read -r d; do
  t=$(mktemp -d) && cp "$d/package.json" "$d/package-lock.json" "$t" && (cd "$t" && npm ci --ignore-scripts --no-audit --no-fund) </dev/null
  rm -rf "$t"
done
exit 0`

const privateScript = `ulimit -c 0
export HOME="$HIVE_LITE_HOME" CARGO_NET_OFFLINE=true npm_config_offline=true
endpoint=$1; shift
for _ in $(seq 600); do
  if (exec 3<>"/dev/tcp/$endpoint") 2>/dev/null; then exec "$@"; fi
  sleep 0.2
done
echo "hive-lite: no model endpoint" >&2
exit 78`

func (s *Sandbox) privateAddr() string {
	_, port, _ := net.SplitHostPort(s.cfg.Proxy.Listen)
	return net.JoinHostPort("127.0.0.1", port)
}

var depDirs = []string{"go/pkg/mod", ".cargo/registry", ".cargo/git", ".rustup", ".npm"}

// fetch downloads dependencies in a container that has a network. What it
// writes is never trusted: it gets a HOME and a .crux of its own, and only
// real directories of depDirs are handed on to the agent's container.
func (s *Sandbox) fetch(ctx context.Context, runID, dir, base, home string, env map[string]string) ([]sandbox.Mount, error) {
	deps, scratch := filepath.Join(base, "deps"), filepath.Join(base, "fetch-crux")
	for _, d := range []string{deps, scratch} {
		if err := os.Mkdir(d, 0o700); err != nil {
			return nil, err
		}
	}
	fctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	name := "crux-step-" + runID + "-fetch"
	l := &watchLauncher{s: s, home: deps, crux: scratch, readOnly: true}
	stopped := removeOnDone(fctx, name)
	res, err := l.Run(fctx, sandbox.LaunchSpec{Image: s.cfg.Sandbox.Image, Name: name, Workspace: dir,
		Command: []string{"bash", "-c", fetchScript}, NetworkMode: s.cfg.Sandbox.Network, EnvAllowlist: podmanHostEnv, Env: env})
	stopped()
	if err != nil && ctx.Err() == nil {
		log.Printf(advisoryLog+"dependencies were not all fetched: %v: %s", err, tail(res.Stderr, 300))
	}
	if err := removeContainer(ctx, name); err != nil {
		return nil, fmt.Errorf("the container that fetched dependencies may still run: %w", err)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return depMounts(deps, home)
}

// depMounts makes the mount points in home, which no container has seen yet.
func depMounts(deps, home string) ([]sandbox.Mount, error) {
	root, err := os.OpenRoot(deps)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var out []sandbox.Mount
	for _, rel := range depDirs {
		if !realDir(root, rel) {
			continue
		}
		if err := os.MkdirAll(filepath.Join(home, rel), 0o700); err != nil {
			return nil, err
		}
		out = append(out, sandbox.Mount{Source: filepath.Join(deps, rel), Target: path.Join(sandboxHome, rel)})
	}
	return out, nil
}

// realDir reports whether rel is a directory reached through no link: podman
// would follow one on the host.
func realDir(root *os.Root, rel string) bool {
	at := ""
	for _, part := range strings.Split(rel, "/") {
		at = path.Join(at, part)
		if fi, err := root.Lstat(at); err != nil || !fi.IsDir() {
			return false
		}
	}
	return true
}

func (s *Sandbox) privateBase(runID string) (string, error) {
	if err := closeDataDir(s.cfg); err != nil {
		return "", err
	}
	all := filepath.Join(s.cfg.DataDir, advisoryRunsDir)
	if err := closeDir(all); err != nil {
		return "", err
	}
	base := filepath.Join(all, runID)
	return base, os.Mkdir(base, 0o700)
}

func closeDataDir(c *Config) error {
	data, err := filepath.EvalSymlinks(c.DataDir)
	if err != nil {
		return err
	}
	if err := closeDir(data); err != nil {
		return err
	}
	return closeDir(filepath.Join(data, "work"))
}

func closeDir(dir string) error {
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	f, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Geteuid() && st.Uid != 0 {
		return fmt.Errorf("%s belongs to another user", dir)
	}
	if fi.Mode()&0o077 == 0 {
		return nil
	}
	return f.Chmod(fi.Mode() &^ 0o077)
}

func emptyDir(dir string) error {
	if err := os.Chmod(dir, 0o700); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	es, err := os.ReadDir(dir)
	for _, e := range es {
		err = errors.Join(err, removeTree(filepath.Join(dir, e.Name())))
	}
	return err
}

func podman(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "podman", args...)
	cmd.Env = sandbox.SanitizedEnv(os.Environ(), podmanHostEnv, nil)
	return cmd
}

func removeContainer(ctx context.Context, name string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	out, err := podman(ctx, "rm", "--force", "--ignore", "--time", "0", name).CombinedOutput()
	if err != nil {
		return fmt.Errorf("podman rm: %w: %s", err, tail(string(out), 300))
	}
	return nil
}

func removeOnDone(ctx context.Context, name string) func() {
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(done)
		_ = removeContainer(ctx, name)
	})
	return func() {
		if !stop() {
			<-done
		}
	}
}

func (l *watchLauncher) private(ctx context.Context, spec sandbox.LaunchSpec) (sandbox.Result, error) {
	addr := l.s.privateAddr()
	spec.NetworkMode, spec.LogDriver = sandbox.NetworkModeNone, "none"
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	served := make(chan error, 1)
	go func() {
		err := l.serve(ctx, spec.Name, addr)
		if err != nil {
			cancel()
		}
		served <- err
	}()
	stopped := removeOnDone(ctx, spec.Name)
	res, err := sandbox.PodmanLauncher{Binary: "podman"}.Run(ctx, spec)
	stopped()
	cancel()
	noGate := <-served
	if err != nil {
		if rerr := removeContainer(ctx, spec.Name); rerr != nil {
			log.Printf(advisoryLog+"a private container may still run, without network: %v", rerr)
		}
	}
	if noGate != nil {
		log.Printf(advisoryLog+"a private run got no model endpoint: %v", noGate)
		return sandbox.Result{}, noGate
	}
	return res, err
}

func (l *watchLauncher) serve(ctx context.Context, name, addr string) error {
	ln, err := containerListener(ctx, name, addr)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	srv := &http.Server{Handler: l.gate, ReadHeaderTimeout: 10 * time.Second, ErrorLog: log.New(io.Discard, "", 0)}
	defer context.AfterFunc(ctx, func() { _ = srv.Close() })()
	if err := srv.Serve(ln); ctx.Err() == nil {
		return err
	}
	return nil
}

func containerListener(ctx context.Context, name, addr string) (net.Listener, error) {
	pid, err := containerPID(ctx, name)
	if err != nil {
		return nil, err
	}
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	self = strings.TrimSuffix(self, " (deleted)")
	args := []string{"nsenter", "--net=/proc/" + pid + "/ns/net", "--", self, netnsListenCmd, addr}
	if os.Geteuid() != 0 {
		args = append([]string{"podman", "unshare"}, args...)
	}
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	ours, theirs := os.NewFile(uintptr(fds[0]), "ours"), os.NewFile(uintptr(fds[1]), "theirs")
	defer ours.Close()
	defer theirs.Close()
	hctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(hctx, args[0], args[1:]...)
	cmd.Env = sandbox.SanitizedEnv(os.Environ(), podmanHostEnv, nil)
	cmd.Stdin = theirs
	cmd.WaitDelay = 5 * time.Second
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("listening in the container: %w: %s", err, tail(string(out), 300))
	}
	oob := make([]byte, syscall.CmsgSpace(4))
	_, n, _, _, err := syscall.Recvmsg(fds[0], make([]byte, 1), oob, syscall.MSG_DONTWAIT|syscall.MSG_CMSG_CLOEXEC)
	if err != nil {
		return nil, fmt.Errorf("receiving the container's socket: %w", err)
	}
	msgs, err := syscall.ParseSocketControlMessage(oob[:n])
	if err != nil || len(msgs) != 1 {
		return nil, errors.New("receiving the container's socket: none came")
	}
	got, err := syscall.ParseUnixRights(&msgs[0])
	if err != nil || len(got) != 1 {
		return nil, errors.New("receiving the container's socket: none came")
	}
	f := os.NewFile(uintptr(got[0]), "listener")
	defer f.Close()
	return net.FileListener(f)
}

func containerPID(ctx context.Context, name string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, endpointTimeout)
	defer cancel()
	for {
		out, err := podman(ctx, "inspect", "--type", "container", "--format", "{{.State.Running}} {{.State.Pid}}", name).CombinedOutput()
		if pid, ok := strings.CutPrefix(strings.TrimSpace(string(out)), "true "); err == nil && ok && pid != "0" {
			return pid, nil
		}
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("the container did not start: %s", tail(string(out), 300))
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func netnsListen(addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	f, err := ln.(*net.TCPListener).File()
	if err != nil {
		return err
	}
	return syscall.Sendmsg(0, []byte{0}, syscall.UnixRights(int(f.Fd())), nil, 0)
}

var gatePaths = []string{"POST /v1/messages", "POST /v1/messages/count_tokens", "GET /v1/models"}

func privateGate(next http.Handler, tok, prov string) http.Handler {
	var told sync.Map
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		deny := func(why string) {
			if _, again := told.LoadOrStore(why, true); !again {
				log.Print(advisoryLog + "refused a request of a private run: " + why)
			}
			http.Error(w, "hive-lite: "+why, http.StatusForbidden)
		}
		path, ok := strings.CutPrefix(r.URL.Path, "/p/"+prov+"/")
		switch {
		case !ok || r.URL.RawPath != "" || !slices.Contains(gatePaths, r.Method+" /"+path):
			deny("not an endpoint of a private run")
			return
		case subtle.ConstantTimeCompare([]byte(runToken(r)), []byte(tok)) != 1:
			deny("not the run's token")
			return
		case r.Header.Get("Content-Encoding") != "" || r.Header.Get("Upgrade") != "":
			deny("a body that cannot be checked")
			return
		}
		var b []byte
		if r.Method == http.MethodPost {
			var why string
			if b, why = gateBody(http.MaxBytesReader(w, r.Body, gateMaxBody)); why != "" {
				deny(why)
				return
			}
		}
		u := &url.URL{Path: r.URL.Path}
		if r.URL.Query().Get("beta") == "true" {
			u.RawQuery = "beta=true"
		}
		r.URL = u
		r.Body, r.ContentLength, r.TransferEncoding = io.NopCloser(bytes.NewReader(b)), int64(len(b)), nil
		r.Header.Del("Content-Length")
		next.ServeHTTP(w, r)
	})
}

func gateBody(r io.Reader) ([]byte, string) {
	d := json.NewDecoder(r)
	d.UseNumber()
	var body map[string]any
	if d.Decode(&body) != nil || body == nil {
		return nil, "a body that is not a JSON object"
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, "more than one body"
	}
	delete(body, "mcp_servers")
	delete(body, "web_search_options")
	for _, v := range body {
		if namesURL(v) {
			return nil, "a URL for the vendor to fetch"
		}
	}
	keepLocalTools(body)
	var out bytes.Buffer
	e := json.NewEncoder(&out)
	e.SetEscapeHTML(false)
	if e.Encode(body) != nil {
		return nil, "a body that is not a JSON object"
	}
	return bytes.TrimSuffix(out.Bytes(), []byte("\n")), ""
}

func localTool(v any) bool {
	t, ok := v.(map[string]any)
	if !ok {
		return false
	}
	typ, has := t["type"]
	if !has {
		return true
	}
	s, _ := typ.(string)
	return s == "function" || s == "custom" || s == "local_shell" || s == "apply_patch" ||
		strings.HasPrefix(s, "bash_") || strings.HasPrefix(s, "text_editor_")
}

func keepLocalTools(m map[string]any) {
	if tools, ok := m["tools"].([]any); ok {
		m["tools"] = slices.DeleteFunc(tools, func(v any) bool { return !localTool(v) })
	}
}

func namesURL(v any) bool {
	switch v := v.(type) {
	case []any:
		return slices.ContainsFunc(v, namesURL)
	case map[string]any:
		keepLocalTools(v)
		if v["type"] == "url" && isString(v["url"]) || isString(v["file_url"]) {
			return true
		}
		image, ok := v["image_url"].(string)
		if m, isMap := v["image_url"].(map[string]any); isMap {
			image, ok = m["url"].(string)
		}
		if ok && !strings.HasPrefix(image, "data:") {
			return true
		}
		for k, x := range v {
			if k == "input" && v["type"] == "tool_use" {
				continue
			}
			if namesURL(x) {
				return true
			}
		}
	}
	return false
}

func isString(v any) bool { _, ok := v.(string); return ok }
