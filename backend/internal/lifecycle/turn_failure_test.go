package lifecycle

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// fakeTurnEndDetector counts journal reads: the unknown-failure diagnostic
// must run exactly once per turn.
type fakeTurnEndDetector struct {
	calls int
	end   ports.TurnEnd
	ok    bool
	err   error
}

func (d *fakeTurnEndDetector) LastTurnEnd(context.Context, string) (ports.TurnEnd, bool, error) {
	d.calls++
	return d.end, d.ok, d.err
}

func turnFailureSession(st *fakeStore, id domain.SessionID, activeAt time.Time) domain.SessionRecord {
	rec := working(id)
	rec.Activity = domain.Activity{State: domain.ActivityActive, LastActivityAt: activeAt}
	rec.FirstSignalAt = activeAt
	rec.Metadata.RuntimeLaunchID = "launch-1"
	rec.Metadata.NativeTranscriptPath = "/native/transcript.jsonl"
	st.sessions[id] = rec
	return rec
}

func unknownFailureSignal(at time.Time, code int, class string) ports.ActivitySignal {
	return ports.ActivitySignal{
		Valid:     true,
		State:     domain.ActivityIdle,
		Timestamp: at,
		Event:     "stop-failure",
		// The daemon drops a hook that does not name the current launch.
		LaunchID: "launch-1",
		TurnFailure: &domain.TurnFailure{
			At:     at,
			Source: domain.TurnFailureSourceHook,
			Class:  class,
			Code:   code,
		},
	}
}

func recordedFailure(t *testing.T, m *Manager, st *fakeStore, id domain.SessionID) *domain.TurnFailure {
	t.Helper()
	got, ok, err := st.GetSession(context.Background(), id)
	if err != nil || !ok {
		t.Fatalf("GetSession: ok=%v err=%v", ok, err)
	}
	return got.Metadata.TurnFailure
}

// The acceptance core of fork issue #498, on synthetic deliveries only:
// an unclassified failure is a fact separate from its cause, diagnosed once
// by one read-only journal read, deduplicated, and cleared by a later
// successful turn. Known classes never reach this path.

func TestTurnFailureHookUnknown429RunsOneDiagnostic(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Second)
	m, st, _ := newManager(WithTurnEndDiagnostics(func(domain.AgentHarness) (ports.TranscriptTurnEndDetector, bool) {
		return &fakeTurnEndDetector{end: ports.TurnEnd{At: base.Add(time.Second), Message: "upstream said: status 429"}, ok: true}, true
	}))
	turnFailureSession(st, "mer-1", base)

	if err := m.ApplyActivitySignal(ctx, "mer-1", unknownFailureSignal(base.Add(time.Second), 0, "api_error")); err != nil {
		t.Fatal(err)
	}
	got := recordedFailure(t, m, st, "mer-1")
	if got == nil {
		t.Fatal("no failure recorded for an unclassified stop-failure")
	}
	if got.Code != 429 || got.Status != domain.TurnDiagIdentified {
		t.Fatalf("fact = %+v, want a parsed 429 marked identified", got)
	}
	if got.Source != domain.TurnFailureSourceHook || !got.At.Equal(base.Add(time.Second)) {
		t.Fatalf("fact provenance = %+v, want hook source at the failure time", got)
	}
	if got.Class != "api_error" {
		t.Fatalf("class = %q, want the sanitized provider token", got.Class)
	}
}

// A journal with no parseable code still proves the turn ended on an error:
// unknown, needs attention, and never a clean idle.
func TestTurnFailureHookUnknownNon429RecordsUnknown(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Second)
	detector := &fakeTurnEndDetector{end: ports.TurnEnd{At: base.Add(time.Second), Message: "model not found"}, ok: true}
	m, st, _ := newManager(WithTurnEndDiagnostics(func(domain.AgentHarness) (ports.TranscriptTurnEndDetector, bool) {
		return detector, true
	}))
	turnFailureSession(st, "mer-1", base)

	if err := m.ApplyActivitySignal(ctx, "mer-1", unknownFailureSignal(base.Add(time.Second), 0, "invalid_model")); err != nil {
		t.Fatal(err)
	}
	got := recordedFailure(t, m, st, "mer-1")
	if got == nil || got.Status != domain.TurnDiagUnknown || got.Code != 0 {
		t.Fatalf("fact = %+v, want unknown with no code", got)
	}
	if detector.calls != 1 {
		t.Fatalf("journal reads = %d, want exactly one", detector.calls)
	}
}

