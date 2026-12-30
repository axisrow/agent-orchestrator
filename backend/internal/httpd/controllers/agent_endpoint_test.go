package controllers_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zalando/go-keyring"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/harnessendpoint"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/requestscope"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/agentauth"
)

type endpointResolver struct{}

func (endpointResolver) ResolveAgentBinary(context.Context, string) (string, error) {
	return "/fixture/claude", nil
}

func TestAgentEndpointScopeAndWriteOnly(t *testing.T) {
	keyring.MockInit()
	dir := t.TempDir()
	svc := agentauth.NewWithAgentResolver(nil, endpointResolver{}, nil, dir)
	svc.Endpoints = harnessendpoint.ForDataDir(dir, "this-host")
	var log bytes.Buffer
	h := httpd.NewRouterWithControl(config.Config{}, slog.New(slog.NewTextHandler(&log, nil)), nil, httpd.APIDeps{AgentAuth: svc, HostID: "this-host"}, httpd.ControlDeps{})
	const key = "fixture-not-a-credential"
	const valid = `{"baseUrl":"https://provider.invalid","models":["first","second"],"model":"second","apiKey":"` + key + `","authStyle":"api-key","effort":"max"}`
	const path = "/api/v1/agents/claude-code/endpoint"
	for _, tc := range []struct {
		name, method, url, host, body string
		want                          int
	}{
		{"no target", "PUT", path, "", valid, 403},
		{"wrong host", "PUT", path, "other", valid, 403},
		{"wrong harness", "PUT", "/api/v1/agents/codex/endpoint", "this-host", valid, 400},
		{"lan", "PUT", path, "this-host", valid, 403},
		{"origin", "PUT", path, "this-host", valid, 403},
		{"env", "PUT", path, "this-host", strings.TrimSuffix(valid, "}") + `,"env":{"COMMAND":"bad"}}`, 400},
		{"trailing", "PUT", path, "this-host", valid + valid, 400},
		{"save", "PUT", path, "this-host", valid, 200},
		{"wrong clear", "DELETE", path, "other", "", 403},
		{"wrong preview", "POST", path + "/models", "other", valid, 403},
		{"bad origin", "PUT", path, "this-host", `{"baseUrl":"https://second.invalid","model":"new"}`, 400},
		{"restart", "GET", path, "this-host", "", 200},
		{"native", "DELETE", path, "this-host", "", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "restart" {
				svc.Endpoints = harnessendpoint.ForDataDir(dir, "this-host")
			}
			req := httptest.NewRequest(tc.method, tc.url, strings.NewReader(tc.body))
			req.Header.Set("X-AO-Expected-Host-ID", tc.host)
			req.Header.Set("Content-Type", "application/json")
			if tc.name == "lan" {
				req = req.WithContext(requestscope.WithLAN(req.Context()))
			}
			if tc.name == "origin" {
				req.Header.Set("Origin", "https://untrusted.invalid")
			}
			response := httptest.NewRecorder()
			h.ServeHTTP(response, req)
			out, _ := io.ReadAll(response.Body)
			if bytes.Contains(out, []byte(key)) || strings.Contains(log.String(), key) || bytes.Contains(out, []byte("apiKey")) {
				t.Fatal("secret in response or log")
			}
			if response.Code != tc.want {
				t.Fatalf("HTTP %d, want %d", response.Code, tc.want)
			}
			if response.Code == http.StatusOK {
				if response.Header().Get("Cache-Control") != "no-store" {
					t.Fatal("cacheable credential management response")
				}
				if tc.name == "native" && !bytes.Contains(out, []byte(`"configured":false`)) {
					t.Fatal("native settings not restored")
				}
				if tc.name != "native" && (!bytes.Contains(out, []byte(`"model":"second"`)) || !bytes.Contains(out, []byte(`"hasApiKey":true`))) {
					t.Fatal("profile changed")
				}
			}
		})
	}
}
