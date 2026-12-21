package agentstep

import (
	"testing"

	"github.com/hivecommons/hive/crux/api"
	"github.com/hivecommons/hive/crux/sandbox"
)

// A pod log carries stderr too: a warning with JSON in it, before or after the
// result, must not hide the result.
func TestClaudeResultBesideWarnings(t *testing.T) {
	warn := "id: cannot find name for user ID 1000\n[claude-code:unrecognized_model] {\"model\":\"claude-opus-5-6\",\"query_source\":\"sdk\"}\n"
	result := `{"type":"result","subtype":"success","is_error":false,"result":"done {\"a\":1}","num_turns":3,"usage":{"output_tokens":7}}` + "\n"
	for name, out := range map[string]string{"before": warn + result, "after": result + warn, "json line": "{\"level\":\"warn\"}\n" + result, "alone": result} {
		got := claudeBackend{}.Parse(Spec{}, sandbox.Result{Stdout: out}, nil)
		if got.Status != "" || got.Turns != 3 || got.Usage.OutputTokens != 7 {
			t.Errorf("%s: %+v", name, got)
		}
	}
	if got := (claudeBackend{}).Parse(Spec{}, sandbox.Result{Stdout: warn}, nil); got.Status != api.StepBackendError {
		t.Errorf("a warning alone: %+v", got)
	}
}
