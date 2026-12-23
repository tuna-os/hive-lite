package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hivecommons/hive/crux/api"
)

var (
	resetInRE    = regexp.MustCompile(`(?i)resets? in ((?:\d+\s*[dhms]\s*)+)`)
	resetEpochRE = regexp.MustCompile(`(?i)limit reached\|(\d{10})`)
	resetAtRE    = regexp.MustCompile(`(?i)resets? at (\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d+)?(?:Z|[+-]\d\d:\d\d))`)
	tryAgainAtRE = regexp.MustCompile(`(?i)try again at ([A-Z][a-z]{2}) (\d{1,2})(?:st|nd|rd|th)?, (\d{4}) (\d{1,2}:\d\d [AP]M)`)
	resetClockRE = regexp.MustCompile(`(?i)resets (\d{1,2})(?::(\d\d))?\s*([ap]m) \(([A-Za-z_/+-]+)\)`)
	monthlyRE    = regexp.MustCompile(`(?i)monthly_request_count|monthly (?:request |usage )?(?:limit|quota)`)
)

func limitReset(out string, now time.Time) time.Time {
	if m := resetInRE.FindStringSubmatch(out); m != nil {
		s := strings.ReplaceAll(strings.ToLower(m[1]), " ", "")
		days := 0
		if d, rest, ok := strings.Cut(s, "d"); ok {
			days, _ = strconv.Atoi(d)
			s = rest
		}
		var d time.Duration
		if s != "" {
			var err error
			if d, err = time.ParseDuration(s); err != nil {
				return time.Time{}
			}
		}
		return clampReset(now, now.Add(time.Duration(days)*24*time.Hour+d))
	}
	if m := resetEpochRE.FindStringSubmatch(out); m != nil {
		n, _ := strconv.ParseInt(m[1], 10, 64)
		return clampReset(now, time.Unix(n, 0))
	}
	if m := resetAtRE.FindStringSubmatch(out); m != nil {
		if t, err := time.Parse(time.RFC3339, m[1]); err == nil {
			return clampReset(now, t)
		}
	}
	if m := tryAgainAtRE.FindStringSubmatch(out); m != nil {
		if t, err := time.ParseInLocation("Jan 2 2006 3:04 PM", m[1]+" "+m[2]+" "+m[3]+" "+m[4], time.Local); err == nil {
			return clampReset(now, t)
		}
	}
	if m := resetClockRE.FindStringSubmatch(out); m != nil {
		if loc, err := time.LoadLocation(m[4]); err == nil {
			h, _ := strconv.Atoi(m[1])
			mi, _ := strconv.Atoi(m[2])
			h %= 12
			if strings.EqualFold(m[3], "pm") {
				h += 12
			}
			l := now.In(loc)
			t := time.Date(l.Year(), l.Month(), l.Day(), h, mi, 0, 0, loc)
			if !t.After(now) {
				t = t.AddDate(0, 0, 1)
			}
			return clampReset(now, t)
		}
	}
	if monthlyRE.MatchString(out) {
		y, mo, _ := now.UTC().Date()
		return clampReset(now, time.Date(y, mo+1, 1, 0, 0, 0, 0, time.UTC))
	}
	return time.Time{}
}

func clampReset(now, t time.Time) time.Time {
	switch {
	case t.Before(now.Add(time.Minute)):
		return now.Add(time.Minute)
	case t.After(now.Add(8 * 24 * time.Hour)):
		return now.Add(8 * 24 * time.Hour)
	}
	return t
}

var quotaRE = regexp.MustCompile(`(?i)rate.?limit|quota|usage limit|spend.?limit|\b429\b|insufficient.?balance|credit balance|resource_exhausted|limit reached`)

func (r *Roles) cooling(name string) bool {
	r.coolMu.Lock()
	defer r.coolMu.Unlock()
	return time.Now().Before(r.cool[name])
}

func (r *Roles) Cooling() map[string]time.Time {
	r.coolMu.Lock()
	defer r.coolMu.Unlock()
	m := map[string]time.Time{}
	for k, v := range r.cool {
		if time.Now().Before(v) {
			m[k] = v
		}
	}
	return m
}

const probePrompt = "Reply with exactly: OK"

