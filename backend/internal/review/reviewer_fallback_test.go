package review

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// A worker whose agent is not itself a supported reviewer, with nothing
// selected on the session or its project, has no reviewer anyone chose: a
// trigger must refuse and say so instead of silently launching claude-code.
func TestTriggerRefusesWhenNoReviewerWasSelected(t *testing.T) {
	for _, source := range []domain.ReviewTriggerSource{domain.ReviewTriggerManual, domain.ReviewTriggerAgent} {
		t.Run(string(source), func(t *testing.T) {
			store := &fakeStore{}
			launcher := &fakeLauncher{handle: "review-mer-1"}
			worker := liveWorker()
			worker.Harness = domain.HarnessAgy
			eng := newEngineForTest(store, fakeSessions{rec: worker, ok: true}, prAt("sha1"), fakeProjects{}, launcher)

			_, err := triggerWithSource(context.Background(), eng, "mer-1", "", domain.AgentConfig{}, source)
			if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "no reviewer selected") || !strings.Contains(err.Error(), "agy") {
				t.Fatalf("err = %v, want ErrInvalid explaining that no reviewer was selected", err)
			}
			if launcher.spawned || len(store.runs) != 0 {
				t.Fatalf("refused trigger launched=%v runs=%d, want nothing started", launcher.spawned, len(store.runs))
			}
		})
	}
}

// An empty harness in the request still resolves the session's selected
// reviewer first, the same precedence the auto-review path uses.
func TestTriggerEmptyHarnessUsesTheSessionsSelectedReviewer(t *testing.T) {
	store := &fakeStore{}
	launcher := &fakeLauncher{handle: "review-mer-1"}
	worker := liveWorker()
	worker.Harness = domain.HarnessAgy
	worker.ReviewerHarness = domain.ReviewerCodex
	eng := newEngineForTest(store, fakeSessions{rec: worker, ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := triggerWithSource(context.Background(), eng, "mer-1", "", domain.AgentConfig{}, domain.ReviewTriggerAgent)
	if err != nil {
		t.Fatalf("trigger: %v", err)
	}
	if res.Run.Harness != domain.ReviewerCodex {
		t.Fatalf("launched %q, want the session-selected codex reviewer", res.Run.Harness)
	}
}

// A worker agent that maps to its own reviewer keeps that mapping when the
// trigger names no harness: the default stays the worker's own reviewer.
func TestTriggerEmptyHarnessKeepsTheWorkerAgentsOwnReviewer(t *testing.T) {
	store := &fakeStore{}
	launcher := &fakeLauncher{handle: "review-mer-1"}
	worker := liveWorker()
	worker.Harness = domain.HarnessCodex
	eng := newEngineForTest(store, fakeSessions{rec: worker, ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := trigger(context.Background(), eng, "mer-1", "", domain.AgentConfig{})
	if err != nil {
		t.Fatalf("trigger: %v", err)
	}
	if res.Run.Harness != domain.ReviewerCodex {
		t.Fatalf("launched %q, want the codex worker's own codex reviewer", res.Run.Harness)
	}
}

// A session-level reviewer config saved without a harness is still a choice:
// the reviewer menu persists model/effort with an empty harness, so the
// trigger launches the default reviewer with it instead of refusing.
func TestTriggerRunsDefaultReviewerWithSavedSessionConfig(t *testing.T) {
	store := &fakeStore{}
	launcher := &fakeLauncher{handle: "review-mer-1"}
	worker := liveWorker()
	worker.Harness = domain.HarnessAgy
	worker.ReviewerConfig = domain.AgentConfig{Model: "m1"}
	eng := newEngineForTest(store, fakeSessions{rec: worker, ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := trigger(context.Background(), eng, "mer-1", "", domain.AgentConfig{})
	if err != nil {
		t.Fatalf("trigger: %v", err)
	}
	if res.Run.Harness != domain.ReviewerClaudeCode || launcher.gotSpec.AgentConfig.Model != "m1" {
		t.Fatalf("launched %q model %q, want the default reviewer with the saved session config", res.Run.Harness, launcher.gotSpec.AgentConfig.Model)
	}
}
