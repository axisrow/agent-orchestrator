package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

type quotaLister struct {
	sessions []domain.SessionRecord
	accounts map[domain.SessionID]string
	err      error
}

func (l quotaLister) ListAllSessions(context.Context) ([]domain.SessionRecord, error) {
	return l.sessions, l.err
}
func (l quotaLister) GetSessionQuotaAccount(_ context.Context, id domain.SessionID, _ domain.AgentAccountProvider, _ time.Time) (string, bool, error) {
	account, bound := l.accounts[id]
	return account, bound, nil
}

func TestSiblingQuotaEvidenceFailsClosed(t *testing.T) {
	now := time.Now().UTC()
	base, reset := now.Add(-3*time.Hour), now.Add(-time.Hour)
	observation := func(id domain.SessionID, account string, served bool, at time.Time, state domain.ActivityState) domain.SessionRecord {
		rec := domain.SessionRecord{ID: id, ProjectID: "project", Harness: domain.HarnessClaudeCode, Activity: domain.Activity{State: state, LastActivityAt: at}}
		rec.Metadata.RuntimeLaunchID = "launch-" + string(id)
		rec.Metadata.ProviderBaseURL = "https://gw.example"
		rec.Metadata.ProviderModel = "model"
		encoded, _ := json.Marshal(subagentActivityFacts{LaunchID: rec.Metadata.RuntimeLaunchID, QuotaObservation: &quotaObservation{AccountID: account, LaunchID: rec.Metadata.RuntimeLaunchID, At: at, Served: served}})
		rec.Metadata.ClaudeActivityFacts = string(encoded)
		return rec
	}
	stopped := observation("a", "account-a", false, base, domain.ActivityWaitingInput)
	stopped.Metadata.TurnFailure = &domain.TurnFailure{At: base, Reason: domain.TurnRefusalUsageLimit, ResetAt: &reset}
	good := observation("b", "account-a", true, now.Add(-time.Minute), domain.ActivityIdle)
	for _, tc := range []struct {
		name    string
		sibling domain.SessionRecord
		bound   string
		listErr error
		want    ports.QuotaState
	}{
		{"same explicit account successful fresh stop", good, "account-a", nil, ports.QuotaStateAvailable},
		{"prompt only", observation("b", "account-a", false, now.Add(-time.Minute), domain.ActivityActive), "account-a", nil, ports.QuotaStateUnknown},
		{"old successful stop", observation("b", "account-a", true, now.Add(-20*time.Minute), domain.ActivityIdle), "account-a", nil, ports.QuotaStateUnknown},
		{"before reset", observation("b", "account-a", true, reset.Add(-time.Minute), domain.ActivityIdle), "account-a", nil, ports.QuotaStateUnknown},
		{"same gateway different account", observation("b", "account-b", true, now.Add(-time.Minute), domain.ActivityIdle), "account-b", nil, ports.QuotaStateUnknown},
		{"binding changed", good, "account-b", nil, ports.QuotaStateUnknown},
		{"unbound no default fallback", good, "", nil, ports.QuotaStateUnknown},
		{"store unreadable", good, "account-a", errors.New("database locked"), ports.QuotaStateUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			accounts := map[domain.SessionID]string{"a": "account-a"}
			if tc.bound != "" {
				accounts["b"] = tc.bound
			}
			v := NewSiblingQuotaEvidence(quotaLister{sessions: []domain.SessionRecord{tc.sibling}, accounts: accounts, err: tc.listErr}, func() time.Time { return now })
			if got := v.VerifyQuota(ctx, stopped); got != tc.want {
				t.Fatalf("VerifyQuota=%s want %s", got, tc.want)
			}
		})
	}
	for _, mutate := range []func(*domain.SessionRecord){func(s *domain.SessionRecord) { s.Metadata.ProviderBaseURL = "" }, func(s *domain.SessionRecord) { s.Metadata.RuntimeLaunchID = "new-launch" }, func(s *domain.SessionRecord) { s.Metadata.ClaudeActivityFacts = "" }} {
		noIdentity := stopped
		mutate(&noIdentity)
		v := NewSiblingQuotaEvidence(quotaLister{sessions: []domain.SessionRecord{good}, accounts: map[domain.SessionID]string{"a": "account-a", "b": "account-a"}}, func() time.Time { return now })
		if got := v.VerifyQuota(ctx, noIdentity); got != ports.QuotaStateUnknown {
			t.Fatalf("unverified launch=%s", got)
		}
	}
}
