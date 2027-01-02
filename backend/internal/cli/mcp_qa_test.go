package cli

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestQAMCPBindsSubmissionToLinkedSessionAndSHA(t *testing.T) {
	got := newQAFakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/sessions/worker/qa":
			fmt.Fprintf(w, `{"runs":[{"id":"pass","qaSessionId":"qa-1","prUrl":%q,"targetSha":%q}]}`, qaTestPR, qaTestSHA)
		case "/api/v1/sessions/worker/qa/submit":
			fmt.Fprintf(w, `{"run":{"id":"pass","verdict":"passed","prUrl":%q,"targetSha":%q}}`, qaTestPR, qaTestSHA)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
	})
	args := map[string]any{"workerId": "worker", "runId": "pass", "scenarios": []any{map[string]any{"outcome": "passed"}}}
	flags := []string{"--qa-sha", qaTestSHA}
	for _, tc := range []struct{ session, sha string }{
		{"qa-2", qaTestSHA}, {"qa-1", strings.Repeat("a", 40)}, {"", qaTestSHA},
	} {
		t.Setenv("AO_SESSION_ID", tc.session)
		reply := runMCPWithFlags(t, []string{"--qa-sha", tc.sha}, mcpCall("qa_submit", args))[0]
		if !reply.Result.IsError || strings.HasPrefix(*got, "POST ") {
			t.Fatal("cross-session or cross-commit QA submission")
		}
	}
	t.Setenv("AO_SESSION_ID", "qa-1")
	args["workerId"] = "../x"
	if reply := runMCPWithFlags(t, flags, mcpCall("qa_submit", args))[0]; !reply.Result.IsError {
		t.Fatal("unsafe worker ID")
	}
	args["workerId"] = "worker"
	replies := runMCPWithFlags(t, flags, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, mcpCall("html_render", nil), mcpCall("qa_submit", args))
	if tools := replies[0].Result.Tools; len(tools) != 1 || tools[0].Name != "qa_submit" || replies[1].Error == nil {
		t.Fatalf("unexpected QA tools: %+v", tools)
	}
	if res := replies[2].Result; res.IsError || len(res.Content) != 1 || !strings.Contains(res.Content[0].Text, "recorded passed QA result") {
		t.Fatalf("submit: %+v", replies[2])
	}
	if !strings.HasPrefix(*got, "POST /api/v1/sessions/worker/qa/submit ") || !strings.Contains(*got, qaTestSHA) || !strings.Contains(*got, qaTestPR) {
		t.Fatalf("unexpected submit %s", *got)
	}
	if reply := runMCP(t, mcpCall("qa_submit", args))[0]; reply.Error == nil {
		t.Fatal("ordinary chat received a QA tool")
	}
}

func TestQAMCPRejectsDaemonRedirects(t *testing.T) {
	newQAFakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/sessions/worker/qa" {
			t.Errorf("QA followed a redirect to %s", r.URL.Path)
			return
		}
		http.Redirect(w, r, "/unapproved", http.StatusFound)
	})
	t.Setenv("AO_SESSION_ID", "qa-1")
	args := map[string]any{"workerId": "worker", "runId": "pass"}
	if reply := runMCPWithFlags(t, []string{"--qa-sha", qaTestSHA}, mcpCall("qa_submit", args))[0]; !reply.Result.IsError {
		t.Fatal("unverified report was accepted")
	}
}

func TestQAMCPStandOnlyReadsTheApprovedLocalBuild(t *testing.T) {
	setConfigEnv(t)
	t.Setenv("AO_SESSION_ID", "qa-1")
	for _, state := range []string{"ready", "wrong-sha", "redirect", "offline", "unavailable", "too-large"} {
		t.Run(state, func(t *testing.T) {
			stand := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.RequestURI != "/" || r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
					t.Errorf("unexpected request: %s %s", r.Method, r.RequestURI)
				}
				w.Header().Set("X-AO-QA-SHA", qaTestSHA)
				switch state {
				case "wrong-sha":
					w.Header().Set("X-AO-QA-SHA", strings.Repeat("a", 40))
				case "redirect":
					http.Redirect(w, r, "/different", http.StatusFound)
					return
				case "unavailable":
					w.WriteHeader(http.StatusServiceUnavailable)
				case "too-large":
					fmt.Fprint(w, strings.Repeat("x", 10000))
				}
				fmt.Fprint(w, "synthetic cart")
			}))
			defer stand.Close()
			if state == "offline" {
				stand.Close()
			}
			port := strings.TrimPrefix(stand.URL, "http://127.0.0.1:")
			flags := []string{"--qa-sha", qaTestSHA, "--qa-stand-port", port}
			replies := runMCPWithFlags(t, flags, mcpCall("qa_stand", map[string]any{"url": "http://127.0.0.1:1/other"}), mcpCall("qa_stand", map[string]any{}))
			if !replies[0].Result.IsError {
				t.Fatal("accepted agent-supplied URL")
			}
			res := replies[1].Result
			if state == "ready" {
				if res.IsError || len(res.Content) != 1 || !strings.Contains(res.Content[0].Text, "synthetic cart") {
					t.Fatal("local stand not reachable")
				}
			} else if !res.IsError || len(res.Content) != 1 || !strings.Contains(res.Content[0].Text, "blocked") || strings.Contains(res.Content[0].Text, "synthetic cart") {
				t.Fatalf("unsafe stand result: %+v", res)
			}
		})
	}
}
