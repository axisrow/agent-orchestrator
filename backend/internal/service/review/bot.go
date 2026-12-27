package review

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/agentlaunch"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	reviewcore "github.com/aoagents/agent-orchestrator/backend/internal/review"
	botservice "github.com/aoagents/agent-orchestrator/backend/internal/service/reviewbot"
	bot "github.com/aoagents/agent-orchestrator/backend/pkg/reviewbot"
)

type botBinding struct {
	bot   *botservice.Service
	store botservice.Store
}

// AttachBot runs before the HTTP server and automatic coordinator start.
// An invalid opt-in fails closed for this URL instead of using an API key.
func (s *Service) AttachBot(cfg botservice.Config, store botservice.Store, broker bot.Broker, executor botservice.Executor) (*botservice.Service, error) {
	s.independent = &botBinding{store: store}
	b, err := botservice.New(cfg, store, broker, nativeBotReviewer{s}, executor)
	if err != nil {
		return nil, err
	}
	if cfg.Automatic {
		s.engine.SetIndependentAutomaticRepository(cfg.Scope.Repository)
	}
	s.independent.bot = b
	return b, nil
}

// BotStatus reports the opt-in state without exposing connection settings.
func (s *Service) BotStatus(ctx context.Context) (*domain.ReviewBotStatus, error) {
	if s.independent == nil {
		return nil, nil
	}
	if s.independent.bot == nil {
		return &domain.ReviewBotStatus{Repository: bot.PilotRepository}, nil
	}
	return s.independent.bot.Status(ctx)
}

// BotCommand submits an allowed local command for the configured pilot repository.
func (s *Service) BotCommand(ctx context.Context, raw, cmd string) (domain.StandaloneReview, error) {
	var empty domain.StandaloneReview
	ref, err := standaloneRef(raw)
	if err != nil || !strings.HasPrefix(ref.URL, "https://github.com/"+bot.PilotRepository+"/pull/") || s.independent == nil || s.independent.bot == nil {
		return empty, fmt.Errorf("%w: review bot disabled or out of scope", ErrInvalid)
	}
	b := s.independent.bot
	job, err := b.Request(ctx, ref.Number, cmd)
	if err != nil {
		return empty, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	return job, nil
}

// nativeBotReviewer is a publisher-free adapter to the same admission,
// capacity, launch, scoped submit and teardown used by standalone reviews.
// Only the gateway may publish a bot verdict.
type nativeBotReviewer struct{ service *Service }

func nativeBotError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ports.ErrChatAuthRequired):
		return botservice.ErrAuth
	case errors.Is(err, reviewcore.ErrInvalid):
		return botservice.ErrIsolation
	case errors.Is(err, bot.ErrStale), errors.Is(err, bot.ErrEvidence), errors.Is(err, botservice.ErrQuota):
		return err
	default:
		return botservice.ErrRunner
	}
}

func (n nativeBotReviewer) Preflight(ctx context.Context) error {
	q := n.service.standalone
	if q == nil || q.runner == nil || n.service.engine == nil || q.ctx.Err() != nil {
		return botservice.ErrRunner
	}
	if os.Getenv(agentlaunch.StandaloneSandboxEnv) != "bwrap" {
		return botservice.ErrIsolation
	}
	return nativeBotError(q.runner.PreflightStandalone(ctx, q.dir))
}

func (n nativeBotReviewer) Review(ctx context.Context, job *domain.StandaloneReview, input string, save func(context.Context, domain.StandaloneReview) error) error {
	if job.BotScope == "" || job.Run.SessionID != "" || job.Run.AutoInjectReview || job.Run.Harness != domain.ReviewerClaudeCode || save == nil {
		return botservice.ErrRunner
	}
	q := n.service.standalone
	if q == nil || q.runner == nil || n.service.engine == nil {
		return botservice.ErrRunner
	}
	select {
	case q.slots <- struct{}{}:
		defer func() { <-q.slots }()
	case <-ctx.Done():
		return ctx.Err()
	case <-q.ctx.Done():
		return q.ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := q.ctx.Err(); err != nil {
		return err
	}
	if os.Getenv(agentlaunch.StandaloneSandboxEnv) != "bwrap" {
		return botservice.ErrIsolation
	}
	q.mu.Lock()
	if q.active[job.Run.ID] != nil {
		q.mu.Unlock()
		return botservice.ErrConflict
	}
	q.active[job.Run.ID] = &standaloneAttempt{}
	q.mu.Unlock()
	defer func() { q.mu.Lock(); delete(q.active, job.Run.ID); q.mu.Unlock() }()
	return nativeBotError(n.service.awaitStandalone(ctx, job, input, save))
}
