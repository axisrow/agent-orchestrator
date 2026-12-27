package agentaccounts

import (
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

func TestReviewBotNoKeyLoginOrImplicitAccount(t *testing.T) {
	home := t.TempDir()
	cli := &fakeClaude{signedInAs: map[string]string{home: "fixture@example.test"}, apiKey: map[string]bool{home: true}}
	store := &memStore{defaults: map[domain.AgentAccountProvider]string{}, bindings: map[domain.SessionID]string{}}
	svc := New(store, []ports.AgentAccountProviderCLI{cli}, t.TempDir(), fakeTerminals{}, nil)
	provider := domain.AgentAccountProviderClaude
	id := domain.DeviceAgentAccountID(provider)
	if _, _, err := svc.ReviewSubscription(t.Context(), id, provider, home); err == nil {
		t.Fatal("API key accepted")
	}
	cli.apiKey = nil
	if _, _, err := svc.ReviewSubscription(t.Context(), "removed", provider, home); err == nil {
		t.Fatal("fell back to device")
	}
	if h, _, err := svc.ReviewSubscription(t.Context(), id, provider, home); err != nil || h != home {
		t.Fatal(h, err)
	}
	if len(store.bindings)+len(store.defaults) != 0 {
		t.Fatal("mutated accounts")
	}
}
