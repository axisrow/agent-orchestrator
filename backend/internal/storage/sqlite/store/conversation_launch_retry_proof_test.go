package store_test

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

// Retry release needs positive, durable evidence, not merely a live process,
// a settled history row, or an account observation.
func TestHasVerifiedLaunchRetryTurn(t *testing.T) {
	for _, scenario := range []string{
		"verified", "pending", "failed", "interrupted", "recovered",
		"auth-challenge", "wrong-generation", "stale-generation", "started-before",
		"child-thread", "history-only", "blank-generation", "zero-cutoff",
		"started-at-cutoff", "completed-with-error", "wrong-session", "reviewer",
	} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			s, err := sqlitetest.Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			seedProject(t, s, "proof")
			record := sampleRecord("proof")
			record.Mode = domain.SessionModeChat
			session, err := s.CreateSession(ctx, record)
			if err != nil {
				t.Fatal(err)
			}
			var conv domain.ConversationRecord
			if scenario == "reviewer" {
				review := domain.Review{ID: "review", SessionID: session.ID, ProjectID: session.ProjectID, Harness: domain.ReviewerCodex, CreatedAt: histClock, UpdatedAt: histClock}
				if err := s.UpsertReview(ctx, review); err != nil {
					t.Fatal(err)
				}
				conv, err = s.CreateReviewConversation(ctx, "retry-proof", review.ID, session.ProjectID, session.ID, histClock)
				if err != nil {
					t.Fatal(err)
				}
				if ok, err := s.ClaimReviewChatController(ctx, review.ID, "provider", "gen-1", histClock); err != nil || !ok {
					t.Fatalf("claim reviewer: %v %v", ok, err)
				}
			} else {
				conv, err = s.CreateConversation(ctx, "retry-proof", domain.ConversationScopeSession, "proof", session.ID, histClock)
				if err != nil {
					t.Fatal(err)
				}
			}
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			check(s.ClaimChatControllerGeneration(ctx, session.ID, "gen-1"))
			cutoff := histClock.Add(time.Second)
			account := domain.ConversationAccount{AuthenticationState: "required", ReauthRequiredAt: &cutoff, AuthFailureID: "failure"}
			check(s.RecordAccount(ctx, conv.ID, account, cutoff))
			start := cutoff.Add(time.Second)
			switch scenario {
			case "started-before":
				start = histClock
			case "started-at-cutoff":
				start = cutoff
			}
			if scenario == "reviewer" {
				check(s.AdoptReviewProviderTurn(ctx, conv.ID, session.ID, "review", "gen-1", "turn", "provider-turn", start))
			} else {
				check(s.AdoptProviderTurn(ctx, conv.ID, session.ID, "gen-1", "turn", "provider-turn", start))
			}
			completed := start.Add(3 * time.Second)
			state := domain.TurnStateCompleted
			switch scenario {
			case "failed":
				state = domain.TurnStateFailed
			case "interrupted":
				state = domain.TurnStateInterrupted
			case "recovered":
				state = domain.TurnStateRecovered
			case "pending", "auth-challenge":
				state = domain.TurnStateRunning
			}
			method := "turn.completed"
			payload := fmt.Sprintf(`{"providerTurnId":"provider-turn","turnState":%q}`, state)
			switch scenario {
			case "child-thread":
				payload = `{"providerTurnId":"provider-turn","turnState":"completed","providerConversationId":"child"}`
			case "completed-with-error":
				payload = `{"providerTurnId":"provider-turn","turnState":"completed","error":"unauthorized"}`
			case "auth-challenge":
				method = "auth.reauth_required"
				payload = `{"providerTurnId":"provider-turn","error":"login required"}`
			}
			settle := func(txCtx context.Context) error {
				if !state.Terminal() {
					return nil
				}
				return s.SettleTurn(txCtx, conv.ID, "provider-turn", state, "", completed)
			}
			switch scenario {
			case "reviewer":
				_, err = s.ProjectReviewProviderEvent(ctx, conv.ID, session.ID, "review", "gen-1", "completion", method, payload, completed, settle)
				check(err)
			case "history-only":
				check(settle(ctx))
			case "pending":
			default:
				_, err = s.ProjectProviderEvent(ctx, conv.ID, session.ID, "gen-1", "completion", method, payload, completed, settle)
				check(err)
			}
			generation := "gen-1"
			switch scenario {
			case "wrong-generation":
				generation = "gen-2"
			case "stale-generation":
				check(s.ClaimChatControllerGeneration(ctx, session.ID, "gen-2"))
			case "blank-generation":
				generation = ""
			case "zero-cutoff":
				cutoff = time.Time{}
			}
			check(s.Close())
			s, err = sqlite.OpenPreMigrated(dir)
			check(err)
			before, err := s.ConversationAccount(ctx, conv.ID)
			check(err)
			sessionID := session.ID
			if scenario == "wrong-session" {
				sessionID = "unrelated"
			}
			verified, err := s.HasVerifiedLaunchRetryTurn(ctx, conv.ID, sessionID, generation, cutoff)
			check(err)
			if want := scenario == "verified"; verified != want {
				t.Fatalf("verified=%v want=%v", verified, want)
			}
			after, err := s.ConversationAccount(ctx, conv.ID)
			check(err)
			if !reflect.DeepEqual(before, after) {
				t.Fatalf("evidence read changed account: %+v -> %+v", before, after)
			}
		})
	}
}
