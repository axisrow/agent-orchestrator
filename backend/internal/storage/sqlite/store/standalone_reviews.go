package store

import (
	"context"
	"encoding/json"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

// SaveStandaloneReview checkpoints one independent run in the daemon database.
func (s *Store) SaveStandaloneReview(ctx context.Context, job domain.StandaloneReview) error {
	data, err := json.Marshal(job)
	if err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.qw.SaveStandaloneReview(ctx, gen.SaveStandaloneReviewParams{
		ID:      job.Run.ID,
		PRURL:   job.Run.PRURL,
		HeadSha: job.Run.TargetSHA,
		BaseSha: job.BaseSHA,
		Payload: string(data),
	})
}

// ListStandaloneReviews returns independent runs in reverse admission order.
func (s *Store) ListStandaloneReviews(ctx context.Context) ([]domain.StandaloneReview, error) {
	rows, err := s.qr.ListStandaloneReviews(ctx)
	if err != nil {
		return nil, err
	}
	jobs := make([]domain.StandaloneReview, len(rows))
	for i, data := range rows {
		if err := json.Unmarshal([]byte(data), &jobs[i]); err != nil {
			return nil, err
		}
	}
	return jobs, nil
}
