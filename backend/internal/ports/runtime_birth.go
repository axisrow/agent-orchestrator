package ports

import (
	"context"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// RuntimeBirthScope is the local admission incarnation recorded at launch.
type RuntimeBirthScope struct {
	HostID, DaemonIncarnation, DatabaseIncarnation string
}

// Valid reports whether every identity is explicitly present and canonical.
func (s RuntimeBirthScope) Valid() bool {
	for _, v := range []string{s.HostID, s.DaemonIncarnation, s.DatabaseIncarnation} {
		if v == "" || strings.TrimSpace(v) != v {
			return false
		}
	}
	return true
}

// OwnedRuntimeBirth is an in-memory receipt from the original owned process
// handle at launch. It identifies the process birth, not present liveness.
// A restored descriptor or a fresh PID lookup cannot manufacture this receipt.
type OwnedRuntimeBirth struct {
	Scope                                RuntimeBirthScope
	SessionID                            domain.SessionID
	HandleID, Generation, Address, Start string
	PID                                  int
}

// OwnedRuntimeBirthReader optionally reads a recorded birth receipt for the
// exact currently owned generation. It must not probe, attach, spawn, adopt,
// persist or fall back to a name-based lookup. Absence is unknown.
type OwnedRuntimeBirthReader interface {
	ReadOwnedRuntimeBirth(context.Context, FencedRuntimeRef) (OwnedRuntimeBirth, bool)
}
