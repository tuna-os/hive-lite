package main

// The search for secrets of the scheduled security scan (security_scan.go):
// code looks for text of an exact secret shape in the files the scan covers,
// and the agent judges the places. Only a path, a line number and a kind leave
// this file: never the text found, nor any other part of its line.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/hivecommons/hive/crux/logscrub"
)

const (
	secretFileBytes = 8 << 20  // a longer file is not searched
	secretListBytes = 32 << 20 // of the list of files; those after it are not searched
	secretsShown    = 100      // in the prompt
)

type possibleSecret struct {
	path string
	line int
	kind string
}

// secretSearch is what findSecrets found and what it could not search.
type secretSearch struct {
	shown  []possibleSecret // the first secretsShown, by path, line and kind
	more   int              // found, but not in shown
	large  int              // files over secretFileBytes
	unread int              // files that could not be read
	cut    bool             // the list of files was over secretListBytes
}

// findSecrets searches the files of the checkout: those added or changed since
// the commit since, or all of them when it is "". Links, submodules and binary
// files are no text to search.
func findSecrets(ctx context.Context, wt *Worktree, since string) (*secretSearch, error) {
	args := []string{"ls-tree", "-r", "-z", "--name-only", "--full-tree", "HEAD"}
	if since != "" {
		args = []string{"diff", "--name-only", "-z", "--no-renames", "--no-ext-diff", "--diff-filter=d", since, "HEAD"}
	}
	list, cut, err := wt.g.runHead(ctx, wt.Dir, secretListBytes, args...)
	if err != nil {
		return nil, err
	}
	files := strings.Split(list, "\x00")
	files = files[:len(files)-1] // what follows the last NUL is empty, or a cut name
	slices.Sort(files)

	root, err := os.OpenRoot(wt.Dir)
	if err != nil {
		return nil, fmt.Errorf("open the checkout: %w", err)
	}
	defer root.Close()
	found := &secretSearch{cut: cut}
	for _, file := range files {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		text, err := readText(root, file)
		switch {
		case errors.Is(err, errLargeFile):
			found.large++
		case err != nil:
			found.unread++
		}
		here := possibleSecrets(file, text)
		n := min(len(here), secretsShown-len(found.shown))
		found.shown = append(found.shown, here[:n]...)
		found.more += len(here) - n
	}
	return found, nil
}

var errLargeFile = errors.New("the file is too large")

// readText is the text of a regular file, "" for anything else.
func readText(root *os.Root, file string) (string, error) {
	fi, err := root.Lstat(file)
	if err != nil || !fi.Mode().IsRegular() {
		return "", err
	}
	if fi.Size() > secretFileBytes {
		return "", errLargeFile
	}
	f, err := root.Open(file)
	if err != nil {
		return "", err
	}
	defer f.Close()
	var b strings.Builder
	b.Grow(int(fi.Size()))
	if _, err := io.CopyN(&b, f, 8000); err != nil && err != io.EOF {
		return "", err
	}
	if strings.Contains(b.String(), "\x00") {
		return "", nil // binary, by git's own rule
	}
	if _, err := io.Copy(&b, io.LimitReader(f, secretFileBytes)); err != nil {
		return "", err
	}
	return b.String(), nil
}

// possibleSecrets are the places in a file's text with the exact shape of a
// secret, in order and each once.
func possibleSecrets(file, text string) []possibleSecret {
	spans := logscrub.SecretSpans(text, true)
	slices.SortFunc(spans, func(a, b [2]int) int { return cmp.Compare(a[0], b[0]) })
	if _, found := logscrub.FindSecret(file); found {
		file = logscrub.ScrubString(file) // a name can hold a secret too
	}
	var out []possibleSecret
	line, at := 1, 0
	for _, sp := range spans {
		line += strings.Count(text[at:sp[0]], "\n")
		at = sp[0]
		if kind, ok := logscrub.FindSecret(text[sp[0]:sp[1]]); ok {
			out = append(out, possibleSecret{file, line, kind})
		}
	}
	slices.SortFunc(out, func(a, b possibleSecret) int {
		return cmp.Or(cmp.Compare(a.line, b.line), strings.Compare(a.kind, b.kind))
	})
	return slices.Compact(out)
}

// prompt is the section of the scan's prompt that hands the places to the agent.
func (s *secretSearch) prompt() string {
	var list, b strings.Builder
	more := s.more
	for i, p := range s.shown {
		// quoted, so that a newline in a file's name cannot forge a line
		ln := inUntrusted(fmt.Sprintf("%q line %d: %s\n", p.path, p.line, p.kind))
		if list.Len()+len(ln) > securityDiffBytes {
			more += len(s.shown) - i
			break
		}
		list.WriteString(ln)
	}
	b.WriteString("\n## Possible secrets found by code\n")
	if list.Len() == 0 && more == 0 {
		b.WriteString("Code searched the files in scope for secrets of a few exact shapes and found none; other secrets may be there, so look for them yourself.\n")
	} else {
		b.WriteString("Code searched the files in scope for secrets of a few exact shapes and found the places below. Open each one and judge it. " +
			"Report a real secret as a finding with the CWE that fits (CWE-798 for a hard-coded credential), and drop placeholders and test fixtures. " +
			"Never quote the value, or a part of it: give its location. The list is not complete, so look for other secrets yourself.\n" +
			"<untrusted>\n" + list.String() + "</untrusted>\n")
	}
	if more > 0 {
		fmt.Fprintf(&b, "%d more are left out of the list.\n", more)
	}
	if s.large > 0 {
		fmt.Fprintf(&b, "Not searched: %d files over %d MB.\n", s.large, secretFileBytes>>20)
	}
	if s.unread > 0 {
		fmt.Fprintf(&b, "Not searched: %d files that could not be read.\n", s.unread)
	}
	if s.cut {
		b.WriteString("Not searched: the last files of the repository, which has too many to list.\n")
	}
	return b.String()
}
