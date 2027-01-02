//go:build !windows

package tmux

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// tmux retains its pane command. Hand a provider credential to just the new
// pane over a private FIFO, never a command argument or a regular file.
func runPane(ctx context.Context, cfg ports.RuntimeConfig, userShell string, run func(string) error) error {
	key := "ANTHROPIC_AUTH_TOKEN"
	if cfg.Env[key] == "" {
		key = "ANTHROPIC_API_KEY"
	}
	secret := cfg.Env[key]
	if secret == "" || cfg.Env["ANTHROPIC_BASE_URL"] == "" {
		return run(buildLaunchCommand(cfg, userShell))
	}
	if strings.ContainsAny(secret, "\r\n\x00") || (cfg.Env["ANTHROPIC_AUTH_TOKEN"] != "" && cfg.Env["ANTHROPIC_API_KEY"] != "") {
		return errors.New("invalid or conflicting provider credentials")
	}
	dir, err := os.MkdirTemp("", "ao-pane-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	path := filepath.Join(dir, "credential")
	if err := unix.Mkfifo(path, 0o600); err != nil {
		return err
	}
	cfg.Env = maps.Clone(cfg.Env)
	delete(cfg.Env, key)
	prefix := "IFS= read -r " + key + " < " + shellQuote(path) + " || exit 1; export " + key + "; "
	if err := run(prefix + buildLaunchCommand(cfg, userShell)); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for {
		out, err := os.OpenFile(path, os.O_WRONLY|unix.O_NONBLOCK, 0)
		if err == nil {
			_, err = out.WriteString(secret + "\n")
			return errors.Join(err, out.Close())
		}
		if !errors.Is(err, unix.ENXIO) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}
