package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// contribRig is a rig with the contribute module on and served.
type contribRig struct {
	*rig
	h   *ContributeHub
	url string // ws://.../api/contribute/ws
}

func newContribRig(t *testing.T) *contribRig {
	t.Helper()
	r := newRig(t, "auto-merge")
	r.a.cfg.Contribute.Enabled = true
	h := newContributeHub(r.a.cfg, r.a.store, r.a.forge, r.a.gh, r.a.roles.git)
	r.a.gov.contrib, h.kick, h.busy = h, r.a.gov.Poke, r.a.gov.running
	m := http.NewServeMux()
	h.routes(m)
	srv := httptest.NewServer(m)
	t.Cleanup(srv.Close)
	return &contribRig{rig: r, h: h, url: "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/contribute/ws"}
}

func (cr *contribRig) contributor(t *testing.T, login, tier, token string) *Contributor {
	t.Helper()
	c := &Contributor{ID: "c_" + login, Login: login, TokenHash: sha256Hex(token), Tier: tier, RegisteredAt: time.Now().Unix(), LastActive: time.Now().Unix()}
	if err := cr.a.store.SaveContributor(c); err != nil {
		t.Fatal(err)
	}
	return c
}

// busy: a connected relay still has a task.
func (cr *contribRig) busy() bool {
	cr.h.mu.Lock()
	defer cr.h.mu.Unlock()
	for _, s := range cr.h.sessions {
		if s.cur() != nil {
			return true
		}
	}
	return false
}

func (cr *contribRig) ready(t *testing.T, n int) *Bead {
	t.Helper()
	b, err := cr.a.store.Ensure("o/r", n, "issue", beadID("o/r", n))
	if err != nil {
		t.Fatal(err)
	}
	cr.fk.issues[n] = &Issue{Number: n, Title: "Fix the thing", Body: "x", Labels: []Label{{"hive/actionable"}}}
	return b
}

// dial connects and authenticates; it returns the connection and auth reply.
func dial(t *testing.T, url, token string) (*websocket.Conn, wsMsg) {
	t.Helper()
	c, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if m := next(t, c); m.Type != "auth_challenge" || m.Nonce == "" {
		t.Fatalf("want auth_challenge, got %+v", m)
	}
	_ = c.WriteJSON(wsMsg{Type: "auth_response", RegistrationToken: token, CLIBackend: "claude", Model: "claude-sonnet-5-5", ReasoningEffort: "high"})
	return c, next(t, c)
}

// next returns the next message that is not a ping, within 30 seconds. The
// deadline is set once: the server pings every contribHeartbeat, also 30
// seconds, so a deadline set again after each ping would let the wait run on.
func next(t *testing.T, c *websocket.Conn) wsMsg {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(30 * time.Second))
	for {
		var m wsMsg
		if err := c.ReadJSON(&m); err != nil {
			t.Fatalf("read: %v", err)
		}
		if m.Type != "ping" {
			return m
		}
	}
}

// deadlineConn records each read deadline set on a client connection.
type deadlineConn struct {
	net.Conn
	waits []time.Duration
}

func (d *deadlineConn) SetReadDeadline(at time.Time) error {
	d.waits = append(d.waits, time.Until(at))
	return d.Conn.SetReadDeadline(at)
}

// next allows 30 seconds in all: a ping on the way does not start it again.
func TestContributeNextDeadline(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		_ = c.WriteJSON(wsMsg{Type: "ping"})
		_ = c.WriteJSON(wsMsg{Type: "auth_ok"})
		_, _, _ = c.ReadMessage() // hold the connection until the client goes
	}))
	t.Cleanup(srv.Close)
	var rec *deadlineConn
	d := websocket.Dialer{NetDial: func(network, addr string) (net.Conn, error) {
		nc, err := net.Dial(network, addr)
		rec = &deadlineConn{Conn: nc}
		return rec, err
	}}
	c, _, err := d.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	rec.waits = nil // drop what the handshake set
	if m := next(t, c); m.Type != "auth_ok" {
		t.Fatalf("want auth_ok, got %+v", m)
	}
	if len(rec.waits) != 1 || rec.waits[0] <= 25*time.Second || rec.waits[0] > 30*time.Second {
		t.Fatalf("read deadlines %v, want one of 30s", rec.waits)
	}
}

func TestContributeHandshake(t *testing.T) {
	cr := newContribRig(t)
	cr.contributor(t, "alice", "contributor", "tok-a")
	cr.contributor(t, "mallory", "revoked", "tok-m")
	_, ok := dial(t, cr.url, "tok-a")
	if ok.Type != "auth_ok" || ok.ProtocolVersion != "1.4" || ok.TrustTier != "contributor" || ok.ContributorID != "c_alice" ||
		strings.Join(ok.Permissions, ",") != "issues:write,contents:write,pulls:write" || len(ok.ServerCapabilities) == 0 {
		t.Fatalf("auth_ok: %+v", ok)
	}
	if _, m := dial(t, cr.url, "tok-wrong"); m.Type != "auth_failed" {
		t.Fatalf("a bad token was let in: %+v", m)
	}
	if _, m := dial(t, cr.url, "tok-m"); m.Type != "auth_failed" || !strings.Contains(m.Reason, "revoked") {
		t.Fatalf("a revoked contributor was let in: %+v", m)
	}
}

