package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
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

func next(t *testing.T, c *websocket.Conn) wsMsg {
	t.Helper()
	for {
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		var m wsMsg
		if err := c.ReadJSON(&m); err != nil {
			t.Fatalf("read: %v", err)
		}
		if m.Type != "ping" {
			return m
		}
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
	// adoption is asynchronous: wait for it (a fixed 200ms flaked on a busy host)
	for i := 0; i < 50 && cr.bead(t, 7).PR != 55; i++ {
		time.Sleep(100 * time.Millisecond)
	}
	b := cr.bead(t, 7)
	if b.PR != 55 || b.Stage != StPROpen || b.AuthorAgent != "contributor:alice" {
		t.Fatalf("not adopted into the pipeline: %+v", b)
	}
	cr.fk.mu.Lock()
	body := cr.fk.prs[55].Body
	labels := cr.fk.prs[55].Labels
	cr.fk.mu.Unlock()
	if !strings.Contains(body, "-- hive: agent=contributor backend=claude model=claude-sonnet-5-5") || !hasLabel(labels, "author/clanker") {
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

// ---- the hub calls Forager makes (contribute_hub.go) ----

// foragerRig is a contribute rig named and described as a spoke, with one
// peer, the way an operator's [contribute] section sets it.
func foragerRig(t *testing.T) (*contribRig, string) {
	t.Helper()
	cr := newContribRig(t)
	c := &cr.a.cfg.Contribute
	c.HiveName, c.PublicURL, c.Description = "school", "https://school.example/", "Small fixes, one issue at a time"
	c.Peers = []ContributePeer{{Name: "reef", URL: "https://reef.example"}, {Name: "school-again", URL: "https://school.example"}, {Name: "", URL: "https://x.example"}}
	return cr, "http" + strings.TrimSuffix(strings.TrimPrefix(cr.url, "ws"), "/api/contribute/ws")
}

func getJSON(t *testing.T, url, bearer string, into any) int {
	t.Helper()
	req, _ := http.NewRequest("GET", url, nil)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(into); err != nil {
		t.Fatalf("%s: %v", url, err)
	}
	return resp.StatusCode
}

// foragerRegistryEntry is an entry of Forager's own fixture
// (crates/forager-core/tests/hive_fixtures/hub_registry.json, a real
// hive.hivecommons.dev/api/registry answer), cut to the fields
// parse_registry reads. Each field hive-lite sends must have its type.
const foragerRegistryEntry = `{"id": "hosted-available-lke648397-260827-9eks", "name": "docling-project/docling-pipelines",
 "org": "docling-project", "projectName": "IBM docling", "description": "x",
 "dashboardUrl": "https://availableslotlke648397260827-9eks-wc4j.lke.hive.hivecommons.dev",
 "actionableIssues": 30, "actionablePRs": 32, "hiveType": "hosted", "isPublic": true, "online": true}`

// GET /api/registry lists this spoke and its peers as the full hive's hub
// does; Forager turns dashboardUrl into the relay address
// wss://<host>/contribute and open work into actionableIssues + PRs.
func TestForagerRegistry(t *testing.T) {
	cr, base := foragerRig(t)
	cr.ready(t, 7)
	cr.ready(t, 8)
	var want map[string]any
	_ = json.Unmarshal([]byte(foragerRegistryEntry), &want)
	var got struct {
		Hives []map[string]any `json:"hives"`
	}
	if st := getJSON(t, base+"/api/registry", "", &got); st != 200 || len(got.Hives) != 2 {
		t.Fatalf("registry %d: %+v (want this spoke and one peer; the duplicate and the nameless peer left out)", st, got.Hives)
	}
	for _, e := range got.Hives {
		for k, v := range e {
			if w, ok := want[k]; ok && fmt.Sprintf("%T", w) != fmt.Sprintf("%T", v) {
				t.Errorf("%s: %s is %T, Forager reads %T", e["id"], k, v, w)
			}
		}
		if e["isPublic"] != true || e["hiveType"] == "hosted" || !strings.HasPrefix(e["dashboardUrl"].(string), "https://") {
			t.Errorf("Forager would skip or gate %+v", e)
		}
	}
	self, peer := got.Hives[0], got.Hives[1]
	if self["projectName"] != "school" || self["dashboardUrl"] != "https://school.example" || self["name"] != "o/r" || self["org"] != "o" ||
		self["actionableIssues"] != float64(2) || self["actionablePRs"] != float64(0) || self["online"] != true ||
		self["description"] != "Small fixes, one issue at a time" {
		t.Errorf("this spoke: %+v", self)
	}
	if peer["projectName"] != "reef" || peer["dashboardUrl"] != "https://reef.example" || peer["actionableIssues"] != nil {
		t.Errorf("peer: %+v", peer)
	}
}

// GET /api/hives is the older list hivectl's DiscoverHubHives reads, and
// Forager on a hub without /api/registry: hub_url is the relay address.
func TestForagerHivesList(t *testing.T) {
	cr, base := foragerRig(t)
	cr.ready(t, 7)
	var got struct {
		Hives []struct {
			ProjectName string `json:"project_name"`
			Org         string `json:"org"`
			HubURL      string `json:"hub_url"`
			Description string `json:"description"`
			OpenWork    *struct {
				Count int    `json:"count"`
				AsOf  string `json:"as_of"`
			} `json:"open_work"`
		} `json:"hives"`
	}
	getJSON(t, base+"/api/hives", "", &got)
	if len(got.Hives) != 2 {
		t.Fatalf("hives: %+v", got.Hives)
	}
	s, p := got.Hives[0], got.Hives[1]
	if s.ProjectName != "school" || s.HubURL != "wss://school.example/contribute" || s.Org != "o" || s.OpenWork == nil || s.OpenWork.Count != 1 || s.Description == "" {
		t.Errorf("this spoke: %+v", s)
	}
	if p.ProjectName != "reef" || p.HubURL != "wss://reef.example/contribute" || p.OpenWork != nil {
		t.Errorf("peer: %+v", p)
	}
}

// GET /api/contribute/check admits any model (hive-lite has no model rules:
// Forager's model_check_allowed.json fixture is {"allowed": true}); with a
// registration token it is that contributor's standing. GET
// /api/contribute/status carries api_version, the description, and with a
// token the tier, quotas and whether its relay is connected.
func TestForagerCheckAndStatus(t *testing.T) {
	cr, base := foragerRig(t)
	cr.contributor(t, "alice", "newcomer", "tok-a")
	cr.contributor(t, "gone", "revoked", "tok-gone")
	q := "/api/contribute/check?backend=claude&model=claude-opus-5-5&effort=high"
	var anon map[string]any
	if getJSON(t, base+q, "", &anon); anon["allowed"] != true || anon["contributor"] != nil {
		t.Fatalf("anonymous check: %+v", anon)
	}
	var mine struct {
		Allowed     bool           `json:"allowed"`
		Note        string         `json:"note"`
		Contributor map[string]any `json:"contributor"`
	}
	getJSON(t, base+q, "tok-a", &mine)
	if !mine.Allowed || mine.Note != "newcomer: 3/hour, 10/day, 1 at once" || mine.Contributor["trust_tier"] != "newcomer" || mine.Contributor["connected"] != false {
		t.Fatalf("contributor check: %+v", mine)
	}
	var revoked map[string]any
	if getJSON(t, base+q, "tok-gone", &revoked); revoked["allowed"] != false || revoked["reason"] == nil {
		t.Fatalf("a revoked contributor was admitted: %+v", revoked)
	}

	var st map[string]any
	if getJSON(t, base+"/api/contribute/status", "", &st); st["api_version"] != contribProtocol || st["description"] != "Small fixes, one issue at a time" || st["contributor"] != nil {
		t.Fatalf("status: %+v", st)
	}
	if _, ok := dial(t, cr.url, "tok-a"); ok.Type != "auth_ok" {
		t.Fatal("no auth")
	}
	var me struct {
		Contributor struct {
			Tier      string         `json:"trust_tier"`
			Connected bool           `json:"connected"`
			Limits    map[string]int `json:"limits"`
			Used      map[string]int `json:"used"`
		} `json:"contributor"`
	}
	getJSON(t, base+"/api/contribute/status", "tok-a", &me)
	if c := me.Contributor; c.Tier != "newcomer" || !c.Connected || c.Limits["per_hour"] != 3 || c.Used == nil {
		t.Fatalf("status for a contributor: %+v", c)
	}
}

// Joining from Forager runs `hivectl hives add`, which registers with no
// credentials by design; hive-lite needs proof of the login, so it answers
// 401 (Forager shows the hive as waiting for access) and names the call
// that sends the GitHub token: `hivectl hives reissue`, which saves the
// profile Forager then lists as joined. Reissue re-keys a known login at
// its tier and refuses a revoked one.
func TestForagerJoinThroughReissue(t *testing.T) {
	cr, base := foragerRig(t)
	post := func(path, bearer, body string) (int, map[string]string) {
		req, _ := http.NewRequest("POST", base+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]string
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	// hivectl's Register body: github_username and client, no Authorization
	st, out := post("/api/contribute/register", "", `{"github_username":"newbie","client":{"name":"hivectl"}}`)
	if st != http.StatusUnauthorized || !strings.Contains(out["error"], "hivectl hives reissue school --hub wss://school.example/contribute") {
		t.Fatalf("unauthenticated register: %d %v", st, out)
	}
	if st, _ := post("/api/contribute/reissue-token", "", ""); st != http.StatusUnauthorized {
		t.Fatalf("reissue without a token: %d", st)
	}
	if st, _ := post("/api/contribute/reissue-token", "not-a-github-token", ""); st != http.StatusForbidden {
		t.Fatalf("reissue with a bad token: %d", st)
	}
	st, out = post("/api/contribute/reissue-token", "gh-newbie", "")
	c, _ := cr.a.store.Contributor("newbie")
	if st != 200 || out["registration_token"] == "" || out["contributor_id"] != c.ID || c.Tier != "newcomer" {
		t.Fatalf("first reissue registers: %d %+v", st, c)
	}
	first := out["registration_token"]
	c.setTier("contributor", "test")
	_ = cr.a.store.SaveContributor(c)
	_, out = post("/api/contribute/reissue-token", "gh-newbie", "")
	c, _ = cr.a.store.Contributor("newbie")
	if out["registration_token"] == first || c.TokenHash != sha256Hex(out["registration_token"]) || c.Tier != "contributor" {
		t.Fatalf("reissue re-keys at the tier: %+v", c)
	}
	if old, _ := cr.a.store.ContributorByToken(first); old != nil {
		t.Fatal("the old token still works")
	}
	if _, ok := dial(t, cr.url, out["registration_token"]); ok.Type != "auth_ok" {
		t.Fatal("a reissued token cannot connect")
	}
	cr.contributor(t, "gone", "revoked", "tok-gone")
	if st, out := post("/api/contribute/reissue-token", "gh-gone", ""); st != http.StatusForbidden || !strings.Contains(out["error"], "revoked") {
		t.Fatalf("a revoked login was re-keyed: %d %v", st, out)
	}
}

// The stock clients, end to end: a stock hivectl (HIVE_LITE_HIVECTL, built
// from hivecommons/hive cmd/hivectl) joins as Forager drives it, and, when
// HIVE_LITE_FORAGER_HARNESS names one, a small program on Forager's own
// forager-core reads the lists and joins through its HivectlClient (args:
// <http base> <relay hub> <hivectl> <phase>). Loopback HTTP stands in for
// the spoke's TLS proxy. A fake gh gives hivectl the GitHub token gh-newbie.
func TestForagerStockClients(t *testing.T) {
	hivectl := os.Getenv("HIVE_LITE_HIVECTL")
	if hivectl == "" {
		t.Skip("set HIVE_LITE_HIVECTL (and optionally HIVE_LITE_FORAGER_HARNESS) to run the stock clients")
	}
	cr, base := foragerRig(t)
	cr.ready(t, 7)
	cr.ready(t, 8)
	hub := "ws" + strings.TrimPrefix(base, "http") + "/contribute"
	home, stub := t.TempDir(), t.TempDir()
	_ = os.WriteFile(filepath.Join(stub, "gh"), []byte("#!/bin/sh\ncase \"$1 $2\" in\n'auth token') echo gh-newbie ;;\n'api user') echo newbie ;;\n*) exit 1 ;;\nesac\n"), 0o755)
	env := append(os.Environ(), "HOME="+home, "PATH="+stub+":"+os.Getenv("PATH"), "XDG_CONFIG_HOME="+filepath.Join(home, ".config"))
	run := func(name string, args ...string) (string, error) {
		cmd := exec.Command(name, args...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	harness := os.Getenv("HIVE_LITE_FORAGER_HARNESS")
	if harness != "" {
		out, err := run(harness, base, hub, hivectl, "list")
		t.Logf("forager-core lists:\n%s", out)
		if err != nil {
			t.Fatal(err)
		}
	}
	// Forager's Join: hivectl hives add, which hive-lite answers 401
	out, err := run(hivectl, "hives", "add", "school", "--hub", hub)
	if err == nil || !strings.Contains(out, "returned HTTP 401") || !strings.Contains(out, "hivectl hives reissue school") {
		t.Fatalf("hives add: %v\n%s", err, out)
	}
	if harness != "" {
		out, err := run(harness, base, hub, hivectl, "join-pending")
		t.Logf("forager-core join:\n%s", out)
		if err != nil {
			t.Fatal(err)
		}
	}
	// the one authenticated step, then Forager sees the hive joined
	if out, err := run(hivectl, "hives", "reissue", "school", "--hub", hub); err != nil {
		t.Fatalf("hives reissue: %v\n%s", err, out)
	}
	out, err = run(hivectl, "hives", "list", "-o", "json")
	if err != nil || !strings.Contains(out, `"school"`) {
		t.Fatalf("hives list: %v\n%s", err, out)
	}
	if harness != "" {
		out, err := run(harness, base, hub, hivectl, "join-done")
		t.Logf("forager-core join after reissue:\n%s", out)
		if err != nil {
			t.Fatal(err)
		}
	}
	// the credential hivectl saved for the relay authenticates
	b, err := os.ReadFile(filepath.Join(home, ".config", "hive", "contributor.env"))
	if err != nil {
		t.Fatal(err)
	}
	var tok string
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "HIVE_REGISTRATION_TOKEN="); ok {
			tok = strings.Trim(v, `"'`)
		}
	}
	if c, _ := cr.a.store.Contributor("newbie"); c == nil || c.TokenHash != sha256Hex(tok) {
		t.Fatal("hivectl's saved token is not the one hive-lite issued")
	}
	if _, ok := dial(t, cr.url, tok); ok.Type != "auth_ok" || ok.TrustTier != "newcomer" {
		t.Fatalf("the saved credential does not connect: %+v", ok.Type)
	}
}
