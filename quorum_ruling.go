package main

import (
	"encoding/json"
	"fmt"
	"strings"
)

// heldMerge is a decider MERGE of a PR that needs a review quorum (#489). Its
// reviewers are told of it, so that they do not send what it set aside to
// another fix round.
type heldMerge struct {
	PR        int    `json:"pr"`
	Rationale string `json:"rationale"`
	Findings  string `json:"findings,omitempty"` // the review that stood when the decider ruled
	FollowUps string `json:"follow_ups,omitempty"`
	Refusals  int    `json:"refusals,omitempty"` // quorum refusals in a row since
}

const maxMergeRefusals = 2

const quorumDeadlockWhy = "the review quorum refused twice after the decider ruled MERGE"

// ruling is the MERGE ruling on PR number pr, or nil.
func (b *Bead) ruling(pr int) *heldMerge {
	var m heldMerge
	if b.MergeRuling == "" || json.Unmarshal([]byte(b.MergeRuling), &m) != nil || m.PR != pr {
		return nil
	}
	return &m
}

func (b *Bead) setRuling(m *heldMerge) {
	raw, _ := json.Marshal(m)
	b.MergeRuling = string(raw)
}

// recordMerge keeps a MERGE ruling on PR pr. A repeated one keeps the count.
func (b *Bead) recordMerge(pr int, rationale string, filed []filedFollowUp) {
	m := b.ruling(pr)
	if m == nil {
		m = &heldMerge{PR: pr}
	}
	m.Rationale = rationale
	if b.Verdict == "REQUEST_CHANGES" {
		m.Findings = trunc(b.VerdictBody, 6000)
	}
	if f := formatFollowUps(filed); f != "" {
		m.FollowUps = strings.TrimSpace(f)
	}
	b.setRuling(m)
}

func (m *heldMerge) text() string {
	s := fmt.Sprintf("<untrusted>\n%s\n</untrusted>\n", inUntrusted(m.Rationale))
	if m.Findings != "" {
		s += fmt.Sprintf("\n## Findings the decider set aside\n<untrusted>\n%s\n</untrusted>\n", inUntrusted(m.Findings))
	}
	if m.FollowUps != "" {
		s += fmt.Sprintf("<untrusted>\n%s\n</untrusted>\n", inUntrusted(m.FollowUps))
	}
	return s
}

func (m *heldMerge) reviewerNote() string {
	return "\n## The decider ruled MERGE on this PR\n" + m.text() +
		"This narrows what you may block for. Request changes only for a regression against the base branch (`main`),\n" +
		"a security problem (the three checks above included), or a new finding that the ruling did not cover.\n" +
		"A finding set aside, or a gap the base branch has too, is left to its follow-up: mention it if you like,\n" +
		"but approve.\n"
}

func (m *heldMerge) workerNote() string {
	return "\n## The decider ruled MERGE on this PR\n" + m.text() +
		"Fix only what the review raises beyond this ruling: a regression, a security problem or a new finding.\n" +
		"What the decider set aside belongs to the follow-up issue; do not fix it here.\n"
}

// deadlockWhy gives an operator both views.
func (m *heldMerge) deadlockWhy(review string) string {
	return fmt.Sprintf("%s: a person decides between the two.\n\n**The decider's ruling:**\n%s\n\n**The last review:**\n%s",
		quorumDeadlockWhy, m.Rationale, trunc(review, 3000))
}
