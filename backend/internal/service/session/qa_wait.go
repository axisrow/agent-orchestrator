package session

import (
	"context"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/qa"
)

// Only a required QA pass blocks delivery (see pr.requirePassedQA). Read the
// running set once, without triggering QA or retiring stale passes on a read.
func (s *Service) attachQAWaits(ctx context.Context, sessions []domain.Session) {
	var candidates map[domain.SessionID]*domain.Session
	for i := range sessions {
		row := &sessions[i]
		if row.IsTerminated || row.Kind != domain.KindWorker || row.Activity.State != domain.ActivityIdle || len(row.PRs) == 0 {
			continue
		}
		if candidates == nil {
			candidates = make(map[domain.SessionID]*domain.Session)
		}
		candidates[row.ID] = row
	}
	if len(candidates) == 0 {
		return
	}
	runs, err := s.store.ListRunningQARuns(ctx)
	if err != nil {
		if s.logger != nil {
			s.logger.Warn("list running QA passes", "err", err)
		}
		for _, row := range candidates {
			row.QAWaitUnavailable = true
		}
		return
	}
	enabled := make(map[domain.ProjectID]bool)
	for _, run := range runs {
		row := candidates[run.SessionID]
		if row == nil || row.QAWait != nil || run.Status != domain.ReviewRunRunning || run.EndedAt != nil || run.TargetSHA == "" || run.ID == "" || run.QASessionID == "" {
			continue
		}
		for _, pr := range row.PRs {
			if pr.Closed || pr.Merged || pr.URL != run.PRURL || !strings.EqualFold(pr.HeadSHA, run.TargetSHA) {
				continue
			}
			if _, known := enabled[row.ProjectID]; !known {
				project, found, err := s.store.GetProject(ctx, string(row.ProjectID))
				if err != nil || !found {
					row.QAWaitUnavailable = true
					break
				}
				mode := qa.Mode(project.Config.QAMode)
				enabled[row.ProjectID] = mode == qa.ModeManual || mode == qa.ModeAuto
			}
			if enabled[row.ProjectID] {
				row.QAWait = &domain.QAWait{PRURL: pr.URL, RunID: run.ID, QASessionID: run.QASessionID, PRNumber: pr.Number, StartedAt: run.CreatedAt}
			}
			break
		}
	}
}
