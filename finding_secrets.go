package main

// Secrets in the text of a security finding (tuna-os/hive-lite#310). The agent
// is told never to quote one, but it reads untrusted text and may be wrong or
// manipulated. So code looks: a finding that seems to hold a secret is kept
// private whatever its severity, and the secret is masked in all that is sent
// to the forge, the draft advisory included, as a person may publish it later.
// When in doubt it is a secret: a false alarm costs a draft advisory.
//
// A secret may be escaped, or split over lines or fields. So the search runs on
// views of the text, decoded and joined, that know where each byte came from:
// what is found in any view is masked in the text itself. Detection is that
// same search, so nothing can be seen as a secret and yet be sent.

import (
	"html"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/hivecommons/hive/crux/logscrub"
)

const secretMask = "[REDACTED]"

// secretCWEs are the weaknesses whose findings are private at any severity: any
// about credentials, or about secrets that are stored, logged or left in an
// exposed file. Such a finding may quote a secret that has no recognisable
// shape, or say where one is. Broad ids such as CWE-200 are here on purpose: a
// false alarm costs only a draft advisory.
var secretCWEs = []string{
	"CWE-200", "CWE-214", "CWE-255", "CWE-256", "CWE-257", "CWE-258", "CWE-259", "CWE-260", "CWE-261", "CWE-312",
	"CWE-313", "CWE-314", "CWE-315", "CWE-316", "CWE-317", "CWE-318", "CWE-321", "CWE-522", "CWE-523", "CWE-526",
	"CWE-527", "CWE-528", "CWE-529", "CWE-530", "CWE-532", "CWE-538", "CWE-540", "CWE-541", "CWE-547", "CWE-549",
	"CWE-552", "CWE-555", "CWE-615", "CWE-798", "CWE-1391", "CWE-1392", "CWE-1393", "CWE-1394",
}

var (
	// A private key, also one that is cut before its END line.
	pemRE = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----(.*?)(?:-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----|\z)`)
	// Prefixes of well-known services that logscrub does not have.
	serviceKeyRE = regexp.MustCompile(`(?:glpat-|npm_|[srp]k_(?:live|test)_|whsec_|AIza|hf_|dop_v1_|pypi-|xox[a-z]-)[A-Za-z0-9_-]{10,}`)
	// The password may hold an "@": the last one ends it.
	urlSecretRE = regexp.MustCompile(`://[^\s/:@"'<>]*:([^\s/"']+)@`)
	// name = value, in code, settings, JSON, YAML, a shell or a query string. A
	// quote may be escaped in the value, and the closing one may be cut off.
	assignRE = regexp.MustCompile("(?i)((?:passw(?:or)?d|passphrase|pwd|secret|token|credentials?|(?:api|access|private|signing|encryption|account)[_-]?key)[a-z0-9_-]*[\"'`]?[ \\t]*(?:=>|:=|={1,3}|:)[ \\t]*)" +
		"(\\$\\{\\{[^}\\n]*\\}\\}|<[A-Za-z _-]+>|\"(?:\\\\.|[^\"\\\\\\n])*\"?|'(?:\\\\.|[^'\\\\\\n])*'?|`[^`\\n]*`?|(?:&#\\w+;|&quot;|[^\\s\"'`,;&])+)")
	// What is no secret as a value: a reference, a placeholder, a setting...
	plainValueRE = regexp.MustCompile(`(?i)^(?:|\$\{\{\s*[\w.-]+\s*\}\}|\$\{\w+\}|\$\w+|\{\{\s*[\w.-]+\s*\}\}|<[a-z _-]+>|%[a-z]|\*+|\.{3}|…|\[REDACTED\]|true|false|null|nil|none|read|write|inherit|required|string)[).\]}]*$`)
	// ... or code: a call, or a field of something.
	codeValueRE = regexp.MustCompile(`^(?:[A-Za-z_][\w.:]*\(.*|[A-Za-z_]+(?:\.[A-Za-z_]+)+[).\]}]*)$`)
	wordRE      = regexp.MustCompile(`^[A-Za-z]+$`)
	// Long runs that may be a random key.
	randomRE = regexp.MustCompile(`[A-Za-z0-9+/_-]{24,}={0,2}`)

	// One escape: a character reference, \u005f, \x5f, %5f, \n, or the
	// backslash that Markdown and most languages allow before punctuation.
	escapeRE = regexp.MustCompile(`&(?:#[0-9]+;?|#[xX][0-9a-fA-F]+;?|[A-Za-z][A-Za-z0-9]*;)|\\u\{?[0-9a-fA-F]{4}\}?|\\x[0-9a-fA-F]{2}|%[0-7][0-9a-fA-F]|\\[nrt]|\\`)
	// Shapes that need no boundary, for joined text, where words run together.
	joinedRE = regexp.MustCompile(serviceKeyRE.String() + `|sk-(?:ant|proj|svcacct|or)-[A-Za-z0-9_-]{10,}` +
		`|-----BEGIN[A-Z0-9]*PRIVATEKEY(?:BLOCK)?-----(?:.*?-----END[A-Z0-9]*PRIVATEKEY(?:BLOCK)?-----|[A-Za-z0-9/=]*)`)
	awsKeyRE = regexp.MustCompile(`(?:AKIA|ASIA)[0-9A-Z]{16}`)
	// Tokens of a fixed length: one that is whole does not go on after a break.
	wholeRE = regexp.MustCompile(`\b(?:gh[pour]_[A-Za-z0-9]{36}|(?:AKIA|ASIA)[0-9A-Z]{16})\b`)
)

