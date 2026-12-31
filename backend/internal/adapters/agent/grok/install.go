// Adapted from OrchestratorInc/agent-orchestrator 3fe8abb735f19c7e4d331387a40909c2ae2f8849 (Apache-2.0). Modified for AO fork readiness and sandbox policy.

package grok

import (
	"context"
	"regexp"
)

// ResolveBinary resolves the executable path for the plugin.
func (p *Plugin) ResolveBinary(ctx context.Context) (string, error) {
	path, _, err := p.InstalledVersion(ctx)
	return path, err
}

var versionToken = regexp.MustCompile(`(?m)^grok v?([12]\.\d+\.\d+(?:-[\w.-]+)?)(?:\s|$)`)

// BannerVersion reads the installed CLI version before any embedded public release.
func BannerVersion(output string) string {
	if m := versionToken.FindStringSubmatch(output); m != nil {
		return m[1]
	}
	return ""
}
