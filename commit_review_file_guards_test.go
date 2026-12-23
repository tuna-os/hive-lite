package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func (r *rig) answerAdvisoryList(t *testing.T, h http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.Method == "GET" && strings.HasSuffix(q.URL.Path, "/security-advisories") {
			h(w, q)
			return
		}
		r.fk.ServeHTTP(w, q)
	}))
	t.Cleanup(srv.Close)
	r.a.gh.api = srv.URL
}

func TestReviewFileNextPageOnAnotherHostIsRefused(t *testing.T) {
	r, rep := fileRig(t, fileFinding("med", vecMedium))
	var listed, leaked atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		leaked.Add(1)
		fmt.Fprint(w, "[]")
	}))
	t.Cleanup(other.Close)
	r.answerAdvisoryList(t, func(w http.ResponseWriter, q *http.Request) {
		listed.Add(1)
		w.Header().Set("Link", fmt.Sprintf(`<%s%s?after=100>; rel="next"`, other.URL, q.URL.Path))
		fmt.Fprint(w, "[]")
	})
	got, err := fileReview(r, rep, "high")
	if err == nil || !strings.Contains(err.Error(), "next page") || len(r.fk.writes) != 0 {
		t.Errorf("%+v %v, writes %v", got, err, r.fk.writes)
	}
	if listed.Load() != 1 || leaked.Load() != 0 {
		t.Errorf("%d requests to the API's list, %d to the other host", listed.Load(), leaked.Load())
	}
}

func TestReviewFileHigherBarRateLimitedListPublishesNothing(t *testing.T) {
	r, rep := fileRig(t, fileFinding("hole", vecHigh))
	r.fk.archived = true
	if got, err := fileReview(r, rep, "high"); err == nil || len(r.fk.advisories) != 1 || got[0].Issue != 0 {
		t.Fatalf("%+v %v", got, err)
	}
	r.fk.archived, r.fk.writes = false, nil
	if _, err := r.a.store.db.Exec(`DELETE FROM follow_ups`); err != nil {
		t.Fatal(err)
	}
	r.answerAdvisoryList(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "4000")
		http.Error(w, `{"message":"API rate limit exceeded"}`, 403)
	})
	got, err := fileReview(r, rep, "critical")
	if err == nil || got[0].Issue != 0 || len(r.fk.writes) != 0 {
		t.Errorf("published a finding that is tracked privately: %+v %v, writes %v", got, err, r.fk.writes)
	}
	r.noLeak(t, "hole", err)
}
