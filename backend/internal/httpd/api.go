package httpd

import (
	"context"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/aoagents/agent-orchestrator/backend/internal/attachmentstore"
	"github.com/aoagents/agent-orchestrator/backend/internal/cdc"
	"github.com/aoagents/agent-orchestrator/backend/internal/clienttz"
	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apispec"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/controllers"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/envelope"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/presence"
	prsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/pr"
	projectsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/project"
	qasvc "github.com/aoagents/agent-orchestrator/backend/internal/service/qa"
	reviewsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/review"
	userconfigsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/userconfig"
)

// APIDeps bundles every service the API layer's controllers depend on.
type APIDeps struct {
	ActiveWorkers     func(context.Context) ([]domain.SessionID, error)
	Awake             controllers.AwakeService
	Agents            controllers.AgentCatalog
	CodexAccounts     controllers.CodexAccountService
	AgentAccounts     controllers.AgentAccountService
	Projects          projectsvc.Manager
	UserConfig        userconfigsvc.Manager
	Sessions          controllers.SessionService
	OpenManualClaude  func(context.Context, domain.SessionID, string, bool) (ports.FencedRuntimeRef, error)
	OpenRemoteInput   func(context.Context, domain.SessionID, string) (ports.FencedRuntimeRef, error)
	ArtifactVersions  controllers.ArtifactVersionService
	Automations       controllers.AutomationService
	BatchIntake       controllers.BatchIntakeService
	DesktopWorkspaces controllers.DesktopWorkspaceService
	Activity          controllers.ActivityRecorder
	PRRefresh         controllers.PRRefresher
	CreatedPRs        controllers.CreatedPRClaimer
	// PushWatch reconciles worker branch tips after post-tool-use hooks so a
	// push becomes an immediate daemon event; nil leaves the activity hook
	// without push detection.
	PushWatch  controllers.PushReconciler
	UsageHooks controllers.UsageHookRecorder
	// UsageHookMetrics surfaces the usage hook-processing counters on /healthz.
	// Nil keeps the probe payload unchanged. Counters exist so a wholesale hook
	// outage cannot hide behind WARN spam while the state machine lies (#300).
	UsageHookMetrics   func() map[string]int64
	SessionMemory      controllers.SessionMemoryService
	SessionSteps       controllers.SessionStepsReader
	PRs                prsvc.ActionManager
	Reviews            reviewsvc.Manager
	QA                 qasvc.Manager
	Notifications      controllers.NotificationService
	Reports            controllers.ReportService
	NotificationStream controllers.NotificationStream
	Push               controllers.PushRegistry
	Import             controllers.ImportService
	Directories        controllers.DirectoryBrowserService
	ShellTerminals     controllers.ShellTerminalService
	Cues               controllers.CueService
	// Conversations is nil until a Chat driver is wired; the controller then
	// answers 501 rather than panicking, matching the other optional surfaces.
	Conversations controllers.ConversationService
	// Settings is the daemon-owned preference surface.
	Settings controllers.SettingsService
	// ScmProxy supplies the explicit SCM proxy URL for layer-naming in
	// SCM_UNAVAILABLE messages; nil leaves those messages layerless (#411).
	ScmProxy                 controllers.ScmProxySource
	DevImport                controllers.DevImportService
	CDC                      cdc.Source
	Events                   cdcSubscriber
	Telemetry                ports.EventSink
	Mobile                   *controllers.MobileController
	Browser                  controllers.BrowserService
	PreviewServer            controllers.ManagedPreviewServer
	SessionCapabilities      controllers.SessionCapabilityValidator
	ShellPreviewCapabilities controllers.ShellPreviewCapabilityValidator
	SystemChecks             controllers.SystemChecker
	// Processes exposes the process-footprint inventory and orphan kill; nil
	// answers 501 like every other optional surface.
	Processes controllers.ProcessService
	// Orphans executes the user's allow decision behind the bell's orphan
	// notification; nil answers 501 like every other optional surface.
	Orphans controllers.OrphanReaper
	// HostID is this machine's stable, machine-bound identity, served by the
	// unauthenticated GET /api/v1/identity probe so a phone can confirm which
	// machine answered before presenting a credential.
	HostID string
	// Endpoints reports how this daemon can currently be reached, for the
	// phone's endpoint-refresh route.
	Endpoints controllers.EndpointSource
	Installer controllers.Installer
	AgentAuth controllers.AgentAuthService
	// GitHub is the local GitHub PAT + repos surface.
	GitHub controllers.GitHubPATService
	// Gateway backs the Anthropic-compatible gateway settings routes; nil
	// leaves them answering 501.
	Gateway controllers.GatewayService

	// Presence tracks which mobile devices are currently running the app.
	// Nil disables presence tracking (the roster then reports every device offline).
	Presence *presence.Tracker
	// ClientTimeZone records the time zone the desktop app reports, which
	// agent prompts prefer over this daemon's own. Nil disables recording.
	ClientTimeZone *clienttz.Recorder

	// DeviceRoster and DeviceLive back the desktop-only mobile device roster.
	DeviceRoster controllers.DeviceRoster
	DeviceLive   controllers.LiveSet

	// Readiness is the daemon's self-reported readiness state, reflected by
	// /readyz. Nil means the daemon reports ready unconditionally (the default
	// in tests and in callers that predate the state).
	Readiness *Readiness
}

