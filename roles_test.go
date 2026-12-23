package main

import (
	"reflect"
	"strings"
	"testing"
)

func TestClaimQuotesPunctuationAndMalformedQuotes(t *testing.T) {
	tests := []struct {
		name   string
		claim  string
		quotes []string
		ok     bool
	}{
		{
			name:   "em dash after closing quote",
			claim:  `wrote "merge it"—nothing more`,
			quotes: []string{"merge it"},
			ok:     true,
		},
		{
			name:   "en dash after closing quote",
			claim:  `wrote "merge it"–then`,
			quotes: []string{"merge it"},
			ok:     true,
		},
		{
			name:   "hyphenated phrase",
			claim:  `"ship it"-style`,
			quotes: []string{"ship it"},
			ok:     true,
		},
		{
			name:   "apostrophe after closing quote",
			claim:  `the "go ahead"'s scope`,
			quotes: []string{"go ahead"},
			ok:     true,
		},
		{
			name:   "slash between quoted phrases",
			claim:  `"LGTM"/"ship it"`,
			quotes: []string{"LGTM", "ship it"},
			ok:     true,
		},
		{
			name:   "ellipsis after closing quote",
			claim:  `said "ok"…`,
			quotes: []string{"ok"},
			ok:     true,
		},
		{
			name:  "nested straight quotes",
			claim: `wrote "use the "foo" flag"`,
		},
		{
			name:  "unterminated straight quote",
			claim: `wrote "unterminated`,
		},
		{
			name:  "lone curly closer",
			claim: `”`,
		},
		{
			name:  "unit mark followed by unmatched opener",
			claim: `5" screws "x`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := claimQuotes(tt.claim)
			if (err == nil) != tt.ok {
				t.Fatalf("claimQuotes(%q) err = %v, want ok=%v", tt.claim, err, tt.ok)
			}
			if !reflect.DeepEqual(got, tt.quotes) {
				t.Errorf("claimQuotes(%q) quotes = %#v, want %#v", tt.claim, got, tt.quotes)
			}
			if err != nil && !strings.Contains(err.Error(), "character") {
				t.Errorf("claimQuotes(%q) error has no character position: %v", tt.claim, err)
			}
		})
	}
}
