package capacityobs

import (
	"errors"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

var (
	now = time.Date(2026, 12, 29, 1, 0, 0, 0, time.UTC)
	// policy is a test policy; nothing in the daemon sets one yet.
	policy = Policy{MaxAge: 5 * time.Minute, CPUPercent: 90, MemoryPercent: 90, DiskPercent: 95, IOPercent: 50, SessionSlots: 4}
)

func iptr(v int) *int { return &v }

// daemonReading is the only host reading AO produces today: the daemon's own
// SystemMemory and nothing else.
func daemonReading(cpu, usedPercent float64) HostReading {
	return HostReading{HostID: "h1", SampledAt: now, System: domain.SystemMemory{TotalBytes: 100, AvailableBytes: uint64(100 - usedPercent), CPUPercent: cpu, CPUMeasured: true}}
}

func fullReading(cpu, usedPercent float64) HostReading {
	r := daemonReading(cpu, usedPercent)
	r.ActiveSessions, r.DiskUsedPercent, r.IOPressurePercent = iptr(2), ptr(10), ptr(5)
	return r
}

func TestHost(t *testing.T) {
	saturated := Host(fullReading(95, 40), nil, policy, now)
	tests := []struct {
		name     string
		reading  HostReading
		prev     *HostObservation
		policy   Policy
		fresh    Freshness
		coverage Coverage
		status   State
		reasons  []string
	}{
		{name: "nothing measured is missing, never healthy", reading: HostReading{HostID: "h1"}, fresh: FreshnessUnknown, coverage: CoverageMissing, status: StateUnknown, reasons: []string{ReasonUnavailable}},
		{name: "the daemon reading alone is partial", reading: daemonReading(30, 40), fresh: FreshnessFresh, coverage: CoveragePartial, status: StateUnknown, reasons: []string{ReasonUnavailable}},
		{name: "every dimension measured within limits", reading: fullReading(30, 40), fresh: FreshnessFresh, coverage: CoverageComplete, status: StateAvailable},
		{name: "saturated", reading: fullReading(95, 40), fresh: FreshnessFresh, coverage: CoverageComplete, status: StateSaturated},
		{name: "a measured saturation counts even when other dimensions are missing", reading: daemonReading(95, 40), fresh: FreshnessFresh, coverage: CoveragePartial, status: StateSaturated, reasons: []string{ReasonUnavailable}},
		{name: "stale", reading: shifted(daemonReading(95, 40), -10*time.Minute), fresh: FreshnessStale, coverage: CoveragePartial, status: StateUnknown, reasons: []string{ReasonStale, ReasonUnavailable}},
		{name: "not timestamped", reading: untimestamped(), fresh: FreshnessUnknown, coverage: CoveragePartial, status: StateUnknown, reasons: []string{ReasonNotTimestamped, ReasonUnavailable}},
		{name: "timestamp in the future", reading: shifted(daemonReading(30, 40), time.Minute), fresh: FreshnessUnknown, coverage: CoveragePartial, status: StateUnknown, reasons: []string{ReasonClockSkew, ReasonUnavailable}},
		{name: "no freshness policy", reading: fullReading(30, 40), policy: Policy{CPUPercent: 90, MemoryPercent: 90, DiskPercent: 95, IOPercent: 50, SessionSlots: 4}, fresh: FreshnessUnknown, coverage: CoverageComplete, status: StateUnknown, reasons: []string{ReasonNoFreshnessPolicy}},
		{name: "unmeasured CPU is unknown, not idle", reading: unmeasuredCPU(), fresh: FreshnessFresh, coverage: CoveragePartial, status: StateUnknown, reasons: []string{ReasonUnavailable}},
		{name: "unsupported platform memory is unknown", reading: noMemory(), fresh: FreshnessFresh, coverage: CoveragePartial, status: StateUnknown, reasons: []string{ReasonUnavailable}},
		{name: "no threshold configured", reading: fullReading(30, 40), policy: Policy{MaxAge: 5 * time.Minute, MemoryPercent: 90, DiskPercent: 95, IOPercent: 50, SessionSlots: 4}, fresh: FreshnessFresh, coverage: CoverageComplete, status: StateUnknown, reasons: []string{ReasonLimitMissing}},
		{name: "invalid measurement", reading: invalidDisk(), fresh: FreshnessFresh, coverage: CoveragePartial, status: StateUnknown, reasons: []string{ReasonInvalid}},
		{name: "session slots full", reading: slotsFull(), fresh: FreshnessFresh, coverage: CoveragePartial, status: StateSaturated, reasons: []string{ReasonUnavailable}},
		{name: "recovered", reading: fullReading(30, 40), prev: &saturated, fresh: FreshnessFresh, coverage: CoverageComplete, status: StateAvailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := tt.policy
			if p == (Policy{}) {
				p = policy
			}
			got := Host(tt.reading, tt.prev, p, now)
			if got.HostID != "h1" || got.Freshness != tt.fresh || got.Coverage != tt.coverage || got.Status != tt.status || !slices.Equal(got.Reasons, tt.reasons) {
				t.Fatalf("got freshness=%s coverage=%s status=%s reasons=%v, want %s %s %s %v", got.Freshness, got.Coverage, got.Status, got.Reasons, tt.fresh, tt.coverage, tt.status, tt.reasons)
			}
			for _, s := range []Signal{got.CPU, got.Memory, got.IO, got.Disk, got.Sessions} {
				if s.Value == nil && (s.State != StateUnknown || s.Reason == "") {
					t.Fatalf("unmeasured dimension claims %s (%s)", s.State, s.Reason)
				}
				if got.Freshness != FreshnessFresh && s.Value != nil && s.State != StateUnknown {
					t.Fatalf("non-fresh reading claims %s", s.State)
				}
			}
			switch tt.name {
			case "saturated":
				if got.CPU.State != StateSaturated || got.Memory.State != StateAvailable || !got.ObservedAt.Equal(now) {
					t.Fatalf("cpu=%s memory=%s at=%v", got.CPU.State, got.Memory.State, got.ObservedAt)
				}
			case "stale":
				if got.CPU.Value == nil || *got.CPU.Value != 95 {
					t.Fatalf("stale value dropped: %+v", got.CPU)
				}
			case "not timestamped":
				if got.ObservedAt != nil {
					t.Fatalf("zero sample time reported as %v", got.ObservedAt)
				}
			case "unmeasured CPU is unknown, not idle":
				if got.CPU.Value != nil || got.Memory.State != StateAvailable {
					t.Fatalf("cpu=%+v memory=%+v", got.CPU, got.Memory)
				}
			case "unsupported platform memory is unknown":
				if got.Memory.Value != nil || got.CPU.State != StateAvailable {
					t.Fatalf("memory=%+v cpu=%+v", got.Memory, got.CPU)
				}
			case "no threshold configured":
				if got.CPU.State != StateUnknown || got.CPU.Value == nil || *got.CPU.Value != 30 || got.Memory.State != StateAvailable {
					t.Fatalf("cpu=%+v memory=%+v", got.CPU, got.Memory)
				}
			case "invalid measurement":
				if got.Disk.Value != nil || got.Disk.Reason != ReasonInvalid {
					t.Fatalf("disk=%+v", got.Disk)
				}
			case "session slots full":
				if got.Sessions.State != StateSaturated || got.Sessions.Unit != UnitCount {
					t.Fatalf("sessions=%+v", got.Sessions)
				}
			case "recovered":
				if !got.CPU.Recovered || got.Memory.Recovered {
					t.Fatalf("cpu recovered=%v memory recovered=%v", got.CPU.Recovered, got.Memory.Recovered)
				}
			}
			if tt.prev == nil && (got.CPU.Recovered || got.Memory.Recovered) {
				t.Fatalf("recovered without a previous observation")
			}
		})
	}
}

