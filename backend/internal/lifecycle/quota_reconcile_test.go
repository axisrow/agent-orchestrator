package lifecycle

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

type fakeQuotaVerifier struct {
	state ports.QuotaState
	calls int
}

func (v *fakeQuotaVerifier) VerifyQuota(context.Context, domain.SessionRecord) ports.QuotaState {
	v.calls++
	return v.state
}

// quotaOptions wires the verifier and the production answer to "may a nudge
// reach this harness at a waiting_input prompt".
func quotaOptions(verifier ports.QuotaVerifier) []Option {
	return []Option{WithQuotaVerifier(verifier), WithUrgentNudgeGate(func(domain.AgentHarness) bool { return true })}
}

func quotaManager(verifier ports.QuotaVerifier) (*Manager, *fakeStore, *fakeMessenger) {
	st := newFakeStore()
	msg := &fakeMessenger{}
	return New(st, msg, quotaOptions(verifier)...), st, msg
}

// restartManager builds a new manager over the same stored facts, as after a
// daemon restart. The store loads a session's failure record from its durable
// hook-fact blob (turnFailureFromFacts), not from the projection that wrote it,
// so the record is put back the same way here.
func restartManager(t *testing.T, st *fakeStore, verifier ports.QuotaVerifier, id domain.SessionID) (*Manager, *fakeMessenger) {
	t.Helper()
	rec := st.sessions[id]
	rec.Metadata.TurnFailure = storedQuotaFailure(t, st, id)
	st.sessions[id] = rec
	msg := &fakeMessenger{}
	return New(st, msg, quotaOptions(verifier)...), msg
}

// quotaStopped seeds a session whose turn a provider refused (429/1308) and
// that now waits for a resend, then drives the real hook entry point so the
// failure record is the one production writes.
func quotaStopped(t *testing.T, m *Manager, st *fakeStore, id domain.SessionID, base, reset time.Time) {
	t.Helper()
	rec := working(id)
	rec.Harness = domain.HarnessClaudeCode
	rec.Activity = domain.Activity{State: domain.ActivityActive, LastActivityAt: base}
	rec.FirstSignalAt = base
	rec.Metadata.RuntimeLaunchID = "launch-1"
	rec.Metadata.NativeTranscriptPath = "/native/transcript.jsonl"
	st.sessions[id] = rec
	if err := m.ApplyActivitySignal(ctx, id, ports.ActivitySignal{
		Valid: true, State: domain.ActivityWaitingInput, Timestamp: base.Add(time.Second), Event: "stop-failure", LaunchID: "launch-1",
		TurnFailure: &domain.TurnFailure{
			At: base.Add(time.Second), Source: domain.TurnFailureSourceHook, Class: "api_error", Code: 429,
			Reason: domain.TurnRefusalUsageLimit, ProviderCode: 1308, ResetAt: &reset,
		},
	}); err != nil {
		t.Fatal(err)
	}
}

// storedQuotaFailure reads the session's failure record out of the stored
// hook-fact blob: the only place it survives a restart.
func storedQuotaFailure(t *testing.T, st *fakeStore, id domain.SessionID) *domain.TurnFailure {
	t.Helper()
	stored, ok, err := st.GetSession(ctx, id)
	if err != nil || !ok {
		t.Fatalf("GetSession: ok=%v err=%v", ok, err)
	}
	var facts subagentActivityFacts
	if err := json.Unmarshal([]byte(stored.Metadata.ClaudeActivityFacts), &facts); err != nil {
		t.Fatalf("hook-fact blob: %v", err)
	}
	return facts.TurnFailure
}

