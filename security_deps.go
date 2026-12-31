package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/hivecommons/hive/crux/logscrub"
)

const (
	securityOSVURL         = "https://api.osv.dev/v1/querybatch"
	securityDepsListBytes  = secretListBytes
	securityDepsMaxQueries = 5000
	securityDepsBatchSize  = 1000
	securityDepsShown      = 100
	securityOSVAnswerBytes = 8 << 20
)

var securityOSVID = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,64}$`)

type securityDependency struct {
	ecosystem string
	name      string
	version   string
}

type securityDependencyKey struct {
	ecosystem string
	name      string
	version   string
}

type securityDependencyMatch struct {
	file      string
	ecosystem string
	name      string
	version   string
	ids       []string
	idsCut    bool
}

type securityDependencySearch struct {
	matches     []securityDependencyMatch
	lookedUp    int // distinct packages and versions OSV answered for
	notRead     int
	skipped     int // third-party entries that are not for OSV
	notLookedUp int
	leftOut     int
	listCut     bool
	failed      bool
}

type osvQueryBatch struct {
	Queries []osvQuery `json:"queries"`
}

type osvQuery struct {
	Package osvPackage `json:"package"`
	Version string     `json:"version"`
}

type osvPackage struct {
	Ecosystem string `json:"ecosystem"`
	Name      string `json:"name"`
}

type osvQueryBatchResponse struct {
	Results []osvQueryResult `json:"results"`
}

type osvQueryResult struct {
	Vulns         []osvVulnerability `json:"vulns"`
	NextPageToken string             `json:"next_page_token"`
}

type osvVulnerability struct {
	ID string `json:"id"`
}

type cargoLock struct {
	Package []struct {
		Name    string `toml:"name"`
		Version string `toml:"version"`
		Source  string `toml:"source"`
	} `toml:"package"`
}

type npmLock struct {
	LockfileVersion int `json:"lockfileVersion"`
	Packages        map[string]struct {
		Name     string `json:"name"`
		Version  string `json:"version"`
		Resolved string `json:"resolved"`
		Link     bool   `json:"link"`
	} `json:"packages"`
}

// parseSecurityDependencies returns the packages of one file that OSV can be
// asked about, and how many third-party ones it cannot: from another registry
// or an unknown source, or without an exact version. Those names may be
// private, so they are counted for the agent and not sent. Code of the
// repository itself (a path crate, a workspace, a directory replacement) is
// neither.
func parseSecurityDependencies(file, text string) (deps []securityDependency, skipped int, err error) {
	if strings.TrimSpace(text) == "" {
		return nil, 0, errors.New("empty dependency file")
	}
	switch path.Base(file) {
	case "go.mod":
		deps, skipped, err = parseGoModDependencies(text)
	case "Cargo.lock":
		deps, skipped, err = parseCargoDependencies(text)
	case "package-lock.json":
		deps, skipped, err = parseNPMDependencies(text)
	default:
		err = errors.New("unsupported dependency file")
	}
	if err != nil {
		return nil, 0, err
	}
	sortSecurityDependencies(deps)
	return deps, skipped, nil
}

// goModule is a module in go.mod; version is empty for every version of it, or
// for a directory.
type goModule struct{ path, version string }

// goModFile is what the lookup needs of a go.mod.
type goModFile struct {
	module  bool
	require []goModule
	replace map[goModule]goModule
}

var (
	goModVersion   = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?(\+[0-9A-Za-z.-]+)?$`)
	goModDirectory = regexp.MustCompile(`^(\.\.?([/\\]|$)|[/\\]|[A-Za-z]:)`)
)

