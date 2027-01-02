package review

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/cdc"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

// --- fakes ---

type fakeStore struct {
	review                *domain.Review
	reviews               map[domain.ReviewerHarness]domain.Review
	runs                  []domain.ReviewRun
	listAllReviewRunHits  int
	agentSessionUpdates   []struct{ id, agentSessionID string }
	reviewerConfigUpdates []struct {
		sessionID domain.SessionID
		harness   domain.ReviewerHarness
		config    domain.AgentConfig
	}
	upsertErr     error
	upsertErrCall int
	upsertCalls   int
	// insertErr, when set, makes the next InsertReviewRun model a concurrent
	// writer that already recorded a run for this commit: it records that
	// winner (so a follow-up GetReviewRunBySessionAndSHA finds it) and returns
	// insertErr instead of recording the caller's run.
	insertErr              error
	insertErrWinnerAtFront bool
	recoverableReviews     []domain.Review
	recoverableReviewsErr  error
	recoveryErrors         map[string]string
	settledReviewIDs       []string
	liveHandles            []domain.ReviewerHandle
	liveHandlesErr         error
}

func (f *fakeStore) UpsertReview(_ context.Context, r domain.Review) error {
	f.upsertCalls++
	if f.upsertErr != nil && f.upsertCalls == f.upsertErrCall {
		return f.upsertErr
	}
	cp := r
	f.review = &cp
	if f.reviews == nil {
		f.reviews = make(map[domain.ReviewerHarness]domain.Review)
	}
	if existing, ok := f.reviews[r.Harness]; ok {
		cp.ID = existing.ID
		cp.CreatedAt = existing.CreatedAt
		if cp.AgentSessionID == "" {
			cp.AgentSessionID = existing.AgentSessionID
		}
		if cp.ReviewerLaunchID == "" {
			cp.ReviewerLaunchID = existing.ReviewerLaunchID
		}
		if cp.ReviewerActivityState == "" {
			cp.ReviewerActivityState = existing.ReviewerActivityState
		}
		f.review = &cp
	}
	f.reviews[r.Harness] = cp
	return nil
}
func (f *fakeStore) SetReviewInterfaceMode(_ context.Context, id string, mode domain.ReviewerInterfaceMode, _ time.Time) (bool, error) {
	updated := false
	for harness, review := range f.reviews {
		if review.ID != id {
			continue
		}
		review.InterfaceMode = mode
		if mode == domain.ReviewerInterfaceChat {
			review.ReviewerHandleID = ""
			review.ControllerGeneration = ""
		} else {
			review.ProviderConversationID = ""
		}
		f.reviews[harness] = review
		f.review = &review
		updated = true
	}
	if !updated && f.review != nil && f.review.ID == id {
		f.review.InterfaceMode = mode
		if mode == domain.ReviewerInterfaceChat {
			f.review.ReviewerHandleID = ""
			f.review.ControllerGeneration = ""
		} else {
			f.review.ProviderConversationID = ""
		}
		updated = true
	}
	return updated, nil
}
func (f *fakeStore) SettleReviewChatWork(_ context.Context, reviewID string, _ time.Time) error {
	f.settledReviewIDs = append(f.settledReviewIDs, reviewID)
	for harness, review := range f.reviews {
		if review.ID == reviewID {
			review.ControllerGeneration = ""
			f.reviews[harness] = review
			f.review = &review
		}
	}
	return nil
}
func (f *fakeStore) RestoreReviewLaunchState(_ context.Context, review domain.Review, _ time.Time) (bool, error) {
	if f.review == nil || f.review.ID != review.ID {
		return false, nil
	}
	cp := review
	f.review = &cp
	f.reviews[review.Harness] = cp
	return true, nil
}
func (f *fakeStore) mutateReview(harness domain.ReviewerHarness, fn func(*domain.Review)) {
	if review, ok := f.reviews[harness]; ok {
		fn(&review)
		f.reviews[harness] = review
		f.review = &review
		return
	}
	if f.review != nil && f.review.Harness == harness {
		fn(f.review)
	}
}
func (f *fakeStore) SetSessionReviewerConfig(_ context.Context, id domain.SessionID, harness domain.ReviewerHarness, config domain.AgentConfig, _ time.Time) (bool, error) {
	f.reviewerConfigUpdates = append(f.reviewerConfigUpdates, struct {
		sessionID domain.SessionID
		harness   domain.ReviewerHarness
		config    domain.AgentConfig
	}{sessionID: id, harness: harness, config: config})
	return true, nil
}
func (f *fakeStore) GetReviewBySession(_ context.Context, _ domain.SessionID) (domain.Review, bool, error) {
	if f.review == nil {
		return domain.Review{}, false, nil
	}
	return *f.review, true, nil
}
func (f *fakeStore) GetReviewBySessionAndHarness(_ context.Context, _ domain.SessionID, harness domain.ReviewerHarness) (domain.Review, bool, error) {
	if f.reviews != nil {
		review, ok := f.reviews[harness]
		return review, ok, nil
	}
	if f.review != nil && f.review.Harness == harness {
		return *f.review, true, nil
	}
	return domain.Review{}, false, nil
}
func (f *fakeStore) ListLiveReviewerHandles(_ context.Context) ([]domain.ReviewerHandle, error) {
	if f.liveHandlesErr != nil {
		return nil, f.liveHandlesErr
	}
	handles := f.liveHandles
	if len(handles) == 0 && f.review != nil && f.review.ReviewerHandleID != "" {
		handles = []domain.ReviewerHandle{{ReviewID: f.review.ID, SessionID: f.review.SessionID, Harness: f.review.Harness, HandleID: f.review.ReviewerHandleID}}
	}
	return handles, nil
}
func (f *fakeStore) ListReviewsBySession(_ context.Context, _ domain.SessionID) ([]domain.Review, error) {
	if f.reviews != nil {
		out := make([]domain.Review, 0, len(f.reviews))
		for _, review := range f.reviews {
			out = append(out, review)
		}
		return out, nil
	}
	if f.review == nil {
		return nil, nil
	}
	return []domain.Review{*f.review}, nil
}
func (f *fakeStore) ClearReviewerHandle(_ context.Context, id domain.SessionID) error {
	if f.review != nil && f.review.SessionID == id {
		f.review.ReviewerHandleID = ""
	}
	for harness, review := range f.reviews {
		if review.SessionID == id {
			review.ReviewerHandleID = ""
			f.reviews[harness] = review
		}
	}
	return nil
}
func (f *fakeStore) ClearReviewerHandleByHarness(_ context.Context, _ domain.SessionID, harness domain.ReviewerHarness) error {
	if f.review != nil && f.review.Harness == harness {
		f.review.ReviewerHandleID = ""
	}
	if f.reviews != nil {
		review, ok := f.reviews[harness]
		if !ok {
			return nil
		}
		review.ReviewerHandleID = ""
		f.reviews[harness] = review
	}
	return nil
}
func (f *fakeStore) InsertReviewRun(_ context.Context, r domain.ReviewRun) error {
	if f.insertErr != nil {
		winner := r
		winner.ID = "winner-" + r.ID
		if f.insertErrWinnerAtFront {
			f.runs = append([]domain.ReviewRun{winner}, f.runs...)
		} else {
			f.runs = append(f.runs, winner)
		}
		return f.insertErr
	}
	// Mirrors idx_review_run_session_pr_sha_harness. Harness is part of the key so
	// a second reviewer on the same commit is a distinct pass, not a duplicate.
	for _, existing := range f.runs {
		if existing.SessionID == r.SessionID &&
			existing.PRURL == r.PRURL &&
			existing.TargetSHA == r.TargetSHA &&
			existing.Harness == r.Harness &&
			existing.TargetSHA != "" &&
			existing.Status == domain.ReviewRunRunning &&
			existing.Verdict == domain.VerdictNone {
			return domain.ErrDuplicateReviewRun
		}
	}
	f.runs = append(f.runs, r)
	return nil
}
func (f *fakeStore) UpdateReviewAgentSessionID(_ context.Context, id, agentSessionID string) (bool, error) {
	f.agentSessionUpdates = append(f.agentSessionUpdates, struct{ id, agentSessionID string }{id: id, agentSessionID: agentSessionID})
	if f.review != nil && f.review.ID == id {
		f.review.AgentSessionID = agentSessionID
	}
	for harness, review := range f.reviews {
		if review.ID == id {
			review.AgentSessionID = agentSessionID
			f.reviews[harness] = review
		}
	}
	return true, nil
}

func (f *fakeStore) FailUnstartedReviewRun(ctx context.Context, id, body string, waitSince time.Time) (bool, error) {
	run, ok, err := f.GetReviewRun(ctx, id)
	if !ok || err != nil || run.StartedAt != nil || !run.PickupWaitSince.Equal(waitSince) {
		return false, err
	}
	return f.UpdateReviewRunResult(ctx, id, domain.ReviewRunFailed, domain.VerdictNone, body, "", "", run.AutoInjectReview)
}

func (f *fakeStore) UpdateReviewRunResult(_ context.Context, id string, status domain.ReviewRunStatus, verdict domain.ReviewVerdict, body, findingsJSON, githubReviewID string, autoInjectReview bool) (bool, error) {
	for i := range f.runs {
		if f.runs[i].ID == id {
			if f.runs[i].Status != domain.ReviewRunRunning {
				return false, nil
			}
			f.runs[i].Status = status
			f.runs[i].Verdict = verdict
			f.runs[i].Body = body
			f.runs[i].GithubReviewID = githubReviewID
			f.runs[i].AutoInjectReview = autoInjectReview
			return true, nil
		}
	}
	return false, nil
}

func (f *fakeStore) UpdateReviewRunPublication(_ context.Context, id string, state domain.ReviewRunPublishState, githubReviewID, publishError string) (bool, error) {
	for i := range f.runs {
		if f.runs[i].ID == id {
			f.runs[i].PublishState = state
			f.runs[i].PublishError = publishError
			if githubReviewID != "" {
				f.runs[i].GithubReviewID = githubReviewID
			}
			return true, nil
		}
	}
	return false, nil
}
func (f *fakeStore) SupersedeStaleRunningReviewRuns(_ context.Context, sessionID domain.SessionID, prURL, targetSHA, body string) (int64, error) {
	var n int64
	for i := range f.runs {
		if f.runs[i].SessionID == sessionID && f.runs[i].PRURL == prURL && f.runs[i].TargetSHA != targetSHA && f.runs[i].Status == domain.ReviewRunRunning && f.runs[i].Verdict == domain.VerdictNone {
			f.runs[i].Status = domain.ReviewRunFailed
			f.runs[i].Body = body
			n++
		}
	}
	return n, nil
}
func (f *fakeStore) CancelRunningReviewRunsBySession(_ context.Context, sessionID domain.SessionID, body string) (int64, error) {
	var n int64
	for i := range f.runs {
		if f.runs[i].SessionID == sessionID && f.runs[i].Status == domain.ReviewRunRunning && f.runs[i].Verdict == domain.VerdictNone {
			f.runs[i].Status = domain.ReviewRunCancelled
			f.runs[i].Body = body
			n++
		}
	}
	return n, nil
}
func (f *fakeStore) CancelRunningReviewRunsBySessionAndHarness(_ context.Context, sessionID domain.SessionID, harness domain.ReviewerHarness, body string) (int64, error) {
	var n int64
	for i := range f.runs {
		if f.runs[i].SessionID == sessionID && (f.runs[i].Harness == harness || f.runs[i].Harness == "") && f.runs[i].Status == domain.ReviewRunRunning && f.runs[i].Verdict == domain.VerdictNone {
			f.runs[i].Status = domain.ReviewRunCancelled
			f.runs[i].Body = body
			n++
		}
	}
	return n, nil
}
func (f *fakeStore) GetReviewRun(_ context.Context, id string) (domain.ReviewRun, bool, error) {
	for _, r := range f.runs {
		if r.ID == id {
			return r, true, nil
		}
	}
	return domain.ReviewRun{}, false, nil
}
func (f *fakeStore) GetReviewRunBySessionPRAndSHA(_ context.Context, sessionID domain.SessionID, prURL, sha string) (domain.ReviewRun, bool, error) {
	for i := len(f.runs) - 1; i >= 0; i-- {
		if f.runs[i].SessionID == sessionID && f.runs[i].PRURL == prURL && f.runs[i].TargetSHA == sha {
			return f.runs[i], true, nil
		}
	}
	return domain.ReviewRun{}, false, nil
}
func (f *fakeStore) GetReviewRunBySessionPRSHAAndHarness(_ context.Context, sessionID domain.SessionID, prURL, sha string, harness domain.ReviewerHarness) (domain.ReviewRun, bool, error) {
	for i := len(f.runs) - 1; i >= 0; i-- {
		if f.runs[i].SessionID == sessionID && f.runs[i].PRURL == prURL && f.runs[i].TargetSHA == sha && f.runs[i].Harness == harness {
			return f.runs[i], true, nil
		}
	}
	return domain.ReviewRun{}, false, nil
}
func (f *fakeStore) ListReviewRunsBySession(_ context.Context, _ domain.SessionID) ([]domain.ReviewRun, error) {
	f.listAllReviewRunHits++
	return f.runs, nil
}
func (f *fakeStore) ListRunningReviewRunsBySession(_ context.Context, sessionID domain.SessionID) ([]domain.ReviewRun, error) {
	out := make([]domain.ReviewRun, 0)
	for _, run := range f.runs {
		if run.SessionID == sessionID && run.Status == domain.ReviewRunRunning && run.Verdict == domain.VerdictNone {
			out = append(out, run)
		}
	}
	return out, nil
}

func (f *fakeStore) ListSessionsWithRunningReviewRuns(context.Context) ([]domain.SessionID, error) {
	seen := map[domain.SessionID]bool{}
	var out []domain.SessionID
	for _, run := range f.runs {
		if run.Status == domain.ReviewRunRunning && !seen[run.SessionID] {
			seen[run.SessionID] = true
			out = append(out, run.SessionID)
		}
	}
	return out, nil
}

func (f *fakeStore) ListRecoverableChatReviews(context.Context) ([]domain.Review, error) {
	return f.recoverableReviews, f.recoverableReviewsErr
}

func (f *fakeStore) RecordReviewChatControllerError(_ context.Context, id, message string, _ time.Time) (bool, error) {
	if f.recoveryErrors == nil {
		f.recoveryErrors = make(map[string]string)
	}
	f.recoveryErrors[id] = message
	return true, nil
}

type fakeSessions struct {
	rec domain.SessionRecord
	ok  bool
}

func (f fakeSessions) GetSession(_ context.Context, _ domain.SessionID) (domain.SessionRecord, bool, error) {
	return f.rec, f.ok, nil
}

type fakePRs struct{ prs []domain.PullRequest }

func (f fakePRs) ListPRsBySession(_ context.Context, _ domain.SessionID) ([]domain.PullRequest, error) {
	return f.prs, nil
}

type fakeProjects struct{ cfg domain.ProjectConfig }

func (f fakeProjects) GetProject(_ context.Context, id string) (domain.ProjectRecord, bool, error) {
	return domain.ProjectRecord{ID: id, Config: f.cfg}, true, nil
}

type chatReviewAdapter struct{}

func (chatReviewAdapter) ReviewCommand(context.Context, ports.ReviewInvocation) (ports.ReviewCommandSpec, error) {
	return ports.ReviewCommandSpec{}, nil
}
func (chatReviewAdapter) ReviewMessage(_ context.Context, inv ports.ReviewInvocation) (string, error) {
	return inv.Prompt, nil
}
func (chatReviewAdapter) ReviewChatHarness() domain.AgentHarness { return domain.HarnessCodex }

type singleReviewerResolver struct{ reviewer ports.Reviewer }

func (r singleReviewerResolver) Reviewer(domain.ReviewerHarness) (ports.Reviewer, bool) {
	return r.reviewer, true
}

type sqliteReviewChatController struct {
	store   *sqlite.Store
	started *ReviewerChatStart
}

func (c sqliteReviewChatController) SupportsReviewChat(domain.AgentHarness) bool { return true }
func (c sqliteReviewChatController) PreflightReviewChat(context.Context, domain.AgentHarness) error {
	return nil
}
func (c sqliteReviewChatController) StartReviewChat(ctx context.Context, cfg ReviewerChatStart) (string, error) {
	if c.started != nil {
		*c.started = cfg
	}
	_, err := c.store.CreateReviewConversation(ctx, "review-conversation", cfg.ReviewID, cfg.ProjectID, cfg.WorkerID, time.Now().UTC())
	return "provider-conversation", err
}
func (c sqliteReviewChatController) RestoreReviewChat(ctx context.Context, cfg ReviewerChatStart) (string, error) {
	return c.StartReviewChat(ctx, cfg)
}
func (sqliteReviewChatController) SendReviewChat(context.Context, string, string, string) error {
	return nil
}
func (sqliteReviewChatController) ReviewChatAlive(string) bool                       { return true }
func (sqliteReviewChatController) InterruptReviewChat(context.Context, string) error { return nil }
func (sqliteReviewChatController) StopReviewChat(context.Context, string) error      { return nil }

type fakeLauncher struct {
	interfaceMode    domain.ReviewerInterfaceMode
	handle           string
	agentSessionID   string
	launchID         string
	alive            bool
	reusable         bool
	reusableSet      bool
	spawnErr         error
	notifyErr        error
	spawned          bool
	restored         bool
	spawnCount       int
	notified         bool
	cancelled        bool
	cancelErr        error
	aliveErr         error
	gotSpec          LaunchSpec
	gotHandle        string
	cancelledHandle  string
	cancelledHarness domain.ReviewerHarness
	destroyed        bool
	destroyedHandle  string
	destroyCtxErr    error
	destroyErr       error
	destroyErrCall   int
	destroyCalls     int
	specs            []LaunchSpec
	handles          []string
	aliveChecked     bool
	preflightErr     error
	preflighted      bool
	restoreFallback  bool
	spawnStarted     chan struct{}
	unblockSpawn     <-chan struct{}
	destroyCalled    chan string
	onSpawn          func(LaunchSpec)
	onRestore        func(LaunchSpec)
	onNotify         func(string, LaunchSpec)
	onPreflight      func()
	onCancel         func()
	messagedHandle   string
	messages         []string
	messageErr       error
	aliveLaunchIDs   map[string]bool
	aliveProbes      []string
}

func (f *fakeLauncher) InterfaceMode(domain.ReviewerHarness) domain.ReviewerInterfaceMode {
	if f.interfaceMode == "" {
		return domain.ReviewerInterfaceTUI
	}
	return f.interfaceMode
}

func (f *fakeLauncher) Spawn(_ context.Context, spec LaunchSpec) (LaunchResult, error) {
	f.spawned = true
	f.spawnCount++
	f.gotSpec = spec
	f.specs = append(f.specs, spec)
	if f.onSpawn != nil {
		f.onSpawn(spec)
	}
	if f.spawnStarted != nil {
		close(f.spawnStarted)
	}
	if f.unblockSpawn != nil {
		<-f.unblockSpawn
	}
	if f.spawnErr != nil {
		return LaunchResult{}, f.spawnErr
	}
	if f.launchID == "" {
		f.launchID = spec.LaunchID
	}
	return LaunchResult{HandleID: f.handle, LaunchID: f.launchID, AgentSessionID: f.agentSessionID}, nil
}
func (f *fakeLauncher) RestoreTerminal(_ context.Context, spec LaunchSpec) (LaunchResult, error) {
	f.restored = true
	f.gotSpec = spec
	f.specs = append(f.specs, spec)
	if f.onRestore != nil {
		f.onRestore(spec)
	}
	if f.spawnErr != nil {
		return LaunchResult{}, f.spawnErr
	}
	if f.launchID == "" {
		f.launchID = spec.LaunchID
	}
	return LaunchResult{HandleID: f.handle, LaunchID: f.launchID, AgentSessionID: f.agentSessionID, NativeResumed: !f.restoreFallback}, nil
}
func (f *fakeLauncher) Notify(_ context.Context, handleID string, spec LaunchSpec) error {
	f.notified = true
	f.gotHandle = handleID
	f.gotSpec = spec
	f.handles = append(f.handles, handleID)
	f.specs = append(f.specs, spec)
	if f.onNotify != nil {
		f.onNotify(handleID, spec)
	}
	return f.notifyErr
}
func (f *fakeLauncher) Alive(_ context.Context, _, launchID string) (bool, error) {
	f.aliveChecked = true
	f.aliveProbes = append(f.aliveProbes, launchID)
	if f.aliveLaunchIDs != nil {
		return f.aliveLaunchIDs[launchID], f.aliveErr
	}
	return f.alive || f.spawned || f.restored, f.aliveErr
}
func (f *fakeLauncher) Message(_ context.Context, handleID, message string) error {
	f.messagedHandle = handleID
	f.messages = append(f.messages, message)
	return f.messageErr
}
func (f *fakeLauncher) Reusable(domain.ReviewerHarness) bool {
	if f.reusableSet {
		return f.reusable
	}
	return true
}
func (f *fakeLauncher) Cancel(_ context.Context, handleID string, harness domain.ReviewerHarness) error {
	if f.onCancel != nil {
		f.onCancel()
	}
	f.cancelled = true
	f.cancelledHandle = handleID
	f.cancelledHarness = harness
	return f.cancelErr
}
func (f *fakeLauncher) Destroy(ctx context.Context, handleID string) error {
	f.destroyed = true
	f.destroyedHandle = handleID
	f.destroyCtxErr = ctx.Err()
	f.destroyCalls++
	if f.destroyCalled != nil {
		f.destroyCalled <- handleID
	}
	if f.destroyErr != nil && (f.destroyErrCall == 0 || f.destroyErrCall == f.destroyCalls) {
		return f.destroyErr
	}
	return nil
}
func (f *fakeLauncher) Preflight(_ context.Context, _ domain.ReviewerHarness, _ string, _ ...domain.ReviewerInterfaceMode) error {
	f.preflighted = true
	if f.onPreflight != nil {
		f.onPreflight()
	}
	return f.preflightErr
}

func liveWorker() domain.SessionRecord {
	return domain.SessionRecord{
		ID:                "mer-1",
		ProjectID:         "mer",
		Kind:              domain.KindWorker,
		Harness:           domain.HarnessClaudeCode,
		Metadata:          domain.SessionMetadata{WorkspacePath: "/ws/mer-1"},
		AutoReviewEnabled: true,
		AutoInjectReview:  true,
		Activity: domain.Activity{
			State:          domain.ActivityIdle,
			LastActivityAt: time.Unix(-60, 0).UTC(),
		},
	}
}

func newEngineForTest(store Store, sessions Sessions, prs PRs, projects Projects, launcher Launcher) *Engine {
	ids := 0
	return New(Deps{
		Store: store, Sessions: sessions, PRs: prs, Projects: projects, Launcher: launcher,
		Clock: func() time.Time { return time.Unix(0, 0).UTC() },
		NewID: func() string { ids++; return "id-" + string(rune('0'+ids)) },
	})
}

func prAt(sha string) fakePRs {
	return fakePRs{prs: []domain.PullRequest{{URL: "https://github.com/o/r/pull/1", Number: 1, HeadSHA: sha}}}
}

func newSQLiteReviewStore(t *testing.T) *sqlite.Store {
	t.Helper()
	return sqlitetest.MustOpen(t)
}

func seedReviewWorker(t *testing.T, st *sqlite.Store, worker domain.SessionRecord) {
	t.Helper()
	ctx := context.Background()
	if err := st.UpsertProject(ctx, domain.ProjectRecord{
		ID:           string(worker.ProjectID),
		Path:         "/tmp/" + string(worker.ProjectID),
		RegisteredAt: time.Now().UTC().Truncate(time.Second),
	}); err != nil {
		t.Fatalf("seed project %s: %v", worker.ProjectID, err)
	}
	if _, err := st.CreateSession(ctx, worker); err != nil {
		t.Fatalf("create worker session: %v", err)
	}
}

// --- tests ---

func TestRecoverChatReviewersRequiresStoreRecoveryQuery(t *testing.T) {
	want := errors.New("recovery query unavailable")
	store := &fakeStore{recoverableReviewsErr: want}
	eng := newEngineForTest(store, fakeSessions{}, fakePRs{}, fakeProjects{}, &fakeLauncher{})

	if err := eng.RecoverChatReviewers(context.Background()); !errors.Is(err, want) {
		t.Fatalf("RecoverChatReviewers() error = %v, want %v", err, want)
	}
}

func TestReviewerOperationsWaitForStartupRecovery(t *testing.T) {
	for _, operation := range []string{"list", "auto_trigger", "sweep"} {
		t.Run(operation, func(t *testing.T) {
			review := domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode,
				InterfaceMode: domain.ReviewerInterfaceChat, ReviewerHandleID: "chat-review:rev-1", ReviewerActivityState: domain.ActivityActive}
			store := &fakeStore{review: &review, recoverableReviews: []domain.Review{review}, runs: []domain.ReviewRun{{ID: "running", ReviewID: review.ID,
				SessionID: review.SessionID, Harness: review.Harness, Status: domain.ReviewRunRunning,
				PRURL: "https://github.com/o/r/pull/1", TargetSHA: observedAutoHeadA}}}
			launcher := &fakeLauncher{interfaceMode: domain.ReviewerInterfaceChat, handle: review.ReviewerHandleID}
			recovered := make(chan struct{})
			eng := New(Deps{Store: store, Sessions: fakeSessions{rec: liveWorker(), ok: true}, PRs: observedAutoPRAt(observedAutoHeadA),
				Projects: fakeProjects{}, Launcher: launcher, ChatRecoveryDone: recovered,
				Clock: func() time.Time { return time.Unix(0, 0).UTC() }})
			call := func(ctx context.Context) error {
				if operation == "list" {
					_, err := eng.List(ctx, review.SessionID)
					return err
				}
				if operation == "sweep" {
					return eng.SweepDaemonRestartOrphans(ctx)
				}
				_, err := eng.TriggerWithOptions(ctx, review.SessionID, TriggerOptions{Source: domain.ReviewTriggerAuto})
				return err
			}
			ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
			defer cancel()
			if err := call(ctx); !errors.Is(err, context.DeadlineExceeded) || store.runs[0].Status != domain.ReviewRunRunning || launcher.aliveChecked {
				t.Fatalf("recovery was mistaken for exit: err=%v run=%+v aliveChecked=%v", err, store.runs[0], launcher.aliveChecked)
			}
			if err := eng.RecoverChatReviewers(context.Background()); err != nil {
				t.Fatal(err)
			}
			close(recovered)
			if err := call(context.Background()); err != nil || store.runs[0].Status != domain.ReviewRunRunning || launcher.spawned {
				t.Fatalf("recovered reviewer lost running pass: err=%v run=%+v spawned=%v", err, store.runs[0], launcher.spawned)
			}
		})
	}
}

func TestTriggerSpawnsNewReviewerAndRecordsRunAfterLaunch(t *testing.T) {
	store := &fakeStore{}
	launcher := &fakeLauncher{handle: "review-mer-1"}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{cfg: domain.ProjectConfig{Env: map[string]string{"PROJECT_TOKEN": "review-value"}}}, launcher)

	res, err := trigger(context.Background(), eng, "mer-1", "", domain.AgentConfig{})
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if !res.Created || res.ReviewerHandleID != "review-mer-1" {
		t.Fatalf("result = %+v", res)
	}
	if !launcher.spawned || launcher.notified {
		t.Fatalf("expected spawn (no live reviewer): %+v", launcher)
	}
	if res.Run.TargetSHA != "sha1" || res.Run.Status != domain.ReviewRunRunning || res.Run.Harness != domain.ReviewerClaudeCode {
		t.Fatalf("run = %+v", res.Run)
	}
	if launcher.gotSpec.RunID != res.Run.ID || launcher.gotSpec.BatchID != res.Run.BatchID {
		t.Fatalf("launch spec ids = batch %q run %q, want batch %q run %q", launcher.gotSpec.BatchID, launcher.gotSpec.RunID, res.Run.BatchID, res.Run.ID)
	}
	if launcher.gotSpec.ProjectEnv["PROJECT_TOKEN"] != "review-value" {
		t.Fatal("review launch did not receive current project environment")
	}
	if len(store.runs) != 1 || store.review == nil || store.review.ReviewerHandleID != "review-mer-1" {
		t.Fatalf("persisted review=%+v runs=%+v", store.review, store.runs)
	}
}

// activeWorker is a live worker mid-turn: the sweep's idle gate refuses it,
// which is exactly the state a push-driven pass must be able to review.
func activeWorker() domain.SessionRecord {
	worker := liveWorker()
	worker.Activity = domain.Activity{State: domain.ActivityActive, LastActivityAt: time.Unix(-1, 0).UTC()}
	return worker
}

// Normal observed auto-review fixtures use exact immutable heads and current
// ownership. Manual and push fixtures intentionally keep their old inputs.
const (
	observedAutoHeadA = "1111111111111111111111111111111111111111"
	observedAutoHeadB = "2222222222222222222222222222222222222222"
	observedAutoHeadC = "3333333333333333333333333333333333333333"
)

func observedAutoPRAt(sha string) fakePRs {
	prs := prAt(sha)
	prs.prs[0].SessionID = "mer-1"
	prs.prs[0].Mergeability = domain.MergeBlocked
	return prs
}

func prOnBranch(sha, branch string) fakePRs {
	return fakePRs{prs: []domain.PullRequest{{URL: "https://github.com/o/r/pull/1", Number: 1, HeadSHA: sha, SourceBranch: branch}}}
}

// TestPushDrivenTriggerPlansLocalHeadWithoutIdleGate proves a push-driven
// auto pass starts for a worker that is still Active and plans against the
// locally observed pushed head, not the stale stored PR head. The same
// trigger without PushTriggered stays gated.
func TestPushDrivenTriggerPlansLocalHeadWithoutIdleGate(t *testing.T) {
	store := &fakeStore{}
	launcher := &fakeLauncher{handle: "review-mer-1"}
	eng := newEngineForTest(store, fakeSessions{rec: activeWorker(), ok: true}, prOnBranch("oldsha", "ao/mer-1/root"), fakeProjects{}, launcher)

	res, err := eng.TriggerWithOptions(context.Background(), "mer-1", TriggerOptions{
		Source:        domain.ReviewTriggerAuto,
		PushTriggered: true,
		LocalHeads:    map[string]string{"ao/mer-1/root": "newsha"},
	})
	if err != nil {
		t.Fatalf("push-driven trigger: %v", err)
	}
	if res.SkipReason != "" || !res.Created {
		t.Fatalf("result = %+v, want a created pass", res)
	}
	if res.Run.TargetSHA != "newsha" {
		t.Fatalf("run target sha = %q, want the pushed head newsha", res.Run.TargetSHA)
	}
}

func TestSweepTriggerStaysIdleGated(t *testing.T) {
	store := &fakeStore{}
	launcher := &fakeLauncher{}
	eng := newEngineForTest(store, fakeSessions{rec: activeWorker(), ok: true}, prOnBranch("oldsha", "ao/mer-1/root"), fakeProjects{}, launcher)

	res, err := eng.TriggerWithOptions(context.Background(), "mer-1", TriggerOptions{Source: domain.ReviewTriggerAuto})
	if err != nil {
		t.Fatalf("sweep trigger: %v", err)
	}
	if res.SkipReason != "not_idle" || res.Created {
		t.Fatalf("result = %+v, want not_idle skip", res)
	}
	if len(store.runs) != 0 {
		t.Fatalf("runs persisted = %d, want none", len(store.runs))
	}
}

