package main

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Stages of the fixed state machine (spec §6).
const (
	StActionable = "010-actionable"
	StClaimed    = "020-claimed"
	StPROpen     = "030-pr-open"
	StFixing     = "040-fixing"
	StNeedsHuman = "045-needs-human"
	StWaiting    = "046-waiting"
	StMergeReady = "050-merge-ready"
	StMerged     = "060-merged"
	StClosed     = "070-closed" // the decider closed the issue (done, obsolete, not wanted)
)

// The spec schema, plus the internal tracking columns that keep hive-lite's
// bookkeeping off the forge (no claim labels, markers or status comments).
const schema = `
PRAGMA journal_mode = WAL;
PRAGMA foreign_keys = ON;
PRAGMA busy_timeout = 5000;

CREATE TABLE IF NOT EXISTS beads (
    id TEXT PRIMARY KEY,
    external_ref TEXT NOT NULL UNIQUE,
    title TEXT NOT NULL,
    stage TEXT NOT NULL CHECK(stage IN (
        '010-actionable', '020-claimed', '030-pr-open',
        '040-fixing', '045-needs-human', '046-waiting', '050-merge-ready', '060-merged', '070-closed'
    )),
    owner_role TEXT CHECK(owner_role IN ('worker', 'reviewer', 'decider') OR owner_role IS NULL),
    lease_expires_at INTEGER,
    pr_number INTEGER,
    retries INTEGER NOT NULL DEFAULT 0,
    updated_at INTEGER NOT NULL,
    -- internal tracking (hive-lite additions)
    repo TEXT NOT NULL,
    issue INTEGER NOT NULL,
    head_sha TEXT NOT NULL DEFAULT '',
    review_sha TEXT NOT NULL DEFAULT '',
    verdict TEXT NOT NULL DEFAULT '',
    verdict_body TEXT NOT NULL DEFAULT '',
    ci_handled_sha TEXT NOT NULL DEFAULT '',
    human_review_id INTEGER NOT NULL DEFAULT 0,
    author_agent TEXT NOT NULL DEFAULT '',
    backoff_until INTEGER NOT NULL DEFAULT 0,
    last_error TEXT NOT NULL DEFAULT '',
    escalated INTEGER NOT NULL DEFAULT 0,
    posted_review_sha TEXT NOT NULL DEFAULT '',
    -- the decider: rulings made on the maintainer's behalf instead of parking
    decide_why TEXT NOT NULL DEFAULT '',        -- non-empty: a decision is wanted
    decisions INTEGER NOT NULL DEFAULT 0,       -- rulings made (capped)
    direction TEXT NOT NULL DEFAULT '',         -- the latest ruling, binding on the worker
    direction_pending INTEGER NOT NULL DEFAULT 0, -- an open PR still has to act on it
    stage_since INTEGER NOT NULL DEFAULT 0,         -- when the bead entered its stage
    plumb TEXT NOT NULL DEFAULT '',                 -- a CI run the decider asked for (RUN), as JSON
    runs_used INTEGER NOT NULL DEFAULT 0,           -- RUNs in the current failure streak
    runs_total INTEGER NOT NULL DEFAULT 0,          -- hard per-item RUN loop guard
    runs_last_spec TEXT NOT NULL DEFAULT '',        -- last RUN's normalized spec, for repeat detection
    wait_until INTEGER NOT NULL DEFAULT 0,          -- unix time a WAIT_UNTIL ruling wakes
    wait_then TEXT NOT NULL DEFAULT '',             -- what to check when wait_until arrives
    conflict_rounds INTEGER NOT NULL DEFAULT 0,     -- conflict rounds that count toward max_retries (Bead.ConflictRounds)
    conflict_unproven INTEGER NOT NULL DEFAULT 0,   -- those of them that pushed, with no head reported mergeable since
    conflict_total INTEGER NOT NULL DEFAULT 0,      -- every conflict round; only a merge or a person resets it
    merged_open_rounds INTEGER NOT NULL DEFAULT 0,  -- merged-and-still-open questions given a fresh ruling budget
    malformed_no_change INTEGER NOT NULL DEFAULT 0, -- a PR-description-shaped no-change report: 1 = corrective retry owed, 2 = retry used
    review_needs TEXT NOT NULL DEFAULT '',          -- what a REQUEST_CHANGES verdict waits for that no push supplies (reviewNeeds), as JSON
    directed_no_change_sha TEXT NOT NULL DEFAULT '', -- PR head where the worker made no change under a DIRECT; only a person resets it
    merge_wait TEXT NOT NULL DEFAULT '',            -- the upkeep of a PR that waits for the owner's merge (mergeWait), as JSON
    stuck_mark TEXT NOT NULL DEFAULT '',            -- the head whose stuck runs were cancelled (cancelMark) or that had its one re-run (rerunMark)
    done_probe TEXT NOT NULL DEFAULT '',            -- the check that tells that an escalated step is done (pendingProbe), as JSON
    owner_steps TEXT NOT NULL DEFAULT '',           -- steps only the owner can do that the PR declares (declaredStep), as JSON
    extra_ruling TEXT NOT NULL DEFAULT ''           -- the head whose quorum got a ruling past max_decisions, or extraDirected
);

CREATE TABLE IF NOT EXISTS runs (
    id TEXT PRIMARY KEY,
    bead_id TEXT NOT NULL REFERENCES beads(id) ON DELETE CASCADE,
    role TEXT NOT NULL CHECK(role IN ('worker', 'reviewer', 'decider')),
    agent_cli TEXT NOT NULL,
    started_at INTEGER NOT NULL,
    finished_at INTEGER,
    exit_code INTEGER,
    est_cost_usd REAL DEFAULT 0.0,
    status TEXT NOT NULL DEFAULT '',
    detail TEXT NOT NULL DEFAULT '',
    tokens_in INTEGER NOT NULL DEFAULT 0,
    tokens_out INTEGER NOT NULL DEFAULT 0,
    tokens_cache_read INTEGER NOT NULL DEFAULT 0,
    tokens_cache_write INTEGER NOT NULL DEFAULT 0,
    posted TEXT NOT NULL DEFAULT ''  -- the full text of the ruling the run made (GitHub shows only the latest, in short)
);

-- What a run's sandbox used (footprint.go); no row when nothing was sampled.
CREATE TABLE IF NOT EXISTS run_footprints (
    run_id TEXT PRIMARY KEY REFERENCES runs(id) ON DELETE CASCADE,
    peak_rss_mib REAL NOT NULL,
    median_rss_mib REAL NOT NULL,
    cpu_sec REAL NOT NULL,           -- 0: not measured
    peak_cpu_pct REAL NOT NULL,      -- of one core
    samples INTEGER NOT NULL,
    wall_sec REAL NOT NULL           -- between the first and the last sample
);

CREATE TABLE IF NOT EXISTS audit_log (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    ts INTEGER NOT NULL,
    run_id TEXT REFERENCES runs(id),
    method TEXT NOT NULL,
    path TEXT NOT NULL,
    repo TEXT NOT NULL,
    decision TEXT NOT NULL CHECK(decision IN ('ALLOW', 'DENY')),
    reason TEXT NOT NULL
);

-- The tuner (tune.go): each change of the limit, and each hour measured.
CREATE TABLE IF NOT EXISTS tune_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    at INTEGER NOT NULL,
    target INTEGER NOT NULL,         -- the limit being measured
    slots INTEGER NOT NULL,          -- the limit applied: lower under host pressure
    why TEXT NOT NULL
);
-- PR caps the CI tuner holds below the configured ones (tune_ci.go).
CREATE TABLE IF NOT EXISTS tune_caps (
    repo TEXT PRIMARY KEY,
    cap INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS tune_samples (
    at INTEGER NOT NULL,             -- the end of the hour
    slots INTEGER NOT NULL,
    busy REAL NOT NULL,              -- share of ticks with work waiting for a slot
    running REAL NOT NULL,           -- mean agents running
    done REAL NOT NULL,              -- worker runs that succeeded, per hour
    merged REAL NOT NULL,            -- items merged, per hour
    io REAL NOT NULL                 -- mean disk pressure, percent
);

-- A person's stop on one class of write (merge, close, or all); only a
-- person lifts it, so a restart never does.
CREATE TABLE IF NOT EXISTS pauses (
    action TEXT PRIMARY KEY CHECK(action IN ('merge', 'close', 'all')),
    why TEXT NOT NULL,
    at INTEGER NOT NULL
);

-- Intake (intake.go). triage: one verdict per issue, kept until the issue
-- changes. findings: what scans filed, by a stable fingerprint, so a finding
-- is filed once. scanned: when each repo was last scanned.
CREATE TABLE IF NOT EXISTS triage (
    id TEXT PRIMARY KEY,
    repo TEXT NOT NULL,
    issue INTEGER NOT NULL,
    updated TEXT NOT NULL,
    verdict TEXT NOT NULL,
    why TEXT NOT NULL DEFAULT '',
    at INTEGER NOT NULL,
    category TEXT NOT NULL DEFAULT '', -- a CLOSE's reason: a done, b duplicate, c obsolete, d unactionable, e low value
    owner_step TEXT NOT NULL DEFAULT '' -- a step only the owner can do that the issue's change needs (ownerStep), as JSON
);
CREATE TABLE IF NOT EXISTS findings (
    repo TEXT NOT NULL,
    fp TEXT NOT NULL,
    issue INTEGER NOT NULL DEFAULT 0,
    at INTEGER NOT NULL,
    PRIMARY KEY (repo, fp)
);
CREATE TABLE IF NOT EXISTS comment_marks (
    repo TEXT NOT NULL,
    issue INTEGER NOT NULL,
    marker TEXT NOT NULL,            -- the hidden marker the comment carries
    comment_id INTEGER NOT NULL DEFAULT 0,
    at INTEGER NOT NULL DEFAULT 0,   -- unix time of the last create or edit
    key TEXT NOT NULL DEFAULT '',    -- what the comment is about (an escalation's who and reason)
    PRIMARY KEY (repo, issue, marker)
);
CREATE TABLE IF NOT EXISTS cooling (
    agent TEXT PRIMARY KEY,
    until INTEGER NOT NULL           -- unix time the agent's usage limit ends
);
CREATE TABLE IF NOT EXISTS scanned (
    repo TEXT PRIMARY KEY,
    at INTEGER NOT NULL,
    filed INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS follow_ups (
    repo TEXT NOT NULL,
    fp TEXT NOT NULL,
    issue INTEGER NOT NULL DEFAULT 0,
    source_repo TEXT NOT NULL DEFAULT '',
    source_issue INTEGER NOT NULL DEFAULT 0,
    at INTEGER NOT NULL,
    PRIMARY KEY (repo, fp)
);
CREATE TABLE IF NOT EXISTS approvals (
    bead_id TEXT NOT NULL,
    sha TEXT NOT NULL,               -- the PR head the approval is for
    agent TEXT NOT NULL,             -- a reviewer agent, or "decider" for a MERGE ruling
    family TEXT NOT NULL DEFAULT '', -- the reviewer's model family ('' for the decider)
    at INTEGER NOT NULL,
    PRIMARY KEY (bead_id, sha, agent)
);

CREATE INDEX IF NOT EXISTS idx_beads_stage ON beads(stage);
CREATE INDEX IF NOT EXISTS idx_runs_bead ON runs(bead_id);
CREATE INDEX IF NOT EXISTS idx_audit_ts ON audit_log(ts);
`

