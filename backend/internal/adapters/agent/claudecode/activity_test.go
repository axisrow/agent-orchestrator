package claudecode

import (
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func TestDeriveActivityState(t *testing.T) {
	tests := []struct {
		name    string
		event   string
		payload string
		want    domain.ActivityState
		wantOK  bool
	}{
		{"user prompt -> active", "user-prompt-submit", `{}`, domain.ActivityActive, true},
		// The tool-use trio reports active; lifecycle's precedence rule (not
		// this deriver) decides whether it may demote a sticky state.
		{"pre-tool-use -> active", "pre-tool-use", `{"tool_name":"Bash","tool_use_id":"toolu_1"}`, domain.ActivityActive, true},
		{"post-tool-use -> active", "post-tool-use", `{"tool_name":"Bash","tool_use_id":"toolu_1"}`, domain.ActivityActive, true},
		{"post-tool-use-failure -> active", "post-tool-use-failure", `{"tool_name":"Bash","tool_use_id":"toolu_1"}`, domain.ActivityActive, true},
		{"permission-request -> blocked", "permission-request", `{"tool_name":"Bash"}`, domain.ActivityBlocked, true},
		{"stop -> idle", "stop", `{}`, domain.ActivityIdle, true},
		// StopFailure replaces Stop when an API error ends the turn. A rate or
		// usage limit parks the agent at its prompt waiting for the user to
		// resend (#475): waiting_input, so the needs-input family rings. Any
		// other error class ends the turn like a Stop — idle at the prompt.
		{"stop-failure rate_limit -> waiting_input", "stop-failure", `{"error":"rate_limit","error_details":"429"}`, domain.ActivityWaitingInput, true},
		{"stop-failure usage_limit -> waiting_input", "stop-failure", `{"error":"usage_limit","error_details":"429"}`, domain.ActivityWaitingInput, true},
		{"stop-failure limit folded into details -> waiting_input", "stop-failure", `{"error":"api_error","error_details":"429 usage limit","last_assistant_message":"API Error: usage limit reached"}`, domain.ActivityWaitingInput, true},
		// The three masked 429 samples of fork issue #496, plus an unknown 429:
		// any HTTP 429 refused the turn, whatever its reason wording — a rate
		// (1302), a usage window (1308), or a plan without the model (1311).
		// An unrecognized 429 still leaves the agent at its prompt waiting for
		// the user, not idle.
		{"stop-failure 429 rate limit, no reset time -> waiting_input", "stop-failure", `{"error":"api_error","error_details":"API Error: Request rejected (429) · [1302][Rate limit reached for requests]"}`, domain.ActivityWaitingInput, true},
		{"stop-failure 429 usage limit with reset time -> waiting_input", "stop-failure", `{"error":"api_error","error_details":"API Error: Request rejected (429) · [1308][Usage limit reached for 5 hour. Your limit will reset at 7am]"}`, domain.ActivityWaitingInput, true},
		{"stop-failure 429 model not on plan -> waiting_input", "stop-failure", `{"error":"api_error","error_details":"API Error: Request rejected (429) · [1311][Your current subscription plan does not yet include access to GLM-5.3-FlashX]"}`, domain.ActivityWaitingInput, true},
		{"stop-failure 429 without a recognized reason -> waiting_input", "stop-failure", `{"error":"api_error","error_details":"API Error: Request rejected (429)"}`, domain.ActivityWaitingInput, true},
		{"stop-failure request ID containing 429 -> idle", "stop-failure", `{"error":"api_error","error_details":"API Error: Request rejected (500) · request-id: masked-429-id"}`, domain.ActivityIdle, true},
		{"stop-failure numeric ID containing 429 -> idle", "stop-failure", `{"error":"api_error","error_details":"API Error: Request rejected (500) · request-id: 429"}`, domain.ActivityIdle, true},
		{"stop-failure colon ID containing 429 -> idle", "stop-failure", `{"error":"api_error","error_details":"API Error: Request rejected (500) · request-id: masked:429"}`, domain.ActivityIdle, true},
		{"stop-failure non-429 server error -> idle", "stop-failure", `{"error":"api_error","error_details":"API Error: Request rejected (500) · Internal server error"}`, domain.ActivityIdle, true},
		{"stop-failure 429 inside a longer number -> idle", "stop-failure", `{"error":"api_error","error_details":"upstream job 42901 failed"}`, domain.ActivityIdle, true},
		{"stop-failure other error -> idle", "stop-failure", `{"error":"invalid_model","error_details":"model not found"}`, domain.ActivityIdle, true},
		{"stop-failure absent error -> idle", "stop-failure", `{}`, domain.ActivityIdle, true},
		{"notification idle_prompt -> idle", "notification", `{"notification_type":"idle_prompt"}`, domain.ActivityIdle, true},
		{"notification permission_prompt -> blocked", "notification", `{"notification_type":"permission_prompt"}`, domain.ActivityBlocked, true},
		{"notification agent_needs_input -> waiting_input", "notification", `{"notification_type":"agent_needs_input"}`, domain.ActivityWaitingInput, true},
		{"notification agent_completed -> idle", "notification", `{"notification_type":"agent_completed"}`, domain.ActivityIdle, true},
		{"notification auth_success -> no signal", "notification", `{"notification_type":"auth_success"}`, "", false},
		{"notification empty type -> no signal", "notification", `{}`, "", false},
		{"notification malformed payload -> no signal", "notification", `not json`, "", false},
		{"session-end logout -> exited", "session-end", `{"reason":"logout"}`, domain.ActivityExited, true},
		{"session-end prompt_input_exit -> exited", "session-end", `{"reason":"prompt_input_exit"}`, domain.ActivityExited, true},
		{"session-end other -> exited", "session-end", `{"reason":"other"}`, domain.ActivityExited, true},
		{"session-end absent reason -> exited", "session-end", `{}`, domain.ActivityExited, true},
		{"session-end clear -> no signal", "session-end", `{"reason":"clear"}`, "", false},
		{"session-end resume -> no signal", "session-end", `{"reason":"resume"}`, "", false},
		{"session-start -> no signal", "session-start", `{}`, "", false},
		{"unknown event -> no signal", "frobnicate", `{}`, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := DeriveActivityState(tt.event, []byte(tt.payload))
			if got != tt.want || ok != tt.wantOK {
				t.Fatalf("DeriveActivityState(%q, %q) = (%q, %v), want (%q, %v)",
					tt.event, tt.payload, got, ok, tt.want, tt.wantOK)
			}
		})
	}
}
