package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/activitydispatch"
	agentregistry "github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/registry"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/container/dockerreap"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/reviewer"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/runtime/runtimeselect"
	scmgithub "github.com/aoagents/agent-orchestrator/backend/internal/adapters/scm/github"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/workspace/gitworktree"
	workspacerouter "github.com/aoagents/agent-orchestrator/backend/internal/adapters/workspace/router"
	scratchworkspace "github.com/aoagents/agent-orchestrator/backend/internal/adapters/workspace/scratch"
	"github.com/aoagents/agent-orchestrator/backend/internal/artifactversions"
	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/harnessendpoint"
	"github.com/aoagents/agent-orchestrator/backend/internal/lifecycle"
	activityobserver "github.com/aoagents/agent-orchestrator/backend/internal/observe/activity"
	artifactsobserver "github.com/aoagents/agent-orchestrator/backend/internal/observe/artifacts"
	"github.com/aoagents/agent-orchestrator/backend/internal/observe/reaper"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/prompttrace"
	reviewcore "github.com/aoagents/agent-orchestrator/backend/internal/review"
	chatsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/chat"
	reviewsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/review"
	sessionsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/session"
	sessionmanager "github.com/aoagents/agent-orchestrator/backend/internal/session_manager"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

const startupReconcileWorkers = 4

type notificationSink interface {
	Notify(context.Context, ports.NotificationIntent) error
	Resolve(context.Context, ports.NotificationResolution) error
}

// lifecycleStack owns the runtime reaper goroutine started with the lifecycle
// reducer. The reducer itself is only used for wiring observations into storage.
type lifecycleStack struct {
	// LCM is the Lifecycle Manager (the canonical write path). It is exposed so
	// startSession can share the same reducer the reaper drives, rather than
	// standing up a second store+LCM pair that would diverge under writes.
	LCM *lifecycle.Manager
	// ArtifactVersions is the one artifact version capturer. The session
	// service deletes artifacts through it so a delete holds the capture lock.
	ArtifactVersions *artifactversions.Capturer
	runtimeReaper    *reaper.Reaper
	activityPoller   *activityobserver.Observer
	reaperStart      chan struct{}
	reaperStartOnce  sync.Once
	reaperDone       <-chan struct{}
	activityDone     <-chan struct{}
	turnFailureDone  <-chan struct{}
	artifactsDone    <-chan struct{}
	autoReviewDone   <-chan struct{}
	scmDone          <-chan struct{}
	trackerDone      <-chan struct{}
	automationDone   <-chan struct{}
}

// startLifecycle constructs the Lifecycle Manager over the store and starts the
// reaper. The goroutine stops when ctx is cancelled; Stop waits for it to drain.
// The messenger is the per-daemon agent messenger the LCM uses to nudge agents
// in response to SCM observations (CI failure, review feedback, merge conflict).
func startLifecycle(ctx context.Context, dataDir string, store *sqlite.Store, runtime ports.Runtime, messenger ports.AgentMessenger, notifier notificationSink, telemetry ports.EventSink, agents ports.AgentResolver, logger *slog.Logger, extra ...lifecycle.Option) *lifecycleStack {
	options := make([]lifecycle.Option, 0, 7+len(extra))
	options = append(options,
		lifecycle.WithNotificationSink(notifier),
		lifecycle.WithTelemetry(telemetry),
		lifecycle.WithContainerReaper(dockerreap.New(), store),
		lifecycle.WithActiveSteering(activeTurnSteering(agents)),
		lifecycle.WithStartupSignalGate(startupSignalGatesInput(agents)),
		lifecycle.WithUrgentNudgeGate(urgentNudgeWaitingInputSafe(agents)),
		// The one read-only diagnostic of an unclassified terminal failure
		// (fork issue #498) reads the same turn journal the failed-turn
		// observer polls.
		lifecycle.WithTurnEndDiagnostics(turnEndDiagnostics(agents)),
		// A quota-interrupted turn resumes on evidence the daemon already
		// holds (fork issue #678).
		lifecycle.WithQuotaVerifier(lifecycle.NewSiblingQuotaEvidence(store, time.Now)),
		lifecycle.WithDataDir(dataDir),
	)
	lcm := lifecycle.New(store, messenger, append(options, extra...)...)
	reaperStart := make(chan struct{})
	rp := reaper.New(lcm, store, runtime, reaper.Config{Logger: logger, StartAfter: reaperStart})
	activityPoller := activityobserver.New(store, lcm, runtime, agents, activityobserver.Config{Logger: logger, StartDelay: 11 * time.Second})
	turnFailurePoller := activityobserver.NewTurnFailureObserver(store, lcm, agents, activityobserver.TurnFailureConfig{Logger: logger})
	artifactVersions := artifactversions.New(store, dataDir, logger)
	artifactsPoller := artifactsobserver.New(store, lcm, artifactVersions, artifactsobserver.Config{Logger: logger, StartDelay: 6 * time.Second})
	return &lifecycleStack{
		LCM:              lcm,
		ArtifactVersions: artifactVersions,
		runtimeReaper:    rp,
		activityPoller:   activityPoller,
		reaperStart:      reaperStart,
		reaperDone:       rp.Start(ctx),
		activityDone:     activityPoller.Start(ctx),
		turnFailureDone:  turnFailurePoller.Start(ctx),
		artifactsDone:    artifactsPoller.Start(ctx),
	}
}

// startupSignalGatesInput resolves whether an adapter promises that its first
// hook proves native TUI startup dialogs have cleared. Unknown and hookless
// adapters remain ungated.
func startupSignalGatesInput(agents ports.AgentResolver) func(domain.AgentHarness) bool {
	return func(harness domain.AgentHarness) bool {
		if agents == nil {
			return false
		}
		agent, ok := agents.Agent(harness)
		if !ok {
			return false
		}
		signaler, ok := agent.(ports.StartupInputReadinessSignaler)
		return ok && signaler.FirstSignalProvesInputReady()
	}
}

