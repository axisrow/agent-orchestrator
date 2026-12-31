package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

// InsertQARun records a new QA pass. A hit on the index that lets one pass
// hold a PR head is surfaced as domain.ErrDuplicateQARun, so a racing or
// replayed trigger can fall back to the recorded pass.
func (s *Store) InsertQARun(ctx context.Context, run domain.QARun) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	scenarios, err := json.Marshal(run.Scenarios)
	if err != nil {
		return fmt.Errorf("encode QA run scenarios: %w", err)
	}
	if run.TriggerSource == "" {
		run.TriggerSource = domain.ReviewTriggerManual
	}
	if run.Status == "" {
		run.Status = domain.ReviewRunRunning
	}
	err = s.qw.InsertQARun(ctx, gen.InsertQARunParams{
		ID:            run.ID,
		SessionID:     string(run.SessionID),
		PRURL:         run.PRURL,
		TargetSha:     run.TargetSHA,
		TriggerSource: string(run.TriggerSource),
		Status:        string(run.Status),
		Verdict:       string(run.Verdict),
		Scenarios:     string(scenarios),
		FailureReason: run.FailureReason,
		QaSessionID:   string(run.QASessionID),
		CreatedAt:     run.CreatedAt.UTC(),
	})
	if isSQLiteUnique(err) {
		return fmt.Errorf("insert QA run for session %s pr %s sha %s: %w", run.SessionID, run.PRURL, run.TargetSHA, domain.ErrDuplicateQARun)
	}
	return err
}

// GetQARun returns one QA pass by id, ok=false if none.
func (s *Store) GetQARun(ctx context.Context, id string) (domain.QARun, bool, error) {
	row, err := s.qr.GetQARun(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.QARun{}, false, nil
	}
	if err != nil {
		return domain.QARun{}, false, fmt.Errorf("get QA run %s: %w", id, err)
	}
	return qaRunFromGen(row), true, nil
}

// ListQARunsBySession lists every QA pass recorded for a worker, newest first.
func (s *Store) ListQARunsBySession(ctx context.Context, sessionID domain.SessionID) ([]domain.QARun, error) {
	rows, err := s.qr.ListQARunsBySession(ctx, string(sessionID))
	if err != nil {
		return nil, fmt.Errorf("list QA runs for session %s: %w", sessionID, err)
	}
	runs := make([]domain.QARun, 0, len(rows))
	for _, row := range rows {
		runs = append(runs, qaRunFromGen(row))
	}
	return runs, nil
}

// SetQARunSession records the QA worker session started for a running pass.
func (s *Store) SetQARunSession(ctx context.Context, runID string, sessionID domain.SessionID) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	n, err := s.qw.SetQARunSession(ctx, gen.SetQARunSessionParams{QaSessionID: string(sessionID), ID: runID})
	return n > 0, err
}

// ListRunningQARuns lists every running pass across the daemon, oldest first.
func (s *Store) ListRunningQARuns(ctx context.Context) ([]domain.QARun, error) {
	rows, err := s.qr.ListRunningQARuns(ctx)
	if err != nil {
		return nil, fmt.Errorf("list running QA runs: %w", err)
	}
	runs := make([]domain.QARun, 0, len(rows))
	for _, row := range rows {
		runs = append(runs, qaRunFromGen(row))
	}
	return runs, nil
}

// CompleteQARun records a submitted report. Only a running pass moves, so of
// two submits for one pass exactly one is recorded.
func (s *Store) CompleteQARun(ctx context.Context, id string, verdict domain.QAVerdict, scenarios []domain.QAScenario, endedAt time.Time) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	raw, err := json.Marshal(scenarios)
	if err != nil {
		return false, fmt.Errorf("encode QA run scenarios: %w", err)
	}
	n, err := s.qw.CompleteQARun(ctx, gen.CompleteQARunParams{
		Verdict: string(verdict), Scenarios: string(raw), EndedAt: timeToNullTime(endedAt), ID: id,
	})
	return n > 0, err
}

// FailQARun ends a running pass without a report.
func (s *Store) FailQARun(ctx context.Context, id, reason string, endedAt time.Time) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	n, err := s.qw.FailQARun(ctx, gen.FailQARunParams{FailureReason: reason, EndedAt: timeToNullTime(endedAt), ID: id})
	return n > 0, err
}

func qaRunFromGen(row gen.QaRun) domain.QARun {
	run := domain.QARun{
		ID:            row.ID,
		SessionID:     domain.SessionID(row.SessionID),
		PRURL:         row.PRURL,
		TargetSHA:     row.TargetSha,
		QASessionID:   domain.SessionID(row.QaSessionID),
		TriggerSource: domain.ReviewTriggerSource(row.TriggerSource),
		Status:        domain.ReviewRunStatus(row.Status),
		Verdict:       domain.QAVerdict(row.Verdict),
		FailureReason: row.FailureReason,
		CreatedAt:     row.CreatedAt,
		EndedAt:       nullTimeToTimePtr(row.EndedAt),
	}
	_ = json.Unmarshal([]byte(row.Scenarios), &run.Scenarios)
	return run
}
