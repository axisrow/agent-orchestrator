package qa_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	qacore "github.com/aoagents/agent-orchestrator/backend/internal/qa"
	qasvc "github.com/aoagents/agent-orchestrator/backend/internal/service/qa"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

type missingSHA struct{ allowSHA }

func (missingSHA) CommitExists(context.Context, domain.SessionRecord, string) (bool, error) {
	return false, nil
}

// deadQASession reports one session as terminated, the durable fact reconcile
// reads; everything else is the real store.
type deadQASession struct {
	qasvc.Store
	qa domain.SessionID
}

func (s deadQASession) GetSession(ctx context.Context, id domain.SessionID) (domain.SessionRecord, bool, error) {
	rec, ok, err := s.Store.GetSession(ctx, id)
	if id == s.qa {
		rec.IsTerminated = true
	}
	return rec, ok, err
}

// newQA creates the QA worker session of a pass in the worker's project.
func (f *fixture) newQA(t *testing.T) domain.SessionID {
	t.Helper()
	qa, err := f.createQA()
	if err != nil {
		t.Fatalf("create QA session: %v", err)
	}
	return qa
}

// seedRunningPass records a running pass the way a trigger does right before
// it launches, linked to qaSession (empty when none was recorded).
func seedRunningPass(t *testing.T, store qasvc.Store, worker domain.SessionID, id, qaSession string) {
	t.Helper()
	run := domain.QARun{
		ID: id, SessionID: worker, PRURL: prURL, TargetSHA: oldSHA, TriggerSource: domain.ReviewTriggerManual,
		Status: domain.ReviewRunRunning, QASessionID: domain.SessionID(qaSession), CreatedAt: time.Now().UTC(),
	}
	if err := store.InsertQARun(context.Background(), run); err != nil {
		t.Fatalf("seed running pass %s: %v", id, err)
	}
}

func passState(t *testing.T, store qasvc.Store, id string) (domain.ReviewRunStatus, string, domain.SessionID) {
	t.Helper()
	run, ok, err := store.GetQARun(context.Background(), id)
	if err != nil || !ok {
		t.Fatalf("get pass %s ok=%t err=%v", id, ok, err)
	}
	return run.Status, run.FailureReason, run.QASessionID
}

// A pass is not started for a commit the worker's checkout does not have, and
// never without a checker that could tell.
func TestTriggerRefusesACommitTheCheckoutLacks(t *testing.T) {
	f := newFixture(t)
	f.approveHead()
	for _, svc := range []*qasvc.Service{
		qasvc.New(f.store, qasvc.WithMode(fixedMode(qacore.ModeManual)), qasvc.WithLauncher(f.launcher), qasvc.WithSHAChecker(missingSHA{})),
		qasvc.New(f.store, qasvc.WithMode(fixedMode(qacore.ModeManual)), qasvc.WithLauncher(f.launcher)),
	} {
		var gate *qasvc.GateError
		if _, err := svc.Trigger(f.ctx, f.worker, "", domain.ReviewTriggerManual); !errors.As(err, &gate) || gate.Reason != qasvc.ReasonSHAUnavailable {
			t.Fatalf("trigger err = %v, want the gate closed as sha_unavailable", err)
		}
	}
	f.wantNoPass()
}

// Reconcile ends a running pass whose QA session can no longer report and
// frees its head. A pass with a live session is left alone and reused, never
// duplicated.
func TestReconcileEndsOnlyPassesTheirQASessionCannotReport(t *testing.T) {
	cases := []struct {
		name   string
		qa     func(t *testing.T, f *fixture) string
		store  func(f *fixture, qa string) qasvc.Store
		ended  bool
		reason string
	}{
		{"daemon stopped before the session was recorded", func(*testing.T, *fixture) string { return "" }, nil, true, qasvc.FailureLaunchInterrupted},
		{"the QA session is gone", func(*testing.T, *fixture) string { return "qa-missing" }, nil, true, qasvc.FailureQASessionEnded},
		{"the QA session was terminated", func(*testing.T, *fixture) string { return "qa-dead" },
			func(f *fixture, qa string) qasvc.Store {
				return deadQASession{Store: f.store, qa: domain.SessionID(qa)}
			}, true, qasvc.FailureQASessionEnded},
		{"the QA session is live", func(t *testing.T, f *fixture) string { return string(f.newQA(t)) }, nil, false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.approveHead()
			qa := tc.qa(t, f)
			seedRunningPass(t, f.store, f.worker, "qa-pass", qa)
			store := qasvc.Store(f.store)
			if tc.store != nil {
				store = tc.store(f, qa)
			}
			svc := f.service(store, qacore.ModeManual, f.launcher)

			if err := svc.ReconcileOrphans(f.ctx); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			status, reason, _ := passState(t, f.store, "qa-pass")
			res, err := svc.Trigger(f.ctx, f.worker, "", domain.ReviewTriggerManual)
			if !tc.ended {
				if status != domain.ReviewRunRunning {
					t.Fatalf("a live pass was ended as %s (%s)", status, reason)
				}
				if err != nil || res.Created || res.Run.ID != "qa-pass" || f.launcher.count() != 0 {
					t.Fatalf("live pass duplicated: created=%t run=%s launched=%d err=%v", res.Created, res.Run.ID, f.launcher.count(), err)
				}
				return
			}
			if status != domain.ReviewRunFailed || reason != tc.reason {
				t.Fatalf("orphan = %s (%s), want failed (%s)", status, reason, tc.reason)
			}
			if err != nil || !res.Created || res.Run.ID == "qa-pass" || f.launcher.count() != 1 {
				t.Fatalf("trigger after reconcile created=%t run=%s launched=%d err=%v, want one new pass", res.Created, res.Run.ID, f.launcher.count(), err)
			}
		})
	}
}

