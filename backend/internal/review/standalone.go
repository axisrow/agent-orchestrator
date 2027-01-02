package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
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
	BaseSHA string
	Diff    string
	Bot     bool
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
	_, err = e.standalonePreflight(ctx, domain.ReviewerClaudeCode, filepath.Join(dir, "standalone-reviews"))
	return err
}

func (e *Engine) standalonePreflight(ctx context.Context, harness domain.ReviewerHarness, workspace string) (domain.AgentConfig, error) {
	var config domain.AgentConfig
	if e.launcher == nil {
		return config, errors.New("reviewer launcher unavailable")
	}
	if err := e.checkStandaloneSandbox(ctx, os.Getenv(agentlaunch.StandaloneSandboxEnv)); err != nil {
		return config, fmt.Errorf("%w: standalone review blocked: %w", ErrInvalid, err)
	}
	err := e.launcher.Preflight(ctx, harness, workspace, domain.ReviewerInterfaceTUI)
	switch {
	case errors.Is(err, ports.ErrChatAuthRequired):
		return config, &ports.ReviewerAuthRequiredError{Guidance: "Please sign in to Claude Code in AO, then resubmit the PR URL."}
	case errors.Is(err, exec.ErrNotFound):
		return config, fmt.Errorf("%w: install Claude Code on the machine running AO, then resubmit the PR URL", ports.ErrAgentBinaryNotFound)
	case err != nil:
		return config, errors.New("isolated reviewer preflight failed. Check Claude Code availability and sign-in in AO")
	}
	config = e.reviewerProviderConfig(ctx, config, "", "")
	config.Env, err = confinedClaudeEnv(ctx, config.Env, workspace)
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
	confined := map[string]string{
		"ANTHROPIC_BASE_URL":   agentlaunch.StandaloneGateway,
		"ANTHROPIC_AUTH_TOKEN": env["ANTHROPIC_AUTH_TOKEN"],
		"ANTHROPIC_MODEL":      env["ANTHROPIC_MODEL"],
		"CLAUDE_CONFIG_DIR":    filepath.Join(workspace, "trust"),
	}
	// This launch has no project or --effort override. Preserve the explicit
	// native setting across both PTY and private tmux launches.
	switch level := os.Getenv("CLAUDE_CODE_EFFORT_LEVEL"); level {
	case "":
	case "low", "medium", "high", "xhigh", "max":
		confined["CLAUDE_CODE_EFFORT_LEVEL"] = level
	default:
		return nil, fmt.Errorf("%w: invalid CLAUDE_CODE_EFFORT_LEVEL for standalone review", ErrInvalid)
	}
	return confined, nil
}

// Render only known states and counters. A missing snapshot is different
// from a running sandbox with no model connections.
func sandboxProgress(workspace string) string {
	var p agentlaunch.StandaloneProgress
	data, err := os.ReadFile(filepath.Join(workspace, agentlaunch.StandaloneProgressFile))
	if err != nil || json.Unmarshal(data, &p) != nil {
		return "sandbox=unobserved"
	}
	switch p.Stage {
	case "setup_failed", "start_failed", "started":
	case "exited":
		p.Stage += fmt.Sprintf(" exit_code=%d", p.ExitCode)
	default:
		return "sandbox=unobserved"
	}
	return fmt.Sprintf("sandbox=%s relay_dials=%d relay_connected=%d", p.Stage, p.RelayDials, p.RelayConnected)
}

// applyStandalonePreferences overlays two already validated preferences onto the
// existing confined configuration; it never changes the gateway credential.
func applyStandalonePreferences(config domain.AgentConfig, job domain.StandaloneReview) domain.AgentConfig {
	// Explicit persisted preferences modify only the confined native request.
	// Never import a project environment or replace the gateway credential.
	if job.Model != "" {
		config.Model = job.Model
		// The existing native --model flag selects the requested model; keep
		// the gateway's model mapping intact (aliases can differ by provider).
	}
	if job.Effort != "" {
		config.Effort = job.Effort
		config.Env["CLAUDE_CODE_EFFORT_LEVEL"] = job.Effort
	}
	return config
}

