package main

import (
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const (
	StActionable = "010-actionable"
	StClaimed    = "020-claimed"
	StPROpen     = "030-pr-open"
	StFixing     = "040-fixing"
	StNeedsHuman = "045-needs-human"
	StWaiting    = "046-waiting"
	StMergeReady = "050-merge-ready"
	StMerged     = "060-merged"
	StClosed     = "070-closed"
)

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
    runs_total INTEGER NOT NULL DEFAULT 0,          -- RUN loop guard; reset by a person or a counted merge
    runs_last_spec TEXT NOT NULL DEFAULT '',        -- last RUN's normalized spec, for repeat detection
    wait_until INTEGER NOT NULL DEFAULT 0,          -- unix time a WAIT_UNTIL ruling wakes
    wait_then TEXT NOT NULL DEFAULT '',             -- what to check when wait_until arrives
    conflict_rounds INTEGER NOT NULL DEFAULT 0,     -- conflict rounds that count toward max_retries (Bead.ConflictRounds)
    conflict_unproven INTEGER NOT NULL DEFAULT 0,   -- those of them that pushed, with no head reported mergeable since
    conflict_total INTEGER NOT NULL DEFAULT 0,      -- conflict rounds without those a mergeable head proved; only a merge or a person resets it
    merged_open_rounds INTEGER NOT NULL DEFAULT 0,  -- merged-and-still-open questions given a fresh ruling budget
    malformed_no_change INTEGER NOT NULL DEFAULT 0, -- a PR-description-shaped no-change report: 1 = corrective retry owed, 2 = retry used
    review_needs TEXT NOT NULL DEFAULT '',          -- what a REQUEST_CHANGES verdict waits for that no push supplies (reviewNeeds), as JSON
    directed_no_change_sha TEXT NOT NULL DEFAULT '', -- PR head where the worker made no change under a DIRECT; only a person resets it
    merge_wait TEXT NOT NULL DEFAULT '',            -- the upkeep of a PR that waits for the owner's merge (mergeWait), as JSON
    stuck_mark TEXT NOT NULL DEFAULT '',            -- the head whose stuck runs were cancelled (cancelMark) or that had its one re-run (rerunMark)
    done_probe TEXT NOT NULL DEFAULT '',            -- the check that tells that an escalated step is done (pendingProbe), as JSON
    owner_steps TEXT NOT NULL DEFAULT '',           -- steps only the owner can do that the PR declares (declaredStep), as JSON
    extra_ruling TEXT NOT NULL DEFAULT '',          -- the head whose quorum got a ruling past max_decisions, or extraDirected
    direction_inputs TEXT NOT NULL DEFAULT '',      -- the input files the ruling in direction names (InputSpec), as JSON
    moved_head TEXT NOT NULL DEFAULT '',            -- the last head whose fix round was redone free because the branch moved; a repeat there is charged
    conflict_runs INTEGER NOT NULL DEFAULT 0,       -- every conflict round, proven or not; only a merge or a person resets it
    edit_wait TEXT NOT NULL DEFAULT '',             -- the workflow runs that an edit of the PR's description starts (editWait), as JSON
    base_merged TEXT NOT NULL DEFAULT '',           -- the last head whose conflict rounds found the base already merged in, how many did, and the base tip the last one saw (baseMergedRounds); no release resets it
    conflict_hold TEXT NOT NULL DEFAULT '',          -- the head whose conflict round waits for another PR, since when, and for which PR (holdConflict)
    unknown_asks TEXT NOT NULL DEFAULT '',           -- the head whose mergeability was unknown before its review, and how often it was asked again (askAgain)
    merged_findings TEXT NOT NULL DEFAULT '',        -- review findings that a merged PR left open, for the next worker
    refused_change TEXT NOT NULL DEFAULT '',          -- why hive-lite refused the last worker change (refusedNote); kept until a good round, a new direction or the end of the work
    conflict_turn TEXT NOT NULL DEFAULT '',          -- the PR whose conflict round started or failed, and at which head (turnMark)
    step_held INTEGER NOT NULL DEFAULT 0,            -- the PR waits for steps on record (Bead.StepHeld)
    unpushed_fix TEXT NOT NULL DEFAULT '',            -- diff of a fix round that was not pushed (Bead.UnpushedFix)
    merge_ruling TEXT NOT NULL DEFAULT ''             -- a decider MERGE its review quorum is told of, and the refusals since (heldMerge), as JSON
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
    private INTEGER NOT NULL DEFAULT 0,  -- on an undisclosed report: counted in the spend, listed nowhere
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

-- The edits of a stopped worker run, for the next attempt (unfinished.go).
CREATE TABLE IF NOT EXISTS unfinished (
    bead_id TEXT PRIMARY KEY,
    head TEXT NOT NULL,              -- the commit the run's checkout started from
    patch BLOB NOT NULL              -- untrusted: for a worker's prompt only
);

-- The unpushed fix of a PR whose findings were filed as a follow-up, for the
-- item of that issue (handFix).
CREATE TABLE IF NOT EXISTS handed_fixes (
    bead_id TEXT PRIMARY KEY,
    patch TEXT NOT NULL              -- untrusted: for a worker's prompt only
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
CREATE TABLE IF NOT EXISTS advisories (
    repo TEXT NOT NULL,
    ghsa TEXT NOT NULL,
    state TEXT NOT NULL,
    mark TEXT NOT NULL DEFAULT '',
    tries INTEGER NOT NULL DEFAULT 0,
    at INTEGER NOT NULL,
    PRIMARY KEY (repo, ghsa)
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
	Plumb                            string
	RunsUsed                         int
	RunsTotal                        int
	RunsLastSpec                     string
	WaitUntil                        int64
	WaitThen                         string
	ConflictRounds                   int
	ConflictUnproven                 int
	ConflictTotal                    int
	ConflictRuns                     int
	MergedOpenRounds                 int
	MalformedNoChange                int
	ReviewNeeds                      string
	DirectedNoChangeSHA              string
	OwnerSteps                       string
	StuckMark                        string
	MergeWait                        string
	DoneProbe                        string
	ExtraRuling                      string
	DirectionInputs                  string
	MovedHead                        string
	EditWait                         string
	BaseMerged                       string
	ConflictHold                     string
	UnknownAsks                      string
	MergedFindings                   string
	// UnpushedFix is the diff of a fix round that was not pushed because its PR
	// was queued or merged (keepFix). It is for the next round on MergedFindings.
	UnpushedFix   string
	RefusedChange string
	ConflictTurn  string
	MergeRuling   string
	// StepHeld: the merge gate found the PR waiting for steps on record, and it
	// has not been back in the pipeline since. So a park of it is about them,
	// whatever the decider was asked last (parkedForStep).
	StepHeld bool

	heldByPRCap bool // this tick only, not stored
}

func (b *Bead) countConflict(pushed bool) {
	b.ConflictRounds++
	b.ConflictTotal++
	b.ConflictRuns++
	if pushed {
		b.ConflictUnproven++
	}
}

func (b *Bead) proveConflicts() {
	b.ConflictRounds = max(0, b.ConflictRounds-b.ConflictUnproven)
	b.ConflictTotal = max(0, b.ConflictTotal-b.ConflictUnproven)
	b.ConflictUnproven = 0
}

func (b *Bead) resetConflicts() {
	b.ConflictRounds, b.ConflictUnproven, b.ConflictTotal, b.ConflictRuns = 0, 0, 0, 0
	b.ConflictTurn = ""
}

// baseMergedRounds says how many conflict rounds at sha found the base already merged in,
// and the base's tip that the last of them saw. A record of an older version has no tip.
func (b *Bead) baseMergedRounds(sha string) (n int, tip string) {
	f := strings.Fields(b.BaseMerged)
	if len(f) < 2 || f[0] != sha {
		return 0, ""
	}
	n, _ = strconv.Atoi(f[1])
	if len(f) > 2 {
		tip = f[2]
	}
	return n, tip
}

func (b *Bead) countBaseMerged(sha, tip string) {
	n, _ := b.baseMergedRounds(sha)
	b.BaseMerged = fmt.Sprintf("%s %d %s", sha, n+1, tip)
}

var storePragmas = "?_pragma=busy_timeout(5000)"

func openStore(path string) (*Store, error) {
	if err := closeStoreFiles(path); err != nil {
		return nil, fmt.Errorf("store: closing it to other users: %w", err)
	}
	db, err := sql.Open("sqlite", "file:"+path+storePragmas)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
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
	if _, err := db.Exec(baseSchema); err != nil {
		return nil, fmt.Errorf("store: item bases: %w", err)
	}
	if _, err := db.Exec(overLimitSchema); err != nil {
		return nil, fmt.Errorf("store: artifacts over the limit: %w", err)
	}
	if _, err := db.Exec(capSchema); err != nil {
		return nil, fmt.Errorf("store: caps: %w", err)
	}
	if _, err := db.Exec(sharedSchema); err != nil {
		return nil, fmt.Errorf("store: failure sightings: %w", err)
	}
	if err := migrate(db); err != nil {
		return nil, fmt.Errorf("store: migrate: %w", err)
	}
	if _, err := db.Exec(mergeSeenSchema); err != nil {
		return nil, fmt.Errorf("store: merges: %w", err)
	}
	for _, c := range [][3]string{
		{"triage", "category", `TEXT NOT NULL DEFAULT ''`},
		{"triage", "owner_step", `TEXT NOT NULL DEFAULT ''`},
		{"contrib_tasks", "conflict_head", `TEXT NOT NULL DEFAULT ''`},
		{"beads", "conflict_hold", `TEXT NOT NULL DEFAULT ''`},
		{"beads", "unknown_asks", `TEXT NOT NULL DEFAULT ''`},
		{"beads", "merged_findings", `TEXT NOT NULL DEFAULT ''`},
		{"beads", "refused_change", `TEXT NOT NULL DEFAULT ''`},
		{"beads", "conflict_turn", `TEXT NOT NULL DEFAULT ''`},
		{"beads", "step_held", `INTEGER NOT NULL DEFAULT 0`},
		{"beads", "unpushed_fix", `TEXT NOT NULL DEFAULT ''`},
		{"beads", "merge_ruling", `TEXT NOT NULL DEFAULT ''`},
		{"runs", "private", `INTEGER NOT NULL DEFAULT 0`},
		{"failure_sightings", "marked_lines", `TEXT NOT NULL DEFAULT ''`},
	} {
		var n int
		_ = db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, c[0], c[1]).Scan(&n)
		if n == 0 {
			if _, err := db.Exec(`ALTER TABLE ` + c[0] + ` ADD COLUMN ` + c[1] + ` ` + c[2]); err != nil {
				return nil, fmt.Errorf("store: add %s.%s: %w", c[0], c[1], err)
			}
		}
	}
	if _, err := db.Exec(`UPDATE beads SET stage_since = updated_at WHERE stage_since = 0`); err != nil {
		return nil, fmt.Errorf("store: backfill stage_since: %w", err)
	}
	return &Store{db}, nil
}

func closeStoreFiles(path string) error {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err == nil {
		return f.Close()
	}
	if !errors.Is(err, fs.ErrExist) {
		return err
	}
	for _, p := range []string{path, path + "-wal", path + "-shm", path + "-journal"} {
		fi, err := os.Stat(p)
		if err == nil && fi.Mode()&0o077 != 0 {
			err = os.Chmod(p, fi.Mode()&^0o077)
		}
		if err != nil && (p == path || !errors.Is(err, fs.ErrNotExist)) {
			return err
		}
	}
	return nil
}

func migrate(db *sql.DB) error {
	var ddl string
	if err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE type='table' AND name='beads'`).Scan(&ddl); err != nil {
		return err
	}
	var runsDDL string
	_ = db.QueryRow(`SELECT sql FROM sqlite_master WHERE type='table' AND name='runs'`).Scan(&runsDDL)
	if strings.Contains(ddl, "base_merged") && strings.Contains(ddl, "edit_wait") && strings.Contains(ddl, "conflict_runs") && strings.Contains(ddl, "moved_head") && strings.Contains(ddl, "direction_inputs") && strings.Contains(ddl, "extra_ruling") && strings.Contains(ddl, "owner_steps") && strings.Contains(ddl, "done_probe") && strings.Contains(ddl, "merge_wait") && strings.Contains(ddl, "directed_no_change_sha") && strings.Contains(ddl, "stuck_mark") && strings.Contains(ddl, "review_needs") && strings.Contains(ddl, "malformed_no_change") && strings.Contains(ddl, "merged_open_rounds") && strings.Contains(ddl, "conflict_rounds") && strings.Contains(ddl, "conflict_total") && strings.Contains(ddl, "runs_total") && strings.Contains(ddl, "runs_last_spec") && strings.Contains(ddl, "'046-waiting'") && strings.Contains(ddl, "'decider'") && strings.Contains(runsDDL, "posted") {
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
		`UPDATE beads SET conflict_runs = conflict_total WHERE conflict_runs < conflict_total`,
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
 decide_why, decisions, direction, direction_pending, plumb, runs_used, runs_total, runs_last_spec, wait_until, wait_then, merged_open_rounds, conflict_rounds, conflict_unproven, conflict_total, malformed_no_change, review_needs, directed_no_change_sha, stuck_mark, merge_wait, done_probe, owner_steps, extra_ruling, direction_inputs, moved_head, conflict_runs, edit_wait, base_merged, conflict_hold, unknown_asks, merged_findings, refused_change, conflict_turn, step_held, unpushed_fix, merge_ruling`

func scanBead(r interface{ Scan(...any) error }) (*Bead, error) {
	b := &Bead{}
	err := r.Scan(&b.ID, &b.Ref, &b.Title, &b.Stage, &b.OwnerRole, &b.Lease, &b.PR, &b.Retries, &b.Updated,
		&b.Repo, &b.Issue, &b.HeadSHA, &b.ReviewSHA, &b.Verdict, &b.VerdictBody, &b.CIHandledSHA, &b.HumanReviewID,
		&b.AuthorAgent, &b.BackoffUntil, &b.LastError, &b.Escalated, &b.PostedReviewSHA,
		&b.DecideWhy, &b.Decisions, &b.Direction, &b.DirectionPending, &b.Plumb, &b.RunsUsed, &b.RunsTotal, &b.RunsLastSpec, &b.WaitUntil, &b.WaitThen, &b.MergedOpenRounds, &b.ConflictRounds, &b.ConflictUnproven, &b.ConflictTotal, &b.MalformedNoChange, &b.ReviewNeeds, &b.DirectedNoChangeSHA, &b.StuckMark, &b.MergeWait, &b.DoneProbe, &b.OwnerSteps, &b.ExtraRuling, &b.DirectionInputs, &b.MovedHead, &b.ConflictRuns, &b.EditWait, &b.BaseMerged, &b.ConflictHold, &b.UnknownAsks, &b.MergedFindings, &b.RefusedChange, &b.ConflictTurn, &b.StepHeld, &b.UnpushedFix,
		&b.MergeRuling)
	return b, err
}

func beadID(repo string, issue int) string { return fmt.Sprintf("%s#%d", repo, issue) }

func (s *Store) Bead(id string) (*Bead, error) {
	b, err := scanBead(s.db.QueryRow(`SELECT `+beadCols+` FROM beads WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return b, err
}

func (s *Store) SetCooling(agent string, t time.Time) {
	_, _ = s.db.Exec(`INSERT INTO cooling (agent, until) VALUES (?, ?)
		ON CONFLICT(agent) DO UPDATE SET until = excluded.until`, agent, t.Unix())
}

func (s *Store) ClearCooling(agent string) {
	_, _ = s.db.Exec(`DELETE FROM cooling WHERE agent = ?`, agent)
}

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

func (s *Store) InStageFor(id string) time.Duration {
	var at int64
	if err := s.db.QueryRow(`SELECT stage_since FROM beads WHERE id = ?`, id).Scan(&at); err != nil || at == 0 {
		return 0
	}
	return time.Since(time.Unix(at, 0))
}

func (s *Store) RestartStage(id string) error {
	return s.setStageSince(id, time.Now())
}

func (s *Store) setStageSince(id string, at time.Time) error {
	_, err := s.db.Exec(`UPDATE beads SET stage_since = ? WHERE id = ?`, at.Unix(), id)
	return err
}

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

// SetPlumb saves only what an item waits for, ahead of its Save.
func (s *Store) SetPlumb(id, plumb string) error {
	_, err := s.db.Exec("UPDATE beads SET plumb = ? WHERE id = ?", plumb, id)
	return err
}

func (s *Store) Save(b *Bead) error {
	b.Updated = time.Now().Unix()
	var role any
	if b.OwnerRole != "" {
		role = b.OwnerRole
	}
	_, err := s.db.Exec(`UPDATE beads SET stage_since = CASE WHEN stage != ? THEN ? ELSE stage_since END, title=?, stage=?, owner_role=?, lease_expires_at=?, pr_number=?, retries=?, updated_at=?,
		head_sha=?, review_sha=?, verdict=?, verdict_body=?, ci_handled_sha=?, human_review_id=?, author_agent=?, backoff_until=?,
		last_error=?, escalated=?, posted_review_sha=?, decide_why=?, decisions=?, direction=?, direction_pending=?, plumb=?, runs_used=?, runs_total=?, runs_last_spec=?, wait_until=?, wait_then=?, merged_open_rounds=?, conflict_rounds=?, conflict_unproven=?, conflict_total=?, malformed_no_change=?, review_needs=?, directed_no_change_sha=?, stuck_mark=?, merge_wait=?, done_probe=?, owner_steps=?, extra_ruling=?, direction_inputs=?, moved_head=?, conflict_runs=?, edit_wait=?, base_merged=?, conflict_hold=?, unknown_asks=?, merged_findings=?, refused_change=?, conflict_turn=?, step_held=?, unpushed_fix=?, merge_ruling=? WHERE id=?`,
		b.Stage, b.Updated, b.Title, b.Stage, role, nullZero(b.Lease), nullZero(int64(b.PR)), b.Retries, b.Updated,
		b.HeadSHA, b.ReviewSHA, b.Verdict, b.VerdictBody, b.CIHandledSHA, b.HumanReviewID, b.AuthorAgent, b.BackoffUntil,
		b.LastError, b.Escalated, b.PostedReviewSHA, b.DecideWhy, b.Decisions, b.Direction, b.DirectionPending, b.Plumb, b.RunsUsed, b.RunsTotal, b.RunsLastSpec, b.WaitUntil, b.WaitThen, b.MergedOpenRounds, b.ConflictRounds, b.ConflictUnproven, b.ConflictTotal, b.MalformedNoChange, b.ReviewNeeds, b.DirectedNoChangeSHA, b.StuckMark, b.MergeWait, b.DoneProbe, b.OwnerSteps, b.ExtraRuling, b.DirectionInputs, b.MovedHead, b.ConflictRuns, b.EditWait, b.BaseMerged, b.ConflictHold, b.UnknownAsks, b.MergedFindings, b.RefusedChange, b.ConflictTurn, b.StepHeld, b.UnpushedFix, b.MergeRuling, b.ID)
	if err == nil && b.PR != 0 { // the change was for the round before its PR
		err = s.dropHandedFix(b.ID, b.PR)
	}
	return err
}

func nullZero(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}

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
	Private               bool
}

func (s *Store) StartRun(r *Run) error {
	r.Started = time.Now().Unix()
	_, err := s.db.Exec(`INSERT INTO runs (id, bead_id, role, agent_cli, started_at, private) VALUES (?, ?, ?, ?, ?, ?)`,
		r.ID, r.Bead, r.Role, r.Agent, r.Started, r.Private)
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
		COALESCE(est_cost_usd,0), status, detail FROM runs WHERE private = 0 ORDER BY started_at DESC, rowid DESC LIMIT ?`, limit)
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

type StageCount struct {
	Stage  string   `json:"stage"`
	Moving int      `json:"moving"`
	Stuck  int      `json:"stuck"`
	Oldest int64    `json:"oldest"`
	Beads  []string `json:"stuck_beads,omitempty"`
}

const staleAfter = 6 * time.Hour

var activeStages = []string{StActionable, StClaimed, StPROpen, StFixing, StMergeReady, StNeedsHuman}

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

func (s *Store) Pause(action, why string) error {
	_, err := s.db.Exec(`INSERT INTO pauses (action, why, at) VALUES (?, ?, ?)
		ON CONFLICT(action) DO UPDATE SET why = excluded.why, at = excluded.at`, action, why, time.Now().Unix())
	return err
}

func (s *Store) Resume(action string) error {
	_, err := s.db.Exec(`DELETE FROM pauses WHERE action = ?`, action)
	return err
}

func (s *Store) Paused(action string) bool {
	var n int
	if err := s.db.QueryRow(`SELECT count(*) FROM pauses WHERE action IN (?, 'all')`, action).Scan(&n); err != nil {
		return true
	}
	return n > 0
}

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

func (s *Store) FollowUp(repo, fp string) int {
	n, _ := s.LookupFollowUp(repo, fp)
	return n
}

func (s *Store) LookupFollowUp(repo, fp string) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT issue FROM follow_ups WHERE repo = ? AND fp = ?`, strings.ToLower(repo), fp).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return n, err
}

func (s *Store) SetFollowUp(repo, fp string, issue int, srcRepo string, srcIssue int) error {
	_, err := s.db.Exec(`INSERT INTO follow_ups (repo, fp, issue, source_repo, source_issue, at) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(repo, fp) DO UPDATE SET issue = excluded.issue, source_repo = excluded.source_repo, source_issue = excluded.source_issue, at = excluded.at`,
		strings.ToLower(repo), fp, issue, srcRepo, srcIssue, time.Now().Unix())
	return err
}

func (s *Store) SecurityIssue(repo string, issue int) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM follow_ups WHERE repo = ? AND issue = ? AND (fp LIKE 'security-review:%:'||? OR fp LIKE 'security-review:%:'||?)`,
		strings.ToLower(repo), issue, kindIssue, kindReference).Scan(&n)
	return n > 0, err
}

type CommentMark struct {
	ID  int64
	At  int64
	Key string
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

func (s *Store) SetRunPosted(runID, text string) {
	if s == nil || runID == "" {
		return
	}
	_, _ = s.db.Exec(`UPDATE runs SET posted = ? WHERE id = ?`, text, runID)
}

type ItemRun struct {
	Role, Agent, Status, Posted string
	Started                     int64
	Watchdog                    bool
}

func (s *Store) ItemRuns(bead string) ([]ItemRun, error) {
	rows, err := s.db.Query(`SELECT role, agent_cli, status, posted, started_at, detail LIKE ? FROM runs WHERE bead_id = ? AND private = 0 ORDER BY started_at, rowid`, watchdogMark+"%", bead)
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

type Approval struct {
	Agent, Family string
	At            int64
}

func (s *Store) AddApproval(bead, sha, agent, family string) error {
	_, err := s.db.Exec(`INSERT INTO approvals (bead_id, sha, agent, family, at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(bead_id, sha, agent) DO UPDATE SET family = excluded.family, at = excluded.at`,
		bead, sha, agent, family, time.Now().Unix())
	return err
}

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

func (s *Store) ClearApprovals(bead, sha string) error {
	_, err := s.db.Exec(`DELETE FROM approvals WHERE bead_id = ? AND sha = ?`, bead, sha)
	return err
}
