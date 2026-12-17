package claudecode

import (
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// claudeAbortedTurnScreen reproduces the live pane of a Claude Code session
// whose turn died on an expired OAuth login: the turn's Stop hook never fired,
// the composer holds an unsent user draft, and the CLI sits idle at the
// prompt. Captured plain (tmux capture-pane without -e), which is exactly what
// the activity observer's GetOutput provides.
func claudeAbortedTurnScreen(draft string) string {
	rule := strings.Repeat("─", 48)
	return "⏺ Stopped watching Artifact: \"scm-observer.md\" (connection lost)\n" +
		"\n" +
		"⏺ Login expired · Please run /login\n" +
		"\n" +
		"✻ Worked for 0s\n" +
		"\n" +
		rule + "\n" +
		draft +
		rule + "\n" +
		"\n" +
		"  ⏵⏵ bypass permissions on (shift+tab to cycle) · PR #4090\n" +
		"  ⧉  scm-observer"
}

func TestDetectTerminalActivityWaitsForLoginAfterAbortedTurn(t *testing.T) {
	plugin := &Plugin{}
	tests := []struct {
		name   string
		output string
	}{
		{
			name: "login expired with staged draft",
			output: claudeAbortedTurnScreen("❯ so btw, the status isn't permanently stuck at \"Checking merge readiness\". It's stuck at that for\n" +
				"  most of the time but keeps showing the merge status once in a while.\n"),
		},
		{
			name:   "login expired with empty composer",
			output: claudeAbortedTurnScreen("❯\n"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state, ok := plugin.DetectTerminalActivity(tt.output)
			if !ok || state != domain.ActivityWaitingInput {
				t.Fatalf("DetectTerminalActivity = (%q, %v), want (waiting_input, true)", state, ok)
			}
		})
	}
}

// claudeResendFrameScreen reproduces the live pane of a Claude Code session
// whose turn died on an exhausted 429 retry loop (#475): the API-error banner
// asks the user to resend, and the composer below it is empty, so the plain
// composer proof alone would read idle.
func claudeResendFrameScreen(draft string) string {
	rule := strings.Repeat("─", 48)
	return "⏺ API Error: Request rejected (429) · Resend your message to try again\n" +
		"\n" +
		"✻ Worked for 12s\n" +
		"\n" +
		rule + "\n" +
		draft +
		rule + "\n" +
		"\n" +
		"  ⏵⏵ bypass permissions on (shift+tab to cycle) · PR #4090\n" +
		"  ⧉  scm-observer"
}

func TestDetectTerminalActivityWaitsForResendAfterLimitTurn(t *testing.T) {
	plugin := &Plugin{}
	tests := []struct {
		name   string
		output string
	}{
		{
			name:   "429 resend frame with empty composer",
			output: claudeResendFrameScreen("❯\n"),
		},
		{
			name:   "resend frame with staged draft",
			output: claudeResendFrameScreen("❯ continue the review\n"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state, ok := plugin.DetectTerminalActivity(tt.output)
			if !ok || state != domain.ActivityWaitingInput {
				t.Fatalf("DetectTerminalActivity = (%q, %v), want (waiting_input, true)", state, ok)
			}
		})
	}
}

// An older resend banner scrolled up by later activity must not read as a
// current pause (#475): only the window directly above the current composer
// is the provider's current frame. A running turn is not authoritative at
// all; a later finished turn screen-proves idle.
func TestDetectTerminalActivityResendFrameMustBeCurrent(t *testing.T) {
	plugin := &Plugin{}
	rule := strings.Repeat("─", 48)
	banner := "⏺ API Error: Request rejected (429) · Resend your message to try again"
	tests := []struct {
		name   string
		output string
		want   domain.ActivityState
		wantOK bool
	}{
		{
			// The user resent; the retried turn is running. The echoed prompt
			// and its response sit between the old banner and the spinner.
			name: "old banner above a running turn",
			output: banner + "\n❯ retry the merge now\n⏺ Checking the mergeability again.\n" +
				"✻ Resending… (esc to interrupt · 2s)\n" + rule + "\n❯\n" + rule,
			want:   "",
			wantOK: false,
		},
		{
			// The resend succeeded and a later turn finished normally.
			name: "old banner above a later idle turn",
			output: banner + "\n❯ retry the merge now\n⏺ Done — merged the stack.\n✻ Worked for 8s\n" + rule + "\n❯\n" + rule +
				"\n\n  ⏵⏵ bypass permissions on (shift+tab to cycle)\n",
			want:   domain.ActivityIdle,
			wantOK: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state, ok := plugin.DetectTerminalActivity(tt.output)
			if ok != tt.wantOK || state != tt.want {
				t.Fatalf("DetectTerminalActivity = (%q, %v), want (%q, %v)", state, ok, tt.want, tt.wantOK)
			}
		})
	}
}

func TestDetectTerminalActivityFailsClosedOffIdle(t *testing.T) {
	plugin := &Plugin{}
	rule := strings.Repeat("─", 48)
	tests := []struct {
		name   string
		output string
	}{
		{
			name:   "active spinner row",
			output: "✶ Generating… (esc to interrupt · 2s)\n" + rule + "\n❯\n" + rule,
		},
		{
			name: "active with interrupt hint in footer",
			output: "✻ Computing… (24s · ↓ 114 tokens)\n" + rule + "\n❯\n" + rule +
				"\n⏵⏵ auto mode on (shift+tab to cycle) · esc to interrupt · ← for agents",
		},
		{
			name:   "permission dialog",
			output: "Do you want to proceed?\n❯ 1. Yes\n  2. No\nPress enter to confirm",
		},
		{
			name:   "no recognizable surface",
			output: "plain build output\nwithout any provider chrome\n",
		},
		{
			name:   "empty capture",
			output: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state, ok := plugin.DetectTerminalActivity(tt.output)
			if ok {
				t.Fatalf("DetectTerminalActivity = (%q, true), want not authoritative", state)
			}
		})
	}
}
