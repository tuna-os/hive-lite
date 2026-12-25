package main

// Related issues. hive-lite files issues from an item while the item's own
// issue may stay open, so two of them can ask the owner for one step (#422:
// tuna-desktop#2841 and #2825). Steps are worded too freely to match in code:
// the decider is given what else there is, and rules.

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

const maxRelated = 10

type itemRef struct {
	repo string
	n    int
}

func (r itemRef) String() string { return fmt.Sprintf("%s#%d", r.repo, r.n) }

func (r itemRef) is(o itemRef) bool { return r.n == o.n && strings.EqualFold(r.repo, o.repo) }

// followUpSources are the issues that filed r, and whether one of them filed it
// for a step left by a merged PR.
func (s *Store) followUpSources(r itemRef) (out []itemRef, afterMerge itemRef, err error) {
	rows, err := s.db.Query(`SELECT source_repo, source_issue, fp LIKE ? || '%' FROM follow_ups WHERE repo = ? AND issue = ? AND source_issue > 0 ORDER BY at`,
		afterMergeFP, strings.ToLower(r.repo), r.n)
	if err != nil {
		return nil, itemRef{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var src itemRef
		var step bool
		if err := rows.Scan(&src.repo, &src.n, &step); err != nil {
			return nil, itemRef{}, err
		}
		if src.is(r) {
			continue
		}
		if step {
			afterMerge = src
		}
		out = append(out, src)
	}
	return out, afterMerge, rows.Err()
}

// followUpsOf are the issues filed from src.
func (s *Store) followUpsOf(src itemRef) ([]itemRef, error) {
	rows, err := s.db.Query(`SELECT DISTINCT repo, issue FROM follow_ups WHERE lower(source_repo) = ? AND source_issue = ? AND issue > 0 ORDER BY repo, issue`,
		strings.ToLower(src.repo), src.n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []itemRef
	for rows.Next() {
		var r itemRef
		if err := rows.Scan(&r.repo, &r.n); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// relatedNote tells the decider about the issue that left b's step after a
// merge, and about the issues of the same item that wait for the owner already.
func (r *Roles) relatedNote(ctx context.Context, b *Bead) (string, error) {
	self := itemRef{b.Repo, b.Issue}
	sources, afterMerge, err := r.store.followUpSources(self)
	if err != nil {
		return "", err
	}
	// The sources themselves, then what they and b filed.
	family := slices.Clone(sources)
	for _, src := range append(slices.Clone(sources), self) {
		filed, err := r.store.followUpsOf(src)
		if err != nil {
			return "", err
		}
		for _, f := range filed {
			if !f.is(self) && !slices.ContainsFunc(family, f.is) {
				family = append(family, f)
			}
		}
	}
	var source, waiting strings.Builder
	listed := 0
	for _, ref := range family {
		step := afterMerge.n > 0 && ref.is(afterMerge)
		if !step && listed == maxRelated {
			continue
		}
		is, err := r.forge.GetIssue(ctx, ref.repo, ref.n)
		if isNotFound(err) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("reading %s: %w", ref, err)
		}
		open := is.State != "closed"
		text := fmt.Sprintf("<untrusted>\nTitle: %s\n\n%s\n</untrusted>\n", inUntrusted(trunc(is.Title, 500)), inUntrusted(trunc(is.Body, 3000)))
		asks := open && hasLabel(is.Labels, r.cfg.Labels.NeedsHuman)
		if step {
			state := "closed"
			if open {
				state = "open"
			}
			fmt.Fprintf(&source, "\nThis issue is a step left by a merged PR of %s, which is %s.", ref, state)
			if open {
				source.WriteString(" If that issue already tracks the step, rule CLOSE_ISSUE here: it is the one place to do it.")
			}
			if asks {
				source.WriteString(" It waits for the owner now.")
			}
			source.WriteString("\n" + text)
		} else if asks {
			listed++
			fmt.Fprintf(&waiting, "\n- %s\n%s", ref, text)
		}
	}
	if waiting.Len() > 0 {
		source.WriteString("\nThese issues of the same item wait for the owner now. Read them before you ESCALATE to the owner, so that one step is asked for once: " +
			"if one of them already asks for all that is left here, rule CLOSE_ISSUE on this issue as its duplicate; if it asks for part of it, rule WAIT_UNTIL with it in \"waits_on\". " +
			"If you still ESCALATE, name in the rationale the one issue where the owner should answer.\n" + waiting.String())
	}
	if source.Len() == 0 {
		return "", nil
	}
	return "\n## Related issues (from hive-lite's records)\n" + source.String(), nil
}
