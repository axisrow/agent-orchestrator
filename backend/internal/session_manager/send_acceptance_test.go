package sessionmanager

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/claudecode"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/prompttrace"
	"github.com/aoagents/agent-orchestrator/backend/internal/sessionguard"
)

// promptBoundaryStore flips the session flipAfter after its first read: to a
// newer human prompt checkpoint by default, or to an active pane with
// flipActive — standing in for hook events landing while a send's acceptance
// wait is pending. Send is synchronous, so plain map access from GetSession is
// race-free.
type promptBoundaryStore struct {
	*fakeStore
	flipActive bool
	flipAfter  time.Duration
	started    time.Time
	flipped    bool
}

func (s *promptBoundaryStore) GetSession(ctx context.Context, id domain.SessionID) (domain.SessionRecord, bool, error) {
	if s.started.IsZero() {
		s.started = time.Now()
	}
	if !s.flipped && time.Since(s.started) >= s.flipAfter {
		s.flipped = true
		rec := s.sessions[id]
		if s.flipActive {
			rec.Activity.State = domain.ActivityActive
		} else {
			rec.Metadata.ConversationCheckpointState = domain.ConversationCheckpointPrompt
			rec.Metadata.ConversationCheckpointGeneration = "launch-1"
		}
		s.sessions[id] = rec
	}
	return s.fakeStore.GetSession(ctx, id)
}

// Tests for the session-send acceptance wait (issue #6685): a wrapped
// `ao send` to an idle claude-code TUI used to exit 0 even when the TUI
// swallowed the whole paste, because nothing correlated the wrapped delivery
// id against the agent's prompt-submit hook.

// semanticOnlyAgent advertises semantic acceptance but neither activity
// signal: confirmActive is skipped and only the acceptance wait runs.
type semanticOnlyAgent struct{ fakeAgent }

func (semanticOnlyAgent) EmitsSemanticMessageAcceptance() bool { return true }

// acceptedPastStartup seeds an idle TUI session past the startup input gate,
// running a harness whose adapter claims semantic acceptance.
func acceptedPastStartup(id string) domain.SessionRecord {
	return pastStartupGate(domain.SessionRecord{
		ID: domain.SessionID(id), Harness: domain.HarnessClaudeCode, Mode: domain.SessionModeTUI,
		Activity: domain.Activity{State: domain.ActivityIdle},
		Metadata: domain.SessionMetadata{RuntimeLaunchID: "launch-1"},
	})
}

// nonEmptyWrites filters Enter-only nudges out of the recorded pane writes.
func nonEmptyWrites(msgs []string) []string {
	kept := make([]string, 0, len(msgs))
	for _, msg := range msgs {
		if strings.TrimSpace(msg) != "" {
			kept = append(kept, msg)
		}
	}
	return kept
}

// acceptSessionSend flips the durable checkpoint to the coordination evidence
// the prompt-submit hook would record for the wrapped delivery id.
func acceptSessionSend(st *fakeStore, id domain.SessionID, message string) {
	if !strings.Contains(message, `<ao-session-delivery id="session-send:`) {
		return
	}
	rec := st.sessions[id]
	rec.Activity.State = domain.ActivityActive
	rec.Metadata.ConversationCheckpointState = domain.ConversationCheckpointCoordination
	rec.Metadata.ConversationCheckpointGeneration = "launch-1"
	rec.Metadata.ConversationCheckpointTurnID = sessionDeliveryIDOf(message)
	st.sessions[id] = rec
}

func sessionDeliveryIDOf(message string) string {
	id, _ := domain.CoordinationDeliveryID(message)
	return id
}

