// Package daemon owns the Agent Orchestrator backend process: config loading,
// loopback HTTP serving, durable storage, CDC fan-out, lifecycle wiring, and
// graceful shutdown.
package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/binaryutil"
	claudecodeagent "github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/claudecode"
	codexagent "github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/codex"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/modelcatalog"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/opencode"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/agentaccount"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/chatdriver/codexappserver"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/chatdriver/persistenthost"
	chatdriverregistry "github.com/aoagents/agent-orchestrator/backend/internal/adapters/chatdriver/registry"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/reviewer"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/runtime/conpty/ptyregistry"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/runtime/runtimeselect"
	scmgithub "github.com/aoagents/agent-orchestrator/backend/internal/adapters/scm/github"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/systemexec"
	"github.com/aoagents/agent-orchestrator/backend/internal/agentlaunch"
	"github.com/aoagents/agent-orchestrator/backend/internal/attachmentstore"
	"github.com/aoagents/agent-orchestrator/backend/internal/autoreview"
	"github.com/aoagents/agent-orchestrator/backend/internal/browserruntime"
	"github.com/aoagents/agent-orchestrator/backend/internal/clienttz"
	"github.com/aoagents/agent-orchestrator/backend/internal/codexops"
	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/daemon/supervisor"
	"github.com/aoagents/agent-orchestrator/backend/internal/dailylog"
	"github.com/aoagents/agent-orchestrator/backend/internal/datadirlock"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/harnessendpoint"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/controllers"
	"github.com/aoagents/agent-orchestrator/backend/internal/lifecycle"
	"github.com/aoagents/agent-orchestrator/backend/internal/mobilebridge"
	"github.com/aoagents/agent-orchestrator/backend/internal/notify"
	usagepipeline "github.com/aoagents/agent-orchestrator/backend/internal/observe/usage"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/presence"
	"github.com/aoagents/agent-orchestrator/backend/internal/preview"
	"github.com/aoagents/agent-orchestrator/backend/internal/previewserver"
	"github.com/aoagents/agent-orchestrator/backend/internal/procinventory"
	"github.com/aoagents/agent-orchestrator/backend/internal/prompttrace"
	"github.com/aoagents/agent-orchestrator/backend/internal/push"
	"github.com/aoagents/agent-orchestrator/backend/internal/pushwatch"
	"github.com/aoagents/agent-orchestrator/backend/internal/runfile"
	agentsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/agent"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/agentaccounts"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/agentauth"
	awakesvc "github.com/aoagents/agent-orchestrator/backend/internal/service/awake"
	browsersvc "github.com/aoagents/agent-orchestrator/backend/internal/service/browser"
	chatsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/chat"
	cuesvc "github.com/aoagents/agent-orchestrator/backend/internal/service/cue"
	devimportsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/devimport"
	fsbrowsersvc "github.com/aoagents/agent-orchestrator/backend/internal/service/fsbrowser"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubpat"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/hookprocess"
	importsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/importer"
	notificationsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/notification"
	prsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/pr"
	projectsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/project"
	qasvc "github.com/aoagents/agent-orchestrator/backend/internal/service/qa"
	reportsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/report"
	settingssvc "github.com/aoagents/agent-orchestrator/backend/internal/service/settings"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/systemcheck"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/systeminstall"
	usagesvc "github.com/aoagents/agent-orchestrator/backend/internal/service/usage"
	userconfigsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/userconfig"
	sessionmanager "github.com/aoagents/agent-orchestrator/backend/internal/session_manager"
	"github.com/aoagents/agent-orchestrator/backend/internal/skillassets"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/terminal"
)

// usageReconcileTick is the safety-net interval for the usage pipeline
// reconcile: hookless resume transcripts and silently lost fsnotify watches
// are healed on this cadence even when no event or hook fires.
const usageReconcileTick = 3 * time.Minute

const chatHibernateSweepTick = 30 * time.Second

// exitedReconcileTick is how often the exited-workload reconcile re-probes
// sessions parked in the exited state: one misread scan must not outlive the
// next probe that proves the agent alive (#445).
const exitedReconcileTick = 30 * time.Second

// stalledReviewRunTick is how often the stalled-review-run reconcile converges
// running review passes whose reviewer turn has verifiably stopped (#501, #502).
const stalledReviewRunTick = 30 * time.Second

// launchRetrySweepTick is how often the launch-retry supervisor looks for
// sessions to restart. The backoff before each attempt is seconds, so the
// sweep only has to be faster than that to keep restarts prompt.
const launchRetrySweepTick = 2 * time.Second

// daemonShutdownContext separates worker cancellation from signal cleanup.
// Keep stopSignals deferred until restoration and all shutdown stages finish:
// a second SIGTERM must not restore the default process-termination behavior.
func daemonShutdownContext() (ctx context.Context, cancelWorkers, stopSignals context.CancelFunc) {
	signalCtx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	ctx, cancelWorkers = context.WithCancel(signalCtx)
	return ctx, cancelWorkers, stopSignals
}

