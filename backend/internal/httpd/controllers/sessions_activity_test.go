package controllers_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	usagesvc "github.com/aoagents/agent-orchestrator/backend/internal/service/usage"
)

type fakeActivityRecorder struct {
	gotID     domain.SessionID
	gotSignal ports.ActivitySignal
	calls     int
	err       error
}

type fakeUsageHookRecorder struct {
	gotID     domain.SessionID
	gotSignal usagesvc.HookSignal
	calls     int
	err       error
}

func (f *fakeUsageHookRecorder) RecordHook(_ context.Context, id domain.SessionID, signal usagesvc.HookSignal) error {
	f.calls++
	f.gotID = id
	f.gotSignal = signal
	return f.err
}

func (f *fakeActivityRecorder) ApplyActivitySignal(_ context.Context, id domain.SessionID, s ports.ActivitySignal) error {
	f.calls++
	f.gotID = id
	f.gotSignal = s
	return f.err
}

func newActivityTestServer(t *testing.T, rec *fakeActivityRecorder) *httptest.Server {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	deps := httpd.APIDeps{}
	if rec != nil {
		deps.Activity = rec
	}
	srv := httptest.NewServer(httpd.NewRouterWithControl(config.Config{}, log, nil, deps, httpd.ControlDeps{}))
	t.Cleanup(srv.Close)
	return srv
}

func TestSessionsAPI_ActivityForwardsUsageMetadataWithoutChangingActivity(t *testing.T) {
	usage := &fakeUsageHookRecorder{}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := httptest.NewServer(httpd.NewRouterWithControl(config.Config{}, log, nil, httpd.APIDeps{UsageHooks: usage}, httpd.ControlDeps{}))
	t.Cleanup(srv.Close)

	body, status, _ := doRequest(t, srv, "POST", "/api/v1/sessions/ao-1/activity", `{
		"event":"subagent-stop",
		"agentSessionId":"native-1",
		"usage":{
			"harness":"claude-code",
			"providerId":"zai",
			"transcriptPath":"/tmp/main.jsonl",
			"modelId":"claude-sonnet",
			"subagentId":"sub-1",
			"subagentTranscriptPath":"/tmp/sub.jsonl"
		}
	}`)
	if status != http.StatusOK {
		t.Fatalf("activity = %d, want 200; body=%s", status, body)
	}
	if usage.calls != 1 || usage.gotID != "ao-1" {
		t.Fatalf("usage calls=%d id=%q", usage.calls, usage.gotID)
	}
	if usage.gotSignal.NativeSessionID != "native-1" ||
		usage.gotSignal.Harness != domain.HarnessClaudeCode ||
		usage.gotSignal.ProviderHint != "zai" ||
		usage.gotSignal.SubagentTranscriptPath != "/tmp/sub.jsonl" {
		t.Fatalf("usage signal = %+v", usage.gotSignal)
	}
}

func TestSessionsAPI_ActivityContentionRemainsRetryableAndRecordsUsage(t *testing.T) {
	activity := &fakeActivityRecorder{err: ports.ErrActivityProjectionContention}
	usage := &fakeUsageHookRecorder{}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := httptest.NewServer(httpd.NewRouterWithControl(config.Config{}, log, nil,
		httpd.APIDeps{Activity: activity, UsageHooks: usage}, httpd.ControlDeps{}))
	t.Cleanup(srv.Close)
	body, status, _ := doRequest(t, srv, "POST", "/api/v1/sessions/ao-1/activity",
		`{"state":"idle","event":"stop","agentSessionId":"native-1","launchId":"launch-1","usage":{"harness":"claude-code","transcriptPath":"/tmp/main.jsonl"}}`)
	if status != http.StatusServiceUnavailable || !strings.Contains(string(body), "ACTIVITY_PROJECTION_BUSY") {
		t.Fatalf("contention should be explicitly retryable: %d %s", status, body)
	}
	if usage.calls != 1 || usage.gotSignal.TranscriptPath != "/tmp/main.jsonl" {
		t.Fatalf("projection contention discarded independent usage signal: %+v", usage)
	}
}

