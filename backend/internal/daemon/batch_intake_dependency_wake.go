package daemon

import "github.com/aoagents/agent-orchestrator/backend/internal/cdc"

// The existing CDC stream wakes batch eligibility after an authoritative PR
// change was persisted. Events only request a recheck: they grant no merge or
// dispatch authority; the drain reads the exact durable task/SCM evidence.
// A second initial Kick closes the gap between Recover and subscription.
func bindBatchDependencyWake(events *cdc.Broadcaster, kick func()) func() {
	unsubscribe := events.Subscribe(func(e cdc.Event) {
		switch e.Type {
		case cdc.EventPRCreated, cdc.EventPRUpdated, cdc.EventPRSessionChanged:
			kick()
		}
	})
	kick()
	return unsubscribe
}
