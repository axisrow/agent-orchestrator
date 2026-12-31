package lifecycle

import (
	"context"
	"strconv"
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
	rec, err := m.networkRecoveryTarget(ctx, candidate, proof)
	return rec != nil, err
}

// ClaimNetworkRecovery consumes an injected route observation for one
// eligible worker. Only the winner of the revision-checked write receives
// a delivery ID. The pending intent survives restart and cannot be replayed,
// even if its caller crashes before dispatch. No message is sent here.
func (m *Manager) ClaimNetworkRecovery(ctx context.Context, candidate NetworkRecoveryCandidate, proof NetworkRouteProof) (string, error) {
	rec, err := m.networkRecoveryTarget(ctx, candidate, proof)
	if err != nil || rec == nil {
		return "", err
	}
	intent := &domain.TurnReconcile{
		Outcome:    domain.TurnReconcilePending,
		DeliveryID: "network-resume:" + string(rec.ID) + ":" + strconv.FormatInt(rec.Metadata.TurnFailure.At.UnixNano(), 10),
		Attempts:   1,
	}
	applied, err := m.recordTurnReconcile(ctx, *rec, intent)
	if err != nil || !applied {
		return "", err
	}
	return intent.DeliveryID, nil
}

func (m *Manager) networkRecoveryTarget(ctx context.Context, candidate NetworkRecoveryCandidate, proof NetworkRouteProof) (*domain.SessionRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !candidate.RetryEligible || candidate.SessionID == "" || candidate.LaunchID == "" ||
		candidate.WorkspacePath == "" || candidate.RouteID == "" || candidate.RouteID != proof.RouteID ||
		!proof.DNSResolved || !proof.RouteReady {
		return nil, nil
	}

	rec, found, err := m.store.GetSession(ctx, candidate.SessionID)
	if err != nil || !found {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if rec.ID != candidate.SessionID || rec.Revision != candidate.Revision ||
		rec.Metadata.RuntimeLaunchID != candidate.LaunchID || rec.Metadata.WorkspacePath != candidate.WorkspacePath ||
		rec.Kind != domain.KindWorker || rec.Harness != domain.HarnessClaudeCode || rec.Mode != domain.SessionModeTUI ||
		rec.IsTerminated || rec.Activity.State != domain.ActivityIdle {
		return nil, nil
	}

	// GetSession restores the durable hook fact. A new signal, even inside
	// the display freshness window, invalidates the retry decision.
	f := rec.Metadata.TurnFailure
	if f == nil || f.At.IsZero() || !rec.Activity.LastActivityAt.Equal(f.At) ||
		(f.Source != domain.TurnFailureSourceHook && f.Source != domain.TurnFailureSourceTranscript) ||
		f.Class != domain.TurnFailureClassDNS || f.Status != domain.TurnDiagIdentified ||
		f.Code != 0 || f.ProviderCode != 0 || f.Reason != "" || f.ResetAt != nil ||
		f.Reconcile != nil || !sameTurnFailure(f, &candidate.Failure) {
		return nil, nil
	}

	now := m.clock()
	if now.Before(candidate.RetryAt) || !proof.CheckedAt.After(f.At) ||
		proof.CheckedAt.After(now) || !now.Before(proof.ExpiresAt) {
		return nil, nil
	}
	return &rec, nil
}
