package main

import (
	"context"
	"testing"
)

func TestOpenPRsOnlyMapsExactHiveLiteBranches(t *testing.T) {
	r := newRig(t, "auto-merge")
	makePR := func(number int, ref string) PRState {
		p := PRState{PR: PR{Number: number}, State: "open"}
		p.Head.Ref = ref
		p.Head.Repo = &struct {
			FullName string `json:"full_name"`
		}{"o/r"}
		return p
	}

	r.fk.listPRs = []PRState{
		makePR(152, "hive-lite/152-prune-experiment-testing"),
		makePR(7, "hive-lite/7"),
	}
	ours, all, err := r.a.forge.OpenPRs(context.Background(), "o/r")
	if err != nil {
		t.Fatal(err)
	}
	if len(ours) != 1 || ours[7] == nil || ours[152] != nil {
		t.Fatalf("hive-lite PRs = %v, want only issue 7", ours)
	}
	if len(all) != 2 || all[152] == nil || all[7] == nil {
		t.Fatalf("all PRs = %v, want PRs 152 and 7", all)
	}
}

func TestOpenPRsPrefersExactBranchOverSuffixedBranch(t *testing.T) {
	exact := PRState{PR: PR{Number: 152}, State: "open"}
	exact.Head.Ref = "hive-lite/152"
	exact.Head.Repo = &struct {
		FullName string `json:"full_name"`
	}{"o/r"}
	suffixed := PRState{PR: PR{Number: 153}, State: "open"}
	suffixed.Head.Ref = "hive-lite/152-x"
	suffixed.Head.Repo = &struct {
		FullName string `json:"full_name"`
	}{"o/r"}
	for _, list := range [][]PRState{{exact, suffixed}, {suffixed, exact}} {
		r := newRig(t, "auto-merge")
		r.fk.listPRs = list
		ours, _, err := r.a.forge.OpenPRs(context.Background(), "o/r")
		if err != nil {
			t.Fatal(err)
		}
		if got := ours[152]; got == nil || got.Number != 152 {
			t.Fatalf("for API order %v, issue 152 PR = %+v, want exact-branch PR #152", []int{list[0].Number, list[1].Number}, got)
		}
	}
}
