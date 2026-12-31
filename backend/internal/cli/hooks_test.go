package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/claudecode"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/pricing"
	"github.com/aoagents/agent-orchestrator/backend/internal/runfile"
)

func TestSessionIDPattern(t *testing.T) {
	accept := []string{"ao-7", "my-project-16", "my.project-16", "a.b.c-1"}
	for _, id := range accept {
		if !sessionIDPattern.MatchString(id) {
			t.Errorf("sessionIDPattern should accept project-derived id %q (dotted project ids must stay usable)", id)
		}
	}
	reject := []string{"", ".hidden", "../evil", "a/b", "..%2f"}
	for _, id := range reject {
		if sessionIDPattern.MatchString(id) {
			t.Errorf("sessionIDPattern should reject %q", id)
		}
	}
}

type activityCapture struct {
	body string
	path string
	hits int
}

func TestClaudeSubmissionContextMatchesDurableNonce(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "qa-1")
	t.Setenv("AO_RUNTIME_LAUNCH_ID", "launch-1")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)
	previous := ""
	for i := 0; i < 2; i++ {
		stdout, _, err := executeCLI(t, Deps{
			In:           strings.NewReader(`{"session_id":"native","prompt_id":"same-running-prompt","prompt":"continue"}`),
			ProcessAlive: func(int) bool { return true },
		}, "hooks", "claude-code", "user-prompt-submit")
		if err != nil {
			t.Fatal(err)
		}
		var request setActivityAPIRequest
		var output sessionStartHookOutput
		if err := json.Unmarshal([]byte(capture.body), &request); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(stdout), &output); err != nil {
			t.Fatal(err)
		}
		if _, err := uuid.Parse(request.SubmissionID); err != nil {
			t.Fatal(err)
		}
		if request.SubmissionID == previous || output.HookSpecificOutput.HookEventName != "UserPromptSubmit" ||
			output.HookSpecificOutput.AdditionalContext != domain.NativeSubmissionContext(request.SubmissionID) {
			t.Fatalf("submission identity mismatch: request=%+v output=%+v", request, output)
		}
		previous = request.SubmissionID
	}
}

// Claude's SessionStart sub-source (startup|resume|clear|compact|fork) is the
// only durable "who restarted this conversation" fact; it must ride the
// activity signal to the daemon's observability trail (#109).
func TestClaudeSessionStartForwardsHookSource(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "qa-1")
	t.Setenv("AO_RUNTIME_LAUNCH_ID", "launch-1")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)
	for _, tc := range []struct {
		agent, payload, want string
	}{
		{"claude-code", `{"session_id":"native","source":"clear"}`, "clear"},
		{"claude-code", `{"session_id":"native","source":"resume"}`, "resume"},
		{"claude-code", `{"session_id":"native","source":"compact"}`, "compact"},
		{"claude-code", `{"session_id":"native"}`, ""},
		// Only Claude defines the SessionStart sub-source; Codex payloads with
		// a like-named field must not leak into the trail.
		{"codex", `{"session_id":"native","source":"resume"}`, ""},
	} {
		if _, _, err := executeCLI(t, Deps{
			In:           strings.NewReader(tc.payload),
			ProcessAlive: func(int) bool { return true },
		}, "hooks", tc.agent, "session-start"); err != nil {
			t.Fatal(err)
		}
		var request setActivityAPIRequest
		if err := json.Unmarshal([]byte(capture.body), &request); err != nil {
			t.Fatal(err)
		}
		if request.AgentSessionID != "native" {
			t.Fatalf("%s session-start native id = %q, want native", tc.agent, request.AgentSessionID)
		}
		if request.HookSource != tc.want {
			t.Fatalf("%s hookSource = %q, want %q", tc.agent, request.HookSource, tc.want)
		}
	}
}

func TestClaudeHookReportsNativeEntrypoint(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "qa-1")
	t.Setenv("AO_RUNTIME_LAUNCH_ID", "launch-1")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)
	for _, tc := range []struct{ agent, env, want string }{
		{"claude-code", "sdk-cli", "sdk-cli"},
		{"claude-code", "cli", "cli"},
		{"claude-code", "", ""},
		// Only Claude defines this marker; other harnesses never forward it.
		{"codex", "sdk-cli", ""},
	} {
		t.Setenv("CLAUDE_CODE_ENTRYPOINT", tc.env)
		hits := capture.hits
		if _, _, err := executeCLI(t, Deps{
			In:           strings.NewReader(`{"session_id":"native-side"}`),
			ProcessAlive: func(int) bool { return true },
		}, "hooks", tc.agent, "session-end"); err != nil {
			t.Fatal(err)
		}
		if capture.hits != hits+1 {
			t.Fatalf("%s session-end posted %d activity requests, want 1", tc.agent, capture.hits-hits)
		}
		var request setActivityAPIRequest
		if err := json.Unmarshal([]byte(capture.body), &request); err != nil {
			t.Fatal(err)
		}
		if request.Entrypoint != tc.want {
			t.Fatalf("%s entrypoint %q forwarded as %q, want %q", tc.agent, tc.env, request.Entrypoint, tc.want)
		}
	}
}

func TestClaudeHookReportsItsProcess(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "qa-1")
	t.Setenv("AO_RUNTIME_LAUNCH_ID", "launch-1")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)
	for _, tc := range []struct {
		agent, env string
		want       int
	}{
		{"claude-code", "4242", 4242},
		{"claude-code", "", 0},
		{"claude-code", "not-a-pid", 0},
		{"claude-code", "1", 0},
		// Only Claude names the process running a hook.
		{"codex", "4242", 0},
	} {
		t.Setenv("CLAUDE_PID", tc.env)
		if _, _, err := executeCLI(t, Deps{
			In:           strings.NewReader(`{"session_id":"native-1"}`),
			ProcessAlive: func(int) bool { return true },
		}, "hooks", tc.agent, "stop"); err != nil {
			t.Fatal(err)
		}
		var request setActivityAPIRequest
		if err := json.Unmarshal([]byte(capture.body), &request); err != nil {
			t.Fatal(err)
		}
		if request.ProcessID != tc.want {
			t.Fatalf("%s CLAUDE_PID %q forwarded as %d, want %d", tc.agent, tc.env, request.ProcessID, tc.want)
		}
	}
}

func TestClaudeSubmissionRetryReusesContextNonce(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "qa-1")
	t.Setenv("AO_RUNTIME_LAUNCH_ID", "launch-1")
	cfg := setConfigEnv(t)
	var requests []setActivityAPIRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request setActivityAPIRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		requests = append(requests, request)
		w.Header().Set("Content-Type", "application/json")
		if len(requests) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"code":"ACTIVITY_PROJECTION_BUSY","message":"retry","requestId":"nonce-retry"}`)
		} else {
			_, _ = io.WriteString(w, `{"ok":true}`)
		}
	}))
	defer srv.Close()
	writeRunFileFor(t, cfg, srv)
	stdout, _, err := executeCLI(t, Deps{
		In: strings.NewReader(`{"session_id":"native","prompt":"continue"}`), ProcessAlive: func(int) bool { return true },
	}, "hooks", "claude-code", "user-prompt-submit")
	if err != nil {
		t.Fatal(err)
	}
	var output sessionStartHookOutput
	if err := json.Unmarshal([]byte(stdout), &output); err != nil {
		t.Fatal(err)
	}
	if len(requests) != 2 || requests[0].SubmissionID == "" || requests[0].SubmissionID != requests[1].SubmissionID ||
		output.HookSpecificOutput.AdditionalContext != domain.NativeSubmissionContext(requests[0].SubmissionID) {
		t.Fatalf("retry changed submission identity: %+v", requests)
	}
}

func TestHookConversationFactsNativeTurnIdentity(t *testing.T) {
	for _, tt := range []struct {
		name    string
		harness domain.AgentHarness
		event   string
		payload string
		want    string
	}{
		{"prompt", domain.HarnessCodex, "user-prompt-submit", `{"prompt":"continue","turn_id":"turn-1"}`, "turn-1"},
		{"stop", domain.HarnessCodex, "stop", `{"turn_id":"turn-1"}`, "turn-1"},
		{"subagent", domain.HarnessCodex, "stop", `{"turn_id":"turn-1","agent_id":"child"}`, ""},
		{"unrelated event", domain.HarnessCodex, "post-tool-use", `{"turn_id":"turn-1"}`, ""},
		{"other provider", domain.HarnessClaudeCode, "stop", `{"turn_id":"turn-1"}`, ""},
		{"Claude prompt", domain.HarnessClaudeCode, "user-prompt-submit", `{"prompt":"continue","prompt_id":"prompt-1"}`, "prompt-1"},
		{"Claude stop", domain.HarnessClaudeCode, "stop", `{"prompt_id":"prompt-1","turn_id":"unrelated"}`, "prompt-1"},
		{"Claude subagent", domain.HarnessClaudeCode, "stop", `{"prompt_id":"prompt-1","agent_id":"child"}`, ""},
		{"Claude unrelated event", domain.HarnessClaudeCode, "post-tool-use", `{"prompt_id":"prompt-1"}`, ""},
		{"Claude missing ID", domain.HarnessClaudeCode, "stop", `{}`, ""},
		{"Claude invalid ID", domain.HarnessClaudeCode, "stop", `{"prompt_id":"bad\u001b[0mid"}`, ""},
		{"Claude oversized ID", domain.HarnessClaudeCode, "stop", `{"prompt_id":"` + strings.Repeat("a", 257) + `"}`, ""},
		{"missing ID", domain.HarnessCodex, "stop", `{}`, ""},
		{"oversized ID", domain.HarnessCodex, "stop", `{"turn_id":"` + strings.Repeat("a", 257) + `"}`, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := hookConversationFacts(tt.harness, tt.event, []byte(tt.payload)).ProviderTurnID; got != tt.want {
				t.Fatalf("turn ID = %q, want %q", got, tt.want)
			}
		})
	}
}

// activityServer accepts POST /api/v1/sessions/{id}/activity and records what
// the CLI sent. It mirrors sendServer in send_test.go.
func activityServer(t *testing.T, status int, respBody string) (*httptest.Server, *activityCapture) {
	t.Helper()
	capture := &activityCapture{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/activity") {
			http.NotFound(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		capture.body = string(body)
		capture.path = r.URL.Path
		capture.hits++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, respBody)
	}))
	t.Cleanup(srv.Close)
	return srv, capture
}

func assertActivityRequest(t *testing.T, got, want setActivityAPIRequest) {
	t.Helper()
	if got.ObservedAt.IsZero() {
		t.Fatal("hook omitted its observation time")
	}
	// The exact timestamp has a separate deterministic wire-contract test.
	got.ObservedAt = time.Time{}
	// Every hook names the agent that sent it; the value has its own test.
	if got.Harness == "" {
		t.Fatal("hook omitted the agent that sent it")
	}
	got.Harness = ""
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("body = %+v, want %+v", got, want)
	}
}

func capturedState(t *testing.T, capture *activityCapture) string {
	t.Helper()
	var req struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatalf("decode body: %v\nbody=%s", err, capture.body)
	}
	return req.State
}

func TestHooks_ReportsUsageTranscriptMetadata(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "ao-7")
	t.Setenv("ANTHROPIC_BASE_URL", "")
	t.Setenv("CLAUDE_CODE_USE_BEDROCK", "")
	t.Setenv("CLAUDE_CODE_USE_VERTEX", "")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true,"sessionId":"ao-7","state":""}`)
	writeRunFileFor(t, cfg, srv)

	_, errOut, err := executeCLI(t, Deps{
		In: strings.NewReader(`{
			"session_id":"native-7",
			"transcript_path":"/home/user/.claude/projects/p/native-7.jsonl",
			"model":"claude-sonnet",
			"agent_id":"sub-2",
			"agent_transcript_path":"/home/user/.claude/projects/p/agent-sub-2.jsonl",
			"cli_version":"9.4.1"
		}`),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "claude-code", "subagent-stop")
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr=%s", err, errOut)
	}
	var req setActivityAPIRequest
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if req.AgentSessionID != "native-7" || req.Usage == nil {
		t.Fatalf("request = %+v", req)
	}
	if req.Usage.Harness != "claude-code" ||
		req.Usage.ProviderID != "anthropic" ||
		req.Usage.TranscriptPath != "/home/user/.claude/projects/p/native-7.jsonl" ||
		req.Usage.SubagentID != "sub-2" ||
		req.Usage.SubagentTranscriptPath != "/home/user/.claude/projects/p/agent-sub-2.jsonl" {
		t.Fatalf("usage metadata = %+v", req.Usage)
	}
	if strings.Contains(capture.body, "sourceCliVersion") {
		t.Fatalf("usage request retained obsolete CLI version metadata: %s", capture.body)
	}
}

