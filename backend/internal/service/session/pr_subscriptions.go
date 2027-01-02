package session

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
)

// prSubscriptionStore is the optional store capability behind PR watches.
type prSubscriptionStore interface {
	CreatePRSubscription(ctx context.Context, sub domain.PRSubscription) (domain.PRSubscription, error)
	GetPRSubscription(ctx context.Context, id string) (domain.PRSubscription, bool, error)
	ListPRSubscriptionsBySession(ctx context.Context, sessionID domain.SessionID) ([]domain.PRSubscription, error)
	ListActivePRSubscriptions(ctx context.Context) ([]domain.PRSubscription, error)
	ClosePRSubscription(ctx context.Context, id string, status domain.PRSubscriptionStatus, firedEvent domain.PRSubscriptionEvent, firedSummary string, at time.Time) (bool, error)
}

// SetBackgroundCIEnabled wires the Background CI setting that gates new watches.
func (s *Service) SetBackgroundCIEnabled(enabled func(context.Context) bool) {
	s.backgroundCI = enabled
}

// CreatePRSubscriptionInput is a request to watch a PR; an empty PR means the
// session's own.
type CreatePRSubscriptionInput struct {
	PR      string
	Events  []domain.PRSubscriptionEvent
	Note    string
	HeadSHA string
}

// CreatePRSubscriptionResult is the new watch with the PR's state when it was created.
type CreatePRSubscriptionResult struct {
	Subscription   domain.PRSubscription
	CurrentCI      domain.CIState
	CurrentReview  domain.ReviewDecision
	CurrentHeadSHA string
}