// ready gets the longest-waiting ready item, which hive-lite's own worker
// then keeps off; with nothing left, task_unavailable says why.
func TestContributeReadyAssignsAndLeases(t *testing.T) {
	cr := newContribRig(t)
	cr.contributor(t, "alice", "contributor", "tok-a")
	cr.contributor(t, "bob", "contributor", "tok-b")
	cr.ready(t, 7)
	a, _ := dial(t, cr.url, "tok-a")
	_ = a.WriteJSON(wsMsg{Type: "ready"})
	m := next(t, a)
	if m.Type != "task_assign" || m.Kind != "issue" || m.Repo != "o/r" || m.Number != 7 || m.TaskID == "" || m.Forge != "github" ||
		!strings.Contains(m.Prompt, "git commit -s") || !strings.Contains(m.Prompt, "Closes #7") {
		t.Fatalf("task_assign: %+v", m)
	}
	if !cr.a.store.Leased("o/r#7") {
		t.Fatal("no lease")
	}
	if !strings.Contains(comments(cr.rig, 7), "<!-- hive:claim who=alice kind=contributor") {
		t.Fatal("no claim marker on the issue")
	}
	cr.tick(t)
	if len(cr.fk.prs) != 0 {
		t.Fatal("hive-lite's worker took a leased item")
	}
	b, _ := dial(t, cr.url, "tok-b")
	_ = b.WriteJSON(wsMsg{Type: "ready"})
	if m := next(t, b); m.Type != "task_unavailable" || m.Reason != "no_matching_work" {
		t.Fatalf("want no_matching_work, got %+v", m)
	}
}

// After task_accepted the relay gets its credential: an installation token
// scoped to the task's one repository and the tier's permissions.
func TestContributeTokenIsScoped(t *testing.T) {
	cr := newContribRig(t)
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	cr.a.gh.key, cr.a.cfg.Forge.AppID, cr.a.cfg.Forge.InstallationID = key, 1, 1
	cr.contributor(t, "nina", "newcomer", "tok-n")
	cr.ready(t, 7)
	c, _ := dial(t, cr.url, "tok-n")
	_ = c.WriteJSON(wsMsg{Type: "ready"})
	task := next(t, c)
	_ = c.WriteJSON(wsMsg{Type: "task_accepted", TaskID: task.TaskID, TaskGen: task.TaskGen})
	if m := next(t, c); m.Type != "token_refresh" || m.GitHubToken != "ghs_scoped" || m.TokenExpiresAt == "" {
		t.Fatalf("token_refresh: %+v", m)
	}
	cr.fk.mu.Lock()
	defer cr.fk.mu.Unlock()
	var scoped []map[string]any // hive-lite's own token is minted here too, unscoped
	for _, m := range cr.fk.minted {
		if m["repositories"] != nil {
			scoped = append(scoped, m)
		}
	}
	if len(scoped) != 1 {
		t.Fatalf("minted %d scoped tokens", len(scoped))
	}
	got, _ := json.Marshal(scoped[0])
	if !strings.Contains(string(got), `"repositories":["r"]`) || strings.Contains(string(got), "contents") || !strings.Contains(string(got), `"issues":"write"`) {
		t.Fatalf("a newcomer's token is not scoped: %s", got)
	}
}

func TestContributeLeaseExpires(t *testing.T) {
	cr := newContribRig(t)
	cr.contributor(t, "alice", "contributor", "tok-a")
	cr.ready(t, 7)
	a, _ := dial(t, cr.url, "tok-a")
	_ = a.WriteJSON(wsMsg{Type: "ready"})
	task := next(t, a)
	_, _ = cr.a.store.db.Exec(`UPDATE contrib_tasks SET progress_at = ?`, time.Now().Add(-leaseIdle-time.Minute).Unix())
	cr.h.expire()
	if m := next(t, a); m.Type != "task_revoke" || m.TaskID != task.TaskID {
		t.Fatalf("want task_revoke, got %+v", m)
	}
	if cr.a.store.Leased("o/r#7") {
		t.Fatal("the lease outlived its expiry")
	}
}