func TestClaudeHookUsageProviderHintUsesTrustedProcessRouting(t *testing.T) {
	tests := []struct {
		name    string
		baseURL string
		bedrock string
		vertex  string
		want    string
	}{
		{name: "default anthropic", want: "anthropic"},
		{name: "official anthropic api", baseURL: "https://api.anthropic.com/v1/messages", want: "anthropic"},
		{name: "official zai api", baseURL: "https://api.z.ai/api/anthropic", want: "zai"},
		{name: "bedrock precedence", baseURL: "https://custom.invalid", bedrock: "1", want: "bedrock"},
		{name: "vertex precedence", baseURL: "https://api.z.ai", vertex: "true", want: "vertex_ai"},
		// A route AO cannot name is still a route. Reporting silence would make
		// it indistinguishable from "no hook has run", which is what lets the
		// legacy repairer fall back to the model that answered — and that
		// fallback would bill a proxied session at Anthropic list rates.
		{name: "conflicting flags", bedrock: "1", vertex: "1", want: pricing.UnidentifiedBillingRoute},
		{name: "unknown custom route", baseURL: "https://token:secret@custom.invalid/v1",
			want: pricing.UnidentifiedBillingRoute},
		{name: "unparseable base url", baseURL: "://nonsense", want: pricing.UnidentifiedBillingRoute},
		{name: "non http scheme", baseURL: "ftp://example.com", want: pricing.UnidentifiedBillingRoute},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("ANTHROPIC_BASE_URL", test.baseURL)
			t.Setenv("CLAUDE_CODE_USE_BEDROCK", test.bedrock)
			t.Setenv("CLAUDE_CODE_USE_VERTEX", test.vertex)
			t.Setenv("ANTHROPIC_API_KEY", "credential-must-not-persist")
			got := hookUsageMetadata("claude-code", []byte(`{"transcript_path":"/tmp/transcript.jsonl"}`))
			if got == nil || got.ProviderID != test.want {
				t.Fatalf("usage metadata = %+v, want provider %q", got, test.want)
			}
			encoded, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			if test.baseURL != "" && strings.Contains(string(encoded), test.baseURL) ||
				strings.Contains(string(encoded), "credential-must-not-persist") || strings.Contains(string(encoded), "secret") {
				t.Fatalf("usage metadata persisted routing secret or URL: %s", encoded)
			}
		})
	}

	t.Setenv("ANTHROPIC_BASE_URL", "https://api.z.ai")
	if got := hookUsageMetadata("codex", []byte(`{"transcript_path":"/tmp/rollout.jsonl"}`)); got == nil || got.ProviderID != "" {
		t.Fatalf("Codex inherited Claude routing hint: %+v", got)
	}
}

func capturedAgentSessionID(t *testing.T, capture *activityCapture) string {
	t.Helper()
	var req struct {
		AgentSessionID string `json:"agentSessionId"`
	}
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatalf("decode body: %v\nbody=%s", err, capture.body)
	}
	return req.AgentSessionID
}

func TestHooks_ReviewerRoutesToReviewActivity(t *testing.T) {
	t.Setenv("AO_REVIEW_SESSION_ID", "review-7")
	t.Setenv("AO_REVIEW_WORKER_SESSION_ID", "worker-7")
	t.Setenv("AO_REVIEW_HARNESS", "codex")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true,"reviewSessionId":"review-7"}`)
	writeRunFileFor(t, cfg, srv)

	_, errOut, err := executeCLI(t, Deps{
		In:           strings.NewReader(`{"session_id":"codex-native-1"}`),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "codex", "session-start")
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr=%s", err, errOut)
	}
	if capture.path != "/api/v1/reviews/review-7/activity" {
		t.Fatalf("path = %q, want /api/v1/reviews/review-7/activity", capture.path)
	}
	if got := capturedAgentSessionID(t, capture); got != "codex-native-1" {
		t.Fatalf("agentSessionId = %q, want codex-native-1", got)
	}
}

func TestHooks_ReviewerActivityOmitsToolCorrelationFields(t *testing.T) {
	t.Setenv("AO_REVIEW_SESSION_ID", "review-7")
	t.Setenv("AO_REVIEW_WORKER_SESSION_ID", "worker-7")
	t.Setenv("AO_REVIEW_HARNESS", "claude-code")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true,"reviewSessionId":"review-7"}`)
	writeRunFileFor(t, cfg, srv)

	_, errOut, err := executeCLI(t, Deps{
		In:           strings.NewReader(`{"tool_name":"Bash","tool_use_id":"toolu_42","tool_response":"ok"}`),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "claude-code", "post-tool-use")
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr=%s", err, errOut)
	}
	if capture.path != "/api/v1/reviews/review-7/activity" {
		t.Fatalf("path = %q, want /api/v1/reviews/review-7/activity", capture.path)
	}
	var req map[string]any
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatalf("decode body: %v\nbody=%s", err, capture.body)
	}
	if _, ok := req["toolName"]; ok {
		t.Fatalf("reviewer activity included toolName: body=%s", capture.body)
	}
	if _, ok := req["toolUseId"]; ok {
		t.Fatalf("reviewer activity included toolUseId: body=%s", capture.body)
	}
}

func TestHooks_ReviewerRoutingTakesPrecedenceOverWorkerSession(t *testing.T) {
	t.Setenv("AO_REVIEW_SESSION_ID", "review-7")
	t.Setenv("AO_REVIEW_WORKER_SESSION_ID", "worker-context-only")
	t.Setenv("AO_SESSION_ID", "worker-7")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)

	_, errOut, err := executeCLI(t, Deps{
		In:           strings.NewReader(`{"session_id":"codex-native-1"}`),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "codex", "session-start")
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr=%s", err, errOut)
	}
	if capture.path != "/api/v1/reviews/review-7/activity" {
		t.Fatalf("path = %q, want reviewer route", capture.path)
	}
}

func TestHooks_ReviewWorkerSessionIDDoesNotRouteWithoutReviewSessionID(t *testing.T) {
	t.Setenv("AO_REVIEW_WORKER_SESSION_ID", "worker-context-only")
	t.Setenv("AO_SESSION_ID", "")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)

	_, errOut, err := executeCLI(t, Deps{
		In:           strings.NewReader(`{"session_id":"codex-native-1"}`),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "codex", "session-start")
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr=%s", err, errOut)
	}
	if capture.hits != 0 {
		t.Fatalf("review worker context routed unexpectedly: path=%q body=%s", capture.path, capture.body)
	}
}

func TestHooks_NotificationReportsBlocked(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "ao-7")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true,"sessionId":"ao-7","state":"blocked"}`)
	writeRunFileFor(t, cfg, srv)

	_, errOut, err := executeCLI(t, Deps{
		In:           strings.NewReader(`{"notification_type":"permission_prompt"}`),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "claude-code", "notification")
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr=%s", err, errOut)
	}
	if capture.path != "/api/v1/sessions/ao-7/activity" {
		t.Errorf("path = %q, want /api/v1/sessions/ao-7/activity", capture.path)
	}
	if got := capturedState(t, capture); got != "blocked" {
		t.Errorf("state = %q, want blocked", got)
	}
}

func TestHooks_IdlePromptReportsIdle(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "ao-7")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true,"sessionId":"ao-7","state":"idle"}`)
	writeRunFileFor(t, cfg, srv)

	_, errOut, err := executeCLI(t, Deps{
		In:           strings.NewReader(`{"notification_type":"idle_prompt"}`),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "claude-code", "notification")
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr=%s", err, errOut)
	}
	if got := capturedState(t, capture); got != "idle" {
		t.Errorf("state = %q, want idle (idle_prompt is not a blocking request)", got)
	}
}

func TestHooks_DottedProjectSessionIDReportsActivity(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "acme.dev-2")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)

	_, errOut, err := executeCLI(t, Deps{
		In:           strings.NewReader(`{}`),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "claude-code", "stop")
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr=%s", err, errOut)
	}
	if capture.path != "/api/v1/sessions/acme.dev-2/activity" {
		t.Fatalf("activity path = %q, want the dotted session's activity endpoint", capture.path)
	}
}

func TestHooks_SessionEndReportsExited(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "ao-7")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)

	_, _, err := executeCLI(t, Deps{
		In:           strings.NewReader(`{"reason":"logout"}`),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "claude-code", "session-end")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := capturedState(t, capture); got != "exited" {
		t.Errorf("state = %q, want exited", got)
	}
}

func TestHooks_ThreadsRuntimeLaunchID(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "ao-7")
	t.Setenv("AO_RUNTIME_LAUNCH_ID", "launch-3")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)

	_, _, err := executeCLI(t, Deps{
		In:           strings.NewReader(`{}`),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "codex", "stop")
	if err != nil {
		t.Fatal(err)
	}
	var req setActivityAPIRequest
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatal(err)
	}
	if req.LaunchID != "launch-3" {
		t.Fatalf("launch id = %q, want launch-3", req.LaunchID)
	}
}

func TestHooks_PayloadLaunchIDFallbackWhenEnvUnset(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "ao-7")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)

	_, _, err := executeCLI(t, Deps{
		In:           strings.NewReader(`{"launch_id":"launch-from-payload"}`),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "opencode-v2", "permission-blocked")
	if err != nil {
		t.Fatal(err)
	}
	var req setActivityAPIRequest
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatal(err)
	}
	if req.LaunchID != "launch-from-payload" {
		t.Fatalf("launch id = %q, want launch-from-payload", req.LaunchID)
	}
	if got := capturedState(t, capture); got != "blocked" {
		t.Errorf("state = %q, want blocked", got)
	}
}

func TestHooks_StopReportsIdle(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "ao-7")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)

	_, _, err := executeCLI(t, Deps{
		In:           strings.NewReader(`{}`),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "claude-code", "stop")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := capturedState(t, capture); got != "idle" {
		t.Errorf("state = %q, want idle", got)
	}
}

// Claude fires StopFailure instead of Stop when an API error (rate or usage
// limit, unknown model, expired login) ends the turn. A limit parks the agent
// at its prompt waiting for the user to resend (#475): waiting_input, so the
// needs-input family rings — tagged so lifecycle treats it as a turn boundary,
// and never certifying the error text as the turn's assistant answer.
func TestHooks_ClaudeStopFailureLimitWaitsForUser(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "ao-7")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)

	payload := `{"session_id":"native-1","hook_event_name":"StopFailure","error":"rate_limit","error_details":"429 usage limit","last_assistant_message":"API Error: usage limit reached"}`
	_, _, err := executeCLI(t, Deps{
		In:           strings.NewReader(payload),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "claude-code", "stop-failure")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var req setActivityAPIRequest
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatal(err)
	}
	if req.State != "waiting_input" || req.Event != "stop-failure" || req.AgentSessionID != "native-1" {
		t.Fatalf("request = %#v, want waiting_input stop-failure for native-1", req)
	}
	if req.LatestAssistantUpdate != "" || req.LatestUserPrompt != "" {
		t.Fatalf("stop-failure reported conversation facts: %#v", req)
	}
}