// TestPushDrivenTriggerPlansAgainstStoredHeadsWithoutLocalFacts proves the
// push fields are inert unless the caller supplies them: an auto trigger with
// PushTriggered but no LocalHeads plans against stored PR facts — here an
// already-approved stored head, so nothing starts.
func TestPushDrivenTriggerPlansAgainstStoredHeadsWithoutLocalFacts(t *testing.T) {
	store := &fakeStore{runs: []domain.ReviewRun{{
		ID: "run-1", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "oldsha",
		Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved, Harness: domain.ReviewerClaudeCode,
	}}}
	launcher := &fakeLauncher{}
	eng := newEngineForTest(store, fakeSessions{rec: activeWorker(), ok: true}, prOnBranch("oldsha", "ao/mer-1/root"), fakeProjects{}, launcher)

	res, err := eng.TriggerWithOptions(context.Background(), "mer-1", TriggerOptions{
		Source:        domain.ReviewTriggerAuto,
		PushTriggered: true,
	})
	if err != nil {
		t.Fatalf("push trigger: %v", err)
	}
	if res.Created || len(res.Reviews) != 1 || res.Reviews[0].Status != ReviewStateUpToDate {
		t.Fatalf("result = %+v, want an up-to-date reuse", res)
	}
}

func TestTriggerPersistsChatModeBeforeCreatingReviewerConversation(t *testing.T) {
	ctx := context.Background()
	store := newSQLiteReviewStore(t)
	worker := liveWorker()
	seedReviewWorker(t, store, worker)
	var started ReviewerChatStart
	chat := sqliteReviewChatController{store: store, started: &started}
	launcher := NewLauncher(singleReviewerResolver{reviewer: chatReviewAdapter{}}, &fakeRuntime{}, t.TempDir(), WithReviewerChat(chat))
	eng := newEngineForTest(store, fakeSessions{rec: worker, ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	result, err := trigger(ctx, eng, worker.ID, domain.ReviewerCodex, domain.AgentConfig{Model: "gpt-6-sol", Effort: "high"})
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if started.BatchID == "" || started.BatchID != result.Run.BatchID {
		t.Fatalf("reviewer batch = %q, want %q", started.BatchID, result.Run.BatchID)
	}
	if started.Model != "gpt-6-sol" || started.Effort != "high" {
		t.Fatalf("reviewer Chat config: model=%q effort=%q", started.Model, started.Effort)
	}
	review, ok, err := store.GetReviewBySessionAndHarness(ctx, worker.ID, domain.ReviewerCodex)
	if err != nil || !ok {
		t.Fatalf("GetReviewBySessionAndHarness: ok=%v err=%v", ok, err)
	}
	if review.InterfaceMode != domain.ReviewerInterfaceChat {
		t.Fatalf("interface mode = %q, want chat", review.InterfaceMode)
	}
	if _, err := store.ConversationForReview(ctx, review.ID); err != nil {
		t.Fatalf("ConversationForReview: %v", err)
	}
}

func TestTriggerCanChooseTerminalForChatCapableReviewer(t *testing.T) {
	store := &fakeStore{}
	launcher := &fakeLauncher{interfaceMode: domain.ReviewerInterfaceChat, handle: "review-mer-1"}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := triggerWithSourceAndMode(context.Background(), eng, "mer-1", domain.ReviewerCodex, domain.AgentConfig{}, domain.ReviewTriggerManual, domain.ReviewerInterfaceTUI)
	if err != nil {
		t.Fatalf("TriggerWithSourceAndMode: %v", err)
	}
	if !res.Created || launcher.gotSpec.InterfaceMode != domain.ReviewerInterfaceTUI || store.review.InterfaceMode != domain.ReviewerInterfaceTUI {
		t.Fatalf("terminal mode was not launched and persisted: result=%+v spec=%+v review=%+v", res, launcher.gotSpec, store.review)
	}
}

func TestTriggerRejectsChatForTerminalOnlyReviewer(t *testing.T) {
	eng := newEngineForTest(&fakeStore{}, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, &fakeLauncher{})
	if _, err := triggerWithSourceAndMode(context.Background(), eng, "mer-1", "", domain.AgentConfig{}, domain.ReviewTriggerManual, domain.ReviewerInterfaceChat); !errors.Is(err, ErrInvalid) {
		t.Fatalf("TriggerWithSourceAndMode error = %v, want invalid", err)
	}
}

func TestTriggerRejectsUnsupportedChatWithoutDestroyingOtherReviewer(t *testing.T) {
	old := domain.Review{ID: "rev-codex", SessionID: "mer-1", Harness: domain.ReviewerCodex, ReviewerHandleID: "codex-pane", InterfaceMode: domain.ReviewerInterfaceChat}
	store := &fakeStore{review: &old, reviews: map[domain.ReviewerHarness]domain.Review{domain.ReviewerCodex: old}, runs: []domain.ReviewRun{{ID: "run-1", SessionID: "mer-1", Harness: domain.ReviewerCodex, Status: domain.ReviewRunRunning}}}
	launcher := &fakeLauncher{alive: true}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)
	_, err := triggerWithSourceAndMode(context.Background(), eng, "mer-1", domain.ReviewerClaudeCode, domain.AgentConfig{}, domain.ReviewTriggerManual, domain.ReviewerInterfaceChat)
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("error = %v, want invalid", err)
	}
	if launcher.destroyed || store.runs[0].Status != domain.ReviewRunRunning || store.reviews[domain.ReviewerCodex].ReviewerHandleID != old.ReviewerHandleID {
		t.Fatalf("invalid request changed active reviewer: launcher=%+v review=%+v runs=%+v", launcher, store.reviews[domain.ReviewerCodex], store.runs)
	}
}

func TestTriggerFailedModeSwitchRestoresPreviousConversationAndPane(t *testing.T) {
	for _, tt := range []struct {
		name string
		old  domain.Review
		next domain.ReviewerInterfaceMode
	}{
		{name: "chat to terminal", old: domain.Review{ReviewerHandleID: "review-chat:rev-1", AgentSessionID: "conv-1", InterfaceMode: domain.ReviewerInterfaceChat, ProviderConversationID: "conv-1", ControllerGeneration: "generation-1"}, next: domain.ReviewerInterfaceTUI},
		{name: "terminal to chat", old: domain.Review{ReviewerHandleID: "terminal-pane", AgentSessionID: "native-1", InterfaceMode: domain.ReviewerInterfaceTUI}, next: domain.ReviewerInterfaceChat},
	} {
		t.Run(tt.name, func(t *testing.T) {
			old := tt.old
			old.ID, old.SessionID, old.Harness = "rev-1", "mer-1", domain.ReviewerCodex
			store := &fakeStore{review: &old, reviews: map[domain.ReviewerHarness]domain.Review{domain.ReviewerCodex: old}, runs: []domain.ReviewRun{{ID: "run-1", ReviewID: old.ID, SessionID: "mer-1", Harness: domain.ReviewerCodex, PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: domain.ReviewRunRunning}}}
			launcher := &fakeLauncher{interfaceMode: domain.ReviewerInterfaceChat, alive: true, spawnErr: errors.New("launch failed")}
			eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)
			if _, err := triggerWithSourceAndMode(context.Background(), eng, "mer-1", domain.ReviewerCodex, domain.AgentConfig{}, domain.ReviewTriggerManual, tt.next); err == nil {
				t.Fatal("expected launch failure")
			}
			if launcher.destroyed || store.runs[0].Status != domain.ReviewRunRunning {
				t.Fatalf("failed switch stopped prior run: launcher=%+v runs=%+v", launcher, store.runs)
			}
			got := store.reviews[domain.ReviewerCodex]
			if got.InterfaceMode != old.InterfaceMode || got.ReviewerHandleID != old.ReviewerHandleID || got.AgentSessionID != old.AgentSessionID || got.ProviderConversationID != old.ProviderConversationID || got.ControllerGeneration != old.ControllerGeneration || got.ReviewerLaunchID != old.ReviewerLaunchID {
				t.Fatalf("previous launch was not restored: got=%+v want=%+v", got, old)
			}
		})
	}
}

func TestTriggerFailedPreviousPaneTeardownRestoresOldSurface(t *testing.T) {
	old := domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex,
		ReviewerHandleID: "terminal-pane", AgentSessionID: "native-1", InterfaceMode: domain.ReviewerInterfaceTUI}
	store := &fakeStore{review: &old, reviews: map[domain.ReviewerHarness]domain.Review{domain.ReviewerCodex: old},
		runs: []domain.ReviewRun{{ID: "run-1", ReviewID: old.ID, SessionID: "mer-1", Harness: domain.ReviewerCodex,
			PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: domain.ReviewRunRunning}}}
	launcher := &fakeLauncher{interfaceMode: domain.ReviewerInterfaceChat, alive: true,
		handle: "review-chat:rev-1", destroyErr: errors.New("old pane still alive"), destroyErrCall: 1}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)
	if _, err := triggerWithSourceAndMode(context.Background(), eng, "mer-1", domain.ReviewerCodex, domain.AgentConfig{}, domain.ReviewTriggerManual, domain.ReviewerInterfaceChat); err == nil {
		t.Fatal("expected previous pane teardown failure")
	}
	got := store.reviews[domain.ReviewerCodex]
	if got.InterfaceMode != old.InterfaceMode || got.ReviewerHandleID != old.ReviewerHandleID || got.AgentSessionID != old.AgentSessionID || launcher.destroyCalls != 2 {
		t.Fatalf("failed teardown lost previous reviewer or replacement cleanup: review=%+v launcher=%+v", got, launcher)
	}
}

func TestTriggerFailedDeferredReviewerNotificationRestoresPreviousSurface(t *testing.T) {
	old := domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex,
		ReviewerHandleID: "chat-pane", AgentSessionID: "conv-1", InterfaceMode: domain.ReviewerInterfaceChat,
		ProviderConversationID: "conv-1", ControllerGeneration: "generation-1"}
	store := &fakeStore{review: &old, reviews: map[domain.ReviewerHarness]domain.Review{domain.ReviewerCodex: old},
		runs: []domain.ReviewRun{{ID: "run-1", ReviewID: old.ID, SessionID: "mer-1", Harness: domain.ReviewerCodex,
			PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: domain.ReviewRunRunning}}}
	launcher := &fakeLauncher{interfaceMode: domain.ReviewerInterfaceChat, alive: true, handle: "replacement-pane",
		notifyErr: errors.New("replacement prompt failed")}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)
	if _, err := triggerWithSourceAndMode(context.Background(), eng, "mer-1", domain.ReviewerCodex, domain.AgentConfig{}, domain.ReviewTriggerManual, domain.ReviewerInterfaceTUI); err == nil {
		t.Fatal("expected deferred notification failure")
	}
	got := store.reviews[domain.ReviewerCodex]
	if got.InterfaceMode != old.InterfaceMode || got.ReviewerHandleID != old.ReviewerHandleID || got.ProviderConversationID != old.ProviderConversationID || got.ControllerGeneration != "" || got.ReviewerActivityState != domain.ActivityExited {
		t.Fatalf("previous surface was not restored: got=%+v want=%+v", got, old)
	}
	if launcher.destroyCalls != 2 || store.runs[0].Status != domain.ReviewRunFailed {
		t.Fatalf("replacement cleanup or run failure missing: launcher=%+v runs=%+v", launcher, store.runs)
	}
}

func TestTriggerFallsBackWhenPersistedChatIsUnavailable(t *testing.T) {
	old := domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex, InterfaceMode: domain.ReviewerInterfaceChat, ProviderConversationID: "conv-1", AgentSessionID: "conv-1"}
	store := &fakeStore{review: &old, reviews: map[domain.ReviewerHarness]domain.Review{domain.ReviewerCodex: old}}
	launcher := &fakeLauncher{handle: "terminal-pane"}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)
	res, err := triggerWithSourceAndMode(context.Background(), eng, "mer-1", domain.ReviewerCodex, domain.AgentConfig{}, domain.ReviewTriggerManual, "")
	if err != nil {
		t.Fatalf("TriggerWithSourceAndMode: %v", err)
	}
	if !res.Created || launcher.gotSpec.InterfaceMode != domain.ReviewerInterfaceTUI || launcher.gotSpec.AgentSessionID != "" || store.review.InterfaceMode != domain.ReviewerInterfaceTUI {
		t.Fatalf("persisted Chat was not downgraded: result=%+v spec=%+v review=%+v", res, launcher.gotSpec, store.review)
	}
}

func TestAutoTriggerHealsUnavailableChatWithoutRereviewingApprovedCommit(t *testing.T) {
	old := domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex,
		ReviewerHandleID: "review-chat:rev-1", InterfaceMode: domain.ReviewerInterfaceChat,
		ProviderConversationID: "conv-1", AgentSessionID: "conv-1"}
	store := &fakeStore{review: &old, reviews: map[domain.ReviewerHarness]domain.Review{domain.ReviewerCodex: old},
		runs: []domain.ReviewRun{{ID: "run-1", ReviewID: old.ID, SessionID: "mer-1", Harness: domain.ReviewerCodex,
			PRURL: "https://github.com/o/r/pull/1", TargetSHA: observedAutoHeadA, Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved}}}
	launcher := &fakeLauncher{}
	worker := liveWorker()
	worker.ReviewerHarness = domain.ReviewerCodex
	eng := newEngineForTest(store, fakeSessions{rec: worker, ok: true}, observedAutoPRAt(observedAutoHeadA), fakeProjects{}, launcher)
	res, err := triggerWithSourceAndMode(context.Background(), eng, worker.ID, "", domain.AgentConfig{}, domain.ReviewTriggerAuto, "")
	if err != nil {
		t.Fatalf("automatic trigger: %v", err)
	}
	if res.Created || launcher.spawned || store.review.InterfaceMode != domain.ReviewerInterfaceTUI || store.review.ReviewerHandleID != "" || store.review.AgentSessionID != "" || store.review.ProviderConversationID != "" {
		t.Fatalf("automatic fallback should only heal the stored surface: result=%+v review=%+v launcher=%+v", res, store.review, launcher)
	}
}

func TestTriggerKeepsOldReviewerUntilReplacementStarts(t *testing.T) {
	old := domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex, ReviewerHandleID: "review-chat:rev-1", InterfaceMode: domain.ReviewerInterfaceChat}
	store := &fakeStore{
		review:  &old,
		reviews: map[domain.ReviewerHarness]domain.Review{domain.ReviewerCodex: old},
		runs:    []domain.ReviewRun{{ID: "run-1", ReviewID: old.ID, SessionID: "mer-1", Harness: domain.ReviewerCodex, PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: domain.ReviewRunRunning}},
	}
	launcher := &fakeLauncher{interfaceMode: domain.ReviewerInterfaceChat, alive: true, handle: "review-mer-1"}
	launcher.onSpawn = func(LaunchSpec) {
		if launcher.destroyed {
			t.Fatal("old reviewer was destroyed before replacement launched")
		}
	}
	launcher.onNotify = func(_ string, _ LaunchSpec) {
		if !launcher.destroyed {
			t.Fatal("replacement reviewer received work before old reviewer was destroyed")
		}
	}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)
	res, err := triggerWithSourceAndMode(context.Background(), eng, "mer-1", domain.ReviewerCodex, domain.AgentConfig{}, domain.ReviewTriggerManual, domain.ReviewerInterfaceTUI)
	if err != nil {
		t.Fatalf("TriggerWithSourceAndMode: %v", err)
	}
	if !res.Created || launcher.gotSpec.InterfaceMode != domain.ReviewerInterfaceTUI || store.review.InterfaceMode != domain.ReviewerInterfaceTUI {
		t.Fatalf("terminal replacement not durable: result=%+v spec=%+v review=%+v", res, launcher.gotSpec, store.review)
	}
	if len(launcher.specs) == 0 || !launcher.specs[0].DeferInitialMessage {
		t.Fatalf("surface replacement should start idle until the old reviewer is stopped: %+v", launcher.specs)
	}
	if !launcher.destroyed || launcher.destroyedHandle != old.ReviewerHandleID {
		t.Fatalf("old reviewer was not destroyed after replacement launch: %+v", launcher)
	}
}

func TestTriggerChatDoesNotResumeTerminalNativeSession(t *testing.T) {
	old := domain.Review{
		ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex,
		ReviewerHandleID: "review-mer-1", AgentSessionID: "tui-native-id",
		InterfaceMode: domain.ReviewerInterfaceTUI,
	}
	store := &fakeStore{
		review:  &old,
		reviews: map[domain.ReviewerHarness]domain.Review{domain.ReviewerCodex: old},
		runs:    []domain.ReviewRun{{ID: "run-1", ReviewID: old.ID, SessionID: "mer-1", Harness: domain.ReviewerCodex, PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: domain.ReviewRunRunning}},
	}
	launcher := &fakeLauncher{interfaceMode: domain.ReviewerInterfaceChat, alive: true, handle: "review-chat:rev-1"}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)
	if _, err := triggerWithSourceAndMode(context.Background(), eng, "mer-1", domain.ReviewerCodex, domain.AgentConfig{}, domain.ReviewTriggerManual, domain.ReviewerInterfaceChat); err != nil {
		t.Fatalf("switch to Chat: %v", err)
	}
	if launcher.gotSpec.AgentSessionID != "" || launcher.gotSpec.ProviderConversationID != "" {
		t.Fatalf("Chat inherited Terminal identity: %+v", launcher.gotSpec)
	}
	if len(store.agentSessionUpdates) == 0 || store.agentSessionUpdates[0].agentSessionID != "" {
		t.Fatalf("Terminal identity was not cleared before Chat launch: %+v", store.agentSessionUpdates)
	}
}

func TestTriggerPreservesHookOwnedActivityStateAfterLaunch(t *testing.T) {
	store := &fakeStore{}
	launcher := &fakeLauncher{
		handle:         "review-mer-1",
		agentSessionID: "native-review-1",
		launchID:       "launch-1",
		onSpawn: func(LaunchSpec) {
			// Simulate a fast reviewer whose stop hook wins the race while Spawn
			// is still unwinding.
			store.mutateReview(domain.ReviewerClaudeCode, func(review *domain.Review) {
				review.ReviewerActivityState = domain.ActivityIdle
			})
		},
	}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := trigger(context.Background(), eng, "mer-1", "", domain.AgentConfig{})
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if !res.Created {
		t.Fatalf("result = %+v, want created review run", res)
	}
	if store.review == nil {
		t.Fatal("review row not persisted")
	}
	if store.review.ReviewerHandleID != "review-mer-1" || store.review.AgentSessionID != "native-review-1" {
		t.Fatalf("review metadata = %+v, want launched reviewer metadata", store.review)
	}
	if store.review.ReviewerLaunchID != "launch-1" {
		t.Fatalf("review launch id = %q, want launch-1", store.review.ReviewerLaunchID)
	}
	if store.review.ReviewerActivityState != domain.ActivityIdle {
		t.Fatalf("review activity state = %q, want idle hook state preserved", store.review.ReviewerActivityState)
	}
}

