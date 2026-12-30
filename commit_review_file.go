package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode"
)

type FiledFinding struct {
	Number  int    `json:"number"`
	Private bool   `json:"private"`
	Issue   int    `json:"issue,omitempty"`
	GHSA    string `json:"ghsa_id,omitempty"`
	Existed bool   `json:"existed"`
	Warning string `json:"warning,omitempty"`
	Error   string `json:"error,omitempty"`
}

const (
	kindIssue     = "issue"
	kindAdvisory  = "advisory"
	kindReference = "reference"
	kindIntent    = "advisory-intent"
)

const advisoryPermission = "the App most likely lacks the permission `repository_advisories: write`"

var severityRank = []string{"none", "low", "medium", "high", "critical"}

var (
	reviewRunRE = regexp.MustCompile(`^[0-9A-Za-z]+(?:[._-][0-9A-Za-z]+)*$`)
	ghsaRE      = regexp.MustCompile(`^GHSA(?:-[0-9a-z]{4}){3}$`)
	nextLinkRE  = regexp.MustCompile(`<([^>]+)>;[^,]*\brel="next"`)
	entityRE    = regexp.MustCompile(`&(?:#\d|#[xX][0-9a-fA-F]|[A-Za-z][A-Za-z0-9]*;)`)
	issueRefRE  = regexp.MustCompile(`(?i)(#|(?:^|[^0-9a-z])gh\\?-|/(?:issues|pull|pulls|discussions)\\?/)(\d)`)
)

func reviewMarker(run string, n int, kind string) string {
	return fmt.Sprintf("<!-- hive-lite:security-review run=%s finding=%d kind=%s -->", run, n, kind)
}

var filedMarkerRE = regexp.MustCompile(`^<!-- hive-lite:security-review run=[0-9A-Za-z._-]+ finding=[0-9]+ kind=(?:` + kindIssue + `|` + kindReference + `) -->\s*(?:\n|$)`)

func reviewFP(run string, n int, kind string) string {
	return fmt.Sprintf("security-review:%s:%d:%s", run, n, kind)
}

type advisory struct {
	GHSA        string          `json:"ghsa_id"`
	Description string          `json:"description"`
	Author      *User           `json:"author"`
	Submission  json.RawMessage `json:"submission"`
}

type reviewFiler struct {
	f    *Forge
	rep  *CommitReview
	repo string
	gate int
	self string

	issues   func() ([]Issue, error)
	advisory func() ([]advisory, error)
}

func (f *Forge) FileCommitReview(ctx context.Context, rep *CommitReview, gate int, bar string) ([]FiledFinding, error) {
	if gate <= 0 {
		return nil, errors.New("-gate: give the number of the gate issue")
	}
	return f.fileFindings(ctx, rep, gate, bar, nil)
}

