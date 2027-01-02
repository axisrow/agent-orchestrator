package pr

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// This fake models the journal contract, not provider state. Its handoff
// only records pending and never invokes an actual ActionService or merger.
type fakeMergePassJournal struct {
	pending                            *mergePassIntentRef
	pendingErr, reserveErr             error
	commitBeforeError, loseReservation bool
	reads, reservations                int
	last                               mergePassReservation
}

func (f *fakeMergePassJournal) Pending(context.Context, mergePassScope) (mergePassIntentRef, bool, error) {
	f.reads++
	if f.pendingErr != nil {
		return mergePassIntentRef{}, false, f.pendingErr
	}
	if f.pending != nil {
		return *f.pending, true, nil
	}
	return mergePassIntentRef{}, false, nil
}
func (f *fakeMergePassJournal) Reserve(_ context.Context, r mergePassReservation) (bool, error) {
	f.reservations++
	f.last = r
	if f.loseReservation {
		return false, nil
	}
	if f.reserveErr != nil {
		if f.commitBeforeError {
			f.pending = &r.Intent
		}
		return false, f.reserveErr
	}
	if f.pending != nil {
		return false, nil
	}
	f.pending = &r.Intent
	return true, nil
}

func preparedFixture() (mergePassScope, mergePassObservationSource, func() time.Time, *int) {
	in, first, next := mergePassFixture()
	now := in.Now
	reads := 0
	observe := func(_ context.Context, scope mergePassScope, started time.Time) (mergePassInput, map[mergePassRevision]mergePassEvidence, error) {
		reads++
		in.Scope = scope
		in.StartedAt = started
		// Synthetic candidates, no provider and no real authorization.
		return in, map[mergePassRevision]mergePassEvidence{
			first.Revision: {ProviderPRID: "fixture-pr-9", Digest: strings.Repeat("a", 64)},
			next.Revision:  {ProviderPRID: "fixture-pr-2", Digest: strings.Repeat("b", 64)},
		}, nil
	}
	return in.Scope, observe, func() time.Time { return now }, &reads
}

func TestPrepareMergePassOneReservationThenOriginalPending(t *testing.T) {
	scope, observe, clock, reads := preparedFixture()
	j := &fakeMergePassJournal{}
	first, err := prepareMergePass(t.Context(), scope, "intent-one", j, observe, clock)
	if err != nil || first.Reserved == nil || first.Reconcile != nil || j.reservations != 1 || *reads != 1 {
		t.Fatalf("first: %+v %v reserve=%d read=%d", first, err, j.reservations, *reads)
	}
	if first.Reserved.Intent.Revision.Number != 9 || first.Reserved.Intent.ProviderPRID != "fixture-pr-9" || first.Reserved.EvidenceDigest != strings.Repeat("a", 64) {
		t.Fatalf("wrong exact receipt: %+v", first.Reserved)
	}
	// Simulated restart/alias switch does not require opening another intent
	// ID, new source callback or clock merely to recover old pending work.
	alias := scope
	alias.RepositoryID = "other-alias"
	alias.TargetBranch = "feature"
	second, err := prepareMergePass(t.Context(), alias, "", j, nil, nil)
	if err != nil || second.Reserved != nil || second.Reconcile == nil || *second.Reconcile != first.Reserved.Intent ||
		j.reservations != 1 || *reads != 1 {
		t.Fatalf("restart: %+v %v", second, err)
	}
}

func TestPrepareMergePassContentionAndAmbiguityNeverTrySecond(t *testing.T) {
	scope, observe, clock, reads := preparedFixture()
	j := &fakeMergePassJournal{loseReservation: true}
	got, err := prepareMergePass(t.Context(), scope, "lost", j, observe, clock)
	if err != nil || got.Reason != "reservation_lost" || got.Reserved != nil || j.reservations != 1 || *reads != 1 {
		t.Fatalf("contention: %+v %v reserve=%d", got, err, j.reservations)
	}
	j = &fakeMergePassJournal{reserveErr: errors.New("synthetic commit response lost"), commitBeforeError: true}
	got, err = prepareMergePass(t.Context(), scope, "unknown", j, observe, clock)
	if err == nil || got.Reason != "reservation_unknown" || got.Reserved != nil || j.reservations != 1 {
		t.Fatalf("ambiguous: %+v %v", got, err)
	}
	beforeReads := *reads
	got, err = prepareMergePass(t.Context(), scope, "never-new", j, observe, clock)
	if err != nil || got.Reconcile == nil || got.Reconcile.ID != "unknown" || j.reservations != 1 || *reads != beforeReads {
		t.Fatalf("ambiguous retry repeated mutation: %+v %v", got, err)
	}
}

