package store

import (
	"context"
	"encoding/json"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

type savedStandaloneReview struct {
	domain.StandaloneReview
	Attempt string `json:"attempt,omitempty"`
	Handle  string `json:"handle,omitempty"`
}

// SaveStandaloneReview checkpoints one independent run in the daemon database.
func (s *Store) SaveStandaloneReview(ctx context.Context, job domain.StandaloneReview) error {
	data, err := json.Marshal(savedStandaloneReview{StandaloneReview: job, Attempt: job.LaunchID, Handle: job.HandleID})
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
		var row savedStandaloneReview
		if err := json.Unmarshal([]byte(data), &row); err != nil {
			return nil, err
		}
		jobs[i] = row.StandaloneReview
		jobs[i].LaunchID = row.Attempt
		jobs[i].HandleID = row.Handle
	}
	return jobs, nil
}