// Fork issue #678, acceptance 1: a verified quota reset with actionable work
// resumes the same session exactly once. Nothing is sent before the reset,
// while quota is unverified, or while the SCM state is stale; a repeated tick
// and a rebuilt manager (daemon restart) never send again.
func TestQuotaReconcileVerifiedResetResumesSameSessionOnce(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Second)
	failedAt := base.Add(time.Second)
	reset := failedAt.Add(2 * time.Hour)
	prURL := "https://github.com/o/r/pull/7"
	verifier := &fakeQuotaVerifier{state: ports.QuotaStateAvailable}
	m, st, msg := quotaManager(verifier)
	quotaStopped(t, m, st, "mer-1", base, reset)
	st.prs["mer-1"] = []domain.PullRequest{{URL: prURL, HeadSHA: "head-1", LastSeenAt: failedAt.Add(time.Minute)}}

	tick := func(at time.Time) {
		m.clock = func() time.Time { return at }
		if err := m.ReconcileQuotaInterruption(ctx, "mer-1"); err != nil {
			t.Fatal(err)
		}
	}
	tick(failedAt.Add(time.Hour))
	if len(msg.msgs) != 0 || verifier.calls != 0 {
		t.Fatalf("before the reset: sends=%d verifier calls=%d, want none", len(msg.msgs), verifier.calls)
	}
	verifier.state = ports.QuotaStateUnknown
	tick(reset.Add(time.Minute))
	if len(msg.msgs) != 0 {
		t.Fatalf("unverified quota resumed the turn %d time(s)", len(msg.msgs))
	}
	verifier.state = ports.QuotaStateAvailable
	st.prs["mer-1"][0].LastSeenAt = failedAt // stale: observed before the interruption
	tick(reset.Add(2 * time.Minute))
	if len(msg.msgs) != 0 {
		t.Fatalf("a stale SCM observation resumed the turn %d time(s)", len(msg.msgs))
	}
	st.prs["mer-1"][0].LastSeenAt = reset
	tick(reset.Add(3 * time.Minute))
	tick(reset.Add(4 * time.Minute))
	if len(msg.msgs) != 1 || msg.ids[0] != "mer-1" {
		t.Fatalf("sends = %v for %v, want exactly one to mer-1", msg.msgs, msg.ids)
	}
	if got := storedQuotaFailure(t, st, "mer-1"); got == nil || got.Reconcile == nil ||
		got.Reconcile.Outcome != domain.TurnReconcileResumed || !got.Reconcile.At.Equal(reset.Add(3*time.Minute)) {
		t.Fatalf("durable decision = %+v, want one resumed decision at the first eligible tick", got)
	}

	// Daemon restart: a new manager over the same stored facts, with
	// everything a resume needs still true for mer-1.
	restarted, msg2 := restartManager(t, st, verifier, "mer-1")
	restarted.clock = func() time.Time { return reset.Add(5 * time.Minute) }
	if err := restarted.ReconcileQuotaInterruption(ctx, "mer-1"); err != nil {
		t.Fatal(err)
	}
	if len(msg2.msgs) != 0 {
		t.Fatalf("a restart resent the resume %d time(s)", len(msg2.msgs))
	}
	// Control: that manager does resume a turn with no stored decision, so
	// its silence above is the decision, not inactivity.
	quotaStopped(t, restarted, st, "mer-2", base, reset)
	st.prs["mer-2"] = []domain.PullRequest{{URL: prURL + "2", LastSeenAt: reset}}
	if err := restarted.ReconcileQuotaInterruption(ctx, "mer-2"); err != nil {
		t.Fatal(err)
	}
	if len(msg2.msgs) != 1 || msg2.ids[0] != "mer-2" {
		t.Fatalf("restarted manager sent %v for %v, want one resume of the undecided mer-2", msg2.msgs, msg2.ids)
	}
}

// A decision that did not land sends nothing: "durable before sent" holds
// when the session changes under the tick. The next tick, over the changed
// session, makes the one decision and sends once.
func TestQuotaReconcileLostWriteRaceSendsNothing(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Second)
	failedAt := base.Add(time.Second)
	reset := failedAt.Add(time.Hour)
	verifier := &fakeQuotaVerifier{state: ports.QuotaStateAvailable}
	st := newFakeStore()
	conflicted := &activityRevisionConflictStore{fakeStore: st}
	msg := &fakeMessenger{}
	m := New(conflicted, msg, quotaOptions(verifier)...)
	quotaStopped(t, m, st, "mer-1", base, reset)
	st.prs["mer-1"] = []domain.PullRequest{{URL: "https://github.com/o/r/pull/7", LastSeenAt: failedAt.Add(time.Minute)}}
	m.clock = func() time.Time { return reset.Add(time.Minute) }

	conflicted.conflictNext = true
	if err := m.ReconcileQuotaInterruption(ctx, "mer-1"); err != nil {
		t.Fatal(err)
	}
	if len(msg.msgs) != 0 {
		t.Fatalf("a decision that lost its write race sent %d message(s): %v", len(msg.msgs), msg.msgs)
	}
	if got := storedQuotaFailure(t, st, "mer-1"); got == nil || got.Reconcile != nil {
		t.Fatalf("a lost write race left a decision: %+v", got)
	}
	if err := m.ReconcileQuotaInterruption(ctx, "mer-1"); err != nil {
		t.Fatal(err)
	}
	if len(msg.msgs) != 1 {
		t.Fatalf("sends after the retrying tick = %d, want exactly one", len(msg.msgs))
	}
}

