package activity

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/claudecode"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/codex"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/lifecycle"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

func rolloutRecord(at time.Time, payload string) string {
	return `{"timestamp":"` + at.UTC().Format("2006-01-02T15:04:05.000Z") + `","type":"event_msg","payload":` + payload + "}\n"
}

func failedTurn(at time.Time) string {
	return rolloutRecord(at, `{"type":"task_complete","turn_id":"t","last_agent_message":null,"error":{"message":"You've hit your usage limit.","codex_error_info":"usage_limit_exceeded"}}`)
}

func succeededTurn(at time.Time) string {
	return rolloutRecord(at, `{"type":"task_complete","turn_id":"t","last_agent_message":"done"}`)
}

func startedTurn(at time.Time) string {
	return rolloutRecord(at, `{"type":"task_started","turn_id":"t"}`)
}

type turnFailureHarness struct {
	ctx      context.Context
	store    *sqlite.Store
	manager  *lifecycle.Manager
	observer *TurnFailureObserver
	session  domain.SessionRecord
	rollout  string
}

// newTurnFailureHarness runs the real chain: a UserPromptSubmit hook signal
// makes the session active and records its native transcript path, then the
// observer reads that transcript through the harness's adapter and writes
// through the lifecycle manager into SQLite.
func newTurnFailureHarness(t *testing.T, promptAt time.Time) *turnFailureHarness {
	return newTranscriptFailureHarness(t, promptAt, turnTranscriptFacts{
		harness:        domain.HarnessCodex,
		agent:          func() ports.Agent { return codex.New() },
		seedRecord:     `{"type":"session_meta","payload":{"source":"cli"}}` + "\n",
		nativeSubdir:   filepath.Join("sessions", "2026", "10", "18"),
		fileName:       "rollout-2026-10-18T10-00-00-0199a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b.jsonl",
		agentSessionID: "0199a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b",
	})
}

// newClaudeTurnFailureHarness is the same chain for a Claude Code session:
// the transcript lives under the project's ~/.claude directory and the
// completed turn is the final assistant record carrying stop_reason end_turn.
func newClaudeTurnFailureHarness(t *testing.T, promptAt time.Time) *turnFailureHarness {
	return newTranscriptFailureHarness(t, promptAt, turnTranscriptFacts{
		harness: domain.HarnessClaudeCode,
		agent:   func() ports.Agent { return claudecode.New() },
		seedRecord: `{"parentUuid":null,"isSidechain":false,"type":"user","message":{"role":"user","content":"ship it"},` +
			`"timestamp":"2026-11-02T03:00:00.000Z","version":"2.1.316"}` + "\n",
		nativeSubdir:   filepath.Join("projects", "-Users-me-workspace"),
		fileName:       "8f2f7b5c-1c74-4d76-9a27-4b3e0a1c9d88.jsonl",
		agentSessionID: "8f2f7b5c-1c74-4d76-9a27-4b3e0a1c9d88",
	})
}

type turnTranscriptFacts struct {
	harness        domain.AgentHarness
	agent          func() ports.Agent
	seedRecord     string
	nativeSubdir   string
	fileName       string
	agentSessionID string
}

