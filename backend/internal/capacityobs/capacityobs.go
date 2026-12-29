// Package capacityobs normalizes read-only host capacity and account quota
// observations for placement. It reads nothing itself: callers pass readings
// that already exist and get evidence with explicit freshness, coverage and
// reason states. It never launches, schedules or changes an account, and a
// measurement its source did not provide stays unknown.
package capacityobs

import (
	"errors"
	"math"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// State is what an observation shows.
type State string

// Observation states.
const (
	StateUnknown      State = "unknown"
	StateAvailable    State = "available"
	StateSaturated    State = "saturated"
	StateQuotaLimited State = "quota_limited"
)

// Freshness is how far a reading's timestamp can be trusted at read time.
type Freshness string

// Freshness values.
const (
	FreshnessUnknown Freshness = "unknown"
	FreshnessStale   Freshness = "stale"
	FreshnessFresh   Freshness = "fresh"
)

// Coverage is how much of what a source should measure it did measure.
type Coverage string

// Coverage values.
const (
	CoverageMissing  Coverage = "missing"
	CoveragePartial  Coverage = "partial"
	CoverageComplete Coverage = "complete"
)

// Reason codes are stable, display-safe explanations.
const (
	ReasonUnavailable       = "unavailable"
	ReasonInvalid           = "invalid"
	ReasonNotTimestamped    = "not_timestamped"
	ReasonClockSkew         = "timestamp_in_future"
	ReasonNoFreshnessPolicy = "freshness_policy_missing"
	ReasonStale             = "stale"
	ReasonLimitMissing      = "limit_missing"
	ReasonWithinLimit       = "within_limit"
	ReasonAtLimit           = "at_limit"
	ReasonNotRead           = "limits_not_read"
	ReasonReadFailed        = "limits_read_failed"
	ReasonSignedOut         = "signed_out"
	ReasonNoWindows         = "no_windows"
	ReasonInvalidWindow     = "invalid_window"
	ReasonIncomplete        = "incomplete_reading"
	ReasonMeterExhausted    = "meter_exhausted"
	ReasonResetUnconfirmed  = "reset_unconfirmed"
)

// Units of a Signal's value.
const (
	UnitPercent = "percent"
	UnitCount   = "count"
)

// Policy bounds what an observation may claim.
type Policy struct {
	// MaxAge is how long a reading stays fresh; zero leaves freshness unknown.
	MaxAge time.Duration
	// Saturation thresholds in percent of the host; zero leaves that dimension unclassified.
	CPUPercent, MemoryPercent, DiskPercent, IOPercent float64
	// SessionSlots is the host's cap on its own running workers; zero is unconfigured.
	SessionSlots int
}

// Signal is one dimension of a host observation. A nil Value is a measurement
// the source did not provide; a non-nil zero is a measured zero. A stale value
// is kept as evidence but claims no State.
type Signal struct {
	Value     *float64
	Unit      string
	State     State
	Freshness Freshness
	Reason    string
	Recovered bool
}

func ptr(v float64) *float64 { return &v }

func freshness(at, now time.Time, maxAge time.Duration) (Freshness, string) {
	switch {
	case at.IsZero():
		return FreshnessUnknown, ReasonNotTimestamped
	case at.After(now):
		return FreshnessUnknown, ReasonClockSkew
	case maxAge <= 0:
		return FreshnessUnknown, ReasonNoFreshnessPolicy
	case now.Sub(at) > maxAge:
		return FreshnessStale, ReasonStale
	}
	return FreshnessFresh, ""
}

// newSignal classifies one measurement against the limit it saturates at.
func newSignal(prev *Signal, value *float64, unit string, at, now time.Time, policy Policy, limit float64) Signal {
	s := Signal{Unit: unit, State: StateUnknown, Freshness: FreshnessUnknown, Reason: ReasonUnavailable}
	if value == nil {
		return s
	}
	v := *value
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		s.Reason = ReasonInvalid
		return s
	}
	s.Value = ptr(v)
	if s.Freshness, s.Reason = freshness(at, now, policy.MaxAge); s.Freshness != FreshnessFresh {
		return s
	}
	switch {
	case limit <= 0:
		s.Reason = ReasonLimitMissing
	case v >= limit:
		s.State, s.Reason = StateSaturated, ReasonAtLimit
	default:
		s.State, s.Reason = StateAvailable, ReasonWithinLimit
		s.Recovered = prev != nil && prev.State == StateSaturated
	}
	return s
}