// A completed task's PR is verified (exists, right base, the contributor
// wrote it), then joins the bead with the attribution trailer and label; a
// PR by someone else is refused and earns no credit.
func TestContributeCompletionAdoptsVerifiedPR(t *testing.T) {
	cr := newContribRig(t)
	cr.contributor(t, "alice", "newcomer", "tok-a")
	cr.ready(t, 7)
	pr := &fakePR{PRState: PRState{PR: PR{Number: 55, Title: "fix: the thing", Body: "Closes #7"}, State: "open"}}
	pr.Head.SHA, pr.Head.Ref, pr.Base.Ref = "abc1234", "alice:fix-7", "main"
	cr.fk.prs[55] = pr
	cr.fk.prAuthor = map[int]string{55: "bob"}
	a, _ := dial(t, cr.url, "tok-a")
	_ = a.WriteJSON(wsMsg{Type: "ready"})
	task := next(t, a)
	_ = a.WriteJSON(wsMsg{Type: "task_complete", TaskID: task.TaskID, TaskGen: 1, PRURL: "https://github.com/o/r/pull/55", Verdict: "shipped"})
	// hivecommons/hive#25301's pilot (2026-12-19): the refusal was only
	// logged, so the client's Submit reported success. It is told now.
	if m := next(t, a); m.Type != "task_revoke" || m.TaskID != task.TaskID || !strings.Contains(m.Reason, "PR refused") || !strings.Contains(m.Reason, "bob") {
		t.Fatalf("the contributor was not told its PR was refused: %+v", m)
	}
	if b := cr.bead(t, 7); b.PR != 0 {
		t.Fatalf("a PR by someone else was adopted: %+v", b)
	}
	// alice's own PR
	cr.fk.mu.Lock()
	cr.fk.prAuthor[55] = "alice"
	cr.fk.mu.Unlock()
	_, _ = cr.a.store.db.Exec(`UPDATE beads SET backoff_until = 0`)
	_ = a.WriteJSON(wsMsg{Type: "ready"})
	task = next(t, a)
	_ = a.WriteJSON(wsMsg{Type: "task_complete", TaskID: task.TaskID, TaskGen: 1, PRURL: "https://github.com/o/r/pull/55", Verdict: "shipped"})
	// adoption is asynchronous, and the PR number is saved before the body is
	// stamped and the label added: wait for all three, under a deadline.
	var body string
	var labels []Label
	adopted := func() bool {
		if cr.bead(t, 7).PR != 55 {
			return false
		}
		cr.fk.mu.Lock()
		defer cr.fk.mu.Unlock()
		body, labels = cr.fk.prs[55].Body, cr.fk.prs[55].Labels
		return strings.Contains(body, "-- hive: agent=contributor backend=claude model=claude-sonnet-5-5") && hasLabel(labels, "author/clanker")
	}
	for deadline := time.Now().Add(10 * time.Second); !adopted() && time.Now().Before(deadline); {
		time.Sleep(50 * time.Millisecond)
	}
	b := cr.bead(t, 7)
	if b.PR != 55 || b.Stage != StPROpen || b.AuthorAgent != "contributor:alice" {
		t.Fatalf("not adopted into the pipeline: %+v", b)
	}
	if !adopted() {
		t.Fatalf("no attribution: body %q labels %v", body, labels)
	}
	if c, _ := cr.a.store.Contributor("alice"); c.CompletedPR != 1 {
		t.Fatalf("credit: %+v", c)
	}
}

func TestContributeRateLimitsAndPromotion(t *testing.T) {
	cr := newContribRig(t)
	c := cr.contributor(t, "nina", "newcomer", "tok-n")
	cr.ready(t, 7)
	now := time.Now().Unix()
	for i := 0; i < 3; i++ { // a newcomer may take 3 an hour
		_, _ = cr.a.store.db.Exec(`INSERT INTO contrib_tasks (task_id, task_gen, contributor, bead, kind, assigned_at, progress_at, state) VALUES (?,1,?,?,'issue',?,?,'done')`,
			randomHex(4), c.ID, "o/r#99", now, now)
	}
	n, _ := dial(t, cr.url, "tok-n")
	_ = n.WriteJSON(wsMsg{Type: "ready"})
	if m := next(t, n); m.Type != "task_unavailable" || m.Reason != "rate_limited" {
		t.Fatalf("want rate_limited, got %+v", m)
	}
	if _, m := dial(t, cr.url, "tok-x"); m.Type != "auth_failed" {
		t.Fatal("unknown token accepted")
	}
	cr.contributor(t, "adv", "advisor", "tok-adv")
	v, _ := dial(t, cr.url, "tok-adv")
	_ = v.WriteJSON(wsMsg{Type: "ready"})
	if m := next(t, v); m.Type != "task_unavailable" || m.Reason != "tier_not_eligible" {
		t.Fatalf("an advisor got work: %+v", m)
	}
	c.CompletedPR = promoteAt - 1
	c.setTier("newcomer", "")
	if c.CompletedPR+1 >= promoteAt && c.Tier == "newcomer" {
		c.CompletedPR++
		c.setTier("contributor", "5 verified PRs")
	}
	if c.Tier != "contributor" || len(c.History) != 1 || c.History[0].From != "newcomer" {
		t.Fatalf("promotion: %+v", c)
	}
}