// normalizeAPIDeps closes the Presence/DeviceLive duplication trap structurally.
// Liveness enters APIDeps twice — Presence drives the heartbeat middleware that
// touches it, DeviceLive is what the device roster reads — and nothing enforces
// they stay the same tracker. If a future edit set Presence but left DeviceLive
// nil (or re-split them), the roster would silently and permanently report
// every device offline: no error, no log, no test failure short of a live
// phone. Defaulting DeviceLive to Presence here, at the one place APIDeps is
// consumed to build the API, makes that trap unreachable rather than merely
// currently avoided by careful call-site wiring.
//
// A nil Presence on its own is not an error: the roster must keep listing and
// managing devices with every device simply reporting offline (see
// MobileDevicesController.List's own nil-Presence fallback) — that decision
// stands. What IS a real mis-wiring is a live DeviceRoster with no liveness
// source at all after the fallback above; that gets exactly one startup
// warning, because a silent-forever-offline roster is precisely what a
// startup log is for.
func normalizeAPIDeps(deps APIDeps, log *slog.Logger) APIDeps {
	if deps.DeviceLive == nil && deps.Presence != nil {
		deps.DeviceLive = deps.Presence
	}
	if deps.DeviceRoster != nil && deps.DeviceLive == nil {
		log.Warn("mobile device roster has no liveness tracker wired; every device will report offline")
	}
	return deps
}

// API owns one controller per resource and is the single Register call the
// router invokes to mount the /api/v1 surface.
type API struct {
	cfg           config.Config
	deps          APIDeps
	agents        *controllers.AgentsController
	codexAccounts *controllers.CodexAccountsController
	agentAccounts *controllers.AgentAccountsController
	projects      *controllers.ProjectsController
	userConfig    *controllers.UserConfigController
	sessions      *controllers.SessionsController
	automations   *controllers.AutomationsController
	batchIntake   *controllers.BatchIntakeController
	desktop       *controllers.DesktopWorkspaceController
	usage         *controllers.UsageController
	prs           *controllers.PRsController
	reviews       *controllers.ReviewsController
	qa            *controllers.QAController
	notifications *controllers.NotificationsController
	reports       *controllers.ReportsController
	push          *controllers.PushController
	imports       *controllers.ImportController
	fs            *controllers.FSController
	shellTerms    *controllers.ShellTerminalsController
	cues          *controllers.CuesController
	conversations *controllers.ConversationsController
	settings      *controllers.SettingsController
	dev           *controllers.DevController
	browser       *controllers.BrowserController
	system        *controllers.SystemController
	processes     *controllers.ProcessController
	identity      *controllers.IdentityController
	endpoints     *controllers.EndpointsController
	systemInstall *controllers.SystemInstallController
	agentAuth     *controllers.AgentAuthController
	github        *controllers.GitHubController
	events        *EventsController
}

