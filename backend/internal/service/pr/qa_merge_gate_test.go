package pr

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

// Real SQLite + actual ActionService; SCM is synthetic. No network or provider merge.
func TestActionServiceMerge_QAGate(t *testing.T) {
	for _, mode := range []string{"auto", "manual", "off", ""} {
		for _, state := range []string{"none", "running", "failed", "blocked", "launch-failed", "stale", "other-pr", "retry-pass", "passed"} {
			t.Run(mode+"/"+state, func(t *testing.T) {
				ctx := context.Background()
				now := time.Now().UTC()
				store := sqlitetest.MustOpenAt(t, t.TempDir())
				pr, scm := mergeableActionFixture()
				if err := store.UpsertProject(ctx, domain.ProjectRecord{ID: "qa-test", Path: t.TempDir(), RegisteredAt: now, Config: domain.ProjectConfig{QAMode: mode}}); err != nil {
					t.Fatal(err)
				}
				session, err := store.CreateSession(ctx, domain.SessionRecord{ProjectID: "qa-test", Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode, CreatedAt: now, UpdatedAt: now})
				if err != nil {
					t.Fatal(err)
				}
				pr.SessionID = session.ID
				if err := store.WriteSCMObservation(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
					t.Fatal(err)
				}
				run := domain.QARun{ID: "qa", SessionID: session.ID, PRURL: pr.URL, TargetSHA: pr.HeadSHA, CreatedAt: now}
				if state == "stale" {
					run.TargetSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
				}
				if state == "other-pr" {
					run.PRURL = "https://github.com/acme/widgets/pull/41"
				}
				complete := func(id string, verdict domain.QAVerdict) {
					t.Helper()
					ok, err := store.CompleteQARun(ctx, id, verdict, []domain.QAScenario{{Title: "synthetic scenario", Action: "open", Expected: "works", Actual: "observed", Evidence: "synthetic test", Outcome: verdict}}, now)
					if err != nil || !ok {
						t.Fatalf("complete QA: %v %v", ok, err)
					}
				}
				if state != "none" {
					if err := store.InsertQARun(ctx, run); err != nil {
						t.Fatal(err)
					}
					switch state {
					case "failed":
						complete(run.ID, domain.QAVerdictFailed)
					case "blocked":
						complete(run.ID, domain.QAVerdictBlocked)
					case "launch-failed":
						if ok, err := store.FailQARun(ctx, run.ID, "launch failed", now); err != nil || !ok {
							t.Fatalf("fail QA: %v %v", ok, err)
						}
					case "retry-pass":
						complete(run.ID, domain.QAVerdictBlocked)
						run.ID = "qa-retry"
						run.CreatedAt = now.Add(time.Second)
						if err := store.InsertQARun(ctx, run); err != nil {
							t.Fatal(err)
						}
						complete(run.ID, domain.QAVerdictPassed)
					case "stale", "other-pr", "passed":
						complete(run.ID, domain.QAVerdictPassed)
					}
				}
				scm.review.Decision = string(domain.ReviewApproved)
				svc := NewActionService(ActionDeps{Store: store, Reader: scm, Merger: scm})
				_, err = svc.Merge(ctx, MergeRequest{PRID: "42", PRURL: pr.URL, ExpectedHeadSHA: pr.HeadSHA})
				wantAllow := mode == "" || mode == "off" || state == "passed" || state == "retry-pass"
				if wantAllow {
					if err != nil || scm.mergeCalls != 1 {
						t.Fatalf("want merge, calls=%d err=%v", scm.mergeCalls, err)
					}
				} else if !errors.Is(err, ErrPRPreconditions) || scm.mergeCalls != 0 {
					t.Fatalf("want QA precondition rejection, calls=%d err=%v", scm.mergeCalls, err)
				}
			})
		}
	}
}

// A storage error must not turn a configured QA policy into off.
type qaGateLookupFailure struct {
	actionStore
	point string
}

func (s qaGateLookupFailure) GetSession(ctx context.Context, id domain.SessionID) (domain.SessionRecord, bool, error) {
	if s.point == "session" {
		return domain.SessionRecord{}, false, errors.New("synthetic read failure")
	}
	if s.point == "missing-session" {
		return domain.SessionRecord{}, false, nil
	}
	return s.actionStore.GetSession(ctx, id)
}
func (s qaGateLookupFailure) GetProject(ctx context.Context, id string) (domain.ProjectRecord, bool, error) {
	if s.point == "project" {
		return domain.ProjectRecord{}, false, errors.New("synthetic read failure")
	}
	if s.point == "missing-project" {
		return domain.ProjectRecord{}, false, nil
	}
	return s.actionStore.GetProject(ctx, id)
}
func (s qaGateLookupFailure) ListQARunsBySession(ctx context.Context, id domain.SessionID) ([]domain.QARun, error) {
	if s.point == "runs" {
		return nil, errors.New("synthetic read failure")
	}
	return s.actionStore.ListQARunsBySession(ctx, id)
}

func TestActionServiceMerge_QAGateLookupFailure(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	store := sqlitetest.MustOpenAt(t, t.TempDir())
	pr, _ := mergeableActionFixture()
	if err := store.UpsertProject(ctx, domain.ProjectRecord{ID: "qa-test", Path: t.TempDir(), RegisteredAt: now, Config: domain.ProjectConfig{QAMode: "auto"}}); err != nil {
		t.Fatal(err)
	}
	session, err := store.CreateSession(ctx, domain.SessionRecord{ProjectID: "qa-test", Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode, CreatedAt: now, UpdatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	pr.SessionID = session.ID
	if err := store.WriteSCMObservation(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	for _, point := range []string{"session", "missing-session", "project", "missing-project", "runs"} {
		t.Run(point, func(t *testing.T) {
			_, scm := mergeableActionFixture()
			scm.review.Decision = string(domain.ReviewApproved)
			svc := NewActionService(ActionDeps{Store: qaGateLookupFailure{store, point}, Reader: scm, Merger: scm})
			_, err := svc.Merge(ctx, MergeRequest{PRID: "42", PRURL: pr.URL, ExpectedHeadSHA: pr.HeadSHA})
			if !errors.Is(err, ErrPRPreconditions) || scm.mergeCalls != 0 {
				t.Fatalf("QA gate must fail closed: calls=%d err=%v", scm.mergeCalls, err)
			}
		})
	}
}