// A cause-less delivery still records the fact; the journal read supplies the
// code the CLI could not.
func TestTurnFailureCauseLessDeliveryStillRecords(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Second)
	detector := &fakeTurnEndDetector{end: ports.TurnEnd{At: base.Add(time.Second), Message: "429 from upstream"}, ok: true}
	m, st, _ := newManager(WithTurnEndDiagnostics(func(domain.AgentHarness) (ports.TranscriptTurnEndDetector, bool) {
		return detector, true
	}))
	turnFailureSession(st, "mer-1", base)

	sig := unknownFailureSignal(base.Add(time.Second), 0, "")
	if err := m.ApplyActivitySignal(ctx, "mer-1", sig); err != nil {
		t.Fatal(err)
	}
	got := recordedFailure(t, m, st, "mer-1")
	if got == nil || got.Class != "" || got.Code != 429 || got.Status != domain.TurnDiagIdentified {
		t.Fatalf("fact = %+v, want a cause-less fact with the journal's 429", got)
	}
}

// The journal cannot be read (or the harness has no detector): the fact
// stands, marked unverified — never a clean result, never a detail.
func TestTurnFailureUnreadableJournalIsUnverified(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Second)
	cases := []struct {
		name     string
		option   func(domain.AgentHarness) (ports.TranscriptTurnEndDetector, bool)
		path     string
		expected string
	}{
		{"detector errors", func(domain.AgentHarness) (ports.TranscriptTurnEndDetector, bool) {
			return &fakeTurnEndDetector{err: context.DeadlineExceeded}, true
		}, "/native/transcript.jsonl", domain.TurnDiagUnverified},
		{"journal has no boundary record", func(domain.AgentHarness) (ports.TranscriptTurnEndDetector, bool) {
			return &fakeTurnEndDetector{}, true
		}, "/native/transcript.jsonl", domain.TurnDiagUnverified},
		{"no transcript path", func(domain.AgentHarness) (ports.TranscriptTurnEndDetector, bool) {
			return &fakeTurnEndDetector{ok: true}, true
		}, "", domain.TurnDiagUnverified},
		{"diagnostics unwired", nil, "/native/transcript.jsonl", domain.TurnDiagUnverified},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var opts []Option
			if tc.option != nil {
				opts = append(opts, WithTurnEndDiagnostics(tc.option))
			}
			m, st, _ := newManager(opts...)
			rec := turnFailureSession(st, "mer-1", base)
			rec.Metadata.NativeTranscriptPath = tc.path
			st.sessions["mer-1"] = rec

			if err := m.ApplyActivitySignal(ctx, "mer-1", unknownFailureSignal(base.Add(time.Second), 0, "api_error")); err != nil {
				t.Fatal(err)
			}
			got := recordedFailure(t, m, st, "mer-1")
			if got == nil || got.Status != tc.expected {
				t.Fatalf("fact = %+v, want status %q", got, tc.expected)
			}
		})
	}
}

// A repeated delivery of the same failure changes nothing and never reruns
// the diagnostic.
func TestTurnFailureDuplicateDeliveryIsIgnored(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Second)
	detector := &fakeTurnEndDetector{end: ports.TurnEnd{At: base.Add(time.Second), Message: "status 503"}, ok: true}
	m, st, _ := newManager(WithTurnEndDiagnostics(func(domain.AgentHarness) (ports.TranscriptTurnEndDetector, bool) {
		return detector, true
	}))
	turnFailureSession(st, "mer-1", base)

	sig := unknownFailureSignal(base.Add(time.Second), 0, "api_error")
	if err := m.ApplyActivitySignal(ctx, "mer-1", sig); err != nil {
		t.Fatal(err)
	}
	if err := m.ApplyActivitySignal(ctx, "mer-1", sig); err != nil {
		t.Fatal(err)
	}
	if detector.calls != 1 {
		t.Fatalf("journal reads after a duplicate = %d, want 1", detector.calls)
	}
	got := recordedFailure(t, m, st, "mer-1")
	if got == nil || got.Code != 503 || got.Status != domain.TurnDiagIdentified {
		t.Fatalf("fact = %+v, want the first delivery's record", got)
	}
}

