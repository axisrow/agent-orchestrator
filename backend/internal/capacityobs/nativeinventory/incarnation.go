package nativeinventory

import (
	"context"
	"crypto/rand"
	"encoding/hex"

	"github.com/aoagents/agent-orchestrator/backend/internal/capacityobs"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// ProcessLocalIdentity supplies an opaque nonce for one daemon lifetime, and
// the current opened-store instance token from the trusted owner. Create it
// once per daemon, not per request. A new daemon or reopened store changes the
// incarnation. Neither token is a physical host/DB-file identity or a durable
// launch lease; replacing a DB behind the same opened handle remains unknown.
type ProcessLocalIdentity struct {
	host, daemon string
	currentStore func() (string, bool)
}

// NewProcessLocalIdentity constructs the inactive identity source. The host
// comes from the existing trusted local installation identity, and currentStore
// reads the current Store.OpenedIncarnation. No path, run-file or PID fallback.
func NewProcessLocalIdentity(host string, currentStore func() (string, bool)) (*ProcessLocalIdentity, error) {
	if !exactText(host) || currentStore == nil {
		return nil, unproven("incarnation source unavailable")
	}
	var token [16]byte
	if n, err := rand.Read(token[:]); err != nil || n != len(token) {
		return nil, unproven("daemon incarnation unavailable")
	}
	return &ProcessLocalIdentity{host: host, daemon: hex.EncodeToString(token[:]), currentStore: currentStore}, nil
}

// Current returns the current exact local incarnation or refuses stale/closed
// store evidence. Callers must still fence the actual store lifetime at use.
func (s *ProcessLocalIdentity) Current(ctx context.Context) (capacityobs.AdmissionIdentity, error) {
	hold := func() (capacityobs.AdmissionIdentity, error) {
		return capacityobs.AdmissionIdentity{}, unproven("opened store incarnation unavailable")
	}
	if s == nil || ctx.Err() != nil || s.currentStore == nil {
		return hold()
	}
	db, ok := s.currentStore()
	if !ok || ctx.Err() != nil || len(db) != 32 {
		return hold()
	}
	token, err := hex.DecodeString(db)
	if err != nil || len(token) != 16 || hex.EncodeToString(token) != db {
		return hold()
	}
	id := capacityobs.AdmissionIdentity{HostID: s.host, DaemonIncarnation: s.daemon, DatabaseIncarnation: db}
	if !validIdentity(id) {
		return hold()
	}
	return id, nil
}

func runtimeBirthScope(id capacityobs.AdmissionIdentity) ports.RuntimeBirthScope {
	return ports.RuntimeBirthScope{HostID: id.HostID, DaemonIncarnation: id.DaemonIncarnation, DatabaseIncarnation: id.DatabaseIncarnation}
}

// BirthScope supplies the same current incarnation to an opt-in runtime's
// original spawn capture. It is not created from a later runtime observation.
func (s *ProcessLocalIdentity) BirthScope(ctx context.Context) (ports.RuntimeBirthScope, bool) {
	id, err := s.Current(ctx)
	if err != nil {
		return ports.RuntimeBirthScope{}, false
	}
	return runtimeBirthScope(id), true
}

// OwnedBirthSource adapts the runtime's independent recorded birth witness to
// DirectReader. It checks the current incarnation before and after the
// in-memory receipt read; there is no status or process probe here. Synthetic
// tests may inject a reader; nothing is wired into the production daemon.
func OwnedBirthSource(identity func(context.Context) (capacityobs.AdmissionIdentity, error), runtime ports.OwnedRuntimeBirthReader) func(context.Context, BirthSubject) (BirthReceipt, bool, error) {
	return func(ctx context.Context, subject BirthSubject) (BirthReceipt, bool, error) {
		hold := func() (BirthReceipt, bool, error) {
			return BirthReceipt{}, false, unproven("recorded direct birth unavailable")
		}
		if ctx.Err() != nil || identity == nil || runtime == nil || !validIdentity(subject.Identity) ||
			!exactText(string(subject.SessionID)) || !exactText(subject.HandleID) || !exactText(subject.LaunchID) ||
			!exactText(subject.Address) || subject.PID <= 0 {
			return hold()
		}
		before, err := identity(ctx)
		if err != nil || before != subject.Identity {
			return hold()
		}
		b, ok := runtime.ReadOwnedRuntimeBirth(ctx, ports.FencedRuntimeRef{Handle: ports.RuntimeHandle{ID: subject.HandleID}, SessionID: subject.SessionID, Generation: subject.LaunchID})
		if !ok || ctx.Err() != nil || b.Scope != runtimeBirthScope(subject.Identity) || b.SessionID != subject.SessionID || b.HandleID != subject.HandleID ||
			b.Generation != subject.LaunchID || b.Address != subject.Address || b.PID != subject.PID ||
			b.PID <= 0 || !exactText(b.Start) {
			return hold()
		}
		after, err := identity(ctx)
		if err != nil || ctx.Err() != nil || before != after {
			return hold()
		}
		return BirthReceipt{Subject: subject, Start: b.Start}, true, nil
	}
}