func TestTriggerClaimsNewLaunchBeforeSpawnHooksWithFencedStore(t *testing.T) {
	ctx := context.Background()
	st := newSQLiteReviewStore(t)
	worker := liveWorker()
	seedReviewWorker(t, st, worker)
	now := time.Now().UTC().Truncate(time.Second)
	if err := st.UpsertReview(ctx, domain.Review{
		ID:                    "rev-1",
		SessionID:             worker.ID,
		ProjectID:             worker.ProjectID,
		Harness:               domain.ReviewerClaudeCode,
		PRURL:                 "https://github.com/o/r/pull/1",
		ReviewerHandleID:      "",
		AgentSessionID:        "native-old",
		ReviewerLaunchID:      "launch-old",
		ReviewerActivityState: domain.ActivityActive,
		CreatedAt:             now,
		UpdatedAt:             now,
	}); err != nil {
		t.Fatalf("upsert existing review: %v", err)
	}
	launcher := &fakeLauncher{
		handle:         "review-mer-1",
		agentSessionID: "native-review-2",
		onSpawn: func(spec LaunchSpec) {
			updated, err := st.UpdateReviewActivity(ctx, spec.ReviewSessionID, domain.ActivityIdle, "native-review-2", spec.LaunchID)
			if err != nil {
				t.Fatalf("spawn hook update: %v", err)
			}
			if !updated {
				t.Fatal("spawn hook update rejected before launch completed")
			}
		},
	}
	eng := newEngineForTest(st, fakeSessions{rec: worker, ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := trigger(ctx, eng, worker.ID, "", domain.AgentConfig{})
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if !res.Created {
		t.Fatalf("result = %+v, want created review run", res)
	}
	got, ok, err := st.GetReviewBySessionAndHarness(ctx, worker.ID, domain.ReviewerClaudeCode)
	if err != nil || !ok {
		t.Fatalf("get persisted review: ok=%v err=%v", ok, err)
	}
	if got.ReviewerLaunchID == "launch-old" || got.ReviewerLaunchID == "" {
		t.Fatalf("review launch id = %q, want claimed replacement generation", got.ReviewerLaunchID)
	}
	if got.ReviewerActivityState != domain.ActivityIdle || got.AgentSessionID != "native-review-2" || got.ReviewerHandleID != "review-mer-1" {
		t.Fatalf("persisted review = %+v", got)
	}
}

func TestRestoreReviewerNoopsWithoutReviewHistory(t *testing.T) {
	store := &fakeStore{}
	launcher := &fakeLauncher{handle: "review-mer-1"}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := eng.RestoreReviewer(context.Background(), "mer-1")
	if err != nil {
		t.Fatalf("RestoreReviewer: %v", err)
	}
	if res.Restored || launcher.restored {
		t.Fatalf("expected no reviewer restore without review history: res=%+v launcher=%+v", res, launcher)
	}
}

func TestRestoreReviewerRestoresDeadReviewerFromHistory(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex, ReviewerHandleID: "review-mer-1"},
		runs:   []domain.ReviewRun{{ID: "run-1", ReviewID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex, PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved}},
	}
	launcher := &fakeLauncher{alive: false, handle: "review-mer-1"}
	worker := liveWorker()
	worker.ReviewerHarness = domain.ReviewerCodex
	eng := newEngineForTest(store, fakeSessions{rec: worker, ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := eng.RestoreReviewer(context.Background(), "mer-1")
	if err != nil {
		t.Fatalf("RestoreReviewer: %v", err)
	}
	if !res.Restored || res.ReviewerHandleID != "review-mer-1" || !launcher.restored {
		t.Fatalf("expected reviewer terminal restore: res=%+v launcher=%+v", res, launcher)
	}
	if launcher.gotSpec.ProjectID != "mer" || launcher.gotSpec.WorkerID != "mer-1" || launcher.gotSpec.Harness != domain.ReviewerCodex {
		t.Fatalf("restore spec = %+v", launcher.gotSpec)
	}
	if len(launcher.gotSpec.PreviousRuns) != 1 || launcher.gotSpec.PreviousRuns[0].ID != "run-1" {
		t.Fatalf("previous runs passed to restore = %+v", launcher.gotSpec.PreviousRuns)
	}
	if store.review.ReviewerHandleID != "review-mer-1" {
		t.Fatalf("stored reviewer handle = %q", store.review.ReviewerHandleID)
	}
}

func TestRestoreReviewerFallsBackFromUnavailableChat(t *testing.T) {
	old := domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex,
		InterfaceMode: domain.ReviewerInterfaceChat, ProviderConversationID: "conv-1", AgentSessionID: "conv-1"}
	store := &fakeStore{review: &old, reviews: map[domain.ReviewerHarness]domain.Review{domain.ReviewerCodex: old}, runs: []domain.ReviewRun{{ID: "run-1", ReviewID: old.ID, SessionID: old.SessionID, Harness: old.Harness, Status: domain.ReviewRunRunning}}}
	launcher := &fakeLauncher{handle: "terminal-pane"}
	worker := liveWorker()
	worker.ReviewerHarness = domain.ReviewerCodex
	eng := newEngineForTest(store, fakeSessions{rec: worker, ok: true}, prAt("sha1"), fakeProjects{}, launcher)
	if _, err := eng.RestoreReviewer(context.Background(), worker.ID); err != nil {
		t.Fatalf("RestoreReviewer: %v", err)
	}
	if len(store.settledReviewIDs) != 1 || store.settledReviewIDs[0] != old.ID {
		t.Fatal("unavailable Chat work was not settled")
	}
	if store.runs[0].Status != domain.ReviewRunCancelled {
		t.Fatal("unavailable Chat left the review run running")
	}
	if !launcher.restored || launcher.gotSpec.InterfaceMode != domain.ReviewerInterfaceTUI || launcher.gotSpec.AgentSessionID != "" || launcher.gotSpec.RequireNativeHistory || store.review.InterfaceMode != domain.ReviewerInterfaceTUI {
		t.Fatalf("unavailable Chat was not restored as Terminal: spec=%+v review=%+v", launcher.gotSpec, store.review)
	}
}

func TestRestoreReviewerFailsRunningRunWhenNativeConversationIsUnavailable(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{
			ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode,
			ReviewerHandleID: "review-mer-1", AgentSessionID: "missing-native",
		},
		runs: []domain.ReviewRun{{
			ID: "run-1", ReviewID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode,
			PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: domain.ReviewRunRunning,
		}},
	}
	launcher := &fakeLauncher{alive: false, handle: "review-mer-1", restoreFallback: true}
	worker := liveWorker()
	worker.ReviewerHarness = domain.ReviewerClaudeCode
	eng := newEngineForTest(store, fakeSessions{rec: worker, ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := eng.RestoreReviewer(context.Background(), "mer-1")
	if err != nil {
		t.Fatalf("RestoreReviewer: %v", err)
	}
	if !res.Restored || res.ReviewerHandleID != "review-mer-1" {
		t.Fatalf("restore result = %+v", res)
	}
	if got := store.runs[0]; got.Status != domain.ReviewRunFailed || !strings.Contains(got.Body, "retry") {
		t.Fatalf("run after fresh fallback = %+v, want retryable failure", got)
	}
	if store.review.ReviewerHandleID != "review-mer-1" {
		t.Fatalf("fresh idle reviewer handle = %q", store.review.ReviewerHandleID)
	}
}

func TestRestoreReviewerPreservesHookOwnedActivityStateAfterRestore(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{
			ID:                    "rev-1",
			SessionID:             "mer-1",
			Harness:               domain.ReviewerCodex,
			ReviewerHandleID:      "stale-pane",
			AgentSessionID:        "native-review-1",
			ReviewerActivityState: domain.ActivityIdle,
		},
		runs: []domain.ReviewRun{{
			ID: "run-1", ReviewID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex,
			PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved,
		}},
	}
	launcher := &fakeLauncher{
		alive:          false,
		handle:         "review-mer-1",
		agentSessionID: "native-review-2",
		onRestore: func(LaunchSpec) {
			// Simulate the relaunched reviewer reporting newer activity before the
			// restore finalization writes handle/native-id metadata.
			store.mutateReview(domain.ReviewerCodex, func(review *domain.Review) {
				review.ReviewerActivityState = domain.ActivityActive
			})
		},
	}
	worker := liveWorker()
	worker.ReviewerHarness = domain.ReviewerCodex
	eng := newEngineForTest(store, fakeSessions{rec: worker, ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := eng.RestoreReviewer(context.Background(), "mer-1")
	if err != nil {
		t.Fatalf("RestoreReviewer: %v", err)
	}
	if !res.Restored {
		t.Fatalf("result = %+v, want restored reviewer", res)
	}
	if store.review.ReviewerHandleID != "review-mer-1" || store.review.AgentSessionID != "native-review-2" {
		t.Fatalf("review metadata = %+v, want restored reviewer metadata", store.review)
	}
	if store.review.ReviewerActivityState != domain.ActivityActive {
		t.Fatalf("review activity state = %q, want active hook state preserved", store.review.ReviewerActivityState)
	}
}

func TestRestoreReviewerClearsExitedActivityForRelaunchedReviewer(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{
			ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode,
			AgentSessionID: "native-1", ReviewerActivityState: domain.ActivityExited,
		},
		runs: []domain.ReviewRun{{
			ID: "run-1", ReviewID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode,
			PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved,
		}},
	}
	launcher := &fakeLauncher{alive: false, handle: "review-mer-1"}
	worker := liveWorker()
	worker.ReviewerHarness = domain.ReviewerClaudeCode
	eng := newEngineForTest(store, fakeSessions{rec: worker, ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	if _, err := eng.RestoreReviewer(context.Background(), "mer-1"); err != nil {
		t.Fatalf("RestoreReviewer: %v", err)
	}
	if store.review.ReviewerHandleID != "review-mer-1" || store.review.ReviewerActivityState != domain.ActivityIdle {
		t.Fatalf("review = handle %q activity %q, want relaunched reviewer idle", store.review.ReviewerHandleID, store.review.ReviewerActivityState)
	}
}

func TestRestoreReviewerKeepsExitedActivityWhenRelaunchFails(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{
			ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode,
			AgentSessionID: "native-1", ReviewerActivityState: domain.ActivityExited,
		},
		runs: []domain.ReviewRun{{ID: "run-1", ReviewID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, Status: domain.ReviewRunComplete}},
	}
	launcher := &fakeLauncher{alive: false, spawnErr: errors.New("resume failed")}
	worker := liveWorker()
	worker.ReviewerHarness = domain.ReviewerClaudeCode
	eng := newEngineForTest(store, fakeSessions{rec: worker, ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	if _, err := eng.RestoreReviewer(context.Background(), "mer-1"); err == nil {
		t.Fatal("RestoreReviewer succeeded, want relaunch failure")
	}
	if store.review.ReviewerActivityState != domain.ActivityExited {
		t.Fatalf("activity = %q, want exited after a failed relaunch", store.review.ReviewerActivityState)
	}
}

func TestRestoreReviewerFailsRunningRunWhenTerminalRestoreErrors(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{
			ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode,
			ReviewerHandleID: "review-mer-1", AgentSessionID: "native-1",
		},
		runs: []domain.ReviewRun{{
			ID: "run-1", ReviewID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode,
			Status: domain.ReviewRunRunning,
		}},
	}
	launcher := &fakeLauncher{alive: false, spawnErr: errors.New("resume failed")}
	worker := liveWorker()
	worker.ReviewerHarness = domain.ReviewerClaudeCode
	eng := newEngineForTest(store, fakeSessions{rec: worker, ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	if _, err := eng.RestoreReviewer(context.Background(), "mer-1"); err == nil || !strings.Contains(err.Error(), "resume failed") {
		t.Fatalf("RestoreReviewer error = %v, want resume failure", err)
	}
	if got := store.runs[0]; got.Status != domain.ReviewRunFailed || !strings.Contains(got.Body, "resume failed") {
		t.Fatalf("run after restore error = %+v", got)
	}
}

func TestRestoreReviewerClaimsNewLaunchBeforeRestoreHooksWithFencedStore(t *testing.T) {
	ctx := context.Background()
	st := newSQLiteReviewStore(t)
	worker := liveWorker()
	worker.ReviewerHarness = domain.ReviewerCodex
	seedReviewWorker(t, st, worker)
	now := time.Now().UTC().Truncate(time.Second)
	if err := st.UpsertReview(ctx, domain.Review{
		ID:                    "rev-1",
		SessionID:             worker.ID,
		ProjectID:             worker.ProjectID,
		Harness:               domain.ReviewerCodex,
		PRURL:                 "https://github.com/o/r/pull/1",
		ReviewerHandleID:      "stale-pane",
		AgentSessionID:        "native-old",
		ReviewerLaunchID:      "launch-old",
		ReviewerActivityState: domain.ActivityIdle,
		CreatedAt:             now,
		UpdatedAt:             now,
	}); err != nil {
		t.Fatalf("upsert existing review: %v", err)
	}
	if err := st.InsertReviewRun(ctx, domain.ReviewRun{
		ID:        "run-1",
		ReviewID:  "rev-1",
		SessionID: worker.ID,
		Harness:   domain.ReviewerCodex,
		PRURL:     "https://github.com/o/r/pull/1",
		TargetSHA: "sha1",
		Status:    domain.ReviewRunComplete,
		Verdict:   domain.VerdictApproved,
		CreatedAt: now,
	}); err != nil {
		t.Fatalf("insert review run: %v", err)
	}
	launcher := &fakeLauncher{
		alive:          false,
		handle:         "review-mer-1",
		agentSessionID: "native-review-2",
		onRestore: func(spec LaunchSpec) {
			updated, err := st.UpdateReviewActivity(ctx, spec.ReviewSessionID, domain.ActivityActive, "native-review-2", spec.LaunchID)
			if err != nil {
				t.Fatalf("restore hook update: %v", err)
			}
			if !updated {
				t.Fatal("restore hook update rejected before restore completed")
			}
		},
	}
	eng := newEngineForTest(st, fakeSessions{rec: worker, ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := eng.RestoreReviewer(ctx, worker.ID)
	if err != nil {
		t.Fatalf("RestoreReviewer: %v", err)
	}
	if !res.Restored {
		t.Fatalf("result = %+v, want restored reviewer", res)
	}
	got, ok, err := st.GetReviewBySessionAndHarness(ctx, worker.ID, domain.ReviewerCodex)
	if err != nil || !ok {
		t.Fatalf("get persisted review: ok=%v err=%v", ok, err)
	}
	if got.ReviewerLaunchID == "launch-old" || got.ReviewerLaunchID == "" {
		t.Fatalf("review launch id = %q, want claimed replacement generation", got.ReviewerLaunchID)
	}
	if got.ReviewerActivityState != domain.ActivityActive || got.AgentSessionID != "native-review-2" || got.ReviewerHandleID != "review-mer-1" {
		t.Fatalf("persisted review = %+v", got)
	}
}

// reapReviewRow is a terminal TUI reviewer with a live pane handle, exactly the
// state fork issue #364 found: the pass is over, the pane keeps running, and
// the process inventory cannot own it because reviewers have no sessions row.
func reapReviewRow() *domain.Review {
	return &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode,
		InterfaceMode: domain.ReviewerInterfaceTUI, ReviewerHandleID: "review-mer-1",
		ReviewerLaunchID: "launch-1", ReviewerActivityState: domain.ActivityIdle}
}

func TestReapCompletedReviewersDestroysIdlePane(t *testing.T) {
	review := reapReviewRow()
	wantHandle := review.ReviewerHandleID
	store := &fakeStore{review: review, runs: []domain.ReviewRun{
		{ID: "run-1", ReviewID: review.ID, SessionID: review.SessionID, Harness: review.Harness,
			Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved},
	}}
	launcher := &fakeLauncher{handle: wantHandle}
	eng := newEngineForTest(store, fakeSessions{}, fakePRs{}, fakeProjects{}, launcher)

	eng.ReapCompletedReviewers(context.Background(), review.SessionID, []domain.ReviewRun{store.runs[0]})

	if !launcher.destroyed || launcher.destroyedHandle != wantHandle {
		t.Fatalf("completed review pane not reaped: destroyed=%v handle=%q", launcher.destroyed, launcher.destroyedHandle)
	}
	if review.ReviewerHandleID != "" {
		t.Fatalf("stored handle not cleared after reap: %+v", review)
	}
	if launcher.cancelled {
		t.Fatalf("reap must stop the pane, not interrupt it: %+v", launcher)
	}
}

// Fork issue #371: the reap runs on the submit request's context, and the
// reviewer CLI exits the moment its POST lands, so the context is canceled by
// the time the pane teardown runs — every reap failed with "context canceled"
// and the pane stayed visible as TERMINAL ENDED. The reap must detach onto a
// live, bounded context so the pane is really removed.
func TestReapCompletedReviewersSurvivesCanceledSubmitContext(t *testing.T) {
	review := reapReviewRow()
	wantHandle := review.ReviewerHandleID
	store := &fakeStore{review: review, runs: []domain.ReviewRun{
		{ID: "run-1", ReviewID: review.ID, SessionID: review.SessionID, Harness: review.Harness,
			Status: domain.ReviewRunComplete, Verdict: domain.VerdictChangesRequested},
	}}
	launcher := &fakeLauncher{handle: wantHandle}
	eng := newEngineForTest(store, fakeSessions{}, fakePRs{}, fakeProjects{}, launcher)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	eng.ReapCompletedReviewers(ctx, review.SessionID, []domain.ReviewRun{store.runs[0]})

	if !launcher.destroyed || launcher.destroyedHandle != wantHandle {
		t.Fatalf("pane not reaped on a canceled submit context: destroyed=%v handle=%q", launcher.destroyed, launcher.destroyedHandle)
	}
	if launcher.destroyCtxErr != nil {
		t.Fatalf("Destroy ran on context %v, want a live context", launcher.destroyCtxErr)
	}
	if review.ReviewerHandleID != "" {
		t.Fatalf("stored handle not cleared after reap: %+v", review)
	}
}

func TestReapCompletedReviewersKeepsPaneWhileRunsRunning(t *testing.T) {
	review := reapReviewRow()
	store := &fakeStore{review: review, runs: []domain.ReviewRun{
		{ID: "run-1", ReviewID: review.ID, SessionID: review.SessionID, Harness: review.Harness,
			Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved},
		// A second pass of the same review is still in flight: the pane serves it.
		{ID: "run-2", ReviewID: review.ID, SessionID: review.SessionID, Harness: review.Harness,
			Status: domain.ReviewRunRunning, PRURL: "https://github.com/o/r/pull/2", TargetSHA: "sha2"},
	}}
	launcher := &fakeLauncher{handle: review.ReviewerHandleID}
	eng := newEngineForTest(store, fakeSessions{}, fakePRs{}, fakeProjects{}, launcher)

	eng.ReapCompletedReviewers(context.Background(), review.SessionID, []domain.ReviewRun{store.runs[0]})

	if launcher.destroyed {
		t.Fatalf("pane with a running pass was reaped: %+v", launcher)
	}
	if review.ReviewerHandleID == "" {
		t.Fatal("stored handle cleared while a pass is still running")
	}
}

func TestReapCompletedReviewersSkipsChatAndLegacyBlockingRuns(t *testing.T) {
	t.Run("chat reviewer has no pane", func(t *testing.T) {
		review := reapReviewRow()
		review.InterfaceMode = domain.ReviewerInterfaceChat
		review.ReviewerHandleID = "review-chat:rev-1"
		store := &fakeStore{review: review}
		launcher := &fakeLauncher{}
		eng := newEngineForTest(store, fakeSessions{}, fakePRs{}, fakeProjects{}, launcher)

		eng.ReapCompletedReviewers(context.Background(), review.SessionID, []domain.ReviewRun{
			{ID: "run-1", ReviewID: review.ID, SessionID: review.SessionID, Harness: review.Harness, Status: domain.ReviewRunComplete},
		})
		if launcher.destroyed {
			t.Fatalf("chat reviewer pane destroyed: %+v", launcher)
		}
	})
	t.Run("legacy run without ids blocks the reap", func(t *testing.T) {
		review := reapReviewRow()
		store := &fakeStore{review: review, runs: []domain.ReviewRun{
			// A pre-per-harness row: no review id, no harness — it belongs to
			// whichever reviewer is current, so it blocks.
			{ID: "legacy", SessionID: review.SessionID, Status: domain.ReviewRunRunning},
		}}
		launcher := &fakeLauncher{handle: review.ReviewerHandleID}
		eng := newEngineForTest(store, fakeSessions{}, fakePRs{}, fakeProjects{}, launcher)

		eng.ReapCompletedReviewers(context.Background(), review.SessionID, []domain.ReviewRun{
			{ID: "run-1", ReviewID: review.ID, SessionID: review.SessionID, Harness: review.Harness, Status: domain.ReviewRunComplete},
		})
		if launcher.destroyed {
			t.Fatalf("pane reaped while a legacy run is still running: %+v", launcher)
		}
	})
	t.Run("archived and handle-less rows stay untouched", func(t *testing.T) {
		archived := reapReviewRow()
		archived.IsArchived = true
		handleless := reapReviewRow()
		handleless.ID = "rev-2"
		handleless.Harness = domain.ReviewerCodex
		handleless.ReviewerHandleID = ""
		store := &fakeStore{reviews: map[domain.ReviewerHarness]domain.Review{
			archived.Harness: *archived, handleless.Harness: *handleless,
		}}
		launcher := &fakeLauncher{}
		eng := newEngineForTest(store, fakeSessions{}, fakePRs{}, fakeProjects{}, launcher)

		eng.ReapCompletedReviewers(context.Background(), "mer-1", []domain.ReviewRun{
			{ID: "run-1", ReviewID: archived.ID, SessionID: "mer-1", Harness: archived.Harness, Status: domain.ReviewRunComplete},
			{ID: "run-2", ReviewID: handleless.ID, SessionID: "mer-1", Harness: handleless.Harness, Status: domain.ReviewRunComplete},
		})
		if launcher.destroyed {
			t.Fatalf("archived or handle-less reviewer destroyed: %+v", launcher)
		}
	})
}

func TestCancelInterruptsReviewerAndCancelsRunningRuns(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex, ReviewerHandleID: "review-mer-1"},
		runs: []domain.ReviewRun{
			{ID: "run-1", ReviewID: "rev-1", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: domain.ReviewRunRunning},
			{ID: "run-2", ReviewID: "rev-1", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/2", TargetSHA: "sha2", Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved},
		},
	}
	launcher := &fakeLauncher{}
	prs := fakePRs{prs: []domain.PullRequest{
		{URL: "https://github.com/o/r/pull/1", Number: 1, HeadSHA: "sha1"},
		{URL: "https://github.com/o/r/pull/2", Number: 2, HeadSHA: "sha2"},
	}}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prs, fakeProjects{}, launcher)

	res, err := eng.Cancel(context.Background(), "mer-1")
	if err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if !launcher.cancelled || launcher.cancelledHandle != "review-mer-1" {
		t.Fatalf("launcher cancel = %v handle=%q", launcher.cancelled, launcher.cancelledHandle)
	}
	if launcher.cancelledHarness != domain.ReviewerCodex {
		t.Fatalf("cancel harness = %q, want codex", launcher.cancelledHarness)
	}
	if len(res.CancelledRuns) != 1 || res.CancelledRuns[0].ID != "run-1" {
		t.Fatalf("cancelled runs = %+v", res.CancelledRuns)
	}
	if store.runs[0].Status != domain.ReviewRunCancelled || !strings.Contains(store.runs[0].Body, "cancelled") {
		t.Fatalf("run not marked cancelled: %+v", store.runs[0])
	}
	if store.runs[1].Status != domain.ReviewRunComplete {
		t.Fatalf("non-running run was changed: %+v", store.runs[1])
	}
	if store.listAllReviewRunHits != 1 {
		t.Fatalf("full review run list calls = %d, want 1 for final plan refresh only", store.listAllReviewRunHits)
	}
	if res.Reviews[0].Status == ReviewStateRunning {
		t.Fatalf("review state still running: %+v", res.Reviews[0])
	}
}

func TestCancelReportsOnlyPersistedUserCancellations(t *testing.T) {
	ctx := context.Background()
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex, ReviewerHandleID: "review-mer-1"},
		runs: []domain.ReviewRun{
			{ID: "submitted", ReviewID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex, PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: domain.ReviewRunRunning},
			{ID: "pending", ReviewID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex, PRURL: "https://github.com/o/r/pull/2", TargetSHA: "sha2", Status: domain.ReviewRunRunning},
		},
	}
	// The verdict wins the race after Cancel lists running passes but before
	// the guarded store update. Only the sibling can still be cancelled.
	launcher := &fakeLauncher{onCancel: func() {
		ok, err := store.UpdateReviewRunResult(ctx, "submitted", domain.ReviewRunComplete, domain.VerdictApproved, "approved", "", "123", false)
		if err != nil || !ok {
			t.Fatalf("submit during cancel: updated=%v err=%v", ok, err)
		}
	}}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)
	res, err := eng.Cancel(ctx, "mer-1")
	if err != nil {
		t.Fatal(err)
	}
	if got := store.runs[0]; got.Status != domain.ReviewRunComplete || got.Verdict != domain.VerdictApproved || got.GithubReviewID != "123" {
		t.Fatalf("lost submitted review: %+v", got)
	}
	if got := res.CancelledRuns; len(got) != 1 || got[0].ID != "pending" || got[0].Body != "cancelled by user" {
		t.Fatalf("reported cancellations = %+v, want pending only", got)
	}
}

func TestSendMessageToReviewerHandleDeliversToLivePane(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex,
			ReviewerHandleID: "ptyhost-v1:review-mer-1", ReviewerLaunchID: "launch-1",
			InterfaceMode: domain.ReviewerInterfaceTUI, ReviewerActivityState: domain.ActivityActive},
	}
	launcher := &fakeLauncher{alive: true}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, fakePRs{}, fakeProjects{}, launcher)

	// The bare handle a worker types (`ao send --session review-mer-1`) must
	// match the stored, host-prefixed pane handle.
	if err := eng.SendMessageToReviewerHandle(context.Background(), "review-mer-1", "Continue the review"); err != nil {
		t.Fatalf("SendMessageToReviewerHandle: %v", err)
	}
	if launcher.messagedHandle != "ptyhost-v1:review-mer-1" {
		t.Fatalf("messaged handle = %q, want the stored pane handle", launcher.messagedHandle)
	}
	if len(launcher.messages) != 1 || launcher.messages[0] != "Continue the review" {
		t.Fatalf("messages = %v", launcher.messages)
	}
	if !launcher.aliveChecked {
		t.Fatalf("pane liveness was not probed before delivery")
	}

	// The exact handle from `ao review ls --json` resolves to the same pane.
	if err := eng.SendMessageToReviewerHandle(context.Background(), "ptyhost-v1:review-mer-1", "again"); err != nil {
		t.Fatalf("prefixed handle: %v", err)
	}
	if len(launcher.messages) != 2 {
		t.Fatalf("messages = %v", launcher.messages)
	}
}

func TestSendMessageToReviewerHandleRefusesUndeliverableTargets(t *testing.T) {
	tuiRow := func() *domain.Review {
		return &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex,
			ReviewerHandleID: "review-mer-1", ReviewerLaunchID: "launch-1", InterfaceMode: domain.ReviewerInterfaceTUI}
	}
	cases := []struct {
		name     string
		store    *fakeStore
		launcher *fakeLauncher
		ref      string
		message  string
		wantErr  error
	}{
		{
			name: "unknown handle", store: &fakeStore{}, launcher: &fakeLauncher{},
			ref: "review-nobody", message: "hi", wantErr: ErrNotFound,
		},
		{
			name: "dead pane", store: &fakeStore{review: tuiRow()}, launcher: &fakeLauncher{},
			ref: "review-mer-1", message: "hi", wantErr: ErrNotFound,
		},
		{
			name: "chat reviewer pane is not addressable", store: &fakeStore{review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex,
				ReviewerHandleID: "review-chat:rev-1", InterfaceMode: domain.ReviewerInterfaceChat}},
			launcher: &fakeLauncher{},
			ref:      "review-chat:rev-1", message: "hi", wantErr: ErrInvalid,
		},
		{
			name: "archived reviewer", store: &fakeStore{review: func() *domain.Review {
				row := tuiRow()
				row.IsArchived = true
				return row
			}()}, launcher: &fakeLauncher{alive: true},
			ref: "review-mer-1", message: "hi", wantErr: ErrNotFound,
		},
		{
			name: "not a reviewer handle", store: &fakeStore{review: tuiRow()}, launcher: &fakeLauncher{alive: true},
			ref: "mer-1", message: "hi", wantErr: ErrInvalid,
		},
		{
			name: "empty message", store: &fakeStore{review: tuiRow()}, launcher: &fakeLauncher{alive: true},
			ref: "review-mer-1", message: "   ", wantErr: ErrInvalid,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng := newEngineForTest(tc.store, fakeSessions{rec: liveWorker(), ok: true}, fakePRs{}, fakeProjects{}, tc.launcher)
			err := eng.SendMessageToReviewerHandle(context.Background(), tc.ref, tc.message)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if tc.ref == "review-mer-1" && tc.message != "   " && len(tc.launcher.messages) != 0 {
				t.Fatalf("refused target still received a message: %v", tc.launcher.messages)
			}
		})
	}
}

// A failed liveness probe is unknown, not proof of death: delivery is still
// attempted so the runtime's own error answers what happened.
func TestSendMessageToReviewerHandleDeliversWhenProbeFails(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex,
			ReviewerHandleID: "review-mer-1", ReviewerLaunchID: "launch-1", InterfaceMode: domain.ReviewerInterfaceTUI},
	}
	launcher := &fakeLauncher{aliveErr: errors.New("probe unavailable")}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, fakePRs{}, fakeProjects{}, launcher)

	if err := eng.SendMessageToReviewerHandle(context.Background(), "review-mer-1", "hi"); err != nil {
		t.Fatalf("SendMessageToReviewerHandle: %v", err)
	}
	if len(launcher.messages) != 1 {
		t.Fatalf("probe failure blocked delivery: messages = %v", launcher.messages)
	}
}

// A harness switch with a pass still running leaves the old harness row
// holding the (worker-derived) handle while Spawn recreates the pane under the
// new row with a fresh launch id. The stale row must not win the scan: the
// delivery goes to the first candidate whose pane probes alive.
func TestSendMessageToReviewerHandleSkipsStaleRowSharingTheHandle(t *testing.T) {
	store := &fakeStore{
		liveHandles: []domain.ReviewerHandle{
			{ReviewID: "rev-old", SessionID: "mer-1", Harness: domain.ReviewerCodex, HandleID: "review-mer-1"},
			{ReviewID: "rev-new", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, HandleID: "review-mer-1"},
		},
		reviews: map[domain.ReviewerHarness]domain.Review{
			domain.ReviewerCodex:      {ID: "rev-old", SessionID: "mer-1", Harness: domain.ReviewerCodex, ReviewerHandleID: "review-mer-1", ReviewerLaunchID: "launch-old", InterfaceMode: domain.ReviewerInterfaceTUI},
			domain.ReviewerClaudeCode: {ID: "rev-new", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, ReviewerHandleID: "review-mer-1", ReviewerLaunchID: "launch-new", InterfaceMode: domain.ReviewerInterfaceTUI},
		},
	}
	launcher := &fakeLauncher{aliveLaunchIDs: map[string]bool{"launch-new": true}}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, fakePRs{}, fakeProjects{}, launcher)

	if err := eng.SendMessageToReviewerHandle(context.Background(), "review-mer-1", "Continue the review"); err != nil {
		t.Fatalf("SendMessageToReviewerHandle: %v", err)
	}
	if strings.Join(launcher.aliveProbes, ",") != "launch-old,launch-new" {
		t.Fatalf("probes = %v, want the stale row probed first, then the live one", launcher.aliveProbes)
	}
	if len(launcher.messages) != 1 || launcher.messages[0] != "Continue the review" {
		t.Fatalf("messages = %v", launcher.messages)
	}
}

// When every candidate sharing the handle probes dead, the not-running error
// is what the user sees — not a false success or a different miss.
func TestSendMessageToReviewerHandleAllCandidatesDead(t *testing.T) {
	store := &fakeStore{
		liveHandles: []domain.ReviewerHandle{
			{ReviewID: "rev-old", SessionID: "mer-1", Harness: domain.ReviewerCodex, HandleID: "review-mer-1"},
			{ReviewID: "rev-new", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, HandleID: "review-mer-1"},
		},
		reviews: map[domain.ReviewerHarness]domain.Review{
			domain.ReviewerCodex:      {ID: "rev-old", SessionID: "mer-1", Harness: domain.ReviewerCodex, ReviewerHandleID: "review-mer-1", ReviewerLaunchID: "launch-old", InterfaceMode: domain.ReviewerInterfaceTUI},
			domain.ReviewerClaudeCode: {ID: "rev-new", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, ReviewerHandleID: "review-mer-1", ReviewerLaunchID: "launch-new", InterfaceMode: domain.ReviewerInterfaceTUI},
		},
	}
	launcher := &fakeLauncher{}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, fakePRs{}, fakeProjects{}, launcher)

	err := eng.SendMessageToReviewerHandle(context.Background(), "review-mer-1", "hi")
	if !errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "is not running") {
		t.Fatalf("err = %v, want not-found not-running", err)
	}
	if len(launcher.messages) != 0 {
		t.Fatalf("messages = %v", launcher.messages)
	}
}

func TestCancelTargetsRunningReviewerHarness(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex, ReviewerHandleID: "codex-pane"},
		reviews: map[domain.ReviewerHarness]domain.Review{
			domain.ReviewerCodex:      {ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex, ReviewerHandleID: "codex-pane"},
			domain.ReviewerOpenCodeV2: {ID: "rev-open", SessionID: "mer-1", Harness: domain.ReviewerOpenCodeV2, ReviewerHandleID: "opencode-pane"},
		},
		runs: []domain.ReviewRun{
			{ID: "run-open", ReviewID: "rev-open", SessionID: "mer-1", Harness: domain.ReviewerOpenCodeV2, PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: domain.ReviewRunRunning},
			{ID: "run-codex", ReviewID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex, PRURL: "https://github.com/o/r/pull/2", TargetSHA: "sha2", Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved},
		},
	}
	worker := liveWorker()
	worker.ReviewerHarness = domain.ReviewerCodex
	launcher := &fakeLauncher{}
	eng := newEngineForTest(store, fakeSessions{rec: worker, ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := eng.Cancel(context.Background(), "mer-1")
	if err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if launcher.cancelledHandle != "opencode-pane" || launcher.cancelledHarness != domain.ReviewerOpenCodeV2 {
		t.Fatalf("cancelled handle=%q harness=%q, want opencode pane", launcher.cancelledHandle, launcher.cancelledHarness)
	}
	if len(res.CancelledRuns) != 1 || res.CancelledRuns[0].ID != "run-open" {
		t.Fatalf("cancelled runs = %+v", res.CancelledRuns)
	}
	if store.runs[0].Status != domain.ReviewRunCancelled {
		t.Fatalf("opencode run not cancelled: %+v", store.runs[0])
	}
	if store.runs[1].Status != domain.ReviewRunComplete {
		t.Fatalf("codex run was changed: %+v", store.runs[1])
	}
}

func TestCancelDoesNotInterruptIdleReviewer(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex, ReviewerHandleID: "review-mer-1"},
		runs: []domain.ReviewRun{{
			ID: "run-1", ReviewID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex,
			PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved,
		}},
	}
	launcher := &fakeLauncher{}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := eng.Cancel(context.Background(), "mer-1")
	if err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if launcher.cancelled {
		t.Fatalf("idle reviewer should not be interrupted: %+v", launcher)
	}
	if len(res.CancelledRuns) != 0 {
		t.Fatalf("cancelled runs = %+v, want none", res.CancelledRuns)
	}
	if res.ReviewerHandleID != "review-mer-1" {
		t.Fatalf("reviewer handle = %q, want review-mer-1", res.ReviewerHandleID)
	}
}

func TestCancelMarksRunsCancelledWhenReviewerHandleIsGone(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex, ReviewerHandleID: "review-mer-1"},
		runs: []domain.ReviewRun{{
			ID: "run-1", ReviewID: "rev-1", SessionID: "mer-1",
			PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: domain.ReviewRunRunning,
		}},
	}
	launcher := &fakeLauncher{cancelErr: errors.New("runtime: session not found")}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := eng.Cancel(context.Background(), "mer-1")
	if err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if !launcher.cancelled {
		t.Fatal("expected launcher cancellation to be attempted")
	}
	if got := store.runs[0]; got.Status != domain.ReviewRunCancelled {
		t.Fatalf("run not marked cancelled after stale handle: %+v", got)
	}
	if len(res.CancelledRuns) != 1 || res.CancelledRuns[0].ID != "run-1" {
		t.Fatalf("cancelled runs = %+v", res.CancelledRuns)
	}
}

func TestCancelKeepsRunsRunningWhenReviewerCancelFailsAndHandleIsAlive(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex, ReviewerHandleID: "review-mer-1"},
		runs: []domain.ReviewRun{{
			ID: "run-1", ReviewID: "rev-1", SessionID: "mer-1",
			PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: domain.ReviewRunRunning,
		}},
	}
	launcher := &fakeLauncher{alive: true, cancelErr: errors.New("interrupt failed")}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	if _, err := eng.Cancel(context.Background(), "mer-1"); err == nil {
		t.Fatal("Cancel err = nil, want interrupt failure")
	}
	if got := store.runs[0]; got.Status != domain.ReviewRunRunning {
		t.Fatalf("run should remain running when reviewer is still alive: %+v", got)
	}
}

func TestRestoreReviewerUsesSelectedHarnessSessionAndKillsOtherActivePane(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex, ReviewerHandleID: "codex-pane", AgentSessionID: "codex-native"},
		reviews: map[domain.ReviewerHarness]domain.Review{
			domain.ReviewerCodex:      {ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex, ReviewerHandleID: "codex-pane", AgentSessionID: "codex-native"},
			domain.ReviewerOpenCodeV2: {ID: "rev-open", SessionID: "mer-1", ProjectID: "mer", Harness: domain.ReviewerOpenCodeV2, AgentSessionID: "opencode-native"},
		},
		runs: []domain.ReviewRun{
			{ID: "codex-run", ReviewID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex, PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved},
			{ID: "opencode-run", ReviewID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerOpenCodeV2, PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved},
		},
	}
	worker := liveWorker()
	worker.ReviewerHarness = domain.ReviewerOpenCodeV2
	launcher := &fakeLauncher{alive: true, handle: "opencode-pane", agentSessionID: "opencode-native"}
	eng := newEngineForTest(store, fakeSessions{rec: worker, ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := eng.RestoreReviewer(context.Background(), "mer-1")
	if err != nil {
		t.Fatalf("RestoreReviewer: %v", err)
	}
	if !res.Restored || res.ReviewerHandleID != "opencode-pane" || !launcher.restored {
		t.Fatalf("expected opencode reviewer restore: res=%+v launcher=%+v", res, launcher)
	}
	if !launcher.destroyed || launcher.destroyedHandle != "codex-pane" {
		t.Fatalf("expected active codex pane to be destroyed: %+v", launcher)
	}
	if launcher.gotSpec.Harness != domain.ReviewerOpenCodeV2 || launcher.gotSpec.AgentSessionID != "opencode-native" {
		t.Fatalf("restore spec = %+v", launcher.gotSpec)
	}
	if len(launcher.gotSpec.PreviousRuns) != 1 || launcher.gotSpec.PreviousRuns[0].ID != "opencode-run" {
		t.Fatalf("previous runs = %+v, want only opencode history", launcher.gotSpec.PreviousRuns)
	}
	if store.review.Harness != domain.ReviewerOpenCodeV2 || store.review.ReviewerHandleID != "opencode-pane" || store.review.AgentSessionID != "opencode-native" {
		t.Fatalf("active review row = %+v, want restored opencode", store.review)
	}
}

func TestSwitchReviewerRestartsLivePaneWhenOnlyConfigChanges(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex, ReviewerHandleID: "codex-pane", AgentSessionID: "codex-native"},
		reviews: map[domain.ReviewerHarness]domain.Review{
			domain.ReviewerCodex: {ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex, ReviewerHandleID: "codex-pane", AgentSessionID: "codex-native"},
		},
		runs: []domain.ReviewRun{{ID: "codex-run", ReviewID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex, PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved}},
	}
	worker := liveWorker()
	worker.ReviewerHarness = domain.ReviewerCodex
	worker.ReviewerConfig = domain.AgentConfig{Model: "gpt-old"}
	launcher := &fakeLauncher{alive: true, handle: "codex-pane-2"}
	eng := newEngineForTest(store, fakeSessions{rec: worker, ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := eng.SwitchReviewer(context.Background(), "mer-1", domain.ReviewerCodex, domain.AgentConfig{Model: "gpt-new"})
	if err != nil {
		t.Fatalf("SwitchReviewer: %v", err)
	}
	if !launcher.destroyed || launcher.destroyedHandle != "codex-pane" {
		t.Fatalf("expected active pane destroyed: %+v", launcher)
	}
	if !launcher.restored || launcher.gotSpec.AgentConfig.Model != "gpt-new" || launcher.gotSpec.AgentSessionID != "" {
		t.Fatalf("restore spec = %+v, want restarted with new config and no native session", launcher.gotSpec)
	}
	if len(store.agentSessionUpdates) != 1 || store.agentSessionUpdates[0].agentSessionID != "" {
		t.Fatalf("agent session updates = %+v, want cleared native session", store.agentSessionUpdates)
	}
	if res.ReviewerHandleID != "codex-pane-2" || res.ReviewerHarness != domain.ReviewerCodex {
		t.Fatalf("result = %+v", res)
	}
}

func TestSwitchReviewerKeepsDefaultReviewerInheritanceWhenSavingConfig(t *testing.T) {
	store := &fakeStore{}
	worker := liveWorker()
	launcher := &fakeLauncher{handle: "review-mer-2"}
	projects := fakeProjects{cfg: domain.ProjectConfig{Reviewers: []domain.ReviewerConfig{{
		Harness: domain.ReviewerClaudeCode,
	}}}}
	eng := newEngineForTest(store, fakeSessions{rec: worker, ok: true}, prAt("sha1"), projects, launcher)

	res, err := eng.SwitchReviewer(context.Background(), "mer-1", "", domain.AgentConfig{Model: "claude-3.7"})
	if err != nil {
		t.Fatalf("SwitchReviewer: %v", err)
	}
	if len(store.reviewerConfigUpdates) != 1 {
		t.Fatalf("reviewer config updates = %+v, want one", store.reviewerConfigUpdates)
	}
	if got := store.reviewerConfigUpdates[0]; got.harness != "" || got.config.Model != "claude-3.7" {
		t.Fatalf("persisted reviewer config = %+v, want default reviewer + model", got)
	}
	if res.ReviewerHarness != domain.ReviewerClaudeCode {
		t.Fatalf("result reviewer harness = %q, want claude-code", res.ReviewerHarness)
	}
	worker.ReviewerHarness = store.reviewerConfigUpdates[0].harness
	worker.ReviewerConfig = store.reviewerConfigUpdates[0].config
	eng.projects = fakeProjects{cfg: domain.ProjectConfig{Reviewers: []domain.ReviewerConfig{{
		Harness: domain.ReviewerOpenCodeV2,
	}}}}
	selected, selectedConfig, _, err := eng.reviewerSelection(context.Background(), worker)
	if err != nil {
		t.Fatalf("reviewerSelection after project change: %v", err)
	}
	if selected != domain.ReviewerOpenCodeV2 || selectedConfig.Model != "claude-3.7" {
		t.Fatalf("selection after project reviewer change = (%q, %+v), want inherited opencode config", selected, selectedConfig)
	}
}

func TestTerminateReviewerDestroysPaneAndCancelsRunningRuns(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex, ReviewerHandleID: "review-mer-1"},
		runs: []domain.ReviewRun{{
			ID: "run-1", ReviewID: "rev-1", SessionID: "mer-1",
			Status: domain.ReviewRunRunning, Verdict: domain.VerdictNone,
		}},
	}
	launcher := &fakeLauncher{}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := eng.TerminateReviewer(context.Background(), "mer-1", "cancelled by worker termination")
	if err != nil {
		t.Fatalf("TerminateReviewer: %v", err)
	}
	if !launcher.destroyed || launcher.destroyedHandle != "review-mer-1" {
		t.Fatalf("launcher destroy = %v handle=%q", launcher.destroyed, launcher.destroyedHandle)
	}
	if launcher.cancelled {
		t.Fatal("TerminateReviewer must hard-destroy, not adapter-cancel")
	}
	if res.ReviewerHandleID != "review-mer-1" || len(res.CancelledRuns) != 1 {
		t.Fatalf("terminate result = %+v", res)
	}
	if store.runs[0].Status != domain.ReviewRunCancelled || store.runs[0].Body != "cancelled by worker termination" {
		t.Fatalf("run after terminate = %+v", store.runs[0])
	}
	if store.review.ReviewerHandleID != "" {
		t.Fatalf("reviewer handle after terminate = %q, want cleared", store.review.ReviewerHandleID)
	}
	list, err := eng.List(context.Background(), "mer-1")
	if err != nil {
		t.Fatalf("List after terminate: %v", err)
	}
	if list.ReviewerHandleID != "" {
		t.Fatalf("list reviewer handle after terminate = %q, want empty", list.ReviewerHandleID)
	}
}