func shifted(r HostReading, d time.Duration) HostReading {
	r.SampledAt = r.SampledAt.Add(d)
	return r
}

func untimestamped() HostReading {
	r := daemonReading(30, 40)
	r.SampledAt = time.Time{}
	return r
}

func invalidDisk() HostReading {
	r := fullReading(30, 40)
	r.DiskUsedPercent = ptr(math.NaN())
	return r
}

func unmeasuredCPU() HostReading {
	r := daemonReading(0, 40)
	r.System.CPUMeasured = false
	return r
}

func noMemory() HostReading {
	r := daemonReading(30, 40)
	r.System.TotalBytes, r.System.AvailableBytes = 0, 0
	return r
}

func slotsFull() HostReading {
	r := daemonReading(30, 40)
	r.ActiveSessions = iptr(4)
	return r
}

func TestHostDoesNotAliasItsInput(t *testing.T) {
	disk := 10.0
	r := daemonReading(30, 40)
	r.DiskUsedPercent = &disk
	got := Host(r, nil, policy, now)
	disk = 99
	if got.Disk.Value == &disk || *got.Disk.Value != 10 || r.System.CPUPercent != 30 {
		t.Fatalf("observation shares memory with its reading: %+v", got.Disk)
	}
}

func TestQuota(t *testing.T) {
	limited := Quota(quota(&domain.AgentAccountLimits{FetchedAt: now, Windows: []domain.AgentAccountLimitWindow{{ID: "five_hour", UsedPercent: 100, ResetsAt: ptrTime(now.Add(time.Hour))}}}), nil, policy, now)
	tests := []struct {
		name     string
		reading  QuotaReading
		prev     *QuotaObservation
		policy   Policy
		fresh    Freshness
		coverage Coverage
		state    State
		peak     *float64
		reasons  []string
	}{
		{name: "signed in without a limits reading is unknown", reading: quota(nil), coverage: CoverageMissing, state: StateUnknown, reasons: []string{ReasonNotRead}},
		{name: "signed out", reading: failed(ports.ErrAgentAccountSignedOut), coverage: CoverageMissing, state: StateUnknown, reasons: []string{ReasonSignedOut}},
		{name: "rate limited read", reading: problem(domain.AgentAccountProblemRateLimited), coverage: CoverageMissing, state: StateUnknown, reasons: []string{"rate_limited"}},
		{name: "per-token account has no limits and no capacity claim", reading: failed(ports.ErrAgentAccountNoLimits), coverage: CoverageMissing, state: StateUnknown, reasons: []string{ReasonPerTokenAccount}},
		{name: "limits of another login", reading: failed(ports.ErrAgentAccountLimitsUnverified), coverage: CoverageMissing, state: StateUnknown, reasons: []string{ReasonLoginMismatch}},
		{name: "failed read", reading: failed(errors.New("claude could not fetch its usage limits")), coverage: CoverageMissing, state: StateUnknown, reasons: []string{ReasonReadFailed}},
		{name: "no windows", reading: quota(&domain.AgentAccountLimits{FetchedAt: now}), fresh: FreshnessFresh, coverage: CoverageMissing, state: StateUnknown, reasons: []string{ReasonNoWindows}},
		{name: "complete and within limits", reading: quota(&domain.AgentAccountLimits{FetchedAt: now, Windows: windows(40, 70)}), fresh: FreshnessFresh, coverage: CoverageComplete, state: StateAvailable, peak: ptr(70)},
		{name: "quota limited", reading: quota(&domain.AgentAccountLimits{FetchedAt: now, Windows: windows(100, 70)}), fresh: FreshnessFresh, coverage: CoverageComplete, state: StateQuotaLimited, peak: ptr(100), reasons: []string{ReasonMeterExhausted}},
		{name: "reached scope without a window", reading: quota(&domain.AgentAccountLimits{FetchedAt: now, Windows: windows(40, 70)[:1], ReachedScopes: []string{"opus"}}), fresh: FreshnessFresh, coverage: CoverageComplete, state: StateQuotaLimited, peak: ptr(100), reasons: []string{ReasonMeterExhausted}},
		{name: "incomplete reading is partial", reading: quota(&domain.AgentAccountLimits{FetchedAt: now, Windows: windows(40, 70), Incomplete: true}), fresh: FreshnessFresh, coverage: CoveragePartial, state: StateUnknown, peak: ptr(70), reasons: []string{ReasonIncomplete}},
		{name: "invalid window is partial", reading: quota(&domain.AgentAccountLimits{FetchedAt: now, Windows: append(windows(40, 0)[:1], domain.AgentAccountLimitWindow{ID: "seven_day", UsedPercent: 140})}), fresh: FreshnessFresh, coverage: CoveragePartial, state: StateUnknown, peak: ptr(40), reasons: []string{ReasonInvalidWindow, ReasonIncomplete}},
		{name: "all windows invalid is missing", reading: quota(&domain.AgentAccountLimits{FetchedAt: now, Windows: []domain.AgentAccountLimitWindow{{ID: "a", UsedPercent: math.NaN()}}}), fresh: FreshnessFresh, coverage: CoverageMissing, state: StateUnknown, reasons: []string{ReasonInvalidWindow}},
		{name: "stale", reading: quota(&domain.AgentAccountLimits{FetchedAt: now.Add(-time.Hour), Windows: windows(100, 70)}), fresh: FreshnessStale, coverage: CoverageComplete, state: StateUnknown, peak: ptr(100), reasons: []string{ReasonStale}},
		{name: "not timestamped", reading: quota(&domain.AgentAccountLimits{Windows: windows(40, 70)}), fresh: FreshnessUnknown, coverage: CoverageComplete, state: StateUnknown, peak: ptr(70), reasons: []string{ReasonNotTimestamped}},
		{name: "a full window whose reset passed no longer limits", reading: quota(&domain.AgentAccountLimits{FetchedAt: now, Windows: []domain.AgentAccountLimitWindow{{ID: "five_hour", UsedPercent: 100, ResetsAt: ptrTime(now.Add(-time.Minute))}}}), fresh: FreshnessFresh, coverage: CoverageComplete, state: StateAvailable, peak: ptr(100)},
		{name: "a full window with no reset time still limits", reading: quota(&domain.AgentAccountLimits{FetchedAt: now, Windows: []domain.AgentAccountLimitWindow{{ID: "a", UsedPercent: 100}}}), fresh: FreshnessFresh, coverage: CoverageComplete, state: StateQuotaLimited, peak: ptr(100), reasons: []string{ReasonMeterExhausted}},
		{name: "recovered", reading: quota(&domain.AgentAccountLimits{FetchedAt: now, Windows: windows(40, 70)}), prev: &limited, fresh: FreshnessFresh, coverage: CoverageComplete, state: StateAvailable, peak: ptr(70)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := tt.policy
			if p == (Policy{}) {
				p = policy
			}
			got := Quota(tt.reading, tt.prev, p, now)
			if tt.fresh == "" {
				tt.fresh = FreshnessUnknown
			}
			if got.AccountID != "a1" || got.Provider != domain.AgentAccountProviderClaude || got.Freshness != tt.fresh || got.Coverage != tt.coverage || got.State != tt.state || !slices.Equal(got.Reasons, tt.reasons) || !equalPeak(got.PeakUsedPercent, tt.peak) {
				t.Fatalf("got freshness=%s coverage=%s state=%s peak=%v reasons=%v, want %s %s %s %v %v", got.Freshness, got.Coverage, got.State, got.PeakUsedPercent, got.Reasons, tt.fresh, tt.coverage, tt.state, tt.peak, tt.reasons)
			}
			if want := tt.prev != nil && tt.state == StateAvailable; got.Recovered != want {
				t.Fatalf("recovered=%v, want %v", got.Recovered, want)
			}
			if tt.state == StateAvailable && (tt.coverage != CoverageComplete || tt.fresh != FreshnessFresh) {
				t.Fatalf("test claims availability from %s %s evidence", tt.coverage, tt.fresh)
			}
		})
	}
}

