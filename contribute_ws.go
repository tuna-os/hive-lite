package main

// The contributor relay protocol, as the full hive speaks it (protocol 1.4,
// src/pkg/dashboard/contribute_ws.go there): auth_challenge, auth_response,
// auth_ok; ready, task_assign or task_unavailable; task_accepted, then the
// task's credential in token_refresh, re-minted before it expires;
// task_progress keeps the lease; task_complete or task_failed ends it;
// task_revoke takes it back. Only the parts an existing relay needs.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

const (
	contribProtocol   = "1.4"
	contribMaxMessage = 1 << 20
	contribHeartbeat  = 30 * time.Second
	contribDeadline   = 90 * time.Second
	leaseIdle         = 30 * time.Minute // no progress: the lease ends
	leaseMax          = 4 * time.Hour    // absolute backstop
	tokenLife         = 55 * time.Minute // installation tokens live an hour
	offlineAdopt      = 15 * time.Minute // a PR needing fixes, its author gone: hive-lite takes it over
)

var (
	loginRE       = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)
	contribPRURL  = regexp.MustCompile(`^https://github\.com/([\w.-]+/[\w.-]+)/pull/(\d+)/?$`)
	contribCapset = []string{"token_refresh", "credential_after_accept", "completion_verdict", "task_unavailable_reasons"}
)

// wsMsg is the subset of the full hive's WSMessage this hub reads or writes.
type wsMsg struct {
	Type               string    `json:"type"`
	Seq                int       `json:"seq,omitempty"`
	Nonce              string    `json:"nonce,omitempty"`
	ContributorID      string    `json:"contributor_id,omitempty"`
	TrustTier          string    `json:"trust_tier,omitempty"`
	Permissions        []string  `json:"permissions,omitempty"`
	ProtocolVersion    string    `json:"protocol_version,omitempty"`
	ServerCapabilities []string  `json:"server_capabilities,omitempty"`
	ConnectionID       string    `json:"connection_id,omitempty"`
	MaxMessageBytes    int       `json:"max_message_bytes,omitempty"`
	HiveName           string    `json:"hive_name,omitempty"`
	ManagedRepos       []string  `json:"managed_repos,omitempty"`
	Reason             string    `json:"reason,omitempty"`
	Message            string    `json:"message,omitempty"`
	RegistrationToken  string    `json:"registration_token,omitempty"`
	CLIBackend         string    `json:"cli_backend,omitempty"`
	Model              string    `json:"model,omitempty"`
	ReasoningEffort    string    `json:"reasoning_effort,omitempty"`
	TaskID             string    `json:"task_id,omitempty"`
	TaskGen            int       `json:"task_gen,omitempty"`
	Kind               string    `json:"kind,omitempty"`
	Repo               string    `json:"repo,omitempty"`
	Number             int       `json:"number,omitempty"`
	Title              string    `json:"title,omitempty"`
	URL                string    `json:"url,omitempty"`
	Forge              string    `json:"forge,omitempty"`
	Host               string    `json:"host,omitempty"`
	Labels             []string  `json:"labels,omitempty"`
	Prompt             string    `json:"prompt,omitempty"`
	FixPRs             []wsFixPR `json:"fix_prs,omitempty"`
	GitHubToken        string    `json:"github_token,omitempty"`
	TokenExpiresAt     string    `json:"token_expires_at,omitempty"`
	PRURL              string    `json:"pr_url,omitempty"`
	Verdict            string    `json:"verdict,omitempty"`
	VerdictReason      string    `json:"verdict_reason,omitempty"`
	FailureKind        string    `json:"failure_kind,omitempty"`
	FailureReason      string    `json:"failure_reason,omitempty"`
	Summary            string    `json:"summary,omitempty"`
}

type wsFixPR struct {
	Repo           string   `json:"repo"`
	Number         int      `json:"number"`
	HeadSHA        string   `json:"head_sha"`
	FailingChecks  []string `json:"failing_checks,omitempty"`
	ReviewAsks     []string `json:"review_asks,omitempty"`
	ReviewSummary  string   `json:"review_summary,omitempty"`
	ConflictDetail string   `json:"conflict_detail,omitempty"`
}

