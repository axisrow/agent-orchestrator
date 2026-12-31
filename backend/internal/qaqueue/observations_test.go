package qaqueue

import (
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/capacityobs"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

var observedAt = time.Date(2026, time.December, 29, 12, 0, 0, 0, time.UTC)

func hostReading(h fakeHost, at time.Time, cpu float64, sessions int) capacityobs.HostReading {
	return capacityobs.HostReading{
		HostID:         h.ID,
		SampledAt:      at,
		System:         domain.SystemMemory{TotalBytes: 128, AvailableBytes: 96, CPUMeasured: true, CPUPercent: cpu},
		ActiveSessions: &sessions,
	}
}

func assertSignal(t *testing.T, name string, got capacityobs.Signal, want capacityobs.Signal) {
	t.Helper()
	if got.State != want.State || got.Freshness != want.Freshness || got.Reason != want.Reason || got.Recovered != want.Recovered {
		t.Fatalf("%s: state=%s freshness=%s reason=%s recovered=%v, want %s %s %s %v", name, got.State, got.Freshness, got.Reason, got.Recovered, want.State, want.Freshness, want.Reason, want.Recovered)
	}
	if (got.Value == nil) != (want.Value == nil) || (want.Value != nil && *got.Value != *want.Value) {
		t.Fatalf("%s: value=%v, want %v", name, deref(got.Value), deref(want.Value))
	}
}

func deref(v *float64) any {
	if v == nil {
		return nil
	}
	return *v
}

func TestStaleReadingHoldsOnlyItsOwnHost(t *testing.T) {
	// Only normalization is observable here. Launch refusal remains BLOCKED (STALE-1).
	t.Run("fresh peer across a stale sample", func(t *testing.T) {
		peer, other := hostOf("macos"), hostOf("windows")
		policy := capacityobs.Policy{MaxAge: 30 * time.Second, CPUPercent: 90, MemoryPercent: 90, DiskPercent: 90, IOPercent: 90, SessionSlots: peer.Slots - peer.Reserved}
		// Supply synthetic disk and IO values so missing signals cannot mask a stale hold.
		reading := hostReading(peer, observedAt, 20, 1)
		disk, io := 40.0, 10.0
		reading.DiskUsedPercent, reading.IOPressurePercent = &disk, &io
		before := capacityobs.Host(reading, nil, policy, observedAt)
		if before.HostID != peer.ID || before.Freshness != capacityobs.FreshnessFresh || before.Status != capacityobs.StateAvailable || len(before.Reasons) != 0 {
			t.Fatalf("fresh peer: %+v", before)
		}

		late := hostReading(other, observedAt.Add(-2*time.Minute), 95, other.Slots-other.Reserved)
		late.DiskUsedPercent, late.IOPressurePercent = &disk, &io
		stale := capacityobs.Host(late, nil, policy, observedAt)
		if stale.HostID != other.ID || stale.Freshness != capacityobs.FreshnessStale || stale.Status != capacityobs.StateUnknown || !slices.Equal(stale.Reasons, []string{capacityobs.ReasonStale}) {
			t.Fatalf("stale host: %+v", stale)
		}
		after := capacityobs.Host(reading, &before, policy, observedAt)
		if !reflect.DeepEqual(after, before) {
			t.Fatalf("fresh peer changed after stale %s: before=%+v after=%+v", other.ID, before, after)
		}
	})

	for i, h := range fakeHosts() {
		policy := capacityobs.Policy{MaxAge: 30 * time.Second, CPUPercent: 90, MemoryPercent: 90, DiskPercent: 90, IOPercent: 90, SessionSlots: h.Slots - h.Reserved}
		cpu := 20 + float64(i)*10
		capacity := float64(h.Slots - h.Reserved)
		within := func(v float64) capacityobs.Signal {
			return capacityobs.Signal{Value: &v, State: capacityobs.StateAvailable, Freshness: capacityobs.FreshnessFresh, Reason: capacityobs.ReasonWithinLimit}
		}
		staleSignal := func(v float64) capacityobs.Signal {
			return capacityobs.Signal{Value: &v, State: capacityobs.StateUnknown, Freshness: capacityobs.FreshnessStale, Reason: capacityobs.ReasonStale}
		}
		unmeasured := capacityobs.Signal{State: capacityobs.StateUnknown, Freshness: capacityobs.FreshnessUnknown, Reason: capacityobs.ReasonUnavailable}

		fresh := capacityobs.Host(hostReading(h, observedAt, cpu, 0), nil, policy, observedAt)
		assertSignal(t, h.ID+" fresh cpu", fresh.CPU, within(cpu))
		assertSignal(t, h.ID+" fresh memory", fresh.Memory, within(25))
		assertSignal(t, h.ID+" fresh sessions", fresh.Sessions, within(0))
		assertSignal(t, h.ID+" fresh disk", fresh.Disk, unmeasured)
		if fresh.Freshness != capacityobs.FreshnessFresh || fresh.Coverage != capacityobs.CoveragePartial || fresh.Status != capacityobs.StateUnknown || !slices.Equal(fresh.Reasons, []string{capacityobs.ReasonUnavailable}) {
			t.Fatalf("%s fresh: freshness=%s coverage=%s status=%s reasons=%v, want no availability while disk and IO are unmeasured", h.ID, fresh.Freshness, fresh.Coverage, fresh.Status, fresh.Reasons)
		}

		stale := capacityobs.Host(hostReading(h, observedAt.Add(-2*time.Minute), cpu, 0), nil, policy, observedAt)
		assertSignal(t, h.ID+" stale cpu", stale.CPU, staleSignal(cpu))
		assertSignal(t, h.ID+" stale sessions", stale.Sessions, staleSignal(0))
		if stale.Freshness != capacityobs.FreshnessStale || stale.Status != capacityobs.StateUnknown {
			t.Fatalf("%s stale: freshness=%s status=%s, want stale and unknown", h.ID, stale.Freshness, stale.Status)
		}

		future := capacityobs.Host(hostReading(h, observedAt.Add(time.Second), cpu, 0), nil, policy, observedAt)
		assertSignal(t, h.ID+" future cpu", future.CPU, capacityobs.Signal{Value: &cpu, State: capacityobs.StateUnknown, Freshness: capacityobs.FreshnessUnknown, Reason: capacityobs.ReasonClockSkew})
		if future.Freshness != capacityobs.FreshnessUnknown {
			t.Fatalf("%s read from the future: freshness=%s, want unknown", h.ID, future.Freshness)
		}

		none := capacityobs.Host(capacityobs.HostReading{HostID: h.ID}, nil, policy, observedAt)
		assertSignal(t, h.ID+" unread cpu", none.CPU, unmeasured)
		if none.Freshness != capacityobs.FreshnessUnknown || none.Coverage != capacityobs.CoverageMissing {
			t.Fatalf("%s unread: freshness=%s coverage=%s, want unknown and missing", h.ID, none.Freshness, none.Coverage)
		}

		full := capacityobs.Host(hostReading(h, observedAt, cpu, h.Slots-h.Reserved), nil, policy, observedAt)
		assertSignal(t, h.ID+" full sessions", full.Sessions, capacityobs.Signal{Value: &capacity, State: capacityobs.StateSaturated, Freshness: capacityobs.FreshnessFresh, Reason: capacityobs.ReasonAtLimit})
		if full.Status != capacityobs.StateSaturated {
			t.Fatalf("%s at its slot cap: status=%s, want saturated", h.ID, full.Status)
		}
		recovered := capacityobs.Host(hostReading(h, observedAt, cpu, 0), &full, policy, observedAt)
		assertSignal(t, h.ID+" recovered sessions", recovered.Sessions, capacityobs.Signal{Value: new(float64), State: capacityobs.StateAvailable, Freshness: capacityobs.FreshnessFresh, Reason: capacityobs.ReasonWithinLimit, Recovered: true})
	}
}
