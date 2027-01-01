package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"os"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func sshShellAlias(host string) string {
	sum := sha256.Sum256([]byte(host + "\x00" + os.Getenv("AO_QA_SHELL_HANDLE")))
	return "qa-shell-" + hex.EncodeToString(sum[:])
}

type snapshotShell struct {
	ID              string `json:"id"`
	InputGeneration string `json:"inputGeneration,omitempty"`
}

func sshShellHeaders(host string) map[string]string {
	return map[string]string{"X-AO-Expected-Host-ID": host, "X-AO-QA-Shell-Handle": os.Getenv("AO_QA_SHELL_HANDLE")}
}

// Only the wrapper's explicit opt-in can advertise a shell. The daemon checks
// the same handle again on the mux handshake. A denied or unavailable optional
// shell must not make an otherwise valid agent snapshot unusable.
func sshShellAvailable(ctx context.Context, host string, read localRead) bool {
	return sshShellSnapshot(ctx, host, read) != nil
}

func sshShellSnapshot(ctx context.Context, host string, read localRead) *snapshotShell {
	handle := os.Getenv("AO_QA_SHELL_HANDLE")
	if host == "" || !domain.ValidStandaloneShellHandle(handle) {
		return nil
	}
	var result struct {
		Available       bool   `json:"available"`
		InputGeneration string `json:"inputGeneration"`
	}
	if read(ctx, http.MethodGet, "/internal/ssh-shell", nil, &result, sshShellHeaders(host)) != nil || !result.Available {
		return nil
	}
	shell := &snapshotShell{ID: sshShellAlias(host)}
	if domain.ValidStandaloneShellInputGeneration(result.InputGeneration) {
		shell.InputGeneration = result.InputGeneration
	}
	return shell
}
