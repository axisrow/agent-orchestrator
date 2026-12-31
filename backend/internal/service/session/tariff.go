package session

import (
	"context"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/tariff"
)

// SpawnTariffSource resolves the effective launch identity and cached observations
// locally, including inherited defaults. Return a zero snapshot if unresolved.
type SpawnTariffSource func(context.Context, ports.SpawnConfig, domain.ProjectRecord) tariff.Snapshot

func (s *Service) admitTariff(ctx context.Context, cfg ports.SpawnConfig, project domain.ProjectRecord) error {
	if s.tariffSource == nil {
		return nil
	}
	snapshot := s.tariffSource(ctx, cfg, project)
	d := snapshot.Evaluate(s.now())
	s.tariffMu.Lock()
	old := s.tariffDenials[snapshot.Scope]
	if d.Reason == "" {
		delete(s.tariffDenials, snapshot.Scope)
		s.tariffMu.Unlock()
		return nil
	}
	if s.tariffDenials == nil {
		s.tariffDenials = make(map[tariff.Scope]tariff.Decision)
	}
	s.tariffDenials[snapshot.Scope] = d
	s.tariffMu.Unlock()
	if old != d && s.logger != nil {
		s.logger.InfoContext(ctx, "spawn admission denied", "provider", snapshot.Scope.Provider, "model", snapshot.Scope.Model, "reason", d.Reason, "nextEligible", d.NextEligible)
	}
	details := map[string]any{"reason": string(d.Reason)}
	if !d.NextEligible.IsZero() {
		details["nextEligible"] = d.NextEligible
	}
	return apierr.Conflict("SPAWN_POLICY_DENIED", "Spawn blocked by plan policy", details)
}