// summarize derives coverage and status; the reasons name every dimension
// that claims nothing.
func summarize(signals ...Signal) (Coverage, State, []string) {
	measured, claimed, saturated, reasons, seen := 0, 0, false, []string{}, map[string]bool{}
	for _, s := range signals {
		if s.Value != nil {
			measured++
		}
		if s.State != StateUnknown {
			claimed++
		}
		saturated = saturated || s.State == StateSaturated
		if s.State == StateUnknown && !seen[s.Reason] {
			seen[s.Reason] = true
			reasons = append(reasons, s.Reason)
		}
	}
	coverage := CoveragePartial
	if measured == 0 {
		coverage = CoverageMissing
	} else if measured == len(signals) {
		coverage = CoverageComplete
	}
	status := StateUnknown
	switch {
	case saturated:
		status = StateSaturated
	case claimed == len(signals):
		status = StateAvailable
	}
	return coverage, status, reasons
}

// HostReading is what existing sources measured on one host at one moment.
type HostReading struct {
	HostID    string
	SampledAt time.Time
	// System is the daemon's own reading (usage.MemoryReader.SystemMemory).
	System domain.SystemMemory
	// ActiveSessions counts the host's live workers; nil when nobody counted.
	ActiveSessions *int
	// DiskUsedPercent and IOPressurePercent have no producer in this
	// repository yet, so they stay nil until a trusted host component reports them.
	DiskUsedPercent   *float64
	IOPressurePercent *float64
}

// HostObservation is normalized read-only evidence about one host's physical
// capacity and session pressure. Account quotas are a QuotaObservation.
type HostObservation struct {
	HostID     string
	ObservedAt *time.Time
	Freshness  Freshness
	Coverage   Coverage
	Status     State
	Reasons    []string
	CPU        Signal
	Memory     Signal
	IO         Signal
	Disk       Signal
	Sessions   Signal
}

// Host normalizes one host reading. prev is the host's previous observation,
// nil when there is none.
func Host(reading HostReading, prev *HostObservation, policy Policy, now time.Time) HostObservation {
	var cpu, memory, sessions *float64
	if reading.System.CPUMeasured {
		cpu = ptr(reading.System.CPUPercent)
	}
	if total := reading.System.TotalBytes; total > 0 && reading.System.AvailableBytes <= total {
		memory = ptr(100 - float64(reading.System.AvailableBytes)/float64(total)*100)
	}
	if reading.ActiveSessions != nil {
		sessions = ptr(float64(*reading.ActiveSessions))
	}
	var before [5]*Signal
	if prev != nil {
		before = [5]*Signal{&prev.CPU, &prev.Memory, &prev.IO, &prev.Disk, &prev.Sessions}
	}
	at, slots := reading.SampledAt, float64(policy.SessionSlots)
	signals := []Signal{
		newSignal(before[0], cpu, UnitPercent, at, now, policy, policy.CPUPercent),
		newSignal(before[1], memory, UnitPercent, at, now, policy, policy.MemoryPercent),
		newSignal(before[2], reading.IOPressurePercent, UnitPercent, at, now, policy, policy.IOPercent),
		newSignal(before[3], reading.DiskUsedPercent, UnitPercent, at, now, policy, policy.DiskPercent),
		newSignal(before[4], sessions, UnitCount, at, now, policy, slots),
	}
	out := HostObservation{HostID: reading.HostID, CPU: signals[0], Memory: signals[1], IO: signals[2], Disk: signals[3], Sessions: signals[4]}
	if !at.IsZero() {
		out.ObservedAt = &at
	}
	out.Freshness, _ = freshness(at, now, policy.MaxAge)
	out.Coverage, out.Status, out.Reasons = summarize(signals...)
	return out
}

