package daemon

import (
	"context"
	"log/slog"

	batchintakesvc "github.com/aoagents/agent-orchestrator/backend/internal/service/batchintake"
	sessionsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/session"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

// startBatchIntake wires the durable batch intake entry to the existing
// session spawn boundary. Claims orphaned by a previous daemon process are
// released and the queue resumes; re-dispatch is idempotent through each
// item's durable client request id. Items whose plan excludes this host, or
// implementation work on a QA-only host, stay pending with a reason.
func startBatchIntake(ctx context.Context, store *sqlite.Store, sessions *sessionsvc.Service, hostID string, hostRole domain.HostRole, logger *slog.Logger) *batchintakesvc.Service {
	service := batchintakesvc.New(ctx, batchintakesvc.Deps{Store: store, Spawner: sessions, Logger: logger, HostID: hostID, HostRole: hostRole})
	service.Recover(ctx)
	return service
}
