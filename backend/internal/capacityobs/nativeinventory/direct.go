// Package nativeinventory contains an inactive read-only adapter for the
// existing direct PTY registry. The registry cannot describe the entire host
// (legacy tmux, chat/shared providers, external workers and lost registrations).
// Consequently even a fully verified direct subset is never complete admission
// capacity. There is deliberately no daemon wiring or native birth producer.
package nativeinventory

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/runtime/conpty/ptyregistry"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/runtime/runtimeselect"
	"github.com/aoagents/agent-orchestrator/backend/internal/capacityobs"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/procmem"
)

// ErrDirectInventoryUnproven means the narrow direct subset could not be
// established. It never indicates a dead worker or an empty host.
var ErrDirectInventoryUnproven = errors.New("direct inventory unproven")

// BirthSubject binds a recorded launch witness to the exact runtime generation
// and local host/daemon/database incarnation. PID alone is not identity.
type BirthSubject struct {
	Identity                    capacityobs.AdmissionIdentity
	SessionID                   domain.SessionID
	HandleID, LaunchID, Address string
	PID                         int
}

// BirthReceipt requires an independently recorded process birth at launch.
// The current registry does not contain such a witness for ordinary workers;
// do not create a receipt from the same observation being checked.
type BirthReceipt struct {
	Subject BirthSubject
	Start   string
}

// DirectReader uses only trusted internal read surfaces. In future wiring,
// Membership is Store.ReadApprovedBatchRunOccupancyMembership, Registry is
// ptyregistry.Read (never the destructive Scan), Processes is procmem.Identities,
// and Runtime is the existing hybrid runtime's exact-generation observer (the
// persisted handle retains its direct prefix). Identity and Birth
// still require authoritative producers. No dependency is defaulted to a live
// source; zero/missing collaborators fail closed.
type DirectReader struct {
	WindowID   string
	Identity   func(context.Context) (capacityobs.AdmissionIdentity, error)
	Membership func(context.Context, string) (domain.AdmissionOccupancyMembership, error)
	Registry   func(context.Context) ([]ptyregistry.Entry, bool, error)
	Session    func(context.Context, domain.SessionID) (domain.SessionRecord, bool, error)
	Birth      func(context.Context, BirthSubject) (BirthReceipt, bool, error)
	Processes  func(context.Context) (map[int]procmem.Identity, error)
	Runtime    ports.SessionRuntimeEvidenceObserver
	Clock      func() time.Time
}

var _ capacityobs.AdmissionReader = DirectReader{}

func unproven(reason string) error { return fmt.Errorf("%w: %s", ErrDirectInventoryUnproven, reason) }

func exactText(s string) bool { return s != "" && strings.TrimSpace(s) == s }

func validIdentity(i capacityobs.AdmissionIdentity) bool {
	return exactText(i.HostID) && exactText(i.DaemonIncarnation) && exactText(i.DatabaseIncarnation)
}

// ReadAdmissionBasis joins the existing same-transaction membership to the
// current local identity without inferring any runtime availability.
func (r DirectReader) ReadAdmissionBasis(ctx context.Context, window string) (capacityobs.AdmissionBasisSnapshot, error) {
	hold := func(reason string) (capacityobs.AdmissionBasisSnapshot, error) {
		return capacityobs.AdmissionBasisSnapshot{}, unproven(reason)
	}
	if ctx.Err() != nil || r.Identity == nil || r.Membership == nil || !exactText(window) || window != r.WindowID {
		return hold("basis unavailable")
	}
	before, err := r.Identity(ctx)
	if err != nil || !validIdentity(before) {
		return hold("identity unavailable")
	}
	m, err := r.Membership(ctx, window)
	digest, digestErr := hex.DecodeString(m.Basis.OccupancyDigest)
	if err != nil || ctx.Err() != nil || m.Basis.HostID != before.HostID || m.Basis.WindowID != window ||
		m.Basis.CDCSequence < 0 || m.Basis.ReservationRevision < 0 || digestErr != nil || len(digest) != sha256.Size ||
		m.Workers == nil || m.UnlinkedClaims == nil || len(m.Workers)+len(m.UnlinkedClaims) != m.Basis.DurableFloor {
		return hold("membership unavailable")
	}
	// Freeze slices supplied by a source, even if it reuses a result buffer.
	m.Workers = slices.Clone(m.Workers)
	m.UnlinkedClaims = slices.Clone(m.UnlinkedClaims)
	after, err := r.Identity(ctx)
	if err != nil || ctx.Err() != nil || before != after {
		return hold("identity changed")
	}
	return capacityobs.AdmissionBasisSnapshot{Identity: before, AdmissionOccupancyMembership: m}, nil
}

