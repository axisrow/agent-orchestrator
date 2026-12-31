// Package tariff evaluates daemon-supplied plan and quota snapshots without I/O.
package tariff

import "time"

// Scope identifies the billed account, plan and model.
type Scope struct{ Provider, Account, Plan, Model string }

// Window defines a daily hold in local wall time.
type Window struct {
	Zone                          *time.Location
	StartMinute, EndMinute        int       // Local minutes since midnight, [start,end).
	EffectiveFrom, EffectiveUntil time.Time // Optional absolute bounds.
}

// Snapshot captures the policy and quota evidence for one attempt.
type Snapshot struct {
	Version         string
	Scope           Scope
	PlanExpires     time.Time        // Zero for a plan without an expiry.
	Windows         map[Scope]Window // One optional daily hold per exact scope.
	QuotaAvailable  bool             // Only true for an affirmative observation.
	QuotaValidUntil time.Time
}

// Reason is a stable admission refusal code.
type Reason string

// Admission refusal codes.
const (
	WindowHold       Reason = "tariff_window"
	InvalidPolicy    Reason = "invalid_policy"
	PlanExpired      Reason = "plan_expired"
	QuotaUnavailable Reason = "quota_unavailable"
)

// Decision records a refusal and the next known eligible instant.
type Decision struct {
	Reason       Reason    // Empty permits admission.
	NextEligible time.Time // Zero when no eligible instant is known.
}

func (w Window) holds(at time.Time) bool {
	if at.Before(w.EffectiveFrom) || (!w.EffectiveUntil.IsZero() && !at.Before(w.EffectiveUntil)) {
		return false
	}
	local := at.In(w.Zone)
	m := local.Hour()*60 + local.Minute()
	if w.StartMinute > w.EndMinute {
		return m >= w.StartMinute || m < w.EndMinute
	}
	return m >= w.StartMinute && m < w.EndMinute
}

// Evaluate checks the supplied instant without consulting a live provider.
func (s Snapshot) Evaluate(now time.Time) Decision {
	key := s.Scope
	if key.Provider == "" || key.Account == "" || key.Plan == "" || key.Model == "" {
		return Decision{Reason: InvalidPolicy}
	}
	if !s.PlanExpires.IsZero() && !now.Before(s.PlanExpires) {
		return Decision{Reason: PlanExpired}
	}
	w, ok := s.Windows[key]
	if ok {
		if w.Zone == nil || w.StartMinute < 0 || w.StartMinute >= 1440 || w.EndMinute < 0 || w.EndMinute >= 1440 || w.StartMinute == w.EndMinute || (!w.EffectiveUntil.IsZero() && !w.EffectiveUntil.After(w.EffectiveFrom)) {
			return Decision{Reason: InvalidPolicy}
		}
		if w.holds(now) {
			d := Decision{Reason: WindowHold}
			// Walk real minutes so repeated and skipped local times follow the clock.
			next := now.Truncate(time.Minute).Add(time.Minute)
			for limit := now.Add(48 * time.Hour); next.Before(limit) && w.holds(next); {
				next = next.Add(time.Minute)
			}
			if !w.EffectiveUntil.IsZero() && w.EffectiveUntil.Before(next) {
				next = w.EffectiveUntil
			}
			if !w.holds(next) && (s.PlanExpires.IsZero() || next.Before(s.PlanExpires)) && s.QuotaAvailable && next.Before(s.QuotaValidUntil) {
				d.NextEligible = next.UTC()
			}
			return d
		}
	}
	if !s.QuotaAvailable || !now.Before(s.QuotaValidUntil) {
		return Decision{Reason: QuotaUnavailable}
	}
	return Decision{}
}
