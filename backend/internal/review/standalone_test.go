package review

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/aoagents/agent-orchestrator/backend/internal/agentlaunch"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/pkg/agentcreds"
)

func TestStandaloneSandboxFailsClosed(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	rt := &fakeRuntime{}
	resolver := fakeReviewerResolver{reviewer: &fakeReviewerForPreflight{Argv: []string{executable}}, ok: true}
	dir := t.TempDir()
	engine := New(Deps{Launcher: NewLauncher(resolver, rt, dir)})
	job := domain.StandaloneReview{Run: domain.ReviewRun{ID: uuid.NewString(), Harness: domain.ReviewerClaudeCode}, LaunchID: uuid.NewString()}
	for _, mode := range []string{"", "unsupported"} {
		t.Setenv(agentlaunch.StandaloneSandboxEnv, mode)
		if err := engine.PreflightStandalone(t.Context(), dir); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "AO_STANDALONE_REVIEW_SANDBOX=bwrap") {
			t.Fatalf("mode %q admission error = %v", mode, err)
		}
		if _, err := engine.RunStandalone(t.Context(), dir, job, "diff", nil, nil); !errors.Is(err, ErrInvalid) || rt.created {
			t.Fatalf("unsafe fallback, mode=%q, created=%t, err=%v", mode, rt.created, err)
		}
	}
}

