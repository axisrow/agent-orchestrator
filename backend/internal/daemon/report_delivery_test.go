package daemon

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	chatsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/chat"
	reportsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/report"
	sessionmanager "github.com/aoagents/agent-orchestrator/backend/internal/session_manager"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

type reportDeliverySession struct {
	sentID      domain.SessionID
	sentMessage string
	sentKey     string
	interrupted domain.SessionID
}

func TestSessionStopTurnRoutesByMode(t *testing.T) {
	for _, tc := range []struct {
		mode    domain.SessionMode
		wantTUI bool
	}{
		{domain.SessionModeTUI, true},
		{domain.SessionModeChat, false},
	} {
		t.Run(string(tc.mode), func(t *testing.T) {
			sessions := &fakeSessionLifecycle{}
			svc := sessionConversationService{
				Service:  chatsvc.New(chatsvc.Options{Sessions: reportDeliveryStore{rec: domain.SessionRecord{ID: "ao-1", Mode: tc.mode}}}),
				sessions: sessions,
			}
			err := svc.StopTurn(context.Background(), "ao-1")
			if tc.wantTUI {
				if err != nil || sessions.interrupted != "ao-1" {
					t.Fatalf("TUI interrupt = %v, routed to %q", err, sessions.interrupted)
				}
			} else if !errors.Is(err, chatsvc.ErrNoController) || sessions.interrupted != "" {
				t.Fatalf("Chat interrupt = %v, TUI routed to %q", err, sessions.interrupted)
			}
		})
	}
}

func TestSessionStopTurnReportsTUIRefusals(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code string
	}{
		{sessionmanager.ErrTerminated, "SESSION_TERMINATED"},
		{sessionmanager.ErrNoActiveTurn, "SESSION_NO_ACTIVE_TURN"},
		{sessionmanager.ErrInterruptUnsupported, "SESSION_INTERRUPT_UNAVAILABLE"},
		{sessionmanager.ErrTurnStopPending, "SESSION_TURN_STOP_PENDING"},
		{sessionmanager.ErrOperationInProgress, "SESSION_OPERATION_IN_PROGRESS"},
		{sessionmanager.ErrComposerBusy, "SESSION_COMPOSER_BUSY"},
	} {
		sessions := &fakeSessionLifecycle{interruptErr: tc.err}
		svc := sessionConversationService{
			Service:  chatsvc.New(chatsvc.Options{Sessions: reportDeliveryStore{rec: domain.SessionRecord{ID: "ao-1", Mode: domain.SessionModeTUI}}}),
			sessions: sessions,
		}
		err := svc.StopTurn(context.Background(), "ao-1")
		var api *apierr.Error
		if !errors.As(err, &api) || api.Code != tc.code {
			t.Fatalf("TUI refusal = %v, want %s", err, tc.code)
		}
	}
}

func (s *reportDeliverySession) SendSemantic(_ context.Context, id domain.SessionID, message, key string) error {
	s.sentID, s.sentMessage, s.sentKey = id, message, key
	return nil
}

func (s *reportDeliverySession) InterruptTUI(_ context.Context, id domain.SessionID) error {
	s.interrupted = id
	return nil
}

type reportDeliveryStore struct{ rec domain.SessionRecord }

func (s reportDeliveryStore) GetSession(context.Context, domain.SessionID) (domain.SessionRecord, bool, error) {
	return s.rec, true, nil
}

func TestReportSemanticDeliveryUsesAcceptedTUIBoundary(t *testing.T) {
	sessions := &reportDeliverySession{}
	delivery := reportSemanticDelivery{
		sessions: sessions,
		store: reportDeliveryStore{rec: domain.SessionRecord{
			ID: "ao-1", Mode: domain.SessionModeTUI,
		}},
	}
	if err := delivery.Submit(context.Background(), "ao-1", "report context", "report-batch:abc123"); err != nil {
		t.Fatal(err)
	}
	if sessions.sentID != "ao-1" || sessions.sentMessage != "report context" || sessions.sentKey != "report-batch:abc123" {
		t.Fatalf("semantic send = %+v", sessions)
	}
	if err := delivery.Interrupt(context.Background(), "ao-1"); err != nil {
		t.Fatal(err)
	}
	if sessions.interrupted != "ao-1" {
		t.Fatalf("interrupted = %q", sessions.interrupted)
	}
}

