package store

import (
	"context"
	"encoding/json"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// SaveStandaloneReview checkpoints one independent run in the daemon database.
func (s *Store) SaveStandaloneReview(ctx context.Context, job domain.StandaloneReview) error {
	data, err := json.Marshal(job)
	if err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err = s.writeDB.ExecContext(ctx, `INSERT INTO standalone_reviews(id,pr_url,head_sha,base_sha,payload)
 VALUES(?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET payload=excluded.payload`,
		job.Run.ID, job.Run.PRURL, job.Run.TargetSHA, job.BaseSHA, string(data))
	return err
}

// ListStandaloneReviews returns independent runs in reverse admission order.
func (s *Store) ListStandaloneReviews(ctx context.Context) ([]domain.StandaloneReview, error) {
	rows, err := s.readDB.QueryContext(ctx, "SELECT payload FROM standalone_reviews ORDER BY rowid DESC")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	jobs := []domain.StandaloneReview{}
	for rows.Next() {
		var data []byte
		var job domain.StandaloneReview
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(data, &job); err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}