func (f *Forge) fileFindings(ctx context.Context, rep *CommitReview, gate int, bar string, only []int) ([]FiledFinding, error) {
	limit := slices.Index(severityRank, bar)
	if limit < 1 {
		return nil, fmt.Errorf("-private-from %q: give the repository's blocking bar: low, medium, high or critical", bar)
	}
	if f.cfg.mode() == "advisory" {
		return nil, errors.New("advisory mode forbids filing findings")
	}
	repo, managed := f.cfg.managedRepo(rep.Repo)
	switch {
	case !managed:
		return nil, fmt.Errorf("%q is not a repository hive-lite manages (forge.repos)", rep.Repo)
	case !fullSHARE.MatchString(rep.Commit):
		return nil, errors.New("the report's commit is not a full 40-character commit SHA")
	case len(rep.RunID) > 100 || !reviewRunRE.MatchString(rep.RunID):
		return nil, errors.New("the report's run_id is missing or malformed")
	}
	findings := slices.Clone(rep.Findings)
	for i := range findings {
		fd := &findings[i]
		score, err := cvss31(fd.CVSS.Vector)
		if err != nil {
			return nil, fmt.Errorf("finding %d: its vector is not a CVSS v3.1 base vector", i+1)
		}
		if strings.TrimSpace(fd.Title) == "" {
			return nil, fmt.Errorf("finding %d has no title", i+1)
		}
		fd.CVSS.Score, fd.Severity = score, cvssSeverity(score)
	}
	if gate > 0 {
		is, err := f.GetIssue(ctx, repo, gate)
		switch {
		case err != nil:
			return nil, fmt.Errorf("read the gate issue %s#%d: %w", repo, gate, err)
		case is.Number != gate:
			return nil, fmt.Errorf("the gate %s#%d is not an issue of that repository", repo, gate)
		case is.PullRequest != nil:
			return nil, fmt.Errorf("the gate %s#%d is a pull request, not an issue", repo, gate)
		}
	}
	self, err := f.gh.self(ctx)
	if err != nil {
		return nil, fmt.Errorf("find hive-lite's own account, to recognise what it filed before: %w", err)
	}

	rf := &reviewFiler{f: f, rep: rep, repo: repo, gate: gate, self: self,
		issues:   listOnce[Issue](ctx, f.gh, "/repos/"+repo+"/issues?state=all&sort=created&direction=asc&per_page=100"),
		advisory: listOnce[advisory](ctx, f.gh, "/repos/"+repo+"/security-advisories?per_page=100")}
	out := []FiledFinding{}
	var errs []error
	for i, fd := range findings {
		if only != nil && !slices.Contains(only, i+1) {
			continue
		}
		fd, secret := fd.withoutSecrets()
		filed := FiledFinding{Number: i + 1, Private: fd.Private || slices.Index(severityRank, fd.Severity) >= limit || secret}
		if filed.Private {
			err = rf.private(ctx, fd, &filed)
		} else {
			err = rf.public(ctx, fd, &filed)
		}
		if err != nil {
			filed.Error = err.Error()
			errs = append(errs, fmt.Errorf("finding %d: %w", filed.Number, err))
		}
		out = append(out, filed)
	}
	return out, errors.Join(errs...)
}

func (rf *reviewFiler) public(ctx context.Context, fd SecurityFinding, filed *FiledFinding) error {
	n, err := rf.findIssue(filed.Number, kindIssue)
	if err != nil {
		return err
	}
	if n > 0 {
		filed.Issue, filed.Existed = n, true
		return nil
	}
	ref, err := rf.findIssue(filed.Number, kindReference)
	if err != nil {
		return err
	}
	errPrivate := errors.New("not published: an earlier run filed it privately, or tried to, under a lower -private-from; run the command with that bar again")
	if ref > 0 {
		return errPrivate
	}
	for _, kind := range []string{kindIntent, kindAdvisory} {
		if was, err := rf.stored(filed.Number, kind); err != nil {
			return err
		} else if was {
			return errPrivate
		}
	}
	var unseen string
	switch _, held, err := rf.findAdvisory(filed.Number); {
	case held:
		return errPrivate
	case noAccess(err):
		unseen = fmt.Sprintf("they cannot be listed (%v); %s", bare(err), advisoryPermission)
	case err != nil:
		return fmt.Errorf("not filed: the repository's security advisories cannot be listed, to see whether one holds it: %w", bare(err))
	default:
		unseen = rf.draftsUnseen()
	}
	prefix := "security-review: "
	if rf.gate == 0 {
		prefix = "security-scan: "
	}
	filed.Issue, err = rf.createIssue(ctx, filed.Number, kindIssue,
		prefix+inertLine(fd.Title, 200), rf.details(fd))
	if err == nil && unseen != "" {
		filed.Warning = "an earlier private filing by another host may have gone unnoticed, as the repository's draft security advisories were not checked: " + unseen
	}
	return err
}

func (rf *reviewFiler) draftsUnseen() string {
	owner, _, _ := strings.Cut(rf.repo, "/")
	switch access, known := rf.f.gh.permission(owner, "repository_advisories"); {
	case !known:
		return "GitHub does not say whether hive-lite's token can see them"
	case access == "":
		return "the App lacks the permission `repository_advisories: write`"
	}
	return ""
}

