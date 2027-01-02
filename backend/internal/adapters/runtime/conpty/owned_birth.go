package conpty

import (
	"context"
	"strings"
	"sync"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// ownedBirthCapture is private to one opt-in spawn. It is not a host option
// serialized to the child. Late or duplicate observations cannot replace it.
type ownedBirthCapture struct {
	mu                        sync.Mutex
	scope                     ports.RuntimeBirthScope
	receipt                   ports.OwnedRuntimeBirth
	recorded, invalid, sealed bool
}

func (c *ownedBirthCapture) record(receipt ports.OwnedRuntimeBirth) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sealed {
		return
	}
	if c.recorded {
		c.invalid = true
		return
	}
	c.recorded = true
	c.receipt = receipt
}

func (c *ownedBirthCapture) reject() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.sealed {
		c.invalid = true
	}
}

// captureOwnedHostBirth must run before the spawned Process handle is
// released. withHandle is os.Process.WithHandle in the Windows spawner:
// its callback holds the exact original object, never OpenProcess(pid).
// READY's PID/address must agree with the owned child; a missing or failed
// birth observation stays unknown and does not change ordinary spawn results.
func captureOwnedHostBirth(c *ownedBirthCapture, sessionID, address string, ownedPID, readyPID int,
	withHandle func(func(uintptr)) error, readStart func(uintptr) (string, bool)) {
	if c == nil {
		return
	}
	if !c.scope.Valid() || !validSessionID.MatchString(sessionID) || ownedPID <= 0 || readyPID != ownedPID ||
		!persistedSessionLoopback(address) || withHandle == nil || readStart == nil {
		c.reject()
		return
	}
	var start string
	calls := 0
	valid := false
	err := withHandle(func(handle uintptr) {
		calls++
		if calls == 1 && handle != 0 {
			start, valid = readStart(handle)
		}
	})
	if err != nil || calls != 1 || !valid || start == "" || strings.TrimSpace(start) != start {
		c.reject()
		return
	}
	c.record(ports.OwnedRuntimeBirth{Scope: c.scope, SessionID: domain.SessionID(sessionID), HandleID: sessionID, Address: address, PID: ownedPID, Start: start})
}

// seal binds the one pre-release observation to the actual successful spawner
// return and current launch ID. It closes the capture even on failure.
func (c *ownedBirthCapture) seal(sessionID, launchID, address string, pid int, spawnSucceeded bool) (ports.OwnedRuntimeBirth, bool) {
	if c == nil {
		return ports.OwnedRuntimeBirth{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sealed {
		return ports.OwnedRuntimeBirth{}, false
	}
	c.sealed = true
	b := c.receipt
	if !spawnSucceeded || !c.recorded || c.invalid || !c.scope.Valid() || b.Scope != c.scope || !validSessionID.MatchString(sessionID) ||
		launchID == "" || strings.TrimSpace(launchID) != launchID || b.SessionID != domain.SessionID(sessionID) ||
		b.HandleID != sessionID || b.Address != address || b.PID != pid || pid <= 0 ||
		!persistedSessionLoopback(address) || b.Start == "" || strings.TrimSpace(b.Start) != b.Start {
		return ports.OwnedRuntimeBirth{}, false
	}
	b.Generation = launchID
	return b, true
}

var _ ports.OwnedRuntimeBirthReader = (*Runtime)(nil)

// ReadOwnedRuntimeBirth returns only the cached birth of a successfully
// registered, opt-in, currently owned direct host. It intentionally performs
// no registry reconciliation, liveness probe, PID reopen or native operation.
// A recovered host (including daemon restart) lacks the in-memory receipt.
func (r *Runtime) ReadOwnedRuntimeBirth(ctx context.Context, ref ports.FencedRuntimeRef) (ports.OwnedRuntimeBirth, bool) {
	hold := func() (ports.OwnedRuntimeBirth, bool) { return ports.OwnedRuntimeBirth{}, false }
	if ctx.Err() != nil || ref.Handle.ID == "" || ref.Handle.ID != string(ref.SessionID) || ref.Generation == "" || !r.captureOwnedBirth || r.currentBirthScope == nil {
		return hold()
	}
	before, ok := r.currentBirthScope(ctx)
	if !ok || !before.Valid() || ctx.Err() != nil {
		return hold()
	}
	r.mu.Lock()
	sess := r.sessions[ref.Handle.ID]
	if ctx.Err() != nil || sess == nil || !sess.currentOwner || sess.launchID != ref.Generation {
		r.mu.Unlock()
		return hold()
	}
	b := sess.ownedBirth
	if b.Scope != before || b.SessionID != ref.SessionID || b.HandleID != ref.Handle.ID || b.Generation != ref.Generation ||
		b.Address != sess.addr || b.PID != sess.pid || b.PID <= 0 || b.Start == "" {
		r.mu.Unlock()
		return hold()
	}
	r.mu.Unlock()
	after, ok := r.currentBirthScope(ctx)
	if !ok || before != after || ctx.Err() != nil {
		return hold()
	}
	// The receipt is about the captured incarnation, not whatever store is
	// current at read time. Check the same cached owner also survived this read.
	r.mu.Lock()
	defer r.mu.Unlock()
	if ctx.Err() != nil || r.sessions[ref.Handle.ID] != sess || !sess.currentOwner || sess.ownedBirth != b ||
		sess.launchID != ref.Generation || sess.addr != b.Address || sess.pid != b.PID {
		return hold()
	}
	return b, true
}
