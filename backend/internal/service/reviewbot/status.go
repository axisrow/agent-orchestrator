package reviewbot

import (
	"context"
	"errors"
	"sort"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	bot "github.com/aoagents/agent-orchestrator/backend/pkg/reviewbot"
)

func sanitizedError(err error) error {
	if errors.Is(err, ErrFull) {
		return ErrFull
	}
	return errors.New(reason(err))
}

// Status reports active policy and paused pull requests for the local UI.
func (s *Service) Status(ctx context.Context) (*domain.ReviewBotStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.load(ctx)
	if err != nil {
		return nil, err
	}
	out := &domain.ReviewBotStatus{Enabled: true, Repository: s.cfg.Scope.Repository, Automatic: s.cfg.Automatic, Publish: s.cfg.Publish}
	for n, c := range st.Controls {
		if c.Paused {
			out.Paused = append(out.Paused, s.cfg.Scope.URL(n))
		}
	}
	sort.Strings(out.Paused)
	return out, nil
}

// Request checks the current target before applying a local queue command.
func (s *Service) Request(ctx context.Context, n int, cmd string) (domain.StandaloneReview, error) {
	var empty domain.StandaloneReview
	if n < 1 || cmd == "" {
		return empty, bot.ErrDenied
	}
	t, err := s.current(ctx, n)
	if err != nil {
		return empty, sanitizedError(err)
	}
	if !t.Eligible() && cmd != bot.Pause && cmd != bot.Resume && cmd != "cancel" {
		return empty, bot.ErrStale
	}
	// Reconciliation and duplicate commands need no model access. Probe only
	// new local requests, outside the queue mutex. RunStandalone checks again.
	if cmd == bot.Review || cmd == bot.Full {
		s.mu.Lock()
		st, loadErr := s.load(ctx)
		s.mu.Unlock()
		if loadErr != nil {
			return empty, bot.ErrUnavailable
		}
		fresh := true
		for _, j := range st.Jobs {
			if j.Run.PRURL == s.cfg.Scope.URL(n) && j.Run.TargetSHA == t.Head && j.BaseSHA == t.Base {
				fresh = j.BotScope == s.cfg.Scope.Key() && j.Run.Verdict == domain.VerdictNone && j.Phase != "running" && j.Phase != "queued" && st.Meta[j.Run.ID].Submitted == nil
				break
			}
		}
		if fresh {
			if err := s.engine.Preflight(ctx); err != nil {
				return empty, sanitizedError(err)
			}
		}
	}
	if err = s.accept(ctx, bot.Event{Action: "local", Number: n, Command: cmd}, t); err != nil {
		return empty, sanitizedError(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.load(ctx)
	if err != nil {
		return empty, bot.ErrUnavailable
	}
	for _, j := range st.Jobs {
		if j.BotScope == s.cfg.Scope.Key() && j.Run.PRURL == s.cfg.Scope.URL(n) && j.Run.TargetSHA == t.Head && j.BaseSHA == t.Base {
			return j, nil
		}
	}
	if cmd == bot.Pause || cmd == bot.Resume || cmd == "cancel" {
		return empty, nil
	}
	return empty, bot.ErrStale
}
