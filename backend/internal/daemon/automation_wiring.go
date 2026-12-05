package daemon

import (
	"context"
	"log/slog"

	automationobserver "github.com/aoagents/agent-orchestrator/backend/internal/observe/automations"
	automationsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/automation"
	sessionsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/session"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

// startAutomations builds the service synchronously (API handlers need it) and
// repairs crash-interrupted durable state in the background before launching
// the cadence-only observer, so a reconcile that waits on session teardown
// cannot hold up the listener. Reconciliation is best effort so one malformed
// legacy row cannot prevent daemon readiness.
func startAutomations(ctx context.Context, store *sqlite.Store, sessions *sessionsvc.Service, logger *slog.Logger) (*automationsvc.Service, <-chan struct{}) {
	service := automationsvc.New(automationsvc.Deps{Store: store, Spawner: sessions})
	observer := automationobserver.New(service, automationobserver.Config{Logger: logger})
	return service, runAutomations(ctx, service.Reconcile, observer.Start, logger)
}

// runAutomations reconciles and then runs the observer on one goroutine, so
// reconcile still finishes before the first dispatch. The returned channel
// closes exactly once, when the observer stops or when shutdown cuts the
// reconcile short.
func runAutomations(ctx context.Context, reconcile func(context.Context) error, start func(context.Context) <-chan struct{}, logger *slog.Logger) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := reconcile(ctx); err != nil {
			logger.Warn("automation startup reconciliation completed with errors", "err", err)
		}
		if ctx.Err() != nil {
			return
		}
		<-start(ctx)
	}()
	return done
}
