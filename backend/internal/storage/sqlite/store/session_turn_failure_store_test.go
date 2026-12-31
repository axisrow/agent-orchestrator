package store_test

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func TestListTurnFailureCandidatesFiltersInSQL(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	seedProject(t, s, "mer")
	lastAt := time.Now().UTC().Add(-time.Minute).Truncate(time.Millisecond)
	var want []domain.SessionID
	for i, change := range []func(*domain.SessionRecord){
		func(*domain.SessionRecord) {},
		func(r *domain.SessionRecord) { r.Activity.State = domain.ActivityWaitingInput },
		// Esc at a permission prompt ends the turn without a hook.
		func(r *domain.SessionRecord) { r.Activity.State = domain.ActivityBlocked },
		func(r *domain.SessionRecord) { r.Harness = domain.HarnessClaudeCode },
		func(r *domain.SessionRecord) { r.Mode = domain.SessionModeChat },
		func(r *domain.SessionRecord) { r.IsTerminated = true },
		func(r *domain.SessionRecord) { r.Activity.State = domain.ActivityIdle },
		func(r *domain.SessionRecord) { r.Metadata.NativeTranscriptPath = "" },
	} {
		rec := sampleRecord("mer")
		rec.Harness, rec.Mode = domain.HarnessCodex, domain.SessionModeTUI
		rec.Activity = domain.Activity{State: domain.ActivityActive, LastActivityAt: lastAt}
		rec.Metadata.RuntimeLaunchID = "launch-1"
		rec.Metadata.NativeTranscriptPath = "/rollouts/rollout-1.jsonl"
		rec.Metadata.LatestUserPromptAt = lastAt.Add(time.Second)
		change(&rec)
		created, err := s.CreateSession(ctx, rec)
		if err != nil {
			t.Fatal(err)
		}
		if i < 3 {
			want = append(want, created.ID)
		}
	}
	slices.Sort(want)
	got, err := s.ListTurnFailureCandidates(ctx, domain.HarnessCodex)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]domain.SessionID, 0, len(got))
	for _, candidate := range got {
		ids = append(ids, candidate.ID)
	}
	if !slices.Equal(ids, want) {
		t.Fatalf("candidates = %v, want %v", ids, want)
	}
	current, ok, err := s.GetSession(ctx, got[0].ID)
	if err != nil || !ok {
		t.Fatalf("get session = %v, %v", ok, err)
	}
	if first := got[0]; first.Harness != domain.HarnessCodex || first.Activity.State != current.Activity.State ||
		!first.Activity.LastActivityAt.Equal(lastAt) || !first.LatestUserPromptAt.Equal(lastAt.Add(time.Second)) ||
		first.Revision != current.Revision ||
		first.RuntimeLaunchID != "launch-1" || first.NativeTranscriptPath != "/rollouts/rollout-1.jsonl" {
		t.Fatalf("candidate = %+v, session = %+v", first, current)
	}
	if got, err := s.ListTurnFailureCandidates(ctx, domain.HarnessClaudeCode); err != nil || len(got) != 1 {
		t.Fatalf("claude candidates = %v, %v; want the one claude session", got, err)
	}
}

// A refused turn's cause survives the store round trip (fork issue #496): the
// activity projection persists it inside the hook-fact blob, every read
// hydrates the failure record from it, and a projection without the record
// clears it.
func TestTurnFailureCauseSurvivesStoreRoundTrip(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	seedProject(t, s, "mer")
	rec := sampleRecord("mer")
	rec.Harness, rec.Mode = domain.HarnessClaudeCode, domain.SessionModeTUI
	rec.Activity = domain.Activity{State: domain.ActivityActive, LastActivityAt: time.Now().UTC().Truncate(time.Millisecond)}
	created, err := s.CreateSession(ctx, rec)
	if err != nil {
		t.Fatal(err)
	}
	failedAt := time.Now().UTC().Add(time.Second).Truncate(time.Millisecond)
	reset := failedAt.Add(2 * time.Hour)
	created.Activity.State = domain.ActivityWaitingInput
	created.Activity.LastActivityAt = failedAt
	created.UpdatedAt = failedAt
	created.Metadata.TurnFailure = &domain.TurnFailure{
		At: failedAt, Source: domain.TurnFailureSourceHook, Status: domain.TurnDiagIdentified,
		Class: "api_error", Code: 429, Reason: domain.TurnRefusalUsageLimit, ProviderCode: 1308, ResetAt: &reset,
	}
	created.Metadata.ClaudeActivityFacts = hookFactsWithTurnFailure(t, created.Metadata.TurnFailure)
	if applied, err := s.UpdateSessionFromActivitySignal(ctx, created, created.Revision); err != nil || !applied {
		t.Fatalf("project the refused turn: applied=%v err=%v", applied, err)
	}

	got, ok, err := s.GetSession(ctx, created.ID)
	if err != nil || !ok {
		t.Fatalf("GetSession: ok=%v err=%v", ok, err)
	}
	fact := got.Metadata.TurnFailure
	if fact == nil || fact.Reason != domain.TurnRefusalUsageLimit || fact.ProviderCode != 1308 || fact.Code != 429 ||
		!fact.At.Equal(failedAt) || fact.ResetAt == nil || !fact.ResetAt.Equal(reset) {
		t.Fatalf("failure record after the round trip = %+v, want the usage-window cause with its reset", fact)
	}

	created.Revision, created.Metadata.TurnFailure = got.Revision, nil
	created.Metadata.ClaudeActivityFacts = hookFactsWithTurnFailure(t, nil)
	if applied, err := s.UpdateSessionFromActivitySignal(ctx, created, created.Revision); err != nil || !applied {
		t.Fatalf("project the cleared turn: applied=%v err=%v", applied, err)
	}
	if got, _, err := s.GetSession(ctx, created.ID); err != nil || got.Metadata.TurnFailure != nil {
		t.Fatalf("failure record after clearing = %+v %v, want none", got.Metadata.TurnFailure, err)
	}
}

// hookFactsWithTurnFailure builds the blob the way lifecycle stores it: the
// failure record under its own key, next to the hook facts.
func hookFactsWithTurnFailure(t *testing.T, failure *domain.TurnFailure) string {
	t.Helper()
	facts := map[string]any{"launchId": "launch-1", "parentAt": 1}
	if failure != nil {
		facts["turnFailure"] = failure
	}
	encoded, err := json.Marshal(facts)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}
