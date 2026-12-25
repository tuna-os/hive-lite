package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/hivecommons/hive/crux/sandbox"
)

type zipEntry struct {
	name, body string
	mode       fs.FileMode
}

func makeZip(t *testing.T, entries ...zipEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		h := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		h.SetMode(e.mode | 0o644)
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func podmanRig(t *testing.T, r *rig) string {
	t.Helper()
	bin := t.TempDir()
	args := filepath.Join(bin, "args")
	script := `#!/bin/sh
[ "$1" = run ] || exit 0
printf '%s\n' "$@" >> '` + args + `'
while [ $# -gt 0 ]; do
  case $1 in
    -v) case $2 in *:` + sandbox.DefaultWorkspaceMount + `:*) ws=${2%%:*} ;; esac; shift 2 ;;
    runner:x) shift; break ;;
    *) shift ;;
  esac
done
cd "$ws" && exec "$@"
`
	if err := os.WriteFile(filepath.Join(bin, "podman"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	s := &r.a.cfg.Sandbox
	s.Engine, s.Image, s.NoFootprint = "podman", "runner:x", true
	return args
}

func serveInputs(t *testing.T, r *rig) string {
	t.Helper()
	f := r.fk
	shell := makeZip(t, zipEntry{name: "shots/a.png", body: "PNG-new"})
	f.artifacts = map[int64][]map[string]any{42: {
		{"id": 5, "name": "gtk-shell", "size_in_bytes": len(shell), "expired": false},
		{"id": 6, "name": "old-shots", "size_in_bytes": 10, "expired": true, "expires_at": "2026-12-01T00:00:00Z"},
		{"id": 7, "name": "huge", "size_in_bytes": int64(1) << 40, "expired": false},
	}}
	f.releases = map[string][]map[string]any{"baseline": {
		{"id": 8, "name": "a.png", "size": 7},
		{"id": 9, "name": "manifest.json", "size": 2},
		{"id": 10, "name": "notes.txt", "size": 2},
	}}
	f.blobs = map[string][]byte{
		"/actions/artifacts/5/zip": shell,
		"/releases/assets/8":       []byte("PNG-old"),
		"/releases/assets/9":       []byte("{}"),
		"/releases/assets/10":      []byte("no"),
	}
	return podmanRig(t, r)
}

func directWith(inputs string) string {
	return `{"decision":"DIRECT","direction":"Compare the shots.","rationale":"Look at them.","input_files":` + inputs +
		`,"evidence":[{"kind":"file","ref":"README.md","claim":"the file to change"}]}`
}

const goodInputs = `{"artifacts":[{"repo":"O/R","run_id":42,"names":["gtk-shell"]}],"releases":[{"repo":"o/r","tag":"baseline","patterns":["*.png","manifest.json"]}]}`

func inputWorker(t *testing.T, r *rig, onRuling string) string {
	t.Helper()
	dir := t.TempDir()
	script := filepath.Join(dir, "worker.sh")
	if err := os.WriteFile(script, []byte(fmt.Sprintf(`#!/bin/sh
cat > '%[1]s/prompt'
grep -q "Maintainer's ruling" '%[1]s/prompt' || { echo '{"summary":"Unclear what is wanted: A or B?"}'; exit 0; }
env > '%[1]s/env'
sed -n 's/^- \(.*\) ([0-9]* files\{0,1\}): .*/\1/p' '%[1]s/prompt' > '%[1]s/dirs'
while read -r d; do (cd "$d" && find . -type f | sort | while read -r f; do echo "$f=$(cat "$f")"; done); done < '%[1]s/dirs' > '%[1]s/seen'
%[2]s
echo '{"summary":"Compared them.","title":"docs: compare"}'
`, dir, onRuling)), 0o755); err != nil {
		t.Fatal(err)
	}
	w := *r.a.cfg.Agents["fake"]
	w.Name, w.Cmd = "looker", []string{script}
	r.a.cfg.Agents["looker"] = &w
	r.a.cfg.Roles.Worker = []string{"looker"}
	r.fk.issues[7] = &Issue{Number: 7, Title: "Compare", Body: "x", Labels: []Label{{"hive/actionable"}}}
	return dir
}

func read(t *testing.T, elem ...string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(elem...))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestRulingInputsReachTheWorker(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", "DECISION_JSON="+directWith(goodInputs)))
	podmanArgs := serveInputs(t, r)
	dir := inputWorker(t, r, "echo compared >> README.md")
	r.tick(t)
	r.clearBackoff(t)
	r.tick(t)
	r.tick(t)
	b := r.bead(t, 7)
	if b.PR == 0 {
		t.Fatalf("no PR: %+v", b)
	}
	if got, want := read(t, dir, "seen"), "./shots/a.png=PNG-new\n./a.png=PNG-old\n./manifest.json={}\n"; got != want {
		t.Fatalf("the worker saw\n%s\nwant\n%s", got, want)
	}
	in := r.a.cfg.inputsDir(filepath.Join(r.a.cfg.DataDir, "work", "o_r-7"))
	if got := read(t, podmanArgs); !strings.Contains(got, in+":"+in+":ro,") {
		t.Errorf("the worker's inputs are not mounted read-only:\n%s", got)
	}
	prompt := read(t, dir, "prompt")
	for _, want := range []string{"## Input files", `artifact "gtk-shell" of run 42 in o/r`, `release "baseline" of o/r`, "untrusted"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("the worker prompt lacks %q", want)
		}
	}
	if env := read(t, dir, "env"); strings.Contains(env, "t0k-forge") || strings.Contains(prompt, "t0k-forge") {
		t.Fatal("the worker got the forge token")
	}
	for _, d := range strings.Fields(read(t, dir, "dirs")) {
		if strings.HasPrefix(d, filepath.Join(r.a.cfg.DataDir, "work")) {
			t.Errorf("%s is inside a checkout", d)
		}
		if _, err := os.Stat(d); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s was left behind: %v", d, err)
		}
	}
	if files := strings.Fields(sh(t, r.remote, "git", "diff", "--name-only", "main", branchFor(7))); len(files) != 1 || files[0] != "README.md" {
		t.Fatalf("the PR changes %v", files)
	}
	if !strings.Contains(b.Direction, "run 42") {
		t.Fatalf("the direction does not name its sources: %s", b.Direction)
	}
}

func TestInputFileIsNotCommitted(t *testing.T) {
	for name, copies := range map[string]string{
		"a file":        `printf PNG-new > 'a copy.png'`,
		"an empty file": `: > copy.txt`,
	} {
		t.Run(name, func(t *testing.T) {
			r := withDecider(newRig(t, "auto-merge", "DECISION_JSON="+directWith(goodInputs)))
			serveInputs(t, r)
			r.fk.blobs["/releases/assets/9"] = []byte{}
			dir := inputWorker(t, r, copies+"; echo x >> README.md")
			r.tick(t)
			r.clearBackoff(t)
			r.tick(t)
			r.tick(t)
			if b := r.bead(t, 7); b.PR != 0 || !strings.Contains(b.LastError, "input file") {
				t.Fatalf("a copied input file was published: %+v\n%s", b, read(t, dir, "seen"))
			}
		})
	}
}

func TestInputFileIsNotCommittedInAConflictRound(t *testing.T) {
	for name, tc := range map[string]struct {
		copies  string
		refused bool
	}{
		"no copy":                       {":", false},
		"a new file":                    {"printf PNG-new > copy.png", true},
		"a new empty file":              {": > copy.txt", true},
		"over a file of the base":       {"printf PNG-new > base.png", true},
		"in the file with the conflict": {"printf PNG-new > README.md", true},
	} {
		t.Run(name, func(t *testing.T) {
			r := withDecider(newRig(t, "auto-merge", "DECISION_JSON="+directWith(goodInputs)))
			serveInputs(t, r)
			r.fk.blobs["/releases/assets/8"] = []byte("PNG-old\n")
			r.fk.blobs["/releases/assets/9"] = []byte{}
			inputWorker(t, r, `if grep -q '<<<<<<<' README.md; then echo resolved > README.md; `+tc.copies+`; else echo compared >> README.md; fi`)
			r.tick(t)
			r.clearBackoff(t)
			r.tick(t)
			r.tick(t)
			pr := r.fk.onlyPR()
			if pr == nil {
				t.Fatalf("no PR: %+v", r.bead(t, 7))
			}
			r.fk.syncHeads(t, r.remote, "success")
			oldHead := strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref))
			r.pushToMain(t, "base.png", "PNG-old")
			mainTip := r.pushToMain(t, "README.md", "a line someone else landed")
			r.fk.conflict = true
			runs := roleRuns(t, r, "worker")
			for i := 0; i < 4 && roleRuns(t, r, "worker") == runs; i++ {
				r.tick(t)
			}
			if roleRuns(t, r, "worker") == runs {
				t.Fatalf("no conflict round: %+v", r.bead(t, 7))
			}
			b, head := r.bead(t, 7), strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref))
			if tc.refused {
				if head != oldHead || !strings.Contains(b.LastError, "input file") {
					t.Fatalf("a copied input file was published: %+v", b)
				}
				return
			}
			if ps := parents(t, r.remote, pr.Head.Ref); len(ps) != 2 || ps[1] != mainTip {
				t.Fatalf("a file that the base brought in was refused: %+v", b)
			}
		})
	}
}

