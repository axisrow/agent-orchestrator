// Adapted from the existing Grok module's bounded identity probe (Apache-2.0).
package copilot

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/process"
)

// ErrIncompatible indicates that the discovered binary lacks the required CLI contract.
var ErrIncompatible = fmt.Errorf("%w: Copilot CLI requires v1 with interactive and resume support", ports.ErrAgentIncompatible)
var banner = regexp.MustCompile(`(?mi)^\s*(?:(?:GitHub )?Copilot CLI(?: version)?\s+)?v?(1\.\d+\.\d+)\s*$`)

type boundedOutput struct{ bytes.Buffer }

func (b *boundedOutput) Write(p []byte) (int, error) {
	if b.Len()+len(p) > 128<<10 {
		return 0, errors.New("copilot: probe exceeded output limit")
	}
	return b.Buffer.Write(p)
}
func probe(ctx context.Context, binary, arg string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := process.CommandContext(ctx, binary, "--no-auto-update", arg)
	cmd.WaitDelay = 250 * time.Millisecond
	cmd.Dir = filepath.Dir(binary)
	cmd.Env = append(os.Environ(), "COPILOT_AUTO_UPDATE=false", "NO_COLOR=1", "COPILOT_GITHUB_TOKEN=", "GH_TOKEN=", "GITHUB_TOKEN=", "COPILOT_PROVIDER_API_KEY=")
	var output boundedOutput
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", errors.New("copilot: identity probe failed")
	}
	return output.String(), nil
}

// Inspect checks the CLI's self-description without login or model requests.
func Inspect(ctx context.Context, binary string) (string, error) {
	version, err := probe(ctx, binary, "--version")
	if err != nil {
		return "", err
	}
	m := banner.FindStringSubmatch(version)
	if len(m) != 2 {
		return "", ErrIncompatible
	}
	help, err := probe(ctx, binary, "--help")
	if err != nil {
		return m[1], err
	}
	for _, required := range []string{"Copilot", "--interactive", "--resume", "--agent", "--no-auto-update"} {
		if !strings.Contains(help, required) {
			return m[1], ErrIncompatible
		}
	}
	return m[1], nil
}

// ResolveBinaryPresence locates the path without claiming binary identity was verified.
func (p *Plugin) ResolveBinaryPresence(ctx context.Context) (string, error) {
	path, err := ResolveCopilotBinary(ctx)
	if err != nil {
		return "", err
	}
	return path, ports.ErrAgentBinaryIdentityUnknown
}

// InstalledVersion verifies the discovered binary identity and version without inference.
func (p *Plugin) InstalledVersion(ctx context.Context) (string, string, error) {
	path, err := ResolveCopilotBinary(ctx)
	if err != nil {
		return "", "", err
	}
	version, err := Inspect(ctx, path)
	return path, version, err
}
