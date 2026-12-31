// Adapted from the pre-removal AO fork commit 646f38835a6e1ec5d05c3ff540fe6b6e4142e999 (Apache-2.0).

package copilot

import "context"

// ResolveBinary resolves the executable path for the plugin.
func (p *Plugin) ResolveBinary(ctx context.Context) (string, error) {
	return p.copilotBinary(ctx)
}

// SupportsTerminalVersionRefresh remains false until native exact-conversation restart QA.
func (*Plugin) SupportsTerminalVersionRefresh() bool { return false }
