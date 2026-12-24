package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPlumberDigestGroupsClogs(t *testing.T) {
	dir := t.TempDir()
	lg := filepath.Join(dir, "spoke.log")
	now := time.Now().UTC()
	line := func(d time.Duration, s string) string {
		return now.Add(-d).Format("2006/01/02 15:04:05") + " " + s + "\n"
	}
	os.WriteFile(lg, []byte(line(time.Hour, "o/r#1: worker failed: claude: the agent made no change; the agent said: x")+
		line(time.Hour, "o/r#2: worker failed: claude: the agent made no change; the agent said: x")+
		line(time.Hour, "agent kiro: usage limit, cooling until later")+
		line(9*time.Hour, "o/r#3: decider failed: old")), 0o644)
	cfg := &Config{DataDir: dir}
	cfg.Plumber.Logs = []string{lg}
	st, err := openStore(filepath.Join(dir, "hive.db"))
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	d := (&Plumber{cfg: cfg}).Digest(now.Add(-6 * time.Hour))
	if !strings.Contains(d, "- 2x ") || strings.Contains(d, "usage limit") || strings.Contains(d, "old") {
		t.Fatalf("digest:\n%s", d)
	}
}

func TestPlumberFilesTheCauseOnce(t *testing.T) {
	plumb := `{"issue":true,"fingerprint":"openpr-422","title":"OpenPR fails when the branch already has a PR","body":"**Symptom** 2x HTTP 422"}`
	r := withDecider(newRig(t, "auto-merge", "PLUMBER_JSON="+plumb))
	dir := t.TempDir()
	lg := filepath.Join(dir, "spoke.log")
	stamp := time.Now().UTC().Add(-time.Hour).Format("2006/01/02 15:04:05")
	os.WriteFile(lg, []byte(stamp+" o/r#1: worker failed: github: HTTP 422\n"+stamp+" o/r#2: worker failed: github: HTTP 422\n"), 0o644)
	r.a.cfg.Plumber.Repo, r.a.cfg.Plumber.Logs = "o/r", []string{lg}
	p := &Plumber{cfg: r.a.cfg, store: r.a.store, forge: r.a.forge, roles: r.a.roles}
	if err := p.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	var filed *Issue
	r.fk.mu.Lock()
	for _, is := range r.fk.issues {
		if strings.Contains(is.Body, "hive-lite:plumber fp=openpr-422") {
			filed = is
		}
	}
	n := len(r.fk.issues)
	r.fk.mu.Unlock()
	if filed == nil || !hasLabel(filed.Labels, r.a.cfg.Intake.Actionable) {
		t.Fatalf("no actionable plumber issue: %+v", filed)
	}
	if err := p.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(r.fk.issues) != n {
		t.Fatal("the same cause was filed twice")
	}
}

// "Good enough" is a category: a minor clog is not filed, and a cause that was declined (the
// label, or closed as not planned) is never filed again. One closed as fixed may be.
func TestPlumberLeavesGoodEnoughAlone(t *testing.T) {
	for _, tc := range []struct {
		name, impact, label, reason string
		filed                       bool
	}{
		{name: "minor", impact: "minor"},
		{name: "labelled", impact: "wastes", label: "hive-lite/good-enough", reason: "completed"},
		{name: "not planned", impact: "wastes", reason: "not_planned"},
		{name: "fixed, then back", impact: "wastes", reason: "completed", filed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := withDecider(newRig(t, "auto-merge", `PLUMBER_JSON={"issue":true,"impact":"`+tc.impact+`","fingerprint":"slow-path","title":"A path is slow","body":"**Symptom**"}`))
			lg := filepath.Join(t.TempDir(), "spoke.log")
			os.WriteFile(lg, []byte(time.Now().UTC().Add(-time.Hour).Format("2006/01/02 15:04:05")+" o/r#1: worker failed: timeout\n"), 0o644)
			r.a.cfg.Plumber.Repo, r.a.cfg.Plumber.Logs = "o/r", []string{lg}
			r.fk.mu.Lock()
			if tc.reason != "" {
				is := &Issue{Number: 900, Title: "A path is slow", Body: "<!-- hive-lite:plumber fp=slow-path -->"}
				if tc.label != "" {
					is.Labels = []Label{{tc.label}}
				}
				r.fk.issues[900], r.fk.closed[900] = is, tc.reason
			}
			n := len(r.fk.issues)
			r.fk.mu.Unlock()
			p := &Plumber{cfg: r.a.cfg, store: r.a.store, forge: r.a.forge, roles: r.a.roles}
			if err := p.Run(context.Background()); err != nil {
				t.Fatal(err)
			}
			r.fk.mu.Lock()
			defer r.fk.mu.Unlock()
			if got := len(r.fk.issues) > n; got != tc.filed {
				t.Fatalf("filed=%v, want %v", got, tc.filed)
			}
		})
	}
}