func (rf *reviewFiler) private(ctx context.Context, fd SecurityFinding, filed *FiledFinding) error {
	open, err := rf.findIssue(filed.Number, kindIssue)
	if err != nil {
		return err
	}
	if open > 0 {
		return fmt.Errorf("an earlier run filed it publicly as #%d, under a higher -private-from or before its text was checked for secrets: a person must decide", open)
	}
	ref, err := rf.findIssue(filed.Number, kindReference)
	if err != nil {
		return err
	}
	ghsa, held, err := rf.findAdvisory(filed.Number)
	if err != nil {
		return fmt.Errorf("blocking, and not filed: the repository's security advisories cannot be listed (%w); %s", bare(err), advisoryPermission)
	}
	filed.Existed = held && ref > 0
	if !held {
		made, err := rf.stored(filed.Number, kindAdvisory)
		if err != nil {
			return err
		}
		if ref > 0 || made {
			filed.Issue = ref
			return fmt.Errorf("its advisory was created before, but is not in the list now, and no second one is made: look at the repository's advisories; %s", advisoryPermission)
		}
		if ghsa, err = rf.createAdvisory(ctx, fd, filed.Number); err != nil {
			return err
		}
	}
	if !ghsaRE.MatchString(ghsa) {
		return errors.New("the draft advisory exists, but GitHub's answer has no valid GHSA id for it: run the command again")
	}
	filed.GHSA = ghsa
	if rf.gate == 0 {
		filed.Existed = held
		return nil
	}
	if ref > 0 {
		filed.Issue = ref
		return nil
	}
	filed.Issue, err = rf.createIssue(ctx, filed.Number, kindReference,
		fmt.Sprintf("security-review: blocking finding %d of review %s", filed.Number, rf.rep.RunID),
		fmt.Sprintf("Refs #%d\n\nA blocking finding is tracked privately in the draft security advisory %s.\n", rf.gate, filed.GHSA))
	if err != nil {
		return fmt.Errorf("its advisory exists, but the public reference to it was not created: %w", err)
	}
	return nil
}

func (rf *reviewFiler) createAdvisory(ctx context.Context, fd SecurityFinding, n int) (string, error) {
	tried, err := rf.stored(n, kindIntent)
	if err != nil {
		return "", err
	}
	intent, mark := reviewFP(rf.rep.RunID, n, kindIntent), max(rf.gate, 1)
	if err := rf.f.store.SetFollowUp(rf.repo, intent, mark, rf.repo, rf.gate); err != nil {
		return "", fmt.Errorf("blocking, and not filed: the store cannot record it: %w", err)
	}
	var made advisory
	err = rf.f.write(ctx, "", "POST", "/repos/"+rf.repo+"/security-advisories", rf.repo, map[string]any{
		"summary":            inertLine(fd.Title, 200),
		"description":        reviewMarker(rf.rep.RunID, n, kindAdvisory) + "\n" + rf.details(fd),
		"cvss_vector_string": fd.CVSS.Vector,
		"vulnerabilities":    []any{map[string]any{"package": map[string]any{"ecosystem": "other", "name": rf.repo}}},
	}, &made)
	if err != nil {
		var he *HTTPError
		if !errors.As(err, &he) || he.Status < 400 || he.Status >= 500 {
			return "", fmt.Errorf("blocking, and GitHub did not confirm the draft advisory (%w): run the command again with the same -private-from; if it keeps failing, %s", bare(err), advisoryPermission)
		}
		if !tried {
			_ = rf.f.store.SetFollowUp(rf.repo, intent, 0, rf.repo, rf.gate)
		}
		return "", fmt.Errorf("blocking, and not filed: the draft advisory was not created (%w); %s", bare(err), advisoryPermission)
	}
	_ = rf.f.store.SetFollowUp(rf.repo, reviewFP(rf.rep.RunID, n, kindAdvisory), mark, rf.repo, rf.gate)
	return made.GHSA, nil
}

func (rf *reviewFiler) stored(n int, kind string) (bool, error) {
	is, err := rf.f.store.LookupFollowUp(rf.repo, reviewFP(rf.rep.RunID, n, kind))
	if err != nil {
		return false, fmt.Errorf("not filed: the store cannot say whether it already is: %w", err)
	}
	return is > 0, nil
}