// CreatePRSubscription starts a one-shot exact-head watch, refusing while
// Background CI is off: a machine that never opted in keeps today's behavior.
func (s *Service) CreatePRSubscription(ctx context.Context, id domain.SessionID, in CreatePRSubscriptionInput) (CreatePRSubscriptionResult, error) {
	if s.backgroundCI == nil || !s.backgroundCI(ctx) {
		return CreatePRSubscriptionResult{}, apierr.Conflict("BACKGROUND_CI_DISABLED", "Background CI is disabled on this machine. Keep waiting in the foreground if a result is required.", nil)
	}
	subStore, ok := s.store.(prSubscriptionStore)
	if !ok {
		return CreatePRSubscriptionResult{}, apierr.Internal("PR_SUBSCRIPTIONS_UNAVAILABLE", "PR subscriptions are not available")
	}
	rec, found, err := s.store.GetSession(ctx, id)
	if err != nil {
		return CreatePRSubscriptionResult{}, fmt.Errorf("get %s: %w", id, err)
	}
	if !found {
		return CreatePRSubscriptionResult{}, apierr.NotFound("SESSION_NOT_FOUND", "Unknown session")
	}
	if rec.IsTerminated {
		return CreatePRSubscriptionResult{}, apierr.Conflict("SESSION_TERMINATED", "Session is terminated", nil)
	}

	events, err := domain.NormalizePRSubscriptionEvents(in.Events)
	if err != nil {
		return CreatePRSubscriptionResult{}, apierr.Invalid("INVALID_PR_SUBSCRIPTION", "A valid CI event or review_decided (alone) is required", nil)
	}
	note := strings.TrimSpace(in.Note)
	if utf8.RuneCountInString(note) > domain.MaxPRSubscriptionNoteChars {
		return CreatePRSubscriptionResult{}, apierr.Invalid("INVALID_PR_SUBSCRIPTION", fmt.Sprintf("Note must be %d characters or fewer", domain.MaxPRSubscriptionNoteChars), nil)
	}

	pr, err := s.resolvePRForSubscription(ctx, rec, strings.TrimSpace(in.PR))
	if err != nil {
		return CreatePRSubscriptionResult{}, err
	}

	expectedHeadSHA := strings.ToLower(strings.TrimSpace(in.HeadSHA))
	if expectedHeadSHA != "" {
		if _, err := hex.DecodeString(expectedHeadSHA); err != nil || (len(expectedHeadSHA) != 40 && len(expectedHeadSHA) != 64) {
			return CreatePRSubscriptionResult{}, apierr.Invalid("INVALID_PR_SUBSCRIPTION", "headSha must be a full hexadecimal commit SHA", nil)
		}
	} else {
		expectedHeadSHA = strings.ToLower(strings.TrimSpace(pr.HeadSHA))
	}
	if expectedHeadSHA == "" {
		// A watch with no head can never evaluate: the observation compare has
		// nothing to match, so it would silently hold one of the session's
		// slots forever. The PR row has not been enriched yet; a later create
		// after the observer's first read will know the head.
		return CreatePRSubscriptionResult{}, apierr.Invalid("PR_HEAD_UNKNOWN", "The PR's head commit is not known yet. Refresh the PR and try again, or pass headSha.", nil)
	}

	if events[0] == domain.PREventReviewDecided {
		currentHead := strings.ToLower(strings.TrimSpace(pr.HeadSHA))
		if pr.SessionID != id || pr.Merged || pr.Closed || currentHead != expectedHeadSHA || !fullReviewWatchHead(currentHead) {
			return CreatePRSubscriptionResult{}, apierr.Invalid("REVIEW_WATCH_TARGET", "A review watch requires this session\x27s open PR and its known current full head SHA.", nil)
		}
	}

	sub := domain.PRSubscription{
		ID:        "sub_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12],
		SessionID: id,
		PRURL:     pr.URL,
		PRNumber:  pr.Number,
		Events:    events,
		Note:      note,
		HeadSHA:   expectedHeadSHA,
		Status:    domain.PRSubscriptionActive,
		CreatedAt: s.clock().UTC(),
	}
	created, err := subStore.CreatePRSubscription(ctx, sub)
	if errors.Is(err, domain.ErrPRSubscriptionLimitReached) {
		return CreatePRSubscriptionResult{}, apierr.Conflict("PR_SUBSCRIPTION_LIMIT_REACHED", fmt.Sprintf("Too many active PR subscriptions (limit %d). Cancel unused watches first.", domain.MaxActivePRSubscriptions), nil)
	}
	if err != nil {
		return CreatePRSubscriptionResult{}, err
	}
	return CreatePRSubscriptionResult{
		Subscription:   created,
		CurrentCI:      pr.CI,
		CurrentReview:  pr.Review,
		CurrentHeadSHA: pr.HeadSHA,
	}, nil
}

func fullReviewWatchHead(head string) bool {
	_, err := hex.DecodeString(head)
	return err == nil && strings.Trim(head, "0") != "" && (len(head) == 40 || len(head) == 64)
}

// ListPRSubscriptions returns the session's watches, even while Background CI is off.
func (s *Service) ListPRSubscriptions(ctx context.Context, id domain.SessionID) ([]domain.PRSubscription, error) {
	subStore, ok := s.store.(prSubscriptionStore)
	if !ok {
		return nil, apierr.Internal("PR_SUBSCRIPTIONS_UNAVAILABLE", "PR subscriptions are not available")
	}
	if _, found, err := s.store.GetSession(ctx, id); err != nil {
		return nil, fmt.Errorf("get %s: %w", id, err)
	} else if !found {
		return nil, apierr.NotFound("SESSION_NOT_FOUND", "Unknown session")
	}
	return subStore.ListPRSubscriptionsBySession(ctx, id)
}

