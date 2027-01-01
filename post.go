package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"reflect"
	"strings"
	"unicode"
	"unicode/utf8"
)

// UpstreamPost is a report or request that the owner posts on another project:
// finished text, or facts to write it from where the project wants people to
// write for themselves. hive-lite never posts it itself.
type UpstreamPost struct {
	Kind     string   `json:"kind,omitempty"` // postIssue when empty
	Tracker  string   `json:"tracker"`
	Title    string   `json:"title,omitempty"`
	Body     string   `json:"body,omitempty"`
	Facts    []string `json:"facts,omitempty"`
	AI       *PostAI  `json:"ai,omitempty"`
	Searched []string `json:"searched,omitempty"`
}

// PostAI is what the other project's own files say about AI.
type PostAI struct {
	Outcome  string   `json:"outcome"`
	Links    []string `json:"links,omitempty"`
	OwnWords bool     `json:"own_words,omitempty"`
	Asks     []string `json:"asks,omitempty"`
}

const (
	aiFound  = "found"
	aiNone   = "none"
	aiUnread = "unread"

	aiDisclosure = "This report was written with the help of an AI."
)

const (
	maxPostTitle    = 256
	maxPostBody     = 30000
	maxPostSearched = 20
	maxPostList     = 40
	maxPostLink     = 6000

	postMark = "escalation-post"
	// oldPostMark: the item's post from before the AI-rules check was ruled on.
	// oldPostHiddenMark: Key is the park whose comment withholds its text.
	oldPostMark       = "old-post-ruled"
	oldPostHiddenMark = "old-post-hidden"

	oldPostWhy = "the post on this park was written before the other project's rules on AI were checked"

	postIssue       = "issue"
	postPullRequest = "pull_request" // also a GitLab merge request
)

// probeKind is the done_probe that sees p on GitHub.
func (p *UpstreamPost) probeKind() string {
	if p.Kind == postPullRequest {
		return probeUpstreamPR
	}
	return probeUpstreamIssue
}

