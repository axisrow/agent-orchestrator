package github

import (
	"context"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

const readyQuery = `query DraftHead($owner:String!, $name:String!, $number:Int!) {
 repository(owner:$owner, name:$name) {
  pullRequest(number:$number) { id url state isDraft headRefOid }
 }
}`

const readyMutation = `mutation MarkReady($id:ID!) {
 markPullRequestReadyForReview(input:{pullRequestId:$id}) {
  pullRequest { id url state isDraft headRefOid }
 }
}`

// MarkPullRequestReadyForReview resolves the node ID from the tracked repository.
// GitHub has no atomic expected-head input here. Check both snapshots and never retry a write.
func (p *Provider) MarkPullRequestReadyForReview(ctx context.Context, ref ports.SCMPRRef, head string) error {
	if p == nil || p.client == nil || ref.Number <= 0 || ref.URL == "" || !mergeHeadSHAPattern.MatchString(head) {
		return ports.ErrSCMRejected
	}
	data, err := p.client.doGraphQL(ctx, readyQuery, map[string]any{"owner": ref.Repo.Owner, "name": ref.Repo.Name, "number": ref.Number})
	if err != nil {
		return err
	}
	repo, _ := data["repository"].(map[string]any)
	pr, _ := repo["pullRequest"].(map[string]any)
	id := str(pr["id"])
	check := func(node map[string]any) (bool, error) {
		draft, ok := node["isDraft"].(bool)
		if !ok || id == "" || node["id"] != id || node["state"] != "OPEN" || !strings.EqualFold(str(node["url"]), ref.URL) {
			return false, ports.ErrSCMRejected
		}
		if !strings.EqualFold(str(node["headRefOid"]), head) {
			return false, ports.ErrSCMHeadChanged
		}
		return draft, nil
	}
	draft, err := check(pr)
	if err != nil || !draft {
		return err
	}
	data, err = p.client.doGraphQL(ctx, readyMutation, map[string]any{"id": id})
	if err != nil {
		return err
	}
	payload, _ := data["markPullRequestReadyForReview"].(map[string]any)
	updated, _ := payload["pullRequest"].(map[string]any)
	draft, err = check(updated)
	if err != nil {
		return err
	}
	if draft {
		return ports.ErrSCMRejected
	}
	return nil
}