// turnEndDiagnostics resolves the harness's turn-journal detector for the
// unclassified-failure diagnostic (fork issue #498). Unresolvable harnesses
// leave the diagnostic unverified rather than invented.
func turnEndDiagnostics(agents ports.AgentResolver) func(domain.AgentHarness) (ports.TranscriptTurnEndDetector, bool) {
	return func(harness domain.AgentHarness) (ports.TranscriptTurnEndDetector, bool) {
		if agents == nil {
			return nil, false
		}
		agent, ok := agents.Agent(harness)
		if !ok {
			return nil, false
		}
		detector, ok := agent.(ports.TranscriptTurnEndDetector)
		return detector, ok
	}
}

// urgentNudgeWaitingInputSafe resolves whether an adapter reports a permission
// dialog AS blocked (ports.BlockedActivitySignaler) rather than as
// waiting_input. Only then is an urgent nudge (merge-conflict, or CI-failure
// per #435) safe to paste at a
// waiting_input prompt — a harness like codex, which maps permission-request to
// waiting_input and opts out of the signal, must not receive that unsolicited
// write while it could be sitting on a masked decision. Unknown and opted-out
// adapters answer false, so lifecycle withholds the urgent nudge there.
func urgentNudgeWaitingInputSafe(agents ports.AgentResolver) func(domain.AgentHarness) bool {
	return func(harness domain.AgentHarness) bool {
		if agents == nil {
			return false
		}
		agent, ok := agents.Agent(harness)
		if !ok {
			return false
		}
		signaler, ok := agent.(ports.BlockedActivitySignaler)
		return ok && signaler.EmitsBlockedActivity()
	}
}

// ReconcileRuntime runs the same conservative runtime/workload observation as
// the periodic reaper. The daemon calls it after session-manager reconciliation
// so exits missed while AO was stopped are folded after the startup check has
// kept those sessions stopped and resumable. The periodic loop starts after it.
func (l *lifecycleStack) ReconcileRuntime(ctx context.Context) error {
	return l.runtimeReaper.Tick(ctx)
}

// StartReaperLoop lets the periodic reaper run. The boot goroutine defers it,
// so it runs after ReconcileRuntime, and a panic before that pass cannot leave
// the reaper off for good.
func (l *lifecycleStack) StartReaperLoop() {
	l.reaperStartOnce.Do(func() { close(l.reaperStart) })
}

// activeTurnSteering resolves the per-harness active-turn steering capability
// from the agent adapters, so lifecycle policy consumes an adapter-declared
// capability instead of knowing harness-specific terminal semantics. An
// unresolvable harness, or one whose adapter does not declare the capability,
// answers false.
func activeTurnSteering(agents ports.AgentResolver) func(domain.AgentHarness) bool {
	return func(harness domain.AgentHarness) bool {
		if agents == nil {
			return false
		}
		agent, ok := agents.Agent(harness)
		if !ok {
			return false
		}
		steerer, ok := agent.(ports.ActiveTurnSteerer)
		return ok && steerer.SteersActiveTurn()
	}
}

// Stop waits for the reaper goroutine to exit. The caller must cancel the ctx
// passed to startLifecycle before calling Stop.
func (l *lifecycleStack) Stop() {
	<-l.reaperDone
	if l.activityDone != nil {
		<-l.activityDone
	}
	if l.turnFailureDone != nil {
		<-l.turnFailureDone
	}
	if l.artifactsDone != nil {
		<-l.artifactsDone
	}
	if l.autoReviewDone != nil {
		<-l.autoReviewDone
	}
	if l.scmDone != nil {
		<-l.scmDone
	}
	if l.trackerDone != nil {
		<-l.trackerDone
	}
	if l.automationDone != nil {
		<-l.automationDone
	}
}