func TestSessionsAPI_ActivitySanitizesAndBoundsUsageMetadata(t *testing.T) {
	usage := &fakeUsageHookRecorder{}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := httptest.NewServer(httpd.NewRouterWithControl(
		config.Config{},
		log,
		nil,
		httpd.APIDeps{UsageHooks: usage},
		httpd.ControlDeps{},
	))
	t.Cleanup(srv.Close)

	overlongPath := "/tmp/" + strings.Repeat("x", 4096) + ".jsonl"
	body, status, _ := doRequest(t, srv, "POST", "/api/v1/sessions/ao-1/activity", `{
		"event":"subagent-stop",
		"agentSessionId":"native-1",
		"usage":{
			"harness":"claude-\u001bcode",
			"transcriptPath":"/tmp/\u001bmain.jsonl",
			"modelId":"claude-\u001bsonnet",
			"subagentId":"sub-\u001b1",
			"subagentTranscriptPath":"`+overlongPath+`"
		}
	}`)
	if status != http.StatusOK {
		t.Fatalf("activity = %d, want 200; body=%s", status, body)
	}
	if usage.calls != 1 {
		t.Fatalf("usage calls=%d, want 1", usage.calls)
	}
	if usage.gotSignal.Harness != domain.HarnessClaudeCode ||
		usage.gotSignal.TranscriptPath != "/tmp/main.jsonl" ||
		usage.gotSignal.ModelID != "claude-sonnet" ||
		usage.gotSignal.SubagentID != "sub-1" ||
		usage.gotSignal.SubagentTranscriptPath != "" {
		t.Fatalf("sanitized usage signal = %+v", usage.gotSignal)
	}
}

func TestSessionsAPI_UsageOnlyUnknownSessionReturnsNotFound(t *testing.T) {
	usage := &fakeUsageHookRecorder{err: usagesvc.ErrUsageSessionNotFound}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := httptest.NewServer(httpd.NewRouterWithControl(
		config.Config{},
		log,
		nil,
		httpd.APIDeps{UsageHooks: usage},
		httpd.ControlDeps{},
	))
	t.Cleanup(srv.Close)

	body, status, _ := doRequest(t, srv, "POST", "/api/v1/sessions/missing/activity",
		`{"event":"session-start","agentSessionId":"native-1"}`)
	if status != http.StatusNotFound {
		t.Fatalf("activity = %d, want 404; body=%s", status, body)
	}
}

func TestSessionsAPI_ActivityForwardsMetadataOnlySessionStartToUsage(t *testing.T) {
	usage := &fakeUsageHookRecorder{}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := httptest.NewServer(httpd.NewRouterWithControl(
		config.Config{},
		log,
		nil,
		httpd.APIDeps{UsageHooks: usage},
		httpd.ControlDeps{},
	))
	t.Cleanup(srv.Close)

	body, status, _ := doRequest(t, srv, "POST", "/api/v1/sessions/ao-1/activity",
		`{"event":"session-start","agentSessionId":"codex-native-1","launchId":"launch-7"}`)
	if status != http.StatusOK {
		t.Fatalf("activity = %d, want 200; body=%s", status, body)
	}
	if usage.calls != 1 || usage.gotID != "ao-1" {
		t.Fatalf("usage calls=%d id=%q", usage.calls, usage.gotID)
	}
	if usage.gotSignal.Event != "session-start" ||
		usage.gotSignal.NativeSessionID != "codex-native-1" ||
		usage.gotSignal.LaunchID != "launch-7" ||
		usage.gotSignal.Harness != "" {
		t.Fatalf("usage signal = %+v", usage.gotSignal)
	}
}

