package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"
)

const parkedUnlisted = "parked until its issue is open and labelled actionable again: "

// offList says why issue n is not on the list of actionable issues, or "" when it belongs there: the pages of a list
// can shift while they are read, so an issue that is missing from it is asked for by its number.
func (g *Governor) offList(ctx context.Context, repo string, n int) (string, error) {
	is, err := g.forge.GetIssue(ctx, repo, n)
	var he *HTTPError
	switch {
	case isNotFound(err) || errors.As(err, &he) && he.Status == http.StatusGone:
		return "the issue is gone", nil
	case err != nil:
		return "", err
	case is.State == "closed":
		return "the issue is closed", nil
	case !slices.ContainsFunc(g.cfg.admissionLabels(), func(l string) bool { return hasLabel(is.Labels, l) }):
		return "the issue is no longer labelled actionable", nil
	}
	if edited, err := g.forge.EditedSinceAdmitted(ctx, repo, is); err != nil {
		return "", err
	} else if edited {
		return editedSinceAdmitted, nil
	}
	return "", nil
}

// parkUnlisted handles an item with an open PR whose issue is not listed, which step never sees. No agent works on it
// and hive-lite does not merge it. The park adds no label, so step releases the item once the issue is listed again.
func (g *Governor) parkUnlisted(ctx context.Context, id string) {
	// Read again: a run may have saved the item since the caller listed it.
	b, err := g.store.Bead(id)
	if err != nil || b == nil || b.PR == 0 || g.contrib != nil && g.store.Leased(id) {
		return
	}
	working := b.Stage == StPROpen || b.Stage == StFixing || b.Stage == StMergeReady
	due := b.Stage == StNeedsHuman && !b.Escalated && b.DecideWhy != "" || b.Stage == StWaiting && b.WaitUntil <= time.Now().Unix()
	if !working && !due {
		return
	}
	why, err := g.offList(ctx, b.Repo, b.Issue)
	if err == nil && why == "" {
		return
	}
	if err == nil && working {
		var open bool
		if open, err = g.outOfQueue(ctx, b); err == nil && !open {
			return // merged or closed since: the next tick sees that
		}
	}
	switch {
	case err != nil:
		log.Printf("%s: its issue is not listed as actionable; checking again on the next tick: %v", b.ID, err)
		if b.Stage != StMergeReady {
			return
		}
		b.Stage = StPROpen // the merge gate goes by the stage alone
	case working:
		b.Stage, b.Escalated, b.LastError, b.BackoffUntil = StNeedsHuman, true, parkedUnlisted+why, 0
		log.Printf("%s: PR #%d is open, but %s: parked", b.ID, b.PR, why)
	case b.LastError == parkedUnlisted+why:
		return
	default: // step goes on from the ruling or the wait on record
		b.LastError = parkedUnlisted + why
		log.Printf("%s: PR #%d is open, but %s: it rests in %s", b.ID, b.PR, why, b.Stage)
	}
	if err := g.store.Save(b); err != nil {
		log.Printf("%s: save: %v", b.ID, err)
	}
}

// outOfQueue takes b's PR out of the merge queue, which does not wait for a label, and says whether the PR is open.
// Advisory mode leaves the queue alone.
func (g *Governor) outOfQueue(ctx context.Context, b *Bead) (open bool, err error) {
	in, open, _, err := g.forge.QueueState(ctx, b.Repo, b.PR)
	if err != nil || !in || g.cfg.mode() == "advisory" {
		return open, err
	}
	if err := g.forge.Dequeue(ctx, b.Repo, b.PR); err != nil {
		return open, err
	}
	log.Printf("%s: PR #%d taken out of the merge queue: its issue is not listed as actionable", b.ID, b.PR)
	return open, nil
}

func unlistedPark(b *Bead) bool { return strings.HasPrefix(b.LastError, parkedUnlisted) }
