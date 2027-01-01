package httpd

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// TestShutdownGuard verifies that POST /shutdown only fires for a trusted local
// caller: a loopback Host with no Origin header. A cross-site Origin or a
// non-loopback (DNS-rebinding) Host must be rejected without triggering the
// shutdown side effect.
func TestShutdownGuard(t *testing.T) {
	cases := []struct {
		name       string
		host       string
		origin     string
		wantStatus int
		wantFired  bool
	}{
		{name: "loopback no origin", host: "127.0.0.1:3001", wantStatus: http.StatusAccepted, wantFired: true},
		{name: "localhost no origin", host: "localhost:3001", wantStatus: http.StatusAccepted, wantFired: true},
		{name: "cross-site origin", host: "127.0.0.1:3001", origin: "https://evil.example", wantStatus: http.StatusForbidden, wantFired: false},
		{name: "rebinding host", host: "evil.example", wantStatus: http.StatusForbidden, wantFired: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fired := make(chan struct{}, 1)
			r := NewRouterWithControl(config.Config{}, discardLogger(), nil, APIDeps{}, ControlDeps{
				RequestShutdown: func() { fired <- struct{}{} },
			})

			req := httptest.NewRequest(http.MethodPost, "http://"+tc.host+"/shutdown", nil)
			req.Host = tc.host
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantStatus)
			}
			if tc.wantFired {
				select {
				case <-fired:
				case <-time.After(time.Second):
					t.Fatal("shutdown did not fire")
				}
			} else {
				select {
				case <-fired:
					t.Fatal("shutdown fired")
				default:
				}
			}
		})
	}
}

// Legacy teardown requests are guarded but cannot activate unverified kills.
// Daemon replacement is still a non-destructive shutdown.
func TestShutdownTeardownChildrenControl(t *testing.T) {
	cases := []struct {
		name           string
		url            string
		origin         string
		wantStatus     int
		wantFired      bool
		wantTeardown   bool
		wantResponseOn string
	}{
		{name: "plain shutdown stays non-destructive", url: "/shutdown", wantStatus: http.StatusAccepted, wantFired: true, wantTeardown: false},
		{name: "teardown marker", url: "/shutdown?teardown=children", wantStatus: http.StatusAccepted, wantFired: true, wantTeardown: false},
		{name: "unknown teardown value is ignored", url: "/shutdown?teardown=bogus", wantStatus: http.StatusAccepted, wantFired: true, wantTeardown: false},
		{name: "teardown marker from browser is forbidden", url: "/shutdown?teardown=children", origin: "https://evil.example", wantStatus: http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fired := make(chan string, 1)
			r := NewRouterWithControl(config.Config{}, discardLogger(), nil, APIDeps{}, ControlDeps{
				RequestShutdown:             func() { fired <- "plain" },
				RequestShutdownWithTeardown: func() { fired <- "teardown" },
				ActiveWorkers:               func(context.Context) ([]domain.SessionID, error) { return nil, nil },
			})

			req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:3001"+tc.url, nil)
			req.Host = "127.0.0.1:3001"
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantStatus)
			}
			if tc.wantStatus != http.StatusAccepted {
				select {
				case got := <-fired:
					t.Fatalf("forbidden shutdown fired as %q", got)
				default:
				}
				return
			}
			select {
			case got := <-fired:
				want := "plain"
				if tc.wantTeardown {
					want = "teardown"
				}
				if got != want {
					t.Fatalf("shutdown fired as %q, want %q", got, want)
				}
			case <-time.After(time.Second):
				t.Fatal("shutdown did not fire")
			}
			var body map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			_, hasMarker := body["teardown"]
			if hasMarker != tc.wantTeardown {
				t.Fatalf("response teardown marker = %v, want %v (%#v)", hasMarker, tc.wantTeardown, body)
			}
		})
	}
}

func TestShutdownActiveWorkerGuard(t *testing.T) {
	for _, tc := range []struct {
		name, path, origin  string
		active              []domain.SessionID
		inspectErr          error
		unavailable         bool
		status, inspections int
		code                string
	}{
		{name: "active", path: "/shutdown?checkActiveWorkers=true", active: []domain.SessionID{"demo-1", "demo-2"}, status: 409, inspections: 1, code: "ACTIVE_WORKERS_RUNNING"},
		{name: "legacy active", path: "/shutdown?teardown=children", active: []domain.SessionID{"demo-1"}, status: 409, inspections: 1, code: "ACTIVE_WORKERS_RUNNING"},
		{name: "store failure", path: "/shutdown?checkActiveWorkers=true", inspectErr: errors.New("private detail"), status: 500, inspections: 1, code: "ACTIVE_WORKERS_CHECK_FAILED"},
		{name: "missing inspector", path: "/shutdown?checkActiveWorkers=true", unavailable: true, status: 500, code: "ACTIVE_WORKERS_CHECK_FAILED"},
		{name: "no active", path: "/shutdown?checkActiveWorkers=true", status: 202, inspections: 1},
		{name: "legacy no active", path: "/shutdown?teardown=children", status: 202, inspections: 1},
		{name: "replacement with active", path: "/shutdown", active: []domain.SessionID{"demo-1"}, status: 202},
		{name: "blocked browser", path: "/shutdown?checkActiveWorkers=true", origin: "https://evil.example", status: 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fired := make(chan string, 2)
			n := 0
			deps := ControlDeps{RequestShutdown: func() { fired <- "plain" }, RequestShutdownWithTeardown: func() { fired <- "teardown" }}
			if !tc.unavailable {
				deps.ActiveWorkers = func(context.Context) ([]domain.SessionID, error) { n++; return tc.active, tc.inspectErr }
			}
			r := NewRouterWithControl(config.Config{}, discardLogger(), nil, APIDeps{}, deps)
			req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:3001"+tc.path, nil)
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			if rec.Code != tc.status || n != tc.inspections {
				t.Fatalf("status=%d inspections=%d, want %d/%d (%s)", rec.Code, n, tc.status, tc.inspections, rec.Body.String())
			}
			if tc.code != "" && !strings.Contains(rec.Body.String(), tc.code) {
				t.Fatalf("missing code: %s", rec.Body.String())
			}
			for _, id := range tc.active {
				if tc.status == 409 && !strings.Contains(rec.Body.String(), string(id)) {
					t.Fatalf("missing ID %q: %s", id, rec.Body.String())
				}
			}
			if strings.Contains(rec.Body.String(), "private detail") {
				t.Fatal("leaked inspection error")
			}
			if tc.status == 202 {
				select {
				case got := <-fired:
					if got != "plain" {
						t.Fatalf("destructive callback fired: %q", got)
					}
				case <-time.After(time.Second):
					t.Fatal("missing shutdown")
				}
			} else {
				select {
				case got := <-fired:
					t.Fatalf("refusal fired shutdown: %q", got)
				case <-time.After(30 * time.Millisecond):
				}
			}
		})
	}
}
