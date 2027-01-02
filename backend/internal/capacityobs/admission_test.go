package capacityobs

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

type admissionFixtureReader struct {
	before, after        AdmissionBasisSnapshot
	inventory            AdmissionInventory
	readError, scanError error
	failRead             int
	reads, scans         int
	onScan               func()
}

func (f *admissionFixtureReader) ReadAdmissionBasis(_ context.Context, window string) (AdmissionBasisSnapshot, error) {
	f.reads++
	if window != "window" || f.reads == f.failRead {
		return AdmissionBasisSnapshot{}, f.readError
	}
	if f.reads == 1 {
		return f.before, nil
	}
	return f.after, nil
}

func (f *admissionFixtureReader) ScanAdmissionInventory(context.Context) (AdmissionInventory, error) {
	f.scans++
	if f.onScan != nil {
		f.onScan()
	}
	return f.inventory, f.scanError
}

func admissionFixture() (AdmissionIdentity, AdmissionPolicy, *admissionFixtureReader, time.Time, func() time.Time) {
	t0 := time.Unix(1_700_000_000, 0).UTC()
	identity := AdmissionIdentity{HostID: "host", DaemonIncarnation: "daemon-a", DatabaseIncarnation: "db-a"}
	policy := AdmissionPolicy{WindowID: "window", MaxWorkers: 6, MaxAge: 10 * time.Second}
	w1 := domain.AdmissionWorkerMember{ID: "thread-a", Generation: "chat:launch-a"}
	w2 := domain.AdmissionWorkerMember{ID: "thread-b", Generation: "chat:launch-b"}
	seed := domain.AdmissionWorkerMember{ID: "unstarted"}
	b := AdmissionBasisSnapshot{
		Identity: identity,
		AdmissionOccupancyMembership: domain.AdmissionOccupancyMembership{
			Basis: domain.AdmissionObservationBasis{
				WindowID: "window", HostID: "host", DurableFloor: 4,
				ReservationRevision: 7, CDCSequence: 19, OccupancyDigest: strings.Repeat("a", 64),
			},
			Workers: []domain.AdmissionWorkerMember{w1, w2, seed}, UnlinkedClaims: []string{"claim-1"},
		},
	}
	// The same members in a different order are equivalent. Two logical
	// threads can share one physical provider; process IDs are not inputs.
	after := b
	after.Workers = []domain.AdmissionWorkerMember{seed, w2, w1}
	f := &admissionFixtureReader{
		before: b, after: after,
		inventory: AdmissionInventory{Identity: identity, Complete: true,
			StartedAt: t0.Add(time.Second), ObservedAt: t0.Add(2 * time.Second),
			Workers: []LogicalWorker{{Owner: "db-a", ID: w2.ID, Generation: w2.Generation}, {Owner: "db-a", ID: w1.ID, Generation: w1.Generation}, {Owner: "external", ID: "thread-a", Generation: "ext-launch"}},
		},
	}
	i := -1
	times := []time.Time{t0, t0.Add(time.Second), t0.Add(3 * time.Second), t0.Add(4 * time.Second)}
	clock := func() time.Time { i++; return times[min(i, len(times)-1)] }
	return identity, policy, f, t0, clock
}

func TestObserveAdmissionCountsLogicalWorkersAndConservativeFloor(t *testing.T) {
	id, p, f, t0, clock := admissionFixture()
	o := ObserveAdmission(t.Context(), id, p, f, clock)
	c, ok := o.CapacityFor(id, p.WindowID, t0.Add(4*time.Second))
	if !ok || o.Reason != admissionAvailable || f.reads != 2 || f.scans != 1 {
		t.Fatalf("observation=%+v reads=%d scans=%d", o, f.reads, f.scans)
	}
	if c.Occupied != 5 || c.DurableFloor != 4 || c.MaxWorkers != 6 || c.CDCSequence != 19 ||
		c.ReservationRevision != 7 || c.OccupancyDigest != f.before.Basis.OccupancyDigest ||
		c.ObservedAt != f.inventory.ObservedAt || c.ValidUntil != t0.Add(10*time.Second) {
		t.Fatalf("unexpected capacity %+v", c)
	}
	task := domain.TaskBudgetKey{Project: "project", Task: "issue-1"}
	budget := domain.NightTaskBudget{WindowID: p.WindowID, OpensAt: t0, ClosesAt: t0.Add(time.Minute), MaxUniqueTasks: 3}
	candidate := domain.BoundedAdmission{WindowID: p.WindowID, HostID: id.HostID, Task: task, Approved: true}
	if d := domain.PreviewBoundedAdmission(t0.Add(4*time.Second), budget, c, candidate); !d.Admit || !d.Charge {
		t.Fatalf("valid reading did not pass existing pure gate: %+v", d)
	}
	c.MaxWorkers = 5
	if d := domain.PreviewBoundedAdmission(t0.Add(4*time.Second), budget, c, candidate); d.Admit || d.Reason != "worker_capacity_exhausted" {
		t.Fatalf("at cap must hold: %+v", d)
	}
}

