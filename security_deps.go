package main

import (
	"bufio"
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
	notRead     int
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
	} `json:"packages"`
}

func parseSecurityDependencies(file, text string) ([]securityDependency, error) {
	if strings.TrimSpace(text) == "" {
		return nil, errors.New("empty dependency file")
	}
	switch path.Base(file) {
	case "go.mod":
		return parseGoModDependencies(text)
	case "Cargo.lock":
		return parseCargoDependencies(text)
	case "package-lock.json":
		return parseNPMDependencies(text)
	default:
		return nil, errors.New("unsupported dependency file")
	}
}

func parseGoModDependencies(text string) ([]securityDependency, error) {
	var deps []securityDependency
	replaced := map[string]bool{}
	block := ""
	seenModule := false
	scanner := bufio.NewScanner(strings.NewReader(text))
	scanner.Buffer(make([]byte, 4096), secretFileBytes)
	for scanner.Scan() {
		line := strings.TrimSpace(stripGoComment(scanner.Text()))
		if line == "" {
			continue
		}
		if block != "" {
			if line == ")" {
				block = ""
				continue
			}
			fields, err := goModFields(line)
			if err != nil {
				return nil, err
			}
			switch block {
			case "require":
				if len(fields) != 2 {
					return nil, errors.New("invalid require directive")
				}
				deps = append(deps, securityDependency{ecosystem: "Go", name: fields[0], version: fields[1]})
			case "replace":
				name, err := replacedModule(fields)
				if err != nil {
					return nil, err
				}
				replaced[name] = true
			case "exclude":
				if len(fields) != 2 {
					return nil, errors.New("invalid exclude directive")
				}
			case "retract":
				if len(fields) == 0 {
					return nil, errors.New("invalid retract directive")
				}
			case "godebug":
				if len(fields) != 1 || !strings.Contains(fields[0], "=") {
					return nil, errors.New("invalid godebug directive")
				}
			case "tool":
				if len(fields) != 1 {
					return nil, errors.New("invalid tool directive")
				}
			}
			continue
		}

		fields, err := goModFields(line)
		if err != nil {
			return nil, err
		}
		switch {
		case len(fields) == 2 && fields[1] == "(" &&
			slices.Contains([]string{"require", "replace", "exclude", "retract", "godebug", "tool"}, fields[0]):
			block = fields[0]
		case len(fields) == 3 && fields[0] == "require":
			deps = append(deps, securityDependency{ecosystem: "Go", name: fields[1], version: fields[2]})
		case len(fields) > 0 && fields[0] == "replace":
			name, err := replacedModule(fields[1:])
			if err != nil {
				return nil, err
			}
			replaced[name] = true
		case len(fields) == 2 && fields[0] == "module":
			if seenModule {
				return nil, errors.New("duplicate module directive")
			}
			seenModule = true
		case len(fields) == 2 && (fields[0] == "go" || fields[0] == "toolchain" || fields[0] == "tool"):
		case len(fields) == 3 && fields[0] == "exclude":
		case len(fields) >= 2 && fields[0] == "retract":
		case len(fields) == 2 && fields[0] == "godebug" && strings.Contains(fields[1], "="):
		default:
			return nil, errors.New("invalid go.mod directive")
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if block != "" {
		return nil, errors.New("unterminated go.mod block")
	}
	if !seenModule {
		return nil, errors.New("go.mod has no module directive")
	}
	out := deps[:0]
	for _, dep := range deps {
		if !replaced[dep.name] && dep.name != "" && dep.version != "" {
			out = append(out, dep)
		}
	}
	sortSecurityDependencies(out)
	return out, nil
}

func stripGoComment(line string) string {
	quoted, escaped := false, false
	for i := 0; i+1 < len(line); i++ {
		switch line[i] {
		case '\\':
			if quoted {
				escaped = !escaped
			}
		case '"':
			if !escaped {
				quoted = !quoted
			}
			escaped = false
		case '/':
			if !quoted && line[i+1] == '/' {
				return line[:i]
			}
			escaped = false
		default:
			escaped = false
		}
	}
	return line
}

func goModFields(line string) ([]string, error) {
	fields := strings.Fields(line)
	for i, field := range fields {
		if strings.HasPrefix(field, `"`) {
			value, err := strconv.Unquote(field)
			if err != nil {
				return nil, err
			}
			fields[i] = value
		}
	}
	return fields, nil
}

func replacedModule(fields []string) (string, error) {
	arrow := slices.Index(fields, "=>")
	if !((arrow == 1 && (len(fields) == 3 || len(fields) == 4)) ||
		(arrow == 2 && (len(fields) == 4 || len(fields) == 5))) {
		return "", errors.New("invalid replace directive")
	}
	return fields[0], nil
}

func parseCargoDependencies(text string) ([]securityDependency, error) {
	var lock cargoLock
	if err := toml.Unmarshal([]byte(text), &lock); err != nil {
		return nil, err
	}
	var deps []securityDependency
	for _, pkg := range lock.Package {
		if pkg.Name == "" || pkg.Version == "" || !isCratesIORegistry(pkg.Source) {
			continue
		}
		deps = append(deps, securityDependency{ecosystem: "crates.io", name: pkg.Name, version: pkg.Version})
	}
	sortSecurityDependencies(deps)
	return deps, nil
}

func isCratesIORegistry(source string) bool {
	return source == "registry+https://github.com/rust-lang/crates.io-index" ||
		source == "sparse+https://index.crates.io/" ||
		source == "registry+https://index.crates.io/"
}

func parseNPMDependencies(text string) ([]securityDependency, error) {
	var lock npmLock
	if err := json.Unmarshal([]byte(text), &lock); err != nil {
		return nil, err
	}
	if lock.LockfileVersion != 2 && lock.LockfileVersion != 3 {
		return nil, errors.New("unsupported package-lock version")
	}
	if lock.Packages == nil {
		return nil, errors.New("package-lock has no packages map")
	}
	var deps []securityDependency
	for key, pkg := range lock.Packages {
		if pkg.Version == "" || !isNPMRegistryURL(pkg.Resolved) {
			continue
		}
		name := pkg.Name
		if name == "" {
			i := strings.LastIndex(key, "node_modules/")
			if i < 0 {
				continue
			}
			name = key[i+len("node_modules/"):]
		}
		if name == "" {
			continue
		}
		deps = append(deps, securityDependency{ecosystem: "npm", name: name, version: pkg.Version})
	}
	sortSecurityDependencies(deps)
	return deps, nil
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
		deps, err := parseSecurityDependencies(file, text)
		if err != nil {
			found.notRead++
			continue
		}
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
			b.WriteString("Code found no vulnerable version matches.\n")
		}
	} else {
		b.WriteString("<untrusted>\n")
		b.WriteString(list.String())
		b.WriteString("</untrusted>\n")
	}
	if leftOut > 0 {
		fmt.Fprintf(&b, "%d matching file/package lines were left out.\n", leftOut)
	}
	if s.notRead > 0 {
		fmt.Fprintf(&b, "%d dependency files were not read or did not parse.\n", s.notRead)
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
