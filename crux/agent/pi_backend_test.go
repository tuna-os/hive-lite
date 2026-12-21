package agent

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/hivecommons/hive/crux/config"
	"github.com/hivecommons/hive/crux/internal/testutil"
)

const piIdlePane = `╭──────────────────────────────────────────────╮
│ pi coding agent                              │
╰──────────────────────────────────────────────╯

↑37k ↓20k R756k CH99.6% $0.013 5.9%/1.0M (auto)
`

func TestPiPaneReadiness(t *testing.T) {
	if piContextMarker != "%/" {
		t.Fatalf("piContextMarker = %q, want %%/", piContextMarker)
	}
	if !paneHasCLIMarker(piIdlePane) {
		t.Fatal("paneHasCLIMarker must recognise a live pi pane")
	}
	if !paneShowsInputPrompt(piIdlePane) {
		t.Fatal("paneShowsInputPrompt must treat a live pi status bar as input-ready")
	}
}

func TestDockerfileInstallsPiCLI(t *testing.T) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	dockerfile := filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", "Dockerfile"))
	body, err := os.ReadFile(dockerfile)
	if errors.Is(err, fs.ErrNotExist) {
		// src/Dockerfile belongs to the hive root module; absent when the crux
		// module is built standalone (hivecommons/crux).
		testutil.SkipUnlessRequired(t, "src/Dockerfile is not part of the crux module (standalone build)")
	}
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	text := string(body)
	for _, want := range []string{
		"ARG PI_VERSION=", "@earendil-works/pi-coding-agent@${PI_VERSION}",
		// The Kiro API-key provider ships pinned and loads via piLaunchCmd.
		"ARG PI_KIRO_API_VERSION=", "\"pi-kiro-api@${PI_KIRO_API_VERSION}\"",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("Dockerfile must install pi CLI; missing %q", want)
		}
	}
}

func TestPiLaunchCommandPassesModelFlag(t *testing.T) {
	withPiKiroExtensionDir(t, filepath.Join(t.TempDir(), "absent"))
	if got, want := backendLaunchCmd("pi", "gpt-5.6-luna", "pi", false, ""), "pi --model gpt-5.6-luna"; got != want {
		t.Fatalf("pi launch path must invoke pi with --model: got %q, want %q", got, want)
	}
	// An empty model omits the flag rather than emitting a bare --model.
	if got, want := backendLaunchCmd("pi", "", "pi", false, ""), "pi"; got != want {
		t.Fatalf("pi launch with no model = %q, want %q", got, want)
	}
}

func TestPiHeapLimitIsOptIn(t *testing.T) {
	t.Setenv("HIVE_PI_MAX_OLD_SPACE_SIZE_MIB", "")
	m := NewManager(map[string]config.AgentConfig{
		"pi-agent": {Backend: "pi"},
		"other":    {Backend: "claude"},
	}, discardLogger(), ProjectContext{})
	piAgent := m.agents["pi-agent"]
	if got := m.buildEnvPrefix(piAgent); strings.Contains(got, "NODE_OPTIONS") {
		t.Fatalf("unset heap limit changed pi environment: %q", got)
	}

	t.Setenv("HIVE_PI_MAX_OLD_SPACE_SIZE_MIB", "768")
	m = NewManager(map[string]config.AgentConfig{
		"pi-agent": {Backend: "pi"},
		"other":    {Backend: "claude"},
	}, discardLogger(), ProjectContext{})
	t.Setenv("NODE_OPTIONS", "--use-openssl-ca --require=/opt/proxy/bootstrap.js")
	if got := m.buildEnvPrefix(m.agents["pi-agent"]); !strings.Contains(got, "--max-old-space-size=768") {
		t.Fatalf("configured pi environment = %q, want V8 heap cap", got)
	}
	if got := m.buildEnvPrefix(m.agents["pi-agent"]); !strings.Contains(got, "NODE_OPTIONS='--use-openssl-ca --require=/opt/proxy/bootstrap.js --max-old-space-size=768'") {
		t.Errorf("configured pi environment = %q, want existing Node options preserved with V8 heap cap", got)
	}
	if got := strings.Count(m.buildEnvPrefix(m.agents["pi-agent"]), "NODE_OPTIONS="); got != 1 {
		t.Errorf("pi environment contains %d NODE_OPTIONS assignments, want one", got)
	}
	if got := m.buildEnvPrefix(m.agents["other"]); strings.Contains(got, "NODE_OPTIONS") {
		t.Fatalf("pi heap limit leaked to non-pi backend: %q", got)
	}
}

