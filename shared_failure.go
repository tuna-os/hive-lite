package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
)

// sharedFailure is a failed check that other open PRs fail in the same way.
type sharedFailure struct {
	ID               int64 // of the check on this PR's head
	Check, Signature string
	PRs              []int
}

// quietFailure stands for the signature of a log that has nothing but wrapper
// lines. It is recorded, to tell a gate apart, and never shared by itself.
const quietFailure = "wrappers-only"

// maxSharedPeers bounds how many other PRs are named for one check, and
// maxSharedChecks how many failed checks have their logs compared.
const maxSharedPeers, maxSharedChecks = 5, 10

// sharedWait bounds the wait for a failed check's workflow run to end, and
// sightingsKept how long a failure counts as evidence.
const sharedWait, sightingsKept = 30 * time.Minute, 24 * time.Hour
const maxStoredFailureLines = 64 << 10

// sharedWaitMark says why an item waits. ciOnlyMark ends the "made no change" of
// a round that had nothing but failed checks to answer. sharedRerunMark leads
// such a result while a shared re-run carries it, so that a pass can drop it.
const (
	sharedWaitMark  = "waiting to re-run a failure other PRs share: "
	sharedRerunMark = "re-ran a failure other PRs share after: "
	ciOnlyMark      = "the round was about failed checks alone"
)

// ciOnly tells whether a round has nothing but failed checks to answer.
func (f *Feedback) ciOnly() bool { return f.Why == "ci" && f.Verdict == "" }

// soloRerunMark is sharedRerunMark for a re-run that no other PR's failure asked
// for, and failedAfterRerun tells a ruling that such a re-run did not help.
const (
	soloRerunMark    = "re-ran the failed checks after: "
	failedAfterRerun = "The checks also failed after a re-run on this head."
)

// carriesNoChange tells whether LastError is the result of such a round, kept
// over a re-run. It counts against no other round.
func carriesNoChange(b *Bead) bool {
	return strings.HasPrefix(b.LastError, sharedRerunMark) || strings.HasPrefix(b.LastError, soloRerunMark)
}

// redOnHead tells whether a check that is not required still stops the merge
// gate, though CI counts as passed. The E2E proof gate has its own handling.
func (g *Governor) redOnHead(ctx context.Context, repo, base string, ci CI) bool {
	if g.cfg.requiredChecksOnly(repo) {
		return false
	}
	red, _ := g.cfg.proofGate(repo, ci.HeadFailures).split(ci.HeadFailures)
	return len(failedCheckNames(g.forge.notOnBase(ctx, repo, base, red))) > 0
}

// unchangedOnCI tells whether the last round had nothing but failed checks to
// answer and made no change.
func unchangedOnCI(b *Bead) bool {
	return strings.Contains(b.LastError, errNoChange.Error()) && strings.HasSuffix(b.LastError, ciOnlyMark)
}

// signedLog is how much of a check's log is signed: all of it, as far as it is
// fetched. Two logs that differ only past an excerpt are not alike.
const signedLog = 8 << 20

// The failures seen on PR heads. A re-run, a new head or a merge takes a failed
// check off GitHub's list, and it stays evidence for the next PR. So a failure
// is recorded before hive-lite itself moves the head.
const sharedSchema = `
CREATE TABLE IF NOT EXISTS failure_sightings (
    repo TEXT NOT NULL,
    base TEXT NOT NULL,
    check_name TEXT NOT NULL,
    signature TEXT NOT NULL,
    marked_lines TEXT NOT NULL DEFAULT '',
    pr INTEGER NOT NULL,
    head TEXT NOT NULL,
    at INTEGER NOT NULL,             -- first seen
    PRIMARY KEY (repo, pr, head, check_name, signature)
);
CREATE TABLE IF NOT EXISTS failure_waits (
    repo TEXT NOT NULL,
    pr INTEGER NOT NULL,
    head TEXT NOT NULL,
    at INTEGER NOT NULL,             -- when the item began to wait
    PRIMARY KEY (repo, pr, head)
);
CREATE TABLE IF NOT EXISTS failure_tracked (
    repo TEXT NOT NULL,
    pr INTEGER NOT NULL,
    check_name TEXT NOT NULL,
    signature TEXT NOT NULL,
    issue INTEGER NOT NULL,          -- the issue the PR waited on for this failure
    PRIMARY KEY (repo, pr, check_name, signature)
);`

