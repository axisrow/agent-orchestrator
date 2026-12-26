package controllers_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd"
	sessionsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/session"
)

// fixedScmProxySource stands in for the settings service on ScmProxy.
type fixedScmProxySource struct {
	url string
}

func (s fixedScmProxySource) ScmProxyURL(_ context.Context) string { return s.url }

// During a degraded proxy window every layer fails with the same TLS timeout
// text, so the SCM_UNAVAILABLE message must name the active layer (#411).
func TestSCMUnavailableMessageNamesActiveLayer(t *testing.T) {
	clearProxyEnv := func(t *testing.T) {
		t.Helper()
		for _, key := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
			t.Setenv(key, "")
		}
	}
	build := func(t *testing.T, src fixedScmProxySource) *httptest.Server {
		t.Helper()
		svc := newFakeSessionService()
		svc.claimErr = &sessionsvc.ClaimReadError{Attempts: 2, Err: sessionsvc.ErrSCMUnavailable}
		log := slog.New(slog.NewTextHandler(io.Discard, nil))
		deps := httpd.APIDeps{Sessions: svc, ScmProxy: src}
		srv := httptest.NewServer(httpd.NewRouterWithControl(config.Config{AllowedOrigins: []string{"app://renderer", "http://localhost:5173"}}, log, nil, deps, httpd.ControlDeps{}))
		t.Cleanup(srv.Close)
		return srv
	}

	t.Run("explicit setting", func(t *testing.T) {
		srv := build(t, fixedScmProxySource{url: "socks5h://127.0.0.1:10808"})
		body, status, _ := doRequest(t, srv, "POST", "/api/v1/sessions/ao-1/pr/claim", `{"pr":"142"}`)
		if status != http.StatusServiceUnavailable {
			t.Fatalf("status = %d", status)
		}
		if !strings.Contains(string(body), "2 attempts, retry exhausted. No retry scheduled") || !strings.Contains(string(body), "SCM_UNAVAILABLE") || !strings.Contains(string(body), "active proxy layer: setting") {
			t.Fatalf("body does not name the setting layer: %s", body)
		}
	})

	t.Run("environment", func(t *testing.T) {
		clearProxyEnv(t)
		t.Setenv("HTTPS_PROXY", "http://127.0.0.1:8118")
		srv := build(t, fixedScmProxySource{url: ""})
		body, _, _ := doRequest(t, srv, "POST", "/api/v1/sessions/ao-1/pr/claim", `{"pr":"142"}`)
		if !strings.Contains(string(body), "active proxy layer: env") {
			t.Fatalf("body does not name the env layer: %s", body)
		}
	})

	t.Run("no source wired keeps the plain message", func(t *testing.T) {
		svc := newFakeSessionService()
		svc.claimErr = sessionsvc.ErrSCMUnavailable
		srv := newSessionTestServer(t, svc)
		body, _, _ := doRequest(t, srv, "POST", "/api/v1/sessions/ao-1/pr/claim", `{"pr":"142"}`)
		if !strings.Contains(string(body), `"SCM unavailable"`) {
			t.Fatalf("layerless body changed shape: %s", body)
		}
		if strings.Contains(string(body), "active proxy layer") {
			t.Fatalf("unwired ScmProxy must not invent a layer: %s", body)
		}
	})
}
