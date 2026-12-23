package cli

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	qasvc "github.com/aoagents/agent-orchestrator/backend/internal/service/qa"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

// recordingLauncher stands in for the QA worker: it counts the passes it is
// asked to start per implementation worker.
type recordingLauncher struct {
	mu       sync.Mutex
	launched map[string]int
}

func (l *recordingLauncher) Launch(_ context.Context, run domain.QARun) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.launched[string(run.SessionID)]++
	return nil
}

func (l *recordingLauncher) count(worker domain.SessionID) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.launched[string(worker)]
}

var qaPullNumbers atomic.Int64

// seedQAWorker registers a project in the given QA mode with one worker whose
// own PR is approved at sha, and returns the worker and its PR. It stands in
// for GitHub: the PR and review facts are written straight into the store.
func seedQAWorker(t *testing.T, store *sqlite.Store, project, qaMode, sha string) (domain.SessionID, string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	prURL := fmt.Sprintf("https://github.com/example/repo/pull/%d", 10+qaPullNumbers.Add(1))
	if err := store.UpsertProject(ctx, domain.ProjectRecord{
		ID: project, Path: "/tmp/" + project, RegisteredAt: now,
		Config: domain.ProjectConfig{QAMode: qaMode, Worker: domain.RoleOverride{Harness: domain.HarnessClaudeCode}},
	}); err != nil {
		t.Fatalf("seed project %s: %v", project, err)
	}
	rec, err := store.CreateSession(ctx, domain.SessionRecord{
		ProjectID: domain.ProjectID(project), Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode,
		Metadata:  domain.SessionMetadata{Branch: "feat/" + project, WorkspacePath: "/ws/" + project},
		CreatedAt: now, UpdatedAt: now,
	})
	if err != nil {
		t.Fatalf("create worker: %v", err)
	}
	pr := domain.PullRequest{URL: prURL, SessionID: rec.ID, Number: 7, Title: "Add the card", HeadSHA: sha}
	if err := store.WriteSCMObservation(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatalf("seed PR: %v", err)
	}
	review := domain.Review{ID: "rev-" + string(rec.ID), SessionID: rec.ID, ProjectID: domain.ProjectID(project), Harness: domain.ReviewerClaudeCode, CreatedAt: now, UpdatedAt: now}
	if err := store.UpsertReview(ctx, review); err != nil {
		t.Fatalf("seed review: %v", err)
	}
	return rec.ID, prURL
}

func approveQAHead(t *testing.T, store *sqlite.Store, worker domain.SessionID, prURL, id, sha string) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	run := domain.ReviewRun{
		ID: "approved-" + id, ReviewID: "rev-" + string(worker), SessionID: worker, Harness: domain.ReviewerClaudeCode,
		PRURL: prURL, TargetSHA: sha, Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved, CreatedAt: now,
	}
	if err := store.InsertReviewRun(context.Background(), run); err != nil {
		t.Fatalf("seed approval at %s: %v", sha, err)
	}
}

