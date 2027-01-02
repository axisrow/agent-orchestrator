package tmux

import (
	"context"
	"errors"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

func runPane(_ context.Context, cfg ports.RuntimeConfig, userShell string, run func(string) error) error {
	if cfg.Env["ANTHROPIC_BASE_URL"] != "" && (cfg.Env["ANTHROPIC_AUTH_TOKEN"] != "" || cfg.Env["ANTHROPIC_API_KEY"] != "") {
		return errors.New("custom endpoints require the native PTY on Windows")
	}
	return run(buildLaunchCommand(cfg, userShell))
}