// parseGoModDependencies returns the modules that are built: a requirement, or
// what an applicable replace directive puts in its place.
func parseGoModDependencies(text string) (deps []securityDependency, skipped int, err error) {
	mod := goModFile{replace: map[goModule]goModule{}}
	var block []string // the words before the "(" of the open block
	for line := range strings.SplitSeq(text, "\n") {
		words, err := goModWords(line)
		if err != nil {
			return nil, 0, err
		}
		n := len(words)
		switch {
		case n == 0:
		case block != nil && words[0] == ")":
			if n > 1 {
				return nil, 0, errors.New("text after a go.mod block")
			}
			block = nil
		case block != nil:
			if err := mod.add(block[0], words); err != nil {
				return nil, 0, err
			}
		case n == 2 && words[1] == "(":
			block = words[:1]
		case n == 3 && words[1] == "(" && words[2] == ")": // an empty block
		default:
			if err := mod.add(words[0], words[1:]); err != nil {
				return nil, 0, err
			}
		}
	}
	if block != nil {
		return nil, 0, errors.New("unterminated go.mod block")
	}
	if !mod.module {
		return nil, 0, errors.New("go.mod has no module directive")
	}
	for _, m := range mod.require {
		// as Go does: the replacement of this version comes before that of
		// every version, and a replacement is not replaced again
		to, ok := mod.replace[m]
		if !ok {
			to, ok = mod.replace[goModule{path: m.path}]
		}
		if ok {
			m = to
		}
		switch {
		case ok && m.version == "": // a directory
		case !goModVersion.MatchString(m.version): // a branch or a commit
			skipped++
		default:
			deps = append(deps, securityDependency{ecosystem: "Go", name: m.path, version: m.version})
		}
	}
	return deps, skipped, nil
}

// add reads one directive. One that says nothing about which modules are built
// is ignored, also when it is unknown: a later Go may add more of them.
func (f *goModFile) add(verb string, words []string) error {
	if verb != "module" && verb != "require" && verb != "replace" {
		return nil
	}
	args := make([]string, len(words))
	for i, word := range words {
		arg, err := goModString(word)
		if err != nil {
			return err
		}
		if arg == "" {
			return errors.New("empty word in go.mod")
		}
		args[i] = arg
	}
	switch verb {
	case "module":
		if len(args) != 1 {
			return errors.New("invalid module directive")
		}
		f.module = true
	case "require":
		if len(args) != 2 {
			return errors.New("invalid require directive")
		}
		f.require = append(f.require, goModule{args[0], args[1]})
	case "replace":
		arrow := slices.Index(words, "=>")
		if arrow != 1 && arrow != 2 {
			return errors.New("invalid replace directive")
		}
		from, to := goModule{path: args[0]}, args[arrow+1:]
		if arrow == 2 {
			if from.version = args[1]; !goModVersion.MatchString(from.version) {
				return errors.New("invalid version in a replace directive")
			}
		}
		switch {
		case len(to) == 1 && goModDirectory.MatchString(to[0]):
			f.replace[from] = goModule{path: to[0]}
		case len(to) == 2:
			f.replace[from] = goModule{to[0], to[1]}
		default:
			return errors.New("invalid replace directive")
		}
	}
	return nil
}

// goModWords splits one line of a go.mod as Go does. Quoted words keep their
// quotes, brackets and commas are words of their own, and a comment is dropped.
func goModWords(line string) ([]string, error) {
	var words []string
	for {
		line = strings.TrimLeft(line, " \t\r")
		if line == "" || strings.HasPrefix(line, "//") {
			return words, nil
		}
		if strings.HasPrefix(line, "/*") {
			return nil, errors.New("invalid comment in go.mod")
		}
		end := 0
		switch {
		case strings.IndexByte("()[]{},", line[0]) >= 0:
			end = 1
		case line[0] == '"' || line[0] == '`':
			quoted, err := strconv.QuotedPrefix(line)
			if err != nil {
				return nil, err
			}
			end = len(quoted)
		default:
			if end = strings.IndexAny(line, " \t\r()[]{},"); end < 0 {
				end = len(line)
			}
			if i := strings.Index(line[:end], "//"); i >= 0 {
				end = i
			}
		}
		words = append(words, line[:end])
		line = line[end:]
	}
}

