package capacityobs

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// AdmissionIdentity identifies the exact local daemon and database incarnation.
// A stable host ID alone cannot distinguish a restarted daemon or replaced DB.
type AdmissionIdentity struct {
	HostID, DaemonIncarnation, DatabaseIncarnation string
}

// LogicalWorker identifies one logical worker, not a process or shared server.
// Owner is an authoritative namespace (the database incarnation for local
// workers); Generation identifies the actual runtime lifetime, when known.
// Multiple logical workers sharing a provider PID remain distinct here.
type LogicalWorker struct {
	Owner, ID, Generation string
}

// AdmissionBasisSnapshot must be read from one transaction: both the existing
// #922 basis and its exact conservative occupancy members. Workers includes
// all nonterminated worker rows, not just live processes. UnlinkedClaims
// includes claimed items without such a linked row. Explicit empty slices mean
// measured zero; nil means the source did not establish membership.
type AdmissionBasisSnapshot struct {
	Identity AdmissionIdentity
	domain.AdmissionOccupancyMembership
}

// AdmissionInventory is a trusted fresh logical-worker scan. Complete means
// every relevant local/external worker was resolved to its exact owner and
// runtime generation, including shared-process threads; any unknown is
// incomplete. Cached UI inventories, disabled scans and omitted members cannot
// claim availability. Times bound the actual scan, not delivery of its cache.
type AdmissionInventory struct {
	Identity                   AdmissionIdentity
	StartedAt, ObservedAt      time.Time
	Complete, Cached, Disabled bool
	Workers                    []LogicalWorker
}

// AdmissionReader is an internal read-only evidence boundary, not a caller or
// renderer input. Implementations must read a transaction-consistent store
// snapshot and collect a fresh, complete inventory; no fallback to cached
// process/usage/quota displays. The existing procinventory UI scan alone
// cannot implement this contract. No production reader is wired here.
type AdmissionReader interface {
	ReadAdmissionBasis(context.Context, string) (AdmissionBasisSnapshot, error)
	ScanAdmissionInventory(context.Context) (AdmissionInventory, error)
}

// AdmissionPolicy contains separately approved limits and freshness bounds.
// It neither opens a budget window nor grants launch/account authority.
type AdmissionPolicy struct {
	WindowID   string
	MaxWorkers int
	MaxAge     time.Duration
}

// AdmissionObservation keeps the incarnation fence with the capacity reading.
// Unknown observations cannot yield a domain.AdmissionCapacity. This is
// evidence only; the store must still CAS the basis and approve reservation.
type AdmissionObservation struct {
	Reason      string
	identity    AdmissionIdentity
	collectedAt time.Time
	capacity    domain.AdmissionCapacity
}

const (
	admissionUnavailable         = "capacity_unavailable"
	admissionIdentityMismatch    = "capacity_identity_mismatch"
	admissionBasisInvalid        = "capacity_basis_invalid"
	admissionBasisChanged        = "capacity_evidence_changed"
	admissionInventoryIncomplete = "capacity_inventory_incomplete"
	admissionStale               = "capacity_stale"
	admissionAvailable           = "capacity_observed"
)

func admissionText(s string) bool { return s != "" && strings.TrimSpace(s) == s }

func (i AdmissionIdentity) valid() bool {
	return admissionText(i.HostID) && admissionText(i.DaemonIncarnation) && admissionText(i.DatabaseIncarnation)
}

// CapacityFor returns the reading only for the current exact incarnation,
// window and freshness interval. The caller must independently obtain these
// current facts and still use the existing atomic reservation CAS. Future
// wiring must fence the store lifetime and independently changing external
// occupancy at launch; this observation alone is not that fence.
func (o AdmissionObservation) CapacityFor(identity AdmissionIdentity, window string, now time.Time) (domain.AdmissionCapacity, bool) {
	c := o.capacity
	if !c.Complete || !identity.valid() || identity != o.identity || window != c.WindowID ||
		now.IsZero() || now.Before(o.collectedAt) || !now.Before(c.ValidUntil) {
		return domain.AdmissionCapacity{}, false
	}
	return c, true
}

