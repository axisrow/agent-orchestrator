package stateaudit

import (
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

const quotaMessage = "API Error: Request rejected (429) · [1302][Rate limit reached for requests][FAKE]"

func TestQuotaPhysicalWraps(t *testing.T) {
	chars := []rune(quotaMessage)
	for width := 3; width <= 100; width++ {
		var lines []string
		for i := 0; i < len(chars); i += width - 2 {
			lines = append(lines, string(chars[i:min(i+width-2, len(chars))]))
		}
		screen := idleViewport("❯ task\n⏺ " + strings.Join(lines, "\n  "))
		row := quotaRow(Row{Observed: ReadScreen("claude-code", screen)}, &Session{Harness: "claude-code"}, Screen{Text: screen})
		if row.Reason != "rate_limit" || row.ProviderCode != 1302 || row.HTTPStatus != 429 {
			t.Errorf("width %d: %+v", width, row)
		}
	}
	for _, bad := range []string{"13 02", "13020", "123"} {
		screen := idleViewport("⏺ " + strings.Replace(quotaMessage, "1302", bad, 1))
		if _, ok := screenRefusal(screen); ok {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestQuotaCurrentEvidence(t *testing.T) {
	s := worker("w", "idle")
	term := pty("w")
	banner := "⏺ " + quotaMessage
	for _, tc := range []struct {
		name           string
		failure        *domain.TurnFailure
		screen, reason string
	}{
		{"code without message", &domain.TurnFailure{Code: 429, ProviderCode: 1302}, "", "rate_limit"},
		{"hook without screen", &domain.TurnFailure{Code: 429, Class: "rate_limit"}, "", "rate_limit"},
		{"newer server error", &domain.TurnFailure{Code: 503}, idleViewport(banner), "no_visible_quota_error"},
		{"bare frame", nil, idleViewport(quotaMessage), "rate_limit"},
		{"working", nil, activeViewport(banner), "no_visible_quota_error"},
		{"quoted", nil, idleViewport("⏺ Bash(test)\n  ⎿ " + quotaMessage), "no_visible_quota_error"},
	} {
		s.TurnFailure = tc.failure
		w := world{sessions: [][]Session{{s}}, terminals: [][]Terminal{{term}}, screens: map[string]string{term.Ref: tc.screen}}
		rows, err := QuotaList(t.Context(), w.sources())
		if err != nil || len(rows) != 1 || rows[0].Reason != tc.reason {
			t.Errorf("%s: %+v %v", tc.name, rows, err)
		}
	}
	// A later successful turn consumed the stop during the scan.
	s.TurnFailure = &domain.TurnFailure{Code: 429, Reason: "rate_limit", ProviderCode: 1302}
	cleared := s
	cleared.TurnFailure = nil
	cleared.LastActivityAt = auditNow.Add(time.Second)
	w := world{sessions: [][]Session{{s}, {cleared}}, terminals: [][]Terminal{{term}}, screens: map[string]string{term.Ref: idleViewport(banner)}}
	rows, err := QuotaList(t.Context(), w.sources())
	if err != nil || len(rows) != 1 || rows[0].Reason != "unverified" {
		t.Fatalf("stale scan: %+v %v", rows, err)
	}
}
