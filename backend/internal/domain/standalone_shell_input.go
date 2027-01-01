package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"time"
)

var standaloneShellInputPattern = regexp.MustCompile(`^shell-input-[a-f0-9]{64}$`)

// ValidStandaloneShellInputGeneration reports whether the opaque lifetime token has the expected format.
func ValidStandaloneShellInputGeneration(generation string) bool {
	return standaloneShellInputPattern.MatchString(generation)
}

// StandaloneShellInputGeneration derives the opaque non-secret runtime fence
// from the exact standalone shell row that owns it. Legacy rows may derive the
// same string, but without an independently recorded runtime fence they cannot
// authorize input. No worker environment or credential is involved.
func StandaloneShellInputGeneration(handle, appRunID string, createdAt time.Time) string {
	if !ValidStandaloneShellHandle(handle) || appRunID == "" || createdAt.IsZero() {
		return ""
	}
	sum := sha256.Sum256([]byte(handle + "\x00" + appRunID + "\x00" + createdAt.UTC().Format(time.RFC3339Nano)))
	return "shell-input-" + hex.EncodeToString(sum[:])
}