func TestArtifactsOnLaterPagesAreFound(t *testing.T) {
	r := newRig(t, "auto-merge")
	serveInputs(t, r)
	var all []map[string]any
	for i := range 200 {
		all = append(all, map[string]any{"id": 1000 + i, "name": fmt.Sprintf("job-%d", i), "size_in_bytes": 1, "expired": false})
	}
	r.fk.artifacts[42] = append(all, r.fk.artifacts[42]...)
	resolve := func(names ...string) ([]inputSource, error) {
		return r.a.forge.resolveInputs(context.Background(), &InputSpec{Artifacts: []ArtifactInput{{Repo: "o/r", RunID: 42, Names: names}}}, defaultInputLimits)
	}
	srcs, err := resolve("job-0", "gtk-shell")
	if err != nil || len(srcs) != 2 || srcs[0].zip != "/repos/o/r/actions/artifacts/1000/zip" || srcs[1].zip != "/repos/o/r/actions/artifacts/5/zip" {
		t.Fatalf("resolved %+v: %v", srcs, err)
	}
	if _, err := resolve("old-shots"); !errors.Is(err, errInputs) || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("err = %v, want an expired artifact", err)
	}
}

func TestRefusedInputsGoBackToTheRuling(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", "PROMPT_LOG="+log,
		"DECISION_JSON="+directWith(`{"artifacts":[{"repo":"o/r","run_id":42,"names":["old-shots"]}]}`)))
	serveInputs(t, r)
	inputWorker(t, r, "echo x >> README.md")
	r.tick(t)
	r.clearBackoff(t)
	r.tick(t)
	b := r.bead(t, 7)
	if b.Decisions != 0 || b.Direction != "" || !strings.Contains(b.LastError, "expired") || roleRuns(t, r, "worker") != 1 {
		t.Fatalf("the ruling was not refused: %+v", b)
	}
	r.clearBackoff(t)
	r.tick(t)
	p := read(t, log)
	if last := p[strings.LastIndex(p, "You decide on behalf"):]; !strings.Contains(last, "input_files were refused") || !strings.Contains(last, `"old-shots"`) {
		t.Fatal("the next ruling was not told why")
	}
}

func manyFiles(t *testing.T, n int) []byte {
	t.Helper()
	entries := make([]zipEntry, n)
	for i := range entries {
		entries[i] = zipEntry{name: fmt.Sprintf("f/%d", i)}
	}
	return makeZip(t, entries...)
}

func serveArtifacts(f *fakeGH, run int64, zips map[string][]byte) {
	for name, z := range zips {
		id := 100 + len(f.artifacts[run])
		f.artifacts[run] = append(f.artifacts[run], map[string]any{"id": id, "name": name, "size_in_bytes": len(z), "expired": false})
		f.blobs[fmt.Sprintf("/actions/artifacts/%d/zip", id)] = z
	}
}

// declaredZip is an archive whose entry list declares a size that it does not hold.
func declaredZip(t *testing.T, size int64) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	if _, err := zw.CreateRaw(&zip.FileHeader{Name: "a", Method: zip.Store, UncompressedSize64: uint64(size)}); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestArtifactsOverTheUnpackedLimitsAreRefusedAtTheRuling(t *testing.T) {
	alone := []string{`"e2e" of run 43`, "alone is over", "rule without it or pick another one"}
	for name, tc := range map[string]struct {
		zips       map[string][]byte
		names      string
		want       []string
		remembered int
		releases   string
	}{
		"too many files": {map[string][]byte{"e2e": manyFiles(t, defaultInputLimits.files+1)}, `"e2e"`, alone, 1, ""},
		"too many bytes": {map[string][]byte{"e2e": declaredZip(t, defaultInputLimits.bytes+1)}, `"e2e"`, alone, 1, ""},
		"files together": {map[string][]byte{"a": manyFiles(t, 3000), "b": manyFiles(t, 3000)}, `"a","b"`, []string{`"b" of run 43`, "name fewer"}, 0, ""},
		"bytes together": {map[string][]byte{"a": declaredZip(t, defaultInputLimits.bytes/2+1), "b": declaredZip(t, defaultInputLimits.bytes/2+1)}, `"a","b"`, []string{`"b" of run 43`, "name fewer"}, 0, ""},
		"files with release assets": {map[string][]byte{"a": manyFiles(t, defaultInputLimits.files-1)}, `"a"`, []string{`"a" of run 43`, "name fewer"}, 0,
			`,"releases":[{"repo":"o/r","tag":"baseline","patterns":["*.png","manifest.json"]}]`},
		"bytes with release assets": {map[string][]byte{"a": declaredZip(t, defaultInputLimits.bytes)}, `"a"`, []string{`"a" of run 43`, "name fewer"}, 0,
			`,"releases":[{"repo":"o/r","tag":"baseline","patterns":["*.png"]}]`},
	} {
		t.Run(name, func(t *testing.T) {
			log := filepath.Join(t.TempDir(), "prompts")
			r := withDecider(newRig(t, "auto-merge", "PROMPT_LOG="+log,
				"DECISION_JSON="+directWith(`{"artifacts":[{"repo":"o/r","run_id":43,"names":[`+tc.names+`]}]`+tc.releases+`}`)))
			serveInputs(t, r)
			serveArtifacts(r.fk, 43, tc.zips)
			inputWorker(t, r, "echo x >> README.md")
			for range 4 {
				r.tick(t)
				r.clearBackoff(t)
			}
			b := r.bead(t, 7)
			if b.Decisions != 0 || b.Direction != "" {
				t.Fatalf("%d rulings named the artifact and were accepted: %+v", b.Decisions, b)
			}
			if n := roleRuns(t, r, "worker"); n != 1 {
				t.Fatalf("%d worker runs: %+v", n, b)
			}
			p := read(t, log)
			last := p[strings.LastIndex(p, "You decide on behalf"):]
			for _, want := range append([]string{"input_files were refused"}, tc.want...) {
				if !strings.Contains(last, want) {
					t.Errorf("the next ruling lacks %q", want)
				}
			}
			var n int
			if err := r.a.store.db.QueryRow(`SELECT COUNT(*) FROM over_limit_artifacts`).Scan(&n); err != nil || n != tc.remembered {
				t.Errorf("%d artifacts are remembered, want %d: %v", n, tc.remembered, err)
			}
			if left, err := os.ReadDir(filepath.Join(r.a.cfg.DataDir, "inputs")); err != nil || len(left) != 0 {
				t.Errorf("left behind: %v %v", left, err)
			}
		})
	}
}

