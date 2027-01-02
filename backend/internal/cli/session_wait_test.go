package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func waitFixture() sessionDTO {
	birth := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)
	return sessionDTO{ID: "demo-1", ProjectID: "demo", CreatedAt: birth,
		StatusReadiness: "ready", ProvisionState: "ready", TerminalHandleID: "own-handle", Status: "idle",
		Activity: sessionActivity{State: "idle", LastActivityAt: birth.Add(time.Second)}}
}

func TestSessionWaitRequiresObservedActivity(t *testing.T) {
	s := waitFixture()
	var prior sessionWaitObservation
	if r, done, _ := observeSessionWait(s.ID, s, &prior); done || r.CompletionConfirmed {
		t.Fatal("initial idle was treated as completion")
	}
	s.Activity.State = "active"
	s.Activity.LastActivityAt = s.Activity.LastActivityAt.Add(time.Second)
	if _, done, _ := observeSessionWait(s.ID, s, &prior); done {
		t.Fatal("active settled")
	}
	s.Activity.State = "idle"
	if _, done, _ := observeSessionWait(s.ID, s, &prior); done {
		t.Fatal("same activity cursor settled")
	}
	s.Activity.LastActivityAt = s.Activity.LastActivityAt.Add(time.Second)
	r, done, code := observeSessionWait(s.ID, s, &prior)
	if !done || code != 0 || r.State != "activity_settled" || r.CompletionConfirmed {
		t.Fatalf("observed settlement = %+v done=%v code=%d", r, done, code)
	}
}

func TestSessionWaitWorkingIdleContradiction(t *testing.T) {
	for _, tc := range []struct {
		status, want string
		code         int
	}{
		{"working", "unverified", 1},
		{"idle", "activity_settled", 0},
		{"pr_open", "activity_settled", 0},
	} {
		t.Run(tc.status, func(t *testing.T) {
			s := waitFixture()
			s.Status, s.Activity.State = "working", "active"
			var prior sessionWaitObservation
			if _, done, _ := observeSessionWait(s.ID, s, &prior); done {
				t.Fatal("active settled")
			}
			s.Status, s.Activity.State = tc.status, "idle"
			s.Activity.LastActivityAt = s.Activity.LastActivityAt.Add(time.Second)
			r, done, code := observeSessionWait(s.ID, s, &prior)
			if !done || code != tc.code || r.State != tc.want || r.CompletionConfirmed {
				t.Fatalf("observed settlement = %+v done=%v code=%d", r, done, code)
			}
		})
	}
}

func TestSessionWaitRefusesUnverifiedOrReplaced(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		mutate     func(*sessionDTO)
	}{
		{"unknown status", "unverified", func(s *sessionDTO) { s.Status = "DO_NOT_PRINT_PRIVATE_STATUS" }},
		{"unknown_error", "unverified", func(s *sessionDTO) { s.Status = "unknown_error" }},
		{"derived terminated", "terminated", func(s *sessionDTO) { s.Status = "terminated" }},
		{"derived exited", "exited", func(s *sessionDTO) { s.Status = "exited" }},
		{"private readiness", "unverified", func(s *sessionDTO) { s.StatusReadiness = "DO_NOT_PRINT_PRIVATE_STATUS" }},
		{"missing readiness", "unverified", func(s *sessionDTO) { s.StatusReadiness = "" }},
		{"unavailable", "unverified", func(s *sessionDTO) { s.StatusReadiness = "unavailable" }},
		{"no signal", "no_signal", func(s *sessionDTO) { s.Status = "no_signal" }},
		{"wrong row", "unverified", func(s *sessionDTO) { s.ID = "other-1" }},
		{"reused id", "identity_changed", func(s *sessionDTO) { s.CreatedAt = s.CreatedAt.Add(time.Hour) }},
		{"other terminal", "identity_changed", func(s *sessionDTO) { s.TerminalHandleID = "other-handle" }},
		{"other project", "identity_changed", func(s *sessionDTO) { s.ProjectID = "other" }},
		{"backwards cursor", "unverified", func(s *sessionDTO) { s.Activity.LastActivityAt = s.CreatedAt }},
		{"missing cursor", "unverified", func(s *sessionDTO) { s.Activity.LastActivityAt = time.Time{} }},
		{"exited", "exited", func(s *sessionDTO) { s.Activity.State = "exited" }},
		{"terminated", "terminated", func(s *sessionDTO) { s.IsTerminated = true }},
		{"failed provision", "failed", func(s *sessionDTO) { s.ProvisionState = "failed" }},
		{"turn failed", "turn_failed", func(s *sessionDTO) { s.LastTurnError = "private provider detail" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := waitFixture()
			var prior sessionWaitObservation
			s.Activity.State = "active"
			observeSessionWait(s.ID, s, &prior)
			s.Activity.State = "idle"
			tc.mutate(&s)
			r, done, code := observeSessionWait("demo-1", s, &prior)
			if !done || code != 1 || r.State != tc.want || r.CompletionConfirmed || strings.Contains(r.Status+r.Readiness, "DO_NOT_PRINT") {
				t.Fatalf("got %+v done=%v code=%d", r, done, code)
			}
		})
	}
}

