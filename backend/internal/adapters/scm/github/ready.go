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
// GitHub has no atomic expected-head input here. Guard the read and never retry a write.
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
	draft, ok := pr["isDraft"].(bool)
	if !ok || id == "" || pr["state"] != "OPEN" || !strings.EqualFold(str(pr["url"]), ref.URL) {
		return ports.ErrSCMRejected
	}
	if !strings.EqualFold(str(pr["headRefOid"]), head) {
		return ports.ErrSCMHeadChanged
	}
	if !draft {
		return nil
	}
	data, err = p.client.doGraphQL(ctx, readyMutation, map[string]any{"id": id})
	if err != nil {
		return err
	}
	payload, _ := data["markPullRequestReadyForReview"].(map[string]any)
	updated, _ := payload["pullRequest"].(map[string]any)
	// A concurrent push cannot undo a confirmed promotion of this PR.
	if updated["id"] != id || !strings.EqualFold(str(updated["url"]), ref.URL) || updated["isDraft"] != false {
		return ports.ErrSCMRejected
	}
	return nil
}