func TestTerminateReviewerWaitsForInFlightTriggerSpawn(t *testing.T) {
	spawnStarted := make(chan struct{})
	unblockSpawn := make(chan struct{})
	destroyCalled := make(chan string, 1)
	store := &fakeStore{}
	launcher := &fakeLauncher{
		handle:        "review-mer-1",
		spawnStarted:  spawnStarted,
		unblockSpawn:  unblockSpawn,
		destroyCalled: destroyCalled,
	}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	triggerDone := make(chan error, 1)
	go func() {
		_, err := trigger(context.Background(), eng, "mer-1", domain.ReviewerCodex, domain.AgentConfig{})
		triggerDone <- err
	}()
	<-spawnStarted

	terminateDone := make(chan error, 1)
	go func() {
		_, err := eng.TerminateReviewer(context.Background(), "mer-1", "cancelled by worker termination")
		terminateDone <- err
	}()

	select {
	case handleID := <-destroyCalled:
		t.Fatalf("TerminateReviewer destroyed %q before trigger spawn completed", handleID)
	case <-time.After(25 * time.Millisecond):
	}
	close(unblockSpawn)
	if err := <-triggerDone; err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if err := <-terminateDone; err != nil {
		t.Fatalf("TerminateReviewer: %v", err)
	}
	if handleID := <-destroyCalled; handleID != "review-mer-1" {
		t.Fatalf("destroyed handle = %q, want review-mer-1", handleID)
	}
	if store.review == nil || store.review.ReviewerHandleID != "" {
		t.Fatalf("review row after terminate = %+v, want cleared handle", store.review)
	}
	if len(store.runs) != 1 || store.runs[0].Status != domain.ReviewRunCancelled {
		t.Fatalf("runs after terminate = %+v, want cancelled trigger run", store.runs)
	}
}

func TestTerminateReviewerCancelsRunningRunsWithoutReviewerHandle(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex},
		runs: []domain.ReviewRun{{
			ID: "run-1", ReviewID: "rev-1", SessionID: "mer-1",
			Status: domain.ReviewRunRunning, Verdict: domain.VerdictNone,
		}},
	}
	launcher := &fakeLauncher{}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := eng.TerminateReviewer(context.Background(), "mer-1", "")
	if err != nil {
		t.Fatalf("TerminateReviewer: %v", err)
	}
	// The review row exists but its handle was cleared (teardown on terminal
	// state). The pane is addressed by its stable per-worker id, so kill must
	// still reach it (#6064).
	if !launcher.destroyed {
		t.Fatal("destroy should run against the deterministic reviewer handle")
	}
	if launcher.destroyedHandle != "review-mer-1" {
		t.Fatalf("destroyed handle = %q, want review-mer-1", launcher.destroyedHandle)
	}
	if res.ReviewerHandleID != "review-mer-1" {
		t.Fatalf("result handle = %q, want review-mer-1", res.ReviewerHandleID)
	}
	if len(res.CancelledRuns) != 1 {
		t.Fatalf("cancelled runs = %d, want 1", len(res.CancelledRuns))
	}
	if store.runs[0].Status != domain.ReviewRunCancelled || store.runs[0].Body != "cancelled by worker session lifecycle" {
		t.Fatalf("run after terminate = %+v", store.runs[0])
	}
}

func TestTerminateReviewerNoopsWhenNoReviewHistory(t *testing.T) {
	store := &fakeStore{}
	launcher := &fakeLauncher{}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	if _, err := eng.TerminateReviewer(context.Background(), "mer-1", ""); err != nil {
		t.Fatalf("TerminateReviewer: %v", err)
	}
	if launcher.destroyed {
		t.Fatal("destroy should not run without a reviewer handle")
	}
}

func TestListReportsAliveDeterministicHandleWhenDBHandleCleared(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex},
	}
	launcher := &fakeLauncher{alive: true}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := eng.List(context.Background(), "mer-1")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if !launcher.aliveChecked {
		t.Fatal("List should probe the deterministic reviewer pane")
	}
	if res.ReviewerHandleID != "review-mer-1" {
		t.Fatalf("handle = %q, want review-mer-1", res.ReviewerHandleID)
	}
}

func TestListKeepsEmptyHandleWhenDeterministicPaneIsDead(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex},
	}
	launcher := &fakeLauncher{}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := eng.List(context.Background(), "mer-1")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if res.ReviewerHandleID != "" {
		t.Fatalf("handle = %q, want empty for a dead pane", res.ReviewerHandleID)
	}
}

func TestListDoesNotProbeDeterministicPaneForChatReviewer(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{
			ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex,
			InterfaceMode: domain.ReviewerInterfaceChat,
		},
	}
	launcher := &fakeLauncher{alive: true}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := eng.List(context.Background(), "mer-1")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if launcher.aliveChecked {
		t.Fatal("chat-mode rows must not probe the deterministic terminal pane")
	}
	if res.ReviewerHandleID != "" {
		t.Fatalf("handle = %q, want empty for chat mode", res.ReviewerHandleID)
	}
}

func TestTriggerConcurrentSameWorkerSpawnsOnce(t *testing.T) {
	store := &fakeStore{}
	launcher := &fakeLauncher{handle: "review-mer-1"}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	const n = 8
	var wg sync.WaitGroup
	results := make([]TriggerResult, n)
	errs := make([]error, n)
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = trigger(context.Background(), eng, "mer-1", "", domain.AgentConfig{})
		}(i)
	}
	wg.Wait()

	created := 0
	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Fatalf("Trigger[%d]: %v", i, errs[i])
		}
		if results[i].Created {
			created++
		}
	}
	if created != 1 {
		t.Errorf("Created=true count = %d, want exactly 1", created)
	}
	if launcher.spawnCount != 1 {
		t.Errorf("reviewer spawn count = %d, want 1", launcher.spawnCount)
	}
	if len(store.runs) != 1 {
		t.Errorf("recorded review runs = %d, want 1", len(store.runs))
	} else if !store.runs[0].AutoInjectReview {
		t.Error("review run did not snapshot the enabled session injection policy")
	}
}

func TestTriggerSnapshotsDisabledInjectionPolicy(t *testing.T) {
	store := &fakeStore{}
	worker := liveWorker()
	worker.AutoInjectReview = false
	eng := newEngineForTest(store, fakeSessions{rec: worker, ok: true}, prAt("sha1"), fakeProjects{}, &fakeLauncher{handle: "review-mer-1"})

	result, err := trigger(context.Background(), eng, worker.ID, "", domain.AgentConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if result.Run.AutoInjectReview || len(store.runs) != 1 || store.runs[0].AutoInjectReview {
		t.Fatalf("review run injection snapshot = result:%v stored:%+v, want disabled", result.Run.AutoInjectReview, store.runs)
	}
}

func TestTriggerFallsBackToExistingRunOnUniqueConflict(t *testing.T) {
	// The idempotency check passes (no run yet), but the insert loses to a
	// concurrent writer the unique index already accepted.
	store := &fakeStore{insertErr: domain.ErrDuplicateReviewRun}
	launcher := &fakeLauncher{handle: "review-mer-1"}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := trigger(context.Background(), eng, "mer-1", "", domain.AgentConfig{})
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if res.Created {
		t.Fatalf("expected Created=false on unique conflict: %+v", res)
	}
	if res.Run.TargetSHA != "sha1" || !strings.HasPrefix(res.Run.ID, "winner-") {
		t.Fatalf("expected the recorded winner run, got %+v", res.Run)
	}
	if launcher.spawnCount != 0 {
		t.Fatalf("reviewer should not launch after unique conflict: %+v", launcher)
	}
}

func TestTriggerDuplicateFallbackUsesRequestedHarness(t *testing.T) {
	store := &fakeStore{
		insertErr:              domain.ErrDuplicateReviewRun,
		insertErrWinnerAtFront: true,
		runs: []domain.ReviewRun{{
			ID: "other-harness-run", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1",
			Harness: domain.ReviewerClaudeCode,
			Status:  domain.ReviewRunComplete, Verdict: domain.VerdictApproved,
		}},
	}
	launcher := &fakeLauncher{handle: "review-mer-1"}
	// Second opinions are opt-in per project; this project raised the cap.
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{cfg: domain.ProjectConfig{MaxReviewersPerHead: 2}}, launcher)

	res, err := trigger(context.Background(), eng, "mer-1", domain.ReviewerCodex, domain.AgentConfig{})
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if res.Created {
		t.Fatalf("expected Created=false on unique conflict: %+v", res)
	}
	if res.Run.Harness != domain.ReviewerCodex || !strings.HasPrefix(res.Run.ID, "winner-") {
		t.Fatalf("expected duplicate fallback to return the codex winner, got %+v", res.Run)
	}
	if launcher.spawnCount != 0 {
		t.Fatalf("reviewer should not launch after unique conflict: %+v", launcher)
	}
}

func TestTriggerIsIdempotentForSameCommit(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, ReviewerHandleID: "review-mer-1", AgentSessionID: "native-reviewer-1"},
		runs: []domain.ReviewRun{{
			ID: "run-1", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1",
			Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved,
		}},
	}
	launcher := &fakeLauncher{alive: true, handle: "review-mer-1"}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := trigger(context.Background(), eng, "mer-1", "", domain.AgentConfig{})
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if res.Created || res.Run.ID != "run-1" || res.ReviewerHandleID != "review-mer-1" {
		t.Fatalf("expected reuse of existing run: %+v", res)
	}
	if launcher.spawned || launcher.notified {
		t.Fatalf("should not launch for an already-reviewed commit: %+v", launcher)
	}
	if len(store.runs) != 1 {
		t.Fatalf("should not insert another run: %+v", store.runs)
	}
}

// Choosing a different reviewer is a request for a second opinion on this
// exact commit. Second opinions are opt-in per project: this project raised
// maxReviewersPerHead above the default of one reviewer per head. Before this,
// an approved commit was skipped before the harness was even consulted, so the
// picker looked broken precisely when a user would reach for it: pick another
// agent, nothing happens.
func TestTriggerRunsAnotherHarnessOnAnAlreadyApprovedCommit(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, ReviewerHandleID: "review-mer-1"},
		runs: []domain.ReviewRun{{
			ID: "run-1", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1",
			Harness: domain.ReviewerClaudeCode,
			Status:  domain.ReviewRunComplete, Verdict: domain.VerdictApproved,
		}},
	}
	launcher := &fakeLauncher{alive: true}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{cfg: domain.ProjectConfig{MaxReviewersPerHead: 2}}, launcher)

	res, err := trigger(context.Background(), eng, "mer-1", domain.ReviewerCodex, domain.AgentConfig{})
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if !res.Created {
		t.Fatalf("a different harness should start a new pass: %+v", res)
	}
	if len(store.runs) != 2 {
		t.Fatalf("expected a second run for the other harness, got %d: %+v", len(store.runs), store.runs)
	}
	if res.Run.Harness != domain.ReviewerCodex {
		t.Fatalf("new run should record the requested harness, got %q", res.Run.Harness)
	}
}

// The per-head reviewer cap is the server-side consent gate: by default one
// reviewer covers a head, and adding a second one is rejected unless the
// project raised maxReviewersPerHead. Re-running the same reviewer on its own
// head never counts as a second reviewer.
func TestTriggerReviewerCapRejectsASecondReviewerOnOneHead(t *testing.T) {
	headRuns := []domain.ReviewRun{{
		ID: "run-1", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1",
		Harness: domain.ReviewerClaudeCode,
		Status:  domain.ReviewRunComplete, Verdict: domain.VerdictApproved,
	}}
	newEngine := func(cfg domain.ProjectConfig) (*Engine, *fakeStore) {
		store := &fakeStore{
			review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, ReviewerHandleID: "review-mer-1"},
			runs:   append([]domain.ReviewRun(nil), headRuns...),
		}
		eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{cfg: cfg}, &fakeLauncher{alive: true})
		return eng, store
	}
	opts := TriggerOptions{Harness: domain.ReviewerCodex, Rerun: true, Source: domain.ReviewTriggerAgent}

	eng, store := newEngine(domain.ProjectConfig{})
	_, err := eng.TriggerWithOptions(context.Background(), "mer-1", opts)
	if !errors.Is(err, ErrReviewerLimitReached) {
		t.Fatalf("default cap should reject a second reviewer with ErrReviewerLimitReached, got %v", err)
	}
	if len(store.runs) != 1 {
		t.Fatalf("rejected trigger must not insert a run: %+v", store.runs)
	}

	eng, store = newEngine(domain.ProjectConfig{MaxReviewersPerHead: 2})
	res, err := eng.TriggerWithOptions(context.Background(), "mer-1", opts)
	if err != nil || !res.Created || len(store.runs) != 2 {
		t.Fatalf("raised cap should allow the second reviewer: res=%+v runs=%+v err=%v", res, store.runs, err)
	}

	eng, store = newEngine(domain.ProjectConfig{})
	res, err = eng.TriggerWithOptions(context.Background(), "mer-1", TriggerOptions{Rerun: true, Source: domain.ReviewTriggerAgent})
	if err != nil || !res.Created {
		t.Fatalf("re-running the same reviewer stays within the cap: res=%+v err=%v", res, err)
	}
	if len(store.runs) != 2 {
		t.Fatalf("same-harness rerun should add its pass: %+v", store.runs)
	}
}

func TestTriggerHarnessOverrideDoesNotRestartRunningReviewJustBecauseResolvedConfigIsNonEmpty(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex, ReviewerHandleID: "codex-pane"},
		runs: []domain.ReviewRun{{
			ID: "run-1", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1",
			Harness: domain.ReviewerClaudeCode,
			Status:  domain.ReviewRunRunning, Verdict: domain.VerdictNone,
		}},
	}
	worker := liveWorker()
	worker.ReviewerHarness = domain.ReviewerClaudeCode
	worker.ReviewerConfig = domain.AgentConfig{Model: "gpt-5"}
	launcher := &fakeLauncher{alive: true, handle: "codex-pane"}
	eng := newEngineForTest(store, fakeSessions{rec: worker, ok: true}, prAt("sha1"), fakeProjects{cfg: domain.ProjectConfig{MaxReviewersPerHead: 2}}, launcher)

	res, err := trigger(context.Background(), eng, "mer-1", domain.ReviewerCodex, domain.AgentConfig{})
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if !res.Created {
		t.Fatalf("different harness should still create a second-opinion run: %+v", res)
	}
	if len(store.runs) != 2 {
		t.Fatalf("runs = %+v, want original running pass plus new second-opinion run", store.runs)
	}
	if got := store.runs[0]; got.Status != domain.ReviewRunRunning || got.Harness != domain.ReviewerClaudeCode {
		t.Fatalf("original run = %+v, want unchanged running claude-code pass", got)
	}
	if got := store.runs[1]; got.Harness != domain.ReviewerCodex || got.Status != domain.ReviewRunRunning {
		t.Fatalf("new run = %+v, want running codex second-opinion pass", got)
	}
	if launcher.notified {
		t.Fatalf("different harness should spawn a second-opinion reviewer, not notify existing pane: %+v", launcher)
	}
	if !launcher.spawned {
		t.Fatalf("expected a new reviewer process for the different harness: %+v", launcher)
	}
}

// The project default must not re-review an approved commit on every trigger.
// Only an explicit pick counts as asking for a second opinion.
func TestTriggerWithoutOverrideStillSkipsAnApprovedCommit(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, ReviewerHandleID: "review-mer-1"},
		runs: []domain.ReviewRun{{
			ID: "run-1", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1",
			Harness: domain.ReviewerClaudeCode,
			Status:  domain.ReviewRunComplete, Verdict: domain.VerdictApproved,
		}},
	}
	launcher := &fakeLauncher{alive: true}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := trigger(context.Background(), eng, "mer-1", "", domain.AgentConfig{})
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if res.Created || len(store.runs) != 1 {
		t.Fatalf("no override should still reuse the existing pass: created=%v runs=%+v", res.Created, store.runs)
	}
}

func TestTriggerWithPersistedReviewerConfigStillReusesSameCommit(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, ReviewerHandleID: "review-mer-1", AgentSessionID: "native-reviewer-1"},
		runs: []domain.ReviewRun{{
			ID: "run-1", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1",
			Harness: domain.ReviewerClaudeCode,
			Status:  domain.ReviewRunComplete, Verdict: domain.VerdictApproved,
		}},
	}
	worker := liveWorker()
	worker.ReviewerHarness = domain.ReviewerClaudeCode
	worker.ReviewerConfig = domain.AgentConfig{Model: "gpt-5"}
	launcher := &fakeLauncher{alive: true, handle: "review-mer-1"}
	eng := newEngineForTest(store, fakeSessions{rec: worker, ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := trigger(context.Background(), eng, "mer-1", "", domain.AgentConfig{Model: "gpt-5"})
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if res.Created || res.Run.ID != "run-1" || len(store.runs) != 1 {
		t.Fatalf("same persisted config should reuse existing pass: %+v runs=%+v", res, store.runs)
	}
	if launcher.spawned || launcher.notified {
		t.Fatalf("should not relaunch for unchanged persisted reviewer config: %+v", launcher)
	}
}

func TestTriggerWithPersistedReviewerConfigAndSameHarnessOverrideStillReusesSameCommit(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, ReviewerHandleID: "review-mer-1", AgentSessionID: "native-reviewer-1"},
		runs: []domain.ReviewRun{{
			ID: "run-1", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1",
			Harness: domain.ReviewerClaudeCode,
			Status:  domain.ReviewRunComplete, Verdict: domain.VerdictApproved,
		}},
	}
	worker := liveWorker()
	worker.ReviewerHarness = domain.ReviewerClaudeCode
	worker.ReviewerConfig = domain.AgentConfig{Model: "gpt-5"}
	launcher := &fakeLauncher{alive: true, handle: "review-mer-1"}
	eng := newEngineForTest(store, fakeSessions{rec: worker, ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := trigger(context.Background(), eng, "mer-1", domain.ReviewerClaudeCode, domain.AgentConfig{Model: "gpt-5"})
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if res.Created || res.Run.ID != "run-1" || len(store.runs) != 1 {
		t.Fatalf("same persisted config with same harness override should reuse existing pass: %+v runs=%+v", res, store.runs)
	}
	if launcher.spawned || launcher.notified {
		t.Fatalf("should not relaunch for unchanged persisted reviewer config with same harness override: %+v", launcher)
	}
}

// Re-picking the harness that already reviewed this commit is not a second
// opinion, so it must still reuse rather than run the same agent twice.
func TestTriggerWithSameHarnessOverrideStillReuses(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, ReviewerHandleID: "review-mer-1"},
		runs: []domain.ReviewRun{{
			ID: "run-1", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1",
			Harness: domain.ReviewerClaudeCode,
			Status:  domain.ReviewRunComplete, Verdict: domain.VerdictApproved,
		}},
	}
	launcher := &fakeLauncher{alive: true}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := trigger(context.Background(), eng, "mer-1", domain.ReviewerClaudeCode, domain.AgentConfig{})
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if res.Created || len(store.runs) != 1 {
		t.Fatalf("same harness should reuse: created=%v runs=%+v", res.Created, store.runs)
	}
}

func TestTriggerConfigOnlyOverrideUsesResolvedHarnessAndConfig(t *testing.T) {
	store := &fakeStore{
		runs: []domain.ReviewRun{{
			ID: "run-1", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1",
			Harness: domain.ReviewerClaudeCode,
			Status:  domain.ReviewRunComplete, Verdict: domain.VerdictApproved,
		}},
	}
	launcher := &fakeLauncher{handle: "review-mer-2"}
	projects := fakeProjects{cfg: domain.ProjectConfig{Reviewers: []domain.ReviewerConfig{{
		Harness:     domain.ReviewerClaudeCode,
		AgentConfig: domain.AgentConfig{Model: "claude-old"},
	}}}}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), projects, launcher)

	res, err := trigger(context.Background(), eng, "mer-1", "", domain.AgentConfig{Model: "claude-new"})
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if !res.Created {
		t.Fatalf("config-only override should force a new pass: %+v", res)
	}
	if res.Run.Harness != domain.ReviewerClaudeCode {
		t.Fatalf("run harness = %q, want resolved claude-code", res.Run.Harness)
	}
	if got := launcher.gotSpec.AgentConfig; got.Model != "claude-new" {
		t.Fatalf("spawn config = %+v, want model override preserved", got)
	}
}

func TestTriggerConfigOnlyOverrideMergesResolvedConfig(t *testing.T) {
	store := &fakeStore{
		runs: []domain.ReviewRun{{
			ID: "run-1", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1",
			Harness: domain.ReviewerClaudeCode,
			Status:  domain.ReviewRunComplete, Verdict: domain.VerdictApproved,
		}},
	}
	launcher := &fakeLauncher{handle: "review-mer-2"}
	projects := fakeProjects{cfg: domain.ProjectConfig{Reviewers: []domain.ReviewerConfig{{
		Harness:     domain.ReviewerClaudeCode,
		AgentConfig: domain.AgentConfig{Model: "claude-old", Permissions: domain.PermissionModeBypassPermissions},
	}}}}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), projects, launcher)

	if _, err := trigger(context.Background(), eng, "mer-1", "", domain.AgentConfig{Model: "claude-new"}); err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if got := launcher.gotSpec.AgentConfig; got.Model != "claude-new" || got.Permissions != domain.PermissionModeBypassPermissions {
		t.Fatalf("spawn config = %+v, want merged override plus inherited permissions", got)
	}
}

func TestTriggerSameHarnessOverrideMergesResolvedConfig(t *testing.T) {
	store := &fakeStore{
		runs: []domain.ReviewRun{{
			ID: "run-1", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1",
			Harness: domain.ReviewerClaudeCode,
			Status:  domain.ReviewRunComplete, Verdict: domain.VerdictApproved,
		}},
	}
	launcher := &fakeLauncher{handle: "review-mer-2"}
	projects := fakeProjects{cfg: domain.ProjectConfig{Reviewers: []domain.ReviewerConfig{{
		Harness:     domain.ReviewerClaudeCode,
		AgentConfig: domain.AgentConfig{Model: "claude-old", Permissions: domain.PermissionModeBypassPermissions},
	}}}}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), projects, launcher)

	if _, err := trigger(context.Background(), eng, "mer-1", domain.ReviewerClaudeCode, domain.AgentConfig{Model: "claude-new"}); err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if got := launcher.gotSpec.AgentConfig; got.Model != "claude-new" || got.Permissions != domain.PermissionModeBypassPermissions {
		t.Fatalf("spawn config = %+v, want explicit same-harness override merged with inherited permissions", got)
	}
}

func TestReviewerSelectionMergesSessionConfigWithProjectReviewerConfig(t *testing.T) {
	worker := liveWorker()
	worker.ReviewerConfig = domain.AgentConfig{Model: "gpt-5", Effort: "high"}
	eng := newEngineForTest(&fakeStore{}, fakeSessions{rec: worker, ok: true}, prAt("sha1"), fakeProjects{cfg: domain.ProjectConfig{Reviewers: []domain.ReviewerConfig{{
		Harness:     domain.ReviewerClaudeCode,
		AgentConfig: domain.AgentConfig{Permissions: domain.PermissionModeBypassPermissions},
	}}}}, &fakeLauncher{})

	harness, config, _, err := eng.reviewerSelection(context.Background(), worker)
	if err != nil {
		t.Fatalf("reviewerSelection: %v", err)
	}
	if harness != domain.ReviewerClaudeCode {
		t.Fatalf("harness = %q, want claude-code", harness)
	}
	if config.Model != "gpt-5" || config.Effort != "high" || config.Permissions != domain.PermissionModeBypassPermissions {
		t.Fatalf("config = %+v, want merged session override + project permissions", config)
	}
}

func TestTriggerConfigOverrideRestartsAliveReviewerPane(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, ReviewerHandleID: "review-mer-1", AgentSessionID: "native-reviewer-1"},
		runs: []domain.ReviewRun{{
			ID: "run-1", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1",
			Harness: domain.ReviewerClaudeCode,
			Status:  domain.ReviewRunComplete, Verdict: domain.VerdictApproved,
		}},
	}
	worker := liveWorker()
	worker.ReviewerHarness = domain.ReviewerClaudeCode
	worker.ReviewerConfig = domain.AgentConfig{Model: "gpt-5"}
	launcher := &fakeLauncher{alive: true, handle: "review-mer-2"}
	eng := newEngineForTest(store, fakeSessions{rec: worker, ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := trigger(context.Background(), eng, "mer-1", domain.ReviewerClaudeCode, domain.AgentConfig{Model: "gpt-5-mini"})
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if !res.Created {
		t.Fatalf("expected new run for config override: %+v", res)
	}
	if !launcher.destroyed || launcher.destroyedHandle != "review-mer-1" {
		t.Fatalf("expected old reviewer pane destroyed after replacement launch: %+v", launcher)
	}
	if !launcher.spawned || launcher.notified {
		t.Fatalf("config override should relaunch, not notify existing pane: %+v", launcher)
	}
	if got := launcher.gotSpec.AgentConfig.Model; got != "gpt-5-mini" {
		t.Fatalf("spawn config model = %q, want gpt-5-mini", got)
	}
	if store.review.AgentSessionID != "" {
		t.Fatalf("replacement should clear stale native session id when launch reports none, got %q", store.review.AgentSessionID)
	}
}

func TestTriggerConfigOverrideRollbackUpsertFailureKeepsReplacementHandleTracked(t *testing.T) {
	store := &fakeStore{
		review:        &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, ReviewerHandleID: "review-mer-1", AgentSessionID: "native-reviewer-1"},
		upsertErr:     errors.New("rollback failed"),
		upsertErrCall: 4,
		runs: []domain.ReviewRun{{
			ID: "run-1", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1",
			Harness: domain.ReviewerClaudeCode,
			Status:  domain.ReviewRunComplete, Verdict: domain.VerdictApproved,
		}},
	}
	worker := liveWorker()
	worker.ReviewerHarness = domain.ReviewerClaudeCode
	worker.ReviewerConfig = domain.AgentConfig{Model: "gpt-5"}
	launcher := &fakeLauncher{alive: true, handle: "review-mer-2", destroyErr: errors.New("destroy old failed"), destroyErrCall: 1}
	eng := newEngineForTest(store, fakeSessions{rec: worker, ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	if _, err := trigger(context.Background(), eng, "mer-1", domain.ReviewerClaudeCode, domain.AgentConfig{Model: "gpt-5-mini"}); err == nil || !strings.Contains(err.Error(), "rollback review row") {
		t.Fatalf("Trigger error = %v, want rollback review row failure", err)
	}
	if store.review == nil || store.review.ReviewerHandleID != "review-mer-2" || store.review.AgentSessionID != "" {
		t.Fatalf("stored review row = %+v, want replacement handle to remain authoritative", store.review)
	}
	if launcher.destroyCalls != 1 || launcher.destroyedHandle != "review-mer-1" {
		t.Fatalf("launcher destroy calls = %d handle=%q, want only failed old-handle destroy", launcher.destroyCalls, launcher.destroyedHandle)
	}
}

func TestTriggerConfigOverrideDestroyPreviousFailureRestoresOldNativeSessionID(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, ReviewerHandleID: "review-mer-1", AgentSessionID: "native-reviewer-1"},
		runs: []domain.ReviewRun{{
			ID: "run-1", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1",
			Harness: domain.ReviewerClaudeCode,
			Status:  domain.ReviewRunComplete, Verdict: domain.VerdictApproved,
		}},
	}
	worker := liveWorker()
	worker.ReviewerHarness = domain.ReviewerClaudeCode
	worker.ReviewerConfig = domain.AgentConfig{Model: "gpt-5"}
	launcher := &fakeLauncher{alive: true, handle: "review-mer-2", destroyErr: errors.New("destroy old failed"), destroyErrCall: 1}
	eng := newEngineForTest(store, fakeSessions{rec: worker, ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	if _, err := trigger(context.Background(), eng, "mer-1", domain.ReviewerClaudeCode, domain.AgentConfig{Model: "gpt-5-mini"}); err == nil || !strings.Contains(err.Error(), "destroy previous reviewer") {
		t.Fatalf("Trigger error = %v, want destroy previous reviewer failure", err)
	}
	if store.review == nil || store.review.ReviewerHandleID != "review-mer-1" || store.review.AgentSessionID != "native-reviewer-1" {
		t.Fatalf("stored review row = %+v, want rollback to old handle and native session id", store.review)
	}
}

func TestTriggerConfigOverrideFinalUpsertFailurePreservesStoredReviewerHandle(t *testing.T) {
	store := &fakeStore{
		review:        &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, ReviewerHandleID: "review-mer-1", AgentSessionID: "native-reviewer-1"},
		upsertErr:     errors.New("write failed"),
		upsertErrCall: 3,
		runs: []domain.ReviewRun{{
			ID: "run-1", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1",
			Harness: domain.ReviewerClaudeCode,
			Status:  domain.ReviewRunComplete, Verdict: domain.VerdictApproved,
		}},
	}
	worker := liveWorker()
	worker.ReviewerHarness = domain.ReviewerClaudeCode
	worker.ReviewerConfig = domain.AgentConfig{Model: "gpt-5"}
	launcher := &fakeLauncher{alive: true, handle: "review-mer-2"}
	eng := newEngineForTest(store, fakeSessions{rec: worker, ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	if _, err := trigger(context.Background(), eng, "mer-1", domain.ReviewerClaudeCode, domain.AgentConfig{Model: "gpt-5-mini"}); err == nil || !strings.Contains(err.Error(), "write failed") {
		t.Fatalf("Trigger error = %v, want final upsert failure", err)
	}
	if !launcher.spawned || !launcher.destroyed || launcher.destroyedHandle != "review-mer-2" {
		t.Fatalf("replacement reviewer should be cleaned up after upsert failure: %+v", launcher)
	}
	// The fresh-spawn path blanks the stale handle before spawning, and the
	// final-upsert failure destroyed the replacement pane, so the truthful
	// stored state is no live handle with the stale native id cleared.
	if store.review == nil || store.review.ReviewerHandleID != "" || store.review.AgentSessionID != "" {
		t.Fatalf("stored review row = %+v, want no live handle with cleared stale native id", store.review)
	}
}

func TestTriggerConfigOverridePreflightFailurePreservesRunningReviewer(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, ReviewerHandleID: "review-mer-1", AgentSessionID: "native-reviewer-1"},
		runs: []domain.ReviewRun{{
			ID: "run-1", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1",
			Harness: domain.ReviewerClaudeCode,
			Status:  domain.ReviewRunRunning, Verdict: domain.VerdictNone,
		}},
	}
	worker := liveWorker()
	worker.ReviewerHarness = domain.ReviewerClaudeCode
	worker.ReviewerConfig = domain.AgentConfig{Model: "gpt-5"}
	launcher := &fakeLauncher{alive: true, preflightErr: errors.New("missing binary")}
	eng := newEngineForTest(store, fakeSessions{rec: worker, ok: true}, prAt("sha2"), fakeProjects{}, launcher)

	if _, err := trigger(context.Background(), eng, "mer-1", domain.ReviewerClaudeCode, domain.AgentConfig{Model: "gpt-5-mini"}); err == nil || !strings.Contains(err.Error(), "reviewer preflight") {
		t.Fatalf("Trigger error = %v, want reviewer preflight failure", err)
	}
	if !launcher.preflighted || launcher.destroyed || launcher.notified || launcher.spawned {
		t.Fatalf("replacement should fail before touching the live reviewer: %+v", launcher)
	}
	if got := store.runs[0]; got.Status != domain.ReviewRunRunning {
		t.Fatalf("running review should remain active, got %+v", got)
	}
	if len(store.runs) != 2 || store.runs[1].Status != domain.ReviewRunFailed {
		t.Fatalf("runs = %+v, want old running run plus failed replacement run", store.runs)
	}
}

func TestTriggerConfigOverrideLaunchFailurePreservesRunningReviewer(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, ReviewerHandleID: "review-mer-1", AgentSessionID: "native-reviewer-1"},
		runs: []domain.ReviewRun{{
			ID: "run-1", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1",
			Harness: domain.ReviewerClaudeCode,
			Status:  domain.ReviewRunRunning, Verdict: domain.VerdictNone,
		}},
	}
	worker := liveWorker()
	worker.ReviewerHarness = domain.ReviewerClaudeCode
	worker.ReviewerConfig = domain.AgentConfig{Model: "gpt-5"}
	launcher := &fakeLauncher{alive: true, spawnErr: errors.New("create failed")}
	eng := newEngineForTest(store, fakeSessions{rec: worker, ok: true}, prAt("sha2"), fakeProjects{}, launcher)

	if _, err := trigger(context.Background(), eng, "mer-1", domain.ReviewerClaudeCode, domain.AgentConfig{Model: "gpt-5-mini"}); err == nil || !strings.Contains(err.Error(), "launch reviewer") {
		t.Fatalf("Trigger error = %v, want launch failure", err)
	}
	if !launcher.preflighted || !launcher.spawned || launcher.destroyed || launcher.notified {
		t.Fatalf("replacement should fail without cancelling the live reviewer state first: %+v", launcher)
	}
	if got := store.runs[0]; got.Status != domain.ReviewRunRunning {
		t.Fatalf("running review should remain active, got %+v", got)
	}
	if len(store.runs) != 2 || store.runs[1].Status != domain.ReviewRunFailed {
		t.Fatalf("runs = %+v, want old running run plus failed replacement run", store.runs)
	}
}