func TestSessionWaitCheckingClearsPreviousActivityProof(t *testing.T) {
	s := waitFixture()
	var prior sessionWaitObservation
	s.Activity.State = "active"
	observeSessionWait(s.ID, s, &prior)
	s.StatusReadiness = "checking"
	if _, done, _ := observeSessionWait(s.ID, s, &prior); done {
		t.Fatal("checking settled")
	}
	s.StatusReadiness, s.Activity.State = "ready", "idle"
	s.Activity.LastActivityAt = s.Activity.LastActivityAt.Add(time.Second)
	if _, done, _ := observeSessionWait(s.ID, s, &prior); done {
		t.Fatal("stale pre-recovery activity settled")
	}
}

func TestSessionWaitUsesDurableSafeWaitReasons(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		reason     domain.SessionWaitReason
	}{
		{"approval", "needs_input", domain.SessionWaitApproval},
		{"question", "needs_input", domain.SessionWaitQuestion},
		{"instruction", "needs_input", domain.SessionWaitInstruction},
		{"quota", "waiting", domain.SessionWaitQuota},
		{"dependency", "waiting", domain.SessionWaitDependency},
		{"CI", "waiting", domain.SessionWaitCI},
		{"review", "waiting", domain.SessionWaitReviewer},
		{"unknown", "waiting", domain.SessionWaitUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := waitFixture()
			w := domain.NewWorkerWait(domain.SessionID(s.ID), tc.reason, s.Activity.LastActivityAt, "fixture-native")
			w.Description = "untrusted private detail"
			s.WorkerWaits = []domain.WorkerWait{w, w}
			var prior sessionWaitObservation
			r, done, code := observeSessionWait(s.ID, s, &prior)
			if !done || code != 3 || r.State != tc.want || len(r.WorkerWaits) != 1 ||
				r.WorkerWaits[0].ID != w.ID || r.WorkerWaits[0].Reason != tc.reason ||
				r.WorkerWaits[0].StartedAt != w.StartedAt || strings.Contains(r.WorkerWaits[0].Description, "private") || r.CompletionConfirmed {
				t.Fatalf("wait result %+v done=%v code=%d", r, done, code)
			}
		})
	}
	s := waitFixture()
	s.Activity.State = "blocked"
	s.WorkerWaits = []domain.WorkerWait{{ID: "not-an-id", State: "pending"}}
	var prior sessionWaitObservation
	r, done, code := observeSessionWait(s.ID, s, &prior)
	if !done || code != 3 || r.State != "needs_input_unknown" || len(r.WorkerWaits) != 0 {
		t.Fatalf("fabricated durable wait: %+v", r)
	}
	s = waitFixture()
	s.Status = "needs_input"
	r, done, code = observeSessionWait(s.ID, s, &sessionWaitObservation{})
	if !done || code != 3 || r.State != "needs_input_unknown" {
		t.Fatalf("contradictory status settled: %+v", r)
	}
	s = waitFixture()
	w := domain.NewWorkerWait(domain.SessionID(s.ID), domain.SessionWaitApproval, s.Activity.LastActivityAt, "resolved")
	w.State = "resolved"
	s.WorkerWaits = []domain.WorkerWait{w}
	if _, done, _ := observeSessionWait(s.ID, s, &sessionWaitObservation{}); done {
		t.Fatal("resolved wait remained pending")
	}
}