// The full hive's profiles import once, token hash included, so a relay
// registered there authenticates here unchanged.
func TestContributeImportFromFullHive(t *testing.T) {
	cr := newContribRig(t)
	dir := t.TempDir()
	prof := map[string]any{"github_username": "alice", "contributor_id": "c-123", "registration_token": sha256Hex("hive-token"),
		"trust_tier": "trusted", "total_tasks_completed": 40, "total_tasks_completed_with_pr": 30, "registered_at": "2026-11-01T00:00:00Z",
		"tier_history": []map[string]string{{"from": "contributor", "to": "trusted", "at": "2026-12-01T00:00:00Z"}}}
	b, _ := json.Marshal(prof)
	os.WriteFile(filepath.Join(dir, "c-123.json"), b, 0o600)
	os.WriteFile(filepath.Join(dir, "junk.json"), []byte(`{"x":1}`), 0o600)
	if n, err := importProfiles(cr.a.store, dir); err != nil || n != 1 {
		t.Fatalf("import: %d %v", n, err)
	}
	if n, _ := importProfiles(cr.a.store, dir); n != 0 {
		t.Fatal("a second import overwrote")
	}
	if _, ok := dial(t, cr.url, "hive-token"); ok.Type != "auth_ok" || ok.TrustTier != "trusted" || ok.ContributorID != "c-123" {
		t.Fatalf("an imported relay could not authenticate: %+v", ok)
	}
}

func TestContributeRegister(t *testing.T) {
	cr := newContribRig(t)
	srv := httptest.NewServer(http.HandlerFunc(cr.h.register))
	defer srv.Close()
	post := func(login, bearer string) *http.Response {
		req, _ := http.NewRequest("POST", srv.URL, strings.NewReader(`{"github_username":"`+login+`"}`))
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	// the full hive takes the login on faith: anyone could register as anyone
	// and get an App token. hive-lite needs the GitHub token of that login.
	if resp := post("newbie", ""); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("registered without proof of identity: %d", resp.StatusCode)
	}
	if resp := post("newbie", "gh-mallory"); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("registered as someone else: %d", resp.StatusCode)
	}
	resp := post("newbie", "gh-newbie")
	var out map[string]string
	_ = json.NewDecoder(resp.Body).Decode(&out)
	resp.Body.Close()
	c, _ := cr.a.store.Contributor("newbie")
	if out["registration_token"] == "" || c == nil || c.Tier != "newcomer" || c.TokenHash != sha256Hex(out["registration_token"]) {
		t.Fatalf("register: %v %+v", out, c)
	}
	if _, ok := dial(t, cr.url, out["registration_token"]); ok.Type != "auth_ok" {
		t.Fatal("a fresh registration cannot connect")
	}
}

// A fix round on a contributor's PR goes back to its author as a fix-pr
// task (hive-lite may not push to their fork); with the author gone 15
// minutes, hive-lite adopts the PR into its own branch, crediting them.
func TestContributeFixRoundGoesToTheAuthorThenAdopts(t *testing.T) {
	cr := newContribRig(t)
	cr.contributor(t, "alice", "contributor", "tok-a")
	b := cr.ready(t, 7)
	b.PR, b.Stage = 55, StPROpen
	_ = cr.a.store.Save(b)
	_, _ = cr.a.store.db.Exec(`INSERT INTO contrib_prs (bead, contributor, login, pr) VALUES ('o/r#7','c_alice','alice',55)`)
	pr := &PRState{PR: PR{Number: 55, Title: "fix: the thing"}}
	pr.Head.SHA = sh(t, cr.remote, "git", "rev-parse", "main")[:40]
	a, _ := dial(t, cr.url, "tok-a")
	if !cr.h.fix(context.Background(), b, pr, &Feedback{Why: "review", Verdict: "add a test"}) {
		t.Fatal("not handled")
	}
	m := next(t, a)
	if m.Type != "task_assign" || m.Kind != "fix-pr" || len(m.FixPRs) != 1 || m.FixPRs[0].Number != 55 || !strings.Contains(m.FixPRs[0].ReviewAsks[0], "add a test") {
		t.Fatalf("fix-pr task: %+v", m)
	}
	// the author goes away for good
	a.Close()
	time.Sleep(100 * time.Millisecond)
	_, _ = cr.a.store.db.Exec(`UPDATE contrib_tasks SET state = 'expired'`)
	_, _ = cr.a.store.db.Exec(`UPDATE contributors SET last_active = ?`, time.Now().Add(-offlineAdopt-time.Minute).Unix())
	sh(t, cr.remote, "git", "update-ref", "refs/pull/55/head", "main")
	cr.fk.prs[55] = &fakePR{PRState: *pr}
	cr.fk.prs[55].State = "open"
	if !cr.h.fix(context.Background(), b, pr, &Feedback{Why: "review", Verdict: "add a test"}) {
		t.Fatal("not handled")
	}
	if b.PR == 55 || b.AuthorAgent != "adopted:alice" {
		t.Fatalf("not adopted: %+v", b)
	}
	np := cr.fk.prs[b.PR]
	if np == nil || !strings.Contains(np.Body, "Co-authored-by: alice") || !strings.Contains(np.Body, "Continues #55") || cr.fk.prs[55].State != "closed" {
		t.Fatalf("adoption PR: %+v, old %s", np, cr.fk.prs[55].State)
	}
	if _, _, _, adopted, _ := cr.a.store.ContribPR("o/r#7"); !adopted {
		t.Fatal("not marked adopted")
	}
}

