package review

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"

	"github.com/aoagents/agent-orchestrator/backend/internal/agentlaunch"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// StandaloneTarget carries the SCM comparison, never a worker checkout.
type StandaloneTarget struct {
	BaseSHA string
	Diff    string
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

// RunStandalone uses the normal reviewer gate, credentials, hooks, sandbox and
// supervisor. Only the task and runtime identity are independent of a worker.
func (e *Engine) RunStandalone(ctx context.Context, dir string, job domain.StandaloneReview, patch string, started func(string) error, submitted <-chan struct{}) (LaunchResult, error) {
	if e.launcher == nil {
		return LaunchResult{}, errors.New("reviewer launcher unavailable")
	}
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
	if err := e.launcher.Preflight(ctx, run.Harness, workspace, mode); err != nil {
		if errors.Is(err, ports.ErrChatAuthRequired) {
			return LaunchResult{}, fmt.Errorf("sign in to %s in AO and resubmit the PR URL: %w", run.Harness, err)
		}
		return LaunchResult{}, fmt.Errorf("reviewer preflight: %w", err)
	}
	config := e.reviewerProviderConfig(ctx, domain.AgentConfig{}, "", "")
	launch, err := e.launcher.Spawn(ctx, LaunchSpec{
		RunID: run.ID, BatchID: run.ID, LaunchID: job.LaunchID, Harness: run.Harness,
		WorkspacePath: workspace, InterfaceMode: mode, AgentConfig: config,
		PRURL: run.PRURL, TargetSHA: run.TargetSHA,
		Standalone: &StandaloneTarget{BaseSHA: job.BaseSHA, Diff: patch},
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
