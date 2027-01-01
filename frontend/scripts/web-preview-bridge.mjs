const DEFAULT_DAEMON_PORT = 3001;
const LOOPBACK_HOSTS = new Set(["127.0.0.1", "localhost", "[::1]"]);

export function stripAoEnv(env = process.env) {
	const cleaned = {};
	for (const [key, value] of Object.entries(env)) {
		if (!key.startsWith("AO_") && value !== undefined) cleaned[key] = value;
	}
	return cleaned;
}

export function clearProcessAoEnv() {
	for (const key of Object.keys(process.env)) {
		if (key.startsWith("AO_")) delete process.env[key];
	}
}

export function parseDaemonUrl(raw) {
	let parsed;
	try {
		parsed = new URL(raw);
	} catch {
		throw new Error(`Invalid --daemon URL "${raw}". Expected http://127.0.0.1:<port>.`);
	}
	if (parsed.protocol !== "http:") {
		throw new Error(`--daemon must use http:// on loopback, got "${parsed.protocol}".`);
	}
	if (parsed.username || parsed.password) {
		throw new Error(`--daemon URL must not contain credentials.`);
	}
	if (!LOOPBACK_HOSTS.has(parsed.hostname)) {
		throw new Error(`--daemon must point to loopback (127.0.0.1 or localhost), got "${parsed.hostname}".`);
	}
	if ((parsed.pathname && parsed.pathname !== "/") || parsed.search || parsed.hash) {
		throw new Error(`--daemon URL must be a bare origin (http://127.0.0.1:<port>), got "${raw}".`);
	}
	const explicitPort = parsed.port || (/:80(?:\/|$)/.test(raw.trim()) ? "80" : "");
	if (!explicitPort) {
		throw new Error(`--daemon requires an explicit port, got "${raw}".`);
	}
	const port = Number(explicitPort);
	if (!Number.isInteger(port) || port < 1 || port > 65535) {
		throw new Error(`--daemon requires a valid port (1-65535), got "${raw}".`);
	}
	if (port === DEFAULT_DAEMON_PORT) {
		throw new Error(
			`Refusing --daemon on port ${DEFAULT_DAEMON_PORT} (the installed app's default daemon). Point --daemon at an isolated dev daemon port instead.`,
		);
	}
	return `http://${parsed.hostname}:${port}`;
}

function kanbanColumnFor(status) {
	switch (status) {
		case "merged":
		case "approved":
		case "mergeable":
			return "ready";
		case "terminated":
			return "archive";
		case "review_pending":
		case "pr_open":
		case "draft":
			return "validating";
		case "needs_input":
		case "exited":
		case "no_signal":
		case "ci_failed":
		case "changes_requested":
			return "needs_review";
		default:
			return "building";
	}
}

function mapDaemonSession(session, projectId, projectName) {
	const statusReadiness = session.statusReadiness ?? "ready";
	const status = statusReadiness === "ready" ? (session.isTerminated ? "terminated" : (session.status || "working")) : "unknown";
	return {
		...session,
		workspaceId: projectId,
		workspaceName: projectName,
		title: session.terminalTitle ?? session.displayName ?? session.issueId ?? session.id,
		provider: session.harness || "claude-code",
		kind: session.kind === "orchestrator" ? "orchestrator" : session.kind === "worker" ? "worker" : undefined,
		mode: session.mode === "chat" ? "chat" : "tui",
		branch: session.branch || undefined,
		status,
		scmStatus: session.scmStatus || undefined,
		kanbanColumn: session.kanbanColumn || kanbanColumnFor(status),
		displayStatus: session.displayStatus || undefined,
		statusReadiness,
		isTerminated: Boolean(session.isTerminated),
		unread: Boolean(session.unread),
		latestMessage: session.latestMessage || undefined,
		activity: statusReadiness === "ready" ? (session.activity ?? { state: "idle", lastActivityAt: session.updatedAt }) : undefined,
		isPinned: Boolean(session.isPinned),
		pinnedAt: session.pinnedAt ?? undefined,
		prs: Array.isArray(session.prs) ? session.prs : [],
		artifactFiles: Array.isArray(session.artifactFiles) ? session.artifactFiles : undefined,
	};
}

async function fetchJsonGet(url) {
	const response = await fetch(url, {
		method: "GET",
		headers: { Accept: "application/json" },
		redirect: "error",
		signal: AbortSignal.timeout(5_000),
	});
	if (!response.ok) return null;
	return response.json();
}