func goModString(word string) (string, error) {
	if word[0] == '"' || word[0] == '`' {
		return strconv.Unquote(word)
	}
	if strings.ContainsAny(word, "\"'`") {
		return "", errors.New("quote inside a word of go.mod")
	}
	return word, nil
}

func parseCargoDependencies(text string) (deps []securityDependency, skipped int, err error) {
	var lock cargoLock
	if err := toml.Unmarshal([]byte(text), &lock); err != nil {
		return nil, 0, err
	}
	for _, pkg := range lock.Package {
		switch {
		case pkg.Source == "": // a crate of this repository
		case pkg.Name == "" || pkg.Version == "" || !isCratesIORegistry(pkg.Source):
			skipped++
		default:
			deps = append(deps, securityDependency{ecosystem: "crates.io", name: pkg.Name, version: pkg.Version})
		}
	}
	return deps, skipped, nil
}

func isCratesIORegistry(source string) bool {
	return source == "registry+https://github.com/rust-lang/crates.io-index" ||
		source == "sparse+https://index.crates.io/" ||
		source == "registry+https://index.crates.io/"
}

func parseNPMDependencies(text string) (deps []securityDependency, skipped int, err error) {
	var lock npmLock
	if err := json.Unmarshal([]byte(text), &lock); err != nil {
		return nil, 0, err
	}
	if lock.LockfileVersion != 2 && lock.LockfileVersion != 3 {
		return nil, 0, errors.New("unsupported package-lock version")
	}
	if lock.Packages == nil {
		return nil, 0, errors.New("package-lock has no packages map")
	}
	for key, pkg := range lock.Packages {
		name, installed := pkg.Name, false
		if i := strings.LastIndex(key, "node_modules/"); i >= 0 {
			installed = true
			if name == "" {
				name = key[i+len("node_modules/"):]
			}
		}
		switch {
		case pkg.Link || !installed && pkg.Resolved == "": // the root, a workspace or a link to one
		case name == "" || pkg.Version == "" || !isNPMRegistryURL(pkg.Resolved):
			// npm leaves resolved out for a bundled package, and for all of
			// them with omit-lockfile-registry-resolved
			skipped++
		default:
			deps = append(deps, securityDependency{ecosystem: "npm", name: name, version: pkg.Version})
		}
	}
	return deps, skipped, nil
}

func sortSecurityDependencies(deps []securityDependency) {
	slices.SortFunc(deps, func(a, b securityDependency) int {
		return strings.Compare(a.ecosystem+"\x00"+a.name+"\x00"+a.version,
			b.ecosystem+"\x00"+b.name+"\x00"+b.version)
	})
}

func isNPMRegistryURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && strings.EqualFold(u.Hostname(), "registry.npmjs.org") &&
		u.Port() == "" && u.User == nil
}