// NewAPI constructs the API surface from its dependencies. cfg carries the
// per-request timeout so the REST group can apply it without re-reading the
// environment.
func NewAPI(cfg config.Config, deps APIDeps) *API {
	return newAPIWithLogger(cfg, deps, loggerOrDefault(nil))
}

// newAPIWithLogger carries the daemon logger to controllers that emit service
// errors, so their logs use the same configured handler as the rest of HTTP.
func newAPIWithLogger(cfg config.Config, deps APIDeps, log *slog.Logger) *API {
	return &API{
		cfg:  cfg,
		deps: deps,
		agents: &controllers.AgentsController{
			Catalog: deps.Agents,
		},
		codexAccounts: &controllers.CodexAccountsController{Svc: deps.CodexAccounts},
		agentAccounts: newAgentAccountsController(deps),
		projects: &controllers.ProjectsController{
			Mgr: deps.Projects,
		},
		userConfig: &controllers.UserConfigController{
			Mgr: deps.UserConfig,
		},
		sessions: &controllers.SessionsController{
			Svc:                      deps.Sessions,
			Projects:                 deps.Projects,
			Activity:                 deps.Activity,
			PRRefresh:                deps.PRRefresh,
			CreatedPRs:               deps.CreatedPRs,
			PushWatch:                deps.PushWatch,
			DataDir:                  cfg.DataDir,
			Usage:                    deps.UsageHooks,
			Attachments:              attachmentstore.New(cfg.DataDir),
			PreviewServer:            deps.PreviewServer,
			Capabilities:             deps.SessionCapabilities,
			ArtifactVersions:         deps.ArtifactVersions,
			ShellPreviewCapabilities: deps.ShellPreviewCapabilities,
			AgentBrowser:             agentBrowserURL(cfg.AgentBrowserURL),
			AgentBrowserToken:        cfg.AgentBrowserToken,
			Reviews:                  deps.Reviews,
			ScmProxy:                 deps.ScmProxy,
		},
		automations:   &controllers.AutomationsController{Svc: deps.Automations},
		batchIntake:   &controllers.BatchIntakeController{Svc: deps.BatchIntake},
		desktop:       &controllers.DesktopWorkspaceController{Svc: deps.DesktopWorkspaces},
		usage:         &controllers.UsageController{Log: loggerOrDefault(log), Memory: deps.SessionMemory, Steps: deps.SessionSteps, Pressure: memoryPressure(deps.SessionMemory)},
		prs:           &controllers.PRsController{Svc: deps.PRs},
		reviews:       &controllers.ReviewsController{Svc: deps.Reviews},
		qa:            &controllers.QAController{Svc: deps.QA},
		notifications: &controllers.NotificationsController{Svc: deps.Notifications, Stream: deps.NotificationStream},
		reports:       &controllers.ReportsController{Svc: deps.Reports},
		push:          &controllers.PushController{Registry: deps.Push},
		imports:       &controllers.ImportController{Svc: deps.Import},
		fs:            &controllers.FSController{Svc: deps.Directories},
		shellTerms:    &controllers.ShellTerminalsController{Svc: deps.ShellTerminals},
		cues:          &controllers.CuesController{Svc: deps.Cues},
		conversations: &controllers.ConversationsController{Svc: deps.Conversations, Renders: attachmentstore.New(cfg.DataDir)},
		settings:      &controllers.SettingsController{Svc: deps.Settings, Gateway: deps.Gateway},
		dev:           &controllers.DevController{Import: deps.DevImport},
		browser:       &controllers.BrowserController{Svc: deps.Browser},
		system:        &controllers.SystemController{Checks: deps.SystemChecks},
		processes:     &controllers.ProcessController{Processes: deps.Processes, Orphans: deps.Orphans},
		identity:      &controllers.IdentityController{HostID: deps.HostID},
		endpoints:     &controllers.EndpointsController{Source: deps.Endpoints},
		systemInstall: &controllers.SystemInstallController{Installer: deps.Installer},
		agentAuth:     &controllers.AgentAuthController{Svc: deps.AgentAuth, HostID: deps.HostID},
		github:        &controllers.GitHubController{Svc: deps.GitHub},
		events:        &EventsController{Source: deps.CDC, Live: deps.Events},
	}
}

