// Package subscription launches a fresh snapshot review using one preflighted
// AO subscription. No repo checkout, inherited provider keys or worker tools.
package subscription

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/process"
)

// Snapshot runs one tool-free review in a temporary directory with a selected subscription.
type Snapshot struct {
	Harness     domain.ReviewerHarness
	Model, Home string
	Binary      func(context.Context) (string, error)
}

var errUnavailable = errors.New("subscription snapshot unavailable")

type bounded struct{ Buffer bytes.Buffer }

func (b *bounded) Write(p []byte) (int, error) {
	if b.Buffer.Len()+len(p) > 65536 {
		return 0, errUnavailable
	}
	return b.Buffer.Write(p)
}

func (s Snapshot) args(dir string) ([]string, []string, error) {
	env := []string{"HOME=" + dir, "PATH=" + os.Getenv("PATH"), "TMPDIR=" + dir}
	if !filepath.IsAbs(s.Home) || s.Model == "" || strings.HasPrefix(s.Model, "-") {
		return nil, nil, errUnavailable
	}
	switch s.Harness {
	case domain.ReviewerClaudeCode:
		env = append(env, "CLAUDE_CONFIG_DIR="+s.Home, "CLAUDE_SECURESTORAGE_CONFIG_DIR="+s.Home, "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1")
		return []string{"-p", "--model", s.Model, "--no-session-persistence", "--tools", "", "--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`, "--setting-sources", "", "--settings", `{"disableAllHooks":true}`, "--disable-slash-commands", "--output-format", "text"}, env, nil
	case domain.ReviewerCodex:
		env = append(env, "CODEX_HOME="+s.Home)
		return []string{"exec", "--model", s.Model, "--ephemeral", "--ignore-user-config", "--ignore-rules", "--skip-git-repo-check", "--sandbox", "read-only", "--disable", "shell_tool", "--disable", "apps", "--disable", "multi_agent", "-c", "project_doc_max_bytes=0", "-c", `web_search="disabled"`, "-c", `mcp_servers={}`, "-c", `forced_login_method="chatgpt"`, "-"}, env, nil
	default:
		return nil, nil, errUnavailable
	}
}

// ReviewSnapshot returns bounded model output and keeps provider errors private.
func (s Snapshot) ReviewSnapshot(ctx context.Context, dataDir, prompt string) ([]byte, error) {
	bin, err := s.Binary(ctx)
	if err != nil {
		return nil, errUnavailable
	}
	dir, err := os.MkdirTemp(dataDir, "review-bot-")
	if err != nil {
		return nil, errUnavailable
	}
	defer func() { _ = os.RemoveAll(dir) }()
	args, env, err := s.args(dir)
	if err != nil {
		return nil, err
	}
	cmd := process.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdin = strings.NewReader(prompt)
	out := &bounded{}
	cmd.Stdout = out
	if err := cmd.Run(); err != nil {
		return nil, errUnavailable
	}
	return out.Buffer.Bytes(), nil
}
