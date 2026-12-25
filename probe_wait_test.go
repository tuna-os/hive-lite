package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A probe that outlives its test writes into the data directory while the
// test's cleanup removes it: "TempDir RemoveAll cleanup: directory not empty".
func TestRigWaitsForAProbeBeforeItRemovesItsData(t *testing.T) {
	done := filepath.Join(t.TempDir(), "done")
	t.Run("rig", func(t *testing.T) {
		r := newRig(t, "auto-merge")
		r.a.cfg.Agents["fake"].Cmd = []string{"sh", "-c", "cat >/dev/null; sleep 1; touch '" + done + "'"}
		roles := r.a.gov.roles
		roles.coolMu.Lock()
		roles.cool["fake"] = time.Now().Add(16 * time.Hour)
		roles.coolMu.Unlock()
		r.tick(t)
	})
	if _, err := os.Stat(done); err != nil {
		t.Fatalf("the probe was still running when the rig was gone: %v", err)
	}
}