// A StopFailure from a non-limit API error (an unknown model here) ends the
// turn like a Stop: idle at the prompt, no needs-input ping.
func TestHooks_ClaudeStopFailureOtherErrorReportsIdle(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "ao-7")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)

	payload := `{"session_id":"native-2","hook_event_name":"StopFailure","error":"invalid_model","error_details":"model not found"}`
	_, _, err := executeCLI(t, Deps{
		In:           strings.NewReader(payload),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "claude-code", "stop-failure")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var req setActivityAPIRequest
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatal(err)
	}
	if req.State != "idle" || req.Event != "stop-failure" || req.AgentSessionID != "native-2" {
		t.Fatalf("request = %#v, want idle stop-failure for native-2", req)
	}
}

// An unclassified StopFailure carries only its SAFE cause facts across the
// CLI→daemon boundary (fork issue #498): the sanitized class token and a
// status code parsed from an explicit statement — never the payload's free
// text, quoted examples, or ids.
func TestHooks_ClaudeStopFailurePassesSafeFields(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "ao-7")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)

	// An unseen 429 variant: class api_error, status stated in the details.
	// A 429 refused the turn whatever its reason wording, so it pauses for the
	// user (waiting_input, fork issue #496); the free text still never crosses.
	payload := `{"session_id":"native-3","hook_event_name":"StopFailure","error":"api_error","error_details":"upstream rejected the request: status 429 (req_91af)"}`
	_, _, err := executeCLI(t, Deps{
		In:           strings.NewReader(payload),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "claude-code", "stop-failure")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var req setActivityAPIRequest
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatal(err)
	}
	if req.State != "waiting_input" || req.Event != "stop-failure" {
		t.Fatalf("request = %#v, want waiting_input stop-failure", req)
	}
	if req.ErrorClass != "api_error" || req.ErrorStatus != 429 {
		t.Fatalf("safe fields = %q/%d, want api_error/429", req.ErrorClass, req.ErrorStatus)
	}
	if req.LatestAssistantUpdate != "" || req.LatestUserPrompt != "" {
		t.Fatalf("stop-failure leaked conversation text: %#v", req)
	}
}

// A cause-less StopFailure delivery: the event alone is the fact; both safe
// fields stay empty and the daemon reads the turn journal itself.
func TestHooks_ClaudeStopFailureWithoutCauseKeepsFieldsEmpty(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "ao-7")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)

	_, _, err := executeCLI(t, Deps{
		In:           strings.NewReader(`{}`),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "claude-code", "stop-failure")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var req setActivityAPIRequest
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatal(err)
	}
	if req.State != "idle" || req.Event != "stop-failure" {
		t.Fatalf("request = %#v, want idle stop-failure", req)
	}
	if req.ErrorClass != "" || req.ErrorStatus != 0 {
		t.Fatalf("safe fields = %q/%d, want both empty", req.ErrorClass, req.ErrorStatus)
	}
}

// A refused turn carries its structured cause across the CLI→daemon boundary
// (fork issue #496): the provider code, what it means, and — only for a usage
// window — the reset time the provider stated. The masked samples of the
// issue, offline; no request id and no provider text ever crosses.
func TestHooks_ClaudeStopFailurePassesRefusalCause(t *testing.T) {
	observedAt := time.Date(2026, 12, 25, 5, 0, 0, 0, time.UTC)
	const prefix = "API Error: Request rejected (429) · "
	cases := []struct {
		name       string
		details    string
		wantReason string
		wantCode   int
		wantReset  time.Time
	}{
		{"request rate limit states no reset",
			prefix + `[1302][Rate limit reached for requests][req_91af]`,
			"rate_limit", 1302, time.Time{}},
		{"usage window states its reset",
			prefix + `[1308][Usage limit reached for 5 hour. Your limit will reset at 7am (UTC)][req_91af]`,
			"usage_limit", 1308, observedAt.Add(2 * time.Hour)},
		{"model not on plan offers no reset",
			prefix + `[1311][Your current subscription plan does not yet include access to model-x][req_91af]`,
			"model_unavailable", 1311, time.Time{}},
		{"direct HTTP usage window", `HTTP 429 / [1308] Usage limit reached for 5 hour. Your limit will reset at 7am (UTC)[req_91af]`, "usage_limit", 1308, observedAt.Add(2 * time.Hour)},
		{"unrecognized 429 names no reason", prefix, "", 0, time.Time{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AO_SESSION_ID", "ao-7")
			cfg := setConfigEnv(t)
			srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
			writeRunFileFor(t, cfg, srv)

			payload := `{"session_id":"native-4","hook_event_name":"StopFailure","error":"api_error","error_details":"` + tc.details + `"}`
			_, _, err := executeCLI(t, Deps{
				In:           strings.NewReader(payload),
				ProcessAlive: func(int) bool { return true },
				Now:          func() time.Time { return observedAt },
			}, "hooks", "claude-code", "stop-failure")
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			var req setActivityAPIRequest
			if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
				t.Fatal(err)
			}
			if req.State != "waiting_input" || req.Event != "stop-failure" || req.ErrorStatus != 429 {
				t.Fatalf("request = %#v, want a refused waiting_input stop-failure", req)
			}
			if req.ErrorReason != tc.wantReason || req.ErrorProviderCode != tc.wantCode {
				t.Fatalf("refusal = %q/%d, want %q/%d", req.ErrorReason, req.ErrorProviderCode, tc.wantReason, tc.wantCode)
			}
			var reset time.Time
			if req.ErrorResetAt != nil {
				reset = *req.ErrorResetAt
			}
			if !reset.Equal(tc.wantReset) {
				t.Fatalf("reset = %v, want %v", reset, tc.wantReset)
			}
			for _, leak := range []string{"req_91af", "Rate limit", "Usage limit", "subscription plan"} {
				if strings.Contains(capture.body, leak) {
					t.Fatalf("provider text %q crossed the hook boundary: %s", leak, capture.body)
				}
			}
		})
	}
}

func TestHooks_ClaudeStopCarriesRunningSubagents(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "ao-7")
	t.Setenv("AO_RUNTIME_LAUNCH_ID", "launch-3")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)
	payload := `{"session_id":"native-main","background_tasks":[{"id":"child-1","type":"subagent","status":"running"},{"id":"shell-1","type":"bash","status":"running"}]}`
	_, _, err := executeCLI(t, Deps{
		In: strings.NewReader(payload), ProcessAlive: func(int) bool { return true },
	}, "hooks", "claude-code", "stop")
	if err != nil {
		t.Fatal(err)
	}
	var req setActivityAPIRequest
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatal(err)
	}
	if req.State != "idle" || req.RunningSubagentIDs == nil || len(*req.RunningSubagentIDs) != 1 || (*req.RunningSubagentIDs)[0] != "child-1" {
		t.Fatalf("Stop request = %+v", req)
	}
	_, _, err = executeCLI(t, Deps{
		In:           strings.NewReader(`{"session_id":"native-main","background_tasks":[]}`),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "claude-code", "stop")
	if err != nil {
		t.Fatal(err)
	}
	req = setActivityAPIRequest{}
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatal(err)
	}
	if req.RunningSubagentIDs == nil || len(*req.RunningSubagentIDs) != 0 {
		t.Fatalf("empty background snapshot lost: %+v", req)
	}
	_, _, err = executeCLI(t, Deps{
		In:           strings.NewReader(`{"session_id":"native-main"}`),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "claude-code", "stop")
	if err != nil {
		t.Fatal(err)
	}
	req = setActivityAPIRequest{}
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatal(err)
	}
	if req.RunningSubagentIDs != nil {
		t.Fatalf("unavailable task registry became an empty snapshot: %+v", req)
	}
	_, _, err = executeCLI(t, Deps{
		In:           strings.NewReader(`{"session_id":"native-main","agent_id":"child-1","background_tasks":[{"id":"child-2","type":"subagent"}]}`),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "claude-code", "subagent-stop")
	if err != nil {
		t.Fatal(err)
	}
	req = setActivityAPIRequest{}
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatal(err)
	}
	if req.SubagentID != "child-1" || req.RunningSubagentIDs == nil || len(*req.RunningSubagentIDs) != 1 || (*req.RunningSubagentIDs)[0] != "child-2" {
		t.Fatalf("SubagentStop parent snapshot = %+v", req)
	}
}

func TestHooks_ClaudeSubagentIdentityDoesNotBecomeMainConversation(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "ao-7")
	t.Setenv("AO_RUNTIME_LAUNCH_ID", "launch-3")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)
	for _, event := range []string{"subagent-start", "pre-tool-use", "subagent-stop"} {
		_, _, err := executeCLI(t, Deps{
			In:           strings.NewReader(`{"session_id":"native-main","agent_id":"child-1","tool_name":"Bash","last_assistant_message":"child answer"}`),
			ProcessAlive: func(int) bool { return true },
		}, "hooks", "claude-code", event)
		if err != nil {
			t.Fatal(err)
		}
		var req setActivityAPIRequest
		if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
			t.Fatal(err)
		}
		if req.SubagentID != "child-1" || req.AgentSessionID != "native-main" || req.LatestAssistantUpdate != "" {
			t.Fatalf("%s request = %+v", event, req)
		}
	}
}

func TestHooks_CodexSubagentEventsCarryChildIdentity(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "ao-7")
	t.Setenv("AO_RUNTIME_LAUNCH_ID", "launch-3")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)
	for _, event := range []string{"subagent-start", "user-prompt-submit", "subagent-stop"} {
		_, _, err := executeCLI(t, Deps{
			In:           strings.NewReader(`{"session_id":"native-root","agent_id":"child-1","last_assistant_message":"child answer"}`),
			ProcessAlive: func(int) bool { return true },
		}, "hooks", "codex", event)
		if err != nil {
			t.Fatal(err)
		}
		var req setActivityAPIRequest
		if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
			t.Fatal(err)
		}
		if req.Event != event || req.SubagentID != "child-1" || req.AgentSessionID != "native-root" || req.LaunchID != "launch-3" ||
			req.LatestUserPrompt != "" || req.LatestAssistantUpdate != "" || req.ProviderTurnID != "" {
			t.Fatalf("%s request = %+v", event, req)
		}
	}
}

// A completed regular tool call is proof the codex turn is executing again,
// so its hook carries the active state: the lifecycle's waiting-input rule
// (#259) clears the marker on main-turn tool events, and codex's hook set has
// no other mid-turn signal once a PermissionRequest recorded waiting_input
// (issue #438).
func TestHooks_CodexToolResultIsTurnActivity(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "ao-7")
	t.Setenv("AO_RUNTIME_LAUNCH_ID", "launch-3")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)
	payload := `{"session_id":"native-root","tool_name":"exec_command","tool_use_id":"call-2","tool_response":"done"}`
	_, _, err := executeCLI(t, Deps{
		In:           strings.NewReader(payload),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "codex", "post-tool-use")
	if err != nil {
		t.Fatal(err)
	}
	var req setActivityAPIRequest
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatal(err)
	}
	if req.Event != "post-tool-use" || req.State != "active" || req.ToolName != "exec_command" || req.ToolUseID != "call-2" ||
		req.SubagentID != "" || req.AgentSessionID != "native-root" || req.LaunchID != "launch-3" {
		t.Fatalf("tool result request = %+v", req)
	}
}