// A verified later successful turn clears the stale failure, and a fresh
// prompt starting a new turn does too. An interrupt does not: only verified
// success or a new turn may clear the record.
func TestTurnFailureClearedByLaterSuccessAndPrompt(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Second)
	failedAt := base.Add(time.Second)
	clearAt := failedAt.Add(time.Minute)

	t.Run("stop clears", func(t *testing.T) {
		m, st, _ := newManager()
		turnFailureSession(st, "mer-1", base)
		if err := m.ApplyActivitySignal(ctx, "mer-1", unknownFailureSignal(failedAt, 429, "api_error")); err != nil {
			t.Fatal(err)
		}
		if err := m.ApplyActivitySignal(ctx, "mer-1", ports.ActivitySignal{
			Valid: true, State: domain.ActivityIdle, Timestamp: clearAt, Event: "stop", LaunchID: "launch-1",
		}); err != nil {
			t.Fatal(err)
		}
		if got := recordedFailure(t, m, st, "mer-1"); got != nil {
			t.Fatalf("later successful stop left the stale failure: %+v", got)
		}
	})

	t.Run("observer completion clears", func(t *testing.T) {
		m, st, _ := newManager()
		turnFailureSession(st, "mer-1", base)
		if err := m.ApplyActivitySignal(ctx, "mer-1", unknownFailureSignal(failedAt, 429, "api_error")); err != nil {
			t.Fatal(err)
		}
		if err := m.ApplyActivitySignal(ctx, "mer-1", ports.ActivitySignal{
			Valid: true, State: domain.ActivityIdle, Timestamp: clearAt, Event: "turn-completed", LaunchID: "launch-1",
		}); err != nil {
			t.Fatal(err)
		}
		if got := recordedFailure(t, m, st, "mer-1"); got != nil {
			t.Fatalf("transcript-proven completion left the stale failure: %+v", got)
		}
	})

	t.Run("new prompt clears", func(t *testing.T) {
		m, st, _ := newManager()
		turnFailureSession(st, "mer-1", base)
		if err := m.ApplyActivitySignal(ctx, "mer-1", unknownFailureSignal(failedAt, 429, "api_error")); err != nil {
			t.Fatal(err)
		}
		if err := m.ApplyActivitySignal(ctx, "mer-1", ports.ActivitySignal{
			Valid: true, State: domain.ActivityActive, Timestamp: clearAt, Event: "user-prompt-submit", LaunchID: "launch-1",
		}); err != nil {
			t.Fatal(err)
		}
		if got := recordedFailure(t, m, st, "mer-1"); got != nil {
			t.Fatalf("a fresh prompt left the stale failure: %+v", got)
		}
	})

	t.Run("interrupt does not clear", func(t *testing.T) {
		m, st, _ := newManager()
		turnFailureSession(st, "mer-1", base)
		if err := m.ApplyActivitySignal(ctx, "mer-1", unknownFailureSignal(failedAt, 429, "api_error")); err != nil {
			t.Fatal(err)
		}
		if err := m.ApplyActivitySignal(ctx, "mer-1", ports.ActivitySignal{
			Valid: true, State: domain.ActivityIdle, Timestamp: clearAt, Event: "interrupt", LaunchID: "launch-1",
		}); err != nil {
			t.Fatal(err)
		}
		if got := recordedFailure(t, m, st, "mer-1"); got == nil {
			t.Fatal("an interrupt cleared the failure record; only verified success or a new turn may")
		}
	})
}

