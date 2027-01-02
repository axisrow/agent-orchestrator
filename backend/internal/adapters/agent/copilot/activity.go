package copilot

import (
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/activitystate"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// DeriveActivityState keeps startup as metadata-only. The launch of a CLI is
// not progress, and ordinary preToolUse is not a permission block. A native
// confirmation dialog can be observed through TerminalSurfaceInspector.
func DeriveActivityState(event string, payload []byte) (domain.ActivityState, bool) {
	if event == "session-start" || event == "permission-request" {
		return "", false
	}
	return activitystate.StandardDeriveActivityState(event, payload)
}