func TestSessionsAPI_ActivityUsageFailureDoesNotRejectAgentSignal(t *testing.T) {
	usage := &fakeUsageHookRecorder{err: errors.New("usage storage unavailable")}
	activity := &fakeActivityRecorder{}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := httptest.NewServer(httpd.NewRouterWithControl(
		config.Config{},
		log,
		nil,
		httpd.APIDeps{Activity: activity, UsageHooks: usage},
		httpd.ControlDeps{},
	))
	t.Cleanup(srv.Close)

	body, status, _ := doRequest(t, srv, "POST", "/api/v1/sessions/ao-1/activity",
		`{"state":"idle","event":"session-end","agentSessionId":"native-1"}`)
	if status != http.StatusOK {
		t.Fatalf("activity = %d, want 200; body=%s", status, body)
	}
	if activity.calls != 1 || usage.calls != 1 {
		t.Fatalf("activity calls=%d usage calls=%d, want 1/1", activity.calls, usage.calls)
	}
}

func TestSessionsAPI_ActivityForwardsOrdinaryEventWithoutUsageMetadata(t *testing.T) {
	activity := &fakeActivityRecorder{}
	usage := &fakeUsageHookRecorder{}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := httptest.NewServer(httpd.NewRouterWithControl(
		config.Config{},
		log,
		nil,
		httpd.APIDeps{Activity: activity, UsageHooks: usage},
		httpd.ControlDeps{},
	))
	t.Cleanup(srv.Close)

	body, status, _ := doRequest(t, srv, "POST", "/api/v1/sessions/ao-1/activity",
		`{"state":"active","event":"post-tool-use","agentSessionId":"codex-native-1","launchId":"launch-1"}`)
	if status != http.StatusOK {
		t.Fatalf("activity = %d, want 200; body=%s", status, body)
	}
	if activity.calls != 1 || usage.calls != 1 {
		t.Fatalf("activity calls=%d usage calls=%d, want 1/1", activity.calls, usage.calls)
	}
	if usage.gotSignal.Event != "post-tool-use" ||
		usage.gotSignal.LaunchID != "launch-1" ||
		usage.gotSignal.NativeSessionID != "codex-native-1" ||
		usage.gotSignal.Harness != "" {
		t.Fatalf("usage signal = %+v", usage.gotSignal)
	}
}

func TestSessionsAPI_ActivityAppliesSignal(t *testing.T) {
	rec := &fakeActivityRecorder{}
	srv := newActivityTestServer(t, rec)

	body, status, _ := doRequest(t, srv, "POST", "/api/v1/sessions/ao-1/activity", `{"state":"waiting_input"}`)
	if status != http.StatusOK {
		t.Fatalf("activity = %d, want 200; body=%s", status, body)
	}
	var resp struct {
		OK        bool   `json:"ok"`
		SessionID string `json:"sessionId"`
		State     string `json:"state"`
	}
	mustJSON(t, body, &resp)
	if !resp.OK || resp.SessionID != "ao-1" || resp.State != "waiting_input" {
		t.Fatalf("activity response = %#v", resp)
	}
	if rec.calls != 1 || rec.gotID != "ao-1" {
		t.Fatalf("recorder calls=%d id=%q", rec.calls, rec.gotID)
	}
	if !rec.gotSignal.Valid || rec.gotSignal.State != domain.ActivityWaitingInput {
		t.Fatalf("recorder signal = %#v", rec.gotSignal)
	}
}

func TestSessionsAPI_ActivityAcceptsBlocked(t *testing.T) {
	rec := &fakeActivityRecorder{}
	srv := newActivityTestServer(t, rec)

	body, status, _ := doRequest(t, srv, "POST", "/api/v1/sessions/ao-1/activity", `{"state":"blocked"}`)
	if status != http.StatusOK {
		t.Fatalf("activity = %d, want 200; body=%s", status, body)
	}
	if !rec.gotSignal.Valid || rec.gotSignal.State != domain.ActivityBlocked {
		t.Fatalf("recorder signal = %#v", rec.gotSignal)
	}
}

// disconnectProbe simulates a projection that is still running when the hook
// client hangs up: the agent's hook runner kills `ao hooks` after its own
// timeout, dropping the connection mid-request (#259).
type disconnectProbe struct {
	entered chan struct{}
	release chan struct{}
	done    chan struct{}
	gotErr  error
}

