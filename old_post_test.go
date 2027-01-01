package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// oldPostRig parks issue 7 for the owner with a post stored before the other
// project's rules on AI were checked (#549), unless ai is set.
func oldPostRig(t *testing.T, ai *PostAI) (*rig, func() int, string) {
	t.Helper()
	r, rulings, log := probeRig(t, whoOwner, "")
	b := r.bead(t, 7)
	p := testPost("https://github.com/up/stream", "The portal fails", "the old text")
	p.AI = ai
	r.a.gov.setProbe(b, &DoneProbe{Kind: probeUpstreamIssue, Repo: "up/stream", Phrase: "portal fails"}, whoOwner)
	r.a.gov.setPost(b, b.LastError, p)
	r.a.gov.escalateWith(context.Background(), b, whoOwner, b.LastError, nil, false)
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	if b.DoneProbe == "" {
		t.Fatal("no probe")
	}
	r.showOldPost(t, p)
	return r, rulings, log
}

// showOldPost puts p's text into the escalation comment, as the daemon that
// stored it did.
func (r *rig) showOldPost(t *testing.T, p *UpstreamPost) {
	t.Helper()
	r.fk.mu.Lock()
	defer r.fk.mu.Unlock()
	for i, c := range r.fk.comments[7] {
		if strings.HasPrefix(c.Body, escalationMarker) {
			if !strings.Contains(c.Body, "the old text") {
				r.fk.comments[7][i].Body += "\n\n" + renderPost(p, true)
			}
			return
		}
	}
	t.Fatal("no escalation comment")
}

// An old post does not lift a park that no unasked ruling may move, and its text
// does not stay ready to paste where the park shows it.
func TestAnOldPostLeavesAHeldParkAlone(t *testing.T) {
	old := func() *UpstreamPost {
		p := testPost("https://github.com/up/stream", "The portal fails", "the old text")
		p.AI = nil
		return p
	}
	// park parks issue 7 for the owner with an old post and the reason why.
	park := func(t *testing.T, r *rig, b *Bead, why string) {
		t.Helper()
		r.a.gov.setPost(b, why, old())
		r.a.gov.escalateWith(context.Background(), b, whoOwner, why, nil, true)
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
		r.showOldPost(t, old())
	}
	for name, tc := range map[string]struct {
		setup func(t *testing.T) (*rig, func() int)
		shown bool // the comment is of a park that has ended
	}{
		"labelled by hand": {shown: true, setup: func(t *testing.T) (*rig, func() int) {
			r, rulings, _ := oldPostRig(t, nil)
			b := r.bead(t, 7)
			b.LastError = parkedByLabel
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
			return r, rulings
		}},
		"merge only": {setup: func(t *testing.T) (*rig, func() int) {
			r, rulings, _ := probeRig(t, whoOwner, "")
			park(t, r, r.bead(t, 7), "PR #1 is approved; "+ownerMerges)
			return r, rulings
		}},
		// The merge wait writes its comment itself once it has a note.
		"merge only with a note": {setup: func(t *testing.T) (*rig, func() int) {
			r, rulings, _ := probeRig(t, whoOwner, "")
			b := r.bead(t, 7)
			why := "PR #1 is approved; " + ownerMerges
			b.setMergeWait(&mergeWait{Why: why, Note: "It is ready."})
			r.a.gov.setPost(b, why, old())
			b.LastError = "a failed branch update"
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
			r.showOldPost(t, old())
			return r, rulings
		}},
		"conflict limit": {setup: func(t *testing.T) (*rig, func() int) {
			r, rulings, _ := probeRig(t, whoOwner, "")
			b := r.bead(t, 7)
			b.ConflictTotal = 1000
			park(t, r, b, "100 "+parkConflictCap)
			if !r.a.gov.stoppedAtConflictCap(b) {
				t.Fatal("not at the limit")
			}
			return r, rulings
		}},
		"owner step": {setup: func(t *testing.T) (*rig, func() int) {
			r := heldByTriage(t, ownerRuling)
			r.settle(t)
			b := r.bead(t, 7)
			if !b.Escalated || !strings.HasPrefix(b.LastError, ownerStepWhy) {
				t.Fatalf("not parked for the step: %+v", b)
			}
			r.a.gov.setPost(b, b.LastError, old())
			r.showOldPost(t, old())
			return r, func() int { return len(r.stepPrompts()) }
		}},
	} {
		for _, failed := range []bool{false, true} {
			// A hand label is the reason itself.
			if failed && name == "labelled by hand" {
				continue
			}
			t.Run(fmt.Sprintf("%s, failed ruling %v", name, failed), func(t *testing.T) {
				r, rulings := tc.setup(t)
				if failed {
					b := r.bead(t, 7)
					b.LastError = "decider: judge: no valid decision"
					if err := r.a.store.Save(b); err != nil {
						t.Fatal(err)
					}
				}
				before, n, said := r.bead(t, 7), rulings(), r.commentCount(7)
				labels := slices.Clone(r.fk.issues[7].Labels)
				r.unbackedTicks(t, 4)
				b, all := r.bead(t, 7), comments(r, 7)
				if got := rulings(); got != n {
					t.Fatalf("%d rulings, want %d", got, n)
				}
				if b.Stage != before.Stage || !b.Escalated || b.LastError != before.LastError || b.StepHeld != before.StepHeld ||
					b.ConflictTotal != before.ConflictTotal || !slices.Equal(r.fk.issues[7].Labels, labels) {
					t.Fatalf("the park changed: %+v, was %+v", b, before)
				}
				if strings.Contains(all, "the old text") != tc.shown || r.commentCount(7) != said {
					t.Fatalf("old text shown: want %v:\n%s", tc.shown, all)
				}
				if r.a.store.CommentMark("o/r", 7, oldPostMark).At != 0 {
					t.Fatal("marked as ruled on, so it never is")
				}
			})
		}
	}
}

