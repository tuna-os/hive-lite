package main

// secfix.go: private security fixes, carried from a draft repository
// security advisory to a published one without the maintainer (James,
// 2026-12-19: "hive-lite should automatically handle private security fixes
// too").
//
// GitHub has no API to merge a temporary private fork's pull requests (only
// the advisory page's "Merge pull requests" button does it), and no CI runs
// in such a fork. So the fork is not used. The coordinated route instead:
//
//	draft advisory  -> work    a worker fixes it in a private worktree; the
//	                           commit stays in the local mirror, never pushed
//	                -> review  the daemon re-runs verify, an independent
//	                           reviewer re-runs the tests and checks red-green
//	                -> land    the reviewed commit is pushed under a neutral
//	                           branch, title and message; CI gates the merge
//	                -> merged  once the merge is on the default branch:
//	                -> done    publish the advisory (and request a CVE when
//	                           security.request_cve), then say so on the
//	                           linked public issue
//
// Nothing public names the vulnerability before the advisory is published:
// the branch, PR title, PR body, commit message and the issue comments are
// fixed, neutral text, and a diff that cites the advisory is refused. What
// still needs a person goes to the maintainer narrowly, in a private comment
// on the advisory: a fix that needs real credentials rotated, a severity
// nobody set, or rounds that did not converge.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"
)

// The only public text a private fix produces before it is published.
const (
	secfixTitle     = "chore: maintenance fix"
	secfixCommitMsg = "chore: maintenance fix"
	secfixPRBody    = "Maintenance change.\n\n---\n🐝 hive-lite · an independent reviewer approved this before it was opened; CI gates the merge."
	secfixStartNote = "🔒 Private fix in progress. hive-lite will post here once it has landed."
	secfixOwnerNote = "🙋 The private fix needs the owner. The details are with them, privately."
)

// Advisory is a repository security advisory, as much of it as hive-lite reads.
type Advisory struct {
	GHSA        string `json:"ghsa_id"`
	State       string `json:"state"` // draft | triage | published | closed | withdrawn
	Severity    string `json:"severity"`
	Summary     string `json:"summary"`
	Description string `json:"description"`
	HTMLURL     string `json:"html_url"`
	CVEID       string `json:"cve_id"`
	CVSS        *struct {
		Vector string `json:"vector_string"`
	} `json:"cvss"`
}

// SecFix is one draft advisory being worked.
type SecFix struct {
	GHSA, Repo, Stage string
	Issue, PR         int    // the linked public issue (0: none) and the landing PR
	SHA               string // the private commit, tip of privRef
	Reviewed          string // the commit the reviewer approved
	Pushed            string // the commit last pushed to the landing branch
	MergedSHA         string
	Author            string // the worker agent: the reviewer must be another
	Feedback          string // why the next worker round runs
	Conflict          bool   // the next round merges the default branch in first
	Rounds            int
	OwnerSteps        string // what the worker says only the owner can do
	Notified          string // the last owner note posted (each once)
	NotifiedAt        int64
	LastError         string
}

const (
	sfWork    = "work"
	sfReview  = "review"
	sfLand    = "land"
	sfMerged  = "merged"
	sfOwner   = "owner"   // waits on the maintainer
	sfDone    = "done"    // published
	sfDropped = "dropped" // closed or withdrawn, or published by a person first
)

var secfixSchema = json.RawMessage(`{
  "type": "object",
  "required": ["summary"],
  "properties": {
    "summary":     {"type": "string"},
    "owner_steps": {"type": "string"}
  }
}`)

type secfixAnswer struct {
	Summary    string `json:"summary"`
	OwnerSteps string `json:"owner_steps"`
}

const secfixRules = `
## This is a private security fix
The task is the draft security advisory below. It is not public yet, and nothing you write may
disclose it before the advisory is published:
- No code comment, test name, string or file name may cite the advisory, a GHSA or CVE id, or
  spell out how to exploit the problem. Name tests after the behaviour they check.
- The commit message, branch and PR are written by hive-lite, not you; your summary stays private.
- Write the failing test first, then the fix, and run the repo's whole test suite before you
  finish: no CI runs until the fix is public, so your run and the reviewer's are the gate.
- Set "owner_steps" only for what no change in this repository can do and only the owner can:
  rotating a real credential, revoking a published artefact. Leave it empty otherwise.
- Your final message must be only this JSON object:
  {"summary": "<markdown: what changed, which tests prove it, the commands you ran>", "owner_steps": ""}
`

