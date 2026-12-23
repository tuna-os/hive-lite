package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// Every secret here is made up, and put together at run time so that no
// scanner takes this file for a leak.
var (
	fakeGitHubToken = "gh" + "p_" + strings.Repeat("a1B2", 9)
	fakeAWSKey      = "AK" + "IA" + "IOSFODNN7EXAMPLE"
	fakeRandomKey   = "wJalrXUtnFEMI" + "/K7MDENG/" + "bPxRfiCYzQ3vT8sLm2"
	fakePEMBody     = "MIIEowIBAAKCAQEAfakefakefake"
	fakePEM         = "-----BEGIN RSA " + "PRIVATE KEY-----\n" + fakePEMBody
)

// secretTexts: how an agent may quote a secret, and the part that must not
// get out.
func secretTexts() map[string][2]string {
	return map[string][2]string{
		"github token":     {"the job prints " + fakeGitHubToken + " to its log", fakeGitHubToken},
		"aws key":          {"id " + fakeAWSKey, fakeAWSKey},
		"cut private key":  {"it starts with\n" + fakePEM, fakePEMBody},
		"password":         {`db.password = "correct-horse"`, "correct-horse"},
		"yaml password":    {"password: swordfish\nuser: x", "swordfish"},
		"json password":    {`{"db_password":"swordfish"}`, "swordfish"},
		"env password":     {"DB_PASSWORD=swordfish ./run", "swordfish"},
		"url password":     {"postgres://admin:swordfish@db/x", "swordfish"},
		"unnamed key":      {"it signs with " + fakeRandomKey, fakeRandomKey},
		"zero-width split": {"t " + fakeGitHubToken[:9] + "\u200b" + fakeGitHubToken[9:], fakeGitHubToken[9:]},
		"control split":    {"t " + fakeGitHubToken[:9] + "\x01" + fakeGitHubToken[9:], fakeGitHubToken[9:]},
	}
}

// noSecret fails if secret is on any surface but the saved report: advisories
// too, as a person may publish one later.
func (r *rig) noSecret(t *testing.T, secret string, msgs ...any) {
	t.Helper()
	issues, _ := json.Marshal(r.filedIssues())
	advisories, _ := json.Marshal(r.fk.advisories)
	rows, _ := r.a.store.AuditTail(100)
	for where, s := range map[string]string{"issues": string(issues), "advisories": string(advisories), "audit": fmt.Sprint(rows),
		"comments": fmt.Sprint(r.fk.comments), "messages": fmt.Sprint(msgs...)} {
		if s = strings.NewReplacer(`\u200b`, "", "\u200b", "").Replace(s); strings.Contains(s, secret) {
			t.Errorf("%s: the secret got out: %s", where, s)
		}
	}
}

// A finding below the bar whose text holds a secret is not published, whatever
// field the agent put it in, and the secret is masked in the advisory.
func TestSecurityScanNeverPublishesASecret(t *testing.T) {
	check := func(t *testing.T, field, text, secret string) {
		t.Helper()
		f := scanFinding("med", vecMedium)
		f[field] = text
		s := newScanRig(t, f, scanFinding("other", vecMedium))
		s.scan(t)
		s.counts(t, 1, 1)
		if is := s.filedIssues()[0]; is.Title != "security-scan: other-title" {
			t.Errorf("issue: %+v", is)
		}
		runs, _ := s.a.store.Runs(5)
		s.noSecret(t, secret, s.log, fmt.Sprintf("%+v", runs))
	}
	for name, c := range secretTexts() {
		t.Run(name, func(t *testing.T) { check(t, "evidence", c[0], c[1]) })
	}
	for _, field := range []string{"title", "location", "description", "verify"} {
		t.Run(field, func(t *testing.T) { check(t, field, "x "+fakeGitHubToken, fakeGitHubToken) })
	}
}

