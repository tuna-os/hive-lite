package main

// The hub calls a contributor app makes before it ever opens the relay:
// list the hives, check a model, (re)issue a registration token. Forager
// (hivecommons/forager) and hivectl read these, so a user points either at a
// spoke's public URL (FORAGER_HUB_URL=https://<spoke>) and sees this spoke
// and its [contribute] peers, joins one and runs the relay against it,
// unchanged. Shapes are the full hive's: GET /api/registry is the hub's
// public hive list (camelCase), GET /api/hives the older federation list
// hivectl's DiscoverHubHives reads (snake_case).

import (
	"cmp"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func (h *ContributeHub) hubRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /api/registry", h.registry)
	m.HandleFunc("GET /api/hives", h.hives)
	m.HandleFunc("GET /api/contribute/check", h.check)
	m.HandleFunc("POST /api/contribute/reissue-token", h.reissue)
}

// publicURL is this spoke's https origin: [contribute] public_url, or the
// host the request came to.
func (h *ContributeHub) publicURL(r *http.Request) string {
	if u := strings.TrimRight(h.cfg.Contribute.PublicURL, "/"); u != "" {
		return u
	}
	return "https://" + r.Host
}

// hubWSS is the relay address of a spoke at origin, as the full hive's
// registry gives it and hivectl and the relay take it.
func hubWSS(origin string) string {
	o := strings.TrimRight(origin, "/")
	if rest, ok := strings.CutPrefix(o, "https://"); ok {
		return "wss://" + rest + "/contribute"
	}
	if rest, ok := strings.CutPrefix(o, "http://"); ok {
		return "ws://" + rest + "/contribute"
	}
	return o + "/contribute"
}

// hubEntry is one spoke in the lists: this one (with its live queue) or a
// configured peer (open work unknown here).
type hubEntry struct {
	name, origin, description string
	repos                     []string
	open                      *int
}

func (h *ContributeHub) entries(r *http.Request) []hubEntry {
	self := hubEntry{name: cmp.Or(h.cfg.Contribute.HiveName, "hive-lite"), origin: h.publicURL(r),
		description: h.cfg.Contribute.Description, repos: h.cfg.Forge.Repos}
	n := len(h.offerable())
	self.open = &n
	out := []hubEntry{self}
	for _, p := range h.cfg.Contribute.Peers {
		u := strings.TrimRight(p.URL, "/")
		if p.Name == "" || u == "" || strings.EqualFold(u, self.origin) {
			continue
		}
		out = append(out, hubEntry{name: p.Name, origin: u})
	}
	return out
}