// githubRepo is the owner/name of a tracker on github.com. github is true for
// any tracker on that host, also one that names no repo.
func (p *UpstreamPost) githubRepo() (repo string, github bool) {
	u, err := url.Parse(p.Tracker)
	if err != nil || !strings.EqualFold(u.Hostname(), "github.com") && !strings.EqualFold(u.Hostname(), "www.github.com") {
		return "", false
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 2 {
		return "", true
	}
	repo = parts[0] + "/" + strings.TrimSuffix(parts[1], ".git")
	if !githubRepoRE.MatchString(repo) || parts[1] == "." || parts[1] == ".." {
		return "", true
	}
	return repo, true
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// checkPost says why d's post cannot be handed to the owner, or "".
func checkPost(d *Decision) string {
	p := d.Post
	if d.Decision != "ESCALATE" || p == nil {
		return ""
	}
	u, err := url.Parse(p.Tracker)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		strings.ContainsFunc(p.Tracker, func(r rune) bool { return r == '`' || unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return "post.tracker is not an https URL"
	}
	title, ownWords := oneLine(p.Title), p.ownWords()
	all := title + p.Body + strings.Join(p.Facts, " ") + strings.Join(p.Searched, " ")
	if why := checkPostAI(p.AI); why != "" {
		return why
	}
	all += strings.Join(p.AI.Asks, " ")
	switch {
	case p.Kind != "" && p.Kind != postIssue && p.Kind != postPullRequest:
		return fmt.Sprintf("post.kind is not %s or %s", postIssue, postPullRequest)
	case ownWords && (title != "" || strings.TrimSpace(p.Body) != ""):
		return "post.title and post.body must be empty with post.ai.own_words: give post.facts, not text to paste"
	case ownWords && strings.TrimSpace(strings.Join(p.Facts, "")) == "":
		return "post.facts is empty"
	case len(p.Facts) > maxPostList:
		return fmt.Sprintf("post.facts has over %d entries", maxPostList)
	case utf8.RuneCountInString(strings.Join(p.Facts, "")) > maxPostBody:
		return fmt.Sprintf("post.facts is over %d characters", maxPostBody)
	case !ownWords && title == "":
		return "post.title is empty"
	case utf8.RuneCountInString(title) > maxPostTitle:
		return fmt.Sprintf("post.title is over %d characters", maxPostTitle)
	case !ownWords && strings.TrimSpace(p.Body) == "":
		return "post.body is empty"
	case utf8.RuneCountInString(p.Body) > maxPostBody:
		return fmt.Sprintf("post.body is over %d characters", maxPostBody)
	case len(p.Searched) > maxPostSearched:
		return fmt.Sprintf("post.searched has over %d entries", maxPostSearched)
	case strings.Contains(all, "<!-- hive-lite"):
		return "post holds a hive-lite marker"
	}
	repo, github := p.githubRepo()
	if !github {
		return ""
	}
	if repo == "" {
		return "post.tracker names no GitHub owner/name"
	}
	probe := d.DoneProbe
	if ownWords {
		// The owner chooses the title, so no phrase can be known to be in it.
		if probe != nil && (probe.Kind == probeUpstreamIssue || probe.Kind == probeUpstreamPR) {
			return fmt.Sprintf("a post with post.ai.own_words takes no %s done_probe", probe.Kind)
		}
		return ""
	}
	if probe == nil || probe.Kind != p.probeKind() || !strings.EqualFold(probe.Repo, repo) {
		return fmt.Sprintf(`a post to GitHub needs "done_probe" of kind %s with repo %q`, p.probeKind(), repo)
	}
	if phrase := oneLine(probe.Phrase); phrase == "" || !strings.Contains(strings.ToLower(title), strings.ToLower(phrase)) {
		return "the done_probe phrase is not in post.title"
	}
	return ""
}

func (p *UpstreamPost) ownWords() bool { return p.AI != nil && p.AI.OwnWords }

// checkPostAI says why ai does not tell what the other project says on AI, or "".
func checkPostAI(ai *PostAI) string {
	switch {
	case ai == nil || ai.Outcome != aiFound && ai.Outcome != aiNone && ai.Outcome != aiUnread:
		return fmt.Sprintf(`post.ai.outcome must be %q, %q or %q`, aiFound, aiNone, aiUnread)
	case ai.Outcome == aiFound && len(ai.Links) == 0:
		return "post.ai.links is empty: link the rule you found"
	case ai.OwnWords && ai.Outcome != aiFound:
		return fmt.Sprintf("post.ai.own_words needs post.ai.outcome %q", aiFound)
	case len(ai.Links) > maxPostList || len(ai.Asks) > maxPostList:
		return fmt.Sprintf("post.ai has over %d links or asks", maxPostList)
	}
	for _, link := range ai.Links {
		if !ruleLink(link) {
			return "post.ai.links needs https URLs of files or pages, not of issues, pull requests or discussions"
		}
	}
	return ""
}

// ruleLink: link can be shown live. A link to a thread would show up on it.
func ruleLink(link string) bool {
	u, err := url.Parse(link)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || len(link) > 500 ||
		strings.ContainsFunc(link, func(r rune) bool {
			return strings.ContainsRune("`<>", r) || unicode.IsSpace(r) || unicode.IsControl(r)
		}) {
		return false
	}
	path := u.Path + "/"
	return !strings.Contains(path, "/issues/") && !strings.Contains(path, "/pull/") && !strings.Contains(path, "/discussions/")
}

// postChecked: b's park has a check that will see p once it is posted.
func (g *Governor) postChecked(b *Bead, p *UpstreamPost) bool {
	var probe pendingProbe
	repo, _ := p.githubRepo()
	return repo != "" && g.deciderOn() && json.Unmarshal([]byte(b.DoneProbe), &probe) == nil &&
		probe.Kind == p.probeKind() && strings.EqualFold(probe.Repo, repo) &&
		strings.Contains(strings.ToLower(oneLine(p.Title)), strings.ToLower(probe.Phrase))
}

// renderPost is the block of the comment that hands p to the owner. checked says
// that hive-lite looks for the post itself; else the owner is asked for its link.
func renderPost(p *UpstreamPost, checked bool) string {
	if p == nil {
		return ""
	}
	title, body := oneLine(p.Title), strings.TrimSpace(p.Body)
	repo, github := p.githubRepo()
	noun, looked := "an issue", "issues"
	if p.Kind == postPullRequest {
		noun, looked = "a merge request", "issues and requests"
		if github {
			noun = "a pull request"
		}
	}
	var s strings.Builder
	if p.ownWords() {
		what := "report"
		if p.Kind == postPullRequest {
			what = strings.TrimPrefix(noun, "a ")
		}
		fmt.Fprintf(&s, "**Write this %s yourself** on %s, in your own words: the project's rules on AI ask for that, "+
			"so there is no text to paste. hive-lite does not post it.\n\nFacts to write from:", what, codeSpan(p.Tracker))
		for _, fact := range p.Facts {
			switch fact = strings.TrimSpace(fact); {
			case fact == "":
			case strings.Contains(fact, "\n") || utf8.RuneCountInString(fact) > 200:
				s.WriteString("\n\n" + codeBlock(fact, 2*maxPostBody))
			default:
				s.WriteString("\n\n" + codeSpan(fact))
			}
		}
	} else {
		body += "\n\n" + aiDisclosure
		fmt.Fprintf(&s, "**Ready to post** as %s on %s. hive-lite does not post it.\n\nTitle:\n\n%s\n\nText:\n\n%s",
			noun, codeSpan(p.Tracker), codeBlock(title, 2*maxPostTitle), codeBlock(body, 2*maxPostBody))
	}
	renderPostAI(&s, p.AI)
	fmt.Fprintf(&s, "\n\nExisting upstream %s looked at:", looked)
	if len(p.Searched) == 0 {
		s.WriteString(" none listed.")
	} else {
		s.WriteString("\n")
		for _, line := range p.Searched {
			if line = oneLine(line); line != "" {
				s.WriteString("\n- " + codeSpan(line))
			}
		}
	}
	if repo != "" && p.Kind != postPullRequest {
		link, note := "https://github.com/"+repo+"/issues/new", "empty: you write the title and text"
		if !p.ownWords() {
			base := link + "?"
			link, note = base+url.Values{"title": {title}}.Encode(), "the title is filled in; paste the text"
			if full := base + (url.Values{"title": {title}, "body": {body}}).Encode(); len(full) <= maxPostLink {
				link, note = full, "the title and text are filled in"
			}
		}
		fmt.Fprintf(&s, "\n\n[Open the new-issue form](%s) (%s).", link, note)
	}
	if !checked {
		s.WriteString("\n\nAfter you post it, comment here with the link to the post.")
	}
	return s.String()
}

// renderPostAI writes what the other project's files say on AI.
func renderPostAI(s *strings.Builder, ai *PostAI) {
	if ai == nil || checkPostAI(ai) != "" {
		s.WriteString("\n\nThe project's rules on AI were not checked: read them before you post.")
		return
	}
	switch ai.Outcome {
	case aiFound:
		s.WriteString("\n\nThe project's rules on AI:")
	case aiNone:
		s.WriteString("\n\nIn the project's files, no rule on AI was found.")
	case aiUnread:
		s.WriteString("\n\nThe project's rules on AI could not be read: read them before you post.")
	}
	for _, link := range ai.Links {
		s.WriteString("\n- <" + link + ">")
	}
	if len(ai.Asks) > 0 {
		s.WriteString("\n\nThe project also asks for:")
		for _, ask := range ai.Asks {
			if ask = oneLine(ask); ask != "" {
				s.WriteString("\n- " + codeSpan(ask))
			}
		}
	}
}

// postRecord is the post of b's park, and the request it came with. It is kept
// apart from the reason, which goes to logs and the status comment.
type postRecord struct {
	Why   string        `json:"why"`
	Post  *UpstreamPost `json:"post,omitempty"`
	Dirty bool          `json:"dirty,omitempty"` // the comment does not show it yet
}

func (g *Governor) postRecord(b *Bead) (r postRecord) {
	_ = json.Unmarshal([]byte(g.store.CommentMark(b.Repo, b.Issue, postMark).Key), &r)
	return r
}

func (g *Governor) savePost(b *Bead, r postRecord) {
	var m CommentMark
	if r.Post != nil || r.Dirty {
		j, _ := json.Marshal(r)
		m.Key = string(j)
	}
	g.store.SetCommentMark(b.Repo, b.Issue, postMark, m)
}

// old reports that p was stored without the AI-rules result, which no new
// ruling can be (checkPost).
func (p *UpstreamPost) old() bool { return p.AI == nil }

// postBlock is renderPost for an escalation comment, which never offers the
// text of an old post.
func (g *Governor) postBlock(b *Bead, p *UpstreamPost) string {
	if p.old() {
		return fmt.Sprintf("**Do not post the text** that was prepared for %s: it was written before that project's rules on AI "+
			"were checked, so it is not shown.", codeSpan(p.Tracker))
	}
	return renderPost(p, g.postChecked(b, p))
}

// oldPost is the record of b's park when the post in it is old. It belongs to the
// park if the escalation comment shows its reason: a ruling that fails changes
// the bead's reason and leaves the park, its comment and its post (#549). The
// bead's reason counts too, for a merge wait's comment and for a failed edit.
func (g *Governor) oldPost(b *Bead) (postRecord, bool) {
	r := g.postRecord(b)
	// A record can outlive its park, and a park by hand or by the PR is not it.
	if r.Post == nil || !r.Post.old() || !decidable(b) || g.running(b.ID) {
		return r, false
	}
	_, shown, _ := strings.Cut(g.store.CommentMark(b.Repo, b.Issue, escalationMarker).Key, "\x00")
	shown, _, _ = strings.Cut(shown, "\x00")
	why := b.parkedWhy()
	return r, r.Why == shown || why == r.Why || strings.HasPrefix(why, r.Why+"\n\n")
}

// withholdOldPost takes the text of an old post out of b's escalation comment,
// also where the park is held or a ruling on it is pending.
func (g *Governor) withholdOldPost(ctx context.Context, b *Bead) {
	if r, ok := g.oldPost(b); ok && g.store.CommentMark(b.Repo, b.Issue, oldPostHiddenMark).Key != r.Why {
		g.hideOldPost(ctx, b, r)
	}
}

// oldPostDue returns the reason b is parked for, if it is to be ruled on again
// for its old post, or "".
func (g *Governor) oldPostDue(b *Bead, is *Issue) string {
	r, ok := g.oldPost(b)
	if !ok || !g.deciderOn() || b.DecideWhy != "" || g.store.CommentMark(b.Repo, b.Issue, oldPostMark).At != 0 {
		return ""
	}
	// A failed ruling hides what the park is for, and so that it is held.
	parked := *b
	parked.LastError, parked.MergeWait = r.Why, ""
	if g.heldPark(b, is) || g.heldPark(&parked, is) {
		return ""
	}
	return r.Why
}

// hideOldPost writes b's escalation comment again, which changes nothing about
// the park. A failed edit is tried again on the next tick.
func (g *Governor) hideOldPost(ctx context.Context, b *Bead, r postRecord) {
	who, _, _ := strings.Cut(g.store.CommentMark(b.Repo, b.Issue, escalationMarker).Key, "\x00")
	r.Dirty = true
	g.savePost(b, r)
	mw := &mergeWait{}
	if b.MergeWait != "" && json.Unmarshal([]byte(b.MergeWait), mw) == nil && mw.Note != "" {
		g.writeMergeWait(ctx, b, mw.Why, mw.Note)
	} else {
		kept := *b
		g.escalateWith(ctx, b, who, r.Why, nil, false)
		*b = kept
	}
	if !g.postRecord(b).Dirty {
		g.store.SetCommentMark(b.Repo, b.Issue, oldPostHiddenMark, CommentMark{Key: r.Why})
	}
}

func (g *Governor) setPost(b *Bead, why string, p *UpstreamPost) {
	old := g.postRecord(b)
	g.savePost(b, postRecord{Why: why, Post: p, Dirty: old.Dirty || !reflect.DeepEqual(old.Post, p)})
}
