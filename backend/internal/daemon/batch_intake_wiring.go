package daemon

import (
	"context"
	"log/slog"
	"maps"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/notify"
	batchintakesvc "github.com/aoagents/agent-orchestrator/backend/internal/service/batchintake"
	sessionsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/session"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

// startBatchIntake wires the durable batch intake entry to the existing
// session spawn boundary. Claims orphaned by a previous daemon process are
// released and the queue resumes; re-dispatch is idempotent through each
// item's durable client request id. Items whose plan excludes this host, or
// implementation work on a QA-only host, stay pending with a reason.
func startBatchIntake(ctx context.Context, store *sqlite.Store, sessions *sessionsvc.Service, hostID string, hostRole domain.HostRole, logger *slog.Logger) *batchintakesvc.Service {
	service := batchintakesvc.New(ctx, batchintakesvc.Deps{Store: store, Spawner: sessions, DeliveryWaits: sessions.DeliveryWaits, Logger: logger, HostID: hostID, HostRole: hostRole})
	service.Recover(ctx)
	return service
}

// Both native chat requests and terminal activity change the session CDC
// sequence. Recheck after restart and on change, without depending on an
// orchestrator process or re-kicking refused spawns on every poll.
func watchWorkerWaits(ctx context.Context, store *sqlite.Store, writer *notify.Manager, sessions *sessionsvc.Service, intake *batchintakesvc.Service, log *slog.Logger) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	var previous map[string]bool
	var last int64
	for {
		seq, err := store.LatestSeq(ctx)
		if err == nil && (previous == nil || seq != last) {
			var current map[string]bool
			current, err = writer.SyncWorkerWaits(ctx, store, sessions.DeliveryWaits)
			if current != nil {
				if !maps.Equal(current, previous) {
					intake.Kick()
				}
				previous = current
			}
			if err == nil {
				last = seq
			} else {
				last = -1
			}
		}
		if err != nil && ctx.Err() == nil {
			log.Warn("sync worker waits", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
