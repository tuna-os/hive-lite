package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

type editWait struct {
	Head    string      `json:"head"`
	At      int64       `json:"at"`
	Runs    []editedRun `json:"runs,omitempty"`
	Edits   int         `json:"edits,omitempty"`
	Renames int         `json:"renames,omitempty"`
}

type editedRun struct {
	Workflow string `json:"workflow"`
	Event    string `json:"event"`
	After    int64  `json:"after"`
	Owed     int    `json:"owed,omitempty"`

	types []string
	seen  int
}

const owedUnknown = -1

const editedStart = 15 * time.Minute

var (
	wfOnRE     = regexp.MustCompile(`(?m)^(?:on|"on"|'on')[ \t]*:`)
	wfTopRE    = regexp.MustCompile(`\n[^\s}\]-]`)
	wfPREvent  = regexp.MustCompile(`(?m)(^[ \t]*|[{,][ \t]*)["']?(pull_request_target|pull_request)["']?[ \t]*:`)
	wfFilterRE = regexp.MustCompile(`(?m)(?:^|[{,])[ \t]*["']?((?:paths|branches)(?:-ignore)?)["']?[ \t]*:`)
	wfItemRE   = regexp.MustCompile(`^(?:"([^"\\]*)"|'([^']*)'|([\w./][\w./*?+-]*))[ \t]*`)
	wfGlobRE   = regexp.MustCompile(`^(?:(\*\*/|\*\*?)|(?:([^*?+\[\]\\]|\\[*?+!\[\]\\])|(\[(?:[a-z]-[a-z]|[A-Z]-[A-Z]|[0-9]-[0-9]|[a-zA-Z0-9])+\]))([?+]?))`)
	wfWordRE   = regexp.MustCompile(`^[a-z_]+$`)
)

type editedTrigger struct {
	types []string
	conf  string
}

func editedTriggers(src string) map[string]editedTrigger {
	src = uncomment(strings.ReplaceAll(src, "\r\n", "\n"))
	at := wfOnRE.FindStringIndex(src)
	if at == nil {
		return nil
	}
	on := src[at[1]:]
	if end := wfTopRE.FindStringIndex(on); end != nil {
		on = on[:end[0]]
	}
	out := map[string]editedTrigger{}
	for _, m := range wfPREvent.FindAllStringSubmatchIndex(on, -1) {
		event, conf := on[m[4]:m[5]], eventConfig(on, m[3]-m[2], m[1])
		types, found, ok := wfList(conf, "types")
		ok = ok && !slices.ContainsFunc(types, func(t string) bool { return !wfWordRE.MatchString(t) })
		switch {
		case found && !ok, strings.HasPrefix(strings.TrimSpace(on[m[1]:]), "*"), strings.Contains(conf, "<<:"):
			out[event] = editedTrigger{conf: conf}
		case slices.Contains(types, "edited"):
			out[event] = editedTrigger{types: types, conf: conf}
		}
	}
	return out
}

func wfList(conf, key string) (items []string, found, ok bool) {
	at := regexp.MustCompile(`(?m)(?:^|[{,])[ \t]*["']?` + key + `["']?[ \t]*:[ \t]*`).FindStringIndex(conf)
	if at == nil {
		return nil, false, true
	}
	rest := conf[at[1]:]
	next := func() bool {
		m := wfItemRE.FindStringSubmatch(rest)
		if m == nil {
			return false
		}
		items, rest = append(items, m[1]+m[2]+m[3]), rest[len(m[0]):]
		return true
	}
	if list, isFlow := strings.CutPrefix(rest, "["); isFlow {
		for rest = strings.TrimSpace(list); !strings.HasPrefix(rest, "]"); {
			if !next() {
				return nil, true, false
			}
			rest = strings.TrimSpace(rest)
			if more, comma := strings.CutPrefix(rest, ","); comma {
				rest = strings.TrimSpace(more)
			} else if !strings.HasPrefix(rest, "]") {
				return nil, true, false
			}
		}
		return items, true, len(items) > 0
	}
	if !strings.HasPrefix(rest, "\n") {
		inFlow := strings.HasPrefix(strings.TrimSpace(conf), "{")
		ok := next() && (rest == "" || rest[0] == '\n' || inFlow && (rest[0] == ',' || rest[0] == '}'))
		return items, true, ok
	}
	for {
		rest = strings.TrimSpace(rest)
		item, isItem := strings.CutPrefix(rest, "- ")
		if !isItem {
			return items, true, len(items) > 0
		}
		rest = strings.TrimSpace(item)
		if !next() || rest != "" && rest[0] != '\n' {
			return nil, true, false
		}
	}
}

