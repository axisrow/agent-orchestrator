package stateaudit

import (
	"regexp"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/terminalui"
)

// Evidence codes ReadScreen returns.
const (
	codeActiveTurn        = "active_turn"
	codeDecisionFrame     = "decision_frame"
	codeLimitBanner       = "limit_banner"
	codeErrorBanner       = "error_banner"
	codeAuthBanner        = "auth_banner"
	codeIdleComposer      = "idle_composer"
	codeIdleDraft         = "idle_draft"
	codeNoComposer        = "no_composer"
	codeUnrecognized      = "screen_unrecognized"
	codeReaderUnsupported = "screen_reader_unsupported"
)

// claudePrompt is the glyph Claude Code prefixes its composer and its
// transcript prompts with.
const claudePrompt = "❯"

var (
	// apiErrorRow is Claude Code's own error frame: an assistant bullet row
	// whose whole text is the API error.
	apiErrorRow = regexp.MustCompile(`^\s*⏺\s*API Error:`)
	// httpLimitStatus is the status every rate and usage limit carries.
	httpLimitStatus = regexp.MustCompile(`\b429\b`)
	// limitWords name a provider limit in its other known banners.
	limitWords = regexp.MustCompile(`(?i)usage limit|rate[ _-]?limit|limit (?:has been |already )?reached|resend your message|overloaded`)
	// authBanner is the expired-login stop frame.
	authBanner = regexp.MustCompile(`(?i)login expired|run /login`)
	// numberedOption is one row of a Claude selection menu.
	numberedOption = regexp.MustCompile(`^\d+\.\s`)
)

// ReadScreen derives a session's working state from the rendered viewport of
// its terminal. It is the audit's own reader: it shares no matcher with the
// detector under audit, so a stop that detector does not know still shows up
// here as a disagreement.
//
// Only Claude Code has a reader. Its viewport is read from the composer up:
// only the provider's own chrome around the composer counts as state, never a
// transcript row, a tool result or quoted text. A turn that is running wins
// over anything else on the screen, so a limit error an active worker merely
// prints or retries is work, not a stop.
//
// ponytail: a stop frame whose wording is not listed here, and a finished turn
// whose only visible row is shaped exactly like a banner, both read as an idle
// composer, and as a banner, respectively. Add the wording here once it has
// been seen.
func ReadScreen(harness, viewport string) Observed {
	if harness != "claude-code" {
		return Observed{State: StateUnknown, Code: codeReaderUnsupported}
	}
	state, code := readClaudeCode(viewport)
	return Observed{State: state, Code: code}
}

func readClaudeCode(viewport string) (State, string) {
	lines := terminalui.PlainTerminalLines(viewport)
	composer := lastPromptRow(lines)
	if composer < 0 {
		return StateUnknown, codeNoComposer
	}
	switch {
	case selectionMenu(lines, composer):
		return StateNeedsInput, codeDecisionFrame
	case turnActive(lines, composer):
		return StateWorking, codeActiveTurn
	}
	if code := stopBanner(lines, composer); code != "" {
		if code == codeErrorBanner {
			// A stop on an error that is not a limit: AO leaves such a turn
			// idle on purpose, so the audit reports the frame and no verdict.
			return StateUnknown, code
		}
		return StateNeedsInput, code
	}
	// A draft is still an idle agent: no turn is running above it.
	switch composerState(viewport) {
	case terminalui.ComposerEmpty:
		return StateIdle, codeIdleComposer
	case terminalui.ComposerDraft:
		return StateIdle, codeIdleDraft
	default:
		return StateUnknown, codeUnrecognized
	}
}

// lastPromptRow is the composer: the bottom-most prompt-shaped row.
func lastPromptRow(lines []string) int {
	for i := len(lines) - 1; i >= 0; i-- {
		if isPrompt(lines[i]) {
			return i
		}
	}
	return -1
}

func isPrompt(line string) bool {
	return strings.HasPrefix(strings.TrimSpace(line), claudePrompt)
}

// promptText is what follows the prompt glyph on a prompt-shaped row.
func promptText(line string) string {
	return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), claudePrompt))
}

// selectionMenu reports a pending decision: the composer row is a numbered
// option with another option directly beside it.
func selectionMenu(lines []string, composer int) bool {
	if !numberedOption.MatchString(promptText(lines[composer])) {
		return false
	}
	return neighborIsOption(lines, composer, -1) || neighborIsOption(lines, composer, 1)
}

// neighborIsOption reports whether the first non-empty row in direction step
// is a numbered option too.
func neighborIsOption(lines []string, at, step int) bool {
	for i := at + step; i >= 0 && i < len(lines); i += step {
		if row := strings.TrimSpace(lines[i]); row != "" {
			return numberedOption.MatchString(row)
		}
	}
	return false
}

// turnActive reports the interrupt hint in the composer's own frame: the
// status row above its upper border, or the provider footer under its lower
// border. Those rows are never transcript.
func turnActive(lines []string, composer int) bool {
	if status := statusRow(lines, composer); status >= 0 && interrupt(lines[status]) {
		return true
	}
	// A narrow pane wraps the footer, so it is read as one run of words.
	return interrupt(strings.Join(lines[composer+1:], " "))
}

func interrupt(text string) bool {
	return strings.Contains(strings.ToLower(strings.Join(strings.Fields(text), " ")), "esc to interrupt")
}

// statusRow is the first non-empty row above the composer, past its border.
func statusRow(lines []string, composer int) int {
	status := previousRow(lines, composer)
	if status >= 0 && horizontalRule(lines[status]) {
		status = previousRow(lines, status)
	}
	return status
}

func previousRow(lines []string, before int) int {
	for i := before - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) != "" {
			return i
		}
	}
	return -1
}

func horizontalRule(line string) bool {
	line = strings.TrimSpace(line)
	return len([]rune(line)) >= 8 && strings.Trim(line, "─") == ""
}

// stopBanner looks for the frame that ended the current turn: the rows between
// the previous turn's prompt and the composer, nearest first. A banner an
// older turn left above a newer prompt is transcript, not a current stop.
func stopBanner(lines []string, composer int) string {
	start := 0
	for i := composer - 1; i >= 0; i-- {
		if isPrompt(lines[i]) && promptText(lines[i]) != "" {
			start = i + 1
			break
		}
	}
	for i := composer - 1; i >= start; i-- {
		if !isBullet(lines[i]) {
			continue
		}
		// A narrow pane wraps a banner; its continuation rows stay indented.
		row := strings.TrimSpace(lines[i])
		for j := i + 1; j < composer && lines[j] != strings.TrimSpace(lines[j]) && strings.TrimSpace(lines[j]) != ""; j++ {
			row += " " + strings.TrimSpace(lines[j])
		}
		switch {
		case apiErrorRow.MatchString(row):
			if httpLimitStatus.MatchString(row) || limitWords.MatchString(row) {
				return codeLimitBanner
			}
			return codeErrorBanner
		case authBanner.MatchString(row):
			return codeAuthBanner
		}
	}
	return ""
}

func isBullet(line string) bool {
	return strings.HasPrefix(strings.TrimSpace(line), "⏺")
}

func composerState(viewport string) terminalui.ComposerState {
	// Claude paints its own name into an empty composer at times; that label
	// is chrome, not a draft.
	const chromeLabel = "Claude Code"
	if state := terminalui.LastBorderedPromptComposerState(viewport, claudePrompt, chromeLabel); state != terminalui.ComposerUnknown {
		return state
	}
	return terminalui.LastPromptComposerState(viewport, claudePrompt, chromeLabel)
}
