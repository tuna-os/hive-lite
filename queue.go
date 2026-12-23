package main

// The maintainer's queue: work only a person can do (a physical machine, a
// workflow edit, a publishing run, a call only they can make). The maintainer,
// 2026-12-18: it must reach him, out of the noise of watched repos, and no
// agent may revisit it until he acts. An escalation assigns the maintainer,
// @-mentions them, and puts the issue on one org-wide project board. The
// item is frozen: no decider, no sweep. It leaves the queue when the
// maintainer comments (the answer goes to the decider) or removes the
// needs-human label (try again). Work any maintainer can do (an operator's)
// carries its own label and never reaches this queue or its board.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"
)

// queueState caches the board's id and the issues already answered.
type queueState struct {
	create  sync.Mutex // one find-or-create at a time: concurrent repos made four boards
	mu      sync.Mutex
	project map[string][2]string // owner -> {project id, url}
	seen    map[string]string    // bead -> issue updated_at already read for an answer
	boarded map[string]bool      // beads put on the board since this process started
}

func (q *queueState) init() {
	if q.project == nil {
		q.project, q.seen, q.boarded = map[string][2]string{}, map[string]string{}, map[string]bool{}
	}
}

// unsee makes the next look read the item's comments again, for an answer that
// could not be acted on.
func (q *queueState) unsee(id string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.seen, id)
}

func (f *Forge) gql(ctx context.Context, repo, q string, vars map[string]any, out any) error {
	var r struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := f.write(ctx, "", "POST", "/graphql", repo, map[string]any{"query": q, "variables": vars}, &r); err != nil {
		return err
	}
	if len(r.Errors) > 0 {
		return errors.New(r.Errors[0].Message)
	}
	if out != nil {
		return json.Unmarshal(r.Data, out)
	}
	return nil
}

// queueProject finds the org's queue board by title, or creates it.
func (f *Forge) queueProject(ctx context.Context, repo, title string) (id, url string, err error) {
	owner, _, _ := strings.Cut(repo, "/")
	f.queue.create.Lock()
	defer f.queue.create.Unlock()
	f.queue.mu.Lock()
	f.queue.init()
	if p, ok := f.queue.project[owner]; ok {
		f.queue.mu.Unlock()
		return p[0], p[1], nil
	}
	f.queue.mu.Unlock()
	var found struct {
		Organization struct {
			ID         string `json:"id"`
			ProjectsV2 struct {
				Nodes []struct {
					ID, Title, URL string
					Number         int
				} `json:"nodes"`
			} `json:"projectsV2"`
		} `json:"organization"`
	}
	if err := f.gql(ctx, repo, `query($o:String!,$t:String!){organization(login:$o){id projectsV2(first:20,query:$t){nodes{id title url number}}}}`,
		map[string]any{"o": owner, "t": title}, &found); err != nil {
		return "", "", err
	}
	// the oldest board with the title is the queue; younger ones are this
	// code's own duplicates (from before the create lock): delete them
	keep := 0
	for _, p := range found.Organization.ProjectsV2.Nodes {
		if p.Title == title && (keep == 0 || p.Number < keep) {
			id, url, keep = p.ID, p.URL, p.Number
		}
	}
	for _, p := range found.Organization.ProjectsV2.Nodes {
		if p.Title == title && p.Number != keep {
			if err := f.gql(ctx, repo, `mutation($p:ID!){deleteProjectV2(input:{projectId:$p}){projectV2{id}}}`, map[string]any{"p": p.ID}, nil); err == nil {
				log.Printf("queue: deleted the duplicate board %s", p.URL)
			}
		}
	}
	if id == "" {
		var made struct {
			CreateProjectV2 struct {
				ProjectV2 struct{ ID, URL string } `json:"projectV2"`
			} `json:"createProjectV2"`
		}
		if err := f.gql(ctx, repo, `mutation($o:ID!,$t:String!){createProjectV2(input:{ownerId:$o,title:$t}){projectV2{id url}}}`,
			map[string]any{"o": found.Organization.ID, "t": title}, &made); err != nil {
			return "", "", err
		}
		id, url = made.CreateProjectV2.ProjectV2.ID, made.CreateProjectV2.ProjectV2.URL
		log.Printf("queue: created the board %q: %s", title, url)
	}
	f.queue.mu.Lock()
	f.queue.project[owner] = [2]string{id, url}
	f.queue.mu.Unlock()
	return id, url, nil
}

func (f *Forge) issueNode(ctx context.Context, repo string, n int) (string, error) {
	var is struct {
		NodeID string `json:"node_id"`
	}
	err := f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/issues/%d", repo, n), nil, &is)
	return is.NodeID, err
}