// A trigger on a head held by an orphaned pass ends the orphan itself and
// starts a fresh pass instead of returning the dead one.
func TestTriggerReplacesAnOrphanedPass(t *testing.T) {
	f := newFixture(t)
	f.approveHead()
	seedRunningPass(t, f.store, f.worker, "qa-crash", "")
	svc := f.service(f.store, qacore.ModeManual, f.launcher)

	res, err := svc.Trigger(f.ctx, f.worker, "", domain.ReviewTriggerManual)
	if err != nil || !res.Created || res.Run.ID == "qa-crash" {
		t.Fatalf("trigger created=%t run=%s err=%v, want a new pass", res.Created, res.Run.ID, err)
	}
	if status, reason, _ := passState(t, f.store, "qa-crash"); status != domain.ReviewRunFailed || reason != qasvc.FailureLaunchInterrupted {
		t.Fatalf("orphan = %s (%s), want failed (launch_interrupted)", status, reason)
	}
}

// After a daemon restart nothing remembers an in-flight launch: a pass left
// running without a session is an orphan. It is ended, and its head then
// takes a new pass.
func TestReconcileAfterRestartEndsThePassALaunchCrashLeft(t *testing.T) {
	f := newFixture(t)
	f.approveHead()
	seedRunningPass(t, f.store, f.worker, "qa-crash", "")
	if err := f.store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	reopened, err := sqlite.OpenPreMigrated(f.dir)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer reopened.Close()
	// The stub launcher records its QA sessions the way a real spawn would.
	f.store = reopened
	svc := f.service(reopened, qacore.ModeManual, f.launcher)

	if err := svc.ReconcileOrphans(f.ctx); err != nil {
		t.Fatalf("reconcile after restart: %v", err)
	}
	if status, reason, _ := passState(t, reopened, "qa-crash"); status != domain.ReviewRunFailed || reason != qasvc.FailureLaunchInterrupted {
		t.Fatalf("pass after restart = %s (%s), want failed (launch_interrupted)", status, reason)
	}
	res, err := svc.Trigger(f.ctx, f.worker, "", domain.ReviewTriggerManual)
	if err != nil || !res.Created || f.launcher.count() != 1 {
		t.Fatalf("trigger after restart created=%t launched=%d err=%v, want one new pass", res.Created, f.launcher.count(), err)
	}
}

type blockingLauncher struct {
	started chan struct{}
	release chan struct{}
	session domain.SessionID
}

func (l *blockingLauncher) Launch(_ context.Context, _ domain.QARun) (domain.SessionID, error) {
	close(l.started)
	<-l.release
	return l.session, nil
}

// A pass has no session only while its launch is still running. Reconcile
// waits for that launch instead of judging the pass an orphan.
func TestReconcileWaitsForALaunchInFlight(t *testing.T) {
	f := newFixture(t)
	f.approveHead()
	launcher := &blockingLauncher{started: make(chan struct{}), release: make(chan struct{}), session: f.newQA(t)}
	svc := f.service(f.store, qacore.ModeManual, launcher)

	triggered := make(chan error, 1)
	go func() {
		_, err := svc.Trigger(f.ctx, f.worker, "", domain.ReviewTriggerManual)
		triggered <- err
	}()
	select {
	case <-launcher.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the trigger never launched")
	}
	reconciled := make(chan error, 1)
	go func() { reconciled <- svc.ReconcileOrphans(f.ctx) }()
	select {
	case err := <-reconciled:
		t.Fatalf("reconcile judged a launch in flight: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	close(launcher.release)
	if err := <-triggered; err != nil {
		t.Fatalf("trigger: %v", err)
	}
	if err := <-reconciled; err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	status, _, qa := passState(t, f.store, runsOf(t, f.store, f.worker)[0].ID)
	if status != domain.ReviewRunRunning || qa != launcher.session {
		t.Fatalf("pass = %s (session %q), want running with its live session", status, qa)
	}
}

type fakeCommits struct {
	has   bool
	calls []string
}

func (c *fakeCommits) CommitExists(_ context.Context, root, rev string) bool {
	c.calls = append(c.calls, root+" "+rev)
	return c.has
}

// The commit is looked up as a commit object in the worker's own checkout. A
// worker without a workspace cannot have it checked.
func TestWorkspaceSHACheckerLooksInTheWorkersCheckout(t *testing.T) {
	commits := &fakeCommits{has: true}
	checker := qasvc.WorkspaceSHAChecker{Commits: commits}
	ok, err := checker.CommitExists(context.Background(), domain.SessionRecord{Metadata: domain.SessionMetadata{WorkspacePath: " /ws "}}, "abc123")
	if err != nil || !ok || len(commits.calls) != 1 || commits.calls[0] != "/ws abc123^{commit}" {
		t.Fatalf("check ok=%t err=%v calls=%v, want the commit looked up in /ws", ok, err, commits.calls)
	}
	commits.calls = nil
	for _, worker := range []domain.SessionRecord{
		{Metadata: domain.SessionMetadata{WorkspacePath: ""}},
	} {
		if ok, err := checker.CommitExists(context.Background(), worker, "abc123"); err != nil || ok || len(commits.calls) != 0 {
			t.Fatalf("worker without a workspace ok=%t err=%v calls=%v, want unavailable", ok, err, commits.calls)
		}
	}
	if ok, err := checker.CommitExists(context.Background(), domain.SessionRecord{Metadata: domain.SessionMetadata{WorkspacePath: "/ws"}}, " "); err != nil || ok || len(commits.calls) != 0 {
		t.Fatalf("empty sha ok=%t err=%v, want unavailable", ok, err)
	}
}
