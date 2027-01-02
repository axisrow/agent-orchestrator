package session

import (
	"context"
	"errors"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	sessionmanager "github.com/aoagents/agent-orchestrator/backend/internal/session_manager"
)

func TestSpawnRuntimeStopUnconfirmedIsNotRetryableTimeout(t *testing.T) {
	err := errors.Join(sessionmanager.ErrSpawnCommit, context.DeadlineExceeded, sessionmanager.ErrSpawnRuntimeStopUnconfirmed)
	for _, mapError := range []func(error) error{toSpawnAPIError, toAPIError} {
		var actual *apierr.Error
		if mapped := mapError(err); !errors.As(mapped, &actual) || actual.Kind != apierr.KindConflict ||
			actual.Code != "SPAWN_RUNTIME_STOP_UNCONFIRMED" {
			t.Fatalf("uncertain runtime was reported as retryable timeout: %v", mapped)
		}
	}
	var timeout *apierr.Error
	if mapped := toSpawnAPIError(context.DeadlineExceeded); !errors.As(mapped, &timeout) ||
		timeout.Code != "SPAWN_TIMEOUT" || timeout.Kind != apierr.KindUnavailable {
		t.Fatalf("existing ordinary timeout changed: %v", mapped)
	}
}
