package lifecycle

import (
	"context"
	"encoding/json"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

const quotaEvidenceFresh = 10 * time.Minute

type quotaSessionLister interface {
	ListAllSessions(context.Context) ([]domain.SessionRecord, error)
}

// A current default is not evidence that an existing runtime used it. Only
// explicit persisted account bindings may be compared, and they must still
// match the generation-bound observation captured at the provider boundary.
type quotaAccountLookup interface {
	GetSessionQuotaAccount(context.Context, domain.SessionID, domain.AgentAccountProvider, time.Time) (string, bool, error)
}

type quotaObservation struct {
	AccountID string    `json:"accountId"`
	LaunchID  string    `json:"launchId"`
	At        time.Time `json:"at"`
	Served    bool      `json:"served"`
}

func quotaBoundAccount(ctx context.Context, store any, rec domain.SessionRecord, observedAt time.Time) string {
	lookup, ok := store.(quotaAccountLookup)
	provider, supported := domain.AgentAccountProviderFor(rec.Harness)
	if !ok || !supported {
		return ""
	}
	before := observedAt
	if !rec.FirstSignalAt.IsZero() && (before.IsZero() || rec.FirstSignalAt.Before(before)) {
		before = rec.FirstSignalAt
	}
	id, bound, err := lookup.GetSessionQuotaAccount(ctx, rec.ID, provider, before)
	if err != nil || !bound || id == "" || id == domain.DeviceAgentAccountID(provider) {
		return "" // A mutable device/default login is not an authoritative quota identity.
	}
	return id
}

func quotaFacts(meta *domain.SessionMetadata, harness domain.AgentHarness) *string {
	switch harness {
	case domain.HarnessClaudeCode:
		return &meta.ClaudeActivityFacts
	case domain.HarnessCodex:
		return &meta.CodexActivityFacts
	}
	return nil
}

// foldQuotaEvidence records only a provider terminal boundary, never a prompt
// submission or generic activity timestamp. It is persisted with the same CAS
// as the activity signal. Account identity stays inside internal hook facts.
func (m *Manager) foldQuotaEvidence(ctx context.Context, checkpoint *domain.SessionMetadata, rec domain.SessionRecord, s ports.ActivitySignal) bool {
	if s.LaunchID == "" || s.LaunchID != rec.Metadata.RuntimeLaunchID || s.Timestamp.IsZero() || s.SubagentID != "" {
		return false
	}
	served := s.State == domain.ActivityIdle && (s.Event == "stop" || s.Event == "post-agent" || s.Event == "turn-completed") && s.TurnFailure == nil
	failed := s.Event == "stop-failure" && s.State == domain.ActivityWaitingInput && checkpoint.TurnFailure != nil && checkpoint.TurnFailure.At.Equal(s.Timestamp)
	if !served && !failed {
		return false
	}
	blob := quotaFacts(checkpoint, rec.Harness)
	if blob == nil {
		return false
	}
	var facts subagentActivityFacts
	if *blob != "" {
		_ = json.Unmarshal([]byte(*blob), &facts)
	}
	if facts.QuotaObservation != nil && !s.Timestamp.After(facts.QuotaObservation.At) {
		return false
	}
	if facts.LaunchID != s.LaunchID {
		facts = subagentActivityFacts{LaunchID: s.LaunchID, ParentState: rec.Activity.State}
	}
	facts.QuotaObservation = &quotaObservation{AccountID: quotaBoundAccount(ctx, m.store, rec, s.Timestamp), LaunchID: s.LaunchID, At: s.Timestamp, Served: served}
	encoded, err := json.Marshal(facts)
	if err != nil {
		return false
	}
	*blob = string(encoded)
	return true
}

func loadQuotaObservation(rec domain.SessionRecord) *quotaObservation {
	blob := quotaFacts(&rec.Metadata, rec.Harness)
	if blob == nil || *blob == "" {
		return nil
	}
	var facts subagentActivityFacts
	if json.Unmarshal([]byte(*blob), &facts) != nil || facts.LaunchID != rec.Metadata.RuntimeLaunchID {
		return nil
	}
	return facts.QuotaObservation
}

// NewSiblingQuotaEvidence verifies fresh terminal evidence from an explicitly bound sibling account.
func NewSiblingQuotaEvidence(sessions quotaSessionLister, clock func() time.Time) ports.QuotaVerifier {
	return &siblingQuotaEvidence{sessions: sessions, clock: clock}
}

type siblingQuotaEvidence struct {
	sessions quotaSessionLister
	clock    func() time.Time
}

func (v *siblingQuotaEvidence) VerifyQuota(ctx context.Context, rec domain.SessionRecord) ports.QuotaState {
	failure := rec.Metadata.TurnFailure
	identity := loadQuotaObservation(rec)
	gateway := rec.Metadata.ProviderBaseURL
	if v.sessions == nil || failure == nil || failure.Reason == "" || gateway == "" || rec.Metadata.ProviderModel == "" || identity == nil || identity.Served || identity.AccountID == "" || identity.LaunchID != rec.Metadata.RuntimeLaunchID || !identity.At.Equal(failure.At) || quotaBoundAccount(ctx, v.sessions, rec, identity.At) != identity.AccountID {
		return ports.QuotaStateUnknown
	}
	since := failure.At
	if failure.ResetAt != nil && failure.ResetAt.After(since) {
		since = *failure.ResetAt
	}
	sessions, err := v.sessions.ListAllSessions(ctx)
	if err != nil {
		return ports.QuotaStateUnknown
	}
	now := v.clock()
	for _, sibling := range sessions {
		if sibling.ID == rec.ID || sibling.IsTerminated || sibling.Harness != rec.Harness || sibling.ProjectID != rec.ProjectID || sibling.Metadata.ProviderBaseURL != gateway || sibling.Metadata.ProviderModel != rec.Metadata.ProviderModel || sibling.Activity.State != domain.ActivityIdle || sibling.Metadata.TurnFailure != nil {
			continue
		}
		proof := loadQuotaObservation(sibling)
		if proof != nil && proof.Served && proof.AccountID == identity.AccountID && proof.LaunchID == sibling.Metadata.RuntimeLaunchID && quotaBoundAccount(ctx, v.sessions, sibling, proof.At) == identity.AccountID && proof.At.After(since) && !now.Before(proof.At) && now.Sub(proof.At) <= quotaEvidenceFresh {
			return ports.QuotaStateAvailable
		}
	}
	return ports.QuotaStateUnknown
}
