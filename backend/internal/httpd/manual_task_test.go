package httpd

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/controllers"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

type manualTaskFake struct {
	controllers.SessionService
	calls []ports.SpawnConfig
}

func (s *manualTaskFake) Spawn(_ context.Context, cfg ports.SpawnConfig) (domain.Session, int, int, error) {
	s.calls = append(s.calls, cfg)
	return domain.Session{SessionRecord: domain.SessionRecord{ID: "p-1", ProjectID: "p", Metadata: domain.SessionMetadata{RuntimeLaunchID: "manual-claude-1"}}}, 0, 0, nil
}

func TestManualTaskScope(t *testing.T) {
	for _, tc := range []struct {
		name, allowed, host, origin, body string
		status                            int
	}{
		{"valid", "p", "h1", "", `{"projectId":"p","requestId":"nonce"}`, 201},
		{"not enabled", "", "h1", "", `{"projectId":"p","requestId":"nonce"}`, 403},
		{"wrong host", "p", "h2", "", `{"projectId":"p","requestId":"nonce"}`, 403},
		{"browser", "p", "h1", "app://renderer", `{"projectId":"p","requestId":"nonce"}`, 403},
		{"wrong project", "p", "h1", "", `{"projectId":"q","requestId":"nonce"}`, 400},
		{"prompt forbidden", "p", "h1", "", `{"projectId":"p","requestId":"nonce","prompt":"run"}`, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AO_QA_CLAUDE_PROJECT", tc.allowed)
			fake := &manualTaskFake{}
			handler := manualClaudeSpawn(APIDeps{HostID: "h1", Sessions: fake})
			req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/internal/manual-claude/spawn", strings.NewReader(tc.body))
			req.Header.Set("X-AO-Expected-Host-ID", tc.host)
			req.Header.Set("Origin", tc.origin)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			if w.Code != tc.status || (len(fake.calls) == 1) != (tc.status == 201) {
				t.Fatalf("status=%d calls=%d body=%s", w.Code, len(fake.calls), w.Body.String())
			}
			if tc.status == 201 {
				cfg := fake.calls[0]
				if !cfg.ManualClaude || cfg.ProjectID != "p" || cfg.TargetHostID != "h1" || cfg.TaskRole != domain.TaskRoleQA || cfg.Harness != domain.HarnessClaudeCode || cfg.RequestedMode != domain.SessionModeTUI || cfg.Prompt != "" || cfg.ClientRequestID == "" || cfg.ClientRequestHash == "" || !strings.Contains(w.Body.String(), `"sessionId":"p-1"`) {
					t.Fatal("manual task does not reuse fenced, idempotent spawn")
				}
			}
		})
	}
}