// Run starts the daemon and blocks until it exits. SIGINT/SIGTERM drive
// graceful shutdown through the HTTP server and background workers.
func Run() error {
	// Validate a Preview's isolated HOME before config loading can discover
	// harnesses, authenticate providers, or write daemon state.
	leakedHome, homeRepaired, err := agentlaunch.RepairForeignHome()
	if err != nil {
		return err
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	// Children inherit os.Environ(); the export settings stay in cfg only.
	config.ScrubTelemetryEnv()
	if cwd, err := os.Getwd(); err == nil {
		cfg.StartupWorkingDirectory = cwd
	}
	if err := stabilizeWorkingDirectory(cfg.DataDir); err != nil {
		return err
	}
	ignoreBrokenPipeSignal()

	log := newLogger()
	// A daemon restarted from a shell carrying another session's sandbox HOME
	// would hand that HOME to every child it spawns: pty hosts and the tmux
	// server inherit os.Environ(), and their panes inherit the server's env
	// (issue #248). Repair the process env before any child can start.
	if homeRepaired {
		log.Warn("daemon environment carried a foreign HOME; reset to the account home",
			"previous", leakedHome, "home", agentlaunch.RealUserHome())
	}
	var browserRuntimeToken string
	if os.Getenv(browserruntime.RuntimeTokenStdinEnv) == "1" {
		browserRuntimeToken, err = browserruntime.ReadRuntimeToken(os.Stdin)
		if err != nil {
			return err
		}
	}
	if browserRuntimeToken == "" {
		browserRuntimeToken, err = browserruntime.NewToken()
		if err != nil {
			return err
		}
	}
	browserAuthority := browsersvc.NewAuthority()
	browserBroker := browserruntime.New(log, browserRuntimeToken)

	// Fail fast only if a daemon is genuinely still serving the recorded port.
	// CheckStale confirms the run-file's PID is alive, but that alone is not
	// proof a predecessor owns the port: the file leaks when the daemon is hard
	// killed without a graceful shutdown (the norm on Windows, where the desktop
	// supervisor can only TerminateProcess it), and Windows reuses the recorded
	// PID for unrelated processes. So a "live" PID is verified against an actual
	// /healthz probe; a run-file left by a crashed/hard-killed/reused-PID
	// predecessor is treated as stale and overwritten when the new server starts.
	if live, err := runfile.CheckStale(cfg.RunFilePath); err != nil {
		return fmt.Errorf("inspect run-file: %w", err)
	} else if live != nil && runFileOwnerServing(&http.Client{Timeout: staleProbeTimeout}, config.LoopbackHost, live) {
		return fmt.Errorf("daemon already running (pid %d, port %d); refusing to start", live.PID, live.Port)
	}

	// Take the data-directory lock before touching SQLite. The run-file check
	// above only proves nobody else owns this port/run file; it says nothing
	// about the data dir, so a second daemon with a different AO_PORT/AO_RUN_FILE
	// but the same AO_DATA_DIR would otherwise open and hot-migrate the database
	// underneath the first daemon, invalidating its prepared statements against
	// the new schema (issue #3716). The lock is scoped to the data dir alone and
	// is held until Run returns; a crashed holder's lock is dropped by the OS, so
	// a successor reclaims it with no stale-lock bookkeeping.
	//
	// A desktop takeover spawns this daemon as soon as the old one's /healthz
	// goes dark, which happens when its shutdown starts. With T = ShutdownTimeout
	// and I = installerShutdownTimeout, capped shutdown takes at most 7T+I+18s:
	//   - the HTTP drain and six stages capped at T each: failure dispatcher,
	//     background workers, agent-switch workers, Codex account-switch workers,
	//     chat StopAll, LAN listener; the harness installer gets I;
	//   - fixed caps: 3s `tailscale serve off`, 5s closed-lid lease release
	//     plus 3s caffeinate exit (keep-awake).
	// Wait 8T+I+18s (382s by default), one stage of margin. Run's uncapped waits
	// (startup reconcile, preview servers, chat side stops, usage, pricing,
	// lifecycle stack) are not covered: a predecessor stuck in one past the
	// wait still makes this daemon exit 75.
	installerShutdownTimeout := max(cfg.ShutdownTimeout, cmp.Or(cfg.InstallerShutdownTimeout, systeminstall.DefaultShutdownTimeout()))
	dataDirLock, err := lockDataDir(context.Background(), cfg.DataDir, dataDirTakeoverWait(cfg.ShutdownTimeout, installerShutdownTimeout), log)
	if err != nil {
		return err
	}
	defer func() { _ = dataDirLock.Release() }()

	// Keep the existing stderr path for launch diagnostics and panic output.
	// The daemon also owns a persistent daily copy of its structured records.
	archive := dailylog.New(filepath.Join(cfg.DataDir, "logs"), time.Now)
	defer func() { _ = archive.Close() }()
	log = slog.New(slog.NewTextHandler(&daemonLogSink{archive: archive}, &slog.HandlerOptions{Level: slog.LevelDebug}))

	// Open the durable store and bring up the CDC substrate: DB triggers capture
	// changes into change_log, the poller tails it, and the broadcaster fans
	// events out to live transports.
	store, err := openStore(cfg, log)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	if n, err := store.RequeueClaimedReports(context.Background()); err != nil {
		return fmt.Errorf("recover report delivery claims: %w", err)
	} else if n > 0 {
		log.Info("report claims requeued after restart", "count", n)
	}

	// Refresh the embedded using-ao skill into the data dir so worker sessions
	// in any project can read the ao CLI catalog from a stable absolute path.
	// Non-fatal: the skill is an enhancement over `ao --help`, not required.
	if err := skillassets.Install(cfg.DataDir); err != nil {
		log.Warn("install using-ao skill", "err", err)
	}
	// Before any session starts: an AppImage remounts under a new path on every
	// launch, so sessions get a link under the data dir that follows it.
	if err := agentlaunch.UseStableExecutable(cfg.DataDir, os.Getenv); err != nil {
		log.Warn("link a stable ao for sessions of this AppImage", "err", err)
	}

	// Product telemetry answers to AO_TELEMETRY_EVENTS alone. The agent-switch
	// consent (policyCoordinator) governs only the local failure pipeline below;
	// wiring it in here turned the "Share error events" switch into a kill
	// switch for every daemon product event.
	telemetrySink := newTelemetrySink(cfg, store, log)
	defer func() { _ = telemetrySink.Close(context.Background()) }()
	telemetrySink.Emit(context.Background(), ports.TelemetryEvent{
		Name:       "ao.daemon.started",
		Source:     "daemon",
		OccurredAt: time.Now().UTC(),
		Level:      ports.TelemetryLevelInfo,
		Payload: map[string]any{
			"port":  cfg.Port,
			"agent": cfg.Agent,
		},
	})

	// signal.NotifyContext cancels ctx on SIGINT/SIGTERM, which drives the
	// graceful shutdown inside Server.Run and stops the background goroutines.
	ctx, stop, stopSignals := daemonShutdownContext()
	defer stopSignals()
	defer stop()

	var agentSvc *agentsvc.Service
	chatDrivers := chatdriverregistry.Build(log, func() {
		if agentSvc == nil {
			return
		}
		agentSvc.InvalidateAgentAuthentication(string(domain.HarnessClaudeCode))
		agentSvc.RecheckAgent(string(domain.HarnessClaudeCode))
	})

	// Daemon-owned preferences. The store's type is field-compatible with the
	// service's, adapted here so neither package imports the other. Offering
	// gates ride along: they are boot-time config, not stored preferences.
	settingsSvc := settingssvc.New(
		settingsStore{store: store},
		chatDrivers,
		settingssvc.OfferingFromConfig(cfg),
		func() time.Time { return time.Now().UTC() },
	)
	// Load the Codex override before any adapter can spawn or probe a process.
	if _, err := settingsSvc.Get(ctx); err != nil {
		return fmt.Errorf("load launcher settings: %w", err)
	}
	codexProxy := settingsSvc.CodexProxyURL
	chatDriver, err := chatDrivers.Driver(domain.HarnessCodex)
	if err != nil {
		return fmt.Errorf("wire Codex chat: %w", err)
	}
	codexChat, ok := chatDriver.(*codexappserver.Driver)
	if !ok {
		return fmt.Errorf("unexpected Codex chat adapter %T", chatDriver)
	}
	codexChat.Proxy = codexProxy

	cdcPipe, err := startCDC(ctx, store, log)
	if err != nil {
		return err
	}

	// Terminal streaming: the selected platform runtime supplies the
	// attach Stream and liveness; the CDC broadcaster feeds the session-state channel. The manager
	// is handed to httpd, which mounts it at /mux. Raw PTY bytes never flow
	// through the CDC change_log -- only session-state events do.
	runtimeAdapter, err := runtimeselect.NewWithBackend(log, cfg.RunFilePath, cfg.RuntimeBackend)
	if err != nil {
		return fmt.Errorf("select terminal runtime: %w", err)
	}
	managedPreview := previewserver.New(log, cfg.DataDir)
	termMgr := terminal.NewManager(runtimeAdapter, cdcPipe.Broadcaster, log)
	defer termMgr.Close()

	// The agent messenger sends validated user input to the session's live
	// runtime pane. Keep this path small until durable inbox semantics are needed.
	// Built before the Lifecycle Manager so the LCM can use it for SCM-driven
	// agent nudges (CI failure, review feedback, merge conflict).
	promptJournal := prompttrace.New(filepath.Join(cfg.DataDir, "prompt-delivery"))
	var promptJournalWarn sync.Once
	recordPrompt := func(event prompttrace.Event) {
		if err := promptJournal.Record(event); err != nil {
			promptJournalWarn.Do(func() { log.Warn("prompt delivery journal unavailable", "error", err) })
		}
	}
	messenger := newSessionMessenger(store, runtimeAdapter, log, recordPrompt)
	lifecycleMessenger := newModeAwareMessenger()
	notificationHub := notify.NewHub()
	notificationBarrier := &sync.Mutex{}
	notifier := notificationsvc.New(notificationsvc.Deps{
		Store: store, Publisher: notificationHub, Barrier: notificationBarrier, Logger: log,
	})
	notificationWriter := notify.New(notify.Deps{Store: store, Publisher: notificationHub, Barrier: notificationBarrier})
	// Resolution transitions that happened while the daemon was down never
	// reached lifecycle, so re-check open notifications against the durable
	// session/PR facts before serving. Best-effort: a failure here only leaves
	// stale rows in the unresolved list, never blocks startup.
	if err := notificationWriter.Reconcile(ctx); err != nil {
		log.Warn("notification resolution reconcile failed", "err", err)
	}

	// Bring up the Lifecycle Manager and the reaper first: it makes the session
	// lifecycle write path live (reducer write -> store -> DB trigger ->
	// change_log -> poller -> broadcaster) and gives startSession the shared LCM.
	// The agent resolver is built before the LCM so lifecycle can consume the
	// adapter-declared active-turn steering capability; startSession reuses it.
	defaultAgent := cfg.Agent
	if defaultAgent == "" {
		defaultAgent = config.DefaultAgent
	}
	agents, err := buildAgentResolver(defaultAgent, log)
	if err != nil {
		stop()
		if cdcErr := cdcPipe.Stop(); cdcErr != nil {
			log.Error("cdc pipeline shutdown", "err", cdcErr)
		}
		return fmt.Errorf("wire agent resolver: %w", err)
	}

	worker, _ := agents.Agent(domain.HarnessCodex)
	codexWorker, ok := worker.(*codexagent.Plugin)
	if !ok {
		stop()
		_ = cdcPipe.Stop()
		return fmt.Errorf("unexpected Codex terminal adapter %T", worker)
	}
	codexWorker.Proxy = codexProxy

	lcStack := startLifecycle(ctx, cfg.DataDir, store, runtimeAdapter, lifecycleMessenger, notificationWriter, telemetrySink, agents, log, lifecycle.WithPromptTrace(recordPrompt))
	go maintainLocalLogs(ctx, archive, promptJournal.Prune, log)

	// Wire the controller-facing session service over the same store + LCM, the
	// selected runtime, routed git/scratch workspaces, the per-session agent
	// resolver (AO_AGENT validated here for compatibility), and the agent
	// messenger, then mount it on the API.
	// One shared outbound client for every SCM provider (observer, PR actions,
	// session claim): the proxy decision reads the user's persisted setting on
	// each dial, so changing it in Settings applies without a daemon restart.
	scmHTTP := newSCMHTTPClient(settingsSvc, log)
	// Name the active SCM proxy layer at boot (#411): during a degraded proxy
	// window the log alone must answer which layer — the persisted setting, the
	// launch environment, or a direct dial — carries the traffic. The layer is
	// re-resolved per dial; runtime changes surface through the
	// SCM_UNAVAILABLE message, which names the current layer.
	log.Info("scm proxy layer resolved",
		"layer", settingssvc.ScmProxyActiveLayer(settingsSvc.ScmProxyURL(ctx)))

	// Chat service. The driver registry is the capability gate: a harness with no
	// registered driver cannot start in chat mode, so an unsupported request fails
	// loudly instead of silently becoming a TUI session.
	var sessMgr sessionLifecycle
	// The chat service and the hook route start before the SCM observer does,
	// so the poll kick is created up front and late-binds the observer in
	// startSCMObserver; PR-changed signals go through it the same way.
	scmKick := &scmPollKick{}
	// Created PRs are claimed by the session service, which starts later, so
	// the chat service holds a late-bound handle to it.
	createdPRs := &createdPRClaimer{}
	chatSvc := chatsvc.New(chatsvc.Options{
		PRChanged:           scmKick.RequestSessionRefresh,
		PRCreated:           createdPRs.ClaimCreatedPRs,
		Store:               store,
		Sessions:            store,
		Renders:             attachmentstore.New(cfg.DataDir),
		DataDir:             cfg.DataDir,
		ReconcileOutputType: lcStack.LCM.ReconcileSessionOutputType,
		HibernationEnabled:  settingsSvc.ChatHibernationEnabled,
		VersionRefresh: func() (time.Duration, bool) {
			return cfg.VersionRefreshIdle, cfg.VersionRefresh && settingsSvc.VersionRefreshEnabled(ctx)
		},
		AppRunID: cfg.AppRunID,
		StopProviderHost: func(ctx context.Context, id domain.SessionID) error {
			return persistenthost.Shutdown(ctx, cfg.DataDir, string(id))
		},
		// Adapts the store's own snapshot type, so the chat service never has to
		// import the storage layer.
		Reader: chatsvc.SnapshotReaderFunc(func(ctx context.Context, conversationID string) (chatsvc.ConversationRows, error) {
			rows, err := store.LoadConversationSnapshot(ctx, conversationID)
			if err != nil {
				return chatsvc.ConversationRows{}, err
			}
			return chatsvc.ConversationRows{
				Conversation:                     rows.Conversation,
				ActiveBranch:                     rows.ActiveBranch,
				EditFloorSequence:                rows.EditFloorSequence,
				NativeForkAvailableAfterSequence: rows.NativeForkAvailableAfterSequence,
				Turns:                            rows.Turns,
				Messages:                         rows.Messages,
				Activities:                       rows.Activities,
				BranchPoints:                     rows.BranchPoints,
				BranchedFromEarlierMessage:       rows.BranchedFromEarlierMessage,
			}, nil
		}),
		PageReader: chatsvc.SnapshotPageReaderFunc(func(ctx context.Context, conversationID string, beforeSequence, limit int64) (chatsvc.ConversationRows, error) {
			rows, err := store.LoadConversationSnapshotPage(ctx, conversationID, beforeSequence, limit)
			if err != nil {
				return chatsvc.ConversationRows{}, err
			}
			return chatsvc.ConversationRows{
				Conversation:                     rows.Conversation,
				ActiveBranch:                     rows.ActiveBranch,
				EditFloorSequence:                rows.EditFloorSequence,
				NativeForkAvailableAfterSequence: rows.NativeForkAvailableAfterSequence,
				Turns:                            rows.Turns,
				Messages:                         rows.Messages,
				Activities:                       rows.Activities,
				BranchPoints:                     rows.BranchPoints,
				BranchedFromEarlierMessage:       rows.BranchedFromEarlierMessage,
				OldestSequence:                   rows.OldestSequence,
				HasMoreBefore:                    rows.HasMoreBefore,
			}, nil
		}),
		Drivers: chatDrivers,
		// The LCM satisfies ActivityRecorder directly: a chat turn is a pure
		// lifecycle reduction, same as a hook signal from a terminal session.
		Activity: lcStack.LCM,
		Log:      log,
		NewID:    uuid.NewString,
		OnAccountChanged: func(sessionID domain.SessionID, generation string, harness domain.AgentHarness) {
			if harness != domain.HarnessCodex || agentSvc == nil || agentSvc.CodexAccountSwitchInProgress() {
				return
			}
			rec, ok, readErr := store.GetSession(ctx, sessionID)
			if readErr == nil && ok && rec.Harness == domain.HarnessCodex && rec.Metadata.ControllerGeneration == generation {
				agentSvc.InvalidateCodexAccountAuthentication()
			}
		},
		OnCodexCapacityChanged: func(sessionID domain.SessionID, generation string, observation ports.CodexCapacityObservation) {
			if agentSvc == nil || agentSvc.CodexAccountSwitchInProgress() {
				return
			}
			rec, ok, readErr := store.GetSession(ctx, sessionID)
			if readErr != nil || !ok || rec.Harness != domain.HarnessCodex || rec.Metadata.ControllerGeneration != generation {
				return
			}
			agentSvc.ObserveActiveCodexAccountCapacity(observation)
		},
		// Sync ChatUI's model choice, including clearing its override, before a
		// later TUI rebuild reads the session metadata.
		OnModelChanged: func(sessionID domain.SessionID, model string) {
			if sessMgr == nil {
				return
			}
			if err := sessMgr.PersistChatModel(ctx, sessionID, model); err != nil {
				log.Warn("persist ChatUI model on session failed; a TUI rebuild may resume with a different model",
					"sessionID", sessionID, "model", model, "error", err)
			}
		},
		OnEffortChanged: func(sessionID domain.SessionID, effort string) {
			if sessMgr == nil {
				return
			}
			if err := sessMgr.PersistChatEffort(ctx, sessionID, effort); err != nil {
				log.Warn("persist ChatUI effort on session failed; session selection may be stale",
					"sessionID", sessionID, "effort", effort, "error", err)
			}
		},
	})
	chatSvc.SetRenderCheck(renderViaDesktop(browserBroker, "__render-check"))
	chatSvc.SetRenderMeasure(renderViaDesktop(browserBroker, "__render-measure"))

	codexModelPlugin := codexagent.New()
	codexModelDriver := codexappserver.New(codexModelPlugin, log)
	codexModelDriver.Proxy = codexProxy
	modelDiscoverer := modelcatalog.Discoverer{
		CodexModels: func(listCtx context.Context, request ports.AgentModelDiscoveryRequest) ([]ports.ChatModel, error) {
			return codexModelDriver.DiscoverModels(listCtx, request.WorkingDir, request.Env)
		},
		// Claude's model IDs are provider-specific — first-party aliases,
		// Bedrock ARNs-in-miniature, Vertex @-versions — so the list has to come
		// from whichever provider is configured. On failure, the service retains
		// the matching persisted catalog instead of inventing model aliases.
		ClaudeModels: func(listCtx context.Context, request ports.AgentModelDiscoveryRequest) ([]ports.AgentModelInfo, error) {
			return claudecodeagent.ProviderModels(listCtx, request.Binary, request.WorkingDir, request.Env)
		},
		ClaudeFingerprint: func(fingerprintCtx context.Context, request ports.AgentModelDiscoveryRequest) string {
			return claudecodeagent.ProviderCatalogFingerprint(fingerprintCtx, request.Binary, request.WorkingDir, request.Env)
		},
	}
	// Build the multi-tracker dispatching to both GitHub and GitLab once,
	// shared between the session service and the intake observer below.
	// Env-configured tokens are validated eagerly here; CLI credential probing
	// (`gh auth token`) stays lazy inside the multi-tracker so boot is not
	// blocked. May be nil (no usable credentials) — the session service's
	// nil-guard and the intake resolver's backoff both tolerate that
	// (issue #2685).
	tracker := newMultiTracker(cfg.GitLab, log, scmHTTP)
	codexPlugin := codexagent.New()
	codexHome, err := codexPlugin.NativeSessionConfigDir(ctx, nil)
	if err != nil {
		stop()
		lcStack.Stop()
		if cdcErr := cdcPipe.Stop(); cdcErr != nil {
			log.Error("cdc pipeline shutdown", "err", cdcErr)
		}
		return fmt.Errorf("resolve device-global Codex home: %w", err)
	}
	codexOperationGate := codexops.NewGate()
	accountFactory := codexappserver.NewAccountFactoryWithResolver(func(resolveCtx context.Context) (string, error) {
		return codexagent.New().ResolveBinary(resolveCtx)
	}, log)
	accountFactory.Proxy = codexProxy
	// All routing, catalog and credential checks share the same machine-bound
	// identity. A failed initialization disables host-scoped settings.
	hostIdentity, identityErr := mobilebridge.EnsureLocalIdentity(cfg.DataDir)
	if identityErr != nil {
		log.Warn("could not establish host identity; /api/v1/identity will report unimplemented", "error", identityErr)
	}
	endpoints := harnessendpoint.ForDataDir(cfg.DataDir, hostIdentity.HostID)
	agentDeps := agentsvc.Deps{
		Endpoints:  endpoints,
		CodexProxy: codexProxy,
		Cache:      store, Discoverer: modelDiscoverer, Projects: store, Sessions: store, Context: ctx, Logger: log,
		ProviderEntries:        providerEntryLookup(store),
		ModelDiscoveryDir:      filepath.Join(cfg.DataDir, "model-discovery"),
		CodexAccountRoot:       filepath.Join(cfg.StateDir, "harnesses", "codex", "accounts"),
		CodexPendingRoot:       filepath.Join(cfg.StateDir, "harnesses", "codex", "pending-accounts"),
		CodexSwitchStagingRoot: filepath.Join(cfg.StateDir, "harnesses", "codex", "switch-staging"),
		CodexGlobalHome:        codexHome,
		CodexAccountSwitches:   store,
		CodexAccounts:          accountFactory,
		CodexOperationGate:     codexOperationGate,
	}
	agentSvc = agentsvc.NewWithDeps(agentDeps)

	persistentHostsReconciled := make(chan struct{})
	reviewerChatsRecovered := make(chan struct{})
	reviewers, err := reviewer.NewResolver()
	if err != nil {
		stop()
		lcStack.Stop()
		if cdcErr := cdcPipe.Stop(); cdcErr != nil {
			log.Error("cdc pipeline shutdown", "err", cdcErr)
		}
		return fmt.Errorf("reviewer resolver: %w", err)
	}

	sessionSvc, reviewSvc, wiredSessMgr, err := startSession(ctx, cfg, hostIdentity.HostID, endpoints, runtimeAdapter, store, lcStack.LCM, lcStack.ArtifactVersions, messenger, telemetrySink, notificationWriter, agents, agentSvc, managedPreview, browserBroker, browserAuthority, chatLauncher{svc: chatSvc, persistentHostReconcileDone: persistentHostsReconciled}, reviewerChatsRecovered, settingsSvc, tracker, codexOperationGate, reviewers, scmHTTP, log)
	if err != nil {
		stop()
		lcStack.Stop()
		if cdcErr := cdcPipe.Stop(); cdcErr != nil {
			log.Error("cdc pipeline shutdown", "err", cdcErr)
		}
		return fmt.Errorf("wire session service: %w", err)
	}
	createdPRs.Bind(sessionSvc)
	sessionSvc.SetSilentTerminalActivity(lcStack.activityPoller.SilentTerminalActivity)
	sessionSvc.SetChatProviderPreserver(chatSvc.PreservesProviderOnRestart)
	sessionSvc.SetBackgroundCIEnabled(func(ctx context.Context) bool {
		snapshot, err := settingsSvc.Get(ctx)
		return err == nil && snapshot.BackgroundCI
	})
	memoryReader := usagesvc.NewMemoryReader(usagesvc.MemoryReaderDeps{
		Store: store, Runtime: runtimeAdapter, Reviewers: store, CacheTTL: 2 * time.Second,
		ChatHostPID: func(id domain.SessionID) (int, bool) {
			return persistenthost.HostPID(cfg.DataDir, string(id))
		},
		SharedChatHostPID: func(id domain.SessionID) (int, bool) { return persistenthost.SharedHostPID(cfg.DataDir, string(id)) },
		// The desktop shell spawns an app-owned daemon, so its parent is
		// the Electron main process and that tree is the rest of AO. Once
		// Electron dies the daemon is reparented to init, whose tree is the
		// whole host, so PID 1 is never a root.
		AppRootPIDs: func() []int {
			roots := []int{os.Getpid()}
			if p := os.Getppid(); p > 1 && os.Getenv("AO_OWNER") == "app" {
				roots = append(roots, p)
			}
			// The tmux server behind AO's sessions detaches and reparents to
			// init, so it is a descendant of neither of the above.
			if pid, ok := runtimeAdapter.ServerPID(context.Background()); ok {
				roots = append(roots, pid)
			}
			return roots
		},
	})
	sessMgr = wiredSessMgr
	agentAccountSvc := newAgentAccounts(cfg, store, codexHome, agentDeps.CodexAccounts, codexProxy, log)
	if wired, ok := sessMgr.(interface {
		SetAgentAccounts(ports.AgentAccountLaunchEnv)
	}); ok {
		wired.SetAgentAccounts(agentAccountSvc)
	}
	if stopper, ok := sessMgr.(interface {
		ExitAgentsOnAccount(context.Context, string) error
	}); ok {
		agentAccountSvc.SetAgentStopper(stopper.ExitAgentsOnAccount)
	}
	sessionSvc.SetComputerLoginCheck(agentAccountSvc.RunsOnComputerLogin)
	if agentSvc != nil {
		agentSvc.SetSavedDefaultSignIn(agentAccountSvc.DefaultSignIn)
		agentSvc.SetSavedDefaultLaunchEnv(agentAccountSvc.DefaultLaunchEnv)
		agentAccountSvc.SetDefaultChanged(func(p domain.AgentAccountProvider) {
			harness := map[domain.AgentAccountProvider]domain.AgentHarness{
				domain.AgentAccountProviderClaude: domain.HarnessClaudeCode,
				domain.AgentAccountProviderCodex:  domain.HarnessCodex,
			}[p]
			if harness != "" {
				agentSvc.InvalidateAgentAuthentication(string(harness))
			}
		})
		agentSvc.WarmModelCatalogs(ctx)
	}
	if runner, ok := sessMgr.(interface {
		RunPromptSuggestionTask(context.Context, domain.SessionID, string, string, string) (string, error)
	}); ok {
		chatSvc.SetPromptSuggestionRunner(func(requestCtx context.Context, id domain.SessionID, turnID, systemPrompt, prompt string) (string, error) {
			taskCtx, cancel := context.WithCancel(requestCtx)
			stopOnShutdown := context.AfterFunc(ctx, cancel)
			defer stopOnShutdown()
			defer cancel()
			return runner.RunPromptSuggestionTask(taskCtx, id, turnID, systemPrompt, prompt)
		})
	}
	if fenced, ok := sessMgr.(interface{ SetPersistentHostReconcileDone(<-chan struct{}) }); ok {
		fenced.SetPersistentHostReconcileDone(persistentHostsReconciled)
	}
	if wake, ok := sessMgr.(interface {
		WakeHibernatedChat(context.Context, domain.SessionID) error
	}); ok {
		chatSvc.SetWakeCallback(func(requestCtx context.Context, id domain.SessionID) error {
			wakeCtx, cancel := context.WithCancel(requestCtx)
			stopOnShutdown := context.AfterFunc(ctx, cancel)
			defer stopOnShutdown()
			defer cancel()
			return wake.WakeHibernatedChat(wakeCtx, id)
		})
	}
	if tunable, ok := sessMgr.(interface {
		SetModelCatalog(interface {
			Models(context.Context, string, string, bool) (ports.AgentModelCatalog, error)
		})
	}); ok {
		tunable.SetModelCatalog(agentSvc)
	}

	// servers isn't clobbered. See preview_wiring.go (issue #4500).
	wireManagedPreviewExit(managedPreview, sessionSvc, log)
	sessMgr.SetTerminalInputGate(termMgr)
	lifecycleMessenger.Bind(sessionLifecycleMessenger{sessMgr})
	lcStack.LCM.SetCompletionTerminator(sessMgr)
	// Lifecycle reactions deliberately do not hold Session Manager's input
	// lease: they reach the agent through sessMgr.Send, which leases its own
	// pane writes. Holding it here deadlocked every reaction to a hibernated
	// Chat session, because waking it waits for admitted input to drain.
	lcStack.LCM.SetSessionOperationGate(sessMgr)
	termMgr.SetSessionInputLease(sessMgr)
	// The claim gate follows github.com repository renames and transfers of
	// the project's trusted origin and canonical repos through this resolver.
	githubRepos := newGitHubRepoResolver(log, scmHTTP)
	if githubRepos != nil {
		sessionSvc.SetGitHubRepositoryResolver(githubRepos)
	}
	projectSvc := projectsvc.NewWithDeps(projectsvc.Deps{Store: store, Sessions: sessionSvc, DefaultHarness: domain.AgentHarness(cfg.Agent), Telemetry: telemetrySink, Logger: log})
	reportSessions, ok := sessMgr.(reportSemanticSession)
	if !ok {
		return errors.New("wire report delivery: session manager lacks semantic send support")
	}
	var reportCoordinator *reportsvc.Coordinator
	batchIntakeSvc := startBatchIntake(ctx, store, sessionSvc, hostIdentity.HostID, cfg.HostRole, log)
	defer bindBatchDependencyWake(cdcPipe.Broadcaster, batchIntakeSvc.Kick)()
	go watchWorkerWaits(ctx, store, notificationWriter, sessionSvc, batchIntakeSvc, log)
	reportSvc := reportsvc.New(reportsvc.Deps{Store: store, Artifacts: chatSvc, OnCreated: func(rec domain.ReportRecord) {
		if reportCoordinator != nil {
			reportCoordinator.Wake()
		}
		if rec.State == domain.ReportDone {
			batchIntakeSvc.Kick()
		}
	}})
	reportCoordinator = reportsvc.NewCoordinator(reportsvc.CoordinatorDeps{
		Progress:  reportSvc.CheckProgress,
		Store:     store,
		Delivery:  reportSemanticDelivery{chat: chatSvc, sessions: reportSessions, store: store},
		Log:       log,
		ExpiryAge: reportExpiryAgeFromEnv(os.Getenv),
	})
	chatSvc.SetReportCoordinator(reportCoordinator)
	// PR merge notices (fork issue #243): lifecycle one-shot project facts ride
	// the same semantic path as report batches, addressed by the same
	// active-orchestrator rule. Late-bound here because the sender needs the
	// coordinator that was just constructed. Opt-in: the notice is unwired
	// unless AO_ENABLE_PR_MERGE_NOTICES=1 — the bell row records merges
	// either way, only the orchestrator-conversation notice is gated.
	if prMergeNoticesEnabled(os.Getenv) {
		log.Info("PR merge notices enabled", "env", prMergeNoticesEnabledEnv)
		lcStack.LCM.SetOrchestratorNotifier(orchestratorNoticeSender{reports: reportCoordinator, sessions: reportSessions})
	}
	reportDeliveryDone := reportCoordinator.Start(ctx)
	defer func() {
		stop()
		<-reportDeliveryDone
	}()
	// Stuck-delivery visibility (fork issue #211): edge-triggered bell events
	// from the deliveries ledger, same facts `ao doctor`'s Deliveries section
	// reads. A failure never touches delivery itself — the sweep is read-only
	// over the ledger and best effort over notifications.
	stuckWatcher := reportsvc.NewStuckDeliveryWatcher(reportsvc.StuckDeliveryWatcherDeps{
		Store: store, Notifier: notificationWriter, Log: log,
	})
	stuckWatcherDone := stuckWatcher.Start(ctx)
	defer func() { <-stuckWatcherDone }()
	lcStack.trackerDone = startTrackerIntake(ctx, cfg, store, sessionSvc, tracker, log)

	// The agent catalog is the preflight dependency of ao spawn. A failure here
	// must not be swallowed into a WARN nothing else reads: mark the daemon
	// degraded so /readyz stops reporting ready until the catalog recovers.
	readiness := httpd.NewReadiness()
	go func() {
		if _, err := agentSvc.Refresh(ctx); err != nil {
			log.Warn("initial agent catalog refresh failed", "err", err)
			readiness.SetDegraded("agent catalog refresh failed: " + err.Error())
		}
	}()
	hostCommands := systemexec.New(cfg.DataDir)
	systemChecks := systemcheck.NewWithRuntimeBackend(agentSvc, hostCommands, hostCommands, cfg.RuntimeBackend)
	privateNPMPrefixes := map[systeminstall.Target]string{}
	if prefix, err := opencode.V2NPMPrefix(); err == nil {
		privateNPMPrefixes[systeminstall.TargetOpencodeV2] = prefix
	}
	privateInstallerHomes := map[systeminstall.Target]string{}
	if home, err := opencode.V2InstallerHome(); err == nil {
		privateInstallerHomes[systeminstall.TargetOpencodeV2] = home
	}
	systemInstall := systeminstall.NewWithDeps(hostCommands, hostCommands, systeminstall.Deps{
		JobStore:                  store,
		Verifier:                  systeminstall.NewVerifier(agents, hostCommands),
		Sessions:                  store,
		Reviewers:                 store,
		DisableUpdateChecks:       !cfg.HarnessUpdateChecks,
		DisableUpdateWhileRunning: !cfg.UpdateWhileRunning,
		UpdateWhenIdle:            cfg.UpdateWhenIdle,
		ManagedRoot:               managedHarnessRoot(cfg),
		Releases:                  store,
		PrivateNPMPrefixes:        privateNPMPrefixes,
		PrivateInstallerHomes:     privateInstallerHomes,
	})
	if err := systemInstall.Recover(ctx); err != nil {
		stop()
		lcStack.Stop()
		if cdcErr := cdcPipe.Stop(); cdcErr != nil {
			log.Error("cdc pipeline shutdown", "err", cdcErr)
		}
		return fmt.Errorf("recover harness install jobs: %w", err)
	}
	sessMgr.SetHarnessUseGate(systemInstall)
	systemInstall.SetHarnessUpdateObserver(sessMgr)
	systemInstall.SetIdleUpdateCoordinator(sessMgr)
	// Harness resolvers prefer AO's managed launchers once an update created them.
	binaryutil.SetManagedBinDir(systemInstall.ManagedBinDir())
	binaryCaches := []harnessBinaryCache{
		resolverBinaryCache{agents: agents},
		chatDrivers,
		reviewers,
		pluginBinaryCache{harness: domain.HarnessCodex, plugin: codexModelPlugin},
	}
	systemInstall.SetBinaryInvalidator(func(target systeminstall.Target) {
		if harness, ok := installedAgentHarness(target); ok {
			invalidateHarnessBinary(agentSvc, harness, binaryCaches...)
		}
	})
	systemInstall.SetTelemetry(telemetrySink)
	sessMgr.SetVersionTelemetry(telemetrySink)
	sessMgr.SetRestoreTelemetry(telemetrySink)
	sessMgr.SetVersionRefreshPolicy(func() sessionmanager.VersionRefreshPolicy {
		return versionRefreshPolicy(ctx, cfg, settingsSvc)
	})
	chatSvc.SetVersionSwitchObserver(sessMgr.ObserveChatVersionSwitch)
	systemInstall.SetOnSucceeded(func(target systeminstall.Target) {
		harness, ok := installedAgentHarness(target)
		if !ok {
			return
		}
		invalidateHarnessBinary(agentSvc, harness, binaryCaches...)
		agentSvc.RecheckAgent(harness)
	})

	// Connect Mobile: the bridge service needs the LAN listener, but the LAN
	// listener needs the built router's handler, which only exists once srv is
	// constructed — and srv's router mounts the mobile controller, which needs
	// the bridge service. Break the cycle with late binding: build bs with LAN
	// left nil, hand its controller into NewWithDeps, then once srv exists,
	// build the LAN listener over srv.Handler() and assign it onto bs.LAN.
	bs := &controllers.BridgeService{
		ConfigPath:  mobilebridge.Path(cfg.DataDir),
		DefaultPort: mobilebridge.DefaultPort,
	}
	// HostID is assigned below, once the identity file has been read.
	mc := &controllers.MobileController{Bridge: bs}
	browserService := browsersvc.New(sessionSvc, browserBroker, browserAuthority)

	// User-scope agent config: the lowest-precedence scope above projects. Backed
	// by the singleton user_config row; has no effect on workers until the merge
	// layer (#2999) wires it into effectiveAgentConfig.
	userConfigSvc := userconfigsvc.New(store)

	// Standalone shell terminals: user-opened shells with no agent session
	// behind them. They reuse the same runtime adapter (and therefore the same
	// terminal mux) as session panes, but keep their own ids, storage, and
	// lifetime — see internal/service/shellterm.
	shellTermSvc := startShellTerminals(ctx, cfg, runtimeAdapter, store, projectSvc, sessionSvc, log)
	systemChecks.SetGitHubAuthTerminalOpener(shellTermSvc)
	agentAuthSvc := agentauth.NewWithAgentResolver(hostCommands, agentSvc, shellTermSvc, cfg.DataDir)
	agentAuthSvc.CodexProxy = codexProxy
	agentAuthSvc.Endpoints = endpoints
	agentSvc.SetCodexAccountLoginTerminalOpener(shellTermSvc)
	agentAccountSvc.SetTerminals(shellTermSvc)
	// Late-bound so Kill/Cleanup close a session's scoped shells before its
	// worktree is torn down (shellTermSvc cannot exist before sessMgr does; see
	// SetShellTerminalCloser).
	sessMgr.SetShellTerminalCloser(shellTermSvc)
	var (
		usageCollector *usagesvc.Collector
		usagePipeline  *usagepipeline.Pipeline
		usagePricing   *usagePricingRuntime
	)
	if pricingRuntime, pricingErr := newUsagePricingRuntime(usagePricingRuntimeConfig{
		DataDir: cfg.DataDir,
		Store:   store,
		Logger:  log,
	}); pricingErr != nil {
		log.Warn("usage pricing disabled", "err", pricingErr)
	} else {
		usagePricing = pricingRuntime
		if pricingErr := pricingRuntime.Start(ctx); pricingErr != nil {
			log.Warn("usage pricing startup failed; continuing without catalog enrichment", "err", pricingErr)
		}
		defer func() {
			stop()
			usagePricing.Wait()
		}()
	}
	if roots, rootsErr := usagesvc.DefaultSourceRoots(ctx); rootsErr != nil {
		log.Warn("usage collection disabled", "err", rootsErr)
	} else {
		usageCollector = usagesvc.NewCollector(store, roots, func(reconcile bool) {
			if usagePipeline == nil {
				return
			}
			if reconcile {
				usagePipeline.NotifySourcesChanged()
			} else {
				usagePipeline.NotifyInventoryChanged()
			}
		})
		if usagePricing != nil {
			usageCollector.OnRouteResolved(usagePricing.RepairLegacyAttribution)
		}
		ingestorConfig := usagepipeline.IngestorConfig{}
		if usagePricing != nil {
			ingestorConfig.Pricing = usagePricing.Manager()
			ingestorConfig.OnPricingError = func(err error) {
				log.Warn("usage event pricing failed", "err", err)
			}
			ingestorConfig.RequestAttributionRepair = usagePricing.RepairLegacyAttribution
		}
		ingestor := usagepipeline.NewIngestor(store, ingestorConfig)
		usagePipeline = usagepipeline.NewPipeline(store, ingestor, usagePipelineWatchRoots(roots), usagepipeline.CoordinatorConfig{
			Logger:     log,
			Initialize: usageCollector.BackfillActive,
			Reconcile: func(reconcileCtx context.Context) error {
				return usageCollector.ReconcileSources(reconcileCtx, 0)
			},
			ReconcilePath: usageCollector.ReconcilePath,
		})
		// Safety-net reconcile tick. The pipeline is event-driven otherwise:
		// a silently lost fsnotify watch or a resume transcript that arrived
		// without a hook would otherwise never be re-checked. NotifySourcesChanged
		// fans into the coordinator's refresh, which reconciles sources (registering
		// continuation transcripts) and rebuilds the watch set. Survives
		// coordinator restarts because the pipeline forwards to the live instance.
		go func() {
			ticker := time.NewTicker(usageReconcileTick)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					usagePipeline.NotifySourcesChanged()
				}
			}
		}()
		lcStack.LCM.SetUsageFinalizer(usageCollector)
	}
	startReviewBot(ctx, reviewSvc, store, wiredSessMgr, lcStack.LCM, log)
	mergeHooks := prsvc.StartOrdinaryMerge(ctx, store, operatorMergeGrant(), func() (*scmgithub.Provider, error) {
		return newGitHubSCMProvider(log, scmHTTP)
	}, log)
	defer mergeHooks.Stop()
	if mergeHooks.Observe != nil {
		unsubscribe := cdcPipe.Broadcaster.Subscribe(mergeHooks.Observe)
		defer unsubscribe()
	}
	lcStack.scmDone = startSCMObserver(ctx, store, lcStack.LCM, cfg.GitLab, log, scmHTTP, scmKick, sessionSvc, mergeHooks.PRCommitted)
	var prActions prsvc.ActionManager
	prReader := newMultiSCMProvider(cfg.GitLab, log, scmHTTP)
	prMerger := newMultiSCMMerger(cfg.GitLab, log, scmHTTP)
	if prReader != nil && prMerger != nil {
		prActions = prsvc.NewActionService(prsvc.ActionDeps{
			ReadyMarker:    prReader,
			RefreshSession: scmKick.RequestSessionRefresh,

			Store:        store,
			Merger:       prMerger,
			Reader:       prReader,
			Resolver:     prReader,
			Writer:       store,
			MergeWriter:  store,
			ThreadWriter: store,
			BaseChanger:  prReader,
			RepoReader:   prReader,
			BaseLister:   prReader,
			Lifecycle:    lcStack.LCM,
			Logger:       log,
		})
	} else {
		log.Warn("pr action service disabled: no usable SCM provider")
	}

	// Codex switch recovery is best effort and never blocks unrelated daemon
	// startup. Its own credential gate still protects any local mutation.
	if reconcileErr := agentSvc.ReconcileCodexAccountSwitches(ctx); reconcileErr != nil {
		log.Warn("Codex account switch recovery deferred", "err", reconcileErr)
	}

	// Durable agent-switch and interface-transition recovery is the startup
	// safety boundary. The in-memory input fence disappeared with the previous
	// daemon; every active saga must be closed or explicitly quarantined before
	// binding a usable API, without accidentally reopening input. Runtime/worktree
	// restoration follows in the background after the listener is live.
	if reconcileErr := sessMgr.ReconcileStartupSafety(ctx); reconcileErr != nil {
		stop()
		managedPreview.Close()
		lcStack.Stop()
		if cdcErr := cdcPipe.Stop(); cdcErr != nil {
			log.Error("cdc pipeline shutdown", "err", cdcErr)
		}
		return fmt.Errorf("reconcile sessions on boot: %w", reconcileErr)
	}
	// Ownerless conpty panes (the crash windows of #5948) have no one left to
	// tear them down. Sweep before the listener accepts traffic so no fresh
	// pane can appear mid-sweep, and before ReconcileBackground's adopt pass.
	if reconcileErr := sessMgr.ReconcileOrphanedPtyHosts(ctx); reconcileErr != nil {
		log.Warn("orphaned pty-host sweep deferred", "err", reconcileErr)
	}
	agentSvc.WarmCodexAccounts()
	automationSvc, automationDone := startAutomations(ctx, store, sessionSvc, log)
	lcStack.automationDone = automationDone
	autoReview := autoreview.New(store, reviewSvc, autoreview.Config{Logger: log})
	lcStack.autoReviewDone = autoReview.Start(ctx)
	unsubscribeReviewWake := cdcPipe.Broadcaster.Subscribe(autoReview.ObservePR)
	defer unsubscribeReviewWake()
	// Push-driven auto-review: a worker push observed locally (its
	// remote-tracking ref landed on the pushed tip) wakes the SCM observer for
	// fresh provider facts and nudges the auto-review coordinator, which
	// triggers against the pushed head without waiting for the observer's poll
	// cycle. The sweep stays the fallback for pushes from outside this daemon.
	pushDetector := pushwatch.New(store, func(ctx context.Context, id domain.SessionID, branch, sha string) {
		scmKick.request()
		autoReview.Nudge(id, branch, sha)
	}, log)
	// Push-device registry: persisted phones that receive OS push notifications.
	// A load failure must not block boot — degrade to no push rather than refusing
	// to start the daemon. pushRegistry (interface) is assigned only when load
	// succeeds so a failure leaves a true nil interface (not a non-nil interface
	// wrapping a nil pointer), which the controller's nil guard relies on to
	// return 501. pushDevices keeps the concrete registry for the dispatcher.
	// deviceRoster (interface) mirrors the same nil-guard as pushRegistry: it is
	// assigned only when load succeeds, so a failed load leaves a true nil
	// interface rather than a non-nil interface wrapping a nil *DeviceRegistry
	// (which would panic on first method call). The roster controller answers
	// 503 DEVICE_REGISTRY_UNAVAILABLE in that state instead of crashing or
	// silently no-oping.
	var (
		pushRegistry controllers.PushRegistry
		pushDevices  *mobilebridge.DeviceRegistry
		deviceRoster controllers.DeviceRoster
	)
	if reg, regErr := mobilebridge.LoadRegistry(mobilebridge.PushDevicesPath(cfg.DataDir)); regErr != nil {
		log.Warn("load push device registry failed; push notifications disabled", "err", regErr)
	} else {
		pushRegistry = reg
		pushDevices = reg
		deviceRoster = reg
	}

	// One presence tracker instance shared by APIDeps.Presence (the
	// heartbeat middleware that touches it) and APIDeps.DeviceLive (the roster
	// controller that reads it) — must be the same instance or every device
	// would silently report offline.
	presenceTracker := presence.NewTracker()

	// Managed remote-access connector. Reap first: a daemon that died without
	// stopping its connector leaves a public tunnel to this machine running
	// with nobody watching it.
	tunnelPID := mobilebridge.TunnelPIDPath(cfg.DataDir)
	if reapErr := mobilebridge.ReapStaleTunnel(tunnelPID, mobilebridge.IsLiveCloudflared, mobilebridge.KillProcess); reapErr != nil {
		log.Warn("could not reap a stale mobile tunnel", "error", reapErr)
	}
	// Looked up again whenever the bridge is enabled, so a cloudflared the user
	// installs from Connect Mobile is picked up without restarting AO.
	bs.ResolveTunnel = func() controllers.TunnelController {
		res := mobilebridge.ResolveCloudflared(mobilebridge.LocalCloudflaredLookup(cfg.DataDir))
		if res.NeedsInstall {
			return nil
		}
		log.Info("mobile remote access available", "cloudflared", res.Path, "source", res.Source)
		return mobilebridge.NewManagedTunnel(mobilebridge.ManagedTunnelDeps{
			Binary: res.Path, PIDPath: tunnelPID, Log: log,
		})
	}
	// A system cloudflared is version-checked by running it (30-120ms, up to a
	// 5s timeout), so resolve off the boot path. Status reads and anything that
	// needs a connector, such as restoring an enabled bridge, wait for this
	// lookup rather than racing it.
	bs.ResolveTunnelInBackground(func() controllers.TunnelController {
		res := mobilebridge.ResolveCloudflared(mobilebridge.LocalCloudflaredLookup(cfg.DataDir))
		if res.NeedsInstall {
			// Not fatal: the LAN and Tailscale endpoints still work, and Connect
			// Mobile behaves exactly as it did before remote access existed.
			log.Info("mobile remote access unavailable; cloudflared not installed",
				"rejectedSystemPath", res.SystemPath)
			return nil
		}
		log.Info("mobile remote access available", "cloudflared", res.Path, "source", res.Source)
		return mobilebridge.NewManagedTunnel(mobilebridge.ManagedTunnelDeps{
			Binary: res.Path, PIDPath: tunnelPID, Log: log,
		})
	})

	// Stable, machine-bound host identity, served by the unauthenticated
	// GET /api/v1/identity probe. Loaded above so spawn routing can check it
	// from the first request.
	bs.HostID = hostIdentity.HostID
	// Pushes include the authoritative host identity so a phone can reject
	// same-numbered sessions on another machine. No identity means no push.
	if pushDevices != nil && hostIdentity.HostID != "" {
		dispatcher := push.NewDispatcher(notificationHub, pushDevices, push.NewExpoClient(os.Getenv("EXPO_ACCESS_TOKEN")), hostIdentity.HostID, log)
		go dispatcher.Run(ctx)
	}
	if mobilebridge.KeepAwakeSupported() {
		ka := mobilebridge.NewKeepAwake(os.Getpid())
		ka.SetLidController(mobilebridge.NewLidAwake(os.Getpid(), os.Getenv("AO_WAKE_HELPER"), cfg.DataDir))
		bs.KeepAwake = ka
	}
	awakeHost := awakesvc.NewHost(os.Getpid(), os.Getenv("AO_WAKE_HELPER"), cfg.DataDir)
	awakeSvc, stopAwake := startAwake(ctx, store, awakeHost, awakesvc.BindingFuncs{
		Session: func(ctx context.Context, id string) (bool, error) {
			row, found, err := store.GetSession(ctx, domain.SessionID(id))
			return found && !row.IsTerminated, err
		},
		Agent:       store.HasAwakeAgentActivity,
		Interrupted: chatSvc.InterruptedAwakeAgents,
		Reconnect:   sessMgr.ReconnectAwakeAgent,
		App:         awakeHost.AppAlive,
	}, log)
	defer stopAwake()
	// Process footprint: a stateless scanner over the live process table. The
	// live-session set comes straight from the DB with the same
	// IsTerminated == false predicate the session manager's reconcile pass
	// uses, so a session adopted after a daemon restart classifies as owned —
	// never an orphan the status bar may offer to kill.
	processInventory := procinventory.New(procinventory.Deps{
		DaemonPID: os.Getpid(),
		LiveSessions: func(ctx context.Context) (map[domain.SessionID]domain.SessionRecord, error) {
			rows, err := store.ListAllSessions(ctx)
			if err != nil {
				return nil, err
			}
			live := make(map[domain.SessionID]domain.SessionRecord, len(rows))
			for _, row := range rows {
				if !row.IsTerminated {
					live[row.ID] = row
				}
			}
			return live, nil
		},
		TmuxSocketName: os.Getenv("AO_TMUX_SOCKET_NAME"),
		Unregister:     ptyregistry.Unregister,
		Log:            log,
	})

	// Terminal hooks pass the hook process gate: a Claude process other than
	// the session's own must not replace its activity or transcript. The gate
	// and the lifecycle reducer run off the hook's request: a bulk writer
	// holding the single SQLite writer must not head-of-line block every
	// session's activity hook (and with it the agent process) behind the
	// global lifecycle lock for the length of the stall.
	hookActivity := controllers.NewActivityIngest(
		hookprocess.New(lcStack.LCM, store, runtimeAdapter, nil, log), log)
	go hookActivity.Run(ctx)
	qaMode := qasvc.ProjectModeResolver{Projects: store}
	qaSvc := qasvc.New(store, qasvc.WithMode(qaMode),
		qasvc.WithLauncher(qasvc.SessionLauncher{Sessions: sessionSvc, Store: store}),
		qasvc.WithSHAChecker(qasvc.WorkspaceSHAChecker{Commits: sessionSvc}), qasvc.WithCommittedResultWake(mergeHooks.QA))
	qaCoordinator := qasvc.NewCoordinator(store, qaMode, qaSvc, log)
	unsubscribeQA := cdcPipe.Broadcaster.Subscribe(qaCoordinator.Observe)
	defer unsubscribeQA()
	qaCoordinator.Start(ctx)
	srv, err := httpd.NewWithDeps(cfg, log, termMgr, httpd.APIDeps{
		ActiveWorkers:      wiredSessMgr.ActiveWorkerIDs,
		Awake:              awakeSvc,
		Projects:           projectSvc,
		ArtifactVersions:   lcStack.ArtifactVersions,
		HostID:             hostIdentity.HostID,
		Endpoints:          bs,
		UserConfig:         userConfigSvc,
		Agents:             agentSvc,
		CodexAccounts:      agentSvc,
		AgentAccounts:      agentAccountSvc,
		SystemChecks:       systemChecks,
		Processes:          processInventory,
		Orphans:            wiredSessMgr,
		Installer:          systemInstall,
		Sessions:           sessionSvc,
		OpenManualClaude:   wiredSessMgr.OpenManualClaude,
		OpenRemoteInput:    wiredSessMgr.OpenRemoteInput,
		PushWatch:          pushDetector,
		Automations:        automationSvc,
		BatchIntake:        batchIntakeSvc,
		DesktopWorkspaces:  sessionSvc,
		PRs:                prActions,
		Reviews:            reviewSvc,
		QA:                 qaSvc,
		Notifications:      notifier,
		Reports:            reportSvc,
		NotificationStream: notificationHub,
		Push:               pushRegistry,
		Presence:           presenceTracker,
		ClientTimeZone:     clienttz.NewRecorder(ctx, cfg.DataDir),
		DeviceRoster:       deviceRoster,
		DeviceLive:         presenceTracker,
		Import:             importsvc.New(importsvc.Deps{Store: store}),
		Directories:        fsbrowsersvc.New(),
		ShellTerminals:     shellTermSvc,
		Cues:               cuesvc.New(cuesvc.Deps{Store: store, Sessions: sessionSvc, Terminals: shellTermSvc}),
		AgentAuth:          agentAuthSvc,
		GitHub:             newGitHubStatusService(githubpat.New(cfg.DataDir), prReader),
		Conversations:      sessionConversationService{Service: chatSvc, sessions: sessMgr},
		Settings:           settingsSvc,
		ScmProxy:           settingsSvc,
		Gateway:            newGatewayService(projectSvc),
		CDC:                store,
		Events:             cdcPipe.Broadcaster,
		Activity:           hookActivity,
		PRRefresh:          scmKick,
		CreatedPRs:         createdPRs,
		UsageHooks:         usageCollector,
		UsageHookMetrics:   usageCollector.HookMetricsSnapshot,
		SessionMemory:      memoryReader,
		SessionSteps:       lcStack.LCM,
		Telemetry:          telemetrySink,
		Mobile:             mc,
		DevImport: devimportsvc.New(devimportsvc.Deps{
			Store:         store,
			TargetDataDir: cfg.DataDir,
			OpenSource: func(ctx context.Context, dataDir string) (devimportsvc.SourceStore, error) {
				return sqlite.OpenReadOnly(ctx, dataDir)
			},
		}),
		Browser:                  browserService,
		PreviewServer:            managedPreview,
		SessionCapabilities:      browserAuthority,
		ShellPreviewCapabilities: shellTermSvc,
		Readiness:                readiness,
	})
	if err != nil {
		stop()
		lcStack.Stop()
		if cdcErr := cdcPipe.Stop(); cdcErr != nil {
			log.Error("cdc pipeline shutdown", "err", cdcErr)
		}
		return err
	}
	previewDone := preview.NewPoller(store, sessionSvc, "http://"+srv.Addr().String(), preview.PollerConfig{Logger: log}).Start(ctx)
	_ = os.Unsetenv(browserruntime.RuntimeAddressEnv)
	if ln, addr, err := browserruntime.Listen(cfg.RunFilePath); err != nil {
		log.Warn("browser runtime: listener unavailable; agent browser control disabled", "err", err)
	} else {
		if err := os.Setenv(browserruntime.RuntimeAddressEnv, addr); err != nil {
			_ = ln.Close()
			return fmt.Errorf("publish browser runtime address: %w", err)
		}
		log.Info("browser runtime: listening", "addr", addr)
		go func() {
			if err := browserBroker.Serve(ctx, ln); err != nil {
				log.Warn("browser runtime: serve stopped with error", "err", err)
			}
		}()
	}
	var usageDone <-chan struct{}

	// Late-bind: the LAN listener shares the exact loopback router instance so
	// the LAN surface and loopback surface never drift apart.
	lan := httpd.NewMobileLAN(srv.Handler(), hostIdentity.HostID, mobilebridge.DefaultPort, log, telemetrySink)
	bs.LAN = lan

	// Restore Connect Mobile across a daemon restart: if the bridge was left
	// enabled, re-arm the listener on its last port with the same password
	// hash so an already-paired phone keeps working with no new password, and
	// (via bs.RestoreOnBoot) re-apply the secure-pairing proxy against the
	// port Start actually bound. Routed through bs, not lan directly, so the
	// proxy never gets pinned to a dead port after an ephemeral fallback.
	// Best-effort: never blocks boot.
	if err := restoreMobileOnBoot(mobilebridge.Path(cfg.DataDir), bs); err != nil {
		log.Warn("restore mobile bridge on boot failed", "err", err)
	}
	go runRemoteHostAddressPublisher(ctx, bs, cfg.CloudControlPlaneURL, log)

	if usagePipeline != nil {
		usageDone = usagePipeline.Start(ctx)
	}
	// ponytail: 5s tolerates a brief frontend restart; tune if dev hot-reload trips it.
	const supervisorGrace = 5 * time.Second

	if ln, addr, err := supervisor.Listen(cfg.RunFilePath); err != nil {
		// Non-fatal: without the link the daemon still works (e.g. headless "ao start"),
		// it just will not auto-stop when a frontend dies. Do not block startup on it.
		log.Warn("supervisor: listener unavailable; frontend-death auto-stop disabled", "err", err)
	} else {
		log.Info("supervisor: listening", "addr", addr)
		sup := supervisor.New(supervisorGrace, srv.RequestShutdown, log)
		go func() {
			if err := sup.Serve(ctx, ln); err != nil {
				log.Warn("supervisor: serve stopped with error", "err", err)
			}
		}()
	}

	var startupReconcileDone <-chan struct{}
	runErr := srv.RunWithReady(ctx, func() {
		// Agent-readiness warming is advisory and idempotent, and request paths
		// lazily Ensure on demand. Kick it here, after the listener is live, so its
		// bounded subprocess probes no longer contend with the synchronous
		// migration and fencing reconcile that gate the port bind.
		readinessDone := agentSvc.WarmReadiness()
		if cfg.HarnessUpdateChecks {
			go watchInstalledHarnessUpdates(ctx, readinessDone, cfg.HarnessUpdateInterval, agentSvc.EnsureInstallationReadiness, func(ctx context.Context, target systeminstall.Target, refresh bool) (systeminstall.UpdateAdvisory, error) {
				return systemInstall.UpdateAdvisory(ctx, target, refresh)
			}, log)
		}
		done := make(chan struct{})
		startupReconcileDone = done
		go func() {
			defer close(done)
			defer lcStack.StartReaperLoop()
			mergeRecoveryReady := true
			if reconcileErr := reconcilePersistentChatHosts(ctx, cfg.DataDir, store, cfg.AppRunID); reconcileErr != nil {
				mergeRecoveryReady = false
				log.Error("persistent chat host reconciliation on boot failed", "err", reconcileErr)
			}
			close(persistentHostsReconciled)
			// Reviewer-owned Chat controllers wait for persistent host reconciliation.
			// Recover them only after the listener is ready and the gate is closed, or
			// startup can deadlock before the daemon binds its port.
			if reconcileErr := reviewSvc.RecoverChatReviewers(ctx); reconcileErr != nil {
				mergeRecoveryReady = false
				log.Warn("reviewer chat recovery deferred", "err", reconcileErr)
			}
			close(reviewerChatsRecovered)
			// Runs orphaned by the previous daemon's death cannot wait for a
			// per-session List: convert the ones whose carrier provably died
			// before any restore can re-point a review row at a fresh pane.
			if sweepErr := reviewSvc.SweepDaemonRestartOrphans(ctx); sweepErr != nil {
				mergeRecoveryReady = false
				log.Warn("review orphan sweep incomplete", "err", sweepErr)
			}
			// Fork issue #407: publications whose outcome the previous daemon
			// lost (a timed-out review POST) reconcile against the provider and
			// retry within a persisted budget — never a blind repost, so a
			// restart cannot duplicate a review.
			if recoverErr := reviewSvc.RecoverUncertainPublications(ctx); recoverErr != nil {
				mergeRecoveryReady = false
				log.Warn("review publication recovery incomplete", "err", recoverErr)
			}
			// Fork issue #539: verdicts the previous daemon left undelivered
			// (the submit-time nudge is one shot) reach their worker here, and
			// the retry pass keeps trying while the verdict is still owed.
			if deliverErr := reviewSvc.RedeliverUndeliveredReviewRuns(ctx); deliverErr != nil {
				mergeRecoveryReady = false
				log.Warn("review verdict redelivery incomplete", "err", deliverErr)
			}
			if reconcileErr := sessMgr.ReconcileBackground(ctx); reconcileErr != nil {
				mergeRecoveryReady = false
				log.Error("background session reconciliation on boot failed", "err", reconcileErr)
			}
			if reconcileErr := lcStack.ReconcileRuntime(ctx); reconcileErr != nil {
				mergeRecoveryReady = false
				log.Error("background agent-process reconciliation on boot failed", "err", reconcileErr)
			}
			// Listener is live and ordinary recovery has finished successfully.
			// A disabled actor has no readiness callback. Do not arm after
			// uncertain startup recovery, and never retry activation by timer.
			if mergeRecoveryReady && mergeHooks.Ready != nil && ctx.Err() == nil {
				mergeHooks.Ready()
			}
		}()
		go func() {
			// The session operation gate skips reconciliation in progress, so
			// a slow provider reconnect must not stall hibernation of others.
			ticker := time.NewTicker(chatHibernateSweepTick)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if !settingsSvc.ChatHibernationEnabled() {
						continue
					}
					if err := sessMgr.HibernateIdleChats(ctx); err != nil && ctx.Err() == nil {
						log.Warn("idle Chat hibernation failed", "err", err)
					}
				}
			}
		}()
		go func() {
			// The launch-retry sweep restarts sessions whose start failed on a
			// transient provider error or whose agent exited on its own, with a
			// visible attempt counter, so a flap never reads as a dead session
			// (#439). Cheap by construction: the query returns only candidates.
			ticker := time.NewTicker(launchRetrySweepTick)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if err := sessMgr.AutoRestartLaunches(ctx); err != nil && ctx.Err() == nil {
						log.Warn("launch retry sweep failed", "err", err)
					}
				}
			}
		}()
		go func() {
			// The exited-workload reconcile heals sessions a misread liveness
			// observation parked behind the exited gate while the agent is
			// provably alive (#445). Cheap by construction: only exited rows
			// are probed, and there are few of those.
			ticker := time.NewTicker(exitedReconcileTick)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if err := sessMgr.ReconcileExitedWorkloads(ctx); err != nil && ctx.Err() == nil {
						log.Warn("exited workload reconcile failed", "err", err)
					}
				}
			}
		}()
		go func() {
			// A reviewer pane that outlives its stopped turn (a quota stop) must
			// not hold its pass open until someone opens the session: the pass
			// converges on the tick instead (#501, #502).
			ticker := time.NewTicker(stalledReviewRunTick)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if err := reviewSvc.ReconcileStalledReviewerTurns(ctx); err != nil && ctx.Err() == nil {
						log.Warn("stalled review run reconcile failed", "err", err)
					}
				}
			}
		}()
		// Reconcile durable receipts at startup and after provider outages.
		// This is a bounded read-only provider sweep, never a repeated PR POST.
		go func() {
			ticker := time.NewTicker(time.Minute)
			defer ticker.Stop()
			for {
				if err := sessionSvc.RecoverCreatedPRClaims(ctx); err != nil && ctx.Err() == nil {
					log.Warn("created PR claim recovery failed", "err", err)
				}
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
		go runVersionRefreshSweep(ctx, cfg, settingsSvc, sessMgr, systemInstall, telemetrySink, log)
	})

	// Both graceful shutdown paths (SIGTERM and POST /shutdown) funnel through
	// srv.Run returning. We deliberately do NOT tear down sessions here: they
	// survive the daemon exit and the next boot's Reconcile adopts them,
	// preserving session IDs. The narrowed sessionLifecycle interface makes
	// teardown-on-shutdown a compile error.

	// Shut the background goroutines down in order: cancel the context FIRST so
	// their loops exit, then wait for them to drain. Doing this explicitly (not
	// via defer) avoids the LIFO trap where a Stop() that blocks on ctx-cancel
	// runs before the cancel: a non-signal exit path would hang otherwise.
	// stop only cancels workers; deferred stopSignals keeps a second automatic
	// SIGTERM from terminating the process while installer restoration runs.
	stop()
	installStopCtx, installStopCancel := context.WithTimeout(context.Background(), installerShutdownTimeout)
	if err := systemInstall.Close(installStopCtx); err != nil {
		log.Error("harness installer shutdown", "err", err)
	}
	installStopCancel()
	if startupReconcileDone != nil {
		<-startupReconcileDone
	}
	backgroundStopCtx, backgroundStopCancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	if err := sessMgr.WaitBackgroundWorkers(backgroundStopCtx); err != nil {
		log.Error("session background worker shutdown", "err", err)
	}
	backgroundStopCancel()
	// One last terminated-session reap before exit: runtimes whose destroy
	// failed earlier in this daemon's run (or whose metadata was lost) get a
	// second chance here, so a graceful shutdown leaves no leftover of a
	// session the database already calls dead. Live sessions stay untouched.
	reapStopCtx, reapStopCancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	if err := sessMgr.ReapTerminated(reapStopCtx); err != nil {
		log.Error("terminated-session runtime reap on shutdown", "err", err)
	}
	reapStopCancel()
	switchStopCtx, switchCancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	if err := sessMgr.WaitAgentSwitchWorkers(switchStopCtx); err != nil {
		log.Error("agent switch worker shutdown", "err", err)
	}
	switchCancel()
	codexSwitchStopCtx, codexSwitchCancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	if err := agentSvc.WaitCodexAccountSwitchWorkers(codexSwitchStopCtx); err != nil {
		log.Error("Codex account switch worker shutdown", "err", err)
	}
	codexSwitchCancel()
	managedPreview.Close()
	<-previewDone
	// Detach chat controllers before stopping the lifecycle stack. Persistent
	// provider hosts deliberately survive this daemon and preserve in-flight
	// turns; the replacement daemon reconnects to the same initialized stream and
	// consumes host-replayed output. Explicit session termination, not daemon
	// shutdown, destroys them.
	chatStopCtx, chatCancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	chatSvc.StopAll(chatStopCtx)
	chatCancel()
	// An explicit `ao stop` asked (via ?teardown=children) for a full stop:
	// after the server drained and StopAll detached the chat controllers, end
	// every live session's runtime process — terminal panes with their worker
	// children, and chat provider hosts (StopChat conclusively shuts down the
	// persistent host StopAll left running). SIGTERM and a plain /shutdown
	// never reach this: their sessions survive for the next boot's Reconcile.
	// The tmux server itself needs no signal: it exits once its last session
	// ends, and a user-opened shell terminal legitimately keeps it alive.
	if srv.TeardownChildrenRequested() {
		// Ships dark for now (owner call on issue #35): without the opt-in env
		// the marker is acknowledged but ignored, so `ao stop` keeps stopping
		// only the daemon, as before #112.
		if stopTeardownEnabled() {
			teardownCtx, teardownCancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
			if err := sessMgr.StopAllSessionProcesses(teardownCtx); err != nil {
				log.Error("session process teardown on stop", "err", err)
			}
			teardownCancel()
		} else {
			log.Info("stop teardown requested but disabled (set AO_STOP_TEARDOWN=1 to enable); leaving session processes running")
		}
	}
	if usageDone != nil {
		<-usageDone
	}
	if usagePricing != nil {
		usagePricing.Wait()
	}
	lcStack.Stop()
	// Tear the tailnet proxy down before the listener it fronts. `tailscale
	// serve --bg` state lives in tailscaled and outlives this process, so
	// leaving it would keep publishing a local port that no longer has the
	// authenticated LAN listener behind it. Best-effort and never blocking:
	// boot restore re-applies it against the next bound port.
	bs.ShutdownServe()
	// And the connector before that again, for the same reason: cloudflared is
	// a separate process that outlives this one, so leaving it would keep a
	// public hostname resolving to a port that is about to close. Stopping it
	// does not disable the bridge — boot restore starts a new one.
	bs.ShutdownTunnel()
	bs.ShutdownKeepAwake()
	lanStopCtx, lanCancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer lanCancel()
	if err := lan.Stop(lanStopCtx); err != nil {
		log.Error("mobile LAN listener shutdown", "err", err)
	}
	if err := cdcPipe.Stop(); err != nil {
		log.Error("cdc pipeline shutdown", "err", err)
	}
	return runErr
}