const attachmentUploadHeader = "X-AO-Attachment-Upload"

// setupRoute reports a request that may run the project's Setup steps.
func setupRoute(req *http.Request) bool {
	if req.Method != http.MethodPost {
		return false
	}
	switch chi.RouteContext(req.Context()).RoutePattern() {
	case "/api/v1/sessions", "/api/v1/orchestrators", "/api/v1/sessions/{sessionId}/restore",
		"/api/v1/sessions/{sessionId}/resume-agent":
		return true
	}
	return false
}

// serveWithSetupBudget serves a Setup route under budget, like
// middleware.Timeout, except that the operation may extend the deadline
// (ports.ExtendSpawnRequestBudget) once it knows its Setup steps.
func serveWithSetupBudget(next http.Handler, w http.ResponseWriter, req *http.Request, budget time.Duration) {
	ctx, timedOut, release := ports.NewSpawnRequestContext(req.Context(), budget)
	defer release()
	next.ServeHTTP(w, req.WithContext(ctx))
	if timedOut() {
		w.WriteHeader(http.StatusGatewayTimeout)
	}
}

// Register mounts the bounded /api/v1 REST surface. Long-lived surfaces such
// as muxed terminal streams stay outside this timeout group.
func (a *API) Register(root chi.Router) {
	timeout := a.cfg.RequestTimeout
	if timeout <= 0 {
		timeout = config.DefaultRequestTimeout
	}
	root.Route("/api/v1", func(r chi.Router) {
		// Serve the OpenAPI document from the same origin as the routes it describes.
		r.Get("/openapi.yaml", apispec.ServeYAML)

		r.Group(func(r chi.Router) {
			// Large base64 bodies can spend longer than the ordinary REST budget
			// uploading over a phone connection. Only attachment-bearing requests
			// opt in; ordinary calls to the same routes keep the configured timeout.
			r.Use(func(next http.Handler) http.Handler {
				ordinary := middleware.Timeout(timeout)(next)
				upload := middleware.Timeout(max(timeout, 10*time.Minute))(next)
				clone := middleware.Timeout(max(timeout, 30*time.Minute))(next)
				return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					// A clone downloads the whole repository inside the request,
					// which takes minutes for a large repository.
					if pattern := chi.RouteContext(req.Context()).RoutePattern(); pattern == "/api/v1/projects/clone" ||
						pattern == "/api/v1/projects/clone/prepare" {
						clone.ServeHTTP(w, req)
						return
					}
					// A spawn, an orchestrator start or a restore runs the project's
					// Setup inside the request, and a Setup step may take far longer
					// than one REST request: the operation extends this budget by its
					// Setup steps' limits once it knows its project.
					if setupRoute(req) {
						budget := timeout
						if attachmentUploadRoute(req) {
							budget = max(timeout, 10*time.Minute)
						}
						if chi.RouteContext(req.Context()).RoutePattern() == "/api/v1/sessions/{sessionId}/resume-agent" {
							budget = max(budget, 3*ports.ChatStartLimit+time.Minute)
						}
						serveWithSetupBudget(next, w, req, budget)
						return
					}
					if attachmentUploadRoute(req) {
						upload.ServeHTTP(w, req)
						return
					}
					// A managed preview carries the dev server's HMR socket and event
					// streams, and the agent browser its stream socket: both stay open
					// as long as the page does.
					if pattern := chi.RouteContext(req.Context()).RoutePattern(); pattern == "/api/v1/sessions/{sessionId}/preview/app/*" ||
						pattern == "/api/v1/sessions/{sessionId}/agent-browser/*" {
						next.ServeHTTP(w, req)
						return
					}
					ordinary.ServeHTTP(w, req)
				})
			})
			r.Use(presenceMiddleware(a.deps.Presence))
			r.Use(clientTimeZoneMiddleware(a.deps.ClientTimeZone))
			a.agents.Register(r)
			a.codexAccounts.Register(r)
			a.agentAccounts.Register(r)
			a.projects.Register(r)
			a.userConfig.Register(r)
			a.sessions.Register(r)
			a.automations.Register(r)
			a.batchIntake.Register(r)
			a.desktop.Register(r)
			a.usage.Register(r)
			a.prs.Register(r)
			a.reviews.Register(r)
			a.qa.Register(r)
			a.notifications.Register(r)
			a.reports.Register(r)
			a.push.Register(r)
			a.imports.Register(r)
			a.fs.Register(r)
			a.shellTerms.Register(r)
			a.cues.Register(r)
			a.conversations.Register(r)
			a.settings.Register(r)
			a.dev.Register(r)
			a.browser.Register(r)
			a.system.Register(r)
			a.processes.Register(r)
			a.identity.Register(r)
			a.endpoints.Register(r)
			a.systemInstall.Register(r)
			a.agentAuth.Register(r)
			a.github.Register(r)
			// Sibling REST controllers plug in here.
		})
		// Long-lived streams intentionally bypass the REST timeout middleware.
		a.notifications.RegisterStream(r)
		a.codexAccounts.RegisterStreams(r)
		a.sessions.RegisterStreams(r)
		a.events.Register(r)
	})
}

