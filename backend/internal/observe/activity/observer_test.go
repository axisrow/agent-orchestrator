package activity

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/claudecode"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/codex"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/omp"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/pkg/contract"
)

type fakeSessions struct {
	rows []domain.SessionRecord
	err  error
}

func (f fakeSessions) ListAllSessions(context.Context) ([]domain.SessionRecord, error) {
	return f.rows, f.err
}

type fakeSink struct {
	id      domain.SessionID
	signals []ports.ActivitySignal
}

func (f *fakeSink) ApplyActivitySignal(_ context.Context, id domain.SessionID, signal ports.ActivitySignal) error {
	f.id = id
	f.signals = append(f.signals, signal)
	return nil
}

type fakeRuntime struct {
	output string
	err    error
	calls  int
}

func (f *fakeRuntime) GetOutput(context.Context, ports.RuntimeHandle, int) (string, error) {
	f.calls++
	return f.output, f.err
}

type fakeAgents map[domain.AgentHarness]ports.Agent

func (f fakeAgents) Agent(harness domain.AgentHarness) (ports.Agent, bool) {
	agent, ok := f[harness]
	return agent, ok
}

func activeSession(now time.Time, harness domain.AgentHarness) domain.SessionRecord {
	return domain.SessionRecord{
		ID:        "ao-1",
		Harness:   harness,
		Activity:  domain.Activity{State: domain.ActivityActive, LastActivityAt: now.Add(-3 * time.Minute)},
		UpdatedAt: now.Add(-3 * time.Minute),
		Metadata: domain.SessionMetadata{
			RuntimeHandleID: "ao-1",
			RuntimeLaunchID: "launch-1",
		},
	}
}

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestPollReconcilesStaleCodexAtComposer(t *testing.T) {
	now := time.Unix(500, 0).UTC()
	session := activeSession(now, domain.HarnessCodex)
	sink := &fakeSink{}
	runtime := &fakeRuntime{output: "› Write tests for @filename\n\ngpt-5.6-sol low · ~/project\n"}
	observer := New(
		fakeSessions{rows: []domain.SessionRecord{session}},
		sink,
		runtime,
		fakeAgents{domain.HarnessCodex: codex.New()},
		Config{Clock: func() time.Time { return now }, Logger: testLogger()},
	)

	if err := observer.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(sink.signals) != 1 {
		t.Fatalf("signals = %d, want 1", len(sink.signals))
	}
	signal := sink.signals[0]
	if sink.id != session.ID || signal.State != domain.ActivityIdle || signal.Event != "terminal-idle" {
		t.Fatalf("unexpected reconciliation: id=%q signal=%+v", sink.id, signal)
	}
	if signal.ExpectedRevision == nil || *signal.ExpectedRevision != session.Revision || signal.LaunchID != "launch-1" {
		t.Fatalf("reconciliation fence = %+v, want revision=%d launch=launch-1", signal, session.Revision)
	}
}

func TestPollKeepsGenuineLongCodexTurnActive(t *testing.T) {
	now := time.Unix(500, 0).UTC()
	sink := &fakeSink{}
	runtime := &fakeRuntime{output: "• Working (3m 10s • esc to interrupt)\n› Add tests\n\ngpt-5.6-sol low · ~/project\n"}
	observer := New(
		fakeSessions{rows: []domain.SessionRecord{activeSession(now, domain.HarnessCodex)}},
		sink,
		runtime,
		fakeAgents{domain.HarnessCodex: codex.New()},
		Config{Clock: func() time.Time { return now }, Logger: testLogger()},
	)

	if err := observer.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(sink.signals) != 0 {
		t.Fatalf("long active turn emitted reconciliation: %+v", sink.signals)
	}
}