// QuotaReading is one account's provider-reported limits as the account
// service already holds them. Sign-in is identity, not quota: it is no input
// here, so it can never make an account look available.
type QuotaReading struct {
	AccountID string
	Provider  domain.AgentAccountProvider
	// Limits is the provider's own usage report; nil when it could not be read.
	Limits *domain.AgentAccountLimits
	// Err is why Limits is nil.
	Err error
}

// QuotaObservation is normalized read-only evidence about one account's
// provider limits. It is advisory and authorizes nothing.
type QuotaObservation struct {
	AccountID       string
	Provider        domain.AgentAccountProvider
	ObservedAt      *time.Time
	Freshness       Freshness
	Coverage        Coverage
	State           State
	PeakUsedPercent *float64
	Recovered       bool
	Reasons         []string
}

// Quota normalizes one account's limits. prev is the account's previous
// observation, nil when there is none.
func Quota(reading QuotaReading, prev *QuotaObservation, policy Policy, now time.Time) QuotaObservation {
	out := QuotaObservation{AccountID: reading.AccountID, Provider: reading.Provider, State: StateUnknown, Coverage: CoverageMissing, Freshness: FreshnessUnknown}
	if reading.Limits == nil {
		out.Reasons = []string{quotaReadReason(reading.Err)}
		return out
	}
	return classifyQuota(out, *reading.Limits, prev, policy, now)
}

func classifyQuota(out QuotaObservation, limits domain.AgentAccountLimits, prev *QuotaObservation, policy Policy, now time.Time) QuotaObservation {
	if !limits.FetchedAt.IsZero() {
		at := limits.FetchedAt
		out.ObservedAt = &at
	}
	reasons := make([]string, 0, len(limits.Windows))
	peak, valid, limited := 0.0, 0, false
	for _, w := range limits.Windows {
		if math.IsNaN(w.UsedPercent) || w.UsedPercent < 0 || w.UsedPercent > 100 {
			reasons = append(reasons, ReasonInvalidWindow)
			continue
		}
		if w.UsedPercent >= 100 {
			// A reset that passed after this reading proves nothing: nothing has been read in the new window.
			if w.ResetsAt != nil && !w.ResetsAt.After(now) && limits.FetchedAt.Before(*w.ResetsAt) {
				reasons = append(reasons, ReasonResetUnconfirmed)
				continue
			}
			limited = true
		}
		valid++
		peak = max(peak, w.UsedPercent)
	}
	if valid == 0 && len(reasons) == 0 {
		reasons = append(reasons, ReasonNoWindows)
	}
	// ponytail: limits that dropped a window look complete here; this AgentAccountLimits cannot say so.
	complete := valid > 0 && len(reasons) == 0
	switch {
	case valid == 0:
		out.Coverage = CoverageMissing
	case complete:
		out.Coverage = CoverageComplete
	default:
		out.Coverage = CoveragePartial
	}
	if valid > 0 {
		out.PeakUsedPercent = &peak
	}
	var reason string
	out.Freshness, reason = freshness(limits.FetchedAt, now, policy.MaxAge)
	switch {
	case out.Freshness != FreshnessFresh:
		reasons = append(reasons, reason)
		out.Reasons = reasons
	case limited:
		out.State, out.Reasons = StateQuotaLimited, []string{ReasonMeterExhausted}
	case complete:
		out.State, out.Reasons = StateAvailable, nil
	case valid > 0:
		reasons = append(reasons, ReasonIncomplete)
		out.Reasons = reasons
	default:
		out.Reasons = reasons
	}
	out.Recovered = prev != nil && prev.State == StateQuotaLimited && out.State == StateAvailable
	return out
}

func quotaReadReason(err error) string {
	switch {
	case err == nil:
		return ReasonNotRead
	case errors.Is(err, ports.ErrAgentAccountSignedOut):
		return ReasonSignedOut
	}
	return ReasonReadFailed
}
