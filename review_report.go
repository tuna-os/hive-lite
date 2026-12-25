package main

import (
	"cmp"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"text/tabwriter"
	"time"
)

const (
	reviewReportDays = 21
	// voidRunDetail marks a reviewer run that ended well but gave no verdict.
	voidRunDetail = "void verdict"
	// A run that gave a verdict has "reviewed <head>" as its detail, and
	// verdictMark too when the item's verdict was recorded after it.
	reviewedMark = "reviewed "
	verdictMark  = ", verdict"
)

// VoidRun records that a reviewer run gave no verdict that could be used.
func (s *Store) VoidRun(runID string) {
	_, _ = s.db.Exec(`UPDATE runs SET detail = ? WHERE id = ? AND status = 'succeeded'`, voidRunDetail, runID)
}

// ReviewedRun records the head that a reviewer run gave its verdict on.
func (s *Store) ReviewedRun(runID, sha string) {
	_, _ = s.db.Exec(`UPDATE runs SET detail = ? WHERE id = ? AND status = 'succeeded'`, reviewedMark+short(sha), runID)
}

// VerdictRecorded ends the item's review round: its last run that gave a
// verdict is the one that recorded it.
func (s *Store) VerdictRecorded(beadID string) {
	_, _ = s.db.Exec(`UPDATE runs SET detail = detail || ? WHERE detail NOT LIKE ? AND id = (SELECT id FROM runs
		WHERE bead_id = ? AND role = 'reviewer' AND private = 0 AND detail LIKE ? ORDER BY started_at DESC, rowid DESC LIMIT 1)`,
		verdictMark, "%"+verdictMark, beadID, reviewedMark+"%")
}

// ReviewCost is the median over review rounds.
type ReviewCost struct {
	Rounds int
	Sec    float64
	Tokens float64
	Cost   float64
}

// ReviewDay is one repository's reviews on one UTC day. Items, FirstReviewMin
// and RoundsPerItem are of the items first reviewed that day; the rest are of
// the runs that started that day.
type ReviewDay struct {
	Day, Repo      string
	Items          int
	FirstReviewMin float64 // median; 0 when no item had a worker run before
	RoundsPerItem  float64 // mean, counting rounds up to now
	First, Later   ReviewCost
	Failed, Void   int // reviewer runs, in no round
}

type reviewRound struct {
	start, end        int64
	sec, tokens, cost float64
}

type reviewItem struct {
	repo      string
	rounds    []reviewRound
	workerEnd int64  // of the last worker run before the first review
	open      bool   // the last round can take another run
	head      string // of that round; "" for runs recorded without it
}

type reviewKey struct{ day, repo string }

type reviewAcc struct {
	waits         []float64
	rounds, items int
	first, later  []reviewRound
	failed, void  int
}

