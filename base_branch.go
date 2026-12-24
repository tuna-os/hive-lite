package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"
)

// An item's base is the branch its work starts from and its PR merges into.
// Triage or a DIRECT ruling sets it; without one it is the default branch.

const baseSchema = `
CREATE TABLE IF NOT EXISTS item_bases (
    bead_id TEXT PRIMARY KEY,        -- no row: the default branch
    branch TEXT NOT NULL
);
`

// Base returns the branch set for the item, or "" for the default branch.
func (s *Store) Base(id string) (string, error) {
	if s == nil {
		return "", nil
	}
	var branch string
	err := s.db.QueryRow(`SELECT branch FROM item_bases WHERE bead_id = ?`, id).Scan(&branch)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return branch, err
}

// SetBase records the item's base; "" goes back to the default branch.
func (s *Store) SetBase(id, branch string) error {
	if branch == "" {
		_, err := s.db.Exec(`DELETE FROM item_bases WHERE bead_id = ?`, id)
		return err
	}
	_, err := s.db.Exec(`INSERT INTO item_bases (bead_id, branch) VALUES (?, ?)
		ON CONFLICT(bead_id) DO UPDATE SET branch = excluded.branch`, id, branch)
	return err
}

var errBase = errors.New("base refused")

// checkBase accepts any branch that exists in repo, except one of hive-lite's
// work branches (hive-lite/<issue>), which hive-lite pushes over. It returns "" for the default branch.
func (f *Forge) checkBase(ctx context.Context, repo, name string) (string, error) {
	if _, ok := issueOfBranch(name); ok {
		return "", fmt.Errorf("%w: %q is a work branch of hive-lite", errBase, name)
	}
	def, err := f.DefaultBranch(ctx, repo)
	if err != nil {
		return "", fmt.Errorf("%w: the default branch of %s: %w", errInfra, repo, err)
	}
	if name == def {
		return "", nil
	}
	var br struct {
		Name string `json:"name"`
	}
	err = f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/branches/%s", repo, urlPathEscape(name)), nil, &br)
	if err != nil && !isNotFound(err) {
		return "", fmt.Errorf("%w: branch %q of %s: %w", errInfra, name, repo, err)
	}
	// GitHub answers for a renamed branch with the new one.
	if err != nil || br.Name != name {
		return "", fmt.Errorf("%w: %q is not a branch of %s; name one that exists there, or leave base out for the default branch %q", errBase, name, repo, def)
	}
	return name, nil
}

// BaseBranch returns the branch the item's work starts from. The error wraps
// errBase when the one set for it no longer exists.
func (f *Forge) BaseBranch(ctx context.Context, b *Bead) (string, error) {
	base, err := f.store.Base(b.ID)
	if err != nil {
		return "", fmt.Errorf("the item's base branch: %w", err)
	}
	if base != "" {
		if base, err = f.checkBase(ctx, b.Repo, base); err != nil {
			return "", err
		}
	}
	if base == "" {
		return f.DefaultBranch(ctx, b.Repo)
	}
	return base, nil
}

// checkRulingBase checks the base a ruling names, and returns "" for the default branch.
func (f *Forge) checkRulingBase(ctx context.Context, b *Bead, pr *PRState, d *Decision) (string, error) {
	d.Base = strings.TrimSpace(d.Base)
	if d.Base == "" {
		return "", nil
	}
	if d.Decision != "DIRECT" {
		return "", fmt.Errorf("%w: only DIRECT sets a base, not %s", errBase, d.Decision)
	}
	if pr != nil && d.Base != pr.Base.Ref {
		return "", fmt.Errorf("%w: PR #%d is open against %q, and the base is set only while the item has no open PR", errBase, pr.Number, pr.Base.Ref)
	}
	return f.checkBase(ctx, b.Repo, d.Base)
}