func TestHooks_CodexSpawnToolResultCarriesProvisionalChild(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "ao-7")
	t.Setenv("AO_RUNTIME_LAUNCH_ID", "launch-3")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)
	payload := `{"session_id":"native-root","tool_name":"spawn_agent","tool_use_id":"call-1","tool_response":"{\"task_name\":\"/root/worker\"}"}`
	_, _, err := executeCLI(t, Deps{
		In:           strings.NewReader(payload),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "codex", "post-tool-use")
	if err != nil {
		t.Fatal(err)
	}
	var req setActivityAPIRequest
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatal(err)
	}
	if req.Event != "subagent-spawn" || req.SubagentID != "call-1" || req.AgentSessionID != "native-root" || req.LaunchID != "launch-3" || req.State != "" {
		t.Fatalf("spawn request = %+v", req)
	}
	for _, payload := range []string{
		`{"tool_name":"spawn_agent","tool_use_id":"call-1","tool_response":"failed"}`,
		`{"tool_name":"spawn_agent","tool_use_id":"call-1","tool_response":"{\"task_name\":\"/root/worker\"}","agent_id":"child-1"}`,
		`{"tool_name":"collaborationspawn_agent","tool_use_id":"call-1","tool_response":"failed"}`,
		`{"tool_name":"collaborationspawn_agent","tool_use_id":"call-1","tool_response":"{\"task_name\":\"/root/worker\"}","agent_id":"child-1"}`,
		`{"tool_name":"exec_command","tool_use_id":"call-1","tool_response":"{\"task_name\":\"/root/worker\"}"}`,
	} {
		if got := codexSpawnToolUseID([]byte(payload)); got != "" {
			t.Fatalf("non-root successful spawn parsed as %q from %s", got, payload)
		}
	}
}

func TestHooks_StopReportsOnlyMainAssistantCheckpoint(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "ao-7")
	t.Setenv("AO_RUNTIME_LAUNCH_ID", "launch-3")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)

	payload := `{"prompt":"finish the regression test","last_assistant_message":"I updated the generation fence.","transcript_path":"/tmp/provider/session.jsonl"}`
	observedAt := time.Date(2026, 9, 13, 0, 0, 0, 0, time.UTC)
	_, _, err := executeCLI(t, Deps{
		In:           strings.NewReader(payload),
		Now:          func() time.Time { return observedAt },
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "claude-code", "stop")
	if err != nil {
		t.Fatal(err)
	}
	var req setActivityAPIRequest
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatal(err)
	}
	if req.LatestUserPrompt != "" || req.LatestAssistantUpdate != "I updated the generation fence." {
		t.Fatalf("conversation facts = %#v", req)
	}
	if req.TranscriptPath != "/tmp/provider/session.jsonl" {
		t.Fatalf("transcript path = %q", req.TranscriptPath)
	}
	var wire struct {
		ObservedAt time.Time `json:"observedAt"`
	}
	if err := json.Unmarshal([]byte(capture.body), &wire); err != nil || !wire.ObservedAt.Equal(observedAt) {
		t.Fatalf("hook lost its pre-delivery observation time: %v err=%v", wire.ObservedAt, err)
	}
}

func TestHooks_CodexStopDoesNotReportClaudeAssistantCheckpoint(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "ao-7")
	t.Setenv("AO_RUNTIME_LAUNCH_ID", "launch-3")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)

	payload := `{"last_assistant_message":"Claude-only checkpoint field","transcript_path":"/tmp/provider/session.jsonl"}`
	_, _, err := executeCLI(t, Deps{
		In:           strings.NewReader(payload),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "codex", "stop")
	if err != nil {
		t.Fatal(err)
	}
	var req setActivityAPIRequest
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatal(err)
	}
	if req.LatestAssistantUpdate != "" {
		t.Fatalf("Codex Stop promoted Claude-only checkpoint = %q", req.LatestAssistantUpdate)
	}
}

func TestHooks_UserPromptSubmitReportsOnlyMainUserCheckpoint(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "ao-7")
	t.Setenv("AO_RUNTIME_LAUNCH_ID", "launch-3")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)

	payload := `{"prompt":"finish the regression test","last_assistant_message":"stale answer from the prior turn","transcript_path":"/tmp/provider/session.jsonl"}`
	_, _, err := executeCLI(t, Deps{
		In:           strings.NewReader(payload),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "claude-code", "user-prompt-submit")
	if err != nil {
		t.Fatal(err)
	}
	var req setActivityAPIRequest
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatal(err)
	}
	if req.LatestUserPrompt != "finish the regression test" || req.LatestAssistantUpdate != "" ||
		req.ConversationCheckpointOrigin != domain.ConversationCheckpointOriginHuman {
		t.Fatalf("conversation facts = %#v", req)
	}
}

func TestHookConversationFactsCorrelatesAcceptedReportDelivery(t *testing.T) {
	prompt := domain.WrapReportDelivery("report-batch:abc123", "Reports since your previous turn:")
	payload := []byte(`{"prompt":` + mustJSONString(t, prompt) + `,"prompt_id":"native-turn"}`)
	got := hookConversationFacts(domain.HarnessClaudeCode, "user-prompt-submit", payload)
	if got.CheckpointOrigin != domain.ConversationCheckpointOriginCoordination ||
		got.CoordinationID != "report-batch:abc123" || got.LatestUserPrompt != "" {
		t.Fatalf("conversation facts = %+v", got)
	}
}

func TestHooks_SubagentStopCannotReportMainConversationCheckpoint(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "ao-7")
	t.Setenv("AO_RUNTIME_LAUNCH_ID", "launch-3")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)

	payload := `{"session_id":"native-main","agent_id":"subagent-1","prompt":"subagent task","last_assistant_message":"subagent answer","transcript_path":"/tmp/provider/session.jsonl","agent_transcript_path":"/tmp/provider/subagent.jsonl"}`
	_, _, err := executeCLI(t, Deps{
		In:           strings.NewReader(payload),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "claude-code", "subagent-stop")
	if err != nil {
		t.Fatal(err)
	}
	var req setActivityAPIRequest
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatal(err)
	}
	if req.LatestUserPrompt != "" || req.LatestAssistantUpdate != "" {
		t.Fatalf("subagent conversation facts escaped onto the main checkpoint: %#v", req)
	}
}

func TestHooks_InternalHandoffStopCannotReportAssistantCheckpoint(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "ao-7")
	t.Setenv("AO_RUNTIME_LAUNCH_ID", "launch-3")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)

	payload := `{"session_id":"native-main","prompt":"<ao-handoff-request switch-id=\"switch-1\">prepare context","last_assistant_message":"internal handoff submitted","transcript_path":"/tmp/provider/session.jsonl"}`
	_, _, err := executeCLI(t, Deps{
		In:           strings.NewReader(payload),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "claude-code", "stop")
	if err != nil {
		t.Fatal(err)
	}
	var req setActivityAPIRequest
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatal(err)
	}
	if req.LatestUserPrompt != "" || req.LatestAssistantUpdate != "" {
		t.Fatalf("internal handoff escaped onto the main checkpoint: %#v", req)
	}
}

func TestHooks_InternalContinuationStopCannotReportConversationCheckpoint(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "ao-7")
	t.Setenv("AO_RUNTIME_LAUNCH_ID", "launch-3")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)

	prompt := "AO transferred the previous agent's context in hidden system instructions. Continue a clear, safe, already-authorized unfinished action; otherwise, acknowledge the current objective and wait for the user."
	payload := `{"session_id":"native-main","prompt":` + mustJSONString(t, prompt) + `,"last_assistant_message":"AO continuation acknowledged","transcript_path":"/tmp/provider/session.jsonl"}`
	_, _, err := executeCLI(t, Deps{
		In:           strings.NewReader(payload),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "claude-code", "stop")
	if err != nil {
		t.Fatal(err)
	}
	var req setActivityAPIRequest
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatal(err)
	}
	if req.LatestUserPrompt != "" || req.LatestAssistantUpdate != "" ||
		req.ConversationCheckpointOrigin != domain.ConversationCheckpointOriginCoordination {
		t.Fatalf("internal continuation escaped onto the completed checkpoint: %#v", req)
	}
}