func (f *Forge) Assign(ctx context.Context, repo string, n int, login string, on bool) error {
	method := "POST"
	if !on {
		method = "DELETE"
	}
	return f.write(ctx, "", method, fmt.Sprintf("/repos/%s/issues/%d/assignees", repo, n), repo, map[string]any{"assignees": []string{login}}, nil)
}

// Queue puts the issue in the maintainer's queue, or takes it out, and
// returns the board's URL.
// queued: this process has put the bead in the queue (assignee and board).
func (g *Governor) queued(b *Bead) bool {
	g.forge.queue.mu.Lock()
	defer g.forge.queue.mu.Unlock()
	g.forge.queue.init()
	return g.forge.queue.boarded[b.ID]
}

func (g *Governor) queue(ctx context.Context, b *Bead, who string, on bool) string {
	g.forge.queue.mu.Lock()
	g.forge.queue.init()
	g.forge.queue.boarded[b.ID] = on
	g.forge.queue.mu.Unlock()
	m := g.cfg.Governor.Maintainer
	// The owner's queue is his assignment and his board; an operator's item
	// goes on the operator board only, if there is one. Leaving the queue
	// clears both.
	var boards []string
	if m != "" && (who == whoOwner || !on) {
		if err := g.forge.Assign(ctx, b.Repo, b.Issue, m, on); err != nil {
			log.Printf("%s: queue: assign %s: %v", b.ID, m, err)
		}
		if g.cfg.Governor.QueueProject != "" {
			boards = append(boards, g.cfg.Governor.QueueProject)
		}
	}
	if (who == whoOperator || !on) && g.cfg.Governor.OperatorProject != "" {
		boards = append(boards, g.cfg.Governor.OperatorProject)
	}
	if len(boards) == 0 {
		return ""
	}
	node, err := g.forge.issueNode(ctx, b.Repo, b.Issue)
	if err != nil {
		return ""
	}
	url := ""
	for _, title := range boards {
		pid, u, err := g.forge.queueProject(ctx, b.Repo, title)
		if err != nil {
			log.Printf("%s: queue: board: %v", b.ID, err)
			continue
		}
		url = u
		if on {
			err = g.forge.gql(ctx, b.Repo, `mutation($p:ID!,$c:ID!){addProjectV2ItemById(input:{projectId:$p,contentId:$c}){item{id}}}`,
				map[string]any{"p": pid, "c": node}, nil)
		} else {
			var items struct {
				Node struct {
					ProjectItems struct {
						Nodes []struct {
							ID      string              `json:"id"`
							Project struct{ ID string } `json:"project"`
						} `json:"nodes"`
					} `json:"projectItems"`
				} `json:"node"`
			}
			if err = g.forge.gql(ctx, b.Repo, `query($c:ID!){node(id:$c){... on Issue{projectItems(first:20){nodes{id project{id}}}}}}`,
				map[string]any{"c": node}, &items); err == nil {
				for _, it := range items.Node.ProjectItems.Nodes {
					if it.Project.ID == pid {
						err = g.forge.gql(ctx, b.Repo, `mutation($p:ID!,$i:ID!){deleteProjectV2Item(input:{projectId:$p,itemId:$i}){deletedItemId}}`,
							map[string]any{"p": pid, "i": it.ID}, nil)
					}
				}
			}
		}
		if err != nil {
			log.Printf("%s: queue: board item: %v", b.ID, err)
		}
	}
	return url
}

// maintainerAnswer is the newest comment a person with write access made
// on the issue after it was queued, or nil. It reads the comments only
// when the issue changed since the last look.
func (g *Governor) maintainerAnswer(ctx context.Context, b *Bead, is *Issue) *Comment {
	queued := time.Now().Add(-g.store.InStageFor(b.ID))
	up, err := time.Parse(time.RFC3339, is.UpdatedAt)
	if err != nil || !up.After(queued.Add(2*time.Minute)) {
		return nil // only our own escalation touched it
	}
	g.forge.queue.mu.Lock()
	g.forge.queue.init()
	if g.forge.queue.seen[b.ID] == is.UpdatedAt {
		g.forge.queue.mu.Unlock()
		return nil
	}
	g.forge.queue.seen[b.ID] = is.UpdatedAt
	g.forge.queue.mu.Unlock()
	cs, err := g.forge.IssueComments(ctx, b.Repo, b.Issue)
	if err != nil {
		return nil
	}
	for i := len(cs) - 1; i >= 0; i-- {
		c := cs[i]
		if c.CreatedAt.After(queued) && writer(c.AuthorAssociation) && !strings.HasSuffix(c.User.Login, "[bot]") && !agentSigRE.MatchString(c.Body) {
			return &c
		}
	}
	return nil
}
