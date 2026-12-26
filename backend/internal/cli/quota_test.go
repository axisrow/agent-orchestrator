package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/stateaudit"
)

const quotaBanner = "API Error: Request rejected (429) · [1302][Rate limit reached for requests][" + auditSentinel + "]"

func TestQuotaList(t *testing.T) {
	for _, tc := range []struct {
		name, text, terminal, reason string
	}{
		{"unwrapped", quotaBanner, "readable", "rate_limit"},
		{"wrapped", strings.Replace(quotaBanner, "for requests", "for\n  requests", 1), "readable", "rate_limit"},
		{"new turn", quotaBanner + "\n❯ retry\n⏺ done", "readable", "no_visible_quota_error"},
		{"new answer", quotaBanner + "\n⏺ done", "readable", "no_visible_quota_error"},
		{"empty", "", "empty", "unverified"},
		{"failure", "unreadable", "unreadable", "unverified"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			world, _, deps := newAuditWorld(t)
			original := deps.CommandOutput
			deps.CommandOutput = func(ctx context.Context, name string, args ...string) ([]byte, error) {
				if args[2] != "capture-pane" {
					return original(ctx, name, args...)
				}
				world.recordTmux(args)
				if tc.text == "unreadable" {
					return nil, errors.New(auditSentinel)
				}
				if tc.text == "" {
					return nil, nil
				}
				return []byte(strings.Replace(auditIdleScreen(), "Finished working on "+auditSentinel, tc.text, 1)), nil
			}
			out, stderr, err := executeCLI(t, deps, "quota", "list", "--json")
			if err != nil || strings.Contains(out+stderr, auditSentinel) {
				t.Fatalf("quota list: %v %s %s", err, out, stderr)
			}
			var report struct {
				Rows []stateaudit.QuotaRow
			}
			if err := json.Unmarshal([]byte(out), &report); err != nil {
				t.Fatal(err)
			}
			found := false
			for _, r := range report.Rows {
				if r.SessionID != "t-1" {
					continue
				}
				found = true
				if r.Reason != tc.reason || r.Terminal != tc.terminal || (tc.reason == "rate_limit" && (r.HTTPStatus != 429 || r.ProviderCode != 1302)) {
					t.Fatalf("unexpected row %+v", r)
				}
			}
			if !found {
				t.Fatalf("missing worker: %s", out)
			}
			assertAuditReadOnly(t, world, "ao")
		})
	}
}

func TestQuotaListStructuredStopWithoutTerminal(t *testing.T) {
	cfg := setConfigEnv(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/sessions" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"sessions":[{"id":"demo","kind":"worker","harness":"claude-code","status":"idle","activity":{"state":"idle"},"turnFailure":{"code":429,"providerCode":1302,"class":"PRIVATE_ID"}}]}`)
	}))
	defer server.Close()
	writeRunFileFor(t, cfg, server)
	out, stderr, err := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, "quota", "list")
	if err != nil || strings.Contains(out+stderr, "PRIVATE_ID") || strings.Join(strings.Fields(out), " ") != "SESSION TERMINAL REASON HTTP PROVIDER demo unreadable rate_limit 429 1302" {
		t.Fatalf("quota list: %v %s %s", err, out, stderr)
	}
}
