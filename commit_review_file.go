package main

// Filing the findings of a finished review-only run (tuna-os/hive-lite#262).
// `hive-lite review-file` reads a saved report, runs no agent, and files each
// finding once: as a public issue below the repository's blocking bar, and as
// a draft security advisory plus a neutral public reference at or above it, or
// when its text seems to hold a secret (finding_secrets.go).
// The scheduled scan (security_scan.go) files its findings the same way.
// It fails closed: a blocking finding that cannot be filed privately is
// reported by its number alone, and nothing about it is published.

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

// FiledFinding says where one finding of the report is tracked.
type FiledFinding struct {
	Number  int    `json:"number"` // its place in the report, from 1
	Private bool   `json:"private"`
	Issue   int    `json:"issue,omitempty"`   // the finding's issue, or the neutral reference to a private one
	GHSA    string `json:"ghsa_id,omitempty"` // the draft advisory of a private one
	Existed bool   `json:"existed"`           // all of it was there before: this run created nothing
	Warning string `json:"warning,omitempty"` // filed, but a check could not be made
	Error   string `json:"error,omitempty"`
}

// The kinds of item a finding is filed as.
const (
	kindIssue     = "issue"     // a finding below the bar
	kindAdvisory  = "advisory"  // a blocking finding
	kindReference = "reference" // the public pointer to an advisory
	// kindIntent is only in the store: an advisory was asked for, and GitHub
	// has not clearly refused it. It is there even if the answer got lost.
	kindIntent = "advisory-intent"
)

const advisoryPermission = "the App most likely lacks the permission `repository_advisories: write`"

// severityRank orders the severities; "none" is below every bar.
var severityRank = []string{"none", "low", "medium", "high", "critical"}

var (
	// reviewRunRE is a run id that is safe inside a marker, a title and a URL.
	reviewRunRE = regexp.MustCompile(`^[0-9A-Za-z]+(?:[._-][0-9A-Za-z]+)*$`)
	ghsaRE      = regexp.MustCompile(`^GHSA(?:-[0-9a-z]{4}){3}$`)
	nextLinkRE  = regexp.MustCompile(`<([^>]+)>;[^,]*\brel="next"`)
	// A numeric character reference works without its semicolon in raw HTML.
	entityRE = regexp.MustCompile(`&(?:#\d|#[xX][0-9a-fA-F]|[A-Za-z][A-Za-z0-9]*;)`)
	// The forms GitHub links to an issue or PR: #14 and o/r#14, GH-14, and a
	// URL. Markdown drops a backslash before punctuation, so each may hold one.
	issueRefRE = regexp.MustCompile(`(?i)(#|(?:^|[^0-9a-z])gh\\?-|/(?:issues|pull|pulls|discussions)\\?/)(\d)`)
)

// reviewMarker is the hidden marker of an item. It names the finding by its
// number only: a hash of its text would let someone confirm a guess.
func reviewMarker(run string, n int, kind string) string {
	return fmt.Sprintf("<!-- hive-lite:security-review run=%s finding=%d kind=%s -->", run, n, kind)
}

// filedMarkerRE is the first line of an issue that createIssue made.
var filedMarkerRE = regexp.MustCompile(`^<!-- hive-lite:security-review run=[0-9A-Za-z._-]+ finding=[0-9]+ kind=(?:` + kindIssue + `|` + kindReference + `) -->\s*(?:\n|$)`)

// reviewFP is the same key in the store's follow_ups table.
func reviewFP(run string, n int, kind string) string {
	return fmt.Sprintf("security-review:%s:%d:%s", run, n, kind)
}

type advisory struct {
	GHSA        string          `json:"ghsa_id"`
	Description string          `json:"description"`
	Author      *User           `json:"author"`
	Submission  json.RawMessage `json:"submission"` // set on a report from outside
}

// reviewFiler files the findings of one report.
type reviewFiler struct {
	f    *Forge
	rep  *CommitReview
	repo string
	gate int    // 0: a scheduled scan's report, which has no gate issue
	self string // the login hive-lite writes as

	issues   func() ([]Issue, error)
	advisory func() ([]advisory, error)
}

