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

// quotaManager wires the verifier and the production answer to "may a nudge
// reach this harness at a waiting_input prompt".
func quotaManager(verifier ports.QuotaVerifier) (*Manager, *fakeStore, *fakeMessenger) {
	return newManager(WithQuotaVerifier(verifier), WithUrgentNudgeGate(func(domain.AgentHarness) bool { return true }))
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

func storedQuotaFailure(t *testing.T, st *fakeStore, id domain.SessionID) *domain.TurnFailure {
	t.Helper()
	stored, ok, err := st.GetSession(ctx, id)
	if err != nil || !ok {
		t.Fatalf("GetSession: ok=%v err=%v", ok, err)
	}
	// The store reloads the record from the durable hook-fact blob
	// (turnFailureFromFacts): read it the same way a daemon restart would.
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

	// Daemon restart: a new manager over the same stored facts.
	restarted, _, msg2 := quotaManager(verifier)
	restarted.clock = func() time.Time { return reset.Add(5 * time.Minute) }
	if err := restarted.ReconcileQuotaInterruption(ctx, "mer-1"); err != nil {
		t.Fatal(err)
	}
	if len(msg2.msgs) != 0 {
		t.Fatalf("a restart resent the resume %d time(s)", len(msg2.msgs))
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
		name       string
		prs        []domain.PullRequest
		listErr    error
		wantReason string
		wantSends  int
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
			if tc.wantReason == "" {
				if got == nil || got.Reconcile != nil {
					t.Fatalf("unknown SCM state produced a decision: %+v", got)
				}
				return
			}
			if got == nil || got.Reconcile == nil || got.Reconcile.Outcome != tc.wantReason {
				t.Fatalf("durable decision = %+v, want %s", got, tc.wantReason)
			}
			if tc.wantReason != domain.TurnReconcileMergedExternally {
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
			restarted, _, msg2 := quotaManager(verifier)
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