// ObserveAdmission reads the existing durable basis, scans actual logical
// workers once, then rereads the basis. Every discrepancy, failure or ambiguous
// identity is unknown. A conservative union counts durable rows and unlinked
// claims even when no process is observed; only exact matching worker
// identities may deduplicate. It performs no mutation, launch or quota inference.
func ObserveAdmission(ctx context.Context, identity AdmissionIdentity, policy AdmissionPolicy, reader AdmissionReader, clock func() time.Time) AdmissionObservation {
	hold := func(reason string) AdmissionObservation { return AdmissionObservation{Reason: reason} }
	if reader == nil || clock == nil || ctx.Err() != nil || !identity.valid() ||
		!admissionText(policy.WindowID) || policy.MaxWorkers <= 0 || policy.MaxAge <= 0 {
		return hold(admissionUnavailable)
	}
	started := clock()
	if started.IsZero() {
		return hold(admissionStale)
	}
	before, err := reader.ReadAdmissionBasis(ctx, policy.WindowID)
	if err != nil || ctx.Err() != nil {
		return hold(admissionUnavailable)
	}
	if before.Identity != identity {
		return hold(admissionIdentityMismatch)
	}
	before, ok := canonicalBasis(before, policy.WindowID)
	if !ok {
		return hold(admissionBasisInvalid)
	}
	scanStarted := clock()
	if scanStarted.Before(started) {
		return hold(admissionStale)
	}
	inventory, err := reader.ScanAdmissionInventory(ctx)
	if err != nil || ctx.Err() != nil {
		return hold(admissionUnavailable)
	}
	scanEnded := clock()
	if inventory.Identity != identity {
		return hold(admissionIdentityMismatch)
	}
	if inventory.Disabled || inventory.Cached || !inventory.Complete || inventory.Workers == nil {
		return hold(admissionInventoryIncomplete)
	}
	if scanEnded.Before(scanStarted) || inventory.StartedAt.Before(scanStarted) ||
		inventory.ObservedAt.Before(inventory.StartedAt) || inventory.ObservedAt.After(scanEnded) {
		return hold(admissionStale)
	}
	workers := slices.Clone(inventory.Workers)
	after, err := reader.ReadAdmissionBasis(ctx, policy.WindowID)
	if err != nil || ctx.Err() != nil {
		return hold(admissionUnavailable)
	}
	if after.Identity != identity {
		return hold(admissionIdentityMismatch)
	}
	after, ok = canonicalBasis(after, policy.WindowID)
	if !ok {
		return hold(admissionBasisInvalid)
	}
	if before.Basis != after.Basis || !slices.Equal(before.Workers, after.Workers) ||
		!slices.Equal(before.UnlinkedClaims, after.UnlinkedClaims) {
		return hold(admissionBasisChanged)
	}
	now := clock()
	// Bound the entire read/scan/read interval, not just time since the last
	// successful scan. A queued or stalled collector cannot renew old evidence.
	validUntil := started.Add(policy.MaxAge)
	if now.Before(scanEnded) || !now.Before(validUntil) {
		return hold(admissionStale)
	}
	occupied, ok := admissionOccupied(before, workers)
	if !ok {
		return hold(admissionInventoryIncomplete)
	}
	b := before.Basis
	return AdmissionObservation{
		Reason: admissionAvailable, identity: identity, collectedAt: now,
		capacity: domain.AdmissionCapacity{
			WindowID: b.WindowID, HostID: b.HostID, ObservedAt: inventory.ObservedAt, ValidUntil: validUntil,
			Complete: true, MaxWorkers: policy.MaxWorkers, Occupied: occupied, DurableFloor: b.DurableFloor,
			ReservationRevision: b.ReservationRevision, CDCSequence: b.CDCSequence, OccupancyDigest: b.OccupancyDigest,
		},
	}
}

type workerKey struct{ owner, id string }

func (w LogicalWorker) key() workerKey { return workerKey{w.Owner, w.ID} }

func canonicalBasis(s AdmissionBasisSnapshot, window string) (AdmissionBasisSnapshot, bool) {
	b := s.Basis
	digest, err := hex.DecodeString(b.OccupancyDigest)
	if b.WindowID != window || b.HostID != s.Identity.HostID || b.DurableFloor < 0 ||
		b.ReservationRevision < 0 || b.CDCSequence < 0 || err != nil || len(digest) != sha256.Size ||
		s.Workers == nil || s.UnlinkedClaims == nil || len(s.Workers)+len(s.UnlinkedClaims) != b.DurableFloor {
		return AdmissionBasisSnapshot{}, false
	}
	s.Workers = slices.Clone(s.Workers)
	s.UnlinkedClaims = slices.Clone(s.UnlinkedClaims)
	slices.SortFunc(s.Workers, func(a, b domain.AdmissionWorkerMember) int {
		return cmp.Or(cmp.Compare(a.ID, b.ID), cmp.Compare(a.Generation, b.Generation))
	})
	slices.Sort(s.UnlinkedClaims)
	for i, w := range s.Workers {
		if !admissionText(w.ID) ||
			(w.Generation != "" && !admissionText(w.Generation)) ||
			(i > 0 && s.Workers[i-1].ID == w.ID) {
			return AdmissionBasisSnapshot{}, false
		}
	}
	for i, id := range s.UnlinkedClaims {
		if !admissionText(id) || (i > 0 && id == s.UnlinkedClaims[i-1]) {
			return AdmissionBasisSnapshot{}, false
		}
	}
	return s, true
}

func admissionOccupied(b AdmissionBasisSnapshot, workers []LogicalWorker) (int, bool) {
	durable := make(map[workerKey]string, len(b.Workers))
	for _, w := range b.Workers {
		durable[workerKey{b.Identity.DatabaseIncarnation, w.ID}] = w.Generation
	}
	seen := make(map[workerKey]bool, len(workers))
	occupied := b.Basis.DurableFloor
	for _, w := range workers {
		key := w.key()
		if !admissionText(w.Owner) || !admissionText(w.ID) || !admissionText(w.Generation) || seen[key] {
			return 0, false
		}
		seen[key] = true
		if gen, exists := durable[key]; exists {
			if gen == "" || gen != w.Generation {
				return 0, false
			}
			continue
		}
		// A scan claiming another local database-owned worker without a
		// matching durable row is not a coherent observation. Never silently
		// classify it as a different external worker.
		if w.Owner == b.Identity.DatabaseIncarnation {
			return 0, false
		}
		occupied++
	}
	return occupied, true
}
