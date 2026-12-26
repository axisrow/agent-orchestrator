package report

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
)

type progressStore interface {
	ListProgressReports(context.Context) ([]domain.ReportRecord, error)
	ListReportsBySession(context.Context, domain.SessionID) ([]domain.ReportRecord, error)
}

func (s *Service) prepareProgress(ctx context.Context, input CreateInput, project domain.ProjectID, now time.Time) error {
	store, ok := s.store.(progressStore)
	if !ok {
		return errors.New("progress reader unavailable")
	}
	var e domain.ProgressEvent
	invalid := apierr.Invalid("INVALID_PROGRESS", domain.ErrProgress.Error(), nil)
	if json.Unmarshal([]byte(strings.TrimPrefix(input.Note, domain.ProgressPrefix)), &e) != nil || e.Overdue != "" || input.Note != e.Note() {
		return invalid
	}
	rows, err := store.ListReportsBySession(ctx, input.SessionID)
	if err != nil {
		return err
	}
	p := domain.ReplayProgress(rows)
	before, due := p.At(now)
	if p.Apply(e, now) != nil {
		return invalid
	}
	// Persist a missed deadline before accepting evidence that advances the
	// stage. A failed confirmation write can then be retried without a second notice.
	if due && e.Result != "" {
		return s.notifyOverdue(ctx, input.SessionID, project, before.Stage, now)
	}
	return nil
}

func (s *Service) notifyOverdue(ctx context.Context, session domain.SessionID, project domain.ProjectID, stage string, now time.Time) error {
	rec, err := s.store.CreateReport(ctx, domain.ReportRecord{
		ID: s.newID(), SessionID: session, ProjectID: project, State: domain.ReportCheckpoint,
		Note: domain.ProgressNotice(stage), CreatedAt: now, AvailableAt: now, DeliveryState: domain.ReportPending, RepeatCount: 1,
	})
	if err == nil && s.onCreated != nil {
		s.onCreated(rec)
	}
	return err
}

// CheckProgress shares the daemon delivery timer. The overdue report itself
// is the durable acknowledgement, so a restart never re-arms a sent notice.
func (s *Service) CheckProgress(ctx context.Context) (time.Duration, error) {
	s.progressMu.Lock()
	defer s.progressMu.Unlock()
	store, ok := s.store.(progressStore)
	if !ok {
		return -1, errors.New("progress reader unavailable")
	}
	now := s.now().UTC()
	if now.Before(s.progressScanAt) {
		return s.progressScanAt.Sub(now), nil
	}
	rows, err := store.ListProgressReports(ctx)
	if err != nil {
		return -1, err
	}
	var failures []error
	next := time.Hour
	for len(rows) > 0 {
		first := rows[0]
		n := 1
		for n < len(rows) && rows[n].SessionID == first.SessionID {
			n++
		}
		p, due := domain.ReplayProgress(rows[:n]).At(now)
		rows = rows[n:]
		if due {
			if err := s.notifyOverdue(ctx, first.SessionID, first.ProjectID, p.Stage, now); err != nil {
				failures = append(failures, err)
			}
		} else if p.Deadline != nil && p.Failure == "" && p.Deadline.After(now) {
			d := p.Deadline.Sub(now)
			if d < next {
				next = d
			}
		}
	}
	if len(failures) > 0 {
		return -1, errors.Join(failures...)
	}
	s.progressScanAt = now.Add(next)
	return next, nil
}
