package claudecode

import (
	"regexp"
	"strings"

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
	if claudeApiErrorFrameVisible(output) {
		return domain.ActivityWaitingInput, true
	}
	if p.InspectTerminalSurface(output).Work == ports.TerminalSurfaceWorkIdle {
		return domain.ActivityIdle, true
	}
	return "", false
}

// claudeRefusedTurnCodeRe matches the HTTP status of a refused turn in the
// banner row. Require status delimiters: a hyphen in a request ID is a word boundary too.
var claudeRefusedTurnCodeRe = regexp.MustCompile(`(?:^|[\s(:=])429(?:$|[\s),:;·]|\.(?:\s|$))`)

// claudeApiErrorFrameVisible reports Claude's API-error banner as the CURRENT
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
func claudeApiErrorFrameVisible(output string) bool {
	lines := terminalui.PlainTerminalLines(output)
	prompt := -1
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.HasPrefix(strings.TrimSpace(lines[i]), "❯") {
			prompt = i
			break
		}
	}
	if prompt < 0 {
		return false
	}
	status := previousClaudeSurfaceLine(lines, prompt)
	if status >= 0 && claudeHorizontalRule(lines[status]) {
		status = previousClaudeSurfaceLine(lines, status)
	}
	if status < 0 {
		return false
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
		window += " " + strings.ToLower(row)
		status = previousClaudeSurfaceLine(lines, status)
	}
	if !strings.Contains(window, "api error") {
		return false
	}
	return strings.Contains(window, "resend your message") || claudeRefusedTurnCodeRe.MatchString(window)
}