// ContributeHub serves the relays. nil when [contribute] is off.
type ContributeHub struct {
	cfg   *Config
	store *Store
	forge *Forge
	gh    *GH
	git   *Git
	kick  func()
	busy  func(bead string) bool // a hive-lite agent is on the bead

	mu       sync.Mutex
	sessions map[string]*contribSession // connection id -> session
	holds    map[string]time.Time       // contributor id -> no work until (after a failure)
	seq      atomic.Int64
	up       websocket.Upgrader
}

type contribSession struct {
	h      *ContributeHub
	id     string
	conn   *websocket.Conn
	wmu    sync.Mutex
	c      *Contributor
	auth   wsMsg       // what the relay said about itself (backend, model, effort)
	authed atomic.Bool // set once auth_ok is sent; the heartbeat reads it
	tmu    sync.Mutex  // task and tokExp: the read loop, the expiry loop and fix rounds all touch them
	task   *wsMsg
	tokExp time.Time
}

func (s *contribSession) cur() *wsMsg {
	s.tmu.Lock()
	defer s.tmu.Unlock()
	return s.task
}

func (s *contribSession) setTask(t *wsMsg) {
	s.tmu.Lock()
	s.task, s.tokExp = t, time.Time{}
	s.tmu.Unlock()
}

// takeIdle sets t as the task if the session has none.
func (s *contribSession) takeIdle(t *wsMsg) bool {
	s.tmu.Lock()
	defer s.tmu.Unlock()
	if s.task != nil {
		return false
	}
	s.task, s.tokExp = t, time.Time{}
	return true
}

func newContributeHub(cfg *Config, st *Store, f *Forge, gh *GH, git *Git) *ContributeHub {
	if !cfg.Contribute.Enabled {
		return nil
	}
	return &ContributeHub{cfg: cfg, store: st, forge: f, gh: gh, git: git, kick: func() {}, busy: func(string) bool { return false },
		sessions: map[string]*contribSession{},
		// relays are not browsers: no origin to check
		up: websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}}
}

func (h *ContributeHub) nextSeq() int { return int(h.seq.Add(1)) }

func (s *contribSession) send(m wsMsg) error {
	if m.Seq == 0 {
		m.Seq = s.h.nextSeq()
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	_ = s.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return s.conn.WriteJSON(m)
}

func (h *ContributeHub) serveWS(w http.ResponseWriter, r *http.Request) {
	conn, err := h.up.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	conn.SetReadLimit(contribMaxMessage)
	s := &contribSession{h: h, id: randomHex(8), conn: conn}
	defer func() {
		h.mu.Lock()
		delete(h.sessions, s.id)
		h.mu.Unlock()
		conn.Close()
	}()
	// the full hive sends a nonce and never checks it: the token is the proof
	if s.send(wsMsg{Type: "auth_challenge", Seq: 1, Nonce: randomHex(16)}) != nil {
		return
	}
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		t := time.NewTicker(contribHeartbeat)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				if s.authed.Load() {
					_ = s.send(wsMsg{Type: "ping"})
					s.refreshToken()
				}
			}
		}
	}()
	for {
		_ = conn.SetReadDeadline(time.Now().Add(contribDeadline))
		var m wsMsg
		if err := conn.ReadJSON(&m); err != nil {
			return
		}
		if s.c == nil && m.Type != "auth_response" {
			continue
		}
		if s.c != nil {
			s.c.LastActive = time.Now().Unix()
		}
		if !s.handle(m) {
			return
		}
	}
}