type reportSemanticSession interface {
	SendSemantic(context.Context, domain.SessionID, string, string) error
	InterruptTUI(context.Context, domain.SessionID) error
}

// orchestratorNoticeSender delivers lifecycle one-shot project facts (the
// fork issue #243 PR merge notice) to the project's active orchestrator over
// the same semantic send report batches use. No active orchestrator means the
// notice ends after the bell row recorded the fact: an orchestrator started
// later sees the merged PR through its own tooling, and a nonexistent
// recipient is not a delivery failure to retry.
type orchestratorNoticeSender struct {
	reports  *reportsvc.Coordinator
	sessions reportSemanticSession
}

func (s orchestratorNoticeSender) NotifyOrchestrator(ctx context.Context, projectID domain.ProjectID, message, idempotencyKey string) error {
	if s.reports == nil || s.sessions == nil {
		return nil
	}
	target, ok, err := s.reports.ActiveOrchestrator(ctx, projectID)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	return s.sessions.SendSemantic(ctx, target.ID, message, idempotencyKey)
}

// sessionConversationService adds an explicit Stop turn endpoint. The existing
// conversation interrupt keeps its Chat-only contract.
type sessionConversationService struct {
	*chatsvc.Service
	sessions sessionLifecycle
}

func (s sessionConversationService) StopTurn(ctx context.Context, id domain.SessionID) error {
	err := s.Interrupt(ctx, id)
	if errors.Is(err, chatsvc.ErrNotChatMode) {
		err = s.sessions.StopTUITurn(ctx, id)
		switch {
		case errors.Is(err, sessionmanager.ErrNotFound):
			return apierr.NotFound("SESSION_NOT_FOUND", "session not found")
		case errors.Is(err, sessionmanager.ErrTerminated):
			return apierr.Conflict("SESSION_TERMINATED", "session is terminated", nil)
		case errors.Is(err, sessionmanager.ErrNoActiveTurn):
			return apierr.Conflict("SESSION_NO_ACTIVE_TURN", "there is no turn in flight to interrupt", nil)
		case errors.Is(err, sessionmanager.ErrInterruptUnsupported):
			return apierr.Conflict("SESSION_INTERRUPT_UNAVAILABLE", "Stop turn is unavailable for this harness; use its terminal controls", nil)
		case errors.Is(err, sessionmanager.ErrComposerBusy):
			return apierr.Conflict("SESSION_COMPOSER_BUSY", "Clear or submit the draft in the terminal before stopping the turn", nil)
		case errors.Is(err, sessionmanager.ErrTurnStopPending):
			return apierr.Conflict("SESSION_TURN_STOP_PENDING", "a stop was already sent for this turn", nil)
		case errors.Is(err, sessionmanager.ErrOperationInProgress):
			return apierr.Conflict("SESSION_OPERATION_IN_PROGRESS", "Another operation is already running on this session", nil)
		}
	}
	return err
}