func (s *Store) sawFailure(repo, base, check, sig string, lines []string, pr int, head string) {
	_, err := s.db.Exec(`DELETE FROM failure_sightings WHERE at < ?`, time.Now().Add(-sightingsKept).Unix())
	if err == nil {
		var marked string
		if len(lines) > 0 {
			encoded, encodeErr := json.Marshal(lines)
			if encodeErr != nil {
				err = encodeErr
			} else if len(encoded) <= maxStoredFailureLines {
				marked = string(encoded)
			}
		}
		if err == nil {
			_, err = s.db.Exec(`INSERT OR IGNORE INTO failure_sightings (repo, base, check_name, signature, marked_lines, pr, head, at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
				repo, base, check, sig, marked, pr, head, time.Now().Unix())
		}
	}
	if err != nil {
		log.Printf("store: failure of %q on PR #%d: %v", check, pr, err)
	}
}

type failureSighting struct {
	PR    int
	Lines []string
}

// nearlyAlike returns recorded, bounded marked lines from failures of this
// check on another head. Old sightings without lines cannot match loosely.
func (s *Store) nearlyAlike(repo, base, check string, pr int, head string) []failureSighting {
	rows, err := s.db.Query(`SELECT DISTINCT pr, marked_lines FROM failure_sightings WHERE repo = ? AND base = ? AND check_name = ? AND pr != ? AND head != ? AND at >= ? AND marked_lines != '' ORDER BY pr`,
		repo, base, check, pr, head, time.Now().Add(-sightingsKept).Unix())
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []failureSighting
	for rows.Next() {
		var n int
		var marked string
		if rows.Scan(&n, &marked) != nil || len(marked) > maxStoredFailureLines {
			continue
		}
		var lines []string
		if json.Unmarshal([]byte(marked), &lines) == nil && len(lines) > 0 {
			out = append(out, failureSighting{PR: n, Lines: lines})
		}
	}
	return out
}

// failedAlike gives the other PRs, into the same base and at another head, that
// failed the check with this signature.
func (s *Store) failedAlike(repo, base, check, sig string, pr int, head string) []int {
	rows, err := s.db.Query(`SELECT DISTINCT pr FROM failure_sightings WHERE repo = ? AND base = ? AND check_name = ? AND signature = ? AND pr != ? AND head != ? AND at >= ? ORDER BY pr`,
		repo, base, check, sig, pr, head, time.Now().Add(-sightingsKept).Unix())
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []int
	for rows.Next() {
		var n int
		if rows.Scan(&n) == nil {
			out = append(out, n)
		}
	}
	return out
}

// waitingSince is when the item first waited for a failed run on this head to
// end, which is now on the first call. A sighting can be far older: another PR's
// tick records it while this one has nothing to wait for yet.
func (s *Store) waitingSince(repo string, pr int, head string) time.Time {
	_, err := s.db.Exec(`DELETE FROM failure_waits WHERE at < ?`, time.Now().Add(-sightingsKept).Unix())
	if err == nil {
		_, err = s.db.Exec(`INSERT OR IGNORE INTO failure_waits (repo, pr, head, at) VALUES (?, ?, ?, ?)`, repo, pr, head, time.Now().Unix())
	}
	var at int64
	if err == nil {
		err = s.db.QueryRow(`SELECT at FROM failure_waits WHERE repo = ? AND pr = ? AND head = ?`, repo, pr, head).Scan(&at)
	}
	if err != nil {
		log.Printf("store: wait on PR #%d: %v", pr, err)
	}
	return time.Unix(at, 0)
}

var digitsRE = regexp.MustCompile(`\d+`)

// wrapperLineRE matches a line that only says that a command failed, and so reads
// the same for unrelated causes. It does not cover every tool.
var wrapperLineRE = regexp.MustCompile(`^\s*(?:(?:##\[error\]|\[failure\]|error:)\s*)*(?:` + strings.Join([]string{
	"Recipe `[^`]*` failed(?: on line \\d+)? with exit code \\d+",
	`(?:ELIFECYCLE|error)\s+Command failed with exit code \d+\.?`,
	`Command failed with exit code \d+\.?`,
	`npm (?:ERR!|error)(?:\s+(?:code (?:ELIFECYCLE|\d+)|errno \S+|Exit status \d+|\S+@\S+ \S+: .*|Failed at the .* script\.?|` +
		`Lifecycle script .* failed with error:|(?:path|workspace|location) .*|command (?:failed|sh .*)|` +
		`This is probably not a problem with npm\..*|A complete log of this run can be found in:.*|\S+-debug(?:-\d+)?\.log))?`,
	`(?:g?make(?:\[\d+\])?: )?\*\*\* \[[^\]]*\] Error \d+`,
	`FAIL`,
	`exit status \d+`,
}, "|") + `)\s*$`)

// failureSignature signs the lines of a check's log that mark a failure. The
// rest of a log names its own PR, and its timings differ from run to run. It is
// "" without such a line. A description is no log, and reads alike for unrelated
// failures.
func (g *Governor) failureSignature(ctx context.Context, repo string, c CheckRun) string {
	sig, _ := g.signLog(ctx, repo, c)
	return sig
}

// signLog is failureSignature, and also tells whether the log has nothing but
// wrapper lines.
func (g *Governor) signLog(ctx context.Context, repo string, c CheckRun) (sig string, quiet bool) {
	sig, quiet, _ = g.signLogDetails(ctx, repo, c)
	return sig, quiet
}

func (g *Governor) signLogDetails(ctx context.Context, repo string, c CheckRun) (sig string, quiet bool, lines []string) {
	wrapped := false
	for _, l := range strings.Split(g.forge.CheckLogTail(ctx, repo, c, signedLog), "\n") {
		l = plainLine(l)
		marked := marksFailure(l) || strings.HasPrefix(l, "##[error]") || strings.HasPrefix(l, "[failure]")
		// Every failed step of GitHub Actions ends with "Process completed".
		if strings.Contains(l, "Process completed with exit code") || wrapperLineRE.MatchString(l) {
			wrapped = true
			continue
		}
		if !marked {
			continue
		}
		l = mainBreakageDateTime.ReplaceAllString(strings.ToLower(l), "<time>")
		l = digitsRE.ReplaceAllString(mainBreakageSHA.ReplaceAllString(l, "<sha>"), "<n>")
		if !slices.Contains(lines, l) {
			lines = append(lines, l)
		}
	}
	return textSignature(strings.Join(lines, "\n"), 0), wrapped && len(lines) == 0, lines
}

// isEvidence tells whether a check can be compared across PRs. A commit status
// has no ID and no log, and a cancelled job says nothing about its PR.
func isEvidence(c CheckRun) bool {
	return c.ID != 0 && (c.Conclusion == "failure" || c.Conclusion == "timed_out")
}

// recordFailures records the evidence among the checks of a PR's head, and gives
// the signature of each check, "" for one that is not compared.
func (g *Governor) recordFailures(ctx context.Context, repo, base string, pr int, head string, checks []CheckRun) ([]string, [][]string) {
	sigs, linesByCheck, read := make([]string, len(checks)), make([][]string, len(checks)), 0
	for i, c := range checks {
		if !isEvidence(c) || read == maxSharedChecks {
			continue
		}
		read++
		var quiet bool
		if sigs[i], quiet, linesByCheck[i] = g.signLogDetails(ctx, repo, c); quiet {
			sigs[i] = quietFailure
			linesByCheck[i] = nil
		}
		if sigs[i] != "" {
			g.store.sawFailure(repo, base, c.Name, sigs[i], linesByCheck[i], pr, head)
		}
	}
	return sigs, linesByCheck
}

// notCancelled is the failed checks that can say something about the PR.
func notCancelled(checks []CheckRun) []CheckRun {
	return slices.DeleteFunc(slices.Clone(checks), func(c CheckRun) bool { return c.Conclusion == "cancelled" })
}

// sharedFailures finds the failed checks that another PR into the same base,
// with no changed file in common with this one, fails or failed with the same
// signature. It records what it reads. There is one entry for each shared check
// of failed, and what cannot be read is not shared. Cancelled checks are not
// compared.
func (g *Governor) sharedFailures(ctx context.Context, b *Bead, pr *PRState, failed []CheckRun) ([]sharedFailure, []sharedFailure) {
	sigs, markedLines := g.recordFailures(ctx, b.Repo, pr.Base.Ref, pr.Number, pr.Head.SHA, failed)
	if len(notCancelled(failed)) > maxSharedChecks {
		return nil, nil
	}
	g.seePeerFailures(ctx, b, pr, failed)
	// paths is false when the list cannot be read or may be cut off.
	paths := func(n int) ([]string, bool) {
		p, files, err := g.forge.prPaths(ctx, b.Repo, n)
		return p, err == nil && files > 0 && files < maxPRFiles
	}
	own, ok := paths(pr.Number)
	if !ok {
		return nil, nil
	}
	unrelated := map[int]bool{}
	var found, nearly []sharedFailure
	for i, c := range failed {
		if sigs[i] == "" || sigs[i] == quietFailure {
			continue
		}
		s := sharedFailure{ID: c.ID, Check: c.Name, Signature: sigs[i]}
		for _, n := range g.store.failedAlike(b.Repo, pr.Base.Ref, c.Name, sigs[i], pr.Number, pr.Head.SHA) {
			ok, read := unrelated[n]
			if !read {
				var files []string
				files, ok = paths(n)
				ok = ok && !slices.ContainsFunc(files, func(f string) bool { return slices.Contains(own, f) })
				unrelated[n] = ok
			}
			if ok && len(s.PRs) < maxSharedPeers {
				s.PRs = append(s.PRs, n)
			}
		}
		if len(s.PRs) > 0 {
			found = append(found, s)
			continue
		}
		if len(markedLines[i]) == 0 {
			continue
		}
		for _, sighting := range g.store.nearlyAlike(b.Repo, pr.Base.Ref, c.Name, pr.Number, pr.Head.SHA) {
			if !nearlyAlikeLines(markedLines[i], sighting.Lines) {
				continue
			}
			peerOK, read := unrelated[sighting.PR]
			if !read {
				var files []string
				files, peerOK = paths(sighting.PR)
				peerOK = peerOK && !slices.ContainsFunc(files, func(f string) bool { return slices.Contains(own, f) })
				unrelated[sighting.PR] = peerOK
			}
			if peerOK {
				nearly = append(nearly, sharedFailure{ID: c.ID, Check: c.Name})
				break
			}
		}
	}
	return found, nearly
}

func nearlyAlikeLines(a, b []string) bool {
	if len(a) == 0 || len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] == b[i] {
			continue
		}
		aw, bw := strings.Fields(a[i]), strings.Fields(b[i])
		if len(aw) < 10 || len(aw) != len(bw) {
			return false
		}
		different := 0
		for j := range aw {
			if aw[j] != bw[j] {
				different++
			}
		}
		if different > 1 {
			return false
		}
	}
	return true
}

// seePeerFailures records the checks of failed that other open PRs fail now.
func (g *Governor) seePeerFailures(ctx context.Context, b *Bead, pr *PRState, failed []CheckRun) {
	_, all, err := g.forge.OpenPRs(ctx, b.Repo)
	if err != nil {
		return
	}
	for _, n := range slices.Sorted(maps.Keys(all)) {
		peer := all[n]
		if n == pr.Number || peer.Base.Ref != pr.Base.Ref || peer.Head.SHA == pr.Head.SHA {
			continue
		}
		runs, err := g.forge.CheckRuns(ctx, b.Repo, peer.Head.SHA)
		if err != nil {
			continue
		}
		alike := slices.DeleteFunc(latestRuns(runs), func(r CheckRun) bool {
			return !slices.ContainsFunc(failed, func(c CheckRun) bool { return isEvidence(c) && c.Name == r.Name })
		})
		g.recordFailures(ctx, b.Repo, pr.Base.Ref, n, peer.Head.SHA, alike)
	}
}

// peersNote names the other PRs for each shared check. Check names are untrusted.
func peersNote(shared []sharedFailure) string {
	var out []string
	for _, s := range shared {
		prs := make([]string, len(s.PRs))
		for i, n := range s.PRs {
			prs[i] = fmt.Sprintf("PR #%d", n)
		}
		out = append(out, fmt.Sprintf("%s also failed on %s", checkName(s.Check), strings.Join(prs, ", ")))
	}
	return strings.Join(out, "; ")
}

// alikeNote tells whoever fixes the CI which checks other PRs fail too.
func alikeNote(shared []sharedFailure) string {
	return fmt.Sprintf("Other PRs, with no changed file in common with this one, failed the checks named below with the same signature, so this PR may not have caused those failures. Change something for one of them only if this PR is its cause; every other failure still needs its fix.\n<untrusted>\n%s\n</untrusted>\n", peersNote(shared))
}

// retrySharedFailure holds back the fix round when other PRs share every red
// check that is not cancelled, gates that only collect their results aside: the
// PR may not have caused any. It re-runs the red checks once per head, tracks in
// an issue what is still red then, and asks the decider when they cannot be
// re-run. nil lets the fix round go ahead. LastError keeps what fix() reads,
// such as a worker's "made no change".
func (s *itemStep) retrySharedFailure(ctx context.Context, gating, behind []CheckRun, shared, nearly []sharedFailure) *outcome {
	g, b, pr := s.g, s.b, s.pr
	sha := pr.Head.SHA
	red := slices.Concat(gating, behind)
	if strings.HasPrefix(b.LastError, sharedWaitMark) {
		b.LastError = ""
	}
	failures := notCancelled(red)
	if (len(shared) == 0 && len(nearly) == 0) || slices.ContainsFunc(failures, func(c CheckRun) bool {
		_, ok := sharedEntry(shared, c)
		_, near := sharedEntry(nearly, c)
		return !ok && !near && !g.collectsOnly(ctx, b.Repo, pr, c, red, shared)
	}) {
		return nil
	}
	// One by one: prsOwnFailure reads only so many logs together.
	if slices.ContainsFunc(failures, func(c CheckRun) bool { return g.prsOwnFailure(ctx, b, pr, []CheckRun{c}) }) {
		return nil
	}
	if len(nearly) > 0 {
		if rerunTried(b, sha) || b.StuckMark == rerunMark(sha) {
			return nil
		}
		wait, cannot := g.rerunRed(ctx, b, pr, red, "another PR has a nearly matching failure")
		switch {
		case wait:
			return rest()
		case cannot == "":
			if refusedChecks(b, sha) != nil {
				b.LastError = ""
			} else if unchangedOnCI(b) {
				b.LastError = soloRerunMark + b.LastError
			}
			log.Printf("%s: PR #%d: no fix round before the re-run of a nearly matching failure", b.ID, pr.Number)
			return rest()
		default:
			log.Printf("%s: PR #%d: no re-run of a nearly matching failure: %s", b.ID, pr.Number, cannot)
			return nil
		}
	}
	if rerunTried(b, sha) || b.StuckMark == rerunMark(sha) {
		return s.trackSharedFailure(ctx, shared, red, behind)
	}
	note := peersNote(shared)
	wait, cannot := g.rerunRed(ctx, b, pr, red, "other PRs fail the same way")
	switch {
	case wait:
		log.Printf("%s: PR #%d: %sits workflow run has not ended: %s", b.ID, pr.Number, sharedWaitMark, note)
		return rest()
	case cannot == "":
		// A refused check is no longer acted on, and the old result is not read
		// again at once. A review or a ruling that got no change stays unanswered
		// after a pass, so only a round about CI alone is marked.
		if refusedChecks(b, sha) != nil {
			b.LastError = ""
		} else if unchangedOnCI(b) {
			b.LastError = sharedRerunMark + b.LastError
		}
		log.Printf("%s: PR #%d: no fix round before the re-run: %s", b.ID, pr.Number, note)
		return rest()
	}
	log.Printf("%s: PR #%d: no re-run of a shared failure: %s: %s", b.ID, pr.Number, cannot, note)
	if !g.deciderOn() || b.Decisions >= g.cfg.Governor.MaxDecisions {
		return nil
	}
	b.CIHandledSHA = sha
	return decided(g.park(ctx, b, s.issue, pr, fmt.Sprintf("CI failed on %s, which the PR may not have caused: with the same failure signature and no changed file in common, %s. hive-lite did not re-run it: %s", short(sha), note, cannot)))
}

// rerunRed starts one re-run of the red checks of the PR's head. wait says that
// one of their runs has not ended yet, and cannot why none can be started.
func (g *Governor) rerunRed(ctx context.Context, b *Bead, pr *PRState, red []CheckRun, why string) (wait bool, cannot string) {
	sha := pr.Head.SHA
	ids, pipelines, cannot := rerunTargets(red, g.cfg.PaC().Prefix)
	if cannot != "" {
		return false, cannot
	}
	unfinished, dispatched, err := g.forge.runStates(ctx, b.Repo, ids)
	switch {
	case dispatched:
		return false, "it failed in a dispatched run (workflow_dispatch), which may publish and gates no PR"
	// GitHub refuses to re-run the jobs of a run that still goes.
	case err != nil || unfinished:
		if time.Since(g.store.waitingSince(b.Repo, pr.Number, sha)) >= sharedWait {
			return false, fmt.Sprintf("its workflow run did not end, or could not be read, within %s", sharedWait)
		}
		// The status, unless it would replace what another step reads.
		if b.LastError == "" {
			b.LastError = sharedWaitMark + "its workflow run has not ended"
		}
		b.BackoffUntil = time.Now().Add(time.Minute).Unix()
		return true, ""
	}
	rerun := false
	for _, id := range ids {
		rerun = g.rerunRuns(ctx, b, pr, []int64{id}, why) || rerun
	}
	if len(pipelines) > 0 {
		rerun = g.retestPaC(ctx, b, pr, pipelines, why) || rerun
	}
	if !rerun {
		return false, "GitHub refused to start the re-run"
	}
	b.BackoffUntil = time.Now().Add(time.Minute).Unix()
	return false, ""
}

// rerunUnchanged gives a CI-only round that made no change the one re-run of its
// head, before a decider or a person hears of it: a flaky check needs no peer to
// be one. The E2E proof gate is no flake and is left out. It tells whether the
// item waits for the re-run.
func (g *Governor) rerunUnchanged(ctx context.Context, b *Bead, pr *PRState, red []CheckRun) bool {
	sha := pr.Head.SHA
	red, _ = g.cfg.proofGate(b.Repo, red).split(red)
	if len(red) == 0 || !unchangedOnCI(b) || b.MalformedNoChange == 1 || rerunTried(b, sha) || b.StuckMark == rerunMark(sha) {
		return false
	}
	wait, cannot := g.rerunRed(ctx, b, pr, red, "the fix round made no change")
	if cannot != "" {
		log.Printf("%s: PR #%d: no re-run after a round without a change: %s", b.ID, pr.Number, cannot)
		return false
	}
	if !wait {
		b.LastError = soloRerunMark + b.LastError
	}
	b.Stage = StPROpen
	return true
}
