package session

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/observe/trackerintake"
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
	return spawnClaimRefusal("SPAWN_PR_ALREADY_OWNED", "SPAWN_PR_ROLE_CONFLICT", "pr", prURL, owner, noTakeover)
}

// admitSpawnIssue refuses a development spawn whose issue a live development
// session of the project already holds, before anything is created. Only two
// development sessions of one issue are a duplicate: reviewer, QA and
// orchestrator scopes are intentionally independent of development and of
// each other, so their sessions never block this admission. The caller holds
// the per-issue admission lock, so the check and the seed row's issue id
// commit atomically within the daemon: a racing spawn of the same issue
// always finds the winner's row and is refused before it creates anything.
// Durable per-issue reservations across daemon restarts stay with the
// session row.
func (s *Service) admitSpawnIssue(ctx context.Context, cfg ports.SpawnConfig, project domain.ProjectRecord) error {
	if _, ok := s.issueAdmissionLockKey(cfg, project); !ok {
		return nil
	}
	raw := string(cfg.IssueID)
	key := s.issueKey(raw, project, cfg.TrackerProvider)
	sessions, err := s.store.ListSessions(ctx, domain.ProjectID(project.ID))
	if err != nil {
		return fmt.Errorf("list sessions: %w", err)
	}
	for _, sess := range sessions {
		if sess.IsTerminated || sess.IssueID == "" || !s.sameIssue(string(sess.IssueID), raw, key, project, cfg.TrackerProvider) {
			continue
		}
		if !issueAdmissionGuardsDevelopment(sess) {
			continue
		}
		display := key
		if display == "" {
			display = raw
		}
		return spawnClaimRefusal("SPAWN_ISSUE_ALREADY_OWNED", "SPAWN_ISSUE_ROLE_CONFLICT", "issue", display, sess, true)
	}
	return nil
}

// developmentSpawnScope reports whether a spawn is development work: the only
// scope that can be a duplicate of another development session on one issue.
func developmentSpawnScope(cfg ports.SpawnConfig) bool {
	return cfg.Kind != domain.KindOrchestrator && !cfg.ReviewOnly && cfg.TaskRole.WithDefault() == domain.TaskRoleImplementation
}

// refuseAmbiguousIssueScope rejects a QA task that is not review-only yet
// claims an issue. TaskRole travels with the task and is not persisted, so
// such a session row cannot be told from development ownership later and
// would falsely refuse authorized development after a restart; in the
// existing role model QA tasks are review-only sessions (the QA launcher's
// shape), and their issue stays on the row without blocking development.
// The issue id itself is never stripped: prompt identity, AO_ISSUE_ID and the
// row marker are preserved for every admitted scope.
func refuseAmbiguousIssueScope(cfg ports.SpawnConfig) error {
	if cfg.IssueID == "" || cfg.ReviewOnly || cfg.Kind == domain.KindOrchestrator || cfg.TaskRole.WithDefault() != domain.TaskRoleQA {
		return nil
	}
	return apierr.Invalid("SPAWN_ISSUE_QA_SCOPE_UNSUPPORTED", "a qa task that is not review-only cannot hold an issue: set reviewOnly for acceptance work, or drop the issueId", map[string]any{"taskRole": string(domain.TaskRoleQA)})
}

// issueAdmissionGuardsDevelopment reports whether a session counts as
// development work on an issue for duplicate admission. ReviewOnly sessions
// (reviewer and QA passes) and orchestrators carry intentionally independent
// scopes; ports.SpawnConfig.TaskRole travels with the task and is not
// persisted, so the session row can only show review-only.
func issueAdmissionGuardsDevelopment(sess domain.SessionRecord) bool {
	return !sess.ReviewOnly && sess.Kind != domain.KindOrchestrator
}

// issueAdmissionLockKey reports the per-issue lock key for an issue-only
// development spawn, or false when the spawn takes no issue admission lock: a
// claim spawn is the PR admission's business, reviewer and QA scopes are
// independent, and orchestrators, scratch projects and standalone sessions
// have their own guards.
func (s *Service) issueAdmissionLockKey(cfg ports.SpawnConfig, project domain.ProjectRecord) (string, bool) {
	if cfg.IssueID == "" || cfg.Claim != nil || project.ID == "" || s.store == nil ||
		cfg.Kind == domain.KindOrchestrator || project.Kind.WithDefault() == domain.ProjectKindScratch ||
		!developmentSpawnScope(cfg) {
		return "", false
	}
	key := s.issueKey(string(cfg.IssueID), project, cfg.TrackerProvider)
	if key == "" {
		key = string(cfg.IssueID)
	}
	return "issue:" + key, true
}

