package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

// IncomingPRStatus reads one consistent observer snapshot and its receipt.
// The bool is false until an SCM write has supplied a provider opening time.
func (s *Store) IncomingPRStatus(ctx context.Context, url string, now time.Time) (domain.IncomingPRStatus, bool, error) {
	row, err := s.qr.GetIncomingPRReceipt(ctx, url)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.IncomingPRStatus{}, false, nil
	}
	if err != nil {
		return domain.IncomingPRStatus{}, false, err
	}
	pr, report, err := incomingPRFacts(row)
	if err != nil {
		return domain.IncomingPRStatus{}, false, err
	}
	return pr.IncomingPRAt(now, report), true, nil
}

func incomingPRFacts(row gen.GetIncomingPRReceiptRow) (domain.PullRequest, domain.IncomingPRReport, error) {
	pr := prRowFromGen(row.PR)
	pr.CreatedAtProvider = row.Deadline.Add(-domain.IncomingPRDecisionWindow)
	var report domain.IncomingPRReport
	if row.Report != "" {
		if err := json.Unmarshal([]byte(row.Report), &report); err != nil {
			return pr, report, err
		}
	}
	return pr, report, nil
}

// RecordIncomingPRReport accepts trusted, explicitly scoped evidence only.
// Replays, stale reports and waits after a decision are no-ops. A new head
// or lifecycle transition clears the receipt's report in the PR transaction.
func (s *Store) RecordIncomingPRReport(ctx context.Context, report domain.IncomingPRReport, now time.Time) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	changed := false
	err := s.inTx(ctx, "record incoming PR report", func(q *gen.Queries) error {
		row, err := q.GetIncomingPRReceipt(ctx, report.URL)
		if err != nil {
			return err
		}
		pr, previous, err := incomingPRFacts(row)
		if err != nil {
			return err
		}
		if report.CreatedAt.Before(timeFromNull(row.InvalidatedAt)) || pr.IncomingPRAt(now, report).Report.State == "" {
			return domain.ErrInvalidReport
		}
		if previous.Decision != "" || !report.CreatedAt.After(previous.CreatedAt) {
			return nil
		}
		data, err := json.Marshal(report)
		if err != nil {
			return err
		}
		if err := q.SetIncomingPRReport(ctx, gen.SetIncomingPRReportParams{PRURL: pr.URL, Report: string(data)}); err != nil {
			return err
		}
		changed = true
		return nil
	})
	return changed && err == nil, err
}