func TestTriggerRejectsInvalidReviewerConfig(t *testing.T) {
	eng := newEngineForTest(&fakeStore{}, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, &fakeLauncher{})
	if _, err := trigger(context.Background(), eng, "mer-1", "", domain.AgentConfig{Mode: "turbo"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("err = %v, want ErrInvalid", err)
	}
}

func TestTriggerConfigOverrideWhileSameCommitRunningRestartsReview(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, ReviewerHandleID: "review-mer-1", AgentSessionID: "native-reviewer-1"},
		runs: []domain.ReviewRun{{
			ID: "run-1", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1",
			Harness: domain.ReviewerClaudeCode,
			Status:  domain.ReviewRunRunning, Verdict: domain.VerdictNone,
		}},
	}
	worker := liveWorker()
	worker.ReviewerHarness = domain.ReviewerClaudeCode
	worker.ReviewerConfig = domain.AgentConfig{Model: "gpt-5"}
	launcher := &fakeLauncher{alive: true, handle: "review-mer-2"}
	eng := newEngineForTest(store, fakeSessions{rec: worker, ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := trigger(context.Background(), eng, "mer-1", domain.ReviewerClaudeCode, domain.AgentConfig{Model: "gpt-5-mini"})
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if !res.Created || res.Run.ID != "run-1" {
		t.Fatalf("expected running same-commit config override to restart the existing run as a fresh pass: %+v", res)
	}
	if !launcher.spawned || launcher.notified {
		t.Fatalf("config override should relaunch, not reuse running pane: %+v", launcher)
	}
	if got := launcher.gotSpec.AgentConfig.Model; got != "gpt-5-mini" {
		t.Fatalf("spawn config model = %q, want gpt-5-mini", got)
	}
	if got := store.runs[0]; got.Status != domain.ReviewRunRunning {
		t.Fatalf("running run should stay active in storage while the pane restarts, got %+v", got)
	}
	if len(store.runs) != 1 {
		t.Fatalf("runs = %+v, want the existing running run to be reused", store.runs)
	}
}

func TestTriggerReusesRunningRowWithNoVerdict(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, ReviewerHandleID: "review-mer-1", AgentSessionID: "native-reviewer-1"},
		runs:   []domain.ReviewRun{{ID: "run-1", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: domain.ReviewRunRunning}},
	}
	launcher := &fakeLauncher{alive: true, handle: "review-mer-2"}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := trigger(context.Background(), eng, "mer-1", "", domain.AgentConfig{})
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if res.Created || res.Run.ID != "run-1" {
		t.Fatalf("expected reuse of the running review for the same commit: %+v", res)
	}
	if launcher.spawned || launcher.notified {
		t.Fatalf("running same-commit review should not relaunch: %+v", launcher)
	}
	if got := store.runs[0]; got.Status != domain.ReviewRunRunning {
		t.Fatalf("running row should remain running, got %+v", got)
	}
}

func TestTriggerRetriesRunningRowWhenReviewerDead(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, ReviewerHandleID: "review-mer-1", AgentSessionID: "native-reviewer-1"},
		runs:   []domain.ReviewRun{{ID: "run-1", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: domain.ReviewRunRunning}},
	}
	launcher := &fakeLauncher{alive: false, handle: "review-mer-1"}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := trigger(context.Background(), eng, "mer-1", "", domain.AgentConfig{})
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if !res.Created || res.Run.ID == "run-1" {
		t.Fatalf("expected stale running review to be retried with a new run: %+v", res)
	}
	if !launcher.spawned || launcher.notified {
		t.Fatalf("expected reviewer relaunch for stale running row: %+v", launcher)
	}
	if store.runs[0].Status != domain.ReviewRunCancelled {
		t.Fatalf("stale running row = %+v, want cancelled", store.runs[0])
	}
	if len(store.runs) != 2 || store.runs[1].Status != domain.ReviewRunRunning {
		t.Fatalf("runs = %+v, want cancelled old run and new running run", store.runs)
	}
}

func TestTriggerRetriesTerminalRowWithNoVerdict(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, ReviewerHandleID: "review-mer-1", AgentSessionID: "native-reviewer-1"},
		runs: []domain.ReviewRun{{
			ID: "run-empty-verdict", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1",
			Status: domain.ReviewRunComplete, Verdict: domain.VerdictNone,
		}},
	}
	launcher := &fakeLauncher{handle: "review-mer-2"}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := trigger(context.Background(), eng, "mer-1", "", domain.AgentConfig{})
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if !res.Created || res.Run.ID == "run-empty-verdict" {
		t.Fatalf("expected retry to create a new run, got %+v", res)
	}
	if len(store.runs) != 2 || !launcher.spawned || launcher.restored || launcher.notified {
		t.Fatalf("expected fresh launch/run after terminal empty-verdict row: launcher=%+v runs=%+v", launcher, store.runs)
	}
}

func TestTriggerReusesReviewerOnNewCommit(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, ReviewerHandleID: "review-mer-1", AgentSessionID: "native-reviewer-1"},
		runs:   []domain.ReviewRun{{ID: "run-0", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha0", Status: domain.ReviewRunComplete}},
	}
	launcher := &fakeLauncher{alive: true}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := trigger(context.Background(), eng, "mer-1", "", domain.AgentConfig{})
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if launcher.spawned || !launcher.notified {
		t.Fatalf("expected live reviewer process to be notified: %+v", launcher)
	}
	if launcher.preflighted {
		t.Fatal("expected live reviewer process not to be preflighted")
	}
	if !res.Created || res.Run.TargetSHA != "sha1" || len(store.runs) != 2 {
		t.Fatalf("expected a new run for sha1: res=%+v runs=%+v", res, store.runs)
	}
}

func TestTriggerSupersedesOlderRunningRunOnNewCommit(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, ReviewerHandleID: "review-mer-1", AgentSessionID: "native-reviewer-1"},
		runs:   []domain.ReviewRun{{ID: "run-old", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha0", Status: domain.ReviewRunRunning}},
	}
	launcher := &fakeLauncher{alive: true, handle: "review-mer-1"}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := trigger(context.Background(), eng, "mer-1", "", domain.AgentConfig{})
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if !res.Created || res.Run.TargetSHA != "sha1" {
		t.Fatalf("expected new run for new commit, got %+v", res)
	}
	if old := store.runs[0]; old.ID != "run-old" || old.Status != domain.ReviewRunFailed {
		t.Fatalf("expected older running run to be failed, got %+v", old)
	}
	if launcher.spawned || !launcher.notified {
		t.Fatalf("expected reviewer process to be notified for new commit: %+v", launcher)
	}
}

func TestTriggerReusesRunningReviewerBeforeAgentSessionIDRecorded(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, ReviewerHandleID: "review-mer-1"},
		runs:   []domain.ReviewRun{{ID: "run-old", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha0", Status: domain.ReviewRunRunning}},
	}
	launcher := &fakeLauncher{alive: true, handle: "review-mer-1"}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	if _, err := trigger(context.Background(), eng, "mer-1", "", domain.AgentConfig{}); err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if !launcher.notified || launcher.spawned {
		t.Fatalf("expected running reviewer pane reused before native session id is recorded: %+v", launcher)
	}
}

func TestTriggerRestoresWhenRecordedReviewerDead(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, ReviewerHandleID: "review-mer-1", AgentSessionID: "native-reviewer-1"},
		runs:   []domain.ReviewRun{{ID: "run-0", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha0", Status: domain.ReviewRunComplete}},
	}
	launcher := &fakeLauncher{alive: false, handle: "review-mer-1"}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	if _, err := trigger(context.Background(), eng, "mer-1", "", domain.AgentConfig{}); err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if !launcher.spawned || launcher.restored || launcher.notified {
		t.Fatalf("expected spawn when reviewer dead: %+v", launcher)
	}
}

func TestTriggerSpawnsFreshPassForNonReusableReviewer(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerAgy, ReviewerHandleID: "review-mer-1"},
		runs:   []domain.ReviewRun{{ID: "run-0", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha0", Status: domain.ReviewRunComplete}},
	}
	launcher := &fakeLauncher{alive: true, handle: "review-mer-1", reusableSet: true, reusable: false}
	projects := fakeProjects{cfg: domain.ProjectConfig{Reviewers: []domain.ReviewerConfig{{Harness: domain.ReviewerAgy}}}}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), projects, launcher)

	res, err := trigger(context.Background(), eng, "mer-1", "", domain.AgentConfig{})
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if !res.Created || res.Run.TargetSHA != "sha1" {
		t.Fatalf("expected a fresh review run for sha1, got %+v", res)
	}
	if !launcher.spawned || launcher.restored || launcher.notified || launcher.aliveChecked {
		t.Fatalf("non-reusable reviewer should spawn fresh without alive/restore/notify reuse: %+v", launcher)
	}
	if launcher.gotSpec.Harness != domain.ReviewerAgy {
		t.Fatalf("spawn harness = %q, want agy", launcher.gotSpec.Harness)
	}
}

func TestTriggerRespawnsLivePaneWithoutReviewerAgentSession(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, ReviewerHandleID: "review-mer-1"},
		runs:   []domain.ReviewRun{{ID: "run-0", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha0", Status: domain.ReviewRunComplete}},
	}
	launcher := &fakeLauncher{alive: true, handle: "review-mer-1"}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	if _, err := trigger(context.Background(), eng, "mer-1", "", domain.AgentConfig{}); err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if !launcher.spawned || launcher.notified {
		t.Fatalf("expected spawn when live pane has no native reviewer session id: %+v", launcher)
	}
}

// A live reviewer pane launched under a previous harness must be respawned under
// the newly-resolved harness, not reused via Notify: the pane's sandbox/
// permissions/env are fixed at Spawn, so reusing a codex pane to serve a
// claude-code review (or vice versa) would run under the wrong profile.
func TestTriggerRespawnsWhenReviewerHarnessChanged(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex, ReviewerHandleID: "review-mer-1"},
		runs:   []domain.ReviewRun{{ID: "run-0", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha0", Status: domain.ReviewRunComplete}},
	}
	// Live pane exists (alive), but the worker/project now resolves to claude-code
	// while the pane was launched under codex.
	launcher := &fakeLauncher{alive: true, handle: "review-mer-1"}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := trigger(context.Background(), eng, "mer-1", "", domain.AgentConfig{})
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if !launcher.spawned || launcher.restored || launcher.notified {
		t.Fatalf("expected respawn under the new harness, not reuse via notify: %+v", launcher)
	}
	if launcher.gotSpec.Harness != domain.ReviewerClaudeCode {
		t.Fatalf("respawn harness = %q, want claude-code", launcher.gotSpec.Harness)
	}
	if res.Run.Harness != domain.ReviewerClaudeCode {
		t.Fatalf("run harness = %q, want claude-code", res.Run.Harness)
	}
}

// A harness switch observed on a trigger that creates no run (the current
// commit is already reviewed) must NOT advance the recorded harness. The live
// pane keeps running under the previous harness, so recording the new harness
// on this no-created path would make the next trigger read it back as
// prevHarness, match the resolved harness, and reuse (Notify) the stale pane.
func TestTriggerSwitchKillsOldReviewerWhenNothingCreated(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex, ReviewerHandleID: "review-mer-1"},
		runs: []domain.ReviewRun{{
			ID: "run-1", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1",
			Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved,
		}},
	}
	// Live codex pane; the worker/project now resolves to claude-code.
	launcher := &fakeLauncher{alive: true, handle: "review-mer-1"}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := trigger(context.Background(), eng, "mer-1", "", domain.AgentConfig{})
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if res.Created || launcher.spawned || launcher.notified {
		t.Fatalf("already-reviewed commit: expected no launch, got res=%+v launcher=%+v", res, launcher)
	}
	if !launcher.destroyed || launcher.destroyedHandle != "review-mer-1" {
		t.Fatalf("expected old reviewer pane to be destroyed on switch: %+v", launcher)
	}
	if store.review.Harness != domain.ReviewerClaudeCode || store.review.ReviewerHandleID != "" || store.review.AgentSessionID != "" {
		t.Fatalf("recorded active reviewer after switch = %+v, want claude-code with no active pane", store.review)
	}
}

// End-to-end of the blocker: a harness switch seen on a no-run trigger must not
// defeat respawn on the next commit. Before the fix, the eager upsert recorded
// the new harness on the no-created trigger, so the following commit saw
// prevHarness == harness and reused (Notify) the stale old-harness pane.
func TestTriggerRespawnsOnNextCommitAfterHarnessSwitchWithNoRun(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex, ReviewerHandleID: "review-mer-1"},
		runs: []domain.ReviewRun{{
			ID: "run-1", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1",
			Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved,
		}},
	}
	// Trigger 1: current commit sha1 is already reviewed → no run created, while
	// the worker now resolves to claude-code but the live pane is still codex.
	l1 := &fakeLauncher{alive: true, handle: "review-mer-1"}
	eng1 := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, l1)
	if _, err := trigger(context.Background(), eng1, "mer-1", "", domain.AgentConfig{}); err != nil {
		t.Fatalf("trigger 1: %v", err)
	}
	if l1.spawned || l1.notified {
		t.Fatalf("trigger 1 (nothing new) should not launch: %+v", l1)
	}

	// Trigger 2: a new commit arrives → a run is created. The reviewer must
	// respawn under claude-code, not Notify the stale codex pane.
	l2 := &fakeLauncher{alive: true, handle: "review-mer-1"}
	eng2 := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha2"), fakeProjects{}, l2)
	res, err := trigger(context.Background(), eng2, "mer-1", "", domain.AgentConfig{})
	if err != nil {
		t.Fatalf("trigger 2: %v", err)
	}
	if !res.Created || !l2.spawned || l2.restored || l2.notified {
		t.Fatalf("trigger 2 must respawn under the new harness, not reuse the stale pane: res=%+v launcher=%+v", res, l2)
	}
	if l2.gotSpec.Harness != domain.ReviewerClaudeCode {
		t.Fatalf("respawn harness = %q, want claude-code", l2.gotSpec.Harness)
	}
}

func TestTriggerLaunchFailureRecordsFailedRun(t *testing.T) {
	store := &fakeStore{}
	launcher := &fakeLauncher{spawnErr: fmt.Errorf("claude: %w", ports.ErrAgentBinaryNotFound)}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	if _, err := trigger(context.Background(), eng, "mer-1", "", domain.AgentConfig{}); !errors.Is(err, ports.ErrAgentBinaryNotFound) {
		t.Fatalf("err = %v, want ports.ErrAgentBinaryNotFound", err)
	}
	if store.review == nil || len(store.runs) != 1 {
		t.Fatalf("expected persisted failed review/run: review=%+v runs=%+v", store.review, store.runs)
	}
	run := store.runs[0]
	if run.Status != domain.ReviewRunFailed || run.Verdict != domain.VerdictNone {
		t.Fatalf("run = %+v, want failed with no verdict", run)
	}
	if !strings.Contains(run.Body, "claude") || !strings.Contains(run.Body, ports.ErrAgentBinaryNotFound.Error()) {
		t.Fatalf("run body = %q, want launch cause", run.Body)
	}
}

func TestTriggerRetriesAfterFailedRunForSameCommit(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, ReviewerHandleID: "review-mer-1", AgentSessionID: "native-reviewer-1"},
		runs:   []domain.ReviewRun{{ID: "run-failed", ReviewID: "rev-1", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: domain.ReviewRunFailed}},
	}
	launcher := &fakeLauncher{handle: "review-mer-1"}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := trigger(context.Background(), eng, "mer-1", "", domain.AgentConfig{})
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if !res.Created || res.Run.ID == "run-failed" {
		t.Fatalf("expected retry to create a new run, got %+v", res)
	}
	if len(store.runs) != 2 || !launcher.spawned || launcher.restored || launcher.notified {
		t.Fatalf("expected fresh launch/run after failed pass: launcher=%+v runs=%+v", launcher, store.runs)
	}
}

func TestTriggerRetriesAfterCancelledRunForSameCommit(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, ReviewerHandleID: "review-mer-1", AgentSessionID: "native-reviewer-1"},
		runs:   []domain.ReviewRun{{ID: "run-cancelled", ReviewID: "rev-1", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: domain.ReviewRunCancelled}},
	}
	launcher := &fakeLauncher{handle: "review-mer-1"}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := trigger(context.Background(), eng, "mer-1", "", domain.AgentConfig{})
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if !res.Created || res.Run.ID == "run-cancelled" {
		t.Fatalf("expected retry to create a new run, got %+v", res)
	}
	if len(store.runs) != 2 || !launcher.spawned || launcher.restored || launcher.notified {
		t.Fatalf("expected fresh launch/run after cancelled pass: launcher=%+v runs=%+v", launcher, store.runs)
	}
}

func TestAutoTriggerWaitsForNewCommitAfterCancelledRun(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, ReviewerHandleID: "review-mer-1", AgentSessionID: "native-reviewer-1"},
		runs:   []domain.ReviewRun{{ID: "run-cancelled", ReviewID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, PRURL: "https://github.com/o/r/pull/1", TargetSHA: observedAutoHeadA, Status: domain.ReviewRunCancelled}},
	}
	launcher := &fakeLauncher{handle: "review-mer-1"}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, observedAutoPRAt(observedAutoHeadA), fakeProjects{}, launcher)

	res, err := triggerWithSource(context.Background(), eng, "mer-1", domain.ReviewerClaudeCode, domain.AgentConfig{}, domain.ReviewTriggerAuto)
	if err != nil {
		t.Fatalf("TriggerWithSource: %v", err)
	}
	if res.Created || len(store.runs) != 1 || launcher.spawned || launcher.notified {
		t.Fatalf("cancelled auto-review reran unchanged head: result=%+v launcher=%+v runs=%+v", res, launcher, store.runs)
	}
}

func TestAutoTriggerStopsRetryingAfterThreeFailedRunsOnSameHead(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, ReviewerHandleID: "review-mer-1", AgentSessionID: "native-reviewer-1"},
		runs: []domain.ReviewRun{
			{ID: "run-failed-1", ReviewID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, TriggerSource: domain.ReviewTriggerAuto, PRURL: "https://github.com/o/r/pull/1", TargetSHA: observedAutoHeadA, Status: domain.ReviewRunFailed},
			{ID: "run-failed-2", ReviewID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, TriggerSource: domain.ReviewTriggerAuto, PRURL: "https://github.com/o/r/pull/1", TargetSHA: observedAutoHeadA, Status: domain.ReviewRunFailed},
			{ID: "run-failed-3", ReviewID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, TriggerSource: domain.ReviewTriggerAuto, PRURL: "https://github.com/o/r/pull/1", TargetSHA: observedAutoHeadA, Status: domain.ReviewRunFailed},
		},
	}
	launcher := &fakeLauncher{handle: "review-mer-1"}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, observedAutoPRAt(observedAutoHeadA), fakeProjects{}, launcher)

	res, err := triggerWithSource(context.Background(), eng, "mer-1", domain.ReviewerClaudeCode, domain.AgentConfig{}, domain.ReviewTriggerAuto)
	if err != nil {
		t.Fatalf("TriggerWithSource: %v", err)
	}
	if res.Created || len(store.runs) != 3 || launcher.spawned || launcher.notified {
		t.Fatalf("auto-review retried past the per-head failure cap: result=%+v launcher=%+v runs=%+v", res, launcher, store.runs)
	}
}

func TestAutoReviewHeadBlockedCapsFailedAutoRetriesPerHeadAndHarness(t *testing.T) {
	prURL := "https://github.com/o/r/pull/1"
	harness := domain.ReviewerClaudeCode
	tests := []struct {
		name string
		runs []domain.ReviewRun
		want bool
	}{
		{
			name: "two failed auto runs do not block",
			runs: []domain.ReviewRun{
				{PRURL: prURL, TargetSHA: "sha1", Harness: harness, TriggerSource: domain.ReviewTriggerAuto, Status: domain.ReviewRunFailed},
				{PRURL: prURL, TargetSHA: "sha1", Harness: harness, TriggerSource: domain.ReviewTriggerAuto, Status: domain.ReviewRunFailed},
			},
			want: false,
		},
		{
			name: "three failed auto runs block",
			runs: []domain.ReviewRun{
				{PRURL: prURL, TargetSHA: "sha1", Harness: harness, TriggerSource: domain.ReviewTriggerAuto, Status: domain.ReviewRunFailed},
				{PRURL: prURL, TargetSHA: "sha1", Harness: harness, TriggerSource: domain.ReviewTriggerAuto, Status: domain.ReviewRunFailed},
				{PRURL: prURL, TargetSHA: "sha1", Harness: harness, TriggerSource: domain.ReviewTriggerAuto, Status: domain.ReviewRunFailed},
			},
			want: true,
		},
		{
			name: "other harness does not count toward the cap",
			runs: []domain.ReviewRun{
				{PRURL: prURL, TargetSHA: "sha1", Harness: domain.ReviewerCodex, TriggerSource: domain.ReviewTriggerAuto, Status: domain.ReviewRunFailed},
				{PRURL: prURL, TargetSHA: "sha1", Harness: domain.ReviewerCodex, TriggerSource: domain.ReviewTriggerAuto, Status: domain.ReviewRunFailed},
				{PRURL: prURL, TargetSHA: "sha1", Harness: domain.ReviewerCodex, TriggerSource: domain.ReviewTriggerAuto, Status: domain.ReviewRunFailed},
			},
			want: false,
		},
		{
			name: "other head sha does not count toward the cap",
			runs: []domain.ReviewRun{
				{PRURL: prURL, TargetSHA: "old-sha", Harness: harness, TriggerSource: domain.ReviewTriggerAuto, Status: domain.ReviewRunFailed},
				{PRURL: prURL, TargetSHA: "old-sha", Harness: harness, TriggerSource: domain.ReviewTriggerAuto, Status: domain.ReviewRunFailed},
				{PRURL: prURL, TargetSHA: "old-sha", Harness: harness, TriggerSource: domain.ReviewTriggerAuto, Status: domain.ReviewRunFailed},
			},
			want: false,
		},
		{
			name: "manual failures do not count toward the cap",
			runs: []domain.ReviewRun{
				{PRURL: prURL, TargetSHA: "sha1", Harness: harness, TriggerSource: domain.ReviewTriggerManual, Status: domain.ReviewRunFailed},
				{PRURL: prURL, TargetSHA: "sha1", Harness: harness, TriggerSource: domain.ReviewTriggerManual, Status: domain.ReviewRunFailed},
				{PRURL: prURL, TargetSHA: "sha1", Harness: harness, TriggerSource: domain.ReviewTriggerManual, Status: domain.ReviewRunFailed},
			},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := autoReviewHeadBlocked(tt.runs, prURL, "sha1", harness); got != tt.want {
				t.Fatalf("autoReviewHeadBlocked() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestAutoTriggerSkipsCappedFailedHeadButRunsOtherEligiblePRs(t *testing.T) {
	pr1 := "https://github.com/o/r/pull/1"
	pr2 := "https://github.com/o/r/pull/2"
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode},
		runs: []domain.ReviewRun{
			{ID: "run-failed-1", ReviewID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, TriggerSource: domain.ReviewTriggerAuto, PRURL: pr1, TargetSHA: observedAutoHeadA, Status: domain.ReviewRunFailed},
			{ID: "run-failed-2", ReviewID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, TriggerSource: domain.ReviewTriggerAuto, PRURL: pr1, TargetSHA: observedAutoHeadA, Status: domain.ReviewRunFailed},
			{ID: "run-failed-3", ReviewID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, TriggerSource: domain.ReviewTriggerAuto, PRURL: pr1, TargetSHA: observedAutoHeadA, Status: domain.ReviewRunFailed},
		},
	}
	launcher := &fakeLauncher{handle: "review-mer-1"}
	prs := fakePRs{prs: []domain.PullRequest{
		{URL: pr1, Number: 1, HeadSHA: observedAutoHeadA, SessionID: "mer-1", Mergeability: domain.MergeBlocked},
		{URL: pr2, Number: 2, HeadSHA: observedAutoHeadB, SessionID: "mer-1", Mergeability: domain.MergeBlocked},
	}}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prs, fakeProjects{}, launcher)

	res, err := triggerWithSource(context.Background(), eng, "mer-1", domain.ReviewerClaudeCode, domain.AgentConfig{}, domain.ReviewTriggerAuto)
	if err != nil {
		t.Fatalf("TriggerWithSource: %v", err)
	}
	if !res.Created || len(res.CreatedRuns) != 1 || res.CreatedRuns[0].PRURL != pr2 {
		t.Fatalf("auto-review did not skip only the capped head: result=%+v", res)
	}
	if len(store.runs) != 4 {
		t.Fatalf("runs=%+v, want only one new run for the uncapped head", store.runs)
	}
}

func TestAutoTriggerDoesNotAppendPRToLiveRunningReviewer(t *testing.T) {
	for _, tt := range []struct {
		name  string
		draft bool
		head  string
	}{
		{name: "ready", head: observedAutoHeadA},
		{name: "draft current head", draft: true, head: observedAutoHeadA},
		{name: "draft older head", draft: true, head: observedAutoHeadB},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pr1 := "https://github.com/o/r/pull/1"
			pr2 := "https://github.com/o/r/pull/2"
			store := &fakeStore{
				review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, ReviewerHandleID: "review-mer-1"},
				runs: []domain.ReviewRun{{
					ID: "run-1", ReviewID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode,
					PRURL: pr1, TargetSHA: observedAutoHeadA, Status: domain.ReviewRunRunning,
				}},
			}
			launcher := &fakeLauncher{alive: true, handle: "review-mer-1"}
			prs := fakePRs{prs: []domain.PullRequest{
				{URL: pr1, Number: 1, HeadSHA: tt.head, SessionID: "mer-1", Mergeability: domain.MergeBlocked, Draft: tt.draft},
				{URL: pr2, Number: 2, HeadSHA: observedAutoHeadB, SessionID: "mer-1", Mergeability: domain.MergeBlocked},
			}}
			eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prs, fakeProjects{}, launcher)

			res, err := triggerWithSource(context.Background(), eng, "mer-1", domain.ReviewerClaudeCode, domain.AgentConfig{}, domain.ReviewTriggerAuto)
			if err != nil {
				t.Fatalf("TriggerWithSource: %v", err)
			}
			if res.Created || len(store.runs) != 1 || store.runs[0].Status != domain.ReviewRunRunning {
				t.Fatalf("live running reviewer accepted another PR or lost its run: result=%+v runs=%+v", res, store.runs)
			}
			if !launcher.aliveChecked || launcher.spawned || launcher.notified {
				t.Fatalf("auto trigger should only check liveness: %+v", launcher)
			}
		})
	}
}

func TestAutoTriggerSkipsIneligiblePRsInMixedBatch(t *testing.T) {
	store := &fakeStore{}
	launcher := &fakeLauncher{handle: "review-mer-1"}
	prs := fakePRs{prs: []domain.PullRequest{
		{URL: "https://github.com/o/r/pull/1", Number: 1, HeadSHA: observedAutoHeadA, SessionID: "mer-1", Mergeability: domain.MergeBlocked, Draft: true},
		{URL: "https://github.com/o/r/pull/2", Number: 2, HeadSHA: observedAutoHeadB, SessionID: "mer-1", Mergeability: domain.MergeConflicting},
		{URL: "https://github.com/o/r/pull/3", Number: 3, HeadSHA: observedAutoHeadC, SessionID: "mer-1", Mergeability: domain.MergeBlocked},
		{URL: "https://github.com/o/r/pull/4", Number: 4, HeadSHA: "malformed", SessionID: "mer-1", Mergeability: domain.MergeBlocked},
		{URL: "https://github.com/o/r/pull/5", Number: 5, HeadSHA: observedAutoHeadB, SessionID: "mer-1"},
		{URL: "https://github.com/o/r/pull/6", Number: 6, HeadSHA: observedAutoHeadA, SessionID: "foreign", Mergeability: domain.MergeBlocked},
	}}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prs, fakeProjects{}, launcher)
	res, err := triggerWithSource(context.Background(), eng, "mer-1", "", domain.AgentConfig{}, domain.ReviewTriggerAuto)
	if err != nil || !res.Created || len(res.CreatedRuns) != 1 || len(store.runs) != 1 || res.CreatedRuns[0].PRURL != prs.prs[2].URL {
		t.Fatalf("mixed batch = %+v runs=%+v error=%v", res, store.runs, err)
	}
	if launcher.spawnCount != 1 || len(launcher.gotSpec.ReviewQueue) != 1 || launcher.gotSpec.ReviewQueue[0].PRURL != prs.prs[2].URL {
		t.Fatalf("reviewer received ineligible work: %+v", launcher)
	}
}

