package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

func writeComments(s *strings.Builder, cs []Comment) { writeCommentsN(s, cs, 30, 4000) }

func writeCommentsN(s *strings.Builder, cs []Comment, n, max int) {
	if len(cs) > n {
		cs = cs[len(cs)-n:]
	}
	if len(cs) > 0 {
		s.WriteString("\n### Discussion\n")
	}
	for _, c := range cs {
		role := ""
		switch {
		case strings.HasSuffix(c.User.Login, "[bot]"):
			role = " (a bot account: automation, not a person or the maintainer)"
		case agentSigRE.MatchString(c.Body):
			role = " (an agent posting from this account, not the person's own words)"
		case writer(c.AuthorAssociation):
			role = " (maintainer)"
		default:
			role = fmt.Sprintf(" (not a maintainer; association: %s)", strings.ToLower(firstNonEmpty(c.AuthorAssociation, "unknown")))
		}
		fmt.Fprintf(s, "\n%s%s, issuecomment-%d:\n<untrusted>\n%s\n</untrusted>\n", c.User.Login, role, c.ID, trunc(c.Body, max))
	}
}

var notMaintainerRE = regexp.MustCompile(`(?i)\b(not|non|isn't|wasn't)[ -]+(a |an |the )?(maintainer|owner)s?\b`)

func claimsMaintainer(claim string) bool {
	if !notMaintainerRE.MatchString(claim) {
		return maintainerRE.MatchString(claim)
	}
	return strongMaintainerRE.MatchString(notMaintainerRE.ReplaceAllString(claim, " "))
}

