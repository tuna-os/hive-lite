package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTokenPerAccountInstallation(t *testing.T) {
	var used []string
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var id int64
		if _, err := fmt.Sscanf(r.URL.Path, "/app/installations/%d/access_tokens", &id); err == nil {
			w.WriteHeader(http.StatusCreated)
			fmt.Fprintf(w, `{"token":"tok-%d","expires_at":"2099-01-01T00:00:00Z","permissions":{"contents":"p%d"}}`, id, id)
			return
		}
		used = append(used, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		if strings.HasSuffix(r.URL.Path, "/list") {
			// GitHub's next links name the repository by id, not by owner.
			w.Header().Set("Link", "<"+srv.URL+`/repositories/5/list2>; rel="next"`)
			fmt.Fprint(w, `[]`)
			return
		}
		if r.URL.Path == "/repositories/5/list2" {
			fmt.Fprint(w, `[]`)
			return
		}
		fmt.Fprint(w, `{}`)
	}))
	defer srv.Close()
	st, err := openStore(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cfg := &Config{}
	cfg.Forge.AppID, cfg.Forge.InstallationID, cfg.Forge.GitURL = 1, 10, "https://github.com"
	cfg.Forge.Installations = map[string]int64{"Hanthor": 20}
	g := &GH{api: srv.URL, cfg: cfg, hc: srv.Client(), key: testAppKey(), tags: map[string]etagEntry{}}
	f := &Forge{cfg: cfg, gh: g, store: st}
	git := &Git{cfg: cfg, gh: g}
	ctx := context.Background()

	for repo, want := range map[string]string{"hanthor/rune-adwaita": "tok-20", "tuna-os/ohio": "tok-10"} {
		owner, name, _ := strings.Cut(repo, "/")
		used = nil
		check := func(what string, err error) {
			t.Helper()
			if err != nil {
				t.Fatalf("%s %s: %v", what, repo, err)
			}
			if len(used) == 0 || used[len(used)-1] != want {
				t.Errorf("%s %s used %v, want %s", what, repo, used, want)
			}
			used = nil
		}
		check("REST", g.Do(ctx, "GET", "/repos/"+repo, nil, nil))
		_, err := g.Raw(ctx, "/repos/"+repo+"/x", 100)
		check("raw", err)
		_, err = g.Download(ctx, "/repos/"+repo+"/x", "", &strings.Builder{}, 100)
		check("download", err)
		_, err = listLinked[Issue](ctx, g, "/repos/"+repo+"/list")
		if len(used) != 2 || used[0] != want {
			t.Errorf("list %s used %v, want %s on both pages", repo, used, want)
		}
		check("list", err)
		check("graphql query", g.Do(ctx, "POST", "/graphql", map[string]any{"variables": map[string]any{"owner": owner, "name": name}}, nil))
		check("graphql mutation", f.write(ctx, "", "POST", "/graphql", repo, map[string]any{"variables": map[string]string{"id": "n"}}, nil))

		tok, _, err := g.ScopedToken(ctx, repo, nil)
		if err != nil || tok != want {
			t.Errorf("scoped token for %s = %q, %v, want %s", repo, tok, err, want)
		}
		cmd, err := git.command(ctx, "", "fetch", git.remote(repo))
		if err != nil {
			t.Fatal(err)
		}
		basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + want))
		if !strings.Contains(strings.Join(cmd.Args, " "), basic) {
			t.Errorf("git fetch %s does not use %s", repo, want)
		}
		if got, known := g.permission(owner, "contents"); !known || got != "p"+strings.TrimPrefix(want, "tok-") {
			t.Errorf("permission for %s = %q, %v", repo, got, known)
		}
	}
}

func TestConfigInstallations(t *testing.T) {
	load := func(forge, table string) error {
		p := filepath.Join(t.TempDir(), "hive.toml")
		body := "[forge]\ntype = \"github\"\nrepos = [\"o/r\"]\n" + forge + "\n" + table + "\n"
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := loadConfig(p)
		return err
	}
	app := "app_id = 1\ninstallation_id = 10\nkey_file = \"k\""
	if err := load(app, "[forge.installations]\nhanthor = 20"); err != nil && strings.Contains(err.Error(), "installations") {
		t.Errorf("a valid map was refused: %v", err)
	}
	for _, c := range []struct{ forge, table string }{
		{app, "[forge.installations]\nhanthor = 0"},
		{app, "[forge.installations]\n\"hanthor/rune-adwaita\" = 20"},
		{app, "[forge.installations]\nhanthor = 20\nHanthor = 21"},
		{"token_env = \"T\"", "[forge.installations]\nhanthor = 20"},
	} {
		if err := load(c.forge, c.table); err == nil || !strings.Contains(err.Error(), "forge.installations") {
			t.Errorf("%q %q: err = %v, want a forge.installations error", c.forge, c.table, err)
		}
	}
}
