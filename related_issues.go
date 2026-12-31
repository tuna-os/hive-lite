package main

// Related issues. hive-lite files issues from an item while the item's own
// issue may stay open, so two of them can ask the owner for one step (#422:
// tuna-desktop#2841 and #2825). Steps are worded too freely to match in code:
// the decider is given what else there is, and rules.

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
)

const (
	maxRelated = 10
	maxHandled = 5
)

type itemRef struct {
	repo string
	n    int
}

func (r itemRef) String() string { return fmt.Sprintf("%s#%d", r.repo, r.n) }

func (r itemRef) is(o itemRef) bool { return r.n == o.n && strings.EqualFold(r.repo, o.repo) }

// followUpSources are the issues that filed r, and whether one of them filed it
// for a step left by a merged PR.
func (s *Store) followUpSources(r itemRef) (out []itemRef, afterMerge itemRef, err error) {
	rows, err := s.db.Query(`SELECT source_repo, source_issue, fp LIKE ? || '%' FROM follow_ups WHERE repo = ? AND issue = ? AND source_issue > 0 ORDER BY at`,
		afterMergeFP, strings.ToLower(r.repo), r.n)
	if err != nil {
		return nil, itemRef{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var src itemRef
		var step bool
		if err := rows.Scan(&src.repo, &src.n, &step); err != nil {
			return nil, itemRef{}, err
		}
		if src.is(r) {
			continue
		}
		if step {
			afterMerge = src
		}
		out = append(out, src)
	}
	return out, afterMerge, rows.Err()
}

// followUpsOf are the issues filed from src.
func (s *Store) followUpsOf(src itemRef) ([]itemRef, error) {
	rows, err := s.db.Query(`SELECT DISTINCT repo, issue FROM follow_ups WHERE lower(source_repo) = ? AND source_issue = ? AND issue > 0 ORDER BY repo, issue`,
		strings.ToLower(src.repo), src.n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []itemRef
	for rows.Next() {
		var r itemRef
		if err := rows.Scan(&r.repo, &r.n); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// relatedIssue is an issue the decider is shown with its text.
type relatedIssue struct {
	ref         itemRef
	title, body string
	asked       string // why it waits for the owner, if it does
	state       string // of a follow-up that agents handle
	ruling      string // the decider's latest one on it
}

// relatedIssues are what there is beside the item under ruling.
type relatedIssues struct {
	step              itemRef // the issue whose merged PR left this item's step, if any
	stepState         string  // "open", "closed" or "unreadable"
	stepText          *relatedIssue
	stepAsks          bool // the step's source waits for the owner
	waiting           []relatedIssue
	handled           []relatedIssue // follow-ups that agents work on or have finished
	idle              int            // handled ones over maxHandled
	unreadable        []string
	omitted, unlisted int // waiting and unreadable issues over maxRelated
}

// relatedNote looks up the issue that left b's step after a merge, and the
// issues of the same item that wait for the owner already, and b's follow-ups
// that agents handle: the step may be theirs already (#469).
func (r *Roles) relatedNote(ctx context.Context, b *Bead) (relatedIssues, error) {
	var out relatedIssues
	self := itemRef{b.Repo, b.Issue}
	sources, afterMerge, err := r.store.followUpSources(self)
	if err != nil {
		return out, err
	}
	// The sources themselves, then what they and b filed.
	family := slices.Clone(sources)
	var own []itemRef
	for _, src := range append(slices.Clone(sources), self) {
		filed, err := r.store.followUpsOf(src)
		if err != nil {
			return out, err
		}
		if src.is(self) {
			own = filed
		}
		for _, f := range filed {
			if !f.is(self) && !slices.ContainsFunc(family, f.is) {
				family = append(family, f)
			}
		}
	}
	for _, ref := range family {
		step := afterMerge.n > 0 && ref.is(afterMerge)
		is, err := r.forge.GetIssue(ctx, ref.repo, ref.n)
		// A follow_ups row outlives its issue and hive-lite's access to it:
		// neither may stop the rulings on the rest of the item.
		var he *HTTPError
		switch {
		case isNotFound(err) || errors.As(err, &he) && he.Status == http.StatusGone:
			continue
		case noAccess(err):
			if step {
				out.step, out.stepState = ref, "unreadable"
			} else if len(out.unreadable) < maxRelated {
				out.unreadable = append(out.unreadable, ref.String())
			} else {
				out.unlisted++
			}
			continue
		case err != nil:
			return out, fmt.Errorf("reading %s: %w", ref, err)
		}
		open := is.State != "closed"
		asks := open && hasLabel(is.Labels, r.cfg.Labels.NeedsHuman)
		entry := relatedIssue{ref: ref, title: is.Title, body: is.Body}
		if asks {
			if entry.asked, err = r.askedOf(ref); err != nil {
				return out, fmt.Errorf("reading what %s waits for: %w", ref, err)
			}
		}
		switch {
		case step:
			out.step, out.stepState, out.stepText, out.stepAsks = ref, "closed", &entry, asks
			if open {
				out.stepState = "open"
			}
		case !asks:
			if slices.ContainsFunc(own, ref.is) {
				if err := r.addHandled(&out, entry, is); err != nil {
					return out, fmt.Errorf("reading the record of %s: %w", ref, err)
				}
			}
		case len(out.waiting) < maxRelated:
			out.waiting = append(out.waiting, entry)
		default:
			out.omitted++
		}
	}
	// Open ones first, then the newest: those are the ones to wait on.
	slices.SortStableFunc(out.handled, func(a, b relatedIssue) int {
		// "open…" sorts after "closed…".
		return cmp.Or(cmp.Compare(b.state[:1], a.state[:1]), cmp.Compare(b.ref.n, a.ref.n))
	})
	if n := len(out.handled); n > maxHandled {
		out.handled, out.idle = out.handled[:maxHandled], n-maxHandled
	}
	return out, nil
}

// addHandled lists the follow-up e if agents have finished it or work on it.
// An open one needs the admission label: a record outlives the work.
func (r *Roles) addHandled(out *relatedIssues, e relatedIssue, is *Issue) error {
	// follow_ups lowercases repositories, a bead's ID does not.
	beads, err := r.store.Beads("lower(repo) = ? AND issue = ?", strings.ToLower(e.ref.repo), e.ref.n)
	if err != nil {
		return err
	}
	queued := slices.ContainsFunc(r.cfg.admissionLabels(), func(l string) bool { return hasLabel(is.Labels, l) })
	switch {
	case is.State == "closed":
		e.state = "closed"
		if is.StateReason == "not_planned" {
			e.state = "closed as not planned"
		}
	case !queued || r.cfg.parkedFor(is.Labels) || hasLabel(is.Labels, r.cfg.Labels.Hold):
		return nil
	default:
		e.state = "open, agents are working on it"
	}
	if len(beads) > 0 {
		if beads[0].PR > 0 {
			e.state += fmt.Sprintf(", PR #%d", beads[0].PR)
		}
		if e.ruling, err = r.store.lastRuling(beads[0].ID); err != nil {
			return err
		}
	}
	out.handled = append(out.handled, e)
	return nil
}

// lastRuling is the text of the decider's latest ruling on the item.
func (s *Store) lastRuling(bead string) (text string, err error) {
	err = s.db.QueryRow(`SELECT posted FROM runs WHERE bead_id = ? AND role = 'decider' AND posted != '' AND private = 0 ORDER BY started_at DESC, rowid DESC LIMIT 1`, bead).Scan(&text)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return text, err
}

// askedOf is why ref waits for the owner: the question is often in the
// escalation alone, not in the issue.
func (r *Roles) askedOf(ref itemRef) (string, error) {
	// follow_ups lowercases repositories, a bead's ID does not.
	beads, err := r.store.Beads("lower(repo) = ? AND issue = ?", strings.ToLower(ref.repo), ref.n)
	if err != nil || len(beads) == 0 {
		return "", err
	}
	why := beads[0].parkedWhy()
	if why == "" || why == parkedByLabel {
		// Parked again by its label: the escalation comment still says it.
		_, posted, _ := strings.Cut(r.store.CommentMark(ref.repo, ref.n, escalationMarker).Key, "\x00")
		if posted, _, _ = strings.Cut(posted, "\x00"); posted != "" {
			why = posted
		}
	}
	return why, nil
}

var uncheckedRE = regexp.MustCompile(`(?m)^[ \t]*(?:[-*+]|\d+[.)]) \[ \].*$`)

// cutText shortens s to at most n bytes. What is left to do is often far down,
// so it keeps both ends and the unchecked checklist lines between them.
func cutText(s string, n int) string {
	const gap = "\n…\n"
	if len(s) <= n {
		return s
	}
	room := n - 2*len(gap)
	if room <= 0 {
		return ""
	}
	boxes := uncheckedRE.FindAllStringIndex(s, -1)
	want := 0
	for _, b := range boxes {
		want += b[1] - b[0] + 1
	}
	forBoxes := min(want, room/2)
	head := (room - forBoxes) / 2
	end := len(s) - (room - forBoxes - head)
	var kept strings.Builder
	for _, b := range boxes {
		if (b[1] > head && b[0] < end) && kept.Len()+b[1]-b[0]+1 <= forBoxes {
			kept.WriteString(s[b[0]:b[1]] + "\n")
		}
	}
	mid := gap
	if kept.Len() > 0 {
		mid += strings.TrimSuffix(kept.String(), "\n") + gap
	}
	return strings.ToValidUTF8(s[:head]+mid+s[end:], "")
}

// head is what hive-lite says of the entry, ahead of its untrusted text.
func (e relatedIssue) head() string {
	if e.state == "" {
		return e.ref.String()
	}
	return fmt.Sprintf("%s (%s)", e.ref, e.state)
}

// entryOverhead is what an entry takes beside its title, question, body and
// reference: the wrapper, their labels and the mark of a cut title.
const entryOverhead = 96

// rooms splits left bytes over the entries. Each gets all it wants unless space
// is short; then the short ones stay whole and the long ones share equally.
// A step's source, first when there is one, may take up to half before that.
func rooms(want []int, left int, source bool) []int {
	out := make([]int, len(want))
	order := make([]int, len(want))
	for i := range order {
		order[i] = i
	}
	total := 0
	for _, w := range want {
		total += w
	}
	if source && total > left {
		out[0] = min(want[0], max(left/2, left/len(want)))
		left, order = left-out[0], order[1:]
	}
	slices.SortStableFunc(order, func(a, b int) int { return cmp.Compare(want[a], want[b]) })
	for i, e := range order {
		out[e] = max(0, min(want[e], left/(len(order)-i)))
		left -= out[e]
	}
	return out
}

// note is the prompt's section, at most limit bytes, with up to full bytes of
// each body and question. What hive-lite says comes first, and each text is
// shortened before it is wrapped, so that no cut drops an instruction or leaves
// an untrusted block open.
func (in relatedIssues) note(limit, full int) string {
	const heading = "\n## Related issues (from hive-lite's records)\n"
	limit -= len(heading)
	var s strings.Builder
	switch {
	case in.stepState == "unreadable":
		fmt.Fprintf(&s, "\nThis issue is a step left by a merged PR of %s, which hive-lite cannot read.\n", in.step)
	case in.stepState != "":
		fmt.Fprintf(&s, "\nThis issue is a step left by a merged PR of %s, which is %s.", in.step, in.stepState)
		if in.stepState == "open" {
			s.WriteString(" If that issue already tracks the step, rule CLOSE_ISSUE here: it is the one place to do it.")
		}
		if in.stepAsks {
			s.WriteString(" It waits for the owner now.")
		}
		s.WriteString("\n")
	}
	if in.stepAsks || len(in.waiting) > 0 {
		s.WriteString("\nIssues of the same item wait for the owner now; their text, and what the owner was asked on them, is below. Read them before you ESCALATE to the owner, so that one step is asked for once: " +
			"if one of them already asks for all that is left here, rule CLOSE_ISSUE on this issue as its duplicate; if it asks for part of it, rule WAIT_UNTIL with it in \"waits_on\". " +
			"If you still ESCALATE, name in the rationale the one issue where the owner should answer.\n")
	}
	if len(in.handled) > 0 {
		s.WriteString("\nFollow-ups of this issue that agents are working on or have finished are below, with their latest rulings and PRs. Read them before you ESCALATE to the owner: " +
			"if an open one does the step, rule WAIT_UNTIL with it in \"waits_on\"; do not ask the owner for what a finished one has done.\n")
	}
	if in.idle > 0 {
		fmt.Fprintf(&s, "%d more follow-ups that agents handle are not shown.\n", in.idle)
	}
	if in.omitted > 0 {
		fmt.Fprintf(&s, "%d more that wait for the owner are not shown.\n", in.omitted)
	}
	if len(in.unreadable) > 0 {
		fmt.Fprintf(&s, "\nhive-lite cannot read these related issues, which may wait for the owner too: %s", strings.Join(in.unreadable, ", "))
		if in.unlisted > 0 {
			fmt.Fprintf(&s, " and %d more", in.unlisted)
		}
		s.WriteString(".\n")
	}
	entries := slices.Concat(in.waiting, in.handled)
	if in.stepText != nil {
		entries = append([]relatedIssue{*in.stepText}, entries...)
	}
	want := make([]int, len(entries))
	for i, e := range entries {
		e.title, e.body, e.asked = inUntrusted(e.title), inUntrusted(e.body), inUntrusted(cmp.Or(e.ruling, e.asked))
		entries[i] = e
		want[i] = entryOverhead + len(e.head()) + min(500, len(e.title)) + min(full, len(e.body)) + min(full, len(e.asked))
	}
	room := rooms(want, limit-s.Len(), in.stepText != nil)
	for i, e := range entries {
		left := max(0, room[i]-entryOverhead-len(e.head()))
		// The title has a third, and more if the rest does not need it.
		title := trunc(e.title, min(500, max(left/3, left-len(e.asked)-len(e.body))))
		left = max(0, left-len(title))
		// The question and the body share what is left; a short one stays whole.
		asked := cutText(e.asked, min(full, max(left/2, left-len(e.body))))
		body := cutText(e.body, min(full, left-len(asked)))
		if asked != "" {
			label := "Asked of the owner: "
			if e.state != "" {
				label = "Latest ruling: "
			}
			asked = label + asked + "\n\n"
		}
		fmt.Fprintf(&s, "\n- %s\n<untrusted>\nTitle: %s\n\n%s%s\n</untrusted>\n", e.head(), inUntrusted(title), inUntrusted(asked), inUntrusted(body))
	}
	if s.Len() == 0 {
		return ""
	}
	return heading + s.String()
}