// maxEscapes is how often a text may be escaped over: one that takes more
// rounds to resolve is hiding something.
const maxEscapes = 8

// visible drops the control and invisible characters that could split a secret.
func visible(s string) string {
	return strings.Map(func(r rune) rune {
		if invisible(r) {
			return -1
		}
		return r
	}, s)
}

func invisible(r rune) bool {
	return r != '\n' && r != '\t' && (unicode.IsControl(r) ||
		unicode.In(r, unicode.Cf, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point))
}

// span is a range of bytes, from <= i < to.
type span struct{ from, to int }

// view is a changed copy of a text: its byte i stands for src[i] of the text.
type view struct {
	s   string
	src []span
}

func plainView(s string) view {
	v := view{s, make([]span, len(s))}
	for i := range v.src {
		v.src[i] = span{i, i + 1}
	}
	return v
}

// back is the range of the text that sp of the view, which is not empty, stands for.
func (v view) back(sp span) span { return span{v.src[sp.from].from, v.src[sp.to-1].to} }

// unescape is one round of decoding.
func (v view) unescape() view {
	var b strings.Builder
	out := view{src: make([]span, 0, len(v.src))}
	last := 0
	add := func(s string, src ...span) {
		for i, r := range s {
			if n := len(string(r)); !invisible(r) {
				b.WriteString(s[i : i+n])
				if len(src) == 1 {
					for range n {
						out.src = append(out.src, src[0])
					}
				} else {
					out.src = append(out.src, src[i:i+n]...)
				}
			}
		}
	}
	for _, m := range escapeRE.FindAllStringIndex(v.s, -1) {
		if m[0] > last {
			add(v.s[last:m[0]], v.src[last:m[0]]...)
		}
		add(resolve(v.s[m[0]:m[1]]), v.back(span{m[0], m[1]}))
		last = m[1]
	}
	if last < len(v.s) {
		add(v.s[last:], v.src[last:]...)
	}
	out.s = b.String()
	return out
}

