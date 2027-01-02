//go:build !linux && !darwin

package nativeconfig

import "context"

// ReadCodexImportInventory refuses unsupported platforms.
func ReadCodexImportInventory(context.Context, string, string, string) ([]CodexImportInput, error) {
	return nil, errCodexImportInput
}