type reportSemanticDelivery struct {
	chat     *chatsvc.Service
	sessions reportSemanticSession
	store    interface {
		GetSession(context.Context, domain.SessionID) (domain.SessionRecord, bool, error)
	}
}

func (d reportSemanticDelivery) Submit(ctx context.Context, id domain.SessionID, message, idempotencyKey string) error {
	if d.sessions == nil {
		return reportsvc.ErrReportDeliveryModeUnsupported
	}
	return d.sessions.SendSemantic(ctx, id, message, idempotencyKey)
}

func (d reportSemanticDelivery) Interrupt(ctx context.Context, id domain.SessionID) error {
	if d.store == nil {
		return reportsvc.ErrReportDeliveryModeUnsupported
	}
	rec, ok, err := d.store.GetSession(ctx, id)
	if err != nil {
		return err
	}
	if !ok {
		return sessionmanager.ErrNotFound
	}
	if domain.NormalizeSessionMode(rec.Mode) != domain.SessionModeChat {
		if d.sessions == nil {
			return reportsvc.ErrReportDeliveryModeUnsupported
		}
		return d.sessions.InterruptTUI(ctx, id)
	}
	if d.chat == nil {
		return reportsvc.ErrReportDeliveryModeUnsupported
	}
	err = d.chat.Interrupt(ctx, id)
	if errors.Is(err, chatsvc.ErrNoActiveTurn) {
		return nil
	}
	return err
}

