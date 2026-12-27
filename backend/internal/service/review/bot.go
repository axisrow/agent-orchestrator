package review

import (
	"context"
	"fmt"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	botservice "github.com/aoagents/agent-orchestrator/backend/internal/service/reviewbot"
	bot "github.com/aoagents/agent-orchestrator/backend/pkg/reviewbot"
)

type botBinding struct {
	bot   *botservice.Service
	store botservice.Store
}

// AttachBot runs before the HTTP server and automatic coordinator start.
// An invalid opt-in fails closed for this URL instead of using an API key.
func (s *Service) AttachBot(cfg botservice.Config, store botservice.Store, broker bot.Broker, native botservice.Native, executor botservice.Executor) (*botservice.Service, error) {
	s.independent = &botBinding{store: store}
	native.Engine = s.engine
	b, err := botservice.New(cfg, store, broker, native, executor)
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