func TestPollPreservesClaudeWaitingInputWithoutContinuousCapability(t *testing.T) {
	now := time.Unix(500, 0).UTC()
	session := activeSession(now, domain.HarnessClaudeCode)
	session.Activity = domain.Activity{State: domain.ActivityWaitingInput, LastActivityAt: now.Add(-time.Second)}
	session.UpdatedAt = now.Add(-time.Second)
	sink := &fakeSink{}
	runtime := &fakeRuntime{output: claudeStuckActiveScreen}
	observer := New(
		fakeSessions{rows: []domain.SessionRecord{session}},
		sink,
		runtime,
		fakeAgents{domain.HarnessClaudeCode: claudecode.New()},
		Config{Clock: func() time.Time { return now }, Logger: testLogger()},
	)

	if err := observer.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if runtime.calls != 0 || len(sink.signals) != 0 {
		t.Fatalf("sticky Claude waiting state was sampled: output calls=%d signals=%+v", runtime.calls, sink.signals)
	}
}

func TestPollLeavesOtherHarnessesUntouched(t *testing.T) {
	now := time.Unix(500, 0).UTC()
	sink := &fakeSink{}
	runtime := &fakeRuntime{output: "› prompt\nmodel · ~/project\n"}
	observer := New(
		fakeSessions{rows: []domain.SessionRecord{activeSession(now, domain.HarnessOMP)}},
		sink,
		runtime,
		fakeAgents{domain.HarnessOMP: omp.New()},
		Config{Clock: func() time.Time { return now }, Logger: testLogger()},
	)

	if err := observer.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if runtime.calls != 0 || len(sink.signals) != 0 {
		t.Fatalf("unaffected harness: output calls=%d signals=%+v", runtime.calls, sink.signals)
	}
}

// claudeStuckActiveScreen is the rendered Claude Code surface after a turn
// aborted without its Stop hook (expired login): idle composer holding an
// unsent draft, provider footer below, no active chrome. This is the screen a
// session stranded in durable "active" actually shows.
const claudeStuckActiveScreen = "⏺ Login expired · Please run /login\n" +
	"\n" +
	"✻ Worked for 0s\n" +
	"\n" +
	"────────────────────────────────────────────────\n" +
	"❯ so btw, the status isn't permanently stuck\n" +
	"────────────────────────────────────────────────\n" +
	"\n" +
	"  ⏵⏵ bypass permissions on (shift+tab to cycle) · PR #4090\n"

func TestPollReconcilesStaleClaudeCodeAfterAbortedTurn(t *testing.T) {
	now := time.Unix(500, 0).UTC()
	session := activeSession(now, domain.HarnessClaudeCode)
	sink := &fakeSink{}
	runtime := &fakeRuntime{output: claudeStuckActiveScreen}
	observer := New(
		fakeSessions{rows: []domain.SessionRecord{session}},
		sink,
		runtime,
		fakeAgents{domain.HarnessClaudeCode: claudecode.New()},
		Config{Clock: func() time.Time { return now }, Logger: testLogger()},
	)

	if err := observer.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(sink.signals) != 1 {
		t.Fatalf("signals = %d, want 1", len(sink.signals))
	}
	signal := sink.signals[0]
	if sink.id != session.ID || signal.State != domain.ActivityWaitingInput || signal.Event != "terminal-waiting-input" {
		t.Fatalf("unexpected reconciliation: id=%q signal=%+v", sink.id, signal)
	}
	if signal.ExpectedRevision == nil || *signal.ExpectedRevision != session.Revision || signal.LaunchID != "launch-1" {
		t.Fatalf("reconciliation fence = %+v, want revision=%d launch=launch-1", signal, session.Revision)
	}
}

// claudeQuotaStopScreen is a synthetic rendered Claude Code surface after a
// turn ended on a usage limit (fork issue #528): the API-error banner names the
// exhausted window and its reset time, the composer under it is empty, and the
// StopFailure hook never reached AO, so the session is still durably "active".
// Built from the issue's masked sample; no request id, no captured log text.
const claudeQuotaStopScreen = "⏺ API Error: Request rejected (429) · [1308][Usage limit reached for 5 hour. Your limit will reset at 07:00]\n" +
	"\n" +
	"✻ Worked for 12s\n" +
	"\n" +
	"────────────────────────────────────────────────\n" +
	"❯\n" +
	"────────────────────────────────────────────────\n"