func (rf *reviewFiler) findAdvisory(n int) (ghsa string, held bool, err error) {
	all, err := rf.advisory()
	if err != nil {
		return "", false, err
	}
	for _, a := range all {
		if hasMarker(a.Description, reviewMarker(rf.rep.RunID, n, kindAdvisory)) && rf.wroteAdvisory(a) {
			return a.GHSA, true, nil
		}
	}
	return "", false, nil
}

func (rf *reviewFiler) createIssue(ctx context.Context, n int, kind, title, body string) (int, error) {
	is, err := rf.f.CreateIssue(ctx, "", rf.repo, title, reviewMarker(rf.rep.RunID, n, kind)+"\n"+body, nil)
	if err != nil {
		return 0, err
	}
	if is <= 0 {
		return 0, errors.New("GitHub's answer has no issue number")
	}
	rf.f.store.SetFollowUp(rf.repo, reviewFP(rf.rep.RunID, n, kind), is, rf.repo, rf.gate)
	return is, nil
}

func (rf *reviewFiler) findIssue(n int, kind string) (int, error) {
	fp := reviewFP(rf.rep.RunID, n, kind)
	if is := rf.f.store.FollowUp(rf.repo, fp); is > 0 {
		return is, nil
	}
	all, err := rf.issues()
	if err != nil {
		return 0, fmt.Errorf("not filed: the repository's issues cannot be listed, to see whether it already is: %w", err)
	}
	for _, is := range all {
		if is.PullRequest == nil && strings.EqualFold(is.User.Login, rf.self) && hasMarker(is.Body, reviewMarker(rf.rep.RunID, n, kind)) {
			rf.f.store.SetFollowUp(rf.repo, fp, is.Number, rf.repo, rf.gate)
			return is.Number, nil
		}
	}
	return 0, nil
}

func (rf *reviewFiler) wroteAdvisory(a advisory) bool {
	if a.Author != nil && a.Author.Login != "" {
		return strings.EqualFold(a.Author.Login, rf.self)
	}
	return len(a.Submission) == 0 || string(a.Submission) == "null"
}

func (rf *reviewFiler) details(fd SecurityFinding) string {
	var s strings.Builder
	source := "an independent security review"
	if rf.gate > 0 {
		fmt.Fprintf(&s, "Refs #%d\n\n", rf.gate)
	} else {
		source = "a scheduled security scan"
	}
	for _, kv := range [][2]string{
		{"Severity", fmt.Sprintf("%s (CVSS v3.1 score %.1f)", fd.Severity, fd.CVSS.Score)},
		{"CVSS vector", "`" + fd.CVSS.Vector + "`"},
		{"Enforcement point", inertLine(fd.EnforcementPoint, 1000)},
		{"Location", inertLine(fd.Location, 1000)},
		{"Suggested milestone", inertLine(fd.TargetMilestone, 200)},
		{"Reviewed commit", rf.rep.Commit},
		{"Reviewer", fmt.Sprintf("model %s, family %s", inertLine(rf.rep.Model, 200), inertLine(rf.rep.Family, 200))},
	} {
		if kv[1] != "" {
			fmt.Fprintf(&s, "- **%s:** %s\n", kv[0], kv[1])
		}
	}
	const cut = "\n\n(cut here: the saved report has the rest)"
	fmt.Fprintf(&s, "\nAn agent wrote this finding in %s (run %s).\n\n### Description\n\n%s\n",
		source, rf.rep.RunID, cutRunes(inertText(fd.Description), 50000, cut))
	if fd.Evidence != "" {
		fmt.Fprintf(&s, "\n### Evidence\n\n%s\n", cutRunes(inertText(fd.Evidence), 6000, cut))
	}
	if fd.Verify != "" {
		fmt.Fprintf(&s, "\n### How to verify\n\n%s\n", cutRunes(inertText(fd.Verify), 3000, cut))
	}
	return s.String()
}

func noControls(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, s)
}