type directCandidate struct {
	entry   ptyregistry.Entry
	ref     ports.FencedRuntimeRef
	receipt BirthReceipt
}

// ScanAdmissionInventory checks only a verified direct PTY subset. Even a
// successful result has Complete=false: no current producer proves that
// this registry exhausts the host's logical workers. It cannot authorize
// a reservation. Unknown/foreign/direct-generation mismatches are rejected
// rather than attached, adopted, pruned, restarted or relabelled external.
func (r DirectReader) ScanAdmissionInventory(ctx context.Context) (capacityobs.AdmissionInventory, error) {
	hold := func(reason string) (capacityobs.AdmissionInventory, error) {
		return capacityobs.AdmissionInventory{}, unproven(reason)
	}
	if ctx.Err() != nil || r.Registry == nil || r.Session == nil || r.Birth == nil || r.Processes == nil || r.Runtime == nil || r.Clock == nil {
		return hold("direct evidence source unavailable")
	}
	started := r.Clock()
	if started.IsZero() {
		return hold("clock unavailable")
	}
	basis, err := r.ReadAdmissionBasis(ctx, r.WindowID)
	if err != nil {
		return hold("basis unavailable")
	}
	entries, err := r.readRegistry(ctx, started)
	if err != nil {
		return hold("registry unavailable or ambiguous")
	}
	// Resolve every registry entry to the current durable direct worker.
	// Unsupported workers still occupy the database floor. Their absence
	// from this registry is never used to claim complete host coverage.
	claims := make(map[string]bool, len(basis.UnlinkedClaims))
	for _, id := range basis.UnlinkedClaims {
		if !exactText(id) || claims[id] {
			return hold("ambiguous claim membership")
		}
		claims[id] = true
	}
	bySession := make(map[string]ptyregistry.Entry, len(entries))
	for _, entry := range entries {
		bySession[entry.SessionID] = entry
	}
	candidates := make([]directCandidate, 0, len(entries))
	seen := make(map[string]bool, len(basis.Workers))
	for _, member := range basis.Workers {
		if ctx.Err() != nil {
			return hold("observation cancelled")
		}
		if !exactText(member.ID) || seen[member.ID] {
			return hold("ambiguous membership")
		}
		seen[member.ID] = true
		rec, found, err := r.Session(ctx, domain.SessionID(member.ID))
		if err != nil || !found || rec.ID != domain.SessionID(member.ID) || rec.IsTerminated || rec.Kind != domain.KindWorker ||
			recordedGeneration(rec) != member.Generation {
			return hold("worker identity changed")
		}
		if !runtimeselect.IsDirectHandle(rec.Metadata.RuntimeHandleID) {
			continue
		}
		if rec.Mode != domain.SessionModeTUI || rec.Metadata.RuntimeHandleID != runtimeselect.DirectHandleID(member.ID) ||
			!exactText(rec.Metadata.RuntimeLaunchID) {
			return hold("direct worker generation unproven")
		}
		entry, ok := bySession[member.ID]
		if !ok || entry.LaunchID != rec.Metadata.RuntimeLaunchID {
			return hold("direct registry generation missing or changed")
		}
		delete(bySession, member.ID)
		subject := BirthSubject{Identity: basis.Identity, SessionID: rec.ID, HandleID: rec.Metadata.RuntimeHandleID,
			LaunchID: rec.Metadata.RuntimeLaunchID, Address: entry.PipePath, PID: entry.PtyHostPID}
		receipt, found, err := r.Birth(ctx, subject)
		if err != nil || !found || receipt.Subject != subject || !exactText(receipt.Start) {
			return hold("recorded direct birth unavailable")
		}
		candidates = append(candidates, directCandidate{entry: entry,
			ref:     ports.FencedRuntimeRef{Handle: ports.RuntimeHandle{ID: subject.HandleID}, SessionID: subject.SessionID, Generation: subject.LaunchID},
			receipt: receipt})
	}
	if ctx.Err() != nil || len(bySession) != 0 {
		return hold("foreign or unbound registry entry")
	}
	// Check all recorded births before calling any existing status observer.
	// The after snapshot prevents a reused PID from becoming positive
	// evidence; this is not an atomic native handle or side-effect fence.
	if len(candidates) > 0 {
		before, err := r.Processes(ctx)
		if err != nil || !birthsMatch(candidates, before) {
			return hold("process birth unproven")
		}
	}
	workers := make([]capacityobs.LogicalWorker, 0, len(candidates))
	for _, c := range candidates {
		if ctx.Err() != nil {
			return hold("observation cancelled")
		}
		facts, handled, err := ports.ReadSessionRuntimeEvidence(ctx, r.Runtime, c.ref)
		if err != nil || !handled || facts.Runtime != ports.ProbeAlive || facts.Workload != ports.ProbeAlive || (facts.LaunchID != "" && facts.LaunchID != c.ref.Generation) {
			return hold("direct workload unproven")
		}
		workers = append(workers, capacityobs.LogicalWorker{Owner: basis.Identity.DatabaseIncarnation,
			ID: string(c.ref.SessionID), Generation: "tui:" + c.ref.Generation})
	}
	if len(candidates) > 0 {
		after, err := r.Processes(ctx)
		if err != nil || !birthsMatch(candidates, after) {
			return hold("process birth changed")
		}
	}
	finalRegistry, err := r.readRegistry(ctx, started)
	if err != nil || !slices.Equal(entries, finalRegistry) {
		return hold("registry changed")
	}
	finalBasis, err := r.ReadAdmissionBasis(ctx, r.WindowID)
	if err != nil || basis.Identity != finalBasis.Identity || basis.Basis != finalBasis.Basis ||
		!slices.Equal(basis.Workers, finalBasis.Workers) || !slices.Equal(basis.UnlinkedClaims, finalBasis.UnlinkedClaims) {
		return hold("basis changed")
	}
	ended := r.Clock()
	if ctx.Err() != nil || ended.Before(started) {
		return hold("observation stale")
	}
	return capacityobs.AdmissionInventory{Identity: basis.Identity, StartedAt: started, ObservedAt: ended, Workers: workers, Complete: false}, nil
}

