package domain

import "time"

// TimeBudget is a worker's allowance and its own plan. Zero Budget is unlimited;
// the Estimate is shown next to the actual and never moves the deadline.
type TimeBudget struct {
	Budget     time.Duration
	Estimate   time.Duration
	StartedAt  time.Time
	Paused     time.Duration
	FinishedAt time.Time
	NotifiedAt time.Time
}

// TimeBudgetStatus is a worker's plan, actual and budget at one instant.
type TimeBudgetStatus struct {
	Deadline     time.Time
	Elapsed      time.Duration
	Paused       time.Duration
	Worked       time.Duration
	OverEstimate time.Duration
	Remaining    time.Duration
	Overdue      bool
	Due          bool
}

// At reports the facts at now. Due holds only while an unfinished worker is past
// its deadline and the checkpoint was never recorded by Notified.
func (b TimeBudget) At(now time.Time) TimeBudgetStatus {
	end := now
	if !b.FinishedAt.IsZero() && b.FinishedAt.Before(end) {
		end = b.FinishedAt
	}
	var st TimeBudgetStatus
	if end.After(b.StartedAt) {
		st.Elapsed = end.Sub(b.StartedAt)
	}
	st.Paused = min(max(b.Paused, 0), st.Elapsed)
	st.Worked = st.Elapsed - st.Paused
	if b.Estimate > 0 && st.Worked > b.Estimate {
		st.OverEstimate = st.Worked - b.Estimate
	}
	if b.Budget <= 0 {
		return st
	}
	st.Deadline = b.StartedAt.Add(b.Budget)
	st.Remaining = st.Deadline.Sub(end)
	st.Overdue = b.FinishedAt.IsZero() && !end.Before(st.Deadline)
	st.Due = st.Overdue && b.NotifiedAt.IsZero()
	return st
}

// Notified is b with its deadline checkpoint recorded at now.
func (b TimeBudget) Notified(now time.Time) TimeBudget {
	b.NotifiedAt = now
	return b
}
