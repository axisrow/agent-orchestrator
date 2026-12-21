package domain

import (
	"testing"
	"time"
)

func TestTimeBudgetAtComparesPlanAndActual(t *testing.T) {
	start := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)
	deadline := start.Add(45 * time.Minute)
	tests := []struct {
		name        string
		now         time.Time
		estimate    time.Duration
		paused      time.Duration
		wantElapsed time.Duration
		wantPaused  time.Duration
		wantWorked  time.Duration
		wantOver    time.Duration
		wantRem     time.Duration
		wantOverdue bool
		wantDue     bool
	}{
		{name: "on plan", now: start.Add(30 * time.Minute), estimate: 30 * time.Minute, wantElapsed: 30 * time.Minute, wantWorked: 30 * time.Minute, wantRem: 15 * time.Minute},
		{name: "past plan, known pause", now: start.Add(44 * time.Minute), estimate: 30 * time.Minute, paused: 5 * time.Minute, wantElapsed: 44 * time.Minute, wantPaused: 5 * time.Minute, wantWorked: 39 * time.Minute, wantOver: 9 * time.Minute, wantRem: time.Minute},
		{name: "longer than plan, still on plan", now: start.Add(40 * time.Minute), estimate: 30 * time.Minute, paused: 12 * time.Minute, wantElapsed: 40 * time.Minute, wantPaused: 12 * time.Minute, wantWorked: 28 * time.Minute, wantRem: 5 * time.Minute},
		{name: "the 45th minute", now: deadline, estimate: 30 * time.Minute, paused: 5 * time.Minute, wantElapsed: 45 * time.Minute, wantPaused: 5 * time.Minute, wantWorked: 40 * time.Minute, wantOver: 10 * time.Minute, wantRem: 0, wantOverdue: true, wantDue: true},
		{name: "not estimated", now: deadline, paused: 5 * time.Minute, wantElapsed: 45 * time.Minute, wantPaused: 5 * time.Minute, wantWorked: 40 * time.Minute, wantRem: 0, wantOverdue: true, wantDue: true},
		{name: "clock behind start", now: start.Add(-time.Minute), paused: time.Hour, wantRem: 46 * time.Minute},
		{name: "pause longer than elapsed", now: start.Add(10 * time.Minute), paused: time.Hour, wantElapsed: 10 * time.Minute, wantPaused: 10 * time.Minute, wantRem: 35 * time.Minute},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := TimeBudget{Budget: 45 * time.Minute, Estimate: tc.estimate, StartedAt: start, Paused: tc.paused}.At(tc.now)
			if !got.Deadline.Equal(deadline) {
				t.Fatalf("deadline = %v, want %v", got.Deadline, deadline)
			}
			if got.Elapsed != tc.wantElapsed || got.Paused != tc.wantPaused || got.Worked != tc.wantWorked || got.OverEstimate != tc.wantOver || got.Remaining != tc.wantRem || got.Overdue != tc.wantOverdue || got.Due != tc.wantDue {
				t.Fatalf("status = %+v", got)
			}
		})
	}
}

func TestTimeBudgetCheckpointOnceThenOverdue(t *testing.T) {
	start := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)
	budget := 45 * time.Minute
	b := TimeBudget{Budget: budget, StartedAt: start}
	if b.At(start.Add(budget - time.Second)).Due {
		t.Fatal("checkpoint raised before the deadline")
	}
	raised := b.At(start.Add(budget))
	if !raised.Due || !raised.Overdue {
		t.Fatalf("status at the deadline = %+v", raised)
	}
	b = b.Notified(start.Add(budget))
	for _, elapsed := range []time.Duration{budget + time.Second, time.Hour, 24 * time.Hour} {
		got := b.At(start.Add(elapsed))
		if got.Due || !got.Overdue || !got.Deadline.Equal(raised.Deadline) || got.Remaining != budget-elapsed {
			t.Fatalf("status %v after start = %+v", elapsed, got)
		}
	}
}

func TestTimeBudgetUnlimitedHasNoDeadline(t *testing.T) {
	start := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)
	for _, budget := range []time.Duration{0, -time.Minute} {
		got := TimeBudget{Budget: budget, Estimate: 30 * time.Minute, StartedAt: start}.At(start.Add(30 * 24 * time.Hour))
		if got.Due || got.Overdue || !got.Deadline.IsZero() || got.Remaining != 0 || got.OverEstimate != 30*24*time.Hour-30*time.Minute {
			t.Fatalf("budget %v: status = %+v", budget, got)
		}
	}
}

func TestTimeBudgetNoCheckpointForFinishedWork(t *testing.T) {
	start := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)
	early := TimeBudget{Budget: 45 * time.Minute, StartedAt: start, FinishedAt: start.Add(40 * time.Minute)}
	if got := early.At(start.Add(time.Hour)); got.Due || got.Overdue || got.Elapsed != 40*time.Minute || got.Remaining != 5*time.Minute {
		t.Fatalf("work finished early and read late: %+v", got)
	}
	late := early
	late.FinishedAt, late.NotifiedAt = start.Add(50*time.Minute), start.Add(45*time.Minute)
	if got := late.At(start.Add(time.Hour)); got.Due || got.Overdue || got.Elapsed != 50*time.Minute || got.Remaining != -5*time.Minute {
		t.Fatalf("work finished after its checkpoint: %+v", got)
	}
}
