package pr

import (
	"context"
	"strings"
	"time"
)

// This is an inert preparation seam for the existing ActionService. It
// consumes already independently validated snapshot/proof inputs and the
// existing durable intent journal; there is deliberately no SCMMerger,
// provider mutation, auth lookup, scheduler or production caller here.
type mergePassIntentRef struct {
	ID, ProviderPRID string
	Revision         mergePassRevision
}

// Adapter proof digest must come from the authoritative gate validator's
// exact receipt identities, not from arbitrary user claims or this helper.
type mergePassEvidence struct {
	ProviderPRID, Digest string
}

type mergePassReservation struct {
	Intent                 mergePassIntentRef
	EvidenceDigest         string
	ObservedAt, ReservedAt time.Time
}

// A future package-local adapter maps these private DTOs to the existing
// v4 Store methods using shared domain/ports contracts; it must not create
// a second durable journal. Pending is conservatively by provider+host
// until current observer facts can prove immutable repository identity.
type mergePassJournal interface {
	Pending(context.Context, mergePassScope) (mergePassIntentRef, bool, error)
	Reserve(context.Context, mergePassReservation) (bool, error)
}

type mergePassObservationSource func(context.Context, mergePassScope, time.Time) (mergePassInput, map[mergePassRevision]mergePassEvidence, error)

type mergePassPreparation struct {
	// These are journal receipts, not permission to mutate a provider.
	Reserved  *mergePassReservation
	Reconcile *mergePassIntentRef
	Reason    string
}

func validPreparedMergeText(s string) bool {
	return s != "" && strings.TrimSpace(s) == s && !strings.ContainsRune(s, 0)
}
func (i mergePassIntentRef) valid() bool {
	return validPreparedMergeText(i.ID) && validPreparedMergeText(i.ProviderPRID) && i.Revision.valid()
}

// prepareMergePass runs one preparation pass. It never retries a reservation
// or tries a second candidate after contention. Existing pending intent must
// be reconciled in its original exact scope, not the caller's alias scope.
// Successful preparation is only an unresolved durable receipt: any future
// mutation must additionally revalidate the exact verified evidence and the
// owner-authorized execution mode. Ordinary head-only Merge cannot prove an
// atomic base fence; the controller must never label it as such.
func prepareMergePass(ctx context.Context, scope mergePassScope, intentID string, journal mergePassJournal, observe mergePassObservationSource, clock func() time.Time) (mergePassPreparation, error) {
	if !scope.valid() || journal == nil {
		return mergePassPreparation{Reason: "invalid_preparation"}, nil
	}
	if err := ctx.Err(); err != nil {
		return mergePassPreparation{Reason: "cancelled"}, err
	}
	pending, found, err := journal.Pending(ctx, scope)
	if err != nil {
		return mergePassPreparation{Reason: "journal_unavailable"}, err
	}
	if found {
		if !pending.valid() || pending.Revision.Scope.Provider != scope.Provider || pending.Revision.Scope.Host != scope.Host {
			return mergePassPreparation{Reason: "invalid_pending_intent"}, nil
		}
		return mergePassPreparation{Reconcile: &pending, Reason: "reconcile_pending"}, nil
	}
	if observe == nil || clock == nil || !validPreparedMergeText(intentID) {
		return mergePassPreparation{Reason: "invalid_preparation"}, nil
	}
	startedAt := clock()
	if startedAt.IsZero() {
		return mergePassPreparation{Reason: "clock_unavailable"}, nil
	}
	in, evidence, err := observe(ctx, scope, startedAt)
	if err != nil {
		return mergePassPreparation{Reason: "observation_unavailable"}, err
	}
	if in.Scope != scope || in.Pending != nil {
		return mergePassPreparation{Reason: "invalid_observation_scope"}, nil
	}
	// No source-supplied clock may make an old observation newly current.
	in.StartedAt, in.Now = startedAt, clock()
	if in.Now.Before(startedAt) {
		return mergePassPreparation{Reason: "clock_unavailable"}, nil
	}
	d := planMergePass(in)
	if d.Candidate == nil {
		return mergePassPreparation{Reason: d.Reason}, nil
	}
	receipt, ok := evidence[*d.Candidate]
	if !ok || !validPreparedMergeText(receipt.ProviderPRID) || len(receipt.Digest) != 64 || !validMergePassSHA(receipt.Digest) {
		return mergePassPreparation{Reason: "missing_exact_evidence_digest"}, nil
	}
	reservation := mergePassReservation{Intent: mergePassIntentRef{ID: intentID, ProviderPRID: receipt.ProviderPRID, Revision: *d.Candidate},
		EvidenceDigest: receipt.Digest, ObservedAt: in.ObservedAt, ReservedAt: in.Now}
	if err := ctx.Err(); err != nil {
		return mergePassPreparation{Reason: "cancelled"}, err
	}
	inserted, err := journal.Reserve(ctx, reservation)
	if err != nil {
		return mergePassPreparation{Reason: "reservation_unknown"}, err
	}
	if !inserted {
		return mergePassPreparation{Reason: "reservation_lost"}, nil
	}
	return mergePassPreparation{Reserved: &reservation, Reason: "intent_reserved"}, nil
}