// sessionLifecycle is the narrow surface of sessionmanager.Manager used for
// boot/shutdown wiring. A minimal interface keeps the daemon testable without
// depending on the concrete manager type.
//
// SaveAndTeardownAll is deliberately ABSENT from this interface so the daemon
// cannot tear down live sessions on shutdown. Sessions survive the daemon exit
// and Reconcile on the next boot adopts them, preserving session IDs. Re-adding
// the method here is a visible, reviewable interface change.
type sessionLifecycle interface {
	OpenManualClaude(ctx context.Context, id domain.SessionID, generation string, start bool) (ports.FencedRuntimeRef, error)
	OpenRemoteInput(ctx context.Context, id domain.SessionID, generation string) (ports.FencedRuntimeRef, error)
	Reconcile(ctx context.Context) error
	ReconcileStartupSafety(ctx context.Context) error
	ReconnectAwakeAgent(ctx context.Context, target domain.AwakeAgentTarget) error
	ReconcileBackground(ctx context.Context) error
	ReconcileOrphanedPtyHosts(ctx context.Context) error
	HibernateIdleChats(ctx context.Context) error
	// AutoRestartLaunches re-arms the launch-retry supervisor: failed starts
	// whose backoff expired and agents that exited without a deliberate
	// release. Its own ticker keeps the cadence independent of hibernation
	// settings.
	AutoRestartLaunches(ctx context.Context) error
	// ReconcileExitedWorkloads restores sessions a misread liveness
	// observation parked in the exited state while their agent is provably
	// alive; its own ticker keeps the cadence independent of other sweeps.
	ReconcileExitedWorkloads(ctx context.Context) error
	RefreshStaleChats(ctx context.Context, minIdle time.Duration) error
	RefreshStaleTerminals(ctx context.Context, minIdle time.Duration) error
	BusyHarnessSessions(ctx context.Context, harness domain.AgentHarness) ([]domain.SessionWait, error)
	StopHarnessSessions(ctx context.Context, harness domain.AgentHarness) ([]domain.SessionID, error)
	ResumeHarnessSessions(ctx context.Context, ids []domain.SessionID) error
	SetVersionTelemetry(sink ports.EventSink)
	SetRestoreTelemetry(sink ports.EventSink)
	SetVersionRefreshPolicy(policy func() sessionmanager.VersionRefreshPolicy)
	RetryVersionMoves(ctx context.Context) error
	ObserveChatVersionSwitch(id domain.SessionID, version, result string)
	MarkHarnessUpdated(ctx context.Context, harness domain.AgentHarness, version string, at time.Time) error
	CountStaleBinarySessions(ctx context.Context) (map[domain.AgentHarness]int64, error)
	RestoreAll(ctx context.Context) error
	WaitBackgroundWorkers(ctx context.Context) error
	WaitAgentSwitchWorkers(ctx context.Context) error
	// ReapTerminated destroys the runtimes of already-terminated sessions —
	// the boot reconcile's reap pass, also run at shutdown. It never touches
	// live sessions: their runtimes are the next boot's adoption surface, the
	// same deliberate boundary that keeps SaveAndTeardownAll out of here.
	ReapTerminated(ctx context.Context) error
	// ReapOrphanWorkers is the allow endpoint behind the bell's orphan
	// notification: a fresh evidence scan and the kill, nothing else.
	ReapOrphanWorkers(ctx context.Context) ([]string, error)
	Kill(ctx context.Context, id domain.SessionID) (bool, error)
	StopTUITurn(ctx context.Context, id domain.SessionID) error
	Send(ctx context.Context, id domain.SessionID, message string, attachment *ports.SpawnAttachment) error
	// StopAllSessionProcesses ends every live session's runtime process
	// without terminating the session rows. Like SaveAndTeardownAll's absence
	// above, its presence is a visible, reviewable interface decision: only
	// the explicit full-stop path (`ao stop`, POST /shutdown?teardown=children,
	// issue #35) calls it; SIGTERM and the desktop app's daemon replacement
	// never do, so sessions keep surviving an ordinary daemon restart.
	StopAllSessionProcesses(ctx context.Context) error
	ActiveWorkerIDs(ctx context.Context) ([]domain.SessionID, error)
	// SetShellTerminalCloser late-binds Kill/Cleanup to close a session's
	// scoped shell terminals before its worktree is torn down. shellterm.Service
	// is built after Session Manager during boot (see startShellTerminals), so
	// this cannot be a constructor argument.
	SetShellTerminalCloser(closer sessionmanager.ShellTerminalCloser)
	// AcquireSessionInput holds direct terminal writes across the actual pane
	// write while ownership may move between provider processes.
	AcquireSessionInput(id domain.SessionID) (release func(), ok bool)
	// SessionMutationInProgress suppresses observation-driven termination while
	// Session Manager deliberately replaces or relaunches a provider process.
	SessionMutationInProgress(id domain.SessionID) bool
	// SetTerminalInputGate prevents mux input from racing a TUI-to-Chat handoff.
	SetTerminalInputGate(gate sessionmanager.TerminalInputGate)
	// SetReviewerTerminator late-binds worker lifecycle teardown to the review
	// service, which is built alongside the controller-facing service below.
	SetReviewerTerminator(terminator sessionmanager.ReviewerTerminator)
	// SetHarnessUseGate prevents lifecycle operations from racing a harness
	// executable replacement.
	SetHarnessUseGate(gate sessionmanager.HarnessUseGate)
	// PersistChatModel records the model the user picked in ChatUI onto the
	// session's durable metadata before the next prompt routes. A later TUI
	// rebuild reads it back so ChatUI model changes survive the handoff.
	PersistChatModel(ctx context.Context, id domain.SessionID, model string) error
	// PersistChatEffort records the effort the user picked in ChatUI onto the
	// session's durable metadata, including clearing an override.
	PersistChatEffort(ctx context.Context, id domain.SessionID, effort string) error
}

// sessionLifecycleMessenger adapts sessionLifecycle to ports.AgentMessenger so
// the fully-wired manager can replace the boot-time pane messenger once ready.
// None of the daemon-internal sends this feeds (interface-transition drains,
// lifecycle nudges) carry an attachment, so it is always nil here; the
// attachment-aware send path only exists at the HTTP /send endpoint.
type sessionLifecycleMessenger struct {
	sessionLifecycle
}

func (m sessionLifecycleMessenger) Send(ctx context.Context, id domain.SessionID, message string) error {
	return m.sessionLifecycle.Send(ctx, id, message, nil)
}

// quotaHeadSource reads a session's workspace through its own adapter. Local
// git only: nothing is fetched, so a session interrupted offline is still
// checked against the commit it is at.
func quotaHeadSource(ws ports.WorkspaceObserver) lifecycle.QuotaHeadSource {
	return func(ctx context.Context, rec domain.SessionRecord) (ports.WorkspaceObservation, error) {
		return ws.ObserveWorkspace(ctx, ports.WorkspaceInfo{
			Path:      rec.Metadata.WorkspacePath,
			Branch:    rec.Metadata.Branch,
			SessionID: rec.ID,
			ProjectID: rec.ProjectID,
			RepoPath:  rec.Metadata.WorkspaceRepoPath,
		})
	}
}

// telemetryEmitsSpawned reports whether the ao.session.spawned carrier event can
// reach a sink under this config: product telemetry on and the event not on the
// kill switch. When it cannot, session wiring leaves the GitHub identity resolver
// nil so a spawn never makes a GitHub call whose only purpose is a dropped event.
// This mirrors newTelemetrySink, which returns a NoopSink under the same off
// condition, so the non-nil NoopSink never reaches an unnecessary resolve.
func telemetryEmitsSpawned(cfg config.Config) bool {
	if !cfg.Telemetry.Events {
		return false
	}
	return !slices.Contains(cfg.Telemetry.DisabledEvents, "ao.session.spawned")
}

