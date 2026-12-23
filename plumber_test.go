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