// reportExpiryAgeEnv is how long an unread report stays deliverable before the
// ledger retires it as stale (fork issue #242), in whole days. Zero or
// unparseable values keep the coordinator default.
const reportExpiryAgeEnv = "AO_DELIVERY_EXPIRY_DAYS"

func reportExpiryAgeFromEnv(getenv func(string) string) time.Duration {
	raw := strings.TrimSpace(getenv(reportExpiryAgeEnv))
	if raw == "" {
		return reportsvc.ReportExpiryAge
	}
	days, err := strconv.Atoi(raw)
	if err != nil || days <= 0 {
		return reportsvc.ReportExpiryAge
	}
	return time.Duration(days) * 24 * time.Hour
}

func installedAgentHarness(target systeminstall.Target) (string, bool) {
	if target == systeminstall.TargetClaude {
		return "claude-code", true
	}
	if systeminstall.IsAgentTarget(target) {
		return string(target), true
	}
	return "", false
}

// harnessBinaryCache holds agent plugins that cache the executable they resolved.
type harnessBinaryCache interface {
	InvalidateBinaryResolution(harness domain.AgentHarness)
}

// resolverBinaryCache is the plugins an AgentResolver hands out.
type resolverBinaryCache struct{ agents ports.AgentResolver }

func (c resolverBinaryCache) InvalidateBinaryResolution(harness domain.AgentHarness) {
	if agent, ok := c.agents.Agent(harness); ok {
		if invalidator, ok := agent.(ports.AgentBinaryResolutionInvalidator); ok {
			invalidator.InvalidateBinaryResolution()
		}
	}
}