func TestStandaloneSandboxUsesOnlyPairedNativeCredentials(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CODE_EFFORT_LEVEL", "")
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	t.Setenv("ANTHROPIC_BASE_URL", agentlaunch.StandaloneGateway)
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "ambient-fixture")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "excluded-fixture")
	ctx := t.Context()
	for _, gateway := range []map[string]string{
		{"ANTHROPIC_BASE_URL": agentlaunch.StandaloneGateway},
		{"ANTHROPIC_AUTH_TOKEN": "other-fixture"},
		{"ANTHROPIC_BASE_URL": "https://api.z.ai.example.invalid/api/anthropic", "ANTHROPIC_AUTH_TOKEN": "other-fixture"},
	} {
		if _, err := confinedClaudeEnv(ctx, gateway, dir); !errors.Is(err, ports.ErrChatAuthRequired) || strings.Contains(err.Error(), "fixture") {
			t.Fatal("missing, unrelated or unsafe gateway did not return safe sign-in guidance")
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"env":{"ANTHROPIC_BASE_URL":"https://api.z.ai/api/anthropic"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := confinedClaudeEnv(ctx, nil, dir); !errors.Is(err, ports.ErrChatAuthRequired) {
		t.Fatal("partial user configuration borrowed ambient credentials")
	}
	env, err := confinedClaudeEnv(ctx, map[string]string{
		"ANTHROPIC_BASE_URL": agentlaunch.StandaloneGateway + "/", "ANTHROPIC_AUTH_TOKEN": "app-fixture",
		"ANTHROPIC_MODEL": "test-model", "GH_TOKEN": "excluded-fixture",
	}, dir)
	if err != nil || len(env) != 4 || env["ANTHROPIC_AUTH_TOKEN"] != "app-fixture" || env["ANTHROPIC_MODEL"] != "test-model" ||
		env["CLAUDE_CONFIG_DIR"] != filepath.Join(dir, "trust") || env["ANTHROPIC_BASE_URL"] != agentlaunch.StandaloneGateway {
		t.Fatal("wrong credential scope")
	}
}

func TestStandaloneSandboxRecheckedOnLaunch(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir, rt := t.TempDir(), &fakeRuntime{}
	resolver := fakeReviewerResolver{reviewer: &fakeReviewerForPreflight{Argv: []string{executable}}, ok: true}
	probe := mockStandaloneHost(t)
	unavailable := errors.New("sandbox unavailable")
	checks := 0
	engine := New(Deps{
		Launcher: NewLauncher(resolver, rt, dir),
		CheckStandaloneSandbox: func(ctx context.Context, mode string) error {
			checks++
			if checks > 1 {
				return unavailable
			}
			return probe(ctx, mode)
		},
	})
	if err := engine.PreflightStandalone(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	job := domain.StandaloneReview{Run: domain.ReviewRun{ID: uuid.NewString(), Harness: domain.ReviewerClaudeCode}, LaunchID: uuid.NewString()}
	if _, err := engine.RunStandalone(t.Context(), dir, job, "diff", nil, nil); !errors.Is(err, unavailable) || rt.created {
		t.Fatalf("lost isolation after admission, created=%t, err=%v", rt.created, err)
	}
}

func TestStandaloneSandboxEffort(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	t.Setenv("ANTHROPIC_BASE_URL", agentlaunch.StandaloneGateway)
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "native-fixture")
	t.Setenv("CLAUDE_CODE_EFFORT_LEVEL", "max")
	env, err := confinedClaudeEnv(t.Context(), nil, dir)
	if err != nil || env["CLAUDE_CODE_EFFORT_LEVEL"] != "max" {
		t.Fatal("explicit native effort was dropped")
	}
	t.Setenv("CLAUDE_CODE_EFFORT_LEVEL", "invalid-fixture")
	_, err = confinedClaudeEnv(t.Context(), nil, dir)
	if !errors.Is(err, ErrInvalid) || strings.Contains(err.Error(), "fixture") {
		t.Fatal("unexpected native effort must fail closed without echoing the value")
	}
}

func TestStandaloneSandboxProgressDoesNotRelayArbitraryText(t *testing.T) {
	dir := t.TempDir()
	if got := sandboxProgress(dir); got != "sandbox=unobserved" {
		t.Fatalf("missing progress = %q", got)
	}
	for input, want := range map[string]string{
		`{"Stage":"started","RelayDials":2,"RelayConnected":1}`: "sandbox=started relay_dials=2 relay_connected=1",
		`{"Stage":"exited","ExitCode":17,"Stderr":"private"}`:   "sandbox=exited exit_code=17 relay_dials=0 relay_connected=0",
		`{"Stage":"private"}`:                        "sandbox=unobserved",
		`{"Stage":"started","RelayDials":"private"}`: "sandbox=unobserved",
	} {
		if err := os.WriteFile(filepath.Join(dir, agentlaunch.StandaloneProgressFile), []byte(input), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := sandboxProgress(dir); got != want {
			t.Errorf("progress = %q, want %q", got, want)
		}
	}
}

type standaloneProbeRuntime struct {
	fakeRuntime
	probes int
}

func mockStandaloneHost(t *testing.T) func(context.Context, string) error {
	t.Helper()
	t.Setenv(agentlaunch.StandaloneSandboxEnv, "bwrap")
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("ANTHROPIC_BASE_URL", agentlaunch.StandaloneGateway)
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "native-fixture")
	return func(_ context.Context, mode string) error {
		if mode != "bwrap" {
			return errors.New("expected bwrap")
		}
		return nil
	}
}

func (r *standaloneProbeRuntime) HasSupervisedProcessRecord(context.Context, ports.RuntimeHandle) (bool, error) {
	r.probes++
	if r.probes == 1 {
		return false, ports.ErrRuntimeProbeInconclusive
	}
	return false, errors.Join(ports.ErrRuntimeUnavailable, errors.New("private socket details"))
}

func TestStandaloneReviewerPrivateServerExit(t *testing.T) {
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	rt := &standaloneProbeRuntime{}
	resolver := fakeReviewerResolver{reviewer: &fakeReviewerForPreflight{Argv: []string{binary}}, ok: true}
	engine := New(Deps{Launcher: NewLauncher(resolver, rt, dir), CheckStandaloneSandbox: mockStandaloneHost(t)})
	job := domain.StandaloneReview{Run: domain.ReviewRun{ID: uuid.NewString(), Harness: domain.ReviewerClaudeCode}, LaunchID: uuid.NewString()}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		_, err := engine.RunStandalone(ctx, dir, job, "diff", func(string) error { return nil }, nil)
		if rt.probes != 2 || err == nil || !strings.Contains(err.Error(), "exited before submitting") ||
			strings.Contains(err.Error(), "private socket details") {
			t.Fatalf("probes=%d, error=%v", rt.probes, err)
		}
	})
}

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
	engine := New(Deps{Launcher: NewLauncher(resolver, rt, dir, WithAgentAuth(fakeAgentAuthResolver{status: ports.AgentAuthStatusUnauthorized, ok: true})), CheckStandaloneSandbox: mockStandaloneHost(t)})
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
		CheckStandaloneSandbox: mockStandaloneHost(t),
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
		if env := rt.createCfg.Env; env["ANTHROPIC_AUTH_TOKEN"] != "native-fixture" || env["AO_REVIEW_STANDALONE_RUN_ID"] != job.Run.ID || env["AO_RUNTIME_LAUNCH_ID"] != id {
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

func TestReviewBotStandaloneRequiresSandbox(t *testing.T) {
	t.Setenv(agentlaunch.StandaloneSandboxEnv, "")
	job := domain.StandaloneReview{BotScope: "fixture", LaunchID: uuid.NewString()}
	job.Run.Harness = domain.ReviewerClaudeCode
	dir := t.TempDir()
	engine := New(Deps{Launcher: NewLauncher(fakeReviewerResolver{}, &fakeRuntime{}, dir)})
	_, err := engine.RunStandalone(t.Context(), dir, job, "diff", nil, nil)
	if !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	ordinary, _ := reviewTexts(LaunchSpec{RunID: "fixture", Standalone: &StandaloneTarget{}})
	prompt, _ := reviewTexts(LaunchSpec{RunID: "fixture", Standalone: &StandaloneTarget{Bot: true}})
	if strings.Contains(ordinary, `"coverage"`) || !strings.Contains(prompt, `"coverage":"complete"`) || !strings.Contains(prompt, "ao review submit --run fixture") || strings.Contains(prompt, "--session") {
		t.Fatal("scoped evidence submission required for AO Mate only")
	}
}
