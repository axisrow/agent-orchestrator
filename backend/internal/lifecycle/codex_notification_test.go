package lifecycle

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/notify"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

type bellStore struct {
	notify.Store
	rows chan domain.NotificationRecord
}

func (b *bellStore) CreateNotification(_ context.Context, row domain.NotificationRecord) (domain.NotificationRecord, bool, error) {
	b.rows <- row
	return row, true, nil
}

func (*bellStore) ResolveSessionNotifications(context.Context, domain.SessionID, domain.NotificationType, time.Time) ([]domain.NotificationRecord, error) {
	return nil, nil
}

func TestCodexWaitingInputBell(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := newFakeStore()
		rec := domain.SessionRecord{
			ID: "mer-1", ProjectID: "mer", Harness: domain.HarnessCodex,
			Activity:      domain.Activity{State: domain.ActivityActive, LastActivityAt: time.Now().Add(-time.Minute)},
			FirstSignalAt: time.Now().Add(-time.Minute),
		}
		rec.Metadata.RuntimeLaunchID = "launch-1"
		st.sessions[rec.ID] = rec
		bell := &bellStore{rows: make(chan domain.NotificationRecord, 8)}
		hub := notify.NewHub()
		events, unsubscribe := hub.Subscribe("")
		defer unsubscribe()
		m := New(st, nil, WithNotificationSink(notify.New(notify.Deps{Store: bell, Publisher: hub})))
		wait := func() {
			c, cancel := context.WithCancel(t.Context())
			defer cancel()
			if err := m.ApplyActivitySignal(c, rec.ID, ports.ActivitySignal{
				Valid: true, State: domain.ActivityWaitingInput, Event: "permission-request",
				LaunchID: "launch-1", Timestamp: time.Now(),
			}); err != nil {
				t.Fatal(err)
			}
			if stateOf(st, rec.ID) != domain.ActivityWaitingInput {
				t.Fatal("waiting state must be immediate")
			}
		}
		for range 3 {
			wait()
			time.Sleep(400 * time.Millisecond)
			mustApply(t, m, rec.ID, ports.ActivitySignal{
				Valid: true, State: domain.ActivityActive, Event: "post-tool-use",
				LaunchID: "launch-1", ToolUseID: "call", Timestamp: time.Now(),
			})
			time.Sleep(10 * time.Millisecond)
		}
		wait()
		time.Sleep(999 * time.Millisecond)
		synctest.Wait()
		if len(bell.rows) != 0 || len(events) != 0 {
			t.Fatalf("transient waits created %d rows and %d events", len(bell.rows), len(events))
		}
		time.Sleep(time.Millisecond)
		synctest.Wait()
		if len(bell.rows) != 1 {
			t.Fatalf("got %d rows, want one", len(bell.rows))
		}
		if row := <-bell.rows; row.Status != domain.NotificationUnread || row.Type != domain.NotificationNeedsInput {
			t.Fatalf("expected unread input notification, got %+v", row)
		}
		if len(events) != 1 || (<-events).Kind != domain.NotificationCreated {
			t.Fatal("expected one notification creation event")
		}
	})
}
