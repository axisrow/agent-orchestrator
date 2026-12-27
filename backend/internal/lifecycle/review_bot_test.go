package lifecycle

import "testing"

func TestReviewBotNativeDeliveryScope(t *testing.T) {
	m := &Manager{}
	const url = "https://github.com/axisrow/agent-orchestrator/pull/42"
	if m.nativeBotReview(url, "test-app[bot]", true) {
		t.Fatal("enabled by default")
	}
	m.SetIndependentReviewBot("axisrow/agent-orchestrator", "test-app")
	if !m.nativeBotReview(url, "TEST-app[bot]", true) || !m.nativeBotReview(url, "test-app", true) || m.nativeBotReview(url, "test-app", false) || m.nativeBotReview(url, "other-bot", true) || m.nativeBotReview("https://github.com/OrchestratorInc/agent-orchestrator/pull/42", "test-app", true) {
		t.Fatal("wrong delivery route")
	}
}
