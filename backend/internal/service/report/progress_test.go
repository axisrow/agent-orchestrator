package report

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

type failingNoticeStore struct{ fakeStore }

func (s *failingNoticeStore) ListProgressReports(context.Context) ([]domain.ReportRecord, error) {
	return s.reports, nil
}
func (s *failingNoticeStore) ListReportsBySession(context.Context, domain.SessionID) ([]domain.ReportRecord, error) {
	panic("unexpected single-session read")
}
func (s *failingNoticeStore) CreateReport(ctx context.Context, r domain.ReportRecord) (domain.ReportRecord, error) {
	if r.SessionID == "a" {
		return domain.ReportRecord{}, errors.New("first session write failed")
	}
	return s.fakeStore.CreateReport(ctx, r)
}

func TestProgressNoticeFailureIsIsolated(t *testing.T) {
	start := time.Unix(100, 0).UTC()
	st := &failingNoticeStore{}
	plan := domain.ProgressEvent{Plan: []domain.ProgressStage{{Criterion: "tick", BySeconds: 60}}}
	for _, id := range []domain.SessionID{"a", "b"} {
		st.reports = append(st.reports, domain.ReportRecord{SessionID: id, ProjectID: "ao", State: domain.ReportCheckpoint, Note: plan.Note(), CreatedAt: start})
	}
	svc := New(Deps{Store: st, Now: func() time.Time { return start.Add(time.Minute) }})
	if _, err := svc.CheckProgress(context.Background()); err == nil || st.created.SessionID != "b" {
		t.Fatalf("err=%v notified=%q", err, st.created.SessionID)
	}
}
