package controllers

import (
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// The hook endpoint folds a StopFailure delivery into the sanitized failure
// fact (fork issue #498): only an idle stop-failure records one, and the two
// wire fields are safe by construction.
func TestTurnFailureFromRequest(t *testing.T) {
	t.Parallel()
	observedAt := time.Unix(1000, 0).UTC()

	t.Run("unseen 429 keeps its parsed code", func(t *testing.T) {
		t.Parallel()
		fact := turnFailureFromRequest(domain.ActivityIdle, SetActivityRequest{
			Event: "stop-failure", ObservedAt: observedAt, ErrorClass: "api_error", ErrorStatus: 429,
		})
		if fact == nil {
			t.Fatal("an idle stop-failure recorded no fact")
		}
		if fact.Source != domain.TurnFailureSourceHook || fact.Class != "api_error" || fact.Code != 429 || !fact.At.Equal(observedAt) {
			t.Fatalf("fact = %+v", fact)
		}
	})

	t.Run("cause-less delivery still records the fact", func(t *testing.T) {
		t.Parallel()
		fact := turnFailureFromRequest(domain.ActivityIdle, SetActivityRequest{Event: "stop-failure", ObservedAt: observedAt})
		if fact == nil || fact.Class != "" || fact.Code != 0 {
			t.Fatalf("fact = %+v, want a bare hook fact", fact)
		}
	})

	t.Run("known limit keeps waiting_input semantics and records nothing", func(t *testing.T) {
		t.Parallel()
		if fact := turnFailureFromRequest(domain.ActivityWaitingInput, SetActivityRequest{
			Event: "stop-failure", ErrorClass: "rate_limit", ErrorStatus: 429,
		}); fact != nil {
			t.Fatalf("a known-limit delivery recorded a fact: %+v", fact)
		}
	})

	t.Run("other events record nothing", func(t *testing.T) {
		t.Parallel()
		if fact := turnFailureFromRequest(domain.ActivityIdle, SetActivityRequest{Event: "stop", ErrorStatus: 429}); fact != nil {
			t.Fatalf("a clean stop recorded a fact: %+v", fact)
		}
	})

	t.Run("unsafe values are dropped", func(t *testing.T) {
		t.Parallel()
		fact := turnFailureFromRequest(domain.ActivityIdle, SetActivityRequest{
			Event: "stop-failure", ObservedAt: observedAt,
			ErrorClass: "upstream said: oops with ids req_91af", ErrorStatus: 12345,
		})
		if fact == nil || fact.Class != "" || fact.Code != 0 {
			t.Fatalf("fact = %+v, want prose and out-of-range codes dropped", fact)
		}
	})
}