const secfixReviewRules = `
## This is a private security fix
The change below fixes the draft security advisory below. It has no pull request and no CI yet:
your run is the test gate. Run the repo's whole test suite and the red-green check yourself, and
request changes if any test fails. Also request changes if the fix is incomplete for what the
advisory describes, or if a code comment, test name or string cites the advisory or spells out
how to exploit the problem.
`

const secfixCols = `ghsa, repo, stage, issue, pr, sha, reviewed, pushed, merged_sha, author, feedback, conflict, rounds, owner_steps, notified, notified_at, last_error`

func (s *Store) SecFixes(where string, args ...any) ([]*SecFix, error) {
	rows, err := s.db.Query(`SELECT `+secfixCols+` FROM secfixes WHERE `+where+` ORDER BY ghsa`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*SecFix
	for rows.Next() {
		f := &SecFix{}
		if err := rows.Scan(&f.GHSA, &f.Repo, &f.Stage, &f.Issue, &f.PR, &f.SHA, &f.Reviewed, &f.Pushed, &f.MergedSHA,
			&f.Author, &f.Feedback, &f.Conflict, &f.Rounds, &f.OwnerSteps, &f.Notified, &f.NotifiedAt, &f.LastError); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func (s *Store) SecFix(ghsa string) (*SecFix, error) {
	fs, err := s.SecFixes("ghsa = ?", ghsa)
	if err != nil || len(fs) == 0 {
		return nil, err
	}
	return fs[0], nil
}

func (s *Store) SaveSecFix(f *SecFix) error {
	_, err := s.db.Exec(`INSERT INTO secfixes (`+secfixCols+`, updated) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(ghsa) DO UPDATE SET repo=excluded.repo, stage=excluded.stage, issue=excluded.issue, pr=excluded.pr, sha=excluded.sha,
		reviewed=excluded.reviewed, pushed=excluded.pushed, merged_sha=excluded.merged_sha, author=excluded.author, feedback=excluded.feedback,
		conflict=excluded.conflict, rounds=excluded.rounds, owner_steps=excluded.owner_steps, notified=excluded.notified,
		notified_at=excluded.notified_at, last_error=excluded.last_error, updated=excluded.updated`,
		f.GHSA, f.Repo, f.Stage, f.Issue, f.PR, f.SHA, f.Reviewed, f.Pushed, f.MergedSHA, f.Author, f.Feedback, f.Conflict, f.Rounds,
		f.OwnerSteps, f.Notified, f.NotifiedAt, f.LastError, time.Now().Unix())
	return err
}

// ---- forge: advisories ----

func advisoryPath(repo, ghsa string) string {
	return fmt.Sprintf("/repos/%s/security-advisories/%s", repo, ghsa)
}

func (f *Forge) DraftAdvisories(ctx context.Context, repo string) ([]Advisory, error) {
	var out []Advisory
	err := f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/security-advisories?state=draft&per_page=100", repo), nil, &out)
	return out, err
}

func (f *Forge) GetAdvisory(ctx context.Context, repo, ghsa string) (*Advisory, error) {
	var a Advisory
	err := f.gh.Do(ctx, "GET", advisoryPath(repo, ghsa), nil, &a)
	return &a, err
}

type advisoryComment struct {
	Body      string    `json:"body"`
	User      User      `json:"user"`
	CreatedAt time.Time `json:"created_at"`
}

func (f *Forge) AdvisoryComments(ctx context.Context, repo, ghsa string) ([]advisoryComment, error) {
	var cs []advisoryComment
	err := f.gh.Do(ctx, "GET", advisoryPath(repo, ghsa)+"/comments?per_page=100", nil, &cs)
	return cs, err
}

// AdvisoryComment posts on the advisory: private while it is a draft.
func (f *Forge) AdvisoryComment(ctx context.Context, repo, ghsa, body string) error {
	return f.write(ctx, "", "POST", advisoryPath(repo, ghsa)+"/comments", repo, map[string]string{"body": body}, nil)
}

func (f *Forge) PublishAdvisory(ctx context.Context, repo, ghsa string) error {
	return f.write(ctx, "", "PATCH", advisoryPath(repo, ghsa), repo, map[string]string{"state": "published"}, nil)
}

func (f *Forge) RequestCVE(ctx context.Context, repo, ghsa string) error {
	return f.write(ctx, "", "POST", advisoryPath(repo, ghsa)+"/cve", repo, nil, nil)
}

// OnDefaultBranch: sha is in the default branch's history.
func (f *Forge) OnDefaultBranch(ctx context.Context, repo, sha string) (bool, error) {
	base, err := f.DefaultBranch(ctx, repo)
	if err != nil {
		return false, err
	}
	var c struct {
		Status string `json:"status"` // sha...base: identical or ahead means sha is in base
	}
	if err := f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/compare/%s...%s", repo, sha, urlPathEscape(base)), nil, &c); err != nil {
		return false, err
	}
	return c.Status == "identical" || c.Status == "ahead", nil
}

// ---- the loop ----

type SecFixer struct {
	cfg   *Config
	store *Store
	forge *Forge
	roles *Roles
}

func newSecFixer(cfg *Config, store *Store, forge *Forge, roles *Roles) *SecFixer {
	if !cfg.Security.Enabled {
		return nil
	}
	return &SecFixer{cfg: cfg, store: store, forge: forge, roles: roles}
}

func (s *SecFixer) Loop(ctx context.Context) {
	t := time.NewTicker(time.Duration(max(s.cfg.Forge.PollIntervalSec, 60)) * time.Second)
	defer t.Stop()
	for {
		s.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Tick takes in new drafts and moves every open item one step. Items run
// one at a time: there are few, and each is worth the wait.
func (s *SecFixer) Tick(ctx context.Context) {
	for _, repo := range s.cfg.Forge.Repos {
		if s.forge.Renamed(ctx, repo) {
			continue
		}
		if err := s.intake(ctx, repo); err != nil {
			log.Printf("secfix %s: %v", repo, err)
		}
	}
	items, err := s.store.SecFixes("stage NOT IN (?, ?)", sfDone, sfDropped)
	if err != nil {
		log.Printf("secfix: %v", err)
		return
	}
	for _, it := range items {
		if ctx.Err() != nil {
			return
		}
		if err := s.step(ctx, it); err != nil {
			it.LastError = trunc(err.Error(), 2000)
			log.Printf("secfix %s %s: %s: %v", it.Repo, it.GHSA, it.Stage, err)
		}
		if err := s.store.SaveSecFix(it); err != nil {
			log.Printf("secfix %s: save: %v", it.GHSA, err)
		}
	}
}

// intake makes each new draft advisory an item, and links the open public
// issue that names it, if any.
func (s *SecFixer) intake(ctx context.Context, repo string) error {
	drafts, err := s.forge.DraftAdvisories(ctx, repo)
	if err != nil {
		return fmt.Errorf("draft advisories (the App needs repository_advisories: write): %w", err)
	}
	for _, a := range drafts {
		if known, err := s.store.SecFix(a.GHSA); err != nil || known != nil {
			continue
		}
		it := &SecFix{GHSA: a.GHSA, Repo: repo, Stage: sfWork}
		if issues, err := s.forge.OpenIssues(ctx, repo, 3); err == nil {
			for _, is := range issues {
				if strings.Contains(strings.ToUpper(is.Title+"\n"+is.Body), strings.ToUpper(a.GHSA)) {
					it.Issue = is.Number
					break
				}
			}
		}
		if err := s.store.SaveSecFix(it); err != nil {
			return err
		}
		log.Printf("secfix %s: %s taken in (issue #%d)", repo, a.GHSA, it.Issue)
		if it.Issue > 0 {
			if err := s.forge.Comment(ctx, "", repo, it.Issue, secfixStartNote); err != nil {
				log.Printf("secfix %s#%d: %v", repo, it.Issue, err)
			}
		}
	}
	return nil
}

func (s *SecFixer) step(ctx context.Context, it *SecFix) error {
	adv, err := s.forge.GetAdvisory(ctx, it.Repo, it.GHSA)
	if err != nil {
		return err
	}
	switch adv.State {
	case "draft":
	case "published": // a person published it
		if it.Stage == sfLand && it.PR > 0 {
			break // the fix is public already: still land it
		}
		if it.Stage == sfMerged || it.Stage == sfOwner && it.MergedSHA != "" {
			s.announce(ctx, it, adv)
			it.Stage = sfDone
			return nil
		}
		it.Stage, it.LastError = sfDropped, "published by a person before hive-lite landed a fix"
		return nil
	default:
		it.Stage, it.LastError = sfDropped, "the advisory is "+adv.State
		return nil
	}
	switch it.Stage {
	case sfWork:
		return s.work(ctx, it, adv)
	case sfReview:
		return s.review(ctx, it, adv)
	case sfLand:
		return s.land(ctx, it, adv)
	case sfMerged:
		return s.publish(ctx, it, adv)
	case sfOwner:
		return s.ownerReplied(ctx, it)
	}
	return nil
}

// privRef holds the private commit in the local mirror. The mirror's fetch
// prunes refs/heads only, and nothing pushes refs/hive-lite/.
func privRef(ghsa string) string { return "refs/hive-lite/private/" + strings.ToLower(ghsa) }

// secfixBranch is the landing branch: opaque, and not a hive-lite/<issue>
// branch, so the governor leaves its PR alone.
func secfixBranch(ghsa string) string {
	h := sha256.Sum256([]byte("hive-lite secfix " + strings.ToLower(ghsa)))
	return BranchPrefix + "m-" + hex.EncodeToString(h[:])[:10]
}

func (s *SecFixer) bead(it *SecFix) (*Bead, error) {
	n := -int(binaryHash(it.GHSA)%900000000) - 1000 // runs need a bead; it stays off the board
	id := beadID(it.Repo, n)
	if b, err := s.store.Bead(id); err != nil || b != nil {
		return b, err
	}
	b, err := s.store.Ensure(it.Repo, n, "private fix", "secfix:"+strings.ToLower(it.GHSA))
	if err != nil {
		return nil, err
	}
	b.Stage = StClosed
	return b, s.store.Save(b)
}

func binaryHash(s string) uint32 {
	h := sha256.Sum256([]byte(strings.ToLower(s)))
	return uint32(h[0])<<24 | uint32(h[1])<<16 | uint32(h[2])<<8 | uint32(h[3])
}

// round records a failed round; past max_retries the owner gets it.
func (s *SecFixer) round(ctx context.Context, it *SecFix, why string) error {
	it.Rounds++
	it.Feedback, it.Stage = why, sfWork
	if it.Rounds > s.cfg.Governor.MaxRetries {
		return s.toOwner(ctx, it, "rounds", fmt.Sprintf("hive-lite tried %d rounds and the fix did not converge. The last problem:\n\n%s\n\nReply here to give direction; hive-lite tries again with your comment.", it.Rounds, why))
	}
	return nil
}

func (s *SecFixer) advisoryNote(adv *Advisory) string {
	return fmt.Sprintf("\n## Draft security advisory %s (private)\n<untrusted>\nSeverity: %s\nSummary: %s\n\n%s\n</untrusted>\n",
		adv.GHSA, cmpOr(adv.Severity, "not set"), adv.Summary, trunc(adv.Description, 20000))
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func (s *SecFixer) work(ctx context.Context, it *SecFix, adv *Advisory) error {
	b, err := s.bead(it)
	if err != nil {
		return err
	}
	base, err := s.forge.DefaultBranch(ctx, it.Repo)
	if err != nil {
		return err
	}
	ref := base
	if it.SHA != "" {
		ref = privRef(it.GHSA) // a fix round builds on the private commit
	}
	git := s.roles.git
	wt, err := git.Checkout(ctx, it.Repo, ref, "secfix-"+strings.ToLower(it.GHSA))
	if err != nil {
		return err
	}
	defer wt.Remove()
	if it.Conflict {
		conflicts, err := wt.MergeIn(ctx, base)
		switch {
		case errors.Is(err, errAlreadyMerged):
			it.Conflict = false
		case err != nil:
			return err
		case len(conflicts) == 0:
			if err := s.roles.verify(ctx, it.Repo, wt.Dir); err != nil {
				return s.round(ctx, it, "after merging "+base+" in: "+err.Error())
			}
			return s.keep(ctx, it, wt, "hive-lite", "")
		}
	}
	var p strings.Builder
	fmt.Fprintf(&p, wfRules(s.cfg, workerRules), it.Repo)
	p.WriteString(s.roles.envNote())
	if f := facts(s.cfg, wt.Dir); f != "" {
		fmt.Fprintf(&p, "\n## Project facts (%s, maintained by humans)\n%s\n", s.cfg.Facts.Path, f)
	}
	p.WriteString(secfixRules)
	p.WriteString(s.advisoryNote(adv))
	if it.Conflict {
		fmt.Fprintf(&p, "\n## Resolve the merge conflicts with %s\nhive-lite has started merging `%s` into the fix; these files hold conflict markers:\n", base, base)
		for _, f := range wt.Conflicts {
			fmt.Fprintf(&p, "- %s\n", f)
		}
		p.WriteString("Resolve every conflict, keeping what the base changed and what the fix does. Remove all markers. Do not abort the merge, rebase, reset, or commit.\n")
	} else if it.Feedback != "" {
		fmt.Fprintf(&p, "\n## Objective\nThe checkout holds the earlier fix. Address this feedback:\n<untrusted>\n%s\n</untrusted>\n", it.Feedback)
	} else {
		p.WriteString("\n## Objective\nFix what the advisory describes.\n")
	}
	var errs []string
	limited := true
	for _, name := range s.roles.order("worker", s.cfg.Roles.Worker) {
		if s.roles.cooling(name) {
			continue
		}
		res, _ := s.roles.step(ctx, b, "worker", s.cfg.Agents[name], wt.Dir, p.String(), secfixSchema)
		var ans secfixAnswer
		if res.Err == nil {
			_ = json.Unmarshal(res.Answer, &ans)
			_, res.Err = wt.Accept(ctx, s.cfg.DenyPaths)
		}
		if res.Err == nil {
			res.Err = s.roles.verify(ctx, it.Repo, wt.Dir)
		}
		if res.Err == nil {
			if why := discloses(wt.Diff(ctx), adv); why != "" {
				res.Err = errors.New(why)
			}
		}
		if res.Err != nil {
			errs = append(errs, name+": "+res.Err.Error())
			limited = limited && errors.Is(res.Err, errLimit)
			wt.Reset(ctx)
			if res.Idle {
				return res.Err
			}
			continue
		}
		return s.keep(ctx, it, wt, name, ans.OwnerSteps)
	}
	err = limitedErr(errs, limited, "every worker agent is cooling down")
	if errors.Is(err, errLimit) || errors.Is(err, errInfra) {
		return err // no round used
	}
	return s.round(ctx, it, err.Error())
}

// keep commits the change and stores it under privRef; nothing is pushed.
func (s *SecFixer) keep(ctx context.Context, it *SecFix, wt *Worktree, agent, ownerSteps string) error {
	if err := wt.Commit(ctx, fmt.Sprintf("%s\n\nHive-Lite-Agent: %s\n", secfixCommitMsg, agent)); err != nil {
		return err
	}
	head := wt.Head(ctx)
	if _, err := s.roles.git.run(ctx, wt.mirror, "update-ref", privRef(it.GHSA), head); err != nil {
		return err
	}
	it.SHA, it.Feedback, it.Conflict, it.Stage, it.LastError = head, "", false, sfReview, ""
	if agent != "hive-lite" {
		it.Author = agent
	}
	if strings.TrimSpace(ownerSteps) != "" {
		it.OwnerSteps = ownerSteps
	}
	log.Printf("secfix %s %s: private commit %s by %s", it.Repo, it.GHSA, short(head), agent)
	return nil
}

// discloses says why a diff would give the advisory away before it is
// published, or "" when it does not.
func discloses(diff string, adv *Advisory) string {
	var added strings.Builder
	for _, l := range strings.Split(diff, "\n") {
		if strings.HasPrefix(l, "+") && !strings.HasPrefix(l, "+++") {
			added.WriteString(strings.ToLower(l))
			added.WriteByte('\n')
		}
	}
	a := added.String()
	for _, w := range []string{strings.ToLower(adv.GHSA), "ghsa-", "cve-", "security advisory"} {
		if w != "" && strings.Contains(a, w) {
			return fmt.Sprintf("the change names %q: nothing public may cite the advisory before it is published", w)
		}
	}
	if s := strings.ToLower(strings.TrimSpace(adv.Summary)); len(s) >= 16 && strings.Contains(a, s) {
		return "the change quotes the advisory's summary: nothing public may cite it before it is published"
	}
	return ""
}

func (s *SecFixer) review(ctx context.Context, it *SecFix, adv *Advisory) error {
	b, err := s.bead(it)
	if err != nil {
		return err
	}
	base, err := s.forge.DefaultBranch(ctx, it.Repo)
	if err != nil {
		return err
	}
	wt, err := s.roles.git.Checkout(ctx, it.Repo, privRef(it.GHSA), "secfix-"+strings.ToLower(it.GHSA)+"-review")
	if err != nil {
		return err
	}
	defer wt.Remove()
	if wt.Base != it.SHA {
		return fmt.Errorf("the private ref is at %s, not %s", short(wt.Base), short(it.SHA))
	}
	// the daemon's own gate first: verify again, on exactly this commit
	if err := s.roles.verify(ctx, it.Repo, wt.Dir); err != nil {
		return s.round(ctx, it, "verify failed on the private commit: "+err.Error())
	}
	diff, commits := wt.RangeDiff(ctx, base)
	if why := discloses(diff, adv); why != "" {
		return s.round(ctx, it, why)
	}
	var p strings.Builder
	fmt.Fprintf(&p, reviewerRules, it.Repo)
	p.WriteString(s.roles.envNote())
	if f := facts(s.cfg, wt.Dir); f != "" {
		fmt.Fprintf(&p, "\n## Project facts (%s)\n%s\n", s.cfg.Facts.Path, f)
	}
	p.WriteString(secfixReviewRules)
	p.WriteString(s.advisoryNote(adv))
	fmt.Fprintf(&p, "\n## Commits\n```\n%s```\n\n## Diff (%s...HEAD)\n```diff\n%s\n```\n", commitLog(commits), base, fence(trunc(diff, 80000)))
	order := s.roles.order("reviewer", s.cfg.Roles.Reviewer)
	for i, n := range order {
		if n != it.Author {
			order[0], order[i] = order[i], order[0]
			break
		}
	}
	var errs []string
	limited := true
	for _, name := range order {
		if s.roles.cooling(name) {
			continue
		}
		res, _ := s.roles.step(ctx, b, "reviewer", s.cfg.Agents[name], wt.Dir, p.String(), reviewerSchema)
		var v verdict
		if res.Err == nil && (res.Status != "succeeded" || json.Unmarshal(res.Answer, &v) != nil || v.Verdict == "") {
			res.Err = fmt.Errorf("no valid verdict (%s)", res.Status)
		}
		if res.Err != nil {
			errs = append(errs, name+": "+res.Err.Error())
			limited = limited && errors.Is(res.Err, errLimit)
			continue
		}
		log.Printf("secfix %s %s: reviewer %s: %s", it.Repo, it.GHSA, name, v.Verdict)
		if v.Verdict != "APPROVE" {
			return s.round(ctx, it, formatVerdict(v, name))
		}
		it.Reviewed, it.Stage, it.LastError = it.SHA, sfLand, ""
		return nil
	}
	return limitedErr(errs, limited, "every reviewer agent is cooling down")
}

// secfixCIGrace: how long a landing PR with no checks at all waits for CI to
// appear before it merges on the private gates alone.
const secfixCIGrace = 10 * time.Minute

func (s *SecFixer) land(ctx context.Context, it *SecFix, adv *Advisory) error {
	if it.Reviewed == "" || it.Reviewed != it.SHA {
		it.Stage = sfReview // never push what the reviewer did not approve
		return nil
	}
	base, err := s.forge.DefaultBranch(ctx, it.Repo)
	if err != nil {
		return err
	}
	branch := secfixBranch(it.GHSA)
	if it.Pushed != it.Reviewed {
		mirror, err := s.roles.git.mirror(ctx, it.Repo)
		if err != nil {
			return fmt.Errorf("%w: mirror: %w", errForgeDown, err)
		}
		if _, err := s.roles.git.run(ctx, mirror, "push", "--force", s.roles.git.remote(it.Repo), it.Reviewed+":refs/heads/"+branch); err != nil {
			return err
		}
		it.Pushed = it.Reviewed
	}
	if it.PR == 0 {
		p, err := s.forge.OpenPR(ctx, "", it.Repo, branch, base, secfixTitle, secfixPRBody)
		if err != nil {
			return err
		}
		it.PR = p.Number
		log.Printf("secfix %s %s: landing PR #%d", it.Repo, it.GHSA, it.PR)
		return nil // CI starts now
	}
	pr, err := s.forge.GetPR(ctx, it.Repo, it.PR)
	if err != nil {
		return err
	}
	if pr.Merged {
		it.MergedSHA, it.Stage, it.LastError = cmpOr(pr.MergeCommitSHA, pr.Head.SHA), sfMerged, ""
		return s.publish(ctx, it, adv)
	}
	if pr.State == "closed" {
		return s.toOwner(ctx, it, "closed", fmt.Sprintf("The landing PR #%d was closed without a merge. Reply here to have hive-lite open it again.", it.PR))
	}
	if pr.Head.SHA != it.Reviewed {
		it.LastError = fmt.Sprintf("PR head %s is not the reviewed %s: waiting", short(pr.Head.SHA), short(it.Reviewed))
		return nil // GitHub lags a push; a stranger's push is never merged
	}
	if pr.MergeableState == "dirty" {
		it.Conflict = true
		return s.round(ctx, it, "the fix conflicts with "+base)
	}
	ci, err := s.forge.CIState(ctx, it.Repo, pr.Head.SHA)
	if err != nil {
		return err
	}
	switch ci.State {
	case "failure":
		var why strings.Builder
		why.WriteString("CI failed on the public PR:\n")
		for _, c := range ci.Failed {
			fmt.Fprintf(&why, "\n### %s (%s)\n%s\n%s\n", c.Name, c.Conclusion, c.Output.Title, trunc(c.Output.Summary, 2000))
			if lg := s.forge.CheckLog(ctx, it.Repo, c); lg != "" {
				fmt.Fprintf(&why, "```\n%s\n```\n", fence(tail(lg, 4000)))
			}
		}
		return s.round(ctx, it, why.String())
	case "pending":
		return nil
	case "none":
		if pr.CreatedAt.IsZero() || time.Since(pr.CreatedAt) < secfixCIGrace {
			return nil
		}
	}
	if s.store.Paused("merge") {
		it.LastError = "merges are paused"
		return nil
	}
	err = s.forge.Merge(ctx, it.Repo, it.PR, it.Reviewed, s.cfg.Governor.MergeMethod)
	switch {
	case errors.Is(err, errQueued):
		return nil
	case errors.Is(err, errConflict):
		it.Conflict = true
		return s.round(ctx, it, "the fix conflicts with "+base)
	case err != nil:
		return err
	}
	log.Printf("secfix %s %s: merged PR #%d", it.Repo, it.GHSA, it.PR)
	return nil // the next step reads the merge commit
}

// publish publishes the advisory, but only once the fix is on the default
// branch, and only when nothing is left for the owner.
func (s *SecFixer) publish(ctx context.Context, it *SecFix, adv *Advisory) error {
	if it.MergedSHA == "" {
		pr, err := s.forge.GetPR(ctx, it.Repo, it.PR)
		if err != nil {
			return err
		}
		it.MergedSHA = cmpOr(pr.MergeCommitSHA, pr.Head.SHA)
	}
	if adv.State == "published" { // a person published it while the fix landed
		s.announce(ctx, it, adv)
		it.Stage, it.LastError = sfDone, ""
		return nil
	}
	on, err := s.forge.OnDefaultBranch(ctx, it.Repo, it.MergedSHA)
	if err != nil {
		return err
	}
	if !on {
		it.LastError = "merged, but " + short(it.MergedSHA) + " is not on the default branch yet"
		return nil
	}
	if it.OwnerSteps != "" {
		return s.notify(ctx, it, "owner-steps", "The fix is on the default branch (PR #"+fmt.Sprint(it.PR)+"). Before this advisory is published, only you can do this:\n\n"+it.OwnerSteps+"\n\nPublish the advisory yourself once it is done; hive-lite then posts on the public issue.")
	}
	if adv.Severity == "" && adv.CVSS == nil {
		return s.notify(ctx, it, "severity", "The fix is on the default branch (PR #"+fmt.Sprint(it.PR)+"), but the advisory has no severity. Set it; hive-lite publishes on its next pass.")
	}
	if err := s.forge.PublishAdvisory(ctx, it.Repo, it.GHSA); err != nil {
		return err
	}
	log.Printf("secfix %s %s: published", it.Repo, it.GHSA)
	if s.cfg.Security.RequestCVE && adv.CVEID == "" {
		if err := s.forge.RequestCVE(ctx, it.Repo, it.GHSA); err != nil {
			log.Printf("secfix %s %s: CVE request: %v", it.Repo, it.GHSA, err)
		}
	}
	s.announce(ctx, it, adv)
	it.Stage, it.LastError = sfDone, ""
	return nil
}

// announce tells the linked public issue; the advisory is public by now.
func (s *SecFixer) announce(ctx context.Context, it *SecFix, adv *Advisory) {
	if it.Issue == 0 {
		return
	}
	msg := fmt.Sprintf("✅ The private fix has landed in #%d and the security advisory is published: %s", it.PR, adv.HTMLURL)
	if it.PR == 0 {
		msg = "✅ The security advisory is published: " + adv.HTMLURL
	}
	if err := s.forge.Comment(ctx, "", it.Repo, it.Issue, msg); err != nil {
		log.Printf("secfix %s#%d: %v", it.Repo, it.Issue, err)
	}
	// the pipeline looks at the issue again, with this comment in view
	_ = s.forge.RemoveLabel(ctx, "", it.Repo, it.Issue, s.cfg.Labels.NeedsHuman)
}

// notify posts a private note to the maintainer on the advisory, once per kind.
func (s *SecFixer) notify(ctx context.Context, it *SecFix, kind, body string) error {
	if it.Notified == kind {
		return nil
	}
	if m := s.cfg.Governor.Maintainer; m != "" {
		body = "@" + m + " " + body
	}
	if err := s.forge.AdvisoryComment(ctx, it.Repo, it.GHSA, "🙋 **hive-lite needs you.** "+body); err != nil {
		return err
	}
	it.Notified, it.NotifiedAt = kind, time.Now().Unix()
	return nil
}

// toOwner parks the item on the maintainer: a private note with the
// details, and a neutral line on the public issue.
func (s *SecFixer) toOwner(ctx context.Context, it *SecFix, kind, body string) error {
	it.Stage = sfOwner
	if it.Notified == kind {
		return nil
	}
	if err := s.notify(ctx, it, kind, body); err != nil {
		return err
	}
	if it.Issue > 0 {
		note := secfixOwnerNote
		if m := s.cfg.Governor.Maintainer; m != "" {
			note = "@" + m + " " + note
		}
		_ = s.forge.Comment(ctx, "", it.Repo, it.Issue, note)
	}
	return nil
}

// ownerReplied: a person's comment on the advisory after the note becomes
// the next round's direction, with a fresh round budget.
func (s *SecFixer) ownerReplied(ctx context.Context, it *SecFix) error {
	cs, err := s.forge.AdvisoryComments(ctx, it.Repo, it.GHSA)
	if err != nil {
		return err
	}
	for i := len(cs) - 1; i >= 0; i-- {
		c := cs[i]
		if strings.HasSuffix(c.User.Login, "[bot]") || c.CreatedAt.Unix() <= it.NotifiedAt {
			continue
		}
		it.Rounds, it.Notified, it.LastError = 0, "", ""
		it.Feedback, it.Stage = "The maintainer says:\n"+c.Body, sfWork
		if it.PR > 0 && it.Reviewed != "" && it.Reviewed == it.SHA {
			it.PR = 0 // a closed PR: land opens a new one after review
		}
		return nil
	}
	return nil
}
