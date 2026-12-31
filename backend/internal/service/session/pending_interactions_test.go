package session

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

type awaitingStore struct {
	*fakeStore
	waiting   map[domain.SessionID]bool
	requested [][]domain.SessionID
	err       error
}

func (s *awaitingStore) ListSessionsAwaitingUser(_ context.Context, ids []domain.SessionID) (map[domain.SessionID]bool, error) {
	s.requested = append(s.requested, slices.Clone(ids))
	return s.waiting, s.err
}

func TestPendingInteractionOverridesChatStatusWithoutChangingRecordedActivity(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC()
	st := &awaitingStore{fakeStore: newFakeStore(), waiting: map[domain.SessionID]bool{"active": true, "idle": true, "terminal": true, "ended": true}}
	for _, tc := range []struct {
		id    domain.SessionID
		mode  domain.SessionMode
		state domain.ActivityState
		ended bool
	}{
		{"active", domain.SessionModeChat, domain.ActivityActive, false},
		{"idle", domain.SessionModeChat, domain.ActivityIdle, false},
		{"terminal", domain.SessionModeTUI, domain.ActivityActive, false},
		{"ended", domain.SessionModeChat, domain.ActivityActive, true},
	} {
		st.sessions[tc.id] = domain.SessionRecord{ID: tc.id, ProjectID: "p", Kind: domain.KindWorker, Mode: tc.mode, IsTerminated: tc.ended,
			Activity: domain.Activity{State: tc.state, LastActivityAt: now.Add(-time.Hour)}}
	}
	svc := &Service{store: st, clock: func() time.Time { return now }}
	list, err := svc.List(ctx, ListFilter{ProjectID: "p"})
	if err != nil {
		t.Fatal(err)
	}
	if len(st.requested) != 1 || len(st.requested[0]) != 2 || !slices.Contains(st.requested[0], domain.SessionID("active")) || !slices.Contains(st.requested[0], domain.SessionID("idle")) {
		t.Fatalf("batch requests = %v", st.requested)
	}
	for _, sess := range list {
		switch sess.ID {
		case "active", "idle":
			if sess.Status != domain.StatusNeedsInput || sess.Activity.State != domain.ActivityWaitingInput || sess.TurnStalled {
				t.Fatalf("pending chat %s: %+v", sess.ID, sess)
			}
		case "terminal":
			if sess.Activity.State != domain.ActivityActive || sess.Status != domain.StatusWorking {
				t.Fatalf("terminal: %+v", sess)
			}
		case "ended":
			if sess.Status != domain.StatusTerminated {
				t.Fatalf("terminated: %+v", sess)
			}
		}
	}
	got, err := svc.Get(ctx, "active")
	if err != nil || got.Status != domain.StatusNeedsInput || got.TurnStalled {
		t.Fatalf("get pending: %+v %v", got, err)
	}
	if st.sessions["active"].Activity.State != domain.ActivityActive {
		t.Fatal("read modified stored activity")
	}
	delete(st.waiting, "active")
	got, err = svc.Get(ctx, "active")
	if err != nil || got.Status != domain.StatusWorking || !got.TurnStalled {
		t.Fatalf("after settle: %+v %v", got, err)
	}
	st.waiting["active"] = true
	st.err = errors.New("synthetic read failure")
	got, err = svc.Get(ctx, "active")
	if err != nil || got.Status != domain.StatusWorking {
		t.Fatalf("fallback: %+v %v", got, err)
	}
}