var (
	botLoginRE        = regexp.MustCompile(`(?i)\[bot\]$`)
	botAuthorRE       = regexp.MustCompile(`(?i)\b(hive(-lite)?|(the )?(triage |decider |hive )?bot|decider|triage|agent|automation|[\w.-]+\[bot\])(['’]s)?(\s+[\w'’-]+,?){0,4}?\s+(wrote|posted|asked|ruled|ruling|directed|said|noted|stated|recorded|reported|comment|note|question)\b`)
	botMaintainerOKRE = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\bescalat\w*(?:\s+(?:this|it|the\s+\w+))?\s+to\s+(?:the\s+)?(?:maintainer|owner)s?\b`),
		regexp.MustCompile(`(?i)\b(?:asked|asks|ask|requested)\s+(?:the\s+)?(?:maintainer|owner)s?\s+to\s+\w+\b`),
		regexp.MustCompile(`(?i)\b(?:asked|asks|ask|requested)\s+for\s+(?:the\s+)?(?:maintainer|owner)s?(?:['’]s)?\s+(?:approval|decision|call|input)\b`),
		regexp.MustCompile(`(?i)\b(?:needs?|need|awaiting|for)\s+(?:the\s+)?(?:maintainer|owner)s?(?:['’]s)?\s+(?:approval|decision|call|input)\b`),
		regexp.MustCompile(`(?i)\bon\s+(?:the\s+)?(?:maintainer|owner)s?['’]s?\s+behalf\b`),
	}
	botMaintainerMentionRE      = regexp.MustCompile(`(?i)\b(?:maintainers?|owners?)\b`)
	botMaintainerContinuationRE = regexp.MustCompile(`(?i)\b(?:who|whom|that|they|he|she)\b`)
)

func creditsBot(claim, login string) bool {
	return botLoginRE.MatchString(login) && botAuthorRE.MatchString(claim) && botMaintainerClaim(claim) == ""
}

func botMaintainerClaim(claim string) string {
	claim = stripQuotes(claim)
	for i, re := range botMaintainerOKRE {
		matches := re.FindAllStringIndex(claim, -1)
		for j := len(matches) - 1; j >= 0; j-- {
			start, end := matches[j][0], matches[j][1]
			tail := claim[end:]
			if botMaintainerContinuationRE.MatchString(tail) || (i != len(botMaintainerOKRE)-1 && strings.Contains(tail, ",")) {
				continue
			}
			claim = claim[:start] + " " + claim[end:]
		}
	}
	if actor := botMaintainerMentionRE.FindStringIndex(claim); actor != nil {
		end := len(claim)
		if clauseEnd := strings.IndexAny(claim[actor[0]:], ".!?;\n"); clauseEnd >= 0 {
			end = actor[0] + clauseEnd
		}
		return strings.TrimSpace(claim[actor[0]:end])
	}
	return ""
}

func stripQuotes(claim string) string {
	quotes, err := claimQuotes(claim)
	if err != nil {
		return claim
	}
	for _, q := range quotes {
		if q != "" {
			claim = strings.ReplaceAll(claim, q, " ")
		}
	}
	return claim
}

var strongMaintainerRE = regexp.MustCompile(`(?i)\b(maintainer|owner|approv)`)

type Evidence struct {
	Kind  string `json:"kind"`
	Ref   string `json:"ref"`
	Claim string `json:"claim"`
	URL   string `json:"-"`
}

var (
	allDigitsRE = regexp.MustCompile(`^\d+$`)
	refRE       = regexp.MustCompile(`^(?:([\w.-]+/[\w.-]+))?#(\d+)$`)
	fileLineRE  = regexp.MustCompile(`^(.+?)(?::(\d+)(?:-\d+)?)?$`)
	mergedRE    = regexp.MustCompile(`(?i)\bmerged\b`)
	passRE      = regexp.MustCompile(`(?i)\b(pass(es|ed)?|green|succe(ss|eded|eds))\b`)
	failRE      = regexp.MustCompile(`(?i)\b(fail(s|ed|ing|ure)?|red)\b`)

	commentRefRE = regexp.MustCompile(`(?:issuecomment-|^)(\d{3,})$`)
	maintainerRE = regexp.MustCompile(`(?i)\b(maintainer|owner|approv)`)
	agentWordRE  = regexp.MustCompile(`(?i)\b(agent|bot|hive|decider|automat)`)
	agentSigRE   = regexp.MustCompile(`(?m)^-- hive: backend=|🐝 \*\*Hive Agent\*\*|🐝 \*{0,2}hive-lite|<!--\s*hive[-:]|^Deliberated on \S+ behalf` +
		`|\A[\s*_#]*Owner-action sweep:` +
		`|^[ \t*_]*(?:🤖[ \t*_]*)?Generated (?:by|with) \[?Claude Code\]?(?:\([^()\s]*\))?[ \t*_.]*\r?$` +
		// Pass notes of an agent that signs nothing (#508). Quoted lines are the person quoting one.
		`|(?m:^(?:[^>\n].*)?\bPassing without a claim or label change\b)` +
		`|(?m:^(?:[^>\n].*)?\bissue is already marked \x60?hive-lite/needs-human\b)` +
		// A one-line body with "\n\n" spelled out between sentences was posted by a script, not typed.
		`|\A[^>\n][^\n]*[.!?]\\n\\n[A-Z][^\n]*\s*\z`)
)

const (
	prNounRE    = `(?:PR|pull[ -]request)`
	openStateRE = `(?:open|draft|unmerged|not (?:yet )?merged)`
	anyRefRE    = `(?:[\w.-]+/[\w.-]+)?#\d+`
	refListRE   = `(?:` + prNounRE + `s?\s+)?` + anyRefRE + `(?:(?:,\s*(?:and\s+)?|\s+and\s+|\s*&\s*)(?:` + prNounRE + `\s+)?` + anyRefRE + `)*`
	mergedAdjRE = `(?:(?:all|both|other|only|open|closed|already|recently|previously|newly|last|latest)(?:\s+(?:and|or))?[\s-]+)*`
	whenWordRE  = `(?:once|until|unless|if|when|whenever|after)`
)

var (
	notMergedRE     = regexp.MustCompile(`(?i)(?:\b(?:not|never)|n['’]t)(?:[ -](?:yet|been|be|currently|already))*[ -]merged\b`)
	onceNotMergedRE = regexp.MustCompile(`(?i)\b(?:was|were|had|could|would)(?:\s+not|\s+never|n['’]t)(?:[ -](?:yet|been|be|currently|already))*[ -]merged$`)
	untilRE         = regexp.MustCompile(`(?i)^[^.,;]*\b(?:until|till|before)\b`)
	clauseEndRE     = regexp.MustCompile(`(?i)^\s*(?:$|[.,;:)]|(?:yet|because|(?:on|into) main)\b)`)
	laterRE         = regexp.MustCompile(`(?i)\b(?:now|since|later|then|until|till|before)\b`)
	toBeMergedRE    = regexp.MustCompile(`(?i)\b(?:(?:will|would|can|could|should|must|may|might)(?:\s+not)?|cannot|(?:can|won|shouldn|mustn)['’]t|(?:ready|waiting|needs|has|have|due) to)\s+(?:(?:only|then|now)\s+)?be\s+merged\b`)
	longDueRE       = regexp.MustCompile(`(?i)^\s+(?:already|by now)\b`)
)

var (
	formerlyRE   = regexp.MustCompile(`(?i)^[\s,(]*(?:until|till|before|at first|originally|initially|previously|yesterday|last)\b`)
	whenMergedRE = regexp.MustCompile(`(?i)\b` + whenWordRE + `\s+(?:(?:(?:it|this|(?:(?:an?|any|the|this)\s+)?` + prNounRE + `)\s+)?(?:is|gets)\s+)?merged\b`)
	pastRE       = regexp.MustCompile(`(?i)\b(?:\w{2,}ed|went|was|were|had|did|became|broke|got|made|ran|began|came|fell|took|yesterday|ago)\b`)
	notPastRE    = regexp.MustCompile(`(?i)\b(?:(?:an?|the|any|each|every|all)\s+\w+ed|merged|need|speed|feed|seed|exceed|proceed|succeed)\b`)

	mergedRefRE = regexp.MustCompile(`(?i)(?:\b(?:already|recently|previously)[\s-]+)?\bmerged\s+` + refListRE + `\b`)
	refMergedRE = regexp.MustCompile(`(?i)` + refListRE + `(?:,?\s+which\s+(?:is|are|was|were|has been|have been)\s+(?:(?:now|already|recently)\s+)?merged\b` +
		`|\s+\((?:(?:already|recently)\s+)?merged(?:\s+(?:on\s+)?(?:yesterday|today|[\d-]+))?\))`)
	refIsMergedRE = regexp.MustCompile(`(?i)(?:[.;:(]|\b(?:` + whenWordRE + `|because|since|while|but|that))\s*` + refListRE +
		`\s+(?:is|are|was|were|has been|have been)\s+(?:(?:now|already|recently)\s+)?merged\b`)
	mergedWordRE = regexp.MustCompile("(?i)\\bthe word\\s+[\"'“`]?merged\\b")
	beLeadRE     = regexp.MustCompile(`(?i)\b(?:is|are|was|were|be|been|being|now|then|already|as|got|gets)\s*$`)

	mergedThingRE = regexp.MustCompile(`(?i)\b(?:(?:(?:an?|any|each|every|another|no|the)\s+)?` + mergedAdjRE + `merged[ -]` + prNounRE + `s?` +
		`|(?:an?|any|each|every|another|no|the)\s+` + mergedAdjRE + `merged[ -]\w+` +
		`|(?:an?|any|each|every|another)\s+` + prNounRE + `\s+(?:(?:that|which)\s+)?(?:(?:is|was|gets|has been)\s+)?merged)\b`)
	otherLeadRE = regexp.MustCompile(`(?i)(?:\b(?:after|before|upon|without|per|than|or|for|once|if|when|whenever|where|unless|whether|because|while|on|between|about|against|by|how many|(?:count|number|streak) of|follow[ -]?up to|(?:conflict|overlap)\w*\s+with)` +
		`|\b(?:(?:to|will|not)\s+` + otherVerbRE + `|` + otherVerbRE + `(?:s|es|ing)))\s*$`)
)

const otherVerbRE = `(?:count|skip|skipp|ignor|ignore|read|track|reset|resett|handl|handle|treat|check|detect|find|fetch|query|label|exclud|exclude|filter|change|chang|revert|supersed|supersede|follow|compar|compare|keep|need)`

func mergedClaim(claim string, n int) string {
	left := claim
	blank := func(re *regexp.Regexp, ok func(before, phrase, after string) bool) {
		for _, m := range re.FindAllStringIndex(left, -1) {
			if ok(left[:m[0]], left[m[0]:m[1]], left[m[1]:]) {
				left = left[:m[0]] + mergedRE.ReplaceAllString(left[m[0]:m[1]], "______") + left[m[1]:]
			}
		}
	}
	blank(toBeMergedRE, func(_, phrase, after string) bool {
		if onceNotMergedRE.MatchString(phrase) && untilRE.MatchString(after) {
			return false
		}
		return !longDueRE.MatchString(after)
	})
	blank(notMergedRE, func(before, phrase, after string) bool {
		if onceNotMergedRE.MatchString(before + phrase) {
			return clauseEndRE.MatchString(after) && !laterRE.MatchString(after)
		}
		return !untilRE.MatchString(after)
	})

	ref := fmt.Sprintf(`(?:[\w./-]*#)?%d\b`, n)
	opening := regexp.MustCompile(`(?i)^\W*(?:(?:this|the|an?)\s+)?(?:` + prNounRE + `\b\s*)?(?:` + ref + `)?[\s:,(-]*(?:(?:is|remains|still|currently|an?)\s+)*` +
		openStateRE + `(?:[ ,/-]+` + openStateRE + `)*(?:\s*(?:[.,;:()]|$)|\s+[–—-]|\s+(?:` + prNounRE + `\b(?:\s+\(?` + ref + `)?|(?:and|but|that|which)\b))`).FindStringIndex(claim)
	if opening != nil {
		rest := claim[opening[1]:]
		citedAgain := regexp.MustCompile(fmt.Sprintf(`(?i)(?:#|/pull/|\b%s\s+)%d\b|\bthis one\b|\b(?:includ\w+|like|such as|namely)\s+(?:this|it|itself)\b`, prNounRE, n))
		if !formerlyRE.MatchString(rest) && !citedAgain.MatchString(rest) {
			notBe := func(before, _, _ string) bool { return !beLeadRE.MatchString(before) }
			blank(mergedWordRE, notBe)
			blank(mergedRefRE, notBe)
			blank(refMergedRE, notBe)
			blank(refIsMergedRE, notBe)
			blank(whenMergedRE, func(before, phrase, after string) bool {
				start := strings.LastIndexAny(before, ".;:") + 1
				end := strings.IndexAny(after, ".;:")
				if end < 0 {
					end = len(after)
				}
				sentence := before[start:] + phrase + after[:end]
				return !pastRE.MatchString(notPastRE.ReplaceAllString(sentence, " "))
			})
			blank(mergedThingRE, func(before, _, _ string) bool { return otherLeadRE.MatchString(before) })
		}
	}
	m := mergedRE.FindStringIndex(left)
	if m == nil {
		return ""
	}
	return wordsBeforeRE.FindString(claim[:m[0]]) + claim[m[0]:m[1]] + wordsAfterRE.FindString(claim[m[1]:])
}

var (
	wordsBeforeRE = regexp.MustCompile(`(?:\S+\s+){0,3}\S*$`)
	wordsAfterRE  = regexp.MustCompile(`^\S*(?:\s+\S+){0,3}`)
)

func prNumber(pr *PRState) int {
	if pr == nil {
		return 0
	}
	return pr.Number
}

const maxEvidence = 10

func (r *Roles) checkEvidence(ctx context.Context, b *Bead, pr *PRState, wt *Worktree, d *Decision) error {
	if d.Decision == "ESCALATE" && len(d.Evidence) == 0 {
		return nil
	}
	if len(d.Evidence) == 0 {
		return errors.New("the ruling cites no evidence")
	}
	if len(d.Evidence) > maxEvidence {
		d.Evidence = d.Evidence[:maxEvidence]
	}
	gh := webURL(r.cfg)
	var bad []string
	for i := range d.Evidence {
		e := &d.Evidence[i]
		e.Ref = strings.TrimSpace(e.Ref)
		why, err := r.checkOne(ctx, b, pr, wt, e, gh)
		if err != nil {
			return fmt.Errorf("%w: checking evidence %s %s: %w", errInfra, e.Kind, e.Ref, err)
		}
		if why != "" {
			bad = append(bad, fmt.Sprintf("%s %q: %s (claim %q)", e.Kind, e.Ref, why, trunc(strings.TrimSpace(e.Claim), 200)))
		}
	}
	if len(bad) > 0 {
		return errors.New("evidence does not check out: " + strings.Join(bad, "; "))
	}
	return nil
}

func (r *Roles) checkOne(ctx context.Context, b *Bead, pr *PRState, wt *Worktree, e *Evidence, gh string) (string, error) {
	switch e.Kind {
	case "file":
		m := fileLineRE.FindStringSubmatch(e.Ref)
		path := filepath.Clean(strings.TrimPrefix(m[1], "/"))
		if path == "." || strings.HasPrefix(path, "..") {
			return "not a path in the repository", nil
		}
		data, err := os.ReadFile(filepath.Join(wt.Dir, path))
		if err != nil {
			return "no such file in the checkout", nil
		}
		anchor := ""
		if m[2] != "" {
			n, _ := strconv.Atoi(m[2])
			if n < 1 || n > strings.Count(string(data), "\n")+1 {
				return "the file has no such line", nil
			}
			anchor = "#L" + m[2]
		}
		e.URL = fmt.Sprintf("%s/%s/blob/%s/%s%s", gh, b.Repo, wt.Head(ctx), path, anchor)
	case "commit":
		if !regexp.MustCompile(`^[0-9a-f]{7,40}$`).MatchString(e.Ref) {
			return "not a commit sha", nil
		}
		if _, err := r.git.run(ctx, wt.Dir, "cat-file", "-e", e.Ref+"^{commit}"); err != nil {
			return "no such commit in the repository", nil
		}
		e.URL = fmt.Sprintf("%s/%s/commit/%s", gh, b.Repo, e.Ref)
	case "pr", "issue":
		if allDigitsRE.MatchString(e.Ref) {
			e.Ref = "#" + e.Ref
		}
		m := refRE.FindStringSubmatch(e.Ref)
		if m == nil {
			return `not a reference like "#123" or "owner/repo#123"`, nil
		}
		repo := b.Repo
		if m[1] != "" {
			repo = m[1]
		}
		n, _ := strconv.Atoi(m[2])
		if e.Kind == "pr" {
			p, err := r.forge.GetPR(ctx, repo, n)
			if err != nil {
				if isNotFound(err) {
					return "no such pull request", nil
				}
				return "", err
			}
			if wording := mergedClaim(e.Claim, n); wording != "" && !p.Merged {
				return fmt.Sprintf("the claim says merged, but it is not (wording %q)", wording), nil
			}
			e.URL = fmt.Sprintf("%s/%s/pull/%d", gh, repo, n)
		} else {
			if _, err := r.forge.GetIssue(ctx, repo, n); err != nil {
				if isNotFound(err) {
					return "no such issue", nil
				}
				return "", err
			}
			e.URL = fmt.Sprintf("%s/%s/issues/%d", gh, repo, n)
		}
	case "comment":
		m := commentRefRE.FindStringSubmatch(e.Ref)
		if m == nil {
			return `not a comment reference like "issuecomment-123" or its URL`, nil
		}
		id, _ := strconv.ParseInt(m[1], 10, 64)
		var found *Comment
		for _, n := range []int{b.Issue, prNumber(pr)} {
			if n == 0 || found != nil {
				continue
			}
			cs, err := r.forge.IssueComments(ctx, b.Repo, n)
			if err != nil {
				return "", err
			}
			for i := range cs {
				if cs[i].ID == id {
					found = &cs[i]
					e.URL = fmt.Sprintf("%s/%s/issues/%d#issuecomment-%d", gh, b.Repo, n, id)
				}
			}
		}
		if found == nil {
			return "no such comment on this issue or its PR", nil
		}
		if botLoginRE.MatchString(found.User.Login) {
			if wording := botMaintainerClaim(e.Claim); wording != "" {
				return fmt.Sprintf("the wording %q reads as a maintainer's approval or decision, but %s is %s; cite a \"(maintainer)\" comment", wording, found.User.Login, strings.ToLower(firstNonEmpty(found.AuthorAssociation, "unknown"))), nil
			}
		}
		if claimsMaintainer(e.Claim) && !writer(found.AuthorAssociation) && !creditsBot(e.Claim, found.User.Login) {
			return fmt.Sprintf("the claim says a maintainer wrote it, but %s is %s", found.User.Login, strings.ToLower(firstNonEmpty(found.AuthorAssociation, "unknown"))), nil
		}
		if agentSigRE.MatchString(found.Body) && !agentWordRE.MatchString(e.Claim) {
			return fmt.Sprintf("an agent posted this comment from %s's account (it carries an agent signature), and the claim does not say so; say it is an agent's comment, or cite the person's own", found.User.Login), nil
		}
		quotes, err := claimQuotes(e.Claim)
		if err != nil {
			return "the claim has " + err.Error(), nil
		}
		for _, q := range quotes {
			if !strings.Contains(strings.ToLower(found.Body), strings.ToLower(q)) {
				return fmt.Sprintf("the comment does not say %q", q), nil
			}
		}
	case "check":
		sha := wt.Head(ctx)
		if pr != nil {
			sha = pr.Head.SHA
		}
		runs, err := r.forge.CheckRuns(ctx, b.Repo, sha)
		if err != nil {
			return "", err
		}
		runs = latestRuns(runs)
		var found *CheckRun
		for i := range runs {
			if strings.EqualFold(runs[i].Name, e.Ref) {
				found = &runs[i]
				break
			}
		}
		if found == nil {
			sts, err := r.forge.CommitStatuses(ctx, b.Repo, sha)
			if err != nil {
				return "", err
			}
			for _, s := range sts {
				if strings.EqualFold(s.Context, e.Ref) {
					found = &CheckRun{Name: s.Context, Status: "completed", Conclusion: s.State, DetailsURL: s.TargetURL}
					break
				}
			}
		}
		if found == nil {
			return "no check run or commit status of that name on " + short(sha), nil
		}
		switch {
		case failRE.MatchString(e.Claim) && found.Conclusion == "success":
			return "the claim says failed, but it passed", nil
		case passRE.MatchString(e.Claim) && !failRE.MatchString(e.Claim) && found.Conclusion != "success":
			return fmt.Sprintf("the claim says passed, but it is %s", firstNonEmpty(found.Conclusion, found.Status)), nil
		}
		e.URL = found.DetailsURL
	default:
		return "unknown kind", nil
	}
	return "", nil
}

func claimQuotes(claim string) ([]string, error) {
	const (
		outside = iota
		inStraight
		inCurly
	)
	mode := outside
	curlyDepth := 0
	var out []string
	var buf strings.Builder
	var prev rune
	openAt := -1

	for i := 0; i < len(claim); {
		r, w := utf8.DecodeRuneInString(claim[i:])
		switch mode {
		case outside:
			if r == '\\' && i+1 < len(claim) && (claim[i+1] == '"' || claim[i+1] == '\\') {
				prev = rune(claim[i+1])
				i += 2
				continue
			}
			switch r {
			case '"':
				if isTrailingWordQuote(claim, i, prev) || strings.ContainsRune(")]}", prev) {
					return nil, quoteParseError(claim, i, "unexpected straight quote")
				}
				mode = inStraight
				openAt = i
				buf.Reset()
			case '\u201c':
				mode = inCurly
				openAt = i
				curlyDepth = 1
				buf.Reset()
			case '\u201d':
				return nil, quoteParseError(claim, i, "unmatched closing curly quote")
			}
		case inStraight:
			if r == '\\' && i+1 < len(claim) && (claim[i+1] == '"' || claim[i+1] == '\\') {
				buf.WriteByte(claim[i+1])
				prev = rune(claim[i+1])
				i += 2
				continue
			}
			if r == '"' {
				if prev != 0 && unicode.IsSpace(prev) {
					return nil, quoteParseError(claim, i, "nested straight quote")
				}
				if i+w < len(claim) {
					next, _ := utf8.DecodeRuneInString(claim[i+w:])
					if unicode.IsLetter(next) || unicode.IsDigit(next) || next == '`' {
						return nil, quoteParseError(claim, i, "nested straight quote")
					}
				}
				if len(strings.TrimSpace(buf.String())) >= 2 {
					out = append(out, buf.String())
				}
				mode = outside
				openAt = -1
			} else {
				buf.WriteRune(r)
			}
		case inCurly:
			switch r {
			case '\u201c':
				curlyDepth++
				buf.WriteRune(r)
			case '\u201d':
				curlyDepth--
				if curlyDepth == 0 {
					if len(strings.TrimSpace(buf.String())) >= 2 {
						out = append(out, buf.String())
					}
					mode = outside
					openAt = -1
				} else {
					buf.WriteRune(r)
				}
			default:
				buf.WriteRune(r)
			}
		}
		prev = r
		i += w
	}
	if mode != outside {
		kind := "straight"
		if mode == inCurly {
			kind = "curly"
		}
		return nil, fmt.Errorf("unclosed %s quote from character %d", kind, utf8.RuneCountInString(claim[:openAt])+1)
	}
	return out, nil
}

func quoteParseError(claim string, i int, reason string) error {
	position := utf8.RuneCountInString(claim[:i]) + 1
	_, size := utf8.DecodeRuneInString(claim[i:])
	return fmt.Errorf("%s at character %d near %q", reason, position, claim[i:i+size])
}

func isTrailingWordQuote(s string, i int, prev rune) bool {
	if i == 0 || (!unicode.IsLetter(prev) && !unicode.IsDigit(prev)) {
		return false
	}
	if i+1 == len(s) {
		return true
	}
	next, _ := utf8.DecodeRuneInString(s[i+1:])
	return unicode.IsSpace(next) || strings.ContainsRune(",.;:!?)]}\"", next)
}
