package main

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func FuzzDispatchInputs(f *testing.F) {
	f.Fuzz(func(t *testing.T, src []byte) {
		out := dispatchInputs(src)
		if len(out) > strings.Count(string(src), "\n")+1 {
			t.Fatalf("more inputs (%d) than lines", len(out))
		}
	})
}

func FuzzRunText(f *testing.F) {
	f.Fuzz(func(t *testing.T, s string) {
		if out := runText(s); len(out) > len(s) {
			t.Fatalf("runText output %d > input %d", len(out), len(s))
		}
		if out := uncomment(s); len(out) > len(s) {
			t.Fatalf("uncomment output %d > input %d", len(out), len(s))
		}
	})
}

func FuzzZipTexts(f *testing.F) {
	f.Fuzz(func(t *testing.T, b []byte) {
		for name, s := range zipTexts(b) {
			if len(s) > 1<<20 {
				t.Fatalf("%q: %d bytes exceeds 1 MiB", name, len(s))
			}
			if !utf8.ValidString(s) || strings.ContainsRune(s, 0) {
				t.Fatalf("%q: non-UTF-8 or NUL content kept", name)
			}
		}
	})
}

func FuzzAllowed(f *testing.F) {
	f.Fuzz(func(t *testing.T, rule, method, path string) {
		rules := []string{rule}
		got := allowed(rules, method, path)
		m, prefix, ok := strings.Cut(rule, " ")
		literal := ok && (m == "*" || strings.EqualFold(m, method)) && strings.HasPrefix(path, prefix)
		if got != literal {
			t.Fatalf("allowed=%v but literal match=%v", got, literal)
		}
		// A path with a ".." segment is never canonical, so the proxy
		// rejects it before the allowlist can match across it.
		for _, seg := range strings.Split(path, "/") {
			if seg == ".." && canonical(path, path) {
				t.Fatalf("canonical accepted %q", path)
			}
		}
	})
}
