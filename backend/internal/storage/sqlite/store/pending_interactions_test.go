package store_test

import (
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

func TestSessionsAwaitingUserTracksPendingApprovalQuestionAndRollback(t *testing.T) {
	ctx := t.Context()
	s, session, conversation := seededChatConversation(t)
	assertAwaiting := func(want bool) {
		t.Helper()
		got, err := s.ListSessionsAwaitingUser(ctx, []domain.SessionID{session.ID, "unknown"})
		if err != nil || got[session.ID] != want || got["unknown"] {
			t.Fatalf("awaiting = %v, %v, want %v", got, err, want)
		}
	}
	assertAwaiting(false)
	appendBranchPrompt(t, s, session, conversation, "generation-root", "a", "ask me")
	if err := s.BindTurnToProvider(ctx, "turn-a", "provider-turn-a", testNow); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []domain.ActivityKind{domain.ActivityKindApproval, domain.ActivityKindUserInput} {
		id := string(kind)
		if err := s.UpsertActivity(ctx, conversation.ID, "provider-turn-a", domain.ConversationActivity{
			ID: id, Kind: kind, Status: domain.ActivityStatusPending, Summary: "question", Detail: []byte(`{}`), RequestID: id, ProviderItemID: id,
		}, testNow); err != nil {
			t.Fatal(err)
		}
	}
	assertAwaiting(true)
	seq, err := s.LatestSeq(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ResolveApproval(ctx, conversation.ID, string(domain.ActivityKindApproval), `{}`, testNow); err != nil {
		t.Fatal(err)
	}
	assertAwaiting(true) // another question is still open
	assertPendingSessionCDC(t, s, session.ID, seq)
	seq, err = s.LatestSeq(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RollbackTurns(ctx, conversation.ID, "turn-a", testNow); err != nil {
		t.Fatal(err)
	}
	assertAwaiting(false)
	assertPendingSessionCDC(t, s, session.ID, seq)
	if got, err := s.ListSessionsAwaitingUser(ctx, nil); err != nil || len(got) != 0 {
		t.Fatalf("empty: %v %v", got, err)
	}
}

func TestSessionsAwaitingUserUsesCurrentConversation(t *testing.T) {
	ctx := t.Context()
	s, session, conversation := seededChatConversation(t)
	if err := s.UpsertActivity(ctx, conversation.ID, "", domain.ConversationActivity{ID: "old", Kind: domain.ActivityKindUserInput, Status: domain.ActivityStatusPending, Detail: []byte(`{}`), RequestID: "old", ProviderItemID: "old"}, testNow); err != nil {
		t.Fatal(err)
	}
	project, err := s.CreateConversation(ctx, "project-live", domain.ConversationScopeProject, session.ProjectID, session.ID, testNow)
	if err != nil {
		t.Fatal(err)
	}
	picked, err := s.ConversationForSession(ctx, session.ID)
	if err != nil || picked.ID != project.ID {
		t.Fatalf("current = %s, %v, want %s", picked.ID, err, project.ID)
	}
	if got, err := s.ListSessionsAwaitingUser(ctx, []domain.SessionID{session.ID}); err != nil || got[session.ID] {
		t.Fatalf("stale conversation: %v %v", got, err)
	}
	if err := s.UpsertActivity(ctx, project.ID, "", domain.ConversationActivity{ID: "current", Kind: domain.ActivityKindUserInput, Status: domain.ActivityStatusPending, Detail: []byte(`{}`), RequestID: "current", ProviderItemID: "current"}, testNow); err != nil {
		t.Fatal(err)
	}
	if got, err := s.ListSessionsAwaitingUser(ctx, []domain.SessionID{session.ID}); err != nil || !got[session.ID] {
		t.Fatalf("current question: %v %v", got, err)
	}
	if err := s.ResolveApproval(ctx, project.ID, "current", `{}`, testNow); err != nil {
		t.Fatal(err)
	}
	if got, err := s.ListSessionsAwaitingUser(ctx, []domain.SessionID{session.ID}); err != nil || got[session.ID] {
		t.Fatalf("resolved question: %v %v", got, err)
	}
}

func assertPendingSessionCDC(t *testing.T, s *sqlite.Store, id domain.SessionID, after int64) {
	t.Helper()
	events, err := s.EventsAfter(t.Context(), after, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.SessionID == string(id) && !strings.Contains(string(event.Payload), "conversationId") {
			return
		}
	}
	t.Fatal("no session-level CDC event after change to pending interaction")
}

func TestSessionsAwaitingUserIgnoresInactiveBranch(t *testing.T) {
	ctx := t.Context()
	s, session, conversation := seededChatConversation(t)
	seedBranchTurns(t, s, session, conversation)
	if err := s.BindTurnToProvider(ctx, "turn-2", "provider-turn-2", testNow); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertActivity(ctx, conversation.ID, "provider-turn-2", domain.ConversationActivity{ID: "old-branch-input", Kind: domain.ActivityKindUserInput, Status: domain.ActivityStatusPending, Detail: []byte(`{}`), RequestID: "old-branch-input", ProviderItemID: "old-branch-input"}, testNow); err != nil {
		t.Fatal(err)
	}
	if got, err := s.ListSessionsAwaitingUser(ctx, []domain.SessionID{session.ID}); err != nil || !got[session.ID] {
		t.Fatalf("root pending: %v %v", got, err)
	}
	branch := domain.ConversationBranch{ID: "branch-child", ConversationID: conversation.ID, ProviderConversationID: "thread-child", ParentBranchID: conversation.ActiveBranchID, ForkAfterTurnID: "turn-1", ReplacedTurnID: "turn-2", ForkAfterSequence: 2}
	if err := s.CreateConversationBranch(ctx, branch, testNow); err != nil {
		t.Fatal(err)
	}
	if err := s.ActivateConversationBranch(ctx, session.ID, conversation.ID, branch.ID, "thread-child", "generation-child", testNow); err != nil {
		t.Fatal(err)
	}
	if got, err := s.ListSessionsAwaitingUser(ctx, []domain.SessionID{session.ID}); err != nil || got[session.ID] {
		t.Fatalf("inactive pending: %v %v", got, err)
	}
}
