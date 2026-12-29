package kubejob

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
)

// Stop deletes the unfinished Jobs of the launch with this name and reports
// whether nothing of the launch still runs. A deleted Job's pod runs on for its
// grace period, so a caller that needs it gone asks again until it is.
func (l *Launcher) Stop(ctx context.Context, launchName string) (bool, error) {
	ns, err := l.namespace()
	if err != nil {
		return false, err
	}
	selector := url.QueryEscape(fmt.Sprintf(labelSelectorFmt, managedByLabel, managedByValue) + "," +
		fmt.Sprintf(labelSelectorFmt, agentLabel, sanitizeLabel(launchName)))
	jobsPath := fmt.Sprintf("/apis/batch/v1/namespaces/%s/jobs", ns)
	raw, err := l.do(ctx, http.MethodGet, jobsPath+"?labelSelector="+selector, nil)
	if err != nil {
		return false, fmt.Errorf("kubejob: listing the jobs of %s: %w", launchName, err)
	}
	var jobs jobList
	if err := json.Unmarshal(raw, &jobs); err != nil {
		return false, fmt.Errorf("kubejob: decoding the jobs of %s: %w", launchName, err)
	}
	gone := true
	for _, job := range jobs.Items {
		finished := false
		for _, c := range job.Status.Conditions {
			if (c.Type == condComplete || c.Type == condFailed) && c.Status == condStatusTrue {
				finished = true
			}
		}
		if finished {
			continue
		}
		gone = false
		if err := l.delete(ctx, jobsPath+"/"+job.Metadata.Name); err != nil {
			return false, fmt.Errorf("kubejob: deleting job %s: %w", job.Metadata.Name, err)
		}
	}
	raw, err = l.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/namespaces/%s/pods?labelSelector=%s", ns, selector), nil)
	if err != nil {
		return false, fmt.Errorf("kubejob: listing the pods of %s: %w", launchName, err)
	}
	var pods struct {
		Items []struct {
			Status struct {
				Phase string `json:"phase"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &pods); err != nil {
		return false, fmt.Errorf("kubejob: decoding the pods of %s: %w", launchName, err)
	}
	for _, pod := range pods.Items {
		if pod.Status.Phase != "Succeeded" && pod.Status.Phase != "Failed" {
			gone = false
		}
	}
	return gone, nil
}
