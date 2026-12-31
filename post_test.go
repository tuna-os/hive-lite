package main

import (
	"context"
	"encoding/json"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

func testPost(tracker, title, body string) *UpstreamPost {
	return &UpstreamPost{Tracker: tracker, Title: title, Body: body, AI: &PostAI{Outcome: aiNone},
		Searched: []string{"https://github.com/up/stream/issues/3 same symptom on @alice's box, fixed by up/stream#4"}}
}

func disclosed(body string) string { return strings.TrimSpace(body) + "\n\n" + aiDisclosure }

var newIssueRE = regexp.MustCompile(`\]\((https://github\.com/[^)]*/issues/new\?[^)]*)\)`)

func TestRenderPost(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		inLink     bool
	}{
		{"short body", "Boot fails & stops (100%).\nSee #3.", true},
		{"long body", strings.Repeat("words ", 2000), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := renderPost(testPost("https://github.com/up/stream", "Portal fails: a & b", tc.body), true)
			if strings.Contains(out, "comment here with the link") {
				t.Fatal("a checked post asks for its link")
			}
			for _, want := range []string{"```\nPortal fails: a & b\n```", "```\n" + disclosed(tc.body) + "\n```"} {
				if !strings.Contains(out, want) {
					t.Fatalf("lacks %q:\n%s", want, out)
				}
			}
			m := newIssueRE.FindStringSubmatch(out)
			if m == nil {
				t.Fatalf("no new-issue link:\n%s", out)
			}
			u, err := url.Parse(m[1])
			if err != nil || u.Path != "/up/stream/issues/new" || u.Query().Get("title") != "Portal fails: a & b" {
				t.Fatalf("%v %s", err, m[1])
			}
			if u.Query().Has("body") != tc.inLink || len(m[1]) > maxPostLink {
				t.Fatalf("body in link = %v (%d chars)", u.Query().Has("body"), len(m[1]))
			}
			if tc.inLink && u.Query().Get("body") != disclosed(tc.body) {
				t.Fatalf("body %q", u.Query().Get("body"))
			}
		})
	}
}

func TestRenderPostOtherTracker(t *testing.T) {
	out := renderPost(testPost("https://gitlab.gnome.org/GNOME/gnome-initial-setup", "T", "B"), false)
	if strings.Contains(out, "/issues/new") || !strings.Contains(out, "comment here with the link") {
		t.Fatal(out)
	}
}

func TestRenderPostPullRequest(t *testing.T) {
	for tracker, noun := range map[string]string{
		"https://github.com/up/stream":     "pull request",
		"https://gitlab.gnome.org/GNOME/x": "merge request",
	} {
		p := testPost(tracker, "T", "B")
		p.Kind = postPullRequest
		out := renderPost(p, false)
		if !strings.Contains(out, noun) || strings.Contains(out, "/issues/new") {
			t.Errorf("%s:\n%s", tracker, out)
		}
	}
	if out := renderPost(testPost("https://github.com/up/stream", "T", "B"), true); !strings.Contains(out, "as an issue") {
		t.Errorf("a post without a kind is not an issue:\n%s", out)
	}
}

func TestCheckPostKind(t *testing.T) {
	for _, tc := range []struct {
		kind, probe string
		ok          bool
	}{
		{"", probeUpstreamIssue, true},
		{postIssue, probeUpstreamIssue, true},
		{postPullRequest, probeUpstreamPR, true},
		{"", probeUpstreamPR, false},
		{postIssue, probeUpstreamPR, false},
		{postPullRequest, probeUpstreamIssue, false},
		{"patch", probeUpstreamIssue, false},
	} {
		d := &Decision{Decision: "ESCALATE", Post: testPost("https://github.com/up/stream", "Portal fails", "B"),
			DoneProbe: &DoneProbe{Kind: tc.probe, Repo: "up/stream", Phrase: "portal fails"}}
		d.Post.Kind = tc.kind
		if why := checkPost(d); (why == "") != tc.ok {
			t.Errorf("kind %q with %s: %q", tc.kind, tc.probe, why)
		}
		r, _, _ := probeRig(t, whoOwner, "")
		b := r.bead(t, 7)
		j, _ := json.Marshal(pendingProbe{DoneProbe: *d.DoneProbe})
		b.DoneProbe = string(j)
		if got := r.a.gov.postChecked(b, d.Post); tc.kind != "patch" && got != tc.ok {
			t.Errorf("kind %q with %s: checked = %v", tc.kind, tc.probe, got)
		}
	}
}