// Observed normal auto-review requires exact current evidence at the engine
// boundary even if an earlier coordinator read was eligible.
func TestObservedAutoTriggerRequiresCurrentTargetAndWorkerRole(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*domain.SessionRecord, *fakePRs)
	}{
		{"malformed head", func(_ *domain.SessionRecord, prs *fakePRs) { prs.prs[0].HeadSHA = "not-a-git-object" }},
		{"noncanonical head", func(_ *domain.SessionRecord, prs *fakePRs) { prs.prs[0].HeadSHA = strings.Repeat("A", 40) }},
		{"zero head", func(_ *domain.SessionRecord, prs *fakePRs) { prs.prs[0].HeadSHA = strings.Repeat("0", 40) }},
		{"unknown mergeability", func(_ *domain.SessionRecord, prs *fakePRs) { prs.prs[0].Mergeability = "" }},
		{"foreign owner", func(_ *domain.SessionRecord, prs *fakePRs) { prs.prs[0].SessionID = "foreign" }},
		{"duplicate target", func(_ *domain.SessionRecord, prs *fakePRs) { prs.prs = append(prs.prs, prs.prs[0]) }},
		{"review-only worker", func(worker *domain.SessionRecord, _ *fakePRs) { worker.ReviewOnly = true }},
		{"QA role worker", func(worker *domain.SessionRecord, _ *fakePRs) { worker.Metadata.TaskRole = domain.TaskRoleQA }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			worker := liveWorker()
			prs := observedAutoPRAt(observedAutoHeadA)
			tc.mutate(&worker, &prs)
			store := &fakeStore{}
			launcher := &fakeLauncher{handle: "review-mer-1"}
			eng := newEngineForTest(store, fakeSessions{rec: worker, ok: true}, prs, fakeProjects{}, launcher)
			result, err := eng.TriggerWithOptions(context.Background(), worker.ID, TriggerOptions{Source: domain.ReviewTriggerAuto})
			if err != nil || result.Created || len(store.runs) != 0 || store.upsertCalls != 0 || launcher.spawned || launcher.notified {
				t.Fatalf("unverified automatic review created work: result=%+v runs=%+v launcher=%+v err=%v", result, store.runs, launcher, err)
			}
		})
	}
}

func TestAutoTriggerRevalidatesIneligiblePRBeforeRunCreation(t *testing.T) {
	for _, state := range []struct {
		name         string
		draft        bool
		mergeability domain.Mergeability
	}{
		{name: "draft", draft: true, mergeability: domain.MergeBlocked},
		{name: "conflicting", mergeability: domain.MergeConflicting},
	} {
		for _, tt := range []struct {
			name    string
			status  domain.ReviewRunStatus
			verdict domain.ReviewVerdict
			harness domain.ReviewerHarness
			config  domain.AgentConfig
		}{
			{name: "unreviewed"},
			{name: "retryable failure", status: domain.ReviewRunFailed},
			{name: "approved with changed config", status: domain.ReviewRunComplete, verdict: domain.VerdictApproved, config: domain.AgentConfig{Model: "other-model"}},
			{name: "changes requested with changed config", status: domain.ReviewRunComplete, verdict: domain.VerdictChangesRequested, config: domain.AgentConfig{Model: "other-model"}},
			{name: "different reviewer", status: domain.ReviewRunComplete, verdict: domain.VerdictApproved, harness: domain.ReviewerOpenCodeV2},
		} {
			t.Run(state.name+"/"+tt.name, func(t *testing.T) {
				store := &fakeStore{}
				if tt.status != "" {
					store.runs = []domain.ReviewRun{{ID: "previous", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode,
						PRURL: "https://github.com/o/r/pull/1", TargetSHA: observedAutoHeadA, Status: tt.status, Verdict: tt.verdict, TriggerSource: domain.ReviewTriggerAuto}}
				}
				launcher := &fakeLauncher{handle: "review-mer-1"}
				prs := observedAutoPRAt(observedAutoHeadA)
				eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prs, fakeProjects{}, launcher)
				// The coordinator may have seen ready; the engine must use the latest stored fact.
				prs.prs[0].Draft = state.draft
				prs.prs[0].Mergeability = state.mergeability
				before := len(store.runs)
				res, err := triggerWithSource(context.Background(), eng, "mer-1", tt.harness, tt.config, domain.ReviewTriggerAuto)
				if store.upsertCalls != 0 {
					t.Fatalf("review upserts = %d, want 0", store.upsertCalls)
				}
				if err != nil || res.Created || len(res.CreatedRuns) != 0 || len(store.runs) != before || launcher.spawned || launcher.notified {
					t.Fatalf("ineligible PR created automatic work: result=%+v runs=%+v launcher=%+v error=%v", res, store.runs, launcher, err)
				}
			})
		}
	}
}

func TestAutoPushDraftDoesNotCreateReviewRun(t *testing.T) {
	store := &fakeStore{}
	launcher := &fakeLauncher{handle: "review-mer-1"}
	prs := prOnBranch("oldsha", "ao/mer-1/root")
	prs.prs[0].Draft = true
	eng := newEngineForTest(store, fakeSessions{rec: activeWorker(), ok: true}, prs, fakeProjects{}, launcher)
	res, err := eng.TriggerWithOptions(context.Background(), "mer-1", TriggerOptions{
		Source:        domain.ReviewTriggerAuto,
		PushTriggered: true,
		LocalHeads:    map[string]string{"ao/mer-1/root": "newsha"},
	})
	if err != nil || res.Created || len(res.CreatedRuns) != 0 || len(store.runs) != 0 || launcher.spawned || launcher.notified {
		t.Fatalf("draft push created automatic work: result=%+v runs=%+v error=%v", res, store.runs, err)
	}
}

func TestAutoTriggerDraftReadinessAndConcurrentDeduplication(t *testing.T) {
	store := &fakeStore{}
	launcher := &fakeLauncher{handle: "review-mer-1", alive: true}
	prs := observedAutoPRAt(observedAutoHeadA)
	prs.prs[0].Draft = true
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prs, fakeProjects{}, launcher)
	for _, sha := range []string{observedAutoHeadA, observedAutoHeadB} {
		prs.prs[0].HeadSHA = sha
		res, err := triggerWithSource(context.Background(), eng, "mer-1", "", domain.AgentConfig{}, domain.ReviewTriggerAuto)
		if err != nil || res.Created || len(store.runs) != 0 || launcher.spawned || launcher.notified {
			t.Fatalf("draft push created work: result=%+v runs=%+v error=%v", res, store.runs, err)
		}
	}
	prs.prs[0].Draft = false
	const n = 8
	var wg sync.WaitGroup
	results, errs := make([]TriggerResult, n), make([]error, n)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = triggerWithSource(context.Background(), eng, "mer-1", "", domain.AgentConfig{}, domain.ReviewTriggerAuto)
		}(i)
	}
	wg.Wait()
	created := 0
	for i, res := range results {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		if res.Created {
			created++
		}
	}
	if created != 1 || len(store.runs) != 1 || launcher.spawnCount != 1 || store.runs[0].TargetSHA != observedAutoHeadB {
		t.Fatalf("same-SHA readiness duplicated work: created=%d runs=%+v launcher=%+v", created, store.runs, launcher)
	}
	store.runs[0].Status, store.runs[0].Verdict = domain.ReviewRunComplete, domain.VerdictApproved
	prs.prs[0].Draft = true
	for _, sha := range []string{observedAutoHeadB, observedAutoHeadC} {
		prs.prs[0].HeadSHA = sha
		res, err := triggerWithSource(context.Background(), eng, "mer-1", "", domain.AgentConfig{}, domain.ReviewTriggerAuto)
		if err != nil || res.Created || len(store.runs) != 1 || launcher.spawnCount != 1 || launcher.notified {
			t.Fatalf("return to draft created work: result=%+v runs=%+v error=%v", res, store.runs, err)
		}
	}
}

func TestAutoTriggerReconcilesDeadDraftWithoutReplacement(t *testing.T) {
	for _, sha := range []string{observedAutoHeadA, observedAutoHeadB} {
		t.Run(sha, func(t *testing.T) {
			store := &fakeStore{
				review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, ReviewerHandleID: "review-mer-1"},
				runs: []domain.ReviewRun{{ID: "run-1", ReviewID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode,
					PRURL: "https://github.com/o/r/pull/1", TargetSHA: observedAutoHeadA, Status: domain.ReviewRunRunning}},
			}
			launcher := &fakeLauncher{alive: false, handle: "review-mer-1"}
			prs := observedAutoPRAt(sha)
			prs.prs[0].Draft = true
			eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prs, fakeProjects{}, launcher)
			res, err := triggerWithSource(context.Background(), eng, "mer-1", "", domain.AgentConfig{}, domain.ReviewTriggerAuto)
			if err != nil || res.Created || len(store.runs) != 1 || store.runs[0].Status != domain.ReviewRunCancelled {
				t.Fatalf("dead draft review was not reconciled: result=%+v runs=%+v error=%v", res, store.runs, err)
			}
			if !launcher.aliveChecked || launcher.spawned || launcher.notified {
				t.Fatalf("dead draft review launched replacement: %+v", launcher)
			}
		})
	}
}

func TestExplicitReviewSkipsDraftAndConflictingPRs(t *testing.T) {
	for _, source := range []domain.ReviewTriggerSource{domain.ReviewTriggerManual, domain.ReviewTriggerAgent} {
		for _, state := range []struct {
			name         string
			draft        bool
			mergeability domain.Mergeability
			reason       string
		}{
			{name: "draft", draft: true, reason: "is a draft; mark it Ready for review first"},
			{name: "conflicting", mergeability: domain.MergeConflicting, reason: "has merge conflicts; resolve them and push the updated head before review"},
		} {
			for _, rerun := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/rerun=%t", source, state.name, rerun), func(t *testing.T) {
					store := &fakeStore{}
					launcher := &fakeLauncher{handle: "review-mer-1", alive: true}
					prs := prAt("sha1")
					prs.prs[0].Draft = state.draft
					prs.prs[0].Mergeability = state.mergeability
					eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prs, fakeProjects{}, launcher)
					opts := TriggerOptions{Source: source, Rerun: rerun}
					res, err := eng.TriggerWithOptions(context.Background(), "mer-1", opts)
					if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), fmt.Sprintf("PR #%d %s", prs.prs[0].Number, state.reason)) {
						t.Fatalf("explicit review error = %v, want actionable %q", err, state.reason)
					}
					if res.Created || len(res.CreatedRuns) != 0 || len(store.runs) != 0 || store.upsertCalls != 0 || launcher.spawned || launcher.notified {
						t.Fatalf("explicit review started for ineligible PR: result=%+v runs=%+v launcher=%+v error=%v", res, store.runs, launcher, err)
					}
				})
			}
		}
	}
}

func TestBlockedPRReviewReasonPreservesMixedEligibleBatch(t *testing.T) {
	prs := []domain.PullRequest{
		withDraft(planPR("pr1", 1, "sha1")),
		withMergeability(planPR("pr2", 2, "sha2"), domain.MergeConflicting),
	}
	if got := blockedPRReviewReason(prs); !strings.Contains(got, "PR #1 is a draft") || !strings.Contains(got, "PR #2 has merge conflicts") {
		t.Fatalf("blocked batch reason = %q", got)
	}
	prs = append(prs, withMergeability(planPR("pr3", 3, "sha3"), domain.MergeBlocked))
	if got := blockedPRReviewReason(prs); got != "" {
		t.Fatalf("eligible batch was blocked: %q", got)
	}
}

func TestReviewResumesOnNewCleanHeadWithPendingCI(t *testing.T) {
	prs := prAt("sha1")
	prs.prs[0].Mergeability = domain.MergeConflicting
	store := &fakeStore{runs: []domain.ReviewRun{{
		ID: "approved-old", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode,
		PRURL: prs.prs[0].URL, TargetSHA: "sha1", Status: domain.ReviewRunComplete,
		Verdict: domain.VerdictApproved,
	}}}
	launcher := &fakeLauncher{handle: "review-mer-1"}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prs, fakeProjects{}, launcher)
	opts := TriggerOptions{Source: domain.ReviewTriggerManual}
	blocked, err := eng.TriggerWithOptions(context.Background(), "mer-1", opts)
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "has merge conflicts") || blocked.Created || launcher.spawned || len(store.runs) != 1 {
		t.Fatalf("conflicting head = %+v, error=%v, runs=%+v", blocked, err, store.runs)
	}
	prs.prs[0].HeadSHA = "sha2"
	prs.prs[0].Mergeability = domain.MergeMergeable
	prs.prs[0].CI = domain.CIPending
	started, err := eng.TriggerWithOptions(context.Background(), "mer-1", opts)
	if err != nil || !started.Created || started.Run.TargetSHA != "sha2" || len(store.runs) != 2 || !launcher.spawned {
		t.Fatalf("clean new head with pending CI = %+v, error=%v, runs=%+v", started, err, store.runs)
	}
}

func TestAutoTriggerReconcilesDeadReviewerBeforeRunningGate(t *testing.T) {
	pr1 := "https://github.com/o/r/pull/1"
	pr2 := "https://github.com/o/r/pull/2"
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, ReviewerHandleID: "review-mer-1"},
		runs: []domain.ReviewRun{{
			ID: "run-1", ReviewID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode,
			PRURL: pr1, TargetSHA: observedAutoHeadA, Status: domain.ReviewRunRunning,
		}},
	}
	launcher := &fakeLauncher{alive: false, handle: "review-mer-1"}
	prs := fakePRs{prs: []domain.PullRequest{
		{URL: pr1, Number: 1, HeadSHA: observedAutoHeadA, SessionID: "mer-1", Mergeability: domain.MergeBlocked},
		{URL: pr2, Number: 2, HeadSHA: observedAutoHeadB, SessionID: "mer-1", Mergeability: domain.MergeBlocked},
	}}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prs, fakeProjects{}, launcher)

	res, err := triggerWithSource(context.Background(), eng, "mer-1", domain.ReviewerClaudeCode, domain.AgentConfig{}, domain.ReviewTriggerAuto)
	if err != nil {
		t.Fatalf("TriggerWithSource: %v", err)
	}
	if !res.Created || res.Run.PRURL != pr2 {
		t.Fatalf("dead reviewer did not release pending PR: result=%+v", res)
	}
	if store.runs[0].Status != domain.ReviewRunCancelled || len(store.runs) != 2 {
		t.Fatalf("stale run was not reconciled before retry: %+v", store.runs)
	}
	if !launcher.aliveChecked || !launcher.spawned || launcher.notified {
		t.Fatalf("pending PR should launch a fresh reviewer: %+v", launcher)
	}
}

func TestAutoTriggerRevalidatesSessionPolicyUnderLock(t *testing.T) {
	tests := []struct {
		name       string
		mutate     func(*domain.SessionRecord)
		wantReason string
	}{
		{name: "disabled", mutate: func(worker *domain.SessionRecord) { worker.AutoReviewEnabled = false }, wantReason: "disabled"},
		{name: "active", mutate: func(worker *domain.SessionRecord) { worker.Activity.State = domain.ActivityActive }, wantReason: "not_idle"},
		{name: "idle threshold reset", mutate: func(worker *domain.SessionRecord) { worker.Activity.LastActivityAt = time.Unix(-59, 0).UTC() }, wantReason: "idle_threshold_not_met"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			worker := liveWorker()
			tt.mutate(&worker)
			store := &fakeStore{}
			launcher := &fakeLauncher{handle: "review-mer-1"}
			eng := newEngineForTest(store, fakeSessions{rec: worker, ok: true}, observedAutoPRAt(observedAutoHeadA), fakeProjects{}, launcher)

			result, err := triggerWithSource(context.Background(), eng, "mer-1", domain.ReviewerClaudeCode, domain.AgentConfig{}, domain.ReviewTriggerAuto)
			if err != nil {
				t.Fatalf("TriggerWithSource: %v", err)
			}
			if result.Created || result.SkipReason != tt.wantReason || len(store.runs) != 0 || launcher.spawned {
				t.Fatalf("result=%+v runs=%+v launcher=%+v", result, store.runs, launcher)
			}
		})
	}
}

func TestTriggerCreatesRunsForMultipleEligiblePRsWithOneReviewer(t *testing.T) {
	store := &fakeStore{}
	launcher := &fakeLauncher{handle: "review-mer-1"}
	prs := fakePRs{prs: []domain.PullRequest{
		{URL: "https://github.com/o/r/pull/1", Number: 1, HeadSHA: "sha1"},
		{URL: "https://github.com/o/r/pull/2", Number: 2, HeadSHA: "sha2"},
	}}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prs, fakeProjects{}, launcher)

	res, err := trigger(context.Background(), eng, "mer-1", "", domain.AgentConfig{})
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if !res.Created || len(res.CreatedRuns) != 2 || len(store.runs) != 2 {
		t.Fatalf("created batch = %+v runs=%+v", res, store.runs)
	}
	if res.CreatedRuns[0].BatchID == "" || res.CreatedRuns[0].BatchID != res.CreatedRuns[1].BatchID {
		t.Fatalf("created runs should share one batch id: %+v", res.CreatedRuns)
	}
	if launcher.spawnCount != 1 || len(launcher.handles) != 0 {
		t.Fatalf("expected one spawn and no extra notify, launcher=%+v", launcher)
	}
	if len(launcher.specs) != 1 {
		t.Fatalf("launch specs = %d, want 1: %+v", len(launcher.specs), launcher.specs)
	}
	spec := launcher.specs[0]
	if spec.BatchID != res.CreatedRuns[0].BatchID {
		t.Fatalf("launch spec batch id %q != created batch %q", spec.BatchID, res.CreatedRuns[0].BatchID)
	}
	if spec.ReviewIndex != 0 || len(spec.ReviewQueue) != 2 {
		t.Fatalf("spec queue context = index %d queue %+v", spec.ReviewIndex, spec.ReviewQueue)
	}
	if spec.ReviewQueue[0].PRURL != "https://github.com/o/r/pull/1" || spec.ReviewQueue[1].PRURL != "https://github.com/o/r/pull/2" {
		t.Fatalf("spec queue URLs = %+v", spec.ReviewQueue)
	}
	if store.review == nil || store.review.ReviewerHandleID != "review-mer-1" || store.review.PRURL != "" {
		t.Fatalf("review row = %+v, want shared handle and no behavioral pr_url", store.review)
	}
}

func TestTriggerWithPRURLReviewsOnlyThatPR(t *testing.T) {
	store := &fakeStore{}
	launcher := &fakeLauncher{handle: "review-mer-1"}
	prs := fakePRs{prs: []domain.PullRequest{
		{URL: "https://github.com/o/r/pull/1", Number: 1, HeadSHA: "sha1"},
		{URL: "https://github.com/o/r/pull/2", Number: 2, HeadSHA: "sha2"},
	}}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prs, fakeProjects{}, launcher)

	res, err := eng.TriggerWithOptions(context.Background(), "mer-1", TriggerOptions{PRURL: "https://github.com/o/r/pull/2"})
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if !res.Created || len(res.CreatedRuns) != 1 {
		t.Fatalf("created = %+v, want exactly one run", res.CreatedRuns)
	}
	if res.CreatedRuns[0].PRURL != "https://github.com/o/r/pull/2" || res.CreatedRuns[0].TargetSHA != "sha2" {
		t.Fatalf("run = %+v, want PR 2 at sha2", res.CreatedRuns[0])
	}
	if len(launcher.specs) != 1 || len(launcher.specs[0].ReviewQueue) != 1 {
		t.Fatalf("launch specs = %+v, want a one-PR queue", launcher.specs)
	}

	t.Run("unknown pr url", func(t *testing.T) {
		if _, err := eng.TriggerWithOptions(context.Background(), "mer-1", TriggerOptions{PRURL: "https://github.com/o/r/pull/9"}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("err = %v, want ErrInvalid", err)
		}
	})
}

func TestTriggerAllowsTwoPRsWithSameHeadSHA(t *testing.T) {
	store := &fakeStore{}
	launcher := &fakeLauncher{handle: "review-mer-1"}
	prs := fakePRs{prs: []domain.PullRequest{
		{URL: "https://github.com/o/r/pull/1", Number: 1, HeadSHA: "same"},
		{URL: "https://github.com/o/r/pull/2", Number: 2, HeadSHA: "same"},
	}}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prs, fakeProjects{}, launcher)

	res, err := trigger(context.Background(), eng, "mer-1", "", domain.AgentConfig{})
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if len(res.CreatedRuns) != 2 {
		t.Fatalf("created runs = %d, want 2: %+v", len(res.CreatedRuns), res.CreatedRuns)
	}
	if store.runs[0].PRURL == store.runs[1].PRURL || store.runs[0].TargetSHA != store.runs[1].TargetSHA {
		t.Fatalf("runs should differ by PR only: %+v", store.runs)
	}
}

func TestTriggerRerunsApprovedAndReusesRunningCurrentHead(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, ReviewerHandleID: "review-mer-1", AgentSessionID: "native-reviewer-1"},
		runs: []domain.ReviewRun{
			{ID: "approved", ReviewID: "rev-1", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved, CreatedAt: time.Unix(1, 0)},
			{ID: "running", ReviewID: "rev-1", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/2", TargetSHA: "sha2", Status: domain.ReviewRunRunning, CreatedAt: time.Unix(2, 0)},
		},
	}
	launcher := &fakeLauncher{alive: true}
	prs := fakePRs{prs: []domain.PullRequest{
		{URL: "https://github.com/o/r/pull/1", Number: 1, HeadSHA: "sha1"},
		{URL: "https://github.com/o/r/pull/2", Number: 2, HeadSHA: "sha2"},
	}}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prs, fakeProjects{}, launcher)

	res, err := trigger(context.Background(), eng, "mer-1", "", domain.AgentConfig{})
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if res.Created || len(res.CreatedRuns) != 0 {
		t.Fatalf("expected no rerun for the approved PR: res=%+v", res)
	}
	if launcher.notified || launcher.spawned {
		t.Fatalf("reviewer should not receive the approved PR rerun: %+v", launcher)
	}
	if launcher.preflighted {
		t.Fatal("expected preflight not to run")
	}
	if len(res.Reviews) != 2 || res.Reviews[0].Status != ReviewStateUpToDate || res.Reviews[1].Status != ReviewStateRunning {
		t.Fatalf("review states = %+v", res.Reviews)
	}
}

func TestTriggerRerunsChangesRequestedCurrentHead(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, ReviewerHandleID: "review-mer-1", AgentSessionID: "native-reviewer-1"},
		runs: []domain.ReviewRun{{
			ID: "changes", ReviewID: "rev-1", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1",
			Status: domain.ReviewRunComplete, Verdict: domain.VerdictChangesRequested, CreatedAt: time.Unix(1, 0),
		}},
	}
	launcher := &fakeLauncher{alive: true, handle: "review-mer-1"}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := trigger(context.Background(), eng, "mer-1", "", domain.AgentConfig{})
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if !res.Created || len(res.CreatedRuns) != 1 || !launcher.notified || launcher.spawned {
		t.Fatalf("expected changes_requested current head to rerun on same reviewer: res=%+v launcher=%+v", res, launcher)
	}
	if res.CreatedRuns[0].Harness != domain.ReviewerClaudeCode || res.CreatedRuns[0].TargetSHA != "sha1" {
		t.Fatalf("created run = %+v, want same-harness retry for sha1", res.CreatedRuns[0])
	}
}

func TestTriggerUsesConfiguredReviewerHarness(t *testing.T) {
	store := &fakeStore{}
	projects := fakeProjects{cfg: domain.ProjectConfig{Reviewers: []domain.ReviewerConfig{{Harness: domain.ReviewerHarness("greptile")}}}}
	launcher := &fakeLauncher{handle: "review-mer-1"}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), projects, launcher)

	res, err := trigger(context.Background(), eng, "mer-1", "", domain.AgentConfig{})
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if res.Run.Harness != domain.ReviewerHarness("greptile") || launcher.gotSpec.Harness != domain.ReviewerHarness("greptile") {
		t.Fatalf("harness not used: run=%+v spec=%+v", res.Run, launcher.gotSpec)
	}
}

func TestTriggerUsesSessionReviewerHarnessBeforeProjectDefault(t *testing.T) {
	store := &fakeStore{}
	projects := fakeProjects{cfg: domain.ProjectConfig{Reviewers: []domain.ReviewerConfig{{Harness: domain.ReviewerCodex}}}}
	launcher := &fakeLauncher{handle: "review-mer-1"}
	worker := liveWorker()
	worker.ReviewerHarness = domain.ReviewerOpenCodeV2
	eng := newEngineForTest(store, fakeSessions{rec: worker, ok: true}, prAt("sha1"), projects, launcher)

	res, err := trigger(context.Background(), eng, "mer-1", "", domain.AgentConfig{})
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if res.Run.Harness != domain.ReviewerOpenCodeV2 || launcher.gotSpec.Harness != domain.ReviewerOpenCodeV2 {
		t.Fatalf("session harness not used: run=%+v spec=%+v", res.Run, launcher.gotSpec)
	}
}

func TestTriggerRejectsBadWorkerState(t *testing.T) {
	t.Run("unknown worker", func(t *testing.T) {
		eng := newEngineForTest(&fakeStore{}, fakeSessions{ok: false}, prAt("sha1"), fakeProjects{}, &fakeLauncher{})
		if _, err := trigger(context.Background(), eng, "mer-1", "", domain.AgentConfig{}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("err = %v, want ErrNotFound", err)
		}
	})
	t.Run("no pr", func(t *testing.T) {
		eng := newEngineForTest(&fakeStore{}, fakeSessions{rec: liveWorker(), ok: true}, fakePRs{}, fakeProjects{}, &fakeLauncher{})
		if _, err := trigger(context.Background(), eng, "mer-1", "", domain.AgentConfig{}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("err = %v, want ErrInvalid", err)
		}
	})
}

func TestListReturnsHandleAndRuns(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, ReviewerHandleID: "review-mer-1", ReviewerActivityState: domain.ActivityIdle},
		runs:   []domain.ReviewRun{{ID: "run-1", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1"}},
	}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, &fakeLauncher{})
	got, err := eng.List(context.Background(), "mer-1")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if got.ReviewerHandleID != "review-mer-1" || got.ReviewerHarness != domain.ReviewerClaudeCode || got.ReviewerActivityState != domain.ActivityIdle || len(got.Runs) != 1 {
		t.Fatalf("list = %+v", got)
	}
}

func TestListMarksRunningReviewFailedWhenReviewerExited(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerPi, ReviewerHandleID: "review-mer-1", ReviewerActivityState: domain.ActivityActive},
		runs: []domain.ReviewRun{{
			ID: "run-1", ReviewID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerPi,
			PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: domain.ReviewRunRunning,
		}},
	}
	launcher := &fakeLauncher{alive: false}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	got, err := eng.List(context.Background(), "mer-1")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if !launcher.aliveChecked {
		t.Fatal("expected reviewer liveness probe")
	}
	if got.ReviewerActivityState != domain.ActivityExited {
		t.Fatalf("activity = %q, want exited", got.ReviewerActivityState)
	}
	if len(got.Runs) != 1 || got.Runs[0].Status != domain.ReviewRunFailed || got.Runs[0].Body != reviewerExitedBeforeSubmission {
		t.Fatalf("runs = %+v, want failed reviewer-exit result", got.Runs)
	}
}

func TestListMarksRunningReviewFailedWhenReviewerReportedExited(t *testing.T) {
	// The reviewer's supervisor reports state=exited for every process exit. That
	// report is launch-fenced proof of death: the pass must go terminal without
	// a liveness probe, or the PR card spins forever. It names no actor, so a
	// crashed harness and a pane the user stopped read the same.
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerPi, ReviewerHandleID: "review-mer-1", ReviewerActivityState: domain.ActivityExited},
		runs: []domain.ReviewRun{{
			ID: "run-1", ReviewID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerPi,
			PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: domain.ReviewRunRunning,
		}},
	}
	launcher := &fakeLauncher{alive: true}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	got, err := eng.List(context.Background(), "mer-1")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if launcher.aliveChecked {
		t.Fatal("exit report is proof of death; liveness probe must not run")
	}
	if got.ReviewerActivityState != domain.ActivityExited {
		t.Fatalf("activity = %q, want exited", got.ReviewerActivityState)
	}
	if len(got.Runs) != 1 || got.Runs[0].Status != domain.ReviewRunFailed || got.Runs[0].Body != reviewerExitedBeforeSubmission {
		t.Fatalf("runs = %+v, want failed %q result: an exit report is not evidence of a user stop", got.Runs, reviewerExitedBeforeSubmission)
	}
}

// TestReviewerStopCausesStayDistinct keeps the three ways a pass ends without
// a result apart (fork #616): only an explicit cancel names the user.
func TestReviewerStopCausesStayDistinct(t *testing.T) {
	ctx := context.Background()
	seed := func() *fakeStore {
		return &fakeStore{
			review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerPi, ReviewerHandleID: "review-mer-1", ReviewerLaunchID: "launch-1"},
			runs: []domain.ReviewRun{{
				ID: "run-1", ReviewID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerPi,
				PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: domain.ReviewRunRunning,
			}},
		}
	}

	t.Run("explicit cancel", func(t *testing.T) {
		store, launcher := seed(), &fakeLauncher{alive: true}
		eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)
		if _, err := eng.Cancel(ctx, "mer-1"); err != nil {
			t.Fatalf("Cancel: %v", err)
		}
		if !launcher.cancelled || store.runs[0].Status != domain.ReviewRunCancelled || store.runs[0].Body != "cancelled by user" {
			t.Fatalf("cancel = launcher %+v run %+v, want cancelled by user", launcher, store.runs[0])
		}
	})

	t.Run("launch failure", func(t *testing.T) {
		store := seed()
		store.runs[0].Status, store.runs[0].Body = domain.ReviewRunFailed, reviewerExitedBeforeSubmission
		store.review.ReviewerActivityState = domain.ActivityExited
		eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, &fakeLauncher{spawnErr: errors.New("reviewer runtime: host unavailable")})
		if _, err := trigger(ctx, eng, "mer-1", domain.ReviewerPi, domain.AgentConfig{}); err == nil || !strings.Contains(err.Error(), "launch reviewer: reviewer runtime: host unavailable") {
			t.Fatalf("trigger err = %v, want the launch failure", err)
		}
		if store.runs[1].Status != domain.ReviewRunFailed || !strings.Contains(store.runs[1].Body, "launch reviewer:") {
			t.Fatalf("run = %+v, want failed with the launch failure as its cause", store.runs[1])
		}
	})

	t.Run("process exit", func(t *testing.T) {
		store := seed()
		store.review.ReviewerActivityState = domain.ActivityExited
		eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, &fakeLauncher{})
		got, err := eng.List(ctx, "mer-1")
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if got.Runs[0].Status != domain.ReviewRunFailed || got.Runs[0].Body != reviewerExitedBeforeSubmission {
			t.Fatalf("run = %+v, want failed %q: an exit alone names no actor", got.Runs[0], reviewerExitedBeforeSubmission)
		}
	})
}

