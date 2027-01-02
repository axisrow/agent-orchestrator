// Package review holds the core code-review logic: triggering a reviewer over a
// worker's worktree, recording review runs, and accepting submitted results.
//
// It is independent of any transport. The daemon's HTTP service
// (internal/service/review) is a thin boundary over this engine today, and the
// same engine can back an in-process CLI trigger later without going through the
// API. Transport-specific concerns (DTOs, error→status mapping) stay in the
// service/controller layers; the orchestration and run-id generation live here.
package review

import (
	stdctx "context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/aoagents/agent-orchestrator/backend/internal/agentlaunch"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/pkg/agentcreds"
)

// ErrInvalid and ErrNotFound let the transport layer map failures to 422/404.
// ErrConflict marks a trigger the caller asked to reject rather than reuse; the
// two specific conflicts wrap it so the transport can name which one occurred.
var (
	ErrInvalid  = errors.New("review: invalid input")
	ErrNotFound = errors.New("review: not found")
	ErrConflict = errors.New("review: conflict")

	ErrReviewAlreadyRunning = fmt.Errorf("%w: review already running", ErrConflict)
	ErrStalledRunChanged    = fmt.Errorf("%w: stalled review changed; refresh before retrying", ErrConflict)
	ErrHeadAlreadyReviewed  = fmt.Errorf("%w: head already reviewed", ErrConflict)
	// ErrPROwnedElsewhere means a named PR belongs to another active session,
	// which a review trigger never takes over.
	ErrPROwnedElsewhere = fmt.Errorf("%w: pull request owned by another session", ErrConflict)
	// ErrHarnessInstallActive means the reviewer's harness is being installed,
	// updated or removed, so a reviewer cannot start on it now.
	ErrHarnessInstallActive = fmt.Errorf("%w: reviewer harness is being updated", ErrConflict)
	// ErrReviewerLimitReached means the trigger would put one more distinct
	// reviewer on a PR head than the project's maxReviewersPerHead allows.
	// Raising that project setting is the owner's consent for a second opinion.
	ErrReviewerLimitReached = fmt.Errorf("%w: reviewer limit reached", ErrConflict)
)

// agentConfigsEqual compares two agent configs. AgentConfig carries the Env
// map (per-role env profile), so it is not comparable with ==; DeepEqual is
// the map-safe equivalent for the "did the effective config change" checks.
func agentConfigsEqual(a, b domain.AgentConfig) bool {
	return reflect.DeepEqual(a, b)
}

// HarnessUseGate keeps reviewer launches from racing a harness update. The
// release must be called once the reviewer's handle is recorded, so an update
// that starts afterwards sees the reviewer as live.
type HarnessUseGate interface {
	TryBeginHarnessUse(harness domain.AgentHarness) (release func(), err error)
}

// Store is the persistence surface the engine needs. *sqlite.Store satisfies it
// in production; tests use a fake.
type Store interface {
	UpsertReview(ctx stdctx.Context, r domain.Review) error
	ArchiveReviewsBySession(ctx stdctx.Context, workerID domain.SessionID, now time.Time) error
	SetReviewInterfaceMode(ctx stdctx.Context, id string, mode domain.ReviewerInterfaceMode, updatedAt time.Time) (bool, error)
	RestoreReviewLaunchState(ctx stdctx.Context, review domain.Review, now time.Time) (bool, error)
	SettleReviewChatWork(ctx stdctx.Context, reviewID string, now time.Time) error
	SetSessionReviewerConfig(ctx stdctx.Context, id domain.SessionID, harness domain.ReviewerHarness, config domain.AgentConfig, updatedAt time.Time) (bool, error)
	GetReviewBySession(ctx stdctx.Context, id domain.SessionID) (domain.Review, bool, error)
	ListLiveReviewerHandles(ctx stdctx.Context) ([]domain.ReviewerHandle, error)
	ClearReviewerHandle(ctx stdctx.Context, id domain.SessionID) error
	GetReviewBySessionAndHarness(ctx stdctx.Context, id domain.SessionID, harness domain.ReviewerHarness) (domain.Review, bool, error)
	ListReviewsBySession(ctx stdctx.Context, id domain.SessionID) ([]domain.Review, error)
	ClearReviewerHandleByHarness(ctx stdctx.Context, id domain.SessionID, harness domain.ReviewerHarness) error
	InsertReviewRun(ctx stdctx.Context, r domain.ReviewRun) error
	FailUnstartedReviewRun(ctx stdctx.Context, id, body string, waitSince time.Time) (bool, error)
	UpdateReviewRunResult(ctx stdctx.Context, id string, status domain.ReviewRunStatus, verdict domain.ReviewVerdict, body, findingsJSON, githubReviewID string, autoInjectReview bool) (bool, error)
	UpdateReviewAgentSessionID(ctx stdctx.Context, id, agentSessionID string) (bool, error)
	SupersedeStaleRunningReviewRuns(ctx stdctx.Context, sessionID domain.SessionID, prURL, targetSHA, body string) (int64, error)
	CancelRunningReviewRunsBySession(ctx stdctx.Context, sessionID domain.SessionID, body string) (int64, error)
	CancelRunningReviewRunsBySessionAndHarness(ctx stdctx.Context, sessionID domain.SessionID, harness domain.ReviewerHarness, body string) (int64, error)
	GetReviewRun(ctx stdctx.Context, id string) (domain.ReviewRun, bool, error)
	GetReviewRunBySessionPRAndSHA(ctx stdctx.Context, id domain.SessionID, prURL, targetSHA string) (domain.ReviewRun, bool, error)
	GetReviewRunBySessionPRSHAAndHarness(ctx stdctx.Context, id domain.SessionID, prURL, targetSHA string, harness domain.ReviewerHarness) (domain.ReviewRun, bool, error)
	ListReviewRunsBySession(ctx stdctx.Context, id domain.SessionID) ([]domain.ReviewRun, error)
	ListRunningReviewRunsBySession(ctx stdctx.Context, id domain.SessionID) ([]domain.ReviewRun, error)
	ListRecoverableChatReviews(ctx stdctx.Context) ([]domain.Review, error)
	ListSessionsWithRunningReviewRuns(ctx stdctx.Context) ([]domain.SessionID, error)
	RecordReviewChatControllerError(ctx stdctx.Context, id, message string, now time.Time) (bool, error)
}

// Sessions resolves the worker session under review.
type Sessions interface {
	GetSession(ctx stdctx.Context, id domain.SessionID) (domain.SessionRecord, bool, error)
}

// PRs resolves the PR a worker owns.
type PRs interface {
	ListPRsBySession(ctx stdctx.Context, id domain.SessionID) ([]domain.PullRequest, error)
}

// Projects resolves the per-project reviewer config.
type Projects interface {
	GetProject(ctx stdctx.Context, id string) (domain.ProjectRecord, bool, error)
}

// Deps wires the engine.
type Deps struct {
	Logger *slog.Logger
	// HarnessUse, when set, is held across each reviewer launch.
	HarnessUse HarnessUseGate
	Store      Store
	Sessions   Sessions
	PRs        PRs
	Projects   Projects
	Launcher   Launcher
	// ChatRecoveryDone gates operations that could mistake a recovering reviewer for an exited one.
	ChatRecoveryDone <-chan struct{}

	// ProviderEntries supplies the stored gateway entries a reviewer provider
	// pin resolves against. Nil means none are configured.
	ProviderEntries func(ctx stdctx.Context) []agentcreds.GatewayEntry

	// CheckStandaloneSandbox probes OS support. The supervisor always confines
	// standalone launches, even when a test supplies a fake host probe.
	CheckStandaloneSandbox func(stdctx.Context, string) error

	// Clock and NewID are injectable for deterministic tests.
	Clock func() time.Time
	NewID func() string
}

// Engine is the core code-review engine.
type Engine struct {
	logger     *slog.Logger
	harnessUse HarnessUseGate
	store      Store
	sessions   Sessions
	prs        PRs
	projects   Projects
	launcher   Launcher
	clock      func() time.Time
	newID      func() string

	independentPrefix string

	chatRecoveryDone <-chan struct{}

	// providerEntries supplies the stored gateway entries (see Deps.ProviderEntries).
	providerEntries        func(ctx stdctx.Context) []agentcreds.GatewayEntry
	checkStandaloneSandbox func(stdctx.Context, string) error

	// triggerMu guards triggerLocks; triggerLocks holds one mutex per worker
	// session so concurrent Trigger calls for the same worker serialise (see
	// lockWorker). Distinct workers never contend.
	triggerMu    sync.Mutex
	triggerLocks map[domain.SessionID]*sync.Mutex
}

// SetIndependentAutomaticRepository is called during daemon composition,
// before auto-review starts. Manual session triggers remain available.
func (e *Engine) SetIndependentAutomaticRepository(repo string) {
	e.independentPrefix = "https://github.com/" + strings.ToLower(repo) + "/pull/"
}

const autoReviewFailedRetryLimit = 3

// New wires an Engine from its dependencies, defaulting the clock and id source.
func New(d Deps) *Engine {
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	clock := d.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	newID := d.NewID
	if newID == nil {
		newID = uuid.NewString
	}
	if d.CheckStandaloneSandbox == nil {
		d.CheckStandaloneSandbox = agentlaunch.CheckStandaloneSandbox
	}
	return &Engine{
		logger:       d.Logger,
		store:        d.Store,
		harnessUse:   d.HarnessUse,
		sessions:     d.Sessions,
		prs:          d.PRs,
		projects:     d.Projects,
		launcher:     d.Launcher,
		clock:        clock,
		newID:        newID,
		triggerLocks: make(map[domain.SessionID]*sync.Mutex),

		chatRecoveryDone: d.ChatRecoveryDone,

		providerEntries:        d.ProviderEntries,
		checkStandaloneSandbox: d.CheckStandaloneSandbox,
	}
}