// A secret that no pattern knows: the weakness says that there is one.
func TestSecurityScanKeepsSecretWeaknessesPrivate(t *testing.T) {
	for _, cwe := range []string{"CWE-798", "CWE-522", "CWE-532", "CWE-200", "CWE-0522"} {
		t.Run(cwe, func(t *testing.T) {
			f := scanFinding("med", vecMedium)
			f["cwe"], f["evidence"] = cwe, "it compares with swordfish"
			s := newScanRig(t, f)
			s.scan(t)
			s.counts(t, 0, 1)
			if strings.Contains(s.log.String(), "swordfish") {
				t.Errorf("log: %s", s.log)
			}
		})
	}
}

func TestSecurityScanSecretCWE(t *testing.T) {
	for _, cwe := range secretCWEs {
		padded := " " + strings.Replace(strings.ToLower(cwe), "-", "-00", 1) + "\n"
		for _, id := range []string{cwe, padded} {
			if !secretCWE(id) {
				t.Errorf("%q is not seen as a secret weakness", id)
			}
		}
	}
	for _, id := range []string{"CWE-78", "CWE-22", "CWE-79", "CWE-0", "CWE-", ""} {
		if secretCWE(id) {
			t.Errorf("%q is seen as a secret weakness", id)
		}
	}
}

// tooDeep is the character reference ref, escaped over more often than
// maxEscapes.
func tooDeep(ref string) string { return "&" + strings.Repeat("#38;", 40) + ref }

// hiddenSecrets: ways to escape or split a secret in a finding's texts, and
// what must not get out, whatever escapes are resolved.
func hiddenSecrets() map[string]struct {
	texts map[string]string
	parts []string
} {
	type hidden = struct {
		texts map[string]string
		parts []string
	}
	tok := fakeGitHubToken
	head, tail := tok[:22], tok[22:]
	enc := func(with string) string { return tok[:3] + with + tok[4:20] + with + tok[20:] }
	encParts := []string{tok[4:20], tok[20:]}
	one := func(text string, parts ...string) hidden { return hidden{map[string]string{"evidence": text}, parts} }
	var entities strings.Builder
	for _, r := range tok {
		fmt.Fprintf(&entities, "&#%d;", r)
	}
	deep := tooDeep("#95;")
	return map[string]struct {
		texts map[string]string
		parts []string
	}{
		"backslash":            one("t "+enc(`\_`)+" end", encParts...),
		"entity":               one("t "+enc("&#95;")+" end", encParts...),
		"hex entity":           one("t "+enc("&#x5f;")+" end", encParts...),
		"named entity":         one("t "+enc("&lowbar;")+" end", encParts...),
		"entity twice":         one("t "+enc("&amp;#95;")+" end", encParts...),
		"entity many times":    one("t "+enc(deep)+" end", encParts...),
		"too deep, then tail":  {map[string]string{"evidence": tok[:3] + deep + tok[4:22], "verify": tail + " end"}, []string{tok[4:22], tail}},
		"head, then too deep":  {map[string]string{"evidence": head, "verify": tok[22:30] + deep + tok[30:]}, []string{head, tok[22:30], tok[30:]}},
		"too deep in between":  {map[string]string{"description": tok[:12], "evidence": tok[12:22] + deep, "verify": tail}, []string{tok[:12], tok[12:22], tail}},
		"too deep in title":    {map[string]string{"title": tok[:3] + deep + tok[4:22], "location": tail}, []string{tok[4:22], tail}},
		"all entities":         one("t "+entities.String()+" end", tok, entities.String()[10:40]),
		"backslash and entity": one("t "+enc(`&\#95;`)+" end", encParts...),
		"unicode escape":       one("t "+enc(`\u005f`)+" end", encParts...),
		"hex escape":           one("t "+enc(`\x5f`)+" end", encParts...),
		"percent":              one("t "+enc("%5F")+" end", encParts...),
		"invisible entity":     one("t "+head+"&#8203;"+tail+" end", head, tail),
		"variation selector":   one("t "+head+"\ufe0f"+tail+" end", head, tail),
		"two lines":            one("t "+head+"\n"+tail+" end", head, tail),
		"escaped line break":   one("t "+head+`\n`+tail+" end", head, tail),
		"joined strings":       one(`t "`+head+`" + "`+tail+`" end`, head, tail),
		"split and escaped":    one("t "+strings.Replace(head, "_", "&#95;", 1)+"\n"+tail, head[4:], tail),
		"aws key":              one("id "+fakeAWSKey[:9]+"\n"+fakeAWSKey[9:]+" is live", fakeAWSKey[:9], fakeAWSKey[9:]),
		"escaped quote":        one(`password = "corr\"ect-horse"`, "corr", "ect-horse"),
		"entity quotes":        one("password=&quot;correct-horse&quot;", "correct-horse"),
		"cut quote":            one(`password = "correct horse`, "correct", "horse"),
		"url password":         one("postgres://admin:sword&#47;fish@db/x", "sword", "fish"),
		"two fields":           {map[string]string{"evidence": head, "verify": tail}, []string{head, tail}},
		"two fields, escaped":  {map[string]string{"evidence": strings.Replace(head, "_", `\_`, 1), "verify": tail}, []string{head[4:], tail}},
		"after a whole one":    one("it prints "+tok+" "+strings.Replace(head, "a1", "c3", 1)+"\n"+tail+" end", tok, strings.Replace(head, "a1", "c3", 1), tail),
		"title and location":   {map[string]string{"title": "x " + head, "location": tail}, []string{head, tail}},
		"three fields":         {map[string]string{"description": tok[:6], "evidence": tok[6:22], "verify": tail}, []string{tok[6:22], tail}},
		"key over two fields":  {map[string]string{"evidence": "-----BEGIN RSA " + "PRIVATE KEY-----", "verify": fakePEMBody}, []string{fakePEMBody}},
	}
}

