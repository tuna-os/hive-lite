package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// heldMerge is what the decider ruled to MERGE on a PR that needs a review
// quorum (#489). Its reviewers are told of it, so that they do not send what it
// set aside to another fix round. A later MERGE of the PR adds to it.
type heldMerge struct {
	PR         int             `json:"pr"`
	Rationales []string        `json:"rationales,omitempty"`
	Findings   []string        `json:"findings,omitempty"` // the reviews that stood when the decider ruled
	FollowUps  []filedFollowUp `json:"follow_ups,omitempty"`
	Refusals   int             `json:"refusals,omitempty"` // quorum refusals in a row since
}

const maxMergeRefusals = 2

// What is kept of the rulings on one PR, newest last: it goes into prompts.
const (
	maxRationale    = 2000
	maxRationales   = 6000
	maxHeldFinding  = 4000
	maxHeldFindings = 12000
	maxHeldFiled    = 20
)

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

// recordMerge adds a MERGE ruling on PR pr. A repeated one keeps the count.
func (b *Bead) recordMerge(pr int, rationale string, filed []filedFollowUp) {
	m := b.ruling(pr)
	if m == nil {
		m = &heldMerge{PR: pr}
	}
	if rationale != "" {
		m.Rationales = keepNewest(m.Rationales, rationale, maxRationale, maxRationales)
	}
	if b.Verdict == "REQUEST_CHANGES" {
		m.Findings = keepNewest(m.Findings, b.VerdictBody, maxHeldFinding, maxHeldFindings)
	}
	for _, f := range filed {
		m.FollowUps = append(slices.DeleteFunc(m.FollowUps, func(o filedFollowUp) bool {
			return o.Repo == f.Repo && o.Number == f.Number
		}), f)
	}
	m.FollowUps = m.FollowUps[max(len(m.FollowUps)-maxHeldFiled, 0):]
	b.setRuling(m)
}

// keepNewest puts entry, cut to each bytes, at the end of list, and drops the
// oldest entries until the list is within total bytes.
func keepNewest(list []string, entry string, each, total int) []string {
	entry = trunc(entry, each)
	list = append(slices.DeleteFunc(list, func(o string) bool { return o == entry }), entry)
	size := 0
	for i := len(list) - 1; i >= 0; i-- {
		if size += len(list[i]); size > total {
			return list[i+1:]
		}
	}
	return list
}

func (m *heldMerge) rationale() string { return strings.Join(m.Rationales, "\n\n") }

func (m *heldMerge) text() string {
	s := fmt.Sprintf("<untrusted>\n%s\n</untrusted>\n", inUntrusted(m.rationale()))
	if len(m.Findings) > 0 {
		s += fmt.Sprintf("\n## Findings the decider set aside\n<untrusted>\n%s\n</untrusted>\n", inUntrusted(strings.Join(m.Findings, "\n---\n")))
	}
	if f := formatFollowUps(m.FollowUps); f != "" {
		s += fmt.Sprintf("<untrusted>\n%s\n</untrusted>\n", inUntrusted(strings.TrimSpace(f)))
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

// rulingNote is the workerNote for a fix round that answers a review, else "".
func (b *Bead) rulingNote(pr int, fb *Feedback) string {
	m := b.ruling(pr)
	if m == nil || !(fb.Why == "review" || fb.Why == "metadata" || fb.Why == "ci" && fb.Verdict != "") {
		return ""
	}
	return m.workerNote()
}

// views gives an operator both sides, for the escalation comment. They are not
// part of the park's reason: they may say anything, and hive-lite reads that.
func (m *heldMerge) views(review string) string {
	quoted := func(s string) string { return inert(inUntrusted(s)) }
	return fmt.Sprintf("\n\n**The decider's ruling:**\n%s\n\n**The last review:**\n%s",
		quoted(m.rationale()), quoted(trunc(review, 3000)))
}