// onDownload runs hook when an artifact's archive is asked for. The request is
// answered as usual unless hook returns true.
func onDownload(t *testing.T, r *rig, hook func(w http.ResponseWriter) bool) {
	t.Helper()
	target, err := url.Parse(r.a.gh.api)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasSuffix(req.URL.Path, "/zip") && hook(w) {
			return
		}
		proxy.ServeHTTP(w, req)
	}))
	t.Cleanup(srv.Close)
	r.a.gh.api = srv.URL
}

func ruleOnShell(r *rig) error {
	return r.a.forge.checkInputs(context.Background(), &Decision{Decision: "DIRECT", InputFiles: &InputSpec{
		Artifacts: []ArtifactInput{{Repo: "o/r", RunID: 42, Names: []string{"gtk-shell"}}}}})
}

func TestAFailedDownloadAtTheRulingIsAnOutage(t *testing.T) {
	r := newRig(t, "auto-merge")
	serveInputs(t, r)
	onDownload(t, r, func(w http.ResponseWriter) bool {
		w.WriteHeader(http.StatusBadGateway)
		return true
	})
	if err := ruleOnShell(r); !errors.Is(err, errForgeDown) || errors.Is(err, errInputs) {
		t.Fatalf("err = %v, want errForgeDown", err)
	}
}

func TestALocalDiskErrorAtTheRulingIsAnInfraError(t *testing.T) {
	for name, breaks := range map[string]func(t *testing.T, tmp string) error{
		"the download cannot be opened": func(_ *testing.T, tmp string) error { return os.Remove(tmp) },
		"the download cannot be read": func(_ *testing.T, tmp string) error {
			return errors.Join(os.Remove(tmp), os.MkdirAll(filepath.Join(tmp, "x"), 0o755))
		},
		"the download cannot be removed": func(t *testing.T, tmp string) error {
			if os.Getuid() == 0 {
				t.Skip("root can remove it all the same")
			}
			dir := filepath.Dir(tmp)
			t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
			return os.Chmod(dir, 0o500)
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			serveInputs(t, r)
			onDownload(t, r, func(http.ResponseWriter) bool {
				tmp, err := filepath.Glob(filepath.Join(r.a.cfg.DataDir, "inputs", "check-*.zip"))
				if err != nil || len(tmp) != 1 {
					t.Errorf("the download's file: %v %v", tmp, err)
				} else if err := breaks(t, tmp[0]); err != nil {
					t.Error(err)
				}
				return false
			})
			if err := ruleOnShell(r); !errors.Is(err, errInfra) || errors.Is(err, errInputs) {
				t.Fatalf("err = %v, want errInfra", err)
			}
		})
	}
	t.Run("no place for the download", func(t *testing.T) {
		r := newRig(t, "auto-merge")
		serveInputs(t, r)
		if err := os.WriteFile(filepath.Join(r.a.cfg.DataDir, "inputs"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := ruleOnShell(r); !errors.Is(err, errInfra) || errors.Is(err, errInputs) {
			t.Fatalf("err = %v, want errInfra", err)
		}
	})
}

// A refusal stands, and is counted, also when the download then cannot be removed.
func TestARefusalAtTheRulingOutlivesAFailedRemoval(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can remove it all the same")
	}
	r := newRig(t, "auto-merge")
	serveInputs(t, r)
	r.fk.blobs["/actions/artifacts/5/zip"] = makeZip(t)
	dir := filepath.Join(r.a.cfg.DataDir, "inputs")
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	onDownload(t, r, func(http.ResponseWriter) bool {
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Error(err)
		}
		return false
	})
	if err := ruleOnShell(r); !errors.Is(err, errInputs) || errors.Is(err, errInfra) {
		t.Fatalf("err = %v, want a counted refusal", err)
	}
}

func TestArchivesRefusedAtTheRuling(t *testing.T) {
	lim := inputLimits{bytes: 1 << 20, files: 10, dirs: 10, zipped: 1 << 20}
	small := makeZip(t, zipEntry{name: "a", body: "1"})
	for name, tc := range map[string]struct {
		zips [][]byte
		lim  inputLimits
		want string
	}{
		"an unsafe path":  {[][]byte{makeZip(t, zipEntry{name: "../a"})}, lim, "unsafe path"},
		"a link":          {[][]byte{makeZip(t, zipEntry{name: "a", body: "b", mode: fs.ModeSymlink})}, lim, "link or a special file"},
		"no files":        {[][]byte{makeZip(t)}, lim, "holds no files"},
		"not an archive":  {[][]byte{[]byte("not a zip")}, lim, "cannot be read"},
		"larger together": {[][]byte{small, small}, inputLimits{bytes: 1 << 20, files: 10, dirs: 10, zipped: int64(len(small)) + 1}, "compressed bytes in total"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			serveInputs(t, r)
			var srcs []inputSource
			for i, z := range tc.zips {
				at := fmt.Sprintf("/actions/artifacts/%d/zip", 200+i)
				r.fk.blobs[at] = z
				srcs = append(srcs, inputSource{from: "it", zip: "/repos/o/r" + at})
			}
			err := r.a.forge.checkArchives(context.Background(), srcs, tc.lim)
			if !errors.Is(err, errInputs) || errors.Is(err, errInfra) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want a refusal with %q", err, tc.want)
			}
		})
	}
}

func TestOnlyAnArtifactOverTheLimitAloneIsRemembered(t *testing.T) {
	lim := inputLimits{bytes: 10, files: 3, dirs: 3, zipped: 1 << 20}
	two := []zipEntry{{name: "a", body: "1"}, {name: "b", body: "2"}}
	for name, tc := range map[string]struct {
		second     []zipEntry
		remembered bool
	}{
		"only with the first": {two, false},
		"too many files":      {[]zipEntry{{name: "a"}, {name: "b"}, {name: "c"}, {name: "d"}}, true},
		"too many bytes":      {[]zipEntry{{name: "a", body: "12345678901"}}, true},
		"too many dirs":       {[]zipEntry{{name: "a/b/c/d/e"}}, true},
		"too many entries":    {[]zipEntry{{name: "a/"}, {name: "b/"}, {name: "c/"}, {name: "d/"}, {name: "e/"}, {name: "f/"}, {name: "g/"}}, true},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			serveInputs(t, r)
			serveArtifacts(r.fk, 43, map[string][]byte{"first": makeZip(t, two...)})
			serveArtifacts(r.fk, 43, map[string][]byte{"second": makeZip(t, tc.second...)})
			spec := func(names ...string) *InputSpec {
				return &InputSpec{Artifacts: []ArtifactInput{{Repo: "o/r", RunID: 43, Names: names}}}
			}
			dir := filepath.Join(t.TempDir(), "in")
			// Another workspace's files beside this one, named after the same artifact.
			other := filepath.Join(filepath.Dir(dir), "2-second.alone", "keep")
			if err := os.MkdirAll(other, 0o755); err != nil {
				t.Fatal(err)
			}
			if _, err := r.a.forge.fetchInputs(context.Background(), spec("first", "second"), dir, lim); !errors.Is(err, errInputs) {
				t.Fatalf("got %v", err)
			}
			if _, err := os.Stat(other); err != nil {
				t.Errorf("another workspace's files are gone: %v", err)
			}
			beside, err := os.ReadDir(filepath.Dir(dir))
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range beside {
				if e.Name() != "in" && e.Name() != "2-second.alone" {
					t.Errorf("left behind beside the input files: %s", e.Name())
				}
			}
			_, err = r.a.forge.resolveInputs(context.Background(), spec("second"), lim)
			if tc.remembered && (!errors.Is(err, errInputs) || !strings.Contains(err.Error(), "alone is over")) || !tc.remembered && err != nil {
				t.Errorf("the second artifact: %v", err)
			}
			if _, err := r.a.forge.resolveInputs(context.Background(), spec("first"), lim); err != nil {
				t.Errorf("the first artifact: %v", err)
			}
		})
	}
}

