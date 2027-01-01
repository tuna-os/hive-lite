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
	"strconv"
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

	// parkEditsMark counts the rulings that edits alone caused on a park: At is
	// the last one, Key how many.
	parkEditsMark = "park-edits"
)

// ruledAgain reports whether why asks for another ruling on a park that stands:
// its comment and done_probe are kept.
func ruledAgain(why string) bool {
	return strings.HasPrefix(why, unansweredWhy) || strings.HasPrefix(why, followUpClosedWhy) || strings.HasPrefix(why, textChangedWhy) ||
		strings.HasPrefix(why, oldPostWhy)
}

func textHash(is *Issue) string {
	sum := sha256.Sum256([]byte(is.Title + "\x00" + is.Body))
	return hex.EncodeToString(sum[:])
}

// editHeld reports that a ruling on an edit of b has to wait, and since how many
// such rulings. The first is at once; the next waits probeEvery after it, and
// each one after that twice as long, up to operatorRetryMax.
func (g *Governor) editHeld(b *Bead) (bool, int) {
	m := g.store.CommentMark(b.Repo, b.Issue, parkEditsMark)
	n, _ := strconv.Atoi(m.Key)
	if n == 0 {
		return false, 0
	}
	wait := min(probeEvery<<min(n-1, 8), operatorRetryMax)
	return time.Since(time.Unix(m.At, 0)) < wait, n
}

// startParkWatch records the item as it is at a fresh escalation. After a
// decider's ESCALATE, what that run read replaces it (Decision.watch).
func (g *Governor) startParkWatch(ctx context.Context, b *Bead) {
	if !g.deciderOn() {
		return
	}
	g.store.SetCommentMark(b.Repo, b.Issue, parkEditsMark, CommentMark{})
	var m CommentMark
	if is, err := g.forge.GetIssue(ctx, b.Repo, b.Issue); err == nil {
		m = parkState(ctx, g.forge, g.store, b, is)
	}
	g.store.SetCommentMark(b.Repo, b.Issue, parkWatchMark, m)
}

// parkState is the park-watch mark for b with the issue text is and the
// follow-ups as they are now.
func parkState(ctx context.Context, forge *Forge, store *Store, b *Bead, is *Issue) CommentMark {
	m := CommentMark{Key: textHash(is) + "\n"}
	seen, _, err := closedFollowUps(ctx, forge, store, b, nil, true)
	if err != nil {
		log.Printf("%s: follow-ups of the item: %v", b.ID, err)
		return m // the first look at the parked item records them
	}
	m.At, m.Key = time.Now().Unix(), m.Key+strings.Join(seen, " ")
	return m
}

// heldPark: the parked item b moves only by what a person or its PR does, so no
// ruling that nobody asked for may move it. A PR that waits for the owner's
// merge or for a step on record moves by that alone, a park at the conflict
// limit stays, and so does one that nothing rules on (decidable).
func (g *Governor) heldPark(b *Bead, is *Issue) bool {
	return !decidable(b) || g.waitsForMergeOnly(b) || g.waitsForOwner(b, is) || g.stoppedAtConflictCap(b)
}

// parkWatch says why the parked item b is to be ruled on again, or "". Each
// change is reported once. An edit that is held back (editHeld) stays unrecorded,
// so it is reported later.
func (g *Governor) parkWatch(ctx context.Context, b *Bead, is *Issue) string {
	if !g.deciderOn() || g.heldPark(b, is) {
		return ""
	}
	old := g.store.CommentMark(b.Repo, b.Issue, parkWatchMark)
	m := old
	hash, seen, _ := strings.Cut(m.Key, "\n")
	var whys []string
	if time.Since(time.Unix(m.At, 0)) >= probeEvery {
		was := strings.Fields(seen)
		now, closed, err := closedFollowUps(ctx, g.forge, g.store, b, was, m.At == 0)
		if err != nil {
			log.Printf("%s: follow-ups of the parked item: %v", b.ID, err)
		} else {
			m.At, seen = time.Now().Unix(), strings.Join(now, " ")
			if len(closed) > 0 {
				whys = append(whys, followUpClosedWhy+": "+strings.Join(closed, ", "))
			}
		}
	}
	if now := textHash(is); now != hash {
		held, n := g.editHeld(b)
		// A closed follow-up brings a ruling now, which reads this text too.
		switch {
		case hash == "":
			hash = now
		case len(whys) > 0 || !held:
			if len(whys) == 0 {
				g.store.SetCommentMark(b.Repo, b.Issue, parkEditsMark, CommentMark{At: time.Now().Unix(), Key: strconv.Itoa(n + 1)})
			}
			whys = append(whys, textChangedWhy+" (an edit is not the maintainer's answer)")
			hash = now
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
func closedFollowUps(ctx context.Context, forge *Forge, store *Store, b *Bead, was []string, baseline bool) (seen, closed []string, err error) {
	self := itemRef{b.Repo, b.Issue}
	filed, err := store.followUpsOf(self)
	if err != nil {
		return nil, nil, err
	}
	for _, f := range filed {
		if f.is(self) {
			continue
		}
		ref, unread := f.String(), "?"+f.String()
		is, err := forge.GetIssue(ctx, f.repo, f.n)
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
		// Closes from before GitHub had reasons have none.
		case is.State == "closed" && (is.StateReason == "completed" || is.StateReason == ""):
			if !baseline && !slices.Contains(was, ref) && !slices.Contains(was, unread) {
				closed = append(closed, ref)
			}
			seen = append(seen, ref)
		}
	}
	return seen, closed, nil
}