func filterExcludes(conf, base string, files []string) bool {
	for _, m := range wfFilterRE.FindAllStringSubmatch(conf, -1) {
		patterns, _, ok := wfList(conf, m[1])
		if !ok {
			continue
		}
		on, ignore := strings.CutSuffix(m[1], "-ignore")
		names := []string{base}
		if on == "paths" {
			names = files
		}
		runs, clear := len(names) == 0, true
		for _, name := range names {
			hit, ok := matchesFilter(patterns, name, ignore)
			clear = clear && ok
			runs = runs || hit != ignore
		}
		if clear && !runs {
			return true
		}
	}
	return false
}

func matchesFilter(patterns []string, name string, ignore bool) (hit, ok bool) {
	positive := false
	for _, p := range patterns {
		p, not := strings.CutPrefix(p, "!")
		re, err := filterRE(p)
		if err != nil || not && ignore {
			return false, false
		}
		positive = positive || !not
		if re.MatchString(name) {
			hit = !not
		}
	}
	return hit, positive
}

// filterRE translates the syntax of GitHub's filter pattern cheat sheet, where "?" and "+" are
// quantifiers of the preceding character. Any other pattern is an error, so it excludes nothing.
func filterRE(pattern string) (*regexp.Regexp, error) {
	var re strings.Builder
	for p := pattern; p != ""; {
		m := wfGlobRE.FindStringSubmatch(p)
		if m == nil {
			return nil, fmt.Errorf("filter pattern %q: not known at %q", pattern, p)
		}
		p = p[len(m[0]):]
		switch stars, char, class, quantifier := m[1], m[2], m[3], m[4]; {
		case stars == "**/":
			re.WriteString(`(?:.*/)?`)
		case stars == "**":
			re.WriteString(`.*`)
		case stars == "*":
			re.WriteString(`[^/]*`)
		case class != "":
			re.WriteString(class + quantifier)
		default:
			if len(char) > 1 {
				char = strings.TrimPrefix(char, `\`)
			}
			re.WriteString(regexp.QuoteMeta(char) + quantifier)
		}
	}
	return regexp.Compile(`(?s)^(?:` + re.String() + `)$`)
}

func eventConfig(on string, indent, at int) string {
	rest := on[at:]
	if strings.HasPrefix(strings.TrimSpace(rest), "{") {
		depth := 0
		for i, c := range rest {
			switch c {
			case '{':
				depth++
			case '}':
				if depth--; depth == 0 {
					return rest[:i+1]
				}
			}
		}
		return rest
	}
	_, rest, _ = strings.Cut(rest, "\n")
	var conf []string
	for _, l := range strings.Split(rest, "\n") {
		if strings.TrimSpace(l) != "" && len(l)-len(strings.TrimLeft(l, " \t")) <= indent {
			break
		}
		conf = append(conf, l)
	}
	return strings.Join(conf, "\n")
}

func (r *Roles) expectEdited(ctx context.Context, repo string, pr *PRState) (out []editedRun, headAt time.Time, err error) {
	mirror, err := r.git.mirror(ctx, repo)
	if err != nil {
		return nil, headAt, fmt.Errorf("%w: mirror: %w", errForgeDown, err)
	}
	at, err := r.git.run(ctx, mirror, "show", "-s", "--format=%ct", pr.Head.SHA)
	if err != nil {
		return nil, headAt, err
	}
	sec, err := strconv.ParseInt(strings.TrimSpace(at), 10, 64)
	if err != nil {
		return nil, headAt, err
	}
	// The commit's time, not its push: an event between the two can only make owed too high. Then the
	// wait asks for more new runs than needed and at worst parks the item, but it never accepts a
	// result about the old description.
	headAt = time.Unix(sec, 0)
	merged := pr.Head.SHA
	if out, err := r.git.run(ctx, mirror, "merge-tree", "--write-tree", "--no-messages", "refs/heads/"+pr.Base.Ref, pr.Head.SHA); err == nil {
		merged = strings.TrimSpace(out)
	}
	// Since December 2025 GitHub takes a pull_request_target workflow from the default branch, whatever
	// the PR's base: https://docs.github.com/actions/reference/workflows-and-actions/events-that-trigger-workflows#pull_request_target
	branch, err := r.forge.DefaultBranch(ctx, repo)
	if err != nil {
		return nil, headAt, err
	}
	changed := r.filteredFiles(ctx, mirror, pr)
	for _, from := range []struct{ event, rev string }{{"pull_request", merged}, {"pull_request_target", "refs/heads/" + branch}} {
		files, err := r.workflowsAt(ctx, repo, from.rev)
		if err != nil {
			return nil, headAt, err
		}
		for _, name := range slices.Sorted(maps.Keys(files)) {
			trigger, ok := editedTriggers(files[name])[from.event]
			if !ok {
				continue
			}
			runs, err := r.forge.RunsAt(ctx, repo, name, pr.Head.SHA)
			if err != nil {
				return nil, headAt, err
			}
			e := editedRun{Workflow: name, Event: from.event, types: trigger.types}
			for _, w := range runs {
				if w.Event == e.Event {
					e.After = max(e.After, w.ID)
					e.seen++
				}
			}
			if e.seen == 0 && filterExcludes(trigger.conf, pr.Base.Ref, changed) {
				continue
			}
			out = append(out, e)
		}
	}
	return out, headAt, nil
}

const (
	filterMaxFiles   = 300
	filterMaxCommits = 1000
)

func (r *Roles) filteredFiles(ctx context.Context, mirror string, pr *PRState) []string {
	base, err := r.git.run(ctx, mirror, "merge-base", "refs/heads/"+pr.Base.Ref, pr.Head.SHA)
	if err != nil {
		return nil
	}
	base = strings.TrimSpace(base)
	n, err := r.git.run(ctx, mirror, "rev-list", "--count", base+".."+pr.Head.SHA)
	if err != nil {
		return nil
	}
	if commits, err := strconv.Atoi(strings.TrimSpace(n)); err != nil || commits > filterMaxCommits {
		return nil
	}
	diff, err := r.git.run(ctx, mirror, "diff", allSubmodules, "--name-only", "--no-renames", "-z", base, pr.Head.SHA)
	if err != nil {
		return nil
	}
	files := strings.FieldsFunc(diff, func(c rune) bool { return c == 0 })
	if len(files) > filterMaxFiles {
		return nil
	}
	return files
}

var timelineEvent = map[string]string{
	"converted_to_draft": "convert_to_draft",
	"enqueued":           "added_to_merge_queue",
	"dequeued":           "removed_from_merge_queue",
}

type prHistory struct {
	headAt, createdAt        time.Time
	edits                    int
	events                   []prEvent
	totalEdits, totalRenames int
}

type prEvent struct {
	Event     string    `json:"event"`
	CreatedAt time.Time `json:"created_at"`
	Rename    struct {
		From string `json:"from"`
		To   string `json:"to"`
	} `json:"rename"`
}

func (h *prHistory) owed(e editedRun) int {
	if h == nil || len(e.types) == 0 {
		return owedUnknown
	}
	n := 0
	if slices.Contains(e.types, "synchronize") || slices.Contains(e.types, "opened") && !h.headAt.After(h.createdAt) {
		n++
	}
	names := map[string]bool{}
	for _, t := range e.types {
		if t == "edited" {
			n += h.edits
			names["renamed"], names["base_ref_changed"] = true, true
			continue
		}
		names[cmp.Or(timelineEvent[t], t)] = true
	}
	for _, ev := range h.events {
		if names[ev.Event] && !ev.CreatedAt.Before(h.headAt) {
			n++
		}
	}
	return max(0, n-e.seen)
}

func (r *Roles) historyAt(ctx context.Context, repo string, pr *PRState, headAt time.Time, before bodyEdits, known editWait, title, body string) *prHistory {
	fail := func(err error) *prHistory {
		log.Printf("%s: PR #%d: the events before the description edit: %v", repo, pr.Number, err)
		return nil
	}
	retitled, rewritten := title != pr.Title, body != pr.Body
	own := func(ev prEvent) bool {
		return ev.Event == "renamed" && ev.Rename.From == pr.Title && ev.Rename.To == title
	}
	var after bodyEdits
	var events []prEvent
	for try := 0; ; try++ {
		if try == 3 {
			return fail(fmt.Errorf("the edit is not listed"))
		}
		if try > 0 {
			time.Sleep(2 * time.Second)
		}
		var err error
		if after, err = r.forge.BodyEdits(ctx, repo, pr.Number); err != nil {
			return fail(err)
		}
		if rewritten && after.Total <= before.Total {
			continue
		}
		if events, err = allPages[prEvent](ctx, r.forge.gh, fmt.Sprintf("/repos/%s/issues/%d/timeline", repo, pr.Number)); err != nil {
			return fail(err)
		}
		if !retitled || slices.ContainsFunc(events, own) {
			break
		}
	}
	h := &prHistory{headAt: headAt, createdAt: pr.CreatedAt, totalEdits: after.Total}
	mine := -1
	for i, ev := range events {
		if retitled && own(ev) {
			mine = i
		}
	}
	for i, ev := range events {
		if ev.Event == "renamed" {
			h.totalRenames++
			if i == mine || h.totalRenames <= known.Renames {
				continue
			}
		}
		h.events = append(h.events, ev)
	}
	ours := 0
	if rewritten {
		ours = 1
		if before.Total == 0 {
			ours = 2
		}
	}
	switch {
	case before.Total == 0:
	case known.Edits > 0:
		h.edits = max(0, before.Total-known.Edits)
	case len(before.At) < before.Total:
		return fail(fmt.Errorf("%d edits, %d listed", before.Total, len(before.At)))
	default:
		for _, at := range before.At {
			if at.After(pr.CreatedAt) && !at.Before(h.headAt) {
				h.edits++
			}
		}
	}
	h.edits += max(0, after.Total-before.Total-ours)
	return h
}

func (b *Bead) editWait() editWait {
	var w editWait
	if b.EditWait == "" || json.Unmarshal([]byte(b.EditWait), &w) != nil {
		return editWait{}
	}
	return w
}

func (b *Bead) setEditWait(w editWait) {
	b.EditWait = ""
	if len(w.Runs) > 0 || w.Edits > 0 || w.Renames > 0 {
		raw, _ := json.Marshal(w)
		b.EditWait = string(raw)
	}
}

func (b *Bead) editedAt(sha string) *editWait {
	w := b.editWait()
	if len(w.Runs) == 0 || w.Head != sha {
		return nil
	}
	return &w
}

func (b *Bead) doneWaiting() {
	w := b.editWait()
	b.setEditWait(editWait{Head: w.Head, Edits: w.Edits, Renames: w.Renames})
}

func (g *Governor) awaitEdited(ctx context.Context, b *Bead, pr *PRState, w *editWait) (lost string) {
	late := time.Since(time.Unix(w.At, 0)) > editedStart
	var missing, unclear []string
	waiting, open := false, false
	for _, e := range w.Runs {
		runs, err := g.forge.RunsAt(ctx, b.Repo, e.Workflow, w.Head)
		if err != nil {
			log.Printf("%s: PR #%d: the runs of %s after the description edit: %v", b.ID, pr.Number, e.Workflow, err)
			if late && forgeRefused(err) {
				missing = append(missing, e.Workflow)
			} else {
				waiting = true
			}
			continue
		}
		runs = slices.DeleteFunc(runs, func(r WorkflowRun) bool { return r.Event != e.Event })
		fresh := slices.DeleteFunc(slices.Clone(runs), func(r WorkflowRun) bool { return r.ID <= e.After })
		switch {
		case slices.ContainsFunc(fresh, func(r WorkflowRun) bool { return r.Status != "completed" }):
			open = true
		case e.Owed == 0 && len(fresh) > 0:
		case e.Owed > 0 && len(fresh) > e.Owed && !slices.ContainsFunc(fresh, func(r WorkflowRun) bool { return r.Conclusion != "success" }):
		case !late:
			waiting = true
		case len(fresh) > 0:
			unclear = append(unclear, e.Workflow)
		default:
			missing = append(missing, e.Workflow)
		}
	}
	if waiting || len(missing)+len(unclear) > 0 {
		if p, err := g.forge.GetPR(ctx, b.Repo, pr.Number); err == nil && p.MergeableState == "dirty" {
			target := slices.DeleteFunc(slices.Clone(w.Runs), func(e editedRun) bool { return e.Event != "pull_request_target" })
			if len(target) < len(w.Runs) {
				w.Runs = target
				b.setEditWait(*w)
				return ""
			}
		}
	}
	if open {
		ci, err := g.forge.CIState(ctx, b.Repo, pr.Base.Ref, w.Head)
		if err == nil && len(ci.Stuck) > 0 && !g.clearStuck(ctx, b, pr, ci) {
			b.doneWaiting()
			return fmt.Sprintf("hive-lite edited the description of PR #%d, and %s %q, which reads it, has been %s since %s on %s and could not be cleared", pr.Number, parkStuck, ci.Stuck[0].Name, ci.Stuck[0].Status, ci.Stuck[0].Since, short(w.Head))
		}
	}
	if waiting || open {
		return ""
	}
	if len(unclear) > 0 {
		b.doneWaiting()
		return fmt.Sprintf("hive-lite edited the description of PR #%d, but cannot tell which new run of %s on %s is for that edit and which for an earlier event: a result there may still be about the old description",
			pr.Number, strings.Join(unclear, ", "), short(w.Head))
	}
	if len(missing) > 0 {
		b.doneWaiting()
		return fmt.Sprintf("hive-lite edited the description of PR #%d, but no run of %s for that edit appeared on %s within %s: a result there may still be about the old description",
			pr.Number, strings.Join(missing, ", "), short(w.Head), editedStart)
	}
	if b.StuckMark == cancelMark(w.Head) {
		ci, err := g.forge.CIState(ctx, b.Repo, pr.Base.Ref, w.Head)
		if err != nil || g.clearStuck(ctx, b, pr, ci) {
			return ""
		}
	}
	b.doneWaiting()
	return ""
}