// outsideCode is s without its fenced blocks and code spans.
func outsideCode(s string) string {
	var out []string
	fence := ""
	for _, line := range strings.Split(s, "\n") {
		ticks := line[:len(line)-len(strings.TrimLeft(line, "`"))]
		switch {
		case fence == "" && len(ticks) >= 3:
			fence = ticks
		case fence != "" && len(ticks) >= len(fence) && strings.TrimSpace(line[len(ticks):]) == "":
			fence = ""
		case fence == "":
			out = append(out, regexp.MustCompile("``.*?``|`[^`]*`").ReplaceAllString(line, ""))
		}
	}
	return strings.Join(out, "\n")
}

func TestRenderPostStaysInItsBlocks(t *testing.T) {
	p := testPost("https://gitlab.gnome.org/GNOME/x", "A ``` title @bob", "```\n@carol up/stream#5\n````\n@dave")
	p.Searched = append(p.Searched, "https://github.com/up/stream/issues/8 has ` a tick\n@erin #9")
	out := outsideCode(renderPost(p, false))
	for _, leak := range []string{"@", "#", "/issues/"} {
		if strings.Contains(out, leak) {
			t.Fatalf("%q is live in:\n%s", leak, out)
		}
	}
}

func TestCheckPost(t *testing.T) {
	probe := &DoneProbe{Kind: probeUpstreamIssue, Repo: "Up/Stream", Phrase: "portal  FAILS"}
	const gh = "https://github.com/up/stream"
	ok := func() *Decision {
		return &Decision{Decision: "ESCALATE", DoneProbe: probe, Post: testPost(gh, "The portal fails on boot", "B")}
	}
	if why := checkPost(ok()); why != "" {
		t.Fatal(why)
	}
	other := ok()
	other.Post.Tracker, other.DoneProbe = "https://gitlab.gnome.org/GNOME/x", nil
	if why := checkPost(other); why != "" {
		t.Fatal(why)
	}
	if why := checkPost(&Decision{Decision: "ESCALATE"}); why != "" {
		t.Fatal(why)
	}
	for name, spoil := range map[string]func(*Decision){
		"empty title":       func(d *Decision) { d.Post.Title = " " },
		"long title":        func(d *Decision) { d.Post.Title = "portal fails " + strings.Repeat("x", 300) },
		"empty body":        func(d *Decision) { d.Post.Body = "\n" },
		"long body":         func(d *Decision) { d.Post.Body = strings.Repeat("x", maxPostBody+1) },
		"marker":            func(d *Decision) { d.Post.Body = statusMarker },
		"too many searched": func(d *Decision) { d.Post.Searched = make([]string, maxPostSearched+1) },
		"http tracker":      func(d *Decision) { d.Post.Tracker = "http://github.com/up/stream" },
		"no tracker":        func(d *Decision) { d.Post.Tracker = "" },
		"no repo":           func(d *Decision) { d.Post.Tracker = "https://github.com/up" },
		"no probe":          func(d *Decision) { d.DoneProbe = nil },
		"other probe":       func(d *Decision) { d.DoneProbe = &DoneProbe{Kind: probePRMerged, Repo: "up/stream"} },
		"probe repo": func(d *Decision) {
			d.DoneProbe = &DoneProbe{Kind: probeUpstreamIssue, Repo: "up/other", Phrase: "portal"}
		},
		"phrase": func(d *Decision) {
			d.DoneProbe = &DoneProbe{Kind: probeUpstreamIssue, Repo: "up/stream", Phrase: "kernel"}
		},
		"empty phrase": func(d *Decision) { d.DoneProbe = &DoneProbe{Kind: probeUpstreamIssue, Repo: "up/stream"} },
	} {
		d := ok()
		spoil(d)
		if checkPost(d) == "" {
			t.Errorf("%s: not refused", name)
		}
	}
}