// TestRerunDoesNotInheritLateExitOfPreviousLaunch pins fork #616: until the
// fresh spawn claims its own launch id, the row still carries the previous
// launch's, so that launch's late exit report passes the activity fence. The
// new pass must start on its own activity, not on the previous launch's exit.
func TestRerunDoesNotInheritLateExitOfPreviousLaunch(t *testing.T) {
	ctx := context.Background()
	st := newSQLiteReviewStore(t)
	worker := liveWorker()
	seedReviewWorker(t, st, worker)
	now := time.Now().UTC().Truncate(time.Second)
	if err := st.UpsertReview(ctx, domain.Review{
		ID: "rev-1", SessionID: worker.ID, ProjectID: worker.ProjectID, Harness: domain.ReviewerClaudeCode,
		ReviewerHandleID: "ptyhost-v1:review-mer-1", ReviewerLaunchID: "launch-old",
		ReviewerActivityState: domain.ActivityExited, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("upsert exited review: %v", err)
	}
	if err := st.InsertReviewRun(ctx, domain.ReviewRun{
		ID: "run-old", ReviewID: "rev-1", SessionID: worker.ID, Harness: domain.ReviewerClaudeCode,
		PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: domain.ReviewRunFailed, Verdict: domain.VerdictNone,
		Body: reviewerExitedBeforeSubmission, CreatedAt: now,
	}); err != nil {
		t.Fatalf("insert previous run: %v", err)
	}
	launcher := &fakeLauncher{handle: "ptyhost-v1:review-mer-1", onPreflight: func() {
		updated, err := st.UpdateReviewActivity(ctx, "rev-1", domain.ActivityExited, "", "launch-old")
		if err != nil || !updated {
			t.Fatalf("late exit report of the previous launch: updated=%v err=%v", updated, err)
		}
	}}
	eng := newEngineForTest(st, fakeSessions{rec: worker, ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := trigger(ctx, eng, worker.ID, "", domain.AgentConfig{})
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if !res.Created || res.Run.ID == "run-old" || res.Run.Status != domain.ReviewRunRunning {
		t.Fatalf("trigger = %+v, want a fresh running pass", res.Run)
	}
	got, err := eng.List(ctx, worker.ID)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if got.ReviewerActivityState == domain.ActivityExited {
		t.Fatalf("new launch inherited the previous launch's exit: activity=%q", got.ReviewerActivityState)
	}
	saved, _, err := st.GetReviewRun(ctx, res.Run.ID)
	if err != nil {
		t.Fatalf("get new run: %v", err)
	}
	if saved.Status != domain.ReviewRunRunning || saved.Verdict != domain.VerdictNone {
		t.Fatalf("new run = %+v, want still running on a fresh launch", saved)
	}
}

// TestTriggerRollbackRestoresPreviousReviewerActivity pins the other half of
// the fresh launch's row write: when the spawn fails, the rollback puts the
// previous reviewer back with the activity it had before the trigger. Restored
// as active, a reviewer that had exited is listed as a live pane with no pass
// left to correct it.
func TestTriggerRollbackRestoresPreviousReviewerActivity(t *testing.T) {
	ctx := context.Background()
	st := newSQLiteReviewStore(t)
	worker := liveWorker()
	seedReviewWorker(t, st, worker)
	now := time.Now().UTC().Truncate(time.Second)
	if err := st.UpsertReview(ctx, domain.Review{
		ID: "rev-1", SessionID: worker.ID, ProjectID: worker.ProjectID, Harness: domain.ReviewerClaudeCode,
		ReviewerHandleID: "review-mer-1", ReviewerLaunchID: "launch-old",
		ReviewerActivityState: domain.ActivityExited, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("upsert exited review: %v", err)
	}
	launcher := &fakeLauncher{handle: "review-mer-1", spawnErr: errors.New("reviewer runtime: host unavailable")}
	eng := newEngineForTest(st, fakeSessions{rec: worker, ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	if _, err := trigger(ctx, eng, worker.ID, "", domain.AgentConfig{}); err == nil {
		t.Fatal("Trigger succeeded although the spawn failed")
	}
	got, err := eng.List(ctx, worker.ID)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if got.ReviewerActivityState != domain.ActivityExited || len(got.ActiveReviewers) != 0 {
		t.Fatalf("after the failed spawn activity=%q active=%+v, want the exited reviewer left as it was before the trigger", got.ReviewerActivityState, got.ActiveReviewers)
	}
	saved, ok, err := st.GetReviewBySessionAndHarness(ctx, worker.ID, domain.ReviewerClaudeCode)
	if err != nil || !ok {
		t.Fatalf("get rolled back review: ok=%v err=%v", ok, err)
	}
	if saved.ReviewerHandleID != "review-mer-1" || saved.ReviewerLaunchID != "launch-old" {
		t.Fatalf("rolled back review = %+v, want the previous handle and launch", saved)
	}
}

func TestTriggerAfterUserStopStartsNewRunningRun(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerPi, ReviewerHandleID: "review-mer-1", ReviewerActivityState: domain.ActivityExited},
		runs: []domain.ReviewRun{{
			ID: "run-1", ReviewID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerPi,
			PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: domain.ReviewRunRunning,
		}},
	}
	launcher := &fakeLauncher{handle: "review-mer-1"}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	if _, err := eng.List(context.Background(), "mer-1"); err != nil {
		t.Fatalf("List: %v", err)
	}
	if store.runs[0].Status != domain.ReviewRunFailed || store.runs[0].Body != reviewerExitedBeforeSubmission {
		t.Fatalf("stopped run = %+v, want failed before retrigger", store.runs[0])
	}
	res, err := trigger(context.Background(), eng, "mer-1", "", domain.AgentConfig{})
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if !res.Created || len(store.runs) != 2 {
		t.Fatalf("trigger = %+v, want a new pass; runs = %+v", res, store.runs)
	}
	if store.runs[1].Status != domain.ReviewRunRunning {
		t.Fatalf("new run = %+v, want running", store.runs[1])
	}
	// The creating trigger resets the row to active before inserting the run
	// (TriggerWithOptions upserts ActivityActive ahead of InsertReviewRun), so
	// the exited report of the stopped generation must not fail the fresh one
	// on the first List before the new generation's first activity hook.
	got, err := eng.List(context.Background(), "mer-1")
	if err != nil {
		t.Fatalf("List after retrigger: %v", err)
	}
	if got.ReviewerActivityState != domain.ActivityActive {
		t.Fatalf("activity after retrigger = %q, want active", got.ReviewerActivityState)
	}
	if len(got.Runs) != 2 {
		t.Fatalf("runs after retrigger = %+v, want both passes", got.Runs)
	}
	for _, run := range got.Runs {
		if run.ID == "run-1" {
			continue
		}
		if run.Status != domain.ReviewRunRunning {
			t.Fatalf("fresh run after retrigger = %+v, want still running", run)
		}
	}
}

func TestListDoesNotTreatReviewerProbeFailureAsExit(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerPi, ReviewerHandleID: "review-mer-1", ReviewerActivityState: domain.ActivityActive},
		runs: []domain.ReviewRun{{
			ID: "run-1", ReviewID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerPi,
			PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: domain.ReviewRunRunning,
		}},
	}
	launcher := &fakeLauncher{aliveErr: errors.New("runtime probe unavailable")}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	got, err := eng.List(context.Background(), "mer-1")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if got.ReviewerActivityState != domain.ActivityActive || len(got.Runs) != 1 || got.Runs[0].Status != domain.ReviewRunRunning {
		t.Fatalf("list = %+v, want unchanged active review", got)
	}
}

func TestSweepDaemonRestartOrphansFailsDeadCarrierRuns(t *testing.T) {
	store := orphanSweepStore()
	launcher := &fakeLauncher{alive: false}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	if err := eng.SweepDaemonRestartOrphans(context.Background()); err != nil {
		t.Fatalf("SweepDaemonRestartOrphans: %v", err)
	}
	if !launcher.aliveChecked {
		t.Fatal("expected reviewer liveness probe")
	}
	if store.runs[0].Status != domain.ReviewRunFailed || store.runs[0].Body != reviewerExitedBeforeSubmission {
		t.Fatalf("run = %+v, want failed with reviewer-exit reason", store.runs[0])
	}
	if store.review == nil || store.review.ReviewerActivityState != domain.ActivityExited {
		t.Fatalf("review = %+v, want exited activity state", store.review)
	}
}

func TestSweepDaemonRestartOrphansLeavesLiveCarrierRuns(t *testing.T) {
	store := orphanSweepStore()
	launcher := &fakeLauncher{alive: true}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	if err := eng.SweepDaemonRestartOrphans(context.Background()); err != nil {
		t.Fatalf("SweepDaemonRestartOrphans: %v", err)
	}
	if store.runs[0].Status != domain.ReviewRunRunning || store.review.ReviewerActivityState != domain.ActivityActive {
		t.Fatalf("run = %+v activity = %q, want untouched running pass", store.runs[0], store.review.ReviewerActivityState)
	}
}

func TestSweepDaemonRestartOrphansTreatsProbeFailureAsUnknown(t *testing.T) {
	store := orphanSweepStore()
	launcher := &fakeLauncher{aliveErr: errors.New("runtime probe unavailable")}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	if err := eng.SweepDaemonRestartOrphans(context.Background()); err != nil {
		t.Fatalf("SweepDaemonRestartOrphans: %v", err)
	}
	if store.runs[0].Status != domain.ReviewRunRunning || store.review.ReviewerActivityState != domain.ActivityActive {
		t.Fatalf("run = %+v activity = %q, want untouched pass on inconclusive probe", store.runs[0], store.review.ReviewerActivityState)
	}
}

func TestTriggerAfterOrphanSweepStartsNewRun(t *testing.T) {
	store := orphanSweepStore()
	launcher := &fakeLauncher{alive: false, handle: "review-mer-1"}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	if err := eng.SweepDaemonRestartOrphans(context.Background()); err != nil {
		t.Fatalf("SweepDaemonRestartOrphans: %v", err)
	}
	res, err := trigger(context.Background(), eng, "mer-1", "", domain.AgentConfig{})
	if err != nil {
		t.Fatalf("Trigger after sweep: %v", err)
	}
	if !res.Created || res.Run.Status != domain.ReviewRunRunning {
		t.Fatalf("result = %+v, want a new running run", res)
	}
}

// orphanSweepStore seeds the daemon-crash shape: a review row that was active
// with a live-looking handle when the daemon died, and a run still saying
// running with nobody behind it.
func orphanSweepStore() *fakeStore {
	return &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerPi, ReviewerHandleID: "review-mer-1", ReviewerActivityState: domain.ActivityActive},
		runs: []domain.ReviewRun{{
			ID: "run-1", ReviewID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerPi,
			PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: domain.ReviewRunRunning,
		}},
	}
}

