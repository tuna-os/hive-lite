package main

import (
	"context"
	"fmt"
	"html"
	"regexp"
	"slices"
	"strings"
)

func (f *Forge) CheckLog(ctx context.Context, repo string, c CheckRun) string {
	return f.CheckLogTail(ctx, repo, c, 12000)
}

func (f *Forge) CheckLogTail(ctx context.Context, repo string, c CheckRun, n int) string {
	if c.App == nil || c.App.Slug != "github-actions" || c.ID == 0 {
		t := checkText(c.Output.Text, max(n, 12000))
		if isPaCCheck(c, "", f.cfg.PaC()) && !showsFailure(t) {
			if f.pacNeverStarted(ctx, repo, c) {
				return neverStartedNote
			}
			lg, err := pacClusterLog(ctx, c.Output.Text)
			if err != nil {
				f.pacLogFailed(repo, c, err)
			}
			if lg != "" {
				return failureExcerpt(lg, n)
			}
		}
		if len(t) > n {
			t = t[len(t)-n:]
		}
		return t
	}
	return f.JobLog(ctx, repo, c.ID, n)
}

func (f *Forge) JobLog(ctx context.Context, repo string, id int64, n int) string {
	type annotation struct {
		Level   string `json:"annotation_level"`
		Title   string `json:"title"`
		Message string `json:"message"`
		Path    string `json:"path"`
		Line    int    `json:"start_line"`
	}
	var anns []annotation
	var out strings.Builder
	if f.gh.Do(ctx, "GET", fmt.Sprintf("/repos/%s/check-runs/%d/annotations?per_page=100", repo, id), nil, &anns) == nil {
		rank := func(a annotation) int {
			if a.Level == "failure" {
				return 0
			}
			return 1
		}
		slices.SortStableFunc(anns, func(a, b annotation) int { return rank(a) - rank(b) })
		for _, a := range anns {
			if a.Level == "notice" {
				continue
			}
			fmt.Fprintf(&out, "[%s] %s", a.Level, trunc(strings.TrimSpace(a.Title+" "+a.Message), 1000))
			if a.Path != "" && a.Path != ".github" {
				fmt.Fprintf(&out, " (%s:%d)", a.Path, a.Line)
			}
			out.WriteString("\n")
		}
	}
	raw, err := f.gh.Raw(ctx, fmt.Sprintf("/repos/%s/actions/jobs/%d/logs", repo, id), 8<<20)
	if err != nil && out.Len() == 0 {
		return ""
	}
	return boundedJobLog(out.String(), trimCleanup(raw), n)
}

func boundedJobLog(annotations, log string, budget int) string {
	if budget <= 0 {
		return ""
	}
	if annotations == "" {
		return failureExcerpt(log, budget)
	}

	const annotationsHeader = "Annotations:\n"
	const logHeader = "\nLog:\n"
	fullLog := failureExcerpt(log, budget)
	full := annotationsHeader + annotations
	if fullLog != "" {
		full += logHeader + fullLog
	}
	if len(full) <= budget {
		return full
	}
	if fullLog == "" {
		return full[:budget]
	}

	annotationBudget := (budget - len(annotationsHeader) - len(logHeader)) / 2
	if annotationBudget <= 0 {
		return full[:budget]
	}
	annotations = boundedAnnotationText(annotations, annotationBudget)
	logBudget := budget - len(annotationsHeader) - len(annotations) - len(logHeader)
	if logBudget <= 0 {
		return (annotationsHeader + annotations)[:budget]
	}
	log = failureExcerpt(log, logBudget)
	return annotationsHeader + annotations + logHeader + log
}

func boundedAnnotationText(annotations string, budget int) string {
	if len(annotations) <= budget {
		return annotations
	}
	const marker = "[annotations truncated]\n"
	if budget <= len(marker) {
		return annotations[:budget]
	}
	prefix := annotations[:budget-len(marker)]
	if i := strings.LastIndexByte(prefix, '\n'); i >= 0 {
		prefix = prefix[:i+1]
	}
	if prefix == "" {
		prefix = annotations[:budget-len(marker)]
	}
	return prefix + marker
}

var postStepRE = regexp.MustCompile(`^(?:##\[group\])?(?:Post job cleanup\.|Post Run [^\s/]+/\S+)$`)

func trimCleanup(log string) string {
	lines := strings.Split(log, "\n")
	cut := -1
	for i, l := range lines {
		t := strings.TrimSpace(stripTS(l))
		if strings.HasPrefix(t, "##[error]") {
			cut = -1
		} else if cut < 0 && postStepRE.MatchString(t) {
			cut = i
		}
	}
	if cut >= 0 {
		return strings.TrimRight(strings.Join(lines[:cut], "\n"), "\n")
	}
	return log
}

var (
	htmlTagRE   = regexp.MustCompile(`<[^>]*>`)
	blankLineRE = regexp.MustCompile(`\n{3,}`)
)

func checkText(text string, budget int) string {
	t := html.UnescapeString(htmlTagRE.ReplaceAllString(strings.ReplaceAll(text, "<br>", "\n"), " "))
	t = strings.TrimSpace(blankLineRE.ReplaceAllString(t, "\n\n"))
	if len(t) > budget {
		t = t[len(t)-budget:]
	}
	return t
}