// handle answers one frame; false ends the connection.
func (s *contribSession) handle(m wsMsg) bool {
	h := s.h
	switch m.Type {
	case "auth_response":
		c, err := h.store.ContributorByToken(m.RegistrationToken)
		switch {
		case err != nil || c == nil:
			_ = s.send(wsMsg{Type: "auth_failed", Reason: "Invalid registration token"})
			return false
		case c.Tier == "revoked":
			_ = s.send(wsMsg{Type: "auth_failed", Reason: "Access has been revoked"})
			return false
		}
		t, ok := tiers[c.Tier]
		if !ok {
			_ = s.send(wsMsg{Type: "auth_failed", Reason: "Unknown trust tier"})
			return false
		}
		s.c, s.auth = c, m
		c.LastActive = time.Now().Unix()
		_ = h.store.SaveContributor(c)
		h.mu.Lock()
		h.sessions[s.id] = s
		h.mu.Unlock()
		s.authed.Store(true)
		log.Printf("contribute: %s connected (%s, %s %s)", c.Login, c.Tier, m.CLIBackend, m.Model)
		return s.send(wsMsg{Type: "auth_ok", ContributorID: c.ID, TrustTier: c.Tier, Permissions: t.perms,
			ProtocolVersion: contribProtocol, ServerCapabilities: contribCapset, ConnectionID: s.id,
			MaxMessageBytes: contribMaxMessage, HiveName: h.cfg.Contribute.HiveName, ManagedRepos: h.cfg.Forge.Repos}) == nil
	case "ping":
		return s.send(wsMsg{Type: "pong"}) == nil
	case "pong":
		return true
	case "ready":
		if s.cur() != nil {
			return true // still on a task; its end frees the relay
		}
		if h.heldUntil(s.c.ID).After(time.Now()) {
			return s.send(wsMsg{Type: "task_unavailable", Reason: "cooling_down"}) == nil
		}
		if ok, why := mayTake(h.store, s.c); !ok {
			return s.send(wsMsg{Type: "task_unavailable", Reason: why}) == nil
		}
		task := h.lease(s.c)
		if task == nil {
			return s.send(wsMsg{Type: "task_unavailable", Reason: "no_matching_work"}) == nil
		}
		s.setTask(task)
		return s.send(*task) == nil
	case "task_accepted":
		// also sent on reconnect for the task the relay was on: resume it
		if t := s.cur(); t == nil || t.TaskID != m.TaskID {
			t := h.leasedTask(s.c.ID, m.TaskID)
			if t == nil {
				return s.send(wsMsg{Type: "task_revoke", TaskID: m.TaskID, Reason: "no such task on this hive"}) == nil
			}
			s.setTask(t)
		} else {
			s.setTask(t) // a fresh credential for it
		}
		h.progress(m.TaskID)
		s.refreshToken()
		return true
	case "task_progress":
		h.progress(m.TaskID)
		return true
	case "task_declined", "task_failed":
		if t := s.cur(); t != nil && t.TaskID == m.TaskID {
			state := "declined"
			if m.Type == "task_failed" {
				state = "failed"
				// hold the contributor back: an agent out of quota failed in a
				// second and was re-offered the same item at once, 6 times in
				// 30s (2026-12-19). A quota failure is not its fault.
				why := m.Reason + " " + m.FailureReason
				if quotaRE.MatchString(why) {
					until := limitReset(why, time.Now())
					if until.IsZero() {
						until = time.Now().Add(time.Hour)
					}
					h.hold(s.c.ID, until)
				} else {
					h.hold(s.c.ID, time.Now().Add(10*time.Minute))
					s.c.Failed++
					_ = h.store.SaveContributor(s.c)
				}
			}
			h.endTask(m.TaskID, state, 0)
			s.setTask(nil)
		}
		return true
	case "task_complete":
		if t := s.cur(); t != nil && t.TaskID == m.TaskID {
			h.complete(s, t, m)
			s.setTask(nil)
		}
		return true
	}
	return true // other frames (quota_hold, knowledge_state, ...): nothing to do here
}

func (h *ContributeHub) hold(id string, until time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.holds == nil {
		h.holds = map[string]time.Time{}
	}
	h.holds[id] = until
}

func (h *ContributeHub) heldUntil(id string) time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.holds[id]
}

