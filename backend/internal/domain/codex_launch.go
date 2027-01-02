package domain

import "encoding/json"

// CodexLaunchEvidence reads only current-generation TUI facts. A seeded idle
// state and a process-exited signal can both occur before the first hook.
func (s SessionRecord) CodexLaunchEvidence() (pending bool, exitCode *int) {
	meta := s.Metadata
	if s.Harness != HarnessCodex || NormalizeSessionMode(s.Mode) != SessionModeTUI || meta.RuntimeLaunchID == "" {
		return false, nil
	}
	if meta.AgentSessionID != "" && meta.AgentSessionIDLaunchID == meta.RuntimeLaunchID {
		return false, nil
	}
	var facts struct {
		LaunchID           string `json:"launchId"`
		ExitCode           *int   `json:"exitCode"`
		PromptAcknowledged bool   `json:"promptAcknowledged"`
	}
	if json.Unmarshal([]byte(meta.CodexActivityFacts), &facts) != nil || facts.LaunchID != meta.RuntimeLaunchID {
		return true, nil
	}
	return !facts.PromptAcknowledged, facts.ExitCode
}
