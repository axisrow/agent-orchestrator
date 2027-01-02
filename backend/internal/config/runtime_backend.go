package config

import "fmt"

// RuntimeBackend selects the backend for new local worker sessions. Standalone
// and native-only shell capabilities remain native on macOS and Linux.
// Persisted runtime handles are routed by their own identity, never this boot preference.
type RuntimeBackend string

const (
	// RuntimeBackendTmux uses tmux for new Unix sessions.
	RuntimeBackendTmux RuntimeBackend = "tmux"
	// RuntimeBackendNative uses the detached native PTY (ConPTY on Windows).
	RuntimeBackendNative RuntimeBackend = "native"
)

// ResolveRuntimeBackend is shared by daemon configuration, runtime construction
// and local diagnostics. A typo or an unsupported explicit choice is an error,
// not permission to silently use a different backend.
func ResolveRuntimeBackend(goos string, requested RuntimeBackend) (RuntimeBackend, error) {
	if requested == "" {
		if goos == "windows" {
			return RuntimeBackendNative, nil
		}
		return RuntimeBackendTmux, nil
	}
	switch requested {
	case RuntimeBackendTmux:
		if goos != "windows" {
			return requested, nil
		}
	case RuntimeBackendNative:
		if goos == "windows" || goos == "linux" || goos == "darwin" {
			return requested, nil
		}
	default:
		return "", fmt.Errorf("invalid AO_RUNTIME_BACKEND %q: must be tmux or native", requested)
	}
	return "", fmt.Errorf("AO_RUNTIME_BACKEND=%s is unsupported on %s", requested, goos)
}
