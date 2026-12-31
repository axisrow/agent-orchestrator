// Adapted from the pre-removal AO fork commit 646f38835a6e1ec5d05c3ff540fe6b6e4142e999 (Apache-2.0).
package copilot

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

var _ ports.AgentAuthChecker = (*Plugin)(nil)
var copilotTokenEnvVars = []string{"COPILOT_GITHUB_TOKEN", "GH_TOKEN", "GITHUB_TOKEN"}

// AuthStatus reports local credential configuration, not provider authorization. In particular,
// never invoke gh auth token or read keychain data to infer Copilot readiness.
func (p *Plugin) AuthStatus(ctx context.Context) (ports.AgentAuthStatus, error) {
	if _, err := p.ResolveBinary(ctx); err != nil {
		return ports.AgentAuthStatusUnknown, err
	}
	status, _, err := copilotLocalAuthStatus(ctx)
	return status, err
}

func copilotLocalAuthStatus(ctx context.Context) (ports.AgentAuthStatus, bool, error) {
	if err := ctx.Err(); err != nil {
		return ports.AgentAuthStatusUnknown, false, err
	}
	for _, name := range copilotTokenEnvVars {
		if token := strings.TrimSpace(os.Getenv(name)); token != "" && !strings.HasPrefix(token, "ghp_") {
			return ports.AgentAuthStatusConfigured, true, nil
		}
	}
	path := strings.TrimSpace(os.Getenv("COPILOT_HOME"))
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ports.AgentAuthStatusUnknown, false, err
		}
		path = filepath.Join(home, ".copilot")
	}
	return copilotConfigAuthStatus(filepath.Join(path, "config.json"))
}

func copilotConfigAuthStatus(path string) (ports.AgentAuthStatus, bool, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 1<<20 {
		return ports.AgentAuthStatusUnknown, false, nil
	}
	f, err := os.Open(path) //nolint:gosec // native local Copilot config, never returned
	if err != nil {
		return ports.AgentAuthStatusUnknown, false, nil
	}
	defer func() { _ = f.Close() }()
	info, err = f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > 1<<20 {
		return ports.AgentAuthStatusUnknown, false, nil
	}
	data, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	if err != nil || len(data) > 1<<20 {
		return ports.AgentAuthStatusUnknown, false, nil
	}
	data = bytes.TrimSpace(data)
	for bytes.HasPrefix(data, []byte("//")) {
		_, data, _ = bytes.Cut(data, []byte("\n"))
		data = bytes.TrimSpace(data)
	}
	var config map[string]json.RawMessage
	if json.Unmarshal(data, &config) != nil {
		return ports.AgentAuthStatusUnknown, false, nil
	}
	for _, key := range []string{"authToken", "accessToken", "token"} {
		var token string
		if json.Unmarshal(config[key], &token) == nil && strings.TrimSpace(token) != "" && !strings.HasPrefix(token, "ghp_") {
			return ports.AgentAuthStatusConfigured, true, nil
		}
	}
	var users map[string]json.RawMessage
	if json.Unmarshal(config["loggedInUsers"], &users) == nil {
		for _, user := range users {
			if len(user) > 0 && string(user) != "null" && string(user) != `""` {
				return ports.AgentAuthStatusConfigured, true, nil
			}
		}
	}
	return ports.AgentAuthStatusUnknown, false, nil
}