// RunStandalone uses the normal reviewer gate, credentials, hooks, sandbox and
// supervisor. Only the task and runtime identity are independent of a worker.
func (e *Engine) RunStandalone(ctx context.Context, dir string, job domain.StandaloneReview, patch string, started func(string) error, submitted <-chan struct{}) (LaunchResult, error) {
	workspace, err := standaloneWorkspace(dir, job.LaunchID)
	if err != nil {
		return LaunchResult{}, err
	}
	run := job.Run
	if err := domain.ValidateStandaloneReviewPreferences(job.Model, job.Effort); err != nil {
		return LaunchResult{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if job.BotScope != "" && (job.Model != "" || job.Effort != "") {
		return LaunchResult{}, fmt.Errorf("%w: independent pilot reviews do not accept project settings overrides", ErrInvalid)
	}
	release, err := e.beginHarnessUse(run.Harness)
	if err != nil {
		return LaunchResult{}, err
	}
	defer release()
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		return LaunchResult{}, err
	}
	mode := domain.ReviewerInterfaceTUI
	if job.BotScope != "" && (run.Harness != domain.ReviewerClaudeCode || run.SessionID != "" || run.AutoInjectReview) {
		return LaunchResult{}, fmt.Errorf("%w: AO Mate requires an independent Claude Code reviewer", ErrInvalid)
	}
	config, err := e.standalonePreflight(ctx, run.Harness, workspace)
	if err != nil {
		return LaunchResult{}, err
	}
	config = applyStandalonePreferences(config, job)
	log := slog.With("run", run.ID)
	log.InfoContext(ctx, "standalone reviewer spawning", "effort_configured", config.Env["CLAUDE_CODE_EFFORT_LEVEL"] != "")
	launch, err := e.launcher.Spawn(ctx, LaunchSpec{
		RunID: run.ID, BatchID: run.ID, LaunchID: job.LaunchID, Harness: run.Harness,
		WorkspacePath: workspace, InterfaceMode: mode, AgentConfig: config,
		PRURL: run.PRURL, TargetSHA: run.TargetSHA,
		Standalone: &StandaloneTarget{BaseSHA: job.BaseSHA, Diff: patch, Bot: job.BotScope != ""},
	})
	if err != nil {
		// A short-lived child may exit before tmux returns a handle.
		snapshot := sandboxProgress(workspace)
		log.WarnContext(ctx, "standalone reviewer spawn failed", "progress", snapshot)
		return launch, fmt.Errorf("could not start the isolated reviewer (%s). Check Claude Code and the terminal runtime on the AO host", snapshot)
	}
	runtime := "tmux"
	if strings.HasPrefix(launch.HandleID, runtimeHandlePrefix) {
		runtime = "pty"
	}
	log = log.With("runtime", runtime)
	log.InfoContext(ctx, "standalone reviewer terminal created")
	if err := started(launch.HandleID); err != nil {
		return launch, err
	}
	last := ""
	// No worker lifecycle owns this pane. Hold the capacity slot until
	// submit, confirmed process exit, timeout or daemon shutdown.
	poll := time.NewTicker(2 * time.Second)
	defer poll.Stop()
	for {
		select {
		case <-submitted:
			log.InfoContext(ctx, "standalone reviewer submitted", "progress", sandboxProgress(workspace))
			return launch, nil
		case <-ctx.Done():
			snapshot := sandboxProgress(workspace)
			log.WarnContext(ctx, "standalone reviewer stopped", "reason", ctx.Err(), "progress", snapshot)
			return launch, fmt.Errorf("waiting for reviewer submit (runtime=%s %s): %w", runtime, snapshot, ctx.Err())
		case <-poll.C:
			alive, probeErr := e.launcher.Alive(ctx, launch.HandleID, job.LaunchID)
			snapshot := sandboxProgress(workspace)
			// The private tmux server disappears with its only pane. Its
			// confirmed absence is conclusive, unlike a transient probe error.
			if !alive && (probeErr == nil || errors.Is(probeErr, ports.ErrRuntimeUnavailable)) {
				log.WarnContext(ctx, "standalone reviewer exited before submit", "progress", snapshot)
				return launch, fmt.Errorf("reviewer exited before submitting a verdict (runtime=%s %s)", runtime, snapshot)
			}
			if probeErr != nil {
				snapshot += " terminal_probe=unknown"
			}
			if snapshot != last {
				log.InfoContext(ctx, "standalone reviewer waiting for submit", "progress", snapshot)
				last = snapshot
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