export async function fetchReadOnlyDaemonSnapshot(rawDaemonUrl) {
	const daemonUrl = parseDaemonUrl(rawDaemonUrl);
	const health = await fetchJsonGet(`${daemonUrl}/healthz`).catch(() => null);
	if (!health || health.service !== "agent-orchestrator") {
		throw new Error(`No Orchestrator daemon answered /healthz at ${daemonUrl}.`);
	}

	const [projectsData, sessionsData, settingsData, notificationsData, readinessData, automationsData, usageReportData] =
		await Promise.all([
			fetchJsonGet(`${daemonUrl}/api/v1/projects`),
			fetchJsonGet(`${daemonUrl}/api/v1/sessions`),
			fetchJsonGet(`${daemonUrl}/api/v1/settings`).catch(() => null),
			fetchJsonGet(`${daemonUrl}/api/v1/notifications`).catch(() => null),
			fetchJsonGet(`${daemonUrl}/api/v1/agents/readiness`).catch(() => null),
			fetchJsonGet(`${daemonUrl}/api/v1/automations?limit=100`).catch(() => null),
			fetchJsonGet(`${daemonUrl}/api/v1/usage/report?days=7&offset=0&tz=UTC`).catch(() => null),
		]);

	if (!projectsData || !sessionsData) {
		throw new Error(`Failed to read /api/v1/projects and /api/v1/sessions from ${daemonUrl}.`);
	}

	const rawSessions = Array.isArray(sessionsData.sessions) ? sessionsData.sessions : [];
	const workspaces = (Array.isArray(projectsData.projects) ? projectsData.projects : []).map((project) => ({
		id: project.id,
		name: project.name,
		kind: project.kind,
		path: project.path,
		repoKey: project.repoKey || undefined,
		repo: project.repo || undefined,
		orchestratorAgent: project.orchestratorAgent || undefined,
		sessions: rawSessions
			.filter((session) => session.projectId === project.id)
			.map((session) => mapDaemonSession(session, project.id, project.name)),
	}));

	const standaloneSessions = rawSessions
		.filter((session) => !session.projectId)
		.map((session) => mapDaemonSession(session, "standalone", "Scratchpad"));
	if (standaloneSessions.length > 0) {
		workspaces.push({
			id: "standalone",
			name: "Scratchpad",
			kind: "standalone",
			path: "Not attached to a project",
			sessions: standaloneSessions,
		});
	}

	const apiFixtures = {
		...(settingsData ? { "/api/v1/settings": settingsData } : {}),
		...(notificationsData ? { "/api/v1/notifications": notificationsData } : {}),
		...(readinessData ? { "/api/v1/agents/readiness": readinessData } : {}),
		...(automationsData ? { "/api/v1/automations": automationsData } : {}),
		...(usageReportData ? { "/api/v1/usage/report": usageReportData } : {}),
	};

	return {
		daemonUrl,
		workspaces,
		apiFixtures,
		expandedProjectIds: workspaces.map((workspace) => workspace.id),
	};
}