func TestObserveAdmissionMeasuredZeroVersusMissing(t *testing.T) {
	for _, tc := range []struct {
		name    string
		missing bool
		where   string
	}{
		{"explicit empty", false, ""}, {"missing durable workers", true, "workers"},
		{"missing durable claims", true, "claims"}, {"missing inventory", true, "inventory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, p, f, t0, clock := admissionFixture()
			f.before.Workers = []domain.AdmissionWorkerMember{}
			f.before.UnlinkedClaims = []string{}
			f.before.Basis.DurableFloor = 0
			f.after = f.before
			f.inventory.Workers = []LogicalWorker{}
			switch tc.where {
			case "workers":
				f.before.Workers = nil
			case "claims":
				f.before.UnlinkedClaims = nil
			case "inventory":
				f.inventory.Workers = nil
			}
			o := ObserveAdmission(t.Context(), id, p, f, clock)
			c, ok := o.CapacityFor(id, p.WindowID, t0.Add(4*time.Second))
			if ok == tc.missing || (ok && (c.Occupied != 0 || !c.Complete)) || (!ok && c.Complete) {
				t.Fatalf("observation=%+v capacity=%+v ok=%v", o, c, ok)
			}
		})
	}
}

func TestObserveAdmissionRefusesIncompleteOrChangedEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		edit         func(*admissionFixtureReader, *AdmissionPolicy, time.Time)
	}{
		{"first read failure", admissionUnavailable, func(f *admissionFixtureReader, _ *AdmissionPolicy, _ time.Time) {
			f.failRead = 1
			f.readError = errors.New("fixture")
		}},
		{"second read failure", admissionUnavailable, func(f *admissionFixtureReader, _ *AdmissionPolicy, _ time.Time) {
			f.failRead = 2
			f.readError = errors.New("fixture")
		}},
		{"scan failure", admissionUnavailable, func(f *admissionFixtureReader, _ *AdmissionPolicy, _ time.Time) { f.scanError = errors.New("fixture") }},
		{"cached successful scan", admissionInventoryIncomplete, func(f *admissionFixtureReader, _ *AdmissionPolicy, _ time.Time) { f.inventory.Cached = true }},
		{"disabled", admissionInventoryIncomplete, func(f *admissionFixtureReader, _ *AdmissionPolicy, _ time.Time) { f.inventory.Disabled = true }},
		{"partial", admissionInventoryIncomplete, func(f *admissionFixtureReader, _ *AdmissionPolicy, _ time.Time) { f.inventory.Complete = false }},
		{"foreign host", admissionIdentityMismatch, func(f *admissionFixtureReader, _ *AdmissionPolicy, _ time.Time) {
			f.inventory.Identity.HostID = "other"
		}},
		{"daemon replaced", admissionIdentityMismatch, func(f *admissionFixtureReader, _ *AdmissionPolicy, _ time.Time) {
			f.after.Identity.DaemonIncarnation = "daemon-b"
		}},
		{"db replaced", admissionIdentityMismatch, func(f *admissionFixtureReader, _ *AdmissionPolicy, _ time.Time) {
			f.after.Identity.DatabaseIncarnation = "db-b"
		}},
		{"cached timestamp even without cached flag", admissionStale, func(f *admissionFixtureReader, _ *AdmissionPolicy, t0 time.Time) { f.inventory.StartedAt = t0 }},
		{"future observation", admissionStale, func(f *admissionFixtureReader, _ *AdmissionPolicy, t0 time.Time) {
			f.inventory.ObservedAt = t0.Add(5 * time.Second)
		}},
		{"reversed timestamps", admissionStale, func(f *admissionFixtureReader, _ *AdmissionPolicy, t0 time.Time) { f.inventory.ObservedAt = t0 }},
		{"collection expired", admissionStale, func(_ *admissionFixtureReader, p *AdmissionPolicy, _ time.Time) { p.MaxAge = 4 * time.Second }},
		{"ABA equal floor and digest", admissionBasisChanged, func(f *admissionFixtureReader, _ *AdmissionPolicy, _ time.Time) { f.after.Basis.CDCSequence++ }},
		{"admission revision changed", admissionBasisChanged, func(f *admissionFixtureReader, _ *AdmissionPolicy, _ time.Time) { f.after.Basis.ReservationRevision++ }},
		{"digest changed", admissionBasisChanged, func(f *admissionFixtureReader, _ *AdmissionPolicy, _ time.Time) {
			f.after.Basis.OccupancyDigest = strings.Repeat("b", 64)
		}},
		{"same basis but membership changed", admissionBasisChanged, func(f *admissionFixtureReader, _ *AdmissionPolicy, _ time.Time) {
			f.after.Workers[1].Generation = "replacement"
		}},
		{"mutable first snapshot reused", admissionBasisChanged, func(f *admissionFixtureReader, _ *AdmissionPolicy, _ time.Time) {
			f.after = f.before
			f.onScan = func() { f.before.Workers[0].Generation = "changed" }
		}},
		{"invalid digest", admissionBasisInvalid, func(f *admissionFixtureReader, _ *AdmissionPolicy, _ time.Time) {
			f.before.Basis.OccupancyDigest = "bad"
		}},
		{"floor mismatch", admissionBasisInvalid, func(f *admissionFixtureReader, _ *AdmissionPolicy, _ time.Time) { f.before.Basis.DurableFloor++ }},
		{"duplicate durable worker", admissionBasisInvalid, func(f *admissionFixtureReader, _ *AdmissionPolicy, _ time.Time) {
			f.before.Workers[1] = f.before.Workers[0]
		}},
		{"duplicate durable claim", admissionBasisInvalid, func(f *admissionFixtureReader, _ *AdmissionPolicy, _ time.Time) {
			f.before.UnlinkedClaims = append(f.before.UnlinkedClaims, "claim-1")
			f.before.Basis.DurableFloor++
		}},
		{"malformed durable member", admissionBasisInvalid, func(f *admissionFixtureReader, _ *AdmissionPolicy, _ time.Time) { f.before.Workers[0].ID = "" }},
		{"duplicate scan worker", admissionInventoryIncomplete, func(f *admissionFixtureReader, _ *AdmissionPolicy, _ time.Time) {
			f.inventory.Workers[1] = f.inventory.Workers[0]
		}},
		{"stale runtime generation", admissionInventoryIncomplete, func(f *admissionFixtureReader, _ *AdmissionPolicy, _ time.Time) {
			f.inventory.Workers[0].Generation = "old"
		}},
		{"missing runtime generation", admissionInventoryIncomplete, func(f *admissionFixtureReader, _ *AdmissionPolicy, _ time.Time) {
			f.inventory.Workers[0].Generation = ""
		}},
		{"unlinked local runtime", admissionInventoryIncomplete, func(f *admissionFixtureReader, _ *AdmissionPolicy, _ time.Time) {
			f.inventory.Workers[2].Owner = "db-a"
			f.inventory.Workers[2].ID = "not-in-db"
		}},
		{"runtime for unconfirmed local seed", admissionInventoryIncomplete, func(f *admissionFixtureReader, _ *AdmissionPolicy, _ time.Time) {
			f.inventory.Workers[2] = LogicalWorker{Owner: "db-a", ID: "unstarted", Generation: "unknown-launch"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, p, f, t0, clock := admissionFixture()
			tc.edit(f, &p, t0)
			o := ObserveAdmission(t.Context(), id, p, f, clock)
			c, ok := o.CapacityFor(id, p.WindowID, t0.Add(4*time.Second))
			if ok || c.Complete || o.Reason != tc.reason {
				t.Fatalf("want %s and no capacity, got %+v %+v", tc.reason, o, c)
			}
		})
	}
}

