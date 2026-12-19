package lifecycle

import (
	"context"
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

// Known classes keep their own semantics and never record a failure fact.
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
		t.Fatalf("a known rate/usage-limit failure recorded a fact: %+v", got)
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
