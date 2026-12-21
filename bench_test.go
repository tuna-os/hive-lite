package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestBenchReplay replays issues another factory (the full Hive) already
// solved: each case starts from the PR's base commit with the real issue
// text, runs hive-lite's worker and reviewer offline (fake forge, local
// remote; nothing is posted anywhere) and appends one JSON line of metrics.
//
//	LITE_BENCH_CASES=cases.json LITE_BENCH_OUT=results.jsonl \
//	CLAUDE_CODE_OAUTH_TOKEN=... [LITE_REAL_PODMAN_IMAGE=img] go test -run BenchReplay -timeout 0
//
// cases.json: [{"repo","issue","title","body","base_sha","ref_pr","ref_files":[...],
// "ref_additions","ref_deletions","ref_hours","ref_commits","mirror": "/path/to/bare.git"}]
type benchCase struct {
	Repo     string   `json:"repo"`
	Issue    int      `json:"issue"`
	Title    string   `json:"title"`
	Body     string   `json:"body"`
	BaseSHA  string   `json:"base_sha"`
	RefPR    int      `json:"ref_pr"`
	RefFiles []string `json:"ref_files"`
	RefAdd   int      `json:"ref_additions"`
	RefDel   int      `json:"ref_deletions"`
	RefHours float64  `json:"ref_hours"`
	RefCmts  int      `json:"ref_commits"`
	Mirror   string   `json:"mirror"`
	RefHead  string   `json:"ref_head"` // the merged PR's head sha: must be absent
}

type benchResult struct {
	Repo        string   `json:"repo"`
	Issue       int      `json:"issue"`
	RefPR       int      `json:"ref_pr"`
	Engine      string   `json:"engine"`
	Model       string   `json:"model"`
	OK          bool     `json:"ok"`
	Error       string   `json:"error,omitempty"`
	WorkerSec   float64  `json:"worker_sec"`
	ReviewerSec float64  `json:"reviewer_sec"`
	TotalSec    float64  `json:"total_sec"`
	CostUSD     float64  `json:"cost_usd"`
	Verdict     string   `json:"verdict"`
	Files       []string `json:"files"`
	Additions   int      `json:"additions"`
	Deletions   int      `json:"deletions"`
	FileJaccard float64  `json:"file_jaccard"` // overlap with the files the merged PR touched
	RefFiles    []string `json:"ref_files"`
	RefAdd      int      `json:"ref_additions"`
	RefDel      int      `json:"ref_deletions"`
	RefHours    float64  `json:"ref_hours"`
	RefCommits  int      `json:"ref_commits"`
	ForgeWrites int      `json:"forge_writes"`
	Tokens      int64    `json:"tokens_total"` // in + out + cache read + cache write
	TokensOut   int64    `json:"tokens_out"`
}