func postRuling(t *testing.T, body string) string {
	t.Helper()
	post := testPost("https://gitlab.gnome.org/GNOME/x", "A title", body)
	post.Kind = postIssue // the decider schema requires it
	p, err := json.Marshal(post)
	if err != nil {
		t.Fatal(err)
	}
	return `{"decision":"ESCALATE","who":"owner","rationale":"Only a person can do it.","post":` + string(p) + `}`
}

func TestPostSurvivesReEscalation(t *testing.T) {
	r, _, _ := probeRig(t, whoOwner, "")
	b := r.bead(t, 7)
	why := b.LastError
	// The first ruling had no post: a new ruling on the park adds one.
	rule := func(body string) {
		t.Helper()
		var d Decision
		if err := json.Unmarshal([]byte(postRuling(t, body)), &d); err != nil {
			t.Fatal(err)
		}
		b.DecideWhy = unansweredWhy
		if err := r.a.gov.applyDecision(context.Background(), b, r.fk.issues[7], nil, &d); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want, not string) {
		t.Helper()
		all := comments(r, 7)
		if !strings.Contains(all, want) || not != "" && strings.Contains(all, not) || strings.Count(all, escalationMarker) != 1 {
			t.Fatalf("want %q, not %q:\n%s", want, not, all)
		}
		if strings.Contains(b.LastError, want) {
			t.Fatalf("the post is in LastError: %s", b.LastError)
		}
	}
	rule("first text")
	check("first text", "")
	rule("second text")
	check("second text", "first text")
	// A mechanical re-park, with another reason and a new probe.
	b.DoneProbe = `{"kind":"pr_merged","repo":"o/r","number":41}`
	r.a.gov.escalateWith(context.Background(), b, whoOwner, "something else", nil, false)
	check("second text", "")
	if all := comments(r, 7); !strings.Contains(all, "something else") || strings.Contains(all, why) {
		t.Fatalf("not edited:\n%s", all)
	}
	// A new request without a post drops it.
	b.Escalated = false
	r.a.gov.escalateWith(context.Background(), b, whoOwner, "a new request", nil, true)
	if all := comments(r, 7); strings.Contains(all, "second text") {
		t.Fatalf("a stale post:\n%s", all)
	}
}