// startSession builds the controller-facing session service: a session manager
// over the selected runtime, routed git/scratch workspaces, the shared store +
// LCM, the per-session agent resolver, and the agent messenger. The tracker is
// built once by the caller (Run) and shared with the intake observer; it may
// be nil (no usable credentials) — the service's nil-guard handles that
// (issue #2685). The returned service is mounted at httpd APIDeps.Sessions.
// It also returns the manager so the caller can wire Reconcile into the boot
// sequence.
func startSession(ctx context.Context, cfg config.Config, hostID string, endpoints *harnessendpoint.Store, runtime runtimeselect.Runtime, store *sqlite.Store, lcm *lifecycle.Manager, artifactVersions *artifactversions.Capturer, messenger ports.AgentMessenger, telemetry ports.EventSink, notifications notificationSink, agents ports.AgentResolver, agentReadiness ports.AgentReadinessProvider, previewLifecycle sessionmanager.PreviewLifecycle, browserLifecycle sessionmanager.BrowserLifecycle, browserCapabilities sessionmanager.BrowserCapabilityIssuer, chat sessionmanager.ChatLauncher, reviewerRecoveryDone <-chan struct{}, defaults sessionmanager.SessionModeDefaults, tracker ports.Tracker, codexOperationGate ports.CodexOperationGate, reviewers *reviewer.Resolver, scmHTTP *http.Client, log *slog.Logger) (*sessionsvc.Service, reviewsvc.Manager, sessionLifecycle, error) {
	gitWS, err := gitworktree.New(gitworktree.Options{
		// Per-session worktrees live under the data dir, so a single AO_DATA_DIR
		// override moves all durable per-user state together.
		ManagedRoot: filepath.Join(cfg.DataDir, "worktrees"),
		// Resolve each project's source repo from the projects table, so a
		// session spawned for a registered project materialises its worktree off
		// that repo. Unregistered projects fail loudly.
		RepoResolver: projectRepoResolver{store: store},
		Logger:       log,
	})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("session workspace: %w", err)
	}
	scratchWS, err := scratchworkspace.New(scratchworkspace.Options{
		ManagedRoot: filepath.Join(cfg.DataDir, "worktrees"),
	})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("scratch session workspace: %w", err)
	}
	ws := workspacerouter.New(workspacerouter.Deps{
		Git:      gitWS,
		Scratch:  scratchWS,
		Projects: store,
	})
	mgr := sessionmanager.New(sessionmanager.Deps{
		Runtime:             runtime,
		Agents:              agents,
		Workspace:           ws,
		Store:               store,
		DaemonRunID:         cfg.AppRunID,
		Messenger:           messenger,
		Notifier:            notifications,
		Chat:                chat,
		Defaults:            defaults,
		Lifecycle:           lcm,
		Preview:             previewLifecycle,
		Browser:             browserLifecycle,
		BrowserCapabilities: browserCapabilities,
		AgentBrowserURL:     cfg.AgentBrowserURL,
		AgentBrowserToken:   cfg.AgentBrowserToken,
		DataDir:             cfg.DataDir,
		RunFilePath:         cfg.RunFilePath,
		BackgroundContext:   ctx,
		Logger:              log,
		ReconcileWorkers:    startupReconcileWorkers,
		CodexOperationGate:  codexOperationGate,
		// The gateway-entry list must reach every launch path: without it a
		// pinless role never resolves the default gateway (entries live in the
		// Claude settings files). See TestWiring_StartSessionLaunchCarriesStoredGatewayEntry.
		Endpoints:       endpoints,
		ProviderEntries: providerEntryLookup(store),
		// UserConfig supplies global prompt overrides; unset config falls through
		// to project overrides or hardcoded defaults.
		UserConfig: store,
	})
	mgr.SetAgentReadiness(agentReadiness)
	scmProvider := newMultiSCMProvider(cfg.GitLab, log, scmHTTP)
	// Attach the operator's GitHub login to product telemetry only when its carrier
	// event can actually be sent, and guard the typed nil from newMultiSCMProvider
	// so the interface stays nil (degrading to anonymous) rather than wrapping a
	// nil pointer.
	var githubIdentity ports.ScopedIdentityResolver
	if scmProvider != nil && telemetryEmitsSpawned(cfg) {
		githubIdentity = scmProvider
	}
	var tariffSource sessionsvc.SpawnTariffSource
	if os.Getenv("AO_TARIFF_POLICY") == "1" {
		tariffSource = sessionsvc.FileTariff(cfg.DataDir, store)
	}
	sessionSvc := sessionsvc.NewWithDeps(sessionsvc.Deps{
		SpawnTariff:       tariffSource,
		Manager:           mgr,
		Store:             store,
		PRClaimer:         store,
		SCM:               scmProvider,
		DataDir:           cfg.DataDir,
		Tracker:           tracker,
		Telemetry:         telemetry,
		Logger:            log,
		BackgroundContext: ctx,
		AgentReadiness:    agentReadiness,
		GithubIdentity:    githubIdentity,
		// no_signal only makes sense for harnesses with complete lifecycle signal
		// coverage; partial callbacks cannot prove that silence is abnormal.
		SignalCapable:        activitydispatch.FullySupportsHarness,
		OutputTypeReconciler: lcm,
		Endpoints:            endpoints,
		ProviderEntries:      providerEntryLookup(store),
		ArtifactDeleter:      artifactVersions,
		TurnStallAfter:       cfg.TurnStallAfter,
		HostID:               hostID,
		HostRole:             cfg.HostRole,
	})
	// Triggering a review spawns a reviewer over the worker's worktree, resolved
	// from the reviewer registry (distinct from the worker agent set). The
	// reviewer submits its result to AO; the daemon publishes the provider
	// review itself, so the service needs the SCM publisher.
	if reviewers == nil {
		if reviewers, err = reviewer.NewResolver(); err != nil {
			return nil, nil, nil, fmt.Errorf("reviewer resolver: %w", err)
		}
	}
	reviewerChat, _ := chat.(reviewcore.ReviewerChatController)
	var codexProxy func() string
	if settings, ok := defaults.(interface{ CodexProxyURL() string }); ok {
		codexProxy = settings.CodexProxyURL
	}
	reviewEngine := reviewcore.New(reviewcore.Deps{
		Logger: log,
		// The manager's installer gate is bound after the installer is built.
		HarnessUse: mgr,
		Store:      store,
		Sessions:   store,
		PRs:        store,
		Projects:   store,
		Launcher: reviewcore.NewLauncher(reviewers, runtime, cfg.DataDir,
			reviewcore.WithEndpoints(endpoints),
			reviewcore.WithCodexProxy(codexProxy),
			reviewcore.WithRunFilePath(cfg.RunFilePath),
			reviewcore.WithAgentAuth(reviewerAgentAuth{readiness: agentReadiness}),
			reviewcore.WithReviewerChat(reviewerChat)),

		ChatRecoveryDone: reviewerRecoveryDone,
		// Reviewer launches resolve their provider the same way worker launches
		// do: a configured pin's credentials, else the default gateway entry.
		ProviderEntries: providerEntryLookup(store),
	})
	reviewOpts := []reviewsvc.Option{
		reviewsvc.WithTelemetry(telemetry),
		reviewsvc.WithNotificationSink(notifications),
		reviewsvc.WithCodexAccountOperationGate(codexOperationGate),
	}
	if scmProvider != nil {
		capacity, err := strconv.Atoi(os.Getenv("AO_STANDALONE_REVIEW_CAPACITY"))
		if err != nil || capacity < 1 {
			capacity = 2
		}
		proxySource, _ := defaults.(scmProxySource)
		route := scmCheckoutProxy(proxySource)
		// Isolate this review's SCM policy from the existing worker and pilot
		// providers: the same configured route on Git and API requests, no
		// invalid explicit proxy fallback. Leave the existing engine/queue intact.
		var source ports.SCMReviewSource
		var publisher ports.SCMReviewPublisher
		if gh, err := newGitHubSCMProvider(log, newSCMHTTPClientWithProxy(route)); err == nil {
			source, publisher = gh, gh
		} else {
			log.Warn("standalone review SCM provider unavailable")
		}
		reviewOpts = append(reviewOpts,
			reviewsvc.WithStandalone(ctx, store, scmgithub.CheckoutSource{
				SCMReviewSource: source, Tokens: githubTokens(), DataDir: cfg.DataDir, Logger: log,
				Proxy: route,
			}, cfg.DataDir, min(capacity, 32), publisher),
			reviewsvc.WithReviewRequester(scmProvider),
			reviewsvc.WithReviewResolver(scmProvider),
			reviewsvc.WithReviewPublisher(scmProvider),
		)
	}
	reviewOpts = append(reviewOpts, reviewsvc.WithPRRefresher(reviewPRRefresher{sessions: sessionSvc}))
	reviewSvc := reviewsvc.New(reviewEngine, store, reviewOpts...)
	mgr.SetReviewerTerminator(reviewSvc)
	lcm.SetReviewerTeardown(reviewSvc) // #5948: lifecycle terminal writes also tear down the reviewer pane
	lcm.SetQuotaHeadSource(quotaHeadSource(ws))
	lcm.SetSemanticResumer(mgr)
	lcm.SetStaleReviewRetirer(func(ctx context.Context, id domain.SessionID) error {
		_, err := reviewSvc.Cancel(ctx, id)
		return err
	})
	return sessionSvc, reviewSvc, mgr, nil
}

