package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStoreMigratesOldSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hive.db")
	old := strings.NewReplacer(", '070-closed'", "", ", 'decider'", "").Replace(schema)
	i := strings.Index(old, "    posted_review_sha TEXT NOT NULL DEFAULT '',")
	j := strings.Index(old[i:], "\n);")
	old = old[:i] + "    posted_review_sha TEXT NOT NULL DEFAULT ''" + old[i+j:]
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(old); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE failure_sightings (
		repo TEXT NOT NULL, base TEXT NOT NULL, check_name TEXT NOT NULL, signature TEXT NOT NULL,
		pr INTEGER NOT NULL, head TEXT NOT NULL, at INTEGER NOT NULL,
		PRIMARY KEY (repo, pr, head, check_name, signature)
	);
	INSERT INTO failure_sightings VALUES ('o/r','main','test','sig',1,'head',1);
	INSERT INTO beads (id, external_ref, title, stage, retries, updated_at, repo, issue) VALUES ('o/r#1','u','t','045-needs-human',2,1,'o/r',1);
		INSERT INTO runs (id, bead_id, role, agent_cli, started_at) VALUES ('r1','o/r#1','worker','c',1)`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	st, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var marked string
	if err := st.db.QueryRow(`SELECT marked_lines FROM failure_sightings WHERE pr = 1`).Scan(&marked); err != nil || marked != "" {
		t.Fatalf("old failure sightings were not migrated: lines %q, err %v", marked, err)
	}
	b, err := st.Bead("o/r#1")
	if err != nil || b == nil || b.Retries != 2 {
		t.Fatalf("bead lost: %+v %v", b, err)
	}
	b.Stage, b.OwnerRole, b.DecideWhy, b.MalformedNoChange = StClosed, "decider", "why", 2
	if err := st.Save(b); err != nil {
		t.Fatal(err)
	}
	if b, err = st.Bead("o/r#1"); err != nil || b.MalformedNoChange != 2 {
		t.Fatalf("malformed_no_change not kept: %+v %v", b, err)
	}
	if err := st.StartRun(&Run{ID: "r2", Bead: b.ID, Role: "decider", Agent: "c"}); err != nil {
		t.Fatal(err)
	}
	runs, _ := st.Runs(10)
	if len(runs) != 2 {
		t.Fatalf("runs: %d", len(runs))
	}
}

func TestStoreMigratesNewestColumns(t *testing.T) {
	for _, last := range []string{",  -- merged-and-still-open", ", -- a PR-description-shaped", ",          -- what a REQUEST_CHANGES", ",            -- the head whose stuck runs", ",            -- the check that tells", ",          -- the head whose quorum", ",            -- the last head whose fix round", ",      -- the input files the ruling"} {
		t.Run(last, func(t *testing.T) { migratesFrom(t, last) })
	}
}

func TestPipelineCountsTimeInStage(t *testing.T) {
	r := newRig(t, "auto-merge")
	st := r.a.store
	mk := func(n int, stage string) *Bead {
		b, err := st.Ensure("o/r", n, "t", fmt.Sprintf("o/r#%d", n))
		if err != nil {
			t.Fatal(err)
		}
		b.Stage = stage
		if err := st.Save(b); err != nil {
			t.Fatal(err)
		}
		return b
	}
	old := mk(1, StPROpen)
	mk(2, StPROpen)
	mk(3, StActionable)
	mk(4, StMerged)
	if _, err := st.db.Exec(`UPDATE beads SET stage_since = ? WHERE id = ?`, time.Now().Add(-7*time.Hour).Unix(), old.ID); err != nil {
		t.Fatal(err)
	}
	old, _ = st.Bead(old.ID)
	old.Retries++
	if err := st.Save(old); err != nil {
		t.Fatal(err)
	}
	p, done, _, err := st.Pipeline(time.Now(), time.Now().Add(-24*time.Hour), []string{"o/r"})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]StageCount{}
	for _, c := range p {
		got[c.Stage] = c
	}
	if c := got[StPROpen]; c.Stuck != 1 || c.Moving != 1 || len(c.Beads) != 1 || c.Beads[0] != old.ID {
		t.Errorf("PR open: %+v (a save in the same stage must not reset the clock)", c)
	}
	if c := got[StActionable]; c.Moving != 1 || c.Stuck != 0 {
		t.Errorf("queued: %+v", c)
	}
	if done[StMerged] != 1 {
		t.Errorf("done: %v", done)
	}
	old.Stage = StFixing
	if err := st.Save(old); err != nil {
		t.Fatal(err)
	}
	p, _, _, _ = st.Pipeline(time.Now(), time.Now().Add(-24*time.Hour), []string{"o/r"})
	for _, c := range p {
		if c.Stage == StFixing && (c.Moving != 1 || c.Stuck != 0) {
			t.Errorf("fixing after a stage change: %+v", c)
		}
	}
	srv := httptest.NewServer(r.a.routes())
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	for _, want := range []string{"<h2>Pipeline</h2>", "PR open, in review", "stuck, 6 h or more", "1 merged"} {
		if !strings.Contains(string(body), want) {
			t.Errorf("page lacks %q", want)
		}
	}
	resp, _ = http.Get(srv.URL + "/api/status")
	var v statusView
	_ = json.NewDecoder(resp.Body).Decode(&v)
	resp.Body.Close()
	if len(v.Pipeline) != len(activeStages) {
		t.Errorf("api pipeline: %+v", v.Pipeline)
	}
}

func TestPipelineLeavesOutHeldRepos(t *testing.T) {
	r := newRig(t, "auto-merge")
	if _, err := r.a.store.Ensure("x/held", 1, "t", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := r.a.store.Ensure("o/r", 2, "t", ""); err != nil {
		t.Fatal(err)
	}
	p, _, held, err := r.a.store.Pipeline(time.Now(), time.Now().Add(-time.Hour), []string{"o/r"})
	if err != nil {
		t.Fatal(err)
	}
	if p[0].Moving != 1 || held["x/held"] != 1 {
		t.Fatalf("queued %+v, held %v", p[0], held)
	}
}

func TestLongestWaitingGoesFirst(t *testing.T) {
	b := func(id string) *Bead { return &Bead{ID: id} }
	cands := []candidate{
		{bead: b("new"), role: "worker"},
		{bead: b("old"), role: "worker"},
		{bead: b("fix"), role: "worker", fb: &Feedback{Why: "ci"}},
	}
	rank(cands, map[string]int64{"new": 200, "old": 100, "fix": 300}, "first")
	var got []string
	for _, c := range cands {
		got = append(got, c.bead.ID)
	}
	if strings.Join(got, ",") != "fix,old,new" {
		t.Fatalf("order %v, want fix,old,new", got)
	}
}

func TestALabelledIssueGoesFirstAmongItsKind(t *testing.T) {
	c := func(id string, labels ...Label) candidate {
		return candidate{bead: &Bead{ID: id}, issue: &Issue{Labels: labels}, role: "worker"}
	}
	cands := []candidate{c("old"), c("first", Label{"hive-lite/first"}), {bead: &Bead{ID: "review"}, role: "reviewer"}}
	rank(cands, map[string]int64{"old": 100, "first": 200, "review": 300}, "hive-lite/first")
	var got []string
	for _, c := range cands {
		got = append(got, c.bead.ID)
	}
	if strings.Join(got, ",") != "review,first,old" {
		t.Fatalf("order %v, want review,first,old", got)
	}
}

func TestGoneOrParkedIssuesLeaveTheQueue(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.a.cfg.Governor.MaxQueued = 2
	ctx := context.Background()
	for n := 1; n <= 2; n++ {
		r.fk.issues[n] = &Issue{Number: n, Title: fmt.Sprint("i", n), Labels: []Label{{"hive/actionable"}}}
	}
	if _, err := r.a.gov.reconcile(ctx, "o/r"); err != nil {
		t.Fatal(err)
	}
	r.fk.closed[1] = "completed"
	r.fk.issues[2].Labels = append(r.fk.issues[2].Labels, Label{r.a.cfg.Labels.NeedsHuman})
	r.fk.issues[3] = &Issue{Number: 3, Title: "i3", Labels: []Label{{"hive/actionable"}}}
	r.fk.issues[4] = &Issue{Number: 4, Title: "i4", Labels: []Label{{"hive/actionable"}}}
	if _, err := r.a.gov.reconcile(ctx, "o/r"); err != nil {
		t.Fatal(err)
	}
	if b := r.bead(t, 1); b.Stage != StClosed {
		t.Errorf("closed issue's bead: stage %s", b.Stage)
	}
	if b := r.bead(t, 2); b.Stage != StNeedsHuman || !b.Escalated {
		t.Errorf("needs-human issue's bead: stage %s escalated %v", b.Stage, b.Escalated)
	}
	withDecider(r)
	cs, err := r.a.gov.reconcile(ctx, "o/r")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cs {
		if c.bead.Issue == 2 {
			t.Errorf("parked by its label, yet a %s candidate", c.kind())
		}
	}
	for _, n := range []int{3, 4} {
		if b, _ := r.a.store.Bead(beadID("o/r", n)); b == nil {
			t.Errorf("issue %d not admitted", n)
		}
	}
}

func TestReopenedIssueStartsAgain(t *testing.T) {
	r := newRig(t, "auto-merge")
	b, _ := r.a.store.Ensure("o/r", 5, "x", "u")
	b.Stage, b.Decisions = StClosed, 2
	if err := r.a.store.Save(b); err != nil {
		t.Fatal(err)
	}
	if _, err := r.a.store.db.Exec(`UPDATE beads SET stage_since = ? WHERE id = ?`, time.Now().Add(-time.Hour).Unix(), b.ID); err != nil {
		t.Fatal(err)
	}
	r.fk.issues[5] = &Issue{Number: 5, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	if len(r.fk.prs) != 1 {
		t.Fatalf("reopened issue not worked: %d PRs, bead %+v", len(r.fk.prs), r.bead(t, 5))
	}
}
