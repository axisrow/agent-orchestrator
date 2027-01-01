// Package qa starts QA acceptance passes for a worker's approved PR head and
// records their reports.
package qa

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	qacore "github.com/aoagents/agent-orchestrator/backend/internal/qa"
)

// QA service errors.
var (
	ErrQAInvalid     = errors.New("qa: invalid request")
	ErrQANotFound    = errors.New("qa: not found")
	ErrQAGateClosed  = errors.New("qa: gate closed")
	ErrQAStale       = errors.New("qa: pass is for a commit that is no longer the PR head")
	ErrQAConflict    = errors.New("qa: pass already ended")
	ErrQAUnavailable = errors.New("qa: QA worker launch is not configured")
)

// Reasons recorded on a pass that ended without a report.
const (
	FailureLaunchFailed      = "launch_failed"
	FailureLaunchInterrupted = "launch_interrupted"
	FailureQASessionEnded    = "qa_session_ended"
	FailureSuperseded        = "superseded by a newer commit"
)

// ReasonRepeatByHand is the gate reason when a person may repeat a pass that
// judged nothing, but the daemon starts at most one pass per head.
const ReasonRepeatByHand = "repeat_by_hand"

// GateError says why a pass could not start.
type GateError struct {
	Reason string
}

func (e *GateError) Error() string { return "QA gate closed: " + e.Reason }

// Unwrap makes the error match ErrQAGateClosed.
func (e *GateError) Unwrap() error { return ErrQAGateClosed }

// Store is the persistence the service needs. *sqlite.Store satisfies it.
type Store interface {
	GetSession(ctx context.Context, id domain.SessionID) (domain.SessionRecord, bool, error)
	ListPRsBySession(ctx context.Context, id domain.SessionID) ([]domain.PullRequest, error)
	ListReviewRunsBySession(ctx context.Context, id domain.SessionID) ([]domain.ReviewRun, error)
	InsertQARun(ctx context.Context, run domain.QARun) error
	GetQARun(ctx context.Context, id string) (domain.QARun, bool, error)
	ListQARunsBySession(ctx context.Context, id domain.SessionID) ([]domain.QARun, error)
	CompleteQARun(ctx context.Context, id string, verdict domain.QAVerdict, scenarios []domain.QAScenario, endedAt time.Time) (bool, error)
	FailQARun(ctx context.Context, id, reason string, endedAt time.Time) (bool, error)
	SetQARunSession(ctx context.Context, runID string, sessionID domain.SessionID) (bool, error)
	ListRunningQARuns(ctx context.Context) ([]domain.QARun, error)
}

// Launcher starts the QA worker for a new pass and returns its session.
// Without one every trigger stays closed: no pass is recorded without a
// worker to run it.
type Launcher interface {
	Launch(ctx context.Context, run domain.QARun) (domain.SessionID, error)
}

// SHAChecker reports whether the commit a pass tests is available in the
// worker's checkout. Without one no pass starts: a QA worker must be able to
// check the exact commit out.
type SHAChecker interface {
	CommitExists(ctx context.Context, worker domain.SessionRecord, sha string) (bool, error)
}

// ModeResolver reports the QA mode a worker runs under. Without one the mode
// is off and nothing starts.
type ModeResolver interface {
	QAMode(ctx context.Context, worker domain.SessionRecord) qacore.Mode
}

// Manager is the service surface the HTTP controller uses.
type Manager interface {
	List(ctx context.Context, workerID domain.SessionID) (SessionQA, error)
	Trigger(ctx context.Context, workerID domain.SessionID, prURL string, source domain.ReviewTriggerSource) (TriggerResult, error)
	Submit(ctx context.Context, workerID domain.SessionID, runID, prURL, targetSHA string, scenarios []domain.QAScenario) (domain.QARun, error)
}

// Service gates and records QA passes for worker sessions.
type Service struct {
	store    Store
	launcher Launcher
	mode     ModeResolver
	sha      SHAChecker
	newID    func() string
	clock    func() time.Time

	mu    sync.Mutex
	locks map[domain.SessionID]*sync.Mutex
}

// Option customizes the service.
type Option func(*Service)

// WithLauncher sets the QA worker launcher.
func WithLauncher(launcher Launcher) Option {
	return func(s *Service) { s.launcher = launcher }
}

// WithSHAChecker sets the commit availability check.
func WithSHAChecker(sha SHAChecker) Option {
	return func(s *Service) { s.sha = sha }
}