func TestMaxConcurrentSessionsRejectsAdditionalStart(t *testing.T) {
	t.Setenv("HIVE_MAX_CONCURRENT_SESSIONS", "")
	unlimited := NewManager(nil, discardLogger(), ProjectContext{})
	if unlimited.maxConcurrentSessions != 0 {
		t.Fatalf("unset host session limit = %d, want disabled", unlimited.maxConcurrentSessions)
	}

	t.Setenv("HIVE_MAX_CONCURRENT_SESSIONS", "1")
	m := NewManager(map[string]config.AgentConfig{
		"running": {Backend: "claude"},
		"waiting": {Backend: "pi"},
	}, discardLogger(), ProjectContext{})
	m.agents["running"].State = StateRunning
	if err := m.Start(context.Background(), "waiting"); err == nil || !strings.Contains(err.Error(), "max concurrent sessions") {
		t.Fatalf("Start error = %v, want host session limit refusal", err)
	}
}

func TestLeasedRestartHonorsHostSessionLimit(t *testing.T) {
	m := NewManager(map[string]config.AgentConfig{
		"running": {Backend: "claude"},
		"waiting": {Backend: "pi"},
	}, discardLogger(), ProjectContext{})
	m.maxConcurrentSessions = 1
	m.agents["running"].State = StateRunning
	m.mu.Lock()
	err := m.launchInTmuxLeasedLocked(context.Background(), m.agents["waiting"], "waiting", "", false)
	m.mu.Unlock()
	if err == nil || !strings.Contains(err.Error(), "max concurrent sessions") {
		t.Fatalf("restart launch error = %v, want host session limit refusal", err)
	}
}

func withPiKiroExtensionDir(t *testing.T, dir string) {
	t.Helper()
	prev := piKiroExtensionDir
	piKiroExtensionDir = dir
	t.Cleanup(func() { piKiroExtensionDir = prev })
}

func TestPiLaunchCommandLoadsImageKiroProvider(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "pi-kiro-api")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"name":"pi-kiro-api"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	withPiKiroExtensionDir(t, dir)
	want := "pi --model kiro-api-key/claude-sonnet-4.5 -e " + dir
	if got := backendLaunchCmd("pi", "kiro-api-key/claude-sonnet-4.5", "pi", false, ""); got != want {
		t.Fatalf("default pi launch must load the image pi-kiro-api provider: got %q, want %q", got, want)
	}
	if got := toolRulesToLaunchCmd("pi", "kiro-api-key/claude-sonnet-4.5", "pi", &config.ToolsConfig{}, false, ""); got != want {
		t.Fatalf("tools-config pi launch must load the image pi-kiro-api provider: got %q, want %q", got, want)
	}
}

func TestPiLaunchCommandSkipsMissingKiroProvider(t *testing.T) {
	// A failed image install leaves no package: pi must still launch, without
	// an -e flag pointing at a path that does not exist.
	withPiKiroExtensionDir(t, filepath.Join(t.TempDir(), "pi-kiro-api"))
	if got, want := toolRulesToLaunchCmd("pi", "m", "pi", &config.ToolsConfig{}, false, ""), "pi --model m"; got != want {
		t.Fatalf("pi launch without the provider package = %q, want %q", got, want)
	}
}