type Store struct{ db *sql.DB }

type Bead struct {
	ID, Ref, Title, Stage, OwnerRole string
	Lease                            int64
	PR                               int
	Retries                          int
	Updated                          int64
	Repo                             string
	Issue                            int
	HeadSHA, ReviewSHA               string
	Verdict, VerdictBody             string
	CIHandledSHA                     string
	HumanReviewID                    int64
	AuthorAgent                      string
	BackoffUntil                     int64
	LastError                        string
	Escalated                        bool
	PostedReviewSHA                  string
	DecideWhy, Direction             string
	Decisions                        int
	DirectionPending                 bool
	Plumb                            string // a CI run the decider asked for (RUN), as JSON
	RunsUsed                         int    // RUNs in the current failure streak; they use no ruling
	RunsTotal                        int    // every RUN ruling started; never reset
	RunsLastSpec                     string // last RUN spec, for detecting consecutive repeats
	WaitUntil                        int64  // unix time a WAIT_UNTIL ruling wakes
	WaitThen                         string // what to check when wait_until arrives
	ConflictRounds                   int    // conflict rounds that failed, or that pushed with no head reported mergeable since (proveConflicts); never zeroed by the merge gate or a ruling
	ConflictUnproven                 int    // the pushed rounds in ConflictRounds: a mergeable head forgives them
	ConflictTotal                    int    // every conflict round, forgiven or not; only a merge or a person resets it
	MergedOpenRounds                 int    // merged-and-open questions that got a fresh ruling budget
	MalformedNoChange                int    // malformed no-change report: 0 = none, 1 = one corrective retry owed, 2 = retry used
	ReviewNeeds                      string // reviewNeeds as JSON when Verdict is REQUEST_CHANGES and no push can satisfy it, else ""
	DirectedNoChangeSHA              string // PR head where the worker made no change under a DIRECT ruling (refuseDirect); only a person resets it
	OwnerSteps                       string // the owner steps the PR declares ([]declaredStep), as JSON
	StuckMark                        string // cancelMark or rerunMark of the last head that got one; unlike CIHandledSHA, a ruling or fix round does not overwrite it
	MergeWait                        string // mergeWait as JSON while the item waits only for the owner to merge its PR, else ""
	DoneProbe                        string // pendingProbe as JSON: what tells that the escalated step is done, else ""
	ExtraRuling                      string // PR head whose quorum approval got a ruling past max_decisions (extraRuling), or extraDirected
}