func findSecurityDependencies(ctx context.Context, wt *Worktree, endpoint string) (*securityDependencySearch, error) {
	list, cut, err := wt.g.runHead(ctx, wt.Dir, securityDepsListBytes,
		"ls-tree", "-r", "-z", "--name-only", "--full-tree", "HEAD")
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	files := strings.Split(list, "\x00")
	if len(files) > 0 {
		files = files[:len(files)-1]
	}
	slices.Sort(files)
	found := &securityDependencySearch{listCut: cut}
	root, err := os.OpenRoot(wt.Dir)
	if err != nil {
		found.failed = true
		for _, file := range files {
			switch path.Base(file) {
			case "go.mod", "Cargo.lock", "package-lock.json":
				found.notRead++
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return found, nil
	}
	defer root.Close()

	byKey := make(map[securityDependencyKey]map[string]struct{})
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		switch path.Base(file) {
		case "go.mod", "Cargo.lock", "package-lock.json":
		default:
			continue
		}
		fi, err := root.Lstat(file)
		if err != nil || !fi.Mode().IsRegular() {
			found.notRead++
			continue
		}
		text, err := readText(root, file)
		if err != nil {
			found.notRead++
			continue
		}
		deps, skipped, err := parseSecurityDependencies(file, text)
		if err != nil {
			found.notRead++
			continue
		}
		found.skipped += skipped
		for _, dep := range deps {
			key := securityDependencyKey{dep.ecosystem, dep.name, dep.version}
			if byKey[key] == nil {
				byKey[key] = make(map[string]struct{})
			}
			byKey[key][file] = struct{}{}
		}
	}

	keys := make([]securityDependencyKey, 0, len(byKey))
	for key := range byKey {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b securityDependencyKey) int {
		return strings.Compare(a.ecosystem+"\x00"+a.name+"\x00"+a.version,
			b.ecosystem+"\x00"+b.name+"\x00"+b.version)
	})
	if len(keys) > securityDepsMaxQueries {
		found.notLookedUp = len(keys) - securityDepsMaxQueries
		keys = keys[:securityDepsMaxQueries]
	}
	if len(keys) == 0 {
		return found, nil
	}
	if endpoint == "" {
		endpoint = securityOSVURL
	}
	client := &http.Client{
		Timeout: 30 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	idsByKey := make(map[securityDependencyKey]osvQueryResult, len(keys))
	for start := 0; start < len(keys); start += securityDepsBatchSize {
		end := min(start+securityDepsBatchSize, len(keys))
		queries := make([]osvQuery, 0, end-start)
		for _, key := range keys[start:end] {
			queries = append(queries, osvQuery{
				Package: osvPackage{Ecosystem: key.ecosystem, Name: key.name},
				Version: key.version,
			})
		}
		batch, err := queryOSV(ctx, client, endpoint, queries)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			found.failed = true
			found.matches = nil
			return found, nil
		}
		for i, result := range batch.Results {
			idsByKey[keys[start+i]] = result
		}
	}
	found.lookedUp = len(keys)
	for _, key := range keys {
		result := idsByKey[key]
		ids := make([]string, 0, len(result.Vulns))
		for _, vuln := range result.Vulns {
			if securityOSVID.MatchString(vuln.ID) {
				ids = append(ids, vuln.ID)
			}
		}
		slices.Sort(ids)
		ids = slices.Compact(ids)
		if len(result.Vulns) == 0 && result.NextPageToken == "" {
			continue
		}
		for file := range byKey[key] {
			found.matches = append(found.matches, securityDependencyMatch{
				file: file, ecosystem: key.ecosystem, name: key.name, version: key.version,
				ids: ids, idsCut: result.NextPageToken != "",
			})
		}
	}
	slices.SortFunc(found.matches, func(a, b securityDependencyMatch) int {
		return strings.Compare(a.file+"\x00"+a.ecosystem+"\x00"+a.name+"\x00"+a.version,
			b.file+"\x00"+b.ecosystem+"\x00"+b.name+"\x00"+b.version)
	})
	return found, nil
}

func queryOSV(ctx context.Context, client *http.Client, endpoint string, queries []osvQuery) (*osvQueryBatchResponse, error) {
	body, err := json.Marshal(osvQueryBatch{Queries: queries})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("OSV returned a non-success status")
	}
	answer, err := io.ReadAll(io.LimitReader(resp.Body, securityOSVAnswerBytes+1))
	if err != nil || len(answer) > securityOSVAnswerBytes {
		return nil, errors.New("OSV response could not be read")
	}
	var envelope struct {
		Results []json.RawMessage `json:"results"`
	}
	if err := json.Unmarshal(answer, &envelope); err != nil || len(envelope.Results) != len(queries) {
		return nil, errors.New("OSV response did not match the query batch")
	}
	for _, result := range envelope.Results {
		if len(bytes.TrimSpace(result)) == 0 || bytes.TrimSpace(result)[0] != '{' {
			return nil, errors.New("OSV response contains an invalid result")
		}
	}
	var parsed osvQueryBatchResponse
	if err := json.Unmarshal(answer, &parsed); err != nil || len(parsed.Results) != len(queries) {
		return nil, errors.New("OSV response did not match the query batch")
	}
	return &parsed, nil
}

