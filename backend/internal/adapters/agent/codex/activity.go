package codex

import "github.com/aoagents/agent-orchestrator/backend/internal/domain"

// DeriveActivityState maps a Codex hook event onto an AO activity state. The
// bool is false when the event carries no activity signal.
//
// event is the AO hook sub-command name installed in codexManagedHooks
// ("user-prompt-submit", "permission-request", "stop", ...), not the native
// Codex event name. Codex currently has no SessionEnd/Notification equivalent
// in the adapter, so runtime exit still falls back to the reaper.
func DeriveActivityState(event string, _ []byte) (domain.ActivityState, bool) {
	switch event {
	case "user-prompt-submit":
		return domain.ActivityActive, true
	case "permission-request":
		// waiting_input, not blocked: the dialog is a question, not a decision
		// a stray keystroke would answer, and nudges must stay suppressed. The
		// completed tool's post-tool-use proves the dialog resolved and clears
		// the marker mid-turn (#438); for a turn that resumes without running
		// another tool, terminal reconciliation remains the recovery.
		return domain.ActivityWaitingInput, true
	case "post-tool-use":
		// Every completed tool call is a resumed/running turn (the hook now
		// installs without a spawn-only matcher). Spawn results are rewritten
		// to subagent-spawn child bookkeeping by the hook CLI before dispatch.
		return domain.ActivityActive, true
	case "stop":
		return domain.ActivityIdle, true
	default:
		return "", false
	}
}