// TestSweepDaemonRestartOrphansEndToEnd exercises the sweep against the real
// SQLite store, including the running-run candidate query.
func TestSweepDaemonRestartOrphansEndToEnd(t *testing.T) {
	ctx := context.Background()
	store := newSQLiteReviewStore(t)
	worker := liveWorker()
	worker.ReviewerHarness = domain.ReviewerCodex
	seedReviewWorker(t, store, worker)
	now := time.Now().UTC()
	review := domain.Review{ID: "rev-e2e", SessionID: worker.ID, ProjectID: worker.ProjectID, Harness: domain.ReviewerCodex,
		InterfaceMode: domain.ReviewerInterfaceTUI, ReviewerHandleID: "review-mer-1", ReviewerLaunchID: "launch-1",
		ReviewerActivityState: domain.ActivityActive, CreatedAt: now, UpdatedAt: now}
	if err := store.UpsertReview(ctx, review); err != nil {
		t.Fatal(err)
	}
	run := domain.ReviewRun{ID: "run-e2e", ReviewID: review.ID, SessionID: worker.ID, Harness: review.Harness,
		PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: domain.ReviewRunRunning, CreatedAt: now}
	if err := store.InsertReviewRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	launcher := &fakeLauncher{alive: false}
	eng := newEngineForTest(store, fakeSessions{rec: worker, ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	if err := eng.SweepDaemonRestartOrphans(ctx); err != nil {
		t.Fatalf("SweepDaemonRestartOrphans: %v", err)
	}
	saved, _, err := store.GetReviewRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Status != domain.ReviewRunFailed || saved.Body != reviewerExitedBeforeSubmission {
		t.Fatalf("run = %+v, want failed with reviewer-exit reason", saved)
	}
}

// TestRestoreReviewerFailsDeadLaunchRunningRuns pins the restore-side hole:
// relaunching a reviewer whose previous launch was confirmed dead must fail
// the dead launch's unfinished passes instead of leaving them running against
// a fresh idle pane.
func TestRestoreReviewerFailsDeadLaunchRunningRuns(t *testing.T) {
	ctx := context.Background()
	store := newSQLiteReviewStore(t)
	worker := liveWorker()
	worker.ReviewerHarness = domain.ReviewerCodex
	seedReviewWorker(t, store, worker)
	now := time.Now().UTC()
	review := domain.Review{ID: "rev-restore", SessionID: worker.ID, ProjectID: worker.ProjectID, Harness: domain.ReviewerCodex,
		InterfaceMode: domain.ReviewerInterfaceTUI, ReviewerHandleID: "old-pane", ReviewerLaunchID: "old-launch",
		ReviewerActivityState: domain.ActivityActive, CreatedAt: now, UpdatedAt: now}
	if err := store.UpsertReview(ctx, review); err != nil {
		t.Fatal(err)
	}
	run := domain.ReviewRun{ID: "run-restore", ReviewID: review.ID, SessionID: worker.ID, Harness: review.Harness,
		PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: domain.ReviewRunRunning, CreatedAt: now}
	if err := store.InsertReviewRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	launcher := &fakeLauncher{handle: "new-pane"}
	eng := newEngineForTest(store, fakeSessions{rec: worker, ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := eng.RestoreReviewer(ctx, worker.ID)
	if err != nil {
		t.Fatalf("RestoreReviewer: %v", err)
	}
	if !res.Restored || res.ReviewerHandleID != "new-pane" {
		t.Fatalf("result = %+v, want restored new-pane reviewer", res)
	}
	saved, _, err := store.GetReviewRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Status != domain.ReviewRunFailed || saved.Body != reviewerExitedBeforeSubmission {
		t.Fatalf("run = %+v, want failed with reviewer-exit reason", saved)
	}
}

func TestListReturnsActiveOneShotOverrideHandle(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerOpenCodeV2, ReviewerHandleID: "opencode-pane"},
		runs: []domain.ReviewRun{{
			ID:        "run-1",
			SessionID: "mer-1",
			Harness:   domain.ReviewerOpenCodeV2,
			PRURL:     "https://github.com/o/r/pull/1",
			TargetSHA: "sha1",
			Status:    domain.ReviewRunRunning,
		}},
	}
	worker := liveWorker()
	worker.ReviewerHarness = domain.ReviewerCodex
	eng := newEngineForTest(store, fakeSessions{rec: worker, ok: true}, prAt("sha1"), fakeProjects{}, &fakeLauncher{})

	got, err := eng.List(context.Background(), "mer-1")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if got.ReviewerHandleID != "opencode-pane" || got.ReviewerHarness != domain.ReviewerOpenCodeV2 {
		t.Fatalf("list = %+v, want active opencode override handle", got)
	}
}

func TestTriggerPreflightFailureRecordsFailedRun(t *testing.T) {
	store := &fakeStore{}
	launcher := &fakeLauncher{preflightErr: fmt.Errorf("codex: %w", ports.ErrAgentBinaryNotFound)}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	_, err := trigger(context.Background(), eng, "mer-1", "", domain.AgentConfig{})
	if err == nil {
		t.Fatal("expected error from preflight, got nil")
	}
	if !errors.Is(err, ports.ErrAgentBinaryNotFound) {
		t.Fatalf("err = %v, want wrapped ErrAgentBinaryNotFound", err)
	}
	if !launcher.preflighted {
		t.Fatal("expected Preflight to be called")
	}
	if launcher.spawned {
		t.Fatal("expected no spawn attempt when preflight fails")
	}
	if len(store.runs) != 1 {
		t.Fatalf("expected 1 review run (failed), got %d", len(store.runs))
	}
	run := store.runs[0]
	if run.Status != domain.ReviewRunFailed || run.Verdict != domain.VerdictNone {
		t.Fatalf("run = %+v, want failed with no verdict", run)
	}
	if !strings.Contains(run.Body, "codex") || !strings.Contains(run.Body, ports.ErrAgentBinaryNotFound.Error()) {
		t.Fatalf("run body = %q, want preflight cause", run.Body)
	}
}

func TestTriggerProceedsNormallyAfterSuccessfulPreflight(t *testing.T) {
	store := &fakeStore{}
	launcher := &fakeLauncher{handle: "review-mer-1"}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	res, err := trigger(context.Background(), eng, "mer-1", "", domain.AgentConfig{})
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if !launcher.preflighted {
		t.Fatal("expected Preflight to be called")
	}
	if !res.Created || res.ReviewerHandleID != "review-mer-1" {
		t.Fatalf("result = %+v", res)
	}
	if !launcher.spawned {
		t.Fatal("expected spawn after successful preflight")
	}
	if len(store.runs) != 1 {
		t.Fatalf("expected 1 review run, got %d", len(store.runs))
	}
}

func TestChatConfigReplacementStopsOldFenceAndStartsFreshProvider(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint("launchFailure=", fail), func(t *testing.T) {
			old := domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex, ReviewerHandleID: "review-chat:rev-1", InterfaceMode: domain.ReviewerInterfaceChat, ProviderConversationID: "old-thread", AgentSessionID: "old-thread", ControllerGeneration: "old-generation"}
			store := &fakeStore{review: &old, reviews: map[domain.ReviewerHarness]domain.Review{domain.ReviewerCodex: old}, runs: []domain.ReviewRun{{ID: "run-1", ReviewID: old.ID, SessionID: "mer-1", Harness: domain.ReviewerCodex, PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: domain.ReviewRunRunning}}}
			launcher := &fakeLauncher{interfaceMode: domain.ReviewerInterfaceChat, alive: true, handle: "review-chat:rev-1"}
			launcher.onSpawn = func(spec LaunchSpec) {
				if !launcher.destroyed {
					t.Fatal("old Chat still alive during configuration replacement")
				}
				if spec.ProviderConversationID != "" || spec.AgentSessionID != "" {
					t.Fatalf("config replacement resumed old provider: %+v", spec)
				}
				if spec.AgentConfig.Model != "model-B" || spec.AgentConfig.Effort != "high" {
					t.Fatalf("replacement config: %+v", spec.AgentConfig)
				}
			}
			if fail {
				launcher.spawnErr = errors.New("new model unavailable")
			}
			worker := liveWorker()
			worker.ReviewerHarness = domain.ReviewerCodex
			worker.ReviewerConfig = domain.AgentConfig{Model: "model-A"}
			eng := newEngineForTest(store, fakeSessions{rec: worker, ok: true}, prAt("sha1"), fakeProjects{}, launcher)
			_, err := triggerWithSourceAndMode(context.Background(), eng, worker.ID, domain.ReviewerCodex, domain.AgentConfig{Model: "model-B", Effort: "high"}, domain.ReviewTriggerManual, domain.ReviewerInterfaceChat)
			if fail {
				if err == nil {
					t.Fatal("expected failed replacement")
				}
				if store.runs[0].Status != domain.ReviewRunFailed || store.review.ControllerGeneration != "" || store.review.ReviewerActivityState != domain.ActivityExited || store.review.ProviderConversationID != "old-thread" {
					t.Fatalf("failed replacement lost truthful saved surface: review=%+v runs=%+v", store.review, store.runs)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestExplicitRerunStartsFreshPassAndReusesAnActivePass(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, ReviewerHandleID: "review-mer-1", AgentSessionID: "native-reviewer-1"},
		runs:   []domain.ReviewRun{{ID: "approved", ReviewID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved}},
	}
	launcher := &fakeLauncher{alive: true, handle: "review-mer-1"}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)
	opts := TriggerOptions{Rerun: true}
	res, err := eng.TriggerWithOptions(context.Background(), "mer-1", opts)
	if err != nil || !res.Created || res.Run.ID == "approved" || len(store.runs) != 2 || !launcher.notified {
		t.Fatalf("rerun = %+v runs=%+v launcher=%+v error=%v", res, store.runs, launcher, err)
	}
	if store.runs[0].Status != domain.ReviewRunComplete || store.runs[0].Verdict != domain.VerdictApproved {
		t.Fatal("previous verdict changed")
	}
	launcher.notified = false
	again, err := eng.TriggerWithOptions(context.Background(), "mer-1", opts)
	if err != nil || again.Created || len(store.runs) != 2 || launcher.notified {
		t.Fatalf("active rerun duplicated: %+v %v", again, err)
	}
	if _, err := eng.TriggerWithOptions(context.Background(), "mer-1", TriggerOptions{Source: domain.ReviewTriggerAuto, Rerun: true}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("automatic rerun error = %v", err)
	}
}

func (f *fakeStore) ArchiveReviewsBySession(_ context.Context, id domain.SessionID, now time.Time) error {
	for harness, review := range f.reviews {
		if review.SessionID == id {
			review.IsArchived = true
			review.ReviewerHandleID = ""
			review.ControllerGeneration = ""
			review.ReviewerLaunchID = ""
			review.ReviewerActivityState = domain.ActivityExited
			review.UpdatedAt = now
			f.reviews[harness] = review
		}
	}
	if f.review != nil && f.review.SessionID == id {
		f.review.IsArchived = true
		f.review.ReviewerHandleID = ""
		f.review.ControllerGeneration = ""
		f.review.ReviewerLaunchID = ""
		f.review.ReviewerActivityState = domain.ActivityExited
	}
	return nil
}

func TestArchiveReviewerHidesSurfaceAndPreservesHistoryUntilNewReview(t *testing.T) {
	for _, mode := range []domain.ReviewerInterfaceMode{domain.ReviewerInterfaceChat, domain.ReviewerInterfaceTUI} {
		t.Run(string(mode), func(t *testing.T) {
			ctx := context.Background()
			store := newSQLiteReviewStore(t)
			worker := liveWorker()
			worker.ReviewerHarness = domain.ReviewerCodex
			seedReviewWorker(t, store, worker)
			now := time.Now().UTC()
			review := domain.Review{ID: "archive-review", SessionID: worker.ID, ProjectID: worker.ProjectID, Harness: domain.ReviewerCodex,
				InterfaceMode: mode, ReviewerHandleID: "reviewer-pane", CreatedAt: now, UpdatedAt: now}
			if err := store.UpsertReview(ctx, review); err != nil {
				t.Fatal(err)
			}
			if mode == domain.ReviewerInterfaceChat {
				conversation, err := store.CreateReviewConversation(ctx, "archive-conversation", review.ID, worker.ProjectID, worker.ID, now)
				if err != nil {
					t.Fatal(err)
				}
				if claimed, err := store.ClaimReviewChatController(ctx, review.ID, "provider-1", "generation-1", now); err != nil || !claimed {
					t.Fatalf("claim: %v %v", claimed, err)
				}
				if created, err := store.AppendReviewUserMessage(ctx, conversation.ID, worker.ID, review.ID, "generation-1", domain.ConversationMessage{ID: "archive-message", Text: "Keep this history", Origin: domain.MessageOriginHuman}, "archive-turn", now); err != nil || !created {
					t.Fatalf("message: %v %v", created, err)
				}
				if err := store.BindTurnToProvider(ctx, "archive-turn", "provider-turn", now); err != nil {
					t.Fatal(err)
				}
				if err := store.UpsertActivity(ctx, conversation.ID, "provider-turn", domain.ConversationActivity{ID: "approval", Kind: domain.ActivityKindApproval, Status: domain.ActivityStatusPending, RequestID: "approval-1"}, now); err != nil {
					t.Fatal(err)
				}
			}
			complete := domain.ReviewRun{ID: "complete", ReviewID: review.ID, SessionID: worker.ID, Harness: review.Harness, PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved, Body: "Saved verdict", CreatedAt: now}
			running := complete
			running.ID = "running"
			running.TargetSHA = "sha2"
			running.Status = domain.ReviewRunRunning
			running.Verdict = domain.VerdictNone
			running.Body = ""
			for _, run := range []domain.ReviewRun{complete, running} {
				if err := store.InsertReviewRun(ctx, run); err != nil {
					t.Fatal(err)
				}
			}
			launcher := &fakeLauncher{interfaceMode: mode, handle: "new-reviewer"}
			engine := newEngineForTest(store, fakeSessions{rec: worker, ok: true}, prAt("sha3"), fakeProjects{}, launcher)
			if err := engine.ArchiveReviewer(ctx, worker.ID); err != nil {
				t.Fatal(err)
			}
			saved, _, err := store.GetReviewByID(ctx, review.ID)
			if err != nil || !saved.IsArchived || saved.ControllerGeneration != "" || saved.ReviewerHandleID != "" {
				t.Fatalf("archived row: %+v, %v", saved, err)
			}
			list, err := engine.List(ctx, worker.ID)
			if err != nil || list.ReviewerSurface.ReviewID != "" || list.ReviewerHandleID != "" || len(list.Runs) != 2 {
				t.Fatalf("archived list: %+v, %v", list, err)
			}
			preserved, _, _ := store.GetReviewRun(ctx, complete.ID)
			cancelled, _, _ := store.GetReviewRun(ctx, running.ID)
			if preserved.Body != complete.Body || preserved.Verdict != complete.Verdict || preserved.Status != complete.Status || cancelled.Status != domain.ReviewRunCancelled {
				t.Fatalf("saved results: %+v %+v", preserved, cancelled)
			}
			if mode == domain.ReviewerInterfaceChat {
				snapshot, err := store.LoadConversationSnapshot(ctx, "archive-conversation")
				if err != nil || len(snapshot.Messages) != 1 || snapshot.Messages[0].Text != "Keep this history" || snapshot.Turns[0].State != domain.TurnStateFailed || snapshot.Activities[0].Status != domain.ActivityStatusFailed {
					t.Fatalf("saved conversation: %+v, %v", snapshot, err)
				}
				if claimed, err := store.ClaimReviewChatController(ctx, review.ID, "provider-1", "late-generation", now); err != nil || claimed {
					t.Fatalf("archived controller claimed: %v %v", claimed, err)
				}
			}
			// Simulate recovery with a fresh engine; archived reviewers must stay closed.
			nextLauncher := &fakeLauncher{interfaceMode: mode, handle: "new-reviewer"}
			if mode == domain.ReviewerInterfaceChat {
				nextLauncher.onSpawn = func(LaunchSpec) {
					if claimed, err := store.ClaimReviewChatController(ctx, review.ID, "provider-1", "new-generation", now); err != nil || !claimed {
						t.Fatalf("new review could not claim controller: %v %v", claimed, err)
					}
				}
			}
			next := newEngineForTest(store, fakeSessions{rec: worker, ok: true}, prAt("sha3"), fakeProjects{}, nextLauncher)
			if err := next.RecoverChatReviewers(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := next.RestoreReviewer(ctx, worker.ID); err != nil {
				t.Fatal(err)
			}
			if nextLauncher.spawned || nextLauncher.restored {
				t.Fatal("archived reviewer resurrected during recovery")
			}
			result, err := trigger(ctx, next, worker.ID, review.Harness, domain.AgentConfig{})
			if err != nil || !result.Created || result.ReviewerSurface.ReviewID != review.ID {
				t.Fatalf("new review: %+v, %v", result, err)
			}
			reopened, _, err := store.GetReviewByID(ctx, review.ID)
			if err != nil || reopened.IsArchived {
				t.Fatalf("reopened row: %+v, %v", reopened, err)
			}
		})
	}
}

func TestTriggerAlreadyReviewedHeadKeepsReviewerArchived(t *testing.T) {
	for _, mode := range []domain.ReviewerInterfaceMode{domain.ReviewerInterfaceChat, domain.ReviewerInterfaceTUI} {
		t.Run(string(mode), func(t *testing.T) {
			ctx := context.Background()
			store := newSQLiteReviewStore(t)
			worker := liveWorker()
			worker.ReviewerHarness = domain.ReviewerCodex
			seedReviewWorker(t, store, worker)
			now := time.Now().UTC()
			review := domain.Review{ID: "archive-review", SessionID: worker.ID, ProjectID: worker.ProjectID,
				Harness: domain.ReviewerCodex, InterfaceMode: mode, ReviewerHandleID: "old-pane", CreatedAt: now, UpdatedAt: now}
			if err := store.UpsertReview(ctx, review); err != nil {
				t.Fatal(err)
			}
			run := domain.ReviewRun{ID: "approved", ReviewID: review.ID, SessionID: worker.ID, Harness: review.Harness,
				PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: domain.ReviewRunComplete,
				Verdict: domain.VerdictApproved, Body: "Saved verdict", CreatedAt: now}
			if err := store.InsertReviewRun(ctx, run); err != nil {
				t.Fatal(err)
			}
			launcher := &fakeLauncher{interfaceMode: mode, handle: "new-pane"}
			engine := newEngineForTest(store, fakeSessions{rec: worker, ok: true}, prAt("sha1"), fakeProjects{}, launcher)
			if err := engine.ArchiveReviewer(ctx, worker.ID); err != nil {
				t.Fatal(err)
			}
			result, err := trigger(ctx, engine, worker.ID, review.Harness, domain.AgentConfig{})
			if err != nil || result.Created || result.ReviewerSurface.ReviewID != "" || result.ReviewerHandleID != "" {
				t.Fatalf("no-op trigger reopened reviewer: %+v, %v", result, err)
			}
			if launcher.spawned || launcher.notified || len(result.Runs) != 1 || result.Runs[0].ID != run.ID {
				t.Fatalf("no-op launched work or changed history: launcher=%+v runs=%+v", launcher, result.Runs)
			}
			saved, _, err := store.GetReviewByID(ctx, review.ID)
			if err != nil || !saved.IsArchived || saved.ReviewerHandleID != "" || saved.ReviewerActivityState != domain.ActivityExited {
				t.Fatalf("archive flag lost: %+v, %v", saved, err)
			}
			list, err := engine.List(ctx, worker.ID)
			if err != nil || list.ReviewerSurface.ReviewID != "" || list.Runs[0].Body != run.Body {
				t.Fatalf("subsequent list reopened reviewer or lost verdict: %+v, %v", list, err)
			}
		})
	}
}

func TestFailedReviewLaunchKeepsArchivedReviewerHidden(t *testing.T) {
	for _, mode := range []domain.ReviewerInterfaceMode{domain.ReviewerInterfaceChat, domain.ReviewerInterfaceTUI} {
		t.Run(string(mode), func(t *testing.T) {
			ctx := context.Background()
			store := newSQLiteReviewStore(t)
			worker := liveWorker()
			worker.ReviewerHarness = domain.ReviewerCodex
			seedReviewWorker(t, store, worker)
			now := time.Now().UTC()
			old := domain.Review{ID: "rev-1", SessionID: worker.ID, ProjectID: worker.ProjectID, Harness: domain.ReviewerCodex,
				InterfaceMode: mode, IsArchived: true, ReviewerActivityState: domain.ActivityExited, CreatedAt: now, UpdatedAt: now}
			if err := store.UpsertReview(ctx, old); err != nil {
				t.Fatal(err)
			}
			launcher := &fakeLauncher{interfaceMode: mode, spawnErr: errors.New("launch failed")}
			if mode == domain.ReviewerInterfaceChat {
				launcher.onSpawn = func(LaunchSpec) {
					if claimed, err := store.ClaimReviewChatController(ctx, old.ID, "provider-1", "new-generation", now); err != nil || !claimed {
						t.Fatalf("launch could not claim controller: %v %v", claimed, err)
					}
				}
			}
			engine := newEngineForTest(store, fakeSessions{rec: worker, ok: true}, prAt("sha1"), fakeProjects{}, launcher)
			if _, err := trigger(ctx, engine, worker.ID, old.Harness, domain.AgentConfig{}); err == nil {
				t.Fatal("expected launch failure")
			}
			saved, _, err := store.GetReviewByID(ctx, old.ID)
			if err != nil || !saved.IsArchived || reviewerSurface(saved).ReviewID != "" || saved.ControllerGeneration != "" {
				t.Fatalf("failed trigger reopened archive: %+v, %v", saved, err)
			}
		})
	}
}

// TestListDoesNotBlockWhileTriggerSpawns proves the reviews read returns the
// queued pass while the trigger still holds the worker lock across the spawn:
// the run row is already durable, and the UI polls this endpoint the moment
// the run lands.
func TestListDoesNotBlockWhileTriggerSpawns(t *testing.T) {
	store := &fakeStore{}
	unblock := make(chan struct{})
	launcher := &fakeLauncher{handle: "review-mer-1", spawnStarted: make(chan struct{}), unblockSpawn: unblock}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha1"), fakeProjects{}, launcher)

	done := make(chan error, 1)
	go func() {
		_, err := eng.TriggerWithOptions(context.Background(), "mer-1", TriggerOptions{Source: domain.ReviewTriggerManual})
		done <- err
	}()
	<-launcher.spawnStarted
	// The run row is durable before the spawn; the trigger holds the lock.
	if len(store.runs) != 1 {
		t.Fatalf("runs persisted before spawn = %d, want 1", len(store.runs))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	res, err := eng.List(ctx, "mer-1")
	if err != nil {
		t.Fatalf("List blocked on the spawning trigger: %v", err)
	}
	if len(res.Runs) != 1 || res.Runs[0].Status != domain.ReviewRunRunning {
		t.Fatalf("queued pass invisible during spawn: %+v", res)
	}
	if len(res.ActiveReviewers) != 1 {
		t.Fatalf("active reviewers = %d, want the starting reviewer", len(res.ActiveReviewers))
	}

	close(unblock)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// TestFreshSpawnClearsStaleHandleBeforeLaunch proves the durable row stops
// advertising a dead pane's handle the moment a fresh spawn starts: a pass
// that cancelled its reviewer keeps the old handle until this blank, and the
// reviews snapshot taken during the spawn must show the queued pass
// (running run, no handle), not a phantom live pane.
func TestFreshSpawnClearsStaleHandleBeforeLaunch(t *testing.T) {
	store := &fakeStore{
		review: &domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, ReviewerHandleID: "review-mer-1"},
		runs: []domain.ReviewRun{{
			ID: "run-1", SessionID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1",
			Harness: domain.ReviewerClaudeCode, Status: domain.ReviewRunCancelled,
		}},
	}
	unblock := make(chan struct{})
	launcher := &fakeLauncher{handle: "review-mer-1", spawnStarted: make(chan struct{}), unblockSpawn: unblock}
	eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prAt("sha2"), fakeProjects{}, launcher)

	done := make(chan error, 1)
	go func() {
		_, err := eng.TriggerWithOptions(context.Background(), "mer-1", TriggerOptions{Source: domain.ReviewTriggerManual})
		done <- err
	}()
	<-launcher.spawnStarted
	if store.review == nil || store.review.ReviewerHandleID != "" {
		t.Fatalf("handle during spawn = %q, want blank while the pane is down", store.review.ReviewerHandleID)
	}
	close(unblock)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if store.review == nil || store.review.ReviewerHandleID != "review-mer-1" {
		t.Fatalf("handle after spawn = %q, want the live pane handle", store.review.ReviewerHandleID)
	}
}

// TestReconcileStalledReviewerTurn pins the stopped-turn facts: a pass served
// by a live pane whose review turn verifiably stopped — idle or blocked past
// the grace, or past the run time budget — fails with no verdict, while fresh
// signals and a healthy pane keep the pass running (#501, #502).
func TestReconcileStalledReviewerTurn(t *testing.T) {
	base := time.Unix(1_000_000, 0).UTC()
	runAt := func(status domain.ReviewRunStatus, createdAt time.Time) domain.ReviewRun {
		return domain.ReviewRun{ID: "run-1", ReviewID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex,
			PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: status, CreatedAt: createdAt}
	}
	queued := runAt(domain.ReviewRunRunning, base.Add(-5*time.Minute))
	queued.PickupWaitSince = queued.CreatedAt
	pickedUp := func(age time.Duration) domain.ReviewRun {
		run := runAt(domain.ReviewRunRunning, base.Add(-2*time.Hour))
		started := base.Add(-age)
		run.StartedAt = &started
		return run
	}
	cases := []struct {
		name       string
		state      domain.ActivityState
		updatedAt  time.Time
		run        domain.ReviewRun
		wantStatus domain.ReviewRunStatus
		wantBody   string
	}{
		{"idle past the grace fails the pass", domain.ActivityIdle, base.Add(-3 * time.Minute),
			runAt(domain.ReviewRunRunning, base.Add(-time.Minute)), domain.ReviewRunFailed, reviewerIdleTurnStalled},
		{"waiting for input past the grace fails the pass", domain.ActivityWaitingInput, base.Add(-3 * time.Minute),
			runAt(domain.ReviewRunRunning, base.Add(-time.Minute)), domain.ReviewRunFailed, reviewerWaitingTurnStalled},
		{"blocked past the grace fails the pass", domain.ActivityBlocked, base.Add(-3 * time.Minute),
			runAt(domain.ReviewRunRunning, base.Add(-time.Minute)), domain.ReviewRunFailed, reviewerBlockedTurnStalled},
		{"idle inside the grace waits", domain.ActivityIdle, base.Add(-time.Minute),
			runAt(domain.ReviewRunRunning, base.Add(-61*time.Minute)), domain.ReviewRunRunning, ""},
		{"fresh activity protects an old pass", domain.ActivityActive, base.Add(-30 * time.Second),
			runAt(domain.ReviewRunRunning, base.Add(-61*time.Minute)), domain.ReviewRunRunning, ""},
		{"stale pane without pickup", domain.ActivityActive, base.Add(-3 * time.Minute), queued, domain.ReviewRunFailed, reviewerPickupExpired},
		{"queue age does not age a confirmed pass", domain.ActivityActive, base.Add(-3 * time.Minute), pickedUp(4 * time.Minute), domain.ReviewRunRunning, ""},
		{"a stale pane past the budget fails the pass", domain.ActivityActive, base.Add(-3 * time.Minute),
			pickedUp(61 * time.Minute), domain.ReviewRunFailed, reviewerRunExpired},
		{"an exited row stays with the exited path", domain.ActivityExited, base.Add(-3 * time.Hour),
			runAt(domain.ReviewRunRunning, base.Add(-61*time.Minute)), domain.ReviewRunRunning, ""},
		{"a completed run is never rewritten", domain.ActivityIdle, base.Add(-3 * time.Minute),
			runAt(domain.ReviewRunComplete, base.Add(-61*time.Minute)), domain.ReviewRunComplete, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := &fakeStore{}
			review := domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex,
				ReviewerHandleID: "h-1", ReviewerActivityState: tc.state, CreatedAt: base, UpdatedAt: tc.updatedAt}
			if err := store.UpsertReview(ctx, review); err != nil {
				t.Fatal(err)
			}
			if err := store.InsertReviewRun(ctx, tc.run); err != nil {
				t.Fatal(err)
			}
			eng := New(Deps{Store: store, Launcher: &fakeLauncher{alive: true}, Clock: func() time.Time { return base }})
			runs, err := store.ListRunningReviewRunsBySession(ctx, "mer-1")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := eng.reconcileStalledReviewerTurn(ctx, review, runs); err != nil {
				t.Fatal(err)
			}
			saved, _, err := store.GetReviewRun(ctx, tc.run.ID)
			if err != nil {
				t.Fatal(err)
			}
			if saved.Status != tc.wantStatus || (tc.wantBody != "" && saved.Body != tc.wantBody) {
				t.Fatalf("run status = %s body = %q, want %s %q", saved.Status, saved.Body, tc.wantStatus, tc.wantBody)
			}
			if saved.Verdict != domain.VerdictNone {
				t.Fatalf("verdict = %s, want none", saved.Verdict)
			}
		})
	}
}

// TestReconcileStalledReviewerTurnsSweepsSessions converges a stalled session's
// pass from the periodic pass without touching the live pane or the healthy
// session next to it (#501, #502).
func TestReconcileStalledReviewerTurnsSweepsSessions(t *testing.T) {
	ctx := context.Background()
	base := time.Unix(1_000_000, 0).UTC()
	store := &fakeStore{}
	stalled := domain.Review{ID: "rev-1", SessionID: "mer-1", Harness: domain.ReviewerCodex,
		ReviewerHandleID: "h-1", ReviewerActivityState: domain.ActivityWaitingInput, CreatedAt: base, UpdatedAt: base.Add(-5 * time.Minute)}
	healthy := domain.Review{ID: "rev-2", SessionID: "mer-2", Harness: domain.ReviewerClaudeCode,
		ReviewerHandleID: "h-2", ReviewerActivityState: domain.ActivityActive, CreatedAt: base, UpdatedAt: base.Add(-30 * time.Second)}
	for _, review := range []domain.Review{stalled, healthy} {
		if err := store.UpsertReview(ctx, review); err != nil {
			t.Fatal(err)
		}
		run := domain.ReviewRun{ID: "run-" + review.ID, ReviewID: review.ID, SessionID: review.SessionID, Harness: review.Harness,
			PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: domain.ReviewRunRunning, CreatedAt: base.Add(-time.Minute)}
		if err := store.InsertReviewRun(ctx, run); err != nil {
			t.Fatal(err)
		}
	}
	store.liveHandles = []domain.ReviewerHandle{
		{ReviewID: stalled.ID, SessionID: stalled.SessionID, Harness: stalled.Harness, HandleID: stalled.ReviewerHandleID},
		{ReviewID: healthy.ID, SessionID: healthy.SessionID, Harness: healthy.Harness, HandleID: healthy.ReviewerHandleID},
	}
	launcher := &fakeLauncher{alive: true}
	eng := New(Deps{Store: store, Launcher: launcher, Clock: func() time.Time { return base }})
	if err := eng.ReconcileStalledReviewerTurns(ctx); err != nil {
		t.Fatal(err)
	}
	failed, _, err := store.GetReviewRun(ctx, "run-rev-1")
	if err != nil {
		t.Fatal(err)
	}
	if failed.Status != domain.ReviewRunFailed || failed.Body != reviewerWaitingTurnStalled {
		t.Fatalf("stalled run = %+v, want failed with the waiting-input reason", failed)
	}
	kept, _, err := store.GetReviewRun(ctx, "run-rev-2")
	if err != nil {
		t.Fatal(err)
	}
	if kept.Status != domain.ReviewRunRunning {
		t.Fatalf("healthy run status = %s, want running", kept.Status)
	}
	if launcher.cancelled || launcher.destroyed {
		t.Fatal("the reconcile must not touch a live pane")
	}
}

// TestListFailsStalledReviewerTurn converges the stopped turn on the same lazy
// read the PR card uses, so an open card never shows a phantom running pass.
func TestListFailsStalledReviewerTurn(t *testing.T) {
	ctx := context.Background()
	base := time.Unix(1_000_000, 0).UTC()
	store := &fakeStore{}
	worker := liveWorker()
	worker.ReviewerHarness = domain.ReviewerCodex
	review := domain.Review{ID: "rev-1", SessionID: worker.ID, Harness: domain.ReviewerCodex,
		ReviewerHandleID: "h-1", ReviewerActivityState: domain.ActivityIdle, CreatedAt: base, UpdatedAt: base.Add(-3 * time.Minute)}
	if err := store.UpsertReview(ctx, review); err != nil {
		t.Fatal(err)
	}
	run := domain.ReviewRun{ID: "run-1", ReviewID: review.ID, SessionID: worker.ID, Harness: review.Harness,
		PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: domain.ReviewRunRunning, CreatedAt: base.Add(-time.Minute)}
	if err := store.InsertReviewRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	eng := New(Deps{Store: store, Sessions: fakeSessions{rec: worker, ok: true}, PRs: prAt("sha1"), Projects: fakeProjects{},
		Launcher: &fakeLauncher{alive: true}, Clock: func() time.Time { return base }})
	res, err := eng.List(ctx, worker.ID)
	if err != nil {
		t.Fatal(err)
	}
	if res.Runs[0].Status != domain.ReviewRunFailed || res.Runs[0].Body != reviewerIdleTurnStalled {
		t.Fatalf("listed run = %+v, want failed with the idle reason", res.Runs[0])
	}
	if res.Reviews[0].Status != ReviewStateNeedsReview {
		t.Fatalf("review state = %s, want needs_review", res.Reviews[0].Status)
	}
}

func TestAutoReviewPartialBatchStallsWithoutOpeningSession(t *testing.T) {
	ctx := context.Background()
	st := newSQLiteReviewStore(t)
	worker := liveWorker()
	seedReviewWorker(t, st, worker)
	prs := fakePRs{prs: []domain.PullRequest{
		{URL: "https://github.com/o/r/pull/1", Number: 1, HeadSHA: observedAutoHeadA, SessionID: "mer-1", Mergeability: domain.MergeBlocked},
		{URL: "https://github.com/o/r/pull/2", Number: 2, HeadSHA: observedAutoHeadB, SessionID: "mer-1", Mergeability: domain.MergeBlocked},
	}}
	eng := newEngineForTest(st, fakeSessions{rec: worker, ok: true}, prs, fakeProjects{}, &fakeLauncher{handle: "review-mer-1", alive: true})
	now := time.Now().UTC()
	eng.clock = func() time.Time { return now }
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	eng.logger = logger
	poller := cdc.NewPoller(st, cdc.NewBroadcaster(), cdc.PollerConfig{Logger: logger})
	res, err := eng.TriggerWithOptions(ctx, worker.ID, TriggerOptions{Source: domain.ReviewTriggerAuto})
	if err != nil || len(res.CreatedRuns) != 2 {
		t.Fatalf("auto batch: %+v %v", res, err)
	}
	first, second := res.CreatedRuns[0], res.CreatedRuns[1]
	reviewer, found, err := st.GetReviewBySession(ctx, worker.ID)
	if err != nil || !found {
		t.Fatal("missing reviewer", err)
	}
	if ok, err := st.StartReviewRun(ctx, second.ID, reviewer.ID, worker.ID, "old-launch"); err != nil || ok {
		t.Fatalf("stale pickup: %v %v", ok, err)
	}
	for range 2 {
		if ok, err := st.StartReviewRun(ctx, first.ID, reviewer.ID, worker.ID, reviewer.ReviewerLaunchID); err != nil || !ok {
			t.Fatalf("pickup: %v %v", ok, err)
		}
	}
	picked, _, err := st.GetReviewRun(ctx, first.ID)
	if err != nil || picked.StartedAt == nil {
		t.Fatalf("no pickup: %+v %v", picked, err)
	}
	if updated, err := st.FailUnstartedReviewRun(ctx, first.ID, reviewerPickupExpired, first.PickupWaitSince); err != nil || updated {
		t.Fatalf("stale sweep overwrote pickup: %v %v", updated, err)
	}
	queued, _, err := st.GetReviewRun(ctx, second.ID)
	if err != nil || queued.StartedAt != nil || queued.PickupWaitSince.IsZero() {
		t.Fatalf("wrong pickup: %+v %v", queued, err)
	}
	if ok, err := st.UpdateReviewRunResult(ctx, first.ID, domain.ReviewRunComplete, domain.VerdictApproved, "private text", "", "", true); err != nil || !ok {
		t.Fatalf("submit: %v %v", ok, err)
	}
	row, ok, err := st.GetReviewBySession(ctx, worker.ID)
	if err != nil || !ok {
		t.Fatalf("review: %v %v", ok, err)
	}
	row.ReviewerActivityState = domain.ActivityIdle
	row.UpdatedAt = now
	if err := st.UpsertReview(ctx, row); err != nil {
		t.Fatal(err)
	}
	now = now.Add(3 * time.Minute)
	if err := eng.ReconcileStalledReviewerTurns(ctx); err != nil {
		t.Fatal(err)
	}
	runs, err := st.ListReviewRunsBySession(ctx, worker.ID)
	if err != nil {
		t.Fatal(err)
	}
	states := Plan(prs.prs, runs)
	if states[0].Status != ReviewStateUpToDate || states[1].Status != ReviewStateNeedsReview || !states[1].Stalled || states[1].LatestRun.ID != second.ID {
		t.Fatalf("after idle sweep: %+v", states)
	}
	retry, err := eng.TriggerWithOptions(ctx, worker.ID, TriggerOptions{PRURL: second.PRURL, RejectReviewedHead: true})
	if err != nil || len(retry.CreatedRuns) != 1 || retry.CreatedRuns[0].PRURL != second.PRURL || retry.Reviews[len(retry.Reviews)-1].Stalled {
		t.Fatalf("retry: %+v %v", retry, err)
	}
	if n, err := st.CancelRunningReviewRunsBySession(ctx, worker.ID, "cancelled"); err != nil || n != 1 {
		t.Fatalf("cancel: %d %v", n, err)
	}
	if err := poller.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if strings.Count(logs.String(), "review run started") != 1 {
		t.Fatalf("expected one pickup: %s", logs.String())
	}
	for _, check := range []struct {
		run    domain.ReviewRun
		status string
	}{
		{first, "complete"}, {second, "failed"}, {retry.CreatedRuns[0], "cancelled"},
	} {
		run := check.run
		if !strings.Contains(logs.String(), "review queue dispatched\" run_id="+run.ID) {
			t.Fatalf("missing dispatch for %s: %s", run.ID, logs.String())
		}
		for _, want := range []string{"running", check.status} {
			entry := fmt.Sprintf("run_id=%s session=%s head=%s status=%s", run.ID, worker.ID, run.TargetSHA, want)
			if !strings.Contains(logs.String(), entry) {
				t.Fatalf("missing %s: %s", entry, logs.String())
			}
		}
	}
	if strings.Contains(logs.String(), "private text") || strings.Contains(logs.String(), "github.com") {
		t.Fatal("logged private review details")
	}
}

func TestConfirmedRetryOfStalledRerun(t *testing.T) {
	for _, verdict := range []domain.ReviewVerdict{domain.VerdictApproved, domain.VerdictChangesRequested} {
		t.Run(string(verdict), func(t *testing.T) {
			ctx := context.Background()
			prs := prAt("sha1")
			first := domain.ReviewRun{ID: "first", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode, PRURL: prs.prs[0].URL, TargetSHA: "sha1", Status: domain.ReviewRunComplete, Verdict: verdict, CreatedAt: time.Unix(-1200, 0)}
			stalled := first
			started := time.Unix(-590, 0)
			stalled.StartedAt = &started
			stalled.ID, stalled.Status, stalled.Verdict, stalled.Body, stalled.CreatedAt = "stalled", domain.ReviewRunFailed, domain.VerdictNone, reviewerIdleTurnStalled, time.Unix(-600, 0)
			store := &fakeStore{runs: []domain.ReviewRun{first, stalled}}
			launcher := &fakeLauncher{handle: "review-mer-1"}
			eng := newEngineForTest(store, fakeSessions{rec: liveWorker(), ok: true}, prs, fakeProjects{}, launcher)
			if !Plan(prs.prs, store.runs)[0].Stalled {
				t.Fatal("expected stalled rerun")
			}
			opts := TriggerOptions{PRURL: first.PRURL, RejectReviewedHead: true}
			if _, err := eng.TriggerWithOptions(ctx, first.SessionID, opts); !errors.Is(err, ErrHeadAlreadyReviewed) {
				t.Fatalf("unguarded retry: %v", err)
			}
			opts = TriggerOptions{PRURL: first.PRURL, Rerun: true, StalledRunID: stalled.ID}
			res, err := eng.TriggerWithOptions(ctx, first.SessionID, opts)
			if err != nil || len(res.CreatedRuns) != 1 {
				t.Fatalf("retry: %v, created %d", err, len(res.CreatedRuns))
			}
			state := res.Reviews[0]
			if state.Stalled || state.Status != ReviewStateRunning || state.LatestRun.ID != res.CreatedRuns[0].ID || state.LatestRun.StartedAt != nil {
				t.Fatalf("retry inherited the previous run: %+v", state)
			}
			// A second confirmation from an old dialog must not re-review a new verdict.
			if updated, err := store.UpdateReviewRunResult(ctx, res.CreatedRuns[0].ID, domain.ReviewRunComplete, verdict, "", "", "", false); err != nil || !updated {
				t.Fatalf("submit: %v %v", updated, err)
			}
			if _, err := eng.TriggerWithOptions(ctx, first.SessionID, opts); !errors.Is(err, ErrStalledRunChanged) || launcher.spawnCount != 1 || len(store.runs) != 3 {
				t.Fatalf("late verdict: %v", err)
			}
		})
	}
}

// Session activity without a single confirmed task cannot hold a PR forever.
func TestUnclaimedBatchExpiresDespitePaneHeartbeat(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	store := &fakeStore{}
	eng := New(Deps{Store: store, Clock: func() time.Time { return now }})
	row := domain.Review{ID: "rev", ReviewerActivityState: domain.ActivityActive, UpdatedAt: now}
	run := domain.ReviewRun{ID: "queued", BatchID: "batch", ReviewID: row.ID, Status: domain.ReviewRunRunning, CreatedAt: now.Add(-6 * time.Minute)}
	run.PickupWaitSince = run.CreatedAt
	sibling := run
	sibling.ID = "confirmed"
	sibling.StartedAt = &now
	store.runs = []domain.ReviewRun{run, sibling}
	if _, err := eng.reconcileStalledReviewerTurn(ctx, row, store.runs); err != nil || store.runs[0].Status != domain.ReviewRunRunning {
		t.Fatalf("active sibling did not protect queue: %v", err)
	}
	sibling.BatchID = "earlier"
	store.runs = []domain.ReviewRun{run, sibling}
	if _, err := eng.reconcileStalledReviewerTurn(ctx, row, store.runs); err != nil || store.runs[0].Status != domain.ReviewRunRunning {
		t.Fatalf("earlier batch did not protect same reviewer: %v", err)
	}
	sibling.ReviewID = "another-reviewer"
	store.runs = []domain.ReviewRun{run, sibling}
	if _, err := eng.reconcileStalledReviewerTurn(ctx, row, store.runs); err != nil {
		t.Fatal(err)
	}
	if store.runs[0].Status != domain.ReviewRunFailed || store.runs[0].Body != reviewerPickupExpired {
		t.Fatalf("unclaimed run still %s", store.runs[0].Status)
	}
}

func TestSequentialReviewPickupsDoNotShareThePaneTimer(t *testing.T) {
	ctx := context.Background()
	st := newSQLiteReviewStore(t)
	worker := liveWorker()
	seedReviewWorker(t, st, worker)
	prs := fakePRs{prs: []domain.PullRequest{
		{URL: "https://github.com/o/r/pull/1", Number: 1, HeadSHA: observedAutoHeadA, SessionID: "mer-1", Mergeability: domain.MergeBlocked},
		{URL: "https://github.com/o/r/pull/2", Number: 2, HeadSHA: observedAutoHeadB, SessionID: "mer-1", Mergeability: domain.MergeBlocked},
	}}
	launcher := &fakeLauncher{handle: "review-mer-1", alive: true}
	eng := newEngineForTest(st, fakeSessions{rec: worker, ok: true}, prs, fakeProjects{}, launcher)
	// Simulate queue creation before the actual acknowledgement.
	eng.clock = func() time.Time { return time.Now().UTC().Add(-time.Minute) }
	res, err := eng.TriggerWithOptions(ctx, worker.ID, TriggerOptions{Source: domain.ReviewTriggerAuto})
	if err != nil || len(res.CreatedRuns) != 2 {
		t.Fatalf("batch: %v %+v", err, res)
	}
	spec := launcher.specs[0]
	for _, task := range spec.ReviewQueue {
		if ok, err := st.StartReviewRun(ctx, task.RunID, spec.ReviewSessionID, worker.ID, spec.LaunchID); err != nil || !ok {
			t.Fatalf("pickup %s: %v %v", task.RunID, ok, err)
		}
		runs, err := st.ListReviewRunsBySession(ctx, worker.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, state := range Plan(prs.prs, runs) {
			run := state.LatestRun
			if run.ID == task.RunID {
				if run.StartedAt == nil || !run.StartedAt.After(run.CreatedAt) || run.TargetSHA != task.TargetSHA {
					t.Fatalf("wrong pickup: %+v", run)
				}
			} else if run.Status == domain.ReviewRunRunning && run.StartedAt != nil {
				t.Fatalf("sibling timer started: %+v", run)
			}
		}
		if ok, err := st.UpdateReviewRunResult(ctx, task.RunID, domain.ReviewRunComplete, domain.VerdictApproved, "", "", "", false); err != nil || !ok {
			t.Fatalf("submit: %v %v", ok, err)
		}
		if ok, err := st.StartReviewRun(ctx, task.RunID, spec.ReviewSessionID, worker.ID, spec.LaunchID); err != nil || ok {
			t.Fatalf("late pickup: %v %v", ok, err)
		}
	}
}

func pickupBatch(t *testing.T) (*Engine, *sqlite.Store, []domain.PullRequest, func(int)) {
	t.Helper()
	ctx := context.Background()
	st := newSQLiteReviewStore(t)
	worker := liveWorker()
	seedReviewWorker(t, st, worker)
	prs := fakePRs{prs: []domain.PullRequest{
		{URL: "https://github.com/o/r/pull/1", Number: 1, HeadSHA: observedAutoHeadA, SessionID: "mer-1", Mergeability: domain.MergeBlocked},
		{URL: "https://github.com/o/r/pull/2", Number: 2, HeadSHA: observedAutoHeadB, SessionID: "mer-1", Mergeability: domain.MergeBlocked},
		{URL: "https://github.com/o/r/pull/3", Number: 3, HeadSHA: observedAutoHeadC, SessionID: "mer-1", Mergeability: domain.MergeBlocked},
	}}
	launcher := &fakeLauncher{handle: "review-mer-1", alive: true}
	eng := newEngineForTest(st, fakeSessions{rec: worker, ok: true}, prs, fakeProjects{}, launcher)
	eng.clock = func() time.Time { return time.Now().UTC().Add(-10 * time.Minute) }
	res, err := eng.TriggerWithOptions(ctx, worker.ID, TriggerOptions{Source: domain.ReviewTriggerAuto})
	if err != nil || len(res.CreatedRuns) != 3 {
		t.Fatalf("batch: %v %+v", err, res)
	}
	spec := launcher.specs[0]
	return eng, st, prs.prs, func(i int) {
		t.Helper()
		if ok, err := st.StartReviewRun(ctx, spec.ReviewQueue[i].RunID, spec.ReviewSessionID, worker.ID, spec.LaunchID); err != nil || !ok {
			t.Fatalf("pickup %d: %v %v", i, ok, err)
		}
	}
}

func TestSkippedSubmitDoesNotKeepBatchAlive(t *testing.T) {
	ctx := context.Background()
	eng, st, prs, pickup := pickupBatch(t)
	worker := liveWorker().ID
	pickup(0)
	pickup(1)
	runs, err := st.ListReviewRunsBySession(ctx, worker)
	if err != nil {
		t.Fatal(err)
	}
	afterPickup := Plan(prs, runs)
	if !afterPickup[0].Stalled || afterPickup[0].LatestRun.Verdict != domain.VerdictNone || afterPickup[1].LatestRun.StartedAt == nil || afterPickup[2].LatestRun.StartedAt != nil {
		t.Fatalf("after pickup B: %+v", afterPickup)
	}
	b := afterPickup[1].LatestRun
	if ok, err := st.UpdateReviewRunResult(ctx, b.ID, domain.ReviewRunComplete, domain.VerdictApproved, "", "", "", false); err != nil || !ok {
		t.Fatalf("submit B: %v %v", ok, err)
	}
	// A sweep from before B finished cannot consume C's new pickup window.
	c := afterPickup[2].LatestRun
	if changed, err := st.FailUnstartedReviewRun(ctx, c.ID, reviewerPickupExpired, c.PickupWaitSince.Add(-6*time.Minute)); err != nil || changed {
		t.Fatalf("old pickup window expired C: changed=%v err=%v", changed, err)
	}
	now := time.Now().UTC().Add(6 * time.Minute)
	eng.clock = func() time.Time { return now }
	row, ok, err := st.GetReviewBySession(ctx, worker)
	if err != nil || !ok {
		t.Fatalf("review: %v %v", ok, err)
	}
	row.UpdatedAt = now
	row.ReviewerActivityState = domain.ActivityActive
	if err := st.UpsertReview(ctx, row); err != nil {
		t.Fatal(err)
	}
	if err := eng.ReconcileStalledReviewerTurns(ctx); err != nil {
		t.Fatal(err)
	}
	runs, err = st.ListReviewRunsBySession(ctx, worker)
	if err != nil {
		t.Fatal(err)
	}
	states := Plan(prs, runs)
	if !states[0].Stalled || states[1].Status != ReviewStateUpToDate || !states[2].Stalled || states[2].LatestRun.StartedAt != nil {
		t.Fatalf("after fresh heartbeat: %+v", states)
	}
}

func TestSiblingPickupAfterSweepSnapshotProtectsQueue(t *testing.T) {
	ctx := context.Background()
	eng, st, _, pickup := pickupBatch(t)
	worker := liveWorker().ID
	runs, err := st.ListRunningReviewRunsBySession(ctx, worker)
	if err != nil || len(runs) != 3 {
		t.Fatalf("snapshot: %v %d", err, len(runs))
	}
	row, ok, err := st.GetReviewBySession(ctx, worker)
	if err != nil || !ok {
		t.Fatalf("review: %v %v", ok, err)
	}
	eng.clock = func() time.Time { return time.Now().UTC().Add(6 * time.Minute) }
	row.UpdatedAt = eng.clock()
	row.ReviewerActivityState = domain.ActivityActive
	pickup(0)
	if changed, err := eng.reconcileStalledReviewerTurn(ctx, row, runs); err != nil || changed {
		t.Fatalf("stale sweep expired a sibling: changed=%v err=%v", changed, err)
	}
}

func TestLaterBatchWaitsForBusyReviewer(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st := sqlitetest.MustOpenAt(t, dir)
	worker := liveWorker()
	seedReviewWorker(t, st, worker)
	prs := prAt("sha1")
	launcher := &fakeLauncher{handle: "review-mer-1", alive: true}
	eng := newEngineForTest(st, fakeSessions{rec: worker, ok: true}, &prs, fakeProjects{}, launcher)
	now := time.Now().UTC()
	eng.clock = func() time.Time { return now }
	triggerOne := func() domain.ReviewRun {
		t.Helper()
		res, err := eng.TriggerWithOptions(ctx, worker.ID, TriggerOptions{Source: domain.ReviewTriggerManual})
		if err != nil || len(res.CreatedRuns) != 1 {
			t.Fatalf("trigger: %v %+v", err, res)
		}
		return res.CreatedRuns[0]
	}
	a := triggerOne()
	launch := launcher.gotSpec.LaunchID
	if ok, err := st.StartReviewRun(ctx, a.ID, a.ReviewID, worker.ID, launch); err != nil || !ok {
		t.Fatalf("pickup A: %v %v", ok, err)
	}
	prs.prs = append(prs.prs, domain.PullRequest{URL: "https://github.com/o/r/pull/2", Number: 2, HeadSHA: "sha2"})
	b := triggerOne()
	if a.BatchID == b.BatchID || a.ReviewID != b.ReviewID || !launcher.notified || launcher.gotSpec.LaunchID != launch {
		t.Fatal("expected two batches on the same live reviewer")
	}
	// Age the SQLite-owned timestamp without sleeping. B would have expired
	// already if this reviewer were free.
	db, err := sql.Open("sqlite", filepath.Join(dir, "ao.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.ExecContext(ctx, "UPDATE review_run SET pickup_wait_since = datetime('now', '-6 minutes') WHERE id = ?", b.ID); err != nil {
		t.Fatal(err)
	}
	queued := func() domain.ReviewRun {
		t.Helper()
		run, ok, err := st.GetReviewRun(ctx, b.ID)
		if err != nil || !ok || run.Status != domain.ReviewRunRunning || run.StartedAt != nil {
			t.Fatalf("B no longer queued: status=%s body=%q err=%v", run.Status, run.Body, err)
		}
		return run
	}
	old := queued().PickupWaitSince
	now = old.Add(6 * time.Minute)
	if err := eng.ReconcileStalledReviewerTurns(ctx); err != nil {
		t.Fatal(err)
	}
	queued()
	// A stale sweep snapshot may not include the other batch's pickup.
	if changed, err := st.FailUnstartedReviewRun(ctx, b.ID, reviewerPickupExpired, old); err != nil || changed {
		t.Fatalf("expired B during A: %v %v", changed, err)
	}
	if ok, err := st.UpdateReviewRunResult(ctx, a.ID, domain.ReviewRunComplete, domain.VerdictApproved, "", "", "", false); err != nil || !ok {
		t.Fatalf("submit A: %v %v", ok, err)
	}
	fresh := queued().PickupWaitSince
	if !fresh.After(old) {
		t.Fatal("B did not receive a fresh pickup window")
	}
	now = fresh.Add(4 * time.Minute)
	if err := eng.ReconcileStalledReviewerTurns(ctx); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.StartReviewRun(ctx, b.ID, b.ReviewID, worker.ID, launch); err != nil || !ok {
		t.Fatalf("pickup B: %v %v", ok, err)
	}
}
