package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/autoreview"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	reviewcore "github.com/aoagents/agent-orchestrator/backend/internal/review"
	qasvc "github.com/aoagents/agent-orchestrator/backend/internal/service/qa"
	reviewsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/review"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

// Reuse the QA launch double from qa_acceptance_test.go, stopping only at the
// existing launch boundary until both independent lanes have entered.
type parallelQALauncher struct {
	*recordingLauncher
	entered chan domain.QARun
	release <-chan struct{}
}

func (l *parallelQALauncher) Launch(ctx context.Context, run domain.QARun) (domain.SessionID, error) {
	select {
	case l.entered <- run:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	select {
	case <-l.release:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	// The older recorder created a plain worker; this fixture creates the
	// same synthetic link with the actual QA role at insertion.
	worker, ok, err := l.store.GetSession(ctx, run.SessionID)
	if err != nil {
		return "", fmt.Errorf("fixture QA owner unavailable: %w", err)
	}
	if !ok {
		return "", errors.New("fixture QA owner unavailable")
	}
	now := time.Now().UTC()
	rec, err := l.store.CreateSession(ctx, domain.SessionRecord{
		ProjectID: worker.ProjectID, Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode,
		ReviewOnly: true, Metadata: domain.SessionMetadata{TaskRole: domain.TaskRoleQA, Branch: "qa/" + run.ID, WorkspacePath: "/ws/qa"},
		CreatedAt: now, UpdatedAt: now,
	})
	if err != nil {
		return "", err
	}
	l.mu.Lock()
	l.launched[string(run.SessionID)]++
	l.mu.Unlock()
	return rec.ID, nil
}

// This is the existing review engine Launcher seam, not a fake review result.
// It accepts one inert terminal launch and reports only that exact launch alive.
type parallelReviewLauncher struct {
	entered  chan reviewcore.LaunchSpec
	release  <-chan struct{}
	mu       sync.Mutex
	launchID string
	spawns   int
}

func (*parallelReviewLauncher) InterfaceMode(domain.ReviewerHarness) domain.ReviewerInterfaceMode {
	return domain.ReviewerInterfaceTUI
}
func (*parallelReviewLauncher) Preflight(context.Context, domain.ReviewerHarness, string, ...domain.ReviewerInterfaceMode) error {
	return nil
}
func (l *parallelReviewLauncher) Spawn(ctx context.Context, spec reviewcore.LaunchSpec) (reviewcore.LaunchResult, error) {
	select {
	case l.entered <- spec:
	case <-ctx.Done():
		return reviewcore.LaunchResult{}, ctx.Err()
	}
	select {
	case <-l.release:
	case <-ctx.Done():
		return reviewcore.LaunchResult{}, ctx.Err()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.spawns++
	l.launchID = spec.LaunchID
	return reviewcore.LaunchResult{HandleID: "synthetic-review-pane", LaunchID: spec.LaunchID, AgentSessionID: "synthetic-review-native"}, nil
}
func (*parallelReviewLauncher) RestoreTerminal(context.Context, reviewcore.LaunchSpec) (reviewcore.LaunchResult, error) {
	return reviewcore.LaunchResult{}, fmt.Errorf("unexpected restore in parallel fixture")
}
func (*parallelReviewLauncher) Notify(context.Context, string, reviewcore.LaunchSpec) error {
	return fmt.Errorf("unexpected second review notification")
}
func (*parallelReviewLauncher) Message(context.Context, string, string) error {
	return fmt.Errorf("unexpected reviewer message")
}
func (l *parallelReviewLauncher) Alive(_ context.Context, handle, launchID string) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return handle == "synthetic-review-pane" && launchID != "" && launchID == l.launchID, nil
}
func (*parallelReviewLauncher) Reusable(domain.ReviewerHarness) bool { return true }
func (*parallelReviewLauncher) Cancel(context.Context, string, domain.ReviewerHarness) error {
	return fmt.Errorf("unexpected reviewer cancellation")
}
func (*parallelReviewLauncher) Destroy(context.Context, string) error {
	return fmt.Errorf("unexpected reviewer destruction")
}

// The real QA and review coordinators, services and review engine share one
// real temporary SQLite store. Only the two external launchers are inert.
// This proves admission overlap, not native harness execution, provider
// review publication, webhook delivery, or permission to merge.
func TestParallelQAAndReviewAdmissionOnReadySameHead(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	st := sqlitetest.MustOpenAt(t, t.TempDir())
	const h = "1111111111111111111111111111111111111111"
	workerID, prURL := seedQAWorker(t, st, "parallel-fixture", "auto", h)
	worker, ok, err := st.GetSession(ctx, workerID)
	if err != nil || !ok {
		t.Fatalf("read fixture worker: %v %v", ok, err)
	}
	worker.AutoReviewEnabled = true
	worker.ReviewerHarness = domain.ReviewerClaudeCode
	worker.Activity = domain.Activity{State: domain.ActivityIdle, LastActivityAt: time.Now().UTC().Add(-2 * time.Minute)}
	worker.UpdatedAt = time.Now().UTC()
	if err := st.UpdateSession(ctx, worker); err != nil {
		t.Fatal(err)
	}
	observe := func(draft bool) {
		t.Helper()
		prs, err := st.ListPRsBySession(ctx, workerID)
		if err != nil || len(prs) != 1 || prs[0].HeadSHA != h {
			t.Fatalf("read exact synthetic PR: %+v %v", prs, err)
		}
		pr := prs[0]
		pr.Draft = draft
		now := time.Now().UTC()
		pr.UpdatedAt, pr.ObservedAt = now, now
		if err := st.WriteSCMObservation(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
			t.Fatal(err)
		}
		if err := st.TouchPRSeen(ctx, prURL, now); err != nil {
			t.Fatal(err)
		}
	}
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	qaLauncher := &parallelQALauncher{
		recordingLauncher: &recordingLauncher{launched: map[string]int{}, store: st},
		entered:           make(chan domain.QARun, 8), release: release,
	}
	reviewer := &parallelReviewLauncher{entered: make(chan reviewcore.LaunchSpec, 8), release: release}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	modes := qasvc.ProjectModeResolver{Projects: st}
	q := qasvc.New(st, qasvc.WithMode(modes), qasvc.WithLauncher(qaLauncher), qasvc.WithSHAChecker(anyCommit{}))
	qc := qasvc.NewCoordinator(st, modes, q, log)
	engine := reviewcore.New(reviewcore.Deps{Store: st, Sessions: st, PRs: st, Projects: st, Launcher: reviewer, Logger: log})
	rc := autoreview.New(st, reviewsvc.New(engine, st), autoreview.Config{Logger: log})
	observe(true)
	if err := qc.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if res, err := rc.EvaluateSession(ctx, workerID); err != nil || res.Triggered || res.Reason != "draft_pr" {
		t.Fatalf("draft review admission: %+v %v", res, err)
	}
	if len(qaLauncher.entered) != 0 || len(reviewer.entered) != 0 {
		t.Fatal("draft reached an external launch boundary")
	}

	// Same head, same provider identity, no CI success or review approval.
	observe(false)
	qaDone, reviewDone := make(chan error, 1), make(chan error, 1)
	var started sync.WaitGroup
	started.Add(2)
	joined := make(chan struct{})
	// Even a fatal assertion during the barrier must release/cancel the two
	// launch paths and join them before the test's SQLite cleanup runs.
	defer func() {
		cancel()
		unblock()
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		select {
		case <-joined:
		case <-timer.C:
			t.Error("parallel launch paths did not exit after cancellation")
		}
	}()
	go func() {
		defer started.Done()
		qaDone <- qc.Sweep(ctx)
	}()
	go func() {
		defer started.Done()
		res, err := rc.EvaluateSession(ctx, workerID)
		if err == nil && !res.Triggered {
			err = fmt.Errorf("ready review not triggered: %+v", res)
		}
		reviewDone <- err
	}()
	go func() {
		started.Wait()
		close(joined)
	}()
	var qr domain.QARun
	var rr reviewcore.LaunchSpec
	for gotQA, gotReview := false, false; !gotQA || !gotReview; {
		select {
		case qr = <-qaLauncher.entered:
			if gotQA {
				t.Fatal("duplicate QA launch before release")
			}
			gotQA = true
		case rr = <-reviewer.entered:
			if gotReview {
				t.Fatal("duplicate review launch before release")
			}
			gotReview = true
		case err := <-qaDone:
			t.Fatalf("QA returned before both lanes entered: %v", err)
		case err := <-reviewDone:
			t.Fatalf("review returned before both lanes entered: %v", err)
		case <-ctx.Done():
			t.Fatal("both lanes did not enter independently before a verdict")
		}
	}
	if qr.SessionID != workerID || qr.PRURL != prURL || qr.TargetSHA != h ||
		rr.WorkerID != workerID || len(rr.ReviewQueue) != 1 || rr.ReviewQueue[0].PRURL != prURL || rr.ReviewQueue[0].TargetSHA != h {
		t.Fatalf("lanes did not target the same worker/PR/head: QA=%+v review=%+v", qr, rr)
	}
	unblock()
	for _, done := range []<-chan error{qaDone, reviewDone} {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("launch admission did not finish")
		}
	}
	// Re-evaluate the exact same observed head; no second launch or verdict.
	observe(false)
	if err := qc.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if result, err := rc.EvaluateSession(ctx, workerID); err != nil || result.Triggered {
		t.Fatalf("duplicate review evaluation: %+v %v", result, err)
	}
	qaRuns, err := st.ListQARunsBySession(ctx, workerID)
	if err != nil || len(qaRuns) != 1 || qaRuns[0].ID != qr.ID || qaRuns[0].TargetSHA != h || qaRuns[0].Verdict != "" || qaRuns[0].Status != domain.ReviewRunRunning || qaRuns[0].QASessionID == "" || qaRuns[0].QASessionID == workerID || qaLauncher.count(workerID) != 1 {
		t.Fatalf("QA durable admission: %+v %v", qaRuns, err)
	}
	linked, ok, err := st.GetSession(ctx, qaRuns[0].QASessionID)
	if err != nil || !ok || linked.ID != qaRuns[0].QASessionID || linked.ProjectID != worker.ProjectID || linked.Kind != domain.KindWorker ||
		!linked.ReviewOnly || linked.Metadata.TaskRole != domain.TaskRoleQA || linked.AutoReviewEnabled {
		t.Fatalf("QA linked record does not own the independent fixture role: %+v %v %v", linked, ok, err)
	}
	reviewRuns, err := st.ListReviewRunsBySession(ctx, workerID)
	reviewer.mu.Lock()
	spawns := reviewer.spawns
	reviewer.mu.Unlock()
	if err != nil || len(reviewRuns) != 1 || reviewRuns[0].ID != rr.ReviewQueue[0].RunID || reviewRuns[0].TargetSHA != h || reviewRuns[0].Verdict != "" || reviewRuns[0].Status != domain.ReviewRunRunning || spawns != 1 {
		t.Fatalf("review durable admission: %+v %v spawns=%d", reviewRuns, err, spawns)
	}
	prs, err := st.ListPRsBySession(ctx, workerID)
	if err != nil || len(prs) != 1 || prs[0].HeadSHA != h || prs[0].CI != domain.CIPending || prs[0].Review != domain.ReviewRequired {
		t.Fatalf("acceptance starts must not mutate provider verdicts: %+v %v", prs, err)
	}
}