func (s *securityDependencySearch) prompt() string {
	var b, list strings.Builder
	b.WriteString("\n## Vulnerable dependencies found by code\n")
	b.WriteString("The deterministic lookup covers go.mod, Cargo.lock and package-lock.json (lockfile v2/v3). " +
		"It sends only ecosystem, package name and version to api.osv.dev; these version matches are not confirmed flaws. " +
		"Judge whether the vulnerable part is used and reachable here; report only what matters, one finding per package, " +
		"with the package name as symbol, the manifest or lock file as location, and the CWE of the flaw (CWE-1395 if none fits better); drop the rest. " +
		"In a scan of changes these matches are in scope even when their file did not change. Check dependencies in other files and formats yourself.\n")
	if s.failed {
		b.WriteString("The code lookup failed; check dependencies yourself.\n")
	}
	leftOut := s.leftOut
	for i, match := range s.matches {
		line := inUntrusted(fmt.Sprintf("%q %s %q %q: %s\n",
			maskSecurityPath(match.file), match.ecosystem, match.name, match.version, formatOSVIDs(match.ids, match.idsCut)))
		if i >= securityDepsShown || list.Len()+len(line) > securityDiffBytes {
			leftOut += len(s.matches) - i
			break
		}
		list.WriteString(line)
	}
	if list.Len() == 0 {
		if s.failed {
			b.WriteString("No deterministic version-match result is available.\n")
		} else {
			fmt.Fprintf(&b, "Code found no vulnerable version matches in the %d package versions it looked up.\n", s.lookedUp)
		}
	} else {
		b.WriteString("<untrusted>\n")
		b.WriteString(inUntrusted(list.String()))
		b.WriteString("</untrusted>\n")
	}
	if leftOut > 0 {
		fmt.Fprintf(&b, "%d matching file/package lines were left out.\n", leftOut)
	}
	if s.notRead > 0 {
		fmt.Fprintf(&b, "%d dependency files were not read or did not parse.\n", s.notRead)
	}
	if s.skipped > 0 {
		fmt.Fprintf(&b, "%d package entries were not looked up because they come from another registry or an unknown source, "+
			"or name no exact version; check them yourself.\n", s.skipped)
	}
	if s.notLookedUp > 0 {
		unit, verb := "packages", "were"
		if s.notLookedUp == 1 {
			unit, verb = "package", "was"
		}
		fmt.Fprintf(&b, "%d %s %s not looked up because the query limit was reached.\n", s.notLookedUp, unit, verb)
	}
	if s.listCut {
		b.WriteString("The tracked-file list was cut at its size limit; some dependency files may not have been checked.\n")
	}
	return b.String()
}

func formatOSVIDs(ids []string, cut bool) string {
	valid := ids[:0]
	for _, id := range ids {
		if securityOSVID.MatchString(id) {
			valid = append(valid, id)
		}
	}
	ids = slices.Compact(valid)
	if len(ids) > 10 {
		extra := len(ids) - 10
		ids = ids[:10]
		if cut {
			return fmt.Sprintf("%s, %d more ids, list cut", strings.Join(ids, ", "), extra)
		}
		return fmt.Sprintf("%s, %d more ids", strings.Join(ids, ", "), extra)
	}
	if cut {
		if len(ids) == 0 {
			return "IDs unavailable, list cut"
		}
		return strings.Join(ids, ", ") + ", list cut"
	}
	if len(ids) == 0 {
		return "IDs unavailable"
	}
	return strings.Join(ids, ", ")
}

func maskSecurityPath(file string) string {
	if _, ok := logscrub.FindSecret(file); ok {
		return logscrub.ScrubString(file)
	}
	return file
}