func TestSessionWaitLoopIndependentSessionAndTimeout(t *testing.T) {
	t.Run("independent blocker", func(t *testing.T) {
		s := waitFixture()
		calls := []string{}
		var result sessionWaitResult
		err := waitSessionActivity(t.Context(), []string{"demo-1", "demo-2"}, time.Millisecond,
			func(_ context.Context, id string) (sessionDTO, error) {
				calls = append(calls, id)
				row := s
				row.ID = id
				if id == "demo-1" {
					row.Activity.State = "active"
				} else {
					row.Activity.State = "waiting_input"
				}
				return row, nil
			}, func(r sessionWaitResult, code int) error {
				result = r
				if code != 3 {
					t.Fatalf("code=%d", code)
				}
				return nil
			})
		if err != nil || result.SessionID != "demo-2" || strings.Join(calls, ",") != "demo-1,demo-2" {
			t.Fatalf("result=%+v calls=%v err=%v", result, calls, err)
		}
	})
	t.Run("idle timeout", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Millisecond)
		defer cancel()
		var result sessionWaitResult
		err := waitSessionActivity(ctx, []string{"demo-1"}, time.Millisecond,
			func(context.Context, string) (sessionDTO, error) { return waitFixture(), nil },
			func(r sessionWaitResult, code int) error {
				result = r
				if code != 4 {
					t.Fatalf("code=%d", code)
				}
				return nil
			})
		if err != nil || result.State != "timeout" || result.CompletionConfirmed {
			t.Fatalf("result=%+v err=%v", result, err)
		}
	})
	t.Run("cancel before read", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		err := waitSessionActivity(ctx, []string{"demo-1"}, time.Millisecond,
			func(context.Context, string) (sessionDTO, error) {
				t.Fatal("read after cancellation")
				return sessionDTO{}, nil
			}, func(sessionWaitResult, int) error { t.Fatal("result after cancellation"); return nil })
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("lost status", func(t *testing.T) {
		lost := errors.New("DO_NOT_PRINT_PRIVATE_API_DETAIL")
		err := waitSessionActivity(t.Context(), []string{"demo-1"}, time.Millisecond,
			func(context.Context, string) (sessionDTO, error) { return sessionDTO{}, lost },
			func(sessionWaitResult, int) error { t.Fatal("lost read produced a result"); return nil })
		if err == nil || errors.Is(err, lost) || strings.Contains(err.Error(), lost.Error()) {
			t.Fatalf("err=%v", err)
		}
	})
}

func TestSessionWaitCommandUsesOnlyScopedStatusReads(t *testing.T) {
	cfg := setConfigEnv(t)
	log := &sessionRequestLog{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.append(r)
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && r.URL.Path == "/internal/telemetry/cli-invoked" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/sessions/demo-1" {
			http.NotFound(w, r)
			return
		}
		row := waitFixture()
		row.Activity.State = "blocked"
		row.WorkerWaits = []domain.WorkerWait{domain.NewWorkerWait(domain.SessionID(row.ID), domain.SessionWaitApproval, row.Activity.LastActivityAt, "fixture")}
		_ = json.NewEncoder(w).Encode(sessionResponse{Session: row})
	}))
	t.Cleanup(srv.Close)
	writeRunFileFor(t, cfg, srv)
	out, _, err := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }},
		"session", "wait", "demo-1", "--project", "demo", "--json")
	if ExitCode(err) != 3 {
		t.Fatalf("exit=%d err=%v output=%s", ExitCode(err), err, out)
	}
	var result sessionWaitResult
	if err := json.Unmarshal([]byte(out), &result); err != nil || result.State != "needs_input" ||
		result.CompletionConfirmed || len(result.WorkerWaits) != 1 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if got := log.all(); !reflect.DeepEqual(got, []string{"GET /api/v1/sessions/demo-1"}) {
		t.Fatalf("unexpected requests: %v", got)
	}
}

func TestSessionWaitCommandRedactsHTTPError(t *testing.T) {
	cfg := setConfigEnv(t)
	log := &sessionRequestLog{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.append(r)
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && r.URL.Path == "/internal/telemetry/cli-invoked" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/sessions/demo-1" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"forbidden","message":"DO_NOT_PRINT_PRIVATE_API_DETAIL","details":{"token":"DO_NOT_PRINT_PRIVATE_API_DETAIL"}}`))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	writeRunFileFor(t, cfg, srv)
	out, errOut, err := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }},
		"session", "wait", "demo-1", "--json")
	if ExitCode(err) != 1 || err == nil || strings.Contains(out+errOut+err.Error(), "DO_NOT_PRINT_PRIVATE_API_DETAIL") {
		t.Fatalf("exit=%d err=%v output=%s", ExitCode(err), err, out)
	}
	if got := log.all(); !reflect.DeepEqual(got, []string{"GET /api/v1/sessions/demo-1"}) {
		t.Fatalf("unexpected requests: %v", got)
	}
}
