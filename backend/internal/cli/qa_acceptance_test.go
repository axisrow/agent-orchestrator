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
// asked to start per implementation worker and records a QA session for each,
// the way a real spawn does.
type recordingLauncher struct {
	mu       sync.Mutex
	launched map[string]int
	store    *sqlite.Store
}

func (l *recordingLauncher) Launch(ctx context.Context, run domain.QARun) (domain.SessionID, error) {
	worker, _, err := l.store.GetSession(ctx, run.SessionID)
	if err != nil {
		return "", err
	}
	now := time.Now().UTC()
	rec, err := l.store.CreateSession(ctx, domain.SessionRecord{
		ProjectID: worker.ProjectID, Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode,
		Metadata:  domain.SessionMetadata{Branch: "qa/" + run.ID, WorkspacePath: "/ws/qa"},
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

// anyCommit stands in for worker checkouts that hold the commits under test.
type anyCommit struct{}

func (anyCommit) CommitExists(context.Context, domain.SessionRecord, string) (bool, error) {
	return true, nil
}

func (l *recordingLauncher) count(worker domain.SessionID) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.launched[string(worker)]
}

var qaPullNumbers atomic.Int64

// seedQAWorker registers a project in the given QA mode with one worker whose
// own PR is open at sha with review and CI pending, and returns the worker and
// its PR. Synthetic provider facts are written straight into the store.
func seedQAWorker(t *testing.T, store *sqlite.Store, project, qaMode, sha string) (domain.SessionID, string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	number := int(10 + qaPullNumbers.Add(1))
	prURL := fmt.Sprintf("https://github.com/example/repo/pull/%d", number)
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
	pr := domain.PullRequest{
		URL: prURL, SessionID: rec.ID, Number: number, Title: "Add the card", HeadSHA: sha,
		Provider: "github", Host: "github.com", Repo: "example/repo", ProviderID: fmt.Sprintf("%d", 100000+number),
		SourceBranch: "feat/" + project, TargetBranch: "main",
		CI: domain.CIPending, Review: domain.ReviewRequired, Mergeability: domain.MergeBlocked,
		UpdatedAt: now, ObservedAt: now,
	}
	if err := store.WriteSCMObservation(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatalf("seed PR: %v", err)
	}
	if err := store.TouchPRSeen(ctx, prURL, now); err != nil {
		t.Fatalf("seed PR freshness: %v", err)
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
// and a temporary database starts exactly one test QA per eligible head.
// Manual never starts by itself. Auto starts while CI and review are pending;
// repeated observations and later approvals cannot duplicate the current pass.
func TestQACLIStartsOneTestQAPerEligibleHead(t *testing.T) {
	ctx := context.Background()
	store := sqlitetest.MustOpenAt(t, t.TempDir())
	launcher := &recordingLauncher{launched: map[string]int{}, store: store}
	modes := qasvc.ProjectModeResolver{Projects: store}
	svc := qasvc.New(store, qasvc.WithMode(modes), qasvc.WithLauncher(launcher), qasvc.WithSHAChecker(anyCommit{}))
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

	manual, _ := seedQAWorker(t, store, "manual-project", "manual", approved)
	off, _ := seedQAWorker(t, store, "off-project", "", approved)
	auto, autoPR := seedQAWorker(t, store, "auto-project", "auto", approved)

	// Manual and off never start by themselves; auto starts once.
	sweep()
	sweep()
	if launcher.count(manual) != 0 || launcher.count(off) != 0 || launcher.count(auto) != 1 {
		t.Fatalf("after two sweeps launched manual=%d off=%d auto=%d, want 0, 0 and 1", launcher.count(manual), launcher.count(off), launcher.count(auto))
	}

	// Later approval of the same head is not another QA launch.
	approveQAHead(t, store, auto, autoPR, "auto", approved)
	sweep()
	if launcher.count(auto) != 1 {
		t.Fatalf("later approval duplicated the current QA pass: %d", launcher.count(auto))
	}

	// From manual mode the CLI starts one test QA before review approval, and a repeat starts no second.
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
	if err != nil || !strings.Contains(out, "running (qa session ") || !strings.Contains(out, "(run_exists)") {
		t.Fatalf("list after the trigger err=%v output=%q", err, out)
	}

	// Off stays closed even for a person.
	_, err = run("qa", "trigger", string(off))
	if err == nil || ExitCode(err) != 1 || !strings.Contains(err.Error(), "QA_GATE_CLOSED") || !strings.Contains(err.Error(), "disabled") || launcher.count(off) != 0 {
		t.Fatalf("trigger with QA off err=%v exit=%d, want the gate closed as disabled", err, ExitCode(err))
	}

	// A new eligible head gets one fresh QA even with failed CI/changes requested.
	// The old approval and running pass must not be inherited.
	prs, err := store.ListPRsBySession(ctx, auto)
	if err != nil || len(prs) != 1 {
		t.Fatalf("read auto PR: %v %+v", err, prs)
	}
	pr := prs[0]
	pr.HeadSHA, pr.CI, pr.Review, pr.Mergeability = pushed, domain.CIFailing, domain.ReviewChangesRequest, domain.MergeUnstable
	pr.UpdatedAt, pr.ObservedAt = time.Now().UTC(), time.Now().UTC()
	if err := store.WriteSCMObservation(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatalf("move the PR head: %v", err)
	}
	if err := store.TouchPRSeen(ctx, autoPR, pr.ObservedAt); err != nil {
		t.Fatalf("move PR freshness: %v", err)
	}
	sweep()
	sweep()
	out, err = run("qa", "trigger", string(auto))
	if err != nil || !strings.Contains(out, "already holds ") || !strings.Contains(out, pushed[:12]) || launcher.count(auto) != 2 {
		t.Fatalf("after the push: trigger err=%v output=%q launched=%d, want one fresh pass", err, out, launcher.count(auto))
	}
	out, err = run("qa", "list", string(auto))
	if err != nil || !strings.Contains(out, "stale pass for "+approved[:12]+": failed (superseded by a newer commit)") {
		t.Fatalf("old pass must be stale after the push: err=%v output=%q", err, out)
	}
	approveQAHead(t, store, auto, autoPR, "auto-pushed", pushed)
	sweep()
	if launcher.count(auto) != 2 {
		t.Fatalf("approval of the new commit duplicated its QA: %d", launcher.count(auto))
	}

	// Draft, conflicted and unknown eligibility stay closed for both auto and manual trigger.
	for _, tc := range []struct {
		name         string
		draft        bool
		mergeability domain.Mergeability
	}{
		{"draft", true, domain.MergeBlocked},
		{"conflict", false, domain.MergeConflicting},
		{"unknown", false, domain.MergeUnknown},
	} {
		blocked, _ := seedQAWorker(t, store, "qa-"+tc.name, "auto", approved)
		prs, err := store.ListPRsBySession(ctx, blocked)
		if err != nil || len(prs) != 1 {
			t.Fatalf("%s read PR: %v %+v", tc.name, err, prs)
		}
		pr := prs[0]
		pr.Draft, pr.Mergeability = tc.draft, tc.mergeability
		pr.UpdatedAt, pr.ObservedAt = time.Now().UTC(), time.Now().UTC()
		if err := store.WriteSCMObservation(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
			t.Fatalf("%s mark PR ineligible: %v", tc.name, err)
		}
		if err := store.TouchPRSeen(ctx, pr.URL, pr.ObservedAt); err != nil {
			t.Fatalf("%s mark PR freshness: %v", tc.name, err)
		}
		sweep()
		_, err = run("qa", "trigger", string(blocked))
		if err == nil || ExitCode(err) != 1 || !strings.Contains(err.Error(), "QA_GATE_CLOSED") || !strings.Contains(err.Error(), "ineligible") || launcher.count(blocked) != 0 {
			t.Fatalf("%s: trigger err=%v launched=%d, want closed", tc.name, err, launcher.count(blocked))
		}
	}

	// A pass left running by a crash before its QA session was recorded is
	// ended by the next sweep. The daemon does not repeat a pass on its own,
	// even after a crash: the repeat is by hand.
	crashed, crashedPR := seedQAWorker(t, store, "crashed-project", "auto", approved)
	approveQAHead(t, store, crashed, crashedPR, "crashed", approved)
	orphan := domain.QARun{ID: "qa-crash", SessionID: crashed, PRURL: crashedPR, TargetSHA: approved, TriggerSource: domain.ReviewTriggerAuto, Status: domain.ReviewRunRunning, CreatedAt: time.Now().UTC()}
	if err := store.InsertQARun(ctx, orphan); err != nil {
		t.Fatalf("seed the pass a crash left behind: %v", err)
	}
	sweep()
	sweep()
	out, err = run("qa", "list", string(crashed))
	if err != nil || !strings.Contains(out, "failed (launch_interrupted) (can start)") || launcher.count(crashed) != 0 {
		t.Fatalf("after the crash: list err=%v launched=%d output=%q, want the orphan ended and no automatic repeat", err, launcher.count(crashed), out)
	}
	out, err = run("qa", "trigger", string(crashed))
	if err != nil || !strings.Contains(out, "started QA pass ") || launcher.count(crashed) != 1 {
		t.Fatalf("manual repeat after the crash err=%v output=%q launched=%d, want exactly one new pass", err, out, launcher.count(crashed))
	}
}
