package review

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/aoagents/agent-orchestrator/backend/internal/agentlaunch"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/pkg/agentcreds"
)

// StandaloneTarget carries the SCM comparison, never a worker checkout.
type StandaloneTarget struct {
	BaseSHA  string
	Diff     string
	Confined bool
}

func (spec LaunchSpec) handleID() string {
	if spec.Standalone != nil {
		return standaloneHandle(spec.LaunchID)
	}
	return reviewerHandleID(spec.WorkerID)
}

func standaloneHandle(launchID string) string {
	return domain.RuntimeHandleName("review-pr-" + launchID)
}

func standaloneWorkspace(dir, launchID string) (string, error) {
	id, err := uuid.Parse(launchID)
	if dir == "" || err != nil || id.String() != launchID {
		return "", errors.New("invalid standalone reviewer directory or launch id")
	}
	return filepath.Join(dir, "standalone-reviews", launchID), nil
}

// PreflightStandalone reports missing sign-in to the caller before queueing.
// The actual launch checks again because credentials can change while queued.
func (e *Engine) PreflightStandalone(ctx context.Context, dir string) error {
	release, err := e.beginHarnessUse(domain.ReviewerClaudeCode)
	if err != nil {
		return err
	}
	defer release()
	_, err = e.standalonePreflight(ctx, domain.ReviewerClaudeCode, filepath.Join(dir, "standalone-reviews"), os.Getenv(agentlaunch.StandaloneSandboxEnv))
	return err
}

func (e *Engine) standalonePreflight(ctx context.Context, harness domain.ReviewerHarness, workspace, sandbox string) (domain.AgentConfig, error) {
	var config domain.AgentConfig
	if e.launcher == nil {
		return config, errors.New("reviewer launcher unavailable")
	}
	err := e.launcher.Preflight(ctx, harness, workspace, domain.ReviewerInterfaceTUI)
	switch {
	case errors.Is(err, ports.ErrChatAuthRequired):
		return config, &ports.ReviewerAuthRequiredError{Guidance: "Please sign in to Claude Code in AO, then resubmit the PR URL."}
	case errors.Is(err, exec.ErrNotFound):
		return config, fmt.Errorf("%w: install Claude Code on the machine running AO, then resubmit the PR URL", ports.ErrAgentBinaryNotFound)
	case err != nil:
		return config, fmt.Errorf("reviewer preflight: %w", err)
	}
	config = e.reviewerProviderConfig(ctx, config, "", "")
	if sandbox != "" {
		if err := agentlaunch.CheckStandaloneSandbox(ctx, sandbox); err != nil {
			return domain.AgentConfig{}, fmt.Errorf("%w: %w", ErrInvalid, err)
		}
		config.Env, err = confinedClaudeEnv(ctx, config.Env, workspace)
	}
	return config, err
}

// Keep the URL and its native credential together. Never combine a partial
// app gateway or user settings entry with an unrelated ambient account.
func confinedClaudeEnv(ctx context.Context, env map[string]string, workspace string) (map[string]string, error) {
	if len(env) == 0 {
		settings := agentcreds.ResolveClaudeSettings(ctx, "", nil, agentcreds.ResolveOptions{
			ConfigDir: os.Getenv("CLAUDE_CONFIG_DIR"), Env: func(string) string { return "" },
		})
		env = settings.Env
		_, urlSet := env["ANTHROPIC_BASE_URL"]
		_, tokenSet := env["ANTHROPIC_AUTH_TOKEN"]
		if !urlSet && !tokenSet {
			env["ANTHROPIC_BASE_URL"] = os.Getenv("ANTHROPIC_BASE_URL")
			env["ANTHROPIC_AUTH_TOKEN"] = os.Getenv("ANTHROPIC_AUTH_TOKEN")
		}
		env["ANTHROPIC_MODEL"] = settings.Model
		if settings.Model == "" {
			env["ANTHROPIC_MODEL"] = os.Getenv("ANTHROPIC_MODEL")
		}
	}
	if strings.TrimSuffix(env["ANTHROPIC_BASE_URL"], "/") != agentlaunch.StandaloneGateway || strings.TrimSpace(env["ANTHROPIC_AUTH_TOKEN"]) == "" {
		return nil, &ports.ReviewerAuthRequiredError{Guidance: "Sandboxed Claude Code requires the existing Z.AI Coding Plan sign-in in AO. Check the app gateway, then resubmit the PR URL."}
	}
	return map[string]string{
		"ANTHROPIC_BASE_URL":   agentlaunch.StandaloneGateway,
		"ANTHROPIC_AUTH_TOKEN": env["ANTHROPIC_AUTH_TOKEN"],
		"ANTHROPIC_MODEL":      env["ANTHROPIC_MODEL"],
		"CLAUDE_CONFIG_DIR":    filepath.Join(workspace, "trust"),
	}, nil
}

