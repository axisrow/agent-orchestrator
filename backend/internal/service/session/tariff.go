package session

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/tariff"
)

// SpawnTariffSource resolves a launch from local observations. A nonempty
// session ID requires the existing binding. A zero snapshot denies admission.
type SpawnTariffSource func(context.Context, domain.SessionID, ports.SpawnConfig, domain.ProjectRecord) tariff.Snapshot

type denialKey struct {
	Operation string
	SessionID domain.SessionID
	ProjectID domain.ProjectID
}

type denialState struct {
	Version string
	Scope   tariff.Scope
	tariff.Decision
	QuotaAvailable  bool
	QuotaValidUntil time.Time
}

func (s *Service) admitRelaunch(ctx context.Context, op string, id domain.SessionID) error {
	if s.tariffSource == nil {
		return nil
	}
	rec, err := s.GetRecord(ctx, id)
	if err != nil {
		return err
	}
	var project domain.ProjectRecord
	if rec.ProjectID != "" {
		project, err = s.requireProject(ctx, rec.ProjectID)
		if err != nil {
			return err
		}
	}
	cfg := ports.SpawnConfig{ProjectID: rec.ProjectID, Kind: rec.Kind, Harness: rec.Harness, AgentConfig: ports.AgentConfig{Model: rec.Metadata.Model}}
	return s.admitTariff(ctx, op, id, cfg, project)
}

func (s *Service) admitTariff(ctx context.Context, op string, id domain.SessionID, cfg ports.SpawnConfig, project domain.ProjectRecord) error {
	if s.tariffSource == nil {
		return nil
	}
	snapshot := s.tariffSource(ctx, id, cfg, project)
	now := s.now()
	d := snapshot.Evaluate(now)
	key := denialKey{op, id, cfg.ProjectID}
	s.tariffMu.Lock()
	defer s.tariffMu.Unlock()
	if d.Reason == "" {
		delete(s.tariffDenials, key)
		return nil
	}
	details := map[string]any{"reason": string(d.Reason)}
	if !d.NextEligible.IsZero() {
		details["nextEligible"] = d.NextEligible
	}
	state := denialState{snapshot.Version, snapshot.Scope, d, snapshot.QuotaAvailable, snapshot.QuotaValidUntil}
	if s.tariffDenials[key] != state {
		if s.logger != nil {
			s.logger.InfoContext(ctx, op+" admission denied", "provider", snapshot.Scope.Provider, "model", snapshot.Scope.Model, "reason", d.Reason, "nextEligible", d.NextEligible)
		}
		if err := s.recordDenial(now, key, state); err != nil {
			details["recordFailed"] = true
			if s.logger != nil {
				s.logger.ErrorContext(ctx, "record tariff denial", "error", err)
			}
		} else {
			if s.tariffDenials == nil {
				s.tariffDenials = make(map[denialKey]denialState)
			}
			s.tariffDenials[key] = state
		}
	}
	return apierr.Conflict("SPAWN_POLICY_DENIED", "Launch blocked by plan policy", details)
}

func (s *Service) recordDenial(now time.Time, key denialKey, state denialState) error {
	if s.dataDir == "" {
		return nil
	}
	f, err := os.OpenFile(filepath.Join(s.dataDir, "tariff-denials.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if err := json.NewEncoder(f).Encode(struct {
		At time.Time
		denialKey
		denialState
	}{now.UTC(), key, state}); err != nil {
		return err
	}
	return f.Sync()
}
