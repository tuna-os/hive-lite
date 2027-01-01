package main

import (
	"context"
	"log"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	waitRefsEvery   = time.Hour
	waitRefsPerTick = 5 // a restart forgets when each wait was read, so spread them
)

var waitRefRE = regexp.MustCompile(`(?:([\w.-]+)/)?([\w.-]+)?#(\d+)\b`)

type waitRef struct {
	repo   string
	number int
}

// closedPRNote is added to the note of a wait whose PR was closed. It has no
// "#": the PR is not one of the things the wait is for.
const closedPRNote = "\n(PR %d of this item was closed without a merge during the wait: do not reopen, push to or merge it)"

var closedPRNoteRE = regexp.MustCompile(`\(PR (\d+) of this item was closed without a merge during the wait`)

// waitRefs are the issues and PRs that b's wait note names, without b's own:
// its PR, and any that closedPRNote records.
func (b *Bead) waitRefs() []waitRef {
	org, _, _ := strings.Cut(b.Repo, "/")
	var refs []waitRef
	own := []int{b.Issue, b.PR}
	for _, m := range closedPRNoteRE.FindAllStringSubmatch(b.WaitThen, -1) {
		if n, err := strconv.Atoi(m[1]); err == nil {
			own = append(own, n)
		}
	}
	for _, m := range waitRefRE.FindAllStringSubmatch(b.WaitThen, -1) {
		n, err := strconv.Atoi(m[3])
		if err != nil {
			continue
		}
		ref := waitRef{b.Repo, n}
		if m[2] != "" {
			owner := org
			if m[1] != "" {
				owner = m[1]
			}
			ref.repo = owner + "/" + m[2]
		}
		same := func(r waitRef) bool { return r.number == n && strings.EqualFold(r.repo, ref.repo) }
		if strings.EqualFold(ref.repo, b.Repo) && slices.Contains(own, n) || slices.ContainsFunc(refs, same) {
			continue
		}
		refs = append(refs, ref)
	}
	return refs
}

// waitOver says whether b's wait can end before its date: everything that its note names is
// closed, and something of it closed after the wait began. Without the second part, a decider
// that waits again for a date would be asked every hour.
func (g *Governor) waitOver(ctx context.Context, b *Bead) bool {
	refs := b.waitRefs()
	if len(refs) == 0 || !g.waitRefsDue(b.ID, time.Now()) {
		return false
	}
	began, closedSince := time.Now().Add(-g.store.InStageFor(b.ID)), false
	for _, r := range refs {
		is, err := g.forge.GetIssue(ctx, r.repo, r.number)
		if err != nil || is.State != "closed" {
			return false
		}
		if at, err := time.Parse(time.RFC3339, is.ClosedAt); err == nil && at.After(began) {
			closedSince = true
		}
	}
	if closedSince {
		log.Printf("%s: everything its wait names is closed: the wait ends early", b.ID)
	}
	return closedSince
}

func (g *Governor) waitRefsDue(id string, now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if now.Sub(g.waitRead[id]) < waitRefsEvery {
		return false
	}
	recent := 0
	for _, at := range g.waitRead {
		if !at.Before(g.lastTick) {
			recent++
		}
	}
	if recent >= waitRefsPerTick {
		return false
	}
	g.waitRead[id] = now
	return true
}
