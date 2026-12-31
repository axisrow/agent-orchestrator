package claudecode

import (
	"regexp"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/terminalui"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// DetectTerminalActivity reports idle only when Claude's rendered surface
// positively shows an idle composer: no active spinner/interrupt chrome and no
// pending provider decision frame. Anything else is not authoritative.
//
// Claude Code's durable activity is hook-driven, and a turn that dies without
// emitting its Stop hook (auth expiry, CLI crash, network loss) leaves the
// session stuck active forever. This capability is what opts the adapter into
// the activity observer's stale-active reconciliation, which screen-proves
// idle after the hook state has been quiet past its staleness limit. Claude
// intentionally does not implement ContinuousTerminalActivityDetector: hooks
// stay authoritative while they flow, and the composer draft state must never
// promote or demote sticky states on its own.
func (p *Plugin) DetectTerminalActivity(output string) (domain.ActivityState, bool) {
	plain := strings.ToLower(output)
	if strings.Contains(plain, "login expired") &&
		strings.Contains(plain, "run /login") {
		return domain.ActivityWaitingInput, true
	}
	// A turn that died on an API error — a rate or usage limit included — shows
	// Claude's API-error banner above an empty composer (#475, #528): the agent
	// waits for the user, like the expired-login prompt above. Matched only as
	// the current frame above the composer, so a banner an older turn left
	// behind stays transcript; checked before the composer proof, which the
	// empty composer under the banner would otherwise pass.
	if claudeAPIErrorFrame(output) != "" {
		return domain.ActivityWaitingInput, true
	}
	if p.InspectTerminalSurface(output).Work == ports.TerminalSurfaceWorkIdle {
		return domain.ActivityIdle, true
	}
	return "", false
}

// Some providers show the HTTP status directly instead of Claude's API Error prefix.
var claudeAPIHeaderRe = regexp.MustCompile(`(?i)^(?:⏺\s*)?api error:?$`)
var claudeAPIFrameRe = regexp.MustCompile(`(?i)^(?:⏺\s*)?api error:\s*`)
var claudeHTTPStatusRe = regexp.MustCompile(`(?i)^(?:⏺\s*)?http\s+\d{3}\b`)
var claudeRateStopRe = regexp.MustCompile(`(?i)^(?:⏺\s*)?http\s+429\s*/\s*\[1302\]\s*rate limit reached\b`)

// claudeErrorRowOwnsFrame distinguishes a foreground provider banner from
// provider-looking text in a response. Whitespace is not evidence: the
// rendered viewport can normalize tabs and wrap away indentation. An
// unmarked error row must reach a prompt/border, the start of the visible
// capture, or an explicit provider error marker through only error rows.
// Ordinary response text makes it ambiguous, so keep the composer proof.
func claudeErrorRowOwnsFrame(lines []string, status int) bool {
	// The caller has already matched the whole assembled banner. Its own
	// response marker may wrap separately from the API Error text.
	if status < 0 {
		return false
	}
	if strings.HasPrefix(strings.TrimSpace(lines[status]), "⏺") {
		return true
	}
	for status >= 0 {
		row := strings.TrimSpace(lines[status])
		if strings.HasPrefix(row, "❯") || row == "⏺" || claudeHorizontalRule(row) {
			return true
		}
		if !claudeHTTPStatusRe.MatchString(row) && !claudeAPIHeaderRe.MatchString(row) && !claudeAPIFrameRe.MatchString(row) {
			return false
		}
		if strings.HasPrefix(row, "⏺") {
			return true
		}
		status = previousClaudeSurfaceLine(lines, status)
	}
	return true
}

// claudeAPIErrorFrame returns Claude's API-error banner as the CURRENT
// turn's last row: the window directly above the current composer's upper
// border, the same region claudeActiveFrameVisible reads for a spinner. A
// banner an older turn left behind is transcript: a newer response, a running
// spinner or a decision menu all displace that window and are matched by their
// own checks instead (#475).
//
// The banner either asks the user to resend (#475), or names the limit that
// refused the turn with HTTP 429: a usage window and its reset time, a request
// rate, or a plan without the model (#528, #496). Each leaves the agent at its
// prompt until the user resends, and the quota window rolling over lifts none
// of them. Matched on the status, not the wording: read by the composer proof
// alone, the stop was a finished turn, and a ready PR then hid it.
func claudeAPIErrorFrame(output string) string {
	if claudeActiveFrameVisible(terminalSurfaceTail(output, claudeTerminalSurfaceLookbackLines)) {
		return ""
	}
	lines := terminalui.PlainTerminalLines(output)
	prompt := -1
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.HasPrefix(strings.TrimSpace(lines[i]), "❯") {
			prompt = i
			break
		}
	}
	if prompt < 0 {
		return ""
	}
	status := previousClaudeSurfaceLine(lines, prompt)
	if status >= 0 && claudeHorizontalRule(lines[status]) {
		status = previousClaudeSurfaceLine(lines, status)
	}
	if status < 0 {
		return ""
	}
	// Three rows: the turn's work-status line and the banner beside or under
	// it, or its continuation row when a narrow pane wraps it. ponytail: a
	// banner wrapped across four physical rows falls back to the composer
	// proof; hooks stay authoritative.
	window := ""
	for i := 0; i < 3 && status >= 0; i++ {
		row := strings.TrimSpace(lines[status])
		if strings.HasPrefix(row, "❯") {
			// A transcript prompt row bounds the current turn: everything
			// above it belongs to an earlier turn, banner included.
			break
		}
		// A physical wrap must preserve the provider's [code][message] token.
		if strings.HasSuffix(row, "]") && strings.HasPrefix(window, "[") {
			window = row + window
		} else {
			window = row + " " + window
		}
		// A newer HTTP response bounds the frame even without Claude's
		// API Error prefix. Require a provider banner to park the turn.
		if claudeHTTPStatusRe.MatchString(window) {
			if !claudeErrorRowOwnsFrame(lines, status) {
				return ""
			}
			above := previousClaudeSurfaceLine(lines, status)
			// A bare HTTP row can continue a wrapped API Error header.
			if above >= 0 && !strings.HasPrefix(row, "⏺") && claudeAPIHeaderRe.MatchString(strings.TrimSpace(lines[above])) {
				status = above
				continue
			}
			if domain.IsDirectUsageLimit(window) || claudeRateStopRe.MatchString(window) {
				return window
			}
			return ""
		}
		// Include the current response and its wrapped rows, but never
		// borrow an older refusal from above that response.
		if strings.HasPrefix(row, "⏺") || strings.HasPrefix(strings.ToLower(row), "api error") {
			break
		}
		status = previousClaudeSurfaceLine(lines, status)
	}
	lower := strings.ToLower(window)
	if claudeAPIFrameRe.MatchString(window) && claudeErrorRowOwnsFrame(lines, status) &&
		(strings.Contains(lower, "resend your message") || domain.ParseTurnErrorStatus(window) == 429) {
		return window
	}
	return ""
}