// runtimeMessageSender is the narrow part of the concrete runtime needed by
// ao send. Both tmux.Runtime and conpty.Runtime implement this via SendMessage.
type runtimeMessageSender interface {
	SendMessage(ctx context.Context, handle ports.RuntimeHandle, message string) error
}

// runtimeMessenger sends the user's message directly to the session's live
// runtime pane. The HTTP controller has already validated and sanitized the
// message body; this adapter only resolves the stored runtime handle.
type runtimeMessenger struct {
	store   *sqlite.Store
	runtime runtimeMessageSender
	trace   func(prompttrace.Event)
}

func (m runtimeMessenger) Send(ctx context.Context, id domain.SessionID, message string) error {
	rec, ok, err := m.store.GetSession(ctx, id)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("session %s: %w", id, sessionmanager.ErrNotFound)
	}
	if rec.IsTerminated {
		return fmt.Errorf("session %s: %w", id, sessionmanager.ErrTerminated)
	}
	handleID := rec.Metadata.RuntimeHandleID
	if handleID == "" {
		return fmt.Errorf("session %s: before runtime write (missing runtime handle): %w", id, sessionmanager.ErrIncompleteHandle)
	}
	if m.trace != nil {
		if delivery, ok := domain.CoordinationDeliveryID(message); ok {
			m.trace(prompttrace.Event{At: time.Now(), Phase: prompttrace.Attempt, Session: string(id), Runtime: rec.Metadata.RuntimeLaunchID, Delivery: delivery})
		}
	}
	err = m.runtime.SendMessage(ctx, ports.RuntimeHandle{ID: handleID}, message)
	if err != nil && !errors.Is(err, ports.ErrMessageNotWritten) {
		if _, report := domain.ReportDeliveryID(message); report {
			return fmt.Errorf("%w: runtime write to %s: %w", ports.ErrReportOutcomeUnknown, id, err)
		}
	}
	return err
}

// newSessionMessenger assembles the per-daemon agent messenger. For now, ao
// send is intentionally minimal: submit the message to the live runtime pane.
func newSessionMessenger(store *sqlite.Store, runtime runtimeMessageSender, _ *slog.Logger, trace ...func(prompttrace.Event)) ports.AgentMessenger {
	messenger := runtimeMessenger{store: store, runtime: runtime}
	if len(trace) > 0 {
		messenger.trace = trace[0]
	}
	return messenger
}

// modeAwareMessenger lets lifecycle start before the session manager while
// ensuring every reaction crosses the same persisted-mode dispatcher as an
// explicit `ao send`. A send in the short boot window waits for Bind instead of
// falling through to the terminal runtime, which would be wrong for Chat sessions.
type modeAwareMessenger struct {
	mu     sync.RWMutex
	target ports.AgentMessenger
	ready  chan struct{}
	once   sync.Once
}

func newModeAwareMessenger() *modeAwareMessenger {
	return &modeAwareMessenger{ready: make(chan struct{})}
}

func (m *modeAwareMessenger) Bind(target ports.AgentMessenger) {
	m.mu.Lock()
	m.target = target
	m.mu.Unlock()
	m.once.Do(func() { close(m.ready) })
}