func (p *disconnectProbe) ApplyActivitySignal(ctx context.Context, _ domain.SessionID, _ ports.ActivitySignal) error {
	close(p.entered)
	<-p.release
	// The handler must hand the projection a context that did not die with
	// the request; a canceled one here is what froze working sessions in
	// waiting_input.
	p.gotErr = ctx.Err()
	close(p.done)
	return nil
}

func TestSessionsAPI_ActivityProjectionSurvivesClientDisconnect(t *testing.T) {
	probe := &disconnectProbe{
		entered: make(chan struct{}),
		release: make(chan struct{}),
		done:    make(chan struct{}),
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := httptest.NewServer(httpd.NewRouterWithControl(config.Config{}, log, nil,
		httpd.APIDeps{Activity: probe}, httpd.ControlDeps{}))
	t.Cleanup(srv.Close)

	reqCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, srv.URL+"/api/v1/sessions/ao-1/activity",
		strings.NewReader(`{"state":"active","event":"post-tool-use"}`))
	if err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = http.DefaultClient.Do(req) }() // hangs up when canceled below

	<-probe.entered
	cancel() // the hook client dies mid-projection
	close(probe.release)
	<-probe.done

	if errors.Is(probe.gotErr, context.Canceled) {
		t.Fatalf("projection context died with the request: %v", probe.gotErr)
	}
}

func TestSessionsAPI_ActivityForwardsClaudeSubagentFacts(t *testing.T) {
	rec := &fakeActivityRecorder{}
	srv := newActivityTestServer(t, rec)
	body, status, _ := doRequest(t, srv, "POST", "/api/v1/sessions/ao-1/activity",
		`{"state":"idle","event":"stop","agentSessionId":"native-1","launchId":"launch-1","runningSubagentIds":["child-1","child-2"]}`)
	if status != http.StatusOK {
		t.Fatalf("activity = %d, want 200; body=%s", status, body)
	}
	if rec.gotSignal.RunningSubagentIDs == nil || len(*rec.gotSignal.RunningSubagentIDs) != 2 {
		t.Fatalf("running children = %+v", rec.gotSignal.RunningSubagentIDs)
	}
	body, status, _ = doRequest(t, srv, "POST", "/api/v1/sessions/ao-1/activity",
		`{"event":"subagent-stop","subagentId":"child-1","launchId":"launch-1"}`)
	if status != http.StatusOK || rec.gotSignal.SubagentID != "child-1" || rec.gotSignal.Valid {
		t.Fatalf("child completion: status=%d body=%s signal=%+v", status, body, rec.gotSignal)
	}
}

func TestSessionsAPI_ActivityThreadsCorrelationFields(t *testing.T) {
	// The optional correlation fields ride into the signal (sanitized); a
	// body without them (old CLIs) keeps producing a plain state-only signal,
	// which the other tests in this file pin.
	rec := &fakeActivityRecorder{}
	srv := newActivityTestServer(t, rec)

	body, status, _ := doRequest(t, srv, "POST", "/api/v1/sessions/ao-1/activity",
		`{"state":"active","event":"post-tool-use","toolName":"Bash","toolUseId":"toolu_42","launchId":"launch-7"}`)
	if status != http.StatusOK {
		t.Fatalf("activity = %d, want 200; body=%s", status, body)
	}
	want := ports.ActivitySignal{Valid: true, State: domain.ActivityActive, Event: "post-tool-use", ToolName: "Bash", ToolUseID: "toolu_42", LaunchID: "launch-7"}
	if rec.gotSignal != want {
		t.Fatalf("recorder signal = %#v, want %#v", rec.gotSignal, want)
	}
}

