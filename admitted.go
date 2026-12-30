package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"
)

// Admission is for the text that was admitted. An admission label stays on through later edits, and anyone may edit
// the title and body of their own issue, so an author without write access could otherwise change what gets built and
// merged after a maintainer agreed to it. Such an issue is treated as one without the label until the label is added
// again. Comments are not covered.

const editedSinceAdmitted = "its title or body was changed after it was admitted, by an author without write access; " +
	"to admit the new text, remove the admission label and add it again"

const editedMarker = "<!-- hive-lite:edited-since-admitted -->"

const editedQuery = `query($owner: String!, $name: String!, $number: Int!) { repository(owner: $owner, name: $name) { issue(number: $number) { createdAt authorAssociation viewerDidAuthor author { login } userContentEdits(first: 100) { pageInfo { hasNextPage } nodes { editedAt editor { login } } } timelineItems(last: 100, itemTypes: [LABELED_EVENT, RENAMED_TITLE_EVENT]) { nodes { __typename ... on LabeledEvent { createdAt label { name } } ... on RenamedTitleEvent { createdAt actor { login } } } } } } }`

type login struct {
	Login string `json:"login"`
}

func (l *login) name() string {
	if l == nil {
		return ""
	}
	return l.Login
}

type issueHistory struct {
	CreatedAt         time.Time `json:"createdAt"`
	AuthorAssociation string    `json:"authorAssociation"`
	ViewerDidAuthor   bool      `json:"viewerDidAuthor"`
	Author            *login    `json:"author"`
	UserContentEdits  struct {
		PageInfo struct {
			HasNextPage bool `json:"hasNextPage"`
		} `json:"pageInfo"`
		Nodes []struct {
			EditedAt time.Time `json:"editedAt"`
			Editor   *login    `json:"editor"`
		} `json:"nodes"`
	} `json:"userContentEdits"`
	TimelineItems struct {
		Nodes []struct {
			Type      string    `json:"__typename"`
			CreatedAt time.Time `json:"createdAt"`
			Actor     *login    `json:"actor"`
			Label     struct {
				Name string `json:"name"`
			} `json:"label"`
		} `json:"nodes"`
	} `json:"timelineItems"`
}

// driftedFrom reports whether the author, lacking write access, changed the title or body at or after the latest
// time an admission label was added. An edit by anyone else needed write access.
func (h *issueHistory) driftedFrom(labels []string) bool {
	// The hive edits its own issues, and a writer's own text is a writer's word.
	if h.ViewerDidAuthor || writer(h.AuthorAssociation) {
		return false
	}
	// With no label event to go by, the text admitted is the text the issue was opened with.
	admitted := h.CreatedAt
	for _, e := range h.TimelineItems.Nodes {
		if e.Type == "LabeledEvent" && e.CreatedAt.After(admitted) &&
			slices.ContainsFunc(labels, func(l string) bool { return strings.EqualFold(l, e.Label.Name) }) {
			admitted = e.CreatedAt
		}
	}
	byAuthor := func(l *login) bool { return l.name() == "" || strings.EqualFold(l.name(), h.Author.name()) }
	// More edits than one page holds cannot be ruled out, so they count.
	if h.UserContentEdits.PageInfo.HasNextPage {
		return true
	}
	// GitHub's times are whole seconds: an edit in the same second as the label may have come after it.
	for _, e := range h.UserContentEdits.Nodes {
		if !e.EditedAt.Before(admitted) && byAuthor(e.Editor) {
			return true
		}
	}
	for _, e := range h.TimelineItems.Nodes {
		if e.Type == "RenamedTitleEvent" && !e.CreatedAt.Before(admitted) && byAuthor(e.Actor) {
			return true
		}
	}
	return false
}

// EditedSinceAdmitted is asked about the current state each time: a cached answer would miss the edit it is for.
func (f *Forge) EditedSinceAdmitted(ctx context.Context, repo string, is *Issue) (bool, error) {
	if writer(is.AuthorAssociation) {
		return false, nil
	}
	h, err := f.history(ctx, repo, is.Number)
	if err != nil {
		return false, err
	}
	return h.driftedFrom(f.cfg.admissionLabels()), nil
}

