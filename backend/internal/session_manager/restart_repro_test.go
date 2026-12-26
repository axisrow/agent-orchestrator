package sessionmanager

import (
	"context"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func TestCrashRecoveryReproInterruptedTurn(t *testing.T) {
	ctx := context.Background()
	m, st, _, _ := newLifecycleManager()
	m.dataDir = t.TempDir()
	withZeroLaunchRetryBackoff(t)
	deferred := deferredBackground(m)
	rec := domain.SessionRecord{
		CreatedAt: time.Now().Add(-time.Hour), ID: "mer-crashed", ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessCodex, Mode: domain.SessionModeTUI,
		Metadata: domain.SessionMetadata{WorkspacePath: "/ws/crashed", Branch: "ao/crashed/root", RuntimeHandleID: "dead", RuntimeLaunchID: "launch-old", AgentSessionID: "native-id"},
		Activity: domain.Activity{State: domain.ActivityActive, LastActivityAt: time.Now().Add(-time.Minute)},
	}
	st.sessions[rec.ID] = rec
	stub := &resumeStub{st: st, id: rec.ID}
	m.launchRetryResume = stub.resumeForLaunchRetry
	if err := m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if err := m.AutoRestartLaunches(ctx); err != nil {
		t.Fatal(err)
	}
	drainDeferred(deferred)
	got := st.sessions[rec.ID]
	if stub.started != 1 {
		t.Fatalf("interrupted worker not resumed: starts=%d state=%s released=%v", stub.started, got.Activity.State, got.RuntimeReleased())
	}
	if err := m.AutoRestartLaunches(ctx); err != nil {
		t.Fatal(err)
	}
	drainDeferred(deferred)
	if stub.started != 1 {
		t.Fatal("duplicate recovery")
	}
}

func TestCrashRecoveryReproControls(t *testing.T) {
	for _, name := range []string{"idle-worker", "manual-stopped", "reserved-manual-stop", "reserved-user-cancel", "quota-blocked", "stale", "missing-native", "healthy", "hibernated", "user-cancel", "archive-pending", "archive-after-schedule"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			m, st, rt, _ := newLifecycleManager()
			m.dataDir = t.TempDir()
			withZeroLaunchRetryBackoff(t)
			deferred := deferredBackground(m)
			rec := domain.SessionRecord{CreatedAt: time.Now().Add(-time.Hour), ID: "mer-control", ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessCodex, Mode: domain.SessionModeTUI,
				Metadata: domain.SessionMetadata{WorkspacePath: "/ws/control", Branch: "ao/control/root", RuntimeHandleID: "dead", RuntimeLaunchID: "launch-old", AgentSessionID: "native-id"},
				Activity: domain.Activity{State: domain.ActivityActive, LastActivityAt: time.Now().Add(-time.Minute)}}
			switch name {
			case "idle-worker":
				rec.Activity.State = domain.ActivityIdle
			case "manual-stopped":
				rec.Activity.State = domain.ActivityExited
				rec.Metadata.RuntimeReleasedLaunchID = "launch-old"
			case "reserved-manual-stop", "reserved-user-cancel":
				rec.Activity.State = domain.ActivityExited
				rec.ProvisionAttempts = &domain.SessionProvisionAttempts{Attempts: launchRetryLimit, Limit: launchRetryLimit}
				if name == "reserved-manual-stop" {
					rec.Metadata.RuntimeReleasedLaunchID = rec.Metadata.RuntimeLaunchID
				}
			case "quota-blocked":
				rec.Activity.State = domain.ActivityBlocked
			case "stale":
				rec.Activity.LastActivityAt = time.Now().Add(-25 * time.Hour)
			case "missing-native":
				rec.Metadata.AgentSessionID = ""
			case "healthy":
				rt.aliveByHandle = map[string]bool{"dead": true}
			case "archive-pending":
				rec.ProvisionAttempts = &domain.SessionProvisionAttempts{ArchiveRequested: true, Done: true, Limit: launchRetryLimit}
			case "hibernated":
				now := time.Now()
				rec.HibernatedAt = &now
			}
			st.sessions[rec.ID] = rec
			stub := &resumeStub{st: st, id: rec.ID}
			m.launchRetryResume = stub.resumeForLaunchRetry
			if err := m.Reconcile(ctx); err != nil {
				t.Fatal(err)
			}
			if err := m.AutoRestartLaunches(ctx); err != nil {
				t.Fatal(err)
			}
			if name == "user-cancel" || name == "reserved-user-cancel" {
				if len(*deferred) != 1 {
					t.Fatalf("expected one queued attempt, got %d", len(*deferred))
				}
				// User explicitly stopping the already exited worker must cancel the
				// startup intent rather than allow the queued callback to resume it.
				_, _ = m.ExitAgent(ctx, rec.ID)
			}
			if name == "archive-after-schedule" {
				if len(*deferred) != 1 {
					t.Fatalf("expected one queued attempt, got %d", len(*deferred))
				}
				if err := st.RequestSessionLaunchRetryArchive(ctx, rec.ID, launchRetryLimit, m.clock()); err != nil {
					t.Fatal(err)
				}
			}
			drainDeferred(deferred)
			if stub.started != 0 {
				t.Fatalf("%s unexpectedly resumed (%d starts)", name, stub.started)
			}
			if (name == "archive-pending" || name == "archive-after-schedule") && !launchRetryArchiveRequested(st.sessions[rec.ID]) {
				t.Fatal("archive fence was lost")
			}
		})
	}
}
