package daemon

import (
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/cdc"
)

func TestBatchDependencyWakeUsesPersistedPRChangeEvents(t *testing.T) {
	events := cdc.NewBroadcaster()
	wakes := 0
	stop := bindBatchDependencyWake(events, func() { wakes++ })
	if wakes != 1 {
		t.Fatal("subscription failed to recheck the recovered queue")
	}
	for _, event := range []cdc.EventType{cdc.EventPRCreated, cdc.EventPRUpdated, cdc.EventPRSessionChanged} {
		events.Publish(cdc.Event{Type: event})
	}
	events.Publish(cdc.Event{Type: cdc.EventSessionUpdated})
	events.Publish(cdc.Event{Type: cdc.EventPRCheckRecorded})
	if wakes != 4 {
		t.Fatalf("wakes = %d, want initial and three persisted PR updates", wakes)
	}
	stop()
	events.Publish(cdc.Event{Type: cdc.EventPRUpdated})
	if wakes != 4 || events.SubscriberCount() != 0 {
		t.Fatal("retired queue retained a CDC subscription")
	}
}