func TestSessionsAPI_ActivityThreadsConversationCheckpointOrigin(t *testing.T) {
	rec := &fakeActivityRecorder{}
	srv := newActivityTestServer(t, rec)

	body, status, _ := doRequest(t, srv, "POST", "/api/v1/sessions/ao-1/activity",
		`{"state":"active","event":"user-prompt-submit","conversationCheckpointOrigin":"coordination","coordinationId":"report-batch:abc123","providerTurnId":"native-turn"}`)
	if status != http.StatusOK {
		t.Fatalf("activity = %d, want 200; body=%s", status, body)
	}
	if rec.gotSignal.ConversationCheckpointOrigin != domain.ConversationCheckpointOriginCoordination {
		t.Fatalf("checkpoint origin = %q, want coordination", rec.gotSignal.ConversationCheckpointOrigin)
	}
	if rec.gotSignal.ProviderTurnID != "native-turn" {
		t.Fatalf("provider turn = %q", rec.gotSignal.ProviderTurnID)
	}
	if rec.gotSignal.CoordinationID != "report-batch:abc123" {
		t.Fatalf("coordination id = %q", rec.gotSignal.CoordinationID)
	}
}

func TestSessionsAPI_ActivityRejectsUnknownConversationCheckpointOrigin(t *testing.T) {
	rec := &fakeActivityRecorder{}
	srv := newActivityTestServer(t, rec)

	body, status, _ := doRequest(t, srv, "POST", "/api/v1/sessions/ao-1/activity",
		`{"state":"active","event":"user-prompt-submit","conversationCheckpointOrigin":"provider"}`)
	if status != http.StatusBadRequest {
		t.Fatalf("activity = %d, want 400; body=%s", status, body)
	}
	if !strings.Contains(string(body), `"code":"INVALID_CONVERSATION_CHECKPOINT_ORIGIN"`) {
		t.Fatalf("body = %s, want stable checkpoint-origin error code", body)
	}
}

func TestSessionsAPI_ActivityAcceptsMetadataOnlyAgentSessionID(t *testing.T) {
	rec := &fakeActivityRecorder{}
	srv := newActivityTestServer(t, rec)

	body, status, _ := doRequest(t, srv, "POST", "/api/v1/sessions/ao-1/activity",
		`{"event":"session-start","agentSessionId":"native-session-1"}`)
	if status != http.StatusOK {
		t.Fatalf("activity = %d, want 200; body=%s", status, body)
	}
	want := ports.ActivitySignal{Event: "session-start", AgentSessionID: "native-session-1"}
	if rec.gotSignal != want {
		t.Fatalf("recorder signal = %#v, want %#v", rec.gotSignal, want)
	}
}

func TestSessionsAPI_ActivityThreadsAgentSessionIDWithState(t *testing.T) {
	rec := &fakeActivityRecorder{}
	srv := newActivityTestServer(t, rec)

	body, status, _ := doRequest(t, srv, "POST", "/api/v1/sessions/ao-1/activity",
		`{"state":"idle","event":"stop","agentSessionId":"native-session-1","observedAt":"2026-09-13T00:00:00Z"}`)
	if status != http.StatusOK {
		t.Fatalf("activity = %d, want 200; body=%s", status, body)
	}
	want := ports.ActivitySignal{Valid: true, State: domain.ActivityIdle, Event: "stop", AgentSessionID: "native-session-1", Timestamp: time.Date(2026, 9, 13, 0, 0, 0, 0, time.UTC)}
	if rec.gotSignal != want {
		t.Fatalf("recorder signal = %#v, want %#v", rec.gotSignal, want)
	}
}

func TestSessionsAPI_ActivityCapsOverlongCorrelationFields(t *testing.T) {
	// Overlong values are dropped, not truncated: a truncated id could never
	// match its pre/post counterpart, so an empty value (fail-safe: no
	// correlated clear) is strictly better.
	rec := &fakeActivityRecorder{}
	srv := newActivityTestServer(t, rec)

	long := make([]byte, 300)
	for i := range long {
		long[i] = 'a'
	}
	body, status, _ := doRequest(t, srv, "POST", "/api/v1/sessions/ao-1/activity",
		`{"state":"active","event":"post-tool-use","toolUseId":"`+string(long)+`"}`)
	if status != http.StatusOK {
		t.Fatalf("activity = %d, want 200; body=%s", status, body)
	}
	if rec.gotSignal.ToolUseID != "" {
		t.Fatalf("overlong toolUseId not dropped: %q", rec.gotSignal.ToolUseID)
	}
	if rec.gotSignal.Event != "post-tool-use" {
		t.Fatalf("in-bounds event dropped: %#v", rec.gotSignal)
	}
}