func recordedGeneration(rec domain.SessionRecord) string {
	switch rec.Mode {
	case domain.SessionModeTUI:
		if rec.Metadata.RuntimeLaunchID != "" {
			return "tui:" + rec.Metadata.RuntimeLaunchID
		}
	case domain.SessionModeChat:
		if rec.Metadata.ControllerGeneration != "" {
			return "chat:" + rec.Metadata.ControllerGeneration
		}
	}
	return ""
}

func birthsMatch(candidates []directCandidate, processes map[int]procmem.Identity) bool {
	if processes == nil {
		return false
	}
	for _, c := range candidates {
		p, ok := processes[c.entry.PtyHostPID]
		if !ok || !p.Known() || p.Start != c.receipt.Start {
			return false
		}
	}
	return true
}

func (r DirectReader) readRegistry(ctx context.Context, started time.Time) ([]ptyregistry.Entry, error) {
	entries, complete, err := r.Registry(ctx)
	// Read's nil,true result means the file was missing, not proof of no
	// live worker. Explicit empty is still only a direct subset.
	if err != nil || ctx.Err() != nil || !complete || entries == nil {
		return nil, unproven("registry absent or incomplete")
	}
	entries = slices.Clone(entries)
	slices.SortFunc(entries, func(a, b ptyregistry.Entry) int { return cmp.Compare(a.SessionID, b.SessionID) })
	pids := make(map[int]bool, len(entries))
	addresses := make(map[string]bool, len(entries))
	for i, e := range entries {
		registered, err := time.Parse(time.RFC3339, e.RegisteredAt)
		host, port, addrErr := net.SplitHostPort(e.PipePath)
		ip := net.ParseIP(host)
		number, portErr := strconv.Atoi(port)
		canonicalAddress := net.JoinHostPort(ip.String(), strconv.Itoa(number))
		if !exactText(e.SessionID) || !exactText(e.LaunchID) || e.PtyHostPID <= 0 ||
			err != nil || registered.IsZero() || registered.After(started) || addrErr != nil ||
			ip == nil || !ip.IsLoopback() || portErr != nil || number <= 0 || number > 65535 ||
			(i > 0 && entries[i-1].SessionID == e.SessionID) || pids[e.PtyHostPID] || addresses[canonicalAddress] {
			return nil, unproven("registry identity invalid or shared")
		}
		pids[e.PtyHostPID] = true
		addresses[canonicalAddress] = true
	}
	return entries, nil
}
