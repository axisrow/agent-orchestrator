package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

// TouchPRSeenForAutomaticMerge accepts only the caller's exact already
// verified open PR and implementation incarnation. Unlike ordinary observer
// TouchPRSeen, it must refuse a replaced owner, head, base or target rather
// than stamp a different observation. This transaction advances only the
// existing freshness cursor, monotonically. It is not grant issuance, an
// authenticated receipt or a terminal projection. The immutable daemon grant
// revision is bound separately in the controller's evidence/journal digest.
func (s *Store) TouchPRSeenForAutomaticMerge(ctx context.Context, subject domain.WorkflowCheckSubject, worker domain.SessionID, workerCreated time.Time, project string, observedAt time.Time) (bool, error) {
	if worker == "" || !validPRMergeIntentTime(workerCreated) || !validPRMergeIntentTime(observedAt) ||
		!validPRMergeIntentText(project) || !validPRMergeIntentText(subject.PRURL) || subject.Provider != "github" || subject.Host != "github.com" ||
		!validPRMergeIntentText(subject.Repository) || !validPRMergeIntentText(subject.ProviderPRID) || !validPRMergeIntentText(subject.TargetBranch) ||
		subject.Number <= 0 || !validPRMergeIntentSHA(subject.HeadSHA) || !validPRMergeIntentSHA(subject.BaseSHA) || len(subject.HeadSHA) != len(subject.BaseSHA) {
		return false, nil
	}
	if ctx.Value(conversationProjectionTxKey{}) != nil {
		return false, errors.New("automatic PR freshness requires its own transaction")
	}
	if err := s.writeMu.LockContext(ctx); err != nil {
		return false, err
	}
	defer s.writeMu.Unlock()
	matched := false
	err := s.inTx(ctx, "touch exact automatic merge PR seen", func(q *gen.Queries) error {
		raw, err := q.GetPR(ctx, subject.PRURL)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		p := prRowFromGen(raw)
		if p.URL != subject.PRURL || p.Number != subject.Number || p.Provider != subject.Provider || p.Host != subject.Host || p.Repo != subject.Repository ||
			p.ProviderID != subject.ProviderPRID || p.HeadSHA != subject.HeadSHA || p.BaseSHA != subject.BaseSHA || p.TargetBranch != subject.TargetBranch ||
			p.SessionID != worker || p.Draft || p.Merged || p.Closed {
			return nil
		}
		w, err := q.GetSession(ctx, worker)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if w.ID != worker || w.ProjectID == nil || string(*w.ProjectID) != project || !w.CreatedAt.Equal(workerCreated) ||
			w.Kind != domain.KindWorker || w.ReviewOnly || (w.TaskRole != "" && w.TaskRole != domain.TaskRoleImplementation) {
			return nil
		}
		if p.LastSeenAt.Before(observedAt) {
			if err := q.TouchPRSeen(ctx, gen.TouchPRSeenParams{URL: p.URL, LastSeenAt: sql.NullTime{Time: observedAt, Valid: true}}); err != nil {
				return err
			}
		}
		matched = true
		return nil
	})
	return matched && err == nil, err
}