func attachmentUploadRoute(req *http.Request) bool {
	if req.Method != http.MethodPost {
		return false
	}
	route := chi.RouteContext(req.Context()).RoutePattern()
	// This route only accepts attachments, including from older clients.
	if route == "/api/v1/sessions/{sessionId}/attachments" {
		return true
	}
	if req.Header.Get(attachmentUploadHeader) != "1" {
		return false
	}
	switch route {
	case "/api/v1/sessions",
		"/api/v1/orchestrators/delegate",
		"/api/v1/sessions/{sessionId}/send",
		"/api/v1/sessions/{sessionId}/conversation/messages",
		"/api/v1/sessions/{sessionId}/conversation/steer",
		"/api/v1/sessions/{sessionId}/conversation/steer-or-send",
		"/api/v1/reviews/{reviewId}/conversation/messages":
		return true
	default:
		return false
	}
}

// notFoundJSON returns the locked envelope for unmatched routes. Chi's default
// 404 is a text/plain body; the API surface must answer JSON so consumers can
// parse it uniformly.
func notFoundJSON(w http.ResponseWriter, r *http.Request) {
	envelope.WriteAPIError(w, r, http.StatusNotFound, "not_found", "ROUTE_NOT_FOUND",
		r.Method+" "+r.URL.Path+" has no handler", nil)
}

// methodNotAllowedJSON returns the locked envelope when a method probes a
// known path without a matching verb (e.g. PUT /projects/{id} after we drop
// the legacy PUT alias).
func methodNotAllowedJSON(w http.ResponseWriter, r *http.Request) {
	envelope.WriteAPIError(w, r, http.StatusMethodNotAllowed, "method_not_allowed", "METHOD_NOT_ALLOWED",
		r.Method+" not allowed on "+r.URL.Path, nil)
}

// memoryPressure is the memory service's cheap pressure read when it offers
// one; nil leaves the route at 501.
func memoryPressure(svc controllers.SessionMemoryService) controllers.MemoryPressureReader {
	if p, ok := svc.(controllers.MemoryPressureReader); ok {
		return p
	}
	return nil
}

// newAgentAccountsController moves sessions through the session service when
// it can, so a move maps errors like every other session command.
func newAgentAccountsController(deps APIDeps) *controllers.AgentAccountsController {
	c := &controllers.AgentAccountsController{Svc: deps.AgentAccounts}
	if mover, ok := deps.Sessions.(controllers.AgentAccountSessionMover); ok {
		c.Sessions = mover
	}
	return c
}

// agentBrowserURL is the host's agent browser, or nil when it has none.
// config.Load already accepted only a loopback http URL.
func agentBrowserURL(raw string) *url.URL {
	u, err := url.Parse(raw)
	if raw == "" || err != nil {
		return nil
	}
	return u
}