// pluginBinaryCache is one harness's plugin held outside any resolver.
type pluginBinaryCache struct {
	harness domain.AgentHarness
	plugin  ports.AgentBinaryResolutionInvalidator
}

func (c pluginBinaryCache) InvalidateBinaryResolution(harness domain.AgentHarness) {
	if harness == c.harness {
		c.plugin.InvalidateBinaryResolution()
	}
}

// invalidateHarnessBinary makes the harness's executable resolve again
// everywhere. Launches and install verification, the agent service, Chat
// drivers and model discovery each hold their own plugin instances, each
// caching the path it found: missing one leaves it on the binary from before
// the install.
func invalidateHarnessBinary(readiness ports.AgentReadinessProvider, harness string, caches ...harnessBinaryCache) {
	readiness.InvalidateAgentInstallation(harness)
	for _, cache := range caches {
		cache.InvalidateBinaryResolution(domain.AgentHarness(harness))
	}
}

func usagePipelineWatchRoots(roots usagesvc.SourceRoots) []string {
	return []string{
		roots.ClaudeProjects,
		roots.CodexSessions,
		roots.CodexArchived,
	}
}

// newLogger returns the daemon's slog logger. It writes to stderr so supervisors
// can capture it separately from any structured stdout protocol added later.
func newLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// dataDirTakeoverWait covers the capped shutdown stages plus one ordinary
// stage of margin. Installer draining can outlast an ordinary shutdown stage.
func dataDirTakeoverWait(shutdownTimeout, installerShutdownTimeout time.Duration) time.Duration {
	return 8*shutdownTimeout + max(shutdownTimeout, installerShutdownTimeout) + 18*time.Second
}