// The real thing: the full hive's contributor relay (bin/contributor-relay.js,
// as shipped in ghcr.io/hivecommons/hive-contributor) against hive-lite. Set
// HIVE_LITE_RELAY_JS to the relay and NODE_PATH to its node_modules (it needs
// "ws"); skipped otherwise. A stub agent CLI stands in for the model.
func TestContributeRealRelay(t *testing.T) {
	js := os.Getenv("HIVE_LITE_RELAY_JS")
	node, err := exec.LookPath("node")
	if js == "" || err != nil {
		t.Skip("set HIVE_LITE_RELAY_JS (and NODE_PATH) and have node on PATH to run the real relay")
	}
	cr := newContribRig(t)
	cr.contributor(t, "relayuser", "contributor", "tok-relay")
	cr.ready(t, 7)
	home, stub := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(stub, "claude"), []byte("#!/bin/sh\necho 'no change needed'\nexit 0\n"), 0o755)
	hub := strings.TrimSuffix(cr.url, "/api/contribute/ws") + "/contribute"
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, node, js)
	cmd.Env = append(os.Environ(), "HIVE_HUB="+hub, "HIVE_REGISTRATION_TOKEN=tok-relay", "AGENT_BACKEND=claude",
		"AGENT_MODEL=claude-sonnet-5-5", "AGENT_REASONING_EFFORT=high", "CONTRIBUTOR_MODE=headless", "HOME="+home,
		"PATH="+stub+":"+os.Getenv("PATH"), "HIVE_CONTRIBUTOR_QUOTA_GUARD=off", "HIVE_CONTRIBUTOR_USERNAME=relayuser")
	out := &lockedBuf{}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	var state string
	for time.Now().Before(time.Now().Add(80*time.Second)) && ctx.Err() == nil {
		_ = cr.a.store.db.QueryRow(`SELECT state FROM contrib_tasks WHERE contributor = 'c_relayuser' ORDER BY assigned_at DESC LIMIT 1`).Scan(&state)
		if state != "" && state != "leased" {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if state == "" || state == "leased" {
		t.Fatalf("the relay did not take and finish a task (state %q):\n%s", state, out.String())
	}
	if !strings.Contains(out.String(), "Authenticated with") || !strings.Contains(out.String(), "Task assigned") {
		t.Fatalf("relay log lacks the handshake or the assignment:\n%s", out.String())
	}
	t.Logf("real relay: task ended %q", state)
}

// lockedBuf collects a child's output while the test reads it.
type lockedBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// 2026-12-18, the night the contributors moved over: a contributor's PR
// comes from their fork. hive-lite listed only its own hive-lite/* branches
// and checked out the PR's branch by name from its mirror, where a fork's
// branch is not, so an adopted contributor PR was never reviewed or merged.
func TestContributorForkPRIsReviewedAndMerged(t *testing.T) {
	cr := newContribRig(t)
	b := cr.ready(t, 7)
	head := strings.TrimSpace(sh(t, cr.remote, "git", "rev-parse", "main"))
	sh(t, cr.remote, "git", "update-ref", "refs/pull/55/head", head) // GitHub's ref for a fork PR
	pr := &fakePR{PRState: PRState{PR: PR{Number: 55, Title: "fix: the thing", Body: "Closes #7"}, State: "open"}}
	pr.Head.SHA, pr.Head.Ref, pr.Base.Ref = head, "fix-7", "main"
	pr.Head.Repo = &struct {
		FullName string `json:"full_name"`
	}{"alice/r"} // the fork
	cr.fk.prs[55] = pr
	cr.fk.checks[head] = "success"
	b.Stage, b.PR, b.HeadSHA, b.AuthorAgent = StPROpen, 55, head, "contributor:alice"
	if err := cr.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4 && cr.bead(t, 7).Stage != StMerged; i++ {
		cr.tick(t)
		_, _ = cr.a.store.db.Exec(`UPDATE beads SET backoff_until = 0`)
	}
	if b := cr.bead(t, 7); b.ReviewSHA != head || b.Stage != StMerged {
		t.Fatalf("the contributor's fork PR was not reviewed and merged: %+v", b)
	}
}

// James, 2026-12-19: "give me instructions I can give to an agent to get
// connected; ideally I can give a code." The full hive's register already
// takes {github_username, invite}: an operator's invite stands in for the
// GitHub-token proof. Single use, 24h, for one login; it re-keys a login
// that is already registered (a lost token).
func TestContributeInvite(t *testing.T) {
	cr := newContribRig(t)
	code, err := cr.a.store.Invite("agentsmith", "contributor", 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(cr.h.register))
	defer srv.Close()
	reg := func(login, invite string) (int, string) {
		resp, err := http.Post(srv.URL, "application/json", strings.NewReader(`{"github_username":"`+login+`","invite":"`+invite+`"}`))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]string
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out["registration_token"]
	}
	if st, _ := reg("mallory", code); st != http.StatusForbidden {
		t.Fatalf("an invite for one login registered another: %d", st)
	}
	st, tok := reg("agentsmith", code)
	if st != 200 || tok == "" {
		t.Fatalf("invite refused: %d", st)
	}
	if c, _ := cr.a.store.Contributor("agentsmith"); c == nil || c.Tier != "contributor" || c.TokenHash != sha256Hex(tok) {
		t.Fatalf("not registered at the invite's tier: %+v", c)
	}
	if st, _ := reg("agentsmith", code); st != http.StatusForbidden {
		t.Fatalf("an invite worked twice: %d", st)
	}
	if _, ok := dial(t, cr.url, tok); ok.Type != "auth_ok" {
		t.Fatal("the invited agent cannot connect")
	}
	// a fresh invite re-keys a login that lost its token
	code2, _ := cr.a.store.Invite("agentsmith", "", 24*time.Hour)
	st, tok2 := reg("agentsmith", code2)
	if c, _ := cr.a.store.Contributor("agentsmith"); st != 200 || c.TokenHash != sha256Hex(tok2) || c.Tier != "contributor" {
		t.Fatalf("re-key: %d %+v", st, c)
	}
	// an expired invite is refused
	code3, _ := cr.a.store.Invite("late", "", -time.Minute)
	if st, _ := reg("late", code3); st != http.StatusForbidden {
		t.Fatalf("an expired invite worked: %d", st)
	}
}