// refreshToken mints the task's credential, scoped to its repository and the
// tier's permissions, when there is none or it is near its end.
func (s *contribSession) refreshToken() {
	s.tmu.Lock()
	t, exp := s.task, s.tokExp
	s.tmu.Unlock()
	if t == nil || time.Until(exp) > 5*time.Minute {
		return
	}
	tok, exp, err := s.h.gh.ScopedToken(context.Background(), t.Repo, tiers[s.c.Tier].token)
	if err != nil {
		_ = s.send(wsMsg{Type: "token_refresh_failed", Reason: err.Error()})
		return
	}
	s.tmu.Lock()
	if s.task == t {
		s.tokExp = exp
	}
	s.tmu.Unlock()
	_ = s.send(wsMsg{Type: "token_refresh", GitHubToken: tok, TokenExpiresAt: exp.UTC().Format(time.RFC3339)})
}

// ---- the queue ----

// offerable is the work a contributor may take: what hive-lite's own worker
// would take next (actionable, no PR, nobody on it, no ruling or person
// pending), longest-waiting first.
func (h *ContributeHub) offerable() []*Bead {
	bs, err := h.store.Beads("stage = ? AND COALESCE(pr_number,0) = 0 AND decide_why = '' AND escalated = 0 AND plumb = ''", StActionable)
	if err != nil {
		return nil
	}
	since, _ := h.store.StageSince()
	var out []*Bead
	for _, b := range bs {
		if b.Issue <= 0 || h.store.Leased(b.ID) || h.busy(b.ID) || time.Now().Unix() < b.BackoffUntil {
			continue
		}
		out = append(out, b)
	}
	sortStable(out, func(a, b *Bead) bool { return since[a.ID] < since[b.ID] })
	return out
}

// lease hands the contributor the longest-waiting ready item.
func (h *ContributeHub) lease(c *Contributor) *wsMsg {
	for _, b := range h.offerable() {
		now := time.Now()
		id := "hl_" + randomHex(8)
		res, err := h.store.db.Exec(`INSERT INTO contrib_tasks (task_id, task_gen, contributor, bead, kind, assigned_at, progress_at)
			SELECT ?, 1, ?, ?, 'issue', ?, ? WHERE NOT EXISTS (SELECT 1 FROM contrib_tasks WHERE bead = ? AND state = 'leased')`,
			id, c.ID, b.ID, now.Unix(), now.Unix(), b.ID)
		if err != nil {
			continue
		}
		if n, _ := res.RowsAffected(); n == 0 {
			continue // another relay took it first
		}
		ctx := context.Background()
		is, _ := h.forge.Issue(ctx, b.Repo, b.Issue)
		var labels []string
		title := b.Title
		if is != nil {
			title = is.Title
			for _, l := range is.Labels {
				labels = append(labels, l.Name)
			}
		}
		base, _ := h.forge.DefaultBranch(ctx, b.Repo)
		if tiers[c.Tier].comment {
			until := now.Add(leaseIdle).UTC().Format(time.RFC3339)
			_ = h.forge.Comment(ctx, "", b.Repo, b.Issue, fmt.Sprintf("<!-- hive:claim who=%s kind=contributor at=%s until=%s -->\nClaimed by `%s` (a contributor's agent) until %s.",
				c.Login, now.UTC().Format(time.RFC3339), until, c.Login, until))
		}
		log.Printf("contribute: %s leased %s", c.Login, b.ID)
		return &wsMsg{Type: "task_assign", TaskID: id, TaskGen: 1, Kind: "issue", Repo: b.Repo, Number: b.Issue, Title: title,
			URL: fmt.Sprintf("https://github.com/%s/issues/%d", b.Repo, b.Issue), Forge: "github", Host: "github.com", Labels: labels,
			Prompt: contribPrompt(b, title, base)}
	}
	return nil
}

func (h *ContributeHub) leasedTask(contributor, taskID string) *wsMsg {
	var bead, kind string
	var gen int
	if h.store.db.QueryRow(`SELECT bead, kind, task_gen FROM contrib_tasks WHERE task_id = ? AND contributor = ? AND state = 'leased'`,
		taskID, contributor).Scan(&bead, &kind, &gen) != nil {
		return nil
	}
	b, _ := h.store.Bead(bead)
	if b == nil {
		return nil
	}
	return &wsMsg{Type: "task_assign", TaskID: taskID, TaskGen: gen, Kind: kind, Repo: b.Repo, Number: b.Issue, Forge: "github"}
}