func newTranscriptFailureHarness(t *testing.T, promptAt time.Time, facts turnTranscriptFacts) *turnFailureHarness {
	t.Helper()
	ctx := context.Background()
	store, err := sqlitetest.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	workspace := t.TempDir()
	createdAt := promptAt.Add(-time.Minute)
	if err := store.UpsertProject(ctx, domain.ProjectRecord{ID: "turnfail", Path: workspace, RegisteredAt: createdAt}); err != nil {
		t.Fatal(err)
	}
	session, err := store.CreateSession(ctx, domain.SessionRecord{
		ProjectID: "turnfail",
		Kind:      domain.KindWorker,
		Harness:   facts.harness,
		Activity:  domain.Activity{State: domain.ActivityIdle, LastActivityAt: createdAt},
		CreatedAt: createdAt,
		UpdatedAt: createdAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	session.Metadata.RuntimeHandleID = "handle-1"
	session.Metadata.RuntimeLaunchID = "launch-1"
	if err := store.UpdateSession(ctx, session); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), facts.nativeSubdir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	rollout := filepath.Join(dir, facts.fileName)
	if err := os.WriteFile(rollout, []byte(facts.seedRecord), 0o600); err != nil {
		t.Fatal(err)
	}
	manager := lifecycle.New(store, nil)
	h := &turnFailureHarness{
		ctx: ctx, store: store, manager: manager, session: session, rollout: rollout,
		observer: NewTurnFailureObserver(store, manager, fakeAgents{facts.harness: facts.agent()},
			TurnFailureConfig{Logger: testLogger()}),
	}
	if err := manager.ApplyActivitySignal(ctx, session.ID, ports.ActivitySignal{
		Valid: true, State: domain.ActivityActive, Timestamp: promptAt, Event: "user-prompt-submit",
		LaunchID: "launch-1", AgentSessionID: facts.agentSessionID, TranscriptPath: rollout,
	}); err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *turnFailureHarness) appendRollout(t *testing.T, records ...string) {
	t.Helper()
	file, err := os.OpenFile(h.rollout, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	if _, err := file.WriteString(strings.Join(records, "")); err != nil {
		t.Fatal(err)
	}
}

func (h *turnFailureHarness) poll(t *testing.T) domain.SessionRecord {
	t.Helper()
	if err := h.observer.Poll(h.ctx); err != nil {
		t.Fatal(err)
	}
	got, ok, err := h.store.GetSession(h.ctx, h.session.ID)
	if err != nil || !ok {
		t.Fatalf("GetSession: ok=%v err=%v", ok, err)
	}
	return got
}

func TestTurnFailureObserverIdlesAFailedCodexTurn(t *testing.T) {
	promptAt := time.Now().UTC().Add(-10 * time.Second).Truncate(time.Millisecond)
	h := newTurnFailureHarness(t, promptAt)
	if got := h.poll(t); got.Activity.State != domain.ActivityActive {
		t.Fatalf("running turn: state = %q, want active", got.Activity.State)
	}
	if got, _, _ := h.store.GetSession(h.ctx, h.session.ID); got.Metadata.NativeTranscriptPath != h.rollout {
		t.Fatalf("hook did not record the rollout path: %q", got.Metadata.NativeTranscriptPath)
	}

	failedAt := promptAt.Add(2 * time.Second)
	h.appendRollout(t, startedTurn(promptAt.Add(100*time.Millisecond)), failedTurn(failedAt))
	got := h.poll(t)
	if got.Activity.State != domain.ActivityIdle {
		t.Fatalf("failed turn: state = %q, want idle", got.Activity.State)
	}
	// Dated when the turn ended, so terminal input typed after the failure
	// still outranks it for a Chat switch's idle proof.
	if !got.Activity.LastActivityAt.Equal(failedAt) {
		t.Fatalf("idle LastActivityAt = %v, want the failure time %v", got.Activity.LastActivityAt, failedAt)
	}

	// The next prompt starts a new turn; the old failure is not replayed.
	nextPromptAt := failedAt.Add(5 * time.Second)
	h.appendRollout(t, startedTurn(nextPromptAt))
	if err := h.manager.ApplyActivitySignal(h.ctx, h.session.ID, ports.ActivitySignal{
		Valid: true, State: domain.ActivityActive, Timestamp: nextPromptAt, Event: "user-prompt-submit", LaunchID: "launch-1",
	}); err != nil {
		t.Fatal(err)
	}
	if got := h.poll(t); got.Activity.State != domain.ActivityActive {
		t.Fatalf("next turn: state = %q, want active", got.Activity.State)
	}
}

// A resumed conversation whose last turn failed before this prompt must not
// idle the new turn, even before Codex writes the new turn's start. The same
// bounds an older completion: the prompt after it is the turn that is running.
func TestTurnFailureObserverDoesNotReplayAnEarlierFailure(t *testing.T) {
	promptAt := time.Now().UTC().Add(-10 * time.Second).Truncate(time.Millisecond)
	h := newTurnFailureHarness(t, promptAt)
	h.appendRollout(t, startedTurn(promptAt.Add(-time.Hour)), failedTurn(promptAt.Add(-time.Hour+time.Second)))
	if got := h.poll(t); got.Activity.State != domain.ActivityActive {
		t.Fatalf("state = %q, want active", got.Activity.State)
	}

	h = newTurnFailureHarness(t, promptAt)
	h.appendRollout(t, startedTurn(promptAt.Add(-time.Hour)), succeededTurn(promptAt.Add(-time.Hour+time.Second)))
	if got := h.poll(t); got.Activity.State != domain.ActivityActive {
		t.Fatalf("state = %q, want active (the completion predates the prompt)", got.Activity.State)
	}
}

// A transcript-proven completed turn idles the session when its own
// end-of-turn hook never reached the daemon — the #235 lost-stop case. When
// the hook does arrive it lands first and the idle session is no longer a
// candidate, so the observer never competes with it.
func TestTurnFailureObserverIdlesASuccessfulTurnWhoseHookWasLost(t *testing.T) {
	promptAt := time.Now().UTC().Add(-10 * time.Second).Truncate(time.Millisecond)
	h := newTurnFailureHarness(t, promptAt)
	h.appendRollout(t, startedTurn(promptAt.Add(100*time.Millisecond)), succeededTurn(promptAt.Add(3*time.Second)))
	got := h.poll(t)
	if got.Activity.State != domain.ActivityIdle {
		t.Fatalf("state = %q, want idle (the Stop hook was lost; the rollout proves the turn completed)", got.Activity.State)
	}
	if !got.Activity.LastActivityAt.Equal(promptAt.Add(3 * time.Second)) {
		t.Fatalf("idle LastActivityAt = %v, want the completion time %v", got.Activity.LastActivityAt, promptAt.Add(3*time.Second))
	}
}

// The same lost-stop case on a Claude Code session: the turn's final
// assistant record carries stop_reason end_turn, and the Stop hook that
// would have reported it never reached the daemon.
func TestTurnFailureObserverIdlesALostStopOnAClaudeTranscript(t *testing.T) {
	promptAt := time.Now().UTC().Add(-10 * time.Second).Truncate(time.Millisecond)
	h := newClaudeTurnFailureHarness(t, promptAt)
	if got := h.poll(t); got.Activity.State != domain.ActivityActive {
		t.Fatalf("running turn: state = %q, want active", got.Activity.State)
	}
	completedAt := promptAt.Add(3 * time.Second)
	completion := `{"parentUuid":"8f2f7b5c-1c74-4d76-9a27-4b3e0a1c9d88","isSidechain":false,"type":"assistant",` +
		`"message":{"role":"assistant","content":[{"type":"text","text":"done"}],"stop_reason":"end_turn"},` +
		`"timestamp":"` + completedAt.UTC().Format("2006-01-02T15:04:05.000Z") + `","version":"2.1.316"}` + "\n"
	h.appendRollout(t, completion)
	got := h.poll(t)
	if got.Activity.State != domain.ActivityIdle {
		t.Fatalf("completed turn: state = %q, want idle", got.Activity.State)
	}
	if !got.Activity.LastActivityAt.Equal(completedAt) {
		t.Fatalf("idle LastActivityAt = %v, want the end_turn time %v", got.Activity.LastActivityAt, completedAt)
	}
}

// Chat sessions report turn ends through their controller, so the store
// query that feeds the observer leaves them out.
func TestTurnFailureObserverIgnoresChatSessions(t *testing.T) {
	ctx := context.Background()
	store, err := sqlitetest.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.Now().UTC().Truncate(time.Millisecond)
	if err := store.UpsertProject(ctx, domain.ProjectRecord{ID: "turnfail", Path: t.TempDir(), RegisteredAt: now}); err != nil {
		t.Fatal(err)
	}
	rollout := filepath.Join(t.TempDir(), "rollout-2026-10-18T10-00-00-0199a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b.jsonl")
	if err := os.WriteFile(rollout, []byte(startedTurn(now.Add(-2*time.Second))+failedTurn(now.Add(-time.Second))), 0o600); err != nil {
		t.Fatal(err)
	}
	ids := map[domain.SessionMode]domain.SessionID{}
	for _, mode := range []domain.SessionMode{domain.SessionModeChat, domain.SessionModeTUI} {
		session, err := store.CreateSession(ctx, domain.SessionRecord{
			ProjectID: "turnfail",
			Kind:      domain.KindWorker,
			Harness:   domain.HarnessCodex,
			Mode:      mode,
			Activity:  domain.Activity{State: domain.ActivityActive, LastActivityAt: now.Add(-3 * time.Second)},
			Metadata:  domain.SessionMetadata{RuntimeLaunchID: "launch-1", NativeTranscriptPath: rollout},
			CreatedAt: now.Add(-time.Minute),
			UpdatedAt: now.Add(-time.Minute),
		})
		if err != nil {
			t.Fatal(err)
		}
		ids[mode] = session.ID
	}
	observer := NewTurnFailureObserver(store, lifecycle.New(store, nil),
		fakeAgents{domain.HarnessCodex: codex.New()}, TurnFailureConfig{Logger: testLogger()})
	if err := observer.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	for mode, want := range map[domain.SessionMode]domain.ActivityState{
		domain.SessionModeChat: domain.ActivityActive,
		domain.SessionModeTUI:  domain.ActivityIdle,
	} {
		got, ok, err := store.GetSession(ctx, ids[mode])
		if err != nil || !ok {
			t.Fatalf("GetSession(%s): ok=%v err=%v", mode, ok, err)
		}
		if got.Activity.State != want {
			t.Fatalf("%s session state = %q, want %q", mode, got.Activity.State, want)
		}
	}
}

// A completed turn demotes only a session believed to be mid-turn. A
// waiting_input pause is the agent asking the user something; its transcript
// still ends in a completed turn, and only a hook or the user may lift it.
func TestTurnFailureObserverLeavesWaitingInputToItsHook(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	rollout := filepath.Join(t.TempDir(), "rollout-2026-10-18T10-00-00-0199a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b.jsonl")
	if err := os.WriteFile(rollout, []byte(startedTurn(now.Add(-2*time.Second))+succeededTurn(now.Add(-time.Second))), 0o600); err != nil {
		t.Fatal(err)
	}
	candidate := func(id domain.SessionID, state domain.ActivityState) domain.TurnFailureCandidate {
		return domain.TurnFailureCandidate{
			ID:                   id,
			Harness:              domain.HarnessCodex,
			Activity:             domain.Activity{State: state, LastActivityAt: now.Add(-3 * time.Second)},
			LatestUserPromptAt:   now.Add(-2 * time.Second),
			Revision:             1,
			RuntimeLaunchID:      "launch-1",
			NativeTranscriptPath: rollout,
		}
	}
	sessions := fakeTurnFailureSessions{rows: []domain.TurnFailureCandidate{
		candidate("waiting-1", domain.ActivityWaitingInput),
		candidate("active-1", domain.ActivityActive),
	}}
	sink := &fakeSink{}
	observer := NewTurnFailureObserver(sessions, sink,
		fakeAgents{domain.HarnessCodex: codex.New()}, TurnFailureConfig{Logger: testLogger()})
	if err := observer.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(sink.signals) != 1 {
		t.Fatalf("signals = %d, want only the active session idled", len(sink.signals))
	}
	if sink.id != "active-1" {
		t.Fatalf("idled session = %q, want active-1", sink.id)
	}
	signal := sink.signals[0]
	if signal.State != domain.ActivityIdle || signal.Event != TurnCompletionEvent {
		t.Fatalf("signal = %#v, want the active session's turn-completed idle", signal)
	}
}

type fakeTurnFailureSessions struct {
	rows []domain.TurnFailureCandidate
}

func (f fakeTurnFailureSessions) ListTurnFailureCandidates(_ context.Context, harness domain.AgentHarness) ([]domain.TurnFailureCandidate, error) {
	var out []domain.TurnFailureCandidate
	for _, row := range f.rows {
		if row.Harness == harness {
			out = append(out, row)
		}
	}
	return out, nil
}

// countingHandler counts log records per level.
type countingHandler struct {
	mu     sync.Mutex
	counts map[slog.Level]int
}

func (h *countingHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *countingHandler) Handle(_ context.Context, record slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.counts == nil {
		h.counts = make(map[slog.Level]int)
	}
	h.counts[record.Level]++
	return nil
}

func (h *countingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }

func (h *countingHandler) WithGroup(string) slog.Handler { return h }

func (h *countingHandler) count(level slog.Level) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.counts[level]
}

type erroringSink struct {
	calls int
}

func (f *erroringSink) ApplyActivitySignal(context.Context, domain.SessionID, ports.ActivitySignal) error {
	f.calls++
	return errors.New("database is locked")
}

func turnFailureCandidate(t *testing.T, now time.Time) domain.TurnFailureCandidate {
	t.Helper()
	rollout := filepath.Join(t.TempDir(), "rollout-2026-10-18T10-00-00-0199a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b.jsonl")
	if err := os.WriteFile(rollout, []byte(startedTurn(now.Add(-2*time.Second))+failedTurn(now.Add(-time.Second))), 0o600); err != nil {
		t.Fatal(err)
	}
	return domain.TurnFailureCandidate{
		ID:                   "ao-1",
		Harness:              domain.HarnessCodex,
		Activity:             domain.Activity{State: domain.ActivityActive, LastActivityAt: now.Add(-3 * time.Second)},
		Revision:             7,
		RuntimeLaunchID:      "launch-1",
		NativeTranscriptPath: rollout,
	}
}

// A failure the lifecycle accepted but did not act on (a running subagent
// keeps the parent active, a stale launch is fenced) is sent and logged once,
// even as later writes move the session revision. A new launch or a newer
// failed turn is reported again.
func TestTurnFailureObserverReportsAFailureOnce(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	session := turnFailureCandidate(t, now)
	sessions := fakeTurnFailureSessions{rows: []domain.TurnFailureCandidate{session}}
	sink := &fakeSink{}
	logs := &countingHandler{}
	observer := NewTurnFailureObserver(sessions, sink,
		fakeAgents{domain.HarnessCodex: codex.New()}, TurnFailureConfig{Logger: slog.New(logs)})
	poll := func() {
		t.Helper()
		if err := observer.Poll(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	for range 3 {
		poll()
		sessions.rows[0].Revision++
	}
	if len(sink.signals) != 1 {
		t.Fatalf("signals = %d, want 1", len(sink.signals))
	}
	if got := logs.count(slog.LevelInfo); got != 1 {
		t.Fatalf("info logs = %d, want 1", got)
	}
	signal := sink.signals[0]
	if !signal.Valid || signal.State != domain.ActivityIdle || signal.Event != TurnFailureEvent ||
		signal.LaunchID != "launch-1" || signal.ExpectedHarness != domain.HarnessCodex ||
		signal.ExpectedRevision == nil || *signal.ExpectedRevision != 7 {
		t.Fatalf("signal = %#v", signal)
	}

	sessions.rows[0].RuntimeLaunchID = "launch-2"
	poll()
	poll()
	if len(sink.signals) != 2 || sink.signals[1].LaunchID != "launch-2" {
		t.Fatalf("after relaunch signals = %#v, want one more for launch-2", sink.signals)
	}

	file, err := os.OpenFile(session.NativeTranscriptPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	newerAt := now.Add(time.Second)
	_, err = file.WriteString(startedTurn(now) + failedTurn(newerAt))
	_ = file.Close()
	if err != nil {
		t.Fatal(err)
	}
	poll()
	poll()
	if len(sink.signals) != 3 || !sink.signals[2].Timestamp.Equal(newerAt) {
		t.Fatalf("after a newer failure signals = %#v, want one more dated %v", sink.signals, newerAt)
	}
	if got := logs.count(slog.LevelInfo); got != 3 {
		t.Fatalf("info logs = %d, want 3", got)
	}
}

// A report that keeps failing is retried every tick but logged once.
func TestTurnFailureObserverRateLimitsTheErrorLog(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	sink := &erroringSink{}
	logs := &countingHandler{}
	observer := NewTurnFailureObserver(fakeTurnFailureSessions{rows: []domain.TurnFailureCandidate{turnFailureCandidate(t, now)}},
		sink, fakeAgents{domain.HarnessCodex: codex.New()}, TurnFailureConfig{Logger: slog.New(logs)})
	for range 3 {
		if err := observer.Poll(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if sink.calls != 3 {
		t.Fatalf("report attempts = %d, want 3", sink.calls)
	}
	if got := logs.count(slog.LevelError); got != 1 {
		t.Fatalf("error logs = %d, want 1", got)
	}
}

// Replay a lost Claude StopFailure through the real transcript reader,
// observer, lifecycle and SQLite. The marker is synthetic, never a live ID.
func TestClaudeTranscriptRefusal(t *testing.T) {
	at := time.Now().UTC().Truncate(time.Minute).Add(-time.Minute)
	reset := at.Add(2 * time.Hour)
	for _, tc := range []struct {
		details string
		code    int
		reason  string
		reset   bool
	}{
		{"[1302][Rate limit reached for requests]", 1302, "rate_limit", false},
		{"[1308][Usage limit reached for 5 hour. Your limit will reset at " + reset.Format("15:04") + " (UTC)]", 1308, "usage_limit", true},
		{"[1308][Usage limit reached for 5 hour. Your limit will reset at <RESET_AT>]", 1308, "usage_limit", false},
		{"[1311][Your current subscription plan does not yet include access to model-x]", 1311, "model_unavailable", false},
		{"[1999][unknown]", 1999, "unknown", false},
		{"", 0, "unknown", false},
	} {
		t.Run(tc.details, func(t *testing.T) {
			h := newClaudeTurnFailureHarness(t, at.Add(-time.Second))
			var logs strings.Builder
			h.observer.logger = slog.New(slog.NewTextHandler(&logs, nil))
			h.appendRollout(t, `{"type":"assistant","timestamp":"`+at.Format(time.RFC3339)+`","isApiErrorMessage":true,"message":{"model":"<synthetic>","stop_reason":"stop_sequence","content":[{"type":"text","text":"API Error: Request rejected (429) · `+tc.details+`[MASKED_ID]"}]}}`+"\n")
			got := h.poll(t)
			f := got.Metadata.TurnFailure
			if got.Activity.State != domain.ActivityWaitingInput || f == nil || f.Source != domain.TurnFailureSourceTranscript || !f.At.Equal(at) || f.Code != 429 || f.ProviderCode != tc.code || f.Reason != tc.reason {
				t.Fatalf("state=%s failure=%+v", got.Activity.State, f)
			}
			if (f.ResetAt != nil) != tc.reset || (tc.reset && !f.ResetAt.Equal(reset)) {
				t.Fatalf("unexpected reset %v", f.ResetAt)
			}
			if strings.Contains(logs.String()+got.Metadata.ClaudeActivityFacts, "MASKED_ID") {
				t.Fatal("leaked request identifier")
			}
			if err := h.manager.ApplyActivitySignal(h.ctx, h.session.ID, ports.ActivitySignal{Valid: true, State: domain.ActivityIdle, Timestamp: at.Add(time.Second), Event: "stop", LaunchID: "launch-1"}); err != nil {
				t.Fatal(err)
			}
			if next := h.poll(t); next.Metadata.TurnFailure != nil || next.Activity.State != domain.ActivityIdle {
				t.Fatalf("success retained failure: %+v", next.Metadata.TurnFailure)
			}
		})
	}
}

// The exact marked DNS boundary is a durable diagnostic, not a successful
// end_turn or a quota refusal. No real provider or continuation is used.
func TestClaudeTranscriptDNSFailure(t *testing.T) {
	at := time.Now().UTC().Truncate(time.Second).Add(-time.Minute)
	h := newClaudeTurnFailureHarness(t, at.Add(-time.Second))
	var logs strings.Builder
	h.observer.logger = slog.New(slog.NewTextHandler(&logs, nil))
	h.appendRollout(t, `{"type":"assistant","timestamp":"`+at.Format(time.RFC3339)+`","isApiErrorMessage":true,"error":"api_error","message":{"stop_reason":"end_turn","content":[{"type":"text","text":"API Error: Can't reach the API server — check your internet or DNS (ENOTFOUND)"}]}}`+"\n")
	got := h.poll(t)
	f := got.Metadata.TurnFailure
	if got.Activity.State != domain.ActivityIdle || f == nil || f.Class != "enotfound" || f.Code != 0 || f.Reason != "" || f.Status != domain.TurnDiagIdentified || f.Source != domain.TurnFailureSourceTranscript || !f.At.Equal(at) || f.Reconcile != nil {
		t.Fatalf("state=%s failure=%+v", got.Activity.State, f)
	}
	if !strings.Contains(got.Metadata.ClaudeActivityFacts, `"class":"enotfound"`) {
		t.Fatal("diagnosis was not persisted in the durable fact")
	}
	if strings.Contains(logs.String()+got.Metadata.ClaudeActivityFacts, "Can't reach the API server") {
		t.Fatal("leaked raw provider text")
	}
	if next := h.poll(t); next.Revision != got.Revision || next.Metadata.TurnFailure == nil {
		t.Fatalf("duplicate poll changed the diagnostic: %+v", next.Metadata.TurnFailure)
	}
	if err := h.manager.ApplyActivitySignal(h.ctx, h.session.ID, ports.ActivitySignal{Valid: true, State: domain.ActivityActive, Timestamp: at.Add(time.Second), Event: "user-prompt-submit", LaunchID: "launch-1"}); err != nil {
		t.Fatal(err)
	}
	if next := h.poll(t); next.Metadata.TurnFailure != nil || next.Activity.State != domain.ActivityActive {
		t.Fatalf("new prompt did not clear the diagnostic: %+v", next.Metadata.TurnFailure)
	}
}