func TestAdmissionObservationFencesExpiryAndIncarnation(t *testing.T) {
	id, p, f, t0, clock := admissionFixture()
	o := ObserveAdmission(t.Context(), id, p, f, clock)
	if _, ok := o.CapacityFor(id, p.WindowID, t0.Add(9*time.Second)); !ok {
		t.Fatal("fresh reading refused")
	}
	for _, tc := range []struct {
		name     string
		identity AdmissionIdentity
		window   string
		now      time.Time
	}{
		{"expired", id, p.WindowID, t0.Add(10 * time.Second)},
		{"before observation", id, p.WindowID, t0.Add(time.Second)},
		{"clock regressed after completed collection", id, p.WindowID, t0.Add(3 * time.Second)},
		{"wrong window", id, "other", t0.Add(4 * time.Second)},
		{"wrong daemon", AdmissionIdentity{id.HostID, "daemon-b", id.DatabaseIncarnation}, p.WindowID, t0.Add(4 * time.Second)},
		{"wrong DB", AdmissionIdentity{id.HostID, id.DaemonIncarnation, "db-b"}, p.WindowID, t0.Add(4 * time.Second)},
		{"wrong host", AdmissionIdentity{"other", id.DaemonIncarnation, id.DatabaseIncarnation}, p.WindowID, t0.Add(4 * time.Second)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if c, ok := o.CapacityFor(tc.identity, tc.window, tc.now); ok || c.Complete {
				t.Fatalf("stale capacity %+v", c)
			}
		})
	}
}

func TestObserveAdmissionCanceledAndUnconfigured(t *testing.T) {
	id, p, f, _, clock := admissionFixture()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if o := ObserveAdmission(ctx, id, p, f, clock); o.Reason != admissionUnavailable || f.reads != 0 || f.scans != 0 {
		t.Fatalf("canceled observation %+v", o)
	}
	if o := ObserveAdmission(t.Context(), id, p, nil, clock); o.Reason != admissionUnavailable {
		t.Fatalf("nil source %+v", o)
	}
	p.MaxWorkers = 0
	if o := ObserveAdmission(t.Context(), id, p, f, clock); o.Reason != admissionUnavailable || f.reads != 0 {
		t.Fatalf("unconfigured cap %+v", o)
	}
}