func inertText(s string) string {
	s = noControls(s)
	s = entityRE.ReplaceAllStringFunc(s, func(m string) string {
		if u := html.UnescapeString(m); m[1] != '#' && (u == m || strings.HasSuffix(u, ";")) {
			return m
		}
		return "&\u200b" + m[1:]
	})
	s = issueRefRE.ReplaceAllString(s, "$1\u200b$2")
	return strings.NewReplacer("@", "@\u200b", "<!--", "<\u200b!--", "-->", "--\u200b>").Replace(s)
}

func inertLine(s string, n int) string {
	return cutRunes(inertText(strings.Join(strings.Fields(s), " ")), n, "…")
}

func cutRunes(s string, n int, mark string) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + mark
	}
	return s
}

func hasMarker(body, marker string) bool {
	for line := range strings.Lines(body) {
		if strings.TrimSpace(line) == marker {
			return true
		}
	}
	return false
}

func bare(err error) error {
	var he *HTTPError
	if errors.As(err, &he) {
		return fmt.Errorf("github: HTTP %d", he.Status)
	}
	return err
}

func noAccess(err error) bool {
	var he *HTTPError
	return errors.As(err, &he) && (he.Status == 403 || he.Status == 404) && !strings.Contains(strings.ToLower(he.Body), "rate limit")
}

func (g *GH) self(ctx context.Context) (string, error) {
	path, tok := "/user", ""
	var err error
	if g.key != nil {
		path = "/app"
		tok, err = appJWT(g.cfg.Forge.AppID, g.key, time.Now())
	} else {
		tok, err = g.Token(ctx)
	}
	if err != nil {
		return "", err
	}
	var who struct{ Login, Slug string }
	if _, err := g.page(ctx, g.api+path, tok, &who); err != nil {
		return "", err
	}
	if g.key != nil && who.Slug != "" {
		return who.Slug + "[bot]", nil
	}
	if g.key == nil && who.Login != "" {
		return who.Login, nil
	}
	return "", errors.New("github: the answer names no account")
}

func (g *GH) page(ctx context.Context, url, tok string, out any) (string, error) {
	if g.paused() {
		return "", errQuota
	}
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := g.hc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	g.account(resp)
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", &HTTPError{resp.StatusCode, trunc(string(b), 500)}
	}
	if err := json.Unmarshal(b, out); err != nil {
		return "", err
	}
	if m := nextLinkRE.FindStringSubmatch(resp.Header.Get("Link")); m != nil {
		return m[1], nil
	}
	return "", nil
}

func listOnce[T any](ctx context.Context, g *GH, path string) func() ([]T, error) {
	var (
		all  []T
		err  error
		done bool
	)
	return func() ([]T, error) {
		if !done {
			all, err = listLinked[T](ctx, g, path)
			done = true
		}
		return all, err
	}
}

func listLinked[T any](ctx context.Context, g *GH, path string) ([]T, error) {
	api, err := url.Parse(g.api)
	if err != nil {
		return nil, err
	}
	var all []T
	seen := map[string]bool{}
	// A next link names the repository by id, so only path names the owner.
	owner := g.ownerOf(ctx, path, nil)
	for next := g.api + path; next != ""; {
		u, err := url.Parse(next)
		if err != nil || u.Scheme != api.Scheme || u.Host != api.Host || seen[next] {
			return nil, errors.New("github: the list's next page is not a new page of the API")
		}
		seen[next] = true
		tok, err := g.TokenFor(ctx, owner)
		if err != nil {
			return nil, err
		}
		var pg []T
		if next, err = g.page(ctx, next, tok, &pg); err != nil {
			return nil, err
		}
		all = append(all, pg...)
	}
	return all, nil
}

func cmdReviewFile(cfgPath, path string, gate int, bar string, out io.Writer) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("-report: %w", err)
	}
	var rep CommitReview
	if err := json.Unmarshal(b, &rep); err != nil {
		return fmt.Errorf("-report %s is not a saved review: %w", path, err)
	}
	a, err := open(cfgPath, true)
	if err != nil {
		return err
	}
	defer a.store.Close()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	filed, err := a.forge.FileCommitReview(ctx, &rep, gate, bar)
	if filed == nil {
		return err
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return errors.Join(err, enc.Encode(map[string]any{"findings": filed}))
}