// TestReportExpiryAgeFromEnv pins the configurable unread expiry knob
// (fork issue #242): whole days override the default; garbage and non-positive
// values keep it.
func TestReportExpiryAgeFromEnv(t *testing.T) {
	cases := []struct {
		raw  string
		want time.Duration
	}{
		{"", reportsvc.ReportExpiryAge},
		{"14", 14 * 24 * time.Hour},
		{" 3 ", 3 * 24 * time.Hour},
		{"0", reportsvc.ReportExpiryAge},
		{"-2", reportsvc.ReportExpiryAge},
		{"soon", reportsvc.ReportExpiryAge},
	}
	for _, tc := range cases {
		if got := reportExpiryAgeFromEnv(func(string) string { return tc.raw }); got != tc.want {
			t.Fatalf("reportExpiryAgeFromEnv(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
}

func TestReportReplacementCannotClaimOldMailbox(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	store, err := sqlite.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if store != nil {
			_ = store.Close()
		}
	})
	if err := store.UpsertProject(ctx, domain.ProjectRecord{ID: "p", Path: "/repo/p", RegisteredAt: now}); err != nil {
		t.Fatal(err)
	}
	create := func(kind domain.SessionKind) domain.SessionRecord {
		t.Helper()
		rec, err := store.CreateSession(ctx, domain.SessionRecord{ProjectID: "p", Kind: kind, Mode: domain.SessionModeChat,
			Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: now}})
		if err != nil {
			t.Fatal(err)
		}
		return rec
	}
	worker := create(domain.KindWorker)
	save := func(id string) {
		t.Helper()
		if _, err := store.CreateReport(ctx, domain.ReportRecord{ID: id, SessionID: worker.ID, ProjectID: "p", Message: id,
			CreatedAt: now, AvailableAt: now, DeliveryState: domain.ReportPending, RepeatCount: 1}); err != nil {
			t.Fatal(err)
		}
	}
	save("unbound")
	first := create(domain.KindOrchestrator)
	save("original")
	// Neither the session replacement nor a daemon restart may rebind it.
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = sqlite.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	first.Activity.State = domain.ActivityExited
	if err := store.UpdateSession(ctx, first); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	second := create(domain.KindOrchestrator)
	save("fresh")
	sessions := &reportDeliverySession{}
	deps := reportsvc.CoordinatorDeps{Store: store, Delivery: reportSemanticDelivery{sessions: sessions, store: store}, Now: func() time.Time { return now }}
	if _, err := reportsvc.NewCoordinator(deps).RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	if sessions.sentID != second.ID || !strings.Contains(sessions.sentMessage, "fresh") || strings.Contains(sessions.sentMessage, "original") || strings.Contains(sessions.sentMessage, "unbound") {
		t.Fatalf("replacement %s received %q", second.ID, sessions.sentMessage)
	}
	batch, err := reportsvc.NewCoordinator(deps).PreparePiggyback(ctx, second.ID)
	if err != nil || len(batch.Reports) != 0 {
		t.Fatalf("replacement piggyback=%+v err=%v", batch, err)
	}
	for id, recipient := range map[string]domain.SessionID{"original": first.ID, "unbound": ""} {
		rec, ok, err := store.GetReport(ctx, id)
		if err != nil || !ok || rec.RecipientSessionID != recipient || rec.DeliveryState != domain.ReportPending || rec.DeliveryAttempts != 0 || rec.LastError == "" || rec.Message != id {
			t.Fatalf("held report=%+v err=%v", rec, err)
		}
	}
	second.Activity.State = domain.ActivityExited
	if err := store.UpdateSession(ctx, second); err != nil {
		t.Fatal(err)
	}
	first.Activity.State = domain.ActivityIdle
	if err := store.UpdateSession(ctx, first); err != nil {
		t.Fatal(err)
	}
	if _, err := reportsvc.NewCoordinator(deps).RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	if sessions.sentID != first.ID || !strings.Contains(sessions.sentMessage, "original") || strings.Contains(sessions.sentMessage, "unbound") {
		t.Fatalf("restored recipient got %+v", sessions)
	}
	for id, recipient := range map[string]domain.SessionID{"original": first.ID, "fresh": second.ID} {
		rec, ok, err := store.GetReport(ctx, id)
		if err != nil || !ok || rec.RecipientSessionID != recipient || rec.DeliveryState != domain.ReportAcknowledged || rec.DeliveryAttempts != 1 {
			t.Fatalf("accepted report=%+v err=%v", rec, err)
		}
	}
}