func TestHookConversationFactsTrustsOnlyDocumentedClaudeStopAssistantField(t *testing.T) {
	tests := []struct {
		name    string
		payload string
		want    string
	}{
		{name: "documented snake case", payload: `{"last_assistant_message":"trusted"}`, want: "trusted"},
		{name: "camel case lookalike", payload: `{"lastAssistantMessage":"untrusted"}`},
		{name: "assistant snake case lookalike", payload: `{"assistant_message":"untrusted"}`},
		{name: "assistant camel case lookalike", payload: `{"assistantMessage":"untrusted"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := hookConversationFacts(domain.HarnessClaudeCode, "stop", []byte(tt.payload))
			if got.LatestAssistantUpdate != tt.want {
				t.Fatalf("assistant checkpoint = %q, want %q", got.LatestAssistantUpdate, tt.want)
			}
		})
	}
}

func TestHooks_NonSwitchingHarnessDoesNotReportConversationFacts(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "ao-7")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)

	payload := `{"prompt":"private omp prompt","last_assistant_message":"private omp response","transcript_path":"/tmp/omp/session.jsonl"}`
	_, _, err := executeCLI(t, Deps{
		In:           strings.NewReader(payload),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "omp", "stop")
	if err != nil {
		t.Fatal(err)
	}
	var req setActivityAPIRequest
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatal(err)
	}
	if req.LatestUserPrompt != "" || req.LatestAssistantUpdate != "" || req.TranscriptPath != "" {
		t.Fatalf("non-switching harness reported conversation facts: %#v", req)
	}
}

func TestHookSemanticAcceptanceFacts(t *testing.T) {
	wrapped := domain.WrapReportDelivery("report-batch:abc123", "worker finished")
	for _, harness := range []domain.AgentHarness{
		domain.HarnessOpenCodeV2,
		domain.HarnessOMP,
		domain.HarnessPi,
	} {
		t.Run(string(harness), func(t *testing.T) {
			got := hookSemanticAcceptanceFacts(
				"user-prompt-submit",
				[]byte(`{"prompt":`+mustJSONString(t, wrapped)+`}`),
			)
			if got.CoordinationID != "report-batch:abc123" ||
				got.CheckpointOrigin != domain.ConversationCheckpointOriginCoordination {
				t.Fatalf("semantic acceptance = %#v", got)
			}
			if got.LatestUserPrompt != "" {
				t.Fatalf("accepted report leaked into user prompt: %#v", got)
			}
		})
	}

	ordinary := hookSemanticAcceptanceFacts("user-prompt-submit", []byte(`{"prompt":"private prompt"}`))
	if ordinary != (hookConversationSnapshot{}) {
		t.Fatalf("ordinary prompt became a semantic checkpoint: %#v", ordinary)
	}
}

func TestHookConversationFactsExcludesAOCoordinationUserTurns(t *testing.T) {
	for _, prompt := range []string{
		"<ao-handoff-request>\nprepare context",
		"<ao-handoff-request switch-id=\"switch-1\">\nprepare context",
		"AO transferred the previous agent's context in hidden system instructions. Continue the unfinished action.",
	} {
		got := hookConversationFacts(domain.HarnessClaudeCode, "user-prompt-submit", []byte(`{"prompt":`+mustJSONString(t, prompt)+`,"lastAssistantMessage":"ok"}`))
		if got.LatestUserPrompt != "" {
			t.Fatalf("prompt %q was retained as real user intent", prompt)
		}
		if got.LatestAssistantUpdate != "" {
			t.Fatalf("assistant update = %q, want event-scoped empty value", got.LatestAssistantUpdate)
		}
	}
}

// TestHookConversationFactsCoordinationInsidePasteEnvelope pins the fork
// issue #279 acceptance fix: claude 2.1.31x submits a multi-line AO paste
// wrapped in its own `<pasted_content id="...">` envelope, so the AO marker
// no longer opens the raw prompt text. The hook must still classify the
// prompt as a coordination turn carrying the batch's durable id — otherwise
// the delivery's semantic acceptance never lands and the coordinator replays
// the batch at every safe point.
func TestHookConversationFactsCoordinationInsidePasteEnvelope(t *testing.T) {
	batch := "report-batch:rpt_2eb7cf6b-eda1-41e5-af37-79d7db88f3ec"
	body := domain.WrapReportDelivery(batch, "Reports since your previous turn:\n\n[checkpoint] worker-1")
	enveloped := "  <pasted_content id=\"a656\"> " + body + " </pasted_content>"
	got := hookConversationFacts(domain.HarnessClaudeCode, "user-prompt-submit", []byte(`{"prompt":`+mustJSONString(t, enveloped)+`}`))
	if got.CheckpointOrigin != domain.ConversationCheckpointOriginCoordination {
		t.Fatalf("origin = %q, want coordination behind the paste envelope", got.CheckpointOrigin)
	}
	if got.CoordinationID != batch {
		t.Fatalf("coordination id = %q, want %q", got.CoordinationID, batch)
	}
	if got.LatestUserPrompt != "" {
		t.Fatalf("accepted report leaked into user prompt: %#v", got)
	}

	// The wrapped envelope keeps the marker at the head; text that merely
	// mentions the marker deep in its body stays an ordinary human prompt.
	quoted := "please explain the marker format " + strings.Repeat("x", 2048) + " <ao-report-delivery id=\"report-batch:fake\">"
	ordinary := hookConversationFacts(domain.HarnessClaudeCode, "user-prompt-submit", []byte(`{"prompt":`+mustJSONString(t, quoted)+`}`))
	if ordinary.CheckpointOrigin != domain.ConversationCheckpointOriginHuman || ordinary.CoordinationID != "" {
		t.Fatalf("deep-quoting prompt became coordination: %#v", ordinary)
	}
}

func TestHookMetadataAndConversationFactsTolerateMalformedOtherProjection(t *testing.T) {
	t.Run("malformed usage retains conversation", func(t *testing.T) {
		payload := []byte(`{"prompt":"continue investigating","last_assistant_message":"updated","transcriptPath":"/tmp/conversation.jsonl","model":false}`)
		conversation := hookConversationFacts(domain.HarnessClaudeCode, "stop", payload)
		if conversation.LatestUserPrompt != "" || conversation.LatestAssistantUpdate != "updated" || conversation.TranscriptPath != "/tmp/conversation.jsonl" {
			t.Fatalf("conversation = %+v", conversation)
		}
		if usage := hookUsageMetadata("claude-code", payload); usage != nil {
			t.Fatalf("usage = %+v, want nil", usage)
		}
	})

	t.Run("malformed conversation retains usage", func(t *testing.T) {
		payload := []byte(`{"prompt":false,"transcript_path":"/tmp/usage.jsonl","model":"claude-sonnet","agent_id":"sub-1"}`)
		usage := hookUsageMetadata("claude-code", payload)
		if usage == nil || usage.TranscriptPath != "/tmp/usage.jsonl" || usage.ModelID != "claude-sonnet" || usage.SubagentID != "sub-1" {
			t.Fatalf("usage = %+v", usage)
		}
	})
}

func mustJSONString(t *testing.T, value string) string {
	t.Helper()
	b, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestHookPayloadHelpersTolerateUTF8BOM(t *testing.T) {
	payload := append([]byte("\xef\xbb\xbf"), []byte(`{"session_id":"native-bom-1","tool_name":"Bash","tool_use_id":"toolu_1","launch_id":"launch-1","prompt":"do it","transcript_path":"/tmp/t.jsonl"}`)...)
	if got := hookAgentSessionID(payload); got != "native-bom-1" {
		t.Fatalf("hookAgentSessionID = %q, want native-bom-1", got)
	}
	if tool, useID := activityMeta(payload); tool != "Bash" || useID != "toolu_1" {
		t.Fatalf("activityMeta = (%q, %q), want (Bash, toolu_1)", tool, useID)
	}
	if got := hookLaunchID(payload); got != "launch-1" {
		t.Fatalf("hookLaunchID = %q, want launch-1", got)
	}
	facts := hookConversationFacts(domain.HarnessClaudeCode, "user-prompt-submit", payload)
	if facts.LatestUserPrompt != "do it" || facts.TranscriptPath != "/tmp/t.jsonl" {
		t.Fatalf("hookConversationFacts = %+v", facts)
	}
}

func TestHookAgentSessionIDReadsTaskID(t *testing.T) {
	if got := hookAgentSessionID([]byte(`{"taskId":"task-abc123"}`)); got != "task-abc123" {
		t.Fatalf("hookAgentSessionID(taskId) = %q, want task-abc123", got)
	}
	if got := hookAgentSessionID([]byte(`{"task_id":"task-snake"}`)); got != "task-snake" {
		t.Fatalf("hookAgentSessionID(task_id) = %q, want task-snake", got)
	}
	// Existing aliases keep precedence over the task handle.
	if got := hookAgentSessionID([]byte(`{"session_id":"sess-1","taskId":"task-abc123"}`)); got != "sess-1" {
		t.Fatalf("hookAgentSessionID precedence = %q, want sess-1", got)
	}
}

func TestHooks_SessionStartReportsNativeSessionIDWithoutActivity(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "ao-7")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)

	_, _, err := executeCLI(t, Deps{
		In:           strings.NewReader(`{"session_id":"019f6af0-codex-session"}`),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "codex", "session-start")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var req setActivityAPIRequest
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatalf("decode body: %v\nbody=%s", err, capture.body)
	}
	want := setActivityAPIRequest{Event: "session-start", AgentSessionID: "019f6af0-codex-session"}
	assertActivityRequest(t, req, want)
}

func TestHooks_ActivityAlsoReportsNativeSessionID(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "ao-7")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)

	_, _, err := executeCLI(t, Deps{
		In:           strings.NewReader(`{"session_id":"claude-session-1"}`),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "claude-code", "stop")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var req setActivityAPIRequest
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatalf("decode body: %v\nbody=%s", err, capture.body)
	}
	want := setActivityAPIRequest{State: "idle", Event: "stop", AgentSessionID: "claude-session-1"}
	assertActivityRequest(t, req, want)
}

func TestHooks_UnknownAgentCannotReportNativeSessionID(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "ao-7")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)

	_, _, err := executeCLI(t, Deps{
		In:           strings.NewReader(`{"session_id":"untrusted-session"}`),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "unknown-agent", "session-start")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if capture.hits != 0 {
		t.Fatalf("unknown agent reported metadata; hits=%d body=%s", capture.hits, capture.body)
	}
}

func TestHooks_ClaudeCodePermissionRequestReportsBlocked(t *testing.T) {
	// claude-code installs the pre/post-tool-use trio, so a permission-request
	// blocked state can be correlated and cleared — it is the one harness that
	// reports blocked.
	t.Setenv("AO_SESSION_ID", "ao-7")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)

	_, _, err := executeCLI(t, Deps{
		In:           strings.NewReader(`{"tool_name":"Bash"}`),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "claude-code", "permission-request")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := capturedState(t, capture); got != "blocked" {
		t.Errorf("state = %q, want blocked", got)
	}
}

func TestHooks_PostToolUseCarriesCorrelationFields(t *testing.T) {
	// Tool-use signals must carry the event and the native tool identity so
	// lifecycle can clear a stale blocked only on the approved tool's post.
	t.Setenv("AO_SESSION_ID", "ao-7")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)

	_, _, err := executeCLI(t, Deps{
		In:           strings.NewReader(`{"tool_name":"Bash","tool_use_id":"toolu_42","tool_response":"ok"}`),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "claude-code", "post-tool-use")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var req setActivityAPIRequest
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatalf("decode body: %v\nbody=%s", err, capture.body)
	}
	want := setActivityAPIRequest{State: "active", Event: "post-tool-use", ToolName: "Bash", ToolUseID: "toolu_42"}
	assertActivityRequest(t, req, want)
}

func TestHooks_EventWithoutToolIdentityOmitsIt(t *testing.T) {
	// Adapters whose payloads carry no tool fields (codex permission-request
	// payload here has tool_name only) still tag the event; missing identity
	// fields stay empty rather than inventing values.
	t.Setenv("AO_SESSION_ID", "ao-7")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)

	_, _, err := executeCLI(t, Deps{
		In:           strings.NewReader(`{"tool_name":"Bash"}`),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "codex", "permission-request")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var req setActivityAPIRequest
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatalf("decode body: %v\nbody=%s", err, capture.body)
	}
	want := setActivityAPIRequest{State: "waiting_input", Event: "permission-request", ToolName: "Bash", ToolUseID: ""}
	assertActivityRequest(t, req, want)
}

func TestHooks_OpenCodeV2ActiveReportsActive(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "ao-7")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)

	_, _, err := executeCLI(t, Deps{
		In:           strings.NewReader(`{"session_id":"ses-1","prompt":"fix this"}`),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "opencode-v2", "active")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := capturedState(t, capture); got != "active" {
		t.Errorf("state = %q, want active", got)
	}
}

func TestHooks_CodexSessionStartReportsAgentSessionID(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "ao-7")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)

	_, _, err := executeCLI(t, Deps{
		In:           strings.NewReader(`{"session_id":"codex-native-1"}`),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "codex", "session-start")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if capture.hits != 1 {
		t.Fatalf("daemon calls = %d, want 1", capture.hits)
	}
	var req setActivityAPIRequest
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatalf("decode body: %v\nbody=%s", err, capture.body)
	}
	want := setActivityAPIRequest{Event: "session-start", AgentSessionID: "codex-native-1"}
	assertActivityRequest(t, req, want)
}

func TestHooks_CodexBlankSessionIDIsIgnored(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "ao-7")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)

	_, _, err := executeCLI(t, Deps{
		In:           strings.NewReader(`{"session_id":"   "}`),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "codex", "session-start")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if capture.hits != 0 {
		t.Fatalf("daemon calls = %d, want 0", capture.hits)
	}
}

func TestHooks_ClaudeCodeSessionStartReportsAgentSessionID(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "ao-7")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)

	_, _, err := executeCLI(t, Deps{
		In:           strings.NewReader(`{"session_id":"claude-native-1"}`),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "claude-code", "session-start")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if capture.hits != 1 {
		t.Fatalf("daemon calls = %d, want 1", capture.hits)
	}
	var req setActivityAPIRequest
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatalf("decode body: %v\nbody=%s", err, capture.body)
	}
	want := setActivityAPIRequest{Event: "session-start", AgentSessionID: "claude-native-1"}
	assertActivityRequest(t, req, want)
}

func TestHooks_ClaudeCodeBlankSessionIDIsIgnored(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "ao-7")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)

	_, _, err := executeCLI(t, Deps{
		In:           strings.NewReader(`{"session_id":"   "}`),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "claude-code", "session-start")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if capture.hits != 0 {
		t.Fatalf("daemon calls = %d, want 0", capture.hits)
	}
}

func TestHooks_RegisteredHarnessSessionStartReportsAgentSessionID(t *testing.T) {
	// Every listed harness's SessionStart reports activity plus its native id.
	sessionStartState := map[string]string{
		"opencode-v2": "active",
	}
	for agent, wantState := range sessionStartState {
		t.Run(agent, func(t *testing.T) {
			t.Setenv("AO_SESSION_ID", "ao-7")
			cfg := setConfigEnv(t)
			srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
			writeRunFileFor(t, cfg, srv)

			_, _, err := executeCLI(t, Deps{
				In:           strings.NewReader(`{"session_id":"` + agent + `-native-1"}`),
				ProcessAlive: func(int) bool { return true },
			}, "hooks", agent, "session-start")
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if capture.hits != 1 {
				t.Fatalf("daemon calls = %d, want 1", capture.hits)
			}
			var req setActivityAPIRequest
			if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
				t.Fatalf("decode body: %v\nbody=%s", err, capture.body)
			}
			want := setActivityAPIRequest{State: wantState, Event: "session-start", AgentSessionID: agent + "-native-1"}
			assertActivityRequest(t, req, want)
		})
	}
}

func TestHooks_AgySessionStartReportsConversationID(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "ao-7")
	cfg := setConfigEnv(t)
	promptDir := filepath.Join(cfg.dataDir, "prompts", "ao-7")
	if err := os.MkdirAll(promptDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(promptDir, "system.md"), []byte("follow AO standing instructions\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)

	out, _, err := executeCLI(t, Deps{
		In:           strings.NewReader(`{"conversationId":"agy-native-1"}`),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "agy", "session-start")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.TrimSpace(out) == "" {
		t.Fatal("expected Agy session-start context output")
	}
	if capture.hits != 1 {
		t.Fatalf("daemon calls = %d, want 1", capture.hits)
	}
	var req setActivityAPIRequest
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatalf("decode body: %v\nbody=%s", err, capture.body)
	}
	want := setActivityAPIRequest{Event: "session-start", AgentSessionID: "agy-native-1"}
	assertActivityRequest(t, req, want)
}

func TestHooks_AgyModernEventsReturnValidJSON(t *testing.T) {
	for _, tc := range []struct {
		name    string
		event   string
		payload string
		state   string
	}{
		{"pre-invocation", "pre-invocation", `{"conversationId":"agy-native-1"}`, "active"},
		{"post-tool-use", "post-tool-use", `{"conversationId":"agy-native-1"}`, "active"},
		{"legacy stop", "stop", `{"conversationId":"agy-native-1"}`, "idle"},
		{"fully idle stop", "stop", `{"conversationId":"agy-native-1","fullyIdle":true}`, "idle"},
		{"busy stop", "stop", `{"conversationId":"agy-native-1","fullyIdle":false}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AO_SESSION_ID", "ao-7")
			cfg := setConfigEnv(t)
			srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
			writeRunFileFor(t, cfg, srv)

			out, _, err := executeCLI(t, Deps{
				In:           strings.NewReader(tc.payload),
				ProcessAlive: func(int) bool { return true },
			}, "hooks", "agy", tc.event)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			var response map[string]any
			if err := json.Unmarshal([]byte(out), &response); err != nil {
				t.Fatalf("hook output is not valid JSON: %q: %v", out, err)
			}
			if len(response) != 0 {
				t.Fatalf("hook output = %s, want empty JSON object", out)
			}
			if tc.state == "" {
				if capture.hits != 0 {
					t.Fatalf("daemon calls = %d, want 0: %s", capture.hits, capture.body)
				}
				return
			}
			if capture.hits != 1 {
				t.Fatalf("daemon calls = %d, want 1", capture.hits)
			}
			var req setActivityAPIRequest
			if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
				t.Fatalf("decode body: %v\nbody=%s", err, capture.body)
			}
			assertActivityRequest(t, req, setActivityAPIRequest{State: tc.state, Event: tc.event, AgentSessionID: "agy-native-1"})
		})
	}

	t.Run("outside AO session", func(t *testing.T) {
		t.Setenv("AO_SESSION_ID", "")
		out, _, err := executeCLI(t, Deps{}, "hooks", "agy", "stop")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		var response map[string]any
		if err := json.Unmarshal([]byte(out), &response); err != nil {
			t.Fatalf("hook output is not valid JSON: %q: %v", out, err)
		}
		if len(response) != 0 {
			t.Fatalf("hook output = %s, want empty JSON object", out)
		}
	})
}

