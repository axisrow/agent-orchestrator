//go:build !windows

package conpty

// This initial standalone SSH input capability is Windows-only. A platform
// without the tested process-creation proof stays read-only.
func standalonePIDStart(int) string { return "" }