var probeSchema = json.RawMessage(`{"type":"object","properties":{"reply":{"type":"string"}},"required":["reply"]}`)

func (r *Roles) probeCooled(ctx context.Context) {
	now := time.Now()
	var names []string
	r.coolMu.Lock()
	if r.probed == nil {
		r.probed = map[string]time.Time{}
	}
	for n, until := range r.cool {
		if until.Sub(now) <= r.cfg.probeAfter() || now.Sub(r.probed[n]) < time.Hour {
			continue
		}
		if a := r.cfg.Agents[n]; a == nil {
			continue
		} else if ok, _ := r.cfg.ready(a); !ok {
			continue
		}
		r.probed[n] = now
		names = append(names, n)
	}
	r.coolMu.Unlock()
	sort.Strings(names)
	for _, n := range names {
		dir, err := os.MkdirTemp(r.cfg.DataDir, "probe-")
		if err != nil {
			log.Printf("agent %s: probe: %v", n, err)
			continue
		}
		release, ok := r.tryAcquireAgentSlot(r.cfg.Agents[n])
		if !ok {
			os.RemoveAll(dir)
			continue
		}
		res := r.sb.Run(ctx, newRunID(), "", r.cfg.Agents[n], dir, probePrompt, probeSchema, 0)
		release()
		os.RemoveAll(dir)
		if res.Err != nil {
			log.Printf("agent %s: probe failed, still cooling: %v", n, res.Err)
			continue
		}
		r.coolMu.Lock()
		delete(r.cool, n)
		r.coolMu.Unlock()
		r.store.ClearCooling(n)
		log.Printf("agent %s: probe succeeded, cooldown cleared", n)
	}
}

func outage(res StepResult) bool {
	return res.Idle || res.Status == "" || res.Status == api.StepCancelled || res.Status == api.StepBackendError
}

var errLimit = fmt.Errorf("%w: usage limit", errInfra)

func limitedErr(errs []string, limited bool, none string) error {
	if len(errs) == 0 {
		return fmt.Errorf("%w: %s", errLimit, none)
	}
	if limited {
		return fmt.Errorf("%w: %s", errLimit, strings.Join(errs, "; "))
	}
	return errors.New(strings.Join(errs, "; "))
}

func (r *Roles) CoolUntil(names []string) time.Time {
	r.coolMu.Lock()
	defer r.coolMu.Unlock()
	var first time.Time
	for _, n := range names {
		t := r.cool[n]
		if !time.Now().Before(t) {
			return time.Time{}
		}
		if first.IsZero() || t.Before(first) {
			first = t
		}
	}
	return first
}

var errInfra = errors.New("infrastructure")

const (
	brokenAfter = 3
	brokenRest  = 5 * time.Minute
)

const (
	limitPauseMin = time.Minute
	limitPauseMax = 30 * time.Minute
)

func (r *Roles) limitHit(name string, reset, now time.Time) time.Time {
	r.coolMu.Lock()
	defer r.coolMu.Unlock()
	if reset.IsZero() {
		if t := r.cool[name]; now.Before(t) {
			return t
		}
		if r.limitPause == nil {
			r.limitPause = map[string]time.Duration{}
		}
		p := min(max(2*r.limitPause[name], limitPauseMin), limitPauseMax)
		r.limitPause[name] = p
		reset = now.Add(p)
	}
	r.cool[name] = reset
	return reset
}

func (r *Roles) limitOver(name string) {
	r.coolMu.Lock()
	defer r.coolMu.Unlock()
	delete(r.limitPause, name)
}

func (r *Roles) noteBroken(name string, failed bool) {
	r.coolMu.Lock()
	defer r.coolMu.Unlock()
	if r.broken == nil {
		r.broken = map[string]int{}
	}
	if !failed {
		delete(r.broken, name)
		return
	}
	r.broken[name]++
	if r.broken[name] >= brokenAfter {
		r.cool[name] = time.Now().Add(brokenRest)
		r.store.SetCooling(name, r.cool[name])
		r.broken[name] = 0
		log.Printf("agent %s: %d failed runs in a row, resting until %s", name, brokenAfter, r.cool[name].UTC().Format(time.RFC3339))
	}
}