// A worker whose turn stopped on a usage limit must not read idle, whatever
// its PR looks like: an empty composer under the banner is not a finished
// turn. The reset time on the banner is already half an hour past at now — the
// quota window rolled over — and that continues nothing: the stop stays until
// the user resends. Before the fix the same screen emitted terminal-idle, and
// a mergeable PR then read "mergeable" for a worker nobody was driving.
func TestPollReconcilesStaleClaudeCodeAfterQuotaStop(t *testing.T) {
	now := time.Date(2026, 12, 22, 7, 30, 0, 0, time.UTC)
	session := activeSession(now, domain.HarnessClaudeCode)
	sink := &fakeSink{}
	observer := New(
		fakeSessions{rows: []domain.SessionRecord{session}},
		sink,
		&fakeRuntime{output: claudeQuotaStopScreen},
		fakeAgents{domain.HarnessClaudeCode: claudecode.New()},
		Config{Clock: func() time.Time { return now }, Logger: testLogger()},
	)

	if err := observer.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(sink.signals) != 1 {
		t.Fatalf("signals = %d, want 1", len(sink.signals))
	}
	signal := sink.signals[0]
	if sink.id != session.ID || signal.State != domain.ActivityWaitingInput || signal.Event != "terminal-waiting-input" {
		t.Fatalf("unexpected reconciliation: id=%q signal=%+v", sink.id, signal)
	}
	if signal.ExpectedRevision == nil || *signal.ExpectedRevision != session.Revision || signal.LaunchID != "launch-1" {
		t.Fatalf("reconciliation fence = %+v, want revision=%d launch=launch-1", signal, session.Revision)
	}

	// The emitted state is what the dashboard derives the status from. An open,
	// mergeable PR must not cover the stop.
	status := contract.DeriveStatus(
		contract.SessionFacts{Activity: contract.ActivityState(signal.State), LastActivityAt: now, HasSignal: true},
		[]contract.PRFacts{{CI: contract.CIPassing, Mergeability: contract.MergeMergeable}},
		now,
		90*time.Second,
	)
	if status != contract.StatusNeedsInput {
		t.Fatalf("status of a quota-stopped worker with a mergeable PR = %q, want %q", status, contract.StatusNeedsInput)
	}
}

func TestPollKeepsGenuineLongClaudeTurnActive(t *testing.T) {
	now := time.Unix(500, 0).UTC()
	sink := &fakeSink{}
	runtime := &fakeRuntime{output: "✻ Computing… (3m 10s · ↓ 114 tokens)\n" +
		"────────────────────────────────────────────────\n" +
		"❯\n" +
		"────────────────────────────────────────────────\n" +
		"⏵⏵ auto mode on (shift+tab to cycle) · esc to interrupt · ← for agents\n"}
	observer := New(
		fakeSessions{rows: []domain.SessionRecord{activeSession(now, domain.HarnessClaudeCode)}},
		sink,
		runtime,
		fakeAgents{domain.HarnessClaudeCode: claudecode.New()},
		Config{Clock: func() time.Time { return now }, Logger: testLogger()},
	)

	if err := observer.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(sink.signals) != 0 {
		t.Fatalf("long active turn emitted reconciliation: %+v", sink.signals)
	}
}

