package main

// Contributors (opt-in, [contribute] enabled = true): hive-lite serves the
// full hive's external-contributor ("clanker") queue, protocol 1.4, so an
// existing contributor relay (ghcr.io/hivecommons/hive-contributor,
// bin/contributor-relay.js) works against it unchanged. Contributors take
// the same ready work hive-lite's own workers take; their PRs go through the
// same reviewer and merge gate. Trust tiers are the full hive's: they set
// the task token's permissions and the rate limits, never the review.
//
// This file: tiers, the contributor store, the HTTP endpoints and the CLI.
// contribute_ws.go: the WebSocket protocol, leases and PR adoption.

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const contributeSchema = `
CREATE TABLE IF NOT EXISTS invites (
    code_hash TEXT PRIMARY KEY,               -- sha256 hex of the code; the code itself is shown once
    login TEXT NOT NULL COLLATE NOCASE,       -- the one login it registers
    tier TEXT NOT NULL DEFAULT '',            -- '' keeps an existing contributor's tier (newcomer if new)
    expires INTEGER NOT NULL,
    used INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS contributors (
    id TEXT PRIMARY KEY,
    login TEXT NOT NULL UNIQUE COLLATE NOCASE,
    token_hash TEXT NOT NULL,                 -- sha256 hex of the registration token, as the full hive keeps it
    tier TEXT NOT NULL DEFAULT 'newcomer',
    history TEXT NOT NULL DEFAULT '[]',       -- JSON tier changes
    completed INTEGER NOT NULL DEFAULT 0,
    completed_pr INTEGER NOT NULL DEFAULT 0,  -- verified PRs: what promotes a newcomer
    failed INTEGER NOT NULL DEFAULT 0,
    registered_at INTEGER NOT NULL,
    last_active INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS contrib_tasks (    -- one row per assignment: rate limits, leases, credit
    task_id TEXT PRIMARY KEY,
    task_gen INTEGER NOT NULL,
    contributor TEXT NOT NULL,
    bead TEXT NOT NULL,
    kind TEXT NOT NULL,                       -- issue | fix-pr
    assigned_at INTEGER NOT NULL,
    progress_at INTEGER NOT NULL,
    state TEXT NOT NULL DEFAULT 'leased',     -- leased | done | failed | declined | expired | revoked
    pr INTEGER NOT NULL DEFAULT 0,
    conflict_head TEXT NOT NULL DEFAULT ''    -- a conflict round's head, until the author pushes and the round is counted
);
CREATE INDEX IF NOT EXISTS idx_contrib_tasks_bead ON contrib_tasks(bead, state);
CREATE TABLE IF NOT EXISTS contrib_prs (      -- a contributor's PR adopted into a bead
    bead TEXT PRIMARY KEY,
    contributor TEXT NOT NULL,
    login TEXT NOT NULL,
    pr INTEGER NOT NULL,
    adopted INTEGER NOT NULL DEFAULT 0        -- 1: hive-lite continues it in its own PR
);
`

// tier is what a trust tier allows: the task token's permissions (as
// advertised on auth_ok and as minted) and the assignment limits.
type tier struct {
	perms               []string          // auth_ok form, e.g. "issues:write"
	token               map[string]string // installation-token permissions
	hour, day, parallel int
	comment             bool // its claim is posted on the issue
}

var tiers = map[string]tier{
	"newcomer":    {[]string{"issues:write"}, map[string]string{"issues": "write", "metadata": "read"}, 3, 10, 1, false},
	"contributor": {[]string{"issues:write", "contents:write", "pulls:write"}, map[string]string{"issues": "write", "contents": "write", "pull_requests": "write", "metadata": "read"}, 10, 50, 2, true},
	"trusted":     {[]string{"issues:write", "contents:write", "pulls:write", "checks:read"}, map[string]string{"issues": "write", "contents": "write", "pull_requests": "write", "checks": "read", "metadata": "read"}, 30, 200, 5, true},
	"advisor":     {[]string{"metadata:read", "pulls:read"}, map[string]string{"metadata": "read", "pull_requests": "read"}, 0, 0, 0, false},
}

func init() { tiers["merger"] = tiers["trusted"] }

