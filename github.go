package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// GH is a deliberately small GitHub REST client: App or PAT auth, and an
// ETag cache so unchanged polls come back 304 (free against the rate limit).
type GH struct {
	api  string
	hc   *http.Client
	cfg  *Config
	mu   sync.Mutex
	tok  string
	exp  time.Time
	perm map[string]string // what tok grants; nil when GitHub did not say
	key  *rsa.PrivateKey
	tags map[string]etagEntry

	// API accounting, and a shared-quota guard: an App installation's rate
	// limit is shared with whatever else uses it (the full hive), so once it
	// is exhausted hive-lite stops calling until the reset instead of adding
	// 403s to the pile.
	Stats       APIStats
	pausedUntil time.Time
}

type APIStats struct {
	Requests    int64     `json:"requests"`     // sent to GitHub
	NotModified int64     `json:"not_modified"` // 304s: free against the quota
	Limited     int64     `json:"rate_limited"` // 403/429 rate-limit responses
	Skipped     int64     `json:"skipped"`      // not sent: quota exhausted
	Remaining   int       `json:"quota_remaining"`
	Limit       int       `json:"quota_limit"`
	Reset       time.Time `json:"quota_reset"`
	Since       time.Time `json:"since"`
}

var errQuota = fmt.Errorf("github: installation quota exhausted, waiting for reset")

func (g *GH) APIStats() APIStats {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.Stats
}

// account records one response's rate-limit headers.
func (g *GH) account(resp *http.Response) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.Stats.Requests++
	if resp.StatusCode == http.StatusNotModified {
		g.Stats.NotModified++
	}
	if v, err := strconv.Atoi(resp.Header.Get("X-RateLimit-Remaining")); err == nil {
		g.Stats.Remaining = v
	}
	if v, err := strconv.Atoi(resp.Header.Get("X-RateLimit-Limit")); err == nil {
		g.Stats.Limit = v
	}
	if v, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
		g.Stats.Reset = time.Unix(v, 0)
	}
	if (resp.StatusCode == 403 || resp.StatusCode == 429) && (g.Stats.Remaining == 0 || resp.Header.Get("Retry-After") != "") {
		g.Stats.Limited++
		until := g.Stats.Reset
		if ra, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil {
			until = time.Now().Add(time.Duration(ra) * time.Second)
		}
		if until.Before(time.Now()) {
			until = time.Now().Add(time.Minute)
		}
		g.pausedUntil = until
	}
}

func (g *GH) paused() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if time.Now().Before(g.pausedUntil) {
		g.Stats.Skipped++
		return true
	}
	return false
}

type etagEntry struct {
	etag string
	body []byte
}

type HTTPError struct {
	Status int
	Body   string
}

func (e *HTTPError) Error() string { return fmt.Sprintf("github: HTTP %d: %s", e.Status, e.Body) }

func newGH(cfg *Config) (*GH, error) {
	g := &GH{Stats: APIStats{Since: time.Now()}, api: cfg.Forge.BaseURL, cfg: cfg, hc: &http.Client{Timeout: 60 * time.Second}, tags: map[string]etagEntry{}}
	if cfg.Forge.AppID != 0 {
		b, err := os.ReadFile(cfg.Forge.KeyFile)
		if err != nil {
			return nil, err
		}
		if g.key, err = parseRSAKey(b); err != nil {
			return nil, err
		}
	} else if os.Getenv(cfg.Forge.TokenEnv) == "" {
		return nil, fmt.Errorf("github: env %s is empty", cfg.Forge.TokenEnv)
	}
	return g, nil
}

func parseRSAKey(b []byte) (*rsa.PrivateKey, error) {
	blk, _ := pem.Decode(b)
	if blk == nil {
		return nil, errors.New("github: key file is not PEM")
	}
	if k, err := x509.ParsePKCS1PrivateKey(blk.Bytes); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(blk.Bytes)
	if err != nil {
		return nil, err
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("github: key is not RSA")
	}
	return rk, nil
}