// lockWorker serialises Trigger calls for a single worker session and returns
// the unlock func. Without it, two concurrent triggers for the same worker can
// both pass the per-commit idempotency check and each spawn a reviewer against
// the same deterministic handle, leaving two running runs for one commit (#242).
//
// The per-worker mutex is created on first use and kept for the lifetime of the
// engine; the entry is a single pointer, so the unbounded-by-session-count map
// is a negligible, bounded-in-practice cost.
func (e *Engine) lockWorker(id domain.SessionID) func() {
	e.triggerMu.Lock()
	mu, ok := e.triggerLocks[id]
	if !ok {
		mu = &sync.Mutex{}
		e.triggerLocks[id] = mu
	}
	e.triggerMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

// tryLockWorker is lockWorker without waiting: it reports false when another
// call owns the session, so a background pass skips it instead of queueing.
func (e *Engine) tryLockWorker(id domain.SessionID) (func(), bool) {
	e.triggerMu.Lock()
	mu, ok := e.triggerLocks[id]
	if !ok {
		mu = &sync.Mutex{}
		e.triggerLocks[id] = mu
	}
	e.triggerMu.Unlock()
	if !mu.TryLock() {
		return nil, false
	}
	return mu.Unlock, true
}

// waitForChatRecovery keeps a missing startup controller from being treated as
// proof of exit. Recovery itself bypasses this gate; provider result callbacks
// must also remain available while native conversations reconnect.
func (e *Engine) waitForChatRecovery(ctx stdctx.Context) error {
	if e.chatRecoveryDone == nil {
		return nil
	}
	select {
	case <-e.chatRecoveryDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// TriggerResult is the outcome of a trigger: the (new or existing) run, the live
// reviewer pane's handle so the UI can attach its terminal, and whether a new
// pass was started (false when an existing run for the same commit was reused).
type TriggerResult struct {
	Run              domain.ReviewRun
	ReviewerHandleID string
	Created          bool
	Reviews          []PRReviewState
	Runs             []domain.ReviewRun
	CreatedRuns      []domain.ReviewRun
	ReviewerSurface  domain.ReviewerSurface
	// SkipReason is set only for a normal automatic-trigger policy race, such
	// as the worker becoming active after the coordinator's initial read.
	SkipReason string
}

// SessionReviews is a worker's review state: the live reviewer handle plus its
// recorded passes, newest first.
type SessionReviews struct {
	ReviewerHandleID      string
	ReviewerHarness       domain.ReviewerHarness
	ReviewerActivityState domain.ActivityState
	Runs                  []domain.ReviewRun
	Reviews               []PRReviewState
	ReviewerSurface       domain.ReviewerSurface
	// ActiveReviewers lists every reviewer with a live pane or running pass,
	// selected reviewer first, so clients can open each of several reviewers
	// working on the same worker at once.
	ActiveReviewers []domain.ReviewerSurface
}

// CancelResult is the review state after a reviewer pane cancellation.
type CancelResult struct {
	ReviewerHandleID string
	Reviews          []PRReviewState
	CancelledRuns    []domain.ReviewRun
}

// TerminateResult reports the reviewer pane hard-teardown performed because
// the owning worker session is leaving its live lifecycle.
type TerminateResult struct {
	ReviewerHandleID string
	CancelledRuns    []domain.ReviewRun
}

// RestoreReviewerResult reports an idle reviewer pane restored alongside its
// worker session.
type RestoreReviewerResult struct {
	ReviewerHandleID string
	Restored         bool
}

// TriggerOptions selects the reviewer, its surface, and the same-commit policy
// for one trigger.
type TriggerOptions struct {
	// Harness and Config override the resolved reviewer for this pass only.
	Harness domain.ReviewerHarness
	Config  domain.AgentConfig
	Source  domain.ReviewTriggerSource
	// InterfaceMode chooses Chat or Terminal for the reviewer; empty keeps the
	// reviewer's persisted surface or the adapter default.
	InterfaceMode domain.ReviewerInterfaceMode
	// PRURL restricts the pass to one of the worker's PRs; empty reviews every
	// eligible PR on the session.
	PRURL string
	// ObservedHeadSHA fences an observed automatic pass to one exact persisted head.
	ObservedHeadSHA string
	// RejectReviewedHead turns "nothing new to review" into an error instead of
	// a silent reuse: ErrReviewAlreadyRunning when a pass is already running on
	// a PR head, ErrHeadAlreadyReviewed when every head already has a review.
	RejectReviewedHead bool
	// StalledRunID pins a confirmed, targeted rerun to the failure the user saw.
	StalledRunID string
	// Rerun reviews every open PR head again even when it already has a review,
	// and lets a different reviewer run alongside one that is still running.
	// The same reviewer is never started twice on one head at the same time:
	// a person's rerun reuses that running pass, an agent's rerun is told so.
	Rerun bool
	// BranchPRLookupFoundNone reports that the caller looked up open PRs from
	// the worker's branch just before this trigger and found none, so a
	// no-PR error may say so.
	BranchPRLookupFoundNone bool
	// PushTriggered marks an automatic pass the daemon started because its own
	// worker pushed. The push is itself the freshness proof, so the idle gate
	// that protects the periodic sweep does not apply: reviewing the pushed
	// head cannot race unpushed work. The sweep keeps its gate.
	PushTriggered bool
	// LocalHeads maps source branch to the locally observed remote tip (a
	// successful push updates the remote-tracking ref before the provider
	// fetch lands). Branches listed here plan against that SHA even when the
	// stored PR row still shows the previous head, so the trigger does not
	// wait for the SCM observer. Absent branches keep their stored facts.
	LocalHeads map[string]string
}

// SkipWorkerBusy asks the normal auto-review pass to retry on its next sweep.
const SkipWorkerBusy = "worker_busy"

// TriggerWithOptions starts reviews for every PR on the worker session that needs review.
// It reuses running/up-to-date runs, retries failed/current changes-requested
// heads, and uses one reviewer pane for every new run in the batch. Automatic
// retries against the same PR head stop after three failed auto-review runs.
//
// An empty override keeps the project's configured reviewer. A known one runs
// this pass under it without editing project config, so picking a reviewer for
// one session cannot change what any other session in the project runs. The
// harness-change path below already handles the swap by respawning the pane.
func (e *Engine) TriggerWithOptions(ctx stdctx.Context, workerID domain.SessionID, opts TriggerOptions) (TriggerResult, error) {
	override, overrideConfig, source, mode := opts.Harness, opts.Config, opts.Source, opts.InterfaceMode
	if source == "" {
		source = domain.ReviewTriggerManual
	}
	if opts.ObservedHeadSHA != "" && (source != domain.ReviewTriggerAuto || opts.PushTriggered || len(opts.LocalHeads) != 0 || opts.PRURL == "" || !ValidImmutableHead(opts.ObservedHeadSHA)) {
		return TriggerResult{}, fmt.Errorf("%w: invalid observed automatic review target", ErrInvalid)
	}
	if (opts.Rerun || opts.RejectReviewedHead) && source == domain.ReviewTriggerAuto {
		return TriggerResult{}, fmt.Errorf("%w: automatic review cannot request a rerun or same-commit rejection", ErrInvalid)
	}
	if workerID == "" {
		return TriggerResult{}, fmt.Errorf("%w: worker session id is required", ErrInvalid)
	}
	if override != "" && !override.IsKnown() {
		return TriggerResult{}, fmt.Errorf("%w: unknown reviewer harness %q", ErrInvalid, override)
	}
	switch source {
	case domain.ReviewTriggerManual, domain.ReviewTriggerAgent, domain.ReviewTriggerAuto:
	default:
		return TriggerResult{}, fmt.Errorf("%w: unknown review trigger source %q", ErrInvalid, source)
	}
	if mode != "" && mode != domain.ReviewerInterfaceChat && mode != domain.ReviewerInterfaceTUI {
		return TriggerResult{}, fmt.Errorf("%w: unknown reviewer interface mode %q", ErrInvalid, mode)
	}
	if source == domain.ReviewTriggerAuto && mode != "" {
		return TriggerResult{}, fmt.Errorf("%w: automatic review cannot override interface mode", ErrInvalid)
	}

	// Hold the same worker lock across eligibility, reservation and spawn.
	// An ordinary background pass must yield its local slot if a manual or
	// push launch already owns this worker. Other callers still wait.
	if err := e.waitForChatRecovery(ctx); err != nil {
		return TriggerResult{}, err
	}
	normalAuto := source == domain.ReviewTriggerAuto && !opts.PushTriggered
	var unlock func()
	if normalAuto {
		var acquired bool
		unlock, acquired = e.tryLockWorker(workerID)
		if !acquired {
			return TriggerResult{SkipReason: SkipWorkerBusy}, nil
		}
	} else {
		unlock = e.lockWorker(workerID)
	}
	defer unlock()

	worker, ok, err := e.sessions.GetSession(ctx, workerID)
	if err != nil {
		return TriggerResult{}, err
	}
	if !ok {
		return TriggerResult{}, fmt.Errorf("%w: worker session %q", ErrNotFound, workerID)
	}
	if source == domain.ReviewTriggerAuto {
		var reason string
		if opts.PushTriggered {
			reason = autoReviewPushGate(worker)
		} else {
			reason = autoReviewSessionReason(worker, e.clock())
		}
		if reason != "" {
			return TriggerResult{SkipReason: reason}, nil
		}
	}
	if worker.IsTerminated {
		return TriggerResult{}, fmt.Errorf("%w: worker session %q is terminated", ErrInvalid, workerID)
	}
	if worker.Metadata.WorkspacePath == "" {
		return TriggerResult{}, fmt.Errorf("%w: worker session %q has no workspace to review", ErrInvalid, workerID)
	}
	reviewerLimit := e.maxReviewersPerHead(ctx, worker)

	prs, err := e.prs.ListPRsBySession(ctx, workerID)
	if err != nil {
		return TriggerResult{}, err
	}
	if len(prs) == 0 {
		return TriggerResult{}, fmt.Errorf("%w: %s", ErrInvalid, noTrackedPRMessage(worker, opts.BranchPRLookupFoundNone))
	}
	// Only closed or merged PRs are tracked: say so the same way, not just
	// that no PR head is open, unless the caller named one of them.
	noOpenPR := ""
	if strings.TrimSpace(opts.PRURL) == "" && !hasOpenPR(prs) {
		noOpenPR = noTrackedPRMessage(worker, opts.BranchPRLookupFoundNone)
	}
	if opts.ObservedHeadSHA != "" {
		target, ok := ObservedTarget(prs, workerID, opts.PRURL)
		if !ok || target.HeadSHA != opts.ObservedHeadSHA {
			return TriggerResult{SkipReason: "observed_head_unverified"}, nil
		}
		prs = []domain.PullRequest{target}
	} else if want := strings.TrimSpace(opts.PRURL); want != "" {
		// A targeted pass reviews only the named PR, matched by API or web URL.
		var only []domain.PullRequest
		for _, pr := range prs {
			if pr.URL == want || pr.HTMLURL == want {
				only = append(only, pr)
			}
		}
		if len(only) == 0 {
			return TriggerResult{}, fmt.Errorf("%w: pull request %s is not tracked for worker %q", ErrNotFound, want, workerID)
		}
		prs = only
	}
	ApplyLocalHeads(prs, opts.LocalHeads)
	runs, err := e.store.ListReviewRunsBySession(ctx, workerID)
	if err != nil {
		return TriggerResult{}, err
	}

	strictTargets := make(map[string]string)
	if normalAuto {
		for _, pr := range prs {
			if target, ok := ObservedTarget(prs, workerID, pr.URL); ok {
				strictTargets[pr.URL] = target.HeadSHA
			}
		}
		// Existing running work can still be reconciled, but an invalid PR
		// cannot create a reviewer row, run or pane.
		running := false
		for _, run := range runs {
			if run.Status == domain.ReviewRunRunning {
				running = true
				break
			}
		}
		if len(strictTargets) == 0 && !running {
			return TriggerResult{SkipReason: "observed_head_unverified"}, nil
		}
	}

	if opts.StalledRunID != "" {
		if source != domain.ReviewTriggerManual || !opts.Rerun || opts.RejectReviewedHead || strings.TrimSpace(opts.PRURL) == "" {
			return TriggerResult{}, fmt.Errorf("%w: stalled retry requires a manual rerun of one PR", ErrInvalid)
		}
		// Under the worker trigger lock, check all harnesses before any reviewer
		// changes. A new head, active pass or later verdict invalidates consent.
		current := Plan(prs, runs)
		if len(current) != 1 || !current[0].Stalled || current[0].LatestRun.ID != opts.StalledRunID {
			return TriggerResult{}, ErrStalledRunChanged
		}
	}

	// An explicit request for only draft/conflicting PRs has no reviewable
	// work. Explain why before reviewer selection or touching any review run.
	// Automatic sweeps still take the existing reconciliation path.
	if source != domain.ReviewTriggerAuto {
		if reason := blockedPRReviewReason(prs); reason != "" {
			return TriggerResult{}, fmt.Errorf("%w: %s", ErrInvalid, reason)
		}
	}

	if err := overrideConfig.Validate(); err != nil {
		return TriggerResult{}, fmt.Errorf("%w: reviewer config: %w", ErrInvalid, err)
	}

	harness, config, implicitReviewer, err := e.reviewerSelection(ctx, worker)
	if err != nil {
		return TriggerResult{}, err
	}
	resolvedHarness := harness
	resolvedConfig := config
	hasHarnessOverride := override != ""
	hasConfigOverride := false
	// Nothing selected a reviewer on the session or its project, and the pass
	// names none either: launch would be a claude-code guess nobody made (#463).
	// Refuse with what to do instead, on every requested path.
	if !hasHarnessOverride && implicitReviewer {
		return TriggerResult{}, fmt.Errorf("%w: no reviewer selected for session %q: its %s agent cannot review itself — pick a reviewer in the session's Reviews panel, configure project reviewers, or pass --harness", ErrInvalid, workerID, worker.Harness)
	}
	if hasHarnessOverride {
		harness = override
		if override == resolvedHarness {
			config = mergeReviewerAgentConfig(resolvedConfig, overrideConfig)
			hasConfigOverride = !agentConfigsEqual(config, resolvedConfig)
		} else if !overrideConfig.IsZero() {
			config = mergeReviewerAgentConfig(domain.AgentConfig{}, overrideConfig)
		} else {
			config = domain.AgentConfig{}
		}
	} else if !overrideConfig.IsZero() {
		config = mergeReviewerAgentConfig(config, overrideConfig)
		hasConfigOverride = !agentConfigsEqual(config, resolvedConfig)
	}
	reviewRows, err := e.store.ListReviewsBySession(ctx, workerID)
	if err != nil {
		return TriggerResult{}, err
	}
	reviewRow, hasReview, err := e.store.GetReviewBySessionAndHarness(ctx, workerID, harness)
	if err != nil {
		return TriggerResult{}, err
	}
	previousReview := reviewRow
	selectedMode := mode
	if selectedMode == "" && hasReview {
		selectedMode = reviewRow.InterfaceMode
	}
	if selectedMode == "" {
		selectedMode = e.launcher.InterfaceMode(harness)
	}
	if selectedMode == domain.ReviewerInterfaceChat && e.launcher.InterfaceMode(harness) != domain.ReviewerInterfaceChat {
		if mode != "" {
			return TriggerResult{}, fmt.Errorf("%w: reviewer %q does not support Chat", ErrInvalid, harness)
		}
		selectedMode = domain.ReviewerInterfaceTUI
	}
	// Another reviewer that is still working keeps running: a worker may ask
	// several reviewers for opinions on the same commit at once. Only idle
	// panes of other reviewers are released.
	if err := e.destroyIdleOtherReviewerHandles(ctx, workerID, harness, reviewRows, runs); err != nil {
		return TriggerResult{}, err
	}
	modeChanging := hasReview && reviewRow.InterfaceMode != "" && reviewRow.InterfaceMode != selectedMode
	secondOpinionOverride := hasConfigOverride || (modeChanging && mode != "")
	if modeChanging {
		hasConfigOverride = true
	}
	if stale, err := e.cancelStaleRunningRuns(ctx, workerID, harness, reviewRow, hasReview, runs); err != nil {
		return TriggerResult{}, err
	} else if stale {
		runs, err = e.store.ListReviewRunsBySession(ctx, workerID)
		if err != nil {
			return TriggerResult{}, err
		}
	}
	hadRunningReviewer := HasRunningRun(runs, harness)
	reviews := Plan(prs, runs)
	if source == domain.ReviewTriggerAuto || opts.Rerun {
		planner := Plan
		if source == domain.ReviewTriggerAuto {
			planner = PlanAuto
		}
		reviews = planner(prs, reviewRunsForHarness(runs, harness))
		if normalAuto {
			for i := range reviews {
				if sha, ok := strictTargets[reviews[i].PRURL]; !ok || sha != reviews[i].TargetSHA {
					reviews[i].Status = ReviewStateIneligible
				}
			}
		}
		// Automatic sweeps may discover another eligible PR while this harness is
		// already reviewing one. Reconciliation above has proved the reviewer
		// terminal is still alive, so do not append work to its active batch. A
		// later sweep can start the remaining PR after the current run terminates.
		// Reconcile stale runs first, but don't mark a reviewer active for
		// an automatic batch blocked by drafts or confirmed conflicts.
		blockedAuto := source == domain.ReviewTriggerAuto && (blockedPRReviewReason(prs) != "" || normalAuto && len(strictTargets) == 0)
		if hadRunningReviewer || blockedAuto {
			// A person's rerun reuses the pass already running for this reviewer;
			// an agent asked for new work and must hear that none started.
			if opts.Rerun && source == domain.ReviewTriggerAgent {
				return TriggerResult{}, nothingToReviewError(reviews, runs, harness, true, noOpenPR)
			}
			return TriggerResult{
				Run:              firstReusableRun(reviews),
				ReviewerHandleID: legacyReviewerHandle(reviewRow),
				Created:          false,
				Reviews:          reviews,
				Runs:             runs,
				ReviewerSurface:  reviewerSurface(reviewRow),
			}, nil
		}
	}

	now := e.clock()
	reviewRow, err = e.upsertReview(ctx, worker, harness, reviewRow.ReviewerHandleID, reviewRow.AgentSessionID, reviewRow.ReviewerLaunchID, domain.ActivityActive, now)
	if err != nil {
		return TriggerResult{}, err
	}

	var created []domain.ReviewRun
	// Per-head reviewer cap (ProjectConfig.MaxReviewersPerHead, default 1). A
	// head at its cap is skipped; when the trigger could not start any pass
	// because of the cap it fails loudly, so an agent never mistakes silence
	// for a started review. Raising the setting is the owner's consent; the
	// trigger itself carries no override a worker could decide on its own.
	var limitBlocked []PRReviewState
	type staleSupersede struct {
		prURL     string
		targetSHA string
	}
	var pendingSupersedes []staleSupersede
	var restarted []domain.ReviewRun
	batchID := ""
	for _, reviewState := range reviews {
		if source == domain.ReviewTriggerAuto && e.independentPrefix != "" && strings.HasPrefix(strings.ToLower(reviewState.PRURL), e.independentPrefix) {
			continue
		}
		// A PR that is already up to date has nothing due — unless the caller asked
		// for a different reviewer than the one that produced that verdict. Picking
		// another agent is precisely a request for a second opinion on this commit,
		// so refusing it makes the reviewer choice inert exactly when it is most
		// useful. Ineligible PRs stay excluded: nothing can review those.
		eligible := reviewState.Status == ReviewStateNeedsReview || (source != domain.ReviewTriggerAuto && reviewState.Status == ReviewStateChangesRequested) || (opts.Rerun && reviewState.Status != ReviewStateIneligible)
		if source == domain.ReviewTriggerAuto && autoReviewHeadBlocked(runs, reviewState.PRURL, reviewState.TargetSHA, harness) {
			eligible = false
		}
		switch {
		case reviewState.Status == ReviewStateIneligible:
			continue
		case opts.Rerun:
			// An explicit rerun reviews the head again, except that one reviewer
			// is never started twice on the same head concurrently.
			if headRunningForHarness(runs, reviewState.PRURL, reviewState.TargetSHA, harness) {
				continue
			}
		case opts.RejectReviewedHead:
			// Any pass on this head, running or complete, by any reviewer, means
			// it is not due; the caller asked to hear about that, not reuse it.
			if headHasReview(runs, reviewState.PRURL, reviewState.TargetSHA) {
				continue
			}
		case !eligible && !secondOpinionWanted(reviewState, hasHarnessOverride, secondOpinionOverride, harness):
			continue
		}
		if reviewerCountOnHead(runs, reviewState.PRURL, reviewState.TargetSHA, harness) > reviewerLimit {
			limitBlocked = append(limitBlocked, reviewState)
			continue
		}
		if hasConfigOverride {
			pendingSupersedes = append(pendingSupersedes, staleSupersede{prURL: reviewState.PRURL, targetSHA: reviewState.TargetSHA})
			if reviewState.LatestRun != nil && reviewState.LatestRun.Status == domain.ReviewRunRunning && (reviewState.LatestRun.Harness == harness || reviewState.LatestRun.Harness == "") {
				restarted = append(restarted, *reviewState.LatestRun)
				continue
			}
		} else if _, err := e.store.SupersedeStaleRunningReviewRuns(ctx, workerID, reviewState.PRURL, reviewState.TargetSHA, "superseded by a review trigger for a newer commit"); err != nil {
			return TriggerResult{}, err
		}
		if batchID == "" {
			batchID = e.newID()
		}
		run := domain.ReviewRun{
			ID:            e.newID(),
			ReviewID:      reviewRow.ID,
			SessionID:     workerID,
			BatchID:       batchID,
			Harness:       harness,
			TriggerSource: source,
			PRURL:         reviewState.PRURL,
			TargetSHA:     reviewState.TargetSHA,
			Status:        domain.ReviewRunRunning,
			Verdict:       domain.VerdictNone,
			CreatedAt:     now,
			// Completion refreshes this snapshot before delivery. Keeping the
			// trigger-time value also makes a running pass truthful in the API.
			AutoInjectReview: worker.AutoInjectReview,
		}
		if err := e.store.InsertReviewRun(ctx, run); err != nil {
			if errors.Is(err, domain.ErrDuplicateReviewRun) {
				if existing, ok, getErr := e.store.GetReviewRunBySessionPRSHAAndHarness(ctx, workerID, reviewState.PRURL, reviewState.TargetSHA, harness); getErr != nil {
					return TriggerResult{}, getErr
				} else if ok {
					reviews = replaceReviewLatestRun(reviews, reviewState.PRURL, reviewState.TargetSHA, existing)
					continue
				}
			}
			return TriggerResult{}, err
		}
		created = append(created, run)
		reviews = replaceReviewLatestRun(reviews, reviewState.PRURL, reviewState.TargetSHA, run)
	}
	if len(created) == 0 && len(restarted) == 0 {
		if modeChanging && mode == "" {
			if err := e.stopReviewChatWork(ctx, reviewRow); err != nil {
				return TriggerResult{}, err
			}
			if err := e.setReviewerInterfaceMode(ctx, reviewRow.ID, selectedMode, now); err != nil {
				return TriggerResult{}, err
			}
			if err := e.store.ClearReviewerHandleByHarness(ctx, workerID, harness); err != nil {
				return TriggerResult{}, err
			}
			if _, err := e.store.UpdateReviewAgentSessionID(ctx, reviewRow.ID, ""); err != nil {
				return TriggerResult{}, err
			}
			reviewRow.InterfaceMode = selectedMode
			reviewRow.ReviewerHandleID = ""
			reviewRow.AgentSessionID = ""
			reviewRow.ProviderConversationID = ""
			reviewRow.ControllerGeneration = ""
		}
		if len(limitBlocked) > 0 {
			state := limitBlocked[0]
			return TriggerResult{}, fmt.Errorf("%w: PR #%d head %s already has %d reviewer(s) and the project cap maxReviewersPerHead is %d; raise the project setting to allow a second reviewer", ErrReviewerLimitReached, state.PRNumber, shortSHA(state.TargetSHA), reviewerLimit, reviewerLimit)
		}
		if opts.RejectReviewedHead || (opts.Rerun && source == domain.ReviewTriggerAgent) {
			return TriggerResult{}, nothingToReviewError(reviews, runs, harness, opts.Rerun, noOpenPR)
		}
		return TriggerResult{Run: firstReusableRun(reviews), ReviewerHandleID: legacyReviewerHandle(reviewRow), Created: false, Reviews: reviews, Runs: runs, ReviewerSurface: reviewerSurface(reviewRow)}, nil
	}

	failRuns := func(start int, err error) error {
		for _, run := range created[start:] {
			if _, updateErr := e.store.UpdateReviewRunResult(ctx, run.ID, domain.ReviewRunFailed, domain.VerdictNone, err.Error(), "", "", run.AutoInjectReview); updateErr != nil {
				return updateErr
			}
		}
		return err
	}

	previousHandleID := reviewRow.ReviewerHandleID
	previousAgentSessionID := reviewRow.AgentSessionID
	previousLaunchID := reviewRow.ReviewerLaunchID
	// The row was reset to active before the spawn; the rollback must put back
	// the activity the previous reviewer had, not that reset.
	previousActivityState := previousReview.ReviewerActivityState
	deferInitialMessage := modeChanging && previousHandleID != ""
	handleID := ""
	previousStopped := false
	rollbackReplacement := func(cause error) error {
		rollbackNow := e.clock()
		if handleID != "" {
			if cleanupErr := e.launcher.Destroy(ctx, handleID); cleanupErr != nil {
				cause = errors.Join(cause, fmt.Errorf("cleanup replacement reviewer: %w", cleanupErr))
			}
		}
		if hasReview {
			if previousStopped {
				previousReview.ControllerGeneration = ""
				previousReview.ReviewerActivityState = domain.ActivityExited
			}
			rollbackCtx, cancel := stdctx.WithTimeout(stdctx.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if previousReview.IsArchived || modeChanging || (hasConfigOverride && selectedMode == domain.ReviewerInterfaceChat) {
				if ok, rollbackErr := e.store.RestoreReviewLaunchState(rollbackCtx, previousReview, rollbackNow); rollbackErr != nil {
					cause = errors.Join(cause, fmt.Errorf("restore previous reviewer surface: %w", rollbackErr))
				} else if !ok {
					cause = errors.Join(cause, fmt.Errorf("%w: reviewer %q", ErrNotFound, previousReview.ID))
				}
			} else if _, rollbackErr := e.upsertReview(rollbackCtx, worker, harness, previousHandleID, previousAgentSessionID, previousLaunchID, previousActivityState, now); rollbackErr != nil {
				cause = errors.Join(cause, fmt.Errorf("rollback review row: %w", rollbackErr))
			}
		}
		if previousStopped {
			for _, run := range restarted {
				if _, err := e.store.UpdateReviewRunResult(ctx, run.ID, domain.ReviewRunFailed, domain.VerdictNone, cause.Error(), "", "", run.AutoInjectReview); err != nil {
					cause = errors.Join(cause, err)
				}
			}
		}
		return failRuns(0, cause)
	}

	queueRuns := append([]domain.ReviewRun{}, restarted...)
	queueRuns = append(queueRuns, created...)
	queue := reviewQueue(queueRuns)
	launchRun := queueRuns[0]
	launchAgentSessionID := reviewRow.AgentSessionID
	if hasConfigOverride || selectedMode == domain.ReviewerInterfaceChat {
		launchAgentSessionID = ""
	}
	persistedAgentSessionID := launchAgentSessionID
	if !hasConfigOverride && reviewRow.ReviewerHandleID != "" && reviewerPaneReusable(reviewRow, hadRunningReviewer) {
		alive, err := e.launcher.Alive(ctx, reviewRow.ReviewerHandleID, reviewRow.ReviewerLaunchID)
		if err != nil {
			return TriggerResult{}, failRuns(0, err)
		}
		if alive {
			handleID = reviewRow.ReviewerHandleID
		}
	}
	if handleID == "" {
		// Each pass gets a fresh reviewer process on the same stable terminal
		// handle when there is no resumable live agent session to notify.
		releaseHarness, err := e.beginHarnessUse(harness)
		if err != nil {
			return TriggerResult{}, failRuns(0, err)
		}
		defer releaseHarness()
		if err := e.launcher.Preflight(ctx, harness, worker.Metadata.WorkspacePath, selectedMode); err != nil {
			return TriggerResult{}, failRuns(0, fmt.Errorf("reviewer preflight: %w", err))
		}
		// A review owns one Chat controller. Stop it while its durable fence
		// still belongs to it before a config replacement claims a new epoch.
		if hasConfigOverride && !modeChanging && selectedMode == domain.ReviewerInterfaceChat {
			if err := e.stopReviewChatWork(ctx, reviewRow); err != nil {
				return TriggerResult{}, failRuns(0, err)
			}
			previousStopped = true
		}
		launchID := e.newID()
		// The pane is dead or absent on this fresh-spawn path, so the durable
		// row must not keep advertising the old handle: a cancelled pass leaves
		// a stale handle that would make the reviews snapshot present the pass
		// as a live pane during the whole spawn. Rollback restores
		// previousHandleID on failure. Until here the row still carried the
		// previous launch id, so that launch's late hooks passed the fence:
		// the new launch starts on its own activity, not on their report.
		reviewRow, err = e.upsertReview(ctx, worker, harness, "", launchAgentSessionID, launchID, domain.ActivityActive, now)
		if err != nil {
			return TriggerResult{}, rollbackReplacement(err)
		}
		if reviewRow.IsArchived {
			// Chat must be active before its controller can claim ownership. Only
			// reopen once launch work is due; rollback restores the archive on failure.
			reviewRow.IsArchived = false
			reviewRow.ReviewerActivityState = domain.ActivityActive
			if err := e.store.UpsertReview(ctx, reviewRow); err != nil {
				return TriggerResult{}, rollbackReplacement(err)
			}
		}
		if err := e.setReviewerInterfaceMode(ctx, reviewRow.ID, selectedMode, now); err != nil {
			return TriggerResult{}, rollbackReplacement(err)
		}
		projectEnv, err := e.projectEnv(ctx, worker.ProjectID)
		if err != nil {
			return TriggerResult{}, rollbackReplacement(err)
		}
		launchSpec := reviewLaunchSpec(worker, harness, config, launchRun, queue, 0, launchAgentSessionID, launchID)
		launchSpec.ProjectEnv = projectEnv
		launchSpec.InterfaceMode = selectedMode
		launchSpec.DeferInitialMessage = deferInitialMessage
		if selectedMode == domain.ReviewerInterfaceChat && !hasConfigOverride {
			launchSpec.ProviderConversationID = reviewRow.ProviderConversationID
		}
		launch, err := e.launcher.Spawn(ctx, launchSpec)
		if err != nil {
			return TriggerResult{}, rollbackReplacement(fmt.Errorf("launch reviewer: %w", err))
		}
		handleID = launch.HandleID
		if launch.LaunchID != "" {
			reviewRow.ReviewerLaunchID = launch.LaunchID
		}
		if launch.AgentSessionID != "" {
			persistedAgentSessionID = launch.AgentSessionID
		}
	} else {
		launchSpec := reviewLaunchSpec(worker, harness, config, launchRun, queue, 0, reviewRow.AgentSessionID, reviewRow.ReviewerLaunchID)
		launchSpec.InterfaceMode = selectedMode
		if err := e.launcher.Notify(ctx, handleID, launchSpec); err != nil {
			return TriggerResult{}, failRuns(0, fmt.Errorf("notify reviewer: %w", err))
		}
	}
	for _, stale := range pendingSupersedes {
		if _, err := e.store.SupersedeStaleRunningReviewRuns(ctx, workerID, stale.prURL, stale.targetSHA, "superseded by a review trigger for a newer commit"); err != nil {
			if previousReview.IsArchived || modeChanging {
				return TriggerResult{}, rollbackReplacement(err)
			}
			if handleID != "" {
				_ = e.launcher.Destroy(ctx, handleID)
			}
			return TriggerResult{}, failRuns(0, err)
		}
	}
	if hasConfigOverride && persistedAgentSessionID == "" && reviewRow.ID != "" {
		if _, err := e.store.UpdateReviewAgentSessionID(ctx, reviewRow.ID, ""); err != nil {
			if previousReview.IsArchived || modeChanging {
				return TriggerResult{}, rollbackReplacement(err)
			}
			if handleID != "" {
				_ = e.launcher.Destroy(ctx, handleID)
			}
			return TriggerResult{}, failRuns(0, err)
		}
	}
	reviewRow, err = e.upsertReview(ctx, worker, harness, handleID, persistedAgentSessionID, reviewRow.ReviewerLaunchID, "", now)
	if err != nil {
		if previousReview.IsArchived || modeChanging {
			return TriggerResult{}, rollbackReplacement(err)
		}
		if handleID != "" {
			_ = e.launcher.Destroy(ctx, handleID)
		}
		return TriggerResult{}, err
	}
	if hasConfigOverride && previousHandleID != "" && previousHandleID != handleID {
		if err := e.launcher.Destroy(ctx, previousHandleID); err != nil {
			if modeChanging {
				return TriggerResult{}, rollbackReplacement(fmt.Errorf("destroy previous reviewer: %w", err))
			}
			if _, rollbackErr := e.upsertReview(ctx, worker, harness, previousHandleID, previousAgentSessionID, "", "", now); rollbackErr != nil {
				return TriggerResult{}, failRuns(0, fmt.Errorf("destroy previous reviewer: %w; rollback review row: %w", err, rollbackErr))
			}
			if handleID != "" {
				if destroyNewErr := e.launcher.Destroy(ctx, handleID); destroyNewErr != nil {
					return TriggerResult{}, failRuns(0, fmt.Errorf("destroy previous reviewer: %w; cleanup replacement reviewer: %w", err, destroyNewErr))
				}
			}
			return TriggerResult{}, failRuns(0, fmt.Errorf("destroy previous reviewer: %w", err))
		}
		previousStopped = true
		if deferInitialMessage {
			launchSpec := reviewLaunchSpec(worker, harness, config, launchRun, queue, 0, persistedAgentSessionID, reviewRow.ReviewerLaunchID)
			launchSpec.InterfaceMode = selectedMode
			if err := e.launcher.Notify(ctx, handleID, launchSpec); err != nil {
				return TriggerResult{}, rollbackReplacement(fmt.Errorf("notify replacement reviewer: %w", err))
			}
		}
	}
	for i := range created {
		created[i].ReviewID = reviewRow.ID
	}
	// A successful handoff covers the queue. There is no per-head pickup acknowledgement.
	for _, run := range queueRuns {
		e.logger.InfoContext(ctx, "review queue dispatched", "run_id", run.ID, "session", workerID, "batch", run.BatchID)
	}
	triggerRuns := append([]domain.ReviewRun{}, created...)
	triggerRuns = append(triggerRuns, runs...)
	resultRun := launchRun
	createdFlag := len(created) > 0 || len(restarted) > 0
	return TriggerResult{Run: resultRun, ReviewerHandleID: legacyReviewerHandle(reviewRow), Created: createdFlag, Reviews: reviews, Runs: triggerRuns, CreatedRuns: created, ReviewerSurface: reviewerSurface(reviewRow)}, nil
}

func autoReviewSessionReason(worker domain.SessionRecord, now time.Time) string {
	switch {
	case !worker.AutoReviewEnabled:
		return "disabled"
	case worker.Kind != domain.KindWorker:
		return "not_worker"
	case worker.ReviewOnly || worker.Metadata.TaskRole == domain.TaskRoleQA:
		return "review_only_worker"
	case worker.IsTerminated:
		return "terminated"
	case worker.Activity.State != domain.ActivityIdle:
		return "not_idle"
	case worker.Activity.LastActivityAt.IsZero() || now.Sub(worker.Activity.LastActivityAt) < time.Minute:
		return "idle_threshold_not_met"
	default:
		return ""
	}
}

// autoReviewPushGate is the auto-review gate for a push-driven pass. The push
// is itself the freshness proof — the pushed head cannot race unpushed work —
// so the sweep's idle and idle-threshold checks do not apply. Enabled, kind,
// and liveness stay enforced; the engine also rejects terminated workers below.
func autoReviewPushGate(worker domain.SessionRecord) string {
	switch {
	case !worker.AutoReviewEnabled:
		return "disabled"
	case worker.Kind != domain.KindWorker:
		return "not_worker"
	default:
		return ""
	}
}

// ApplyLocalHeads plans open PRs against locally observed remote tips instead
// of the stored (provider-polled) head, so a push-driven trigger does not wait
// for the SCM observer. Terminal PRs keep their stored facts. It mutates the
// slice in place; callers pass their own copies.
func ApplyLocalHeads(prs []domain.PullRequest, heads map[string]string) {
	if len(heads) == 0 {
		return
	}
	for i := range prs {
		if prs[i].Merged || prs[i].Closed {
			continue
		}
		if sha := heads[prs[i].SourceBranch]; sha != "" {
			prs[i].HeadSHA = sha
		}
	}
}

// maxReviewersPerHead resolves the project's per-head reviewer cap. Without a
// project record, or when the project cannot be read, the default of one
// reviewer per head applies: the gate fails closed.
func (e *Engine) maxReviewersPerHead(ctx stdctx.Context, worker domain.SessionRecord) int {
	if e.projects == nil {
		return 1
	}
	proj, ok, err := e.projects.GetProject(ctx, string(worker.ProjectID))
	if err != nil || !ok {
		return 1
	}
	return proj.Config.MaxReviewersPerHeadLimit()
}

// reviewerCountOnHead counts the distinct reviewers with a live or completed
// pass on one PR head, counting the pass this trigger is about to start.
// Failed and cancelled passes never produced a review, so they do not count.
// Legacy runs recorded before harnesses were stamped count as this trigger's
// reviewer, so re-triggering the session reviewer stays within the cap.
func reviewerCountOnHead(runs []domain.ReviewRun, prURL, targetSHA string, harness domain.ReviewerHarness) int {
	known := []domain.ReviewerHarness{harness}
	for _, run := range runs {
		if run.PRURL != prURL || run.TargetSHA != targetSHA {
			continue
		}
		if run.Status != domain.ReviewRunRunning && run.Verdict != domain.VerdictApproved && run.Verdict != domain.VerdictChangesRequested {
			continue
		}
		runHarness := run.Harness
		if runHarness == "" {
			runHarness = harness
		}
		duplicate := false
		for _, k := range known {
			if k == runHarness {
				duplicate = true
				break
			}
		}
		if !duplicate {
			known = append(known, runHarness)
		}
	}
	return len(known)
}

// noTrackedPRMessage explains a trigger with no PR to review and gives the
// exact retry command, since the PR may simply not be discovered yet. It says
// the worker's branch has no open PR only when a lookup found none.
func noTrackedPRMessage(worker domain.SessionRecord, branchLookupFoundNone bool) string {
	retry := fmt.Sprintf("`ao review trigger %s --pr <url>`", worker.ID)
	if branch := strings.TrimSpace(worker.Metadata.Branch); branch != "" && branchLookupFoundNone {
		return fmt.Sprintf("AO is not tracking an open PR for worker %q yet and found no open PR from its branch %q; if you just opened one, run %s with that PR's URL", worker.ID, branch, retry)
	}
	return fmt.Sprintf("AO is not tracking an open PR for worker %q yet; if you just opened one, run %s with that PR's URL", worker.ID, retry)
}

// headHasReview reports whether any reviewer has a running or completed pass
// on the PR head. Failed and cancelled passes never produced a review.
func headHasReview(runs []domain.ReviewRun, prURL, targetSHA string) bool {
	for _, run := range runs {
		if run.PRURL != prURL || run.TargetSHA != targetSHA {
			continue
		}
		if run.Status == domain.ReviewRunRunning || run.Verdict == domain.VerdictApproved || run.Verdict == domain.VerdictChangesRequested {
			return true
		}
	}
	return false
}

func headRunningForHarness(runs []domain.ReviewRun, prURL, targetSHA string, harness domain.ReviewerHarness) bool {
	for _, run := range runs {
		if run.PRURL == prURL && run.TargetSHA == targetSHA && run.Status == domain.ReviewRunRunning && (run.Harness == harness || run.Harness == "") {
			return true
		}
	}
	return false
}

// blockedPRReviewReason explains an explicit trigger when none of the
// selected PRs is eligible and at least one is a draft or has a confirmed
// merge conflict. Mixed batches with an eligible PR use the normal planner.
func blockedPRReviewReason(prs []domain.PullRequest) string {
	var reasons []string
	for _, pr := range prs {
		switch prReviewIneligibility(pr) {
		case reviewEligible:
			return ""
		case reviewDraft:
			reasons = append(reasons, fmt.Sprintf("PR #%d is a draft; mark it Ready for review first", pr.Number))
		case reviewMergeConflict:
			reasons = append(reasons, fmt.Sprintf("PR #%d has merge conflicts; resolve them and push the updated head before review", pr.Number))
		}
	}
	return strings.Join(reasons, "; ")
}

// nothingToReviewError explains why a trigger that asked not to reuse silently
// started nothing. It names the first reviewable PR head, so the caller sees
// which commit is already covered and what to do next. noOpenPR, when set,
// explains a session whose tracked PRs are all closed or merged.
func nothingToReviewError(reviews []PRReviewState, runs []domain.ReviewRun, harness domain.ReviewerHarness, rerun bool, noOpenPR string) error {
	for _, review := range reviews {
		if review.Status == ReviewStateIneligible {
			continue
		}
		sha := shortSHA(review.TargetSHA)
		if rerun {
			return fmt.Errorf("%w: %s is already reviewing PR #%d head %s; wait for it, cancel it with `ao review cancel`, or choose another reviewer with --agent", ErrReviewAlreadyRunning, harness, review.PRNumber, sha)
		}
		for _, run := range runs {
			if run.PRURL == review.PRURL && run.TargetSHA == review.TargetSHA && run.Status == domain.ReviewRunRunning {
				return fmt.Errorf("%w: %s is already reviewing PR #%d head %s; wait for its result, or pass --rerun to add another reviewer", ErrReviewAlreadyRunning, run.Harness, review.PRNumber, sha)
			}
		}
		verdict := "reviewed"
		if review.LatestRun != nil && review.LatestRun.Verdict != domain.VerdictNone {
			verdict = string(review.LatestRun.Verdict)
		}
		return fmt.Errorf("%w: PR #%d head %s was already reviewed (%s); push new commits, or pass --rerun to review this commit again. If you just pushed, wait a few seconds and run it again", ErrHeadAlreadyReviewed, review.PRNumber, sha, verdict)
	}
	if noOpenPR != "" {
		return fmt.Errorf("%w: %s", ErrInvalid, noOpenPR)
	}
	return fmt.Errorf("%w: no open PR head to review", ErrInvalid)
}

// hasOpenPR reports whether any of prs is neither closed nor merged.
func hasOpenPR(prs []domain.PullRequest) bool {
	for _, pr := range prs {
		if !pr.Merged && !pr.Closed {
			return true
		}
	}
	return false
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// SwitchReviewer serializes reviewer preference changes with trigger/restore
// and returns the authoritative post-switch review state.
func (e *Engine) SwitchReviewer(
	ctx stdctx.Context,
	workerID domain.SessionID,
	harness domain.ReviewerHarness,
	config domain.AgentConfig,
) (SessionReviews, error) {
	if workerID == "" {
		return SessionReviews{}, fmt.Errorf("%w: worker session id is required", ErrInvalid)
	}
	if harness != "" && !harness.IsKnown() {
		return SessionReviews{}, fmt.Errorf("%w: unknown reviewer harness %q", ErrInvalid, harness)
	}
	if err := config.Validate(); err != nil {
		return SessionReviews{}, fmt.Errorf("%w: reviewer config: %w", ErrInvalid, err)
	}
	if err := e.waitForChatRecovery(ctx); err != nil {
		return SessionReviews{}, err
	}
	unlock := e.lockWorker(workerID)
	defer unlock()

	worker, ok, err := e.sessions.GetSession(ctx, workerID)
	if err != nil {
		return SessionReviews{}, err
	}
	if !ok {
		return SessionReviews{}, fmt.Errorf("%w: worker session %q", ErrNotFound, workerID)
	}
	previousSelected, previousConfig, _, err := e.reviewerSelection(ctx, worker)
	if err != nil {
		return SessionReviews{}, err
	}
	if ok, err := e.store.SetSessionReviewerConfig(ctx, workerID, harness, config, e.clock()); err != nil {
		return SessionReviews{}, err
	} else if !ok {
		return SessionReviews{}, fmt.Errorf("%w: worker session %q", ErrNotFound, workerID)
	}
	worker.ReviewerHarness = harness
	worker.ReviewerConfig = config
	selected, selectedConfig, _, err := e.reviewerSelection(ctx, worker)
	if err != nil {
		return SessionReviews{}, err
	}
	reviewRows, err := e.store.ListReviewsBySession(ctx, workerID)
	if err != nil {
		return SessionReviews{}, err
	}
	if err := e.destroyOtherReviewerHandles(ctx, workerID, selected, reviewRows); err != nil {
		return SessionReviews{}, err
	}
	if previousSelected == selected && !agentConfigsEqual(previousConfig, selectedConfig) {
		if err := e.resetReviewerRuntimeLocked(ctx, workerID, selected); err != nil {
			return SessionReviews{}, err
		}
	}
	if _, err := e.restoreReviewerLocked(ctx, workerID, worker, selected, selectedConfig); err != nil {
		return SessionReviews{}, err
	}
	return e.listLocked(ctx, workerID, selected, true)
}

func reviewerPaneReusable(reviewRow domain.Review, hadRunningReviewer bool) bool {
	if strings.TrimSpace(reviewRow.AgentSessionID) != "" {
		return true
	}
	return hadRunningReviewer
}

// HasRunningRun reports whether the harness has an active pass on any head,
// including legacy runs with no recorded harness.
func HasRunningRun(runs []domain.ReviewRun, harness domain.ReviewerHarness) bool {
	for _, run := range runs {
		if (run.Harness == harness || run.Harness == "") && run.Status == domain.ReviewRunRunning {
			return true
		}
	}
	return false
}

func (e *Engine) destroyOtherReviewerHandles(ctx stdctx.Context, workerID domain.SessionID, selected domain.ReviewerHarness, reviews []domain.Review) error {
	for _, review := range reviews {
		if review.Harness == selected || review.ReviewerHandleID == "" {
			continue
		}
		if err := e.launcher.Destroy(ctx, review.ReviewerHandleID); err != nil {
			return err
		}
		if err := e.store.ClearReviewerHandleByHarness(ctx, workerID, review.Harness); err != nil {
			return err
		}
		if _, err := e.store.CancelRunningReviewRunsBySessionAndHarness(ctx, workerID, review.Harness, "cancelled because reviewer agent was switched"); err != nil {
			return err
		}
	}
	return nil
}

// destroyIdleOtherReviewerHandles releases other reviewers' panes that have no
// running pass, while leaving any reviewer that is still working alone.
func (e *Engine) destroyIdleOtherReviewerHandles(ctx stdctx.Context, workerID domain.SessionID, selected domain.ReviewerHarness, reviews []domain.Review, runs []domain.ReviewRun) error {
	idle := make([]domain.Review, 0, len(reviews))
	for _, review := range reviews {
		if review.Harness != selected && !reviewRunsContainRunningForReview(runs, review) {
			idle = append(idle, review)
		}
	}
	return e.destroyOtherReviewerHandles(ctx, workerID, selected, idle)
}

func reviewRunsContainRunningForReview(runs []domain.ReviewRun, review domain.Review) bool {
	for _, run := range runs {
		if run.Status == domain.ReviewRunRunning && (run.ReviewID == review.ID || run.Harness == review.Harness) {
			return true
		}
	}
	return false
}

func (e *Engine) resetReviewerRuntimeLocked(ctx stdctx.Context, workerID domain.SessionID, harness domain.ReviewerHarness) error {
	review, ok, err := e.store.GetReviewBySessionAndHarness(ctx, workerID, harness)
	if err != nil || !ok {
		return err
	}
	if review.ReviewerHandleID != "" {
		if err := e.launcher.Destroy(ctx, review.ReviewerHandleID); err != nil {
			return err
		}
		if err := e.store.ClearReviewerHandleByHarness(ctx, workerID, harness); err != nil {
			return err
		}
	}
	if _, err := e.store.UpdateReviewAgentSessionID(ctx, review.ID, ""); err != nil {
		return err
	}
	return nil
}

// RestoreReviewer relaunches the reviewer terminal for a restored worker when
// that worker already has review history. It does not create review_run rows or
// start a review; explicit trigger remains the only path that starts review
// work.
func (e *Engine) RestoreReviewer(ctx stdctx.Context, workerID domain.SessionID) (RestoreReviewerResult, error) {
	if workerID == "" {
		return RestoreReviewerResult{}, fmt.Errorf("%w: worker session id is required", ErrInvalid)
	}
	if err := e.waitForChatRecovery(ctx); err != nil {
		return RestoreReviewerResult{}, err
	}
	unlock := e.lockWorker(workerID)
	defer unlock()
	worker, ok, err := e.sessions.GetSession(ctx, workerID)
	if err != nil {
		return RestoreReviewerResult{}, err
	}
	if !ok {
		return RestoreReviewerResult{}, fmt.Errorf("%w: worker session %q", ErrNotFound, workerID)
	}
	if worker.IsTerminated || worker.Metadata.WorkspacePath == "" {
		return RestoreReviewerResult{}, nil
	}
	harness, config, _, err := e.reviewerSelection(ctx, worker)
	if err != nil {
		return RestoreReviewerResult{}, err
	}
	return e.restoreReviewerLocked(ctx, workerID, worker, harness, config)
}

// RecoverChatReviewers restores each durable chat reviewer by its persisted
// review row. It must not re-resolve the worker's current reviewer preference:
// that preference may have changed since this particular reviewer started.
func (e *Engine) RecoverChatReviewers(ctx stdctx.Context) error {
	reviews, err := e.store.ListRecoverableChatReviews(ctx)
	if err != nil {
		return err
	}
	var recoveryErrors []error
	for _, review := range reviews {
		if _, restoreErr := e.restoreRecoverableChatReviewer(ctx, review); restoreErr != nil {
			if _, recordErr := e.store.RecordReviewChatControllerError(ctx, review.ID, restoreErr.Error(), e.clock()); recordErr != nil {
				recoveryErrors = append(recoveryErrors, fmt.Errorf("record reviewer %s recovery error: %w", review.ID, recordErr))
			}
			recoveryErrors = append(recoveryErrors, fmt.Errorf("recover reviewer %s: %w", review.ID, restoreErr))
		}
	}
	return errors.Join(recoveryErrors...)
}

// SweepDaemonRestartOrphans reconciles every session whose review runs still
// say running. It runs once at daemon startup: List reconciles lazily, per
// session, so after a daemon crash a run whose reviewer carrier died during
// the outage stays "running" until someone happens to open the session — and
// a reviewer restore in the meantime re-points the row at a fresh pane,
// hiding the dead launch from every later probe. The same gated
// reconciliation List uses does the conversion, so only a confirmed-dead
// carrier fails a run; a reviewer that survived the crash keeps its running
// pass, and its result can still land on the new daemon.
func (e *Engine) SweepDaemonRestartOrphans(ctx stdctx.Context) error {
	if err := e.waitForChatRecovery(ctx); err != nil {
		return err
	}
	sessionIDs, err := e.store.ListSessionsWithRunningReviewRuns(ctx)
	if err != nil {
		return err
	}
	var sweepErrs []error
	for _, workerID := range sessionIDs {
		if err := e.sweepSessionOrphans(ctx, workerID); err != nil {
			sweepErrs = append(sweepErrs, fmt.Errorf("sweep review orphans for session %s: %w", workerID, err))
		}
	}
	return errors.Join(sweepErrs...)
}

func (e *Engine) sweepSessionOrphans(ctx stdctx.Context, workerID domain.SessionID) error {
	unlock := e.lockWorker(workerID)
	defer unlock()
	runs, err := e.store.ListReviewRunsBySession(ctx, workerID)
	if err != nil {
		return err
	}
	reviewRows, err := e.store.ListReviewsBySession(ctx, workerID)
	if err != nil {
		return err
	}
	for i := range reviewRows {
		if _, err := e.reconcileExitedReviewer(ctx, &reviewRows[i], runs); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) restoreRecoverableChatReviewer(ctx stdctx.Context, review domain.Review) (RestoreReviewerResult, error) {
	unlock := e.lockWorker(review.SessionID)
	defer unlock()
	current, exists, err := e.store.GetReviewBySessionAndHarness(ctx, review.SessionID, review.Harness)
	if err != nil {
		return RestoreReviewerResult{}, err
	}
	if !exists || current.ID != review.ID || current.IsArchived {
		return RestoreReviewerResult{}, nil
	}
	review = current
	worker, ok, err := e.sessions.GetSession(ctx, review.SessionID)
	if err != nil {
		return RestoreReviewerResult{}, err
	}
	if !ok {
		return RestoreReviewerResult{}, fmt.Errorf("%w: worker session %q", ErrNotFound, review.SessionID)
	}
	if worker.IsTerminated || worker.Metadata.WorkspacePath == "" {
		return RestoreReviewerResult{}, nil
	}
	runs, err := e.store.ListReviewRunsBySession(ctx, review.SessionID)
	if err != nil {
		return RestoreReviewerResult{}, err
	}
	return e.restorePersistedChatReviewerLocked(ctx, worker, review, reviewRunsForReview(runs, review.ID))
}

func (e *Engine) restorePersistedChatReviewerLocked(ctx stdctx.Context, worker domain.SessionRecord, review domain.Review, previousRuns []domain.ReviewRun) (RestoreReviewerResult, error) {
	if review.ReviewerHandleID != "" {
		alive, err := e.launcher.Alive(ctx, review.ReviewerHandleID, review.ReviewerLaunchID)
		if err != nil {
			return RestoreReviewerResult{}, err
		}
		if alive {
			return RestoreReviewerResult{ReviewerHandleID: review.ReviewerHandleID}, nil
		}
	}
	if review.InterfaceMode == domain.ReviewerInterfaceChat && e.launcher.InterfaceMode(review.Harness) != domain.ReviewerInterfaceChat {
		if err := e.stopReviewChatWork(ctx, review); err != nil {
			return RestoreReviewerResult{}, err
		}
		if _, err := e.store.CancelRunningReviewRunsBySessionAndHarness(ctx, worker.ID, review.Harness, "cancelled because reviewer Chat is unavailable"); err != nil {
			return RestoreReviewerResult{}, err
		}
		if err := e.setReviewerInterfaceMode(ctx, review.ID, domain.ReviewerInterfaceTUI, e.clock()); err != nil {
			return RestoreReviewerResult{}, err
		}
		if _, err := e.store.UpdateReviewAgentSessionID(ctx, review.ID, ""); err != nil {
			return RestoreReviewerResult{}, err
		}
		review.InterfaceMode = domain.ReviewerInterfaceTUI
		review.AgentSessionID = ""
		review.ProviderConversationID = ""
	}
	launchID := e.newID()
	projectEnv, err := e.projectEnv(ctx, worker.ProjectID)
	if err != nil {
		return RestoreReviewerResult{}, err
	}
	releaseHarness, err := e.beginHarnessUse(review.Harness)
	if err != nil {
		return RestoreReviewerResult{}, err
	}
	defer releaseHarness()
	// The relaunched reviewer must resolve its gateway the same way a fresh
	// launch does: AO no longer writes Claude settings files, so AgentConfig's
	// launch-env overlay is the only channel that carries it.
	_, config, _, err := e.reviewerSelection(ctx, worker)
	if err != nil {
		return RestoreReviewerResult{}, err
	}
	launch, err := e.launcher.RestoreTerminal(ctx, LaunchSpec{ReviewSessionID: review.ID, LaunchID: launchID, WorkerID: worker.ID, ProjectID: worker.ProjectID, ProjectEnv: projectEnv, Harness: review.Harness, AgentConfig: config, WorkspacePath: worker.Metadata.WorkspacePath, AgentSessionID: review.AgentSessionID, ProviderConversationID: review.ProviderConversationID, PreviousRuns: previousRuns, InterfaceMode: review.InterfaceMode})
	if err != nil {
		return RestoreReviewerResult{}, fmt.Errorf("restore reviewer: %w", err)
	}
	agentSessionID := review.AgentSessionID
	if launch.AgentSessionID != "" {
		agentSessionID = launch.AgentSessionID
	}
	if _, err := e.upsertReview(ctx, worker, review.Harness, launch.HandleID, agentSessionID, launch.LaunchID, "", e.clock()); err != nil {
		_ = e.launcher.Destroy(ctx, launch.HandleID)
		return RestoreReviewerResult{}, err
	}
	return RestoreReviewerResult{ReviewerHandleID: launch.HandleID, Restored: true}, nil
}

func (e *Engine) restoreReviewerLocked(
	ctx stdctx.Context,
	workerID domain.SessionID,
	worker domain.SessionRecord,
	harness domain.ReviewerHarness,
	config domain.AgentConfig,
) (RestoreReviewerResult, error) {
	reviewRows, err := e.store.ListReviewsBySession(ctx, workerID)
	if err != nil {
		return RestoreReviewerResult{}, err
	}
	runs, err := e.store.ListReviewRunsBySession(ctx, workerID)
	if err != nil {
		return RestoreReviewerResult{}, err
	}
	// Restoring the selected reviewer must not cancel another reviewer that is
	// still running alongside it; only idle panes of other reviewers go. One
	// whose pane did not survive cannot finish, so its passes are cancelled
	// rather than left looking like a review still in progress.
	if err := e.destroyIdleOtherReviewerHandles(ctx, workerID, harness, reviewRows, runs); err != nil {
		return RestoreReviewerResult{}, err
	}
	for _, other := range reviewRows {
		if other.Harness == harness || !reviewRunsContainRunningForReview(runs, other) {
			continue
		}
		// A Chat reviewer has no pane by design; RecoverChatReviewers restores
		// its durable conversation, so a missing handle is not a dead reviewer.
		if other.InterfaceMode == domain.ReviewerInterfaceChat {
			continue
		}
		if _, err := e.cancelStaleRunningRuns(ctx, workerID, other.Harness, other, true, runs); err != nil {
			return RestoreReviewerResult{}, err
		}
	}
	reviewRow, hasReview, err := e.store.GetReviewBySessionAndHarness(ctx, workerID, harness)
	if err != nil {
		return RestoreReviewerResult{}, err
	}
	if hasReview && reviewRow.IsArchived {
		return RestoreReviewerResult{}, nil
	}
	previousRuns := reviewRunsForHarness(runs, harness)
	if !hasReview && len(previousRuns) == 0 {
		return RestoreReviewerResult{}, nil
	}
	if hasReview && reviewRow.ReviewerHandleID != "" {
		alive, err := e.launcher.Alive(ctx, reviewRow.ReviewerHandleID, reviewRow.ReviewerLaunchID)
		if err != nil {
			return RestoreReviewerResult{}, err
		}
		if alive {
			return RestoreReviewerResult{ReviewerHandleID: reviewRow.ReviewerHandleID, Restored: false}, nil
		}
	}
	agentSessionID := ""
	if hasReview {
		agentSessionID = reviewRow.AgentSessionID
	} else {
		reviewRow, err = e.upsertReview(ctx, worker, harness, "", "", "", domain.ActivityIdle, e.clock())
		if err != nil {
			return RestoreReviewerResult{}, err
		}
	}
	launchID := e.newID()
	// A reviewer being relaunched is no longer "exited". Clear that before the
	// launch so clients stop offering Restore for a reviewer that is back, while
	// state the new process reports through its hooks during launch still wins
	// (the finalizing upsert below preserves it).
	restoredActivity := domain.ActivityState("")
	wasExited := reviewRow.ReviewerActivityState == domain.ActivityExited
	if wasExited {
		restoredActivity = domain.ActivityIdle
	}
	reviewRow, err = e.upsertReview(ctx, worker, harness, reviewRow.ReviewerHandleID, agentSessionID, launchID, restoredActivity, e.clock())
	if err != nil {
		return RestoreReviewerResult{}, err
	}
	if !hasReview {
		reviewRow.InterfaceMode = e.launcher.InterfaceMode(harness)
		if err := e.setReviewerInterfaceMode(ctx, reviewRow.ID, reviewRow.InterfaceMode, e.clock()); err != nil {
			return RestoreReviewerResult{}, err
		}
	} else if reviewRow.InterfaceMode == domain.ReviewerInterfaceChat && e.launcher.InterfaceMode(harness) != domain.ReviewerInterfaceChat {
		if err := e.stopReviewChatWork(ctx, reviewRow); err != nil {
			return RestoreReviewerResult{}, err
		}
		if _, err := e.store.CancelRunningReviewRunsBySessionAndHarness(ctx, worker.ID, harness, "cancelled because reviewer Chat is unavailable"); err != nil {
			return RestoreReviewerResult{}, err
		}
		if err := e.setReviewerInterfaceMode(ctx, reviewRow.ID, domain.ReviewerInterfaceTUI, e.clock()); err != nil {
			return RestoreReviewerResult{}, err
		}
		if _, err := e.store.UpdateReviewAgentSessionID(ctx, reviewRow.ID, ""); err != nil {
			return RestoreReviewerResult{}, err
		}
		reviewRow.InterfaceMode = domain.ReviewerInterfaceTUI
		reviewRow.AgentSessionID = ""
		agentSessionID = ""
	}
	projectEnv, err := e.projectEnv(ctx, worker.ProjectID)
	if err != nil {
		return RestoreReviewerResult{}, err
	}
	releaseHarness, err := e.beginHarnessUse(harness)
	if err != nil {
		return RestoreReviewerResult{}, err
	}
	defer releaseHarness()
	launch, err := e.launcher.RestoreTerminal(ctx, LaunchSpec{
		ReviewSessionID:      reviewRow.ID,
		LaunchID:             launchID,
		WorkerID:             worker.ID,
		ProjectID:            worker.ProjectID,
		ProjectEnv:           projectEnv,
		Harness:              harness,
		AgentConfig:          config,
		WorkspacePath:        worker.Metadata.WorkspacePath,
		AgentSessionID:       agentSessionID,
		RequireNativeHistory: harness == domain.ReviewerCodex && strings.TrimSpace(agentSessionID) != "",
		PreviousRuns:         previousRuns,
		InterfaceMode:        reviewRow.InterfaceMode,
	})
	if err != nil {
		restoreErr := fmt.Errorf("restore reviewer: %w", err)
		if wasExited {
			// The relaunch failed, so the reviewer is still gone.
			if _, markErr := e.upsertReview(ctx, worker, harness, reviewRow.ReviewerHandleID, agentSessionID, launchID, domain.ActivityExited, e.clock()); markErr != nil {
				restoreErr = errors.Join(restoreErr, markErr)
			}
		}
		if failErr := e.failRunningRestoredRuns(ctx, previousRuns, restoreErr.Error()); failErr != nil {
			return RestoreReviewerResult{}, errors.Join(restoreErr, failErr)
		}
		return RestoreReviewerResult{}, restoreErr
	}
	if !launch.NativeResumed {
		const reason = "reviewer native conversation was unavailable during restore; retry the review"
		if err := e.failRunningRestoredRuns(ctx, previousRuns, reason); err != nil {
			_ = e.launcher.Destroy(ctx, launch.HandleID)
			return RestoreReviewerResult{}, err
		}
	}
	// The relaunch only happened because the previous launch was confirmed dead
	// (or had no handle at all), so its unfinished passes can never complete:
	// this fresh idle pane waits for a new task file. Fail them instead of
	// leaving a running run whose only remaining effect is a spinning card and
	// a re-trigger blocked by the same-commit idempotency check.
	if err := e.failRunningRestoredRuns(ctx, previousRuns, reviewerExitedBeforeSubmission); err != nil {
		_ = e.launcher.Destroy(ctx, launch.HandleID)
		return RestoreReviewerResult{}, err
	}
	if launch.AgentSessionID != "" {
		agentSessionID = launch.AgentSessionID
	}
	if _, err := e.upsertReview(ctx, worker, harness, launch.HandleID, agentSessionID, launch.LaunchID, "", e.clock()); err != nil {
		_ = e.launcher.Destroy(ctx, launch.HandleID)
		return RestoreReviewerResult{}, err
	}
	return RestoreReviewerResult{ReviewerHandleID: launch.HandleID, Restored: true}, nil
}

func (e *Engine) failRunningRestoredRuns(ctx stdctx.Context, runs []domain.ReviewRun, body string) error {
	for _, run := range runs {
		if run.Status != domain.ReviewRunRunning {
			continue
		}
		if _, err := e.store.UpdateReviewRunResult(ctx, run.ID, domain.ReviewRunFailed, domain.VerdictNone, body, "", "", run.AutoInjectReview); err != nil {
			return fmt.Errorf("fail review run %q after reviewer restore: %w", run.ID, err)
		}
	}
	return nil
}

// TeardownReviewerTerminal destroys reviewer panes before shutdown removes the
// worker worktree, but preserves review rows and native agent session ids so
// worker restore can recreate the reviewer terminal later.
func (e *Engine) TeardownReviewerTerminal(ctx stdctx.Context, workerID domain.SessionID) error {
	if workerID == "" {
		return fmt.Errorf("%w: worker session id is required", ErrInvalid)
	}
	if err := e.waitForChatRecovery(ctx); err != nil {
		return err
	}
	unlock := e.lockWorker(workerID)
	defer unlock()
	reviews, err := e.store.ListReviewsBySession(ctx, workerID)
	if err != nil {
		return err
	}
	for _, review := range reviews {
		if review.ReviewerHandleID == "" {
			continue
		}
		if err := e.launcher.Destroy(ctx, review.ReviewerHandleID); err != nil {
			return err
		}
	}
	if len(reviews) > 0 {
		if err := e.store.ClearReviewerHandle(ctx, workerID); err != nil {
			return err
		}
	}
	return nil
}

// ReapCompletedReviewers stops the reviewer panes whose last pass ended with
// the given runs (fork issue #364). A terminal reviewer pane has no sessions
// row, so one left running after its work completed is invisible to the
// session registry and the process inventory mis-files its tree as orphaned;
// the submission that completed the runs therefore destroys the pane through
// the normal PTY shutdown path once nothing is running for it any more. Chat
// reviewers have no pane and keep their conversation; archived rows are
// already retired. Best effort: a failed reap is logged and left to the next
// submission — it must never fail the submission that already published.
func (e *Engine) ReapCompletedReviewers(ctx stdctx.Context, workerID domain.SessionID, runs []domain.ReviewRun) {
	if workerID == "" || len(runs) == 0 {
		return
	}
	// The submit path hands us the reviewer CLI's HTTP request context, which
	// dies with the CLI process — often between the store reads above and the
	// pane teardown, so every reap used to fail at Destroy with "context
	// canceled" (fork issue #371). Run the whole reap on an independent,
	// bounded context instead: publication already settled, so nothing here
	// may depend on the caller still being connected.
	ctx, cancel := stdctx.WithTimeout(stdctx.WithoutCancel(ctx), reapReviewerBudget)
	defer cancel()
	// The worker lock keeps the running-run check truthful against a
	// concurrent trigger: one that is mid-launch holds this lock and its runs
	// are already inserted before the lock frees.
	unlock := e.lockWorker(workerID)
	defer unlock()
	reviews, err := e.store.ListReviewsBySession(ctx, workerID)
	if err != nil {
		slog.Default().WarnContext(ctx, "reviewer reap: list reviews failed", "session", workerID, "err", err)
		return
	}
	byID := make(map[string]domain.Review, len(reviews))
	byHarness := make(map[domain.ReviewerHarness]domain.Review, len(reviews))
	for _, review := range reviews {
		byID[review.ID] = review
		byHarness[review.Harness] = review
	}
	running, err := e.store.ListRunningReviewRunsBySession(ctx, workerID)
	if err != nil {
		slog.Default().WarnContext(ctx, "reviewer reap: list running runs failed", "session", workerID, "err", err)
		return
	}
	reaped := map[string]bool{}
	for _, run := range runs {
		review, ok := byID[run.ReviewID]
		if !ok && run.ReviewID == "" {
			// Legacy runs predate per-harness review ids; they belong to the
			// worker's reviewer for the run's harness.
			review, ok = byHarness[run.Harness]
		}
		if !ok || reaped[review.ID] {
			continue
		}
		reaped[review.ID] = true
		e.reapCompletedReviewer(ctx, workerID, review, running)
	}
}

// reapReviewerBudget bounds the detached reap so a wedged pane teardown cannot
// pin the worker lock forever. It is bounded like the detached teardown
// budgets in session_manager (reapSupersededBudget, terminalIntentBudget) —
// not the session kill-teardown budget.
const reapReviewerBudget = 15 * time.Second

// reapCompletedReviewer destroys one reviewer's pane when no run of its review
// is running any more, and clears the stored handle so the next trigger spawns
// a fresh pane instead of probing a dead one. The native agent session id is
// deliberately kept: restore recreates the pane and resumes that conversation.
func (e *Engine) reapCompletedReviewer(ctx stdctx.Context, workerID domain.SessionID, review domain.Review, running []domain.ReviewRun) {
	if review.ID == "" || review.IsArchived || review.InterfaceMode == domain.ReviewerInterfaceChat || review.ReviewerHandleID == "" {
		return
	}
	for _, run := range running {
		if runBelongsToReview(run, review) {
			return
		}
	}
	slog.Default().InfoContext(ctx, "reaping completed reviewer pane", "review", review.ID, "session", workerID, "handle", review.ReviewerHandleID)
	if err := e.launcher.Destroy(ctx, review.ReviewerHandleID); err != nil {
		slog.Default().WarnContext(ctx, "reviewer reap: destroy failed", "review", review.ID, "handle", review.ReviewerHandleID, "err", err)
		return
	}
	if err := e.store.ClearReviewerHandleByHarness(ctx, workerID, review.Harness); err != nil {
		slog.Default().WarnContext(ctx, "reviewer reap: clear handle failed", "review", review.ID, "harness", review.Harness, "err", err)
	}
}

// runBelongsToReview matches a run to the reviewer serving it, including the
// legacy rows that predate per-harness runs and belong to whichever reviewer
// is current — the same matching cancelStaleRunningRuns applies.
func runBelongsToReview(run domain.ReviewRun, review domain.Review) bool {
	if run.ReviewID != "" {
		return run.ReviewID == review.ID
	}
	return run.Harness == "" || run.Harness == review.Harness
}

func autoReviewHeadBlocked(runs []domain.ReviewRun, prURL, targetSHA string, harness domain.ReviewerHarness) bool {
	failedAutoRuns := 0
	for _, run := range runs {
		if run.PRURL != prURL || run.TargetSHA != targetSHA || (run.Harness != harness && run.Harness != "") {
			continue
		}
		if run.Status == domain.ReviewRunRunning || run.Status == domain.ReviewRunCancelled || run.Verdict == domain.VerdictApproved || run.Verdict == domain.VerdictChangesRequested {
			return true
		}
		if run.Status == domain.ReviewRunFailed && run.TriggerSource == domain.ReviewTriggerAuto {
			failedAutoRuns++
			if failedAutoRuns >= autoReviewFailedRetryLimit {
				return true
			}
		}
	}
	return false
}

func reviewRunsForHarness(runs []domain.ReviewRun, harness domain.ReviewerHarness) []domain.ReviewRun {
	out := make([]domain.ReviewRun, 0, len(runs))
	for _, run := range runs {
		if run.Harness == harness {
			out = append(out, run)
		}
	}
	return out
}

func reviewRunsForReview(runs []domain.ReviewRun, reviewID string) []domain.ReviewRun {
	out := make([]domain.ReviewRun, 0, len(runs))
	for _, run := range runs {
		if run.ReviewID == reviewID {
			out = append(out, run)
		}
	}
	return out
}

// cancelStaleRunningRuns fails this reviewer's running passes when its pane is
// gone. It is scoped to one reviewer so a dead pane cannot cancel another
// reviewer that is still working on the same worker.
func (e *Engine) cancelStaleRunningRuns(ctx stdctx.Context, workerID domain.SessionID, harness domain.ReviewerHarness, reviewRow domain.Review, hasReview bool, runs []domain.ReviewRun) (bool, error) {
	hasRunning := false
	for _, run := range runs {
		if run.SessionID == workerID && run.Status == domain.ReviewRunRunning && run.Verdict == domain.VerdictNone && (run.Harness == harness || run.Harness == "") {
			hasRunning = true
			break
		}
	}
	if !hasRunning {
		return false, nil
	}
	if hasReview && reviewRow.ReviewerHandleID != "" {
		alive, err := e.launcher.Alive(ctx, reviewRow.ReviewerHandleID, reviewRow.ReviewerLaunchID)
		if err != nil {
			return false, err
		}
		if alive {
			return false, nil
		}
	}
	for _, h := range []domain.ReviewerHarness{harness, ""} {
		// Legacy rows predate per-harness runs and belong to whichever reviewer
		// is current, so they go with it.
		if _, err := e.store.CancelRunningReviewRunsBySessionAndHarness(ctx, workerID, h, "cancelled because reviewer terminal is unavailable"); err != nil {
			return false, err
		}
	}
	return true, nil
}

func reviewLaunchSpec(
	worker domain.SessionRecord,
	harness domain.ReviewerHarness,
	config domain.AgentConfig,
	run domain.ReviewRun,
	queue []ports.ReviewTask,
	index int,
	agentSessionID string,
	launchID string,
) LaunchSpec {
	return LaunchSpec{
		RunID:           run.ID,
		BatchID:         run.BatchID,
		ReviewSessionID: run.ReviewID,
		LaunchID:        launchID,
		WorkerID:        worker.ID,
		ProjectID:       worker.ProjectID,
		Harness:         harness,
		AgentConfig:     config,
		WorkspacePath:   worker.Metadata.WorkspacePath,
		AgentSessionID:  agentSessionID,
		PreviousRuns:    nil,
		PRURL:           run.PRURL,
		TargetSHA:       run.TargetSHA,
		ReviewQueue:     queue,
		ReviewIndex:     index,
	}
}

func reviewQueue(runs []domain.ReviewRun) []ports.ReviewTask {
	queue := make([]ports.ReviewTask, 0, len(runs))
	for _, run := range runs {
		queue = append(queue, ports.ReviewTask{
			RunID:     run.ID,
			PRURL:     run.PRURL,
			TargetSHA: run.TargetSHA,
		})
	}
	return queue
}

// secondOpinionWanted reports whether an explicit manual override makes an
// otherwise up-to-date PR worth running again. A config-only override (for
// example, picking a model under the same harness) always requests another
// pass. A harness-only override only does so when it actually changes the
// reviewer whose pass is currently authoritative; re-picking the same harness
// must still reuse. That remains true even while another harness is already
// running: a different reviewer is a second opinion, not a restart. Legacy
// runs may have an empty harness, which means "the same resolved harness as
// today" for this comparison.
func secondOpinionWanted(state PRReviewState, hasHarnessOverride, hasConfigOverride bool, harness domain.ReviewerHarness) bool {
	if state.Status == ReviewStateIneligible {
		return false
	}
	if state.LatestRun == nil {
		return false
	}
	if hasConfigOverride {
		return true
	}
	if !hasHarnessOverride {
		return false
	}
	latestHarness := state.LatestRun.Harness
	if latestHarness == "" {
		latestHarness = harness
	}
	return latestHarness != harness
}

func replaceReviewLatestRun(reviews []PRReviewState, prURL, targetSHA string, run domain.ReviewRun) []PRReviewState {
	for i := range reviews {
		if reviews[i].PRURL == prURL && reviews[i].TargetSHA == targetSHA {
			reviews[i].LatestRun = &run
			reviews[i].Stalled = false
			if run.Status == domain.ReviewRunRunning {
				reviews[i].Status = ReviewStateRunning
			}
			break
		}
	}
	return reviews
}

func firstReusableRun(reviews []PRReviewState) domain.ReviewRun {
	// Legacy compatibility only: in the multi-PR model the authoritative state
	// is Reviews. When no run is created, this field is just a best-effort
	// non-empty run for older clients.
	for _, review := range reviews {
		if review.LatestRun != nil {
			return *review.LatestRun
		}
	}
	return domain.ReviewRun{}
}

// List returns a worker's review state: the live reviewer handle and its passes.
//
// It never blocks on the per-worker trigger lock. A trigger holds that lock
// across the reviewer spawn — seconds to tens of seconds — and the UI polls
// this endpoint the moment the run row lands (review_run_created CDC), so
// blocking here kept the queued pass invisible until the spawn finished. Under
// contention List returns the durable snapshot without reconciling exited
// reviewer panes (that reconciliation mutates runs and probes the launcher, so
// it only runs under the lock); the next uncontended poll reconciles.
func (e *Engine) List(ctx stdctx.Context, workerID domain.SessionID) (SessionReviews, error) {
	if workerID == "" {
		return SessionReviews{}, fmt.Errorf("%w: worker session id is required", ErrInvalid)
	}
	if err := e.waitForChatRecovery(ctx); err != nil {
		return SessionReviews{}, err
	}
	e.triggerMu.Lock()
	mu, ok := e.triggerLocks[workerID]
	if !ok {
		mu = &sync.Mutex{}
		e.triggerLocks[workerID] = mu
	}
	e.triggerMu.Unlock()
	locked := mu.TryLock()
	if locked {
		defer mu.Unlock()
	}

	worker, ok, err := e.sessions.GetSession(ctx, workerID)
	if err != nil {
		return SessionReviews{}, err
	}
	if !ok {
		return SessionReviews{}, fmt.Errorf("%w: worker session %q", ErrNotFound, workerID)
	}
	selectedHarness, _, _, err := e.reviewerSelection(ctx, worker)
	if err != nil {
		return SessionReviews{}, err
	}
	return e.listLocked(ctx, workerID, selectedHarness, locked)
}

func (e *Engine) listLocked(ctx stdctx.Context, workerID domain.SessionID, selectedHarness domain.ReviewerHarness, probes bool) (SessionReviews, error) {
	runs, err := e.store.ListReviewRunsBySession(ctx, workerID)
	if err != nil {
		return SessionReviews{}, err
	}
	var reviewRow domain.Review
	reviewerHarness := selectedHarness
	if review, ok, err := e.store.GetReviewBySessionAndHarness(ctx, workerID, selectedHarness); err != nil {
		return SessionReviews{}, err
	} else if ok {
		reviewRow = review
		reviewerHarness = review.Harness
	} else if review, ok, err := e.store.GetReviewBySession(ctx, workerID); err != nil {
		return SessionReviews{}, err
	} else if ok {
		reviewRow = review
		reviewerHarness = review.Harness
	}
	if probes {
		changed, err := e.reconcileExitedReviewer(ctx, &reviewRow, runs)
		if err == nil {
			var stalled bool
			stalled, err = e.reconcileStalledReviewerTurn(ctx, reviewRow, runs)
			changed = changed || stalled
		}
		if err != nil {
			return SessionReviews{}, err
		}
		if changed {
			runs, err = e.store.ListReviewRunsBySession(ctx, workerID)
			if err != nil {
				return SessionReviews{}, err
			}
		}
	}
	reviewRows, err := e.store.ListReviewsBySession(ctx, workerID)
	if err != nil {
		return SessionReviews{}, err
	}
	active := []domain.ReviewerSurface{}
	if reviewerRowActive(reviewRow, runs) {
		active = append(active, reviewerSurface(reviewRow))
	}
	for i := range reviewRows {
		other := reviewRows[i]
		if other.ID == reviewRow.ID {
			continue
		}
		// Other reviewers can be running alongside the selected one; a pane that
		// died mid-pass must fail its runs the same way the selected one does.
		if probes {
			changed, err := e.reconcileExitedReviewer(ctx, &other, runs)
			if err == nil {
				var stalled bool
				stalled, err = e.reconcileStalledReviewerTurn(ctx, other, runs)
				changed = changed || stalled
			}
			if err != nil {
				return SessionReviews{}, err
			}
			if changed {
				runs, err = e.store.ListReviewRunsBySession(ctx, workerID)
				if err != nil {
					return SessionReviews{}, err
				}
			}
		}
		if reviewerRowActive(other, runs) {
			active = append(active, reviewerSurface(other))
		}
	}
	prs, err := e.prs.ListPRsBySession(ctx, workerID)
	if err != nil {
		return SessionReviews{}, err
	}
	handle := legacyReviewerHandle(reviewRow)
	// Same cleared-handle gap as in TerminateReviewer: the DB handle can be
	// gone while the deterministic terminal pane is still alive. Report the
	// stable id when it probes alive, so the inspector's kill control stays
	// visible and reviews/kill can reach the orphaned pane. Chat-mode handles
	// are session-scoped and cannot be reconstructed from the worker id, so
	// they keep the DB-only behavior (#6064).
	if handle == "" && (reviewRow.ID == "" || reviewRow.InterfaceMode != domain.ReviewerInterfaceChat) {
		if alive, err := e.launcher.Alive(ctx, reviewerHandleID(workerID), ""); err == nil && alive {
			handle = reviewerHandleID(workerID)
		}
	}
	return SessionReviews{
		ReviewerHandleID:      handle,
		ReviewerHarness:       reviewerHarness,
		ReviewerActivityState: reviewRow.ReviewerActivityState,
		Runs:                  runs,
		Reviews:               Plan(prs, runs),
		ReviewerSurface:       reviewerSurface(reviewRow),
		ActiveReviewers:       active,
	}, nil
}

// reviewerRowActive reports whether a reviewer has a pane to open or a pass
// still running. An archived reviewer is retired and never listed as active.
func reviewerRowActive(review domain.Review, runs []domain.ReviewRun) bool {
	if review.ID == "" || review.IsArchived {
		return false
	}
	if review.ReviewerHandleID != "" && review.ReviewerActivityState != domain.ActivityExited {
		return true
	}
	for _, run := range runs {
		if run.ReviewID == review.ID && run.Status == domain.ReviewRunRunning {
			return true
		}
	}
	return false
}

const reviewerExitedBeforeSubmission = "reviewer process exited before submitting a result"

// reconcileExitedReviewer converts a definitively dead reviewer into durable
// failed-run facts. Probe errors are intentionally ignored: an unknown runtime
// state is not proof that the reviewer exited.
func (e *Engine) reconcileExitedReviewer(ctx stdctx.Context, review *domain.Review, runs []domain.ReviewRun) (bool, error) {
	if review.ID == "" || review.ReviewerHandleID == "" {
		return false, nil
	}
	// The reviewer's supervisor reports every process exit as a launch-fenced
	// activity signal, so an exited row still holding a running pass cannot
	// finish and needs no probe. Without this, a reviewer that exited left its
	// pass running forever. The report names no actor: a pane the user stopped,
	// a crashed harness and a failed start all arrive as this one signal, so
	// the pass fails as an exit and never as a user stop.
	hookExited := review.ReviewerActivityState == domain.ActivityExited
	if !hookExited && review.ReviewerActivityState != domain.ActivityActive {
		return false, nil
	}
	hasRunning := false
	for _, run := range runs {
		if run.ReviewID == review.ID && run.Status == domain.ReviewRunRunning {
			hasRunning = true
			break
		}
	}
	if !hasRunning {
		return false, nil
	}
	if !hookExited {
		alive, err := e.launcher.Alive(ctx, review.ReviewerHandleID, review.ReviewerLaunchID)
		if err != nil {
			// An unavailable probe is unknown, not evidence that the reviewer died.
			alive = true
		}
		if alive {
			return false, nil
		}
	}
	for _, run := range runs {
		if run.ReviewID != review.ID || run.Status != domain.ReviewRunRunning {
			continue
		}
		if _, err := e.store.UpdateReviewRunResult(ctx, run.ID, domain.ReviewRunFailed, domain.VerdictNone, reviewerExitedBeforeSubmission, "", "", run.AutoInjectReview); err != nil {
			return false, err
		}
	}
	if hookExited {
		// The row already carries the exited report; only the runs changed.
		return true, nil
	}
	review.ReviewerActivityState = domain.ActivityExited
	review.UpdatedAt = e.clock()
	if err := e.store.UpsertReview(ctx, *review); err != nil {
		return false, err
	}
	return true, nil
}

const (
	// reviewerIdleTurnStalled is the failed-run reason when the reviewer's own
	// hook reported its turn ended and no result followed (#501).
	reviewerIdleTurnStalled = "reviewer turn ended without submitting a result"
	// reviewerWaitingTurnStalled is the failed-run reason when the reviewer
	// stayed reported waiting for input: a reviewer pass never waits on the
	// user mid-turn, so this is where a Claude quota stop parks the pane
	// (#475, #528).
	reviewerWaitingTurnStalled = "reviewer turn stopped waiting for input without submitting a result"
	// reviewerBlockedTurnStalled is the failed-run reason when the reviewer
	// stayed reported blocked without submitting (#501).
	reviewerBlockedTurnStalled = "reviewer turn stalled on a blocked reviewer without submitting a result"
	reviewerPickupExpired      = "reviewer did not acknowledge pickup within five minutes"
	reviewPickupGrace          = 5 * time.Minute
	reviewerRunExpired         = "review pass did not submit a result within an hour"
)

const (
	// reviewStalledTurnGrace is how long a reviewer turn may sit reported
	// idle, waiting for input, or blocked while a pass it serves is still
	// running before the pass counts as stopped. A fresh signal of any state
	// refreshes the stamp, so only a turn nothing verifies for the whole
	// grace reaches it.
	reviewStalledTurnGrace = 2 * time.Minute
	// reviewRunMaxDuration bounds a running pass whose turn nothing verified
	// for at least the stall grace.
	reviewRunMaxDuration = time.Hour
)

// reconcileStalledReviewerTurn ends a live reviewer's running passes whose
// review turn has verifiably stopped: the pane reports idle, waiting for
// input, or blocked past the grace (#501), or the pass outlived the run time
// budget while nothing verified the turn for the grace (#502 — a stale,
// hookless pane; a working reviewer's pass is never failed under it). The
// pane stays untouched — no cancel, no relaunch — and no verdict is
// recorded: the pass failed, the PR returns to needs_review, and recovery is
// an explicit trigger. Probe errors never fail a pass; only hook facts and
// elapsed time do.
func (e *Engine) reconcileStalledReviewerTurn(ctx stdctx.Context, review domain.Review, runs []domain.ReviewRun) (bool, error) {
	if review.ID == "" || review.ReviewerActivityState == domain.ActivityExited {
		return false, nil
	}
	now := e.clock()
	stale := !review.UpdatedAt.IsZero() && now.Sub(review.UpdatedAt) >= reviewStalledTurnGrace
	stalledBody := ""
	if stale {
		switch review.ReviewerActivityState {
		case domain.ActivityIdle:
			stalledBody = reviewerIdleTurnStalled
		case domain.ActivityWaitingInput:
			stalledBody = reviewerWaitingTurnStalled
		case domain.ActivityBlocked:
			stalledBody = reviewerBlockedTurnStalled
		}
	}
	// A confirmed task occupies this reviewer even when a later trigger
	// adds a separate batch. A pane heartbeat alone is not pickup.
	busy := false
	for _, run := range runs {
		if run.ReviewID == review.ID && run.Status == domain.ReviewRunRunning && run.StartedAt != nil {
			busy = true
			break
		}
	}
	changed := false
	var errs []error
	for _, run := range runs {
		if run.ReviewID != review.ID || run.Status != domain.ReviewRunRunning || run.Verdict != domain.VerdictNone {
			continue
		}
		body := stalledBody
		if body == "" {
			switch {
			case run.StartedAt == nil && !busy && !run.PickupWaitSince.IsZero() && now.Sub(run.PickupWaitSince) >= reviewPickupGrace:
				body = reviewerPickupExpired
			case stale && run.StartedAt != nil && now.Sub(*run.StartedAt) >= reviewRunMaxDuration:
				body = reviewerRunExpired
			case stale && run.StartedAt == nil && run.PickupWaitSince.IsZero() && !run.CreatedAt.IsZero() && now.Sub(run.CreatedAt) >= reviewRunMaxDuration:
				// Legacy reviewers were never asked for an acknowledgement.
				body = reviewerRunExpired
			}
		}
		if body == "" {
			continue
		}
		var updated bool
		var err error
		if run.StartedAt == nil {
			// A pickup may have committed since the sweep took its snapshot.
			updated, err = e.store.FailUnstartedReviewRun(ctx, run.ID, body, run.PickupWaitSince)
		} else {
			updated, err = e.store.UpdateReviewRunResult(ctx, run.ID, domain.ReviewRunFailed, domain.VerdictNone, body, "", "", run.AutoInjectReview)
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		changed = changed || updated
	}
	return changed, errors.Join(errs...)
}

// ReconcileStalledReviewerTurns converges every session's stalled review passes
// on a fixed cadence, without waiting for a session read to reconcile lazily
// (#501, #502). Sessions whose trigger still holds the lock are skipped: their
// passes are that call's business until it returns.
func (e *Engine) ReconcileStalledReviewerTurns(ctx stdctx.Context) error {
	sessionIDs, err := e.store.ListSessionsWithRunningReviewRuns(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, workerID := range sessionIDs {
		unlock, ok := e.tryLockWorker(workerID)
		if !ok {
			continue
		}
		runs, err := e.store.ListRunningReviewRunsBySession(ctx, workerID)
		if err != nil {
			unlock()
			errs = append(errs, err)
			continue
		}
		if len(runs) == 0 {
			unlock()
			continue
		}
		reviews, err := e.store.ListReviewsBySession(ctx, workerID)
		if err != nil {
			unlock()
			errs = append(errs, err)
			continue
		}
		for _, review := range reviews {
			if _, err := e.reconcileStalledReviewerTurn(ctx, review, runs); err != nil {
				errs = append(errs, err)
			}
		}
		unlock()
	}
	return errors.Join(errs...)
}

func reviewerSurface(review domain.Review) domain.ReviewerSurface {
	if review.ID == "" || review.IsArchived {
		return domain.ReviewerSurface{}
	}
	handleID := review.ReviewerHandleID
	if review.InterfaceMode == domain.ReviewerInterfaceChat {
		handleID = ""
	}
	return domain.ReviewerSurface{
		Mode: review.InterfaceMode, ReviewID: review.ID, Harness: review.Harness,
		HandleID: handleID, ControllerError: review.ControllerError,
	}
}

func legacyReviewerHandle(review domain.Review) string {
	if review.IsArchived || review.InterfaceMode == domain.ReviewerInterfaceChat {
		return ""
	}
	return review.ReviewerHandleID
}

// Cancel interrupts the live reviewer pane for a worker and marks running
// review runs as cancelled so they no longer block a fresh trigger.
func (e *Engine) Cancel(ctx stdctx.Context, workerID domain.SessionID) (CancelResult, error) {
	if workerID == "" {
		return CancelResult{}, fmt.Errorf("%w: worker session id is required", ErrInvalid)
	}
	if err := e.waitForChatRecovery(ctx); err != nil {
		return CancelResult{}, err
	}
	worker, ok, err := e.sessions.GetSession(ctx, workerID)
	if err != nil {
		return CancelResult{}, err
	}
	if !ok {
		return CancelResult{}, fmt.Errorf("%w: worker session %q", ErrNotFound, workerID)
	}
	harness, _, _, err := e.reviewerSelection(ctx, worker)
	if err != nil {
		return CancelResult{}, err
	}
	running, err := e.store.ListRunningReviewRunsBySession(ctx, workerID)
	if err != nil {
		return CancelResult{}, err
	}
	if len(running) == 0 {
		review, ok, err := e.currentReviewForSession(ctx, workerID, harness)
		if err != nil {
			return CancelResult{}, err
		}
		handle := ""
		if ok {
			handle = review.ReviewerHandleID
		}
		prs, err := e.prs.ListPRsBySession(ctx, workerID)
		if err != nil {
			return CancelResult{}, err
		}
		runs, err := e.store.ListReviewRunsBySession(ctx, workerID)
		if err != nil {
			return CancelResult{}, err
		}
		return CancelResult{ReviewerHandleID: handle, Reviews: Plan(prs, runs)}, nil
	}
	// Several reviewers may be running on this worker at once; cancel stops
	// all of them. The selected reviewer is cancelled first and its handle is
	// the one reported, so single-reviewer clients see what they did before.
	reviewers, err := e.runningReviewersForCancel(ctx, workerID, harness, running)
	if err != nil {
		return CancelResult{}, err
	}
	if len(reviewers) == 0 {
		return CancelResult{}, fmt.Errorf("%w: reviewer for worker session %q", ErrNotFound, workerID)
	}
	const userCancelBody = "cancelled by user"
	for _, review := range reviewers {
		if err := e.launcher.Cancel(ctx, review.ReviewerHandleID, review.Harness); err != nil {
			alive, aliveErr := e.launcher.Alive(ctx, review.ReviewerHandleID, review.ReviewerLaunchID)
			if aliveErr != nil {
				return CancelResult{}, err
			}
			if alive {
				return CancelResult{}, err
			}
		}
		if _, err := e.store.CancelRunningReviewRunsBySessionAndHarness(ctx, workerID, review.Harness, userCancelBody); err != nil {
			return CancelResult{}, err
		}
	}
	primary := reviewers[0]
	// Legacy rows have no harness; they belong to the reported reviewer.
	targeted := make(map[string]bool, len(running))
	hasLegacy := false
	for _, run := range running {
		targeted[run.ID] = true
		hasLegacy = hasLegacy || run.Harness == ""
	}
	if hasLegacy {
		if _, err := e.store.CancelRunningReviewRunsBySessionAndHarness(ctx, workerID, "", userCancelBody); err != nil {
			return CancelResult{}, err
		}
	}
	prs, err := e.prs.ListPRsBySession(ctx, workerID)
	if err != nil {
		return CancelResult{}, err
	}
	runs, err := e.store.ListReviewRunsBySession(ctx, workerID)
	if err != nil {
		return CancelResult{}, err
	}
	// A verdict or another terminal transition can win while the launcher
	// interrupts the reviewer. Report only cancellations the store recorded.
	cancelled := make([]domain.ReviewRun, 0, len(running))
	for _, run := range runs {
		if targeted[run.ID] && run.Status == domain.ReviewRunCancelled && run.Body == userCancelBody {
			cancelled = append(cancelled, run)
		}
	}
	return CancelResult{ReviewerHandleID: primary.ReviewerHandleID, Reviews: Plan(prs, runs), CancelledRuns: cancelled}, nil
}

// runningReviewersForCancel returns every reviewer row with a live handle that
// owns a running pass, selected reviewer first. Legacy runs with no harness
// resolve to the selected reviewer, matching currentReviewForCancel.
func (e *Engine) runningReviewersForCancel(ctx stdctx.Context, workerID domain.SessionID, selected domain.ReviewerHarness, running []domain.ReviewRun) ([]domain.Review, error) {
	var out []domain.Review
	seen := map[domain.ReviewerHarness]bool{}
	add := func(review domain.Review) {
		if review.ReviewerHandleID == "" || seen[review.Harness] {
			return
		}
		seen[review.Harness] = true
		out = append(out, review)
	}
	primary, ok, err := e.currentReviewForCancel(ctx, workerID, selected, running)
	if err != nil {
		return nil, err
	}
	if ok {
		add(primary)
	}
	for _, run := range running {
		if run.Harness == "" || seen[run.Harness] {
			continue
		}
		review, ok, err := e.store.GetReviewBySessionAndHarness(ctx, workerID, run.Harness)
		if err != nil {
			return nil, err
		}
		if ok {
			add(review)
		}
	}
	return out, nil
}

func (e *Engine) currentReviewForCancel(ctx stdctx.Context, workerID domain.SessionID, selected domain.ReviewerHarness, running []domain.ReviewRun) (domain.Review, bool, error) {
	if len(running) > 0 {
		if selected != "" {
			for _, run := range running {
				if run.Harness != selected && run.Harness != "" {
					continue
				}
				review, ok, err := e.store.GetReviewBySessionAndHarness(ctx, workerID, selected)
				if err != nil || (ok && review.ReviewerHandleID != "") {
					return review, ok, err
				}
				break
			}
		}
		for _, run := range running {
			if run.Harness == "" || run.Harness == selected {
				continue
			}
			review, ok, err := e.store.GetReviewBySessionAndHarness(ctx, workerID, run.Harness)
			if err != nil || (ok && review.ReviewerHandleID != "") {
				return review, ok, err
			}
		}
	}
	return e.currentReviewForSession(ctx, workerID, selected)
}

func (e *Engine) currentReviewForSession(ctx stdctx.Context, workerID domain.SessionID, selected domain.ReviewerHarness) (domain.Review, bool, error) {
	if selected != "" {
		review, ok, err := e.store.GetReviewBySessionAndHarness(ctx, workerID, selected)
		if err != nil || ok {
			return review, ok, err
		}
	}
	return e.store.GetReviewBySession(ctx, workerID)
}

// TerminateReviewer destroys the live reviewer pane for a worker and cancels
// any running review runs. Unlike Cancel, this does not ask the reviewer
// adapter for a graceful interrupt sequence: worker termination/restore must
// remove the terminal pane itself.
func (e *Engine) TerminateReviewer(ctx stdctx.Context, workerID domain.SessionID, body string) (TerminateResult, error) {
	return e.terminateReviewer(ctx, workerID, body, false)
}

// ArchiveReviewer retires all reviewer surfaces but retains conversations and results.
// The cancel body is the kill constant: the kill endpoint routes here, and the
// autoreview coordinator treats a kill-cancel as an explicit force-restart that
// lifts the same-SHA veto.
func (e *Engine) ArchiveReviewer(ctx stdctx.Context, workerID domain.SessionID) error {
	_, err := e.terminateReviewer(ctx, workerID, domain.ReviewRunCancelledByKill, true)
	return err
}

func (e *Engine) terminateReviewer(ctx stdctx.Context, workerID domain.SessionID, body string, archive bool) (TerminateResult, error) {
	if workerID == "" {
		return TerminateResult{}, fmt.Errorf("%w: worker session id is required", ErrInvalid)
	}
	if err := e.waitForChatRecovery(ctx); err != nil {
		return TerminateResult{}, err
	}
	unlock := e.lockWorker(workerID)
	defer unlock()
	reviews, err := e.store.ListReviewsBySession(ctx, workerID)
	if err != nil {
		return TerminateResult{}, err
	}
	running, err := e.store.ListRunningReviewRunsBySession(ctx, workerID)
	if err != nil {
		return TerminateResult{}, err
	}
	destroyedHandle := ""
	for _, review := range reviews {
		if archive && review.InterfaceMode == domain.ReviewerInterfaceChat {
			if err := e.stopReviewChatWork(ctx, review); err != nil {
				return TerminateResult{}, err
			}
		} else if review.ReviewerHandleID != "" {
			if err := e.launcher.Destroy(ctx, review.ReviewerHandleID); err != nil {
				return TerminateResult{}, err
			}
		}
		if destroyedHandle == "" {
			destroyedHandle = review.ReviewerHandleID
		}
	}
	// A cleared DB handle does not mean a dead pane: teardown paths clear
	// ReviewerHandleID on terminal-state writes while the deterministic
	// terminal pane (stable per worker, launcher.go reviewerHandleID) can
	// still be running. Destroy it by its stable id — Destroy on an absent
	// pane is a no-op. Sessions with no review history at all stay a no-op.
	if destroyedHandle == "" && len(reviews) > 0 {
		if err := e.launcher.Destroy(ctx, reviewerHandleID(workerID)); err != nil {
			return TerminateResult{}, err
		}
		destroyedHandle = reviewerHandleID(workerID)
	}
	if !archive && len(reviews) > 0 {
		if err := e.store.ClearReviewerHandle(ctx, workerID); err != nil {
			return TerminateResult{}, err
		}
	}
	if body == "" {
		body = "cancelled by worker session lifecycle"
	}
	if _, err := e.store.CancelRunningReviewRunsBySession(ctx, workerID, body); err != nil {
		return TerminateResult{}, err
	}
	if archive {
		if err := e.store.ArchiveReviewsBySession(ctx, workerID, e.clock()); err != nil {
			return TerminateResult{}, err
		}
		return TerminateResult{}, nil
	}
	cancelled := make([]domain.ReviewRun, 0, len(running))
	for _, run := range running {
		run.Status = domain.ReviewRunCancelled
		run.Verdict = domain.VerdictNone
		run.Body = body
		run.GithubReviewID = ""
		cancelled = append(cancelled, run)
	}
	return TerminateResult{ReviewerHandleID: destroyedHandle, CancelledRuns: cancelled}, nil
}

// SendMessageToReviewerHandle types a free-form message into the terminal
// reviewer pane named by ref — the reviewerHandleId `ao review ls --json`
// reports (`review-<worker>`, with or without its runtime host prefix). It is
// the CLI continuation path for a reviewer that stopped mid-pass: reviewers
// have no session row of their own, so an ordinary `ao send` cannot resolve
// them. Chat reviewers have no pane and are refused with their own error.
func (e *Engine) SendMessageToReviewerHandle(ctx stdctx.Context, ref, message string) error {
	name, ok := ReviewerHandleRefName(ref)
	if !ok {
		return fmt.Errorf("%w: %q does not name a reviewer pane; use the reviewerHandleId from `ao review ls --json`", ErrInvalid, ref)
	}
	if strings.TrimSpace(message) == "" {
		return fmt.Errorf("%w: message is required", ErrInvalid)
	}
	if err := e.waitForChatRecovery(ctx); err != nil {
		return err
	}
	handles, err := e.store.ListLiveReviewerHandles(ctx)
	if err != nil {
		return err
	}
	// One worker can hold several review rows naming the same handle: the
	// handle is derived from the worker id, and a harness switch with a pass
	// still running leaves the old harness row holding it while Spawn recreates
	// the pane under the new row with a fresh launch id. The scan has no order,
	// so a match is only a candidate: reload and vet each one and deliver to
	// the first viable row instead of trusting the first match.
	want := "review-" + name
	matched, deadRow, archived := false, (*domain.Review)(nil), false
	for _, h := range handles {
		if normalizeStoredReviewerHandle(h.HandleID) != want {
			continue
		}
		matched = true
		// The handle scan returns only identity columns; reload the row for the
		// interface mode, launch id, and archive state the delivery checks need.
		review, ok, err := e.store.GetReviewBySessionAndHarness(ctx, h.SessionID, h.Harness)
		if err != nil {
			return err
		}
		if !ok || review.ID != h.ReviewID {
			continue
		}
		if review.IsArchived {
			archived = true
			continue
		}
		if review.InterfaceMode == domain.ReviewerInterfaceChat {
			continue
		}
		// A dead pane is skipped in favor of a later candidate, not fatal: a
		// probe is per-launch, so the stale row of a harness switch probes dead
		// while the replacement pane is alive. A failed probe is unknown, not
		// dead (same policy as reconcileExitedReviewer), so the delivery itself
		// then reports what actually happened.
		if alive, err := e.launcher.Alive(ctx, review.ReviewerHandleID, review.ReviewerLaunchID); err == nil && !alive {
			row := review
			deadRow = &row
			continue
		}
		return e.launcher.Message(ctx, review.ReviewerHandleID, message)
	}
	if deadRow != nil {
		return fmt.Errorf("%w: reviewer pane %q for session %q is not running; restore it from the reviewer tab in the desktop app, or start a new pass with `ao review trigger %s --rerun`", ErrNotFound, deadRow.ReviewerHandleID, deadRow.SessionID, deadRow.SessionID)
	}
	if archived {
		return fmt.Errorf("%w: reviewer pane %q is archived; start a new pass with `ao review trigger`", ErrNotFound, want)
	}
	if !matched {
		return fmt.Errorf("%w: no live reviewer pane %q; check `ao review ls --json` for the current reviewerHandleId", ErrNotFound, want)
	}
	return fmt.Errorf("%w: reviewer pane %q is not deliverable", ErrNotFound, want)
}

// reviewerSelection resolves which reviewer reviews the worker's PR: a
// persisted session preference wins, then the project's reviewer config, then
// the project's default worker config, then the worker's own harness when
// supported, otherwise claude-code. fallback reports that last case: nothing
// selected a reviewer anywhere, so the claude-code pass is a default guess —
// a trigger can refuse instead of launching it silently.
func (e *Engine) reviewerSelection(
	ctx stdctx.Context,
	worker domain.SessionRecord,
) (domain.ReviewerHarness, domain.AgentConfig, bool, error) {
	projectHarness, projectConfig, projectFallback, err := e.projectReviewerSelection(ctx, worker)
	if err != nil {
		return "", domain.AgentConfig{}, false, err
	}
	if worker.ReviewerHarness != "" || !worker.ReviewerConfig.IsZero() {
		harness := worker.ReviewerHarness
		if harness == "" {
			harness = projectHarness
		}
		baseConfig := domain.AgentConfig{}
		if harness == projectHarness {
			baseConfig = projectConfig
		}
		// A saved config without a harness is still a choice: the reviewer menu
		// persists model/effort with an empty harness for the default reviewer.
		implicit := worker.ReviewerHarness == "" && worker.ReviewerConfig.IsZero() && projectFallback
		return harness, mergeReviewerAgentConfig(baseConfig, worker.ReviewerConfig), implicit, nil
	}
	return projectHarness, projectConfig, projectFallback, nil
}

func mergeReviewerAgentConfig(base, override domain.AgentConfig) domain.AgentConfig {
	if override.Model != "" {
		base.Model = override.Model
	}
	if override.Effort != "" {
		base.Effort = override.Effort
	}
	if override.Mode != "" {
		base.Mode = override.Mode
	}
	if override.Permissions != "" {
		base.Permissions = override.Permissions
	}
	return base
}

// reviewerProviderConfig applies the same provider pin or default gateway to
// every reviewer launch. An independent review has app scope only.
func (e *Engine) reviewerProviderConfig(ctx stdctx.Context, config domain.AgentConfig, pin string, project domain.ProjectID) domain.AgentConfig {
	var entries []agentcreds.GatewayEntry
	if e.providerEntries != nil {
		entries = e.providerEntries(ctx)
	}
	if project == "" {
		var app []agentcreds.GatewayEntry
		for _, entry := range entries {
			if entry.Scope == agentcreds.GatewayScopeApp {
				app = append(app, entry)
			}
		}
		entries = app
	}
	launchEnv := agentcreds.ProviderLaunchEnv(pin, string(project), entries)
	if len(launchEnv) != 0 {
		env := make(map[string]string, len(config.Env)+len(launchEnv))
		for k, v := range config.Env {
			env[k] = v
		}
		for k, v := range launchEnv {
			env[k] = v
		}
		config.Env = env
	}
	return config
}

func (e *Engine) projectReviewerSelection(
	ctx stdctx.Context,
	worker domain.SessionRecord,
) (domain.ReviewerHarness, domain.AgentConfig, bool, error) {
	var cfg domain.ProjectConfig
	if e.projects != nil {
		if proj, ok, err := e.projects.GetProject(ctx, string(worker.ProjectID)); err != nil {
			return "", domain.AgentConfig{}, false, err
		} else if ok {
			cfg = proj.Config
		}
	}
	if len(cfg.Reviewers) > 0 {
		reviewer := cfg.Reviewers[0]
		config := e.reviewerProviderConfig(ctx, reviewer.AgentConfig, reviewer.Provider, worker.ProjectID)
		return cfg.Reviewers[0].Harness, config, false, nil
	}
	harness, config := cfg.DefaultWorkerReviewer()
	if harness != "" {
		return harness, config, false, nil
	}
	resolved := cfg.ResolveReviewerHarness(worker.Harness)
	// The explicit claude-code/codex mappings are a choice; FallbackReviewerHarness
	// without one means nothing selected a reviewer.
	fallback := resolved == domain.FallbackReviewerHarness && worker.Harness != domain.HarnessClaudeCode && worker.Harness != domain.HarnessCodex
	return resolved, domain.AgentConfig{}, fallback, nil
}

func (e *Engine) projectEnv(ctx stdctx.Context, id domain.ProjectID) (map[string]string, error) {
	if e.projects == nil {
		return nil, nil
	}
	project, ok, err := e.projects.GetProject(ctx, string(id))
	if err != nil || !ok {
		return nil, err
	}
	return project.Config.Env, nil
}

func (e *Engine) upsertReview(ctx stdctx.Context, worker domain.SessionRecord, harness domain.ReviewerHarness, handleID, agentSessionID, reviewerLaunchID string, activityState domain.ActivityState, now time.Time) (domain.Review, error) {
	existing, ok, err := e.store.GetReviewBySessionAndHarness(ctx, worker.ID, harness)
	if err != nil {
		return domain.Review{}, err
	}
	agentSessionID = strings.TrimSpace(agentSessionID)
	review := domain.Review{
		ID:                    e.newID(),
		SessionID:             worker.ID,
		ProjectID:             worker.ProjectID,
		Harness:               harness,
		PRURL:                 "",
		ReviewerHandleID:      handleID,
		AgentSessionID:        agentSessionID,
		ReviewerLaunchID:      strings.TrimSpace(reviewerLaunchID),
		ReviewerActivityState: activityState,
		InterfaceMode:         domain.ReviewerInterfaceTUI,
		CreatedAt:             now,
		UpdatedAt:             now,
	}
	if ok {
		// Reuse the existing row's identity and creation time; UpsertReview
		// refreshes harness/pr_url/reviewer_handle_id/updated_at.
		review.ID = existing.ID
		review.IsArchived = existing.IsArchived
		if existing.IsArchived {
			review.ReviewerActivityState = existing.ReviewerActivityState
		}
		review.CreatedAt = existing.CreatedAt
		if review.ReviewerLaunchID == "" {
			review.ReviewerLaunchID = existing.ReviewerLaunchID
		}
		if review.ReviewerActivityState == "" {
			review.ReviewerActivityState = existing.ReviewerActivityState
		}
		review.InterfaceMode = existing.InterfaceMode
		review.ProviderConversationID = existing.ProviderConversationID
		review.ControllerGeneration = existing.ControllerGeneration
		review.ControllerError = existing.ControllerError
	}
	if err := e.store.UpsertReview(ctx, review); err != nil {
		return domain.Review{}, err
	}
	return review, nil
}

func (e *Engine) setReviewerInterfaceMode(ctx stdctx.Context, reviewID string, mode domain.ReviewerInterfaceMode, now time.Time) error {
	ok, err := e.store.SetReviewInterfaceMode(ctx, reviewID, mode, now)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: reviewer %q", ErrNotFound, reviewID)
	}
	return nil
}

// stopReviewChatWork settles durable work even when no controller survived a
// daemon restart. It runs before replacing the review controller fence.
func (e *Engine) stopReviewChatWork(ctx stdctx.Context, review domain.Review) error {
	if review.InterfaceMode != domain.ReviewerInterfaceChat {
		return nil
	}
	if err := e.launcher.Destroy(ctx, reviewerChatHandlePrefix+review.ID); err != nil {
		return fmt.Errorf("stop previous reviewer Chat: %w", err)
	}
	return e.store.SettleReviewChatWork(ctx, review.ID, e.clock())
}

// beginHarnessUse holds the harness against updates until the caller records
// the reviewer it launches. The gate's refusal already names the harness and
// the job holding it, so it is carried into the reviewer error as-is.
func (e *Engine) beginHarnessUse(harness domain.ReviewerHarness) (func(), error) {
	if e.harnessUse == nil {
		return func() {}, nil
	}
	release, gateErr := e.harnessUse.TryBeginHarnessUse(domain.AgentHarness(harness))
	if gateErr != nil {
		return nil, fmt.Errorf("%w: %w", ErrHarnessInstallActive, gateErr)
	}
	return release, nil
}