// FileCommitReview files the findings of rep. Nothing is written when the
// request does not check out. A finding that fails does not stop the others;
// the error then names each one that failed, by its number.
func (f *Forge) FileCommitReview(ctx context.Context, rep *CommitReview, gate int, bar string) ([]FiledFinding, error) {
	if gate <= 0 {
		return nil, errors.New("-gate: give the number of the gate issue")
	}
	return f.fileFindings(ctx, rep, gate, bar, nil)
}

// fileFindings files the findings of rep whose numbers are in only; nil: all.
// Gate 0 is for a scheduled scan: there is no gate issue to refer to, and a
// blocking finding gets its draft advisory alone, with no public reference.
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
	// The report is a file anyone may have edited: score and severity come
	// from the vectors. The errors quote nothing, as the finding may be a
	// blocking one.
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
		fd, secret := fd.withoutSecrets() // nothing below sees them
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

// public files a finding below the bar as an issue, unless an earlier run with
// a lower bar kept it private, or may have.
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
	// The store may be another host's, so the advisories themselves decide.
	// If hive-lite may not see the drafts it still files, and says so: it
	// then creates no advisories either, and a repository may have no blocking
	// findings at all.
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

// draftsUnseen says why the advisories' list, which GitHub did answer, may lack
// the drafts, or "" if it has them. The answer itself does not tell: anyone can
// list a public repository's advisories, and gets the published ones.
func (rf *reviewFiler) draftsUnseen() string {
	switch access, known := rf.f.gh.permission("repository_advisories"); {
	case !known:
		return "GitHub does not say whether hive-lite's token can see them"
	case access == "":
		return "the App lacks the permission `repository_advisories: write`"
	}
	return "" // "read" is enough to see them
}

// private files a blocking finding as a draft advisory, then the neutral
// reference. Its errors must hold none of the finding's text.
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
		// The list may lack the drafts (draftsUnseen). That makes no second
		// one: a token that cannot see them is refused creating one too.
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
	if !ghsaRE.MatchString(ghsa) { // it goes into a public issue
		return errors.New("the draft advisory exists, but GitHub's answer has no valid GHSA id for it: run the command again")
	}
	filed.GHSA = ghsa
	if rf.gate == 0 { // no public reference: it would tell that there is a hole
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

// createAdvisory creates the draft advisory of finding n and returns its GHSA
// id. The intent is stored first, and stays unless GitHub clearly refuses: an
// answer that got lost must not let a later run publish the finding.
func (rf *reviewFiler) createAdvisory(ctx context.Context, fd SecurityFinding, n int) (string, error) {
	tried, err := rf.stored(n, kindIntent)
	if err != nil {
		return "", err
	}
	// The advisory has no issue number: only that the row is not 0 counts.
	intent, mark := reviewFP(rf.rep.RunID, n, kindIntent), max(rf.gate, 1)
	if err := rf.f.store.SetFollowUp(rf.repo, intent, mark, rf.repo, rf.gate); err != nil {
		return "", fmt.Errorf("blocking, and not filed: the store cannot record it: %w", err)
	}
	var made advisory
	err = rf.f.write(ctx, "", "POST", "/repos/"+rf.repo+"/security-advisories", rf.repo, map[string]any{
		"summary":     inertLine(fd.Title, 200),
		"description": reviewMarker(rf.rep.RunID, n, kindAdvisory) + "\n" + rf.details(fd),
		// GitHub takes the vector or a severity, not both
		"cvss_vector_string": fd.CVSS.Vector,
		"vulnerabilities":    []any{map[string]any{"package": map[string]any{"ecosystem": "other", "name": rf.repo}}},
	}, &made)
	if err != nil {
		var he *HTTPError
		if !errors.As(err, &he) || he.Status < 400 || he.Status >= 500 {
			return "", fmt.Errorf("blocking, and GitHub did not confirm the draft advisory (%w): run the command again with the same -private-from; if it keeps failing, %s", bare(err), advisoryPermission)
		}
		if !tried { // else an earlier, unconfirmed one may still turn up
			_ = rf.f.store.SetFollowUp(rf.repo, intent, 0, rf.repo, rf.gate) // if this fails, the finding stays private
		}
		return "", fmt.Errorf("blocking, and not filed: the draft advisory was not created (%w); %s", bare(err), advisoryPermission)
	}
	_ = rf.f.store.SetFollowUp(rf.repo, reviewFP(rf.rep.RunID, n, kindAdvisory), mark, rf.repo, rf.gate) // the intent already keeps it private
	return made.GHSA, nil
}

// stored: the store has finding n as kind.
func (rf *reviewFiler) stored(n int, kind string) (bool, error) {
	is, err := rf.f.store.LookupFollowUp(rf.repo, reviewFP(rf.rep.RunID, n, kind))
	if err != nil {
		return false, fmt.Errorf("not filed: the store cannot say whether it already is: %w", err)
	}
	return is > 0, nil
}

// findAdvisory looks for the advisory that holds finding n, in every state.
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
	// No run id: audit_log refuses one that is not in this store, and the
	// report may come from another host.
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

// findIssue is the issue already filed for finding n as kind, or 0: the
// store's, else the one on the forge, open or closed.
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

// wroteAdvisory: hive-lite wrote a. GitHub may leave the author out; then
// only a report from outside, which anyone can send, is ruled out.
func (rf *reviewFiler) wroteAdvisory(a advisory) bool {
	if a.Author != nil && a.Author.Login != "" {
		return strings.EqualFold(a.Author.Login, rf.self)
	}
	return len(a.Submission) == 0 || string(a.Submission) == "null"
}

// details is the text of a finding. What hive-lite says comes first: an
// unclosed code block in the agent's description cannot swallow it.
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
		if kv[1] != "" { // a scan gives no enforcement point or milestone
			fmt.Fprintf(&s, "- **%s:** %s\n", kv[0], kv[1])
		}
	}
	// GitHub takes 65,535 characters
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