func appJWT(appID int64, key *rsa.PrivateKey, now time.Time) (string, error) {
	enc := base64.RawURLEncoding
	hdr := enc.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims, _ := json.Marshal(map[string]any{"iat": now.Add(-60 * time.Second).Unix(), "exp": now.Add(9 * time.Minute).Unix(), "iss": fmt.Sprint(appID)})
	signing := hdr + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return signing + "." + enc.EncodeToString(sig), nil
}

// Token returns a token valid for at least five more minutes.
func (g *GH) Token(ctx context.Context) (string, error) {
	if g.key == nil {
		return os.Getenv(g.cfg.Forge.TokenEnv), nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.tok != "" && time.Until(g.exp) > 5*time.Minute {
		return g.tok, nil
	}
	jwt, err := appJWT(g.cfg.Forge.AppID, g.key, time.Now())
	if err != nil {
		return "", err
	}
	req, _ := http.NewRequestWithContext(ctx, "POST", fmt.Sprintf("%s/app/installations/%d/access_tokens", g.api, g.cfg.Forge.InstallationID), nil)
	req.Header.Set("Authorization", "Bearer "+jwt)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := g.hc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 201 {
		return "", &HTTPError{resp.StatusCode, trunc(string(b), 300)}
	}
	var out struct {
		Token       string            `json:"token"`
		ExpiresAt   time.Time         `json:"expires_at"`
		Permissions map[string]string `json:"permissions"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return "", err
	}
	g.tok, g.exp, g.perm = out.Token, out.ExpiresAt, out.Permissions
	return g.tok, nil
}

// permission is the access ("read", "write") that the App's current token has
// to name, or "" for none. known is false when that cannot be told: a plain
// token, or an answer without its permissions.
func (g *GH) permission(name string) (access string, known bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.key == nil || g.perm == nil {
		return "", false
	}
	return g.perm[name], true
}

// Do performs one request. GETs go through the ETag cache. out may be nil.
func (g *GH) Do(ctx context.Context, method, path string, in, out any) error {
	if g.paused() {
		return errQuota
	}
	tok, err := g.Token(ctx)
	if err != nil {
		return err
	}
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
	}
	url := path
	if !strings.HasPrefix(path, "http") {
		url = g.api + path
	}
	req, _ := http.NewRequestWithContext(ctx, method, url, body)
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if method == "GET" {
		g.mu.Lock()
		if e, ok := g.tags[url]; ok {
			req.Header.Set("If-None-Match", e.etag)
		}
		g.mu.Unlock()
	}
	resp, err := g.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	g.account(resp)
	b, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return err
	}
	if method == "GET" && resp.StatusCode == http.StatusNotModified {
		g.mu.Lock()
		b = g.tags[url].body
		g.mu.Unlock()
	} else if resp.StatusCode >= 300 {
		return &HTTPError{resp.StatusCode, trunc(string(b), 500)}
	} else if method == "GET" {
		if et := resp.Header.Get("ETag"); et != "" {
			g.mu.Lock()
			g.tags[url] = etagEntry{et, b}
			g.mu.Unlock()
		}
	}
	if out != nil && len(b) > 0 {
		return json.Unmarshal(b, out)
	}
	return nil
}

// Raw fetches a non-JSON body (job logs), following redirects.
func (g *GH) Raw(ctx context.Context, path string, max int64) (string, error) {
	tok, err := g.Token(ctx)
	if err != nil {
		return "", err
	}
	req, _ := http.NewRequestWithContext(ctx, "GET", g.api+path, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := g.hc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return "", &HTTPError{Status: resp.StatusCode}
	}
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if int64(len(b)) > max {
		b = b[int64(len(b))-max:]
	}
	return string(b), nil
}

// ---- the handful of resources hive-lite reads and writes ----

type Label struct {
	Name string `json:"name"`
}

type User struct {
	Login string `json:"login"`
}

type Issue struct {
	Number      int       `json:"number"`
	Title       string    `json:"title"`
	Body        string    `json:"body"`
	Labels      []Label   `json:"labels"`
	User        User      `json:"user"`
	HTMLURL     string    `json:"html_url"`
	PullRequest *struct{} `json:"pull_request"`
	UpdatedAt   string    `json:"updated_at"`
	State       string    `json:"state"`
	Assignees   []User    `json:"assignees"`
	// AuthorAssociation: the author's relation to the repo (OWNER, MEMBER...).
	AuthorAssociation string `json:"author_association"`
}

// maintainerFiled is the note for an issue a person with write access
// filed: their direction, however short, to research rather than send back
// (the maintainer, 2026-12-19, on compass#564, a one-line title: "If a
// maintainer opens an issue hive needs to research and see if there is a
// plausible good idea in there").
func maintainerFiled(is *Issue) string {
	if is == nil || !writer(is.AuthorAssociation) || strings.HasSuffix(is.User.Login, "[bot]") {
		return ""
	}
	return fmt.Sprintf("\nA maintainer (%s) filed this issue: it is their direction, however short. Do not send it back "+
		"for missing detail. Research it first: read the code, docs and decision records, and look up what it names "+
		"(search the web or GitHub when you can). Find the most plausible good idea in it, say in a sentence how you "+
		"read it, and take a clear first step that stays reversible: a spike, a prototype behind a flag, or a decision "+
		"record that weighs it against what is there now. Ask the maintainer only when no plausible reading survives "+
		"your research, or the readings conflict and the step cannot be undone, and then say what you found.\n", is.User.Login)
}

type PR struct {
	NodeID  string  `json:"node_id"`
	Number  int     `json:"number"`
	Title   string  `json:"title"`
	Body    string  `json:"body"`
	HTMLURL string  `json:"html_url"`
	Labels  []Label `json:"labels"`
	User    User    `json:"user"`
	// UpdatedAt: zero when the forge does not say (never "left").
	UpdatedAt time.Time `json:"updated_at"`
	// CreatedAt is zero when the forge does not say (treated as "just now").
	CreatedAt time.Time `json:"created_at"`
	Head      struct {
		Ref  string `json:"ref"`
		SHA  string `json:"sha"`
		Repo *struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

type Comment struct {
	ID                int64     `json:"id"`
	Body              string    `json:"body"`
	User              User      `json:"user"`
	AuthorAssociation string    `json:"author_association"`
	IssueURL          string    `json:"issue_url"`
	CreatedAt         time.Time `json:"created_at"`
	Reactions         struct {
		Rocket int `json:"rocket"`
	} `json:"reactions"`
}

type Review struct {
	ID                int64     `json:"id"`
	State             string    `json:"state"`
	Body              string    `json:"body"`
	User              User      `json:"user"`
	AuthorAssociation string    `json:"author_association"`
	SubmittedAt       time.Time `json:"submitted_at"`
}

type CheckRun struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	DetailsURL string `json:"details_url"`
	// StartedAt may be "" until the check starts (GitHub sends null).
	StartedAt string `json:"started_at"`
	// Since is set on a stuck check (CI.Stuck) only: when it was queued or
	// started. GitHub does not send it.
	Since string `json:"-"`
	// CompletedAt is "" while the check runs.
	CompletedAt string `json:"completed_at"`
	Output      struct {
		Title   string `json:"title"`
		Summary string `json:"summary"`
		// Text is where a check app other than Actions puts detail;
		// Pipelines-as-Code writes the failing step's log tail here.
		Text string `json:"text"`
	} `json:"output"`
	App *struct {
		ID   int64  `json:"id"`
		Slug string `json:"slug"`
	} `json:"app"`
	CheckSuite *struct {
		ID int64 `json:"id"`
	} `json:"check_suite"`
}

func hasLabel(ls []Label, name string) bool {
	for _, l := range ls {
		if strings.EqualFold(l.Name, name) {
			return true
		}
	}
	return false
}

func writer(assoc string) bool {
	switch assoc {
	case "OWNER", "MEMBER", "COLLABORATOR":
		return true
	}
	return false
}

func trunc(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return "…" + s[len(s)-n:]
}

func urlPathEscape(s string) string { return url.PathEscape(s) }

var failureMarkRE = regexp.MustCompile(`FAILURE|error:|Error:|FAILED:|fatal:|Command failed|exit code|^FAILED |--- FAIL|error\[|ERR!`)

// testCauseRE matches the lines test runners say with why a test failed, which
// failureMarkRE misses (#254).
var testCauseRE = regexp.MustCompile(strings.Join([]string{
	// GLib: a failed g_assert, a fatal g_error
	`ERROR:\S+:\d+:`, `Bail out!`, `ERROR \*\*:`,
	// Rust
	`\bpanicked at `,
}, "|"))

// testFailRE matches the lines that only say that, or how many, tests failed.
// A pattern must not match a runner's lines on skipped, passed and expected
// failures, nor a count of zero.
var testFailRE = regexp.MustCompile(strings.Join([]string{
	// meson: "13/300 suite / x  FAIL  0.31s  killed by signal 6", and its summary
	`^\s*\d+/\d+ .*\s(?:FAIL|TIMEOUT|ERROR|INTERRUPT|UNEXPECTEDPASS)\s+\d[\d.]*s\b`,
	`^\s*(?:Fail|Timeout|Unexpected Pass):\s+[1-9]`,
	// TAP
	`^\s*not ok\b`,
	// Rust: libtest, then nextest's "FAIL [   0.103s] x" or "SIGABRT [ …"
	`^test .* \.\.\. FAILED`, `^test result: FAILED`,
	`^\s*(?:TRY \d+ )?(?:FAIL|TIMEOUT|ABORT|SIG[A-Z]+)\s+\[\s*\d`,
}, "|"))

// tapExpectedRE matches the directive of a TAP "not ok" that is no failure.
var tapExpectedRE = regexp.MustCompile(`(?i)^\s*not ok\b.*# *(?:TODO|SKIP)\b`)

var ansiColorRE = regexp.MustCompile(`\x1b\[[\d;]*m`)

// plainLine is a log line without its prefix (stripTS) and its colors.
func plainLine(l string) string { return ansiColorRE.ReplaceAllString(stripTS(l), "") }

// marksFailure reports whether a log line says that something failed.
func marksFailure(l string) bool {
	l = plainLine(l)
	return marksCause(l) || testFailRE.MatchString(l) && !tapExpectedRE.MatchString(l)
}

// marksCause reports whether a plain log line says what failed, not only that
// a test did.
func marksCause(l string) bool { return failureMarkRE.MatchString(l) || testCauseRE.MatchString(l) }

var (
	// skipLineRE matches a line that reports one skipped test: "SKIP: x: …",
	// meson's "13/300 suite / x  SKIP  0.01s", TAP's "ok 3 # SKIP …", or exit
	// code 77, with which a test tells automake and meson that it was skipped.
	skipLineRE = regexp.MustCompile(strings.Join([]string{
		`^[\s\[(*-]*(?:SKIP(?:PED)?|[Ss]kip(?:ped)?)(?:[\s:\])]|$)`,
		`^\s*\d+/\d+ .*\sSKIP\s+\d[\d.]*s\b`,
		`(?i)^\s*(?:not )?ok\b.*# *SKIP\b`,
		`(?i)\bexit (?:code|status) 77\b`,
	}, "|"))
	// skipReportRE matches the line that heads or closes a list of skipped
	// tests: "10 skipped test(s), all explained".
	skipReportRE = regexp.MustCompile(`(?i)\bskipped tests?\b|\btests? skipped\b`)
	// listItemRE matches a line of such a list: indented or bulleted.
	listItemRE = regexp.MustCompile(`^(?:\s+|[*-] )\S`)
)

// showsFailure reports whether a check's text says what failed. The reasons in
// a list of skipped tests often name an error ("exit code 77", "Error: no
// display"): they do not count (#267).
func showsFailure(text string) bool {
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		lines[i] = plainLine(l)
	}
	skip := make([]bool, len(lines))
	for i, l := range lines {
		// "error: 2 skipped tests without a reason" is a failure itself
		if !skipReportRE.MatchString(l) || marksCause(l) {
			continue
		}
		for j := i + 1; j < len(lines) && listItemRE.MatchString(lines[j]); j++ {
			skip[j] = true
		}
		for j := i - 1; j >= 0 && listItemRE.MatchString(lines[j]); j-- {
			skip[j] = true
		}
	}
	for i, l := range lines {
		if !skip[i] && !skipLineRE.MatchString(l) && marksCause(l) {
			return true
		}
	}
	return false
}

// logPrefixRE matches what stripTS drops.
var logPrefixRE = regexp.MustCompile(`^(?:\[pod/[^\]\s]+\] )?(?:\d{4}-\d\d-\d\dT[\d:.]+Z ?)?`)

// stripTS drops what is put before every line of a log: the timestamp of an
// Actions job log, the "[pod/<pod>/<container>] " of kubectl logs --prefix.
func stripTS(l string) string { return l[len(logPrefixRE.FindString(l)):] }

// failureBlocks marks in blk the error blocks build tools print in full:
// Gradle's "* What went wrong:" through the next "* Try:", and pytest's
// "short test summary info" through its closing rule. At most 40 lines each.
func failureBlocks(lines []string, blk []bool) {
	for i := 0; i < len(lines); i++ {
		t := strings.TrimSpace(stripTS(lines[i]))
		var end func(string) bool
		switch {
		case strings.HasSuffix(t, "* What went wrong:"):
			end = func(l string) bool { return strings.HasPrefix(strings.TrimSpace(stripTS(l)), "* Try:") }
		case strings.Contains(t, "short test summary info"):
			end = func(l string) bool { return strings.HasPrefix(stripTS(l), "===") }
		default:
			continue
		}
		j := i
		for ; j < len(lines) && j < i+40; j++ {
			if j > i && end(lines[j]) {
				break
			}
			blk[j] = true
		}
		i = j
	}
}

// failureExcerpt picks what to show of a job log within budget bytes: the
// tools' error blocks (Gradle "What went wrong", pytest short summary), the
// lines matching failure markers with two lines of context each (merged,
// deduplicated), then a shorter tail. Build tools print long cleanups after
// the failure, so the tail alone often misses the cause. Without any of these
// lines the tail gets the whole budget.
func failureExcerpt(log string, budget int) string {
	if len(log) <= budget {
		return log
	}
	tl := tail(log, budget/3)
	head := log[:len(log)-(len(tl)-len("…"))]
	lines := strings.Split(head, "\n")
	keep := make([]bool, len(lines))
	blk := make([]bool, len(lines))
	failureBlocks(lines, blk)
	for i, l := range lines {
		if marksFailure(l) {
			for j := max(0, i-2); j <= min(len(lines)-1, i+2); j++ {
				keep[j] = true
			}
		}
	}
	room := budget - len(tl) - 8
	// error blocks first: up to two thirds of the room; markers get the rest
	blkRoom, used := room*2/3, 0
	cut := false
	for i, l := range lines {
		if !blk[i] {
			continue
		}
		n := len(trunc(l, 300)) + 1
		if i == 0 || !blk[i-1] {
			n += 4 // gap marker "…\n"
		}
		if cut || used+n > blkRoom {
			cut = true // stop at the first line that does not fit: no holes
			blk[i] = false
			continue
		}
		used += n
	}
	mroom := room - used
	var b strings.Builder
	seen := map[string]bool{}
	gap := false
	mused := 0
	for i, l := range lines {
		if !keep[i] && !blk[i] {
			gap = true
			continue
		}
		l = trunc(l, 300)
		if seen[l] && !blk[i] {
			continue
		}
		n := len(l) + 1
		g := gap && b.Len() > 0
		if g {
			n += 4
		}
		if !blk[i] {
			if mused+n > mroom {
				continue
			}
			mused += n
		}
		seen[l] = true
		if g {
			b.WriteString("…\n")
		}
		gap = false
		b.WriteString(l + "\n")
	}
	if b.Len() == 0 {
		return tail(log, max(0, budget-len("…")))
	}
	return b.String() + "…\n" + strings.TrimPrefix(tl, "…")
}