func TestHooks_AgySessionStartInjectsSystemPromptContext(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "ao-7")
	cfg := setConfigEnv(t)
	promptDir := filepath.Join(cfg.dataDir, "prompts", "ao-7")
	if err := os.MkdirAll(promptDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(promptDir, "system.md"), []byte("follow AO standing instructions\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)

	out, _, err := executeCLI(t, Deps{
		In:           strings.NewReader(`{"source":"startup"}`),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "agy", "session-start")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var got struct {
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("decode Agy hook output: %v\n%s", err, out)
	}
	if got.HookSpecificOutput.HookEventName != "SessionStart" {
		t.Fatalf("hookEventName = %q", got.HookSpecificOutput.HookEventName)
	}
	if got.HookSpecificOutput.AdditionalContext != "follow AO standing instructions" {
		t.Fatalf("additionalContext = %q", got.HookSpecificOutput.AdditionalContext)
	}
	if capture.hits != 0 {
		t.Errorf("Agy session-start should only inject context, got %d daemon calls", capture.hits)
	}
}

func TestHooks_RejectsMalformedSessionID(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "../etc/passwd")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{}`)
	writeRunFileFor(t, cfg, srv)

	_, _, err := executeCLI(t, Deps{
		In:           strings.NewReader(`{"reason":"logout"}`),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "claude-code", "session-end")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if capture.hits != 0 {
		t.Errorf("expected no daemon call for an out-of-alphabet session id, got %d", capture.hits)
	}
}

func TestHooks_NoSessionIDIsNoOp(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{}`)
	writeRunFileFor(t, cfg, srv)

	_, _, err := executeCLI(t, Deps{
		In:           strings.NewReader(`{"notification_type":"idle_prompt"}`),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "claude-code", "notification")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if capture.hits != 0 {
		t.Errorf("expected no daemon call for a non-AO session, got %d", capture.hits)
	}
}

func TestHooks_UntrackedEventIsNoOp(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "ao-7")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{}`)
	writeRunFileFor(t, cfg, srv)

	_, _, err := executeCLI(t, Deps{
		In:           strings.NewReader(`{"notification_type":"auth_success"}`),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "claude-code", "notification")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if capture.hits != 0 {
		t.Errorf("expected no daemon call for an untracked notification, got %d", capture.hits)
	}
}

func TestHooks_DaemonDownIsBestEffort(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "ao-7")
	setConfigEnv(t) // no run-file written: daemon is "not running"

	_, _, err := executeCLI(t, Deps{
		In: strings.NewReader(`{"reason":"logout"}`),
	}, "hooks", "claude-code", "session-end")
	if err != nil {
		t.Fatalf("hooks must be best-effort (exit 0) when the daemon is down, got: %v", err)
	}
}

func TestHooks_RetryOnlyUncommittedActivityProjection(t *testing.T) {
	for _, tt := range []struct {
		name      string
		code      string
		failures  int32
		wantCalls int32
	}{
		{"transient contention", "ACTIVITY_PROJECTION_BUSY", 2, 3},
		{"persistent contention", "ACTIVITY_PROJECTION_BUSY", 9, 4},
		{"other unavailable error is not safe to repeat", "SERVICE_UNAVAILABLE", 2, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AO_SESSION_ID", "ao-7")
			cfg := setConfigEnv(t)
			var calls atomic.Int32
			payloads := make(chan string, 10)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				payloads <- string(body)
				if calls.Add(1) <= tt.failures {
					w.WriteHeader(http.StatusServiceUnavailable)
					_ = json.NewEncoder(w).Encode(map[string]string{"code": tt.code, "message": "try again", "requestId": "hook-request"})
					return
				}
				_, _ = io.WriteString(w, `{"ok":true}`)
			}))
			t.Cleanup(srv.Close)
			writeRunFileFor(t, cfg, srv)
			_, _, err := executeCLI(t, Deps{In: strings.NewReader(`{"session_id":"native-1","last_assistant_message":"answer"}`),
				ProcessAlive: func(int) bool { return true }}, "hooks", "claude-code", "stop")
			if err != nil || calls.Load() != tt.wantCalls {
				t.Fatalf("hook delivery = %d calls, %v; want %d", calls.Load(), err, tt.wantCalls)
			}
			first := <-payloads
			for i := int32(1); i < tt.wantCalls; i++ {
				if got := <-payloads; got != first {
					t.Fatalf("retry changed original signal: %s != %s", got, first)
				}
			}
			failure, logErr := os.ReadFile(filepath.Join(cfg.dataDir, "hooks.log"))
			if tt.failures < tt.wantCalls {
				if !errors.Is(logErr, fs.ErrNotExist) {
					t.Fatalf("successful retry logged a failed delivery: %s %v", failure, logErr)
				}
			} else if logErr != nil || !strings.Contains(string(failure), "hook-request") {
				t.Fatalf("exhausted retry lost request-correlated evidence: %s %v", failure, logErr)
			}
		})
	}
}

// TestHooks_ClaudeDeadlineIsUnderClaudeHookTimeout pins the margin: Claude Code
// kills the hook at the timeout AO installs, so the hook must give up first.
func TestHooks_ClaudeDeadlineIsUnderClaudeHookTimeout(t *testing.T) {
	claudeKill := time.Duration(claudecode.HookTimeoutSeconds) * time.Second
	if claudeHookDeadline <= 0 || claudeHookDeadline > claudeKill-5*time.Second {
		t.Fatalf("claude hook deadline = %v, want positive and at least 5s under Claude's %v kill", claudeHookDeadline, claudeKill)
	}
	if claudeHookDeadline >= commandTimeout {
		t.Fatalf("claude hook deadline %v must be shorter than the generic CLI timeout %v", claudeHookDeadline, commandTimeout)
	}
	// Claude Code runs the tool hooks synchronously around every tool call, so
	// they get a few seconds; the once-per-turn hooks keep the outer cap.
	for _, event := range []string{"pre-tool-use", "post-tool-use", "post-tool-use-failure"} {
		if got := claudeHookDeadlineFor(event); got <= 0 || got > 5*time.Second {
			t.Fatalf("%s deadline = %v, want a few seconds", event, got)
		}
	}
	for _, event := range []string{"session-start", "user-prompt-submit", "permission-request", "stop", "stop-failure"} {
		if got := claudeHookDeadlineFor(event); got != claudeHookDeadline {
			t.Fatalf("%s deadline = %v, want the outer cap %v", event, got, claudeHookDeadline)
		}
	}
}

// setClaudeHookDeadlines shortens the Claude hook deadlines for one test.
func setClaudeHookDeadlines(t *testing.T, tool, outer time.Duration) {
	t.Helper()
	previousTool, previousOuter := claudeToolHookDeadline, claudeHookDeadline
	claudeToolHookDeadline, claudeHookDeadline = tool, outer
	t.Cleanup(func() { claudeToolHookDeadline, claudeHookDeadline = previousTool, previousOuter })
}

// TestHooks_ClaudeHooksFailOpenWhenDaemonHangs covers #9637: a daemon that
// never answers used to hold a Claude hook for the 2-minute CLI timeout, past
// Claude Code's kill. A tool hook now gives up at the short tool budget and a
// turn hook at the outer cap; each exits 0, gives no verdict on stdout, and
// logs the failure.
func TestHooks_ClaudeHooksFailOpenWhenDaemonHangs(t *testing.T) {
	for _, tt := range []struct {
		name, event, payload string
		tool, outer          time.Duration
	}{
		{"tool hook uses the tool budget", "pre-tool-use", `{"session_id":"native-1","tool_name":"Bash","tool_use_id":"tool-1"}`, 200 * time.Millisecond, time.Minute},
		{"turn hook uses the outer cap", "stop", `{"session_id":"native-1","last_assistant_message":"answer"}`, time.Minute, 200 * time.Millisecond},
	} {
		t.Run(tt.name, func(t *testing.T) {
			setClaudeHookDeadlines(t, tt.tool, tt.outer)
			t.Setenv("AO_SESSION_ID", "ao-7")
			cfg := setConfigEnv(t)
			var calls atomic.Int32
			release := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				select {
				case <-r.Context().Done():
				case <-release:
				}
			}))
			t.Cleanup(srv.Close)
			t.Cleanup(func() { close(release) })
			writeRunFileFor(t, cfg, srv)

			start := time.Now()
			stdout, _, err := executeCLI(t, Deps{
				In:           strings.NewReader(tt.payload),
				ProcessAlive: func(int) bool { return true },
			}, "hooks", "claude-code", tt.event)
			elapsed := time.Since(start)
			if err != nil {
				t.Fatalf("hook must fail open, got %v", err)
			}
			if elapsed > 10*time.Second {
				t.Fatalf("hook waited %v on a hung daemon; want it bounded by its 200ms deadline", elapsed)
			}
			if stdout != "" {
				t.Fatalf("a timed-out hook must give no verdict, got stdout %q", stdout)
			}
			if calls.Load() != 1 {
				t.Fatalf("daemon calls = %d, want 1 (a transport failure is not safe to resend)", calls.Load())
			}
			failure, logErr := os.ReadFile(filepath.Join(cfg.dataDir, "hooks.log"))
			if logErr != nil || !strings.Contains(string(failure), tt.event) {
				t.Fatalf("timed-out delivery was not logged: %s %v", failure, logErr)
			}
		})
	}
}

// TestHooks_ClaudeStdinThatNeverClosesFailsOpen: the hook deadline also bounds
// reading the payload, for worker and reviewer hooks, so a stdin the agent
// never closes can't hold the hook until Claude Code kills it.
func TestHooks_ClaudeStdinThatNeverClosesFailsOpen(t *testing.T) {
	for _, tt := range []struct {
		name, env, event string
	}{
		{"worker", "AO_SESSION_ID", "pre-tool-use"},
		{"reviewer", "AO_REVIEW_SESSION_ID", "post-tool-use"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			setClaudeHookDeadlines(t, 200*time.Millisecond, 200*time.Millisecond)
			t.Setenv(tt.env, "ao-7")
			cfg := setConfigEnv(t)
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				_, _ = io.WriteString(w, `{"ok":true}`)
			}))
			t.Cleanup(srv.Close)
			writeRunFileFor(t, cfg, srv)
			stdin, stdinWriter := io.Pipe()
			t.Cleanup(func() { _ = stdinWriter.Close() })

			start := time.Now()
			stdout, _, err := executeCLI(t, Deps{In: stdin, ProcessAlive: func(int) bool { return true }},
				"hooks", "claude-code", tt.event)
			if err != nil || stdout != "" {
				t.Fatalf("hook must fail open with no verdict, got stdout %q, err %v", stdout, err)
			}
			if elapsed := time.Since(start); elapsed > 10*time.Second {
				t.Fatalf("hook waited %v on an open stdin; want it bounded by its 200ms deadline", elapsed)
			}
			if calls.Load() != 0 {
				t.Fatalf("daemon calls = %d, want 0 without a payload", calls.Load())
			}
			failure, logErr := os.ReadFile(filepath.Join(cfg.dataDir, "hooks.log"))
			if logErr != nil || !strings.Contains(string(failure), "read stdin") {
				t.Fatalf("timed-out stdin read was not logged: %s %v", failure, logErr)
			}
		})
	}
}

// TestReadHookPayloadReportsDeadlineAfterCompleteRead: a payload read in full
// just as the deadline passes still returns the deadline error, so the hook
// logs why it stopped instead of dropping the report silently.
func TestReadHookPayloadReportsDeadlineAfterCompleteRead(t *testing.T) {
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	c := &commandContext{deps: Deps{In: strings.NewReader(`{"session_id":"native-1"}`)}}
	if _, err := c.readHookPayload(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("readHookPayload error = %v, want %v", err, context.DeadlineExceeded)
	}
}

// TestHooks_ClaudeBusyRetriesStayInsideDeadline: ACTIVITY_PROJECTION_BUSY
// resends stop when one more would not fit before the Claude hook deadline,
// and the busy response stays the logged failure. The injected clock puts the
// hook near its deadline without waiting for it.
func TestHooks_ClaudeBusyRetriesStayInsideDeadline(t *testing.T) {
	for _, tt := range []struct {
		name      string
		remaining time.Duration
		wantCalls int32
	}{
		{"no room for a resend", 2 * time.Second, 1},
		{"room for one resend", 4 * time.Second, 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AO_SESSION_ID", "ao-7")
			cfg := setConfigEnv(t)
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(http.StatusServiceUnavailable)
				_ = json.NewEncoder(w).Encode(map[string]string{"code": "ACTIVITY_PROJECTION_BUSY", "message": "try again", "requestId": "busy-request"})
			}))
			t.Cleanup(srv.Close)
			writeRunFileFor(t, cfg, srv)
			skew := claudeHookDeadlineFor("pre-tool-use") - tt.remaining
			stdout, _, err := executeCLI(t, Deps{
				In:           strings.NewReader(`{"session_id":"native-1","tool_name":"Bash","tool_use_id":"tool-1"}`),
				ProcessAlive: func(int) bool { return true },
				Now:          func() time.Time { return time.Now().Add(skew) },
			}, "hooks", "claude-code", "pre-tool-use")
			if err != nil || stdout != "" {
				t.Fatalf("hook must fail open with no verdict, got stdout %q, err %v", stdout, err)
			}
			if calls.Load() != tt.wantCalls {
				t.Fatalf("daemon calls = %d, want %d", calls.Load(), tt.wantCalls)
			}
			failure, logErr := os.ReadFile(filepath.Join(cfg.dataDir, "hooks.log"))
			if logErr != nil || !strings.Contains(string(failure), "busy-request") {
				t.Fatalf("busy failure lost its request id: %s %v", failure, logErr)
			}
		})
	}
}

// TestHooks_ClaudeBusyResendCutOffKeepsBusyError: a resend that passed the
// time check can still be cut off when the daemon is slow to answer. The log
// keeps the earlier busy answer and its request id, not a bare deadline error.
func TestHooks_ClaudeBusyResendCutOffKeepsBusyError(t *testing.T) {
	setClaudeHookDeadlines(t, 2*time.Second, 2*time.Second)
	t.Setenv("AO_SESSION_ID", "ao-7")
	cfg := setConfigEnv(t)
	var calls atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) > 1 {
			select {
			case <-r.Context().Done():
			case <-release:
			}
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]string{"code": "ACTIVITY_PROJECTION_BUSY", "message": "try again", "requestId": "busy-request"})
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	writeRunFileFor(t, cfg, srv)
	stdout, _, err := executeCLI(t, Deps{
		In:           strings.NewReader(`{"session_id":"native-1","tool_name":"Bash","tool_use_id":"tool-1"}`),
		ProcessAlive: func(int) bool { return true },
		// The clock reports plenty of time left, so the resend starts and the
		// real 2s deadline cuts it off.
		Now: func() time.Time { return time.Now().Add(-time.Minute) },
	}, "hooks", "claude-code", "pre-tool-use")
	if err != nil || stdout != "" {
		t.Fatalf("hook must fail open with no verdict, got stdout %q, err %v", stdout, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("daemon calls = %d, want 2 (busy, then a resend cut off by the deadline)", calls.Load())
	}
	failure, logErr := os.ReadFile(filepath.Join(cfg.dataDir, "hooks.log"))
	if logErr != nil || !strings.Contains(string(failure), "busy-request") || !strings.Contains(string(failure), "cut off by the hook deadline") {
		t.Fatalf("cut-off resend lost the busy answer: %s %v", failure, logErr)
	}
}

// TestHooks_DeliveryFailureGoesToHooksLog covers the durable failure sink:
// agents swallow hook stderr, so a delivery failure must also land in
// $AO_DATA_DIR/hooks.log — and a delivered hook must not write the file at all.
func TestHooks_DeliveryFailureGoesToHooksLog(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		body    string
		wantLog bool
		wantIn  []string
	}{
		{
			name:    "daemon error is appended",
			status:  http.StatusInternalServerError,
			body:    `{"error":"internal","code":"BOOM","message":"boom"}`,
			wantLog: true,
			wantIn:  []string{"ao hooks claude-code session-end", "session=ao-7"},
		},
		{
			name:   "successful delivery writes nothing",
			status: http.StatusOK,
			body:   `{"ok":true}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AO_SESSION_ID", "ao-7")
			cfg := setConfigEnv(t)
			srv, _ := activityServer(t, tc.status, tc.body)
			writeRunFileFor(t, cfg, srv)

			_, _, err := executeCLI(t, Deps{
				In:           strings.NewReader(`{"reason":"logout"}`),
				ProcessAlive: func(int) bool { return true },
			}, "hooks", "claude-code", "session-end")
			if err != nil {
				t.Fatalf("hooks must exit 0, got: %v", err)
			}

			logPath := filepath.Join(cfg.dataDir, "hooks.log")
			data, err := os.ReadFile(logPath)
			if !tc.wantLog {
				if !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("hooks.log should not exist after a delivered hook, got err=%v data=%q", err, data)
				}
				return
			}
			if err != nil {
				t.Fatalf("hooks.log not written: %v", err)
			}
			for _, want := range tc.wantIn {
				if !strings.Contains(string(data), want) {
					t.Errorf("hooks.log missing %q:\n%s", want, data)
				}
			}
		})
	}
}

