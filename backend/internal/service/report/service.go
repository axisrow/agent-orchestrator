package report

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
)

// Store is the report service's persistence and ownership boundary.
type Store interface {
	GetSession(context.Context, domain.SessionID) (domain.SessionRecord, bool, error)
	CreateReport(context.Context, domain.ReportRecord) (domain.ReportRecord, error)
}

// CreateInput is the validated caller payload before AO-derived ownership and deadlines.
type CreateInput struct {
	WaitCondition, WaitFor, RequestID string
	SessionID                         domain.SessionID
	State                             domain.ReportState
	Note                              string
	Message                           string
	Outputs                           []domain.ReportOutput
}

// ArtifactRecorder shows a reported artifact in the worker's chat thread. It
// is best effort: it skips what it cannot show and never fails the report.
type ArtifactRecorder interface {
	RecordReportedArtifact(ctx context.Context, id domain.SessionID, reference string)
}

// Service validates and creates durable worker reports.
type Service struct {
	progressMu sync.Mutex
	// Zero invalidates the scheduler cache on startup and new progress.
	progressScanAt time.Time

	store     Store
	now       func() time.Time
	newID     func() string
	onCreated func(domain.ReportRecord)
	artifacts ArtifactRecorder
}

// Deps configures a Service. Artifacts is optional.
type Deps struct {
	Store     Store
	Now       func() time.Time
	NewID     func() string
	OnCreated func(domain.ReportRecord)
	Artifacts ArtifactRecorder
}

// New constructs a report Service.
func New(d Deps) *Service {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.NewID == nil {
		d.NewID = func() string { return "rpt_" + uuid.NewString() }
	}
	return &Service{store: d.Store, now: d.Now, newID: d.NewID, onCreated: d.OnCreated, artifacts: d.Artifacts}
}

// ListProject orders by time then ID, preserving insertion order for tied
// progress events after ordinary reports at the same instant,
// with each report's outputs in persisted position order. It never claims,
// acknowledges, schedules, or otherwise mutates report delivery state.
func (s *Service) ListProject(ctx context.Context, projectID domain.ProjectID) ([]domain.ReportRecord, error) {
	if s == nil || s.store == nil {
		return nil, errors.New("report: store is required")
	}
	if projectID == "" {
		return nil, apierr.Invalid("REPORT_PROJECT_REQUIRED", "Project id is required", nil)
	}
	reader, ok := s.store.(interface {
		ListReportsByProject(context.Context, domain.ProjectID) ([]domain.ReportRecord, error)
	})
	if !ok {
		return nil, errors.New("report: project reader is required")
	}
	reports, err := reader.ListReportsByProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(reports, func(i, j int) bool {
		if reports[i].CreatedAt.Equal(reports[j].CreatedAt) {
			left, right := isProgress(reports[i].State, reports[i].Note), isProgress(reports[j].State, reports[j].Note)
			if left || right {
				return !left
			}
			return reports[i].ID < reports[j].ID
		}
		return reports[i].CreatedAt.Before(reports[j].CreatedAt)
	})
	return reports, nil
}

func isProgress(state domain.ReportState, note string) bool {
	return state == domain.ReportCheckpoint && strings.HasPrefix(note, domain.ProgressPrefix)
}

