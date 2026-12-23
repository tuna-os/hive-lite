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

type editWait struct {
	Head string      `json:"head"`
	At   int64       `json:"at"`
	Runs []editedRun `json:"runs"`
}

type editedRun struct {
	Workflow string `json:"workflow"`
	Event    string `json:"event"`
	After    int64  `json:"after"`
	Filtered bool   `json:"filtered,omitempty"`
}

const editedStart = 15 * time.Minute

var (
	wfOnRE     = regexp.MustCompile(`(?m)^(?:on|"on"|'on')[ \t]*:`)
	wfTopRE    = regexp.MustCompile(`\n[^\s}\]-]`)
	wfPREvent  = regexp.MustCompile(`(?m)(^[ \t]*|[{,][ \t]*)["']?(pull_request_target|pull_request)["']?[ \t]*:`)
	wfTypesRE  = regexp.MustCompile(`\btypes["']?[ \t]*:\s*(\[[^\]]*\]|(?:-[ \t]+\S+\s*)+|["'\w]+)`)
	wfEditedRE = regexp.MustCompile(`\bedited\b`)
	wfFilterRE = regexp.MustCompile(`\b(?:paths|branches)(?:-ignore)?["']?[ \t]*:`)
)

func editedTriggers(src string) map[string]bool {
	src = uncomment(strings.ReplaceAll(src, "\r\n", "\n"))
	at := wfOnRE.FindStringIndex(src)
	if at == nil {
		return nil
	}
	on := src[at[1]:]
	if end := wfTopRE.FindStringIndex(on); end != nil {
		on = on[:end[0]]
	}
	out := map[string]bool{}
	for _, m := range wfPREvent.FindAllStringSubmatchIndex(on, -1) {
		conf := eventConfig(on, m[3]-m[2], m[1])
		if t := wfTypesRE.FindStringSubmatch(conf); t != nil && wfEditedRE.MatchString(t[1]) {
			out[on[m[4]:m[5]]] = wfFilterRE.MatchString(conf)
		}
	}
	return out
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

func (r *Roles) expectEdited(ctx context.Context, repo string, pr *PRState) ([]editedRun, error) {
	mirror, err := r.git.mirror(ctx, repo)
	if err != nil {
		return nil, fmt.Errorf("%w: mirror: %w", errForgeDown, err)
	}
	merged := pr.Head.SHA
	if out, err := r.git.run(ctx, mirror, "merge-tree", "--write-tree", "--no-messages", "refs/heads/"+pr.Base.Ref, pr.Head.SHA); err == nil {
		merged = strings.TrimSpace(out)
	}
	branch, err := r.forge.DefaultBranch(ctx, repo)
	if err != nil {
		return nil, err
	}
	var out []editedRun
	for _, from := range []struct{ event, rev string }{{"pull_request", merged}, {"pull_request_target", "refs/heads/" + branch}} {
		files, err := r.workflowsAt(ctx, repo, from.rev)
		if err != nil {
			return nil, err
		}
		for _, name := range slices.Sorted(maps.Keys(files)) {
			filtered, ok := editedTriggers(files[name])[from.event]
			if !ok {
				continue
			}
			runs, err := r.forge.RunsAt(ctx, repo, name, pr.Head.SHA)
			if err != nil {
				return nil, err
			}
			e := editedRun{Workflow: name, Event: from.event, Filtered: filtered}
			for _, w := range runs {
				if w.Event == e.Event {
					e.After = max(e.After, w.ID)
				}
			}
			out = append(out, e)
		}
	}
	return out, nil
}

func (b *Bead) editedAt(sha string) *editWait {
	var w editWait
	if b.EditWait == "" || json.Unmarshal([]byte(b.EditWait), &w) != nil || w.Head != sha {
		return nil
	}
	return &w
}

func (g *Governor) awaitEdited(ctx context.Context, b *Bead, pr *PRState, w *editWait) (lost string) {
	late := time.Since(time.Unix(w.At, 0)) > editedStart
	var missing []string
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
		switch {
		case slices.ContainsFunc(runs, func(r WorkflowRun) bool { return r.Status != "completed" }):
			open = true
		case slices.ContainsFunc(runs, func(r WorkflowRun) bool { return r.ID > e.After }):
		case !late:
			waiting = true
		case e.Filtered && len(runs) == 0:
		default:
			missing = append(missing, e.Workflow)
		}
	}
	if waiting || len(missing) > 0 {
		if p, err := g.forge.GetPR(ctx, b.Repo, pr.Number); err == nil && p.MergeableState == "dirty" {
			b.EditWait = ""
			return ""
		}
	}
	if open {
		ci, err := g.forge.CIState(ctx, b.Repo, w.Head)
		if err == nil && len(ci.Stuck) > 0 && !g.clearStuck(ctx, b, pr, ci) {
			b.EditWait = ""
			return fmt.Sprintf("hive-lite edited the description of PR #%d, and %s %q, which reads it, has been %s since %s on %s and could not be cleared", pr.Number, parkStuck, ci.Stuck[0].Name, ci.Stuck[0].Status, ci.Stuck[0].Since, short(w.Head))
		}
	}
	if waiting || open {
		return ""
	}
	if len(missing) > 0 {
		b.EditWait = ""
		return fmt.Sprintf("hive-lite edited the description of PR #%d, but no run of %s for that edit appeared on %s within %s: a result there may still be about the old description",
			pr.Number, strings.Join(missing, ", "), short(w.Head), editedStart)
	}
	if b.StuckMark == cancelMark(w.Head) {
		ci, err := g.forge.CIState(ctx, b.Repo, w.Head)
		if err != nil || g.clearStuck(ctx, b, pr, ci) {
			return ""
		}
	}
	b.EditWait = ""
	return ""
}
