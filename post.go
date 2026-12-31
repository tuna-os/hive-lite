package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"reflect"
	"strings"
	"unicode"
	"unicode/utf8"
)

// UpstreamPost is a finished report or request that the owner posts on another
// project. hive-lite never posts it itself.
type UpstreamPost struct {
	Kind     string   `json:"kind,omitempty"` // postIssue when empty
	Tracker  string   `json:"tracker"`
	Title    string   `json:"title"`
	Body     string   `json:"body"`
	Searched []string `json:"searched,omitempty"`
}

const (
	maxPostTitle    = 256
	maxPostBody     = 30000
	maxPostSearched = 20
	maxPostLink     = 6000

	postMark = "escalation-post"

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
	title := oneLine(p.Title)
	switch {
	case p.Kind != "" && p.Kind != postIssue && p.Kind != postPullRequest:
		return fmt.Sprintf("post.kind is not %s or %s", postIssue, postPullRequest)
	case title == "":
		return "post.title is empty"
	case utf8.RuneCountInString(title) > maxPostTitle:
		return fmt.Sprintf("post.title is over %d characters", maxPostTitle)
	case strings.TrimSpace(p.Body) == "":
		return "post.body is empty"
	case utf8.RuneCountInString(p.Body) > maxPostBody:
		return fmt.Sprintf("post.body is over %d characters", maxPostBody)
	case len(p.Searched) > maxPostSearched:
		return fmt.Sprintf("post.searched has over %d entries", maxPostSearched)
	case strings.Contains(title+p.Body+strings.Join(p.Searched, " "), "<!-- hive-lite"):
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
	if probe == nil || probe.Kind != p.probeKind() || !strings.EqualFold(probe.Repo, repo) {
		return fmt.Sprintf(`a post to GitHub needs "done_probe" of kind %s with repo %q`, p.probeKind(), repo)
	}
	if phrase := oneLine(probe.Phrase); phrase == "" || !strings.Contains(strings.ToLower(title), strings.ToLower(phrase)) {
		return "the done_probe phrase is not in post.title"
	}
	return ""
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
	fmt.Fprintf(&s, "**Ready to post** as %s on %s. hive-lite does not post it.\n\nTitle:\n\n%s\n\nText:\n\n%s",
		noun, codeSpan(p.Tracker), codeBlock(title, 2*maxPostTitle), codeBlock(body, 2*maxPostBody))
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
		base := "https://github.com/" + repo + "/issues/new?"
		link := base + url.Values{"title": {title}}.Encode()
		note := "the title is filled in; paste the text"
		if full := base + (url.Values{"title": {title}, "body": {body}}).Encode(); len(full) <= maxPostLink {
			link, note = full, "the title and text are filled in"
		}
		fmt.Fprintf(&s, "\n\n[Open the new-issue form](%s) (%s).", link, note)
	}
	if !checked {
		s.WriteString("\n\nAfter you post it, comment here with the link to the post.")
	}
	return s.String()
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

func (g *Governor) setPost(b *Bead, why string, p *UpstreamPost) {
	old := g.postRecord(b)
	g.savePost(b, postRecord{Why: why, Post: p, Dirty: old.Dirty || !reflect.DeepEqual(old.Post, p)})
}