// TestHooks_HooksLogTruncatesPastCap asserts the size guard: an append against
// a hooks.log already past the cap truncates it first, so a persistently
// failing hook cannot grow the file without bound.
func TestHooks_HooksLogTruncatesPastCap(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "ao-7")
	cfg := setConfigEnv(t) // no run file written: every delivery fails
	logPath := filepath.Join(cfg.dataDir, "hooks.log")
	if err := os.MkdirAll(cfg.dataDir, 0o750); err != nil {
		t.Fatal(err)
	}
	oversized := strings.Repeat("x", maxHooksLogBytes+1)
	if err := os.WriteFile(logPath, []byte(oversized), 0o600); err != nil {
		t.Fatal(err)
	}

	_, _, err := executeCLI(t, Deps{
		In: strings.NewReader(`{"reason":"logout"}`),
	}, "hooks", "claude-code", "session-end")
	if err != nil {
		t.Fatalf("hooks must exit 0, got: %v", err)
	}

	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) > maxHooksLogBytes {
		t.Fatalf("hooks.log = %d bytes, want truncated below the %d cap", len(data), maxHooksLogBytes)
	}
	if !strings.Contains(string(data), "ao hooks claude-code session-end") {
		t.Errorf("truncated hooks.log missing the new failure line:\n%s", data)
	}
}

func TestHooks_DaemonErrorIsSwallowed(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "ao-7")
	cfg := setConfigEnv(t)
	srv, _ := activityServer(t, http.StatusInternalServerError,
		`{"error":"internal","code":"BOOM","message":"boom"}`)
	writeRunFileFor(t, cfg, srv)

	_, errOut, err := executeCLI(t, Deps{
		In:           strings.NewReader(`{"reason":"logout"}`),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "claude-code", "session-end")
	if err != nil {
		t.Fatalf("hooks must exit 0 even on a daemon error, got: %v", err)
	}
	if !strings.Contains(errOut, "ao hooks") {
		t.Errorf("expected the failure surfaced to stderr, got %q", errOut)
	}
}

func TestHooks_DaemonNotRunningStaysOutOfStderr(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, cfg testConfig)
		alive func(int) bool
	}{
		{
			name: "stale run-file",
			setup: func(t *testing.T, cfg testConfig) {
				if err := runfile.Write(cfg.runFile, runfile.Info{
					PID: 999999, Port: 3001, StartedAt: time.Unix(100, 0).UTC(),
				}); err != nil {
					t.Fatalf("write run-file: %v", err)
				}
			},
			alive: func(int) bool { return false },
		},
		{
			name:  "no run-file",
			setup: func(t *testing.T, cfg testConfig) {},
			alive: func(int) bool { return true },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AO_SESSION_ID", "ao-7")
			cfg := setConfigEnv(t)
			tc.setup(t, cfg)

			_, errOut, err := executeCLI(t, Deps{
				In:           strings.NewReader(`{"reason":"logout"}`),
				ProcessAlive: tc.alive,
			}, "hooks", "claude-code", "session-end")
			if err != nil {
				t.Fatalf("hooks must exit 0 when the daemon is down, got: %v", err)
			}
			if errOut != "" {
				t.Errorf("daemon-down must not reach the agent's stderr, got %q", errOut)
			}

			logged, err := os.ReadFile(filepath.Join(cfg.dataDir, hooksLogName))
			if err != nil {
				t.Fatalf("daemon-down must still be recorded in hooks.log: %v", err)
			}
			if !strings.Contains(string(logged), "daemon is not running") {
				t.Errorf("hooks.log missing the daemon-down notice, got %q", logged)
			}
		})
	}
}

