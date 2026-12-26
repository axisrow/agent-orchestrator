package grok

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

var ErrIncompatible = fmt.Errorf("%w: Grok Build requires v1 or v2 with interactive sandbox and resume support", ports.ErrAgentIncompatible)

type probeOutput struct{ buf bytes.Buffer }

func (out *probeOutput) Write(b []byte) (int, error) {
	if out.buf.Len()+len(b) > 128<<10 {
		return 0, errors.New("Grok probe exceeded output limit")
	}
	return out.buf.Write(b)
}

// Probes never return provider output to the catalog, logs or the caller.
func probe(ctx context.Context, binary string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, append([]string{"--no-auto-update"}, args...)...)
	cmd.WaitDelay = 250 * time.Millisecond
	cmd.Dir = filepath.Dir(binary)
	cmd.Env = append(os.Environ(), "NO_COLOR=1")
	var out probeOutput
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil {
		return "", errors.New("Grok Build probe failed")
	}
	return out.buf.String(), nil
}

func Inspect(ctx context.Context, binary string) (string, error) {
	if (runtime.GOOS != "darwin" && runtime.GOOS != "linux") || (runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64") {
		return "", ErrIncompatible
	}
	banner, err := probe(ctx, binary, "--version")
	if err != nil {
		return "", err
	}
	version := BannerVersion(banner)
	if version == "" {
		return "", ErrIncompatible
	}
	help, err := probe(ctx, binary, "--help")
	if err != nil {
		return version, err
	}
	for _, required := range []string{"Grok Build", "--permission-mode", "--resume", "--rules", "--no-alt-screen", "--sandbox", "models"} {
		if !strings.Contains(help, required) {
			return version, ErrIncompatible
		}
	}
	return version, nil
}

func (p *Plugin) ResolveBinaryPresence(ctx context.Context) (string, error) {
	path, err := ResolveGrokBinary(ctx)
	if err != nil {
		return "", err
	}
	return path, ports.ErrAgentBinaryIdentityUnknown
}

func (p *Plugin) InstalledVersion(ctx context.Context) (string, string, error) {
	path, err := ResolveGrokBinary(ctx)
	if err != nil {
		return "", "", err
	}
	version, err := Inspect(ctx, path)
	return path, version, err
}

func (p *Plugin) AuthStatus(ctx context.Context) (ports.AgentAuthStatus, error) {
	path, err := p.ResolveBinary(ctx)
	if err != nil {
		return ports.AgentAuthStatusUnknown, err
	}
	return loginStatus(ctx, path)
}

// models lists public fallback models even without login. Require an explicit
// account assertion. Never turn an environment key into paid API activation.
func loginStatus(ctx context.Context, path string) (ports.AgentAuthStatus, error) {
	if os.Getenv("XAI_API_KEY") != "" || os.Getenv("GROK_DEPLOYMENT_KEY") != "" {
		return ports.AgentAuthStatusUnknown, nil
	}
	output, err := probe(ctx, path, "models")
	if err != nil {
		return ports.AgentAuthStatusUnknown, err
	}
	if strings.Contains(output, "You are not authenticated.") {
		return ports.AgentAuthStatusUnauthorized, nil
	}
	for _, line := range strings.Split(output, "\n") {
		if account, ok := strings.CutPrefix(line, "You are logged in with "); ok && strings.TrimSpace(account) != "" {
			// A sign-in banner alone is only local evidence. Require the CLI's
			// account plan query to succeed without submitting a model prompt.
			usage, err := probe(ctx, path, "usage", "--json")
			var plan struct {
				Limit         *float64        `json:"limit"`
				Remaining     *float64        `json:"remaining"`
				Error         json.RawMessage `json:"error"`
				Authenticated *bool           `json:"authenticated"`
			}
			if err != nil || json.Unmarshal([]byte(usage), &plan) != nil || plan.Error != nil || (plan.Authenticated != nil && !*plan.Authenticated) || (plan.Limit == nil && plan.Remaining == nil) {
				return ports.AgentAuthStatusConfigured, nil
			}
			return ports.AgentAuthStatusAuthorized, nil
		}
	}
	return ports.AgentAuthStatusUnknown, nil
}

func (p *Plugin) launchBinary(ctx context.Context) (string, error) {
	path, err := p.ResolveBinary(ctx)
	if err != nil {
		return "", err
	}
	status, err := loginStatus(ctx, path)
	if err != nil {
		return "", err
	}
	if status != ports.AgentAuthStatusAuthorized {
		return "", fmt.Errorf("%w: sign in with grok login and check grok usage --json before retrying", ports.ErrAgentAuthRequired)
	}
	return path, nil
}
