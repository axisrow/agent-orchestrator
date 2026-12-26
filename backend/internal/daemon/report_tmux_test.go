//go:build !windows

package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/runtime/tmux"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	reportsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/report"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

type tmuxReportDelivery struct{ runtimeMessenger }

func (d tmuxReportDelivery) Submit(ctx context.Context, id domain.SessionID, message, key string) error {
	return d.Send(ctx, id, domain.WrapReportDelivery(key, message))
}

func (tmuxReportDelivery) Interrupt(context.Context, domain.SessionID) error {
	return errors.New("unexpected interrupt")
}

func TestReportTmuxRetryOnlyBeforePaste(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	store, err := sqlitetest.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.UpsertProject(ctx, domain.ProjectRecord{ID: "p", Path: "/repo/p", RegisteredAt: now}); err != nil {
		t.Fatal(err)
	}
	orch, err := store.CreateSession(ctx, domain.SessionRecord{
		ProjectID: "p", Kind: domain.KindOrchestrator, Mode: domain.SessionModeTUI,
		Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: now},
		Metadata: domain.SessionMetadata{RuntimeHandleID: "orch"},
	})
	if err != nil {
		t.Fatal(err)
	}
	worker, err := store.CreateSession(ctx, domain.SessionRecord{ProjectID: "p", Kind: domain.KindWorker})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateReport(ctx, domain.ReportRecord{
		ID: "rpt_1", SessionID: worker.ID, ProjectID: "p", Message: "saved report",
		CreatedAt: now, AvailableAt: now, DeliveryState: domain.ReportPending, RepeatCount: 1,
	}); err != nil {
		t.Fatal(err)
	}

	// Fail staging once. On the next safe turn, fail the paste itself.
	t.Setenv("AO_TMUX_SOCKET_NAME", "")
	bin := filepath.Join(t.TempDir(), "tmux")
	const script = `#!/bin/sh
case "$1" in
  set-buffer)
    if [ ! -f "$0.calls" ]; then echo stage > "$0.calls"; exit 1; fi
    echo stage >> "$0.calls" ;;
  paste-buffer) echo paste >> "$0.calls"; exit 1 ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	delivery := tmuxReportDelivery{runtimeMessenger{store: store, runtime: tmux.New(tmux.Options{Binary: bin})}}
	c := reportsvc.NewCoordinator(reportsvc.CoordinatorDeps{Store: store, Delivery: delivery, Now: func() time.Time { return now }})
	check := func(state domain.ReportDeliveryState, attempts int64, calls string) {
		t.Helper()
		rec, ok, err := store.GetReport(ctx, "rpt_1")
		if err != nil || !ok || rec.DeliveryState != state || rec.DeliveryAttempts != attempts || rec.Message != "saved report" || rec.LastError == "" {
			t.Fatalf("report=%+v err=%v", rec, err)
		}
		if got, err := os.ReadFile(bin + ".calls"); err != nil || string(got) != calls {
			t.Fatalf("commands=%q err=%v", got, err)
		}
	}
	_, err = c.RunDue(ctx)
	if !errors.Is(err, ports.ErrMessageNotWritten) || errors.Is(err, ports.ErrReportOutcomeUnknown) {
		t.Fatalf("expected staging failure, got %v", err)
	}
	check(domain.ReportPending, 1, "stage\n")
	drain := func(state domain.ActivityState) error {
		t.Helper()
		now = now.Add(time.Minute)
		orch.Activity = domain.Activity{State: state, LastActivityAt: now}
		if err := store.UpdateSession(ctx, orch); err != nil {
			t.Fatal(err)
		}
		_, drainErr := c.RunDue(ctx)
		return drainErr
	}
	for _, state := range []domain.ActivityState{domain.ActivityIdle, domain.ActivityActive} {
		if err := drain(state); err != nil {
			t.Fatal(err)
		}
		check(domain.ReportPending, 1, "stage\n")
	}
	err = drain(domain.ActivityIdle)
	if !errors.Is(err, ports.ErrReportOutcomeUnknown) || !strings.Contains(err.Error(), "paste buffer") {
		t.Fatalf("expected uncertain paste, got %v", err)
	}
	check(domain.ReportStale, 2, "stage\nstage\npaste\n")
}
