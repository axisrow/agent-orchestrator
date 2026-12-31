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