func TestPollSkipsFreshActiveAndOutputFailures(t *testing.T) {
	now := time.Unix(500, 0).UTC()
	fresh := activeSession(now, domain.HarnessCodex)
	fresh.Activity.LastActivityAt = now.Add(-time.Minute)
	runtime := &fakeRuntime{err: errors.New("capture failed")}
	observer := New(
		fakeSessions{rows: []domain.SessionRecord{fresh}},
		&fakeSink{},
		runtime,
		fakeAgents{domain.HarnessCodex: codex.New()},
		Config{Clock: func() time.Time { return now }, Logger: testLogger()},
	)
	if err := observer.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if runtime.calls != 0 {
		t.Fatalf("fresh session output calls = %d, want 0", runtime.calls)
	}

	stale := activeSession(now, domain.HarnessCodex)
	observer.sessions = fakeSessions{rows: []domain.SessionRecord{stale}}
	if err := observer.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// Issue #6131: a turn that ended without its Stop hook leaves the session
// durably active, and a surface the detector cannot read proves nothing. After
// the quiet window the fallback demotes it without consulting the terminal.
func TestPollDemotesQuietActiveWithoutTerminalProof(t *testing.T) {
	now := time.Unix(500, 0).UTC()
	session := activeSession(now, domain.HarnessClaudeCode)
	session.Activity.LastActivityAt = now.Add(-2 * time.Hour)
	session.Metadata.ControllerGeneration = "gen-7"
	sink := &fakeSink{}
	runtime := &fakeRuntime{output: "unparseable surface"}
	observer := New(
		fakeSessions{rows: []domain.SessionRecord{session}},
		sink,
		runtime,
		fakeAgents{domain.HarnessClaudeCode: claudecode.New()},
		Config{Clock: func() time.Time { return now }, Logger: testLogger()},
	)

	if err := observer.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(sink.signals) != 1 {
		t.Fatalf("signals = %d, want 1", len(sink.signals))
	}
	signal := sink.signals[0]
	if sink.id != session.ID || signal.State != domain.ActivityIdle || signal.Event != "stale-active-idle" {
		t.Fatalf("unexpected demotion: id=%q signal=%+v", sink.id, signal)
	}
	if signal.ExpectedRevision == nil || *signal.ExpectedRevision != session.Revision || signal.LaunchID != "launch-1" {
		t.Fatalf("demotion fence = %+v, want revision=%d launch=launch-1", signal, session.Revision)
	}
	// Chat fencing: lifecycle silently drops untagged signals for chat
	// sessions, so the fallback must carry the observed controller generation.
	if signal.ControllerGeneration != "gen-7" {
		t.Fatalf("demotion controller generation = %q, want gen-7", signal.ControllerGeneration)
	}
	if runtime.calls != 1 {
		t.Fatalf("terminal reconciliation calls = %d, want 1 before fallback", runtime.calls)
	}
}

// The fallback must not fire inside the quiet window, must not touch states
// that need the user, and applies even to harnesses the registry cannot
// resolve (the #5050 family: the observer previously skipped them entirely).
func TestPollFallbackRespectsQuietWindowAndStates(t *testing.T) {
	now := time.Unix(500, 0).UTC()
	cases := []struct {
		name    string
		state   domain.ActivityState
		quiet   time.Duration
		harness domain.AgentHarness
	}{
		{"inside window", domain.ActivityActive, DefaultStaleActiveTo - time.Minute, domain.HarnessClaudeCode},
		{"waiting input stays", domain.ActivityWaitingInput, 2 * DefaultStaleActiveTo, domain.HarnessClaudeCode},
		{"blocked stays", domain.ActivityBlocked, 2 * DefaultStaleActiveTo, domain.HarnessClaudeCode},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			session := activeSession(now, tt.harness)
			session.Activity.State = tt.state
			session.Activity.LastActivityAt = now.Add(-tt.quiet)
			sink := &fakeSink{}
			observer := New(
				fakeSessions{rows: []domain.SessionRecord{session}},
				sink,
				&fakeRuntime{},
				fakeAgents{domain.HarnessClaudeCode: claudecode.New()},
				Config{Clock: func() time.Time { return now }, Logger: testLogger()},
			)

			if err := observer.Poll(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(sink.signals) != 0 {
				t.Fatalf("unexpected signals: %+v", sink.signals)
			}
		})
	}
}

