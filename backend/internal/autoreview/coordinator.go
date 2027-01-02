// Package autoreview decides when the daemon may automatically review a
// worker's current pull-request heads.
package autoreview

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/cdc"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	reviewcore "github.com/aoagents/agent-orchestrator/backend/internal/review"
)

const (
	normalSlots = 2

	// DefaultIdleThreshold is how long a worker must remain idle before an
	// automatic review may start.
	DefaultIdleThreshold = time.Minute
	// DefaultSweepInterval is the cadence for reevaluating live sessions.
	DefaultSweepInterval = time.Minute
	// autoReviewFailedRetryLimit bounds retries for the same current PR head.
	autoReviewFailedRetryLimit = 3
)

// Store provides the durable session, project, PR, and review facts used by
// the coordinator.
type Store interface {
	GetSession(context.Context, domain.SessionID) (domain.SessionRecord, bool, error)
	ListAllSessions(context.Context) ([]domain.SessionRecord, error)
	GetProject(context.Context, string) (domain.ProjectRecord, bool, error)
	ListPRsBySession(context.Context, domain.SessionID) ([]domain.PullRequest, error)
	ListReviewRunsBySession(context.Context, domain.SessionID) ([]domain.ReviewRun, error)
}

// Trigger starts a source-tagged automatic review through the normal review
// engine.
type Trigger interface {
	TriggerAuto(context.Context, domain.SessionID, domain.ReviewerHarness) (reviewcore.TriggerResult, error)
}

// ObservedTrigger is the exact normal-auto target capability. It does not
// bypass idle eligibility or local provider evidence.
type ObservedTrigger interface {
	TriggerAutoObserved(context.Context, domain.SessionID, domain.ReviewerHarness, string, string) (reviewcore.TriggerResult, error)
}

type observedWakeKey struct {
	worker domain.SessionID
	url    string
}

// PushTrigger is the optional trigger capability the push-driven path uses:
// a pass planned against locally observed pushed heads, without the sweep's
// idle gate. The daemon's review service implements it.
type PushTrigger interface {
	TriggerAutoPush(context.Context, domain.SessionID, domain.ReviewerHarness, map[string]string) (reviewcore.TriggerResult, error)
}

// Result describes whether an evaluation started a review and why it skipped
// or triggered.
type Result struct {
	Triggered bool
	Reason    string
}

// Coordinator evaluates auto-review policy and owns the periodic sweep.
type Coordinator struct {
	store         Store
	reviews       Trigger
	clock         func() time.Time
	idleThreshold time.Duration
	sweepInterval time.Duration
	logger        *slog.Logger

	// Push nudges: one evaluation goroutine per session, re-running while new
	// pushes arrive. pendingHeads holds branch→remote-tip facts not yet
	// consumed; pushedAt keeps the first unconsumed push instant for the
	// push→trigger delay log.
	rootCtx      context.Context
	nudgeMu      sync.Mutex
	pendingHeads map[domain.SessionID]map[string]string
	nudging      map[domain.SessionID]bool
	pushedAt     map[domain.SessionID]time.Time

	// Observed PR updates use the existing normal evaluation loop, never
	// the push-only bypass of idle eligibility.
	observedMu       sync.Mutex
	observedPending  map[observedWakeKey]bool // false parks a busy target until the next sweep
	observedWake     chan struct{}
	observedOverflow bool

	// Under observedMu, each normalRuns entry is either in ready once or
	// occupying one slot. Exact URL hints stay in observedPending until used.
	normalRuns map[domain.SessionID]*normalRun
	ready      []domain.SessionID
	active     int
}

// Config customizes coordinator timing and logging.
type Config struct {
	Clock         func() time.Time
	IdleThreshold time.Duration
	SweepInterval time.Duration
	Logger        *slog.Logger
}

