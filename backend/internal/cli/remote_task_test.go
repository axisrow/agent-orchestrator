package cli

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"
)

func TestRemoteTask(t *testing.T) {
	for _, tc := range []struct {
		name, allowed, input, host string
		calls                      int
	}{
		{"accept", "p", `{"expectHost":"h1","projectId":"p","requestId":"nonce"}`, "h1", 2},
		{"not enabled", "", `{"expectHost":"h1","projectId":"p","requestId":"nonce"}`, "h1", 0},
		{"wrong project", "p", `{"expectHost":"h1","projectId":"q","requestId":"nonce"}`, "h1", 0},
		{"wrong host", "p", `{"expectHost":"h1","projectId":"p","requestId":"nonce"}`, "h2", 1},
		{"extra prompt", "p", `{"expectHost":"h1","projectId":"p","requestId":"nonce","prompt":"run"}`, "h1", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AO_QA_CLAUDE_PROJECT", tc.allowed)
			var out bytes.Buffer
			calls := 0
			err := relayRemoteTask(t.Context(), strings.NewReader(tc.input+"\n"), &out, func(_ context.Context, method, path string, body, result any, headers map[string]string) error {
				calls++
				if method == http.MethodGet && path == "/api/v1/identity" {
					*result.(*localIdentity) = localIdentity{HostID: tc.host, APIVersion: 1}
					return nil
				}
				if method != http.MethodPost || path != "/internal/manual-claude/spawn" || headers["X-AO-Expected-Host-ID"] != "h1" || body.(map[string]string)["requestId"] != "nonce" {
					t.Fatalf("unsupported call: %s %s", method, path)
				}
				*result.(*remoteTaskReply) = remoteTaskReply{HostID: "h1", ProjectID: "p", SessionID: "p-1"}
				return nil
			})
			if calls != tc.calls || (err == nil) != (tc.name == "accept") || (err == nil && !strings.Contains(out.String(), `"sessionId":"p-1"`)) {
				t.Fatalf("calls=%d, err=%v, output=%s", calls, err, out.String())
			}
		})
	}
}
