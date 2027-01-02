package session

import (
	"context"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func TestSilentTerminalEvidenceIsReadOnly(t *testing.T) {
	st := newFakeStore()
	manager := &readinessCommander{}
	svc := NewWithDeps(Deps{Manager: manager, Store: st, Clock: func() time.Time { return statusNow },
		SignalCapable: func(domain.AgentHarness) bool { return true }})
	var state domain.ActivityState
	calls := 0
	svc.SetSilentTerminalActivity(func(domain.SessionRecord) domain.Activity {
		calls++
		return domain.Activity{State: state, LastActivityAt: statusNow}
	})
	rec := silentRec(2 * noSignalGrace)
	rec.ID, rec.ProjectID, rec.Harness = "s1", "p1", domain.HarnessCodex
	rec.Metadata.RuntimeHandleID, rec.Metadata.RuntimeLaunchID = "s1", "launch"
	st.sessions[rec.ID] = rec
	for _, tc := range []struct {
		state domain.ActivityState
		want  domain.SessionStatus
	}{
		{domain.ActivityIdle, domain.StatusIdle},
		{domain.ActivityActive, domain.StatusWorking},
		{domain.ActivityWaitingInput, domain.StatusNeedsInput},
		{domain.ActivityBlocked, domain.StatusNeedsInput},
		{"", domain.StatusNoSignal},
	} {
		state = tc.state
		got, err := svc.Get(t.Context(), rec.ID)
		if err != nil || got.Status != tc.want || got.Activity != rec.Activity || !got.FirstSignalAt.IsZero() {
			t.Fatalf("get for %q: status=%q firstSignal=%v err=%v", tc.state, got.Status, got.FirstSignalAt, err)
		}
		rows, err := svc.List(t.Context(), ListFilter{})
		if err != nil || len(rows) != 1 || rows[0].Status != tc.want || rows[0].Activity != got.Activity || rows[0].DisplayStatus != got.DisplayStatus {
			t.Fatalf("list disagrees for %q: %v", tc.state, err)
		}
	}
	if st.sessions[rec.ID].Activity != rec.Activity || !st.sessions[rec.ID].FirstSignalAt.IsZero() {
		t.Fatal("terminal observation changed the stored session")
	}
	rec.FirstSignalAt = statusNow
	st.sessions[rec.ID] = rec
	state, calls = domain.ActivityActive, 0
	got, err := svc.Get(t.Context(), rec.ID)
	if err != nil || got.Status != domain.StatusIdle || calls != 0 {
		t.Fatal("a real hook must take precedence over a terminal sample")
	}
}

type readinessCommander struct {
	fakeCommander
	revision uint64
}

func (c *readinessCommander) StatusRecoveryRevision() uint64                     { return c.revision }
func (c *readinessCommander) SessionStatusReadiness(domain.SessionRecord) string { return "ready" }

type recoveryDuringReadStore struct {
	*fakeStore
	onRead func()
}

func (s *recoveryDuringReadStore) ListPRFactsForSessions(ctx context.Context, ids []domain.SessionID) (map[domain.SessionID][]domain.PRFacts, error) {
	if s.onRead != nil {
		s.onRead()
		s.onRead = nil
	}
	return s.fakeStore.ListPRFactsForSessions(ctx, ids)
}
func (s *recoveryDuringReadStore) GetSession(ctx context.Context, id domain.SessionID) (domain.SessionRecord, bool, error) {
	rec, found, err := s.fakeStore.GetSession(ctx, id)
	if s.onRead != nil {
		s.onRead()
		s.onRead = nil
	}
	return rec, found, err
}

func TestRecoveryCannotPublishPreRecoverySnapshotAsReady(t *testing.T) {
	for _, operation := range []string{"list", "get"} {
		t.Run(operation, func(t *testing.T) {
			manager := &readinessCommander{}
			st := &recoveryDuringReadStore{fakeStore: newFakeStore(), onRead: func() { manager.revision++ }}
			st.sessions["s1"] = domain.SessionRecord{ID: "s1", ProjectID: "p1"}
			svc := NewWithDeps(Deps{Manager: manager, Store: st})
			read := func() domain.Session {
				t.Helper()
				if operation == "get" {
					session, err := svc.Get(context.Background(), "s1")
					if err != nil {
						t.Fatal(err)
					}
					return session
				}
				sessions, err := svc.List(context.Background(), ListFilter{})
				if err != nil {
					t.Fatal(err)
				}
				if len(sessions) != 1 {
					t.Fatalf("sessions = %d", len(sessions))
				}
				return sessions[0]
			}
			if got := read().StatusReadiness; got != "checking" {
				t.Fatalf("racing snapshot = %s", got)
			}
			if got := read().StatusReadiness; got != "ready" {
				t.Fatalf("fresh snapshot = %s", got)
			}
		})
	}
}
