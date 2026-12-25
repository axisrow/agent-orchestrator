package cli

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/runfile"
)

func TestWriteErrorHintsFromDaemonCodes(t *testing.T) {
	cfg := setConfigEnv(t)
	if err := runfile.Write(cfg.runFile, runfile.Info{PID: os.Getpid(), Port: 3001, StartedAt: time.Unix(100, 0).UTC()}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args             []string
		path, code, hint string
	}{
		{[]string{"session", "get", "missing-1", "--json"}, "/api/v1/sessions/missing-1", "SESSION_NOT_FOUND", "list session ids with `ao session ls`"},
		{[]string{"project", "get", "missing-1"}, "/api/v1/projects/missing-1", "PROJECT_NOT_FOUND", "list project ids with `ao project ls`"},
		{[]string{"automation", "get", "missing-1"}, "/api/v1/automations/missing-1", "AUTOMATION_NOT_FOUND", "list automation ids with `ao automation list`"},
		{[]string{"session", "get", "missing-1"}, "/api/v1/sessions/missing-1", "OTHER", ""},
	} {
		t.Run(tc.code, func(t *testing.T) {
			out, errOut, err := executeCLIRoot(t, Deps{
				HTTPClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == "/internal/telemetry/cli-invoked" {
						return jsonResponse(http.StatusNoContent, ""), nil
					}
					if req.Method != http.MethodGet || req.URL.Path != tc.path {
						t.Fatalf("unexpected request %s %s", req.Method, req.URL.Path)
					}
					return jsonResponse(http.StatusNotFound, fmt.Sprintf(`{"message":"Not found","code":%q,"requestId":"req-1","details":{"source":"fixture"}}`, tc.code)), nil
				})},
				ProcessAlive: func(int) bool { return true },
			}, tc.args...)
			if out != "" || errOut != "" || ExitCode(err) != 1 {
				t.Fatalf("stdout=%q, stderr=%q, error=%v, exit=%d", out, errOut, err, ExitCode(err))
			}
			var apiErr apiResponseError
			if !errors.As(err, &apiErr) || apiErr.ErrorBody.Code != tc.code {
				t.Fatalf("typed daemon error = %v", err)
			}
			// A wrapping command error must not hide the daemon's typed hint.
			var got strings.Builder
			WriteError(&got, fmt.Errorf("lookup: %w", err))
			want := "lookup: Not found (" + tc.code + ") details: source=fixture [request req-1]"
			if tc.hint != "" {
				want += "\nhint: " + tc.hint
			}
			if got.String() != want+"\n" {
				t.Fatalf("rendered error=%q; want=%q", got.String(), want+"\n")
			}
		})
	}
}
