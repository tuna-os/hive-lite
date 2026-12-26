package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const followUpMarker = "<!-- hive-lite:follow-up fp=%s -->"

var (
	followUpFpRE    = regexp.MustCompile(`<!-- hive-lite:follow-up fp=([a-z0-9._:-]+) -->`)
	followUpCleanRE = regexp.MustCompile(`[^a-z0-9._:-]+`)
)

type filedFollowUp struct {
	Repo       string
	Number     int
	Title      string
	Actionable bool
	Existed    bool
}

func followUpFP(srcRepo string, srcIssue int, targetRepo string, f FollowUp) string {
	if raw := strings.TrimSpace(f.Fingerprint); raw != "" {
		if fp := trunc(followUpCleanRE.ReplaceAllString(strings.ToLower(raw), "-"), 120); fp != "" {
			return fp
		}
	}
	sum := sha256.Sum256([]byte(strings.ToLower(srcRepo) + "#" + strconv.Itoa(srcIssue) + "\x00" + strings.ToLower(targetRepo) + "\x00" + strings.TrimSpace(f.Title)))
	prefix := followUpCleanRE.ReplaceAllString(strings.ToLower(srcRepo), "-")
	return trunc(fmt.Sprintf("%s-%d-%s", prefix, srcIssue, hex.EncodeToString(sum[:6])), 120)
}

func (g *Governor) fileFollowUps(ctx context.Context, b *Bead, d *Decision) ([]filedFollowUp, error) {
	if len(d.FollowUps) == 0 {
		return nil, nil
	}
	openByRepo := map[string]map[string]int{}
	seen := map[string]bool{}
	var filed []filedFollowUp
	for _, f := range d.FollowUps {
		targetRepo, ok := g.cfg.managedRepo(f.Repo)
		if !ok {
			return nil, fmt.Errorf("follow_ups refused: repo %q is not in this spoke's or a peer spoke's roster", f.Repo)
		}
		title := trunc(strings.TrimSpace(f.Title), 200)
		fp := followUpFP(b.Repo, b.Issue, targetRepo, f)
		key := strings.ToLower(targetRepo) + "\x00" + fp
		if seen[key] {
			continue
		}
		seen[key] = true

		if existing := g.store.FollowUp(targetRepo, fp); existing > 0 {
			filed = append(filed, filedFollowUp{Repo: targetRepo, Number: existing, Title: title, Actionable: f.Actionable, Existed: true})
			continue
		}
		if existing := g.store.FollowUp(b.Repo, fp); existing > 0 {
			filed = append(filed, filedFollowUp{Repo: b.Repo, Number: existing, Title: title, Actionable: f.Actionable, Existed: true})
			continue
		}

		fps, ok := openByRepo[targetRepo]
		if !ok {
			is, err := g.forge.OpenIssues(ctx, targetRepo, 2)
			if err != nil {
				return nil, fmt.Errorf("%w: listing open issues in %s: %w", errInfra, targetRepo, err)
			}
			fps = map[string]int{}
			for _, item := range is {
				for _, m := range followUpFpRE.FindAllStringSubmatch(item.Body, -1) {
					fps[m[1]] = item.Number
				}
			}
			openByRepo[targetRepo] = fps
		}
		if existing := fps[fp]; existing > 0 {
			g.store.SetFollowUp(targetRepo, fp, existing, b.Repo, b.Issue)
			filed = append(filed, filedFollowUp{Repo: targetRepo, Number: existing, Title: title, Actionable: f.Actionable, Existed: true})
			continue
		}

		by := "hive-lite"
		if d.Agent != "" {
			by += " decider `" + d.Agent + "`"
		}
		body := fmt.Sprintf("%s\n\n---\n🐝 Follow-up from %s#%d (filed by %s).\n"+followUpMarker,
			strings.TrimSpace(f.Body), b.Repo, b.Issue, by, fp)
		labels := slices.Clone(f.labels)
		if f.Actionable && g.cfg.Intake.Actionable != "" {
			labels = append(labels, g.cfg.Intake.Actionable)
		}
		n, err := g.forge.CreateIssue(ctx, d.RunID, targetRepo, title, body, labels)
		var he *HTTPError
		if err != nil && !strings.EqualFold(targetRepo, b.Repo) && errors.As(err, &he) && (he.Status == 410 || (he.Status == 403 && strings.Contains(strings.ToLower(he.Body), "repository was archived"))) {
			body = fmt.Sprintf("This belongs in %s, which cannot take issues (issues turned off or repository archived), so it is tracked here.\n\n%s", targetRepo, body)
			if n, err = g.forge.CreateIssue(ctx, d.RunID, b.Repo, title, body, labels); err == nil {
				g.store.SetFollowUp(b.Repo, fp, n, b.Repo, b.Issue)
				filed = append(filed, filedFollowUp{Repo: b.Repo, Number: n, Title: title, Actionable: f.Actionable})
				continue
			}
		}
		if err != nil {
			return nil, fmt.Errorf("creating follow-up in %s: %w", targetRepo, err)
		}
		fps[fp] = n
		g.store.SetFollowUp(targetRepo, fp, n, b.Repo, b.Issue)
		filed = append(filed, filedFollowUp{Repo: targetRepo, Number: n, Title: title, Actionable: f.Actionable})
	}
	// Before the caller drops its own copy, so that a restart hands it over again.
	for _, f := range d.FollowUps {
		if f.fix == "" {
			continue
		}
		repo, _ := g.cfg.managedRepo(f.Repo)
		fp := followUpFP(b.Repo, b.Issue, repo, f)
		n := g.store.FollowUp(repo, fp)
		if n == 0 { // filed here, as repo cannot take issues
			repo, n = b.Repo, g.store.FollowUp(b.Repo, fp)
		}
		if n == 0 {
			return nil, fmt.Errorf("the follow-up %q is not on record: its unpushed change stays", f.Title)
		}
		if err := g.store.handFix(beadID(repo, n), f.fix); err != nil {
			return nil, err
		}
	}
	return filed, nil
}