// Acceptance for the QA launch slice. On a synthetic PR, with stub GitHub
// facts and a stub launcher, the real ao qa CLI against the real daemon routes
// and a temporary database starts exactly one test QA per approved head.
// Manual never starts by itself, auto starts once, and neither a repeat, a new
// commit nor a stale approval starts a second or a wrong pass.
func TestQACLIStartsOneTestQAPerApprovedHead(t *testing.T) {
	ctx := context.Background()
	store := sqlitetest.MustOpenAt(t, t.TempDir())
	launcher := &recordingLauncher{launched: map[string]int{}}
	modes := qasvc.ProjectModeResolver{Projects: store}
	svc := qasvc.New(store, qasvc.WithMode(modes), qasvc.WithLauncher(launcher))
	coordinator := qasvc.NewCoordinator(store, modes, svc, slog.New(slog.NewTextHandler(io.Discard, nil)))

	srv := httptest.NewServer(httpd.NewRouterWithControl(config.Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, httpd.APIDeps{QA: svc}, httpd.ControlDeps{}))
	t.Cleanup(srv.Close)
	writeRunFileFor(t, setConfigEnv(t), srv)

	run := func(args ...string) (string, error) {
		out, stderr, err := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, args...)
		return out + stderr, err
	}
	sweep := func() {
		t.Helper()
		if err := coordinator.Sweep(ctx); err != nil {
			t.Fatalf("sweep: %v", err)
		}
	}
	const approved, pushed = "1111111111111111111111111111111111111111", "2222222222222222222222222222222222222222"

	manual, manualPR := seedQAWorker(t, store, "manual-project", "manual", approved)
	approveQAHead(t, store, manual, manualPR, "manual", approved)
	off, offPR := seedQAWorker(t, store, "off-project", "", approved)
	approveQAHead(t, store, off, offPR, "off", approved)
	auto, autoPR := seedQAWorker(t, store, "auto-project", "auto", approved)
	approveQAHead(t, store, auto, autoPR, "auto", approved)

	// Manual and off never start by themselves; auto starts once.
	sweep()
	sweep()
	if launcher.count(manual) != 0 || launcher.count(off) != 0 || launcher.count(auto) != 1 {
		t.Fatalf("after two sweeps launched manual=%d off=%d auto=%d, want 0, 0 and 1", launcher.count(manual), launcher.count(off), launcher.count(auto))
	}

	// From manual mode the CLI starts one test QA, and a repeat starts no second.
	out, err := run("qa", "list", string(manual))
	if err != nil || !strings.Contains(out, "qa mode manual") || !strings.Contains(out, "(can start)") {
		t.Fatalf("list in manual mode err=%v output=%q", err, out)
	}
	out, err = run("qa", "trigger", string(manual))
	if err != nil || !strings.Contains(out, "started QA pass ") || launcher.count(manual) != 1 {
		t.Fatalf("manual trigger err=%v output=%q launched=%d", err, out, launcher.count(manual))
	}
	out, err = run("qa", "trigger", string(manual))
	if err != nil || !strings.Contains(out, "already holds ") || launcher.count(manual) != 1 {
		t.Fatalf("repeated manual trigger err=%v output=%q launched=%d, want the same pass", err, out, launcher.count(manual))
	}
	out, err = run("qa", "list", string(manual))
	if err != nil || !strings.Contains(out, "running (run_exists)") {
		t.Fatalf("list after the trigger err=%v output=%q", err, out)
	}

	// Off stays closed even for a person.
	_, err = run("qa", "trigger", string(off))
	if err == nil || ExitCode(err) != 1 || !strings.Contains(err.Error(), "QA_GATE_CLOSED") || !strings.Contains(err.Error(), "disabled") || launcher.count(off) != 0 {
		t.Fatalf("trigger with QA off err=%v exit=%d, want the gate closed as disabled", err, ExitCode(err))
	}

	// A new commit keeps the old approval from starting anything...
	pr := domain.PullRequest{URL: autoPR, SessionID: auto, Number: 7, Title: "Add the card", HeadSHA: pushed}
	if err := store.WriteSCMObservation(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatalf("move the PR head: %v", err)
	}
	sweep()
	_, err = run("qa", "trigger", string(auto))
	if err == nil || ExitCode(err) != 1 || !strings.Contains(err.Error(), "QA_GATE_CLOSED") || !strings.Contains(err.Error(), "not_approved") || launcher.count(auto) != 1 {
		t.Fatalf("after the push: trigger err=%v launched=%d, want the gate closed as not_approved and still one pass", err, launcher.count(auto))
	}
	// ...and the approval of the new commit starts exactly one more.
	approveQAHead(t, store, auto, autoPR, "auto-pushed", pushed)
	sweep()
	sweep()
	if launcher.count(auto) != 2 {
		t.Fatalf("after the approval of the new commit launched=%d, want 2", launcher.count(auto))
	}
}
