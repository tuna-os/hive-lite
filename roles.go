package main

import (
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"
)

type Roles struct {
	cfg   *Config
	store *Store
	forge *Forge
	git   *Git
	sb    *Sandbox

	coolMu     sync.Mutex
	cool       map[string]time.Time
	used       map[string]time.Time
	probed     map[string]time.Time
	broken     map[string]int
	limitPause map[string]time.Duration
	pushed     map[string]push

	slotMu sync.Mutex
	slots  map[string]chan struct{}

	wf wfGate

	probes sync.WaitGroup // probes that Tick started and that still run
}

type push struct {
	sha string
	at  time.Time
}

const pushLag = 3 * time.Minute

func (r *Roles) notePush(id, sha string) {
	r.coolMu.Lock()
	defer r.coolMu.Unlock()
	if r.pushed == nil {
		r.pushed = map[string]push{}
	}
	r.pushed[id] = push{sha, time.Now()}
}

func (r *Roles) headLags(id, githubHead string) bool {
	r.coolMu.Lock()
	defer r.coolMu.Unlock()
	p, ok := r.pushed[id]
	return ok && p.sha != "" && p.sha != githubHead && time.Since(p.at) < pushLag
}

func fence(s string) string { return strings.ReplaceAll(s, "```", "``\u200b`") }

func short(sha string) string {
	if len(sha) > 9 {
		return sha[:9]
	}
	return sha
}

func firstNonEmpty(s ...string) string {
	for _, x := range s {
		if x != "" {
			return x
		}
	}
	return ""
}

func webURL(c *Config) string {
	if strings.HasPrefix(c.Forge.GitURL, "http") {
		return strings.TrimSuffix(c.Forge.GitURL, "/")
	}
	return "https://github.com"
}

func isNotFound(err error) bool {
	var h *HTTPError
	return errors.As(err, &h) && h.Status == 404
}

// isGone also takes a deleted issue, for which GitHub may answer 410.
func isGone(err error) bool {
	var h *HTTPError
	return isNotFound(err) || errors.As(err, &h) && h.Status == http.StatusGone
}