// promoteAt: verified PRs that make a newcomer a contributor (the full
// hive's contributorAutoPromoteAt). Trusted and above are an operator's call.
const promoteAt = 5

type Contributor struct {
	ID, Login, TokenHash, Tier string
	History                    []TierChange
	Completed, CompletedPR     int
	Failed                     int
	RegisteredAt, LastActive   int64
}

type TierChange struct {
	From   string `json:"from"`
	To     string `json:"to"`
	At     string `json:"at"`
	Reason string `json:"reason,omitempty"`
}

func sha256Hex(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

const contribCols = `id, login, token_hash, tier, history, completed, completed_pr, failed, registered_at, last_active`

func scanContributor(r interface{ Scan(...any) error }) (*Contributor, error) {
	c := &Contributor{}
	var hist string
	if err := r.Scan(&c.ID, &c.Login, &c.TokenHash, &c.Tier, &hist, &c.Completed, &c.CompletedPR, &c.Failed, &c.RegisteredAt, &c.LastActive); err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(hist), &c.History)
	return c, nil
}

func (s *Store) ContributorByToken(token string) (*Contributor, error) {
	hash := sha256Hex(token)
	c, err := scanContributor(s.db.QueryRow(`SELECT `+contribCols+` FROM contributors WHERE token_hash = ?`, hash))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err == nil && subtle.ConstantTimeCompare([]byte(c.TokenHash), []byte(hash)) != 1 {
		return nil, nil
	}
	return c, err
}

// Invite makes a single-use code that registers (or re-keys) one login at
// a tier ("" keeps an existing contributor's tier). Only its hash is kept.
func (s *Store) Invite(login, tier string, ttl time.Duration) (string, error) {
	if tier != "" {
		if _, ok := tiers[tier]; !ok {
			return "", fmt.Errorf("unknown tier %q", tier)
		}
	}
	code := strings.ToUpper(randomHex(4) + "-" + randomHex(4) + "-" + randomHex(4))
	_, err := s.db.Exec(`INSERT INTO invites (code_hash, login, tier, expires) VALUES (?, ?, ?, ?)`,
		sha256Hex(code), login, tier, time.Now().Add(ttl).Unix())
	return code, err
}

// RedeemInvite uses a code for its login, once, before it expires, and
// returns its tier.
func (s *Store) RedeemInvite(code, login string) (string, error) {
	h := sha256Hex(strings.ToUpper(strings.TrimSpace(code)))
	res, err := s.db.Exec(`UPDATE invites SET used = 1 WHERE code_hash = ? AND used = 0 AND expires > ? AND login = ? COLLATE NOCASE`,
		h, time.Now().Unix(), login)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return "", errors.New("invalid invite")
	}
	var tier string
	err = s.db.QueryRow(`SELECT tier FROM invites WHERE code_hash = ?`, h).Scan(&tier)
	return tier, err
}

func (s *Store) Contributor(idOrLogin string) (*Contributor, error) {
	c, err := scanContributor(s.db.QueryRow(`SELECT `+contribCols+` FROM contributors WHERE id = ? OR login = ?`, idOrLogin, idOrLogin))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return c, err
}