export function buildSampleApiFixtures(now = new Date()) {
	const nowIso = now.toISOString();

	return {
		"/api/v1/settings": {
			backgroundCi: false,
			chatHarnesses: ["claude-code", "codex", "cursor"],
			chatHibernationEnabled: false,
			client: "desktop",
			cloudControlPlaneUrl: "",
			cloudEnabled: false,
			cloudOffering: false,
			codexProxyUrl: "",
			defaultSessionMode: "chat",
			harnessDefaults: {},
			localEnabled: true,
			scmProxyActiveLayer: "direct",
			scmProxyUrl: "",
			trackerIntakeEnabled: false,
			versionRefresh: false,
		},
		"/api/v1/notifications": {
			notifications: [
				{
					id: "preview-notif-1",
					type: "needs_input",
					title: "Resolve reviewer feedback on terminal polish",
					body: "2 unresolved review comments on PR #318",
					createdAt: new Date(now.getTime() - 18 * 60_000).toISOString(),
					sessionId: "demo-needs-input",
					projectId: "ao-demo",
					prUrl: "https://github.com/Untrivial-ai/agent-orchestrator/pull/318",
					target: { kind: "session", sessionId: "demo-needs-input" },
					status: "unread",
				},
			],
			unreadCount: 1,
			unresolvedCount: 1,
		},
		"/api/v1/agents/readiness": {
			agents: [
				{
					id: "claude-code",
					label: "Claude Code",
					effectiveReadiness: "ready",
					usageCount: 14,
					lastUsedAt: nowIso,
					installation: {
						state: "installed",
						freshness: "fresh",
						reason: "",
						reasonCode: "",
						attemptedAt: nowIso,
						checkedAt: nowIso,
					},
					authentication: {
						state: "authorized",
						freshness: "fresh",
						reason: "",
						reasonCode: "",
						attemptedAt: nowIso,
						checkedAt: nowIso,
					},
				},
				{
					id: "codex",
					label: "Codex",
					effectiveReadiness: "ready",
					usageCount: 9,
					lastUsedAt: nowIso,
					installation: {
						state: "installed",
						freshness: "fresh",
						reason: "",
						reasonCode: "",
						attemptedAt: nowIso,
						checkedAt: nowIso,
					},
					authentication: {
						state: "authorized",
						freshness: "fresh",
						reason: "",
						reasonCode: "",
						attemptedAt: nowIso,
						checkedAt: nowIso,
					},
				},
				{
					id: "cursor",
					label: "Cursor",
					effectiveReadiness: "ready",
					usageCount: 4,
					lastUsedAt: nowIso,
					installation: {
						state: "installed",
						freshness: "fresh",
						reason: "",
						reasonCode: "",
						attemptedAt: nowIso,
						checkedAt: nowIso,
					},
					authentication: {
						state: "authorized",
						freshness: "fresh",
						reason: "",
						reasonCode: "",
						attemptedAt: nowIso,
						checkedAt: nowIso,
					},
				},
			],
		},
		"/api/v1/agents/install-jobs": { jobs: [] },
		"/api/v1/automations": {
			automations: [
				{
					id: "auto-nightly-triage",
					displayName: "Nightly CI flake triage",
					projectId: "ao-demo",
					kind: "worker",
					harness: "claude-code",
					prompt: "Review failed CI runs from the last 24 hours and summarize recurring flakes.",
					rrule: "FREQ=DAILY;BYHOUR=9;BYMINUTE=0",
					timezone: "UTC",
					enabled: true,
					createdAt: new Date(now.getTime() - 5 * 86_400_000).toISOString(),
					updatedAt: new Date(now.getTime() - 4 * 3_600_000).toISOString(),
					lastRunAt: new Date(now.getTime() - 4 * 3_600_000).toISOString(),
					nextRunAt: new Date(now.getTime() + 20 * 3_600_000).toISOString(),
				},
				{
					id: "auto-release-notes",
					displayName: "Weekly changelog draft",
					projectId: "docs-site",
					kind: "worker",
					harness: "codex",
					prompt: "Draft release notes from pull requests merged since Monday.",
					rrule: "FREQ=WEEKLY;BYDAY=FR;BYHOUR=16;BYMINUTE=0",
					timezone: "UTC",
					enabled: true,
					createdAt: new Date(now.getTime() - 12 * 86_400_000).toISOString(),
					updatedAt: new Date(now.getTime() - 3 * 86_400_000).toISOString(),
					lastRunAt: new Date(now.getTime() - 3 * 86_400_000).toISOString(),
					nextRunAt: new Date(now.getTime() + 4 * 86_400_000).toISOString(),
				},
			],
		},
		"/api/v1/usage/sessions/memory": { sessions: [] },
		"/api/v1/usage/memory/pressure": { pressureRaw: 38, pressureSource: "available_pct" },
		"/api/v1/agents/accounts": { accounts: [] },
		"/api/v1/agents/accounts/usage": { days: 7, usage: [] },
		"/api/v1/awake": {
			active: false,
			activeRules: [],
			agentOutcome: "",
			capabilities: [],
			lidActive: false,
			networkOutcome: "",
			observation: {
				agentActive: false,
				appPause: false,
				applications: [],
				audioControl: false,
				batteryPercent: null,
				browsers: [],
				devices: [],
				displayControl: false,
				externalDisplays: 0,
				keyboardControl: false,
				knownNetworks: [],
				lowPowerAuthorized: false,
				lowPowerControl: false,
				lowPowerMode: false,
				networkAddresses: [],
				networkConnected: true,
				observedAt: nowIso,
				onBattery: false,
				thermal: "nominal",
				uptimeSeconds: 0,
			},
			paused: false,
			reason: "",
			rules: [],
			sessions: [],
			settings: {
				agentReconnect: false,
				browserActions: false,
				darkenKeyboard: false,
				displayAwake: true,
				hotspotName: "",
				hotspotRecovery: false,
				lidClosed: false,
				lowPowerBatteryPercent: 20,
				lowPowerOnSeriousHeat: false,
				muteAudio: false,
				pauseApps: [],
				restoreDisplay: true,
				stopBatteryPercent: 20,
			},
			startedAt: null,
		},
	};
}

