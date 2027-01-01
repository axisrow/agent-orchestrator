package domain

import (
	"testing"
	"time"
)

func TestWorkerProgressRejectsReplaysAndOutOfOrderEvidence(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	plan := ProgressEvent{Plan: []ProgressStage{{"tick", 60}, {"metric", 120}, {"end", 2700}}}
	var p WorkerProgress
	for i, e := range []ProgressEvent{plan, {Stage: "tick", Result: "run1/tick"}, {Stage: "metric", Result: "run1/fps"}} {
		if err := p.Apply(e, start.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	for _, e := range []ProgressEvent{plan, {Stage: "tick", Result: "late"}, {Stage: "end", Result: "run1/tick"}, {Stage: "end", Result: "run1/fps"}, {Stage: "end", Result: "  "}, {Stage: "end", Failure: "oops", Result: "unexpected"}} {
		if p.Apply(e, start.Add(5*time.Minute)) == nil {
			t.Fatalf("accepted %+v", e)
		}
	}
	if p.Apply(ProgressEvent{Stage: "end", Result: "older"}, start.Add(time.Second)) == nil {
		t.Fatal("accepted out-of-order time")
	}
	got, due := p.At(start.Add(45 * time.Minute))
	if !due || got.State != "overdue" || *got.RemainingSeconds != 0 || got.LastResult != "run1/fps" || !got.VerifiedAt.Equal(start.Add(2*time.Second)) {
		t.Fatalf("%+v due=%t", got, due)
	}
}

func TestWorkerProgressBusyFailure(t *testing.T) {
	start := time.Unix(100, 0).UTC()
	rows := []ReportRecord{
		{State: ReportCheckpoint, Note: ProgressEvent{Plan: []ProgressStage{{"metrics", 60}}}.Note(), CreatedAt: start},
		{State: ReportCheckpoint, Note: ProgressEvent{Stage: "metrics", Failure: "test-7 failed"}.Note(), CreatedAt: start.Add(time.Second)},
	}
	for i := range 100 {
		rows = append(rows, ReportRecord{State: ReportCheckpoint, Note: "fresh frame", CreatedAt: start.Add(time.Duration(i+2) * time.Second)})
	}
	p, due := ReplayProgress(rows).At(start.Add(4 * time.Hour))
	if p.State != "failed" || p.Failure != "test-7 failed" || p.VerifiedAt != nil || due {
		t.Fatalf("%+v due=%t", p, due)
	}
}

func TestWorkerProgressBudgetAfterClockRollback(t *testing.T) {
	start := time.Unix(100, 0).UTC()
	deadline := start.Add(45 * time.Minute)
	rows := []ReportRecord{
		{State: ReportCheckpoint, Note: ProgressEvent{Plan: []ProgressStage{{"finish", 2700}}}.Note(), CreatedAt: start},
		{State: ReportCheckpoint, Note: ProgressNotice("finish"), CreatedAt: deadline},
		{State: ReportCheckpoint, Note: ProgressNotice("wrong stage"), CreatedAt: deadline.Add(time.Hour)},
	}
	p := ReplayProgress(rows)
	for _, tc := range []struct {
		now  time.Time
		want int64
	}{
		{start, 0},
		{deadline.Add(time.Minute), -60},
	} {
		got, due := p.At(tc.now)
		if got.State != "overdue" || due || !got.Deadline.Equal(deadline) {
			t.Fatalf("replayed progress = %+v, due = %t", got, due)
		}
		if *got.RemainingSeconds != tc.want {
			t.Fatalf("remaining seconds = %d, want %d", *got.RemainingSeconds, tc.want)
		}
	}
}

func TestWorkerProgressTerminalBudgetAfterClockRollback(t *testing.T) {
	start := time.Unix(100, 0).UTC()
	deadline := start.Add(45 * time.Minute)
	waitAt := deadline.Add(-time.Minute)
	checkAt := deadline.Add(time.Minute)
	for _, tc := range []struct {
		name          string
		checkpoint    ProgressEvent
		checkpointAt  time.Time
		terminal      ProgressEvent
		terminalAt    time.Time
		wantState     string
		wantRemaining int64
	}{
		{"failure-after-notice", ProgressEvent{Overdue: "finish"}, deadline, ProgressEvent{Stage: "finish", Failure: "test failed"}, start.Add(time.Minute), "failed", 0},
		{"confirmation-after-notice", ProgressEvent{Overdue: "finish"}, deadline, ProgressEvent{Stage: "finish", Result: "verified"}, start.Add(time.Minute), "completed", 0},
		{"confirmation-after-wait", ProgressEvent{Stage: "finish", WaitingFor: "fixture", CheckAt: &checkAt}, waitAt, ProgressEvent{Stage: "finish", Result: "verified"}, start.Add(time.Minute), "completed", 60},
		{"failure-after-wait", ProgressEvent{Stage: "finish", WaitingFor: "fixture", CheckAt: &checkAt}, waitAt, ProgressEvent{Stage: "finish", Failure: "test failed"}, start.Add(time.Minute), "failed", 60},
		{"normal-finish", ProgressEvent{Stage: "finish", WaitingFor: "fixture", CheckAt: &checkAt}, waitAt, ProgressEvent{Stage: "finish", Result: "verified"}, deadline.Add(time.Minute), "completed", -60},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := []ReportRecord{
				{State: ReportCheckpoint, Note: ProgressEvent{Plan: []ProgressStage{{"finish", 2700}}}.Note(), CreatedAt: start},
				{State: ReportCheckpoint, Note: tc.checkpoint.Note(), CreatedAt: tc.checkpointAt},
				// Rejected future event must not affect budget or effective finish.
				{State: ReportCheckpoint, Note: ProgressNotice("wrong stage"), CreatedAt: deadline.Add(time.Hour)},
				{State: ReportCheckpoint, Note: tc.terminal.Note(), CreatedAt: tc.terminalAt},
			}
			p := ReplayProgress(rows)
			if elapsed := p.budget.At(deadline.Add(4 * time.Hour)).Elapsed; elapsed != workerBudget-time.Duration(tc.wantRemaining)*time.Second {
				t.Fatalf("unexpected frozen elapsed time: %v", elapsed)
			}
			for _, now := range []time.Time{start, deadline, deadline.Add(4 * time.Hour)} {
				got, due := p.At(now)
				if got.RemainingSeconds == nil {
					t.Fatalf("missing remaining budget: %+v", got)
				}
				if got.State != tc.wantState || due || *got.RemainingSeconds != tc.wantRemaining {
					t.Fatalf("now %s: state=%s due=%t remaining=%d; want state=%s remaining=%d; effective finish=%s", now, got.State, due, *got.RemainingSeconds, tc.wantState, tc.wantRemaining, p.budget.FinishedAt)
				}
				if tc.terminal.Result != "" && (got.LastResult != tc.terminal.Result || got.VerifiedAt == nil || !got.VerifiedAt.Equal(tc.terminalAt)) {
					t.Fatalf("changed actual evidence timestamp: %+v", got)
				}
			}
		})
	}
}