// lockIssueAdmission serializes spawns of one issue, the way
// lockOrchestratorProject serializes orchestrators of one project.
func (s *Service) lockIssueAdmission(key string) func() {
	s.issueLocksMu.Lock()
	if s.issueLocks == nil {
		s.issueLocks = make(map[string]*sync.Mutex)
	}
	mu := s.issueLocks[key]
	if mu == nil {
		mu = &sync.Mutex{}
		s.issueLocks[key] = mu
	}
	s.issueLocksMu.Unlock()

	mu.Lock()
	return mu.Unlock
}

// sameIssue matches a stored issue id against a spawn's issue. Each side is
// canonicalized through the tracker pipeline as the durable issue id, so a
// bare number, an owner/repo#N ref, a URL and the canonical form of one issue
// all match; an unparseable ref matches only itself.
func (s *Service) sameIssue(stored, raw, key string, project domain.ProjectRecord, provider domain.TrackerProvider) bool {
	if stored == raw {
		return true
	}
	return key != "" && s.issueKey(stored, project, provider) == key
}

func (s *Service) issueKey(ref string, project domain.ProjectRecord, provider domain.TrackerProvider) string {
	if id, ok := storedTrackerID(ref); ok {
		return string(trackerintake.CanonicalIssueID(id))
	}
	id, ok := s.trackerIDForIssue(ports.SpawnConfig{IssueID: domain.IssueID(ref), TrackerProvider: provider}, project)
	if !ok {
		return ""
	}
	return string(trackerintake.CanonicalIssueID(id))
}

// storedTrackerID reads back the canonical form CanonicalIssueID persists in
// sessions.issue_id ("provider:native" or "provider:native@host"). It runs
// before the ref parser, which would otherwise read the provider prefix as an
// owner in an owner/repo ref.
func storedTrackerID(ref string) (domain.TrackerID, bool) {
	provider, rest, ok := strings.Cut(ref, ":")
	if !ok {
		return domain.TrackerID{}, false
	}
	switch domain.TrackerProvider(provider) {
	case domain.TrackerProviderGitHub, domain.TrackerProviderGitLab:
	default:
		return domain.TrackerID{}, false
	}
	native, host, _ := strings.Cut(rest, "@")
	if native == "" {
		return domain.TrackerID{}, false
	}
	return domain.TrackerID{Provider: domain.TrackerProvider(provider), Native: native, Host: host}, true
}

// spawnClaimRefusal is the visible blocker for work a live session owns (a PR
// or, from admitSpawnIssue, an issue). An implementation owner yields to an
// allowed takeover; a review-only holder never does. The owner is neither
// messaged nor changed here: its review feedback keeps arriving through the
// ordinary delivery, and routing more work to it stays the caller's decision.
func spawnClaimRefusal(alreadyOwned, roleConflict, detailKey, resource string, owner domain.SessionRecord, noTakeover bool) error {
	if !owner.ReviewOnly && !noTakeover {
		return nil
	}
	details := map[string]any{
		detailKey:         resource,
		"ownerSessionId":  string(owner.ID),
		"ownerReviewOnly": owner.ReviewOnly,
		"ownerActivity":   string(owner.Activity.State),
	}
	held := fmt.Sprintf("%s is held by active session %s (%s); nothing was spawned. ", resource, owner.ID, owner.Activity.State)
	if owner.ReviewOnly {
		details["route"] = "role-conflict"
		return apierr.Conflict(roleConflict, held+"That session is review-only and cannot implement changes. This spawn did not raise its permissions, start another worker or take the work over; assign an implementation owner explicitly.", details)
	}
	route, next := "deliver", fmt.Sprintf("Send the work there with `ao send --session %s`; AO already delivers its review feedback to it.", owner.ID)
	switch {
	case owner.Activity.State == domain.ActivityActive:
		route, next = "queue", "It is busy: queue the work instead of starting a second worker."
	case owner.Activity.State.NeedsInput():
		route, next = "unblock", "It is waiting for the user; answer it in the AO app before sending more work."
	case owner.Activity.State == domain.ActivityExited:
		route, next = "resume", fmt.Sprintf("Resume it with `ao session respawn %s` instead of starting a second executor.", owner.ID)
	}
	details["route"] = route
	return apierr.Conflict(alreadyOwned, held+next, details)
}
