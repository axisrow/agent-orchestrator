package cli

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

// The explicit stop path must request inspection and surface the existing
// error envelope rather than silently asking the daemon to destroy workers.
func TestRequestShutdownActiveGuard(t *testing.T) {
	var query string
	c := &commandContext{deps: Deps{HTTPClient: &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		query = r.URL.RawQuery
		return &http.Response{StatusCode: http.StatusConflict, Body: io.NopCloser(strings.NewReader(`{"error":"conflict","code":"ACTIVE_WORKERS_RUNNING","message":"cannot stop daemon while worker sessions are active: demo-1","requestId":"req-123"}`))}, nil
	})}}.withDefaults()}
	err := c.requestShutdown(context.Background(), 1234)
	if query != "checkActiveWorkers=true" {
		t.Errorf("shutdown query = %q, want checkActiveWorkers=true", query)
	}
	if err == nil || !strings.Contains(err.Error(), "demo-1") || !strings.Contains(err.Error(), "ACTIVE_WORKERS_RUNNING") || !strings.Contains(err.Error(), "req-123") {
		t.Errorf("err = %v; want active session and request ID", err)
	}
}
