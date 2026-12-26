package stateaudit

import (
	"context"
	"regexp"
	"strconv"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/terminalui"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// QuotaRow is limited to session identity and sanitized diagnostic facts.
type QuotaRow struct {
	SessionID    string `json:"sessionId"`
	Terminal     string `json:"terminal"`
	Reason       string `json:"reason"`
	Source       string `json:"source,omitempty"`
	HTTPStatus   int    `json:"httpStatus,omitempty"`
	ProviderCode int    `json:"providerCode,omitempty"`
}

// QuotaList uses the same read-only, two-snapshot scan as session audit.
func QuotaList(ctx context.Context, src Sources) ([]QuotaRow, error) {
	rows := []QuotaRow{}
	_, err := scan(ctx, src, func(row Row, current *Session, screen Screen) {
		if row.Class == ClassExited {
			return
		}
		rows = append(rows, quotaRow(row, current, screen))
	})
	return rows, err
}

func quotaRow(row Row, current *Session, screen Screen) QuotaRow {
	q := QuotaRow{SessionID: row.SessionID, Terminal: "unreadable", Reason: "unverified"}
	if current == nil {
		return q
	}
	if current.Harness != "claude-code" {
		q.Reason = "unsupported"
		return q
	}
	switch row.Observed.Code {
	case "", "process_exited":
	case "screen_empty":
		q.Terminal = "empty"
	case codeNoComposer, codeUnrecognized:
		q.Terminal = "unverified"
	default:
		q.Terminal = "readable"
		q.Reason = "no_visible_quota_error"
	}
	// The daemon clears its projected failure on a later successful turn.
	// A newer non-quota failure also displaces a stale terminal banner.
	f := current.TurnFailure
	if f != nil && f.Code >= 400 && f.Code < 600 {
		if f.Code != 429 {
			return q
		}
		q.Source = "turnFailure"
	} else {
		if q.Terminal != "readable" || row.Observed.State == StateWorking || row.Observed.Code == codeDecisionFrame {
			return q
		}
		code, ok := screenRefusal(screen.Text)
		if !ok {
			return q
		}
		f = &domain.TurnFailure{Code: 429, ProviderCode: code}
		q.Source = "terminal"
	}
	q.HTTPStatus = f.Code
	q.Reason = f.RefusalReason()
	if f.ProviderCode >= 1000 && f.ProviderCode <= 9999 {
		q.ProviderCode = f.ProviderCode
	}
	return q
}

// Physical wraps can split any token or replace a word boundary. Preserve
// literal spaces inside tokens so "[13 02]" never becomes a provider code.
var quotaBannerRE = func() *regexp.Regexp {
	words := strings.Fields("API Error: Request rejected (429)")
	for i, word := range words {
		chars := strings.Split(word, "")
		for j, c := range chars {
			chars[j] = regexp.QuoteMeta(c)
		}
		words[i] = strings.Join(chars, `\n*`)
	}
	return regexp.MustCompile(`(?i)^` + strings.Join(words, `\s+`) + `\s*·\s*\[((?:\n*\d){4})\n*\]\s*\[[^\[\]]+\]`)
}()

func screenRefusal(viewport string) (int, bool) {
	lines := terminalui.PlainTerminalLines(viewport)
	composer := lastPromptRow(lines)
	if composer < 0 {
		return 0, false
	}
	// Prefer the final assistant bullet. If the capture cropped the bullet,
	// accept only a banner starting the visible answer, never a later quote.
	start := 0
	for i := composer - 1; i >= 0; i-- {
		if isPrompt(lines[i]) {
			start = i + 1
			break
		}
		if isBullet(lines[i]) {
			start = i
			break
		}
	}
	frame := lines[start:composer]
	for j, line := range frame {
		frame[j] = strings.TrimSpace(line)
	}
	banner := strings.TrimSpace(strings.TrimPrefix(strings.Join(frame, "\n"), "⏺"))
	match := quotaBannerRE.FindStringSubmatch(banner)
	if match == nil {
		return 0, false
	}
	code, err := strconv.Atoi(strings.ReplaceAll(match[1], "\n", ""))
	return code, err == nil && code >= 1000
}