// Create validates ownership and persists one pending report. Reports are
// coordination claims and never mutate authoritative worker lifecycle state.
func (s *Service) Create(ctx context.Context, input CreateInput) (domain.ReportRecord, error) {
	if s == nil || s.store == nil {
		return domain.ReportRecord{}, errors.New("report: store is required")
	}
	if input.SessionID == "" {
		return domain.ReportRecord{}, apierr.Invalid("INVALID_REPORT_SESSION", "Worker session id is required", nil)
	}
	if err := domain.ValidateReportContent(input.State, input.Note, input.Message, input.Outputs); err != nil {
		return domain.ReportRecord{}, apierr.Invalid("INVALID_REPORT", "Report state, note, message, or outputs are invalid", nil)
	}
	duration, err := domain.ParseReportWait(input.State, input.WaitCondition, input.WaitFor)
	if err != nil || !domain.ValidReportRequestID(input.RequestID) {
		return domain.ReportRecord{}, apierr.Invalid("INVALID_REPORT", "Invalid wait condition, duration or request ID", nil)
	}
	session, ok, err := s.store.GetSession(ctx, input.SessionID)
	if err != nil {
		return domain.ReportRecord{}, err
	}
	if !ok {
		return domain.ReportRecord{}, apierr.NotFound("SESSION_NOT_FOUND", "Unknown session")
	}
	if session.Kind != domain.KindWorker {
		return domain.ReportRecord{}, apierr.Invalid("REPORT_WORKER_REQUIRED", "Reports can only be created by worker sessions", nil)
	}

	progress := isProgress(input.State, input.Note)
	if progress || input.RequestID != "" {
		// The same key can be used by a progress or an ordinary report. Keep
		// the durable lookup and any progress mutation in the same critical
		// section so a conflicting keyed write cannot slip between them.
		s.progressMu.Lock()
		defer s.progressMu.Unlock()
	}
	var requestReportID string
	if input.RequestID != "" {
		// The unique ledger ID remains the final fence across daemon restarts.
		requestReportID = fmt.Sprintf("rpt_%x", sha256.Sum256([]byte(string(session.ID)+"\x00"+input.RequestID)))
		reader, ok := s.store.(interface {
			GetReport(context.Context, string) (domain.ReportRecord, bool, error)
		})
		if !ok {
			return domain.ReportRecord{}, errors.New("report: request lookup is required")
		}
		existing, found, err := reader.GetReport(ctx, requestReportID)
		if err != nil {
			return domain.ReportRecord{}, err
		}
		if found {
			return reportReplay(existing, session, input, duration)
		}
	}
	now := s.now().UTC()
	stored := input
	if progress {
		now, err = s.prepareProgress(ctx, &stored, session.ProjectID, now)
		if err != nil {
			return domain.ReportRecord{}, err
		}
	}
	// Pull semantics (fork issue #242): a report lands in the recipient's
	// mailbox immediately. The settle window is no longer a delivery delay —
	// it survives only as the done row's durable settlement_deadline fact.
	var settlementDeadline time.Time
	if input.State == domain.ReportDone {
		settlementDeadline = now.Add(domain.ReportSettlementWindow)
	}
	rec := domain.ReportRecord{
		ID: s.newID(), SessionID: session.ID, ProjectID: session.ProjectID,
		State: input.State, Note: stored.Note, Message: input.Message, Outputs: input.Outputs,
		CreatedAt: now, DeliveryState: domain.ReportPending, AvailableAt: now,
		SettlementDeadline: settlementDeadline, RepeatCount: 1,
	}
	if input.State == domain.ReportWaiting {
		rec.WaitCondition = input.WaitCondition
		rec.WaitUntil = now.Add(duration)
	}
	if requestReportID != "" {
		rec.ID = requestReportID
	}
	created, err := s.store.CreateReport(ctx, rec)
	if requestReportID != "" && errors.Is(err, domain.ErrReportExists) {
		return reportReplay(created, session, input, duration)
	}
	if err != nil {
		return created, err
	}
	if progress {
		s.progressScanAt = time.Time{}
	}
	if s.onCreated != nil {
		s.onCreated(created)
	}
	// Synchronous on purpose: ao report --done is often the agent's last tool
	// call, so a goroutine would race the turn's completion and could drop the
	// artifact or put it on the next turn.
	if s.artifacts != nil {
		for _, output := range created.Outputs {
			if output.Kind == domain.ReportOutputArtifact {
				s.artifacts.RecordReportedArtifact(ctx, created.SessionID, output.Reference)
			}
		}
	}
	return created, nil
}

// reportReplay is shared by the early durable lookup and the storage-level
// unique ID fence. A retry never replays progress or extends a wait deadline.
func reportReplay(existing domain.ReportRecord, session domain.SessionRecord, input CreateInput, duration time.Duration) (domain.ReportRecord, error) {
	if existing.SessionID != session.ID || existing.ProjectID != session.ProjectID || existing.State != input.State ||
		requestedNote(existing) != input.Note || existing.Message != input.Message || !slices.Equal(existing.Outputs, input.Outputs) ||
		existing.WaitCondition != input.WaitCondition || (input.State == domain.ReportWaiting && existing.WaitUntil.Sub(existing.CreatedAt) != duration) {
		return domain.ReportRecord{}, apierr.Conflict("REPORT_REQUEST_CONFLICT", "Request ID already used for a different report", nil)
	}
	return existing, nil
}