// A new native identity owns the conversation now: a failure recorded for the
// previous one is history. The realistic shape is a resume under the same
// runtime launch (a hook cannot carry a launch the session has not adopted).
func TestTurnFailureClearedByNewNativeIdentity(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Second)
	m, st, _ := newManager()
	rec := turnFailureSession(st, "mer-1", base)
	rec.Metadata.AgentSessionID = "native-1"
	rec.Metadata.AgentSessionIDLaunchID = "launch-1"
	st.sessions["mer-1"] = rec

	if err := m.ApplyActivitySignal(ctx, "mer-1", unknownFailureSignal(base.Add(time.Second), 429, "api_error")); err != nil {
		t.Fatal(err)
	}
	if err := m.ApplyActivitySignal(ctx, "mer-1", ports.ActivitySignal{
		Valid: true, State: domain.ActivityIdle, Timestamp: base.Add(2 * time.Second), Event: "session-start",
		LaunchID: "launch-1", AgentSessionID: "native-2",
	}); err != nil {
		t.Fatal(err)
	}
	if got := recordedFailure(t, m, st, "mer-1"); got != nil {
		t.Fatalf("new native identity kept the old failure: %+v", got)
	}
}

// A waiting stop-failure that carries no refusal fact — nothing refused the
// turn by status or reason — records nothing.
func TestTurnFailureKnownLimitRecordsNothing(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Second)
	m, st, _ := newManager()
	turnFailureSession(st, "mer-1", base)

	if err := m.ApplyActivitySignal(ctx, "mer-1", ports.ActivitySignal{
		Valid: true, State: domain.ActivityWaitingInput, Timestamp: base.Add(time.Second), Event: "stop-failure", LaunchID: "launch-1",
	}); err != nil {
		t.Fatal(err)
	}
	if got := recordedFailure(t, m, st, "mer-1"); got != nil {
		t.Fatalf("a waiting turn without a refusal recorded a fact: %+v", got)
	}
}

// A refused turn waits for the user and keeps its structured cause (fork issue
// #496), on synthetic deliveries shaped like the masked samples of the issue:
// the cause is recorded without a journal read, mirrored into the hook-fact
// blob the activity projection persists, and a later successful turn clears
// both.
func TestTurnFailureRefusedTurnKeepsAndClearsCause(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Second)
	failedAt := base.Add(time.Second)
	reset := failedAt.Add(2 * time.Hour)
	for _, tc := range []struct{ reason, wantStatus string }{
		{domain.TurnRefusalRateLimit, domain.TurnDiagIdentified},
		{domain.TurnRefusalUsageLimit, domain.TurnDiagIdentified},
		{domain.TurnRefusalModelUnavailable, domain.TurnDiagIdentified},
		{domain.TurnRefusalUnknown, domain.TurnDiagUnknown},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			detector := &fakeTurnEndDetector{ok: true}
			m, st, _ := newManager(WithTurnEndDiagnostics(func(domain.AgentHarness) (ports.TranscriptTurnEndDetector, bool) {
				return detector, true
			}))
			// Only a harness with a hook-fact blob keeps a durable copy.
			rec := turnFailureSession(st, "mer-1", base)
			rec.Harness = domain.HarnessClaudeCode
			st.sessions["mer-1"] = rec
			if err := m.ApplyActivitySignal(ctx, "mer-1", ports.ActivitySignal{
				Valid: true, State: domain.ActivityWaitingInput, Timestamp: failedAt, Event: "stop-failure", LaunchID: "launch-1",
				TurnFailure: &domain.TurnFailure{
					At: failedAt, Source: domain.TurnFailureSourceHook, Class: "api_error", Code: 429,
					Reason: tc.reason, ProviderCode: 1308, ResetAt: &reset,
				},
			}); err != nil {
				t.Fatal(err)
			}
			got := recordedFailure(t, m, st, "mer-1")
			if got == nil || got.Reason != tc.reason || got.ProviderCode != 1308 ||
				got.ResetAt == nil || !got.ResetAt.Equal(reset) || got.Status != tc.wantStatus {
				t.Fatalf("fact = %+v, want the refused turn's cause kept as %s", got, tc.wantStatus)
			}
			if detector.calls != 0 {
				t.Fatalf("a refused turn ran the journal read %d times", detector.calls)
			}
			stored, _, err := st.GetSession(ctx, "mer-1")
			if err != nil || stored.Activity.State != domain.ActivityWaitingInput {
				t.Fatalf("a refused turn left the waiting pause: %+v %v", stored.Activity, err)
			}
			if blob := stored.Metadata.ClaudeActivityFacts + stored.Metadata.CodexActivityFacts; !strings.Contains(blob, `"turnFailure"`) {
				t.Fatalf("the cause reached no durable blob: %q", blob)
			}

			if err := m.ApplyActivitySignal(ctx, "mer-1", ports.ActivitySignal{
				Valid: true, State: domain.ActivityIdle, Timestamp: reset, Event: "stop", LaunchID: "launch-1",
			}); err != nil {
				t.Fatal(err)
			}
			if got := recordedFailure(t, m, st, "mer-1"); got != nil {
				t.Fatalf("a later successful stop left the stale cause: %+v", got)
			}
			stored, _, _ = st.GetSession(ctx, "mer-1")
			if blob := stored.Metadata.ClaudeActivityFacts + stored.Metadata.CodexActivityFacts; strings.Contains(blob, `"turnFailure"`) {
				t.Fatalf("a later successful stop left the stale cause in the durable blob: %q", blob)
			}
		})
	}
}