func (f *Forge) history(ctx context.Context, repo string, n int) (*issueHistory, error) {
	owner, name, _ := strings.Cut(repo, "/")
	var out struct {
		Data struct {
			Repository struct {
				Issue *issueHistory `json:"issue"`
			} `json:"repository"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	in := map[string]any{"query": editedQuery, "variables": map[string]any{"owner": owner, "name": name, "number": n}}
	if err := f.gh.Do(ctx, "POST", "/graphql", in, &out); err != nil {
		return nil, err
	}
	if len(out.Errors) > 0 {
		return nil, errors.New(out.Errors[0].Message)
	}
	h := out.Data.Repository.Issue
	if h == nil {
		return nil, fmt.Errorf("no history for %s#%d", repo, n)
	}
	return h, nil
}

type editedSeen struct {
	updatedAt string
	edited    bool
}

// asAdmitted keeps the issues whose text is still what was admitted, and tells the issue why one was left out. One
// that cannot be checked is left out too. A verdict is kept while the issue's updated_at stands; a merge asks again.
func (f *Forge) asAdmitted(ctx context.Context, repo string, issues []Issue) []Issue {
	var out []Issue
	for i := range issues {
		is := &issues[i]
		key := fmt.Sprintf("%s#%d", repo, is.Number)
		f.reqMu.Lock()
		seen, ok := f.edited[key]
		f.reqMu.Unlock()
		if !ok || is.UpdatedAt == "" || seen.updatedAt != is.UpdatedAt {
			edited, err := f.EditedSinceAdmitted(ctx, repo, is)
			if err != nil {
				log.Printf("%s: not worked: cannot tell whether it was edited since it was admitted: %v", key, err)
				continue
			}
			told := seen.edited // the comment moves updated_at itself, so it is written only on the change
			seen = editedSeen{is.UpdatedAt, edited}
			f.reqMu.Lock()
			if f.edited == nil {
				f.edited = map[string]editedSeen{}
			}
			f.edited[key] = seen
			f.reqMu.Unlock()
			if edited && !told {
				log.Printf("%s: not worked: %s", key, editedSinceAdmitted)
				body := "hive-lite is not working on this issue: " + editedSinceAdmitted + "."
				if _, err := f.UpsertComment(ctx, "", repo, is.Number, editedMarker, body); err != nil {
					log.Printf("%s: could not say why it is held: %v", key, err)
				}
			}
		}
		if !seen.edited {
			out = append(out, *is)
		}
	}
	return out
}

// merge merges the item's PR only while every issue the item works on still reads as admitted. Every merge passes
// here: the list of issues was read earlier in the tick, or a ruling merges without reading it.
func (g *Governor) merge(ctx context.Context, b *Bead, pr int, sha string) error {
	if err := g.admitted(ctx, b); err != nil {
		return err
	}
	// Read before the attempt, so that an approval given during it counts as new.
	seen, serr := g.forge.lastApproval(ctx, b.Repo, pr)
	if serr != nil {
		log.Printf("%s: approvals of PR #%d: %v", b.ID, pr, serr)
	}
	err := g.forge.Merge(ctx, b.Repo, pr, sha, g.cfg.Governor.MergeMethod)
	if _, ok := codeOwnerRefusal(err); ok {
		return refusedMerge{err, seen}
	}
	return err
}

// admitted: every issue that the item works on still reads as admitted.
func (g *Governor) admitted(ctx context.Context, b *Bead) error {
	items := []*Bead{b}
	comps, err := g.store.companions(b.ID)
	if err != nil {
		return err
	}
	for _, c := range append(items, comps...) {
		if c.Issue <= 0 {
			continue
		}
		is, err := g.forge.GetIssue(ctx, c.Repo, c.Issue)
		if err != nil {
			return err
		}
		edited, err := g.forge.EditedSinceAdmitted(ctx, c.Repo, is)
		if err != nil {
			return err
		}
		if edited {
			return fmt.Errorf("#%d: %s", c.Issue, editedSinceAdmitted)
		}
	}
	return nil
}
