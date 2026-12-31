package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestSend_WaitJSON(t *testing.T) {
	for _, tc := range []struct {
		name, mode, controller, turnState string
		oldDaemon, raceBusy               bool
		wantPost                          int32
		wantError                         string
	}{
		{name: "correlated reply", mode: "chat", controller: "ready", turnState: "completed", wantPost: 1},
		{name: "busy", mode: "chat", controller: "busy", wantError: "message was not sent"},
		{name: "old daemon", mode: "chat", controller: "ready", oldDaemon: true, wantError: "message was not sent"},
		{name: "became busy", mode: "chat", controller: "ready", raceBusy: true, wantPost: 1, wantError: "CHAT_SEND_BUSY"},
		{name: "terminal", mode: "tui", controller: "ready", wantError: "message was not sent"},
		{name: "provider quota failure", mode: "chat", controller: "ready", turnState: "failed", wantPost: 1, wantError: "without a confirmed reply"},
		{name: "stale reply times out", mode: "chat", controller: "ready", turnState: "running", wantPost: 1, wantError: "waiting stopped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AO_SESSION_ID", "")
			cfg := setConfigEnv(t)
			var posts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				const path = "/api/v1/sessions/demo-1/conversation"
				switch {
				case r.Method == http.MethodGet && r.URL.Path == path && r.URL.Query().Get("limit") == "1":
					fmt.Fprintf(w, `{"mode":%q,"controller":%q,"supportsRequireIdle":%t,"turns":[{"id":"old","state":"completed"}]}`, tc.mode, tc.controller, !tc.oldDaemon)
				case r.Method == http.MethodPost && r.URL.Path == path+"/messages":
					posts.Add(1)
					var req sendWaitAPIRequest
					if json.NewDecoder(r.Body).Decode(&req) != nil || req.Text != "hello" || req.ClientMessageID == "" || !req.RequireIdle {
						t.Errorf("wrong send request: %+v", req)
					}
					if tc.raceBusy {
						w.WriteHeader(http.StatusConflict)
						fmt.Fprint(w, `{"error":"conflict","code":"CHAT_SEND_BUSY","message":"message was not sent"}`)
						return
					}
					w.WriteHeader(http.StatusAccepted)
					fmt.Fprint(w, `{"turnId":"new","state":"running"}`)
				case r.Method == http.MethodGet && r.URL.Path == path && r.URL.Query().Get("limit") == "200":
					providerError := ""
					if tc.turnState == "failed" {
						providerError = "429 quota"
					}
					fmt.Fprintf(w, `{"turns":[{"id":"old","state":"completed"},{"id":"new","state":%q,"errorMessage":%q}],"messages":[{"turnId":"old","role":"assistant","text":"old reply"},{"turnId":"new","role":"user","text":"hello"},{"turnId":"new","role":"assistant","text":"new reply"}]}`, tc.turnState, providerError)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(srv.Close)
			writeRunFileFor(t, cfg, srv)
			timeout := "2s"
			if tc.turnState == "running" {
				timeout = "100ms"
			}
			out, _, err := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }},
				"send", "--session", "demo-1", "--message", "hello", "--wait", "--json", "--timeout", timeout)
			if posts.Load() != tc.wantPost {
				t.Fatalf("sent %d, want %d", posts.Load(), tc.wantPost)
			}
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) || out != "" {
					t.Fatalf("out = %q, err = %v", out, err)
				}
				return
			}
			var result sendWaitResult
			if err != nil || json.Unmarshal([]byte(out), &result) != nil || result.TurnID != "new" || result.SessionID != "demo-1" || result.Reply != "new reply" {
				t.Fatalf("out = %q, err = %v", out, err)
			}
		})
	}
}