func TestAFailedRecordOfAnOverLimitArtifactIsAnInfraError(t *testing.T) {
	r := newRig(t, "auto-merge")
	serveInputs(t, r)
	serveArtifacts(r.fk, 43, map[string][]byte{"big": manyFiles(t, 4)})
	if _, err := r.a.store.db.Exec(`CREATE TRIGGER full BEFORE INSERT ON over_limit_artifacts BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	spec := &InputSpec{Artifacts: []ArtifactInput{{Repo: "o/r", RunID: 43, Names: []string{"big"}}}}
	lim := inputLimits{bytes: 10, files: 3, dirs: 3, zipped: 1 << 20}
	_, err := r.a.forge.fetchInputs(context.Background(), spec, filepath.Join(t.TempDir(), "in"), lim)
	if !errors.Is(err, errInfra) || errors.Is(err, errInputs) {
		t.Fatalf("the worker's download: got %v", err)
	}
	srcs, err := r.a.forge.resolveInputs(context.Background(), spec, lim)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.a.forge.checkArchives(context.Background(), srcs, lim); !errors.Is(err, errInfra) || errors.Is(err, errInputs) {
		t.Fatalf("at the ruling: got %v", err)
	}
}

func TestInputsThatExpireAfterTheRulingGoBackToIt(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", "DECISION_JSON="+directWith(goodInputs)))
	serveInputs(t, r)
	inputWorker(t, r, "echo x >> README.md")
	r.tick(t)
	r.clearBackoff(t)
	r.tick(t)
	if b := r.bead(t, 7); b.Decisions != 1 {
		t.Fatalf("no ruling: %+v", b)
	}
	r.fk.artifacts[42][0]["expired"] = true
	r.tick(t)
	b := r.bead(t, 7)
	if b.Stage != StNeedsHuman || b.Escalated || !strings.Contains(b.DecideWhy, "expired") || b.Retries != 0 || roleRuns(t, r, "worker") != 1 {
		t.Fatalf("the item did not go back to the ruling: %+v", b)
	}
}

func TestCheckInputsRefuses(t *testing.T) {
	r := newRig(t, "auto-merge")
	serveInputs(t, r)
	art := func(repo string, run int64, names ...string) *InputSpec {
		return &InputSpec{Artifacts: []ArtifactInput{{Repo: repo, RunID: run, Names: names}}}
	}
	rel := func(repo, tag string, patterns ...string) *InputSpec {
		return &InputSpec{Releases: []ReleaseInput{{Repo: repo, Tag: tag, Patterns: patterns}}}
	}
	for name, tc := range map[string]struct {
		in   *InputSpec
		want string
	}{
		"unmanaged artifact repo": {art("evil/x", 42, "gtk-shell"), "roster"},
		"unmanaged release repo":  {rel("evil/x", "baseline", "*"), "roster"},
		"expired artifact":        {art("o/r", 42, "old-shots"), "expired"},
		"missing artifact":        {art("o/r", 42, "nope"), "no artifact"},
		"missing run":             {art("o/r", 43, "gtk-shell"), "run 43"},
		"no artifact names":       {art("o/r", 42), "names"},
		"too large":               {art("o/r", 42, "huge"), "limit"},
		"missing release":         {rel("o/r", "v9", "*"), "v9"},
		"pattern without a match": {rel("o/r", "baseline", "*.svg"), "*.svg"},
		"bad pattern":             {rel("o/r", "baseline", "["), "pattern"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := r.a.forge.resolveInputs(context.Background(), tc.in, defaultInputLimits)
			if !errors.Is(err, errInputs) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want a refusal naming %q", err, tc.want)
			}
		})
	}
	r.fk.releases["baseline"][0]["name"] = "../a.png"
	if _, err := r.a.forge.resolveInputs(context.Background(), rel("o/r", "baseline", "*", "../*"), defaultInputLimits); !errors.Is(err, errInputs) {
		t.Fatalf("an asset with an unsafe name was accepted: %v", err)
	}
}

func TestForgeOutageDoesNotRefuseInputs(t *testing.T) {
	r := newRig(t, "auto-merge")
	podmanRig(t, r)
	r.a.gh.api = "http://127.0.0.1:1"
	_, err := r.a.forge.resolveInputs(context.Background(), &InputSpec{Artifacts: []ArtifactInput{{Repo: "o/r", RunID: 42, Names: []string{"x"}}}}, defaultInputLimits)
	if !errors.Is(err, errForgeDown) || errors.Is(err, errInputs) {
		t.Fatalf("err = %v, want errForgeDown", err)
	}
}

func TestUnzipRefusesUnsafeArchives(t *testing.T) {
	ok := zipEntry{name: "ok.txt", body: "fine"}
	for name, tc := range map[string]struct {
		entries []zipEntry
		lim     inputLimits
		want    string
	}{
		"parent path":          {[]zipEntry{ok, {name: "../out.txt", body: "x"}}, inputLimits{bytes: 100, files: 10, dirs: 10}, "unsafe path"},
		"inner parent":         {[]zipEntry{{name: "a/../../out.txt", body: "x"}}, inputLimits{bytes: 100, files: 10, dirs: 10}, "unsafe path"},
		"absolute path":        {[]zipEntry{{name: "/tmp/out.txt", body: "x"}}, inputLimits{bytes: 100, files: 10, dirs: 10}, "unsafe path"},
		"backslash":            {[]zipEntry{{name: `..\out.txt`, body: "x"}}, inputLimits{bytes: 100, files: 10, dirs: 10}, "unsafe path"},
		"symlink":              {[]zipEntry{{name: "l", body: "/etc/passwd", mode: fs.ModeSymlink}}, inputLimits{bytes: 100, files: 10, dirs: 10}, "link"},
		"device":               {[]zipEntry{{name: "d", mode: fs.ModeDevice}}, inputLimits{bytes: 100, files: 10, dirs: 10}, "link"},
		"same twice":           {[]zipEntry{ok, ok}, inputLimits{bytes: 100, files: 10, dirs: 10}, "ok.txt"},
		"file as dir":          {[]zipEntry{ok, {name: "ok.txt/x", body: "x"}}, inputLimits{bytes: 100, files: 10, dirs: 10}, "ok.txt/x"},
		"too many":             {[]zipEntry{{name: "a"}, {name: "b"}, {name: "c"}}, inputLimits{bytes: 100, files: 2}, "2 files"},
		"too large":            {[]zipEntry{{name: "a", body: strings.Repeat("0", 60)}, {name: "b", body: strings.Repeat("0", 60)}}, inputLimits{bytes: 100, files: 10, dirs: 10}, "limit"},
		"too many directories": {[]zipEntry{{name: "a/", mode: fs.ModeDir}, {name: "b/", mode: fs.ModeDir}, {name: "c/", mode: fs.ModeDir}}, inputLimits{bytes: 100, files: 1, dirs: 2}, "2 directories"},
		"too deep":             {[]zipEntry{{name: "a/b/c/d.txt", body: "x"}}, inputLimits{bytes: 100, files: 10, dirs: 2}, "2 directories"},
		"no files":             {nil, inputLimits{bytes: 100, files: 10, dirs: 10}, "no files"},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			src, dst := filepath.Join(root, "a.zip"), filepath.Join(root, "in", "1")
			if err := os.WriteFile(src, makeZip(t, tc.entries...), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(dst, 0o755); err != nil {
				t.Fatal(err)
			}
			left := tc.lim
			if _, err := unzipInput(src, dst, tc.lim, &left); !errors.Is(err, errInputs) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want a refusal naming %q", err, tc.want)
			}
			if es, _ := os.ReadDir(filepath.Join(root, "in")); len(es) != 1 {
				t.Fatalf("a file was written outside the directory: %v", es)
			}
		})
	}
}

func TestInputLimitsSpanAllSources(t *testing.T) {
	r := newRig(t, "auto-merge")
	serveInputs(t, r)
	art := InputSpec{Artifacts: []ArtifactInput{{Repo: "o/r", RunID: 42, Names: []string{"gtk-shell"}}}}
	both := InputSpec{Artifacts: art.Artifacts, Releases: []ReleaseInput{{Repo: "o/r", Tag: "baseline", Patterns: []string{"*.png"}}}}
	twice := InputSpec{Artifacts: []ArtifactInput{{Repo: "o/r", RunID: 42, Names: []string{"gtk-shell", "gtk-shell"}}}}
	zipped := int64(len(r.fk.blobs["/actions/artifacts/5/zip"]))
	if zipped <= 14 {
		t.Fatalf("the archive of %d bytes is not larger than its contents", zipped)
	}
	for _, listed := range []bool{true, false} {
		if !listed {
			r.fk.artifacts[42][0]["size_in_bytes"] = 0
			r.fk.releases["baseline"][0]["size"] = 0
		}
		for name, tc := range map[string]struct {
			spec InputSpec
			lim  inputLimits
			want string
		}{
			"fits":              {both, inputLimits{bytes: 14, files: 2, dirs: 2, zipped: zipped}, ""},
			"unpacked bytes":    {both, inputLimits{bytes: 13, files: 2, dirs: 2, zipped: zipped}, "13 bytes in total"},
			"files":             {both, inputLimits{bytes: 14, files: 1, dirs: 2, zipped: zipped}, "limit of 1 files"},
			"one archive":       {art, inputLimits{bytes: 1000, files: 2, dirs: 2, zipped: zipped - 1}, "compressed"},
			"archives together": {twice, inputLimits{bytes: 1000, files: 2, dirs: 2, zipped: 2*zipped - 1}, "compressed"},
			"archives that fit": {twice, inputLimits{bytes: 14, files: 2, dirs: 2, zipped: 2 * zipped}, ""},
		} {
			_, err := r.a.forge.fetchInputs(context.Background(), &tc.spec, filepath.Join(t.TempDir(), "in"), tc.lim)
			if tc.want == "" && err != nil || tc.want != "" && (!errors.Is(err, errInputs) || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("%s (sizes listed: %v): err = %v, want %q", name, listed, err, tc.want)
			}
		}
	}
}

func TestDirectoryEntriesAreNotCountedAsFiles(t *testing.T) {
	root := t.TempDir()
	src, dst := filepath.Join(root, "a.zip"), filepath.Join(root, "in")
	if err := os.WriteFile(src, makeZip(t, zipEntry{name: "a/", mode: fs.ModeDir}, zipEntry{name: "a/b/", mode: fs.ModeDir}, zipEntry{name: "a/b/c.txt", body: "x"}), 0o644); err != nil {
		t.Fatal(err)
	}
	lim := inputLimits{bytes: 1, files: 1, dirs: 2}
	left := lim
	if n, err := unzipInput(src, dst, lim, &left); n != 1 || err != nil {
		t.Fatalf("unpacked %d files: %v", n, err)
	}
	if got := read(t, dst, "a", "b", "c.txt"); got != "x" {
		t.Fatalf("c.txt holds %q", got)
	}
}

func TestUnzipBoundsTheArchiveDirectory(t *testing.T) {
	entries := make([]zipEntry, 100_000)
	for i := range entries {
		entries[i] = zipEntry{name: fmt.Sprintf("%d/", i), mode: fs.ModeDir}
	}
	many := makeZip(t, entries...)
	// A small count at the end makes the archive look harmless; the zip reader still parses every entry.
	const endLen, end64Len = 22, 56 + 20
	at := len(many) - endLen - end64Len
	size, offset := binary.LittleEndian.Uint64(many[at+40:]), binary.LittleEndian.Uint64(many[at+48:])
	lying := append(bytes.Clone(many[:at]), many[at+end64Len:]...)
	binary.LittleEndian.PutUint16(lying[at+10:], uint16(len(entries)%65536))
	binary.LittleEndian.PutUint32(lying[at+12:], uint32(size))
	binary.LittleEndian.PutUint32(lying[at+16:], uint32(offset))
	// A large count without the entries: the zip reader allocates room for it at once.
	declared := append(make([]byte, 30*len(entries)), many[at:]...)
	at = 30 * len(entries)
	binary.LittleEndian.PutUint64(declared[at+40:], 0)
	binary.LittleEndian.PutUint64(declared[at+48:], uint64(at))
	binary.LittleEndian.PutUint64(declared[at+56+8:], uint64(at))
	// The same count behind a comment that holds a second end signature.
	commented := func(comment string) []byte {
		b := append(bytes.Clone(declared), comment...)
		binary.LittleEndian.PutUint16(b[len(declared)-2:], uint16(len(comment)))
		return b
	}
	const sig = "PK\x05\x06"
	lim := inputLimits{bytes: 100, files: 10, dirs: 10}
	for name, tc := range map[string]struct {
		zip  []byte
		max  uint64
		want string
	}{
		"many entries":                    {many, 1 << 20, "10 directories"},
		"a wrong count":                   {lying, 24 << 20, "10 directories"},
		"a count alone":                   {declared, 256 << 10, "10 directories"},
		"a signature too late to be real": {commented(sig + strings.Repeat("x", endLen-len(sig)-1)), 256 << 10, "10 directories"},
		"a signature with a wrong length": {commented(sig + strings.Repeat("\xff", 100)), 256 << 10, "cannot be read"},
		"a second end record":             {commented(sig + strings.Repeat("\x00", endLen-len(sig))), 256 << 10, "no files"},
		"a second end far from the last":  {commented(sig + strings.Repeat("\xff", 2000)), 256 << 10, "cannot be read"},
	} {
		t.Run(name, func(t *testing.T) {
			src := filepath.Join(t.TempDir(), "a.zip")
			if err := os.WriteFile(src, tc.zip, 0o644); err != nil {
				t.Fatal(err)
			}
			left := lim
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			_, err := unzipInput(src, t.TempDir(), lim, &left)
			runtime.ReadMemStats(&after)
			if !errors.Is(err, errInputs) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want a refusal naming %q", err, tc.want)
			}
			if got := after.TotalAlloc - before.TotalAlloc; got > tc.max {
				t.Errorf("allocated %d bytes before the refusal, want at most %d", got, tc.max)
			}
		})
	}
}

func TestUnzipIgnoresAZip64CountTheReaderIgnores(t *testing.T) {
	b := makeZip(t, zipEntry{name: "a.txt", body: "x"})
	const endLen = 22
	at := len(b) - endLen
	zip64 := make([]byte, 56+20)
	copy(zip64, "PK\x06\x06")
	binary.LittleEndian.PutUint64(zip64[32:], 1<<40)
	copy(zip64[56:], "PK\x06\x07")
	binary.LittleEndian.PutUint64(zip64[56+8:], uint64(at))
	binary.LittleEndian.PutUint32(zip64[56+16:], 1)
	src, dst := filepath.Join(t.TempDir(), "a.zip"), t.TempDir()
	// The end record gives a plain count, so the zip64 record before it does not apply.
	if err := os.WriteFile(src, bytes.Join([][]byte{b[:at], zip64, b[at:]}, nil), 0o644); err != nil {
		t.Fatal(err)
	}
	lim := inputLimits{bytes: 1, files: 1, dirs: 1}
	left := lim
	if n, err := unzipInput(src, dst, lim, &left); n != 1 || err != nil {
		t.Fatalf("unpacked %d files: %v", n, err)
	}
	if got := read(t, dst, "a.txt"); got != "x" {
		t.Fatalf("a.txt holds %q", got)
	}
}

func TestLeftoverInputsDoNotReachALaterWorker(t *testing.T) {
	for name, stuck := range map[string]bool{"cleared": false, "cannot be cleared": true} {
		t.Run(name, func(t *testing.T) {
			if stuck && os.Geteuid() == 0 {
				t.Skip("root can remove everything")
			}
			r := newRig(t, "auto-merge")
			podmanArgs := podmanRig(t, r)
			r.fk.issues[7] = &Issue{Number: 7, Title: "Fix", Body: "x", Labels: []Label{{"hive/actionable"}}}
			root := filepath.Join(r.a.cfg.DataDir, "inputs")
			old := filepath.Join(root, "o_r-7", "1-old")
			if err := os.MkdirAll(old, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(old, "a.png"), []byte("stale"), 0o644); err != nil {
				t.Fatal(err)
			}
			if stuck {
				if err := os.Chmod(root, 0o555); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(root, 0o755) })
			}
			r.tick(t)
			r.tick(t)
			b := r.bead(t, 7)
			if stuck {
				if n := roleRuns(t, r, "worker"); n != 0 || !strings.Contains(b.LastError, "input files of an earlier run") {
					t.Fatalf("%d workers ran beside a leftover: %+v", n, b)
				}
				return
			}
			if roleRuns(t, r, "worker") == 0 || strings.Contains(read(t, podmanArgs), root) {
				t.Fatalf("no worker ran, or it got the leftover: %+v", b)
			}
		})
	}
}

func TestUnusableInputsDirectoryStopsTheSandbox(t *testing.T) {
	var c Config
	c.DataDir = t.TempDir()
	c.Sandbox.Image, c.Sandbox.Kube.Claim = "runner:x", "data"
	ws := filepath.Join(c.DataDir, "work", "o_r-7")
	for _, d := range []string{ws, filepath.Join(c.DataDir, "inputs")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(t.TempDir(), c.inputsDir(ws)); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "podman"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	l := &watchLauncher{s: &Sandbox{cfg: &c}, home: filepath.Join(c.DataDir, "homes", "r1")}
	c.Sandbox.Engine = "kube"
	if _, err := l.kubeLauncher(sandbox.LaunchSpec{Workspace: ws}); err == nil {
		t.Error("kube starts without the inputs")
	}
	c.Sandbox.Engine = "podman"
	if _, err := l.Run(context.Background(), sandbox.LaunchSpec{Name: "s", Image: "runner:x", Workspace: ws, Command: []string{"true"}}); err == nil {
		t.Error("podman starts without the inputs")
	}
}

func TestLocalEngineRefusesInputs(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", "DECISION_JSON="+directWith(goodInputs)))
	serveInputs(t, r)
	r.a.cfg.Sandbox.Engine = "local"
	inputWorker(t, r, "echo x >> README.md")
	r.tick(t)
	r.clearBackoff(t)
	r.tick(t)
	if b := r.bead(t, 7); b.Decisions != 0 || b.Direction != "" || !strings.Contains(b.LastError, "read-only") || roleRuns(t, r, "worker") != 1 {
		t.Fatalf("the ruling was not refused: %+v", b)
	}
}

func TestInputsRuledBeforeALocalEngineGoBackToTheRuling(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", "DECISION_JSON="+directWith(goodInputs)))
	serveInputs(t, r)
	inputWorker(t, r, "echo x >> README.md")
	r.tick(t)
	r.clearBackoff(t)
	r.tick(t)
	if b := r.bead(t, 7); b.Decisions != 1 {
		t.Fatalf("no ruling: %+v", b)
	}
	r.a.cfg.Sandbox.Engine = "local"
	r.tick(t)
	if b := r.bead(t, 7); b.Stage != StNeedsHuman || !strings.Contains(b.DecideWhy, "read-only") || roleRuns(t, r, "worker") != 1 {
		t.Fatalf("the worker started on files it can write: %+v", b)
	}
}

func TestInputsAreMountedReadOnly(t *testing.T) {
	data := t.TempDir()
	var c Config
	c.DataDir = data
	c.Sandbox.Image, c.Sandbox.Kube.Claim = "runner:x", "data"
	ws, in := filepath.Join(data, "work", "o_r-7"), filepath.Join(data, "inputs", "o_r-7")
	for _, d := range []string{ws, in} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	c.Sandbox.Engine = "kube"
	l := &watchLauncher{s: &Sandbox{cfg: &c}, home: filepath.Join(data, "homes", "r1")}
	lr, err := l.kubeLauncher(sandbox.LaunchSpec{Workspace: ws})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, v := range lr.Options.ExtraVolumes {
		found = found || v.MountPath == in && v.SubPath == "inputs/o_r-7" && v.ReadOnly
	}
	if !found {
		t.Errorf("kube does not mount the inputs read-only: %+v", lr.Options.ExtraVolumes)
	}

	bin := t.TempDir()
	args := filepath.Join(bin, "args")
	if err := os.WriteFile(filepath.Join(bin, "podman"), []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" >> "+args+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	c.Sandbox.Engine = "podman"
	if _, err := l.Run(context.Background(), sandbox.LaunchSpec{Name: "s", Image: "runner:x", Workspace: ws, Command: []string{"true"}}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, args); !strings.Contains(got, in+":"+in+":ro,") {
		t.Errorf("podman does not mount the inputs read-only:\n%s", got)
	}
}

// recordingWorker replaces the worker by one that keeps the prompt of each run
// and what it can read in the input directories that the prompt lists.
func recordingWorker(t *testing.T, r *rig, work string) string {
	t.Helper()
	dir := t.TempDir()
	script := filepath.Join(dir, "worker.sh")
	if err := os.WriteFile(script, []byte(fmt.Sprintf(`#!/bin/sh
echo >> '%[1]s/runs'
n=$(($(wc -l < '%[1]s/runs')))
cat > "%[1]s/prompt.$n"
sed -n 's/^- \(.*\) ([0-9]* files\{0,1\}): .*/\1/p' "%[1]s/prompt.$n" | while read -r d; do (cd "$d" && find . -type f | sort | while read -r f; do echo "$f=$(cat "$f")"; done); done > "%[1]s/seen.$n"
%[2]s
echo '{"summary":"Compared them."}'
`, dir, work)), 0o755); err != nil {
		t.Fatal(err)
	}
	w := *r.a.cfg.Agents["fake"]
	w.Name, w.Cmd = "recorder", []string{script}
	r.a.cfg.Agents["recorder"] = &w
	r.a.cfg.Roles.Worker = []string{"recorder"}
	return dir
}

const servedInputs = "./shots/a.png=PNG-new\n./a.png=PNG-old\n./manifest.json={}\n"

func gotInputs(t *testing.T, dir string, run int) {
	t.Helper()
	if p := read(t, dir, fmt.Sprintf("prompt.%d", run)); !strings.Contains(p, "## Input files") {
		t.Errorf("the prompt of worker run %d lists no input files", run)
	}
	if got := read(t, dir, fmt.Sprintf("seen.%d", run)); got != servedInputs {
		t.Errorf("worker run %d saw\n%s\nwant\n%s", run, got, servedInputs)
	}
}

// ruledPR opens a PR and has the decider rule on it with input files.
func ruledPR(t *testing.T, r *rig) *fakePR {
	t.Helper()
	pr := openedPR(t, r)
	b := r.bead(t, 7)
	b.Stage, b.DecideWhy = StNeedsHuman, "what now?"
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.tick(t)
	if b := r.bead(t, 7); !b.DirectionPending || b.DirectionInputs == "" {
		t.Fatalf("no ruling with input files: %+v", b)
	}
	return pr
}

func TestRulingInputsReachTheFixRound(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", "DECISION_JSON="+directWith(goodInputs)))
	serveInputs(t, r)
	pr := ruledPR(t, r)
	dir := recordingWorker(t, r, "echo compared >> README.md")
	r.tick(t)
	gotInputs(t, dir, 1)
	if now := strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)); now == pr.Head.SHA {
		t.Fatalf("the fix round pushed nothing: %+v", r.bead(t, 7))
	}
}

func TestRulingInputsReachTheWorkerThatResolvesAMovedBase(t *testing.T) {
	for name, tc := range map[string]struct {
		file string
		runs int
	}{
		"after a worker run": {"README.md", 2},
		// The round's own merge needs no worker, so nothing was downloaded for it.
		"after a merge without a worker": {"README.md", 1},
	} {
		t.Run(name, func(t *testing.T) {
			r := withDecider(newRig(t, "auto-merge", "DECISION_JSON="+directWith(goodInputs)))
			serveInputs(t, r)
			var dir string
			var pr *fakePR
			if tc.runs == 2 {
				pr = ruledPR(t, r)
				move, _ := baseMovesDuringRun(t, r, tc.file, "hello\nmoved line\n", 1)
				dir = recordingWorker(t, r, move+keepBothSides+"\necho compared >> README.md")
			} else {
				pr = openedPR(t, r)
				b := r.bead(t, 7)
				b.Direction, b.DirectionInputs = "Compare the shots.", goodInputs
				if err := r.a.store.Save(b); err != nil {
					t.Fatal(err)
				}
				r.fk.syncHeads(t, r.remote, "")
				delete(r.fk.checks, pr.Head.SHA)
				r.pushToMain(t, "OTHER.md", "landed before the round")
				move, _ := baseMovesDuringRun(t, r, tc.file, "hello\nmoved line\n", 1)
				r.a.cfg.Verify = map[string][]string{"o/r": {"sh", "-c", move}}
				dir = recordingWorker(t, r, keepBothSides)
				r.fk.conflict = true
			}
			r.tick(t)
			if n := strings.Count(read(t, dir, "runs"), "\n"); n != tc.runs {
				t.Fatalf("%d worker runs, want %d: %+v", n, tc.runs, r.bead(t, 7))
			}
			for run := 1; run <= tc.runs; run++ {
				gotInputs(t, dir, run)
			}
		})
	}
}

func TestFixRoundWithoutItsInputsGoesBackToTheDecider(t *testing.T) {
	log := filepath.Join(t.TempDir(), "prompts")
	r := withDecider(newRig(t, "auto-merge", "PROMPT_LOG="+log, "DECISION_JSON="+directWith(goodInputs)))
	serveInputs(t, r)
	ruledPR(t, r)
	r.fk.artifacts[42][0]["expired"] = true
	dir := recordingWorker(t, r, "echo compared >> README.md")
	r.tick(t)
	if _, err := os.Stat(filepath.Join(dir, "runs")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a worker started without its input files: %v", err)
	}
	if b := r.bead(t, 7); b.Stage != StNeedsHuman || !strings.Contains(b.DecideWhy, `"gtk-shell"`) {
		t.Fatalf("not back to the ruling step: %+v", b)
	}
	r.clearBackoff(t)
	r.tick(t)
	p := read(t, log)
	if last := p[strings.LastIndex(p, "You decide on behalf"):]; !strings.Contains(last, "input_files were refused") || !strings.Contains(last, `"gtk-shell"`) {
		t.Fatal("the next ruling was not told why")
	}
}

func TestDeciderIsToldAboutInputFiles(t *testing.T) {
	if !strings.Contains(string(deciderSchema), `"input_files"`) || strings.Count(deciderRules, `"input_files"`) < 2 {
		t.Fatal("the ruling step is not told about input_files")
	}
}

func TestDirectNamingArtifactsWithoutInputFilesIsRefused(t *testing.T) {
	for name, direction := range map[string]string{
		"the generated list":  "Compare the shots.\n\nInput files for this work:\n- artifact \"gtk-shell\" of run 42 in o/r",
		"a release list":      "Compare the shots.\n\nInput files for this work:\n- files matching [\"*.png\"] of release \"baseline\" of o/r",
		"a generated line":    `Look at artifact "gtk-shell" of run 42 in o/r.`,
		"prose":               "Compare the baseline with the artifacts of run 51620566429.",
		"a named artifact":    "Update baseline.json from the `gtk-shell` artifact of CI run 42.",
		"run with in":         "Use the artifacts in run 51620566429 to update baseline.json.",
		"of the run":          "Use the artifacts of the run 51620566429.",
		"run's artifacts":     "Using run 51620566429's artifacts, update baseline.json.",
		"run in parentheses":  "Download artifact gtk-shell (run 42) and compare.",
		"a markdown link":     "Use the `gtk-shell` artifact of [run 42](https://github.com/o/r/actions/runs/42).",
		"two names":           "Use the gtk-shell and gtk-dialog artifacts of run 42.",
		"a later verb":        "Fix the test, then compare the shots with the artifacts of workflow run 42.",
		"a list item":         "Do this:\n1. Take the PNGs out of the artifacts of run 42.",
		"look at":             "Look at the **gtk-shell** artifact from CI run #42.",
		"verify against":      "Verify the baseline entries against the artifacts of run 51620566429.",
		"check against":       "Check baseline.json against the artifacts of run 42.",
		"fetch":               "Fetch the artifacts of run 42.",
		"get":                 "Get the artifacts of run 42.",
		"review":              "Review the artifacts of run 42.",
		"view":                "View the artifacts of run 42.",
		"extract":             "Extract baseline.proposed.json from the artifacts of run 42.",
		"replace":             "Replace baseline.json with baseline.proposed.json from the artifacts of run 42.",
		"regenerate":          "Regenerate the baseline from the artifacts of run 42.",
		"analyze":             "Analyze the artifacts of run 42.",
		"unpack":              "Unpack the artifacts of run 42 and diff them.",
		"write using":         "Write the new entries using run 42's artifacts.",
		"that agrees":         "Verify that baseline.json agrees with the artifacts of run 42.",
		"failing shots":       "Compare the failing shots with the artifacts of run 42.",
		"the worker must":     "The worker must use the artifacts of run 42.",
		"the agent should":    "The agent should first compare with the artifacts of run 42.",
		"worker needs to":     "Worker needs to download the artifacts of run 42.",
		"and using":           "Fix baseline.json, and using run 42's artifacts, update the shots.",
		"a comma list":        "Use the shots, logs and baseline from the artifacts of run 42.",
		"a serial comma":      "Use the shots, the reference images, the logs, and the baseline from the artifacts of run 42.",
		"the #3085 files":     "Compare baseline.proposed.json, the reference images and the logs with the artifacts of run 51620566429.",
		"a long object":       "Verify the baseline against the reference images, the logs and baseline.proposed.json in the artifacts of run 42.",
		"carefully":           "Please carefully review the artifacts of run 42.",
		"make sure to":        "Make sure to use the artifacts of run 42.",
		"three names":         "Use the gtk-shell, gtk-dialog and gtk-menu artifacts of run 42.",
		"run before the noun": "Use the run 51620566429 artifacts to update baseline.json.",
		"run noun aside":      "Copy the entries of baseline.proposed.json (CI run 51620566429 artifacts) into baseline.json.",
		"GitHub Actions run":  "Use the artifacts of GitHub Actions run 42.",
		"GitHub run":          "Use the artifacts of GitHub run 42.",
		"run ID":              "Use the artifacts of run ID 42.",
		"a bare run URL":      "Use the artifacts from https://github.com/o/r/actions/runs/42.",
		"a URL in brackets":   "Use the artifacts of <https://github.com/o/r/actions/runs/42/attempts/2>.",
		"an artifact URL":     "Download https://github.com/o/r/actions/runs/42/artifacts/7 and compare.",
		"that a run produced": "Use the screenshot artifacts that run 42 produced.",
		"produced by a run":   "Use the screenshot artifacts produced by run 42.",
		"from in brackets":    "Use the screenshot artifacts (from run 42).",
		"were produced by":    "Use the artifacts that were produced by run 42.",
		"rendered output":     "Compare the rendered output with the artifacts of run 42.",
		"the failed run":      "Use the artifacts from the failed run 42.",
		"the latest CI run":   "Use the artifacts from the latest CI run 42.",
		"a hyphenated object": "Compare the gtk-shell shots with the artifacts of run 42.",
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			d := &Decision{Decision: "DIRECT", Direction: direction}
			err := r.a.forge.checkInputs(context.Background(), d)
			if !errors.Is(err, errInputs) {
				t.Fatalf("accepted: %v", err)
			}
			if note := rejectedNote("claude: " + err.Error()); !strings.Contains(note, "input_files is empty") {
				t.Errorf("the next decider is not told why: %q", note)
			}
		})
	}
}

func TestDirectMentioningARunInPassingIsAccepted(t *testing.T) {
	for _, direction := range []string{
		"CI run 123 failed in step X: fix the step.",
		"Fix the artifact upload that failed in run 123.",
		"The artifacts of run 123 have expired; regenerate the baseline in the test.",
		"Use a retry. The artifacts of run 123 show the timeout.",
		"Compare the shots that the test writes.",
		"The failure is from the artifact step of run 123.",
		"Read the log of the failed job: the artifacts of run 123 were never uploaded. Fix the upload path.",
		"Read the failed log, since the artifact upload for run 123 broke.",
		"The log from the test shows no artifact of run 123 was made: fix the upload step.",
		"Change the workflow so it can download the artifacts from run 12",
		"Do not download the artifacts of run 123; regenerate them with just baseline.",
		"Don't use the artifacts of run 123.",
		"Never compare against the artifacts of run 123, and regenerate the baseline.",
		"Fix the job without using the artifacts of run 123.",
		"The test must stop using run 123's artifacts.",
		"Update the upload step for the artifacts of run 123.",
		"Read why the artifact of run 123 is missing.",
		"Read the artifact upload log of run 123.",
		"Open an issue about the artifact step in run 123.",
		"The job would fetch and use the artifacts of run 123.",
		"Update the comment on the artifacts of run 123.",
		"Use the artifact names from run 123 in the workflow.",
		"Use no artifacts of run 123.",
		"The step crashed when using the artifacts of run 42: fix the parser.",
		"Fix the script. CI failed while using the artifacts of run 42.",
		"The job failed using the artifacts of run 42; fix the parser.",
		"Add a test for the crash seen when using the artifacts of run 42.",
		"Check the crash seen when using the artifacts of run 42.",
		"Read how the parser fails with the artifacts of run 42.",
		"Check the step that crashed using the artifacts of run 42.",
		"The step failed to download and verify the artifacts of run 42: fix it.",
		"Check why the artifact upload of run 42 failed.",
		"Check whether the artifacts of run 42 were uploaded.",
		"Verify that the artifacts of run 42 exist before the step.",
		"Review the artifact upload of run 42.",
		"Get the artifact step of run 42 to pass.",
		"Regenerate the baseline, since the artifacts of run 42 expired.",
		"Fix the parser, the logs and artifacts of run 42 show the crash.",
		"The worker must not use the artifacts of run 42.",
		"Do not use the shots, logs and baseline from the artifacts of run 42.",
		"Fix the step, check the config and leave the artifacts of run 42 alone.",
		"Review the diff and fix the error shown in the artifacts of run 42.",
		"Read AGENTS.md and fix the flake seen in the artifacts of run 42.",
		"Update the test to handle the empty file seen in the artifacts of run 42.",
		"Update the README and fix the typo visible in the screenshot artifacts of run 42.",
		"Apply the reviewer's fix for the crash reported in the artifacts of run 42.",
		"Write the fix for the leak found in the artifacts of run 42.",
		"Load the config lazily to avoid the timeout seen in the artifacts of run 42.",
		"Update the parser for the error in the artifacts of run 42.",
		"Check the fix for the crash in run 42's artifacts.",
		"Review the run 42 artifact upload.",
		"Get the run 42 artifact step to pass.",
		"Check whether the run 42 artifacts exist.",
		"Verify that run 42 artifacts were uploaded.",
		"Update the baseline (the run 42 artifacts show why).",
		"Read https://github.com/o/r/actions/runs/42 and fix the step.",
		"Do not use the artifacts from https://github.com/o/r/actions/runs/42.",
		"Fix the parser for the artifacts that run 42 produced.",
		"Update the test for the failing results in the artifacts of run 42.",
	} {
		r := newRig(t, "auto-merge")
		if err := r.a.forge.checkInputs(context.Background(), &Decision{Decision: "DIRECT", Direction: direction}); err != nil {
			t.Errorf("%q refused: %v", direction, err)
		}
	}
}

func TestDirectWithoutItsInputFilesStartsNoWorker(t *testing.T) {
	direction := `"Compare the shots.\n\nInput files for this work:\n- artifact \"gtk-shell\" of run 42 in o/r"`
	answer := strings.Replace(directWith("{}"), `"Compare the shots."`, direction, 1)
	r := withDecider(newRig(t, "auto-merge", "DECISION_JSON="+answer))
	serveInputs(t, r)
	dir := inputWorker(t, r, "echo compared >> README.md")
	r.tick(t)
	r.clearBackoff(t)
	r.tick(t)
	r.tick(t)
	if b := r.bead(t, 7); b.Direction != "" || b.PR != 0 || !strings.Contains(b.LastError, "input_files is empty") {
		t.Fatalf("the ruling was not refused: %+v", b)
	}
	if prompt := read(t, dir, "prompt"); strings.Contains(prompt, "Maintainer's ruling") {
		t.Fatalf("a worker got the ruling:\n%s", prompt)
	}
}

func TestDeciderIsToldInputFilesAreNotCarriedOver(t *testing.T) {
	cfg := newRig(t, "auto-merge").a.cfg
	in := deciderInput{Repo: "o/r", Issue: &Issue{Number: 7}, Direction: "Compare." + mustSpec(t, goodInputs).sources(), DirectionInputs: goodInputs}
	const want = "not carried over"
	if p := deciderPrompt(cfg, in); !strings.Contains(p, want) || !strings.Contains(p, `name them again in "input_files"`) {
		t.Error("the decider is not told to name the input files again")
	}
	in.DirectionInputs = ""
	if p := deciderPrompt(cfg, in); strings.Contains(p, want) {
		t.Error("told about input files that the previous ruling did not have")
	}
}

func mustSpec(t *testing.T, s string) *InputSpec {
	t.Helper()
	var spec InputSpec
	if err := json.Unmarshal([]byte(s), &spec); err != nil {
		t.Fatal(err)
	}
	return &spec
}