// Quiet areas are filed only when they block, and an area filed three times this week waits for a
// person, whatever it is.
func TestPlumberQuietAndRepeatingAreas(t *testing.T) {
	for _, tc := range []struct {
		name, area, impact string
		earlier            int
		age                time.Duration
		filed              bool
	}{
		{name: "quiet area, wasteful", area: "pr-text", impact: "wastes"},
		{name: "quiet area, blocking", area: "pr-text", impact: "blocks", filed: true},
		{name: "third time this week", area: "conflicts", impact: "blocks", earlier: 3},
		{name: "old filings do not count", area: "conflicts", impact: "blocks", earlier: 3, age: 8 * 24 * time.Hour, filed: true},
		{name: "under the cap", area: "conflicts", impact: "wastes", earlier: 2, filed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := withDecider(newRig(t, "auto-merge", `PLUMBER_JSON={"issue":true,"impact":"`+tc.impact+`","area":"`+tc.area+`","fingerprint":"new-cause","title":"T","body":"B"}`))
			lg := filepath.Join(t.TempDir(), "spoke.log")
			os.WriteFile(lg, []byte(time.Now().UTC().Add(-time.Hour).Format("2006/01/02 15:04:05")+" o/r#1: worker failed: timeout\n"), 0o644)
			r.a.cfg.Plumber.Repo, r.a.cfg.Plumber.Logs = "o/r", []string{lg}
			r.a.cfg.Plumber.QuietAreas = []string{"pr-text"}
			r.fk.mu.Lock()
			for i := range tc.earlier {
				n := 900 + i
				r.fk.issues[n] = &Issue{Number: n, CreatedAt: time.Now().Add(-tc.age - time.Hour).UTC().Format(time.RFC3339),
					Body: "<!-- hive-lite:plumber fp=old-" + string(rune('a'+i)) + " area=" + tc.area + " -->"}
				r.fk.closed[n] = "completed"
			}
			n := len(r.fk.issues)
			r.fk.mu.Unlock()
			p := &Plumber{cfg: r.a.cfg, store: r.a.store, forge: r.a.forge, roles: r.a.roles}
			if err := p.Run(context.Background()); err != nil {
				t.Fatal(err)
			}
			r.fk.mu.Lock()
			defer r.fk.mu.Unlock()
			if got := len(r.fk.issues) > n; got != tc.filed {
				t.Fatalf("filed=%v, want %v", got, tc.filed)
			}
		})
	}
}

// [roles] plumber names who diagnoses; without it the deciders do.
func TestPlumberHasItsOwnAgents(t *testing.T) {
	r := withDecider(newRig(t, "auto-merge", `PLUMBER_JSON={"issue":false}`))
	lg := filepath.Join(t.TempDir(), "spoke.log")
	os.WriteFile(lg, []byte(time.Now().UTC().Add(-time.Hour).Format("2006/01/02 15:04:05")+" o/r#1: worker failed: timeout\n"), 0o644)
	r.a.cfg.Plumber.Repo, r.a.cfg.Plumber.Logs = "o/r", []string{lg}
	other := *r.a.cfg.Agents["fake"]
	other.Name = "plumbing"
	r.a.cfg.Agents["plumbing"] = &other
	r.a.cfg.Roles.Plumber = []string{"plumbing"}
	p := &Plumber{cfg: r.a.cfg, store: r.a.store, forge: r.a.forge, roles: r.a.roles}
	if err := p.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	var agent string
	if err := r.a.store.db.QueryRow(`SELECT agent_cli FROM runs ORDER BY rowid DESC LIMIT 1`).Scan(&agent); err != nil {
		t.Fatal(err)
	}
	if agent != "plumbing" {
		t.Fatalf("plumber ran on %q", agent)
	}
}