func ptrTime(at time.Time) *time.Time { return &at }

func quota(limits *domain.AgentAccountLimits) QuotaReading {
	return QuotaReading{AccountID: "a1", Provider: domain.AgentAccountProviderClaude, Limits: limits}
}

func failed(err error) QuotaReading {
	r := quota(nil)
	r.Err = err
	return r
}

func problem(kind domain.AgentAccountProblemKind) QuotaReading {
	r := failed(errors.New("HTTP 429"))
	r.Problem = kind
	return r
}

// windows returns a five-hour and a weekly window; both reset in an hour.
func windows(fiveHour, weekly float64) []domain.AgentAccountLimitWindow {
	return []domain.AgentAccountLimitWindow{
		{ID: "five_hour", Label: "Session (5h)", DurationMinutes: 300, UsedPercent: fiveHour, ResetsAt: ptrTime(now.Add(time.Hour))},
		{ID: "seven_day", UsedPercent: weekly},
	}
}

func equalPeak(got, want *float64) bool {
	return got == nil && want == nil || got != nil && want != nil && *got == *want
}

func TestQuotaFromReadings(t *testing.T) {
	readings := []domain.AgentLimitReading{
		{AccountID: "a1", Provider: domain.AgentAccountProviderClaude, WindowID: "five_hour", Label: "Session (5h)", UsedPercent: 100, ResetsAt: ptrTime(now.Add(time.Hour)), ReadAt: now.Add(-3 * time.Minute)},
		{AccountID: "a2", Provider: domain.AgentAccountProviderClaude, WindowID: "seven_day", UsedPercent: 100, ReadAt: now},
		{AccountID: "a1", Provider: domain.AgentAccountProviderClaude, WindowID: "five_hour", Label: "Session (5h)", UsedPercent: 40, ResetsAt: ptrTime(now.Add(time.Hour)), ReadAt: now.Add(-2 * time.Minute)},
		{AccountID: "a1", Provider: domain.AgentAccountProviderCodex, WindowID: "seven_day", UsedPercent: 100, ReadAt: now},
		{AccountID: "a1", Provider: domain.AgentAccountProviderClaude, WindowID: "seven_day", UsedPercent: 70, ReadAt: now.Add(-time.Minute)},
	}
	older := QuotaFromReadings("a1", domain.AgentAccountProviderClaude, readings[:1], nil, policy, now)
	if older.State != StateQuotaLimited || !slices.Equal(older.Reasons, []string{ReasonMeterExhausted}) {
		t.Fatalf("single exhausted reading: %+v", older)
	}
	got := QuotaFromReadings("a1", domain.AgentAccountProviderClaude, readings, &older, policy, now)
	if got.State != StateAvailable || got.Coverage != CoverageComplete || !got.Recovered || !equalPeak(got.PeakUsedPercent, ptr(70)) || got.ObservedAt == nil || !got.ObservedAt.Equal(now.Add(-time.Minute)) {
		t.Fatalf("got %+v", got)
	}
	none := QuotaFromReadings("a9", domain.AgentAccountProviderClaude, readings, nil, policy, now)
	if none.State != StateUnknown || none.Coverage != CoverageMissing || none.PeakUsedPercent != nil || !slices.Equal(none.Reasons, []string{ReasonNoWindows, ReasonNotTimestamped}) {
		t.Fatalf("other account's readings leaked: %+v", none)
	}
}
