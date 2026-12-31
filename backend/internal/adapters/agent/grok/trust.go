// Adapted from OrchestratorInc/agent-orchestrator 3fe8abb (Apache-2.0).
// Only explicitly approved AO worktree roots may supply new trust decisions.
package grok

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pelletier/go-toml/v2"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/hookutil"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

var grokTrustMu sync.Mutex

// PreLaunch applies an operator's explicit directory grant to this session only.
// Project env, permission mode and mere ownership of the worktree are not consent.
func (*Plugin) PreLaunch(ctx context.Context, cfg ports.LaunchConfig) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	root := os.Getenv("AO_GROK_TRUST_WORKTREE_ROOT")
	folder := cfg.WorkspacePath
	if !filepath.IsAbs(root) || root != filepath.Clean(root) ||
		!filepath.IsAbs(folder) || filepath.Dir(folder) != root || filepath.Base(folder) != cfg.SessionID || folder != filepath.Clean(folder) {
		return nil
	}
	// Grants are limited to one AO project, never a shared ancestor or an
	// arbitrary path outside the managed worktree tree.
	if !filepath.IsAbs(cfg.DataDir) {
		return nil
	}
	managed, err := filepath.EvalSymlinks(filepath.Join(cfg.DataDir, "worktrees"))
	if err != nil || filepath.Dir(root) != managed {
		return nil
	}
	// Never follow a redirection from the project into another workspace or home.
	for _, key := range []string{"HOME", "GROK_HOME"} {
		if v, ok := cfg.Env[key]; ok && v != os.Getenv(key) {
			return fmt.Errorf("grok: refusing project override of %s during trust preparation", key)
		}
	}
	physical, err := filepath.EvalSymlinks(folder)
	if err != nil || physical != folder {
		return errors.New("grok: worktree must use its physical path")
	}
	if info, err := os.Lstat(filepath.Join(folder, ".git")); err != nil || !info.Mode().IsRegular() {
		return nil
	}
	home := os.Getenv("GROK_HOME")
	if home == "" {
		userHome, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		home = filepath.Join(userHome, ".grok")
	}
	if !filepath.IsAbs(home) {
		return errors.New("grok: expected an absolute configuration directory")
	}
	grokTrustMu.Lock()
	defer grokTrustMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	return recordWorktreeTrust(filepath.Join(home, "trusted_folders.toml"), folder)
}

func recordWorktreeTrust(path, folder string) error {
	var data []byte
	info, err := os.Lstat(path)
	if err == nil {
		if !info.Mode().IsRegular() {
			return errors.New("grok: refusing to replace a linked or special trust file")
		}
		data, err = os.ReadFile(path) //nolint:gosec // Daemon-owned Grok home, never a project override.
		if err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	folders, ok := grokTrustedFolderKeys(data)
	if !ok {
		return errors.New("grok: cannot safely extend trusted_folders.toml")
	}
	for key, value := range folders {
		entry, _ := value.(map[string]any)
		if entry["trusted"] == true {
			continue
		}
		// A refusal for the project directory or the same physical workspace
		// (including a macOS /tmp alias) takes precedence over this grant.
		clean := filepath.Clean(key)
		if clean != folder && clean != filepath.Dir(folder) {
			resolved, err := filepath.EvalSymlinks(key)
			if err != nil || (resolved != folder && resolved != filepath.Dir(folder)) {
				continue
			}
		}

		return errors.New("grok: existing folder trust decision does not allow this worktree")
	}
	if _, known := folders[folder]; known {
		return nil
	}
	key, ok := grokTOMLKey(folder)
	if !ok {
		return errors.New("grok: unsupported worktree name")
	}
	// Preserve comments, other folders and unrelated settings byte for byte.
	out := fmt.Appendf(data, "\n[folders.%s]\ntrusted = true\ndecided_at = %d\n", key, time.Now().Unix())
	checked, ok := grokTrustedFolderKeys(out)
	if !ok || checked[folder] == nil {
		return errors.New("grok: invalid worktree trust entry")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return hookutil.AtomicWriteFile(path, out, 0o600)
}

// grokTrustedFolderKeys returns the folder keys already recorded in the trust
// file. ok=false means the file is not a trust table AO can safely extend.
func grokTrustedFolderKeys(data []byte) (map[string]any, bool) {
	if len(bytes.TrimSpace(data)) == 0 {
		return map[string]any{}, true
	}
	var doc map[string]any
	if err := toml.Unmarshal(data, &doc); err != nil || doc == nil {
		return nil, false
	}
	raw, present := doc["folders"]
	if !present {
		return map[string]any{}, true
	}
	folders, ok := raw.(map[string]any)
	if !ok {
		return nil, false
	}
	return folders, true
}

// grokTOMLKey quotes a folder path as a TOML key: a literal string like Grok
// writes, or a basic string when the path contains a single quote. Paths with
// control characters are skipped and left to Grok's dialog.
func grokTOMLKey(folder string) (string, bool) {
	for _, r := range folder {
		if r < 0x20 || r == 0x7f {
			return "", false
		}
	}
	if !strings.Contains(folder, "'") {
		return "'" + folder + "'", true
	}
	return strconv.Quote(folder), true
}