// inertText makes an agent's text harmless on the forge: an invisible space
// breaks every mention, issue reference and HTML comment. It breaks character
// references too, since GitHub looks for mentions after it resolves them, but
// not other uses of "&": a finding quotes code that people copy.
func inertText(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, s)
	s = entityRE.ReplaceAllStringFunc(s, func(m string) string {
		// "&self;" is code. "&notify;" is too, though HTML reads "&not" in it.
		if u := html.UnescapeString(m); m[1] != '#' && (u == m || strings.HasSuffix(u, ";")) {
			return m
		}
		return "&\u200b" + m[1:]
	})
	s = issueRefRE.ReplaceAllString(s, "$1\u200b$2")
	return strings.NewReplacer("@", "@\u200b", "<!--", "<\u200b!--", "-->", "--\u200b>").Replace(s)
}

// inertLine is inertText on one line of at most n characters.
func inertLine(s string, n int) string {
	return cutRunes(inertText(strings.Join(strings.Fields(s), " ")), n, "…")
}

func cutRunes(s string, n int, mark string) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + mark
	}
	return s
}

// hasMarker: marker is a line of its own in body.
func hasMarker(body, marker string) bool {
	for line := range strings.Lines(body) {
		if strings.TrimSpace(line) == marker {
			return true
		}
	}
	return false
}

// bare is err without the forge's answer, which may quote what was sent.
func bare(err error) error {
	var he *HTTPError
	if errors.As(err, &he) {
		return fmt.Errorf("github: HTTP %d", he.Status)
	}
	return err
}

// noAccess: GitHub refuses this App the resource, which a retry does not change.
func noAccess(err error) bool {
	var he *HTTPError
	return errors.As(err, &he) && (he.Status == 403 || he.Status == 404) && !strings.Contains(strings.ToLower(he.Body), "rate limit")
}

// self is the login that hive-lite's writes carry.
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

// page GETs one page and returns the URL of the next one, from the Link
// header: the advisories' list has cursors, not page numbers.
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

// listOnce reads every page of a list on the first call, and gives later
// calls the same answer. A list that is not complete is an error.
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
	for next := g.api + path; next != ""; {
		u, err := url.Parse(next)
		if err != nil || u.Scheme != api.Scheme || u.Host != api.Host || seen[next] { // the token goes to the API alone
			return nil, errors.New("github: the list's next page is not a new page of the API")
		}
		seen[next] = true
		tok, err := g.Token(ctx)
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

// cmdReviewFile files the findings of the report saved at path and prints
// where each one is. What was filed is printed also when a finding failed.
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