func TestHooks_ReviewerPermissionRequestAnswersInsteadOfBlocking(t *testing.T) {
	// Claude Code ≥ 2.1.257 prompts on Bash commands its analyzer cannot verify
	// even when an allow rule matches (#4810). A headless reviewer has nobody to
	// answer, so the hook decides: the exact submit shapes are allowed, anything
	// else is denied, and no blocked activity is reported either way.
	// The shell literal, JSON-escaped for the hook payload; `it'\''s` is the
	// prompt's shell-escaped single quote.
	const submitMarkdown = `'<review markdown with it'\\''s fine>'`
	const findingBody = `'<single-line finding it'\\''s fine>'`
	cases := []struct {
		name    string
		payload string
		want    string
	}{
		{"review pickup", `{"tool_name":"Bash","tool_input":{"command":"ao review submit --session worker-7 --run run-1 --started --review-session rev-1 --launch launch-1"}}`, "allow"},
		{"other worker pickup", `{"tool_name":"Bash","tool_input":{"command":"ao review submit --session worker-9 --run run-1 --started --review-session rev-1 --launch launch-1"}}`, "deny"},
		{"incomplete pickup", `{"tool_name":"Bash","tool_input":{"command":"ao review submit --session worker-7 --run run-1 --started"}}`, "deny"},
		{"ao review submit pipe", `{"tool_name":"Bash","tool_input":{"command":"printf '%s' ` + submitMarkdown + ` | ao review submit --session worker-7 --run run-1 --verdict approved --body -"}}`, "allow"},
		{"submit with inline findings", `{"tool_name":"Bash","tool_input":{"command":"printf '%s' ` + submitMarkdown + ` | ao review submit --session worker-7 --run run-1 --verdict changes_requested --body - --comment-path src/auth.go --comment-line 42 --comment-body ` + findingBody + ` --comment-path src/x.go --comment-line 7 --comment-body 'second finding'"}}`, "allow"},
		{"gh api review post is no longer allowed", `{"tool_name":"Bash","tool_input":{"command":"printf '%s' '{ \"event\": \"COMMENT\", \"body\": \"ok\" }' | gh api --method POST repos/acme/app/pulls/12/reviews --input - --jq '.id'"}}`, "deny"},
		{"other worker session", `{"tool_name":"Bash","tool_input":{"command":"printf '%s' '{}' | ao review submit --session worker-9 --run run-1 --verdict approved --body -"}}`, "deny"},
		{"unset worker session id", `{"tool_name":"Bash","tool_input":{"command":"printf '%s' '{}' | ao review submit --session worker-7 --run run-1 --verdict approved --body -"}}`, "deny"},
		{"command substitution in operand", `{"tool_name":"Bash","tool_input":{"command":"printf '%s' '{}'$(id) | ao review submit --session worker-7 --run run-1 --verdict approved --body -"}}`, "deny"},
		{"heredoc submit", `{"tool_name":"Bash","tool_input":{"command":"cat > /tmp/r.md <<'EOF'\n{}\nEOF\nao review submit --session worker-7 --run run-1 --verdict approved --body - < /tmp/r.md"}}`, "deny"},
		{"env inspection", `{"tool_name":"Bash","tool_input":{"command":"pip3 show pkg | sed -n 1p; cat \"$(pip3 show pkg)\" || python3 -c \"print(1)\""}}`, "deny"},
		{"non-bash tool", `{"tool_name":"Read","tool_input":{"file_path":"/etc/passwd"}}`, "deny"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AO_REVIEW_SESSION_ID", "review-7")
			t.Setenv("AO_REVIEW_WORKER_SESSION_ID", "worker-7")
			if tc.name == "unset worker session id" || tc.name == "staged submit with unset worker session id" {
				t.Setenv("AO_REVIEW_WORKER_SESSION_ID", "")
			}
			t.Setenv("AO_REVIEW_HARNESS", "claude-code")
			cfg := setConfigEnv(t)
			srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
			writeRunFileFor(t, cfg, srv)

			out, errOut, err := executeCLI(t, Deps{
				In:           strings.NewReader(tc.payload),
				ProcessAlive: func(int) bool { return true },
			}, "hooks", "claude-code", "permission-request")
			if err != nil {
				t.Fatalf("unexpected error: %v\nstderr=%s", err, errOut)
			}
			if capture.hits != 0 {
				t.Fatalf("reviewer permission-request reported activity; body=%s", capture.body)
			}
			var res claudePermissionHookOutput
			if err := json.Unmarshal([]byte(out), &res); err != nil {
				t.Fatalf("decode hook output: %v\nout=%s", err, out)
			}
			if res.HookSpecificOutput.HookEventName != "PermissionRequest" {
				t.Fatalf("hookEventName = %q", res.HookSpecificOutput.HookEventName)
			}
			if got := res.HookSpecificOutput.Decision.Behavior; got != tc.want {
				t.Fatalf("behavior = %q, want %q\nout=%s", got, tc.want, out)
			}
			if tc.want == "deny" && res.HookSpecificOutput.Decision.Message == "" {
				t.Fatalf("deny carried no message: %s", out)
			}
		})
	}
}

func TestHooksSessionDeliveryPreservesCoordinationOrigin(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "ao-worker")
	t.Setenv("AO_RUNTIME_LAUNCH_ID", "launch-1")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)
	payload, _ := json.Marshal(map[string]string{"session_id": "native-1", "prompt": domain.WrapSessionDelivery("session-send:1", "orchestrator direction")})
	_, _, err := executeCLI(t, Deps{In: strings.NewReader(string(payload)), ProcessAlive: func(int) bool { return true }}, "hooks", "claude-code", "user-prompt-submit")
	if err != nil {
		t.Fatal(err)
	}
	var req setActivityAPIRequest
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatal(err)
	}
	if req.ConversationCheckpointOrigin != "coordination" || req.CoordinationID != "session-send:1" || req.LatestUserPrompt != "" {
		t.Fatalf("hook facts=%+v", req)
	}
}

func TestClaudeHookDeniesFirstArtifactUseOnly(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "qa-1")
	t.Setenv("AO_DATA_DIR", t.TempDir())
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)
	run := func(agent, event, tool string) string {
		t.Helper()
		stdout, _, err := executeCLI(t, Deps{
			In:           strings.NewReader(`{"session_id":"native","tool_name":"` + tool + `","tool_use_id":"tu-1"}`),
			ProcessAlive: func(int) bool { return true },
		}, "hooks", agent, event)
		if err != nil {
			t.Fatal(err)
		}
		return stdout
	}

	if out := run("claude-code", "pre-tool-use", "Bash"); out != "" {
		t.Fatalf("non-Artifact tool produced output: %q", out)
	}
	if out := run("codex", "pre-tool-use", "Artifact"); out != "" {
		t.Fatalf("non-Claude harness produced output: %q", out)
	}
	if out := run("claude-code", "post-tool-use", "Artifact"); out != "" {
		t.Fatalf("post-tool-use produced output: %q", out)
	}

	hits := capture.hits
	var got claudePreToolUseDenyOutput
	if err := json.Unmarshal([]byte(run("claude-code", "pre-tool-use", "Artifact")), &got); err != nil {
		t.Fatal(err)
	}
	if got.HookSpecificOutput.HookEventName != "PreToolUse" ||
		got.HookSpecificOutput.PermissionDecision != "deny" ||
		!strings.Contains(got.HookSpecificOutput.PermissionDecisionReason, "html_render") ||
		!strings.Contains(got.HookSpecificOutput.PermissionDecisionReason, "call Artifact again") ||
		strings.Contains(got.HookSpecificOutput.PermissionDecisionReason, "ao report") {
		t.Fatalf("unexpected decision: %+v", got)
	}
	if capture.hits != hits+1 {
		t.Fatalf("activity still reports on a denied Artifact: %d hits", capture.hits-hits)
	}
	if out := run("claude-code", "pre-tool-use", "Artifact"); out != "" {
		t.Fatalf("second Artifact use was blocked: %q", out)
	}
}

func TestClaudeHookArtifactNudgeFailsOpen(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "qa-1")
	setConfigEnv(t)
	t.Setenv("AO_DATA_DIR", "")
	// No daemon run file and no data dir: the hook must still exit cleanly with no decision.
	stdout, _, err := executeCLI(t, Deps{
		In:           strings.NewReader(`{"tool_name":"Artifact"}`),
		ProcessAlive: func(int) bool { return true },
	}, "hooks", "claude-code", "pre-tool-use")
	if err != nil || stdout != "" {
		t.Fatalf("stdout=%q err=%v", stdout, err)
	}
}

func TestHooksBackgroundCIWatch(t *testing.T) {
	t.Setenv("AO_SESSION_ID", "ao-7")
	t.Setenv("AO_RUNTIME_LAUNCH_ID", "launch-3")
	cfg := setConfigEnv(t)
	srv, capture := activityServer(t, http.StatusOK, `{"ok":true}`)
	writeRunFileFor(t, cfg, srv)
	for _, tc := range []struct{ command, task, want string }{
		{"gh run watch 123 -R acme/app --exit-status", "bg-1", "https://github.com/acme/app/actions/runs/123"},
		{"echo gh run watch 123 -R acme/app", "bg-1", ""},
		{"gh run watch 123 -R acme/app", "", ""},
		{"gh run watch 123 -R acme/app; echo secret", "bg-1", ""},
	} {
		input := `{"session_id":"native","tool_name":"Bash","tool_use_id":"tool-1","tool_input":{"command":"` + tc.command + `","run_in_background":true},"tool_response":{"backgroundTaskId":"` + tc.task + `","stdout":"private"}}`
		_, _, err := executeCLI(t, Deps{In: strings.NewReader(input), ProcessAlive: func(int) bool { return true }}, "hooks", "claude-code", "post-tool-use")
		if err != nil {
			t.Fatal(err)
		}
		var body setActivityAPIRequest
		if err := json.Unmarshal([]byte(capture.body), &body); err != nil {
			t.Fatal(err)
		}
		if body.State != "active" || body.AgentSessionID != "native" || body.LaunchID != "launch-3" || body.ToolUseID != "tool-1" {
			t.Fatal("missing interactive hook identity")
		}
		if body.CIWatchURL != tc.want || strings.Contains(capture.body, "private") || strings.Contains(capture.body, "bg-1") {
			t.Fatalf("watch=%q want %q or leaked payload", body.CIWatchURL, tc.want)
		}
	}
}

func TestClaudeDNSHookCause(t *testing.T) {
	const banner = "API Error: Can't reach the API server — check your internet or DNS (ENOTFOUND)"
	for _, tc := range []struct{ details, class, want string }{
		{banner, "api_error", "enotfound"},
		{"quoted: " + banner, "api_error", "api_error"},
		{banner + " elsewhere", "api_error", "api_error"},
		{banner, "invalid_model", "invalid_model"},
	} {
		payload, err := json.Marshal(map[string]string{"error": tc.class, "error_details": tc.details})
		if err != nil {
			t.Fatal(err)
		}
		class, code, refusal := hookStopFailureCause(payload, time.Now())
		if class != tc.want || code != 0 || refusal.Reason != "" {
			t.Fatalf("class=%q code=%d refusal=%+v, want %q", class, code, refusal, tc.want)
		}
	}
}
