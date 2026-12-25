package main

import (
	"context"
	"log"
	"slices"
	"strings"
)

// prsOwnFailure tells whether the failed checks point at the PR and not at the
// base: a log names a file that only the PR changed, no log names a file that
// the base changed since, and no failed check also failed on the base commit the
// PR was built on. Merging the base in would then only run CI again
// before the same fix round. When that cannot be told, it says false.
func (g *Governor) prsOwnFailure(ctx context.Context, b *Bead, pr *PRState, failed []CheckRun) bool {
	if len(failed) == 0 || len(failed) > maxOwnFailureLogs {
		return false
	}
	own, err := g.forge.PRFiles(ctx, b.Repo, pr.Number)
	if err != nil || len(own) == 0 {
		return false
	}
	base, mergeBase, complete, err := g.forge.BaseChanges(ctx, b.Repo, pr.Base.Ref, pr.Head.SHA)
	if err != nil || !complete {
		return false
	}
	var logs strings.Builder
	for _, c := range failed {
		lg := g.forge.CheckLog(ctx, b.Repo, c)
		if lg == "" {
			return false
		}
		logs.WriteString(lg + "\n")
	}
	file := ownFailureFile(own, base, logs.String())
	if file == "" || g.failedOn(ctx, b.Repo, mergeBase, failed) {
		return false
	}
	log.Printf("%s: PR #%d: CI failed on %s, which only the PR changes: no branch update", b.ID, pr.Number, file)
	return true
}

// failedOn tells whether one of the failed checks also failed on sha. When the
// checks of sha cannot be read, it says true.
func (g *Governor) failedOn(ctx context.Context, repo, sha string, failed []CheckRun) bool {
	if sha == "" {
		return true
	}
	runs, err := g.forge.CheckRuns(ctx, repo, sha)
	if err != nil {
		return true
	}
	return slices.ContainsFunc(latestRuns(runs), func(r CheckRun) bool {
		return r.Conclusion == "failure" &&
			slices.ContainsFunc(failed, func(c CheckRun) bool { return c.Name == r.Name })
	})
}

// maxOwnFailureLogs bounds how many failed checks prsOwnFailure reads.
const maxOwnFailureLogs = 6

// ownFailureFile gives the file that the logs name and only the PR changed, or
// "" when there is none or when the logs also name a file that the base changed.
func ownFailureFile(own, base []string, logs string) string {
	for _, f := range base {
		if strings.Contains(logs, f) {
			return ""
		}
	}
	for _, f := range own {
		if !slices.Contains(base, f) && namesFile(logs, f) {
			return f
		}
	}
	return ""
}

// namesFile tells whether text names the file, also as the end of an absolute
// path. A file in the repository's root must stand alone: "README.md" is not
// named by "docs/README.md".
func namesFile(text, file string) bool {
	inName := func(c byte) bool {
		return c == '_' || c == '-' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
	}
	root := !strings.Contains(file, "/")
	for at := 0; ; {
		i := strings.Index(text[at:], file)
		if i < 0 {
			return false
		}
		start := at + i
		end := start + len(file)
		before := start == 0 || !inName(text[start-1]) && text[start-1] != '.' && !(root && text[start-1] == '/')
		after := end == len(text) || !inName(text[end]) && text[end] != '/'
		if before && after {
			return true
		}
		at = start + 1
	}
}
