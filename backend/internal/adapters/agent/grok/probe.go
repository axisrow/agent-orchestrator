package grok

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/process"
)

// ErrIncompatible identifies a CLI without the required terminal features.
var ErrIncompatible = fmt.Errorf("%w: Grok Build requires v1 or v2 with interactive sandbox and resume support", ports.ErrAgentIncompatible)

type probeOutput struct{ buf bytes.Buffer }

func (out *probeOutput) Write(b []byte) (int, error) {
	if out.buf.Len()+len(b) > 128<<10 {
		return 0, errors.New("grok: probe exceeded output limit")
	}
	return out.buf.Write(b)
}

// Probes never return provider output to the catalog, logs or the caller.
func probe(ctx context.Context, binary string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := process.CommandContext(ctx, binary, append([]string{"--no-auto-update"}, args...)...)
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
		return "", errors.New("grok: probe failed")
	}
	return out.buf.String(), nil
}

// Inspect verifies the executable identity and required launch flags without logging in.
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

// ResolveBinaryPresence discovers a candidate without executing it.
func (p *Plugin) ResolveBinaryPresence(ctx context.Context) (string, error) {
	path, err := ResolveGrokBinary(ctx)
	if err != nil {
		return "", err
	}
	return path, ports.ErrAgentBinaryIdentityUnknown
}

// InstalledVersion returns the selected binary and its verified CLI version.
func (p *Plugin) InstalledVersion(ctx context.Context) (string, string, error) {
	path, err := ResolveGrokBinary(ctx)
	if err != nil {
		return "", "", err
	}
	version, err := Inspect(ctx, path)
	return path, version, err
}

// AuthStatus checks account and plan evidence independently of installation.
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
		account, ok := strings.CutPrefix(line, "You are logged in with ")
		if !ok || strings.TrimSpace(account) == "" {
			continue
		}
		// A sign-in banner alone is only local evidence. Keep the configured
		// state when the plan probe fails without exposing provider output.
		if hasVerifiedPlan(ctx, path) {
			return ports.AgentAuthStatusAuthorized, nil
		}
		return ports.AgentAuthStatusConfigured, nil
	}
	return ports.AgentAuthStatusUnknown, nil
}

func hasVerifiedPlan(ctx context.Context, path string) bool {
	usage, err := probe(ctx, path, "usage", "--json")
	var plan struct {
		Limit         *float64        `json:"limit"`
		Remaining     *float64        `json:"remaining"`
		Error         json.RawMessage `json:"error"`
		Authenticated *bool           `json:"authenticated"`
	}
	return err == nil && json.Unmarshal([]byte(usage), &plan) == nil && plan.Error == nil &&
		(plan.Authenticated == nil || *plan.Authenticated) && (plan.Limit != nil || plan.Remaining != nil)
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
	if status == ports.AgentAuthStatusConfigured {
		return "", fmt.Errorf("%w: Grok account detected but plan unconfirmed, check grok usage --json before retrying", ports.ErrAgentAuthRequired)
	}
	if status != ports.AgentAuthStatusAuthorized {
		return "", fmt.Errorf("%w: sign in with grok login and check grok usage --json before retrying", ports.ErrAgentAuthRequired)
	}
	return path, nil
}
