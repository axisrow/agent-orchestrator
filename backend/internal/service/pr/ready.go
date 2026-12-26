package pr

import (
	"context"
	"errors"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// MarkReady promotes only a tracked draft selected explicitly on the card.
func (s *ActionService) MarkReady(ctx context.Context, request ReadyRequest) error {
	number, err := parsePRNumber(request.PRID)
	if err != nil || request.PRURL == "" || !gitSHAPattern.MatchString(request.ExpectedHeadSHA) {
		return ErrInvalidPR
	}
	if s.store == nil || s.readyMarker == nil {
		return ErrUnsupported
	}
	pr, ok, err := s.store.GetPR(ctx, request.PRURL)
	if err != nil {
		return err
	}
	if !ok || pr.Number != number || pr.URL != request.PRURL {
		return ErrPRNotFound
	}
	if !pr.Draft || pr.Closed || pr.Merged {
		return ErrPRRejected
	}
	if !strings.EqualFold(pr.HeadSHA, request.ExpectedHeadSHA) {
		return ErrPRHeadChanged
	}
	repo, ok := scmRepoForPR(pr)
	if !ok || repo.Provider != "github" || repo.Host != "github.com" {
		return ErrUnsupported
	}
	ref := ports.SCMPRRef{Repo: repo, Number: number, URL: pr.URL}
	err = s.readyMarker.MarkPullRequestReadyForReview(ctx, ref, pr.HeadSHA)
	// An interrupted response can still mean the write took effect.
	if s.refreshSession != nil {
		s.refreshSession(pr.SessionID)
	}
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ports.ErrSCMNotFound):
		return ErrPRNotFound
	case errors.Is(err, ports.ErrSCMHeadChanged):
		return ErrPRHeadChanged
	case errors.Is(err, ports.ErrSCMRejected):
		return ErrPRRejected
	case errors.Is(err, ports.ErrSCMUnsupported):
		return ErrUnsupported
	default:
		return ErrPRProviderUnavailable
	}
}
