package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

func TestIncomingPRReceiptAcrossRestart(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	open := func() *sqlite.Store {
		t.Helper()
		s, err := sqlite.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	seedProject(t, s, "repo")
	session, err := s.CreateSession(ctx, sampleRecord("repo"))
	if err != nil {
		t.Fatal(err)
	}
	opened := time.Date(2026, 8, 1, 2, 3, 4, 123, time.UTC)
	due := opened.Add(24 * time.Hour)
	pr := domain.PullRequest{
		URL: "https://github.com/example/repo/pull/7", Number: 7, SessionID: session.ID,
		Provider: "github", Host: "github.com", Repo: "example/repo", ProviderID: "PR_7",
		HeadSHA: strings.Repeat("a", 40), CreatedAtProvider: opened, UpdatedAt: opened, ObservedAt: opened,
	}
	observe := func() {
		t.Helper()
		if err := s.WriteSCMObservation(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
			t.Fatal(err)
		}
	}
	check := func(now time.Time, state domain.PRState, overdue bool, report domain.IncomingPRReport) {
		t.Helper()
		got, ok, err := s.IncomingPRStatus(ctx, pr.URL, now)
		if err != nil || !ok || !got.Deadline.Equal(due) || got.State != state || got.Overdue != overdue || got.Report != report {
			t.Fatalf("status at %v = %+v, found=%v, err=%v; want deadline %v, state %s, overdue=%v, report=%+v", now, got, ok, err, due, state, overdue, report)
		}
	}
	record := func(r domain.IncomingPRReport, want bool) {
		t.Helper()
		if changed, err := s.RecordIncomingPRReport(ctx, r, due); err != nil || changed != want {
			t.Fatalf("record %+v changed=%v err=%v, want changed=%v", r, changed, err, want)
		}
	}
	observe()
	empty := domain.IncomingPRReport{}
	check(due.Add(-time.Nanosecond), domain.PRStateOpen, false, empty)
	block := domain.IncomingPRReport{URL: pr.URL, HeadSHA: pr.HeadSHA, State: domain.ReportBlocked, CreatedAt: opened.Add(time.Hour), Reason: "missing dependency", Owner: "maintainer", NextAction: "publish dependency"}
	record(block, true)
	record(block, false)
	observe()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open()
	check(due, domain.PRStateOpen, true, block)
	decision := block
	decision.State, decision.Decision, decision.CreatedAt = domain.ReportCheckpoint, "hold", due
	record(decision, true)
	record(decision, false)
	pr.CreatedAtProvider = time.Time{}
	pr.ObservedAt = due
	observe()
	if err := s.TouchPRSeen(ctx, pr.URL, due.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open()
	defer s.Close()
	check(due.Add(time.Hour), domain.PRStateOpen, false, decision)
	block.CreatedAt = due.Add(time.Hour)
	if changed, err := s.RecordIncomingPRReport(ctx, block, block.CreatedAt); err != nil || changed {
		t.Fatalf("regressed terminal decision: changed=%v err=%v", changed, err)
	}
	pr.HeadSHA = strings.Repeat("b", 40)
	pr.CreatedAtProvider = due
	pr.ObservedAt = due.Add(2 * time.Hour)
	observe()
	check(pr.ObservedAt, domain.PRStateOpen, true, empty)
	if changed, err := s.RecordIncomingPRReport(ctx, decision, pr.ObservedAt); changed || !errors.Is(err, domain.ErrInvalidReport) {
		t.Fatalf("stale decision: changed=%v err=%v", changed, err)
	}
	pr.HeadSHA = decision.HeadSHA
	pr.ObservedAt = due.Add(3 * time.Hour)
	observe()
	check(pr.ObservedAt, domain.PRStateOpen, true, empty)
	if changed, err := s.RecordIncomingPRReport(ctx, decision, pr.ObservedAt); changed || !errors.Is(err, domain.ErrInvalidReport) {
		t.Fatalf("replayed decision after head returned: changed=%v err=%v", changed, err)
	}
	pr.Closed = true
	pr.ClosedAtProvider = pr.ObservedAt
	observe()
	check(pr.ObservedAt, domain.PRStateClosed, false, empty)
}

func TestIncomingPRReceiptRejectsFutureOpeningThenAcceptsCorrection(t *testing.T) {
	ctx := t.Context()
	s := sqlitetest.MustOpen(t)
	seedProject(t, s, "repo")
	session, err := s.CreateSession(ctx, sampleRecord("repo"))
	if err != nil {
		t.Fatal(err)
	}
	observed := time.Date(2026, 8, 2, 2, 3, 4, 123, time.UTC)
	opened := observed.Add(-time.Hour)
	const url = "https://github.com/example/repo/pull/42"
	pr := domain.PullRequest{
		URL: url, Number: 42, SessionID: session.ID,
		Provider: "github", Host: "github.com", Repo: "example/repo", ProviderID: "PR_42",
		HeadSHA: strings.Repeat("a", 40), CreatedAtProvider: observed.Add(time.Hour), UpdatedAt: observed, ObservedAt: observed,
	}
	write := func() {
		t.Helper()
		if err := s.WriteSCMObservation(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
			t.Fatal(err)
		}
	}
	write()
	if _, ok, err := s.IncomingPRStatus(ctx, url, observed); err != nil || ok {
		t.Fatalf("future opening created a receipt: found=%v err=%v", ok, err)
	}
	stored, ok, err := s.GetPR(ctx, url)
	if err != nil || !ok || !stored.CreatedAtProvider.IsZero() {
		t.Fatalf("future opening persisted as fact: %+v found=%v err=%v", stored, ok, err)
	}
	pr.CreatedAtProvider = opened
	pr.ObservedAt, pr.UpdatedAt = observed.Add(time.Minute), observed.Add(time.Minute)
	write()
	check := func() {
		t.Helper()
		got, ok, err := s.IncomingPRStatus(ctx, url, pr.ObservedAt)
		if err != nil || !ok || !got.Deadline.Equal(opened.Add(domain.IncomingPRDecisionWindow)) {
			t.Fatalf("corrected opening receipt: %+v found=%v err=%v", got, ok, err)
		}
	}
	check()
	pr.ObservedAt, pr.UpdatedAt = observed.Add(2*time.Minute), observed.Add(2*time.Minute)
	pr.CreatedAtProvider = observed.Add(time.Hour)
	write()
	check()
}
