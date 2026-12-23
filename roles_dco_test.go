package main

import (
	"strings"
	"testing"
)

func TestDeciderPromptDCOWaiverOnlyWhereWaived(t *testing.T) {
	cfg := &Config{}
	var sizes []string
	for repo, want := range map[string]bool{"tuna-os/hive": true, "tuna-os/hive-operator": false, "tuna-os/tunaOS": false} {
		got := strings.Contains(buildDeciderPrompt(cfg, deciderInput{Repo: repo, Issue: &Issue{Title: "t"}}, deciderLimits{}, &sizes), "DCO is waived in this repository")
		if got != want {
			t.Errorf("%s: waiver in prompt = %v, want %v", repo, got, want)
		}
	}
}
