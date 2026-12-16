package activity

import (
	"context"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/codex"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// codexWorkingWithTipRow is the tail of a real Codex 0.160.0 frame captured
// through AO's pty host while a turn was in progress, with Codex's dim
// "└ Tip:" hint row between the interruptible status row and the composer.
const codexWorkingWithTipRow = "\x1b[38;2;128;128;128;1m•\x1b[m \x1b[2mWorking\x1b[m \x1b[2m(19m 51s • \x1b[22;1mesc\x1b[22;2m to interrupt)\x1b[m\n" +
	"\x1b[2m  └ \x1b[22;1mTip:\x1b[m Use \x1b[1m/export\x1b[m to save your conversation as Markdown.\n" +
	"\n\n" +
	"\x1b[1m›\x1b[m \x1b[2mAsk Codex to do anything\x1b[m\n" +
	"\n" +
	"  \x1b[38;2;246;226;183mGPT-6.1-Sol high\x1b[m · \x1b[38;2;242;181;144mContext 34% left\x1b[m · ~/.ao/data/worktrees/proj/proj-1159\n" +
	"  \x1b[1m?\x1b[m for shortcuts\n"

// TestPollRecoversCodexWaitingInputWhenCodexKeepsWorking pins the recovery for
// the false "needs input" state: Codex's PermissionRequest hook fires for a
// sandbox escalation that the auto_review reviewer approves, AO records
// waiting_input, and Codex keeps working. The observer must re-sample the
// terminal and move the session back to active; a finished turn moves it to
// idle; a real approval picker must be left alone.
func TestPollRecoversCodexWaitingInputWhenCodexKeepsWorking(t *testing.T) {
	for _, tt := range []struct {
		name      string
		output    string
		wantState domain.ActivityState
		wantEvent string
		wantNone  bool
	}{
		{name: "auto-approved and still working", output: codexWorkingWithTipRow, wantState: domain.ActivityActive, wantEvent: "terminal-active"},
		{name: "turn finished at the composer", output: "› \x1b[2mAsk Codex to do anything\x1b[m\n\ngpt-5.6-sol low · ~/project\n", wantState: domain.ActivityIdle, wantEvent: "terminal-idle"},
		{name: "real approval picker stays waiting", output: "Run this command?\n› 1. Approve once\n  2. Deny\nPress enter to confirm or esc to go back\n", wantNone: true},
		{name: "unrecognized frame stays waiting", output: "Allow access to ~/.ssh?\n", wantNone: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Unix(500, 0).UTC()
			session := activeSession(now, domain.HarnessCodex)
			session.Activity = domain.Activity{State: domain.ActivityWaitingInput, LastActivityAt: now.Add(-time.Second)}
			session.UpdatedAt = now.Add(-time.Second)
			sink := &fakeSink{}
			runtime := &fakeRuntime{output: tt.output}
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
			if runtime.calls != 1 {
				t.Fatalf("waiting Codex session sampled %d times, want 1", runtime.calls)
			}
			if tt.wantNone {
				if len(sink.signals) != 0 {
					t.Fatalf("genuine wait was overwritten: %+v", sink.signals)
				}
				return
			}
			if len(sink.signals) != 1 {
				t.Fatalf("signals = %+v, want exactly one", sink.signals)
			}
			signal := sink.signals[0]
			if sink.id != session.ID || signal.State != tt.wantState || signal.Event != tt.wantEvent {
				t.Fatalf("unexpected reconciliation: id=%q signal=%+v", sink.id, signal)
			}
			if signal.ExpectedRevision == nil || *signal.ExpectedRevision != session.Revision || signal.LaunchID != "launch-1" {
				t.Fatalf("reconciliation fence = %+v, want revision=%d launch=launch-1", signal, session.Revision)
			}
		})
	}
}
