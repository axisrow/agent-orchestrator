package batchintake

import (
	"cmp"
	"context"
	"maps"
	"reflect"
	"slices"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// BatchTiming supplies owner decisions absent from durable intake rows.
// A zero deadline means ordinary work. Higher priority wins ties.
type BatchTiming struct {
	Deadline  time.Time
	Remaining time.Duration
	Buffer    time.Duration
	Priority  int
}

// BatchResource identifies one independent pool of available slots.
type BatchResource struct {
	Provider string
	Account  string
}

// BatchAdmission includes every pending hard deadline, even when no slot
// is available. Reserved means a slot is withheld for a blocked item.
// Callers can compare LatestStart to their clock without waiting for expiry.
type BatchAdmission struct {
	ID          domain.BatchIntakeItemID
	LatestStart time.Time
	Admitted    bool
	Reserved    bool
}

// PreviewAdmission evaluates a snapshot of distinct rows from active projects.
// Slots are already free of running work. This neither claims nor wakes tasks,
// and reservations last only for this calculation.
func (s *Service) PreviewAdmission(
	items []domain.BatchIntakeItem,
	timing map[domain.BatchIntakeItemID]BatchTiming,
	slots map[BatchResource]int,
) []BatchAdmission {
	return s.previewAdmission(items, timing, slots, func(item domain.BatchIntakeItem) bool {
		return s.dependenciesConfirmed(context.Background(), item)
	})
}

// The transaction callback uses only already observed local evidence. It
// never calls a provider or re-enters the store while the lease is reserved.
func (s *Service) previewAdmission(
	items []domain.BatchIntakeItem,
	timing map[domain.BatchIntakeItemID]BatchTiming,
	slots map[BatchResource]int,
	confirmed func(domain.BatchIntakeItem) bool,
) []BatchAdmission {
	type candidate struct {
		item   domain.BatchIntakeItem
		latest time.Time
	}
	var pending []candidate
	for _, item := range items {
		if item.Status != domain.BatchIntakePending || item.ID == "" {
			continue
		}
		t := timing[item.ID]
		latest := t.Deadline
		if !latest.IsZero() {
			latest = latest.Add(-max(t.Remaining, 0)).Add(-max(t.Buffer, 0))
		}
		pending = append(pending, candidate{item, latest})
	}
	slices.SortFunc(pending, func(a, b candidate) int {
		if a.latest.IsZero() != b.latest.IsZero() {
			if a.latest.IsZero() {
				return 1
			}
			return -1
		}
		return cmp.Or(a.latest.Compare(b.latest),
			cmp.Compare(timing[b.item.ID].Priority, timing[a.item.ID].Priority),
			a.item.CreatedAt.Compare(b.item.CreatedAt), cmp.Compare(a.item.ID, b.item.ID))
	})

	free := maps.Clone(slots)
	var result []BatchAdmission
	for _, c := range pending {
		item := c.item
		decision := BatchAdmission{ID: item.ID, LatestStart: c.latest}
		plan := item.Plan
		if plan != nil {
			key := BatchResource{Provider: plan.Provider, Account: plan.Account}
			if free[key] > 0 {
				_, held := s.routingHold(item)
				decision.Admitted = !held && !plan.UnknownOutcome && confirmed(item)
				decision.Reserved = !decision.Admitted && !c.latest.IsZero()
				if decision.Admitted || decision.Reserved {
					free[key]--
				}
			}
		}
		// Keep an unserved deadline visible even if its plan or capacity is missing.
		if decision.Admitted || !c.latest.IsZero() {
			result = append(result, decision)
		}
	}
	return result
}

// ReserveAdmission leases the first eligible item in one batch for an offline
// admission pass. Use only on an isolated store without a live drain. Blocked
// deadlines protect slots during selection but never become dispatch claims.
// The returned attempt fences release through ReleaseBatchIntakeItem.
func (s *Service) ReserveAdmission(
	ctx context.Context, batchID string, now time.Time,
	timing map[domain.BatchIntakeItemID]BatchTiming,
	slots map[BatchResource]int,
) (domain.BatchIntakeItem, bool, error) {
	// This API is explicitly an isolated admission preview, not the live
	// drain. Read durable dependency facts before entering the write callback.
	snapshot, err := s.store.ListBatchIntakeItems(ctx, batchID)
	if err != nil {
		return domain.BatchIntakeItem{}, false, err
	}
	verified := make(map[domain.BatchIntakeItemID]domain.BatchIntakeItem, len(snapshot))
	for _, item := range snapshot {
		if item.Status == domain.BatchIntakePending && s.dependenciesConfirmed(ctx, item) {
			verified[item.ID] = item
		}
	}
	return s.store.ReserveBatchIntakeItem(ctx, batchID, now, now.Add(spawnLease), func(items []domain.BatchIntakeItem) domain.BatchIntakeItemID {
		confirmed := func(item domain.BatchIntakeItem) bool {
			observed, ok := verified[item.ID]
			return ok && observed.BatchID == item.BatchID && observed.ProjectID == item.ProjectID &&
				observed.SpawnClientRequestID == item.SpawnClientRequestID && reflect.DeepEqual(observed.Plan, item.Plan)
		}
		for _, decision := range s.previewAdmission(items, timing, slots, confirmed) {
			if decision.Admitted {
				return decision.ID
			}
		}
		return ""
	})
}
