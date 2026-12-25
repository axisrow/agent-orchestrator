package session

import (
	"context"
	"errors"
	"fmt"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// spawnClaimError is a PR claim that failed while a spawn was still a seed row.
// The controller answers it like POST /sessions/{id}/pr/claim.
type spawnClaimError struct{ err error }

func (e spawnClaimError) Error() string { return e.err.Error() }

func (e spawnClaimError) Unwrap() error { return e.err }

// admitSpawnClaim checks a spawn's PR before anything is created, then returns
// the hook that reserves it once the session row exists. The claim transaction
// is the reservation: a second spawn of the same PR loses it there and its
// seed row is removed.
func (s *Service) admitSpawnClaim(ctx context.Context, cfg ports.SpawnConfig, project domain.ProjectRecord) (func(context.Context, domain.SessionRecord) error, error) {
	claim := cfg.Claim
	if cfg.Kind == domain.KindOrchestrator || project.Kind.WithDefault() == domain.ProjectKindScratch {
		return nil, ErrSessionNotClaimable
	}
	if err := project.Config.ValidateCanonicalRepository(project.RepoOriginURL); err != nil {
		return nil, apierr.Invalid("INVALID_PROJECT_CONFIG", err.Error(), nil)
	}
	prURL, _, err := normalizePRRef(claim.PR, firstNonEmpty(project.Config.CanonicalRepoURL, project.RepoOriginURL))
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectPRRepository(ctx, project, prURL); err != nil {
		return nil, err
	}
	if s.scm == nil || s.prClaimer == nil {
		return nil, ErrSCMUnavailable
	}
	claim.URL = prURL
	ownerID, found, err := s.store.PROwner(ctx, prURL)
	if err != nil {
		return nil, err
	}
	if found {
		if err := s.refuseLiveOwner(ctx, prURL, ownerID, claim.NoTakeover); err != nil {
			return nil, err
		}
	}
	return func(ctx context.Context, rec domain.SessionRecord) error {
		res, err := s.claimPR(ctx, rec.ID, rec, project, prURL, ClaimPROptions{AllowTakeover: !claim.NoTakeover})
		var claimed ports.PRClaimedByActiveSessionError
		if errors.As(err, &claimed) {
			return s.refuseLiveOwner(ctx, prURL, claimed.Owner, true)
		}
		if err != nil {
			return spawnClaimError{err}
		}
		claim.TakenOverFrom = res.TakenOverFrom
		claim.DonorTerminated = res.DonorWasTerminated
		return nil
	}, nil
}

// refuseLiveOwner answers the blocker for a PR that session owns, unless the
// owner has ended or the request may take the PR over from it.
func (s *Service) refuseLiveOwner(ctx context.Context, prURL string, ownerID domain.SessionID, noTakeover bool) error {
	owner, ok, err := s.store.GetSession(ctx, ownerID)
	if err != nil {
		return fmt.Errorf("get %s: %w", ownerID, err)
	}
	owner.ID = ownerID
	if !ok {
		return fmt.Errorf("pr owner %s: session %s not found", prURL, ownerID)
	}
	if owner.IsTerminated {
		return nil
	}
	return spawnClaimRefusal(prURL, owner, noTakeover)
}

// spawnClaimRefusal is the visible blocker for a PR a live session owns. An
// implementation owner yields to an allowed takeover; a review-only holder
// never does. The owner is neither messaged nor changed here: its PR review
// feedback keeps arriving through the ordinary review delivery, and routing
// more work to it stays the caller's decision.
func spawnClaimRefusal(prURL string, owner domain.SessionRecord, noTakeover bool) error {
	if !owner.ReviewOnly && !noTakeover {
		return nil
	}
	details := map[string]any{
		"pr":              prURL,
		"ownerSessionId":  string(owner.ID),
		"ownerReviewOnly": owner.ReviewOnly,
		"ownerActivity":   string(owner.Activity.State),
	}
	held := fmt.Sprintf("PR %s is held by active session %s (%s); nothing was spawned. ", prURL, owner.ID, owner.Activity.State)
	if owner.ReviewOnly {
		details["route"] = "role-conflict"
		return apierr.Conflict("SPAWN_PR_ROLE_CONFLICT", held+"That session is review-only and cannot implement changes. This spawn did not raise its permissions, start another worker or take the PR over; assign an implementation owner explicitly.", details)
	}
	route, next := "deliver", fmt.Sprintf("Send the work there with `ao send --session %s`; AO already delivers its PR review feedback to it.", owner.ID)
	switch {
	case owner.Activity.State == domain.ActivityActive:
		route, next = "queue", "It is busy: queue the work instead of starting a second worker."
	case owner.Activity.State.NeedsInput():
		route, next = "unblock", "It is waiting for the user; answer it in the AO app before sending more work."
	case owner.Activity.State == domain.ActivityExited:
		route, next = "resume", fmt.Sprintf("Resume it with `ao session respawn %s` instead of starting a second executor.", owner.ID)
	}
	details["route"] = route
	return apierr.Conflict("SPAWN_PR_ALREADY_OWNED", held+next, details)
}
