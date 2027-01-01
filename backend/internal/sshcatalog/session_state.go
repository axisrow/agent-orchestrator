package sshcatalog

import (
	"encoding/json"
	"slices"
	"time"
)

// SessionState is the bounded read-only portion of the daemon's session view.
// Omitted or unrecognized facts remain unknown; this never grants a capability.
type SessionState struct {
	StatusReadiness string           `json:"statusReadiness,omitempty"`
	Status          string           `json:"status,omitempty"`
	ProvisionState  string           `json:"provisionState,omitempty"`
	IsTerminated    *bool            `json:"isTerminated,omitempty"`
	Activity        *SessionActivity `json:"activity,omitempty"`
	LastEventAt     string           `json:"lastEventAt,omitempty"`
}

// SessionActivity is the allowlisted activity fact carried by the read-only snapshot.
type SessionActivity struct {
	State          string `json:"state,omitempty"`
	LastActivityAt string `json:"lastActivityAt,omitempty"`
	TurnStalled    *bool  `json:"turnStalled,omitempty"`
}

func knownString(v any, allowed ...string) string {
	s, ok := v.(string)
	if ok && slices.Contains(allowed, s) {
		return s
	}
	return ""
}

func optionalBool(v any) *bool {
	if b, ok := v.(bool); ok {
		return &b
	}
	return nil
}

func knownTime(v any) string {
	s, ok := v.(string)
	if !ok || len(s) > 40 {
		return ""
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil || t.IsZero() || t.Year() < 2 || t.Year() > 9999 {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// ProjectSessionState allowlists optional facts independently so a malformed
// optional field cannot turn a verified older session into a fabricated state.
func ProjectSessionState(raw json.RawMessage) SessionState {
	return projectSessionState(raw, false)
}

// ProjectDaemonSessionState reads the daemon's authoritative Session view.
// TurnStalled is top-level there, distinct from the nested snapshot wire field.
func ProjectDaemonSessionState(raw json.RawMessage) SessionState {
	return projectSessionState(raw, true)
}

func projectSessionState(raw json.RawMessage, daemon bool) SessionState {
	var v map[string]any
	if json.Unmarshal(raw, &v) != nil {
		return SessionState{}
	}
	out := SessionState{
		StatusReadiness: knownString(v["statusReadiness"], "checking", "ready", "unavailable"),
		Status:          knownString(v["status"], "working", "pr_open", "draft", "ci_failed", "waiting_for_ci", "review_pending", "merge_blocked", "changes_requested", "commented", "approved", "mergeable", "merged", "needs_input", "exited", "idle", "terminated", "no_signal", "unknown_error"),
		ProvisionState:  knownString(v["provisionState"], "provisioning", "ready", "failed"),
		IsTerminated:    optionalBool(v["isTerminated"]),
		LastEventAt:     knownTime(v["lastEventAt"]),
	}
	if a, ok := v["activity"].(map[string]any); ok {
		activity := SessionActivity{
			State:          knownString(a["state"], "active", "idle", "waiting_input", "blocked", "exited", "unknown"),
			LastActivityAt: knownTime(a["lastActivityAt"]),
			TurnStalled:    optionalBool(a["turnStalled"]),
		}
		if daemon {
			activity.TurnStalled = optionalBool(v["turnStalled"])
		}
		if activity.State != "" || activity.LastActivityAt != "" || activity.TurnStalled != nil {
			out.Activity = &activity
		}
	}
	return out
}
