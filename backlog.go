package main

import (
	"context"
	"log"
	"slices"
	"strings"
	"time"
)

var neverClose = []string{"pinned", "tracker", "tracking", "epic", "hold"}

func (in *Intake) backlogNext(ctx context.Context) (string, func()) {
	for _, repo := range in.backlogOrder() {
		issues, err := in.list(ctx, repo)
		if err != nil {
			continue
		}
		in.mu.Lock()
		at, ok := in.lists[repo]
		drained := ok && in.drained[repo].Equal(at.at)
		in.mu.Unlock()
		if drained || in.forge.Renamed(ctx, repo) {
			continue
		}
		if is := in.backlogCandidate(ctx, repo, issues); is != nil {
			return beadID(repo, is.Number), func() { in.triage(ctx, repo, is, issues, true) }
		}
		if ok {
			in.mu.Lock()
			in.drained[repo] = at.at
			in.mu.Unlock()
		}
	}
	return "", nil
}

func (in *Intake) backlogOrder() []string {
	repos := in.cfg.Forge.Repos
	var out []string
	for _, f := range in.cfg.Intake.FocusRepos {
		for _, r := range repos {
			if strings.EqualFold(r, strings.TrimSpace(f)) && !slices.Contains(out, r) {
				out = append(out, r)
			}
		}
	}
	in.mu.Lock()
	start := in.rr
	in.mu.Unlock()
	for i := range repos {
		if r := repos[(start+i)%len(repos)]; !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	return out
}

func (in *Intake) backlogCandidate(ctx context.Context, repo string, issues []Issue) *Issue {
	var cands []*Issue
	for i := range issues {
		if is := &issues[i]; !in.untriaged(is) && in.backlogOK(is) && in.triageAuthor(is) && !in.securityFinding(ctx, repo, is) {
			cands = append(cands, is)
		}
	}
	if len(cands) == 0 {
		return nil
	}
	slices.SortStableFunc(cands, func(a, b *Issue) int { return strings.Compare(a.UpdatedAt, b.UpdatedAt) })
	open, err := in.openPRs(ctx, repo)
	if err != nil {
		log.Printf("%s: intake backlog: %v", repo, err)
		return nil
	}
	timelines := 0
	for _, is := range cands {
		id := beadID(repo, is.Number)
		in.mu.Lock()
		busy := in.running[id]
		in.mu.Unlock()
		if busy || open[is.Number] {
			continue
		}
		verdict, _, at := in.store.Triage(id)
		switch verdict {
		case "":
		case "FAILED":
			if time.Since(at) < failedRetry {
				continue
			}
		case "COVERED":
			if time.Since(at) < coverRecheck {
				continue
			}
		default:
			continue
		}
		if b, err := in.store.Bead(id); err != nil || b != nil && beadBusy(b) {
			continue
		}
		if hasLabel(is.Labels, in.cfg.Intake.Covered) {
			if timelines >= 5 {
				continue
			}
			timelines++
			covered, err := in.forge.OpenPRCovers(ctx, repo, is.Number)
			if err != nil {
				continue
			}
			if covered {
				in.store.SetTriage(id, repo, is.Number, is.UpdatedAt, "COVERED", "an open PR refers to it")
				continue
			}
		}
		if trackerTitleRE.MatchString(is.Title) {
			in.store.SetTriage(id, repo, is.Number, is.UpdatedAt, "SKIP", "tracker title")
			continue
		}
		return is
	}
	return nil
}

func (in *Intake) backlogOK(is *Issue) bool { return in.cfg.mayAdmit(is.Labels) }
