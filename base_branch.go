package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"
	"time"
)

// An item works on the default branch unless a base branch is on record for it.
// Triage records one that a maintainer's own words name, and a DIRECT ruling may
// set one. The record is apart from the bead, which starts afresh for each part
// of an issue.

var errBase = errors.New("base branch refused")

func (s *Store) BaseBranch(id string) (string, error) {
	var branch string
	err := s.db.QueryRow(`SELECT branch FROM base_branches WHERE id = ?`, id).Scan(&branch)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return branch, err
}

func (s *Store) setBaseBranch(id, branch string) error {
	if branch == "" {
		_, err := s.db.Exec(`DELETE FROM base_branches WHERE id = ?`, id)
		return err
	}
	_, err := s.db.Exec(`INSERT INTO base_branches (id, branch) VALUES (?, ?) ON CONFLICT(id) DO UPDATE SET branch = excluded.branch`, id, branch)
	return err
}

// BaseBranch is the branch that b's new PR targets: the recorded one, else the default.
func (f *Forge) BaseBranch(ctx context.Context, b *Bead) (branch string, recorded bool, err error) {
	if f.store != nil {
		if branch, err = f.store.BaseBranch(b.ID); err != nil || branch != "" {
			return branch, branch != "", err
		}
	}
	branch, err = f.DefaultBranch(ctx, b.Repo)
	return branch, false, err
}

// baseRef is what a checkout of b's base starts from. It fails with errBase when
// the recorded branch is gone.
func (f *Forge) baseRef(ctx context.Context, b *Bead) (string, error) {
	base, recorded, err := f.BaseBranch(ctx, b)
	if err != nil || !recorded {
		return base, err
	}
	why, err := f.refuseBase(ctx, b.Repo, base)
	if err != nil {
		return "", err
	}
	if why != "" {
		return "", fmt.Errorf("%w: `%s` is on record for this item, but %s", errBase, base, why)
	}
	return "refs/heads/" + base, nil
}

// recordBase puts a checked branch on record for an item. The default branch
// takes the record away.
func (f *Forge) recordBase(ctx context.Context, repo, id, branch string) error {
	def, err := f.DefaultBranch(ctx, repo)
	if err != nil {
		return err
	}
	if branch == def {
		branch = ""
	}
	return f.store.setBaseBranch(id, branch)
}

func branchName(s string) string {
	return strings.TrimPrefix(strings.TrimSpace(s), "refs/heads/")
}