func (e hubEntry) org() string {
	if len(e.repos) > 0 {
		owner, _, _ := strings.Cut(e.repos[0], "/")
		return owner
	}
	return ""
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// registry: the full hive hub's GET /api/registry (handleRegistry). Forager
// reads projectName, name (owner/repo), org, description, dashboardUrl
// (its relay is dashboardUrl + /contribute), isPublic, online, hiveType and
// actionableIssues + actionablePRs.
func (h *ContributeHub) registry(w http.ResponseWriter, r *http.Request) {
	var hives []map[string]any
	for _, e := range h.entries(r) {
		m := map[string]any{"id": e.name, "projectName": e.name, "dashboardUrl": e.origin,
			"isPublic": true, "hiveType": "self-hosted"}
		if len(e.repos) > 0 {
			m["name"], m["org"], m["repos"] = e.repos[0], e.org(), e.repos
		}
		if e.description != "" {
			m["description"] = e.description
		}
		if e.open != nil { // this spoke answered, so it is online
			m["online"], m["actionableIssues"], m["actionablePRs"] = true, *e.open, 0
		}
		hives = append(hives, m)
	}
	writeJSON(w, map[string]any{"hives": hives})
}

// hives: the older GET /api/hives list (hivectl's DiscoverHubHives, and
// Forager on a hub without /api/registry).
func (h *ContributeHub) hives(w http.ResponseWriter, r *http.Request) {
	var hives []map[string]any
	for _, e := range h.entries(r) {
		m := map[string]any{"id": e.name, "project_name": e.name, "hub_url": hubWSS(e.origin), "dashboard_url": e.origin}
		if o := e.org(); o != "" {
			m["org"] = o
		}
		if e.description != "" {
			m["description"] = e.description
		}
		if e.open != nil {
			m["open_work"] = map[string]any{"count": *e.open, "as_of": time.Now().UTC().Format(time.RFC3339)}
		}
		hives = append(hives, m)
	}
	writeJSON(w, map[string]any{"hives": hives})
}

// bearerContributor is the contributor whose registration token the
// request carries, if any.
func (h *ContributeHub) bearerContributor(r *http.Request) *Contributor {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || tok == "" {
		return nil
	}
	c, _ := h.store.ContributorByToken(tok)
	return c
}

// standing is a contributor's tier, quotas and connection state.
func (h *ContributeHub) standing(c *Contributor) map[string]any {
	t := tiers[c.Tier]
	hour, open := h.store.TasksSince(c.ID, time.Now().Add(-time.Hour))
	day, _ := h.store.TasksSince(c.ID, time.Now().Add(-24*time.Hour))
	may, why := mayTake(h.store, c)
	connected := false
	h.mu.Lock()
	for _, s := range h.sessions {
		if s.c != nil && s.c.ID == c.ID && s.authed.Load() {
			connected = true
		}
	}
	h.mu.Unlock()
	out := map[string]any{"contributor_id": c.ID, "login": c.Login, "trust_tier": c.Tier,
		"limits":   map[string]int{"per_hour": t.hour, "per_day": t.day, "at_once": t.parallel},
		"used":     map[string]int{"last_hour": hour, "last_day": day, "open": open},
		"may_take": may, "connected": connected, "verified_prs": c.CompletedPR}
	if why != "" {
		out["reason"] = why
	}
	return out
}

// check: GET /api/contribute/check?backend=&model=&effort=, which hivectl's
// CheckAdmission, the relay's --check-admission and Forager ask before a
// relay starts. hive-lite has no model or effort rules, so any model is
// admitted; with a registration token as the bearer the answer is that
// contributor's own (a revoked or advisor tier takes no tasks).
func (h *ContributeHub) check(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{"allowed": true, "accepted_models": []string{}}
	if c := h.bearerContributor(r); c != nil {
		st := h.standing(c)
		if t, ok := tiers[c.Tier]; !ok || t.parallel == 0 {
			out["allowed"], out["reason"] = false, "tier "+c.Tier+" takes no tasks here"
		} else {
			l := st["limits"].(map[string]int)
			out["note"] = c.Tier + ": " + strconv.Itoa(l["per_hour"]) + "/hour, " + strconv.Itoa(l["per_day"]) + "/day, " + strconv.Itoa(l["at_once"]) + " at once"
		}
		out["contributor"] = st
	}
	writeJSON(w, out)
}

// reissue: POST /api/contribute/reissue-token, the authenticated half of
// joining (hivectl hives reissue <name> --hub <url>). The bearer is the
// contributor's GitHub token, used once to learn the login: a known login
// gets a new registration token at its tier, a new one registers as a
// newcomer. The token is shown once; only its hash is kept.
func (h *ContributeHub) reissue(w http.ResponseWriter, r *http.Request) {
	bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || bearer == "" {
		http.Error(w, `{"error":"send your GitHub token as Authorization: Bearer <token>"}`, http.StatusUnauthorized)
		return
	}
	login, err := h.githubLogin(r.Context(), bearer)
	if err != nil || !loginRE.MatchString(login) {
		http.Error(w, `{"error":"GitHub did not accept that token"}`, http.StatusForbidden)
		return
	}
	existing, _ := h.store.Contributor(login)
	if existing != nil && existing.Tier == "revoked" {
		http.Error(w, `{"error":"Account revoked"}`, http.StatusForbidden)
		return
	}
	h.issue(w, login, "", existing)
}
