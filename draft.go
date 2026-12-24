package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"
)

const readyChecksWait = 2 * time.Minute

func (g *Governor) readyOwnDraft(ctx context.Context, d *Decision, b *Bead, pr *PRState) error {
	b.Stage = StPROpen
	if !g.roles.ownPR(b, pr) {
		return fmt.Errorf("PR #%d is a draft that hive-lite does not own: its author marks it ready", pr.Number)
	}
	if err := g.refreshDraftPRText(ctx, d.RunID, b, pr, d.KeepOpen); err != nil {
		return fmt.Errorf("refresh the text of draft PR #%d: %w", pr.Number, err)
	}
	if err := g.forge.MarkReady(ctx, b.Repo, pr.NodeID); err != nil {
		return fmt.Errorf("mark draft PR #%d ready: %w", pr.Number, err)
	}
	b.LastError, b.BackoffUntil = "", max(b.BackoffUntil, time.Now().Add(readyChecksWait).Unix())
	log.Printf("%s: decider ruled MERGE: marked draft PR #%d ready", b.ID, pr.Number)
	return nil
}

func (f *Forge) MarkReady(ctx context.Context, repo, nodeID string) error {
	var out struct {
		Data struct {
			Ready struct {
				PullRequest *struct{ IsDraft bool }
			} `json:"markPullRequestReadyForReview"`
		}
		Errors []struct{ Message string }
	}
	err := f.write(ctx, "", "POST", "/graphql", repo, map[string]any{
		"query":     `mutation($id: ID!) { markPullRequestReadyForReview(input: {pullRequestId: $id}) { pullRequest { isDraft } } }`,
		"variables": map[string]string{"id": nodeID},
	}, &out)
	switch {
	case err != nil:
		return err
	case len(out.Errors) > 0:
		return errors.New(out.Errors[0].Message)
	case out.Data.Ready.PullRequest == nil || out.Data.Ready.PullRequest.IsDraft:
		return errors.New("GitHub left it a draft")
	}
	return nil
}
