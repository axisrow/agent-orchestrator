//go:build !linux && !darwin

package nativeconfig

import "context"

// ReadCodexImportInput refuses platforms without the verified no-follow reader.
func ReadCodexImportInput(_ context.Context, _, _, _, _ string, _ int64) (CodexImportInput, error) {
	return CodexImportInput{}, errCodexImportInput
}