// An unclassified failure stays a checkpoint fact only (fork issue #498):
// only a refused turn reaches the durable blob.
func TestTurnFailureUnclassifiedStaysOutOfTheBlob(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Second)
	m, st, _ := newManager()
	rec := turnFailureSession(st, "mer-1", base)
	rec.Harness = domain.HarnessClaudeCode
	st.sessions["mer-1"] = rec

	if err := m.ApplyActivitySignal(ctx, "mer-1", unknownFailureSignal(base.Add(time.Second), 503, "api_error")); err != nil {
		t.Fatal(err)
	}
	if got := recordedFailure(t, m, st, "mer-1"); got == nil || got.Reason != "" {
		t.Fatalf("fact = %+v, want the unclassified failure kept as a checkpoint fact", got)
	}
	stored, _, _ := st.GetSession(ctx, "mer-1")
	if strings.Contains(stored.Metadata.ClaudeActivityFacts, `"turnFailure"`) {
		t.Fatalf("an unclassified failure reached the durable blob: %q", stored.Metadata.ClaudeActivityFacts)
	}
}

// The observer's transcript-sourced fact (its journal read already produced
// the outcome) is stored verbatim, without a second journal read.
func TestTurnFailureTranscriptSourceStoresObserverOutcome(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Second)
	detector := &fakeTurnEndDetector{ok: true}
	m, st, _ := newManager(WithTurnEndDiagnostics(func(domain.AgentHarness) (ports.TranscriptTurnEndDetector, bool) {
		return detector, true
	}))
	turnFailureSession(st, "mer-1", base)

	if err := m.ApplyActivitySignal(ctx, "mer-1", ports.ActivitySignal{
		Valid: true, State: domain.ActivityIdle, Timestamp: base.Add(time.Second), Event: "stop-failure", LaunchID: "launch-1",
		TurnFailure: &domain.TurnFailure{
			At: base.Add(time.Second), Source: domain.TurnFailureSourceTranscript,
			Code: 429, Status: domain.TurnDiagIdentified,
		},
	}); err != nil {
		t.Fatal(err)
	}
	got := recordedFailure(t, m, st, "mer-1")
	if got == nil || got.Source != domain.TurnFailureSourceTranscript || got.Code != 429 || got.Status != domain.TurnDiagIdentified {
		t.Fatalf("fact = %+v, want the observer's outcome verbatim", got)
	}
	if detector.calls != 0 {
		t.Fatalf("transcript-sourced facts reran the journal read %d times", detector.calls)
	}
}

// A delivery older than the recorded failure cannot rewrite the record.
func TestTurnFailureOlderDeliveryCannotRewrite(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Second)
	m, st, _ := newManager()
	turnFailureSession(st, "mer-1", base)

	if err := m.ApplyActivitySignal(ctx, "mer-1", unknownFailureSignal(base.Add(2*time.Second), 503, "api_error")); err != nil {
		t.Fatal(err)
	}
	if err := m.ApplyActivitySignal(ctx, "mer-1", unknownFailureSignal(base.Add(time.Second), 429, "api_error")); err != nil {
		t.Fatal(err)
	}
	got := recordedFailure(t, m, st, "mer-1")
	if got == nil || got.Code != 503 || !got.At.Equal(base.Add(2*time.Second)) {
		t.Fatalf("fact = %+v, want the newer failure kept", got)
	}
}

