package domain

import (
	"encoding/hex"
	"strings"
)

// ValidStandaloneShellHandle recognizes the durable standalone-shell runtime
// namespaces (raw tmux/ConPTY and routed native PTY host). The exact opaque
// handle must still be matched against the daemon's persisted shell record.
func ValidStandaloneShellHandle(handle string) bool {
	const prefix = "shellterm-"
	raw := strings.TrimPrefix(handle, "ptyhost-v1:")
	if len(raw) != len(prefix)+16 || !strings.HasPrefix(raw, prefix) {
		return false
	}
	_, err := hex.DecodeString(strings.TrimPrefix(raw, prefix))
	return err == nil
}
