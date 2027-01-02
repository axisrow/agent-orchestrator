package claudecode

import (
	"strings"
	"testing"
	"time"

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

// A limit banner names the limit that refused the turn instead of asking to
// resend: a usage window and its reset time (#528), or a request rate with no
// reset time at all. Synthetic, built from the masked samples of fork issues
// #528 and #496; neither carries a request id.
const (
	claudeUsageLimitBanner = "⏺ API Error: Request rejected (429) · [1308][Usage limit reached for 5 hour. Your limit will reset at 7am]"
	claudeRateLimitBanner  = "⏺ API Error: Request rejected (429) · [1302][Rate limit reached for requests]"
	claudeModelPlanBanner  = "⏺ API Error: Request rejected (429) · [1311][Your current subscription plan does not yet include access to GLM-5.3-FlashX]"
)

// claudeLimitStopScreen renders the pane under a limit banner that ended the
// turn: the banner is the turn's last row above the work-status line, and the
// composer holds draft. With an empty composer the composer proof alone reads
// idle, which is how a stopped worker came to look finished (#528).
func claudeLimitStopScreen(banner, draft string) string {
	rule := strings.Repeat("─", 48)
	return banner + "\n" +
		"\n" +
		"✻ Worked for 12s\n" +
		"\n" +
		rule + "\n" +
		draft +
		rule + "\n" +
		"\n" +
		"  ⏵⏵ bypass permissions on (shift+tab to cycle)\n"
}

func TestDetectTerminalActivityWaitsAfterLimitStopTurn(t *testing.T) {
	plugin := &Plugin{}
	tests := []struct {
		name   string
		output string
	}{
		{name: "usage limit with empty composer", output: claudeLimitStopScreen(claudeUsageLimitBanner, "❯\n")},
		{name: "usage limit with staged draft", output: claudeLimitStopScreen(claudeUsageLimitBanner, "❯ continue the review\n")},
		{name: "rate limit without a reset time", output: claudeLimitStopScreen(claudeRateLimitBanner, "❯\n")},
		{name: "model not available on the plan", output: claudeLimitStopScreen(claudeModelPlanBanner, "❯\n")},
		{
			// A narrow pane wraps the banner: its first row, the one naming the
			// API error, sits two rows above the work-status line.
			name: "usage limit wrapped on a narrow pane",
			output: claudeLimitStopScreen(
				"⏺ API Error: Request rejected (429) · [1308][Usage limit reached for 5 hour. Your limit\n  will reset at 7am]",
				"❯\n"),
		},
		{
			// The same wrap on a rate limit: the reason continues on the second
			// row, and no reset time is ever supplied (#497).
			name: "rate limit wrapped on a narrow pane",
			output: claudeLimitStopScreen(
				"⏺ API Error: Request rejected (429) · [1302][Rate limit reached for\n  requests]",
				"❯\n"),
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

	// The status is what matches, not the words: another API error without the
	// resend advice is not a limit stop, and a longer number is not the code.
	for _, banner := range []string{
		"⏺ API Error: Request rejected (500) · request-id: masked-429-id",
		"⏺ API Error: Request rejected (500) · request-id: 429",
		"⏺ API Error: Request rejected (500) · request-id: masked:429",
		"⏺ API Error: Request rejected (500) · Internal server error",
		"⏺ API Error: Request rejected (500) · upstream job 42901 failed",
	} {
		state, ok := plugin.DetectTerminalActivity(claudeLimitStopScreen(banner, "❯\n"))
		if !ok || state != domain.ActivityIdle {
			t.Fatalf("DetectTerminalActivity(%q) = (%q, %v), want (idle, true)", banner, state, ok)
		}
	}
}

// An older API-error banner scrolled up by later activity must not read as a
// current pause (#475): only the window directly above the current composer
// is the provider's current frame. A running turn is not authoritative at
// all; a later finished turn screen-proves idle. The rule holds for every
// banner wording, so a real new turn after a limit stop lifts it even while
// the old line is still on screen (#528).
func TestDetectTerminalActivityResendFrameMustBeCurrent(t *testing.T) {
	plugin := &Plugin{}
	rule := strings.Repeat("─", 48)
	banners := map[string]string{
		"resend": "⏺ API Error: Request rejected (429) · Resend your message to try again",
		"limit":  claudeUsageLimitBanner,
	}
	tests := []struct {
		name   string
		output func(banner string) string
		want   domain.ActivityState
		wantOK bool
	}{
		{
			// The user resent; the retried turn is running. The echoed prompt
			// and its response sit between the old banner and the spinner.
			name: "old banner above a running turn",
			output: func(banner string) string {
				return banner + "\n❯ retry the merge now\n⏺ Checking the mergeability again.\n" +
					"✻ Resending… (esc to interrupt · 2s)\n" + rule + "\n❯\n" + rule
			},
			want:   "",
			wantOK: false,
		},
		{
			// The resend succeeded and a later turn finished normally.
			name: "old banner above a later idle turn",
			output: func(banner string) string {
				return banner + "\n❯ retry the merge now\n⏺ Done — merged the stack.\n✻ Worked for 8s\n" + rule + "\n❯\n" + rule +
					"\n\n  ⏵⏵ bypass permissions on (shift+tab to cycle)\n"
			},
			want:   domain.ActivityIdle,
			wantOK: true,
		},
	}
	for bannerName, banner := range banners {
		for _, tt := range tests {
			t.Run(bannerName+"/"+tt.name, func(t *testing.T) {
				state, ok := plugin.DetectTerminalActivity(tt.output(banner))
				if ok != tt.wantOK || state != tt.want {
					t.Fatalf("DetectTerminalActivity = (%q, %v), want (%q, %v)", state, ok, tt.want, tt.wantOK)
				}
			})
		}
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

func TestQuotaStopScreenEvidence(t *testing.T) {
	plugin := &Plugin{}
	now := time.Unix(100, 0)
	const banner = "HTTP 429 / [1308] Usage limit reached for 5 hour. Your limit will reset at 07:00"
	output := claudeLimitStopScreen(banner, "❯\n")
	if state, ok := plugin.DetectTerminalActivity(output); !ok || state != domain.ActivityWaitingInput {
		t.Fatalf("state=%q, ok=%t", state, ok)
	}
	if fact := plugin.TerminalRefusal(output, now); fact == nil || fact.ProviderCode != 1308 || fact.ResetAt != nil {
		t.Fatalf("fact=%+v", fact)
	}
	for _, other := range []string{
		"Documented " + banner, banner + "\n❯ retry\n⏺ Done", claudeRateLimitBanner, claudeModelPlanBanner,
		"[1308][Usage limit reached]\nAPI Error: Request rejected (429)",
	} {
		if fact := plugin.TerminalRefusal(claudeLimitStopScreen(other, "❯\n"), now); fact != nil {
			t.Fatalf("unexpected quota evidence: %+v", fact)
		}
	}
}

func TestQuotaStopQuotedAPIErrorIsNotEvidence(t *testing.T) {
	plugin := &Plugin{}
	for _, banner := range []string{
		"⏺ Example: API Error: HTTP 429 / [1308] Usage limit reached",
		"Documentation says API Error: Request rejected (429) · [1308][Usage limit reached]",
		"⏺ API Error: HTTP 500 · request masked-429-id",
	} {
		t.Run(banner, func(t *testing.T) {
			screen := claudeLimitStopScreen(banner, "❯\n")
			if got, ok := plugin.DetectTerminalActivity(screen); !ok || got != domain.ActivityIdle {
				t.Errorf("quoted example classified as %q, ok=%t", got, ok)
			}
			if f := plugin.TerminalRefusal(screen, time.Unix(100, 0)); f != nil {
				t.Fatalf("quoted example stored a quota stop: %+v", f)
			}
		})
	}
}

func TestMaya650WrappedQuoteMustNotBecomeQuotaStop(t *testing.T) {
	plugin := &Plugin{}
	const usage = "HTTP 429 / [1308] Usage limit reached"
	for _, banner := range []string{
		"⏺ Example:\n " + usage,
		"⏺ Example:\n HTTP 429 / [1302] Rate limit reached",
		"⏺ Example:\n Other text\n " + usage,
	} {
		t.Run(banner, func(t *testing.T) {
			output := claudeLimitStopScreen(banner, "❯\n")
			if got, ok := plugin.DetectTerminalActivity(output); !ok || got != domain.ActivityIdle {
				t.Errorf("wrapped quote classified as %q, ok=%t", got, ok)
			}
			if f := plugin.TerminalRefusal(output, time.Unix(100, 0)); f != nil {
				t.Errorf("wrapped quote stored a quota stop: %+v", f)
			}
		})
	}
	for _, banner := range []string{
		usage, "⏺ " + usage, "⏺ API Error:\n " + usage,
		"❯ previous prompt\n " + usage,
	} {
		t.Run(banner, func(t *testing.T) {
			output := claudeLimitStopScreen(banner, "❯\n")
			if got, ok := plugin.DetectTerminalActivity(output); !ok || got != domain.ActivityWaitingInput {
				t.Errorf("provider banner classified as %q, ok=%t", got, ok)
			}
			if f := plugin.TerminalRefusal(output, time.Unix(100, 0)); f == nil || f.ProviderCode != 1308 || f.ResetAt != nil {
				t.Errorf("missing sanitized quota stop: %+v", f)
			}
		})
	}
}

func TestMaya650WrappedExamplesAcrossErrorBranches(t *testing.T) {
	plugin := &Plugin{}
	for _, banner := range []string{
		"⏺ Example:\n\tHTTP 429 / [1308] Usage limit reached",
		"⏺ Example:\n  API Error: HTTP 429 / [1308] Usage limit reached",
		"⏺ Example:\n  API Error: Request rejected (429) · [1308][Usage limit reached]",
		"⏺ Example:\nHTTP 429 / [1308] Usage limit reached",
		"⏺ Example:\nAPI Error:\n HTTP 429 / [1308] Usage limit reached",
		"⏺ Example:\nHTTP 429 / [1302] Rate limit reached\nHTTP 429 / [1308] Usage limit reached",
	} {
		t.Run(banner, func(t *testing.T) {
			output := claudeLimitStopScreen(banner, "❯\n")
			if got, ok := plugin.DetectTerminalActivity(output); !ok || got != domain.ActivityIdle {
				t.Errorf("example classified as %q, ok=%t", got, ok)
			}
			if f := plugin.TerminalRefusal(output, time.Unix(100, 0)); f != nil {
				t.Errorf("example stored a quota stop: %+v", f)
			}
		})
	}
	for _, banner := range []string{
		"HTTP 429 / [1308] Usage limit reached",
		"API Error: HTTP 429 / [1308] Usage limit reached",
		"API Error: Request rejected (429) · [1308][Usage limit reached]",
		"⏺ API Error:\n HTTP 429 / [1308] Usage limit reached",
		"❯ previous prompt\n\tAPI Error: HTTP 429 / [1308] Usage limit reached",
		"⏺ Previous response.\n⏺ HTTP 429 / [1308] Usage limit reached",
	} {
		t.Run(banner, func(t *testing.T) {
			output := claudeLimitStopScreen(banner, "❯\n")
			if got, ok := plugin.DetectTerminalActivity(output); !ok || got != domain.ActivityWaitingInput {
				t.Errorf("standalone banner classified as %q, ok=%t", got, ok)
			}
			if f := plugin.TerminalRefusal(output, time.Unix(100, 0)); f == nil || f.ProviderCode != 1308 || f.ResetAt != nil {
				t.Errorf("missing sanitized quota stop: %+v", f)
			}
		})
	}

}

func TestQuotaStopNewerResponseBoundsScreen(t *testing.T) {
	plugin := &Plugin{}
	const old = "HTTP 429 / [1308] Usage limit reached"
	for _, tc := range []struct {
		row  string
		want domain.ActivityState
	}{
		{claudeRateLimitBanner, domain.ActivityWaitingInput},
		{"HTTP 429 / [1302] Rate limit reached for requests", domain.ActivityWaitingInput},
		{"HTTP 500 / Server error", domain.ActivityIdle},
		{"⏺ API Error:\n⏺ HTTP 429 is a status code", domain.ActivityIdle},
		{"HTTP 429 is a status code", domain.ActivityIdle},
		{"⏺ Done", domain.ActivityIdle},
	} {
		t.Run(tc.row, func(t *testing.T) {
			output := claudeLimitStopScreen(old+"\n"+tc.row, "❯\n")
			if got, ok := plugin.DetectTerminalActivity(output); !ok || got != tc.want {
				t.Errorf("state=%q ok=%v want=%q", got, ok, tc.want)
			}
			if got := plugin.TerminalRefusal(output, time.Unix(100, 0)); got != nil {
				t.Errorf("stale quota fact: %+v", got)
			}
		})
	}
}

func TestQuotaStopActiveRetry(t *testing.T) {
	plugin := &Plugin{}
	const output = "HTTP 429 / [1308] Usage limit reached\n✻ Resending… (esc to interrupt · 2s)\n────────────────────────────────\n❯\n────────────────────────────────"
	if state, ok := plugin.DetectTerminalActivity(output); ok {
		t.Errorf("active retry classified as %q", state)
	}
	if fact := plugin.TerminalRefusal(output, time.Unix(100, 0)); fact != nil {
		t.Errorf("stale quota fact: %+v", fact)
	}
}

func TestQuotaStopWrappedBanner(t *testing.T) {
	plugin := &Plugin{}
	const full = "⏺ API Error: HTTP 429 · [1308][Usage limit reached for 5 hour. Your limit will reset at 07:00]"
	// Exercise every word boundary and the unspaced provider token boundary
	// within the current three-row frame, including the work-status line.
	for i, ch := range full {
		if ch != ' ' && !strings.HasPrefix(full[i:], "][") {
			continue
		}
		name := full[:i+1]
		banner := name + "\n  " + full[i+1:]
		t.Run(name, func(t *testing.T) {
			screen := claudeLimitStopScreen(banner, "❯\n")
			if state, ok := plugin.DetectTerminalActivity(screen); !ok || state != domain.ActivityWaitingInput {
				t.Errorf("state=%q,ok=%v", state, ok)
			}
			if f := plugin.TerminalRefusal(screen, time.Unix(100, 0)); f == nil || f.ProviderCode != 1308 || f.Reason != domain.TurnRefusalUsageLimit || f.ResetAt != nil {
				t.Errorf("wrapped refusal=%+v", f)
			}
		})
	}
}