func TestQuotaStopScreenPersistsUntilNewTurn(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Second)
	m, st, _ := newManager()
	rec := turnFailureSession(st, "mer-1", base)
	rec.Harness = domain.HarnessClaudeCode
	st.sessions[rec.ID] = rec
	apply := func(event string, state domain.ActivityState, offset time.Duration, f *domain.TurnFailure) {
		t.Helper()
		if err := m.ApplyActivitySignal(ctx, rec.ID, ports.ActivitySignal{
			Valid: true, State: state, Timestamp: base.Add(offset), Event: event, LaunchID: "launch-1", TurnFailure: f,
		}); err != nil {
			t.Fatal(err)
		}
	}
	screen := &domain.TurnFailure{Source: domain.TurnFailureSourceScreen, Code: 429, ProviderCode: 1308, Reason: domain.TurnRefusalUsageLimit}
	apply("terminal-waiting-input", domain.ActivityWaitingInput, time.Second, screen)
	stored, _, _ := st.GetSession(ctx, rec.ID)
	if !strings.Contains(stored.Metadata.ClaudeActivityFacts, `"source":"screen"`) {
		t.Fatalf("missing durable screen evidence: %s", stored.Metadata.ClaudeActivityFacts)
	}
	reset := base.Add(time.Hour)
	hook := *screen
	hook.Source = domain.TurnFailureSourceHook
	hook.ResetAt = &reset
	apply("stop-failure", domain.ActivityWaitingInput, 2*time.Second, &hook)
	apply("terminal-waiting-input", domain.ActivityWaitingInput, 2*time.Hour, screen)
	got := recordedFailure(t, m, st, rec.ID)
	if got == nil || got.Source != domain.TurnFailureSourceHook || got.ResetAt == nil || !got.ResetAt.Equal(reset) {
		t.Fatalf("lost hook after reset: %+v", got)
	}
	apply("user-prompt-submit", domain.ActivityActive, 3*time.Hour, nil)
	if got := recordedFailure(t, m, st, rec.ID); got != nil {
		t.Fatalf("new turn retained quota stop: %+v", got)
	}
}

func TestQuotaStopDelayedHook(t *testing.T) {
	t.Run("human", func(t *testing.T) { testQuotaStopDelayedHook(t, false, false) })
	t.Run("coordination", func(t *testing.T) { testQuotaStopDelayedHook(t, true, false) })
	t.Run("late human prompt after coordination", func(t *testing.T) { testQuotaStopDelayedHook(t, true, true) })
}