export function sampleProjectResponse(id) {
	return {
		status: "ok",
		project: {
			id,
			name: id,
			path: `/demo/${id}`,
			repo: `demo/${id}`,
			kind: "single_repo",
			defaultBranch: "main",
			folderMissing: false,
		},
	};
}

export function sampleWorkspaceManifest(sessionId) {
	const files = [
		{
			path: "frontend/src/renderer/components/TerminalPane.tsx",
			status: "modified",
			additions: 41,
			deletions: 9,
			size: 12_480,
			binary: false,
			editable: true,
			fileFingerprint: `preview-v1:${sessionId}:TerminalPane.tsx`,
		},
		{
			path: "frontend/src/renderer/styles.css",
			status: "modified",
			additions: 27,
			deletions: 3,
			size: 48_210,
			binary: false,
			editable: true,
			fileFingerprint: `preview-v1:${sessionId}:styles.css`,
		},
	];
	return {
		sessionId,
		compareMode: "base",
		compareBaseRef: "origin/main",
		compareBaseSha: "a1b2c3d4",
		degraded: false,
		refreshing: false,
		stale: false,
		truncated: false,
		workspaceVersion: `preview-${sessionId}`,
		files,
		sections: { committed: [], staged: [], unstaged: files, untracked: [] },
		summary: { files: files.length, additions: 68, deletions: 12 },
	};
}

export function sampleWorkspaceFiles(sessionId) {
	const { refreshing: _refreshing, stale: _stale, ...base } = sampleWorkspaceManifest(sessionId);
	return { ...base, commits: [] };
}

export function sampleWorkspaceHistory(sessionId) {
	return {
		sessionId,
		commits: [],
	};
}

function answerApiFixture(req, apiFixtures, { isDaemonSnapshot = false } = {}) {
	const parsed = new URL(req.url, "http://127.0.0.1");
	const pathname = parsed.pathname;
	const method = (req.method || "GET").toUpperCase();

	if (method === "POST" && pathname === "/api/v1/agents/readiness/ensure") {
		if (Object.hasOwn(apiFixtures, "/api/v1/agents/readiness")) {
			return { status: 200, body: apiFixtures["/api/v1/agents/readiness"] };
		}
		return isDaemonSnapshot
			? { status: 404, body: { error: "Not found", code: "PREVIEW_NOT_AVAILABLE", message: "Readiness snapshot unavailable." } }
			: { status: 200, body: { agents: [] } };
	}

	if (method !== "GET" && method !== "HEAD") {
		return {
			status: 405,
			body: {
				error: "Read-only web preview",
				code: "READ_ONLY_PREVIEW",
				message: "Mutations are disabled in web preview mode.",
			},
		};
	}

	if (Object.hasOwn(apiFixtures, pathname)) {
		return { status: 200, body: apiFixtures[pathname] };
	}

	if (pathname === "/healthz" || pathname === "/readyz") {
		const probe = parsed.searchParams.get("previewProbe") ?? undefined;
		return { status: 200, body: { status: "ok", service: "agent-orchestrator-web-preview", ...(probe ? { probe } : {}) } };
	}

	if (!isDaemonSnapshot) {
		const projectMatch = /^\/api\/v1\/projects\/([^/]+)$/.exec(pathname);
		if (projectMatch) {
			return { status: 200, body: sampleProjectResponse(decodeURIComponent(projectMatch[1])) };
		}
		const manifestMatch = /^\/api\/v1\/sessions\/([^/]+)\/workspace\/manifest$/.exec(pathname);
		if (manifestMatch) {
			return { status: 200, body: sampleWorkspaceManifest(decodeURIComponent(manifestMatch[1])) };
		}
		const filesMatch = /^\/api\/v1\/sessions\/([^/]+)\/workspace\/files$/.exec(pathname);
		if (filesMatch) {
			return { status: 200, body: sampleWorkspaceFiles(decodeURIComponent(filesMatch[1])) };
		}
		const historyMatch = /^\/api\/v1\/sessions\/([^/]+)\/workspace\/history$/.exec(pathname);
		if (historyMatch) {
			return { status: 200, body: sampleWorkspaceHistory(decodeURIComponent(historyMatch[1])) };
		}
	}

	return {
		status: 404,
		body: {
			error: "Not found",
			code: "PREVIEW_NOT_AVAILABLE",
			message: `Endpoint ${pathname} is not mocked in web preview.`,
		},
	};
}

