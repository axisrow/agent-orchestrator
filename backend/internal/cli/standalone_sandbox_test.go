package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/agentlaunch"
)

func TestStandaloneSandboxSupervisorProgress(t *testing.T) {
	path := filepath.Join(t.TempDir(), agentlaunch.StandaloneProgressFile)
	m := standaloneMonitor{path: path}
	m.record("started", 0)
	m.record("dial", 0)
	m.record("connected", 0)
	m.record("dial", 0)
	m.record("exited", 17)
	b, err := os.ReadFile(path)
	var p agentlaunch.StandaloneProgress
	if err != nil || json.Unmarshal(b, &p) != nil || p.Stage != "exited" || p.ExitCode != 17 ||
		p.RelayDials != 2 || p.RelayConnected != 1 {
		t.Fatal("lost supervisor exit or TCP connection counters")
	}
}

func TestStandaloneSandboxOnlyForwardsScopedSubmit(t *testing.T) {
	const path = "/api/v1/reviews/standalone/submit"
	const valid = `{"launchId":"this-launch","runId":"this-run","verdict":"approved","body":"ok"}`
	cfg := setReviewEnv(t)
	var calls atomic.Int32
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		body, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodPost || r.RequestURI != path || string(body) != valid ||
			r.Header.Get("Authorization") != "" || r.Header.Get("X-Forwarded-For") != "" {
			t.Error("forwarded an unscoped request")
		}
		_, _ = io.WriteString(w, `{"review":{"id":"this-run","verdict":"approved","body":"private-data"}}`)
	}))
	defer daemon.Close()
	writeRunFileFor(t, cfg, daemon)
	c := &commandContext{deps: aliveDeps().withDefaults()}
	submit := c.standaloneSubmitHandler("this-run", "this-launch")
	request := func(method, route, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, route, strings.NewReader(body))
		r.Header.Set("Authorization", "should-not-forward")
		r.Header.Set("X-Forwarded-For", "should-not-forward")
		w := httptest.NewRecorder()
		submit(w, r)
		return w
	}
	for _, tc := range []struct{ method, route, body string }{
		{"GET", path, valid},
		{"POST", "/shutdown", valid},
		{"POST", "/api/v1/sessions", valid},
		{"POST", "/api/v1/reviews/standalone", valid},
		{"POST", path + "?other", valid},
		{"POST", path + "/../submit", valid},
		{"POST", path, strings.Replace(valid, "this-launch", "other", 1)},
		{"POST", path, strings.Replace(valid, "this-run", "other", 1)},
		{"POST", path, valid + valid},
		{"POST", path, strings.TrimSuffix(valid, "}") + `,"githubReviewId":"unexpected"}`},
		{"POST", path, strings.TrimSuffix(valid, "}") + `,"unknown":true}`},
		{"POST", path, strings.Repeat(" ", 1<<20) + valid},
	} {
		if w := request(tc.method, tc.route, tc.body); w.Code != http.StatusForbidden {
			t.Errorf("%s %s returned %d", tc.method, tc.route, w.Code)
		}
	}
	if calls.Load() != 0 {
		t.Fatal("rejected request reached the daemon")
	}
	w := request("POST", path, valid)
	if w.Code != 200 || calls.Load() != 1 || !strings.Contains(w.Body.String(), "this-run") || strings.Contains(w.Body.String(), "private-data") {
		t.Fatalf("scoped submit failed: %d, calls=%d", w.Code, calls.Load())
	}
}

func TestStandaloneSandboxModelAddress(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:443", "[::1]:443", "[::ffff:127.0.0.1]:443", "169.254.169.254:443", "10.0.0.4:443", "100.64.0.1:443", "192.0.2.1:80", "invalid"} {
		if checkModelAddress("tcp", addr, nil) == nil {
			t.Errorf("accepted %q", addr)
		}
	}
	if err := checkModelAddress("tcp", "192.0.2.1:443", nil); err != nil {
		t.Fatal(err)
	}
}