// countConflict counts a conflict round that pushed, or that ran and failed.
func (b *Bead) countConflict(pushed bool) {
	b.ConflictRounds++
	b.ConflictTotal++
	if pushed {
		b.ConflictUnproven++
	}
}

// proveConflicts forgives the pushed conflict rounds: GitHub reported a head
// mergeable since, so they resolved their conflict. Failed rounds still count.
func (b *Bead) proveConflicts() {
	b.ConflictRounds = max(0, b.ConflictRounds-b.ConflictUnproven)
	b.ConflictUnproven = 0
}

// resetConflicts gives a fresh conflict-round budget: the PR merged, or a
// person said go on.
func (b *Bead) resetConflicts() {
	b.ConflictRounds, b.ConflictUnproven, b.ConflictTotal = 0, 0, 0
}

// storePragmas are applied to every store connection. Tests add
// synchronous(OFF): a throwaway database need not fsync each commit, and on a
// busy disk those fsyncs were most of the suite's time.
var storePragmas = "?_pragma=busy_timeout(5000)"

func openStore(path string) (*Store, error) {
	db, err := sql.Open("sqlite", "file:"+path+storePragmas)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // one writer; WAL lets `hive-lite status` read alongside
	if _, err := db.Exec(schema); err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	if _, err := db.Exec(contributeSchema); err != nil {
		return nil, fmt.Errorf("store: contribute: %w", err)
	}
	if _, err := db.Exec(bundleSchema); err != nil {
		return nil, fmt.Errorf("store: bundles: %w", err)
	}
	if _, err := db.Exec(securitySchema); err != nil {
		return nil, fmt.Errorf("store: security scans: %w", err)
	}
	if err := migrate(db); err != nil {
		return nil, fmt.Errorf("store: migrate: %w", err)
	}
	// columns added to tables an earlier build created
	for _, c := range [][3]string{
		{"triage", "category", `TEXT NOT NULL DEFAULT ''`},
		{"triage", "owner_step", `TEXT NOT NULL DEFAULT ''`},
		{"contrib_tasks", "conflict_head", `TEXT NOT NULL DEFAULT ''`},
	} {
		var n int
		_ = db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, c[0], c[1]).Scan(&n)
		if n == 0 {
			if _, err := db.Exec(`ALTER TABLE ` + c[0] + ` ADD COLUMN ` + c[1] + ` ` + c[2]); err != nil {
				return nil, fmt.Errorf("store: add %s.%s: %w", c[0], c[1], err)
			}
		}
	}
	// beads from before stage_since: the last update is the best guess
	if _, err := db.Exec(`UPDATE beads SET stage_since = updated_at WHERE stage_since = 0`); err != nil {
		return nil, fmt.Errorf("store: backfill stage_since: %w", err)
	}
	return &Store{db}, nil
}