func TestSessionsAPI_ActivityRejectsUnknownState(t *testing.T) {
	rec := &fakeActivityRecorder{}
	srv := newActivityTestServer(t, rec)

	body, status, _ := doRequest(t, srv, "POST", "/api/v1/sessions/ao-1/activity", `{"state":"napping"}`)
	assertErrorCode(t, body, status, http.StatusBadRequest, "INVALID_ACTIVITY_STATE")
	if rec.calls != 0 {
		t.Fatalf("recorder should not be called for an invalid state; calls=%d", rec.calls)
	}
}

func TestSessionsAPI_ActivityRejectsEmptyMetadataOnlyRequest(t *testing.T) {
	rec := &fakeActivityRecorder{}
	srv := newActivityTestServer(t, rec)

	body, status, _ := doRequest(t, srv, "POST", "/api/v1/sessions/ao-1/activity", `{"event":"session-start"}`)
	assertErrorCode(t, body, status, http.StatusBadRequest, "ACTIVITY_OR_SESSION_ID_REQUIRED")
	if rec.calls != 0 {
		t.Fatalf("recorder should not be called for an empty metadata request; calls=%d", rec.calls)
	}
}

func TestSessionsAPI_ActivityRejectsOverlongMetadataOnlySessionID(t *testing.T) {
	rec := &fakeActivityRecorder{}
	srv := newActivityTestServer(t, rec)
	longID := strings.Repeat("a", 300)

	body, status, _ := doRequest(t, srv, "POST", "/api/v1/sessions/ao-1/activity",
		`{"event":"session-start","agentSessionId":"`+longID+`"}`)
	assertErrorCode(t, body, status, http.StatusBadRequest, "ACTIVITY_OR_SESSION_ID_REQUIRED")
	if rec.calls != 0 {
		t.Fatalf("recorder should not be called for an overlong session id; calls=%d", rec.calls)
	}
}

func TestSessionsAPI_ActivityRejectsBadJSON(t *testing.T) {
	srv := newActivityTestServer(t, &fakeActivityRecorder{})

	body, status, _ := doRequest(t, srv, "POST", "/api/v1/sessions/ao-1/activity", `{`)
	assertErrorCode(t, body, status, http.StatusBadRequest, "INVALID_JSON")
}

func TestSessionsAPI_ActivityMissingSessionIs404(t *testing.T) {
	srv := newActivityTestServer(t, &fakeActivityRecorder{err: ports.ErrSessionNotFound})

	body, status, _ := doRequest(t, srv, "POST", "/api/v1/sessions/missing/activity", `{"state":"idle"}`)
	assertErrorCode(t, body, status, http.StatusNotFound, "SESSION_NOT_FOUND")
}

func TestSessionsAPI_ActivityRecorderErrorIs500(t *testing.T) {
	srv := newActivityTestServer(t, &fakeActivityRecorder{err: errors.New("boom")})

	body, status, _ := doRequest(t, srv, "POST", "/api/v1/sessions/ao-1/activity", `{"state":"exited"}`)
	assertErrorCode(t, body, status, http.StatusInternalServerError, "INTERNAL_ERROR")
}

func TestSessionsAPI_ActivityWithoutRecorderIs501(t *testing.T) {
	srv := newActivityTestServer(t, nil)

	body, status, _ := doRequest(t, srv, "POST", "/api/v1/sessions/ao-1/activity", `{"state":"idle"}`)
	assertErrorCode(t, body, status, http.StatusNotImplemented, "NOT_IMPLEMENTED")
}

type fakePushWatch struct {
	mu    sync.Mutex
	gotID domain.SessionID
	calls int
	done  chan struct{}
}

