package lifecycle

import (
	"context"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// quotaEvidenceFresh bounds how old a sibling's last signal may be and still
// show its provider answering now.
const quotaEvidenceFresh = 10 * time.Minute

// quotaSessionLister is the store read sibling evidence needs.
type quotaSessionLister interface {
	ListAllSessions(context.Context) ([]domain.SessionRecord, error)
}

// NewSiblingQuotaEvidence builds the quota verifier out of what the daemon
// already holds (fork issue #678). It calls no provider: the proof that a
// gateway's quota is back is another session launched on the same gateway
// whose own turn shows a served request after this session's reset. A session
// without a gateway identity, an unreadable store, or no such sibling is
// Unknown, and an Unknown quota never resumes a turn.
func NewSiblingQuotaEvidence(sessions quotaSessionLister, clock func() time.Time) ports.QuotaVerifier {
	return &siblingQuotaEvidence{sessions: sessions, clock: clock}
}

type siblingQuotaEvidence struct {
	sessions quotaSessionLister
	clock    func() time.Time
}

func (v *siblingQuotaEvidence) VerifyQuota(ctx context.Context, rec domain.SessionRecord) ports.QuotaState {
	failure := rec.Metadata.TurnFailure
	gateway := rec.Metadata.ProviderBaseURL
	if v.sessions == nil || failure == nil || failure.Reason == "" || gateway == "" {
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
		if servedAfter(sibling, gateway, since, now) {
			return ports.QuotaStateAvailable
		}
	}
	return ports.QuotaStateUnknown
}

// servedAfter reports whether the session was launched on gateway and shows
// its provider answering since: a turn in progress with a fresh signal (its
// hooks fire only on model responses), or a turn that ended cleanly after it.
// A session stopped on a refusal of its own proves nothing.
func servedAfter(s domain.SessionRecord, gateway string, since, now time.Time) bool {
	if s.IsTerminated || s.Metadata.ProviderBaseURL != gateway || !s.Activity.LastActivityAt.After(since) {
		return false
	}
	if s.Metadata.TurnFailure != nil && s.Metadata.TurnFailure.Reason != "" {
		return false
	}
	switch s.Activity.State {
	case domain.ActivityActive:
		return !now.Before(s.Activity.LastActivityAt) && now.Sub(s.Activity.LastActivityAt) <= quotaEvidenceFresh
	case domain.ActivityIdle:
		return true
	}
	return false
}