// TerminalActivityOptions prefers the rendered viewport over raw PTY history.
func (*Plugin) TerminalActivityOptions() ports.TerminalActivityOptions {
	return ports.TerminalActivityOptions{PreferStyledOutput: true}
}

// TerminalRefusal keeps only a provider-coded quota stop. A delayed screen
// observation cannot date a clock-only reset: it might already be yesterday's.
func (*Plugin) TerminalRefusal(output string, observedAt time.Time) *domain.TurnFailure {
	frame := strings.ToLower(claudeAPIErrorFrame(output))
	if domain.IsDirectUsageLimit(frame) {
		return &domain.TurnFailure{
			At: observedAt, Source: domain.TurnFailureSourceScreen, Code: 429,
			Reason: domain.TurnRefusalUsageLimit, ProviderCode: 1308,
		}
	}
	// A quoted example is not a provider banner; do not strip a prose
	// prefix to manufacture an authoritative API Error header.
	if !claudeAPIFrameRe.MatchString(frame) {
		return nil
	}
	if domain.ParseTurnErrorStatus(frame) != 429 {
		return nil
	}
	refusal := domain.ParseTurnRefusal(frame, "", observedAt)
	if refusal.Reason != domain.TurnRefusalUsageLimit {
		return nil
	}
	return &domain.TurnFailure{
		At: observedAt, Source: domain.TurnFailureSourceScreen, Code: 429,
		Reason: refusal.Reason, ProviderCode: refusal.ProviderCode,
	}
}
