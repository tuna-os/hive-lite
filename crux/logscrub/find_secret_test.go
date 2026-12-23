package logscrub

import (
	"slices"
	"strings"
	"testing"
)

// Fixture values are assembled at runtime so the literal strings never
// resemble a real credential to repository scanners.
func TestFindSecretReportsExactShapeCategories(t *testing.T) {
	cases := []struct {
		name, text, category string
	}{
		{"hive-canary", "marker HIVE-CANARY-" + strings.Repeat("0a", 24), "hive-canary"},
		{"github-token", "token gh" + "p_abcdefghijklmnopqrstuvwxyz", "github-token"},
		{"jwt", "jwt eyJaaaaaaaaaaaaaaaaaaaa.bbbbbbbbbbbbbbbbbbbb.cccccccccccccccccccc", "jwt"},
		{"aws-access-key", "key AKIA" + "IOSFODNN7EXAMPLE", "aws-access-key"},
		{"slack-webhook-url", "hook " + fakeSlackWebhookURL, "slack-webhook-url"},
		{"discord-webhook-url", "hook https://discord.com/api/webhooks/123456789/abcDEF_ghi-JKL", "discord-webhook-url"},
		{"slack-token", "token " + fakeSlackBotToken, "slack-token"},
		{"slack-app-token", "token " + fakeSlackAppToken, "slack-app-token"},
		{"private-key", "-----BEGIN RSA PRIVATE KEY-----\nMIIE\n-----END RSA PRIVATE KEY-----", "private-key"},
		{"encrypted-private-key", "-----BEGIN ENCRYPTED PRIVATE KEY-----\nMIIE\n-----END ENCRYPTED PRIVATE KEY-----", "encrypted-private-key"},
		{"pgp-private-key", "-----BEGIN PGP PRIVATE KEY BLOCK-----\nlQ\n-----END PGP PRIVATE KEY BLOCK-----", "pgp-private-key"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			category, found := FindSecret(tc.text)
			if !found || category != tc.category {
				t.Fatalf("FindSecret(%q) = (%q, %v), want (%q, true)", tc.text, category, found, tc.category)
			}
		})
	}
}

func TestFindSecretSkipsHeuristicShapesAndPlaceholders(t *testing.T) {
	cases := []struct{ name, text string }{
		{"plain prose", "nothing to see here"},
		{"api-key is heuristic", "key sk-test-fixture-key-1234"},
		{"bearer is heuristic", "Authorization: Bearer fixturetoken1234567890"},
		{"basic-auth is heuristic", `authorization: Basic dXNlcjpwYXNz`},
		{"slack token without a digit is skipped", "token xox" + "b-abcdefghijklmnop"},
		{"canary too short", "HIVE-CANARY-" + strings.Repeat("0a", 10)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if category, found := FindSecret(tc.text); found {
				t.Fatalf("FindSecret(%q) = (%q, true), want not found", tc.text, category)
			}
		})
	}
}

// A skipped match must not end the search for its pattern: a digitless
// placeholder earlier in the text (README prose, a fixture) must not hide a
// real token of the same shape that follows it.
func TestFindSecretSkippedMatchDoesNotHideLaterMatch(t *testing.T) {
	text := "example xox" + "b-abcdefghijklmnop then real " + fakeSlackBotToken
	category, found := FindSecret(text)
	if !found || category != "slack-token" {
		t.Fatalf("FindSecret(%q) = (%q, %v), want (\"slack-token\", true)", text, category, found)
	}
}

// Every heuristic pattern FindSecret skips must still be masked by
// ScrubString, so marking a shape heuristic never weakens log scrubbing.
func TestHeuristicShapesStillScrubbed(t *testing.T) {
	for _, p := range secretPatterns {
		if !p.heuristic {
			continue
		}
		var sample string
		switch p.category {
		case "api-key":
			sample = "key sk-abcdefghijklmnop"
		case "bearer-token":
			sample = "Authorization: Bearer abcdefghijklmnopqrstuvwxyz"
		case "basic-auth":
			sample = "authorization: Basic dXNlcjpwYXNz"
		default:
			t.Fatalf("heuristic pattern %q has no sample in this test; add one", p.category)
		}
		if got := ScrubString(sample); !strings.Contains(got, redacted) {
			t.Fatalf("ScrubString(%q) = %q, want %s", sample, got, redacted)
		}
	}
}

// Cutting the spans out must leave what ScrubString leaves.
func TestSecretSpansMatchesScrubString(t *testing.T) {
	key := "s" + "k-test-key-123"
	for text, exact := range map[string]int{
		"plain text": 0,
		"a " + fakeSlackBotToken + " b " + fakeSlackBotToken: 2,
		"use " + key + " here":                               0, // heuristic
		"example xox" + "b-abcdefghijklmnop":                 0, // skipped
		"id AK" + "IAIOSFODNN7EXAMPLE and " + key + ".":      1,
	} {
		got, last := "", 0
		spans := SecretSpans(text, false)
		slices.SortFunc(spans, func(a, b [2]int) int { return a[0] - b[0] })
		for _, sp := range spans {
			got, last = got+text[last:sp[0]]+redacted, sp[1]
		}
		if got += text[last:]; got != ScrubString(text) {
			t.Errorf("%q: spans give %q, ScrubString %q", text, got, ScrubString(text))
		}
		if n := len(SecretSpans(text, true)); n != exact {
			t.Errorf("%q: %d exact spans, want %d", text, n, exact)
		}
	}
}
