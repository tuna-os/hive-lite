package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFactsCappedAt25(t *testing.T) {
	d := t.TempDir()
	os.MkdirAll(filepath.Join(d, ".hive"), 0o755)
	var b strings.Builder
	b.WriteString("# heading is not a fact\n")
	for i := 0; i < 30; i++ {
		fmt.Fprintf(&b, "- fact %d\n", i)
	}
	os.WriteFile(filepath.Join(d, ".hive", "facts.md"), []byte(b.String()), 0o644)
	cfg := &Config{}
	cfg.defaults()
	f := facts(cfg, d)
	if !strings.Contains(f, "- fact 24") || strings.Contains(f, "- fact 25") || strings.Contains(f, "heading") {
		t.Fatalf("facts: %q", f)
	}
}

func TestReviewerRequestsChangesThenEscalates(t *testing.T) {
	r := newRig(t, "auto-merge", `VERDICT_JSON={"verdict":"REQUEST_CHANGES","summary":"wrong file"}`)
	r.fk.issues[5] = &Issue{Number: 5, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	for i := 0; i < 12; i++ {
		r.fk.syncHeads(t, r.remote, "success")
		r.clearBackoff(t)
		r.tick(t)
	}
	b := r.bead(t, 5)
	if b.Stage != StNeedsHuman || b.Retries != 3 {
		t.Fatalf("bead: stage %s retries %d", b.Stage, b.Retries)
	}
	if !hasLabel(r.fk.issues[5].Labels, "needs-human") || len(r.fk.comments[5]) != 1 {
		t.Fatalf("escalation should be one label + one comment: %+v %+v", r.fk.issues[5].Labels, r.fk.comments[5])
	}
	if !strings.Contains(r.fk.comments[5][0].Body, "wrong file") {
		t.Fatal("escalation should carry the unposted review")
	}
	if n := len(r.fk.onlyPR().reviews); n != 0 {
		t.Fatalf("posted %d internal reviews", n)
	}
	r.fk.issues[5].Labels = []Label{{"hive/actionable"}}
	r.tick(t)
	if b := r.bead(t, 5); b.Retries > 1 || b.Escalated {
		t.Fatalf("not reset: %+v", b)
	}
}

func TestAdvisoryCommentsOnly(t *testing.T) {
	r := newRig(t, "advisory")
	r.fk.issues[2] = &Issue{Number: 2, Title: "x", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	if len(r.fk.prs) != 0 {
		t.Fatal("advisory opened a PR")
	}
	if c := r.fk.comments[2]; len(c) != 1 || !strings.Contains(c[0].Body, "```diff") {
		t.Fatalf("advisory comment: %+v", c)
	}
	if out := sh(t, r.remote, "git", "branch", "--list", "hive-lite/*"); strings.TrimSpace(out) != "" {
		t.Fatalf("advisory pushed: %s", out)
	}
	r.tick(t)
	if len(r.fk.comments[2]) != 1 {
		t.Fatal("advisory repeated itself")
	}
	if err := r.a.forge.Merge(context.Background(), "o/r", 1, "x", "squash"); err == nil {
		t.Fatal("advisory allowed a merge")
	}
	if rows, _ := r.a.store.AuditTail(5); rows[len(rows)-1].Decision != "DENY" {
		t.Fatalf("deny not audited: %+v", rows)
	}
}

func TestDrainBackpressure(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.a.cfg.Governor.MaxOpenPRs = 1
	r.fk.issues[1] = &Issue{Number: 1, Title: "a", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.issues[2] = &Issue{Number: 2, Title: "b", Labels: []Label{{"hive/actionable"}}}
	r.fk.syncHeads(t, r.remote, "pending")
	r.tick(t)
	if len(r.fk.prs) != 1 || r.a.gov.load["o/r"] != "drain" {
		t.Fatalf("drain ignored: %d PRs, load %s", len(r.fk.prs), r.a.gov.load["o/r"])
	}
}

func TestInitAndConfigTemplate(t *testing.T) {
	d := t.TempDir()
	if err := cmdInit(d); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig(filepath.Join(d, "hive.toml")); err != nil {
		t.Fatalf("template does not load: %v", err)
	}
}

func TestRulesAskForRedGreen(t *testing.T) {
	for name, want := range map[string][]string{
		"worker":   {workerRules, "red then green", "see it fail", "static analysis"},
		"reviewer": {reviewerRules, "red-green", "git apply -R", "static analysis"},
	} {
		for _, w := range want[1:] {
			if !strings.Contains(want[0], w) {
				t.Errorf("%s rules lack %q", name, w)
			}
		}
	}
}

func TestPerRepoOpenPRCap(t *testing.T) {
	r := newRig(t, "auto-merge")
	r.a.cfg.Governor.MaxOpenPRs = 5
	r.a.cfg.Governor.MaxOpenPRsRepo = map[string]int{"o/r": 1}
	r.fk.issues[1] = &Issue{Number: 1, Title: "a", Labels: []Label{{"hive/actionable"}}}
	r.tick(t)
	r.fk.issues[2] = &Issue{Number: 2, Title: "b", Labels: []Label{{"hive/actionable"}}}
	r.fk.syncHeads(t, r.remote, "pending")
	r.tick(t)
	if len(r.fk.prs) != 1 || r.a.gov.load["o/r"] != "drain" {
		t.Fatalf("per-repo cap ignored: %d PRs, load %s", len(r.fk.prs), r.a.gov.load["o/r"])
	}
}

func TestConfigLoadsPeerRoster(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "hive-lite")
	schoolDir := filepath.Join(dir, "school")
	reefDir := filepath.Join(dir, "reef")
	os.MkdirAll(schoolDir, 0o755)
	os.MkdirAll(reefDir, 0o755)
	common := `
[labels]
[roles]
worker = ["fake"]
[agents.fake]
cmd = ["true"]
[sandbox]
engine = "local"
`
	os.WriteFile(filepath.Join(reefDir, "hive.toml"), []byte("[forge]\ntoken_env = \"T\"\nrepos = [\"o/reef-repo\"]\n"+common), 0o644)
	schoolCfg := filepath.Join(schoolDir, "hive.toml")
	os.WriteFile(schoolCfg, []byte("[forge]\ntoken_env = \"T\"\nrepos = [\"o/school-repo\"]\n"+common), 0o644)

	c, err := loadConfig(schoolCfg)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if r, ok := c.managedRepo("o/Reef-Repo"); !ok || r != "o/reef-repo" {
		t.Fatalf("sibling spoke repo not loaded: got %q %v (peer=%v)", r, ok, c.Forge.PeerRepos)
	}
	if _, ok := c.managedRepo("o/stranger"); ok {
		t.Fatal("unmanaged repo matched")
	}
}

func TestReviewParkOnlyOnRepeatedReviewFailures(t *testing.T) {
	for _, tc := range []struct {
		lastErr string
		parked  bool
	}{
		{"review failed (3): boom", true},
		{"review failed (2): boom", false},
		{"interrupted by a restart: context canceled", false},
		{"merges are paused", false},
		{"usage limit reached", false},
	} {
		r := newRig(t, "auto-merge")
		r.fk.issues[6] = &Issue{Number: 6, Title: "x", Labels: []Label{{"hive/actionable"}}}
		r.tick(t)
		r.fk.syncHeads(t, r.remote, "success")
		b := r.bead(t, 6)
		b.Retries, b.LastError, b.HeadSHA = 3, tc.lastErr, r.fk.onlyPR().Head.SHA
		if err := r.a.store.Save(b); err != nil {
			t.Fatal(err)
		}
		r.clearBackoff(t)
		r.tick(t)
		got := r.bead(t, 6)
		if parked := got.Stage == StNeedsHuman; parked != tc.parked {
			t.Fatalf("%q: parked=%v want %v: %+v", tc.lastErr, parked, tc.parked, got)
		}
	}
}