func (m *modeAwareMessenger) Send(ctx context.Context, id domain.SessionID, message string) error {
	m.mu.RLock()
	target := m.target
	m.mu.RUnlock()
	if target == nil {
		select {
		case <-m.ready:
		case <-ctx.Done():
			return ctx.Err()
		}
		m.mu.RLock()
		target = m.target
		m.mu.RUnlock()
	}
	if target == nil {
		return fmt.Errorf("mode-aware lifecycle messenger bound without a target")
	}
	return target.Send(ctx, id, message)
}

// buildAgentRegistry returns a registry populated with the agent adapters the
// daemon ships, keyed by manifest id. Registration only fails on an
// empty/duplicate id — a programmer error, not a runtime condition.
// The shipped adapter list lives in the adapters/agent/registry package
// (registry.Constructors). Adding a new harness is a one-line edit there.
func buildAgentRegistry() (*adapters.Registry, error) {
	return agentregistry.Build()
}

// agentRegistry adapts the generic adapter Registry to ports.AgentResolver: it
// maps a session's harness onto the registered adapter of the same id and
// asserts that adapter drives an agent. Empty harnesses are invalid at the
// session manager boundary and deliberately do not resolve here.
type agentRegistry struct {
	reg *adapters.Registry
}

var _ ports.AgentResolver = agentRegistry{}

func (a agentRegistry) Agent(harness domain.AgentHarness) (ports.Agent, bool) {
	adapter, ok := a.reg.Get(string(harness))
	if !ok {
		return nil, false
	}
	agent, ok := adapter.(ports.Agent)
	return agent, ok
}

type reviewerAgentAuth struct {
	readiness ports.AgentReadinessProvider
}

func (r reviewerAgentAuth) AuthStatus(ctx context.Context, harness domain.ReviewerHarness) (ports.AgentAuthStatus, bool, error) {
	if r.readiness == nil {
		return "", false, nil
	}
	snapshot, err := r.readiness.EnsureAgentReadiness(ctx, string(harness), domain.AgentReadinessPurposeLaunch)
	if err != nil {
		return "", false, err
	}
	switch snapshot.Authentication.State {
	case domain.AgentAuthenticationAuthorized, domain.AgentAuthenticationNotApplicable:
		return ports.AgentAuthStatusAuthorized, true, nil
	case domain.AgentAuthenticationConfigured:
		return ports.AgentAuthStatusConfigured, true, nil
	case domain.AgentAuthenticationUnauthorized:
		return ports.AgentAuthStatusUnauthorized, true, nil
	default:
		return ports.AgentAuthStatusUnknown, true, nil
	}
}

// buildAgentResolver constructs the per-session agent resolver the Session
// Manager consumes (sessionmanager.Deps.Agents): a registry of the shipped
// adapters. It still validates AO_AGENT at startup for compatibility with the
// config surface, but worker/orchestrator spawns must provide a resolved
// harness before calling Agent.
func buildAgentResolver(defaultAgent string, log *slog.Logger) (ports.AgentResolver, error) {
	if defaultAgent == "" {
		defaultAgent = config.DefaultAgent
	}
	reg, err := buildAgentRegistry()
	if err != nil {
		return nil, err
	}
	resolver := agentRegistry{reg: reg}
	if _, ok := resolver.Agent(domain.AgentHarness(defaultAgent)); !ok {
		return nil, fmt.Errorf("configured agent %q is not a registered adapter", defaultAgent)
	}
	ids := make([]string, 0)
	for _, mf := range reg.Manifests() {
		ids = append(ids, mf.ID)
	}
	log.Info("built per-session agent resolver", "default", defaultAgent, "registered", ids)
	return resolver, nil
}

// projectRepoResolver resolves a project's on-disk repo path from the projects
// table so gitworktree can materialise per-session worktrees off it. It replaces
// the empty StaticRepoResolver the daemon used before (which failed every
// lookup), turning a registered project into a spawnable one.
type projectRepoResolver struct{ store *sqlite.Store }

var _ gitworktree.RepoResolver = projectRepoResolver{}

func (r projectRepoResolver) RepoPath(projectID domain.ProjectID) (string, error) {
	rec, ok, err := r.store.GetProject(context.Background(), string(projectID))
	if err != nil {
		return "", fmt.Errorf("look up project %q: %w", projectID, err)
	}
	if !ok {
		return "", fmt.Errorf("no project registered with id %q — add one with `ao project add`: %w", projectID, sessionmanager.ErrProjectNotResolvable)
	}
	if !rec.ArchivedAt.IsZero() {
		return "", fmt.Errorf("project %q is archived: %w", projectID, sessionmanager.ErrProjectNotResolvable)
	}
	if rec.Path == "" {
		return "", fmt.Errorf("project %q has no repo path on record: %w", projectID, sessionmanager.ErrProjectNotResolvable)
	}
	return rec.Path, nil
}

// chatLauncher adapts the chat service to session_manager.ChatLauncher.
//
// The two packages define their own request/result types on purpose so neither
// depends on the other's; this is the one place that knows both, which keeps the
// translation in the wiring rather than in either domain.
type chatLauncher struct {
	svc                         *chatsvc.Service
	persistentHostReconcileDone <-chan struct{}
}

