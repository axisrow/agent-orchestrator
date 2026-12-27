package ports

import (
	"context"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// QuotaState is what a verifier could prove about a session's provider quota.
type QuotaState string

const (
	// QuotaStateAvailable means authoritative evidence shows quota is back.
	QuotaStateAvailable QuotaState = "available"
	// QuotaStateExhausted means authoritative evidence shows it is not.
	QuotaStateExhausted QuotaState = "exhausted"
	// QuotaStateUnknown means nothing proved either: a passed reset time, an
	// unreadable source, or no verifier wired at all.
	QuotaStateUnknown QuotaState = "unknown"
)

// QuotaVerifier proves whether a session's provider quota is available again
// before an interrupted turn is resumed (fork issue #678). A passed reset time
// is not proof: only this answer is. An implementation must answer
// QuotaStateUnknown whenever its evidence is not authoritative; unwired means
// every interrupted turn keeps waiting for the user.
type QuotaVerifier interface {
	VerifyQuota(ctx context.Context, rec domain.SessionRecord) QuotaState
}