// resolve is what the escape m, a match of escapeRE, stands for.
func resolve(m string) string {
	switch {
	case m[0] == '&':
		return html.UnescapeString(m)
	case m == `\`:
		return ""
	case m == `\t`:
		return "\t"
	case m == `\n` || m == `\r`:
		return "\n"
	}
	n, _ := strconv.ParseUint(strings.Trim(m, `\ux%{}`), 16, 32) // the regexp lets only hex through
	return string(rune(n))
}

// decode resolves every escape in s, also one inside another; ok is false when
// there is no end to them.
func decode(s string) (v view, ok bool) {
	v = plainView(s)
	for range maxEscapes {
		next := v.unescape()
		if next.s == v.s {
			return v, true
		}
		v = next
	}
	return v, false
}

// squeezed drops what can stand between the parts of a split secret: spaces,
// and the quotes, operators and marks of joined strings, quotes and emphasis.
func (v view) squeezed() view {
	var b strings.Builder
	out := view{src: make([]span, 0, len(v.src))}
	for i, r := range v.s {
		if unicode.IsSpace(r) || strings.ContainsRune("\"'`*+|>,", r) {
			continue
		}
		n := len(string(r))
		b.WriteString(v.s[i : i+n])
		out.src = append(out.src, v.src[i:i+n]...)
	}
	out.s = b.String()
	return out
}

// names: text names what, also when either is escaped or split. An empty what
// is in every text, and what cannot be decoded may name anything.
func names(text, what string) bool {
	plain := func(s string) (string, bool) {
		v, ok := decode(visible(s))
		return strings.ToLower(v.squeezed().s), ok
	}
	t, tok := plain(text)
	w, wok := plain(what)
	return !tok || !wok || strings.Contains(strings.ToLower(text), strings.ToLower(what)) || strings.Contains(t, w)
}

// maskSecrets is s with what looks like a secret masked; found tells if
// anything did.
func maskSecrets(s string) (masked string, found bool) {
	out, found := maskTexts([]string{s})
	return out[0], found
}

// maskTexts is maskSecrets for texts that are read one after the other: it also
// finds a secret that is split over them. If one of them cannot be decoded, it
// may hold any part of a secret whose rest is in the others, so all are masked
// whole.
func maskTexts(texts []string) (masked []string, found bool) {
	masks := make([][]span, len(texts))
	var joined strings.Builder
	var origin []struct{ text, at int } // of each byte of joined, in the decoded text
	decoded := make([]view, len(texts))
	masked = make([]string, len(texts))
	for i, s := range texts {
		s = visible(s)
		masked[i] = s
		v, ok := decode(s)
		if !ok {
			return maskWhole(texts), true
		}
		decoded[i] = v
		masks[i] = secretSpans(s)
		if v.s != s {
			for _, sp := range secretSpans(v.s) {
				masks[i] = append(masks[i], v.back(sp))
			}
		}
		whole := wholeRE.FindAllStringIndex(v.s, -1)
		sq := plainView(v.s).squeezed()
		for j, src := range sq.src {
			if len(whole) > 0 && src.from >= whole[0][1] {
				whole = whole[1:]
				joined.WriteByte('\n') // no shape goes over it
				origin = append(origin, struct{ text, at int }{-1, 0})
			}
			joined.WriteByte(sq.s[j])
			origin = append(origin, struct{ text, at int }{i, src.from})
		}
		if len(whole) > 0 {
			joined.WriteByte('\n')
			origin = append(origin, struct{ text, at int }{-1, 0})
		}
	}
	for _, sp := range joinedSpans(joined.String()) {
		// The parts of the match that are in one piece in the decoded texts.
		for from := sp.from; from < sp.to; {
			to := from + 1
			for to < sp.to && origin[to].text == origin[from].text && origin[to].at == origin[to-1].at+1 {
				to++
			}
			if o := origin[from]; o.text >= 0 {
				masks[o.text] = append(masks[o.text], decoded[o.text].back(span{o.at, origin[to-1].at + 1}))
			}
			from = to
		}
	}
	for i := range masked {
		if len(masks[i]) > 0 {
			masked[i], found = cover(masked[i], masks[i]), true
		}
	}
	return masked, found
}

// maskWhole masks every text that is not empty.
func maskWhole(texts []string) []string {
	masked := make([]string, len(texts))
	for i, s := range texts {
		if s != "" {
			masked[i] = secretMask
		}
	}
	return masked
}