// A re-ruling for another reason that fails leaves the park, its comment and its
// post, and changes only the bead's reason (#549).
func TestAnOldPostIsRuledOnAfterAFailedRuling(t *testing.T) {
	for name, tc := range map[string]struct{ pending bool }{
		"failed before": {},
		"pending":       {pending: true},
	} {
		t.Run(name, func(t *testing.T) {
			r, rulings, log := oldPostRig(t, nil)
			b := r.bead(t, 7)
			parkedFor := b.LastError
			if r.a.gov.postRecord(b).Dirty {
				t.Fatal("the comment does not show the post")
			}
			if tc.pending {
				b.DecideWhy = textChangedWhy + "; rule again."
				b.BackoffUntil = time.Now().Add(time.Hour).Unix()
			} else {
				r.a.gov.escalate(context.Background(), b, "decider: judge: no valid decision")
			}
			if err := r.a.store.Save(b); err != nil {
				t.Fatal(err)
			}
			if tc.pending {
				// The ruling can be a long way off.
				r.tick(t)
				if all := comments(r, 7); strings.Contains(all, "the old text") {
					t.Fatalf("ready to paste while a ruling is pending:\n%s", all)
				}
				r.a.cfg.Agents["judge"].Env["DECISION_JSON"] = "nonsense"
			}
			r.unbackedTicks(t, 12)
			if all := comments(r, 7); strings.Contains(all, "the old text") {
				t.Fatalf("still ready to paste:\n%s", all)
			}
			p := allPrompts(t, log)
			_, asked, ok := strings.Cut(p, oldPostWhy)
			if !ok || r.a.store.CommentMark("o/r", 7, oldPostMark).At == 0 {
				t.Fatalf("not sent to the decider:\n%s", p)
			}
			if !strings.Contains(asked, parkedFor) {
				t.Fatalf("the decider is not told what the park is for, %q:\n%s", parkedFor, asked)
			}
			n := rulings()
			r.unbackedTicks(t, 6)
			if got := rulings(); got != n {
				t.Fatalf("triggered again: %d rulings, want %d", got, n)
			}
		})
	}
}