func TestBenchReplay(t *testing.T) {
	casesPath := os.Getenv("LITE_BENCH_CASES")
	if casesPath == "" || os.Getenv("CLAUDE_CODE_OAUTH_TOKEN") == "" {
		t.Skip("set LITE_BENCH_CASES and CLAUDE_CODE_OAUTH_TOKEN")
	}
	var cases []benchCase
	b, err := os.ReadFile(casesPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &cases); err != nil {
		t.Fatal(err)
	}
	outPath := os.Getenv("LITE_BENCH_OUT")
	if outPath == "" {
		outPath = "bench-results.jsonl"
	}
	out, err := os.OpenFile(outPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	model := os.Getenv("LITE_BENCH_MODEL")
	if model == "" {
		model = "claude-sonnet-5-5"
	}
	for _, c := range cases {
		t.Run(strings.ReplaceAll(c.Repo, "/", "_")+"-"+strconv.Itoa(c.Issue), func(t *testing.T) {
			res := runBenchCase(t, c, model)
			line, _ := json.Marshal(res)
			out.Write(append(line, '\n'))
			t.Logf("%s#%d ok=%v %0.fs $%.3f verdict=%s jaccard=%.2f files=%v", c.Repo, c.Issue, res.OK, res.TotalSec, res.CostUSD, res.Verdict, res.FileJaccard, res.Files)
		})
	}
}

func runBenchCase(t *testing.T, c benchCase, model string) benchResult {
	res := benchResult{Repo: c.Repo, Issue: c.Issue, RefPR: c.RefPR, Model: model, RefFiles: c.RefFiles,
		RefAdd: c.RefAdd, RefDel: c.RefDel, RefHours: c.RefHours, RefCommits: c.RefCmts}
	r := newRig(t, "auto-merge")
	// Point the rig's remote o/r at the real repo, reset to the base commit.
	// Only the base commit's history may exist in the replay remote: a full
	// clone would carry the merged fix on other refs (and as loose objects),
	// and an agent can find it with git log --all.
	_ = os.RemoveAll(r.remote)
	sh(t, c.Mirror, "git", "update-ref", "refs/heads/hive-lite-bench-base", c.BaseSHA)
	sh(t, filepath.Dir(r.remote), "git", "clone", "-q", "--bare", "--no-local", "--no-tags", "--single-branch",
		"--branch", "hive-lite-bench-base", "file://"+c.Mirror, r.remote)
	sh(t, r.remote, "git", "branch", "-m", "hive-lite-bench-base", "main")
	sh(t, r.remote, "git", "symbolic-ref", "HEAD", "refs/heads/main")
	if refs := strings.Fields(sh(t, r.remote, "git", "for-each-ref", "--format=%(refname)")); len(refs) != 1 {
		t.Fatalf("replay remote leaks refs: %v", refs)
	}
	if c.RefHead != "" {
		if err := exec.Command("git", "--git-dir="+r.remote, "cat-file", "-e", c.RefHead).Run(); err == nil {
			t.Fatalf("replay remote contains the reference PR head %s", c.RefHead)
		}
	}
	r.realClaude(t)
	r.a.cfg.Agents["claude"].Model = model
	r.a.cfg.Agents["claude"].PriceInMTok, r.a.cfg.Agents["claude"].PriceOutMTk = 3, 15
	r.a.cfg.Governor.RunTimeoutSec, r.a.cfg.Governor.IdleTimeoutSec = 1200, 300
	res.Engine = "local"
	if img := os.Getenv("LITE_REAL_PODMAN_IMAGE"); img != "" {
		r.a.cfg.Sandbox.Engine, r.a.cfg.Sandbox.Image, r.a.cfg.Sandbox.ProxyHost = "podman", img, "169.254.1.2"
		res.Engine = "podman"
	}
	r.fk.issues[c.Issue] = &Issue{Number: c.Issue, Title: c.Title, Body: c.Body, Labels: []Label{{"hive/actionable"}}}

	t0 := time.Now()
	r.tick(t)
	res.WorkerSec = time.Since(t0).Seconds()
	pr := r.fk.onlyPR()
	if pr == nil {
		b := r.bead(t, c.Issue)
		res.Error = b.LastError
		res.TotalSec = res.WorkerSec
		res.CostUSD = spend(r)
		res.Tokens, res.TokensOut = tokens(r)
		return res
	}
	r.fk.syncHeads(t, r.remote, "success")
	t1 := time.Now()
	r.tick(t)
	res.ReviewerSec = time.Since(t1).Seconds()
	res.TotalSec = time.Since(t0).Seconds()
	b := r.bead(t, c.Issue)
	res.Verdict, res.OK = b.Verdict, true
	res.CostUSD = spend(r)
	branch := branchFor(c.Issue)
	res.Files = strings.Fields(sh(t, r.remote, "git", "diff", "--name-only", c.BaseSHA, branch))
	stat := sh(t, r.remote, "git", "diff", "--numstat", c.BaseSHA, branch)
	for _, ln := range strings.Split(strings.TrimSpace(stat), "\n") {
		f := strings.Fields(ln)
		if len(f) >= 2 {
			res.Additions += atoiSafe(f[0])
			res.Deletions += atoiSafe(f[1])
		}
	}
	res.FileJaccard = jaccard(res.Files, c.RefFiles)
	res.ForgeWrites = len(r.fk.writes)
	res.Tokens, res.TokensOut = tokens(r)
	return res
}

func tokens(r *rig) (total, out int64) {
	_ = r.a.store.db.QueryRow(`SELECT COALESCE(SUM(tokens_in+tokens_out+tokens_cache_read+tokens_cache_write),0),
		COALESCE(SUM(tokens_out),0) FROM runs`).Scan(&total, &out)
	return
}

func spend(r *rig) float64 {
	v, _ := r.a.store.SpendSince(time.Unix(0, 0))
	return v
}

func atoiSafe(s string) int {
	n := 0
	for _, ch := range s {
		if ch < '0' || ch > '9' {
			return n
		}
		n = n*10 + int(ch-'0')
	}
	return n
}

func jaccard(a, b []string) float64 {
	if len(a) == 0 && len(b) == 0 {
		return 1
	}
	set := map[string]int{}
	for _, x := range a {
		set[x] |= 1
	}
	for _, x := range b {
		set[x] |= 2
	}
	inter := 0
	for _, v := range set {
		if v == 3 {
			inter++
		}
	}
	return float64(inter) / float64(len(set))
}
