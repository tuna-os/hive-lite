package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// answerAdvisoryList puts h in front of the fake forge for the listing of the
// repository's security advisories; every other request reaches the forge.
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

// A next page on another host is refused: the token goes to the API alone.
func TestReviewFileNextPageOnAnotherHostIsRefused(t *testing.T) {
	r, rep := fileRig(t, fileFinding("med", vecMedium))
	var listed, leaked atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		leaked.Add(1)
		fmt.Fprint(w, "[]") // a good last page: only the host is wrong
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

// A 403 for the rate limit is no missing permission: a retry can still see the
// advisory that holds the finding, so nothing is published. It belongs to
// TestReviewFileHigherBarNeverPublishesAnAdvisory's "empty store" cases.
func TestReviewFileHigherBarRateLimitedListPublishesNothing(t *testing.T) {
	r, rep := fileRig(t, fileFinding("hole", vecHigh))
	r.fk.archived = true // the advisory is created, the public reference is not
	if got, err := fileReview(r, rep, "high"); err == nil || len(r.fk.advisories) != 1 || got[0].Issue != 0 {
		t.Fatalf("%+v %v", got, err)
	}
	r.fk.archived, r.fk.writes = false, nil
	if _, err := r.a.store.db.Exec(`DELETE FROM follow_ups`); err != nil {
		t.Fatal(err)
	}
	r.answerAdvisoryList(t, func(w http.ResponseWriter, _ *http.Request) {
		// requests are left, so that hive-lite's own pause cannot stop the write
		w.Header().Set("X-RateLimit-Remaining", "4000")
		http.Error(w, `{"message":"API rate limit exceeded"}`, 403)
	})
	got, err := fileReview(r, rep, "critical")
	if err == nil || got[0].Issue != 0 || len(r.fk.writes) != 0 {
		t.Errorf("published a finding that is tracked privately: %+v %v, writes %v", got, err, r.fk.writes)
	}
	r.noLeak(t, "hole", err)
}