// migrate rebuilds beads and runs when an earlier build created them:
// SQLite cannot alter a CHECK constraint (new stage and role values) and
// rebuilding also adds any new columns. SQLite's documented 12-step
// procedure: foreign keys off, copy into a new table, drop, rename.
func migrate(db *sql.DB) error {
	var ddl string
	if err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE type='table' AND name='beads'`).Scan(&ddl); err != nil {
		return err
	}
	var runsDDL string
	_ = db.QueryRow(`SELECT sql FROM sqlite_master WHERE type='table' AND name='runs'`).Scan(&runsDDL)
	if strings.Contains(ddl, "extra_ruling") && strings.Contains(ddl, "owner_steps") && strings.Contains(ddl, "done_probe") && strings.Contains(ddl, "merge_wait") && strings.Contains(ddl, "directed_no_change_sha") && strings.Contains(ddl, "stuck_mark") && strings.Contains(ddl, "review_needs") && strings.Contains(ddl, "malformed_no_change") && strings.Contains(ddl, "merged_open_rounds") && strings.Contains(ddl, "conflict_rounds") && strings.Contains(ddl, "conflict_total") && strings.Contains(ddl, "runs_total") && strings.Contains(ddl, "runs_last_spec") && strings.Contains(ddl, "'046-waiting'") && strings.Contains(ddl, "'decider'") && strings.Contains(runsDDL, "posted") {
		return nil
	}
	if _, err := db.Exec(`PRAGMA foreign_keys = OFF`); err != nil {
		return err
	}
	defer db.Exec(`PRAGMA foreign_keys = ON`)
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, t := range []string{"beads", "runs"} {
		i := strings.Index(schema, "CREATE TABLE IF NOT EXISTS "+t+" (")
		j := i + strings.Index(schema[i:], "\n);") + 3
		newDDL := strings.Replace(schema[i:j], "IF NOT EXISTS "+t+" ", t+"_new ", 1)
		if _, err := tx.Exec(newDDL); err != nil {
			return fmt.Errorf("%s: %w", t, err)
		}
		cols, err := columns(tx, t)
		if err != nil {
			return err
		}
		keep, err := columns(tx, t+"_new")
		if err != nil {
			return err
		}
		var common []string
		for _, c := range cols {
			if slices.Contains(keep, c) {
				common = append(common, c)
			}
		}
		list := strings.Join(common, ", ")
		for _, q := range []string{
			`INSERT INTO ` + t + `_new (` + list + `) SELECT ` + list + ` FROM ` + t,
			`DROP TABLE ` + t,
			`ALTER TABLE ` + t + `_new RENAME TO ` + t,
		} {
			if _, err := tx.Exec(q); err != nil {
				return fmt.Errorf("%s: %w", t, err)
			}
		}
	}
	for _, q := range []string{
		`CREATE INDEX IF NOT EXISTS idx_beads_stage ON beads(stage)`,
		`CREATE INDEX IF NOT EXISTS idx_runs_bead ON runs(bead_id)`,
		`UPDATE beads SET runs_total = runs_used WHERE runs_total < runs_used`,
		`UPDATE beads SET conflict_total = conflict_rounds WHERE conflict_total < conflict_rounds`,
	} {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func columns(tx *sql.Tx, table string) ([]string, error) {
	rows, err := tx.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func (s *Store) Close() error { return s.db.Close() }

const beadCols = `id, external_ref, title, stage, COALESCE(owner_role,''), COALESCE(lease_expires_at,0), COALESCE(pr_number,0), retries, updated_at,
 repo, issue, head_sha, review_sha, verdict, verdict_body, ci_handled_sha, human_review_id, author_agent, backoff_until, last_error, escalated, posted_review_sha,
 decide_why, decisions, direction, direction_pending, plumb, runs_used, runs_total, runs_last_spec, wait_until, wait_then, merged_open_rounds, conflict_rounds, conflict_unproven, conflict_total, malformed_no_change, review_needs, directed_no_change_sha, stuck_mark, merge_wait, done_probe, owner_steps, extra_ruling`

func scanBead(r interface{ Scan(...any) error }) (*Bead, error) {
	b := &Bead{}
	err := r.Scan(&b.ID, &b.Ref, &b.Title, &b.Stage, &b.OwnerRole, &b.Lease, &b.PR, &b.Retries, &b.Updated,
		&b.Repo, &b.Issue, &b.HeadSHA, &b.ReviewSHA, &b.Verdict, &b.VerdictBody, &b.CIHandledSHA, &b.HumanReviewID,
		&b.AuthorAgent, &b.BackoffUntil, &b.LastError, &b.Escalated, &b.PostedReviewSHA,
		&b.DecideWhy, &b.Decisions, &b.Direction, &b.DirectionPending, &b.Plumb, &b.RunsUsed, &b.RunsTotal, &b.RunsLastSpec, &b.WaitUntil, &b.WaitThen, &b.MergedOpenRounds, &b.ConflictRounds, &b.ConflictUnproven, &b.ConflictTotal, &b.MalformedNoChange, &b.ReviewNeeds, &b.DirectedNoChangeSHA, &b.StuckMark, &b.MergeWait, &b.DoneProbe, &b.OwnerSteps, &b.ExtraRuling)
	return b, err
}

func beadID(repo string, issue int) string { return fmt.Sprintf("%s#%d", repo, issue) }

// Bead returns the bead or nil.
func (s *Store) Bead(id string) (*Bead, error) {
	b, err := scanBead(s.db.QueryRow(`SELECT `+beadCols+` FROM beads WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return b, err
}

