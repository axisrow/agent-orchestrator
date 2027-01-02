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

func (s *Service) prepareProgress(ctx context.Context, input *CreateInput, project domain.ProjectID, now time.Time) (time.Time, error) {
	store, ok := s.store.(progressStore)
	if !ok {
		return time.Time{}, errors.New("progress reader unavailable")
	}
	var e domain.ProgressEvent
	invalid := apierr.Invalid("INVALID_PROGRESS", domain.ErrProgress.Error(), nil)
	if json.Unmarshal([]byte(strings.TrimPrefix(input.Note, domain.ProgressPrefix)), &e) != nil || e.Overdue != "" || e.VerifiedAt != nil || input.Note != e.Note() {
		return time.Time{}, invalid
	}
	rows, err := store.ListReportsBySession(ctx, input.SessionID)
	if err != nil {
		return time.Time{}, err
	}
	// Progress writes are serialized by progressMu. If the wall clock steps
	// back, pin this session's event time to its last durable checkpoint.
	// The existing SQLite rowid tie-break then preserves acceptance order
	// across validation, CLI reads and daemon restarts.
	observed := now
	for i := len(rows) - 1; i >= 0; i-- {
		if isProgress(rows[i].State, rows[i].Note) {
			if now.Before(rows[i].CreatedAt) {
				now = rows[i].CreatedAt
			}
			break
		}
	}
	// Preserve evidence time separately from the durable sort key.
	if e.Result != "" && observed.Before(now) {
		e.VerifiedAt = &observed
		input.Note = e.Note()
		if err := domain.ValidateReportContent(input.State, input.Note, input.Message, input.Outputs); err != nil {
			return time.Time{}, invalid
		}
	}
	p := domain.ReplayProgress(rows)
	before, due := p.At(now)
	if p.Apply(e, now) != nil {
		return time.Time{}, invalid
	}
	// Check the old stage before every accepted event. The notice is itself
	// the durable acknowledgement if the subsequent event write needs a retry.
	if due {
		if err := s.notifyOverdue(ctx, input.SessionID, project, before.Stage, now); err != nil {
			return time.Time{}, err
		}
	}
	return now, nil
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

// Compare keyed retries against the original request, without the daemon stamp.
func requestedNote(r domain.ReportRecord) string {
	if isProgress(r.State, r.Note) {
		var e domain.ProgressEvent
		if json.Unmarshal([]byte(strings.TrimPrefix(r.Note, domain.ProgressPrefix)), &e) == nil && e.VerifiedAt != nil {
			e.VerifiedAt = nil
			return e.Note()
		}
	}
	return r.Note
}
