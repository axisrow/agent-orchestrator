package qa_test

import (
	"reflect"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	qacore "github.com/aoagents/agent-orchestrator/backend/internal/qa"
	qasvc "github.com/aoagents/agent-orchestrator/backend/internal/service/qa"
)

// Real SQLite state and actual QA reconciliation; no agent or provider.
func TestReconcileQAExhaustedRetryEpisode(t *testing.T) {
	retryAt := time.Now().UTC().Add(time.Minute)
	for _, tc := range []struct {
		name     string
		activity domain.ActivityState
		attempts *domain.SessionProvisionAttempts
		want     domain.ReviewRunStatus
	}{
		{"exhausted", domain.ActivityExited, &domain.SessionProvisionAttempts{Attempts: 3, Limit: 3, Done: true}, domain.ReviewRunFailed},
		{"non-retryable", domain.ActivityExited, &domain.SessionProvisionAttempts{Attempts: 1, Limit: 3, Done: true}, domain.ReviewRunFailed},
		{"retry-pending", domain.ActivityExited, &domain.SessionProvisionAttempts{Attempts: 1, Limit: 3, NextRetryAt: &retryAt}, domain.ReviewRunRunning},
		{"retry-in-flight", domain.ActivityExited, &domain.SessionProvisionAttempts{Attempts: 1, Limit: 3}, domain.ReviewRunRunning},
		{"retry-not-yet-armed", domain.ActivityExited, nil, domain.ReviewRunRunning},
		{"active", domain.ActivityActive, &domain.SessionProvisionAttempts{Attempts: 1, Limit: 3}, domain.ReviewRunRunning},
		{"active-with-old-episode", domain.ActivityActive, &domain.SessionProvisionAttempts{Attempts: 3, Limit: 3, Done: true}, domain.ReviewRunRunning},
		{"idle-with-old-episode", domain.ActivityIdle, &domain.SessionProvisionAttempts{Attempts: 3, Limit: 3, Done: true}, domain.ReviewRunRunning},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.approveHead()
			qa := f.newQA(t)
			seedRunningPass(t, f.store, f.worker, "qa-pass", string(qa))
			rec, ok, err := f.store.GetSession(f.ctx, qa)
			if err != nil || !ok {
				t.Fatalf("fixture session: %v %v", ok, err)
			}
			rec.Activity = domain.Activity{State: tc.activity, LastActivityAt: time.Now().UTC()}
			rec.IsTerminated = false
			if err := f.store.UpdateSession(f.ctx, rec); err != nil {
				t.Fatal(err)
			}
			if err := f.store.SetSessionProvisionAttempts(f.ctx, qa, tc.attempts, time.Now()); err != nil {
				t.Fatal(err)
			}
			rec, ok, err = f.store.GetSession(f.ctx, qa)
			if err != nil || !ok || rec.IsTerminated || rec.Activity.State != tc.activity ||
				!reflect.DeepEqual(rec.ProvisionAttempts, tc.attempts) {
				t.Fatalf("fixture facts not persisted: state=%s attempts=%+v terminated=%t err=%v", rec.Activity.State, rec.ProvisionAttempts, rec.IsTerminated, err)
			}
			svc := f.service(f.store, qacore.ModeManual, f.launcher)
			if err := svc.ReconcileOrphans(f.ctx); err != nil {
				t.Fatal(err)
			}
			got, reason, _ := passState(t, f.store, "qa-pass")
			if got != tc.want || (tc.want == domain.ReviewRunFailed && reason != qasvc.FailureQASessionEnded) {
				t.Fatalf("exited=%v attempts=%+v QA=%s (%s), want %s", tc.activity, rec.ProvisionAttempts, got, reason, tc.want)
			}
			if err := svc.ReconcileOrphans(f.ctx); err != nil {
				t.Fatal(err)
			}
			// A closed episode frees the head; a live or pending session
			// keeps holding it and must not be duplicated.
			res, err := svc.Trigger(f.ctx, f.worker, "", domain.ReviewTriggerManual)
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == domain.ReviewRunFailed {
				if !res.Created || res.Run.ID == "qa-pass" || f.launcher.count() != 1 {
					t.Fatalf("expected new pass, got created=%v id=%s launched=%d", res.Created, res.Run.ID, f.launcher.count())
				}
			} else if res.Created || res.Run.ID != "qa-pass" || f.launcher.count() != 0 {
				t.Fatalf("expected reuse of existing pass, got created=%v id=%s launched=%d", res.Created, res.Run.ID, f.launcher.count())
			}
		})
	}
}