func TestDeciderPostReachesTheOwner(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", "WORKER_NOCHANGE=1", "DECISION_JSON="+postRuling(t, "the finished text")))
	r.a.cfg.Governor.Maintainer = "boss"
	r.fk.issues[7] = &Issue{Number: 7, Title: "Report it", Body: "x", State: "open", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.clearBackoff(t)
	r.tick(t)
	if all := comments(r, 7); !strings.Contains(all, "```\n"+disclosed("the finished text")+"\n```") {
		t.Fatalf("no post block:\n%s", all)
	}
	for _, want := range []string{`"post"`} {
		if !strings.Contains(deciderRules, want) || !strings.Contains(string(deciderSchema), want) {
			t.Errorf("the prompt or schema lacks %s", want)
		}
	}
}

func TestMergedStepKeepsThePost(t *testing.T) {
	r, _, _ := probeRig(t, whoOwner, "")
	b := r.bead(t, 7)
	var d Decision
	if err := json.Unmarshal([]byte(postRuling(t, "text after the merge")), &d); err != nil {
		t.Fatal(err)
	}
	b.PR, b.DecideWhy = 41, mergedStepWhy
	if err := r.a.gov.applyDecision(context.Background(), b, r.fk.issues[7], nil, &d); err != nil {
		t.Fatal(err)
	}
	for _, is := range r.fk.issues {
		if strings.HasPrefix(is.Title, "Step left after PR #41") && strings.Contains(is.Body, "```\n"+disclosed("text after the merge")+"\n```") {
			return
		}
	}
	t.Fatal("the step-left issue has no post block")
}

const githubRuling = `{"decision":"ESCALATE","who":"owner","rationale":"Only a person can do it.",` +
	`"done_probe":{"kind":"upstream_issue","repo":"up/stream","phrase":"portal fails"},` +
	`"post":{"ai":{"outcome":"none"},"tracker":"https://github.com/up/stream","title":"The portal fails","body":"the finished text"}}`

const linkRequest = "comment here with the link to the post"

func ruleOn(t *testing.T, r *rig, b *Bead, ruling, decideWhy string, pr *PRState) {
	t.Helper()
	var d Decision
	if err := json.Unmarshal([]byte(ruling), &d); err != nil {
		t.Fatal(err)
	}
	b.DecideWhy = decideWhy
	if err := r.a.gov.applyDecision(context.Background(), b, r.fk.issues[7], pr, &d); err != nil {
		t.Fatal(err)
	}
}

func TestPostSurvivesMergeWaitNote(t *testing.T) {
	r, _, _ := probeRig(t, whoOwner, "")
	b := r.bead(t, 7)
	ruleOn(t, r, b, githubRuling, unansweredWhy+guardedAsk, &PRState{})
	if !mergeOnly(b.LastError) {
		t.Fatalf("not a merge wait: %s", b.LastError)
	}
	r.a.gov.noteMergeWait(context.Background(), b, &mergeWait{Why: b.LastError, Head: "abc"}, "PR #41 is not ready.")
	all := comments(r, 7)
	for _, want := range []string{"PR #41 is not ready.", "```\n" + disclosed("the finished text") + "\n```", "/up/stream/issues/new?", "hive-lite checks about hourly"} {
		if !strings.Contains(all, want) {
			t.Errorf("lacks %q:\n%s", want, all)
		}
	}
	if strings.Contains(all, linkRequest) || strings.Contains(b.LastError, "the finished text") {
		t.Errorf("a link request, or the post in LastError:\n%s\n%s", all, b.LastError)
	}
	// With the check gone, the same comment asks for the link.
	b.DoneProbe = ""
	r.a.gov.noteMergeWait(context.Background(), b, &mergeWait{Why: b.LastError, Head: "abc"}, "PR #41 is ready.")
	if all := comments(r, 7); !strings.Contains(all, linkRequest) {
		t.Errorf("no link request:\n%s", all)
	}
}

func TestGithubPostWithoutACheckAsksForTheLink(t *testing.T) {
	for name, tc := range map[string]struct {
		arrange func(*rig, *Bead)
		checked bool
	}{
		"checked": {func(*rig, *Bead) {}, true},
		"spent probe": {func(r *rig, b *Bead) {
			key := DoneProbe{Kind: probeUpstreamIssue, Repo: "up/stream", Phrase: "portal fails"}.key()
			r.a.store.SetCommentMark(b.Repo, b.Issue, spentProbesMark, CommentMark{At: 1, Key: key})
		}, false},
		"no maintainer": {func(r *rig, _ *Bead) { r.a.cfg.Governor.Maintainer = "" }, false},
	} {
		t.Run(name, func(t *testing.T) {
			r, _, _ := probeRig(t, whoOwner, "")
			b := r.bead(t, 7)
			tc.arrange(r, b)
			ruleOn(t, r, b, githubRuling, unansweredWhy, nil)
			all := comments(r, 7)
			if !strings.Contains(all, "the finished text") || strings.Contains(all, linkRequest) == tc.checked ||
				strings.Contains(all, "hive-lite checks about hourly") != tc.checked {
				t.Fatalf("checked = %v:\n%s", tc.checked, all)
			}
		})
	}
}

func TestMergedStepAsksForTheLink(t *testing.T) {
	r, _, _ := probeRig(t, whoOwner, "")
	b := r.bead(t, 7)
	b.PR = 41
	ruleOn(t, r, b, githubRuling, mergedStepWhy, nil)
	for _, is := range r.fk.issues {
		if strings.HasPrefix(is.Title, "Step left after PR #41") {
			if !strings.Contains(is.Body, linkRequest) {
				t.Fatalf("no link request:\n%s", is.Body)
			}
			return
		}
	}
	t.Fatal("no step-left issue")
}

const rulesURL = "https://github.com/up/stream/blob/main/docs/CONTRIBUTING.md"

func ownWordsDecision() *Decision {
	return &Decision{Decision: "ESCALATE", Post: &UpstreamPost{Tracker: "https://github.com/up/stream",
		AI:    &PostAI{Outcome: aiFound, OwnWords: true, Links: []string{rulesURL}},
		Facts: []string{"Version: 258.1", "Output:\n```\n@bob up/stream#5\n```", "src/x.c:12 by @carol"}}}
}

func TestOwnWordsPost(t *testing.T) {
	d := ownWordsDecision()
	if why := checkPost(d); why != "" {
		t.Fatal(why)
	}
	out := renderPost(d.Post, false)
	for _, want := range []string{"in your own words", "Version: 258.1", "<" + rulesURL + ">",
		"(https://github.com/up/stream/issues/new)", "comment here with the link"} {
		if !strings.Contains(out, want) {
			t.Errorf("lacks %q:\n%s", want, out)
		}
	}
	for _, not := range []string{"Ready to post", "Title:", "Text:", "issues/new?", aiDisclosure} {
		if strings.Contains(out, not) {
			t.Errorf("has %q:\n%s", not, out)
		}
	}
	for _, leak := range []string{"@", "#"} {
		if strings.Contains(outsideCode(out), leak) {
			t.Errorf("%q is live in:\n%s", leak, out)
		}
	}
}

func TestPostShowsTheAIRules(t *testing.T) {
	for outcome, want := range map[string]string{
		aiFound: "<" + rulesURL + ">", aiNone: "no rule on AI was found", aiUnread: "could not be read",
	} {
		p := testPost("https://gitlab.gnome.org/GNOME/x", "T", "B")
		p.AI = &PostAI{Outcome: outcome, Asks: []string{"a `bugreport` id from @dave"}}
		if outcome == aiFound {
			p.AI.Links = []string{rulesURL}
		}
		out := renderPost(p, false)
		for _, w := range []string{want, "also asks for", "bugreport", disclosed("B")} {
			if !strings.Contains(out, w) {
				t.Errorf("%s: lacks %q:\n%s", outcome, w, out)
			}
		}
		if strings.Contains(outsideCode(out), "@") {
			t.Errorf("%s: a live mention:\n%s", outcome, out)
		}
	}
}

func TestCheckPostAIRules(t *testing.T) {
	for name, spoil := range map[string]func(*Decision){
		"no outcome":      func(d *Decision) { d.Post.AI = nil },
		"unknown outcome": func(d *Decision) { d.Post.AI.Outcome = "fine" },
		"found, no link":  func(d *Decision) { d.Post.AI.Links = nil },
		"http link":       func(d *Decision) { d.Post.AI.Links = []string{"http://example.org/x"} },
		"link breaks out": func(d *Decision) { d.Post.AI.Links = []string{"https://example.org/x>@bob"} },
		"issue link":      func(d *Decision) { d.Post.AI.Links = []string{"https://github.com/up/stream/issues/1"} },
		"own words, none": func(d *Decision) { d.Post.AI.Outcome = aiNone },
		"title to paste":  func(d *Decision) { d.Post.Title = "T" },
		"body to paste":   func(d *Decision) { d.Post.Body = "B" },
		"no facts":        func(d *Decision) { d.Post.Facts = []string{" "} },
		"long facts":      func(d *Decision) { d.Post.Facts = []string{strings.Repeat("x", maxPostBody+1)} },
		"marker":          func(d *Decision) { d.Post.Facts = []string{statusMarker} },
		"too many asks":   func(d *Decision) { d.Post.AI.Asks = make([]string, maxPostList+1) },
		"upstream probe": func(d *Decision) {
			d.DoneProbe = &DoneProbe{Kind: probeUpstreamIssue, Repo: "up/stream", Phrase: "portal"}
		},
	} {
		d := ownWordsDecision()
		spoil(d)
		if checkPost(d) == "" {
			t.Errorf("%s: not refused", name)
		}
	}
}

func TestDeciderReadsAIRules(t *testing.T) {
	for _, want := range []string{"contribution guide", "agent file", "issue form", `"own_words"`, `"unread"`} {
		if !strings.Contains(deciderRules, want) {
			t.Errorf("the prompt lacks %s", want)
		}
	}
	if !strings.Contains(string(deciderSchema), `"own_words"`) {
		t.Error("the schema lacks own_words")
	}
}