func (r *rig) unbackedTicks(t *testing.T, n int) {
	t.Helper()
	for range n {
		r.clearBackoff(t)
		r.tick(t)
	}
}

func TestAPostWrittenBeforeTheAIRulesIsRuledOnAgain(t *testing.T) {
	p := ownWordsDecision().Post
	p.Kind = postIssue // the decider schema requires it
	ownWords, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	const same = `{"decision":"ESCALATE","who":"owner","rationale":"Only a person can do it."`
	for name, tc := range map[string]struct{ ruling, want string }{
		// The same who and why would keep the old post on any other new ruling.
		"no post":   {same + `}`, "Only a person can do it."},
		"own words": {same + `,"post":` + string(ownWords) + `}`, "in your own words"},
	} {
		t.Run(name, func(t *testing.T) {
			r, rulings, _ := oldPostRig(t, nil)
			r.a.cfg.Agents["judge"].Env["DECISION_JSON"] = tc.ruling
			before, said := rulings(), r.commentCount(7)
			r.unbackedTicks(t, 4)
			if n := rulings(); n != before+1 {
				t.Fatalf("%d rulings, want %d", n, before+1)
			}
			b, all := r.bead(t, 7), comments(r, 7)
			if !b.Escalated || b.Stage != StNeedsHuman || b.DecideWhy != "" {
				t.Fatalf("not parked: %+v", b)
			}
			if strings.Contains(all, "the old text") || strings.Contains(all, "hive-lite checks about hourly") || !strings.Contains(all, tc.want) {
				t.Fatalf("want %q and no old post:\n%s", tc.want, all)
			}
			if r.commentCount(7) != said {
				t.Fatalf("a second comment:\n%s", all)
			}
			if b.DoneProbe != "" {
				t.Fatalf("the old probe survived: %s", b.DoneProbe)
			}
		})
	}
}

func TestAnOldPostIsRuledOnOnceWithoutARuling(t *testing.T) {
	r, rulings, log := oldPostRig(t, nil)
	r.a.cfg.Agents["judge"].Env["DECISION_JSON"] = "nonsense"
	before := rulings()
	r.unbackedTicks(t, 12)
	if all := comments(r, 7); strings.Contains(all, "the old text") {
		t.Fatalf("still ready to paste:\n%s", all)
	}
	n := rulings()
	if n == before || !strings.Contains(allPrompts(t, log), oldPostWhy) {
		t.Fatalf("not sent to the decider: %d rulings", n)
	}
	r.unbackedTicks(t, 6)
	if got := rulings(); got != n {
		t.Fatalf("triggered again: %d rulings, want %d", got, n)
	}
}

func TestAPostWithTheAIRulesIsLeftAlone(t *testing.T) {
	r, rulings, _ := oldPostRig(t, &PostAI{Outcome: aiNone})
	before := rulings()
	r.unbackedTicks(t, 3)
	if n := rulings(); n != before || !strings.Contains(comments(r, 7), "the old text") {
		t.Fatalf("%d rulings, want %d:\n%s", n, before, comments(r, 7))
	}
}

func TestAnAnswerWinsOverAnOldPost(t *testing.T) {
	r, _, log := oldPostRig(t, nil)
	r.fk.mu.Lock()
	r.fk.comments[7] = append(r.fk.comments[7], Comment{ID: 901, Body: "Do this instead.", User: User{"boss"}, AuthorAssociation: "OWNER", CreatedAt: time.Now().Add(time.Minute)})
	r.fk.issues[7].UpdatedAt = time.Now().Add(10 * time.Minute).UTC().Format(time.RFC3339)
	r.fk.mu.Unlock()
	r.unbackedTicks(t, 2)
	if p := allPrompts(t, log); !strings.Contains(p, answeredWhy) || strings.Contains(p, oldPostWhy) {
		t.Fatalf("the answer does not win:\n%s", p)
	}
}

func allPrompts(t *testing.T, log string) string {
	t.Helper()
	p, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	return string(p)
}