func testQuotaStopDelayedHook(t *testing.T, coordination, delayedHuman bool) {
	base := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	m, st, _ := newManager()
	rec := turnFailureSession(st, "mer-1", base.Add(-time.Hour))
	rec.Harness = domain.HarnessClaudeCode
	st.sessions[rec.ID] = rec
	apply := func(event string, at time.Time, state domain.ActivityState, failure *domain.TurnFailure) {
		t.Helper()
		signal := ports.ActivitySignal{Valid: true, State: state, Event: event, Timestamp: at, LaunchID: "launch-1", TurnFailure: failure}
		if delayedHuman && event != "terminal-waiting-input" {
			signal.AgentSessionID = "native-1"
		}
		if err := m.ApplyActivitySignal(ctx, rec.ID, signal); err != nil {
			t.Fatal(err)
		}
	}
	if coordination {
		humanAt := base.Add(-3 * time.Second)
		nativeID := ""
		if delayedHuman {
			nativeID = "native-1"
		} else {
			apply("user-prompt-submit", humanAt, domain.ActivityActive, nil)
		}
		if err := m.ApplyActivitySignal(ctx, rec.ID, ports.ActivitySignal{
			Valid: true, State: domain.ActivityActive, Timestamp: base.Add(-time.Second),
			Event: "user-prompt-submit", LaunchID: "launch-1", AgentSessionID: nativeID, ConversationCheckpointOrigin: domain.ConversationCheckpointOriginCoordination,
		}); err != nil {
			t.Fatal(err)
		}
		want := domain.ConversationCheckpointCoordination
		if delayedHuman {
			apply("user-prompt-submit", humanAt, domain.ActivityActive, nil)
			want = domain.ConversationCheckpointPrompt
		}
		stored, _, _ := st.GetSession(ctx, rec.ID)
		if stored.Metadata.ConversationCheckpointState != want || !stored.Metadata.LatestUserPromptAt.Equal(humanAt) {
			t.Fatal("coordination changed human prompt time or lost checkpoint")
		}
	} else {
		apply("user-prompt-submit", base.Add(-time.Second), domain.ActivityActive, nil)
	}
	screenAt := base.Add(time.Minute)
	screen := domain.TurnFailure{At: screenAt, Source: domain.TurnFailureSourceScreen, Code: 429, ProviderCode: 1308, Reason: domain.TurnRefusalUsageLimit}
	apply("terminal-waiting-input", screenAt, domain.ActivityWaitingInput, &screen)
	reset := base.Add(time.Hour)
	hook := screen
	hook.Source = domain.TurnFailureSourceHook
	hook.ResetAt = &reset
	// A late delivery from the previous turn must not claim this screen.
	hook.At = base.Add(-2 * time.Second)
	apply("stop-failure", hook.At, domain.ActivityWaitingInput, &hook)
	if got := recordedFailure(t, m, st, rec.ID); got == nil || got.Source != domain.TurnFailureSourceScreen {
		t.Fatalf("previous turn replaced screen: %+v", got)
	}
	// The controller timestamps both the signal and the fact at observation.
	hook.At = base
	apply("stop-failure", hook.At, domain.ActivityWaitingInput, &hook)
	got := recordedFailure(t, m, st, rec.ID)
	if got == nil || got.Source != domain.TurnFailureSourceHook || !got.At.Equal(base) || got.ResetAt == nil || !got.ResetAt.Equal(reset) {
		t.Fatalf("delayed hook lost: %+v", got)
	}
	stored, _, _ := st.GetSession(ctx, rec.ID)
	if !stored.Activity.LastActivityAt.Equal(screenAt) || !strings.Contains(stored.Metadata.ClaudeActivityFacts, `"source":"hook"`) {
		t.Fatalf("unexpected projection: %+v %s", stored.Activity, stored.Metadata.ClaudeActivityFacts)
	}
}

