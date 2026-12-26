package claudecode

import (
	"context"
	"fmt"
	"os"
	"strings"

	workeragent "github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/claudecode"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/process"
)

// ReviewSnapshot is a one-shot, tool-free invocation. No checkout, user
// settings, MCP servers, worker credentials or AO control channel are needed.
func (r *Reviewer) ReviewSnapshot(ctx context.Context, dataDir, prompt string, cfg domain.AgentConfig) ([]byte, error) {
	key := os.Getenv("ANTHROPIC_API_KEY")
	if key == "" {
		return nil, fmt.Errorf("standalone Claude Code review requires ANTHROPIC_API_KEY in the daemon environment")
	}
	binary, err := workeragent.ResolveClaudeBinary(ctx)
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(dataDir, "review-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	args := []string{"-p", "--bare", "--no-session-persistence", "--tools", "", "--strict-mcp-config", "--disable-slash-commands", "--output-format", "text"}
	if cfg.Model != "" {
		args = append(args, "--model", cfg.Model)
	}
	if cfg.Effort != "" {
		args = append(args, "--effort", cfg.Effort)
	}
	cmd := process.CommandContext(ctx, binary, args...)
	cmd.Dir = dir
	cmd.Env = []string{"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "HOME=" + dir, "PATH=" + os.Getenv("PATH"), "ANTHROPIC_API_KEY=" + key}
	cmd.Stdin = strings.NewReader(prompt)
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("tool-free Claude Code review failed (check CLI version and API access): %w", err)
	}
	return out, nil
}
