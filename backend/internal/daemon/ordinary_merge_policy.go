package daemon

import prsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/pr"

// Default-off build policy. No loopback API, agent, event, environment or
// project setting can mint an operator grant. First deployment requires a
// separate explicit operator-approved immutable target and verified build.
func operatorMergeGrant() *prsvc.OperatorMergeGrant {
	return nil
}