func TestPrepareMergePassFailsClosed(t *testing.T) {
	scope, observe, clock, _ := preparedFixture()
	cases := []struct {
		name string
		edit func(*mergePassInput, map[mergePassRevision]mergePassEvidence)
		want string
	}{
		{"head-only provider", func(i *mergePassInput, _ map[mergePassRevision]mergePassEvidence) { i.BaseFenced = false }, "base_fence_unsupported"},
		{"unknown provider", func(i *mergePassInput, _ map[mergePassRevision]mergePassEvidence) { i.Authoritative = false }, "unknown_or_stale_snapshot"},
		{"stale observation", func(i *mergePassInput, _ map[mergePassRevision]mergePassEvidence) {
			i.ObservedAt = i.ObservedAt.Add(-time.Second)
		}, "unknown_or_stale_snapshot"},
		{"foreign source", func(i *mergePassInput, _ map[mergePassRevision]mergePassEvidence) { i.Scope.RepositoryID = "foreign" }, "invalid_observation_scope"},
		{"forged pending from source", func(i *mergePassInput, _ map[mergePassRevision]mergePassEvidence) {
			i.Pending = &i.Candidates[0].Revision
		}, "invalid_observation_scope"},
		{"no exact digest", func(i *mergePassInput, e map[mergePassRevision]mergePassEvidence) {
			for k := range e {
				delete(e, k)
			}
		}, "missing_exact_evidence_digest"},
		{"unknown stable PR", func(i *mergePassInput, e map[mergePassRevision]mergePassEvidence) {
			for k, v := range e {
				v.ProviderPRID = ""
				e[k] = v
			}
		}, "missing_exact_evidence_digest"},
		{"zero digest", func(i *mergePassInput, e map[mergePassRevision]mergePassEvidence) {
			for k, v := range e {
				v.Digest = strings.Repeat("0", 64)
				e[k] = v
			}
		}, "missing_exact_evidence_digest"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wrapped := func(ctx context.Context, s mergePassScope, at time.Time) (mergePassInput, map[mergePassRevision]mergePassEvidence, error) {
				in, e, err := observe(ctx, s, at)
				tc.edit(&in, e)
				return in, e, err
			}
			j := &fakeMergePassJournal{}
			got, err := prepareMergePass(t.Context(), scope, "fixture", j, wrapped, clock)
			if err != nil || got.Reserved != nil || got.Reconcile != nil || got.Reason != tc.want || j.reservations != 0 {
				t.Fatalf("unsafe preparation: %+v %v reserve=%d", got, err, j.reservations)
			}
		})
	}
	j := &fakeMergePassJournal{pendingErr: errors.New("journal unavailable")}
	got, err := prepareMergePass(t.Context(), scope, "fixture", j, observe, clock)
	if err == nil || got.Reason != "journal_unavailable" || j.reservations != 0 {
		t.Fatalf("journal outage: %+v %v", got, err)
	}
	j = &fakeMergePassJournal{}
	fail := func(context.Context, mergePassScope, time.Time) (mergePassInput, map[mergePassRevision]mergePassEvidence, error) {
		return mergePassInput{}, nil, errors.New("snapshot unavailable")
	}
	got, err = prepareMergePass(t.Context(), scope, "fixture", j, fail, clock)
	if err == nil || got.Reason != "observation_unavailable" || j.reservations != 0 {
		t.Fatalf("source outage: %+v %v", got, err)
	}
}

func TestPrepareMergePassAfterSettlementNeedsFreshBaseEvidence(t *testing.T) {
	scope, observe, clock, _ := preparedFixture()
	j := &fakeMergePassJournal{}
	first, err := prepareMergePass(t.Context(), scope, "first", j, observe, clock)
	if err != nil || first.Reserved == nil {
		t.Fatalf("first: %+v %v", first, err)
	}
	// Fake independent provider readback/persistence settles the intent.
	// Actual v4 SQL tests cover the durable settlement; this fake only
	// demonstrates the subsequent controller preparation behavior.
	j.pending = nil
	now := clock().Add(time.Second)
	newBase := strings.Repeat("f", 40)
	in, _, next := mergePassFixture()
	next.Revision.Base = newBase
	in.Base = newBase
	in.ObservedAt = now
	in.Candidates = []mergePassCandidate{next}
	revalidated := false
	source := func(context.Context, mergePassScope, time.Time) (mergePassInput, map[mergePassRevision]mergePassEvidence, error) {
		c := next
		if revalidated {
			proof := mergePassProof{Revision: c.Revision, VerifiedAt: now}
			c.Policy, c.Task, c.CI, c.Review, c.QA, c.Human = &proof, &proof, &proof, &proof, &proof, &proof
		}
		snapshot := in
		snapshot.Candidates = []mergePassCandidate{c}
		return snapshot, map[mergePassRevision]mergePassEvidence{c.Revision: {ProviderPRID: "fixture-pr-2", Digest: strings.Repeat("d", 64)}}, nil
	}
	got, err := prepareMergePass(t.Context(), scope, "stale", j, source, func() time.Time { return now })
	if err != nil || got.Reserved != nil || j.reservations != 1 {
		t.Fatalf("stale base: %+v %v", got, err)
	}
	revalidated = true
	got, err = prepareMergePass(t.Context(), scope, "fresh", j, source, func() time.Time { return now })
	if err != nil || got.Reserved == nil || got.Reserved.Intent.Revision.Base != newBase || j.reservations != 2 {
		t.Fatalf("fresh base: %+v %v reserve=%s", got, err, fmt.Sprint(j.reservations))
	}
}