// SetCooling records that an agent rests until t (a usage limit, or
// repeated backend failures), so a restart does not forget it.
func (s *Store) SetCooling(agent string, t time.Time) {
	_, _ = s.db.Exec(`INSERT INTO cooling (agent, until) VALUES (?, ?)
		ON CONFLICT(agent) DO UPDATE SET until = excluded.until`, agent, t.Unix())
}

// ClearCooling forgets an agent's cooldown.
func (s *Store) ClearCooling(agent string) {
	_, _ = s.db.Exec(`DELETE FROM cooling WHERE agent = ?`, agent)
}

// Cooling returns the agents still resting.
func (s *Store) Cooling() map[string]time.Time {
	out := map[string]time.Time{}
	rows, err := s.db.Query(`SELECT agent, until FROM cooling WHERE until > ?`, time.Now().Unix())
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var a string
		var u int64
		if rows.Scan(&a, &u) == nil {
			out[a] = time.Unix(u, 0)
		}
	}
	return out
}

// InStageFor is how long a bead has been in its current stage.
func (s *Store) InStageFor(id string) time.Duration {
	var at int64
	if err := s.db.QueryRow(`SELECT stage_since FROM beads WHERE id = ?`, id).Scan(&at); err != nil || at == 0 {
		return 0
	}
	return time.Since(time.Unix(at, 0))
}

// RestartStage starts the bead's time in its stage over, as if it had
// just entered it.
func (s *Store) RestartStage(id string) error {
	_, err := s.db.Exec(`UPDATE beads SET stage_since = ? WHERE id = ?`, time.Now().Unix(), id)
	return err
}

// StageSince maps each bead to when it entered its current stage.
func (s *Store) StageSince() (map[string]int64, error) {
	rows, err := s.db.Query(`SELECT id, stage_since FROM beads`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var id string
		var at int64
		if err := rows.Scan(&id, &at); err != nil {
			return nil, err
		}
		out[id] = at
	}
	return out, rows.Err()
}