// ReviewDays reads the runs table. A round is the reviewer runs of one item on
// one head up to the recorded verdict, so that quorum and security reviews are
// not counted as re-reviews. Runs recorded without a head are one round until a
// worker run. Runs on no item (triage and scans) are left out.
func (s *Store) ReviewDays(now time.Time) ([]ReviewDay, error) {
	rows, err := s.db.Query(`SELECT r.bead_id, b.repo, r.role, r.started_at, r.finished_at, r.status, r.detail,
		r.tokens_in + r.tokens_out + r.tokens_cache_read + r.tokens_cache_write, COALESCE(r.est_cost_usd,0)
		FROM runs r JOIN beads b ON b.id = r.bead_id
		WHERE r.role IN ('worker', 'reviewer') AND r.private = 0 AND r.finished_at IS NOT NULL AND b.issue != ?
		ORDER BY r.bead_id, r.started_at, r.rowid`, intakeIssue)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	since := startOfDayUTC(now).AddDate(0, 0, 1-reviewReportDays).Unix()
	accs := map[reviewKey]*reviewAcc{}
	acc := func(at int64, repo string) *reviewAcc {
		k := reviewKey{time.Unix(at, 0).UTC().Format(time.DateOnly), repo}
		if accs[k] == nil {
			accs[k] = &reviewAcc{}
		}
		return accs[k]
	}
	var it reviewItem
	var bead string
	flush := func() {
		for i, r := range it.rounds {
			if r.start < since {
				continue
			}
			a := acc(r.start, it.repo)
			if i > 0 {
				a.later = append(a.later, r)
				continue
			}
			a.first = append(a.first, r)
			a.items++
			a.rounds += len(it.rounds)
			if it.workerEnd > 0 {
				a.waits = append(a.waits, float64(r.end-it.workerEnd)/60)
			}
		}
	}
	for rows.Next() {
		var id, repo, role, status, detail string
		var start, end int64
		var tokens, cost float64
		if err := rows.Scan(&id, &repo, &role, &start, &end, &status, &detail, &tokens, &cost); err != nil {
			return nil, err
		}
		if id != bead {
			flush()
			bead, it = id, reviewItem{repo: repo}
		}
		switch {
		case role == "worker":
			if status != "succeeded" {
				continue
			}
			if it.head == "" {
				it.open = false
			}
			if len(it.rounds) == 0 {
				it.workerEnd = end
			}
		case status != "succeeded" || detail == voidRunDetail:
			if start < since {
				continue
			}
			if status != "succeeded" {
				acc(start, repo).failed++
			} else {
				acc(start, repo).void++
			}
		default:
			head, decided := strings.CutSuffix(detail, verdictMark)
			if !it.open || head != it.head {
				it.rounds = append(it.rounds, reviewRound{start: start})
			}
			it.head, it.open = head, !decided
			r := &it.rounds[len(it.rounds)-1]
			r.end = max(r.end, end)
			r.sec, r.tokens, r.cost = r.sec+float64(end-start), r.tokens+tokens, r.cost+cost
		}
	}
	flush()
	out := []ReviewDay{}
	for k, a := range accs {
		d := ReviewDay{Day: k.day, Repo: k.repo, Items: a.items, FirstReviewMin: round2(median(a.waits)),
			First: reviewCost(a.first), Later: reviewCost(a.later), Failed: a.failed, Void: a.void}
		if a.items > 0 {
			d.RoundsPerItem = round2(float64(a.rounds) / float64(a.items))
		}
		out = append(out, d)
	}
	slices.SortFunc(out, func(a, b ReviewDay) int { return cmp.Or(cmp.Compare(a.Day, b.Day), cmp.Compare(a.Repo, b.Repo)) })
	return out, rows.Err()
}

func reviewCost(rounds []reviewRound) ReviewCost {
	var sec, tokens, cost []float64
	for _, r := range rounds {
		sec, tokens, cost = append(sec, r.sec), append(tokens, r.tokens), append(cost, r.cost)
	}
	return ReviewCost{len(rounds), round2(median(sec)), round2(median(tokens)), round2(median(cost))}
}

func cmdReviews(cfgPath string) error {
	a, err := open(cfgPath, false)
	if err != nil {
		return err
	}
	defer a.store.Close()
	days, err := a.store.ReviewDays(time.Now())
	if err != nil {
		return err
	}
	return printReviews(os.Stdout, days)
}

func printReviews(out io.Writer, days []ReviewDay) error {
	w := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "DAY (UTC)\tREPO\tITEMS\tFIRST REVIEW min\tROUNDS/ITEM\tFIRST\ts\tTOKENS\tUSD\tLATER\ts\tTOKENS\tUSD\tFAILED\tVOID")
	for _, d := range days {
		fmt.Fprintf(w, "%s\t%s\t%d\t%.1f\t%.2f\t%d\t%.0f\t%.0f\t%.2f\t%d\t%.0f\t%.0f\t%.2f\t%d\t%d\n",
			d.Day, d.Repo, d.Items, d.FirstReviewMin, d.RoundsPerItem,
			d.First.Rounds, d.First.Sec, d.First.Tokens, d.First.Cost,
			d.Later.Rounds, d.Later.Sec, d.Later.Tokens, d.Later.Cost, d.Failed, d.Void)
	}
	return w.Flush()
}