func (g *Governor) admitBlockers(ctx context.Context, b *Bead, d *Decision) ([]blocker, error) {
	bs, why := blockerRefs(g.cfg, b, d)
	if why != "" {
		return nil, errors.New("wait refused: " + why)
	}
	admit := make([]bool, len(bs))
	for i := range bs {
		bl := &bs[i]
		is, err := g.forge.GetIssue(ctx, bl.Repo, bl.Number)
		switch {
		case isNotFound(err):
			return nil, fmt.Errorf("wait refused: waits_on %s#%d: no such issue", bl.Repo, bl.Number)
		case err != nil:
			return nil, fmt.Errorf("%w: reading %s#%d: %w", errInfra, bl.Repo, bl.Number, err)
		case is.State == "closed":
			return nil, fmt.Errorf("wait refused: waits_on %s#%d is already closed", bl.Repo, bl.Number)
		case is.PullRequest != nil:
			bl.Note = "a pull request"
		case !g.cfg.mayAdmit(is.Labels) || hasLabel(is.Labels, g.cfg.Intake.Decision):
			bl.Note = "not queued: its labels hold it or leave it to a person"
		case slices.ContainsFunc(g.cfg.admissionLabels(), func(l string) bool { return hasLabel(is.Labels, l) }):
			bl.Note = "already queued"
		default:
			admit[i], bl.Note = true, "queued for an agent now"
		}
	}
	for i, bl := range bs {
		if !admit[i] {
			continue
		}
		if err := g.forge.AddLabel(ctx, d.RunID, bl.Repo, bl.Number, g.cfg.Intake.Actionable); err != nil {
			return nil, fmt.Errorf("queueing %s#%d: %w", bl.Repo, bl.Number, err)
		}
	}
	return bs, nil
}

func formatBlockers(bs []blocker) string {
	if len(bs) == 0 {
		return ""
	}
	var s strings.Builder
	s.WriteString("\n\n**Waits on:**\n")
	for _, bl := range bs {
		fmt.Fprintf(&s, "- %s#%d (%s)\n", bl.Repo, bl.Number, bl.Note)
	}
	return strings.TrimRight(s.String(), "\n")
}

// newlyFiled reports whether any of filed was not filed before.
func newlyFiled(filed []filedFollowUp) bool {
	return slices.ContainsFunc(filed, func(f filedFollowUp) bool { return !f.Existed })
}

func formatFollowUps(filed []filedFollowUp) string {
	if len(filed) == 0 {
		return ""
	}
	var s strings.Builder
	s.WriteString("\n\n**Follow-up issues filed:**\n")
	for _, f := range filed {
		note := "for a person"
		if f.Actionable {
			note = "actionable"
		}
		if f.Existed {
			note += ", already filed"
		}
		fmt.Fprintf(&s, "- %s#%d — %s (%s)\n", f.Repo, f.Number, f.Title, note)
	}
	return strings.TrimRight(s.String(), "\n")
}