// New constructs an auto-review coordinator.
func New(store Store, reviews Trigger, cfg Config) *Coordinator {
	c := &Coordinator{
		store: store, reviews: reviews, clock: cfg.Clock, idleThreshold: cfg.IdleThreshold,
		sweepInterval: cfg.SweepInterval, logger: cfg.Logger,
		observedPending: make(map[observedWakeKey]bool), observedWake: make(chan struct{}, 1),
		normalRuns: make(map[domain.SessionID]*normalRun),
	}
	if c.clock == nil {
		c.clock = time.Now
	}
	if c.idleThreshold <= 0 {
		c.idleThreshold = DefaultIdleThreshold
	}
	if c.sweepInterval <= 0 {
		c.sweepInterval = DefaultSweepInterval
	}
	if c.logger == nil {
		c.logger = slog.Default()
	}
	return c
}

// EvaluateSession evaluates one worker against the current project, activity,
// PR, and review-run facts.
func (c *Coordinator) EvaluateSession(ctx context.Context, id domain.SessionID) (Result, error) {
	return c.evaluate(ctx, id, nil, false)
}

// Nudge schedules a push-driven evaluation of one worker: the daemon observed
// the worker's branch land on the remote (branch at remote tip sha). A push is
// itself the freshness proof, so the sweep's idle gate does not apply and the
// trigger plans against the locally observed head — no SCM observer round trip
// sits between the push and the review. Evaluations are single-flight per
// session; pushes arriving mid-evaluation rerun it. The periodic sweep stays
// the fallback for pushes this daemon cannot observe.
func (c *Coordinator) Nudge(sessionID domain.SessionID, branch, sha string) {
	c.nudgeMu.Lock()
	if c.pendingHeads == nil {
		c.pendingHeads = map[domain.SessionID]map[string]string{}
	}
	if c.nudging == nil {
		c.nudging = map[domain.SessionID]bool{}
	}
	if c.pushedAt == nil {
		c.pushedAt = map[domain.SessionID]time.Time{}
	}
	heads := c.pendingHeads[sessionID]
	if heads == nil {
		heads = map[string]string{}
		c.pendingHeads[sessionID] = heads
	}
	if branch != "" && sha != "" {
		heads[branch] = sha
	}
	if _, started := c.nudging[sessionID]; started {
		c.nudgeMu.Unlock()
		return
	}
	c.nudging[sessionID] = true
	if _, ok := c.pushedAt[sessionID]; !ok {
		c.pushedAt[sessionID] = c.clock()
	}
	ctx := c.rootCtx
	if ctx == nil {
		ctx = context.Background()
	}
	c.nudgeMu.Unlock()
	go c.nudgeLoop(ctx, sessionID)
}

func (c *Coordinator) nudgeLoop(ctx context.Context, id domain.SessionID) {
	for {
		c.nudgeMu.Lock()
		heads := c.pendingHeads[id]
		delete(c.pendingHeads, id)
		pushAt := c.pushedAt[id]
		c.nudgeMu.Unlock()
		c.evaluatePush(ctx, id, heads, pushAt)
		c.nudgeMu.Lock()
		if len(c.pendingHeads[id]) == 0 {
			delete(c.nudging, id)
			delete(c.pushedAt, id)
			c.nudgeMu.Unlock()
			return
		}
		c.nudgeMu.Unlock()
	}
}

func (c *Coordinator) evaluatePush(ctx context.Context, id domain.SessionID, heads map[string]string, pushAt time.Time) {
	result, err := c.evaluate(ctx, id, heads, true)
	if err != nil {
		c.logger.Error("auto-review: push-driven evaluation failed", "session_id", id, "err", err)
		return
	}
	if result.Triggered {
		c.logger.Info("auto-review: push-driven review started",
			"session_id", id,
			"push_to_trigger_ms", c.clock().Sub(pushAt).Milliseconds())
		return
	}
	c.logger.Debug("auto-review: push-driven evaluation skipped", "session_id", id, "reason", result.Reason)
}

// evaluate is the shared eligibility body. With push set, the idle gate does
// not apply and the trigger plans against the pushed local heads.
func (c *Coordinator) evaluate(ctx context.Context, id domain.SessionID, heads map[string]string, push bool) (Result, error) {
	return c.evaluateTarget(ctx, id, heads, push, "")
}