// RunStandalone uses the normal reviewer gate, credentials, hooks, sandbox and
// supervisor. Only the task and runtime identity are independent of a worker.
func (e *Engine) RunStandalone(ctx context.Context, dir string, job domain.StandaloneReview, patch string, started func(string) error, submitted <-chan struct{}) (LaunchResult, error) {
	workspace, err := standaloneWorkspace(dir, job.LaunchID)
	if err != nil {
		return LaunchResult{}, err
	}
	run := job.Run
	release, err := e.beginHarnessUse(run.Harness)
	if err != nil {
		return LaunchResult{}, err
	}
	defer release()
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		return LaunchResult{}, err
	}
	mode := domain.ReviewerInterfaceTUI
	sandbox := os.Getenv(agentlaunch.StandaloneSandboxEnv)
	config, err := e.standalonePreflight(ctx, run.Harness, workspace, sandbox)
	if err != nil {
		return LaunchResult{}, err
	}
	launch, err := e.launcher.Spawn(ctx, LaunchSpec{
		RunID: run.ID, BatchID: run.ID, LaunchID: job.LaunchID, Harness: run.Harness,
		WorkspacePath: workspace, InterfaceMode: mode, AgentConfig: config,
		PRURL: run.PRURL, TargetSHA: run.TargetSHA,
		Standalone: &StandaloneTarget{BaseSHA: job.BaseSHA, Diff: patch, Confined: sandbox != ""},
	})
	if err != nil {
		return launch, agentlaunch.RedactError(err, config.Env)
	}
	if err := started(launch.HandleID); err != nil {
		return launch, err
	}
	// No worker lifecycle owns this pane. Hold the capacity slot until
	// submit, confirmed process exit, timeout or daemon shutdown.
	poll := time.NewTicker(2 * time.Second)
	defer poll.Stop()
	for {
		select {
		case <-submitted:
			return launch, nil
		case <-ctx.Done():
			return launch, ctx.Err()
		case <-poll.C:
			alive, probeErr := e.launcher.Alive(ctx, launch.HandleID, job.LaunchID)
			if probeErr == nil && !alive {
				return launch, errors.New("reviewer exited before submitting a verdict")
			}
		}
	}
}

// StopStandalone removes only this attempt's workspace and runtime. On
// a crash between spawn and recording the returned handle, the launch ID
// still fences cleanup to the two possible names for this one attempt.
func (e *Engine) StopStandalone(ctx context.Context, dir, launchID string, launch *LaunchResult) error {
	workspace, err := standaloneWorkspace(dir, launchID)
	if err != nil {
		return err
	}
	id := standaloneHandle(launchID)
	switch {
	case launch == nil:
		if e.launcher == nil {
			return errors.New("reviewer launcher unavailable")
		}
		err = errors.Join(e.launcher.Destroy(ctx, runtimeHandlePrefix+id), e.launcher.Destroy(ctx, id))
	case launch.HandleID == "":
		// Preflight failed before a runtime was allocated.
	case normalizeStoredReviewerHandle(launch.HandleID) != id:
		return errors.New("standalone reviewer handle mismatch")
	default:
		err = e.launcher.Destroy(ctx, launch.HandleID)
	}
	return errors.Join(err, os.RemoveAll(workspace))
}