func (s *Store) Beads(where string, args ...any) ([]*Bead, error) {
	q := `SELECT ` + beadCols + ` FROM beads`
	if where != "" {
		q += " WHERE " + where
	}
	rows, err := s.db.Query(q+" ORDER BY updated_at", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Bead
	for rows.Next() {
		b, err := scanBead(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// Ensure inserts a bead for an actionable issue (idempotent).
func (s *Store) Ensure(repo string, issue int, title, ref string) (*Bead, error) {
	id := beadID(repo, issue)
	if ref == "" {
		ref = id
	}
	now := time.Now().Unix()
	_, err := s.db.Exec(`INSERT INTO beads (id, external_ref, title, stage, updated_at, repo, issue, stage_since)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(id) DO UPDATE SET title = excluded.title`,
		id, ref, title, StActionable, now, repo, issue, now)
	if err != nil {
		return nil, err
	}
	return s.Bead(id)
}

// Save writes every mutable field of b.
func (s *Store) Save(b *Bead) error {
	b.Updated = time.Now().Unix()
	var role any
	if b.OwnerRole != "" {
		role = b.OwnerRole
	}
	// stage_since moves only when the stage changes (SET reads the old row)
	_, err := s.db.Exec(`UPDATE beads SET stage_since = CASE WHEN stage != ? THEN ? ELSE stage_since END, title=?, stage=?, owner_role=?, lease_expires_at=?, pr_number=?, retries=?, updated_at=?,
		head_sha=?, review_sha=?, verdict=?, verdict_body=?, ci_handled_sha=?, human_review_id=?, author_agent=?, backoff_until=?,
		last_error=?, escalated=?, posted_review_sha=?, decide_why=?, decisions=?, direction=?, direction_pending=?, plumb=?, runs_used=?, runs_total=?, runs_last_spec=?, wait_until=?, wait_then=?, merged_open_rounds=?, conflict_rounds=?, conflict_unproven=?, conflict_total=?, malformed_no_change=?, review_needs=?, directed_no_change_sha=?, stuck_mark=?, merge_wait=?, done_probe=?, owner_steps=?, extra_ruling=? WHERE id=?`,
		b.Stage, b.Updated, b.Title, b.Stage, role, nullZero(b.Lease), nullZero(int64(b.PR)), b.Retries, b.Updated,
		b.HeadSHA, b.ReviewSHA, b.Verdict, b.VerdictBody, b.CIHandledSHA, b.HumanReviewID, b.AuthorAgent, b.BackoffUntil,
		b.LastError, b.Escalated, b.PostedReviewSHA, b.DecideWhy, b.Decisions, b.Direction, b.DirectionPending, b.Plumb, b.RunsUsed, b.RunsTotal, b.RunsLastSpec, b.WaitUntil, b.WaitThen, b.MergedOpenRounds, b.ConflictRounds, b.ConflictUnproven, b.ConflictTotal, b.MalformedNoChange, b.ReviewNeeds, b.DirectedNoChangeSHA, b.StuckMark, b.MergeWait, b.DoneProbe, b.OwnerSteps, b.ExtraRuling, b.ID)
	return err
}

func nullZero(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}

// ClearLeases releases every claim: on start, nothing can be running. A
// bundle's companion stays claimed until the governor's first tick sees
// whether its lead has a PR.
func (s *Store) ClearLeases() error {
	_, err := s.db.Exec(`UPDATE beads SET owner_role = NULL, lease_expires_at = NULL,
		stage = CASE WHEN stage = ? AND id NOT IN (SELECT bead_id FROM bundles WHERE state = 'open' AND bead_id != lead) THEN ? ELSE stage END
		WHERE owner_role IS NOT NULL OR stage = ?`, StClaimed, StActionable, StClaimed)
	return err
}

type Run struct {
	ID, Bead, Role, Agent string
	Started, Finished     int64
	Exit                  int
	Cost                  float64
	Status, Detail        string
	TokIn, TokOut         int64
	TokCacheR, TokCacheW  int64
}

func (s *Store) StartRun(r *Run) error {
	r.Started = time.Now().Unix()
	_, err := s.db.Exec(`INSERT INTO runs (id, bead_id, role, agent_cli, started_at) VALUES (?, ?, ?, ?, ?)`,
		r.ID, r.Bead, r.Role, r.Agent, r.Started)
	return err
}

func (s *Store) FinishRun(r *Run) error {
	r.Finished = time.Now().Unix()
	_, err := s.db.Exec(`UPDATE runs SET finished_at=?, exit_code=?, est_cost_usd=?, status=?, detail=?,
		tokens_in=?, tokens_out=?, tokens_cache_read=?, tokens_cache_write=? WHERE id=?`,
		r.Finished, r.Exit, r.Cost, r.Status, trunc(r.Detail, 2000), r.TokIn, r.TokOut, r.TokCacheR, r.TokCacheW, r.ID)
	return err
}

func (s *Store) Runs(limit int) ([]Run, error) {
	rows, err := s.db.Query(`SELECT id, bead_id, role, agent_cli, started_at, COALESCE(finished_at,0), COALESCE(exit_code,0),
		COALESCE(est_cost_usd,0), status, detail FROM runs ORDER BY started_at DESC, rowid DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Run
	for rows.Next() {
		var r Run
		if err := rows.Scan(&r.ID, &r.Bead, &r.Role, &r.Agent, &r.Started, &r.Finished, &r.Exit, &r.Cost, &r.Status, &r.Detail); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SpendSince sums estimated cost of runs started since t.
func (s *Store) SpendSince(t time.Time) (float64, error) {
	var v float64
	err := s.db.QueryRow(`SELECT COALESCE(SUM(est_cost_usd),0) FROM runs WHERE started_at >= ?`, t.Unix()).Scan(&v)
	return v, err
}

func (s *Store) Audit(runID, method, path, repo, decision, reason string) {
	var rid any
	if runID != "" {
		rid = runID
	}
	_, _ = s.db.Exec(`INSERT INTO audit_log (ts, run_id, method, path, repo, decision, reason) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		time.Now().Unix(), rid, method, path, repo, decision, trunc(reason, 500))
}

type AuditRow struct {
	TS                                        int64
	Run, Method, Path, Repo, Decision, Reason string
}

func (s *Store) AuditTail(n int) ([]AuditRow, error) {
	rows, err := s.db.Query(`SELECT ts, COALESCE(run_id,''), method, path, repo, decision, reason FROM
		(SELECT * FROM audit_log ORDER BY id DESC LIMIT ?) ORDER BY id`, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditRow
	for rows.Next() {
		var a AuditRow
		if err := rows.Scan(&a.TS, &a.Run, &a.Method, &a.Path, &a.Repo, &a.Decision, &a.Reason); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func startOfDayUTC(t time.Time) time.Time {
	y, m, d := t.UTC().Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// StageCount is one row of the pipeline chart: how many beads sit in a stage,
// split by how long they have been there.
type StageCount struct {
	Stage  string   `json:"stage"`
	Moving int      `json:"moving"` // entered the stage less than staleAfter ago
	Stuck  int      `json:"stuck"`  // in the stage for staleAfter or longer
	Oldest int64    `json:"oldest"` // unix time the longest-waiting bead entered it
	Beads  []string `json:"stuck_beads,omitempty"`
}

// staleAfter is when a bead counts as stuck in a stage.
const staleAfter = 6 * time.Hour

// activeStages are the stages work moves through, in pipeline order. The
// terminal ones (merged, closed) are reported as counts over the last day.
var activeStages = []string{StActionable, StClaimed, StPROpen, StFixing, StMergeReady, StNeedsHuman}

// Pipeline counts beads per active stage, and the beads that reached a
// terminal stage since doneSince.
// Only the repos hive-lite works on count. Beads of other repos (held, or
// taken out of the config) are frozen where they were and would show as a
// clog that nothing will clear: held returns their open count per repo.
func (s *Store) Pipeline(now time.Time, doneSince time.Time, repos []string) (out []StageCount, done map[string]int, held map[string]int, err error) {
	rows, err := s.db.Query(`SELECT id, repo, stage, stage_since FROM beads WHERE issue != 0 ORDER BY stage_since`)
	if err != nil {
		return nil, nil, nil, err
	}
	defer rows.Close()
	worked := map[string]bool{}
	for _, r := range repos {
		worked[r] = true
	}
	held = map[string]int{}
	by := map[string]*StageCount{}
	out = make([]StageCount, len(activeStages))
	for i, st := range activeStages {
		out[i].Stage = st
		by[st] = &out[i]
	}
	done = map[string]int{}
	for rows.Next() {
		var id, repo, stage string
		var since int64
		if err := rows.Scan(&id, &repo, &stage, &since); err != nil {
			return nil, nil, nil, err
		}
		c, ok := by[stage]
		if !worked[repo] {
			if ok {
				held[repo]++
			}
			continue
		}
		if !ok {
			if stage != StWaiting && since >= doneSince.Unix() {
				done[stage]++
			}
			continue
		}
		if c.Oldest == 0 || since < c.Oldest {
			c.Oldest = since
		}
		if now.Sub(time.Unix(since, 0)) >= staleAfter {
			c.Stuck++
			if len(c.Beads) < 8 {
				c.Beads = append(c.Beads, id)
			}
		} else {
			c.Moving++
		}
	}
	return out, done, held, rows.Err()
}

// Pause stops one class of write ("merge", "close" or "all") until Resume.
func (s *Store) Pause(action, why string) error {
	_, err := s.db.Exec(`INSERT INTO pauses (action, why, at) VALUES (?, ?, ?)
		ON CONFLICT(action) DO UPDATE SET why = excluded.why, at = excluded.at`, action, why, time.Now().Unix())
	return err
}

func (s *Store) Resume(action string) error {
	_, err := s.db.Exec(`DELETE FROM pauses WHERE action = ?`, action)
	return err
}

// Paused says whether action is stopped, by its own pause or by "all". A
// pause that cannot be read counts as set: the stop fails safe.
func (s *Store) Paused(action string) bool {
	var n int
	if err := s.db.QueryRow(`SELECT count(*) FROM pauses WHERE action IN (?, 'all')`, action).Scan(&n); err != nil {
		return true
	}
	return n > 0
}

// Pauses lists the pauses in force, as "action: why".
func (s *Store) Pauses() []string {
	rows, err := s.db.Query(`SELECT action, why FROM pauses ORDER BY action`)
	if err != nil {
		return []string{"(pauses unreadable: every write is held)"}
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var a, w string
		if rows.Scan(&a, &w) == nil {
			out = append(out, a+": "+w)
		}
	}
	return out
}

// FollowUp returns the issue number already filed for (repo, fp), or 0.
func (s *Store) FollowUp(repo, fp string) int {
	n, _ := s.LookupFollowUp(repo, fp)
	return n
}

// LookupFollowUp is FollowUp for a caller that must tell "not filed" from "the
// store cannot say".
func (s *Store) LookupFollowUp(repo, fp string) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT issue FROM follow_ups WHERE repo = ? AND fp = ?`, strings.ToLower(repo), fp).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return n, err
}

// SetFollowUp records a filed follow-up issue so retries do not duplicate it.
func (s *Store) SetFollowUp(repo, fp string, issue int, srcRepo string, srcIssue int) error {
	_, err := s.db.Exec(`INSERT INTO follow_ups (repo, fp, issue, source_repo, source_issue, at) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(repo, fp) DO UPDATE SET issue = excluded.issue, source_repo = excluded.source_repo, source_issue = excluded.source_issue, at = excluded.at`,
		strings.ToLower(repo), fp, issue, srcRepo, srcIssue, time.Now().Unix())
	return err
}

// SecurityIssue: hive-lite filed the issue for a finding of a security review
// or scan. The rows of an advisory hold no number of an issue it filed.
func (s *Store) SecurityIssue(repo string, issue int) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM follow_ups WHERE repo = ? AND issue = ? AND (fp LIKE 'security-review:%:'||? OR fp LIKE 'security-review:%:'||?)`,
		strings.ToLower(repo), issue, kindIssue, kindReference).Scan(&n)
	return n > 0, err
}

// CommentMark is hive-lite's own marked comment on an item: the living status
// comment or the current escalation. Edits do not notify subscribers; a new
// comment notifies every one of them (tunaOS#4154 got nine in ten hours).
type CommentMark struct {
	ID  int64
	At  int64  // unix time of the last create or edit
	Key string // what it is about
}

func (s *Store) CommentMark(repo string, issue int, marker string) CommentMark {
	var m CommentMark
	if s == nil {
		return m
	}
	_ = s.db.QueryRow(`SELECT comment_id, at, key FROM comment_marks WHERE repo = ? AND issue = ? AND marker = ?`,
		strings.ToLower(repo), issue, marker).Scan(&m.ID, &m.At, &m.Key)
	return m
}

func (s *Store) SetCommentMark(repo string, issue int, marker string, m CommentMark) {
	if s == nil {
		return
	}
	_, _ = s.db.Exec(`INSERT INTO comment_marks (repo, issue, marker, comment_id, at, key) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(repo, issue, marker) DO UPDATE SET comment_id = excluded.comment_id, at = excluded.at, key = excluded.key`,
		strings.ToLower(repo), issue, marker, m.ID, m.At, m.Key)
}

// SetRunPosted keeps the full text of the ruling a decider run made.
func (s *Store) SetRunPosted(runID, text string) {
	if s == nil || runID == "" {
		return
	}
	_, _ = s.db.Exec(`UPDATE runs SET posted = ? WHERE id = ?`, text, runID)
}

// ItemRun is one run on an item, for the item's page.
type ItemRun struct {
	Role, Agent, Status, Posted string
	Started                     int64
	Watchdog                    bool // the idle watchdog killed it
}

// ItemRuns lists an item's runs, oldest first.
func (s *Store) ItemRuns(bead string) ([]ItemRun, error) {
	rows, err := s.db.Query(`SELECT role, agent_cli, status, posted, started_at, detail LIKE ? FROM runs WHERE bead_id = ? ORDER BY started_at, rowid`, watchdogMark+"%", bead)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ItemRun
	for rows.Next() {
		var r ItemRun
		if err := rows.Scan(&r.Role, &r.Agent, &r.Status, &r.Posted, &r.Started, &r.Watchdog); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Approval is one reviewer's APPROVE (or the decider's MERGE) of a PR head,
// for a guarded PR's review quorum (quorum.go).
type Approval struct {
	Agent, Family string
	At            int64
}

// AddApproval records an approval of sha.
func (s *Store) AddApproval(bead, sha, agent, family string) error {
	_, err := s.db.Exec(`INSERT INTO approvals (bead_id, sha, agent, family, at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(bead_id, sha, agent) DO UPDATE SET family = excluded.family, at = excluded.at`,
		bead, sha, agent, family, time.Now().Unix())
	return err
}

// Approvals of sha, oldest first.
func (s *Store) Approvals(bead, sha string) ([]Approval, error) {
	rows, err := s.db.Query(`SELECT agent, family, at FROM approvals WHERE bead_id = ? AND sha = ? ORDER BY at, agent`, bead, sha)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Approval
	for rows.Next() {
		var a Approval
		if err := rows.Scan(&a.Agent, &a.Family, &a.At); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ClearApprovals forgets every approval of sha: a reviewer asked for
// changes, so the quorum starts over.
func (s *Store) ClearApprovals(bead, sha string) error {
	_, err := s.db.Exec(`DELETE FROM approvals WHERE bead_id = ? AND sha = ?`, bead, sha)
	return err
}
