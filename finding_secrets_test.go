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
	f := scanFinding("med", vecMedium)
	f["cwe"], f["evidence"] = "CWE-798", "it compares with swordfish"
	s := newScanRig(t, f)
	s.scan(t)
	s.counts(t, 0, 1)
	if strings.Contains(s.log.String(), "swordfish") {
		t.Errorf("log: %s", s.log)
	}
}

// Split over two fields, or hidden by an escape, a secret is still seen.
func TestSecurityScanSeesAHiddenSecret(t *testing.T) {
	for name, edit := range map[string]func(map[string]string){
		"two fields": func(f map[string]string) { f["evidence"], f["verify"] = fakeGitHubToken[:9], fakeGitHubToken[9:] },
		"two lines":  func(f map[string]string) { f["evidence"] = fakeGitHubToken[:9] + "\n" + fakeGitHubToken[9:] },
		"backslash":  func(f map[string]string) { f["evidence"] = strings.Replace(fakeGitHubToken, "_", `\_`, 1) },
		"entity":     func(f map[string]string) { f["evidence"] = strings.Replace(fakeGitHubToken, "_", "&#95;", 1) },
	} {
		t.Run(name, func(t *testing.T) {
			f := scanFinding("med", vecMedium)
			edit(f)
			s := newScanRig(t, f)
			s.scan(t)
			s.counts(t, 0, 1)
		})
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