func validBranch(name string) bool {
	if name == "" || len(name) > 200 || strings.ContainsAny(name, " ~^:?*[\\`'\"<>") || strings.HasPrefix(name, "-") || strings.HasPrefix(name, "refs/") ||
		strings.HasSuffix(name, ".") || strings.Contains(name, "..") || strings.Contains(name, "@{") ||
		strings.ContainsFunc(name, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

// refuseBase says why branch cannot be a base in repo, or "".
func (f *Forge) refuseBase(ctx context.Context, repo, branch string) (string, error) {
	switch {
	case strings.Contains(branch, ":"):
		return fmt.Sprintf("it names a branch of a fork or of another repository, and only a branch of `%s` itself counts", repo), nil
	case !validBranch(branch):
		return "it is not a valid branch name", nil
	case strings.HasPrefix(branch, BranchPrefix):
		return "it is one of hive-lite's own PR branches, which it rewrites", nil
	}
	missing := fmt.Sprintf("`%s` has no such branch (a branch of a fork does not count)", repo)
	var got struct {
		Name string `json:"name"`
	}
	err := f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/branches/%s", repo, urlPathEscape(branch)), nil, &got)
	switch {
	case isNotFound(err):
		return missing, nil
	case err != nil:
		return "", fmt.Errorf("%w: base branch %s: %w", errInfra, branch, err)
	case got.Name != branch: // GitHub answers for a renamed branch under its new name
		return missing + fmt.Sprintf("; GitHub calls it `%s` now", got.Name), nil
	}
	return "", nil
}

// maintainerNames reports whether a maintainer's own words on the issue name
// the branch. Quotes, bots and agents that post from a maintainer's account do not count.
func maintainerNames(repo string, is *Issue, cs []Comment, branch string) bool {
	re := regexp.MustCompile(`(?:^|[^\w./:@#-]|\b(?:origin|refs/heads)/|(?i:github\.com/` + regexp.QuoteMeta(repo) + `/tree/))` +
		regexp.QuoteMeta(branch) + `(?:$|\.?[^\w./-]|\.$)`)
	says := func(u User, assoc, text string) bool {
		if !writer(assoc) || strings.HasSuffix(u.Login, "[bot]") || agentSigRE.MatchString(text) {
			return false
		}
		for _, line := range strings.Split(text, "\n") {
			if line = strings.TrimSpace(line); !strings.HasPrefix(line, ">") && re.MatchString(line) {
				return true
			}
		}
		return false
	}
	if says(is.User, is.AuthorAssociation, is.Body) || !agentSigRE.MatchString(is.Body) && says(is.User, is.AuthorAssociation, is.Title) {
		return true
	}
	for _, c := range cs {
		if says(c.User, c.AuthorAssociation, c.Body) {
			return true
		}
	}
	return false
}

// settleBase records the base branch of a verdict, before anything can start
// work on the issue. A branch that it refuses goes to a person or a ruling with the
// reason: work on the default branch would be work in the wrong place.
func (in *Intake) settleBase(ctx context.Context, repo string, is *Issue, v *triageVerdict) error {
	branch := branchName(v.BaseBranch)
	v.BaseBranch = ""
	if branch == "" || v.Verdict != "ACTIONABLE" && v.Verdict != "NEEDS_DECISION" {
		return nil
	}
	def, err := in.forge.DefaultBranch(ctx, repo)
	if err != nil {
		return err
	}
	cs, err := in.forge.IssueComments(ctx, repo, is.Number)
	if err != nil {
		return err
	}
	if branch == def {
		// Every other issue is on it already; only a maintainer's word takes a record away.
		if !maintainerNames(repo, is, cs, branch) {
			return nil
		}
		return in.forge.recordBase(ctx, repo, beadID(repo, is.Number), branch)
	}
	why, err := in.forge.refuseBase(ctx, repo, branch)
	if err != nil {
		return err
	}
	if why == "" && !maintainerNames(repo, is, cs, branch) {
		why = "no maintainer names it in their own words on this issue, and only a maintainer or a ruling can choose the base branch"
	}
	if why == "" {
		v.BaseBranch = branch
		return in.forge.recordBase(ctx, repo, beadID(repo, is.Number), branch)
	}
	shown := strings.NewReplacer("`", "", "\n", " ").Replace(trunc(branch, 200))
	log.Printf("%s: base branch %q refused: %s", beadID(repo, is.Number), branch, why)
	refused := fmt.Sprintf("This issue seems to be for the base branch `%s`, which hive-lite refuses: %s.", shown, why)
	if v.Verdict == "ACTIONABLE" {
		v.Question = refused + fmt.Sprintf(" A maintainer can name an existing branch of `%s` in a comment, or say that the work goes on the default branch.", repo)
	} else {
		v.Question = refused + "\n\n" + v.Question
	}
	v.Verdict, v.baseRefused = "NEEDS_DECISION", true
	return nil
}

// checkRuledBase checks the base branch of a ruling. Only a DIRECT without an
// open PR can set one.
func (f *Forge) checkRuledBase(ctx context.Context, repo string, d *Decision, pr *PRState) error {
	d.BaseBranch = branchName(d.BaseBranch)
	if d.BaseBranch == "" || d.Decision != "DIRECT" {
		d.BaseBranch = ""
		return nil
	}
	if pr != nil {
		if d.BaseBranch == pr.Base.Ref {
			d.BaseBranch = ""
			return nil
		}
		return fmt.Errorf("%w: PR #%d already targets `%s`, and only a person changes the base of an open PR", errBase, pr.Number, pr.Base.Ref)
	}
	why, err := f.refuseBase(ctx, repo, d.BaseBranch)
	if err == nil && why != "" {
		err = fmt.Errorf("%w: `%s`: %s", errBase, d.BaseBranch, why)
	}
	return err
}

const deciderApproved = "✅ approved by hive-lite's decider on the maintainer's behalf: "

// ruledMerge reports whether a MERGE ruling approved this head.
func ruledMerge(b *Bead, sha string) bool {
	return b.Verdict == "APPROVE" && b.ReviewSHA == sha && strings.HasPrefix(b.VerdictBody, deciderApproved)
}

const closedOnBaseMark = "closed the issue after the merge of PR #"

// closeAfterBaseMerge closes the issue of a PR that merged into another branch than
// the default: GitHub ignores the PR's closing keyword there. A PR that only refers
// to the issue leaves it open, and so does a person who opened it again.
func (s *itemStep) closeAfterBaseMerge(ctx context.Context) *outcome {
	g, b := s.g, s.b
	if b.Stage != StMerged || s.needsHuman || b.PR == 0 || strings.HasPrefix(b.LastError, mergedOpenMark) || strings.HasPrefix(b.LastError, closedOnBaseMark) {
		return nil
	}
	if time.Now().Unix() < b.BackoffUntil {
		return rest()
	}
	again := func(err error) *outcome {
		log.Printf("%s: closing the issue after the merge of PR #%d: %v", b.ID, b.PR, err)
		b.BackoffUntil = time.Now().Add(mergeRetryWait).Unix()
		return rest()
	}
	p, err := g.forge.GetPR(ctx, b.Repo, b.PR)
	if isNotFound(err) {
		return nil
	}
	if err != nil {
		return again(err)
	}
	def, err := g.forge.DefaultBranch(ctx, b.Repo)
	if err != nil {
		return again(err)
	}
	if !p.Merged || p.Base.Ref == def || !closingRE(b.Issue).MatchString(p.Body) {
		return nil
	}
	if err := g.forge.CloseIssue(ctx, "", b.Repo, b.Issue, "completed"); err != nil {
		return again(err)
	}
	b.LastError, b.BackoffUntil = fmt.Sprintf("%s%d", closedOnBaseMark, b.PR), 0
	log.Printf("%s: PR #%d merged into %s: closed the issue", b.ID, b.PR, p.Base.Ref)
	if err := g.forge.Comment(ctx, "", b.Repo, b.Issue, fmt.Sprintf("🐝 hive-lite: PR #%d does this and merged into `%s`. GitHub closes an issue itself only for a merge into the default branch, so hive-lite closed it.", b.PR, p.Base.Ref)); err != nil {
		log.Printf("%s: %v", b.ID, err)
	}
	return rest()
}
