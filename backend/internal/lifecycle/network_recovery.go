package lifecycle

import (
	"context"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// NetworkRouteProof is one observation shared by workers on the same
// configured route. RouteID is an opaque key covering endpoint and proxy.
// Only positive evidence counts; failed, permanent and unknown results all
// leave the corresponding check false.
type NetworkRouteProof struct {
	RouteID                 string
	CheckedAt, ExpiresAt    time.Time
	DNSResolved, RouteReady bool
}

// NetworkRecoveryCandidate binds the caller's positive retry decision to
// the worker snapshot it evaluated. RetryEligible requires an unfinished
// turn with no outstanding retry or uncertain delivery. RetryAt carries
// the existing backoff deadline, if any.
type NetworkRecoveryCandidate struct {
	SessionID     domain.SessionID
	Revision      int64
	LaunchID      string
	WorkspacePath string
	RouteID       string
	Failure       domain.TurnFailure
	RetryEligible bool
	RetryAt       time.Time
}

// CanReconcileNetworkFailure checks admission only. It neither reserves a
// delivery nor proves recovery. Any subsequent dispatch must still claim
// the same revision and observe the normal runtime and permission fences.
func (m *Manager) CanReconcileNetworkFailure(ctx context.Context, candidate NetworkRecoveryCandidate, proof NetworkRouteProof) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if !candidate.RetryEligible || candidate.SessionID == "" || candidate.LaunchID == "" ||
		candidate.WorkspacePath == "" || candidate.RouteID == "" || candidate.RouteID != proof.RouteID ||
		!proof.DNSResolved || !proof.RouteReady {
		return false, nil
	}

	rec, found, err := m.store.GetSession(ctx, candidate.SessionID)
	if err != nil || !found {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if rec.ID != candidate.SessionID || rec.Revision != candidate.Revision ||
		rec.Metadata.RuntimeLaunchID != candidate.LaunchID || rec.Metadata.WorkspacePath != candidate.WorkspacePath ||
		rec.Kind != domain.KindWorker || rec.Harness != domain.HarnessClaudeCode || rec.Mode != domain.SessionModeTUI ||
		rec.IsTerminated || rec.Activity.State != domain.ActivityIdle {
		return false, nil
	}

	// GetSession restores the durable hook fact. A new signal, even inside
	// the display freshness window, invalidates the retry decision.
	f := rec.Metadata.TurnFailure
	if f == nil || f.At.IsZero() || !rec.Activity.LastActivityAt.Equal(f.At) ||
		(f.Source != domain.TurnFailureSourceHook && f.Source != domain.TurnFailureSourceTranscript) ||
		f.Class != domain.TurnFailureClassDNS || f.Status != domain.TurnDiagIdentified ||
		f.Code != 0 || f.ProviderCode != 0 || f.Reason != "" || f.ResetAt != nil ||
		f.Reconcile != nil || !sameTurnFailure(f, &candidate.Failure) {
		return false, nil
	}

	now := m.clock()
	return !now.Before(candidate.RetryAt) && proof.CheckedAt.After(f.At) &&
		!proof.CheckedAt.After(now) && now.Before(proof.ExpiresAt), nil
}
