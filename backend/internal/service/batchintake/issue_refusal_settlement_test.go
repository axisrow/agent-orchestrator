package batchintake

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

type issueRefusalSpawner struct{}

func (issueRefusalSpawner) Spawn(context.Context, ports.SpawnConfig) (domain.Session, int, int, error) {
	return domain.Session{}, 0, 0, apierr.Conflict("SPAWN_ISSUE_ALREADY_OWNED", "private owner text", nil)
}

type issueRefusalSettlementStore struct {
	Store
	applied bool
	err     error
	calls   int
}

func (s *issueRefusalSettlementStore) FailBatchIntakeItem(_ context.Context, id domain.BatchIntakeItemID, attempt int64, reason string, _ time.Time) (bool, error) {
	s.calls++
	if id != "fixture" || attempt != 2 || reason != "spawn rejected: issue already owned" {
		return false, errors.New("wrong settlement identity")
	}
	return s.applied, s.err
}

func TestIssueRefusalMustDurablySettleBeforeContinuing(t *testing.T) {
	for _, tc := range []struct {
		name    string
		applied bool
		err     error
		want    bool
	}{
		{name: "durably failed", applied: true, want: true},
		{name: "stale attempt"},
		{name: "write failure", err: errors.New("injected write failure")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &issueRefusalSettlementStore{applied: tc.applied, err: tc.err}
			svc := &Service{store: store, spawner: issueRefusalSpawner{}}
			item := domain.BatchIntakeItem{ID: "fixture", AttemptCount: 2,
				Plan: &domain.BatchIntakePlanFacts{SpawnIssue: "fixture/repo#42"}}
			if got := svc.dispatch(t.Context(), item, time.Unix(1, 0)); got != tc.want {
				t.Fatalf("continue=%t want %t", got, tc.want)
			}
			if store.calls != 1 {
				t.Fatalf("settlement calls=%d", store.calls)
			}
		})
	}
}