func (c chatLauncher) waitForPersistentHostReconcile(ctx context.Context) error {
	if c.persistentHostReconcileDone == nil {
		return nil
	}
	select {
	case <-c.persistentHostReconcileDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

var _ interface {
	HibernateChat(context.Context, domain.SessionID) (bool, error)
} = chatLauncher{}

var _ sessionmanager.ChatLauncher = chatLauncher{}

// Session Manager asserts these optional capabilities at runtime: a missing
// forward compiles but silently turns the feature off.
var _ sessionmanager.ChatVersionRefresher = chatLauncher{}
var _ sessionmanager.ChatUpdateHibernator = chatLauncher{}
var _ interface {
	RunBackgroundTask(context.Context, domain.AgentHarness, ports.ChatStartConfig, string) (string, error)
	ArmChatHandoff(context.Context, domain.SessionID, domain.SessionInterfaceTransitionPolicy) error
	PrepareChatHandoff(context.Context, domain.SessionID, domain.SessionInterfaceTransitionPolicy) error
	AbortChatHandoff(domain.SessionID)
} = chatLauncher{}

func (c chatLauncher) SupportsChat(harness domain.AgentHarness) bool {
	return c.svc.SupportsChat(harness)
}

func (c chatLauncher) PreflightChat(
	ctx context.Context,
	harness domain.AgentHarness,
	permissions ports.PermissionMode,
) error {
	return c.svc.PreflightChat(ctx, harness, permissions)
}

// SupportsReviewChat keeps every reviewer in task mode. Chat is disabled in
// this fork, so a review run never opens a Chat surface, whichever harness the
// project picks as its reviewer: trigger, restore, and recovery all demote to
// the terminal reviewer (fork issue #446).
func (c chatLauncher) SupportsReviewChat(domain.AgentHarness) bool {
	return false
}

func (c chatLauncher) PreflightReviewChat(ctx context.Context, harness domain.AgentHarness) error {
	return c.svc.PreflightChat(ctx, harness, ports.PermissionModeAuto)
}

func (c chatLauncher) StartReviewChat(ctx context.Context, cfg reviewcore.ReviewerChatStart) (string, error) {
	return c.startReviewChat(ctx, cfg, true)
}

func (c chatLauncher) RestoreReviewChat(ctx context.Context, cfg reviewcore.ReviewerChatStart) (string, error) {
	return c.startReviewChat(ctx, cfg, false)
}

func (c chatLauncher) startReviewChat(ctx context.Context, cfg reviewcore.ReviewerChatStart, sendPrompt bool) (string, error) {
	if err := c.waitForPersistentHostReconcile(ctx); err != nil {
		return "", err
	}
	owner := domain.ReviewConversationOwner(cfg.ReviewID)
	started, err := c.svc.StartChat(ctx, chatsvc.StartConfig{Owner: owner, SessionID: cfg.WorkerID, ProjectID: cfg.ProjectID, Kind: domain.KindWorker, Harness: cfg.Harness, DataDir: cfg.DataDir, WorkspacePath: cfg.WorkspacePath, Env: cfg.Env, Model: cfg.Model, Effort: cfg.Effort, Permissions: ports.PermissionModeAuto, SystemPrompt: cfg.SystemPrompt, ProviderConversationID: cfg.ProviderConversationID})
	if err != nil {
		return "", err
	}
	if !sendPrompt || strings.TrimSpace(cfg.Prompt) == "" {
		return started.ProviderConversationID, nil
	}
	if _, err := c.svc.SendForOwner(ctx, owner, ports.ChatUserMessage{Text: cfg.Prompt, Origin: domain.MessageOriginDaemon, ClientMessageID: reviewcore.BatchMessageID(cfg.BatchID)}); err != nil {
		_ = c.svc.StopForOwner(context.Background(), owner)
		return "", err
	}
	return started.ProviderConversationID, nil
}

func (c chatLauncher) SendReviewChat(ctx context.Context, reviewID, message, batchID string) error {
	_, err := c.svc.SendForOwner(ctx, domain.ReviewConversationOwner(reviewID), ports.ChatUserMessage{Text: message, Origin: domain.MessageOriginDaemon, ClientMessageID: reviewcore.BatchMessageID(batchID)})
	return err
}

func (c chatLauncher) ReviewChatAlive(reviewID string) bool {
	return c.svc.HasLiveControllerForOwner(domain.ReviewConversationOwner(reviewID))
}

func (c chatLauncher) InterruptReviewChat(ctx context.Context, reviewID string) error {
	err := c.svc.InterruptForOwner(ctx, domain.ReviewConversationOwner(reviewID))
	if errors.Is(err, chatsvc.ErrNoActiveTurn) || errors.Is(err, ports.ErrChatNoActiveTurn) {
		return nil
	}
	return err
}

func (c chatLauncher) StopReviewChat(ctx context.Context, reviewID string) error {
	return c.svc.StopForOwner(ctx, domain.ReviewConversationOwner(reviewID))
}

func (c chatLauncher) StartChat(ctx context.Context, cfg sessionmanager.ChatStart) (sessionmanager.ChatStarted, error) {
	if err := c.waitForPersistentHostReconcile(ctx); err != nil {
		return sessionmanager.ChatStarted{}, err
	}
	return c.svc.StartChat(ctx, cfg)
}

func (c chatLauncher) RunBackgroundTask(ctx context.Context, harness domain.AgentHarness, cfg ports.ChatStartConfig, prompt string) (string, error) {
	return c.svc.RunBackgroundTask(ctx, harness, cfg, prompt)
}

func (c chatLauncher) StartChatTurn(ctx context.Context, id domain.SessionID, text string) (string, error) {
	return c.svc.StartChatTurn(ctx, id, text)
}

func (c chatLauncher) RelaySessionChatTurn(ctx context.Context, id domain.SessionID, text, clientMessageID string, options ports.MessageDeliveryOptions) (string, error) {
	return c.svc.RelaySessionChatTurn(ctx, id, text, clientMessageID, options)
}

func (c chatLauncher) QueueChatPrompt(ctx context.Context, id domain.SessionID, text string) (string, error) {
	turn, err := c.svc.QueueUserMessage(ctx, id, ports.ChatUserMessage{
		Text: text,
		// The opening prompt is the user's own task brief, whatever carries it.
		Origin: domain.MessageOriginHuman,
	})
	if err != nil {
		return "", err
	}
	return turn.ID, nil
}

func (c chatLauncher) DrainChatQueue(ctx context.Context, id domain.SessionID) error {
	return c.svc.DrainQueued(ctx, id)
}

func (c chatLauncher) HasLiveChatController(id domain.SessionID) bool {
	return c.svc.HasLiveChatController(id)
}

func (c chatLauncher) HibernateChat(ctx context.Context, id domain.SessionID) (bool, error) {
	return c.svc.HibernateChat(ctx, id)
}

func (c chatLauncher) SwitchToInstalledRelease(ctx context.Context, id domain.SessionID, minIdle time.Duration) (bool, error) {
	return c.svc.SwitchToInstalledRelease(ctx, id, minIdle)
}

func (c chatLauncher) HibernateChatForUpdate(ctx context.Context, id domain.SessionID) (bool, error) {
	return c.svc.HibernateChatForUpdate(ctx, id)
}

// WaitForWake lets a version move hold its restart permit until the provider
// it stopped has started again; without it the manager skips the wait.
func (c chatLauncher) WaitForWake(ctx context.Context, id domain.SessionID) error {
	return c.svc.WaitForWake(ctx, id)
}

// The manager discovers these optional capabilities by type assertion, so a
// method the wrapper forgets to forward is lost silently.
var (
	_ sessionmanager.ChatWakeWaiter       = chatLauncher{}
	_ sessionmanager.ChatVersionRefresher = chatLauncher{}
	_ sessionmanager.ChatUpdateHibernator = chatLauncher{}
)

// ArmChatHandoff closes Chat intake and dispatch synchronously at transition
// acceptance. PrepareChatHandoff then settles interrupt work or waits for drain
// work before Session Manager stops the source. These methods intentionally live
// on the wiring adapter: Session Manager's handoff capability is optional, but
// wrapping the concrete Chat service must not erase it.
func (c chatLauncher) ArmChatHandoff(
	ctx context.Context,
	id domain.SessionID,
	policy domain.SessionInterfaceTransitionPolicy,
) error {
	return c.svc.ArmChatHandoff(ctx, id, policy)
}

// MarkAccountSwitch marks the turn an account move stopped, so the chat shows
// the switch instead of a failure.
func (c chatLauncher) MarkAccountSwitch(ctx context.Context, id domain.SessionID, accountID string) error {
	return c.svc.MarkAccountSwitch(ctx, id, accountID)
}

func (c chatLauncher) PrepareChatHandoff(
	ctx context.Context,
	id domain.SessionID,
	policy domain.SessionInterfaceTransitionPolicy,
) error {
	return c.svc.PrepareChatHandoff(ctx, id, policy)
}

func (c chatLauncher) AbortChatHandoff(id domain.SessionID) {
	c.svc.AbortChatHandoff(id)
}

func (c chatLauncher) StopChat(ctx context.Context, id domain.SessionID) error {
	return c.svc.StopChat(ctx, id)
}

// createdPRClaimer hands the pull requests an agent just opened to the session
// service, which claims them in the background. The chat service starts before
// the session service exists, so it holds this late-bound handle; a report that
// arrives before Bind fails rather than acknowledging a lost receipt.
type createdPRClaimer struct {
	sessions atomic.Pointer[sessionsvc.Service]
}

func (c *createdPRClaimer) Bind(svc *sessionsvc.Service) { c.sessions.Store(svc) }

func (c *createdPRClaimer) ClaimCreatedPRs(ctx context.Context, id domain.SessionID, urls []string) error {
	if svc := c.sessions.Load(); svc != nil {
		return svc.ClaimCreatedPRs(ctx, id, urls)
	}
	return errors.New("created PR claim service not bound")
}

// reviewPRRefresher lets a review trigger fetch a worker's PR fresh from the
// provider through the session service's claim, which re-reads the PR and
// records it on the session. Claiming a PR the session already owns only
// refreshes its facts; another active session's PR is never taken over.
type reviewPRRefresher struct {
	sessions interface {
		ClaimPR(ctx context.Context, id domain.SessionID, ref string, opts sessionsvc.ClaimPROptions) (sessionsvc.ClaimPRResult, error)
		FindBranchPRs(ctx context.Context, id domain.SessionID) (sessionsvc.BranchPRs, error)
	}
}

func (r reviewPRRefresher) FindBranchPRs(ctx context.Context, workerID domain.SessionID) (reviewsvc.BranchPRs, error) {
	found, err := r.sessions.FindBranchPRs(ctx, workerID)
	return reviewsvc.BranchPRs{Own: found.Own, OtherAuthor: found.OtherAuthor}, err
}

func (r reviewPRRefresher) RefreshPR(ctx context.Context, workerID domain.SessionID, prURL string) error {
	_, err := r.sessions.ClaimPR(ctx, workerID, prURL, sessionsvc.ClaimPROptions{AllowTakeover: false})
	var owned ports.PRClaimedByActiveSessionError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &owned):
		return fmt.Errorf("%w: %s belongs to active session %s", reviewcore.ErrPROwnedElsewhere, prURL, owned.Owner)
	case errors.Is(err, sessionsvc.ErrPRNotFound):
		return fmt.Errorf("%w: pull request %s was not found on the provider", reviewcore.ErrNotFound, prURL)
	case errors.Is(err, sessionsvc.ErrPRNotOpen):
		return fmt.Errorf("%w: pull request %s is not open", reviewcore.ErrInvalid, prURL)
	case errors.Is(err, sessionsvc.ErrInvalidPRRef), errors.Is(err, sessionsvc.ErrProjectMismatch):
		return fmt.Errorf("%w: %s is not a pull request in this project's repository", reviewcore.ErrInvalid, prURL)
	case errors.Is(err, sessionsvc.ErrSCMUnavailable):
		return fmt.Errorf("%w: AO could not fetch %s from the provider; try again shortly", reviewcore.ErrInvalid, prURL)
	case errors.Is(err, sessionsvc.ErrSessionNotClaimable):
		return fmt.Errorf("%w: session %s cannot hold pull requests (orchestrator sessions and scratch projects do not claim PRs); attach %s to a worker session of a workspace project with `ao session claim-pr <worker-id> %s` and trigger the review on that worker", reviewcore.ErrInvalid, workerID, prURL, prURL)
	case errors.Is(err, sessionsvc.ErrSessionNoWorkspace):
		return fmt.Errorf("%w: session %s has no workspace to hold pull requests", reviewcore.ErrInvalid, workerID)
	default:
		return err
	}
}
