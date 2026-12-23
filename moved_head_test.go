package main

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func moveDuringRun(t *testing.T, r *rig, branch, moves, then string) {
	t.Helper()
	conflictWorker(t, r, fmt.Sprintf(`echo resolved > README.md
if %s; then
  d=$(mktemp -d '%s/moveXXXXXX')
  git clone -q -b '%s' '%s' "$d" >/dev/null 2>&1
  git -C "$d" -c user.name=h -c user.email=h@h commit -q --allow-empty -m moved
  git -C "$d" push -q origin HEAD >/dev/null 2>&1
  %s
fi`, moves, t.TempDir(), branch, r.remote, then), "Kept both sides.")
}

func restart(t *testing.T, r *rig) {
	t.Helper()
	if err := r.a.store.Close(); err != nil {
		t.Fatal(err)
	}
	st, err := openStore(filepath.Join(r.a.cfg.DataDir, "hive.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.ClearLeases(); err != nil {
		t.Fatal(err)
	}
	r.a.store, r.a.forge = st, &Forge{gh: r.a.gh, cfg: r.a.cfg, store: st}
	r.a.wire()
}

func TestMovedHeadCostsNoRound(t *testing.T) {
	for _, why := range []string{"conflict", "ci"} {
		t.Run(why, func(t *testing.T) {
			r := newRig(t, "auto-merge")
			pr := approvedPR(t, r)
			state, then, hint := "build-red", ":", "work that you do not"
			if why == "conflict" {
				state, then, hint = "", "git fetch -q '"+r.remote+"' '"+pr.Head.Ref+"' >/dev/null 2>&1", "tip is behind"
				r.pushToMain(t, "README.md", "a conflicting line on main")
				r.fk.conflict = true
			}
			r.fk.syncHeads(t, r.remote, state)
			old := pr.Head.SHA
			once := filepath.Join(t.TempDir(), "moved")
			moveDuringRun(t, r, pr.Head.Ref, "mkdir '"+once+"' 2>/dev/null", then)
			remoteHead := func() string { return strings.TrimSpace(sh(t, r.remote, "git", "rev-parse", pr.Head.Ref)) }
			for i := 0; i < 6 && remoteHead() == old; i++ {
				r.clearBackoff(t)
				r.tick(t)
			}
			moved := remoteHead()
			b := r.bead(t, 7)
			if moved == old || !strings.Contains(strings.Join(strings.Fields(b.LastError), " "), hint) {
				t.Fatalf("no rejected push: %+v", b)
			}
			if b.Retries != 0 || b.ConflictRounds != 0 || b.ConflictTotal != 0 || b.Escalated {
				t.Fatalf("the moved head was charged: %+v", b)
			}
			if wait := time.Until(time.Unix(b.BackoffUntil, 0)); wait > movedHeadWait {
				t.Fatalf("backoff after a moved head is %s", wait)
			}

			r.fk.syncHeads(t, r.remote, state)
			for i := 0; i < 6 && remoteHead() == moved; i++ {
				r.clearBackoff(t)
				r.tick(t)
			}
			if ps := parents(t, r.remote, pr.Head.Ref); remoteHead() == moved || len(ps) == 0 || ps[0] != moved {
				t.Fatalf("the next round did not start from the moved head %s: parents %v, %+v", short(moved), ps, r.bead(t, 7))
			}
		})
	}
}

func TestRepeatedRejectionAtOneHeadIsCharged(t *testing.T) {
	for _, restarts := range []bool{false, true} {
		t.Run(fmt.Sprintf("restarts=%v", restarts), func(t *testing.T) {
			r := newRig(t, "auto-merge")
			pr := approvedPR(t, r)
			r.pushToMain(t, "README.md", "a conflicting line on main")
			r.fk.conflict = true
			r.fk.syncHeads(t, r.remote, "")
			moveDuringRun(t, r, pr.Head.Ref, "true", ":")
			runs, max := roleRuns(t, r, "worker"), r.a.cfg.Governor.MaxRetries
			for i := 0; i < 4*max && !r.bead(t, 7).Escalated; i++ {
				if restarts {
					restart(t, r)
				}
				r.clearBackoff(t)
				r.tick(t)
			}
			if b := r.bead(t, 7); !b.Escalated || b.ConflictRounds != max {
				t.Fatalf("rejections at one head did not reach the cap: %+v", b)
			}
			if n := roleRuns(t, r, "worker") - runs; n != max+1 {
				t.Fatalf("%d rounds at one head, want one free and %d charged", n, max)
			}
		})
	}
}

func TestPushErrMovedHead(t *testing.T) {
	for out, want := range map[string]bool{
		"To https://x/o/r.git\n ! [rejected]            HEAD -> hive-lite/7 (non-fast-forward)\nerror: failed to push some refs": true,
		"To https://x/o/r.git\n ! [rejected]            HEAD -> hive-lite/7 (fetch first)\nerror: failed to push some refs":      true,
		" ! [remote rejected] HEAD -> hive-lite/7 (protected branch hook declined)":                                              false,
		"remote:  ! [rejected] HEAD -> x (non-fast-forward)":                                                                     false,
		"error: failed to push some refs": false,
	} {
		if got := errors.Is(pushErr(errors.New("exit status 1"), out), errHeadMoved); got != want {
			t.Errorf("moved = %v, want %v: %q", got, want, out)
		}
	}
}
