package session

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	sessionmanager "github.com/aoagents/agent-orchestrator/backend/internal/session_manager"
	"github.com/aoagents/agent-orchestrator/backend/internal/tariff"
)

// FileTariff reads a single enabled scope on every attempt so quota updates
// and expiry apply without a restart. No implicit default or account switch.
func FileTariff(dir string, accounts ports.AgentAccountStore) SpawnTariffSource {
	return func(ctx context.Context, id domain.SessionID, cfg ports.SpawnConfig, project domain.ProjectRecord) tariff.Snapshot {
		var p struct {
			Version                                    string
			Scope                                      tariff.Scope
			Zone                                       string
			StartMinute, EndMinute                     *int
			EffectiveFrom, EffectiveUntil, PlanExpires time.Time
			QuotaAvailable                             bool
			QuotaValidUntil                            time.Time
		}
		f, err := os.Open(filepath.Join(dir, "tariff.json"))
		if err != nil {
			return tariff.Snapshot{}
		}
		defer func() { _ = f.Close() }()
		dec := json.NewDecoder(f)
		dec.DisallowUnknownFields()
		if dec.Decode(&p) != nil || dec.Decode(new(any)) != io.EOF || p.Version == "" || p.Zone == "" || p.StartMinute == nil || p.EndMinute == nil {
			return tariff.Snapshot{}
		}
		zone, err := time.LoadLocation(p.Zone)
		if err != nil {
			return tariff.Snapshot{}
		}
		provider, ok := domain.AgentAccountProviderFor(cfg.Harness)
		if !ok || string(provider) != p.Scope.Provider || cfg.AgentConfig.Model != p.Scope.Model {
			return tariff.Snapshot{}
		}
		// A gateway may bill an unrelated account, even with the same model.
		if cfg.Harness == domain.HarnessClaudeCode && sessionmanager.RoleProviderPin(cfg.Kind, project.Config) != domain.ProviderDirect {
			return tariff.Snapshot{}
		}
		account := cfg.AgentAccountID
		if id != "" {
			var bound bool
			account, bound, err = accounts.GetSessionAgentAccount(ctx, id, provider)
			if err != nil || !bound {
				return tariff.Snapshot{}
			}
		}
		if account == "" || account != p.Scope.Account {
			return tariff.Snapshot{}
		}
		if account != domain.DeviceAgentAccountID(provider) {
			saved, err := accounts.ListAgentAccounts(ctx)
			if err != nil {
				return tariff.Snapshot{}
			}
			found := false
			for _, a := range saved {
				if a.Provider == provider && a.ID == account && (a.Plan == "" || a.Plan == p.Scope.Plan) {
					found = true
					break
				}
			}
			if !found {
				return tariff.Snapshot{}
			}
		}
		return tariff.Snapshot{
			Version: p.Version, Scope: p.Scope, PlanExpires: p.PlanExpires,
			QuotaAvailable: p.QuotaAvailable, QuotaValidUntil: p.QuotaValidUntil,
			Windows: map[tariff.Scope]tariff.Window{p.Scope: {
				Zone: zone, StartMinute: *p.StartMinute, EndMinute: *p.EndMinute,
				EffectiveFrom: p.EffectiveFrom, EffectiveUntil: p.EffectiveUntil,
			}},
		}
	}
}