// 2026-12-19 03:46: James's claude contributor connected fine, but its own
// Claude login was out of quota; each task failed in a second, the relay
// asked again, and hive-lite re-offered the same item at once: 6 leases in
// 30s. After a failure the contributor is held back (a quota failure until
// its reset, or an hour; anything else 10 minutes), and a quota failure is
// not counted against it.
func TestContributorHeldAfterAFailure(t *testing.T) {
	cr := newContribRig(t)
	cr.contributor(t, "alice", "contributor", "tok-a")
	cr.ready(t, 7)
	a, _ := dial(t, cr.url, "tok-a")
	_ = a.WriteJSON(wsMsg{Type: "ready"})
	task := next(t, a)
	_ = a.WriteJSON(wsMsg{Type: "task_failed", TaskID: task.TaskID, TaskGen: 1, Reason: "headless CLI exited with error: code 1: You've hit your org's monthly spend limit"})
	_ = a.WriteJSON(wsMsg{Type: "ready"})
	for {
		m := next(t, a)
		if m.Type == "task_assign" {
			t.Fatalf("re-offered at once after a quota failure: %+v", m)
		}
		if m.Type == "task_unavailable" {
			if m.Reason != "cooling_down" {
				t.Fatalf("reason %q, want cooling_down", m.Reason)
			}
			break
		}
	}
	if c, _ := cr.a.store.Contributor("alice"); c.Failed != 0 {
		t.Fatalf("a quota failure was counted against the contributor: %+v", c)
	}
}

// The invite's register URL comes from [contribute] public_url; hive-lite
// does not assume any operator's domain.
func TestRegisterURLFromConfig(t *testing.T) {
	var c Config
	if got := registerURL(&c); got != "<public_url>/api/contribute/register" {
		t.Errorf("unset: %q", got)
	}
	c.Contribute.PublicURL = "https://hive.example.org/"
	if got := registerURL(&c); got != "https://hive.example.org/api/contribute/register" {
		t.Errorf("set: %q", got)
	}
}