// A harness the registry cannot resolve gets the fallback too: the #5050
// family showed the observer previously skipped such sessions entirely.
func TestPollFallbackCoversUnresolvedHarness(t *testing.T) {
	now := time.Unix(500, 0).UTC()
	session := activeSession(now, "unregistered-harness")
	session.Activity.LastActivityAt = now.Add(-2 * DefaultStaleActiveTo)
	sink := &fakeSink{}
	observer := New(
		fakeSessions{rows: []domain.SessionRecord{session}},
		sink,
		&fakeRuntime{},
		fakeAgents{},
		Config{Clock: func() time.Time { return now }, Logger: testLogger()},
	)

	if err := observer.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(sink.signals) != 1 || sink.signals[0].State != domain.ActivityIdle || sink.signals[0].Event != "stale-active-idle" {
		t.Fatalf("unexpected demotion: %+v", sink.signals)
	}
}

func TestPollReturnsSessionListFailure(t *testing.T) {
	want := errors.New("list failed")
	observer := New(fakeSessions{err: want}, &fakeSink{}, &fakeRuntime{}, nil, Config{Logger: testLogger()})
	if err := observer.Poll(context.Background()); !errors.Is(err, want) {
		t.Fatalf("error = %v, want %v", err, want)
	}
}

type quotaViewport struct {
	fakeRuntime
	screen      string
	unavailable bool
}

func (v *quotaViewport) GetStyledOutput(context.Context, ports.RuntimeHandle, int) (string, error) {
	if v.unavailable {
		return "", ports.ErrStyledTerminalOutputUnavailable
	}
	return v.screen, nil
}

func TestQuotaStopUsesCurrentViewport(t *testing.T) {
	for name, screen := range map[string]string{
		"wrapped message":     strings.Replace(claudeQuotaStopScreen, "Usage limit", "Usage\n  limit", 1),
		"wrapped HTTP status": strings.Replace(claudeQuotaStopScreen, " Request rejected (429)", "\n  HTTP 429", 1),
	} {
		t.Run(name, func(t *testing.T) { testQuotaStopViewport(t, screen) })
	}
}

func testQuotaStopViewport(t *testing.T, screen string) {
	now := time.Date(2026, 12, 22, 7, 30, 0, 0, time.UTC)
	session := activeSession(now, domain.HarnessClaudeCode)
	sink := &fakeSink{}
	runtime := &quotaViewport{screen: screen, unavailable: true}
	observer := New(fakeSessions{rows: []domain.SessionRecord{session}}, sink, runtime, fakeAgents{domain.HarnessClaudeCode: claudecode.New()}, Config{Clock: func() time.Time { return now }, Logger: testLogger()})
	if err := observer.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(sink.signals) != 0 || runtime.calls != 0 {
		t.Fatal("unavailable screen treated as clean or read raw history")
	}
	runtime.unavailable = false
	if err := observer.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(sink.signals) != 1 || runtime.calls != 0 {
		t.Fatalf("signals=%v raw reads=%d", sink.signals, runtime.calls)
	}
	if signal := sink.signals[0]; signal.State != domain.ActivityWaitingInput || signal.Event != "terminal-waiting-input" {
		t.Fatalf("unexpected signal: %+v", signal)
	}
	f := sink.signals[0].TurnFailure
	if f == nil || f.Source != domain.TurnFailureSourceScreen || f.Code != 429 || f.ProviderCode != 1308 || f.Reason != domain.TurnRefusalUsageLimit || !f.At.Equal(now) || f.ResetAt != nil {
		t.Fatalf("unexpected screen fact: %+v", f)
	}
}

func TestQuotaStopActiveRetryEmitsNothing(t *testing.T) {
	now := time.Unix(500, 0).UTC()
	sink := &fakeSink{}
	runtime := &quotaViewport{screen: "HTTP 429 / [1308] Usage limit reached\n✻ Resending… (esc to interrupt · 2s)\n────────────────────────────────\n❯\n────────────────────────────────"}
	observer := New(fakeSessions{rows: []domain.SessionRecord{activeSession(now, domain.HarnessClaudeCode)}}, sink, runtime, fakeAgents{domain.HarnessClaudeCode: claudecode.New()}, Config{Clock: func() time.Time { return now }, Logger: testLogger()})
	if err := observer.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(sink.signals) != 0 {
		t.Fatalf("active retry emitted %s, fact=%+v", sink.signals[0].State, sink.signals[0].TurnFailure)
	}
}