export function buildPreviewInitScript({
	port,
	theme = "dark",
	style = "rose-pine",
	locale = "en",
	workspaces = null,
	expandedProjectIds = ["ao-demo", "docs-site"],
	preserveStorage = false,
}) {
	const payload = JSON.stringify({
		port,
		theme,
		style,
		locale,
		workspaces,
		expandedProjectIds,
		preserveStorage,
	}).replace(/</g, "\\u003c");

	return `(() => {
	const cfg = ${payload};
	try {
		if (!cfg.preserveStorage) {
			localStorage.setItem("ao.theme", cfg.theme);
			localStorage.setItem("ao.theme-style", cfg.style);
			localStorage.setItem("ao.windowTranslucency", "false");
			localStorage.setItem("ao.sidebar.expanded-projects", JSON.stringify(cfg.expandedProjectIds));
		} else {
			if (!localStorage.getItem("ao.theme")) localStorage.setItem("ao.theme", cfg.theme);
			if (!localStorage.getItem("ao.theme-style")) localStorage.setItem("ao.theme-style", cfg.style);
			localStorage.setItem("ao.windowTranslucency", "false");
		}
	} catch {}

	if (cfg.workspaces && !window.__aoFakeAgent) {
		window.__aoDaemonSnapshot = true;
		window.__aoFakeAgent = {
			snapshot: () => cfg.workspaces,
		};
	}

	const NativeEventSource = window.EventSource;
	if (NativeEventSource) {
		class PreviewEventSource extends EventTarget {
			static CONNECTING = 0;
			static OPEN = 1;
			static CLOSED = 2;
			CONNECTING = 0;
			OPEN = 1;
			CLOSED = 2;
			readyState = 0;
			withCredentials = false;
			onopen = null;
			onmessage = null;
			onerror = null;
			constructor(url, init) {
				super();
				const href = String(url);
				if (href.includes("/api/v1/events") || href.includes("/api/v1/notifications/stream") || href.includes("/workspace/events")) {
					this.url = href;
					queueMicrotask(() => {
						if (this.readyState === 2) return;
						this.readyState = 1;
						const ev = new Event("open");
						this.onopen?.(ev);
						this.dispatchEvent(ev);
					});
					return;
				}
				return new NativeEventSource(url, init);
			}
			close() {
				this.readyState = 2;
			}
		}
		window.EventSource = PreviewEventSource;
	}
})();`;
}

export function createPreviewVitePlugin({
	port,
	theme = "dark",
	style = "rose-pine",
	locale = "en",
	workspaces = null,
	expandedProjectIds = ["ao-demo", "docs-site"],
	apiFixtures = buildSampleApiFixtures(),
	preserveStorage = false,
}) {
	const initScript = buildPreviewInitScript({
		port,
		theme,
		style,
		locale,
		workspaces,
		expandedProjectIds,
		preserveStorage,
	});

	return {
		name: "ao-web-preview-bridge",
		enforce: "pre",
		transformIndexHtml() {
			return [
				{
					tag: "script",
					children: initScript,
					injectTo: "head-prepend",
				},
			];
		},
		configureServer(server) {
			server.middlewares.use((req, res, next) => {
				const previewPathname = new URL(req.url ?? "/", "http://127.0.0.1").pathname;
				if (!previewPathname.startsWith("/api/") && previewPathname !== "/healthz" && previewPathname !== "/readyz") {
					return next();
				}
				const reply = answerApiFixture(req, apiFixtures, {
					isDaemonSnapshot: Array.isArray(workspaces),
				});
				res.writeHead(reply.status, { "Content-Type": "application/json; charset=utf-8" });
				res.end(JSON.stringify(reply.body));
			});
		},
	};
}
