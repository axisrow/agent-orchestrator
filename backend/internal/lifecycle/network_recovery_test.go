package lifecycle

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func TestNetworkRecoveryAdmission(t *testing.T) {
	failed := time.Unix(1700000000, 0).UTC()
	now := failed.Add(3 * time.Hour)
	clock := WithClock(func() time.Time { return now })
	m, st, _ := newManager(clock)
	rec := turnFailureSession(st, "mer-1", failed.Add(-time.Minute))
	rec.Harness, rec.Kind, rec.Mode = domain.HarnessClaudeCode, domain.KindWorker, domain.SessionModeTUI
	rec.Metadata.WorkspacePath = "/work/mer-1"
	st.sessions[rec.ID] = rec
	signal := unknownFailureSignal(failed, 0, domain.TurnFailureClassDNS)
	for range 2 {
		if err := m.ApplyActivitySignal(ctx, rec.ID, signal); err != nil {
			t.Fatal(err)
		}
	}
	rec = st.sessions[rec.ID]
	if rec.Metadata.TurnFailure == nil || rec.Metadata.ClaudeActivityFacts == "" {
		t.Fatal("missing durable DNS diagnosis")
	}

	// Start with an empty manager cache after a long disconnect.
	msg := &fakeMessenger{}
	m = New(st, msg, clock)
	c := NetworkRecoveryCandidate{
		SessionID: rec.ID, Revision: rec.Revision, LaunchID: rec.Metadata.RuntimeLaunchID,
		WorkspacePath: rec.Metadata.WorkspacePath, Failure: *rec.Metadata.TurnFailure,
		RouteID: "route-a", RetryEligible: true, RetryAt: now,
	}
	p := NetworkRouteProof{RouteID: c.RouteID, CheckedAt: now, ExpiresAt: now.Add(time.Second)}
	check := func(label string, want bool) {
		t.Helper()
		if got, err := m.CanReconcileNetworkFailure(ctx, c, p); err != nil || got != want {
			t.Fatalf("%s: got %v, %v, want %v", label, got, err, want)
		}
	}
	check("unknown", false)
	p.RouteReady = true
	check("unresolved hostname", false)
	p.DNSResolved, p.RouteReady = true, false
	check("DNS alone", false)
	p.RouteReady = true
	check("ready at backoff deadline", true)
	p.RouteReady = false
	check("flapping", false)
	p.RouteReady = true
	now = p.ExpiresAt
	check("expired", false)
	p.CheckedAt, p.ExpiresAt = now, now.Add(time.Second)
	c.RetryAt = now.Add(time.Second)
	check("still backing off", false)
	c.RetryAt = now
	c.RetryEligible = false
	check("retry eligibility unknown", false)
	c.RetryEligible = true
	p.RouteID = "route-b"
	check("wrong proxy", false)
	p.RouteID = c.RouteID
	p.CheckedAt = failed
	check("observation predates recovery", false)
	p.CheckedAt = now.Add(time.Millisecond)
	check("future proof", false)
	p.CheckedAt = now

	c.Failure.At = failed.Add(-time.Second)
	check("different failed turn", false)
	c.Failure.At = failed
	check("fresh proof after reconnect", true)

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if ok, err := m.CanReconcileNetworkFailure(cancelled, c, p); ok || err != context.Canceled {
		t.Fatalf("cancelled: got %v, %v", ok, err)
	}
	for name, change := range map[string]func(*domain.SessionRecord){
		"revision":     func(r *domain.SessionRecord) { r.Revision++ },
		"relaunch":     func(r *domain.SessionRecord) { r.Metadata.RuntimeLaunchID = "launch-2" },
		"worktree":     func(r *domain.SessionRecord) { r.Metadata.WorkspacePath = "/other" },
		"active":       func(r *domain.SessionRecord) { r.Activity.State = domain.ActivityActive },
		"permission":   func(r *domain.SessionRecord) { r.Activity.State = domain.ActivityWaitingInput },
		"terminated":   func(r *domain.SessionRecord) { r.IsTerminated = true },
		"later signal": func(r *domain.SessionRecord) { r.Activity.LastActivityAt = failed.Add(time.Millisecond) },
		"cleared":      func(r *domain.SessionRecord) { r.Metadata.TurnFailure = nil },
	} {
		changed := rec
		change(&changed)
		st.sessions[rec.ID] = changed
		check(name, false)
	}

	// One synthetic route observation across a mixed fleet. Even when
	// the candidate matches the stored fact, only clean diagnoses pass.
	for i := range 100 {
		worker := rec
		worker.ID = domain.SessionID(fmt.Sprintf("worker-%d", i))
		f := *rec.Metadata.TurnFailure
		switch i % 8 {
		case 0:
			f.Source = domain.TurnFailureSourceTranscript
		case 1:
			f.Code = 429
		case 2:
			f.Status = domain.TurnDiagUnknown
		case 3:
			f.Reconcile = &domain.TurnReconcile{Outcome: domain.TurnReconcilePending, DeliveryID: "uncertain"}
		case 4:
			f.Reconcile = &domain.TurnReconcile{Outcome: domain.TurnReconcileResumed, AcceptedAt: &failed}
		case 5:
			f.Source = domain.TurnFailureSourceScreen
		case 6:
			f.Class = "api_error"
		case 7:
			f.Reconcile = &domain.TurnReconcile{Outcome: domain.TurnReconcileBlocked, Retryable: true}
		}
		worker.Metadata.TurnFailure = &f
		keepTurnFailureFacts(worker.Harness, &worker.Metadata)
		st.sessions[worker.ID] = worker
		c.SessionID, c.Failure = worker.ID, f
		check(string(worker.ID), i%8 == 0)
		if st.sessions[worker.ID].Metadata.ClaudeActivityFacts != worker.Metadata.ClaudeActivityFacts {
			t.Fatal("admission changed durable evidence")
		}
	}
	if len(msg.msgs) != 0 {
		t.Fatal("admission dispatched a prompt")
	}
}