func (c *Coordinator) evaluateTarget(ctx context.Context, id domain.SessionID, heads map[string]string, push bool, observedURL string) (Result, error) {
	session, ok, err := c.store.GetSession(ctx, id)
	if err != nil || !ok {
		if err == nil {
			return Result{Reason: "session_not_found"}, nil
		}
		return Result{}, err
	}
	gate := sessionGate(session, c.clock(), c.idleThreshold)
	if push {
		gate = pushSessionGate(session)
	}
	if gate != "" {
		return Result{Reason: gate}, nil
	}
	project, ok, err := c.store.GetProject(ctx, string(session.ProjectID))
	if err != nil || !ok {
		if err == nil {
			return Result{Reason: "missing_reviewer_harness"}, nil
		}
		return Result{}, err
	}
	harness := effectiveReviewerHarness(session, project.Config)
	if harness == "" {
		return Result{Reason: "missing_reviewer_harness"}, nil
	}
	// The harness is only the fallback guess: nothing selected a reviewer on
	// the session or its project, and the worker's agent is not a supported
	// reviewer. Skip instead of silently launching claude-code (#463) — the
	// same rule the requested-trigger path refuses on.
	if implicitReviewerFallback(session, project.Config) {
		return Result{Reason: "implicit_reviewer_fallback"}, nil
	}
	prs, err := c.store.ListPRsBySession(ctx, id)
	if err != nil {
		return Result{}, err
	}
	var observedHead string
	if observedURL != "" {
		pr, ok := reviewcore.ObservedTarget(prs, id, observedURL)
		if !ok {
			return Result{Reason: "observed_head_unverified"}, nil
		}
		observedHead = pr.HeadSHA
		prs = []domain.PullRequest{pr}
	}
	reviewcore.ApplyLocalHeads(prs, heads)
	runs, err := c.store.ListReviewRunsBySession(ctx, id)
	if err != nil {
		return Result{}, err
	}
	harnessRuns := make([]domain.ReviewRun, 0, len(runs))
	hasRunning := reviewcore.HasRunningRun(runs, harness)
	for _, run := range runs {
		if run.Harness == harness || run.Harness == "" {
			harnessRuns = append(harnessRuns, run)
		}
	}
	states := reviewcore.PlanAuto(prs, harnessRuns)
	if len(states) == 0 {
		return Result{Reason: "no_pr"}, nil
	}
	eligible := false
	reason := "planner_ineligible"
	for _, state := range states {
		switch state.Status {
		case reviewcore.ReviewStateRunning:
			reason = "review_running"
		case reviewcore.ReviewStateUpToDate:
			reason = "already_approved"
		case reviewcore.ReviewStateChangesRequested:
			reason = "changes_requested_same_sha"
		case reviewcore.ReviewStateIneligible:
			reason = ineligibleReason(prs, state.PRURL)
		case reviewcore.ReviewStateNeedsReview:
			if !push {
				pr, ok := reviewcore.ObservedTarget(prs, id, state.PRURL)
				if !ok || pr.HeadSHA != state.TargetSHA {
					reason = "observed_head_unverified"
					continue
				}
			}
			if blocked := existingHeadReason(harnessRuns, state.PRURL, state.TargetSHA); blocked != "" {
				reason = blocked
				continue
			}
			// The plan only knows this harness's runs, so a head another
			// reviewer covered still looks due. At the per-head cap the engine
			// refuses the second reviewer; treat that as not due instead of
			// logging the refusal on every sweep.
			if headAtReviewerCap(runs, state.PRURL, state.TargetSHA, harness, project.Config.MaxReviewersPerHeadLimit()) {
				reason = "reviewer_limit_reached"
				continue
			}
			eligible = true
		}
	}
	if !eligible && !hasRunning {
		return Result{Reason: reason}, nil
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	var result reviewcore.TriggerResult
	if push {
		pushTrigger, ok := c.reviews.(PushTrigger)
		if !ok {
			return Result{Reason: "push_trigger_unavailable"}, nil
		}
		result, err = pushTrigger.TriggerAutoPush(ctx, id, harness, heads)
	} else if observedURL != "" {
		trigger, ok := c.reviews.(ObservedTrigger)
		if !ok {
			return Result{Reason: "observed_trigger_unavailable"}, nil
		}
		result, err = trigger.TriggerAutoObserved(ctx, id, harness, observedURL, observedHead)
	} else {
		result, err = c.reviews.TriggerAuto(ctx, id, harness)
	}
	if err != nil {
		return Result{}, fmt.Errorf("trigger auto review for %s: %w", id, err)
	}
	if result.SkipReason != "" {
		return Result{Reason: result.SkipReason}, nil
	}
	if !result.Created {
		return Result{Reason: triggerResultReason(prs, result, harness)}, nil
	}
	return Result{Triggered: true, Reason: "triggered"}, nil
}

func triggerResultReason(prs []domain.PullRequest, result reviewcore.TriggerResult, harness domain.ReviewerHarness) string {
	for _, state := range result.Reviews {
		if state.Status == reviewcore.ReviewStateRunning {
			return "review_running"
		}
	}
	if reviewcore.HasRunningRun(result.Runs, harness) {
		return "review_running"
	}
	runs := make([]domain.ReviewRun, 0, len(result.Runs))
	for _, run := range result.Runs {
		if run.Harness == harness || run.Harness == "" {
			runs = append(runs, run)
		}
	}
	for _, pr := range prs {
		if blocked := existingHeadReason(runs, pr.URL, pr.HeadSHA); blocked != "" {
			return blocked
		}
	}
	return "planner_up_to_date"
}

// headAtReviewerCap reports whether other reviewers already hold every
// reviewer slot on a PR head, counting the same passes the review engine
// counts toward maxReviewersPerHead: live ones and completed verdicts.
func headAtReviewerCap(runs []domain.ReviewRun, prURL, targetSHA string, harness domain.ReviewerHarness, limit int) bool {
	others := map[domain.ReviewerHarness]bool{}
	for _, run := range runs {
		if run.PRURL != prURL || run.TargetSHA != targetSHA {
			continue
		}
		if run.Status != domain.ReviewRunRunning && run.Verdict != domain.VerdictApproved && run.Verdict != domain.VerdictChangesRequested {
			continue
		}
		if run.Harness != "" && run.Harness != harness {
			others[run.Harness] = true
		}
	}
	return len(others) >= limit
}

func existingHeadReason(runs []domain.ReviewRun, prURL, targetSHA string) string {
	// The newest cancel for this SHA decides its veto: a reviewer kill is an
	// explicit force-restart — the user destroyed a (typically hung) pane
	// expecting a fresh pass — so it must not block auto-review for this SHA.
	// User cancels and worker teardowns keep their veto (#3338).
	newestCancelled := -1
	for i := range runs {
		run := &runs[i]
		if run.PRURL != prURL || run.TargetSHA != targetSHA || run.Status != domain.ReviewRunCancelled {
			continue
		}
		if newestCancelled < 0 || run.CreatedAt.After(runs[newestCancelled].CreatedAt) {
			newestCancelled = i
		}
	}
	if newestCancelled >= 0 && runs[newestCancelled].Body != domain.ReviewRunCancelledByKill {
		return "cancelled_same_sha"
	}
	failedAutoRuns := 0
	for _, run := range runs {
		if run.PRURL != prURL || run.TargetSHA != targetSHA {
			continue
		}
		if run.Status == domain.ReviewRunRunning {
			return "review_running"
		}
		if run.Status == domain.ReviewRunCancelled {
			continue
		}
		if run.Verdict == domain.VerdictApproved {
			return "already_approved"
		}
		if run.Verdict == domain.VerdictChangesRequested {
			return "changes_requested_same_sha"
		}
		if run.Status == domain.ReviewRunFailed && run.TriggerSource == domain.ReviewTriggerAuto {
			failedAutoRuns++
		}
	}
	if failedAutoRuns >= autoReviewFailedRetryLimit {
		return "failed_same_sha_retry_limit"
	}
	return ""
}

func effectiveReviewerHarness(session domain.SessionRecord, config domain.ProjectConfig) domain.ReviewerHarness {
	if session.ReviewerHarness != "" {
		return session.ReviewerHarness
	}
	return config.ResolveReviewerHarness(session.Harness)
}

// implicitReviewerFallback reports that no one selected a reviewer: no session
// preference or saved config, no project reviewers, no project default worker
// reviewer, and the worker's own agent is not a supported reviewer — so the
// resolved harness is just the fallback guess.
func implicitReviewerFallback(session domain.SessionRecord, config domain.ProjectConfig) bool {
	if session.ReviewerHarness != "" || !session.ReviewerConfig.IsZero() || len(config.Reviewers) > 0 {
		return false
	}
	if harness, _ := config.DefaultWorkerReviewer(); harness != "" {
		return false
	}
	resolved := config.ResolveReviewerHarness(session.Harness)
	return resolved == domain.FallbackReviewerHarness && session.Harness != domain.HarnessClaudeCode && session.Harness != domain.HarnessCodex
}

func ineligibleReason(prs []domain.PullRequest, url string) string {
	for _, pr := range prs {
		if pr.URL != url {
			continue
		}
		switch {
		case pr.Draft:
			return "draft_pr"
		case pr.Merged:
			return "merged_pr"
		case pr.Closed:
			return "closed_pr"
		case pr.HeadSHA == "":
			return "missing_head_sha"
		default:
			return "planner_ineligible"
		}
	}
	return "planner_ineligible"
}

func sessionGate(session domain.SessionRecord, now time.Time, threshold time.Duration) string {
	if !session.AutoReviewEnabled {
		return "disabled"
	}
	if session.Kind != domain.KindWorker {
		return "not_worker"
	}
	if session.ReviewOnly || session.Metadata.TaskRole == domain.TaskRoleQA {
		return "review_only_worker"
	}
	if session.IsTerminated {
		return "terminated"
	}
	if session.Activity.State != domain.ActivityIdle {
		return "not_idle"
	}
	if session.Activity.LastActivityAt.IsZero() || now.Sub(session.Activity.LastActivityAt) < threshold {
		return "idle_threshold_not_met"
	}
	return ""
}

// pushSessionGate is the eligibility gate for a push-driven evaluation. The
// push is the freshness proof, so the sweep's idle and idle-threshold checks
// do not apply; enabled, kind, and liveness stay enforced.
func pushSessionGate(session domain.SessionRecord) string {
	if !session.AutoReviewEnabled {
		return "disabled"
	}
	if session.Kind != domain.KindWorker {
		return "not_worker"
	}
	if session.IsTerminated {
		return "terminated"
	}
	return ""
}

// ObservePR schedules normal evaluation after a committed provider PR update.
// The CDC state is only a wake hint: EvaluateSession reads current session,
// project, PR and review-run facts, including the original idle gate.
func (c *Coordinator) ObservePR(event cdc.Event) {
	if event.Seq <= 0 || event.SessionID == "" || len(event.Payload) > 4096 ||
		(event.Type != cdc.EventPRCreated && event.Type != cdc.EventPRUpdated) {
		return
	}
	var pr struct {
		State string `json:"state"`
		URL   string `json:"url"`
	}
	if json.Unmarshal(event.Payload, &pr) != nil || pr.State != string(domain.PRStateOpen) || pr.URL == "" {
		return
	}
	c.observedMu.Lock()
	c.queueObservedLocked(observedWakeKey{worker: domain.SessionID(event.SessionID), url: pr.URL})
	c.observedMu.Unlock()
	select {
	case c.observedWake <- struct{}{}:
	default:
	}
}

func (c *Coordinator) queueObservedLocked(key observedWakeKey) {
	if _, exists := c.observedPending[key]; exists {
		return
	}
	if len(c.observedPending) < 512 {
		c.observedPending[key] = true
	} else {
		c.observedOverflow = true
	}
}

// A worker can have one queued or active normal evaluation. The owner
// supplies the context for its lifetime; another waiter may leave early.
type normalRun struct {
	ctx          context.Context
	id           domain.SessionID
	done         chan struct{}
	sweep        bool
	lastObserved bool
	cancelled    bool
}

type normalWait struct {
	owned      []<-chan struct{}
	shared     []*normalRun
	standalone bool
}

func (c *Coordinator) waitNormal(ctx context.Context, w normalWait) {
	for i, done := range w.owned {
		select {
		case <-done:
		case <-ctx.Done():
			c.observedMu.Lock()
			c.pruneLocked()
			c.observedMu.Unlock()
			for _, active := range w.owned[i:] {
				<-active
			}
			return
		}
	}
	for _, run := range w.shared {
		select {
		case <-ctx.Done():
			return
		case <-run.done:
		}
	}
}

// dispatchObserved leaves exact URLs in the bounded CDC set until an
// evaluation takes them. A full set falls back to fresh persisted facts.
func (c *Coordinator) dispatchObserved(ctx context.Context, wait *normalWait) {
	c.observedMu.Lock()
	if c.observedOverflow {
		clear(c.observedPending)
		c.observedOverflow = false
		c.pruneLocked()
		c.observedMu.Unlock()
		if err := c.dispatchSweep(ctx, wait); err != nil {
			c.logger.Error("auto-review: observed overflow sweep failed", "err", err)
		}
		return
	}
	defer c.observedMu.Unlock()
	for key, ready := range c.observedPending {
		if ready {
			c.enqueueLocked(ctx, key.worker, false, wait)
		}
	}
	c.startAvailableLocked()
}

// Sweep evaluates every eligible session and joins calls it owns, including
// on cancellation. A running daemon retains ownership of its own work.
func (c *Coordinator) Sweep(ctx context.Context) error {
	var wait normalWait
	if err := c.dispatchSweep(ctx, &wait); err != nil {
		return err
	}
	c.waitNormal(ctx, wait)
	for wait.standalone && len(wait.shared) > 0 && ctx.Err() == nil {
		// An overlapping standalone sweep can lose its owner to cancellation.
		// Retry only those workers whose shared evaluation was abandoned.
		retry := normalWait{standalone: true}
		c.observedMu.Lock()
		for _, run := range wait.shared {
			if run.cancelled {
				c.enqueueLocked(ctx, run.id, true, &retry)
			}
		}
		c.startAvailableLocked()
		c.observedMu.Unlock()
		c.waitNormal(ctx, retry)
		wait = retry
	}
	return nil
}

func (c *Coordinator) dispatchSweep(ctx context.Context, wait *normalWait) error {
	sessions, err := c.store.ListAllSessions(ctx)
	if err != nil || ctx.Err() != nil {
		return err
	}
	c.nudgeMu.Lock()
	root := c.rootCtx
	c.nudgeMu.Unlock()
	if wait != nil {
		wait.standalone = root == nil
	}
	if root != nil {
		ctx = root
	}
	c.observedMu.Lock()
	defer c.observedMu.Unlock()
	// Retry busy URLs on the existing cadence, using fresh store reads.
	for key := range c.observedPending {
		c.observedPending[key] = true
	}
	for _, session := range sessions {
		if sessionGate(session, c.clock(), c.idleThreshold) == "" {
			c.enqueueLocked(ctx, session.ID, true, wait)
		}
	}
	c.startAvailableLocked()
	return nil
}

func (c *Coordinator) enqueueLocked(ctx context.Context, id domain.SessionID, sweep bool, wait *normalWait) {
	if ctx.Err() != nil {
		return
	}
	run, exists := c.normalRuns[id]
	if !exists {
		run = &normalRun{ctx: ctx, id: id, done: make(chan struct{})}
		c.normalRuns[id] = run
		c.ready = append(c.ready, id)
	}
	run.sweep = run.sweep || sweep
	if wait == nil {
		return
	}
	if wait.standalone && !exists {
		wait.owned = append(wait.owned, run.done)
	} else {
		wait.shared = append(wait.shared, run)
	}
}

func (c *Coordinator) observedURLLocked(id domain.SessionID) string {
	for key, ready := range c.observedPending {
		if ready && key.worker == id {
			return key.url
		}
	}
	return ""
}

// An overflow drops queued CDC-only workers along with their hints. A
// cancelled sweep can drop queued work without waiting for unrelated calls.
func (c *Coordinator) pruneLocked() {
	keep := c.ready[:0]
	for _, id := range c.ready {
		run := c.normalRuns[id]
		if run.ctx.Err() == nil && (run.sweep || c.observedURLLocked(id) != "") {
			keep = append(keep, id)
		} else {
			c.retireLocked(run)
		}
	}
	c.ready = keep
}

func (c *Coordinator) retireLocked(run *normalRun) {
	delete(c.normalRuns, run.id)
	run.cancelled = run.ctx.Err() != nil
	close(run.done)
}

// The two slots cover normal evaluation through launch acknowledgement.
// Running reviewers and push nudges do not consume them.
func (c *Coordinator) startAvailableLocked() {
	for c.active < normalSlots && len(c.ready) > 0 {
		id := c.ready[0]
		c.ready = c.ready[1:]
		run := c.normalRuns[id]
		if run.ctx.Err() != nil {
			c.retireLocked(run)
			continue
		}
		// Alternate a busy URL with the periodic pass so that other PRs
		// on this worker still get a turn.
		var url string
		if !run.sweep || !run.lastObserved {
			url = c.observedURLLocked(id)
		}
		run.lastObserved = url != ""
		if url != "" {
			delete(c.observedPending, observedWakeKey{worker: id, url: url})
		} else {
			run.sweep = false
		}
		c.active++
		go c.runNormal(run.ctx, id, url)
	}
}

func (c *Coordinator) runNormal(ctx context.Context, id domain.SessionID, url string) {
	busy := false
	if ctx.Err() == nil {
		result, err := c.evaluateTarget(ctx, id, nil, false, url)
		busy = result.Reason == reviewcore.SkipWorkerBusy
		if err != nil && ctx.Err() == nil {
			c.logger.Error("auto-review: evaluate session failed", "session_id", id, "err", err)
		} else if url != "" && result.Triggered {
			c.logger.Info("auto-review: observed PR review started", "session_id", id)
		}
	}

	c.observedMu.Lock()
	defer c.observedMu.Unlock()
	c.active--
	run := c.normalRuns[id]
	if busy && ctx.Err() == nil {
		// The engine lock covers the entire worker. Park exact URL hints in
		// the existing bounded set instead of spinning on one busy owner.
		if url != "" {
			c.queueObservedLocked(observedWakeKey{worker: id, url: url})
		}
		for key := range c.observedPending {
			if key.worker == id {
				c.observedPending[key] = false
			}
		}
		run.sweep = false
	}
	// A repeated wake goes behind independent workers already waiting.
	if ctx.Err() == nil && (run.sweep || c.observedURLLocked(id) != "") {
		c.ready = append(c.ready, id)
	} else {
		c.retireLocked(run)
	}
	c.startAvailableLocked()
}

func (c *Coordinator) runObserved(ctx context.Context) {
	var wait normalWait
	c.dispatchObserved(ctx, &wait)
	c.waitNormal(ctx, wait)
}

// Bound the total shutdown wait if a launcher ignores cancellation.
func (c *Coordinator) finishNormal() {
	c.observedMu.Lock()
	c.pruneLocked()
	var wait normalWait
	for _, run := range c.normalRuns {
		wait.shared = append(wait.shared, run)
	}
	c.observedMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	c.waitNormal(ctx, wait)
}

// Start evaluates persisted session and PR facts on the configured cadence
// until ctx is cancelled. The context also bounds push-driven evaluations.
func (c *Coordinator) Start(ctx context.Context) <-chan struct{} {
	c.nudgeMu.Lock()
	c.rootCtx = ctx
	c.nudgeMu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer c.finishNormal()
		ticker := time.NewTicker(c.sweepInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-c.observedWake:
				c.dispatchObserved(ctx, nil)
			case <-ticker.C:
				if err := c.dispatchSweep(ctx, nil); err != nil {
					c.logger.Error("auto-review: sweep failed", "err", err)
				}
			}
		}
	}()
	return done
}