// lockDataDir takes the data-dir lock. When another AO process holds it, as a
// predecessor still shutting down during a takeover does, it logs and waits up
// to wait for that process to exit, then refuses to start. On a file system
// that cannot lock it returns a nil lock (Release is a no-op) and no error.
func lockDataDir(ctx context.Context, dataDir string, wait time.Duration, log *slog.Logger) (*datadirlock.Lock, error) {
	lock, err := datadirlock.Acquire(ctx, dataDir, 0)
	if errors.Is(err, datadirlock.ErrUnsupported) {
		// Some NFS, SMB and FUSE mounts cannot lock files. Start unguarded, as AO
		// did before the lock, rather than refuse to run on them.
		log.Warn("data dir file system cannot lock files; starting without the single-daemon guard", "err", err)
		return nil, nil
	}
	if !errors.Is(err, datadirlock.ErrLocked) {
		return lock, err
	}
	log.Warn("waiting for another AO process to release the data dir", "err", err, "wait", wait)
	start := time.Now()
	lock, err = datadirlock.Acquire(ctx, dataDir, wait)
	if errors.Is(err, datadirlock.ErrLocked) {
		return nil, fmt.Errorf("%w; waited %s for it to exit, refusing to start", err, wait)
	}
	if err != nil {
		return nil, err
	}
	log.Info("data dir lock acquired", "waited", time.Since(start).Round(time.Millisecond))
	return lock, nil
}