// WithMode sets the mode resolver.
func WithMode(mode ModeResolver) Option {
	return func(s *Service) { s.mode = mode }
}

// WithClock sets the clock and the run id generator; tests use it for
// deterministic records.
func WithClock(clock func() time.Time, newID func() string) Option {
	return func(s *Service) {
		s.clock, s.newID = clock, newID
	}
}

// New constructs the QA service.
func New(store Store, opts ...Option) *Service {
	s := &Service{store: store, clock: time.Now, newID: uuid.NewString}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// SessionQA is a worker's QA state: the mode, the decision for each PR and
// every recorded pass, newest first.
type SessionQA struct {
	Mode qacore.Mode        `json:"mode"`
	PRs  []qacore.PRQAState `json:"prs"`
	Runs []domain.QARun     `json:"runs"`
}

// TriggerResult is the outcome of one trigger: the PR decision after it and
// the pass that holds the PR head, started now or already recorded.
type TriggerResult struct {
	Mode    qacore.Mode
	PR      qacore.PRQAState
	Run     domain.QARun
	Created bool
}

type evaluation struct {
	mode   qacore.Mode
	worker domain.SessionRecord
	prs    []domain.PullRequest
	states []qacore.PRQAState
	runs   []domain.QARun
}

// List returns the worker's QA state without starting anything.
func (s *Service) List(ctx context.Context, workerID domain.SessionID) (SessionQA, error) {
	eval, err := s.evaluate(ctx, workerID)
	if err != nil {
		return SessionQA{}, err
	}
	return SessionQA{Mode: eval.mode, PRs: eval.states, Runs: eval.runs}, nil
}

// Trigger starts one pass for a PR's current head when the gate is open, and
// otherwise returns ErrQAGateClosed. The gate reuses the review planner: a
// pass needs an actual approval of exactly the current commit, so nothing
// starts while the review loop is still running or requesting changes.
func (s *Service) Trigger(ctx context.Context, workerID domain.SessionID, prURL string, source domain.ReviewTriggerSource) (TriggerResult, error) {
	unlock := s.lockWorker(workerID)
	defer unlock()
	eval, err := s.evaluate(ctx, workerID)
	if err != nil {
		return TriggerResult{}, err
	}
	// Under the worker lock a running pass without a session is an orphan no
	// launch can still complete, so it is ended before the decision.
	ended, err := s.endOrphans(ctx, eval.runs)
	if err != nil {
		return TriggerResult{}, err
	}
	if ended > 0 {
		if eval, err = s.evaluate(ctx, workerID); err != nil {
			return TriggerResult{}, err
		}
	}
	if len(eval.states) == 0 {
		return TriggerResult{Mode: eval.mode}, &GateError{Reason: ReasonNoPR}
	}
	state, err := pickPR(eval.states, prURL)
	if err != nil {
		return TriggerResult{}, err
	}
	closed := TriggerResult{Mode: eval.mode, PR: state}
	if source != domain.ReviewTriggerAuto && source != domain.ReviewTriggerManual {
		return closed, fmt.Errorf("%w: unknown trigger source %q", ErrQAInvalid, source)
	}
	if eval.mode != qacore.ModeManual && eval.mode != qacore.ModeAuto {
		return closed, &GateError{Reason: qacore.QAReasonDisabled}
	}
	if source == domain.ReviewTriggerAuto && !state.AutoStart || source == domain.ReviewTriggerManual && !state.CanStart {
		if state.Run != nil && state.Run.Status == domain.ReviewRunRunning {
			return TriggerResult{Mode: eval.mode, PR: state, Run: *state.Run}, nil
		}
		reason := state.Reason
		if reason == "" {
			reason = ReasonRepeatByHand
		}
		return closed, &GateError{Reason: reason}
	}
	if eval.worker.IsTerminated {
		return closed, &GateError{Reason: "terminated"}
	}
	if s.launcher == nil {
		return closed, ErrQAUnavailable
	}
	if s.sha == nil {
		return closed, &GateError{Reason: ReasonSHAUnavailable}
	}
	available, err := s.sha.CommitExists(ctx, eval.worker, state.TargetSHA)
	if err != nil {
		return closed, err
	}
	if !available {
		return closed, &GateError{Reason: ReasonSHAUnavailable}
	}
	run := domain.QARun{
		ID: s.newID(), SessionID: workerID, PRURL: state.PRURL, TargetSHA: state.TargetSHA,
		TriggerSource: source, Status: domain.ReviewRunRunning, CreatedAt: s.clock(),
	}
	if err := s.store.InsertQARun(ctx, run); err != nil {
		if !errors.Is(err, domain.ErrDuplicateQARun) {
			return closed, err
		}
		return existingResult(closed, eval.runs, state)
	}
	sessionID, err := s.launcher.Launch(ctx, run)
	if err != nil {
		run.Status, run.FailureReason = domain.ReviewRunFailed, FailureLaunchFailed
		_, _ = s.store.FailQARun(ctx, run.ID, FailureLaunchFailed, s.clock())
		closed.PR.Run = &run
		return closed, fmt.Errorf("launch QA worker for run %s: %w", run.ID, err)
	}
	run.QASessionID = sessionID
	if _, err := s.store.SetQARunSession(ctx, run.ID, sessionID); err != nil {
		return closed, fmt.Errorf("record the QA session of run %s: %w", run.ID, err)
	}
	state.Run, state.Reason, state.CanStart, state.AutoStart = &run, qacore.QAReasonRunExists, false, false
	return TriggerResult{Mode: eval.mode, PR: state, Run: run, Created: true}, nil
}

// Submit records a QA report for one running pass. The pass, the pull request
// and the commit must all name the same work, and the commit must still be the
// PR head: a push invalidates every pass recorded for an earlier commit. The
// verdict is derived from the scenarios.
func (s *Service) Submit(ctx context.Context, workerID domain.SessionID, runID, prURL, targetSHA string, scenarios []domain.QAScenario) (domain.QARun, error) {
	if err := validateReport(scenarios); err != nil {
		return domain.QARun{}, err
	}
	unlock := s.lockWorker(workerID)
	defer unlock()
	run, ok, err := s.store.GetQARun(ctx, runID)
	if err != nil {
		return domain.QARun{}, err
	}
	if !ok || run.SessionID != workerID {
		return domain.QARun{}, fmt.Errorf("%w: QA run %s", ErrQANotFound, runID)
	}
	if run.PRURL != prURL || run.TargetSHA != targetSHA {
		return run, fmt.Errorf("%w: run %s is for %s at %s", ErrQAInvalid, runID, run.PRURL, run.TargetSHA)
	}
	prs, err := s.store.ListPRsBySession(ctx, workerID)
	if err != nil {
		return run, err
	}
	if headOf(prs, prURL) != targetSHA {
		return run, fmt.Errorf("%w: run %s tests %s at %s", ErrQAStale, runID, prURL, targetSHA)
	}
	verdict := domain.ReportVerdict(scenarios)
	recorded, err := s.store.CompleteQARun(ctx, runID, verdict, scenarios, s.clock())
	if err != nil {
		return run, err
	}
	if !recorded {
		current, _, _ := s.store.GetQARun(ctx, runID)
		if current.Status == domain.ReviewRunComplete && current.Verdict == verdict && slices.Equal(current.Scenarios, scenarios) {
			return current, nil
		}
		return current, fmt.Errorf("%w: run %s is %s", ErrQAConflict, runID, current.Status)
	}
	endedAt := s.clock()
	run.Status, run.Verdict, run.Scenarios, run.EndedAt = domain.ReviewRunComplete, verdict, scenarios, &endedAt
	return run, nil
}

// ReconcileOrphans ends every running pass that can no longer get a report:
// one whose QA session was never recorded, or whose QA session is gone or
// terminated, or whose exited QA session has a closed automatic retry
// episode. A pass with a live or retrying session is left alone, so a QA
// worker is never duplicated.
func (s *Service) ReconcileOrphans(ctx context.Context) error {
	runs, err := s.store.ListRunningQARuns(ctx)
	if err != nil {
		return err
	}
	_, err = s.reconcileRuns(ctx, runs)
	return err
}

// reconcileRuns ends the orphaned passes among runs. It takes each worker's
// lock in turn, so it waits for a launch in flight and judges the pass as it
// is after that launch.
func (s *Service) reconcileRuns(ctx context.Context, runs []domain.QARun) (int, error) {
	ended := 0
	for _, run := range runs {
		if run.Status != domain.ReviewRunRunning {
			continue
		}
		unlock := s.lockWorker(run.SessionID)
		n, err := s.endOrphans(ctx, []domain.QARun{run})
		unlock()
		ended += n
		if err != nil {
			return ended, err
		}
	}
	return ended, nil
}

// endOrphans ends the orphaned passes among runs. The caller holds each
// pass's worker lock, so a launch in flight is never mistaken for an orphan.
func (s *Service) endOrphans(ctx context.Context, runs []domain.QARun) (int, error) {
	ended := 0
	for _, run := range runs {
		current, ok, err := s.store.GetQARun(ctx, run.ID)
		if err != nil {
			return ended, err
		}
		reason := ""
		switch {
		case !ok || current.Status != domain.ReviewRunRunning:
		case current.QASessionID == "":
			reason = FailureLaunchInterrupted
		default:
			session, found, err := s.store.GetSession(ctx, current.QASessionID)
			if err != nil {
				return ended, err
			}
			// Exited alone is not final: the launch supervisor may be
			// starting or waiting to restart the session. A closed episode
			// is durable evidence it cannot return without manual action.
			retryEnded := session.Activity.State == domain.ActivityExited &&
				session.ProvisionAttempts != nil && session.ProvisionAttempts.Done
			if !found || session.IsTerminated || retryEnded {
				reason = FailureQASessionEnded
			}
		}
		if reason == "" {
			continue
		}
		if _, err := s.store.FailQARun(ctx, run.ID, reason, s.clock()); err != nil {
			return ended, err
		}
		ended++
	}
	return ended, nil
}

func (s *Service) evaluate(ctx context.Context, workerID domain.SessionID) (evaluation, error) {
	var eval evaluation
	worker, ok, err := s.store.GetSession(ctx, workerID)
	if err != nil {
		return eval, err
	}
	if !ok {
		return eval, fmt.Errorf("%w: worker session %s", ErrQANotFound, workerID)
	}
	eval.worker = worker
	if eval.prs, err = s.store.ListPRsBySession(ctx, workerID); err != nil {
		return eval, err
	}
	reviews, err := s.store.ListReviewRunsBySession(ctx, workerID)
	if err != nil {
		return eval, err
	}
	if eval.runs, err = s.store.ListQARunsBySession(ctx, workerID); err != nil {
		return eval, err
	}
	if err := s.retireStale(ctx, eval.prs, eval.runs); err != nil {
		return eval, err
	}
	eval.mode = qacore.ModeOff
	if s.mode != nil {
		eval.mode = s.mode.QAMode(ctx, worker)
	}
	eval.states = qacore.Plan(eval.mode, eval.prs, reviews, eval.runs)
	return eval, nil
}

// retireStale ends a running pass whose PR has a new head.
func (s *Service) retireStale(ctx context.Context, prs []domain.PullRequest, runs []domain.QARun) error {
	for i, run := range runs {
		if run.Status != domain.ReviewRunRunning || headOf(prs, run.PRURL) == "" || headOf(prs, run.PRURL) == run.TargetSHA {
			continue
		}
		if _, err := s.store.FailQARun(ctx, run.ID, FailureSuperseded, s.clock()); err != nil {
			return err
		}
		runs[i].Status, runs[i].FailureReason = domain.ReviewRunFailed, FailureSuperseded
	}
	return nil
}

func (s *Service) lockWorker(id domain.SessionID) func() {
	s.mu.Lock()
	if s.locks == nil {
		s.locks = make(map[domain.SessionID]*sync.Mutex)
	}
	lock, ok := s.locks[id]
	if !ok {
		lock = &sync.Mutex{}
		s.locks[id] = lock
	}
	s.mu.Unlock()
	lock.Lock()
	return lock.Unlock
}

func pickPR(states []qacore.PRQAState, prURL string) (qacore.PRQAState, error) {
	if strings.TrimSpace(prURL) == "" {
		if len(states) != 1 {
			return qacore.PRQAState{}, fmt.Errorf("%w: worker has %d pull requests; name one with prUrl", ErrQAInvalid, len(states))
		}
		return states[0], nil
	}
	for _, state := range states {
		if state.PRURL == prURL {
			return state, nil
		}
	}
	return qacore.PRQAState{}, fmt.Errorf("%w: pull request %s", ErrQANotFound, prURL)
}

func existingResult(closed TriggerResult, runs []domain.QARun, state qacore.PRQAState) (TriggerResult, error) {
	for _, run := range runs {
		if run.PRURL == state.PRURL && run.TargetSHA == state.TargetSHA && run.Status == domain.ReviewRunRunning {
			state.Run, state.Reason, state.CanStart, state.AutoStart = &run, qacore.QAReasonRunExists, false, false
			closed.PR = state
			return TriggerResult{Mode: closed.Mode, PR: state, Run: run}, nil
		}
	}
	return closed, fmt.Errorf("%w: run_exists", ErrQAGateClosed)
}

func headOf(prs []domain.PullRequest, prURL string) string {
	for _, pr := range prs {
		if pr.URL == prURL {
			return pr.HeadSHA
		}
	}
	return ""
}

func validateReport(scenarios []domain.QAScenario) error {
	if len(scenarios) == 0 {
		return fmt.Errorf("%w: report has no scenarios", ErrQAInvalid)
	}
	for i, scenario := range scenarios {
		switch {
		case strings.TrimSpace(scenario.Action) == "" || strings.TrimSpace(scenario.Expected) == "" ||
			strings.TrimSpace(scenario.Actual) == "" || strings.TrimSpace(scenario.Evidence) == "":
			return fmt.Errorf("%w: scenario %d needs an action, an expected result, the actual result and evidence", ErrQAInvalid, i+1)
		case !scenario.Outcome.JudgesCommit() && scenario.Outcome != domain.QAVerdictBlocked:
			return fmt.Errorf("%w: scenario %d outcome must be passed, failed or blocked", ErrQAInvalid, i+1)
		}
		if scenario.IntegrationRequired && scenario.Outcome == domain.QAVerdictPassed {
			if err := validateIntegrationPreflight(i+1, scenario.Integration); err != nil {
				return fmt.Errorf("%w: %w", ErrQAInvalid, err)
			}
		}
	}
	return nil
}

func validateIntegrationPreflight(scenario int, preflight domain.QAIntegrationPreflight) error {
	if strings.TrimSpace(preflight.ExpectedTarget) == "" || strings.TrimSpace(preflight.RunningTarget) == "" {
		return fmt.Errorf("scenario %d integration preflight is missing the expected or running target; name the isolated target and capture its running identity before acceptance", scenario)
	}
	if strings.TrimSpace(preflight.ExpectedTarget) != strings.TrimSpace(preflight.RunningTarget) {
		return fmt.Errorf("scenario %d integration target mismatch: expected %q, running %q; launch the scenario on the expected isolated target and recapture evidence", scenario, preflight.ExpectedTarget, preflight.RunningTarget)
	}
	if strings.TrimSpace(preflight.Evidence) == "" {
		return fmt.Errorf("scenario %d integration preflight is missing its evidence link; attach the receipt proving the running component identities", scenario)
	}

	components := []struct {
		name      string
		preflight domain.QAComponentPreflight
	}{
		{"desktop", preflight.Desktop},
		{"daemon", preflight.Daemon},
		{"host adapter", preflight.HostAdapter},
	}
	for _, component := range components {
		expected, running := component.preflight.Expected, component.preflight.Running
		if strings.TrimSpace(expected.Version) == "" || strings.TrimSpace(expected.Build) == "" {
			return fmt.Errorf("scenario %d integration preflight is missing the expected %s version/build identity; record the identity for the exact PR head", scenario, component.name)
		}
		if strings.TrimSpace(running.Version) == "" || strings.TrimSpace(running.Build) == "" {
			return fmt.Errorf("scenario %d integration preflight is missing the running %s version/build identity; inspect the live component or mark the scenario blocked", scenario, component.name)
		}
		if sameComponentIdentity(expected, running) {
			continue
		}
		if strings.TrimSpace(component.preflight.Compatibility) == "" {
			return fmt.Errorf("scenario %d %s identity mismatch: expected %s/%s, running %s/%s; align the running component with the exact PR build or declare evidenced mixed-version compatibility", scenario, component.name, expected.Version, expected.Build, running.Version, running.Build)
		}
		if strings.TrimSpace(component.preflight.CompatibilityEvidence) == "" {
			return fmt.Errorf("scenario %d %s mixed-version compatibility is declared without evidence; attach evidence for this expected/running pair before acceptance", scenario, component.name)
		}
	}
	return nil
}

func sameComponentIdentity(expected, running domain.QAComponentIdentity) bool {
	return strings.TrimSpace(expected.Version) == strings.TrimSpace(running.Version) &&
		strings.TrimSpace(expected.Build) == strings.TrimSpace(running.Build)
}