// Escaped, or split over lines or fields, a secret is seen, and no part of it
// is in the advisory: masking looks at the text as detection does.
func TestSecurityScanMasksAHiddenSecret(t *testing.T) {
	for name, c := range hiddenSecrets() {
		t.Run(name, func(t *testing.T) {
			f := scanFinding("med", vecMedium)
			for k, v := range c.texts {
				f[k] = v
			}
			s := newScanRig(t, f)
			s.scan(t)
			s.counts(t, 0, 1)
			for _, part := range c.parts {
				s.noSecret(t, part, s.log)
			}
			if d := fmt.Sprint(s.fk.advisories[0]); !strings.Contains(d, secretMask) || !strings.Contains(d, "-description") && c.texts["description"] == "" && !strings.Contains(fmt.Sprint(c.texts), tooDeep("")) {
				t.Errorf("advisory: %s", d)
			}
		})
	}
}

// The same in review-file, over fields that only it has.
func TestReviewFileMasksAHiddenSecret(t *testing.T) {
	head, tail := fakeGitHubToken[:22], fakeGitHubToken[22:]
	f := fileFinding("med", vecMedium)
	f.EnforcementPoint, f.Location, f.TargetMilestone = strings.Replace(head, "_", "&#95;", 1), tail, fakeAWSKey[:8]+`\`+fakeAWSKey[8:]
	r, rep := fileRig(t, f)
	got, err := fileReview(r, rep, "high")
	if err != nil || !got[0].Private || got[0].GHSA == "" {
		t.Fatalf("%+v %v", got, err)
	}
	for _, part := range []string{head[4:], tail, fakeAWSKey[:8], fakeAWSKey[8:]} {
		r.noSecret(t, part, got)
	}
}

// What cannot be decoded may hold any part of a secret, so none of the
// finding's texts is sent, wherever in it that is.
func TestMaskingFailsClosedOnEndlessEscapes(t *testing.T) {
	n := len(new(SecurityFinding).texts())
	for i := range n {
		var fd SecurityFinding
		for j, p := range fd.texts() {
			*p = fmt.Sprintf("text %d", j)
		}
		*fd.texts()[i] = "x " + tooDeep("#95;")
		*fd.texts()[(i+1)%n] = ""
		got, found := fd.withoutSecrets()
		if !found {
			t.Errorf("text %d: nothing is found", i)
		}
		for j, p := range got.texts() {
			want := secretMask
			if *fd.texts()[j] == "" {
				want = ""
			}
			if *p != want {
				t.Errorf("text %d undecodable: text %d is %q, want %q", i, j, *p, want)
			}
		}
	}
}

// Nor can code tell if another finding names a blocking one whose title or
// file has no end of escapes: it is kept private too.
func TestSecurityScanKeepsPrivateWhatMayNameABlockingFinding(t *testing.T) {
	for _, field := range []string{"title", "location"} {
		t.Run(field, func(t *testing.T) {
			f, other := scanFinding("high", vecHigh), scanFinding("other", vecMedium)
			f[field] = "the" + tooDeep("#95;") + "hole"
			other["description"] = "see the_hole"
			s := newScanRig(t, f, other)
			s.scan(t)
			s.counts(t, 0, 2)
		})
	}
}

// A token that is whole does not take the words after it with it.
func TestMaskingKeepsTheText(t *testing.T) {
	fd := SecurityFinding{Title: "a \\d+ title", Evidence: "it prints " + fakeGitHubToken + " to the log", Verify: `run "make\tlog" &amp; look`}
	got, found := fd.withoutSecrets()
	if !found || got.Title != fd.Title || got.Evidence != "it prints "+secretMask+" to the log" || got.Verify != fd.Verify {
		t.Errorf("%v %+v", found, got)
	}
}

// review-file publishes the same kind of text.
func TestReviewFileNeverPublishesASecret(t *testing.T) {
	for name, set := range map[string]func(*SecurityFinding, string){
		"title":       func(f *SecurityFinding, s string) { f.Title = s },
		"point":       func(f *SecurityFinding, s string) { f.EnforcementPoint = s },
		"location":    func(f *SecurityFinding, s string) { f.Location = s },
		"milestone":   func(f *SecurityFinding, s string) { f.TargetMilestone = s },
		"description": func(f *SecurityFinding, s string) { f.Description = s },
	} {
		t.Run(name, func(t *testing.T) {
			f := fileFinding("med", vecMedium)
			set(&f, "x "+fakeGitHubToken)
			r, rep := fileRig(t, f)
			got, err := fileReview(r, rep, "high")
			if err != nil || !got[0].Private || got[0].GHSA == "" {
				t.Fatalf("%+v %v", got, err)
			}
			r.noSecret(t, fakeGitHubToken, got)
			// without the advisory nothing is published
			r, rep = fileRig(t, f)
			r.fk.advisoryPostCode = 403
			if got, err = fileReview(r, rep, "high"); err == nil || len(r.filedIssues()) != 0 {
				t.Errorf("%+v %v", got, err)
			}
			r.noSecret(t, fakeGitHubToken, got, err)
		})
	}
}

// What findings often quote and is no secret stays public, and unchanged.
func TestMaskSecretsLeavesCodeAlone(t *testing.T) {
	for _, s := range []string{
		"permissions:\n  id-token: write\n  contents: read", "persist-credentials: false", "secrets: inherit",
		"GITHUB_TOKEN: ${{ secrets.GITHUB_TOKEN }}", "password = os.Getenv(\"DB_PASSWORD\")", "token := req.token", "curl -H \"Authorization: Bearer $TOKEN\"",
		"no check of the token: anyone can read it", "https://user:${PASSWORD}@host/x", "token: \"\"", "password: <your password>",
		"uses: actions/checkout@" + strings.Repeat("3d3c42e5aa", 4), "sha256:" + strings.Repeat("0a1b2c3d", 8),
		"src/components/Auth/LoginHandler2.go:14", "password = [REDACTED]", vecMedium, fileRunID,
		`re := "^\\d+\\n\\x41"`, "a &amp;&amp; b &lt;div&gt; 100%25", "password=&quot;&quot;", "a ghost_writer\nand more", "https://x/?token=$TOKEN&amp;user=1",
	} {
		if got, found := maskSecrets(s); found || got != s {
			t.Errorf("%q became %q", s, got)
		}
	}
	for name, c := range secretTexts() {
		got, found := maskSecrets(c[0])
		if again, _ := maskSecrets(got); !found || strings.Contains(got, c[1]) || again != got {
			t.Errorf("%s: %q, then %q", name, got, again)
		}
	}
}