// Without a quota verifier only the resume waits: SCM facts still retire or
// block the interrupted turn, and nothing is sent.
func TestQuotaReconcileWithoutVerifierStillReadsSCM(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Second)
	failedAt := base.Add(time.Second)
	reset := failedAt.Add(time.Hour)
	prURL := "https://github.com/o/r/pull/7"
	mergedAt := failedAt.Add(30 * time.Minute)
	for _, tc := range []struct {
		name        string
		prs         []domain.PullRequest
		wantOutcome string
	}{
		{"merged externally", []domain.PullRequest{{URL: prURL, Merged: true, MergedAtProvider: mergedAt, LastSeenAt: mergedAt}}, domain.TurnReconcileMergedExternally},
		{"closed unmerged", []domain.PullRequest{{URL: prURL, Closed: true, LastSeenAt: mergedAt}}, domain.TurnReconcilePRClosedUnmerged},
		{"still actionable", []domain.PullRequest{{URL: prURL, LastSeenAt: mergedAt}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, st, msg := newManager(WithUrgentNudgeGate(func(domain.AgentHarness) bool { return true }))
			quotaStopped(t, m, st, "mer-1", base, reset)
			st.prs["mer-1"] = tc.prs
			m.clock = func() time.Time { return mergedAt.Add(time.Hour) }
			if err := m.ReconcileQuotaInterruption(ctx, "mer-1"); err != nil {
				t.Fatal(err)
			}
			if len(msg.msgs) != 0 {
				t.Fatalf("without a verifier the turn was resumed %d time(s)", len(msg.msgs))
			}
			got := storedQuotaFailure(t, st, "mer-1")
			if tc.wantOutcome == "" {
				if got == nil || got.Reconcile != nil {
					t.Fatalf("still-actionable work got a decision without a verifier: %+v", got)
				}
				return
			}
			if got == nil || got.Reconcile == nil || got.Reconcile.Outcome != tc.wantOutcome {
				t.Fatalf("durable decision = %+v, want %s", got, tc.wantOutcome)
			}
		})
	}
}

// A turn a human already moved past, or a session they stopped, is not
// resumed: manual cancellation wins.
func TestQuotaReconcilePreservesManualCancellation(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Second)
	failedAt := base.Add(time.Second)
	for _, tc := range []struct {
		name   string
		mutate func(st *fakeStore)
	}{
		{"manual interrupt after the stop", func(st *fakeStore) {
			rec := st.sessions["mer-1"]
			rec.Activity.LastActivityAt = failedAt.Add(time.Minute)
			st.sessions["mer-1"] = rec
		}},
		{"session terminated", func(st *fakeStore) {
			rec := st.sessions["mer-1"]
			rec.IsTerminated = true
			st.sessions["mer-1"] = rec
		}},
		{"turn no longer paused", func(st *fakeStore) {
			rec := st.sessions["mer-1"]
			rec.Activity.State = domain.ActivityActive
			st.sessions["mer-1"] = rec
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			verifier := &fakeQuotaVerifier{state: ports.QuotaStateAvailable}
			m, st, msg := quotaManager(verifier)
			quotaStopped(t, m, st, "mer-1", base, failedAt.Add(time.Hour))
			tc.mutate(st)
			m.clock = func() time.Time { return failedAt.Add(3 * time.Hour) }
			if err := m.ReconcileQuotaInterruption(ctx, "mer-1"); err != nil {
				t.Fatal(err)
			}
			if len(msg.msgs) != 0 || verifier.calls != 0 {
				t.Fatalf("sends=%d verifier calls=%d, want a cancelled turn left alone", len(msg.msgs), verifier.calls)
			}
		})
	}
}

