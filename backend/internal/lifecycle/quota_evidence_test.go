package lifecycle

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

type quotaLister struct {
	sessions []domain.SessionRecord
	err      error
}

func (l quotaLister) ListAllSessions(context.Context) ([]domain.SessionRecord, error) {
	return l.sessions, l.err
}

// The verifier answers Available only for a sibling on the same gateway with
// a served request after this session's reset. Everything else is Unknown,
// which never resumes a turn.
func TestSiblingQuotaEvidenceFailsClosed(t *testing.T) {
	now := time.Now().UTC()
	base := now.Add(-3 * time.Hour)
	reset := now.Add(-time.Hour)
	stopped := domain.SessionRecord{ID: "a", Activity: domain.Activity{State: domain.ActivityWaitingInput, LastActivityAt: base}}
	stopped.Metadata.ProviderBaseURL = "https://gw.example"
	stopped.Metadata.TurnFailure = &domain.TurnFailure{At: base, Reason: domain.TurnRefusalUsageLimit, ResetAt: &reset}
	sibling := func(state domain.ActivityState, at time.Time, refusal string) domain.SessionRecord {
		s := domain.SessionRecord{ID: "b", Activity: domain.Activity{State: state, LastActivityAt: at}}
		s.Metadata.ProviderBaseURL = "https://gw.example"
		if refusal != "" {
			s.Metadata.TurnFailure = &domain.TurnFailure{At: at, Reason: refusal}
		}
		return s
	}
	for _, tc := range []struct {
		name     string
		self     domain.SessionRecord
		siblings []domain.SessionRecord
		listErr  error
		want     ports.QuotaState
	}{
		{"sibling turn in progress after the reset", stopped, []domain.SessionRecord{sibling(domain.ActivityActive, now.Add(-time.Minute), "")}, nil, ports.QuotaStateAvailable},
		{"sibling ended a clean turn after the reset", stopped, []domain.SessionRecord{sibling(domain.ActivityIdle, reset.Add(time.Minute), "")}, nil, ports.QuotaStateAvailable},
		{"sibling itself quota-stopped", stopped, []domain.SessionRecord{sibling(domain.ActivityWaitingInput, now, domain.TurnRefusalUsageLimit)}, nil, ports.QuotaStateUnknown},
		{"sibling served before the reset", stopped, []domain.SessionRecord{sibling(domain.ActivityIdle, reset.Add(-time.Minute), "")}, nil, ports.QuotaStateUnknown},
		{"sibling signal no longer fresh", stopped, []domain.SessionRecord{sibling(domain.ActivityActive, now.Add(-time.Hour), "")}, nil, ports.QuotaStateUnknown},
		{"sibling on another gateway", stopped, []domain.SessionRecord{sibling(domain.ActivityActive, now, "")}, nil, ports.QuotaStateUnknown},
		{"the stopped session alone", stopped, []domain.SessionRecord{stopped}, nil, ports.QuotaStateUnknown},
		{"no sibling", stopped, nil, nil, ports.QuotaStateUnknown},
		{"store unreadable", stopped, nil, errors.New("database is locked"), ports.QuotaStateUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "sibling on another gateway" {
				tc.siblings[0].Metadata.ProviderBaseURL = "https://other.example"
			}
			verifier := NewSiblingQuotaEvidence(quotaLister{sessions: tc.siblings, err: tc.listErr}, func() time.Time { return now })
			if got := verifier.VerifyQuota(ctx, tc.self); got != tc.want {
				t.Fatalf("VerifyQuota = %s, want %s", got, tc.want)
			}
		})
	}
	noIdentity := stopped
	noIdentity.Metadata.ProviderBaseURL = ""
	if got := NewSiblingQuotaEvidence(quotaLister{sessions: []domain.SessionRecord{sibling(domain.ActivityActive, now, "")}}, time.Now).VerifyQuota(ctx, noIdentity); got != ports.QuotaStateUnknown {
		t.Fatalf("a session without a gateway identity = %s, want unknown", got)
	}
}