// A conflict round on a contributor's PR counts toward the conflict-round cap
// only once the author pushed for it: a task that failed, was declined, expired
// or never reached the relay left the head as it was, and counting it parked
// the PR as not converging with no round behind it (hive-lite#87).
func TestContributorConflictRoundCountsOnlyWhenPushed(t *testing.T) {
	cr := newContribRig(t)
	cr.contributor(t, "alice", "trusted", "tok-a")
	b := cr.ready(t, 7)
	head := strings.TrimSpace(sh(t, cr.remote, "git", "rev-parse", "main"))
	pr := &fakePR{PRState: PRState{PR: PR{Number: 55, Title: "fix: the thing", Body: "Closes #7"}, State: "open"}}
	pr.Head.SHA, pr.Head.Ref, pr.Base.Ref = head, "fix-7", "main"
	pr.Head.Repo = &struct {
		FullName string `json:"full_name"`
	}{"alice/r"}
	cr.fk.prs[55] = pr
	cr.fk.conflict = true
	max := cr.a.cfg.Governor.MaxRetries
	b.PR, b.HeadSHA, b.AuthorAgent, b.ConflictRounds = 55, head, "contributor:alice", max-1
	if err := cr.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	_, _ = cr.a.store.db.Exec(`INSERT INTO contrib_prs (bead, contributor, login, pr) VALUES ('o/r#7','c_alice','alice',55)`)
	a, _ := dial(t, cr.url, "tok-a")
	// conflict is the merge gate finding that the current head conflicts
	conflict := func() {
		t.Helper()
		b := cr.bead(t, 7)
		b.Stage, b.Retries, b.BackoffUntil, b.LastError = StPROpen, 0, 0, conflictMark(pr.Head.SHA)
		if err := cr.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
		cr.tick(t)
	}
	ended := func(want string) {
		t.Helper()
		for i := 0; i < 100 && cr.a.store.Leased("o/r#7"); i++ {
			time.Sleep(20 * time.Millisecond)
		}
		var state string
		_ = cr.a.store.db.QueryRow(`SELECT state FROM contrib_tasks ORDER BY rowid DESC LIMIT 1`).Scan(&state)
		if state != want {
			t.Fatalf("task state %q, want %q", state, want)
		}
	}
	assigned := func() wsMsg {
		t.Helper()
		m := next(t, a)
		if m.Type != "task_assign" || m.Kind != "fix-pr" || m.FixPRs[0].ConflictDetail == "" {
			t.Fatalf("want a conflict round, got %+v", m)
		}
		return m
	}
	for _, end := range []string{"task_failed", "task_declined"} {
		conflict()
		m := assigned()
		if n := cr.bead(t, 7).ConflictRounds; n != max-1 {
			t.Fatalf("conflict rounds = %d on dispatch, want %d", n, max-1)
		}
		if n := cr.bead(t, 7).Retries; n != 0 {
			t.Fatalf("a conflict round spent %d of the author's fix rounds", n)
		}
		_ = a.WriteJSON(wsMsg{Type: end, TaskID: m.TaskID, TaskGen: 1, Reason: "no"})
		ended(strings.TrimPrefix(end, "task_"))
	}
	// the last round is pushed: it counts, once
	conflict()
	m := assigned()
	work := filepath.Join(t.TempDir(), "w")
	sh(t, filepath.Dir(work), "git", "clone", "-q", cr.remote, work)
	sh(t, work, "git", "-c", "user.name=a", "-c", "user.email=a@a", "commit", "-q", "--allow-empty", "-m", "merge main")
	sh(t, work, "git", "push", "-q", "origin", "HEAD:refs/pull/55/head")
	pushed := strings.TrimSpace(sh(t, work, "git", "rev-parse", "HEAD"))
	cr.fk.mu.Lock()
	pr.Head.SHA = pushed
	cr.fk.checks[pushed] = "pending"
	cr.fk.mu.Unlock()
	_ = a.WriteJSON(wsMsg{Type: "task_complete", TaskID: m.TaskID, TaskGen: 1})
	ended("done")
	for i := 0; i < 2; i++ {
		cr.clearBackoff(t)
		cr.tick(t)
		if n := cr.bead(t, 7).ConflictRounds; n != max {
			t.Fatalf("conflict rounds = %d after the push, want %d", n, max)
		}
	}
	conflict()
	if b := cr.bead(t, 7); !strings.Contains(b.LastError+b.DecideWhy, "conflict rounds did not converge") {
		t.Fatalf("not parked at the cap: %+v", b)
	}
}

// An author whose conflict rounds all end without a push leaves the head
// approved and green, so the merge gate zeroes Retries and hands out the same
// round again. Those rounds must run out too (hive-lite#87).
func TestContributorConflictRoundsWithoutAPushAreBounded(t *testing.T) {
	cr := newContribRig(t)
	max := 4 // one round for each way a task ends
	cr.a.cfg.Governor.MaxRetries = max
	pr := approvedPR(t, cr.rig)
	cr.fk.conflict = true
	head := pr.Head.SHA
	cr.contributor(t, "alice", "trusted", "tok-a")
	_, _ = cr.a.store.db.Exec(`INSERT INTO contrib_prs (bead, contributor, login, pr) VALUES ('o/r#7','c_alice','alice',?)`, pr.Number)
	a, _ := dial(t, cr.url, "tok-a")
	assigned := func() wsMsg {
		t.Helper()
		for i := 0; i < 6 && !cr.a.store.Leased("o/r#7"); i++ {
			cr.clearBackoff(t)
			cr.tick(t) // the merge gate finds the conflict, then the round goes out
		}
		if !cr.a.store.Leased("o/r#7") {
			t.Fatalf("no conflict round went out: %+v", cr.bead(t, 7))
		}
		for {
			if m := next(t, a); m.Type == "task_assign" {
				if m.Kind != "fix-pr" || m.FixPRs[0].ConflictDetail == "" {
					t.Fatalf("want a conflict round, got %+v", m)
				}
				return m
			}
		}
	}
	for _, end := range []string{"task_failed", "task_declined", "task_complete", "expired"} {
		m := assigned()
		if end == "expired" {
			_, _ = cr.a.store.db.Exec(`UPDATE contrib_tasks SET progress_at = ?`, time.Now().Add(-leaseIdle-time.Minute).Unix())
			cr.h.expire()
		} else {
			_ = a.WriteJSON(wsMsg{Type: end, TaskID: m.TaskID, TaskGen: 1, Reason: "no"})
		}
		for i := 0; i < 100 && (cr.a.store.Leased("o/r#7") || cr.busy()); i++ {
			time.Sleep(20 * time.Millisecond)
		}
	}
	for i := 0; i < 6 && !cr.bead(t, 7).Escalated; i++ {
		cr.clearBackoff(t)
		cr.tick(t)
	}
	b := cr.bead(t, 7)
	if b.Stage != StNeedsHuman || !b.Escalated {
		t.Fatalf("conflict rounds without a push never parked: %+v", b)
	}
	if pr.Head.SHA != head || b.ConflictRounds != 0 {
		t.Fatalf("head %s (was %s), %d pushed rounds counted", short(pr.Head.SHA), short(head), b.ConflictRounds)
	}
	for _, want := range []string{fmt.Sprintf("%d conflict rounds", max), "without a push", "last head " + short(head)} {
		if !strings.Contains(b.LastError, want) {
			t.Fatalf("park reason lacks %q: %s", want, b.LastError)
		}
	}
	// once adopted, hive-lite's worker owes none of the author's rounds
	_, _ = cr.a.store.db.Exec(`UPDATE contrib_prs SET adopted = 1`)
	if n := cr.a.store.ConflictUnpushed("o/r#7", pr.Number, head); n != 0 {
		t.Fatalf("%d of the author's rounds count against the adopted PR", n)
	}
	_, _ = cr.a.store.db.Exec(`UPDATE contrib_prs SET adopted = 0`)
	// a person re-opens it: the author gets a fresh budget
	cr.fk.mu.Lock()
	cr.fk.issues[7].Labels = []Label{{"hive/actionable"}}
	cr.fk.mu.Unlock()
	assigned()
}