// cover puts the mask over spans of s. Spans that overlap, or with only spaces
// between them, share one.
func cover(s string, spans []span) string {
	slices.SortFunc(spans, func(a, b span) int { return a.from - b.from })
	var b strings.Builder
	last := 0
	for i := 0; i < len(spans); {
		from, to := spans[i].from, spans[i].to
		for i++; i < len(spans) && (spans[i].from <= to || strings.TrimSpace(s[to:spans[i].from]) == ""); i++ {
			to = max(to, spans[i].to)
		}
		b.WriteString(s[last:from] + secretMask)
		last = to
	}
	return b.String() + s[last:]
}

// joinedSpans are the secrets of an exact shape in a joined text. The looser
// shapes are no use there: without its spaces any text looks random.
func joinedSpans(s string) []span {
	var out []span
	for _, sp := range logscrub.SecretSpans(s, true) {
		out = append(out, span{sp[0], sp[1]})
	}
	for _, m := range joinedRE.FindAllStringIndex(s, -1) {
		out = append(out, span{m[0], m[1]})
	}
	for _, m := range awsKeyRE.FindAllStringIndex(s, -1) {
		if strings.ContainsAny(s[m[0]:m[1]], "0123456789") { // else words in capitals
			out = append(out, span{m[0], m[1]})
		}
	}
	return out
}

// secretSpans is where s holds what looks like a secret.
func secretSpans(s string) []span {
	var out []span
	add := func(from, to int) {
		if from < to {
			out = append(out, span{from, to})
		}
	}
	for _, sp := range logscrub.SecretSpans(s, false) {
		add(sp[0], sp[1])
	}
	for _, m := range pemRE.FindAllStringSubmatchIndex(s, -1) {
		switch strings.TrimSpace(s[m[2]:m[3]]) {
		case secretMask:
		case "": // the first line alone, whose key may follow elsewhere
			add(m[0], m[1])
		default:
			add(m[2], m[3])
		}
	}
	for _, m := range serviceKeyRE.FindAllStringIndex(s, -1) {
		add(m[0], m[1])
	}
	for _, m := range urlSecretRE.FindAllStringSubmatchIndex(s, -1) {
		if !plainValue(s[m[2]:m[3]]) {
			add(m[2], m[3])
		}
	}
	for _, m := range assignRE.FindAllStringSubmatchIndex(s, -1) {
		name, value, from, to := s[m[2]:m[3]], s[m[4]:m[5]], m[4], m[5]
		if q := value[0]; q == '"' || q == '\'' || q == '`' {
			value, from = value[1:], from+1
			if strings.HasSuffix(value, string(q)) {
				value, to = value[:len(value)-1], to-1
			}
		} else if codeValueRE.MatchString(value) || prose(name, value, s[to:]) {
			continue
		}
		if !plainValue(value) {
			add(from, to)
		}
	}
	for _, m := range randomRE.FindAllStringIndex(s, -1) {
		if looksRandom(s[m[0]:m[1]]) {
			add(m[0], m[1])
		}
	}
	return out
}

// plainValue: value, given to a name that says it is a secret, is none.
func plainValue(value string) bool {
	return plainValueRE.MatchString(strings.Trim(html.UnescapeString(value), `"'`))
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
	_, found := fd.withoutSecrets()
	return found
}

// withoutSecrets is the finding with the secrets in its texts masked; found
// tells if there were any.
func (fd SecurityFinding) withoutSecrets() (masked SecurityFinding, found bool) {
	var texts []string
	for _, p := range fd.texts() {
		texts = append(texts, *p)
	}
	texts, found = maskTexts(texts)
	for i, p := range fd.texts() {
		*p = texts[i]
	}
	return fd, found
}

// secretCWE says if cwe is one of secretCWEs. The answer schema lets an id have
// leading zeros (CWE-0522), so they are dropped.
func secretCWE(cwe string) bool {
	num, ok := strings.CutPrefix(strings.ToUpper(strings.TrimSpace(cwe)), "CWE-")
	return ok && slices.Contains(secretCWEs, "CWE-"+strings.TrimLeft(num, "0"))
}