func (s *Store) Contributors() ([]*Contributor, error) {
	rows, err := s.db.Query(`SELECT ` + contribCols + ` FROM contributors ORDER BY login`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Contributor
	for rows.Next() {
		c, err := scanContributor(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) SaveContributor(c *Contributor) error {
	hist, _ := json.Marshal(c.History)
	if c.History == nil {
		hist = []byte("[]")
	}
	_, err := s.db.Exec(`INSERT INTO contributors (`+contribCols+`) VALUES (?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET login=excluded.login, token_hash=excluded.token_hash, tier=excluded.tier, history=excluded.history,
		completed=excluded.completed, completed_pr=excluded.completed_pr, failed=excluded.failed, last_active=excluded.last_active`,
		c.ID, c.Login, c.TokenHash, c.Tier, string(hist), c.Completed, c.CompletedPR, c.Failed, c.RegisteredAt, c.LastActive)
	return err
}

// setTier records a tier change in the contributor's history.
func (c *Contributor) setTier(to, reason string) {
	if c.Tier == to {
		return
	}
	c.History = append(c.History, TierChange{From: c.Tier, To: to, At: time.Now().UTC().Format(time.RFC3339), Reason: reason})
	if len(c.History) > 50 {
		c.History = c.History[len(c.History)-50:]
	}
	c.Tier = to
}

// TasksSince counts a contributor's assignments since t (rate limits), and
// those still leased (the concurrent limit).
func (s *Store) TasksSince(contributor string, t time.Time) (n, open int) {
	_ = s.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(state = 'leased'), 0) FROM contrib_tasks WHERE contributor = ? AND assigned_at >= ?`,
		contributor, t.Unix()).Scan(&n, &open)
	return n, open
}

// Leased: a contributor holds the bead; hive-lite's own agents keep off it.
func (s *Store) Leased(bead string) bool {
	var n int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM contrib_tasks WHERE bead = ? AND state = 'leased'`, bead).Scan(&n)
	return n > 0
}

// ConflictPushed says, once, that the author moved PR pr on from the head
// their last task, a conflict round, was for. A declined, failed or expired
// round that pushed nothing leaves the head as it was and never counts.
func (s *Store) ConflictPushed(bead string, pr int, head string) bool {
	if _, _, n, adopted, ok := s.ContribPR(bead); !ok || adopted || n != pr {
		return false // hive-lite's own branch: its worker counts what it pushes
	}
	res, err := s.db.Exec(`UPDATE contrib_tasks SET conflict_head = ''
		WHERE rowid = (SELECT MAX(rowid) FROM contrib_tasks WHERE bead = ?) AND conflict_head NOT IN ('', ?)`, bead, head)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

// ConflictUnpushed counts the conflict rounds at this head that the author of
// PR pr ended (failed, declined, done or expired) without a push. An adopted PR
// has none: hive-lite's worker takes it on, perhaps at the same head.
func (s *Store) ConflictUnpushed(bead string, pr int, head string) (n int) {
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM contrib_tasks t JOIN contrib_prs p ON p.bead = t.bead
		WHERE t.bead = ? AND p.pr = ? AND p.adopted = 0 AND t.conflict_head = ? AND t.state <> 'leased'`, bead, pr, head).Scan(&n)
	return n
}

// ForgetConflicts drops a bead's unpushed conflict rounds: a person re-opened it.
func (s *Store) ForgetConflicts(bead string) {
	_, _ = s.db.Exec(`UPDATE contrib_tasks SET conflict_head = '' WHERE bead = ?`, bead)
}

func (s *Store) ContribPR(bead string) (contributor, login string, pr int, adopted bool, ok bool) {
	err := s.db.QueryRow(`SELECT contributor, login, pr, adopted FROM contrib_prs WHERE bead = ?`, bead).Scan(&contributor, &login, &pr, &adopted)
	return contributor, login, pr, adopted, err == nil
}

// ---- trust check ----

// mayTake says whether a contributor may take another task now, and why not.
func mayTake(s *Store, c *Contributor) (bool, string) {
	t, ok := tiers[c.Tier]
	if !ok || t.parallel == 0 {
		return false, "tier_not_eligible"
	}
	hour, open := s.TasksSince(c.ID, time.Now().Add(-time.Hour))
	day, _ := s.TasksSince(c.ID, time.Now().Add(-24*time.Hour))
	switch {
	case open >= t.parallel:
		return false, "concurrency_limit"
	case hour >= t.hour, day >= t.day:
		return false, "rate_limited"
	}
	return true, ""
}

// ---- HTTP ----

func (h *ContributeHub) routes(m *http.ServeMux) {
	m.HandleFunc("POST /api/contribute/register", h.register)
	m.HandleFunc("GET /api/contribute/status", h.statusEndpoint)
	m.HandleFunc("GET /api/contribute/ws", h.serveWS)
}

// register makes a login a newcomer and shows its registration token once
// (only the hash is kept). Unlike the full hive, which takes the login on
// faith, it needs that login's own GitHub token as the bearer: otherwise
// anyone could register as anyone and be handed an App token. Relays never
// call this; imported contributors keep their tokens.
func (h *ContributeHub) register(w http.ResponseWriter, r *http.Request) {
	var in struct {
		GitHubUsername string `json:"github_username"`
		Invite         string `json:"invite"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in); err != nil || !loginRE.MatchString(in.GitHubUsername) {
		http.Error(w, `{"error":"github_username is required"}`, http.StatusBadRequest)
		return
	}
	existing, _ := h.store.Contributor(in.GitHubUsername)
	if in.Invite != "" {
		// the operator vouched for this login with a single-use code
		tier, err := h.store.RedeemInvite(in.Invite, in.GitHubUsername)
		if err != nil {
			// codes are per spoke: a reef code sent to school was the first
			// real failure (2026-12-19)
			http.Error(w, fmt.Sprintf(`{"error":"that invite is not valid at %s for this login (unknown here, used, expired, or for another login). Invites are per spoke: use the code made for %s"}`, cmp.Or(h.cfg.Contribute.HiveName, "this spoke"), cmp.Or(h.cfg.Contribute.HiveName, "this spoke")), http.StatusForbidden)
			return
		}
		h.issue(w, in.GitHubUsername, tier, existing)
		return
	}
	bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || bearer == "" {
		http.Error(w, `{"error":"send an invite code from the operator, or your GitHub token as Authorization: Bearer <token> (it proves the login is yours)"}`, http.StatusUnauthorized)
		return
	}
	if login, err := h.githubLogin(r.Context(), bearer); err != nil || !strings.EqualFold(login, in.GitHubUsername) {
		http.Error(w, `{"error":"that GitHub token is not github_username's"}`, http.StatusForbidden)
		return
	}
	if existing != nil {
		http.Error(w, `{"error":"already registered: use the registration token you were given, or ask the operator for an invite to re-key"}`, http.StatusConflict)
		return
	}
	h.issue(w, in.GitHubUsername, "", nil)
}

// issue makes (or re-keys) a contributor and shows its registration token
// once; only the hash is kept.
func (h *ContributeHub) issue(w http.ResponseWriter, login, tier string, existing *Contributor) {
	token := "hrt_" + randomHex(24)
	c := existing
	if c == nil {
		c = &Contributor{ID: "c_" + randomHex(8), Login: login, Tier: "newcomer", RegisteredAt: time.Now().Unix()}
	}
	c.TokenHash = sha256Hex(token)
	if tier != "" {
		c.Tier = tier
	}
	if err := h.store.SaveContributor(c); err != nil {
		http.Error(w, `{"error":"store"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"contributor_id": c.ID, "registration_token": token,
		"message": "Registered as " + c.Tier + ". Keep the token: it is shown once."})
}

// githubLogin is the login a GitHub token belongs to. The token is used
// for this one call and not kept.
func (h *ContributeHub) githubLogin(ctx context.Context, token string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", h.cfg.Forge.BaseURL+"/user", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("github: HTTP %d", resp.StatusCode)
	}
	var u struct {
		Login string `json:"login"`
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&u)
	return u.Login, err
}

// statusEndpoint is what an idle relay polls.
func (h *ContributeHub) statusEndpoint(w http.ResponseWriter, r *http.Request) {
	all, _ := h.store.Contributors()
	h.mu.Lock()
	active := len(h.sessions)
	h.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"actionable_items": len(h.offerable()), "candidate_items": 0, "umbrella_items": 0, "human_only_items": 0,
		"active_contributors": active, "total_registered": len(all),
	})
}

// ---- CLI: hive-lite contributors list | set-tier <login> <tier> | import <dir> ----

// registerURL is where an invited agent registers: [contribute] public_url,
// or a placeholder when the operator has not set it.
func registerURL(c *Config) string {
	return strings.TrimRight(cmp.Or(c.Contribute.PublicURL, "<public_url>"), "/") + "/api/contribute/register"
}

func cmdContributors(cfgPath string, args []string) error {
	a, err := open(cfgPath, false)
	if err != nil {
		return err
	}
	defer a.store.Close()
	if len(args) == 0 {
		args = []string{"list"}
	}
	switch args[0] {
	case "list":
		cs, err := a.store.Contributors()
		if err != nil {
			return err
		}
		fmt.Printf("%-24s %-12s %5s %5s %5s  %s\n", "LOGIN", "TIER", "DONE", "PRS", "FAIL", "LAST ACTIVE")
		for _, c := range cs {
			last := "-"
			if c.LastActive > 0 {
				last = time.Unix(c.LastActive, 0).UTC().Format(time.RFC3339)
			}
			fmt.Printf("%-24s %-12s %5d %5d %5d  %s\n", c.Login, c.Tier, c.Completed, c.CompletedPR, c.Failed, last)
		}
		return nil
	case "invite":
		if len(args) < 2 {
			return errors.New("usage: contributors invite <github-login> [newcomer|contributor|trusted|merger|advisor]")
		}
		tier := ""
		if len(args) > 2 {
			tier = args[2]
		}
		code, err := a.store.Invite(args[1], tier, 24*time.Hour)
		if err != nil {
			return err
		}
		fmt.Printf("Invite for %s (single use, 24 h, tier %s):\n\n    %s\n\nThe agent registers with:\n    curl -sS -X POST %s -H 'Content-Type: application/json' \\\n      -d '{\"github_username\":\"%s\",\"invite\":\"%s\"}'\n",
			args[1], cmp.Or(tier, "kept or newcomer"), code, registerURL(a.cfg), args[1], code)
		return nil
	case "set-tier":
		if len(args) != 3 {
			return errors.New("usage: contributors set-tier <login> <newcomer|contributor|trusted|merger|advisor|revoked>")
		}
		if _, ok := tiers[args[2]]; !ok && args[2] != "revoked" {
			return fmt.Errorf("unknown tier %q", args[2])
		}
		c, err := a.store.Contributor(args[1])
		if err != nil || c == nil {
			return fmt.Errorf("no contributor %q", args[1])
		}
		c.setTier(args[2], "operator")
		return a.store.SaveContributor(c)
	case "import":
		if len(args) != 2 {
			return errors.New("usage: contributors import <dir of the full hive's contributor profile JSON files>")
		}
		n, err := importProfiles(a.store, args[1])
		fmt.Printf("imported %d contributors\n", n)
		return err
	}
	return fmt.Errorf("unknown contributors command %q", args[0])
}

// importProfiles reads the full hive's ContributorProfile files
// (<data>/contributors/*.json) once. The token hash is kept, so a relay
// registered there authenticates here with the same token; tier, history
// and counts carry over. An existing contributor is left as it is.
func importProfiles(s *Store, dir string) (int, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return 0, err
	}
	sort.Strings(files)
	n := 0
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return n, err
		}
		var p struct {
			GitHubUsername    string       `json:"github_username"`
			ContributorID     string       `json:"contributor_id"`
			RegistrationToken string       `json:"registration_token"`
			TrustTier         string       `json:"trust_tier"`
			TierHistory       []TierChange `json:"tier_history"`
			TasksCompleted    int          `json:"total_tasks_completed"`
			TasksWithPR       int          `json:"total_tasks_completed_with_pr"`
			TasksFailed       int          `json:"total_tasks_failed"`
			RegisteredAt      string       `json:"registered_at"`
		}
		if json.Unmarshal(b, &p) != nil || p.GitHubUsername == "" || p.ContributorID == "" || len(p.RegistrationToken) != 64 {
			continue // not a profile, or no hashed token to carry over
		}
		if c, _ := s.Contributor(p.GitHubUsername); c != nil {
			continue
		}
		if c, _ := s.Contributor(p.ContributorID); c != nil {
			continue
		}
		t := strings.ToLower(p.TrustTier)
		if _, ok := tiers[t]; !ok && t != "revoked" {
			t = "newcomer"
		}
		reg := time.Now().Unix()
		if ts, err := time.Parse(time.RFC3339, p.RegisteredAt); err == nil {
			reg = ts.Unix()
		}
		c := &Contributor{ID: p.ContributorID, Login: p.GitHubUsername, TokenHash: strings.ToLower(p.RegistrationToken), Tier: t,
			History: p.TierHistory, Completed: p.TasksCompleted, CompletedPR: p.TasksWithPR, Failed: p.TasksFailed, RegisteredAt: reg}
		if err := s.SaveContributor(c); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}
