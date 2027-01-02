package domain

import (
	"strings"
	"testing"
	"time"
)

func TestIncomingPRDeadline(t *testing.T) {
	opened := time.Date(2026, 3, 7, 12, 0, 0, 0, time.UTC)
	due := opened.Add(24 * time.Hour)
	pr := PullRequest{URL: "https://github.com/example/project/pull/42", HeadSHA: strings.Repeat("a", 40), CreatedAtProvider: opened, CI: CIPassing, Review: ReviewApproved}
	evidence := IncomingPRReport{URL: pr.URL, HeadSHA: pr.HeadSHA, CreatedAt: opened.Add(time.Hour), Reason: "dependency missing", Owner: "maintainer", NextAction: "publish dependency"}

	for _, tc := range []struct {
		state    ReportState
		decision string
		overdue  bool
	}{
		{ReportWaiting, "", true},
		{ReportNeedsInput, "", true},
		{ReportBlocked, "", true},
		{ReportCheckpoint, "hold", false},
		{ReportCheckpoint, "reject", false},
	} {
		t.Run(string(tc.state)+tc.decision, func(t *testing.T) {
			report := evidence
			report.State, report.Decision = tc.state, tc.decision
			if pr.IncomingPRAt(due.Add(-time.Nanosecond), report).Overdue {
				t.Fatal("overdue before deadline")
			}
			want := IncomingPRStatus{State: PRStateOpen, Age: 24 * time.Hour, Deadline: due, Overdue: tc.overdue, Report: report}
			if got := pr.IncomingPRAt(due, report); got != want {
				t.Fatalf("got %+v, want %+v", got, want)
			}
		})
	}

	evidence.State, evidence.Decision = ReportCheckpoint, "hold"
	for name, change := range map[string]func(*PullRequest, *IncomingPRReport){
		"new head":            func(p *PullRequest, _ *IncomingPRReport) { p.HeadSHA = strings.Repeat("b", 40); p.ObservedAt = due },
		"reopened":            func(p *PullRequest, _ *IncomingPRReport) { p.StateChangedAt = due },
		"other PR":            func(_ *PullRequest, r *IncomingPRReport) { r.URL += "1" },
		"missing head":        func(p *PullRequest, r *IncomingPRReport) { p.HeadSHA = ""; r.HeadSHA = "" },
		"short head":          func(p *PullRequest, r *IncomingPRReport) { p.HeadSHA = "abc1234"; r.HeadSHA = p.HeadSHA },
		"invalid head":        func(p *PullRequest, r *IncomingPRReport) { p.HeadSHA = strings.Repeat("x", 40); r.HeadSHA = p.HeadSHA },
		"missing reason":      func(_ *PullRequest, r *IncomingPRReport) { r.Reason = " " },
		"missing owner":       func(_ *PullRequest, r *IncomingPRReport) { r.Owner = "" },
		"missing next action": func(_ *PullRequest, r *IncomingPRReport) { r.NextAction = "" },
		"future":              func(_ *PullRequest, r *IncomingPRReport) { r.CreatedAt = due.Add(time.Second) },
		"before opening":      func(_ *PullRequest, r *IncomingPRReport) { r.CreatedAt = opened.Add(-time.Second) },
		"worker done":         func(_ *PullRequest, r *IncomingPRReport) { r.State = ReportDone },
		"pending answer":      func(_ *PullRequest, r *IncomingPRReport) { r.State = ReportNeedsInput },
		"unknown decision":    func(_ *PullRequest, r *IncomingPRReport) { r.Decision = "approved" },
	} {
		t.Run(name, func(t *testing.T) {
			p, r := pr, evidence
			change(&p, &r)
			want := IncomingPRStatus{State: PRStateOpen, Age: 24 * time.Hour, Deadline: due, Overdue: true}
			if got := p.IncomingPRAt(due, r); got != want {
				t.Fatalf("invalid evidence changed status: %+v", got)
			}
		})
	}
}

func TestIncomingPRObserverFacts(t *testing.T) {
	now := time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC)
	pr := PullRequest{Draft: true, ObservedAt: now, UpdatedAt: now}
	for _, opened := range []time.Time{{}, now.Add(time.Hour)} {
		pr.CreatedAtProvider = opened
		if got := pr.IncomingPRAt(now, IncomingPRReport{}); got != (IncomingPRStatus{State: PRStateDraft}) {
			t.Fatalf("invented clock: %+v", got)
		}
	}
	pr.CreatedAtProvider = now.Add(-48 * time.Hour)
	if got := pr.IncomingPRAt(now, IncomingPRReport{}); got.State != PRStateDraft || !got.Overdue {
		t.Fatalf("forgot draft: %+v", got)
	}
	pr.Draft = false
	pr.Closed = true
	pr.ClosedAtProvider = now.Add(-time.Hour)
	if got := pr.IncomingPRAt(now, IncomingPRReport{}); got.State != PRStateClosed || got.Overdue || got.ResolvedAt != pr.ClosedAtProvider || !got.ResolvedAt.After(got.Deadline) {
		t.Fatalf("late close: %+v", got)
	}
	pr.Merged = true
	pr.MergedAtProvider = now.Add(-30 * time.Hour)
	if got := pr.IncomingPRAt(now, IncomingPRReport{}); got.State != PRStateMerged || got.Overdue || got.ResolvedAt != pr.MergedAtProvider {
		t.Fatalf("merge: %+v", got)
	}
}