// setTriagedBase records the base that triage chose, unless work on the item
// has begun, and reports whether it did.
func (in *Intake) setTriagedBase(id string, v *triageVerdict) (bool, error) {
	if v.Base == "" {
		return false, nil
	}
	b, err := in.store.Bead(id)
	if err != nil {
		return false, err
	}
	if b != nil && (b.PR != 0 || b.Stage == StClaimed || in.store.Leased(id)) {
		log.Printf("%s: triage names the base %s, but work on the item has begun: not changed", id, v.Base)
		return false, nil
	}
	branch := v.Base
	if v.baseIsDefault {
		branch = ""
	}
	return branch != "", in.store.SetBase(id, branch)
}

const baseMismatchMark = "base mismatch: "

var (
	wrongBaseRE   = regexp.MustCompile(`(?i)\bwrong base branch\b|\bbase branch is wrong\b`)
	landsOnRE     = regexp.MustCompile(`(?i)\b(?:belongs?|has to land|must land|(?:has|needs) to go) (?:on|in|into)\b`)
	checkoutIsFmt = "(?i)\\bthis checkout is (?:of |on )?(?:the branch )?[`\"]?%s(?:[`\"\\s,;:)]|\\.(?:\\s|$)|$)"
)

// baseMismatch is the error of a first round that made no change because the
// work belongs on another branch than base, which it started from; nil when the
// answer does not say so. The name the agent gives comes from untrusted text:
// it is only shown, and the base stays for triage or a ruling to set.
func baseMismatch(base string, ans workerAnswer) error {
	target := cleanBranch(ans.TargetBranch)
	switch {
	case target != "":
		if target == base {
			return nil
		}
	case ans.AlreadyDone:
		return nil
	case wrongBaseRE.MatchString(ans.Summary):
	default:
		here := regexp.MustCompile(fmt.Sprintf(checkoutIsFmt, regexp.QuoteMeta(base)))
		if !here.MatchString(ans.Summary) || !landsOnRE.MatchString(ans.Summary) {
			return nil
		}
	}
	err := fmt.Errorf("%sthe worker started from `%s`, but reports that the work belongs on %s. The base branch has to be settled first: %w", baseMismatchMark, base, showBranch(target), errNoChange)
	if ans.Summary != "" {
		err = fmt.Errorf("%w; the agent said: %s", err, trunc(ans.Summary, 1500))
	}
	return err
}

func baseMismatched(b *Bead) bool { return strings.HasPrefix(b.LastError, baseMismatchMark) }

func baseNote(base, def string) string {
	return fmt.Sprintf("\n## Base branch\nThis item's base branch is `%s`, not the default branch `%s`: its work starts from `%s` and its PR merges into it.\n"+
		"Where the rules above ask what the default branch holds (is it done, does it still work), look at `%s`.\n", base, def, base, base)
}

// closeAfterMerge closes the issue of a PR that merged into another branch than
// the default one, where GitHub ignores "Closes #n". A PR that only refs
// the issue leaves it open.
func (g *Governor) closeAfterMerge(ctx context.Context, b *Bead) error {
	if g.cfg.mode() == "advisory" {
		return nil
	}
	p, err := g.forge.GetPR(ctx, b.Repo, b.PR)
	if isNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !p.Merged || p.Base.Ref == "" || !closingRE(b.Issue).MatchString(p.Body) {
		return nil
	}
	def, err := g.forge.DefaultBranch(ctx, b.Repo)
	if err != nil {
		return err
	}
	if p.Base.Ref == def {
		return nil
	}
	if err := g.forge.CloseIssue(ctx, "", b.Repo, b.Issue, "completed"); err != nil {
		return err
	}
	_ = g.forge.Comment(ctx, "", b.Repo, b.Issue, fmt.Sprintf("🐝 hive-lite: PR #%d merged into `%s` and closes this issue. GitHub does that itself only for the default branch.", b.PR, p.Base.Ref))
	log.Printf("%s: closed: PR #%d merged into %s", b.ID, b.PR, p.Base.Ref)
	return nil
}