func TestSendIdleTUIAcceptedAfterRePaste(t *testing.T) {
	// Regression for #6685: the first paste is swallowed (the fake TUI accepts
	// nothing), the acceptance wait re-pastes once, and the re-paste IS
	// accepted. The send must succeed and the agent must have received the
	// wrapped message.
	st := newFakeStore()
	st.sessions["s1"] = acceptedPastStartup("s1")
	pastes := 0
	msg := &fakeMessenger{onSend: func(id domain.SessionID, message string) {
		if strings.TrimSpace(message) == "" {
			return
		}
		pastes++
		if pastes >= 2 {
			// Only the re-paste is accepted, like a TUI that dropped the
			// first paste burst at a turn boundary.
			acceptSessionSend(st, id, message)
		}
	}}
	m := newSendTestManager(t, semanticSignalingAgent{}, msg, st)

	if err := m.Send(t.Context(), "s1", "answer: yes, ship it", nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	writes := nonEmptyWrites(msg.msgs)
	if len(writes) != 2 {
		t.Fatalf("pane writes = %d, want the swallowed paste plus one re-paste", len(writes))
	}
	id, ok := domain.CoordinationDeliveryID(writes[0])
	if !ok || !strings.HasPrefix(id, "session-send:") {
		t.Fatalf("first write = %q, want a wrapped session-send delivery", writes[0])
	}
	if writes[0] != writes[1] {
		t.Fatalf("re-paste %q differs from the original paste %q", writes[1], writes[0])
	}
	if st.sessions["s1"].Metadata.ConversationCheckpointTurnID != id {
		t.Fatal("session must end up with the delivery id accepted")
	}
}

func TestSendIdleTUIAcceptedOnFirstPaste(t *testing.T) {
	// Healthy path: the TUI submits the paste, the hook correlates the id, and
	// the send returns with exactly one pane write.
	st := newFakeStore()
	st.sessions["s1"] = acceptedPastStartup("s1")
	msg := &fakeMessenger{onSend: func(id domain.SessionID, message string) {
		acceptSessionSend(st, id, message)
	}}
	m := newSendTestManager(t, semanticSignalingAgent{}, msg, st)

	if err := m.Send(t.Context(), "s1", "hello worker", nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if writes := nonEmptyWrites(msg.msgs); len(writes) != 1 {
		t.Fatalf("pane writes = %d, want 1", len(writes))
	}
}

func TestSendIdleTUIUnacceptedFailsAfterRePaste(t *testing.T) {
	// The TUI swallows every paste and no hook ever fires: the send must fail
	// with ErrSendDeliveryUnconfirmed instead of exiting 0 (issue #6685), after
	// exactly the bounded number of pane writes.
	st := newFakeStore()
	st.sessions["s1"] = acceptedPastStartup("s1")
	msg := &fakeMessenger{}
	m := newSendTestManager(t, semanticSignalingAgent{}, msg, st)

	err := m.Send(t.Context(), "s1", "anyone home?", nil)
	if !errors.Is(err, ErrSendDeliveryUnconfirmed) {
		t.Fatalf("Send error = %v, want ErrSendDeliveryUnconfirmed", err)
	}
	if writes := nonEmptyWrites(msg.msgs); len(writes) != m.sendAcceptance.maxPastes {
		t.Fatalf("pane writes = %d, want %d", len(writes), m.sendAcceptance.maxPastes)
	}
}

func TestSendIdleTUINeverRepastesAfterHumanPrompt(t *testing.T) {
	// A human prompt boundary lands on the pane while the acceptance wait is
	// pending: the message is superseded, no re-paste may fire, and the send
	// must not fail.
	base := newFakeStore()
	base.sessions["s1"] = acceptedPastStartup("s1")
	// semanticOnlyAgent skips confirmActive entirely (no submit/blocked
	// signals), so the wait starts within milliseconds and the 2ms flip lands
	// deterministically inside the 4ms evidence window — no wall-clock race
	// with the Enter budget (review finding).
	st := &promptBoundaryStore{fakeStore: base, flipAfter: 2 * time.Millisecond}
	msg := &fakeMessenger{}
	m := newSendTestManager(t, semanticOnlyAgent{}, msg, st.fakeStore)
	// Re-wire the manager onto the wrapper so the acceptance wait observes the
	// mid-wait boundary flip.
	m.store = st

	if err := m.Send(t.Context(), "s1", "might be swallowed", nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if writes := nonEmptyWrites(msg.msgs); len(writes) != 1 {
		t.Fatalf("pane writes = %d, want 1 (no re-paste after a human prompt)", len(writes))
	}
}

func TestSendActivePaneEndsWaitWithoutRepaste(t *testing.T) {
	// Review finding: a busy pane is the visible delivery state. A send into a
	// session that turns active mid-window must end the wait without a
	// re-paste and without a false unconfirmed error — a claude-code worker
	// mid-turn longer than one evidence window would otherwise get duplicate
	// pastes into a busy composer.
	base := newFakeStore()
	base.sessions["s1"] = acceptedPastStartup("s1")
	// The pane flips to active ~500us in (well inside the 4ms window) and no
	// hook evidence ever arrives.
	st := &promptBoundaryStore{fakeStore: base, flipActive: true, flipAfter: 500 * time.Microsecond}
	msg := &fakeMessenger{}
	m := newSendTestManager(t, semanticOnlyAgent{}, msg, st.fakeStore)
	m.store = st

	if err := m.Send(t.Context(), "s1", "mid-turn instruction", nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if writes := nonEmptyWrites(msg.msgs); len(writes) != 1 {
		t.Fatalf("pane writes = %d, want 1 (no re-paste into a busy pane)", len(writes))
	}
}

func TestSendWithoutAcceptanceSignalKeepsPaneWriteSemantics(t *testing.T) {
	// A harness that cannot correlate acceptance keeps today's behavior: one
	// pane write, success, no wait, no re-paste.
	st := newFakeStore()
	st.sessions["s1"] = acceptedPastStartup("s1")
	msg := &fakeMessenger{}
	m := newSendTestManager(t, fakeAgent{}, msg, st)

	if err := m.Send(t.Context(), "s1", "plain harness", nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if writes := nonEmptyWrites(msg.msgs); len(writes) != 1 {
		t.Fatalf("pane writes = %d, want 1", len(writes))
	}
}

// surfaceInspectingAgent correlates acceptance AND interprets the live
// terminal surface for the re-paste decision.
type surfaceInspectingAgent struct{ fakeAgent }

func (surfaceInspectingAgent) EmitsSemanticMessageAcceptance() bool { return true }

func (surfaceInspectingAgent) InspectTerminalSurface(output string) ports.TerminalSurfaceObservation {
	switch output {
	case "surface-active":
		return ports.TerminalSurfaceObservation{Work: ports.TerminalSurfaceWorkActive}
	case "surface-idle":
		return ports.TerminalSurfaceObservation{Work: ports.TerminalSurfaceWorkIdle, Composer: ports.TerminalComposerEmpty}
	case "surface-decision":
		return ports.TerminalSurfaceObservation{Work: ports.TerminalSurfaceWorkBlocked}
	default:
		return ports.TerminalSurfaceObservation{}
	}
}

// surfaceRuntime serves one fixed rendered-screen snapshot from GetStyledOutput.
type surfaceRuntime struct {
	*fakeRuntime
	output    string
	outputErr error
}

func (r surfaceRuntime) GetStyledOutput(ctx context.Context, _ ports.RuntimeHandle, _ int) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if r.outputErr != nil {
		return "", r.outputErr
	}
	return r.output, nil
}

// newSurfaceSendTestManager mirrors newSendTestManager with a runtime whose
// current rendered screen is under the test's control.
func newSurfaceSendTestManager(t *testing.T, agent ports.Agent, messenger ports.AgentMessenger, st *fakeStore, rt *surfaceRuntime) *Manager {
	t.Helper()
	ws := &fakeWorkspace{}
	lcm := &fakeLCM{store: st}
	lookPath := func(string) (string, error) { return "/bin/true", nil }
	m := New(Deps{
		Runtime: rt, Agents: singleAgent{agent}, Workspace: ws, Store: st,
		Messenger: messenger, Lifecycle: lcm, LookPath: lookPath,
	})
	m.sendConfirm = sendConfirmConfig{
		pollInterval:    time.Millisecond,
		attemptDeadline: 2 * time.Millisecond,
		maxAttempts:     3,
	}
	m.sendAcceptance = sendAcceptanceConfig{
		pollInterval: time.Millisecond,
		wait:         4 * time.Millisecond,
		maxPastes:    2,
	}
	return m
}

func TestSendEndsWaitWhenSurfaceShowsRunningTurn(t *testing.T) {
	// The provider hook is slow or stalled (a Keychain prompt inside the hook
	// CLI, daemon contention): the durable record stays idle with the
	// checkpoint unchanged for the whole evidence window, so neither the
	// store-active guard nor the supersede check can fire — while the turn
	// from the first paste is already running and the rendered surface shows
	// it. A full-message re-paste on that stale evidence queues a second
	// ordinary turn for one send (issue #447).
	st := newFakeStore()
	rec := acceptedPastStartup("s1")
	rec.Metadata.RuntimeHandleID = "runtime-1"
	st.sessions["s1"] = rec
	msg := &fakeMessenger{}
	m := newSurfaceSendTestManager(t, surfaceInspectingAgent{}, msg, st, &surfaceRuntime{output: "surface-active"})

	if err := m.Send(t.Context(), "s1", "answer: yes, ship it", nil); err != nil {
		t.Fatalf("Send: %v (a running turn is the visible delivery state, same as the store-active guard)", err)
	}
	writes := nonEmptyWrites(msg.msgs)
	if len(writes) != 1 {
		t.Fatalf("pane writes = %d (%q), want the original paste only: the surface shows a running turn, a re-paste queues a second turn", len(writes), writes)
	}
	id, ok := domain.CoordinationDeliveryID(writes[0])
	if !ok || !strings.HasPrefix(id, "session-send:") {
		t.Fatalf("write = %q, want a wrapped session-send delivery", writes[0])
	}
}

func TestSendIdleSurfaceKeepsSwallowRecoveryRepaste(t *testing.T) {
	// The negative half of the surface guard: a readable surface that shows an
	// idle pane is not busy-pane evidence, so the #6685 swallow-recovery keeps
	// its re-paste and its bounded failure on an instrumented harness. If the
	// guard ever reported true for unknown or idle surfaces, this fails.
	st := newFakeStore()
	rec := acceptedPastStartup("s1")
	rec.Metadata.RuntimeHandleID = "runtime-1"
	st.sessions["s1"] = rec
	msg := &fakeMessenger{}
	m := newSurfaceSendTestManager(t, surfaceInspectingAgent{}, msg, st, &surfaceRuntime{output: "surface-idle"})

	err := m.Send(t.Context(), "s1", "anyone home?", nil)
	if !errors.Is(err, ErrSendDeliveryUnconfirmed) {
		t.Fatalf("Send error = %v, want ErrSendDeliveryUnconfirmed", err)
	}
	if writes := nonEmptyWrites(msg.msgs); len(writes) != m.sendAcceptance.maxPastes {
		t.Fatalf("pane writes = %d (%q), want %d", len(writes), writes, m.sendAcceptance.maxPastes)
	}
}

func TestSendIdleSurfaceAcceptedAfterRepaste(t *testing.T) {
	// Swallow recovery on an instrumented harness: an idle surface re-pastes,
	// the re-paste is accepted, and the send succeeds with exactly the two
	// identical wrapped writes.
	st := newFakeStore()
	rec := acceptedPastStartup("s1")
	rec.Metadata.RuntimeHandleID = "runtime-1"
	st.sessions["s1"] = rec
	pastes := 0
	msg := &fakeMessenger{onSend: func(id domain.SessionID, message string) {
		if strings.TrimSpace(message) == "" {
			return
		}
		pastes++
		if pastes >= 2 {
			// Only the re-paste is accepted, like a TUI that dropped the
			// first paste burst at a turn boundary.
			acceptSessionSend(st, id, message)
		}
	}}
	m := newSurfaceSendTestManager(t, surfaceInspectingAgent{}, msg, st, &surfaceRuntime{output: "surface-idle"})

	if err := m.Send(t.Context(), "s1", "answer: yes, ship it", nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	writes := nonEmptyWrites(msg.msgs)
	if len(writes) != 2 || writes[0] != writes[1] {
		t.Fatalf("pane writes = %d (%q), want the swallowed paste plus one identical re-paste", len(writes), writes)
	}
	if id, ok := domain.CoordinationDeliveryID(writes[0]); !ok || st.sessions["s1"].Metadata.ConversationCheckpointTurnID != id {
		t.Fatal("session must end up with the delivery id accepted")
	}
}

type tracedLifecycle struct {
	lifecycleRecorder
	events []prompttrace.Event
}

func (l *tracedLifecycle) RecordPromptDelivery(event prompttrace.Event) {
	l.events = append(l.events, event)
}

func TestSendReportPromptOrigin(t *testing.T) {
	for _, tc := range []struct {
		name, sender, prompt string
		human                bool
	}{
		{"worker", "worker-1", "Открой артефакт", false},
		{"quoted session", "worker-1", `Цитата: <ao-session-delivery id="old">`, false},
		{"quoted report", "worker-1", `Цитата: <ao-report-delivery id="old">`, false},
		{"conflicting flags", "worker-1", "Открой артефакт", true},
		{"owner", "", "Открой артефакт", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newFakeStore()
			st.sessions["worker-2"] = pastStartupGate(domain.SessionRecord{ID: "worker-2", Harness: domain.HarnessCodex})
			pane := &fakeMessenger{}
			m := newSendTestManager(t, fakeAgent{}, pane, st)
			trace := &tracedLifecycle{lifecycleRecorder: m.lcm}
			m.lcm = trace
			text := tc.prompt
			if tc.sender != "" {
				text = "[from " + tc.sender + "] " + text
			}
			_, err := m.SendWithOptions(context.Background(), "worker-2", text, nil, ports.MessageDeliveryOptions{SenderSessionID: tc.sender, AuthoredByUser: tc.human})
			if err != nil || len(pane.msgs) != 1 {
				t.Fatalf("send: %v, pane: %q", err, pane.msgs)
			}
			id, automated := domain.CoordinationDeliveryID(pane.msgs[0])
			if tc.sender == "" {
				if automated || pane.msgs[0] != text || len(trace.events) != 0 {
					t.Fatalf("human send changed: %q %+v", pane.msgs, trace.events)
				}
				return
			}
			if !automated || id == "old" || pane.msgs[0] != domain.WrapSessionDelivery(id, text) || !domain.IsAOCoordinationPrompt(pane.msgs[0]) || len(trace.events) != 1 {
				t.Fatalf("uncorrelated send: %q %+v", pane.msgs, trace.events)
			}
			e := trace.events[0]
			if e.Phase != prompttrace.SessionSend || e.SenderSession != tc.sender || e.Session != "worker-2" || e.Delivery != id {
				t.Fatalf("wrong sender or delivery: %+v", e)
			}
		})
	}
}

// claudeQuestionFrame is a rendered Claude question the real claudecode
// inspector reads as blocked: the provider question UI with five options and
// the navigation footer.
const claudeQuestionFrame = "Which sample color?\n" +
	"❯ 1. Blue\n" +
	"     Sample A with a description\n" +
	"     that wraps onto another row\n" +
	"  2. Red\n" +
	"     Sample B\n" +
	"  3. Yellow\n" +
	"     Sample C\n" +
	"  4. Orange\n" +
	"     Sample D\n" +
	"  5. Type something else\n" +
	"\n" +
	"↑/↓ to navigate · enter to select · esc to cancel"

func claudeIdleFrame() string {
	rule := "\x1b[38;5;244m" + strings.Repeat("─", 48) + "\x1b[39m"
	return rule + "\n\x1b[39m❯\u00a0\x1b[7m \x1b[0m\n" + rule + "\n⏵⏵ bypass permissions on"
}

func TestSendSemanticHoldsReportWhileSurfaceShowsDecision(t *testing.T) {
	// The provider hook that flips the durable record to blocked has not run
	// yet (upstream #13682's delayed hook), so the record still reads idle with
	// a receipt left by an earlier launch — neither fact may let an automatic
	// report paste over the live question. The refusal must be a no-write
	// ErrAwaitingDecision so the report coordinator releases the batch unread,
	// and once the question clears the same delivery lands exactly once.
	st := newFakeStore()
	rec := acceptedPastStartup("s1")
	rec.Metadata.RuntimeHandleID = "runtime-1"
	rec.Metadata.ConversationCheckpointState = domain.ConversationCheckpointCoordination
	rec.Metadata.ConversationCheckpointGeneration = "launch-0"
	rec.Metadata.ConversationCheckpointTurnID = "report-batch:color"
	st.sessions["s1"] = rec
	delivered := 0
	msg := &fakeMessenger{onSend: func(_ domain.SessionID, message string) {
		if strings.TrimSpace(message) == "" {
			return
		}
		delivered++
		current := st.sessions["s1"]
		current.Activity.State = domain.ActivityActive
		current.Metadata.ConversationCheckpointState = domain.ConversationCheckpointCoordination
		current.Metadata.ConversationCheckpointGeneration = "launch-1"
		current.Metadata.ConversationCheckpointTurnID = "report-batch:color"
		st.sessions["s1"] = current
	}}
	rt := &surfaceRuntime{fakeRuntime: &fakeRuntime{}, output: claudeQuestionFrame}
	m := newSurfaceSendTestManager(t, claudecode.New(), msg, st, rt)

	err := m.SendSemantic(t.Context(), "s1", "worker finished", "report-batch:color")
	if !errors.Is(err, ErrAwaitingDecision) || len(msg.msgs) != 0 {
		t.Fatalf("live question: err=%v writes=%v, want ErrAwaitingDecision and no writes", err, msg.msgs)
	}

	rt.output = claudeIdleFrame()
	if err := m.SendSemantic(t.Context(), "s1", "worker finished", "report-batch:color"); err != nil {
		t.Fatalf("after the question clears: %v", err)
	}
	if delivered != 1 || len(msg.msgs) != 1 {
		t.Fatalf("deliveries=%d writes=%v, want exactly one report delivery", delivered, msg.msgs)
	}
}

func TestSendEndsWaitWhenSurfaceShowsPendingDecision(t *testing.T) {
	// A question that appears after the first paste ends the acceptance wait as
	// delivered: neither a re-paste nor an Enter may land on it. Without the
	// blocked half of the busy-pane guard this re-pastes a second ordinary
	// turn onto the question.
	st := newFakeStore()
	rec := acceptedPastStartup("s1")
	rec.Metadata.RuntimeHandleID = "runtime-1"
	st.sessions["s1"] = rec
	msg := &fakeMessenger{}
	m := newSurfaceSendTestManager(t, surfaceInspectingAgent{}, msg, st, &surfaceRuntime{fakeRuntime: &fakeRuntime{}, output: "surface-decision"})

	if err := m.Send(t.Context(), "s1", "answer: yes, ship it", nil); err != nil {
		t.Fatalf("Send: %v (a visible question is the visible delivery state)", err)
	}
	if writes := nonEmptyWrites(msg.msgs); len(writes) != 1 {
		t.Fatalf("pane writes = %d (%q), want the original paste only", len(writes), writes)
	}
	if len(msg.msgs) != 1 {
		t.Fatalf("all writes = %v, want no Enter nudge onto the question", msg.msgs)
	}
}

// nudgeSafeSurfaceAgent adds the activity signals confirmActive requires to
// the surface-inspecting fake, so the Enter-nudge path runs.
type nudgeSafeSurfaceAgent struct{ surfaceInspectingAgent }

func (nudgeSafeSurfaceAgent) EmitsSubmitActivity() bool  { return true }
func (nudgeSafeSurfaceAgent) EmitsBlockedActivity() bool { return true }

func TestConfirmActiveNudgeSkipsWhenSurfaceShowsDecision(t *testing.T) {
	// The durable record reads idle (the blocking hook has not run), so the
	// nudge loop reaches its Enter retry: the rendered question must hold it,
	// because the retry's Enter would answer the decision on the user's behalf.
	// On a readable idle surface the nudge still fires.
	st := newFakeStore()
	rec := acceptedPastStartup("s1")
	rec.Metadata.RuntimeHandleID = "runtime-1"
	st.sessions["s1"] = rec
	rt := &surfaceRuntime{fakeRuntime: &fakeRuntime{}, output: "surface-decision"}
	m := newSurfaceSendTestManager(t, nudgeSafeSurfaceAgent{}, &fakeMessenger{}, st, rt)

	nudges := 0
	m.confirmActiveWithNudge(t.Context(), "s1", nil, func(context.Context) (sessionguard.Outcome, error) {
		nudges++
		return sessionguard.Sent, nil
	})
	if nudges != 0 {
		t.Fatalf("Enter nudges = %d, want none while the surface shows a question", nudges)
	}

	rt.output = "surface-idle"
	m.confirmActiveWithNudge(t.Context(), "s1", nil, func(context.Context) (sessionguard.Outcome, error) {
		nudges++
		return sessionguard.Sent, nil
	})
	if nudges == 0 {
		t.Fatal("an idle surface must keep the Enter nudge")
	}
}

func TestSurfaceShowsDecisionFailsOpen(t *testing.T) {
	// Only positive screen evidence proves a decision: an unavailable capture
	// or a cancelled probe reports false so delivery keeps its existing
	// behavior, and the busy-pane read fails open the same way.
	st := newFakeStore()
	rec := acceptedPastStartup("s1")
	rec.Metadata.RuntimeHandleID = "runtime-1"
	st.sessions["s1"] = rec
	rt := &surfaceRuntime{fakeRuntime: &fakeRuntime{}, output: "surface-decision", outputErr: errors.New("capture unavailable")}
	m := newSurfaceSendTestManager(t, surfaceInspectingAgent{}, &fakeMessenger{}, st, rt)

	if m.surfaceShowsDecision(t.Context(), rec) {
		t.Fatal("a capture error must not prove a decision")
	}
	if m.surfaceShowsBusyPane(t.Context(), rec) {
		t.Fatal("a capture error must not prove a busy pane")
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	rt.outputErr = nil
	if m.surfaceShowsDecision(ctx, rec) {
		t.Fatal("a cancelled probe must not prove a decision")
	}
}