// Fork issue #678, acceptance 2: the interrupted worker's exact PR is
// confirmed merged externally. The outcome is durable and terminal, the stale
// resume is retired, and nothing reaches a model. Closed-unmerged, unknown and
// stale SCM state never claim completion.
func TestQuotaReconcileExternalMergeRetiresStaleWork(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Second)
	failedAt := base.Add(time.Second)
	prURL := "https://github.com/o/r/pull/7"
	mergedAt := failedAt.Add(30 * time.Minute)
	for _, tc := range []struct {
		name        string
		prs         []domain.PullRequest
		listErr     error
		wantOutcome string
		wantSends   int
	}{
		{"merged externally", []domain.PullRequest{{URL: prURL, Merged: true, MergeCommitSHA: "merge-1", MergedAtProvider: mergedAt, LastSeenAt: mergedAt}},
			nil, domain.TurnReconcileMergedExternally, 0},
		{"closed unmerged", []domain.PullRequest{{URL: prURL, Closed: true, LastSeenAt: mergedAt}},
			nil, domain.TurnReconcilePRClosedUnmerged, 0},
		{"merged before the interruption is not evidence", []domain.PullRequest{{URL: prURL, Merged: true, MergedAtProvider: failedAt.Add(-time.Hour), LastSeenAt: mergedAt}},
			nil, domain.TurnReconcileResumed, 1},
		{"another PR still open", []domain.PullRequest{{URL: prURL, Merged: true, MergedAtProvider: mergedAt, LastSeenAt: mergedAt}, {URL: prURL + "1", LastSeenAt: mergedAt}},
			nil, domain.TurnReconcileBlocked, 0},
		{"SCM unreadable", nil, context.DeadlineExceeded, "", 0},
		{"SCM observation stale", []domain.PullRequest{{URL: prURL, Merged: true, MergedAtProvider: mergedAt, LastSeenAt: failedAt}}, nil, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			verifier := &fakeQuotaVerifier{state: ports.QuotaStateAvailable}
			m, st, msg := quotaManager(verifier)
			quotaStopped(t, m, st, "mer-1", base, failedAt.Add(time.Hour))
			st.prs["mer-1"] = tc.prs
			st.listPRsErr = tc.listErr
			now := mergedAt.Add(time.Hour)
			m.clock = func() time.Time { return now }
			if err := m.ReconcileQuotaInterruption(ctx, "mer-1"); err != nil {
				t.Fatal(err)
			}
			if len(msg.msgs) != tc.wantSends {
				t.Fatalf("sends = %v, want %d", msg.msgs, tc.wantSends)
			}
			got := storedQuotaFailure(t, st, "mer-1")
			if tc.wantOutcome == "" {
				if got == nil || got.Reconcile != nil {
					t.Fatalf("unknown SCM state produced a decision: %+v", got)
				}
				return
			}
			if got == nil || got.Reconcile == nil || got.Reconcile.Outcome != tc.wantOutcome {
				t.Fatalf("durable decision = %+v, want %s", got, tc.wantOutcome)
			}
			if tc.wantOutcome != domain.TurnReconcileMergedExternally {
				return
			}
			if verifier.calls != 0 || got.Reconcile.PRURL != prURL || got.Reconcile.MergeCommitSHA != "merge-1" {
				t.Fatalf("merged outcome = %+v verifier calls=%d, want a receipt without a quota probe", got.Reconcile, verifier.calls)
			}
			stored, _, _ := st.GetSession(ctx, "mer-1")
			if stored.IsTerminated {
				t.Fatal("an external merge terminated or archived the session; data must stay intact")
			}
			// The retired turn stays retired across a restart.
			restarted, msg2 := restartManager(t, st, verifier, "mer-1")
			restarted.clock = func() time.Time { return now.Add(time.Hour) }
			if err := restarted.ReconcileQuotaInterruption(ctx, "mer-1"); err != nil {
				t.Fatal(err)
			}
			if len(msg2.msgs) != 0 {
				t.Fatalf("a restart resumed the retired turn %d time(s)", len(msg2.msgs))
			}
		})
	}
}
