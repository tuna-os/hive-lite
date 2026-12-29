package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// history is what GitHub answers about an issue by "author": opened at 10:00, labelled at each of labelled, with the
// body edited at each of edits and the title changed at each of renames, all written "minute:login".
func history(t *testing.T, assoc string, labelled []string, edits, renames []string) map[string]any {
	t.Helper()
	at := func(m string) string { return "2026-01-01T10:" + m + ":00Z" }
	nodes, bodies := []map[string]any{}, []map[string]any{}
	for _, m := range labelled {
		nodes = append(nodes, map[string]any{"__typename": "LabeledEvent", "createdAt": at(m), "label": map[string]any{"name": "Stage/010-Actionable"}})
	}
	for _, e := range renames {
		m, who, _ := strings.Cut(e, ":")
		nodes = append(nodes, map[string]any{"__typename": "RenamedTitleEvent", "createdAt": at(m), "actor": map[string]any{"login": who}})
	}
	for _, e := range edits {
		m, who, _ := strings.Cut(e, ":")
		bodies = append(bodies, map[string]any{"editedAt": at(m), "editor": map[string]any{"login": who}})
	}
	return map[string]any{"createdAt": at("00"), "authorAssociation": assoc, "author": map[string]any{"login": "author"},
		"userContentEdits": map[string]any{"nodes": bodies}, "timelineItems": map[string]any{"nodes": nodes}}
}

func TestDriftedFromAdmittedText(t *testing.T) {
	labels := []string{"stage/010-actionable"}
	for _, c := range []struct {
		name                     string
		assoc                    string
		labelled, edits, renames []string
		want                     bool
	}{
		{name: "never edited", labelled: []string{"05"}},
		{name: "edited before the label", labelled: []string{"05"}, edits: []string{"00:author", "03:author"}, renames: []string{"04:author"}},
		{name: "body edited after", labelled: []string{"05"}, edits: []string{"07:author"}, want: true},
		{name: "title changed after", labelled: []string{"05"}, renames: []string{"07:author"}, want: true},
		{name: "edited in the label's second", labelled: []string{"05"}, edits: []string{"05:author"}, want: true},
		{name: "a maintainer's edit", labelled: []string{"05"}, edits: []string{"07:maintainer"}, renames: []string{"08:maintainer"}},
		{name: "a maintainer's edit does not clear the author's", labelled: []string{"05"}, edits: []string{"07:author", "09:maintainer"}, want: true},
		{name: "labelled again", labelled: []string{"05", "09"}, edits: []string{"07:author"}},
		{name: "a writer's own issue", assoc: "MEMBER", labelled: []string{"05"}, edits: []string{"07:author"}},
		{name: "no label event: the text it was opened with", edits: []string{"07:author"}, want: true},
	} {
		b, err := json.Marshal(history(t, c.assoc, c.labelled, c.edits, c.renames))
		if err != nil {
			t.Fatal(err)
		}
		var h issueHistory
		if err := json.Unmarshal(b, &h); err != nil {
			t.Fatal(err)
		}
		if got := h.driftedFrom(labels); got != c.want {
			t.Errorf("%s: drifted = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestEditedSinceAdmittedIsNotWorkedUntilAdmittedAgain(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.issues[7] = &Issue{Number: 7, Title: "fix: a thing", UpdatedAt: "1", Labels: []Label{{Name: "stage/010-actionable"}}}
	r.fk.history = map[int]map[string]any{7: history(t, "NONE", []string{"05"}, []string{"07:author"}, nil)}
	r.tick(t)
	if b, _ := r.a.store.Bead(beadID("o/r", 7)); b != nil {
		t.Fatalf("an edited issue was taken up: %+v", b)
	}
	if said := r.fk.comments[7]; len(said) != 1 || !strings.Contains(said[0].Body, "add it again") {
		t.Fatalf("the issue was not told why once: %+v", said)
	}
	r.tick(t)
	if said := r.fk.comments[7]; len(said) != 1 {
		t.Fatalf("told again: %+v", said)
	}
	// Removing and adding the label bumps updated_at and records a new label event.
	r.fk.history[7] = history(t, "NONE", []string{"05", "09"}, []string{"07:author"}, nil)
	r.fk.issues[7].UpdatedAt = "2"
	r.tick(t)
	if r.bead(t, 7).PR == 0 {
		t.Fatalf("admitted again, but not worked: %+v", r.bead(t, 7))
	}
}

func TestEditAfterTheWorkIsNotMerged(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.fk.issues[7] = &Issue{Number: 7, Title: "fix: a thing", UpdatedAt: "1", Labels: []Label{{Name: "stage/010-actionable"}}}
	r.tick(t)
	b := r.bead(t, 7)
	if b.PR == 0 {
		t.Fatalf("no PR: %+v", b)
	}
	// The edit lands after the tick read the list: only the check at the merge can see it.
	r.fk.history = map[int]map[string]any{7: history(t, "NONE", []string{"05"}, []string{"07:author"}, nil)}
	if err := r.a.gov.merge(context.Background(), b, b.PR, b.HeadSHA); err == nil || !strings.Contains(err.Error(), "after it was admitted") {
		t.Fatalf("merge = %v", err)
	}
	r.fk.issues[7].UpdatedAt = "2"
	r.tick(t)
	r.tick(t)
	if r.fk.merges != 0 {
		t.Fatalf("merged %d times", r.fk.merges)
	}
}
