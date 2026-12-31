package cli

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/harnessendpoint"
)

func TestRemoteEndpointPinnedOperation(t *testing.T) {
	const secret = "synthetic-" + "profile-secret"
	const header = `{"expectHost":"one","agentId":"claude-code","action":"save"}` + "\n"
	for _, tc := range []string{"save", "wrong host", "wrong agent", "uninstalled", "blocked", "arbitrary", "catalog error"} {
		t.Run(tc, func(t *testing.T) {
			var out bytes.Buffer
			writes := 0
			read := func(_ context.Context, method, path string, body, reply any, headers map[string]string) error {
				if path == "/api/v1/identity" {
					id := reply.(*localIdentity)
					id.APIVersion = 1
					id.HostID = "one"
					if tc == "wrong host" {
						id.HostID = "other"
					}
					return nil
				}
				if headers["X-AO-Expected-Host-ID"] != "one" || path != "/api/v1/agents/claude-code/endpoint" {
					t.Fatal("wrong target")
				}
				if tc == "uninstalled" {
					return errors.New("missing")
				}
				result := reply.(*endpointReply)
				result.HostID = "one"
				result.AgentID = "claude-code"
				result.Endpoint = &harnessendpoint.Status{}
				if tc == "blocked" {
					result.HostID = "other"
				}
				if method != http.MethodGet {
					writes++
					if method != "PUT" || body.(harnessendpoint.Input).APIKey != secret || !strings.Contains(out.String(), `"ready":true`) {
						t.Fatal("wrong request")
					}
					if tc == "catalog error" {
						return apiResponseError{ErrorBody: apiError{Code: "AGENT_ENDPOINT_KEY_REJECTED", Message: secret}}
					}
				}
				return nil
			}
			request := header + `{"apiKey":"` + secret + `"}` + "\n"
			if tc == "wrong agent" {
				request = strings.Replace(request, "claude-code", "codex", 1)
			}
			if tc == "arbitrary" {
				request = header + `{"command":"anything"}` + "\n"
			}
			err := relayEndpoint(t.Context(), strings.NewReader(request), &out, read)
			ok := tc == "save" || tc == "catalog error"
			if ok != (err == nil) || ok != (writes == 1) || strings.Contains(out.String(), secret) {
				t.Fatal("unverified write, secret leak, or rejected valid profile")
			}
			if tc == "catalog error" && !strings.Contains(out.String(), "AGENT_ENDPOINT_KEY_REJECTED") {
				t.Fatal("lost error")
			}
			if !ok && tc != "arbitrary" && out.Len() != 0 {
				t.Fatal("asked for credentials before verification")
			}
		})
	}
}
