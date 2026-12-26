package main

// A parked item is ruled on once more when one of its follow-ups closes as
// completed, or the issue's text changes (#469).

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"
)

const (
	followUpClosedWhy = "a follow-up of this item closed as completed after it was escalated"
	textChangedWhy    = "the issue's text changed after it was escalated"

	// parkWatchMark records what a parked item was like: At is the last look at
	// its follow-ups, Key the hash of the issue's text and, on the next line,
	// the closed follow-ups seen. "?ref" is one that was never read.
	parkWatchMark = "park-watch"
)

// ruledAgain reports whether why asks for another ruling on a park that stands:
// its comment and done_probe are kept.
func ruledAgain(why string) bool {
	return strings.HasPrefix(why, unansweredWhy) || strings.HasPrefix(why, followUpClosedWhy) || strings.HasPrefix(why, textChangedWhy)
}

func textHash(is *Issue) string {
	sum := sha256.Sum256([]byte(is.Title + "\x00" + is.Body))
	return hex.EncodeToString(sum[:])
}

// startParkWatch records the issue's text as it is at a fresh escalation. When
// it cannot be read, the first look at the parked item records it.
func (g *Governor) startParkWatch(ctx context.Context, b *Bead) {
	if !g.deciderOn() {
		return
	}
	var m CommentMark
	if is, err := g.forge.GetIssue(ctx, b.Repo, b.Issue); err == nil {
		m.Key = textHash(is)
	}
	g.store.SetCommentMark(b.Repo, b.Issue, parkWatchMark, m)
}

// parkWatch says why the parked item b is to be ruled on again, or "". Each
// change is reported once.
func (g *Governor) parkWatch(ctx context.Context, b *Bead, is *Issue) string {
	// A PR that only waits for the owner's merge has no step to rule on.
	if !g.deciderOn() || !decidable(b) || mergeOnly(b.parkedWhy()) {
		return ""
	}
	old := g.store.CommentMark(b.Repo, b.Issue, parkWatchMark)
	m := old
	hash, seen, _ := strings.Cut(m.Key, "\n")
	var whys []string
	if now := textHash(is); now != hash {
		if hash != "" {
			whys = append(whys, textChangedWhy+" (an edit is not the maintainer's answer)")
		}
		hash = now
	}
	if time.Since(time.Unix(m.At, 0)) >= probeEvery {
		was := strings.Fields(seen)
		now, closed, err := g.closedFollowUps(ctx, b, was, m.At == 0)
		if err != nil {
			log.Printf("%s: follow-ups of the parked item: %v", b.ID, err)
		} else {
			m.At, seen = time.Now().Unix(), strings.Join(now, " ")
			if len(closed) > 0 {
				whys = append([]string{followUpClosedWhy + ": " + strings.Join(closed, ", ")}, whys...)
			}
		}
	}
	m.Key = hash + "\n" + seen
	if m != old {
		g.store.SetCommentMark(b.Repo, b.Issue, parkWatchMark, m)
	}
	return strings.Join(whys, "; ")
}

// closedFollowUps reads b's own follow-ups. It returns those to remember, and
// those that closed as completed since was; a baseline reports none.
func (g *Governor) closedFollowUps(ctx context.Context, b *Bead, was []string, baseline bool) (seen, closed []string, err error) {
	self := itemRef{b.Repo, b.Issue}
	filed, err := g.store.followUpsOf(self)
	if err != nil {
		return nil, nil, err
	}
	for _, f := range filed {
		if f.is(self) {
			continue
		}
		ref, unread := f.String(), "?"+f.String()
		is, err := g.forge.GetIssue(ctx, f.repo, f.n)
		var he *HTTPError
		switch {
		case err != nil:
			if !isNotFound(err) && !noAccess(err) && !(errors.As(err, &he) && he.Status == http.StatusGone) {
				log.Printf("%s: read follow-up %s: %v", b.ID, ref, err)
			}
			if slices.Contains(was, ref) {
				seen = append(seen, ref)
			} else if baseline || slices.Contains(was, unread) {
				seen = append(seen, unread)
			}
		case is.State == "closed" && is.StateReason != "not_planned":
			if !baseline && !slices.Contains(was, ref) && !slices.Contains(was, unread) {
				closed = append(closed, ref)
			}
			seen = append(seen, ref)
		}
	}
	return seen, closed, nil
}
