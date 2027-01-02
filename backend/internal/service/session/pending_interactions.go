package session

import (
	"context"
	"errors"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// awaitingUserLister is the read-only batch query behind the status overlay.
// A store failure retains the recorded status rather than inventing a wait.
// Ported from upstream #13537 (4757f88b), adapted to fork's read model.
type awaitingUserLister interface {
	ListPendingInteractions(context.Context, []domain.SessionID) (map[domain.SessionID][]domain.WorkerWait, error)
}

func canAwaitUser(rec domain.SessionRecord) bool {
	return !rec.IsTerminated && domain.NormalizeSessionMode(rec.Mode) == domain.SessionModeChat &&
		(rec.Activity.State == domain.ActivityActive || rec.Activity.State == domain.ActivityIdle)
}

func (s *Service) sessionsAwaitingUser(ctx context.Context, records []domain.SessionRecord) map[domain.SessionID][]domain.WorkerWait {
	lister, ok := s.store.(awaitingUserLister)
	if !ok {
		return nil
	}
	var ids []domain.SessionID
	for _, rec := range records {
		if canAwaitUser(rec) {
			ids = append(ids, rec.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	waiting, err := lister.ListPendingInteractions(ctx, ids)
	if err != nil {
		if s.logger != nil {
			s.logger.Warn("list sessions awaiting the user", "err", err)
		}
		return nil
	}
	return waiting
}

// Only explicit delivery gates are waits. A PR's general status cannot prove
// that an active worker is paused.
func attachWorkerWaits(rows []domain.Session, chat map[domain.SessionID][]domain.WorkerWait) {
	for i := range rows {
		s := &rows[i]
		if s.Kind != domain.KindWorker || s.IsTerminated || s.HibernatedAt != nil {
			continue
		}
		if waits := chat[s.ID]; len(waits) > 0 {
			s.WorkerWaits = waits
			continue
		}
		if w, ok := s.ActivityWait(); ok {
			s.WorkerWaits = []domain.WorkerWait{w}
			continue
		}
		if s.Activity.State != domain.ActivityIdle {
			continue
		}
		if c := s.WatchedCI; c != nil && c.State == "pending" {
			s.WorkerWaits = append(s.WorkerWaits, domain.NewWorkerWait(s.ID, domain.SessionWaitCI, c.Since, c.URL))
		}
		if q := s.QAWait; q != nil {
			s.WorkerWaits = append(s.WorkerWaits, domain.NewWorkerWait(s.ID, domain.SessionWaitReviewer, q.StartedAt, q.RunID))
		}
		if s.StackMergeGateURL != "" {
			s.WorkerWaits = append(s.WorkerWaits, domain.NewWorkerWait(s.ID, domain.SessionWaitDependency, s.Activity.LastActivityAt, s.StackMergeGateURL))
		}
	}
}

// DeliveryWaits projects explicit gates for the inbox and batch drain without
// a full session read (which can also repair artifacts and output types).
func (s *Service) DeliveryWaits(ctx context.Context, rec domain.SessionRecord) ([]domain.WorkerWait, error) {
	if rec.Activity.State != domain.ActivityIdle || rec.IsTerminated || rec.Kind != domain.KindWorker {
		return nil, nil
	}
	prs, err := s.store.ListPRFactsForSession(ctx, rec.ID)
	if err != nil || len(prs) == 0 {
		return nil, err
	}
	runs, err := s.currentHeadReviewRuns(ctx, rec, prs)
	if err != nil {
		return nil, err
	}
	runs = canonicalizeCurrentHeadReviewRuns(prs, runs)
	prs = deduplicatePRFacts(prs)
	rows := []domain.Session{{SessionRecord: rec, PRs: prs, WatchedCI: s.watchedCI(ctx, rec, prs), StackMergeGateURL: stackMergeGate(prs, runs)}}
	s.attachQAWaits(ctx, rows)
	if rows[0].QAWaitUnavailable {
		return nil, errors.New("worker QA wait unavailable")
	}
	attachWorkerWaits(rows, nil)
	return rows[0].WorkerWaits, nil
}