func stabilizeWorkingDirectory(dataDir string) error {
	if dataDir == "" {
		return fmt.Errorf("daemon working directory: data dir is required")
	}
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		return fmt.Errorf("daemon working directory: create %s: %w", dataDir, err)
	}
	if err := os.Chdir(dataDir); err != nil {
		return fmt.Errorf("daemon working directory: chdir %s: %w", dataDir, err)
	}
	return nil
}

// newAgentAccounts builds the Claude Code and Codex account catalog. Each
// account is a config folder under the state dir; "This computer" is the CLI's
// own folder, which AO never changes the login of.
func newAgentAccounts(cfg config.Config, store *sqlite.Store, codexHome string, codexAccounts ports.CodexAccountClientFactory, codexProxy agentlaunch.CodexProxy, log *slog.Logger) *agentaccounts.Service {
	claudeHome, claudeConfig := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")), ""
	if claudeHome != "" {
		claudeConfig = filepath.Join(claudeHome, ".claude.json")
	} else if home, err := os.UserHomeDir(); err == nil {
		claudeHome, claudeConfig = filepath.Join(home, ".claude"), filepath.Join(home, ".claude.json")
	}
	providers := []ports.AgentAccountProviderCLI{
		&agentaccount.Claude{Binary: claudecodeagent.New().ResolveBinary, DeviceHome: claudeHome, DeviceConfig: claudeConfig},
		&agentaccount.Codex{Proxy: codexProxy, Binary: codexagent.New().ResolveBinary, Accounts: codexAccounts, DeviceHome: codexHome},
	}
	return agentaccounts.New(store, providers, filepath.Join(cfg.StateDir, "agent-accounts"), nil, log)
}
