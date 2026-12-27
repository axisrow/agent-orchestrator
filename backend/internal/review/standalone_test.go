package review

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/pkg/agentcreds"
)

func TestStandaloneReviewerUsesNativePreflightAndGate(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	rt := &fakeRuntime{directHost: map[string]bool{"review-worker": true}}
	reviewer := &fakeReviewerForPreflight{Argv: []string{executable}}
	resolver := fakeReviewerResolver{reviewer: reviewer, ok: true}
	job := domain.StandaloneReview{
		Run:      domain.ReviewRun{ID: uuid.NewString(), Harness: domain.ReviewerClaudeCode},
		LaunchID: uuid.NewString(),
	}
	engine := New(Deps{Launcher: NewLauncher(resolver, rt, dir, WithAgentAuth(fakeAgentAuthResolver{status: ports.AgentAuthStatusUnauthorized, ok: true}))})
	launch, err := engine.RunStandalone(t.Context(), dir, job, "+fixture", nil, nil)
	if !errors.Is(err, ports.ErrChatAuthRequired) || !strings.Contains(err.Error(), "sign in") {
		t.Fatalf("missing sign-in guidance: %v", err)
	}
	if err := engine.StopStandalone(t.Context(), dir, job.LaunchID, &launch); err != nil {
		t.Fatal(err)
	}
	engine.harnessUse = harnessGateFunc(func(domain.AgentHarness) (func(), error) { return nil, errors.New("updating") })
	if _, err := engine.RunStandalone(t.Context(), dir, job, "+fixture", nil, nil); !errors.Is(err, ErrHarnessInstallActive) {
		t.Fatalf("installer gate: %v", err)
	}
	if rt.created || len(rt.destroyedHandles) != 0 {
		t.Fatal("failed preflight touched a runtime")
	}
}

func TestStandaloneReviewerAttemptIsolation(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	rt := &fakeRuntime{directHost: map[string]bool{"review-worker": true}}
	resolver := fakeReviewerResolver{reviewer: &fakeReviewerForPreflight{Argv: []string{executable}}, ok: true}
	engine := New(Deps{Launcher: NewLauncher(resolver, rt, dir),
		ProviderEntries: func(context.Context) []agentcreds.GatewayEntry {
			return []agentcreds.GatewayEntry{{Scope: agentcreds.GatewayScopeProject, Token: "project-only"}}
		},
	})
	ctx := t.Context()
	done := make(chan struct{})
	close(done)
	job := domain.StandaloneReview{Run: domain.ReviewRun{ID: uuid.NewString(), Harness: domain.ReviewerClaudeCode}}
	first, second := uuid.NewString(), uuid.NewString()
	start := func(id string) LaunchResult {
		t.Helper()
		job.LaunchID = id
		launch, err := engine.RunStandalone(ctx, dir, job, "+fixture", func(handle string) error {
			if handle != runtimeHandlePrefix+standaloneHandle(id) {
				t.Errorf("wrong handle %q", handle)
			}
			return nil
		}, done)
		if err != nil {
			t.Fatal(err)
		}
		if env := rt.createCfg.Env; env["ANTHROPIC_AUTH_TOKEN"] != "" || env["AO_REVIEW_STANDALONE_RUN_ID"] != job.Run.ID || env["AO_RUNTIME_LAUNCH_ID"] != id {
			t.Fatal("wrong identity or provider")
		}
		return launch
	}
	old, current := start(first), start(second)
	if old.HandleID == current.HandleID || len(rt.destroyedHandles) != 0 {
		t.Fatal("replaced a live pane")
	}
	if err := engine.StopStandalone(ctx, dir, first, &current); err == nil {
		t.Fatal("accepted another launch's handle")
	}
	if err := engine.StopStandalone(ctx, dir, first, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "standalone-reviews", first)); !os.IsNotExist(err) {
		t.Fatal("stale prompts survived recovery")
	}
	if !rt.directHost["review-worker"] || !rt.directHost[standaloneHandle(second)] || rt.directHost[standaloneHandle(first)] {
		t.Fatal("recovery touched wrong pane")
	}
	if err := engine.StopStandalone(ctx, dir, second, &current); err != nil {
		t.Fatal(err)
	}
	if len(rt.directHost) != 1 || !rt.directHost["review-worker"] {
		t.Fatal("worker reviewer was disturbed")
	}
}