// CancelPRSubscription cancels an open watch owned by the session and returns
// a closed one unchanged.
func (s *Service) CancelPRSubscription(ctx context.Context, id domain.SessionID, subscriptionID string) (domain.PRSubscription, error) {
	subStore, ok := s.store.(prSubscriptionStore)
	if !ok {
		return domain.PRSubscription{}, apierr.Internal("PR_SUBSCRIPTIONS_UNAVAILABLE", "PR subscriptions are not available")
	}
	if _, found, err := s.store.GetSession(ctx, id); err != nil {
		return domain.PRSubscription{}, fmt.Errorf("get %s: %w", id, err)
	} else if !found {
		return domain.PRSubscription{}, apierr.NotFound("SESSION_NOT_FOUND", "Unknown session")
	}
	subscriptionID = strings.TrimSpace(subscriptionID)
	sub, found, err := subStore.GetPRSubscription(ctx, subscriptionID)
	if err != nil {
		return domain.PRSubscription{}, err
	}
	if !found || sub.SessionID != id {
		return domain.PRSubscription{}, apierr.NotFound("PR_SUBSCRIPTION_NOT_FOUND", "Unknown PR subscription")
	}
	if sub.Status != domain.PRSubscriptionActive {
		return sub, nil
	}
	now := s.clock().UTC()
	if _, err := subStore.ClosePRSubscription(ctx, sub.ID, domain.PRSubscriptionCanceled, "", "", now); err != nil {
		return domain.PRSubscription{}, err
	}
	updated, found, err := subStore.GetPRSubscription(ctx, sub.ID)
	if err != nil {
		return domain.PRSubscription{}, err
	}
	if !found {
		sub.Status = domain.PRSubscriptionCanceled
		sub.ClosedAt = now
		return sub, nil
	}
	return updated, nil
}

// resolvePRForSubscription finds the PR a watch should track: by default the
// session's own single open PR, otherwise a tracked PR by URL or #number.
func (s *Service) resolvePRForSubscription(ctx context.Context, rec domain.SessionRecord, ref string) (domain.PullRequest, error) {
	ownPRs, err := s.store.ListPRsBySession(ctx, rec.ID)
	if err != nil {
		return domain.PullRequest{}, fmt.Errorf("list PRs for %s: %w", rec.ID, err)
	}
	if ref == "" {
		var open []domain.PullRequest
		for _, pr := range ownPRs {
			if !pr.Merged && !pr.Closed {
				open = append(open, pr)
			}
		}
		if len(open) == 1 {
			return open[0], nil
		}
		if len(open) == 0 {
			return domain.PullRequest{}, apierr.Invalid("PR_REQUIRED", "No open tracked PR on this session. Attach it with pr_claim (or ao session claim-pr) first, or pass pr.", nil)
		}
		nums := make([]string, len(open))
		for i, pr := range open {
			nums[i] = "#" + strconv.Itoa(pr.Number)
		}
		return domain.PullRequest{}, apierr.Invalid("PR_AMBIGUOUS", "Multiple open PRs on this session ("+strings.Join(nums, ", ")+"). Pass pr to choose one.", nil)
	}

	rawNum := strings.TrimPrefix(ref, "#")
	num, numErr := strconv.Atoi(rawNum)
	for _, pr := range ownPRs {
		if pr.URL == ref || (pr.HTMLURL != "" && pr.HTMLURL == ref) || (numErr == nil && num > 0 && pr.Number == num) {
			return pr, nil
		}
	}

	if pr, found, err := s.store.GetPR(ctx, ref); err != nil {
		return domain.PullRequest{}, err
	} else if found {
		return pr, nil
	}

	var origin string
	if project, ok, err := s.store.GetProject(ctx, string(rec.ProjectID)); err == nil && ok {
		origin = firstNonEmpty(project.Config.CanonicalRepoURL, project.RepoOriginURL)
	}
	if normalizedURL, _, err := normalizePRRef(ref, origin); err == nil {
		if pr, found, err := s.store.GetPR(ctx, normalizedURL); err != nil {
			return domain.PullRequest{}, err
		} else if found {
			return pr, nil
		}
	}

	return domain.PullRequest{}, apierr.NotFound("PR_NOT_TRACKED", "Pull request is not tracked by Orchestrator yet. If this is your PR, attach it with pr_claim (or ao session claim-pr) first.")
}
