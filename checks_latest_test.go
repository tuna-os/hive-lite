package main

import "testing"

func TestLatestRunsKeepsAResultOverASkippedTwin(t *testing.T) {
	failed := CheckRun{ID: 1, Name: "Ratchet", Status: "completed", Conclusion: "failure"}
	running := CheckRun{ID: 1, Name: "Ratchet", Status: "in_progress"}
	passed := CheckRun{ID: 3, Name: "Ratchet", Status: "completed", Conclusion: "success"}
	skipped := CheckRun{ID: 2, Name: "Ratchet", Status: "completed", Conclusion: "skipped"}
	later := CheckRun{ID: 4, Name: "Ratchet", Status: "completed", Conclusion: "skipped"}
	for name, tt := range map[string]struct {
		runs []CheckRun
		want int64
	}{
		"skipped after a failure":        {[]CheckRun{failed, skipped}, 1},
		"skipped listed first":           {[]CheckRun{skipped, failed}, 1},
		"skipped while it runs":          {[]CheckRun{running, skipped}, 1},
		"a pass after both":              {[]CheckRun{failed, skipped, passed}, 3},
		"a pass, then a skipped twin":    {[]CheckRun{later, passed, failed}, 3},
		"only skipped: the newest":       {[]CheckRun{skipped, later}, 4},
		"a failure after a skipped twin": {[]CheckRun{skipped, passed, later}, 3},
	} {
		t.Run(name, func(t *testing.T) {
			got := latestRuns(tt.runs)
			if len(got) != 1 || int64(got[0].ID) != tt.want {
				t.Fatalf("got %+v, want run %d", got, tt.want)
			}
		})
	}
}
