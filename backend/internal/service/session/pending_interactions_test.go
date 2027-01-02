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

func (s *awaitingStore) ListPendingInteractions(_ context.Context, ids []domain.SessionID) (map[domain.SessionID][]domain.WorkerWait, error) {
	s.requested = append(s.requested, slices.Clone(ids))
	out := make(map[domain.SessionID][]domain.WorkerWait)
	for id, waiting := range s.waiting {
		if waiting && slices.Contains(ids, id) {
			out[id] = []domain.WorkerWait{domain.NewWorkerWait(id, domain.SessionWaitApproval, time.Unix(42, 0), "id")}
		}
	}
	return out, s.err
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
			if len(sess.WorkerWaits) != 1 || sess.WorkerWaits[0].Reason != domain.SessionWaitApproval || sess.Status != domain.StatusNeedsInput || sess.Activity.State != domain.ActivityWaitingInput || sess.TurnStalled {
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

func TestWorkerWaitUsesOnlyCurrentFacts(t *testing.T) {
	now := time.Now().UTC()
	for _, tc := range []struct {
		state   domain.ActivityState
		failure *domain.TurnFailure
		reason  domain.SessionWaitReason
	}{
		{domain.ActivityBlocked, nil, domain.SessionWaitApproval},
		{domain.ActivityWaitingInput, nil, domain.SessionWaitInstruction},
		{domain.ActivityWaitingInput, &domain.TurnFailure{Reason: domain.TurnRefusalUsageLimit, ResetAt: &now}, domain.SessionWaitQuota},
		{domain.ActivityWaitingInput, &domain.TurnFailure{Reason: domain.TurnRefusalUnknown}, domain.SessionWaitUnknown},
		{domain.ActivityActive, &domain.TurnFailure{Reason: domain.TurnRefusalUsageLimit}, ""},
		{domain.ActivityIdle, nil, ""},
	} {
		row := domain.Session{SessionRecord: domain.SessionRecord{ID: "worker", Kind: domain.KindWorker, Activity: domain.Activity{State: tc.state, LastActivityAt: now}, Metadata: domain.SessionMetadata{TurnFailure: tc.failure}}, Status: domain.StatusNeedsInput}
		rows := []domain.Session{row}
		attachWorkerWaits(rows, nil)
		waits := rows[0].WorkerWaits
		if tc.reason == "" {
			if len(waits) > 0 {
				t.Errorf("false blocker: %+v", waits)
			}
			continue
		}
		if len(waits) != 1 || waits[0].Reason != tc.reason || !waits[0].StartedAt.Equal(now) {
			t.Errorf("got %+v want %s", waits, tc.reason)
		}
	}
	rows := []domain.Session{{SessionRecord: domain.SessionRecord{Kind: domain.KindWorker, Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: now}}, WatchedCI: &domain.WatchedCI{State: "pending", Since: now}, QAWait: &domain.QAWait{RunID: "qa", StartedAt: now}, StackMergeGateURL: "pr"}}
	attachWorkerWaits(rows, nil)
	got := rows[0].WorkerWaits
	if len(got) != 3 || got[0].Reason != domain.SessionWaitCI || got[1].Reason != domain.SessionWaitReviewer || got[2].Reason != domain.SessionWaitDependency {
		t.Fatalf("gates: %+v", got)
	}
}