// A correlated continuation ACK updates the #678 receipt, not the provider
// refusal itself. It must not be counted as a second local quota event.
func TestClaudeQuotaTelemetryDoesNotCountContinuationACK(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Second)
	sink := &telemetrySink{}
	m, st, _ := newManager(WithTelemetry(sink))
	const id domain.SessionID = "mer-1"
	const delivery = "synthetic-quota-continuation"
	quotaStopped(t, m, st, id, base, base.Add(time.Hour))

	checkEvents := func(want ...time.Time) {
		t.Helper()
		var got []time.Time
		for _, ev := range sink.events {
			if ev.Name == ports.ClaudeQuotaEvent {
				got = append(got, ev.OccurredAt)
				if ev.RequestID != "" || ev.SessionID == nil || *ev.SessionID != id {
					t.Fatalf("unexpected quota event identity: %+v", ev)
				}
			}
		}
		if len(got) != len(want) {
			t.Fatalf("quota event timestamps = %v, want %v", got, want)
		}
		for i := range want {
			if !got[i].Equal(want[i]) {
				t.Fatalf("quota event timestamps = %v, want %v", got, want)
			}
		}
	}

	failedAt := base.Add(time.Second)
	checkEvents(failedAt)
	// Seed a durable, unacknowledged receipt without starting any runtime.
	rec := st.sessions[id]
	failure := *rec.Metadata.TurnFailure
	failure.Reconcile = &domain.TurnReconcile{
		At: base.Add(2 * time.Second), Outcome: domain.TurnReconcilePending,
		DeliveryID: delivery, Attempts: 1,
	}
	rec.Metadata.TurnFailure = &failure
	keepTurnFailureFacts(rec.Harness, &rec.Metadata)
	st.sessions[id] = rec

	ackAt := base.Add(3 * time.Second)
	ack := ports.ActivitySignal{
		Valid: true, State: domain.ActivityActive, Timestamp: ackAt,
		Event: "user-prompt-submit", LaunchID: "launch-1",
		ConversationCheckpointOrigin: domain.ConversationCheckpointOriginCoordination,
		CoordinationID:               delivery,
	}
	if err := m.ApplyActivitySignal(ctx, id, ack); err != nil {
		t.Fatal(err)
	}
	decision := storedDecision(t, st, id)
	if decision.Outcome != domain.TurnReconcileResumed || decision.AcceptedAt == nil ||
		!decision.AcceptedAt.Equal(ackAt) || decision.DeliveryID != delivery {
		t.Fatalf("continuation ACK was not durably recorded: %+v", decision)
	}
	checkEvents(failedAt)

	nextAt := base.Add(4 * time.Second)
	next := ports.ActivitySignal{
		Valid: true, State: domain.ActivityWaitingInput, Timestamp: nextAt,
		Event: "stop-failure", LaunchID: "launch-1",
		TurnFailure: &domain.TurnFailure{
			At: nextAt, Source: domain.TurnFailureSourceHook, Class: "api_error",
			Code: 429, ProviderCode: 1302, Reason: domain.TurnRefusalRateLimit,
		},
	}
	if err := m.ApplyActivitySignal(ctx, id, next); err != nil {
		t.Fatal(err)
	}
	checkEvents(failedAt, nextAt)
	decision = storedDecision(t, st, id)
	if decision.Outcome != domain.TurnReconcileBlocked || decision.DeliveryID != delivery ||
		decision.AcceptedAt == nil || !decision.AcceptedAt.Equal(ackAt) {
		t.Fatalf("new refusal lost the existing reconciliation receipt: %+v", decision)
	}
	if err := m.ApplyActivitySignal(ctx, id, next); err != nil {
		t.Fatal(err)
	}
	checkEvents(failedAt, nextAt)
}

func TestTurnFailureDNSDoesNotLosePriorQuotaReceipt(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Second)
	detector := &fakeTurnEndDetector{ok: true}
	m, st, _ := newManager(WithTurnEndDiagnostics(func(domain.AgentHarness) (ports.TranscriptTurnEndDetector, bool) { return detector, true }))
	rec := turnFailureSession(st, "mer-1", base)
	rec.Harness = domain.HarnessClaudeCode
	receipt := &domain.TurnReconcile{At: base, Outcome: domain.TurnReconcileResumed, DeliveryID: "previous", AcceptedAt: &base}
	rec.Metadata.TurnFailure = &domain.TurnFailure{At: base, Class: "rate_limit", Reason: domain.TurnRefusalRateLimit, Code: 429, Reconcile: receipt}
	st.sessions["mer-1"] = rec
	if err := m.ApplyActivitySignal(ctx, "mer-1", unknownFailureSignal(base.Add(time.Second), 0, "enotfound")); err != nil {
		t.Fatal(err)
	}
	got := recordedFailure(t, m, st, "mer-1")
	if got == nil || got.Class != "enotfound" || got.Status != domain.TurnDiagIdentified || got.Code != 0 || got.Reason != "" || got.Reconcile == nil || got.Reconcile.DeliveryID != receipt.DeliveryID || got.Reconcile.AcceptedAt == nil || detector.calls != 0 {
		t.Fatalf("diagnosis lost prior receipt or ran probe: %+v calls=%d", got, detector.calls)
	}
	stored, _, _ := st.GetSession(ctx, "mer-1")
	if quotaInterrupted(stored, got) {
		t.Fatal("DNS became a quota-resume candidate")
	}
	if !strings.Contains(stored.Metadata.ClaudeActivityFacts, `"class":"enotfound"`) {
		t.Fatal("diagnosis did not persist")
	}
}
