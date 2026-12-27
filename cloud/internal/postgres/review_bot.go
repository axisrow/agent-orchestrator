package postgres

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"

	bot "github.com/aoagents/agent-orchestrator/backend/pkg/reviewbot"
)

// PutReviewEvent retains only a normalized envelope. The raw body may contain
// secrets. A replay with a different delivery header must not revive a command.
func (s *Store) PutReviewEvent(ctx context.Context, key string, e bot.Event) error {
	if e.Action == "revoke" {
		_, err := s.pool.Exec(ctx, "INSERT INTO ao_review_bot_revoked(scope) VALUES($1) ON CONFLICT DO NOTHING", key)
		return err
	}
	data, err := json.Marshal(e)
	if err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx, `INSERT INTO ao_review_bot_inbox(scope,delivery,digest,payload)
 VALUES($1,$2,$3,$4) ON CONFLICT DO NOTHING`, key, e.Delivery, e.Digest, data)
	if err != nil || tag.RowsAffected() == 1 {
		return err
	}
	var conflict bool
	err = s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM ao_review_bot_inbox WHERE scope=$1 AND delivery=$2 AND digest<>$3)`, key, e.Delivery, e.Digest).Scan(&conflict)
	if conflict {
		return bot.ErrDenied
	}
	return err
}

func (s *Store) ReviewRevoked(ctx context.Context, key string) (bool, error) {
	var revoked bool
	err := s.pool.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM ao_review_bot_revoked WHERE scope=$1)", key).Scan(&revoked)
	return revoked, err
}

// One daemon per pilot installation. Return the oldest unacknowledged event
// until the local SQLite transaction has committed, including across restart.
func (s *Store) NextReviewEvent(ctx context.Context, key string) (*bot.Event, error) {
	var e bot.Event
	err := s.pool.QueryRow(ctx, "SELECT payload FROM ao_review_bot_inbox WHERE scope=$1 AND acknowledged_at IS NULL ORDER BY seq LIMIT 1", key).Scan(&e)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &e, err
}

func (s *Store) AckReviewEvent(ctx context.Context, key, id string) error {
	_, err := s.pool.Exec(ctx, "UPDATE ao_review_bot_inbox SET acknowledged_at=now() WHERE scope=$1 AND delivery=$2 AND acknowledged_at IS NULL", key, id)
	return err
}

// Reserve before POST. Even a second daemon or duplicate RPC cannot race the
// first attempt. Only the exact saved payload can use the single delayed retry.
func (s *Store) ReserveReview(ctx context.Context, key, revision, run, digest string, retry bool) error {
	tag, err := s.pool.Exec(ctx, `INSERT INTO ao_review_bot_attempt AS a(scope,revision,run_id,request_hash,attempts)
 VALUES($1,$2,$3,$4,1) ON CONFLICT(scope,revision) DO UPDATE SET attempts=a.attempts+1, attempted_at=now()
 WHERE $5 AND a.run_id=$3 AND a.request_hash=$4 AND a.attempts=1 AND a.attempted_at<now()-interval '30 seconds'`, key, revision, run, digest, retry)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return bot.ErrUnavailable
	}
	return nil
}