// A store from before conflict_head gains the column when it opens.
func TestContribTasksGainsConflictHead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.db")
	s, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`ALTER TABLE contrib_tasks DROP COLUMN conflict_head`); err != nil {
		t.Fatal(err)
	}
	s.db.Close()
	if s, err = openStore(path); err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	if _, err := s.db.Exec(`SELECT conflict_head FROM contrib_tasks`); err != nil {
		t.Fatal(err)
	}
}

// A contributor can edit their own PR's title and description, so a review
// that asks only for that goes to them. Without an edit it ends with the
// decider, and no PR is closed over its title.
func TestContributorIsAskedToEditTheirPR(t *testing.T) {
	for _, state := range []string{"edits", "never edits", "just left", "gone"} {
		t.Run(state, func(t *testing.T) {
			cr := newContribRig(t)
			r := withDecider(cr.rig)
			r.a.cfg.Agents["judge"].Env = map[string]string{"DECISION_JSON": `{"decision":"ESCALATE","who":"operator","rationale":"a person must do it"}`}
			r.a.cfg.Agents["fake"].Env["VERDICT_JSON"] = `{"verdict":"REQUEST_CHANGES","summary":"The title names the wrong unit.","needs":"metadata"}`
			pr := openedPR(t, r)
			alice := cr.contributor(t, "alice", "contributor", "tok-a")
			if _, err := r.a.store.db.Exec(`INSERT INTO contrib_prs (bead, contributor, login, pr) VALUES ('o/r#7','c_alice','alice',?)`, pr.Number); err != nil {
				t.Fatal(err)
			}
			var a *websocket.Conn
			switch state {
			case "just left":
			case "gone":
				alice.LastActive = time.Now().Add(-offlineAdopt - time.Minute).Unix()
				if err := r.a.store.SaveContributor(alice); err != nil {
					t.Fatal(err)
				}
			default:
				a, _ = dial(t, cr.url, "tok-a")
			}
			r.tick(t) // review
			r.tick(t)
			switch state {
			case "just left":
				if b := r.bead(t, 7); b.Decisions != 0 || b.Escalated || b.Retries != 0 {
					t.Fatalf("did not wait for the author to come back: %+v", b)
				}
				return
			case "gone":
				if b := r.bead(t, 7); !b.Escalated || b.PR != pr.Number || pr.State == "closed" {
					t.Fatalf("not the decider's, or the PR was replaced: %+v", b)
				}
				return
			}
			rounds := 0
			for ; r.a.store.Leased("o/r#7"); rounds++ {
				m := next(t, a)
				for m.Type != "task_assign" {
					m = next(t, a)
				}
				if m.Kind != "fix-pr" || !strings.Contains(m.Prompt, "title or description") || strings.Contains(m.Prompt, "Push to") ||
					!strings.Contains(m.FixPRs[0].ReviewAsks[0], "names the wrong unit") {
					t.Fatalf("the author was not told what to edit: %+v", m)
				}
				if state == "edits" {
					r.fk.mu.Lock()
					pr.Title = "fix: the right unit"
					r.fk.mu.Unlock()
					r.a.cfg.Agents["fake"].Env["VERDICT_JSON"] = `{"verdict":"APPROVE","summary":"ok"}`
				}
				_ = a.WriteJSON(wsMsg{Type: "task_complete", TaskID: m.TaskID, TaskGen: 1})
				for i := 0; i < 250 && (r.a.store.Leased("o/r#7") || cr.busy()); i++ {
					time.Sleep(20 * time.Millisecond)
				}
				r.clearBackoff(t)
				r.tick(t)
			}
			b := r.bead(t, 7)
			if state == "edits" {
				if rounds != 1 || b.Verdict != "APPROVE" || b.Decisions != 0 {
					t.Fatalf("no fresh review after the edit (%d rounds): %+v", rounds, b)
				}
				return
			}
			if rounds != r.a.cfg.Governor.MaxRetries || !b.Escalated || b.PR != pr.Number {
				t.Fatalf("%d rounds, then not the decider's: %+v", rounds, b)
			}
		})
	}
}