func (h *ContributeHub) progress(taskID string) {
	_, _ = h.store.db.Exec(`UPDATE contrib_tasks SET progress_at = ? WHERE task_id = ? AND state = 'leased'`, time.Now().Unix(), taskID)
}

func (h *ContributeHub) endTask(taskID, state string, pr int) {
	_, _ = h.store.db.Exec(`UPDATE contrib_tasks SET state = ?, pr = ? WHERE task_id = ?`, state, pr, taskID)
	h.kick()
}

// expire ends leases with no progress for leaseIdle or older than leaseMax,
// and tells a connected relay its task is gone.
func (h *ContributeHub) expire() {
	now := time.Now()
	rows, err := h.store.db.Query(`SELECT task_id FROM contrib_tasks WHERE state = 'leased' AND (progress_at < ? OR assigned_at < ?)`,
		now.Add(-leaseIdle).Unix(), now.Add(-leaseMax).Unix())
	if err != nil {
		return
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		h.endTask(id, "expired", 0)
		h.mu.Lock()
		var held []*contribSession
		for _, s := range h.sessions {
			if t := s.cur(); t != nil && t.TaskID == id {
				held = append(held, s)
			}
		}
		h.mu.Unlock()
		for _, s := range held {
			s.setTask(nil)
			_ = s.send(wsMsg{Type: "task_revoke", TaskID: id, Reason: "lease expired: no progress"})
		}
		log.Printf("contribute: lease %s expired", id)
	}
}

func (h *ContributeHub) Loop(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			h.expire()
		}
	}
}

// ---- completion ----

// complete takes a finished task. A PR is verified as the full hive does it
// (it exists, targets this repo's default branch, and its author is the
// contributor), then joins the bead, so hive-lite's reviewer and merge gate
// take over. Anything else frees the item for the next taker.
func (h *ContributeHub) complete(s *contribSession, task *wsMsg, m wsMsg) {
	c := s.c
	c.Completed++
	b, _ := h.store.Bead(h.beadOf(task.TaskID))
	pr := 0
	if b != nil && m.PRURL != "" {
		if n, err := h.verifyPR(b, c, m.PRURL); err != nil {
			log.Printf("contribute: %s's PR %s refused: %v", c.Login, m.PRURL, err)
			// tell the contributor: only logging it let a client's submit
			// report success (hivecommons/hive#25301's pilot). A relay that
			// has moved on ignores a revoke for a task it finished.
			_ = s.send(wsMsg{Type: "task_revoke", TaskID: task.TaskID, Reason: "PR refused: " + err.Error()})
		} else {
			pr = n
		}
	}
	if pr == 0 || task.Kind == "fix-pr" {
		h.endTask(task.TaskID, "done", pr)
		_ = h.store.SaveContributor(c)
		if b != nil && pr == 0 && task.Kind == "issue" && m.Verdict == "no_work_needed" {
			b.LastError = fmt.Sprintf("contributor %s found no work needed: %s", c.Login, trunc(m.VerdictReason, 500))
			_ = h.store.Save(b)
		}
		return
	}
	c.CompletedPR++
	if c.Tier == "newcomer" && c.CompletedPR >= promoteAt {
		c.setTier("contributor", fmt.Sprintf("%d verified PRs", c.CompletedPR))
	}
	_ = h.store.SaveContributor(c)
	ctx := context.Background()
	p, err := h.forge.GetPR(ctx, b.Repo, pr)
	if err != nil {
		h.endTask(task.TaskID, "done", pr)
		return
	}
	_, _ = h.store.db.Exec(`INSERT INTO contrib_prs (bead, contributor, login, pr) VALUES (?,?,?,?)
		ON CONFLICT(bead) DO UPDATE SET contributor=excluded.contributor, login=excluded.login, pr=excluded.pr, adopted=0`, b.ID, c.ID, c.Login, pr)
	b.PR, b.HeadSHA, b.Stage, b.AuthorAgent, b.LastError = pr, p.Head.SHA, StPROpen, "contributor:"+c.Login, ""
	_ = h.store.Save(b)
	h.stamp(ctx, b.Repo, pr, s.auth)
	_ = h.forge.AddLabel(ctx, "", b.Repo, pr, "author/clanker")
	h.endTask(task.TaskID, "done", pr)
	log.Printf("contribute: %s's PR #%d joins %s", c.Login, pr, b.ID)
}

