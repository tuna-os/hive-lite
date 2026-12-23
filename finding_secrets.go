package main

// Secrets in the text of a security finding (tuna-os/hive-lite#310). The agent
// is told never to quote one, but it reads untrusted text and may be wrong or
// manipulated. So code looks: a finding that seems to hold a secret is kept
// private whatever its severity, and the secret is masked in all that is sent
// to the forge, the draft advisory included, as a person may publish it later.
// When in doubt it is a secret: a false alarm costs a draft advisory.

import (
	"html"
	"math"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/hivecommons/hive/crux/logscrub"
)

const secretMask = "[REDACTED]"

// secretCWEs are the weaknesses that are a secret in the code, the settings or
// a file. Such a finding may quote one that has no recognisable shape.
var secretCWEs = []string{"CWE-256", "CWE-257", "CWE-259", "CWE-260", "CWE-312", "CWE-313", "CWE-321", "CWE-526",
	"CWE-538", "CWE-540", "CWE-547", "CWE-555", "CWE-615", "CWE-798", "CWE-1392", "CWE-1393"}

var (
	// A private key, also one that is cut before its END line.
	pemRE = regexp.MustCompile(`(?s)(-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----).*?(-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----|\z)`)
	// Prefixes of well-known services that logscrub does not have.
	serviceKeyRE = regexp.MustCompile(`(?:glpat-|npm_|[srp]k_(?:live|test)_|whsec_|AIza|hf_|dop_v1_|pypi-|xox[a-z]-)[A-Za-z0-9_-]{10,}`)
	urlSecretRE  = regexp.MustCompile(`(://[^\s/:@"'<>]*:)([^\s/@"']+)(@)`)
	// name = value, in code, settings, JSON, YAML, a shell or a query string.
	assignRE = regexp.MustCompile("(?i)((?:passw(?:or)?d|passphrase|pwd|secret|token|credentials?|(?:api|access|private|signing|encryption|account)[_-]?key)[a-z0-9_-]*[\"'`]?[ \\t]*(?:=>|:=|={1,3}|:)[ \\t]*)" +
		"(\\$\\{\\{[^}\\n]*\\}\\}|<[A-Za-z _-]+>|\"[^\"\\n]*\"|'[^'\\n]*'|`[^`\\n]*`|[^\\s\"'`,;&]+)")
	// What is no secret as a value: a reference, a placeholder, a setting...
	plainValueRE = regexp.MustCompile(`(?i)^(?:|\$\{\{\s*[\w.-]+\s*\}\}|\$\{\w+\}|\$\w+|\{\{\s*[\w.-]+\s*\}\}|<[a-z _-]+>|%[a-z]|\*+|\.{3}|…|\[REDACTED\]|true|false|null|nil|none|read|write|inherit|required|string)[).\]}]*$`)
	// ... or code: a call, or a field of something.
	codeValueRE = regexp.MustCompile(`^(?:[A-Za-z_][\w.:]*\(.*|[A-Za-z_]+(?:\.[A-Za-z_]+)+[).\]}]*)$`)
	wordRE      = regexp.MustCompile(`^[A-Za-z]+$`)
	// Long runs that may be a random key.
	randomRE = regexp.MustCompile(`[A-Za-z0-9+/_-]{24,}={0,2}`)
)

// visible drops the control and invisible characters that could split a secret.
func visible(s string) string {
	return strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && (unicode.IsControl(r) || unicode.Is(unicode.Cf, r)) {
			return -1
		}
		return r
	}, s)
}

// maskSecrets is s with what looks like a secret masked; found tells if
// anything did.
func maskSecrets(s string) (masked string, found bool) {
	s = visible(s)
	out := pemRE.ReplaceAllString(s, "$1"+secretMask+"$2")
	out = logscrub.ScrubString(out)
	out = serviceKeyRE.ReplaceAllString(out, secretMask)
	out = urlSecretRE.ReplaceAllStringFunc(out, func(m string) string {
		p := urlSecretRE.FindStringSubmatch(m)
		if plainValueRE.MatchString(p[2]) {
			return m
		}
		return p[1] + secretMask + p[3]
	})
	out = maskAssigned(out)
	out = randomRE.ReplaceAllStringFunc(out, func(m string) string {
		if looksRandom(m) {
			return secretMask
		}
		return m
	})
	return out, out != s
}

// maskAssigned masks the values given to a name that says it is a secret.
func maskAssigned(s string) string {
	var b strings.Builder
	last := 0
	for _, m := range assignRE.FindAllStringSubmatchIndex(s, -1) {
		name, value, from, to := s[m[2]:m[3]], s[m[4]:m[5]], m[4], m[5]
		if q := value[0]; q == '"' || q == '\'' || q == '`' {
			value, from, to = value[1:len(value)-1], from+1, to-1
		} else if codeValueRE.MatchString(value) || prose(name, value, s[to:]) {
			continue
		}
		if plainValueRE.MatchString(value) {
			continue
		}
		b.WriteString(s[last:from] + secretMask)
		last = to
	}
	return b.String() + s[last:]
}

// prose: "no check of the token: anyone can read it" is a sentence.
func prose(name, value, rest string) bool {
	rest = strings.TrimLeft(rest, " \t")
	return strings.HasSuffix(name, ": ") && wordRE.MatchString(value) && rest != "" && unicode.IsLetter([]rune(rest)[0])
}

// looksRandom: m mixes capitals, small letters and digits as a random key
// does. A commit SHA or a digest does not, and a path repeats its letters more.
func looksRandom(m string) bool {
	var upper, lower, digit bool
	count := map[rune]int{}
	for _, r := range m {
		upper, lower, digit = upper || unicode.IsUpper(r), lower || unicode.IsLower(r), digit || unicode.IsDigit(r)
		count[r]++
	}
	bits := 0.0
	for _, n := range count {
		p := float64(n) / float64(len(m))
		bits -= p * math.Log2(p)
	}
	least := 4.0
	if strings.Contains(m, "/") {
		least = 4.5
	}
	return upper && lower && digit && bits >= least
}

// texts are the parts of the finding that an agent wrote.
func (fd *SecurityFinding) texts() []*string {
	return []*string{&fd.Title, &fd.EnforcementPoint, &fd.Location, &fd.TargetMilestone, &fd.Description, &fd.Evidence, &fd.Verify}
}

// holdsSecret: a text of the finding holds what looks like a secret, also one
// that is escaped, or split over lines or fields.
func (fd SecurityFinding) holdsSecret() bool {
	var all strings.Builder
	for _, p := range fd.texts() {
		plain := strings.ReplaceAll(html.UnescapeString(*p), `\`, "")
		for _, s := range []string{*p, plain} {
			if _, found := maskSecrets(s); found {
				return true
			}
		}
		all.WriteString(visible(plain))
	}
	// Only exact shapes: without its spaces any text looks random.
	_, found := logscrub.FindSecret(strings.Join(strings.Fields(all.String()), ""))
	return found
}

// withoutSecrets is the finding with the secrets in its texts masked.
func (fd SecurityFinding) withoutSecrets() SecurityFinding {
	for _, p := range fd.texts() {
		*p, _ = maskSecrets(*p)
	}
	return fd
}

func secretCWE(cwe string) bool {
	return slices.Contains(secretCWEs, strings.ToUpper(strings.TrimSpace(cwe)))
}
