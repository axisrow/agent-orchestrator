package controllers

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// The session read carries the failure record on the wire (fork issue #496),
// so a client can tell a rate limit from a used-up window and a plan without
// the model — and reads no record at all without a failure.
func TestSessionViewCarriesTurnFailure(t *testing.T) {
	t.Parallel()
	reset := time.Date(2026, 12, 25, 7, 0, 0, 0, time.UTC)
	rec := domain.Session{}
	rec.Metadata.TurnFailure = &domain.TurnFailure{
		At: reset.Add(-2 * time.Hour), Source: domain.TurnFailureSourceHook, Status: domain.TurnDiagIdentified,
		Class: "api_error", Code: 429, Reason: domain.TurnRefusalUsageLimit, ProviderCode: 1308, ResetAt: &reset,
	}
	encoded, err := json.Marshal(sessionView(nil, rec))
	if err != nil {
		t.Fatal(err)
	}
	var view map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &view); err != nil {
		t.Fatal(err)
	}
	const want = `{"at":"2026-12-25T05:00:00Z","source":"hook","class":"api_error","code":429,"status":"identified","reason":"usage_limit","providerCode":1308,"resetAt":"2026-12-25T07:00:00Z"}`
	if string(view["turnFailure"]) != want {
		t.Fatalf("turnFailure = %s, want %s", view["turnFailure"], want)
	}
	if encoded, err = json.Marshal(sessionView(nil, domain.Session{})); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), `"turnFailure"`) {
		t.Fatalf("a session without a failure carries a record: %s", encoded)
	}
}

// The hook endpoint folds a StopFailure delivery into the sanitized failure
// fact (fork issue #498): an idle stop-failure records one, a refused turn
// waiting for the user records its structured cause (fork issue #496), and
// the wire fields are safe by construction.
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

	t.Run("known limit keeps waiting_input and records its cause", func(t *testing.T) {
		t.Parallel()
		fact := turnFailureFromRequest(domain.ActivityWaitingInput, SetActivityRequest{
			Event: "stop-failure", ErrorClass: "rate_limit", ErrorStatus: 429,
		})
		if fact == nil || fact.Reason != domain.TurnRefusalRateLimit || fact.Code != 429 {
			t.Fatalf("fact = %+v, want the rate-limit cause on a waiting turn", fact)
		}
	})

	t.Run("refused turn keeps code, reason and a valid reset", func(t *testing.T) {
		t.Parallel()
		reset := observedAt.Add(2 * time.Hour)
		fact := turnFailureFromRequest(domain.ActivityWaitingInput, SetActivityRequest{
			Event: "stop-failure", ObservedAt: observedAt, ErrorClass: "api_error", ErrorStatus: 429,
			ErrorReason: "usage_limit", ErrorProviderCode: 1308, ErrorResetAt: &reset,
		})
		if fact == nil || fact.Reason != domain.TurnRefusalUsageLimit || fact.ProviderCode != 1308 ||
			fact.ResetAt == nil || !fact.ResetAt.Equal(reset) {
			t.Fatalf("fact = %+v, want the usage-window cause with its reset", fact)
		}
	})

	t.Run("unrecognized 429 is named unknown", func(t *testing.T) {
		t.Parallel()
		fact := turnFailureFromRequest(domain.ActivityWaitingInput, SetActivityRequest{
			Event: "stop-failure", ErrorClass: "api_error", ErrorStatus: 429,
		})
		if fact == nil || fact.Reason != domain.TurnRefusalUnknown {
			t.Fatalf("fact = %+v, want an unrecognized 429 named unknown", fact)
		}
	})

	t.Run("a reset that already passed is dropped", func(t *testing.T) {
		t.Parallel()
		past := observedAt.Add(-time.Hour)
		fact := turnFailureFromRequest(domain.ActivityWaitingInput, SetActivityRequest{
			Event: "stop-failure", ObservedAt: observedAt, ErrorStatus: 429,
			ErrorReason: "usage_limit", ErrorProviderCode: 1308, ErrorResetAt: &past,
		})
		if fact == nil || fact.ResetAt != nil {
			t.Fatalf("fact = %+v, want no reset time behind the failure", fact)
		}
	})

	t.Run("waiting turn that is no refusal records nothing", func(t *testing.T) {
		t.Parallel()
		if fact := turnFailureFromRequest(domain.ActivityWaitingInput, SetActivityRequest{
			Event: "stop-failure", ErrorClass: "api_error",
		}); fact != nil {
			t.Fatalf("a waiting turn without a refusal recorded a fact: %+v", fact)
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
			ErrorReason: "prose from a caller", ErrorProviderCode: 123456,
		})
		if fact == nil || fact.Class != "" || fact.Code != 0 || fact.Reason != "" || fact.ProviderCode != 0 {
			t.Fatalf("fact = %+v, want prose and out-of-range codes dropped", fact)
		}
	})
}

func TestNetworkFailureProjection(t *testing.T) {
	at := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	f := turnFailureFromRequest(domain.ActivityIdle, SetActivityRequest{ObservedAt: at, Event: "stop-failure", ErrorClass: "enotfound"})
	if f == nil || f.Class != "enotfound" || f.Code != 0 || f.Reason != "" {
		t.Fatalf("unexpected refusal: %+v", f)
	}
	next := at.Add(3 * time.Second)
	f.NetworkState = "Waiting for Network"
	f.NextCheckAt = &next
	r := domain.Session{Status: domain.StatusMergeable}
	r.Metadata.TurnFailure = f
	b, err := json.Marshal(sessionView(nil, r))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"status":"mergeable"`, `"networkState":"Waiting for Network"`, `"nextCheckAt":"2026-12-26T10:00:03Z"`} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("missing %s in %s", want, b)
		}
	}
}