func (h *ContributeHub) beadOf(taskID string) string {
	var bead string
	_ = h.store.db.QueryRow(`SELECT bead FROM contrib_tasks WHERE task_id = ?`, taskID).Scan(&bead)
	return bead
}

func (h *ContributeHub) verifyPR(b *Bead, c *Contributor, url string) (int, error) {
	m := contribPRURL.FindStringSubmatch(url)
	if m == nil || !strings.EqualFold(m[1], b.Repo) {
		return 0, fmt.Errorf("not a PR in %s", b.Repo)
	}
	n := 0
	fmt.Sscan(m[2], &n)
	ctx := context.Background()
	var p struct {
		State string `json:"state"`
		User  User   `json:"user"`
		Base  struct {
			Ref  string `json:"ref"`
			Repo struct {
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"base"`
	}
	if err := h.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/pulls/%d", b.Repo, n), nil, &p); err != nil {
		return 0, err
	}
	base, _ := h.forge.DefaultBranch(ctx, b.Repo)
	switch {
	case p.State != "open":
		return 0, errors.New("the PR is not open")
	case !strings.EqualFold(p.User.Login, c.Login):
		return 0, fmt.Errorf("the PR's author is %s, not %s", p.User.Login, c.Login)
	case !strings.EqualFold(p.Base.Repo.FullName, b.Repo) || p.Base.Ref != base:
		return 0, fmt.Errorf("the PR targets %s:%s, not %s:%s", p.Base.Repo.FullName, p.Base.Ref, b.Repo, base)
	}
	return n, nil
}

// stamp adds the full hive's attribution trailer to a contributor's PR, once.
func (h *ContributeHub) stamp(ctx context.Context, repo string, n int, a wsMsg) {
	var p struct {
		Body string `json:"body"`
	}
	if h.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/pulls/%d", repo, n), nil, &p) != nil || strings.Contains(p.Body, "-- hive:") || strings.Contains(p.Body, "— hive:") {
		return
	}
	body := strings.TrimRight(p.Body, "\n") + fmt.Sprintf("\n\n-- hive: agent=contributor backend=%s model=%s effort=%s", orDash(a.CLIBackend), orDash(a.Model), orDash(a.ReasoningEffort))
	_ = h.forge.write(ctx, "", "PATCH", fmt.Sprintf("/repos/%s/pulls/%d", repo, n), repo, map[string]string{"body": body}, nil)
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// ---- fix rounds on a contributor's PR ----

// fix sends a fix round on a contributor's PR back to its author: hive-lite
// may not push to their fork (a hive sign-off would break DCO). With the
// author gone for offlineAdopt, hive-lite adopts the PR into a branch of its
// own. handled false: not a contributor's PR, hive-lite's worker fixes it.
func (h *ContributeHub) fix(ctx context.Context, b *Bead, pr *PRState, fb *Feedback) (handled bool) {
	cid, login, n, adopted, ok := h.store.ContribPR(b.ID)
	if !ok || adopted || n != pr.Number {
		return false
	}
	if h.store.Leased(b.ID) {
		return true // the author is on it
	}
	h.mu.Lock()
	var s *contribSession
	for _, x := range h.sessions {
		if x.c != nil && x.c.ID == cid && x.cur() == nil {
			s = x
		}
	}
	h.mu.Unlock()
	if s == nil {
		c, _ := h.store.Contributor(cid)
		if c != nil && time.Since(time.Unix(c.LastActive, 0)) < offlineAdopt {
			return true // it may be back soon
		}
		if err := h.adopt(ctx, b, pr, login); err != nil {
			log.Printf("contribute: adopt %s PR #%d: %v", b.ID, n, err)
		}
		return true
	}
	fp := wsFixPR{Repo: b.Repo, Number: n, HeadSHA: pr.Head.SHA}
	switch fb.Why {
	case "ci":
		for _, c := range fb.Checks {
			fp.FailingChecks = append(fp.FailingChecks, c.Name)
		}
		b.CIHandledSHA = pr.Head.SHA
	case "review":
		fp.ReviewAsks, fp.ReviewSummary = []string{trunc(fb.Verdict, 4000)}, trunc(fb.Verdict, 4000)
	case "human":
		if fb.Human != nil {
			fp.ReviewAsks = []string{trunc(fb.Human.Body, 4000)}
			b.HumanReviewID = fb.Human.ID
		}
	case "decision":
		fp.ReviewAsks = []string{trunc(fb.Verdict, 4000)}
		b.DirectionPending = false
	case "conflict":
		fp.ConflictDetail = "the PR conflicts with its base: merge the base branch in and resolve"
		b.LastError = ""
	}
	now := time.Now()
	id := "hl_" + randomHex(8)
	if _, err := h.store.db.Exec(`INSERT INTO contrib_tasks (task_id, task_gen, contributor, bead, kind, assigned_at, progress_at) VALUES (?,1,?,?,'fix-pr',?,?)`,
		id, cid, b.ID, now.Unix(), now.Unix()); err != nil {
		return true
	}
	b.Retries++ // each round counts toward max_retries, as a worker's would
	t := &wsMsg{Type: "task_assign", TaskID: id, TaskGen: 1, Kind: "fix-pr", Repo: b.Repo, Number: n, Title: pr.Title,
		URL: fmt.Sprintf("https://github.com/%s/pull/%d", b.Repo, n), Forge: "github", Host: "github.com", FixPRs: []wsFixPR{fp},
		Prompt: fmt.Sprintf("Rework your PR %s#%d (head %s) so it can merge: %s. Push to the same branch; do not open a new PR.", b.Repo, n, short(pr.Head.SHA), fb.Why)}
	if !s.takeIdle(t) {
		_, _ = h.store.db.Exec(`UPDATE contrib_tasks SET state = 'declined' WHERE task_id = ?`, id)
		b.Retries--
		return true // it took other work meanwhile; the next tick tries again
	}
	if s.send(*t) != nil {
		s.setTask(nil)
	}
	log.Printf("contribute: %s fix round (%s) on PR #%d to %s", b.ID, fb.Why, n, login)
	return true
}

// adopt continues a contributor's PR in hive-lite's own branch: the PR's head
// becomes hive-lite/<issue>, a PR from it credits the contributor, and the
// original is closed with a pointer. The feedback is handled next tick.
func (h *ContributeHub) adopt(ctx context.Context, b *Bead, pr *PRState, login string) error {
	mirror, err := h.git.mirror(ctx, b.Repo)
	if err != nil {
		return err
	}
	branch := fmt.Sprintf("hive-lite/%d", b.Issue)
	if _, err := h.git.run(ctx, mirror, "fetch", "--force", h.git.remote(b.Repo), fmt.Sprintf("+refs/pull/%d/head:refs/heads/%s", pr.Number, branch)); err != nil {
		return err
	}
	if _, err := h.git.run(ctx, mirror, "push", "--force", h.git.remote(b.Repo), "refs/heads/"+branch+":refs/heads/"+branch); err != nil {
		return err
	}
	var u struct {
		ID int64 `json:"id"`
	}
	_ = h.gh.Do(ctx, "GET", "/users/"+login, nil, &u)
	base, _ := h.forge.DefaultBranch(ctx, b.Repo)
	body := fmt.Sprintf("Continues #%d by @%s: its author went offline with changes requested, so hive-lite carries it on from the same commits.\n\nCloses #%d\n\nCo-authored-by: %s <%d+%s@users.noreply.github.com>",
		pr.Number, login, b.Issue, login, u.ID, login)
	np, err := h.forge.OpenPR(ctx, "", b.Repo, branch, base, pr.Title, body)
	if err != nil {
		return err
	}
	_ = h.forge.Comment(ctx, "", b.Repo, pr.Number, fmt.Sprintf("🐝 hive-lite continues this in #%d (you went offline with changes requested). Your commits and credit carry over.", np.Number))
	_ = h.forge.ClosePR(ctx, "", b.Repo, pr.Number)
	_, _ = h.store.db.Exec(`UPDATE contrib_prs SET adopted = 1 WHERE bead = ?`, b.ID)
	b.PR, b.HeadSHA, b.AuthorAgent = np.Number, np.Head.SHA, "adopted:"+login
	log.Printf("contribute: %s adopted %s's PR #%d as #%d", b.ID, login, pr.Number, np.Number)
	return nil
}

// contribPrompt is the essence of the full hive's task prompt.
func contribPrompt(b *Bead, title, base string) string {
	var s strings.Builder
	fmt.Fprintf(&s, "Resolve %s#%d: %s\nhttps://github.com/%s/issues/%d\n\n", b.Repo, b.Issue, title, b.Repo, b.Issue)
	fmt.Fprintf(&s, "Read the issue and its comments first. Fork %s if you have not, run 'git fetch upstream', and start your branch from upstream/%s. ", b.Repo, base)
	s.WriteString("Work test first: a test that fails without your change and passes with it. Run the repository's tests, linters and static analysis before you push. ")
	s.WriteString("Commit with 'git commit -s' (DCO sign-off is required). ")
	fmt.Fprintf(&s, "Open the PR against %s:%s from your own fork, and confirm its URL starts with https://github.com/%s/pull/. ", b.Repo, base, b.Repo)
	fmt.Fprintf(&s, "Say 'Closes #%d' in the PR description only if the PR does everything the issue asks; for part of it say 'Refs #%d' and list what is left. ", b.Issue, b.Issue)
	s.WriteString("Do not edit .github/workflows/. hive-lite's reviewer reviews the PR and its merge gate merges it on green CI.\n")
	if b.Direction != "" {
		fmt.Fprintf(&s, "\nThe maintainer's ruling on this issue (binding):\n%s\n", b.Direction)
	}
	return s.String()
}

func (f *Forge) Issue(ctx context.Context, repo string, n int) (*Issue, error) {
	var is Issue
	err := f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/issues/%d", repo, n), nil, &is)
	return &is, err
}

// ScopedToken mints an installation token limited to one repository and the
// given permissions: a contributor's task credential.
func (g *GH) ScopedToken(ctx context.Context, repo string, perms map[string]string) (string, time.Time, error) {
	if g.key == nil {
		return "", time.Time{}, errors.New("contributor task tokens need App auth (app_id and key_file)")
	}
	jwt, err := appJWT(g.cfg.Forge.AppID, g.key, time.Now())
	if err != nil {
		return "", time.Time{}, err
	}
	_, name, _ := strings.Cut(repo, "/")
	body, _ := json.Marshal(map[string]any{"repositories": []string{name}, "permissions": perms})
	req, _ := http.NewRequestWithContext(ctx, "POST", fmt.Sprintf("%s/app/installations/%d/access_tokens", g.api, g.cfg.Forge.InstallationID), strings.NewReader(string(body)))
	req.Header.Set("Authorization", "Bearer "+jwt)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	resp, err := g.hc.Do(req)
	if err != nil {
		return "", time.Time{}, err
	}
	defer resp.Body.Close()
	var out struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if resp.StatusCode != 201 {
		return "", time.Time{}, &HTTPError{Status: resp.StatusCode}
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", time.Time{}, err
	}
	if out.ExpiresAt.IsZero() || time.Until(out.ExpiresAt) > tokenLife {
		out.ExpiresAt = time.Now().Add(tokenLife) // re-mint before GitHub's hour is up
	}
	return out.Token, out.ExpiresAt, nil
}
