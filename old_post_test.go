package main

import (
	"context"
	"encoding/json"
	"os"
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
	if all := comments(r, 7); !strings.Contains(all, "the old text") || b.DoneProbe == "" {
		t.Fatalf("no old post and probe:\n%s", all)
	}
	return r, rulings, log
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