func (f *fakePushWatch) ReconcileSession(_ context.Context, id domain.SessionID) {
	f.mu.Lock()
	f.gotID = id
	f.calls++
	f.mu.Unlock()
	if f.done != nil {
		f.done <- struct{}{}
	}
}

// TestSessionsAPI_PostToolUseReconcilesPushWatch proves a worker's
// post-tool-use hook reconciles its branch tips (the push event path), and
// other events do not.
func TestSessionsAPI_PostToolUseReconcilesPushWatch(t *testing.T) {
	pushWatch := &fakePushWatch{done: make(chan struct{}, 4)}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := httptest.NewServer(httpd.NewRouterWithControl(config.Config{}, log, nil,
		httpd.APIDeps{Activity: &fakeActivityRecorder{}, PushWatch: pushWatch}, httpd.ControlDeps{}))
	t.Cleanup(srv.Close)

	body, status, _ := doRequest(t, srv, "POST", "/api/v1/sessions/ao-1/activity", `{"state":"active","event":"post-tool-use","toolName":"Bash"}`)
	if status != http.StatusOK {
		t.Fatalf("activity = %d, want 200; body=%s", status, body)
	}
	select {
	case <-pushWatch.done:
	case <-time.After(2 * time.Second):
		t.Fatal("post-tool-use did not reconcile push watch")
	}
	if pushWatch.gotID != "ao-1" {
		t.Fatalf("reconciled session = %q, want ao-1", pushWatch.gotID)
	}

	doRequest(t, srv, "POST", "/api/v1/sessions/ao-1/activity", `{"state":"idle","event":"stop"}`)
	time.Sleep(50 * time.Millisecond)
	pushWatch.mu.Lock()
	defer pushWatch.mu.Unlock()
	if pushWatch.calls != 1 {
		t.Fatalf("push watch calls = %d, want 1 (stop must not reconcile)", pushWatch.calls)
	}
}

func TestSessionsAPI_ActivityForwardsExitCode(t *testing.T) {
	rec := &fakeActivityRecorder{}
	srv := newActivityTestServer(t, rec)
	_, status, _ := doRequest(t, srv, "POST", "/api/v1/sessions/ao-1/activity",
		`{"state":"exited","event":"process-exited","launchId":"current","exitCode":23}`)
	sig := rec.gotSignal
	if status != http.StatusOK || sig.LaunchID != "current" || sig.ExitCode == nil || *sig.ExitCode != 23 {
		t.Fatalf("exit status=%d signal=%+v", status, sig)
	}
}

type ciWatchRecorder struct {
	*fakeSessionService
	called chan string
}

func (s *ciWatchRecorder) RecordCIWatch(_ context.Context, id domain.SessionID, launch, native, url string, _ time.Time) {
	s.called <- string(id) + " " + launch + " " + native + " " + url
}

func TestBackgroundCIWatchOnlyForInteractiveParentHook(t *testing.T) {
	svc := &ciWatchRecorder{newFakeSessionService(), make(chan string, 4)}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := httptest.NewServer(httpd.NewRouterWithControl(config.Config{}, log, nil, httpd.APIDeps{Sessions: svc, Activity: &fakeActivityRecorder{}}, httpd.ControlDeps{}))
	t.Cleanup(srv.Close)
	for _, extra := range []string{`,"subagentId":"child"`, `,"entrypoint":"sdk-cli"`, ""} {
		body, status, _ := doRequest(t, srv, "POST", "/api/v1/sessions/ao-1/activity", `{"state":"active","event":"post-tool-use","toolName":"Bash","toolUseId":"t1","launchId":"l1","agentSessionId":"native","ciWatchUrl":"https://github.com/acme/app/actions/runs/123"`+extra+`}`)
		if status != http.StatusOK {
			t.Fatalf("activity %d %s", status, body)
		}
	}
	if len(svc.called) != 1 || <-svc.called != "ao-1 l1 native https://github.com/acme/app/actions/runs/123" {
		t.Fatal("wrong watch attribution")
	}
}
