import { syncMacWindowButtons } from "./main/window-chrome";
import { MAC_TRAFFIC_LIGHT_ROW_HEIGHT, MAC_WINDOW_BUTTON_X, MAC_WINDOW_BUTTON_RADIUS } from "./shared/window-chrome";
import {
	app,
	BaseWindow,
	BrowserWindow,
	clipboard,
	ClipboardItem,
	dialog,
	ipcMain,
	Menu,
	nativeTheme,
	net,
	nativeImage,
	Notification as ElectronNotification,
	powerMonitor,
	protocol,
	shell,
	session,
	WebContentsView,
	webContents,
	type WebContents,
	type OpenDialogOptions,
} from "electron";
import { TelemetryPolicyAuthority, resolveDesktopDataDir } from "./main/telemetry-policy-file";
import { DaemonTelemetryPolicyClient } from "./main/daemon-telemetry-policy-client";
import { DesktopTelemetryController } from "./main/desktop-telemetry-controller";
import { AgentSwitchVisibilityController } from "./main/agent-switch-observability";
import { readKeybindingOverrides, writeKeybindingOverrides } from "./main/keybinding-settings";
import { readEditorSettings, writeEditorPreference } from "./main/editor-settings";
import { createEditorHandoff } from "./main/editor-handoff";
import { discoverMacTerminalApps } from "./main/mac-terminal-apps";
import { registerCliLinkIpc } from "./main/cli-link-ipc";
import { createLoginShellRunner } from "./main/login-shell-runner";
import { launchCommand } from "./main/launch-command";
import { closeDaemonLog, openDaemonLog, writeDaemonLog } from "./main/daemon-log";
import { createRendererCrashLog, parseRendererCrashReport } from "./main/renderer-crash-log";
import { createTrayNotificationLog } from "./main/tray-notifications-log";
import { RENDERER_CRASH_REPORT_CHANNEL } from "./shared/renderer-crash";
import { bootDaemonAndWindow } from "./main/daemon-boot-gate";
import { blocksRenderFrameNavigation } from "./main/render-frame-guard";
import { agentPageRequestAllowed } from "./main/render-frame-network";
import { isAgentPageUrl } from "./shared/agent-page-url";
import {
	decideRelocation,
	inspectInstalledBundle,
	installedBundlePath,
} from "./main/relocation";
import {
	coerceUiSettings,
	DEFAULT_UI_SETTINGS,
	readUiSettings,
	writeUiSettings,
	type UiSettings,
} from "./main/ui-settings";
import { execFile, spawn, type ChildProcess } from "node:child_process";
import { pbkdf2, randomBytes, randomUUID } from "node:crypto";
import {
	closeSync,
	existsSync,
	mkdirSync,
	openSync,
	readFileSync,
	renameSync,
	writeFileSync,
} from "node:fs";
import { chmod, copyFile, mkdir, readFile, realpath, rename, rm, stat, writeFile } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { pathToFileURL } from "node:url";
import { promisify } from "node:util";
import { type DaemonLaunchSpec, bundledDaemonIdentityError, resolveDaemonLaunch } from "./shared/daemon-launch";
import { createListenPortScanner, defaultRunFilePath, parseRunFile } from "./shared/daemon-discovery";
import type { DaemonStatus } from "./shared/daemon-status";
import { canonicalPathInside, sameCanonicalPath } from "./shared/path-identity";
import { linksExternalPreloadArgs, rightPanelPreloadArgs, terminalReadOnlyPreloadArgs } from "./shared/launch-env";
import {
	refreshSlowDaemonStartupDetails,
	slowDaemonStartupStatus,
} from "./shared/daemon-startup-status";
import { toggleAppDevTools } from "./main/app-devtools";
import { attachAppShortcuts } from "./main/app-shortcuts";
import {
	KEYBOARD_SHORTCUTS_HELP_CHANNEL,
	OPEN_SETTINGS_SHORTCUT_CHANNEL,
	SET_CLOSE_SHELL_TERMINAL_SHORTCUT_ENABLED_CHANNEL,
	SET_TERMINAL_FOCUSED_CHANNEL,
	type KeybindingOverrides,
} from "./shared/shortcuts";
import { createTrayController, type TrayController } from "./main/tray";
import { createTrayLifecycle, isTrayEnabled } from "./main/tray-lifecycle";
import { createDesktopQuitController } from "./main/desktop-quit";
import {
	TRAY_RENDERER_READY_CHANNEL,
	TRAY_SET_ATTENTION_STATE_CHANNEL,
} from "./shared/tray";
import {
	parseChatDraftBoundaryKinds,
	parseChatDraftDialogCopy,
	type ChatDraftDialogCopy,
	SET_CHAT_DRAFT_RISK_CHANNEL,
	type ChatDraftBoundaryKind,
} from "./shared/chat-draft-risk";
import {
	confirmUnsafeChatDraftLeave,
	shouldPreventUnsafeChatDraftClose,
} from "./main/chat-draft-unload";
import {
	type DaemonProbe,
	expectedDaemonPort,
	parseDaemonProbe,
	resolveDaemonFromPort,
	resolveDaemonFromRunFile,
} from "./shared/daemon-attach";
import {
	browserDaemonOwnershipDecision,
	browserRuntimeRecoveryDecision,
	keepAliveForReplacement,
	portHolderPidToReplace,
	RUN_FILE_START_SKEW_MS,
	shouldReplaceDaemonForStartup,
} from "./shared/daemon-takeover";
import {
	buildDaemonEnv,
	devDaemonAllowedOrigins,
	resolveShellEnv,
	resolveShellEnvWithSpec,
	resolveWindowsShellProbe,
	type ShellRunner,
} from "./shared/shell-env";
import { DEFAULT_TERMINAL_SHELL, type TerminalShellPreference } from "./shared/ui-locale";
import { bundledTmuxBinaryPath, stableBundledTmuxBinaryPath } from "./shared/bundled-tmux";
import {
	handleCloudDeepLink,
	getCloudSession,
	installCloudIPC,
	registerCloudProtocol,
	showCloudSignInFailure,
} from "./main/cloud-auth";
import { installCloudLocalAuthIPC } from "./main/cloud-auth-local";
import { isQaPreviewBuild, qaPreviewHomeIsolated, QA_PREVIEW_PORT, QA_PREVIEW_PROFILE } from "./main/qa-preview";
import { createCloudAgentProxy } from "./main/cloud-agent-proxy";
import { installCloudCpProxy } from "./main/cloud-cp-proxy";
import { DEFAULT_POSTHOG_HOST, DEFAULT_POSTHOG_PROJECT_KEY } from "./shared/posthog-config";
import { buildTelemetryBootstrap, rendererTelemetryEnabled } from "./shared/telemetry";
import {
	TELEMETRY_CLEAR_RENDERER_QUEUES_CHANNEL,
	TELEMETRY_POLICY_CHANGED_CHANNEL,
	TELEMETRY_RENDERER_QUEUES_CLEARED_CHANNEL,
	telemetryPolicyRetryable,
	type TelemetryPolicyView,
} from "./shared/telemetry-policy";
import {
	createBrowserViewHost,
	shouldHandleAppShortcutInBrowserContext,
	type BrowserViewHost,
	type BrowserRuntimeState,
} from "./main/browser-view-host";
import { createBrowserCloseDiagnostics } from "./main/browser-close-diagnostics";
import { createBrowserProfileStore } from "./main/browser-profile-store";
import { BrowserHistoryStore } from "./main/browser-history-store";
import { createAwakeDownloadBridge } from "./main/awake-download-bridge";
import { createBrowserDownloadManager } from "./main/browser-download-manager";
import { registerChatImageIpc } from "./main/chat-image-ipc";
import { BrowserProfileImportService } from "./main/browser-profile-import";
import {
	registerBrowserProfileIpc,
	type BrowserProfileIpc,
	type BrowserProfileMenuItem,
} from "./main/browser-profile-ipc";
import type { BrowserProfileMenuInput } from "./shared/browser-profiles";
import { createWindowComposition, type WindowComposition } from "./main/window-composition";
import { AgentBrowserRuntime } from "./main/agent-browser-runtime";
import { sameBrowserRuntimeIdentity, type BrowserRuntimeIdentity } from "./main/browser-runtime-identity";
import { connectSupervisor, type SupervisorLinkHandle } from "./main/supervisor-link";
import {
	BROWSER_RUNTIME_DISCONNECTED,
	connectBrowserRuntime,
	type BrowserRuntimeLinkHandle,
} from "./main/browser-runtime-link";
import { resolveBrowserRuntimeToken } from "./main/browser-runtime-token";
import { checkRender, measureRender } from "./main/render-check";
import { keepDaemonAlive, shouldLinkOnAttach } from "./main/daemon-owner";
import { planDaemonAutoRestart, daemonExitWasUngraceful } from "./main/daemon-auto-restart";
import { readProcessStartMs } from "./main/process-start";
import { readFirstRunLaunchSync, readMigrationState, updateMigration, writeAppStateMarker, type MigrationState } from "./main/app-state";
import { isAllowedAppExternalURL, openAllowedAppExternalURL } from "./main/external-open";
import {
	dockBounceType,
	loudNotificationsEnabled,
	needsHumanFeedback,
	shouldReplaceBounce,
	shouldSignalAttention,
	shouldToast,
	toastSilent,
	trayNotificationsDisabled,
} from "./shared/notification-signals";
import { buildLinuxAppMenuTemplate, buildMacAppMenuTemplate, buildWindowsAppMenuTemplate } from "./main/menu";
import { ancestorRepositorySetupWarning, resolveCheckedOutBranch, scanImportFolder } from "./main/import-folder-scan";
import { parseOpenFolderPathArg } from "./main/open-folder-arg";
import { createSshBridge, registerSshRead } from "./main/ssh-read";
import { shellInputWarning } from "./main/ssh-shell-input-warning";
import { createDesktopSshCatalogClient } from "./main/ssh-catalog-client";
import { registerDockerSnapshot } from "./main/docker-snapshot";
import { registerRemotesIpc, remotesFilePath } from "./main/remotes-main";
import { createLocalHostIdentity } from "./main/remote-request";
import { RemoteRegistry } from "./main/remote-registry";
import { startRemoteProxy } from "./main/remote-proxy";
import { AGENT_SWITCH_VISIBILITY_IPC_CHANNEL } from "./shared/agent-switch-observability";

// Globals injected at compile time by @electron-forge/plugin-vite.
declare const MAIN_WINDOW_VITE_DEV_SERVER_URL: string | undefined;
declare const MAIN_WINDOW_VITE_NAME: string;

const execFileAsync = promisify(execFile);

// Windows GUI launches (e.g. from a Start-menu/desktop shortcut) have no attached
// console, so process.stdout and process.stderr are dead pipes. The daemon-output
// console.log/console.error calls
// below then fail with EPIPE, and with no "error" listener that surfaces as an
// uncaught exception that crashes the main process. Swallow broken-pipe write
// errors on the std streams: a dropped log line is harmless, the crash is not.
const ignoreStdStreamError = (err: NodeJS.ErrnoException): void => {
	if (err.code === "EPIPE") return;
};
process.stdout.on("error", ignoreStdStreamError);
process.stderr.on("error", ignoreStdStreamError);

// The name shown in window titles, the menu bar, the dock, and the About panel.
// Packaged bundle and installer filenames are unchanged.
const qaPreview = isQaPreviewBuild();
const qaSshOnly = qaPreview && process.argv.includes("--ssh-only");
if (qaPreview && !qaPreviewHomeIsolated(os.homedir(), os.userInfo().homedir, process.env.AO_QA_PREVIEW_HOME)) {
	console.error("QA Preview requires an explicit isolated HOME (AO_QA_PREVIEW_HOME) outside the account home.");
	app.exit(1);
	throw new Error("QA Preview launch refused: HOME is not isolated.");
}
const APP_DISPLAY_NAME = qaPreview ? "SuperAO QA Preview" : "Orchestrator.inc";

// Must run before app ready so the About panel and default-menu role labels use it.
// Unpackaged runs get a distinct name so the dev window, dock menu, and About
// panel never impersonate the installed app (#3642).
app.setName(app.isPackaged ? APP_DISPLAY_NAME : `${APP_DISPLAY_NAME} (dev)`);

// Windows shows native toasts only when the app declares an AppUserModelID that
// matches its installer shortcut (the NSIS maker's appId). Without it,
// Notification.isSupported() still returns true but show() silently drops the
// toast, so notifications never appear. No-op on macOS/Linux.
if (process.platform === "win32") {
	app.setAppUserModelId("dev.agent-orchestrator.desktop");
}

// Escape hatch for hosts whose GPU driver stack crashes Chromium on startup
// (Linux/Wayland in practice, #3961). Chromium still runs a GPU process; what
// this drops is the vendor driver, falling the process back to Electron's
// bundled SwiftShader. There is no window yet when the crashes happen, so an
// in-app setting is unreachable and an env var is the only knob that works.
// Truthy allowlist mirrors keepDaemonAlive() so "off"/"no" cannot accidentally
// turn the GPU off. Must run before app ready — the call throws after that.
const disableGpu = process.env.AO_DISABLE_GPU?.trim().toLowerCase();
if (disableGpu === "1" || disableGpu === "true" || disableGpu === "yes" || disableGpu === "on") {
	app.disableHardwareAcceleration();
}

// Opt-in Desktop variant. Resolve the profile before Chromium, the app
// marker or the daemon can create any files. Keep dev and packaged separate.
const superAO = qaPreview || process.env.AO_SUPERAO === "1";
const superRoot = path.join(os.homedir(), ".ao", qaPreview ? QA_PREVIEW_PROFILE : "superao", ...(app.isPackaged ? [] : ["dev"]));
if (qaPreview) {
	// Never inherit a real AO's data directory, port or persistent daemon.
	process.env.AO_DATA_DIR = path.join(superRoot, "data");
	process.env.AO_RUN_FILE = path.join(superRoot, "running.json");
	process.env.AO_PORT = String(QA_PREVIEW_PORT);
	process.env.AO_KEEP_DAEMON = "off";
	delete process.env.AO_DAEMON_COMMAND;
	process.env.AO_TELEMETRY_EVENTS = "off";
	process.env.AO_TELEMETRY_REMOTE = "off";
	process.env.AO_TELEMETRY_METRICS = "off";
	process.env.AO_TELEMETRY_RENDERER = "off";
}
if (superAO) {
	process.env.AO_DATA_DIR = process.env.AO_DATA_DIR?.trim() || path.join(superRoot, "data");
	process.env.AO_RUN_FILE = process.env.AO_RUN_FILE?.trim() || path.join(superRoot, "running.json");
}

// Pin ALL Electron-owned state (Chromium cache, cookies, local/session storage,
// crash dumps) under the canonical AO home at ~/.ao instead of Electron's macOS
// default ~/Library/Application Support/<name>. Keeps the app's entire footprint
// inside ~/.ao alongside the daemon's data dir and running.json. sessionData and
// crashDumps derive from userData, so this one override reparents them all.
// Must run before app ready.
// Dev runs get their own profile under the same ~/.ao root: the packaged app
// keeps this directory open, and two Chromium instances sharing one profile
// corrupt its LevelDB stores. Mirrors how dev already isolates running.json and
// the daemon data dir into ~/.ao/dev.
// AO_DEV_ELECTRON_DIR overrides the dev profile location. The default dev path
// is shared by every checkout, and Chromium puts a singleton lock in a profile,
// so a second worktree's `npm run dev` loses requestSingleInstanceLock() and
// exits immediately. That is a real constraint for a tool built around parallel
// worktree sessions: two sessions could not both run the app. Packaged builds
// are deliberately NOT overridable — their profile is part of the install.
app.setPath(
	"userData",
	superAO ? path.join(superRoot, "electron") : app.isPackaged
		? path.join(os.homedir(), ".ao", "electron")
		: (process.env.AO_DEV_ELECTRON_DIR ?? path.join(os.homedir(), ".ao", "dev", "electron")),
);

// Resolve once against the launch cwd, before the daemon can chdir. The exact
// absolute value is shared by policy bootstrap and every daemon spawn.
const desktopLaunchWorkingDirectory = process.cwd();
const desktopDataDir = resolveDesktopDataDir(process.env, os.homedir(), desktopLaunchWorkingDirectory, app.isPackaged);
const superLaunchArgs = superAO
	? ["--superao", ...(readFirstRunLaunchSync(path.dirname(process.env.AO_RUN_FILE!), desktopDataDir) ? ["--superao-first-run"] : [])]
	: [];
if (qaSshOnly) superLaunchArgs.push("--superao-qa-ssh-only");
let telemetryPolicyController: DesktopTelemetryController | null = null;
let agentSwitchVisibilityController: AgentSwitchVisibilityController | null = null;
const trustedShellWebContents = new Map<number, WebContents>();
const pendingRendererQueuePurges = new Map<string, {
	senderId: number;
	contents: WebContents;
	resolve: () => void;
	reject: (error: Error) => void;
	timeout: ReturnType<typeof setTimeout>;
	onDestroyed: () => void;
}>();

function finishRendererQueuePurge(requestId: string, error?: Error): void {
	const pending = pendingRendererQueuePurges.get(requestId);
	if (!pending) return;
	pendingRendererQueuePurges.delete(requestId);
	clearTimeout(pending.timeout);
	pending.contents.removeListener("destroyed", pending.onDestroyed);
	if (error) pending.reject(error);
	else pending.resolve();
}

function requestRendererQueuePurge(contents: WebContents): Promise<void> {
	return new Promise((resolve, reject) => {
		const requestId = randomUUID();
		const onDestroyed = () => finishRendererQueuePurge(requestId, new Error("renderer destroyed before telemetry queue purge"));
		const timeout = setTimeout(() => finishRendererQueuePurge(requestId, new Error("renderer telemetry queue purge timed out")), 5_000);
		pendingRendererQueuePurges.set(requestId, { senderId: contents.id, contents, resolve, reject, timeout, onDestroyed });
		contents.once("destroyed", onDestroyed);
		try { contents.send(TELEMETRY_CLEAR_RENDERER_QUEUES_CHANNEL, { requestId }); }
		catch (error) { finishRendererQueuePurge(requestId, error instanceof Error ? error : new Error("renderer telemetry queue purge failed")); }
	});
}

async function clearRendererTelemetryQueues(): Promise<void> {
	const liveShells = [...trustedShellWebContents.values()].filter((contents) => !contents.isDestroyed());
	await Promise.all(liveShells.map(requestRendererQueuePurge));
}

let mainWindow: BaseWindow | null = null;
let trayController: TrayController | null = null;
const trayLifecycle = createTrayLifecycle({
	getWindow: () => null,
	getContents: () => getShellWebContents(),
	getTrayController: () => trayController,
	focusWindow: () => focusMainWindow(),
	// trayNotificationLog is declared further down; every call lands after
	// module load, so the binding is initialized by then (#353).
	logNotification: (event, fields) => trayNotificationLog(event, fields),
});
// Icon/taskbar-shortcut folder drop, mirroring VS Code: relayed to the
// renderer's global drop handling so it opens the same create-project flow.
const OPEN_FOLDER_PATH_CHANNEL = "app:openFolderPath";
// Folder path from a cold-start launch (icon/shortcut drop while not running)
// whose renderer isn't mounted yet. Flushed once the shell signals readiness
// via TRAY_RENDERER_READY_CHANNEL — see the OPEN_FOLDER_PATH_CHANNEL handler.
let pendingFolderPath: string | null = null;
let daemonProcess: ChildProcess | null = null;
let daemonStoppingProcess: ChildProcess | null = null;
let daemonRestartAfterExitProcess: ChildProcess | null = null;
type DaemonAutoRestartIntent = { generation: number; crashedPid: number; runFilePresent: boolean; keepAlive: boolean };
let daemonAutoRestartExits: number[] = [];
let daemonAutoRestartTimer: ReturnType<typeof setTimeout> | null = null;
let daemonAutoRestartGeneration = 0;
let daemonAutoRestartStandDown = false;
let daemonStartPromise: Promise<DaemonStatus> | null = null;
let daemonStartAutoRestartIntent: DaemonAutoRestartIntent | undefined;
let daemonStartEpoch = 0;
let daemonStatus: DaemonStatus = { state: "stopped" };
const awakeDownloads = createAwakeDownloadBridge({
 baseURL: () => daemonStatus.state === "ready" && daemonStatus.port ? `http://127.0.0.1:${daemonStatus.port}` : null,
 request: (url, init) => net.fetch(url, init),
});
app.once("will-quit", () => awakeDownloads.dispose());

let daemonAttachmentGeneration = 0;
let daemonOutput = "";
let browserViewHost: BrowserViewHost | null = null;
let browserProfileIpc: BrowserProfileIpc | null = null;
let browserProfileImporter: BrowserProfileImportService | null = null;
let windowComposition: WindowComposition | null = null;
const browserCleanupPromises = new Set<Promise<void>>();
let browserCleanupComplete = false;
let browserQuitRequested = false;
let createWindowPromise: Promise<void> | null = null;

const desktopQuit = createDesktopQuitController({
	cleanup: () => Promise.all([
		disposeAllBrowserViewHosts(),
		remoteRegistry.closeAll(),
		cloudAgentProxy.close(),
		telemetryPolicyController?.close() ?? Promise.resolve(),
	]),
	finish: () => {
		browserCleanupComplete = true;
		app.quit();
	},
	exit: () => app.exit(0),
	log: (error) => console.error("quit cleanup:", error),
});
let browserRuntimeLink: BrowserRuntimeLinkHandle | null = null;
let browserRuntimeLinkIdentity: BrowserRuntimeIdentity | null = null;
// One adopted-daemon replacement per launch; see handleBrowserRuntimeRejection.
let browserRuntimeRecoveryAttempted = false;
// Set when a recovery asks for a replacement and cleared once we own the daemon,
// so an ordinary later startup is not forced to retire it. See startDaemon.
let forceReplaceAdoptedRequested = false;
let keybindingOverrides: KeybindingOverrides = {};
let keybindingRecordingActive = false;
let closeShellTerminalShortcutEnabled = false;
let terminalFocused = false;
let terminalFontSizeFocused = false;
let chatDraftRisks: ChatDraftBoundaryKind[] = [];
let chatDraftDialog: ChatDraftDialogCopy | undefined;
let chatDraftQuitConfirmed = false;
let chatDraftWindowCloseConfirmed = false;
// Held for the app lifetime. Dropping it (on any exit) triggers daemon self-stop.
let supervisorLink: SupervisorLinkHandle | null = null;
// Guard: prevents stacking multiple flashFrame(true) calls when notifications arrive rapidly.
let isFlashing = false;
// macOS: the in-flight dock bounce, cancelled once the window regains focus
// so a "critical" bounce stops as soon as the user looks at the app. Held as
// one object so the id and its criticality can never drift apart; a pending
// critical bounce is not replaced by a later informational notification.
let pendingBounce: { id: number; critical: boolean } | null = null;
// Live mirror of the persisted `soundNotificationsEnabled` UI setting, kept in sync by the
// uiSettings:set handler so a toggle flip takes effect without an app restart.
let soundNotificationsEnabled = DEFAULT_UI_SETTINGS.soundNotificationsEnabled;
// Quiet-by-default notifications (fork); AO_NO_QUIET_NOTIFICATIONS=1 opts back
// into the upstream loud behavior. Read once at startup, shared with the
// renderer over IPC (the sandboxed renderer cannot read the env itself).
const notificationsLoud = loudNotificationsEnabled(process.env.AO_NO_QUIET_NOTIFICATIONS);
// Kill switch (fork) for the OS notification surface: AO_DISABLE_TRAY_NOTIFICATIONS=1
// mutes toasts, sounds, dock/taskbar attention and badges, and the tray
// attention count. In-app feeds keep recording events, and the tray icon with
// its Show/Quit menu stays (it owns the quit/restore flow). Read once at
// startup; no hot toggle.
const trayNotificationsOff = trayNotificationsDisabled(process.env.AO_DISABLE_TRAY_NOTIFICATIONS);

// Plays the bundled notification sound through the renderer (main has no
// audio output). `shell.beep()` is only the fallback for when no shell is
// alive to play it: on Linux it is a silent no-op for desktop-launched apps
// (Electron writes `\a` to /dev/console or /dev/tty, neither of which such an
// app can open), which is why the renderer owns playback (#5514).
function playNotificationSound(): void {
	const shellContents = getShellWebContents();
	if (shellContents && !shellContents.isDestroyed()) {
		shellContents.send("notifications:playSound");
		return;
	}
	shell.beep();
}

const isDev = !app.isPackaged;

// Dev mode uses a separate port and state subdirectory so it never collides with
// a concurrently running installed-app daemon. The subdir also isolates supervise.sock
// on Unix (backend derives it as dir(RunFilePath)/supervise.sock) and the named pipe
// on Windows (supervisorPipeFromRunFile derives it from the same dir basename).
const DEV_DAEMON_PORT = 3002;
const DEV_STATE_SUBDIR = "dev"; // ~/.ao/dev/

const RENDERER_SCHEME = "app";
const RENDERER_HOST = "renderer";
const RENDERER_ORIGIN = `${RENDERER_SCHEME}://${RENDERER_HOST}`;
const NATIVE_WINDOW_BACKGROUND_DARK = "#0c0c0e";
const NATIVE_WINDOW_BACKGROUND_LIGHT = "#fbfbfb";

function getShellWebContents(): WebContents | null {
	return windowComposition?.shellWebContents ?? null;
}

// Renderer-resolved sidebar colour. The shell root is transparent while a live
// browser page shows, so the native window background must match it or the
// gutters around the panels render in the fallback colour.
let rendererWindowBackground: string | null = null;
// macOS window transparency: the shell paints translucent surfaces and the
// native vibrancy material underneath blurs the desktop.
let windowTranslucent = false;
// What each window last received, so theme changes and resizes skip identical
// native calls. A new window (a Dock reopen) starts with no entry.
const appliedNativeBackground = new WeakMap<BaseWindow, { vibrancy: string | null; color: string }>();

/**
 * Keep vibrancy and the native background in sync after window/renderer
 * lifecycle changes, as well as theme updates. `force` re-applies both even
 * when unchanged: lifecycle events and each new shell document's translucency
 * request use it to recover native state that drifted.
 */
function syncNativeWindowBackground(force = false): void {
	if (!windowComposition || !mainWindow || mainWindow.isDestroyed()) return;
	const vibrancy = process.platform === "darwin" && windowTranslucent ? "under-window" : null;
	const color = windowTranslucent
		? "#00000000"
		: rendererWindowBackground ??
			(nativeTheme.shouldUseDarkColors ? NATIVE_WINDOW_BACKGROUND_DARK : NATIVE_WINDOW_BACKGROUND_LIGHT);
	const applied = appliedNativeBackground.get(mainWindow);
	if (process.platform === "darwin" && (force || applied?.vibrancy !== vibrancy)) {
		mainWindow.setVibrancy(vibrancy);
	}
	if (force || applied?.color !== color) mainWindow.setBackgroundColor(color);
	appliedNativeBackground.set(mainWindow, { vibrancy, color });
}

function resolvedDaemonDataDir(): string {
	const override = process.env.AO_DATA_DIR?.trim();
	if (override) return override;
	if (isDev) return path.join(os.homedir(), ".ao", DEV_STATE_SUBDIR, "data");
	return path.join(os.homedir(), ".ao", "data");
}

// Cursor Agent reads TERM_THEME at process start. The daemon applies it from
// this file when spawning a PTY. The renderer writes the resolved light/dark
// scheme here so it matches the xterm palette (not Electron nativeTheme alone).
function persistTerminalThemeHint(scheme: "light" | "dark"): void {
	const dir = resolvedDaemonDataDir();
	try {
		mkdirSync(dir, { recursive: true, mode: 0o750 });
		const target = path.join(dir, "terminal-theme");
		const temporary = `${target}.${process.pid}.tmp`;
		writeFileSync(temporary, `${scheme}\n`, { mode: 0o600 });
		renameSync(temporary, target);
	} catch (error) {
		console.warn("AO: unable to persist terminal theme hint", error);
	}
}

nativeTheme.on("updated", () => syncNativeWindowBackground());

// The packaged renderer is served from a custom standard scheme, not file://.
// A file:// page has the opaque "null" origin, which the daemon must never
// trust (every sandboxed iframe on any website also presents "null"), so its
// fetch/EventSource calls to the loopback API would be CORS-blocked.
// app://renderer is an origin only this app can present, so the daemon's CORS
// allowlist can name it. A standard scheme also makes the build's absolute
// asset URLs (/assets/…) and history-API routing resolve, which file:// breaks.
// codeCache lets V8 keep compiled bytecode for app:// scripts across launches;
// Chromium only does that for http(s) by default, so without it every launch
// recompiles the whole renderer bundle. Must run before app ready.
protocol.registerSchemesAsPrivileged([
	{
		scheme: RENDERER_SCHEME,
		privileges: { standard: true, secure: true, supportFetchAPI: true, codeCache: true },
	},
]);

// Only the app's single instance claims (or, for a loopback dev build,
// releases) the ao-app:// deep-link protocol used by WorkOS auth callbacks and
// billing returns: a second launch that is about to exit must not change it.
// See registerCloudProtocol. Must run before app.whenReady().
if (!app.requestSingleInstanceLock()) {
	app.exit(0);
} else {
	registerCloudProtocol();
}

// Maps app://renderer/<path> to the built renderer in dist/. Paths without a
// file extension are client-side routes and fall back to index.html (SPA).
function registerRendererProtocol(): void {
	const distRoot = path.join(__dirname, `../renderer/${MAIN_WINDOW_VITE_NAME}`);
	protocol.handle(RENDERER_SCHEME, async (request) => {
		const url = new URL(request.url);
		if (url.host !== RENDERER_HOST) {
			return new Response("Not found", { status: 404 });
		}
		const resolved = path.resolve(path.join(distRoot, decodeURIComponent(url.pathname)));
		if (resolved !== distRoot && !resolved.startsWith(distRoot + path.sep)) {
			return new Response("Forbidden", { status: 403 });
		}
		const target = path.extname(resolved) === "" ? path.join(distRoot, "index.html") : resolved;
		try {
			return await net.fetch(pathToFileURL(target).toString());
		} catch {
			return new Response("Not found", { status: 404 });
		}
	});
}

function rendererUrl(): string {
	if (typeof MAIN_WINDOW_VITE_DEV_SERVER_URL !== "undefined" && MAIN_WINDOW_VITE_DEV_SERVER_URL) {
		return MAIN_WINDOW_VITE_DEV_SERVER_URL;
	}

	return `${RENDERER_ORIGIN}/index.html`;
}

function preloadPath(): string {
	return path.join(__dirname, "preload.js");
}

function annotatePreloadPath(): string {
	return path.join(__dirname, "annotate-preload.js");
}

// Runtime window/taskbar icon for Linux and Windows. macOS ignores this and
// uses the .app bundle's .icns instead. Packaged: shipped via extraResource to
// resources/icon.png.
// Unpackaged runs return undefined so the dev window keeps Electron's default
// icon and never impersonates the installed app's taskbar/dock icon (#3642).
function windowIconPath(): string | undefined {
	if (!app.isPackaged) return undefined;
	const iconFile = process.platform === "win32" ? "icon.ico" : "icon.png";
	const candidate = path.join(process.resourcesPath, iconFile);
	if (existsSync(candidate)) return candidate;
	const fallback = path.join(process.resourcesPath, "icon.png");
	return existsSync(fallback) ? fallback : undefined;
}

// Electron 44 removed clipboard.writeImage in favour of the W3C-style
// ClipboardItem API; the browser host and chat images share this adapter.
function writeClipboardImage(image: Electron.NativeImage): Promise<void> {
	return clipboard.write([
		new ClipboardItem({ "image/png": new Blob([new Uint8Array(image.toPNG())], { type: "image/png" }) }),
	]);
}

function applyRuntimeAppIcon(): void {
	if (process.platform !== "darwin") return;
	// Unpackaged runs keep Electron's default dock icon so the dev window is
	// visually distinct from the installed app (#3642).
	if (!app.isPackaged) return;
	const iconPath = windowIconPath();
	if (!iconPath) return;
	const icon = nativeImage.createFromPath(iconPath);
	if (!icon.isEmpty()) {
		app.dock?.setIcon(icon);
	}
}

// BaseWindow has no ready-to-show event, so show the hidden window when the
// shell's document has loaded (or failed to), with a fallback so a renderer that
// never finishes cannot leave the app invisible. Anything that needs the window
// sooner (focusMainWindow, deep links, the dock) can still show it directly.
const WINDOW_SHOW_FALLBACK_MS = 2_500;

function showWhenRendererLoaded(window: BaseWindow, contents: WebContents): void {
	let shown = false;
	const show = () => {
		if (shown) return;
		shown = true;
		clearTimeout(fallback);
		if (window.isDestroyed() || window.isVisible()) return;
		window.show();
	};
	const fallback = setTimeout(show, WINDOW_SHOW_FALLBACK_MS);
	contents.once("did-finish-load", show);
	contents.once("did-fail-load", show);
}

function focusMainWindow(): void {
	if (!mainWindow) {
		createWindow();
		return;
	}
	if (mainWindow.isMinimized()) mainWindow.restore();
	mainWindow.show();
	mainWindow.focus();
}

function setDaemonStatus(nextStatus: DaemonStatus): void {
	if (nextStatus.state !== "ready" || daemonStatus.state !== "ready" || nextStatus.port !== daemonStatus.port || nextStatus.pid !== daemonStatus.pid) daemonAttachmentGeneration++;
	if (nextStatus.state !== "ready") disposeBrowserRuntimeLink();
	daemonStatus = nextStatus;
	getShellWebContents()?.send("daemon:status", daemonStatus);
	if (nextStatus.state === "ready" && browserViewHost) {
		establishBrowserRuntimeLink();
	}
}

const MAX_DAEMON_OUTPUT_CHARS = 12_000;

function appendDaemonOutput(text: string): void {
	daemonOutput = (daemonOutput + text).slice(-MAX_DAEMON_OUTPUT_CHARS);
	const nextStatus = refreshSlowDaemonStartupDetails(daemonStatus, daemonOutput);
	if (nextStatus !== daemonStatus) setDaemonStatus(nextStatus);
}

// Durable daemon log writer lives in ./main/daemon-log; this file only decides
// where the log goes (dev keeps its own under ~/.ao/dev/) and which child owns
// the current generation.
let daemonLogChild: ChildProcess | undefined;

function daemonLogPath(): string {
	return path.join(os.homedir(), ".ao", ...(isDev ? [DEV_STATE_SUBDIR] : []), "daemon.log");
}

// Same convention as the daemon log: dev keeps its own copy under ~/.ao/dev/.
// Deliberately not redirected by AO_DATA_DIR, so the path is predictable when
// a crash report has to be found by hand.
function rendererCrashLogPath(): string {
	return path.join(os.homedir(), ".ao", ...(isDev ? [DEV_STATE_SUBDIR] : []), "renderer-crashes.jsonl");
}

// Menu installed on Windows where the native menu bar is hidden. The bar stays
// out of sight, but the roles keep their accelerators alive (Reload, zoom, full
// screen, edit commands). DevTools uses the AO browser toggle so the focused
// Browser panel opens the same native Chromium surface as the toolbar.
// Open DevTools for whatever is actually focused. Electron's built-in
// toggleDevTools role assumes focus is on the BrowserWindow; in AO it is usually
// on a WebContentsView, where that role crashes the main process. Everything
// that toggles DevTools goes through here instead.
function toggleDevToolsForFocusedSurface(): void {
	const fallback = () => getShellWebContents()?.toggleDevTools();
	const host = browserViewHost;
	if (!host) {
		fallback();
		return;
	}
	void host.toggleDevToolsForLastFocused().then((state) => {
		if (!state) fallback();
	}).catch(fallback);
}

function buildWindowsAppMenu(): Menu {
	return Menu.buildFromTemplate(buildWindowsAppMenuTemplate(toggleDevToolsForFocusedSurface));
}

// Menu installed on Linux where the native menu bar is hidden by default.
// The role-based menu preserves standard accelerators (Reload, DevTools, zoom,
// full screen, edit commands) while routing DevTools through AO's guarded handler.
function buildLinuxAppMenu(): Menu {
	return Menu.buildFromTemplate(
		buildLinuxAppMenuTemplate(() => {
			void toggleAppDevTools(browserViewHost, getShellWebContents);
		}),
	);
}

async function disposeBrowserViewHost(): Promise<void> {
	const host = browserViewHost;
	browserViewHost = null;
	const profileIpc = browserProfileIpc;
	browserProfileIpc = null;
	profileIpc?.dispose();
	const profileImporter = browserProfileImporter;
	browserProfileImporter = null;
	if (!host && !profileImporter) return;
	const cleanup = Promise.resolve()
		.then(async () => {
			await profileImporter?.dispose();
			await host?.dispose();
		})
		.catch((error) => {
			console.error("browser host cleanup failed:", error);
		});
	browserCleanupPromises.add(cleanup);
	void cleanup.then(
		() => browserCleanupPromises.delete(cleanup),
		() => browserCleanupPromises.delete(cleanup),
	);
	await cleanup;
}

function browserProfileStateDir(): string {
	const runFile = runFilePath();
	return path.dirname(runFile ?? path.join(os.homedir(), ".ao", "running.json"));
}

async function clearElectronBrowserProfileData(partition: string): Promise<void> {
	const browserSession = session.fromPartition(partition);
	await Promise.all([browserSession.clearStorageData(), browserSession.clearCache()]);
}

async function disposeAllBrowserViewHosts(): Promise<void> {
	for (;;) {
		if (browserViewHost) await disposeBrowserViewHost();
		const pending = [...browserCleanupPromises];
		if (pending.length === 0 && !browserViewHost) return;
		if (pending.length > 0) await Promise.all(pending);
	}
}

async function createWindowInternal(): Promise<void> {
	await disposeAllBrowserViewHosts();
	const agentBrowserRuntime = new AgentBrowserRuntime({
		binaryPath: resolveAgentBrowserBinaryPath(),
		// Agent Browser creates Unix sockets below each run root. Keep this base
		// deliberately short so the namespace/session suffix stays below macOS's
		// 103-byte sockaddr_un limit; all AO state remains under ~/.ao.
		dataDir: path.join(os.homedir(), ".ao", ...(app.isPackaged ? ["br"] : ["dev", "br"])),
		log: (message) => console.log(`AO: ${message}`),
	});
	await agentBrowserRuntime.prepare();
	if (browserQuitRequested) {
		await agentBrowserRuntime.dispose();
		return;
	}
	const browserProfileStore = await createBrowserProfileStore({ stateDir: browserProfileStateDir() });
	const browserHistoryStore = new BrowserHistoryStore({ stateDir: browserProfileStateDir() });
	const profileImporter = new BrowserProfileImportService({
		stateDir: browserProfileStateDir(),
		profileStore: browserProfileStore,
		historyStore: browserHistoryStore,
		fromPartition: (partition) => session.fromPartition(partition),
	});
	await profileImporter.initialize();
	const windowOptions: Electron.BaseWindowConstructorOptions = {
		width: 1320,
		height: 860,
		minWidth: 960,
		minHeight: 640,
		title: app.isPackaged ? APP_DISPLAY_NAME : `${APP_DISPLAY_NAME} (dev)`,
		icon: windowIconPath(),
		backgroundColor: NATIVE_WINDOW_BACKGROUND_DARK,
		// Shown once the renderer has loaded (showWhenRendererLoaded below), so the
		// first thing on screen is the app instead of an empty native frame.
		show: false,
		// Windows goes frameless and the renderer paints the whole titlebar,
		// including custom min/max/close controls. macOS keeps the inset
		// traffic-light chrome, and Linux uses standard frame decorations.
		...(process.platform === "win32"
			? {
					titleBarStyle: "hidden" as const,
					// Hide the native menu bar. A role-based menu is still installed (for
					// accelerators) below; the visible menu is painted by WindowTitlebar.
					autoHideMenuBar: true,
				}
			: process.platform === "linux"
				? {
						// Auto-hide the native menu bar strip. Accelerators stay active
						// via the application menu; pressing Alt reveals the menu bar.
						autoHideMenuBar: true,
					}
				: {
						titleBarStyle: "hiddenInset" as const,
						// Window transparency: an opaque window keeps Chromium's compositor
						// opaque, hiding the vibrancy view. Transparent windows still paint
						// the theme colour via setBackgroundColor unless window transparency
						// is enabled in Appearance.
						transparent: true,
						// Keep the window-transparency blur vivid when the window loses focus.
						visualEffectState: "active" as const,
						// Center on the shared header; zoom/resize synchronization follows below.
						trafficLightPosition: { x: MAC_WINDOW_BUTTON_X, y: MAC_TRAFFIC_LIGHT_ROW_HEIGHT / 2 - MAC_WINDOW_BUTTON_RADIUS },
					}),
	};
	mainWindow = new BaseWindow(windowOptions);
	const composition = createWindowComposition({
		mainWindow,
		WebContentsView,
		preload: preloadPath(),
		platform: process.platform,
		additionalArguments: [...superLaunchArgs, ...rightPanelPreloadArgs(process.env), ...linksExternalPreloadArgs(process.env), ...terminalReadOnlyPreloadArgs(process.env)],
		hasLivePageBelow: () => browserViewHost?.hasVisiblePanel() ?? false,
	});
	windowComposition = composition;
	syncNativeWindowBackground(true);
	const shellWebContents = getShellWebContents();
	if (!shellWebContents) throw new Error("AO shell WebContents was not created");
	trustedShellWebContents.set(shellWebContents.id, shellWebContents);
	agentSwitchVisibilityController?.registerWindow(shellWebContents.id);
	shellWebContents.once("destroyed", () => {
		trustedShellWebContents.delete(shellWebContents.id);
		agentSwitchVisibilityController?.destroyWindow(shellWebContents.id);
	});

	// On Windows the app paints its own title bar (WindowTitlebar), so the native
	// menu bar is hidden (autoHideMenuBar above). The role-based menu is still
	// installed so its accelerators keep working and act on the focused pane;
	// setMenuBarVisibility(false) keeps the strip itself out of view. macOS gets
	// an explicit menu so DevTools avoids Electron's unsafe built-in role; Linux
	// installs the role-based menu so accelerators and guarded DevTools work,
	// while autoHideMenuBar and setMenuBarVisibility(false) hide the menu strip.
	if (process.platform === "win32") {
		Menu.setApplicationMenu(buildWindowsAppMenu());
		mainWindow.setMenuBarVisibility(false);
	} else if (process.platform === "darwin") {
		Menu.setApplicationMenu(
			Menu.buildFromTemplate(
				buildMacAppMenuTemplate(() => {
					const fallback = () => getShellWebContents()?.toggleDevTools();
					const host = browserViewHost;
					if (!host) {
						fallback();
						return;
					}
					void host.toggleDevToolsForLastFocused().then((state) => {
						if (!state) fallback();
					}).catch(fallback);
				}),
			),
		);
	} else if (process.platform === "linux") {
		Menu.setApplicationMenu(buildLinuxAppMenu());
		mainWindow.setMenuBarVisibility(false);
	}

	// Harden navigation: never let renderer/terminal content open in-app windows or
	// navigate the privileged window away from the app origin. External links go to
	// the OS browser. Keep this in place before exposing any daemon output to the renderer.
	shellWebContents.setWindowOpenHandler(({ url }) => {
		if (isAllowedAppExternalURL(url)) {
			void shell.openExternal(url);
		}
		return { action: "deny" };
	});

	shellWebContents.on("will-navigate", (event, url) => {
		if (url !== shellWebContents.getURL()) {
			event.preventDefault();
		}
	});

	shellWebContents.on("will-frame-navigate", (event) => {
		if (event.isMainFrame || !event.frame) return;
		// The app moving its own frame (to the daemon's new port, or to an
		// artifact's inline origin) is not the page navigating away.
		const app = shellWebContents.mainFrame;
		if (event.initiator?.processId === app.processId && event.initiator.routingId === app.routingId) return;
		if (blocksRenderFrameNavigation(event.frame.url, event.url)) event.preventDefault();
	});

	// Agent pages framed in the chat (renders, HTML artifacts) stay off this
	// computer and its network, as the render check's window does: they may
	// load public addresses and their own files. A request is judged by the
	// nearest agent page around its frame; the app's own pass untouched. Pages
	// cannot start workers (their CSP has worker-src 'none'), whose requests
	// carry no frame.
	const blockedPageHosts = new Set<string>();
	shellWebContents.session.webRequest.onBeforeRequest((details, callback) => {
		// Loading an agent page into a frame is always allowed: the page's own
		// CSP sandboxes it, and it is judged by its own rule from then on.
		if (details.resourceType === "subFrame" && isAgentPageUrl(details.url)) return callback({});
		let pageUrl: string | undefined;
		try {
			for (let frame = details.frame; frame && !pageUrl; frame = frame.parent) {
				if (isAgentPageUrl(frame.url)) pageUrl = frame.url;
			}
		} catch {
			// The frame went away mid-request; nothing of its page is left to load.
		}
		if (!pageUrl) return callback({});
		void agentPageRequestAllowed(details.url, pageUrl).then(
			(allowed) => {
				if (!allowed) {
					const host = URL.canParse(details.url) ? new URL(details.url).host : details.url.slice(0, 80);
					if (blockedPageHosts.size < 100 && !blockedPageHosts.has(host)) {
						blockedPageHosts.add(host);
						console.warn(`AO: blocked an agent page request to ${host}`);
					}
				}
				callback({ cancel: !allowed });
			},
			() => callback({ cancel: true }),
		);
	});

	shellWebContents.on("will-prevent-unload", (event) => {
		if (
			chatDraftRisks.length > 0 &&
			(chatDraftQuitConfirmed ||
				chatDraftWindowCloseConfirmed ||
				confirmUnsafeChatDraftLeave(chatDraftRisks, (options) => dialog.showMessageBoxSync(options), chatDraftDialog))
		) {
			// Electron uses preventDefault here to ignore beforeunload and continue
			// leaving.
			event.preventDefault();
			return;
		}
	});

	mainWindow.on("close", (event) => {
		const preventClose = shouldPreventUnsafeChatDraftClose(
			chatDraftRisks,
			chatDraftQuitConfirmed || chatDraftWindowCloseConfirmed,
			(options) => dialog.showMessageBoxSync(options),
			chatDraftDialog,
		);
		if (preventClose) {
			event.preventDefault();
			return;
		}
		if (chatDraftRisks.length > 0) chatDraftWindowCloseConfirmed = true;
	});

	// Application shortcuts are handled here so they fire no matter which web
	// contents holds focus — the shell renderer, xterm's helper textarea, or a
	// browser-preview view (wired per-view in the browser host).
	const isMac = process.platform === "darwin";
	attachAppShortcuts(
		shellWebContents,
		isMac,
		shellWebContents,
		false,
		() => keybindingOverrides,
		() => keybindingRecordingActive,
		(id, chord) =>
			!browserViewHost?.isLastUsedBrowser() ||
			shouldHandleAppShortcutInBrowserContext(id, chord, isMac),
		(id) => {
			if (id !== "toggle-browser-devtools") return;
			void toggleAppDevTools(browserViewHost, getShellWebContents);
		},
		() => terminalFocused,
		() => terminalFontSizeFocused,
	);

	browserViewHost = createBrowserViewHost({
		onTabCloseFailure: createBrowserCloseDiagnostics(browserProfileStateDir(), app.getVersion()),
		// Agent tabs: only a connected host's or a cloud session's own
		// agent-browser viewer may report the remote page a Browser tab shows.
		isAgentBrowserUrl: (url) => remoteRegistry.isAgentBrowserUrl(url) || cloudAgentProxy.isAgentBrowserUrl(url),
		mainWindow,
		shellWebContents,
		ipcMain,
		shell,
		WebContentsView,
		annotatePreloadPath: annotatePreloadPath(),
		rendererOrigin: new URL(rendererUrl()).origin,
		isMac,
		getKeybindingOverrides: () => keybindingOverrides,
		isKeybindingRecording: () => keybindingRecordingActive,
		agentBrowserRuntime,
		isCloseShellTerminalShortcutEnabled: () => closeShellTerminalShortcutEnabled,
		browserProfileStore,
		browserHistoryStore,
		browserDownloadManager: createBrowserDownloadManager({
			downloadsDirectory: app.getPath("downloads"),
			historyPath: path.join(desktopDataDir, "browser-downloads.json"),
			shell,
			notify: (state) => { awakeDownloads.update(state); shellWebContents.send("browser:downloadsChanged", state); },
		}),
		clearBrowserProfileData: clearElectronBrowserProfileData,
		clipboard: { writeImage: writeClipboardImage },
		onNativeViewAdded: () => windowComposition?.restackShell(),
	});
	browserProfileImporter = profileImporter;
	browserProfileIpc = registerBrowserProfileIpc({
		ipcMain,
		shellWebContents,
		mainWindow,
		store: browserProfileStore,
		importer: profileImporter,
		host: browserViewHost,
		buildMenu: (items: BrowserProfileMenuItem[]) => {
			const menu = Menu.buildFromTemplate(items as Electron.MenuItemConstructorOptions[]);
			return { popup: (options) => menu.popup(options as Electron.PopupOptions) };
		},
		confirmSwitch: async (labels: BrowserProfileMenuInput["labels"]) => {
			const result = await dialog.showMessageBox({
				type: "warning",
				title: labels.switchTitle,
				message: labels.switchMessage,
				detail: labels.switchDetail,
				buttons: [labels.cancel, labels.confirm],
				defaultId: 0,
				cancelId: 0,
			});
			return result.response === 1;
		},
		reportSwitchFailure: (message, labels) => {
			if (!mainWindow || mainWindow.isDestroyed()) return;
			void dialog.showMessageBox(mainWindow, {
				type: "error",
				title: labels.switchTitle,
				message,
			}).catch((error) => console.error("browser profile error dialog failed:", error));
		},
	});
	if (daemonStatus.state === "ready") establishBrowserRuntimeLink();

	showWhenRendererLoaded(mainWindow, shellWebContents);
	void shellWebContents.loadURL(rendererUrl());

	if (isDev && process.env.AO_OPEN_DEVTOOLS === "1") {
		shellWebContents.once("did-frame-finish-load", () => {
			shellWebContents.openDevTools({ mode: "detach" });
		});
	}

	// Resizes fire per frame, so they only push what changed; show, restore,
	// reload and zoom re-apply the native background in full.
	const syncWindowChrome = (force = true) => {
		if (!mainWindow || shellWebContents.isDestroyed()) return;
		syncNativeWindowBackground(force);
		if (process.platform === "darwin") syncMacWindowButtons(mainWindow, shellWebContents);
		shellWebContents.send("window:zoom", shellWebContents.getZoomFactor());
	};
	// Resize/zoom and fullscreen exit can reset AppKit's button placement.
	mainWindow.on("resize", () => syncWindowChrome(false));
	mainWindow.on("show", () => syncWindowChrome());
	mainWindow.on("restore", () => syncWindowChrome());
	shellWebContents.on("did-finish-load", () => syncWindowChrome());
	shellWebContents.on("zoom-changed", () => setTimeout(syncWindowChrome, 0));

	// Native fullscreen removes the traffic-light horizontal reserve, while
	// the renderer keeps the same header height and navigation centerline.
	const pushFullScreen = () => {
		if (!mainWindow) return;
		syncNativeWindowBackground(true);
		getShellWebContents()?.send("window:fullscreen", mainWindow.isFullScreen());
	};
	const pushMaximized = () => {
		if (!mainWindow) return;
		getShellWebContents()?.send("window:maximized", mainWindow.isMaximized());
	};
	mainWindow.on("enter-full-screen", pushFullScreen);
	mainWindow.on("leave-full-screen", () => {
		syncWindowChrome();
		pushFullScreen();
	});
	mainWindow.on("maximize", pushMaximized);
	mainWindow.on("unmaximize", pushMaximized);
	// The native browser preview's bounds are entirely renderer-driven (measured
	// from a placeholder DOM node via ResizeObserver/window "resize"). An
	// OS-level window move, resize, or maximize toggle does not reliably fire
	// those DOM signals on every platform/window manager, which leaves the
	// WebContentsView painted at stale bounds. Forward these window events so
	// the renderer can re-measure and re-send bounds regardless of whether its
	// own listeners fired.
	const pushRemeasure = () => {
		getShellWebContents()?.send("window:remeasure");
	};
	mainWindow.on("resize", pushRemeasure);
	mainWindow.on("move", pushRemeasure);
	mainWindow.on("maximize", pushRemeasure);
	mainWindow.on("unmaximize", pushRemeasure);
	mainWindow.on("blur", () => {
		keybindingRecordingActive = false;
	});
	shellWebContents.on("render-process-gone", () => {
		keybindingRecordingActive = false;
		terminalFocused = false;
		terminalFontSizeFocused = false;
	});
	shellWebContents.on("did-start-loading", () => {
		terminalFocused = false;
		terminalFontSizeFocused = false;
		trayLifecycle.clear();
	});
	shellWebContents.on("render-process-gone", () => trayLifecycle.clear());

	mainWindow.on("closed", () => {
		chatDraftRisks = [];
		chatDraftDialog = undefined;
		chatDraftQuitConfirmed = false;
		chatDraftWindowCloseConfirmed = false;
		disposeBrowserRuntimeLink();
		keybindingRecordingActive = false;
		if (windowComposition === composition) windowComposition = null;
		void disposeBrowserViewHost()
			.finally(() => {
				composition.dispose();
			})
			.catch((error) => {
				console.error("AO: window teardown failed:", error);
			});
		mainWindow = null;
		// Drop any pending dock bounce with the window it was attached to: its
		// focus listener died with the window, so leaving the id set would make
		// the next bounce skip attaching one to the replacement window.
		cancelDockBounce();
		trayLifecycle.clearPendingTarget();
	});
}

function createWindow(): Promise<void> {
	if (createWindowPromise) return createWindowPromise;
	// A background quit hid the Dock icon; bring it back with the window.
	void app.dock?.show();
	const pending = createWindowInternal();
	createWindowPromise = pending;
	void pending.then(
		() => {
			if (createWindowPromise === pending) createWindowPromise = null;
		},
		() => {
			if (createWindowPromise === pending) createWindowPromise = null;
		},
	);
	return pending;
}

function resolveAgentBrowserBinaryPath(): string {
	const override = process.env.AO_AGENT_BROWSER_PATH?.trim();
	if (override) return path.resolve(override);
	const binary = process.platform === "win32" ? "agent-browser.exe" : "agent-browser";
	return app.isPackaged
		? path.join(process.resourcesPath, "agent-browser", binary)
		: path.join(app.getAppPath(), "agent-browser", binary);
}

// How long the supervisor waits for the daemon to confirm its bound port (via
// the listen log line or running.json). A daemon that cannot confirm startup in
// this window is reported with its captured output instead of being treated as
// ready on an assumed port.
const PORT_DISCOVERY_TIMEOUT_MS = 30_000;
const DAEMON_RESTART_STOP_TIMEOUT_MS = 5_000;
const RUN_FILE_POLL_MS = 300;
// Ownership-replace shutdown budgets (gracefullyReplaceDaemonForBrowser): the
// fast window for the common quick exit, then a total budget that outlasts any
// real daemon teardown before SIGKILL escalation.
const DAEMON_REPLACE_SHUTDOWN_WINDOW_MS = 8_000;
const DAEMON_REPLACE_TOTAL_BUDGET_MS = 60_000;
const DAEMON_REPLACE_KILL_WINDOW_MS = 2_000;
const DAEMON_REPLACE_POLL_MS = 200;
// Accept run-files stamped slightly before our spawn timestamp: the daemon's
// clock reading and ours race within normal scheduling jitter.
const RUN_FILE_FRESHNESS_SKEW_MS = 2_000;
const DAEMON_PROBE_TIMEOUT_MS = 2_000;

function runFilePath(): string | null {
	if (process.env.AO_RUN_FILE) return process.env.AO_RUN_FILE;
	if (isDev) return path.join(os.homedir(), ".ao", DEV_STATE_SUBDIR, "running.json");
	return defaultRunFilePath(process.platform, process.env, os.homedir());
}

function editorStateDir(): string {
	const runFile = runFilePath();
	if (!runFile) throw new Error("AO state directory is not available.");
	return path.dirname(runFile);
}

// Tagged so the renderer reads these as "couldn't check" rather than "the worktree is gone".
const workspaceCheckUnavailable = (message: string) =>
	Object.assign(new Error(message), { code: "SERVICE_UNAVAILABLE" });

// Reads one absolute session path from the loopback-only desktop routes.
async function fetchDesktopSessionPath(
	sessionId: string,
	route: "workspace" | "artifacts",
	field: "workspacePath" | "artifactDir",
	unavailableMessage: string,
): Promise<string> {
	if (daemonStatus.state !== "ready" || !daemonStatus.port) {
		throw workspaceCheckUnavailable("AO daemon is not ready.");
	}
	const controller = new AbortController();
	const timer = setTimeout(() => controller.abort(), DAEMON_PROBE_TIMEOUT_MS);
	try {
		const response = await net.fetch(
			`http://127.0.0.1:${daemonStatus.port}/api/v1/desktop/sessions/${encodeURIComponent(sessionId)}/${route}`,
			{ signal: controller.signal },
		).catch((error: unknown) => {
			if (error instanceof Error && error.name === "AbortError") throw error;
			throw workspaceCheckUnavailable("AO daemon is not reachable.");
		});
		const body = await response.json().catch((error: unknown) => {
			if (response.status >= 500) throw workspaceCheckUnavailable("AO daemon is not ready.");
			throw error;
		}) as Record<string, unknown>;
		if (!response.ok) {
			const message = typeof body.message === "string" ? body.message : unavailableMessage;
			throw Object.assign(new Error(message), typeof body.code === "string" ? { code: body.code } : {});
		}
		const sessionPath = body[field];
		if (typeof sessionPath !== "string" || !path.isAbsolute(sessionPath)) {
			throw new Error(unavailableMessage);
		}
		return sessionPath;
	} catch (error) {
		if (error instanceof Error && error.name === "AbortError") {
			throw workspaceCheckUnavailable("Timed out while resolving the session workspace.");
		}
		throw error;
	} finally {
		clearTimeout(timer);
	}
}

function resolveSessionWorkspaceForDesktop(sessionId: string): Promise<string> {
	return fetchDesktopSessionPath(sessionId, "workspace", "workspacePath", "Session workspace is not available.");
}

// The daemon owns each session's artifact directory, which can live outside
// this app's data dir when the daemon runs with its own AO_DATA_DIR.
function resolveSessionArtifactDirForDesktop(sessionId: string): Promise<string> {
	return fetchDesktopSessionPath(sessionId, "artifacts", "artifactDir", "This session has no artifacts folder yet.");
}

const editorHandoff = createEditorHandoff({
	platform: process.platform,
	env: process.env,
	homeDir: os.homedir(),
	resolveWorkspace: resolveSessionWorkspaceForDesktop,
	resolveArtifactDir: resolveSessionArtifactDirForDesktop,
	readPreference: async () => (await readEditorSettings(editorStateDir())).preferredEditorId,
	writePreference: async (editorId) => {
		await writeEditorPreference(editorStateDir(), editorId);
	},
	launch: (command, args, cwd) => launchCommand(command, args, cwd),
	openDirectory: async (workspacePath) => {
		const error = await shell.openPath(workspacePath);
		if (error) throw new Error(error);
	},
	revealPath: async (filePath) => {
		if (!(await stat(filePath).catch(() => undefined))) throw new Error(`${filePath} does not exist`);
		shell.showItemInFolder(filePath);
	},
	realPath: (candidatePath) => realpath(candidatePath),
	copyText: (text) => clipboard.writeText(text),
	discoverTerminalApps: discoverMacTerminalApps,
	readIcon: async (appPath) => (await app.getFileIcon(appPath, { size: "normal" })).toDataURL(),
	logError: (message, error) => console.error(message, error),
});

// How long to wait for the login shell to print its env before giving up. A
// misconfigured rc that blocks (or a slow nvm/pyenv chain) must not hang startup;
// the daemon then falls back to the static PATH floor.
const SHELL_ENV_TIMEOUT_MS = 3_000;

// The login-shell env resolved once at startup (see docs/daemon-environment.md),
// or null when the probe failed/timed out. Read synchronously by daemonEnv().
let cachedShellEnv: Record<string, string> | null = null;
// Memoize the in-flight resolution so concurrent/repeat awaits are cheap.
let shellEnvPromise: Promise<void> | null = null;
let terminalShellPreference: TerminalShellPreference = { ...DEFAULT_TERMINAL_SHELL };
const configuredLoginShell = process.platform === "darwin" ? (os.userInfo().shell ?? undefined) : undefined;

// Telemetry defaults stamped on the daemon env on every platform; explicit env
// always wins.
//
// Unpackaged builds keep local event recording but never export to PostHog: a
// dev loop or a CI job driving the real app would otherwise bill production
// events and inflate install/DAU counts. Set AO_TELEMETRY_REMOTE explicitly to
// exercise the export path from a dev build.
function telemetryOverrides(): Record<string, string> {
	return {
		AO_TELEMETRY_EVENTS: process.env.AO_TELEMETRY_EVENTS ?? "on",
		AO_TELEMETRY_REMOTE: process.env.AO_TELEMETRY_REMOTE ?? (isDev ? "off" : "posthog"),
		AO_TELEMETRY_POSTHOG_KEY: process.env.AO_TELEMETRY_POSTHOG_KEY ?? DEFAULT_POSTHOG_PROJECT_KEY,
		AO_TELEMETRY_POSTHOG_HOST: process.env.AO_TELEMETRY_POSTHOG_HOST ?? DEFAULT_POSTHOG_HOST,
		// The daemon binary has no version of its own that release tooling sets,
		// so without this every daemon event lands unattributable to a release.
		AO_TELEMETRY_APP_VERSION: process.env.AO_TELEMETRY_APP_VERSION ?? app.getVersion(),
		// Kill switch: forwarded so a noisy stream can be silenced by env on an
		// install that already exists, without shipping a new build.
		...(process.env.AO_TELEMETRY_DISABLED_EVENTS
			? { AO_TELEMETRY_DISABLED_EVENTS: process.env.AO_TELEMETRY_DISABLED_EVENTS }
			: {}),
	};
}

// The login-shell env probe; see main/login-shell-runner.ts for why it runs
// in its own process group.
const runLoginShell: ShellRunner = createLoginShellRunner(SHELL_ENV_TIMEOUT_MS);

function lookupWindowsExecutable(candidate: string): string | null {
	const trimmed = candidate.trim().replace(/^"|"$/g, "");
	if (!trimmed) return null;
	const hasDirectory = trimmed.includes("\\") || trimmed.includes("/") || path.isAbsolute(trimmed);
	const candidates = hasDirectory
		? [trimmed]
		: (process.env.PATH ?? process.env.Path ?? "")
				.split(path.delimiter)
				.filter(Boolean)
				.map((directory) => path.join(directory, trimmed));
	for (const resolved of candidates) {
		if (existsSync(resolved)) return resolved;
	}
	return null;
}

// Resolve the login-shell env once and cache it. On Windows the selected
// terminal shell is used for the probe too, so shell profiles and PATH exports
// stay consistent between standalone terminals and daemon startup.
function ensureShellEnv(): Promise<void> {
	if (qaPreview) return Promise.resolve(); // do not source the real login shell in local QA
	if (!shellEnvPromise) {
		if (process.platform === "win32") {
			const probe =
				resolveWindowsShellProbe(terminalShellPreference, process.env, lookupWindowsExecutable) ??
				resolveWindowsShellProbe(DEFAULT_TERMINAL_SHELL, process.env, lookupWindowsExecutable);
			if (!probe) {
				shellEnvPromise = Promise.resolve();
				cachedShellEnv = null;
				return shellEnvPromise;
			}
			shellEnvPromise = resolveShellEnvWithSpec(probe, runLoginShell).then((resolved) => {
				cachedShellEnv = resolved;
				if (!resolved) {
					console.error("AO: could not read the login-shell environment; falling back to the process environment.");
				}
			});
			return shellEnvPromise;
		}
		shellEnvPromise = resolveShellEnv(process.env, runLoginShell, configuredLoginShell).then((resolved) => {
			cachedShellEnv = resolved;
			if (!resolved) {
				console.error("AO: could not read the login-shell environment; falling back to a static PATH floor.");
			}
		});
	}
	return shellEnvPromise;
}

// The daemon spawn waits on this probe (0.2-2s), so start it with the process
// rather than after the window opens. Windows probes the shell chosen in UI
// settings, which are not loaded yet, so it still starts with the daemon.
let earlyShellEnvProbe: Promise<void> | null = null;
if (process.platform !== "win32") {
	earlyShellEnvProbe = ensureShellEnv();
	earlyShellEnvProbe.catch(() => undefined);
}

// One id per app launch, minted eagerly so every daemon spawn in this process
// (including supervisor restarts) reports the same run. An explicit
// AO_APP_RUN_ID in the environment wins, which lets a test or a wrapper pin it.
const appRunId = process.env.AO_APP_RUN_ID ?? `apprun-${randomUUID()}`;
// The browser runtime token identifies this app to the daemon's runtime broker.
// It is derived from an owner-only key in the data dir so it survives an app
// restart: a daemon kept alive by AO_KEEP_DAEMON (or adopted under a pinned
// AO_APP_RUN_ID) outlives the launch that spawned it, and a per-launch token left
// that daemon permanently unable to authenticate this app. Falls back to a
// per-launch token when the key cannot be persisted, which restores the old
// behavior — the daemon is replaced instead of adopted — rather than failing to
// start.
const browserRuntimeToken = (() => {
	try {
		return resolveBrowserRuntimeToken(desktopDataDir);
	} catch (error) {
		console.warn(`AO: browser runtime key unavailable (${String(error)}); using a per-launch token`);
		return randomBytes(32).toString("base64url");
	}
})();
let stagedBundledTmuxBinary: string | null = null;

async function ensureBundledTmuxStaged(): Promise<void> {
	const source = bundledTmuxBinaryPath(app.isPackaged, process.resourcesPath, process.platform);
	const destination = stableBundledTmuxBinaryPath(
		app.isPackaged,
		process.env.AO_DATA_DIR?.trim() || path.join(os.homedir(), ".ao"),
		app.getVersion(),
		process.platform,
		process.arch,
	);
	if (!source || !destination) {
		stagedBundledTmuxBinary = null;
		return;
	}
	if (existsSync(destination)) {
		stagedBundledTmuxBinary = destination;
		return;
	}
	await mkdir(path.dirname(destination), { recursive: true, mode: 0o750 });
	const temporary = `${destination}.tmp-${process.pid}-${randomUUID()}`;
	try {
		await copyFile(source, temporary);
		await chmod(temporary, 0o755);
		await rename(temporary, destination);
	} finally {
		await rm(temporary, { force: true });
	}
	stagedBundledTmuxBinary = destination;
}

function daemonEnv(forceKeep = keepDaemonAlive(process.env)): NodeJS.ProcessEnv {
	// AO_OWNER is the daemon's durable spawn-mode record: the daemon writes it
	// into running.json and the attach path reads it to decide the supervisor
	// link from the daemon's own state (not this Electron process's env, which
	// differs across launches). A keep-alive daemon is "persistent" (never
	// re-linked, survives app quit); a normal app-owned daemon is "app";
	// headless `ao start` sets none (stays unlinked, persistent by default).
	//
	// AO_APP_RUN_ID scopes temporary command/auth terminals to this app launch.
	// User-opened shells remain attachable across launches while their PTYs live.
	const AO_OWNER = forceKeep ? "persistent" : "app";
	const bundledTmuxBinary = stagedBundledTmuxBinary;
	const ownerTag = {
		AO_OWNER,
		AO_DATA_DIR: desktopDataDir,
		AO_APP_RUN_ID: appRunId,
        ...(process.platform === "darwin" ? { AO_WAKE_HELPER: app.isPackaged
            ? path.join(process.resourcesPath, "wake-helper", "ao-wake")
            : path.join(app.getAppPath(), "wake-helper", "ao-wake") } : {}),
		// The browser runtime token is handed over through the child's private
		// stdin pipe below. Never put it in the daemon environment, where a
		// same-UID worker could inspect the parent process, and never in argv.
		// It is derived from an owner-only key in the data dir so an app restart
		// can still authenticate a kept-alive daemon it adopts.
		AO_BROWSER_RUNTIME_TOKEN: "",
		AO_BROWSER_RUNTIME_TOKEN_STDIN: "1",
		// Under AppImage, APPIMAGE is the stable outer .AppImage file path (the
		// FUSE mount in executablePath is random per launch). The daemon echoes
		// it as appImagePath in /healthz|/readyz so the identity check can
		// recognise its own daemon across a relaunch-to-update.
		...(process.env.APPIMAGE ? { AO_APPIMAGE: process.env.APPIMAGE } : {}),
		// Claude Code Chat uses AO's packaged ACP adapter + Node runtime. The
		// provider executable itself is resolved by the daemon from the user's PATH
		// and passed through CLAUDE_CODE_EXECUTABLE; it is not part of this resource.
		AO_ACP_RUNTIME_DIR:
			process.env.AO_ACP_RUNTIME_DIR ??
			(app.isPackaged
				? path.join(process.resourcesPath, "acp-runtime")
				: path.join(app.getAppPath(), "resources", "acp-runtime")),
		...(bundledTmuxBinary ? { AO_TMUX_BINARY: bundledTmuxBinary, AO_TMUX_SOCKET_NAME: "ao" } : {}),
	};
	// In dev mode, inject isolation defaults so the dev daemon never collides with
	// the installed app. User-set env vars take priority (checked first).
	const devExtras: Record<string, string> = {};
	if (isDev) {
		if (!process.env.AO_PORT) devExtras.AO_PORT = String(DEV_DAEMON_PORT);
		if (!process.env.AO_RUN_FILE) devExtras.AO_RUN_FILE = runFilePath() ?? "";
		if (!process.env.AO_DATA_DIR) devExtras.AO_DATA_DIR = path.join(os.homedir(), ".ao", DEV_STATE_SUBDIR, "data");
		devExtras.AO_ALLOWED_ORIGINS = devDaemonAllowedOrigins(
			process.env.AO_ALLOWED_ORIGINS,
			rendererUrl(),
		);
	}
	// Windows keeps its native environment semantics while overlaying values
	// exported by the selected login-shell probe.
	if (process.platform === "win32") {
		return { ...process.env, ...(cachedShellEnv ?? {}), ...devExtras, ...telemetryOverrides(), ...ownerTag };
	}
	return buildDaemonEnv(
		process.env,
		cachedShellEnv,
		{ ...devExtras, ...telemetryOverrides(), ...ownerTag },
		configuredLoginShell,
	);
}

function processAlive(pid: number): boolean {
	if (!pid) return false;
	try {
		process.kill(pid, 0);
		return true;
	} catch {
		return false;
	}
}

async function readDaemonProbe(port: number, endpoint: "healthz" | "readyz"): Promise<DaemonProbe | null> {
	const controller = new AbortController();
	const timer = setTimeout(() => controller.abort(), DAEMON_PROBE_TIMEOUT_MS);
	try {
		// Electron net.fetch adds browser metadata without Origin, which the daemon rejects.
		const response = await fetch(`http://127.0.0.1:${port}/${endpoint}`, { signal: controller.signal });
		if (!response.ok) return null;
		return parseDaemonProbe(endpoint, await response.json());
	} catch {
		return null;
	} finally {
		clearTimeout(timer);
	}
}

function daemonIdentityError(launch: DaemonLaunchSpec, probe: DaemonProbe): string | null {
	if (launch.source === "dev") {
		const cwdMatches = probe.workingDirectory ? sameCanonicalPath(probe.workingDirectory, launch.cwd) : false;
		const startupCwdMatches = probe.startupWorkingDirectory
			? sameCanonicalPath(probe.startupWorkingDirectory, launch.cwd)
			: false;
		const executableMatches = probe.executablePath ? canonicalPathInside(probe.executablePath, launch.cwd) : false;
		if (!probe.workingDirectory && !probe.startupWorkingDirectory && !probe.executablePath) {
			return "An older AO daemon is already running, but it does not report its checkout identity. Stop it and restart this app.";
		}
		if (!cwdMatches && !startupCwdMatches && !executableMatches) {
			const actual =
				probe.startupWorkingDirectory ?? probe.workingDirectory ?? probe.executablePath ?? "an unknown location";
			return `Another AO daemon is already running from ${actual}; expected this checkout at ${launch.cwd}. Stop the other daemon before using this checkout.`;
		}
		return null;
	}

	if (launch.source === "bundled") {
		return bundledDaemonIdentityError(probe, launch.command, process.env.APPIMAGE, sameCanonicalPath);
	}
	return null;
}

/**
 * Establish (or re-establish) the OS-native liveness link to the daemon's
 * supervisor socket. Holding this connection keeps the daemon alive: when
 * Electron exits completely (tray quit, crash, SIGKILL), the OS closes the fd
 * and the daemon detects EOF, then self-stops after its ~5s grace period.
 *
 * Called unconditionally on the spawn path (we always own that daemon).
 * Called on the attach path only when the daemon is app-owned (owner === "app");
 * headless `ao start` daemons stay unlinked so they remain persistent after
 * app quit.
 */
function supervisorPipeFromRunFile(rfp: string | null): string {
	if (!rfp) return "\\\\.\\pipe\\ao-supervise";
	const dir = path.basename(path.dirname(rfp));
	if (dir === ".ao" || dir === "." || dir === "") return "\\\\.\\pipe\\ao-supervise";
	return "\\\\.\\pipe\\ao-supervise-" + dir.replace(/[^a-zA-Z0-9-]/g, "-");
}

function dropBrowserRuntimeLink(): void {
	browserRuntimeLink?.dispose();
	browserRuntimeLink = null;
	browserRuntimeLinkIdentity = null;
}

function disposeBrowserRuntimeLink(): void {
	const hadLink = browserRuntimeLink !== null;
	dropBrowserRuntimeLink();
	if (hadLink) publishBrowserRuntimeState(BROWSER_RUNTIME_DISCONNECTED);
}

function publishBrowserRuntimeState(state: BrowserRuntimeState): void {
	getShellWebContents()?.send("browser:runtimeState", state);
}

// A replacement link reports "connecting" itself, so dropping the old one first
// does not flash a disconnect in the Browser panel.
function reconnectBrowserRuntimeLink(): void {
	dropBrowserRuntimeLink();
	establishBrowserRuntimeLink();
	if (!browserRuntimeLink) publishBrowserRuntimeState(BROWSER_RUNTIME_DISCONNECTED);
}

function establishBrowserRuntimeLink(): void {
	if (!browserViewHost) return;
	const rfp = runFilePath();
	if (!rfp) {
		console.warn("AO: browser runtime link skipped; run-file path unavailable");
		return;
	}
	let runInfo: ReturnType<typeof parseRunFile> = null;
	try {
		runInfo = parseRunFile(readFileSync(rfp, "utf8"));
	} catch {
		// Daemon readiness will retry this after running.json becomes readable.
	}
	const address = runInfo?.browserRuntimeAddress;
	if (!address) {
		console.warn("AO: browser runtime link skipped; daemon did not publish an address");
		return;
	}
	const token = browserRuntimeToken;
	const identity = {
		pid: runInfo?.pid ?? 0,
		startedAtMs: runInfo?.startedAtMs ?? 0,
		address,
		token,
	};
	if (browserRuntimeLink && browserRuntimeLinkIdentity && sameBrowserRuntimeIdentity(browserRuntimeLinkIdentity, identity)) {
		return;
	}
	if (browserRuntimeLink) dropBrowserRuntimeLink();
	browserRuntimeLink = connectBrowserRuntime(address, {
		token,
		execute: (command, signal) => {
			// A render check or measure uses its own hidden offscreen window,
			// never the main window or the session's Browser panel, so it does
			// not need (or disturb) the view host.
			if (command.action === "__render-check") {
				return checkRender({ BrowserWindow }, command.args ?? {}, signal);
			}
			if (command.action === "__render-measure") {
				return measureRender({ BrowserWindow }, command.args ?? {}, signal);
			}
			const host = browserViewHost;
			if (!host) {
				throw Object.assign(new Error("Browser target owner is unavailable"), {
					code: "BROWSER_TARGET_UNAVAILABLE",
				});
			}
			return host.execute(command.sessionId, command.action, command.args, signal);
		},
		log: (message) => console.log(`AO: ${message}`),
		onStateChange: publishBrowserRuntimeState,
		onHandshakeRejected: handleBrowserRuntimeRejection,
	});
	browserRuntimeLinkIdentity = identity;
}

/**
 * An app-owned daemon we adopted holds the runtime token of the launch that started it,
 * so an `invalid-token` refusal is permanent for this launch: retrying cannot
 * help, and the browser panel stays unusable. Retire that daemon and start our
 * own, which is handed the current token. Bounded to one attempt per launch by
 * browserRuntimeRecoveryDecision.
 */
function handleBrowserRuntimeRejection(reason: string): void {
	if (daemonAutoRestartStandDown || daemonStatus.owner !== "app") return;
	const decision = browserRuntimeRecoveryDecision({
		rejectedReason: reason,
		spawnedHere: daemonProcess !== null,
		attempted: browserRuntimeRecoveryAttempted,
	});
	if (decision.action === "wait") return;
	browserRuntimeRecoveryAttempted = true;
	console.warn(`AO: replacing an adopted daemon that refused this app's browser runtime (${decision.reason})`);
	disposeBrowserRuntimeLink();
	setDaemonStatus({
		state: "starting",
		message: "Restarting the AO daemon to restore the browser runtime.",
	});
	void startDaemon({ forceReplaceAdopted: true });
}

function establishSupervisorLink(): void {
	const rfp = runFilePath();
	const addr =
		process.platform === "win32"
			? supervisorPipeFromRunFile(rfp)
			: rfp
				? path.join(path.dirname(rfp), "supervise.sock")
				: null;
	if (addr) {
		supervisorLink?.dispose();
		supervisorLink = connectSupervisor(addr, {
			log: (msg) => console.log(`AO: ${msg}`),
		});
	} else {
		console.warn("AO: supervisor link skipped; run-file path unavailable");
	}
}

async function inspectExistingDaemon(
	launch: DaemonLaunchSpec,
): Promise<{ status: DaemonStatus; owner: string | undefined; appRunId: string | undefined } | null> {
	const handshakePath = runFilePath();
	let runFileContents: string | null = null;
	if (handshakePath) {
		try {
			runFileContents = await readFile(handshakePath, "utf8");
		} catch {
			runFileContents = null;
		}
	}
	const status = await resolveDaemonFromRunFile({
		runFileContents,
		isProcessAlive: processAlive,
		probe: readDaemonProbe,
		// The run file and both probes agree on this process. A service need
		// not run the app bundle's binary. Keep dev checkout isolation intact.
		identityError: (probe, owner) =>
			launch.source === "bundled" && (!owner || owner === "persistent")
				? null
				: daemonIdentityError(launch, probe),
	});
	if (!status) return null;
	const info = runFileContents ? parseRunFile(runFileContents) : null;
	return { status, owner: info?.owner, appRunId: info?.appRunId };
}

// Ownership-replace shutdown polling. The old daemon has already accepted
// POST /shutdown, so it is doomed however long it takes to die; the 2026-11-02
// outage saw a stale-session teardown tail stretch that death to 20s against
// the old 8s window, and the failed takeover left zero daemons serving (the
// app advised stopping the daemon it had just killed and restarting itself).
// So the 8s window only covers the common quick exit; past it the replace
// keeps waiting for the port to free within a generous total budget, then
// escalates to SIGKILL of the PID the dying daemon itself reported. Throwing
// here is the last resort: the callers surface it as an error and spawn no
// replacement.
async function gracefullyReplaceDaemonForBrowser(
	status: DaemonStatus,
	launch: DaemonLaunchSpec,
	startCancelled: () => boolean,
): Promise<void> {
	if (status.state !== "ready" || !status.port || !status.pid) {
		throw new Error("the running daemon did not confirm its identity and readiness");
	}
	// The port may have changed hands since discovery. Require a fresh app
	// marker and matching health/readiness probes before each destructive step.
	const confirmOwner = async () => {
		const current = await inspectExistingDaemon(launch);
		if (startCancelled() || current?.owner !== "app" || current.status.state !== "ready" ||
			current.status.pid !== status.pid || current.status.port !== status.port) {
			throw new Error("could not confirm the same app-owned daemon is still running");
		}
	};
	await confirmOwner();
	const response = await fetch(`http://127.0.0.1:${status.port}/shutdown`, { method: "POST" });
	if (!response.ok) throw new Error(`daemon shutdown returned HTTP ${response.status}`);

	if (await waitForDaemonExit(status.port, DAEMON_REPLACE_SHUTDOWN_WINDOW_MS)) return;
	const totalDeadline = Date.now() + DAEMON_REPLACE_TOTAL_BUDGET_MS;
	while (Date.now() < totalDeadline) {
		if (!(await readDaemonProbe(status.port, "healthz"))) return;
		await new Promise<void>((resolve) => setTimeout(resolve, DAEMON_REPLACE_POLL_MS));
	}
	// ponytail: still serving a minute past an accepted shutdown means wedged
	// teardown; SIGKILL so the port frees. The PID is fresh evidence — the same
	// daemon answered /shutdown and these probes — and the group signal follows
	// killDaemon's practice.
	const pid = status.pid;
	if (pid && pid > 1) {
		await confirmOwner();
		try {
			process.kill(-pid, "SIGKILL");
		} catch {
			try {
				process.kill(pid, "SIGKILL");
			} catch {
				// already gone
			}
		}
	}
	if (await waitForDaemonExit(status.port, DAEMON_REPLACE_KILL_WINDOW_MS)) return;
	throw new Error("the previous daemon did not stop even after SIGKILL");
}

async function waitForDaemonExit(port: number, budgetMs: number): Promise<boolean> {
	const deadline = Date.now() + budgetMs;
	for (;;) {
		if (!(await readDaemonProbe(port, "healthz"))) return true;
		if (Date.now() >= deadline) return false;
		await new Promise<void>((resolve) => setTimeout(resolve, DAEMON_REPLACE_POLL_MS));
	}
}

function inspectDaemonPort(launch: DaemonLaunchSpec, expectedPort = resolvedDaemonPort()): Promise<DaemonStatus | null> {
	return resolveDaemonFromPort({
		expectedPort,
		probe: readDaemonProbe,
		identityError: (probe) => daemonIdentityError(launch, probe),
	});
}

async function refreshDaemonStatus(): Promise<DaemonStatus> {
	if (qaPreview && !daemonProcess) return daemonStatus;
	if (daemonProcess) {
		return daemonStatus;
	}
	const launch = resolveDaemonLaunch(
		process.env,
		app.isPackaged,
		process.resourcesPath,
		app.getAppPath(),
		os.homedir(),
		process.platform,
	);
	if (!launch) return daemonStatus;
	const previous = daemonStatus;
	const existing = await inspectExistingDaemon(launch);
	if (previous !== daemonStatus || daemonProcess) return daemonStatus;
	if (existing) {
		if (!daemonAutoRestartStandDown && browserDaemonOwnershipDecision(appRunId, existing).action === "replace") {
			return startDaemon();
		}
		setDaemonStatus(existing.status);
	} else if (
		daemonStatus.state === "ready" ||
		(daemonStatus.state === "error" && (daemonStatus.pid || daemonStatus.port))
	) {
		// A direct attachment can outlive a missing or stale run file. Reuse
		// startup's port checks without granting ownership or starting a child.
		if (previous.port && (previous.owner === "headless" || previous.owner === "persistent")) {
			const direct = await inspectDaemonPort(launch, previous.port);
			if (previous !== daemonStatus || daemonProcess) return daemonStatus;
			if (direct) {
				setDaemonStatus({ ...direct, owner: direct.pid === previous.pid ? previous.owner : "headless" });
				return daemonStatus;
			}
		}
		setDaemonStatus({
			state: "stopped",
			message: "AO daemon is no longer reachable.",
			code: "daemon_unreachable",
		});
	}
	return daemonStatus;
}

async function startDaemon(options: { forceReplaceAdopted?: boolean; autoRestartIntent?: DaemonAutoRestartIntent } = {}): Promise<DaemonStatus> {
	// The QA SSH window needs no local harness discovery or account access.
	if (qaSshOnly) return daemonStatus;
	if (!options.autoRestartIntent && daemonStartAutoRestartIntent) {
		daemonStartEpoch += 1;
		daemonStartPromise = null;
	}
	// Sticky, not a parameter of the in-flight call: the renderer's first
	// daemon.getStatus() can attach while boot is still awaiting the shell
	// environment, so a forced replacement requested in that window must be
	// honored by the startup already running instead of being dropped by the
	// memoized promise. startDaemonInner reads it at each attach decision.
	if (options.forceReplaceAdopted) {
		forceReplaceAdoptedRequested = true;
	}
	if (daemonStartPromise) {
		return daemonStartPromise;
	}
	const startEpoch = daemonStartEpoch;
	daemonStartAutoRestartIntent = options.autoRestartIntent;
	const promise = startDaemonInner(startEpoch, options.autoRestartIntent).finally(() => {
		if (daemonStartPromise === promise) {
			daemonStartPromise = null;
			daemonStartAutoRestartIntent = undefined;
		}
	});
	daemonStartPromise = promise;
	return daemonStartPromise;
}

// The port this Electron instance expects the daemon to bind. In dev mode a
// separate port isolates the dev daemon from the installed-app daemon.
// AO_PORT always wins if set explicitly.
function resolvedDaemonPort(): number {
	return isDev && !process.env.AO_PORT ? DEV_DAEMON_PORT : expectedDaemonPort(process.env);
}

function daemonLaunchEnv(): NodeJS.ProcessEnv {
	if (!isDev || process.platform !== "win32") {
		return process.env;
	}
	try {
		const daemonDir = path.resolve(app.getAppPath(), "daemon");
		const manifestPath = path.join(daemonDir, "dev-daemon.json");
		const parsed = JSON.parse(readFileSync(manifestPath, "utf8")) as { path?: unknown };
		if (typeof parsed.path === "string") {
			const daemonPath = path.resolve(parsed.path.trim());
			const relativePath = path.relative(daemonDir, daemonPath);
			if (relativePath && !relativePath.startsWith("..") && !path.isAbsolute(relativePath)) {
				return { ...process.env, AO_DEV_DAEMON_BINARY: daemonPath };
			}
		}
	} catch {
		// Fall back to the legacy fixed dev path; build-daemon writes the manifest.
	}
	return process.env;
}

// `npm run dev` builds resources/acp-runtime in predev, but a cache cleaner or a
// plain `electron .` launch can leave it missing and every chat resume then fails
// with "entrypoint ... no such file". Rebuild it here. The script is idempotent
// and a no-op when the runtime is intact. Dev only: a packaged runtime is signed.
async function repairDevAcpRuntime(): Promise<void> {
	if (app.isPackaged || process.env.AO_ACP_RUNTIME_DIR) return;
	const runtimeDir = path.join(app.getAppPath(), "resources", "acp-runtime");
	const adapter = path.join(
		runtimeDir,
		"node_modules",
		"@agentclientprotocol",
		"claude-agent-acp",
		"dist",
		"index.js",
	);
	if (existsSync(adapter)) return;
	const script = path.join(app.getAppPath(), "scripts", "build-acp-runtime.mjs");
	if (!existsSync(script)) return;
	console.warn(`[ao] ACP runtime missing at ${runtimeDir}; rebuilding`);
	await new Promise<void>((resolve) => {
		const child = spawn(process.execPath, [script], {
			cwd: app.getAppPath(),
			env: { ...process.env, ELECTRON_RUN_AS_NODE: "1" },
			stdio: "inherit",
		});
		child.once("error", (err) => {
			console.error("[ao] ACP runtime rebuild failed to start:", err);
			resolve();
		});
		child.once("exit", (code) => {
			if (code !== 0) console.error(`[ao] ACP runtime rebuild exited with ${code}`);
			resolve();
		});
	});
}

async function startDaemonInner(startEpoch: number, autoRestartIntent?: DaemonAutoRestartIntent): Promise<DaemonStatus> {
	const startCancelled = () => startEpoch !== daemonStartEpoch || (autoRestartIntent !== undefined &&
		(autoRestartIntent.generation !== daemonAutoRestartGeneration || browserQuitRequested));
	if (daemonProcess) {
		return daemonStatus;
	}

	await repairDevAcpRuntime();
	if (startCancelled()) {
		return daemonStatus;
	}

	// Single chokepoint: make sure the login-shell env is resolved before the
	// daemon is spawned, so a Finder/Dock launch hands the daemon a real PATH and
	// shell-exported credentials rather than launchd's minimal env. The probe
	// spawns the user's login shell (0.2-2s with a heavy profile) and only feeds
	// the spawn env, so start it now but only wait for it when we actually spawn:
	// attaching to a running daemon (the common relaunch) no longer waits on it.
	const shellEnvReady = ensureShellEnv();
	// Attach paths return without awaiting it; keep a rejection observed there.
	shellEnvReady.catch(() => undefined);

	const launch = resolveDaemonLaunch(
		daemonLaunchEnv(),
		app.isPackaged,
		process.resourcesPath,
		app.getAppPath(),
		os.homedir(),
		process.platform,
	);
	if (!launch) {
		setDaemonStatus({
			state: "stopped",
			message: "AO_DAEMON_COMMAND is not configured; renderer uses loopback REST when available.",
			code: "not_configured",
		});
		return daemonStatus;
	}

	let replacementKeepAlive: boolean | undefined;
	const existing = await inspectExistingDaemon(launch);
	if (startCancelled()) {
		return daemonStatus;
	}
	if (existing) {
		if (qaPreview) {
			setDaemonStatus({ state: "error", message: "QA Preview will not attach to an existing daemon.", code: "not_ready" });
			return daemonStatus;
		}
		if (autoRestartIntent) return daemonStatus;
		const ownership = browserDaemonOwnershipDecision(appRunId, existing);
		if (shouldReplaceDaemonForStartup({ ownership, forceRequested: forceReplaceAdoptedRequested })) {
			try {
				await gracefullyReplaceDaemonForBrowser(existing.status, launch, startCancelled);
				replacementKeepAlive = keepAliveForReplacement({
					ownership,
					forceRequested: forceReplaceAdoptedRequested,
				});
			} catch (err) {
				if (startCancelled()) return daemonStatus;
				setDaemonStatus({
					state: "error",
					message: `Could not take ownership of the browser runtime: ${(err as Error).message}`,
					code: "not_ready",
				});
				return daemonStatus;
			}
		} else {
			setDaemonStatus(existing.status);
			// Re-link the supervisor only when attaching to an app-owned daemon (one we
			// previously spawned). Headless `ao start` daemons (owner unset) stay unlinked
			// so they remain persistent after app quit.
			if (shouldLinkOnAttach(existing.owner)) {
				establishSupervisorLink();
			}
			return daemonStatus;
		}
	}

	// Defensive: inspectExistingDaemon only attaches when the run-file agrees with
	// a live daemon. Any divergence (missing/stale/unparseable run-file, dead PID,
	// health.pid mismatch) makes it return null — yet a daemon may still be serving
	// the port. Spawning then would just make the Go child refuse and exit 1. Probe
	// the expected port directly, independent of the run-file, and attach if a
	// daemon answers. The expected port (AO_PORT or the default) is exactly the
	// port the Go child would bind and collide on — probing a hardcoded 3001 would
	// miss an AO_PORT override.
	const directDaemon = await inspectDaemonPort(launch);
	if (startCancelled()) {
		return daemonStatus;
	}
	if (directDaemon) {
		if (qaPreview) {
			setDaemonStatus({ state: "error", message: "QA Preview port is occupied; refusing daemon attachment or replacement.", code: "not_ready" });
			return daemonStatus;
		}
		if (autoRestartIntent) return daemonStatus;
		let portAttachOwner: string | undefined;
		let portAttachAppRunId: string | undefined;
		// A stale marker cannot grant ownership of a different live process.
		const rfp = runFilePath();
		if (rfp) {
			try {
				const info = parseRunFile(await readFile(rfp, "utf8"));
				if (info && info.pid === directDaemon.pid && info.port === directDaemon.port) {
					portAttachOwner = info.owner;
					portAttachAppRunId = info.appRunId;
				}
			} catch {
				// run-file absent or unreadable: treat as headless, skip link.
			}
		}
		const ownership = browserDaemonOwnershipDecision(appRunId, {
			owner: portAttachOwner,
			appRunId: portAttachAppRunId,
		});
		if (shouldReplaceDaemonForStartup({ ownership, forceRequested: forceReplaceAdoptedRequested })) {
			try {
				await gracefullyReplaceDaemonForBrowser(directDaemon, launch, startCancelled);
				replacementKeepAlive = keepAliveForReplacement({
					ownership,
					forceRequested: forceReplaceAdoptedRequested,
				});
			} catch (err) {
				if (startCancelled()) return daemonStatus;
				setDaemonStatus({
					state: "error",
					message: `Could not take ownership of the browser runtime: ${(err as Error).message}`,
					code: "not_ready",
				});
				return daemonStatus;
			}
		} else {
			setDaemonStatus({ ...directDaemon, owner: portAttachOwner || "headless" });
			if (shouldLinkOnAttach(portAttachOwner)) establishSupervisorLink();
			return daemonStatus;
		}
	}

	// Every path from here spawns a daemon, which needs the login-shell env.
	await shellEnvReady;
	if (startCancelled()) {
		return daemonStatus;
	}
	// The early probe runs while Electron itself is starting, the busiest moment
	// of launch. If it failed there, probe once more before settling for a bare
	// PATH for the daemon's whole run.
	if (!cachedShellEnv && earlyShellEnvProbe && shellEnvPromise === earlyShellEnvProbe) {
		earlyShellEnvProbe = null;
		shellEnvPromise = null;
		await ensureShellEnv();
		if (startCancelled()) {
			return daemonStatus;
		}
	}

	// Wedged-orphan kill+replace: both attach paths returned null, but a process
	// may still be holding the port: a hung daemon that bound it and then stopped
	// answering /healthz (e.g. one that deadlocked), or one that started answering
	// since the checks above. A run-file PID that is merely alive is not enough to
	// signal: after a crash or reboot the OS hands that PID to an unrelated
	// process, so portHolderPidToReplace names only a daemon it can identify. Two
	// cases are intentionally NOT handled: an identity-mismatched but healthy AO
	// daemon is already surfaced as an error status upstream by
	// resolveDaemonFromPort (not killed here), and a foreign non-AO process holding
	// the port is not replaced (out of scope). When no holder is identified, skip
	// straight to spawn (the new daemon overwrites a stale run-file itself); a live
	// process that is left alone is logged below.
	const orphanProbe = await readDaemonProbe(resolvedDaemonPort(), "healthz");
	const runFilePath_ = runFilePath();
	let runFile: ReturnType<typeof parseRunFile> = null;
	if (runFilePath_) {
		try {
			runFile = parseRunFile(await readFile(runFilePath_, "utf8"));
		} catch {
			// run-file absent or unreadable; proceed without a PID.
		}
	}
	if (startCancelled() || (autoRestartIntent && orphanProbe)) return daemonStatus;
	// A late responder or a hung service is not an app-owned orphan.
	let possibleService = false;
	if (!autoRestartIntent && !orphanProbe && runFile && runFile.owner !== "app" && processAlive(runFile.pid)) {
		// Only a process demonstrably younger than the marker rules out a hung
		// service. Unknown timestamps must never grant permission to replace it.
		const started = await readProcessStartMs(runFile.pid);
		if (startCancelled()) return daemonStatus;
		possibleService = !(runFile.startedAtMs > 0) || started === null || started <= runFile.startedAtMs + RUN_FILE_START_SKEW_MS;
	}
	if (orphanProbe || possibleService) {
		setDaemonStatus({
			state: "error",
			code: "not_ready",
			message: "An AO daemon may be starting or unavailable. Check the service and retry.",
			port: orphanProbe ? resolvedDaemonPort() : runFile?.port,
			pid: orphanProbe?.pid ?? runFile?.pid,
		});
		return daemonStatus;
	}
	const holder = qaPreview || autoRestartIntent ? { pid: null, reason: qaPreview ? "QA Preview never signals a port holder" : "automatic recovery never signals a port holder" } : await portHolderPidToReplace({
		probe: orphanProbe,
		runFile: runFile?.owner === "app" ? runFile : null,
		processStartMs: readProcessStartMs,
	});
	// Declining to signal is otherwise silent, so say why a live process named by
	// running.json is left alone (a hung daemon that is not replaced shows up here).
	if (holder.pid === null && runFile?.owner === "app" && processAlive(runFile.pid)) {
		console.warn(`AO: not stopping process ${runFile.pid} named by running.json: ${holder.reason}`);
	}
	const holderPid = holder.pid;
	if (holderPid !== null) {
		try {
			process.kill(-holderPid, "SIGTERM");
		} catch {
			try {
				process.kill(holderPid, "SIGTERM");
			} catch {
				// process already gone; proceed
			}
		}
		// Poll until the port is free (probe returns null) or 8 s elapses.
		const TAKEOVER_TIMEOUT_MS = 8_000;
		const TAKEOVER_POLL_MS = 200;
		const deadline = Date.now() + TAKEOVER_TIMEOUT_MS;
		while (Date.now() < deadline) {
			const still = await readDaemonProbe(resolvedDaemonPort(), "healthz");
			if (!still) break;
			await new Promise<void>((r) => setTimeout(r, TAKEOVER_POLL_MS));
		}
		// Remove the stale run-file so the new daemon can write a fresh one.
		if (runFilePath_) {
			await rm(runFilePath_, { force: true });
		}
	}

	if (launch.source === "bundled" && !existsSync(launch.command)) {
		setDaemonStatus({
			state: "error",
			message: `Bundled AO daemon binary was not found at ${launch.command}. Rebuild the desktop package.`,
			code: "binary_missing",
		});
		return daemonStatus;
	}
	try {
		await ensureBundledTmuxStaged();
	} catch (err) {
		if (autoRestartIntent && startCancelled()) return daemonStatus;
		setDaemonStatus({
			state: "error",
			message: `Could not stage AO's bundled tmux under the AO data directory: ${(err as Error).message}`,
			code: "binary_missing",
		});
		return daemonStatus;
	}
	if (autoRestartIntent && startCancelled()) return daemonStatus;

	daemonOutput = "";
	setDaemonStatus({ state: "starting" });
	if (launch.source === "bundled") {
		try {
			await mkdir(launch.cwd, { recursive: true, mode: 0o750 });
		} catch (err) {
			if (autoRestartIntent && startCancelled()) return daemonStatus;
			// A failure here (home unwritable, launch.cwd exists as a file) would
			// otherwise reject out of startDaemonInner; boot calls this via
			// `void startDaemon()`, so it would surface as an unhandled rejection
			// and leave the UI stuck on "starting". Report it as a failure instead.
			setDaemonStatus({
				state: "error",
				message: `Could not create the AO data directory at ${launch.cwd}: ${(err as Error).message}`,
				code: "datadir_unwritable",
			});
			return daemonStatus;
		}
	}
	if (autoRestartIntent) {
		const runFile = await readRunFileState();
		if (!daemonAutoRestartMarkerMatches(autoRestartIntent, runFile)) return daemonStatus;
	}
	if (startCancelled()) return daemonStatus;

	// Capture the spawned handle locally so the async lifecycle listeners act only
	// on THIS process. Without this, a stale exit from an already-stopped daemon
	// could null out a newer daemonProcess started in the meantime, orphaning it.
	//
	// `detached` makes the child its own process-group leader. Because shell:true
	// runs the command through /bin/sh, a plain kill() would only signal the shell
	// wrapper and orphan the real daemon (which keeps holding the port). Killing
	// the whole group via killDaemon() reaches the daemon and any PTY children.
	//
	// AO_KEEP_DAEMON: the daemon must survive this app, so it cannot inherit
	// Electron-owned stdout/stderr pipes — when Electron exits, the pipe read
	// ends close and the daemon's next stderr log write (SIGPIPE/EPIPE) kills it,
	// defeating the keep-alive. Redirect stdio to ~/.ao/daemon.log and unref the
	// child so the parent does not wait on it. Port discovery then relies on the
	// running.json handshake (the log pipe scan is skipped).
	const keep = autoRestartIntent?.keepAlive ?? replacementKeepAlive ?? keepDaemonAlive(process.env);
	// We are about to own the daemon and hand it this launch's runtime token, so
	// any forced replacement has been honored and must not leak into a later
	// startup in this process.
	forceReplaceAdoptedRequested = false;
	let keepDaemonLogFd: number | undefined;
	let stdio: "pipe" | "ignore" | ["pipe", number | "ignore", number | "ignore"] = "pipe";
	if (keep) {
		const logPath = path.join(os.homedir(), ".ao", "daemon.log");
		try {
			keepDaemonLogFd = openSync(logPath, "a");
			stdio = ["pipe", keepDaemonLogFd, keepDaemonLogFd];
		} catch {
			// Log redirect failed (e.g. ~/.ao not creatable, permission denied):
			// fall back to "ignore" so the daemon still runs, but warn — otherwise
			// a long-lived keep-alive daemon would run with zero log output.
			console.warn(`AO: keep-daemon log redirect failed; daemon will run with stdio disabled: ${logPath}`);
			keepDaemonLogFd = undefined;
			stdio = ["pipe", "ignore", "ignore"];
		}
	}
	let child: ChildProcess;
	try {
		child = spawn(launch.command, launch.args, {
			cwd: launch.cwd,
			env: daemonEnv(keep),
			shell: launch.shell,
			detached: true,
			// Hide the daemon's console on a Windows GUI launch (no flashing terminal).
			windowsHide: true,
			stdio,
		});
	} catch (err) {
		// spawn can throw synchronously for invalid args; don't leak the log fd.
		if (keepDaemonLogFd !== undefined) {
			try {
				closeSync(keepDaemonLogFd);
			} catch {
				// best-effort — the throw below is the real error
			}
		}
		throw err;
	}
	// The child inherited its own copy of the log fd via stdio at spawn time;
	// close the parent's copy now so each keep-alive start/stop cycle does not
	// accumulate open descriptors until the process limit.
	if (keepDaemonLogFd !== undefined) {
		try {
			closeSync(keepDaemonLogFd);
		} catch {
			// best-effort — the child still holds its inherited copy
		}
		keepDaemonLogFd = undefined;
	}
	// daemonEnv deliberately contains only a marker. Deliver the actual token
	// over the inherited pipe, then close it; Go does not pass this descriptor to
	// worker processes when it spawns them.
	if (child.stdin) {
		child.stdin.on("error", () => undefined);
		child.stdin.end(`${browserRuntimeToken}\n`);
	} else {
		console.warn("AO: browser runtime token handoff pipe was unavailable");
	}
	if (keep) child.unref();
	daemonProcess = child;
	daemonAutoRestartStandDown = false;

	// Discover the port the daemon ACTUALLY bound rather than trusting AO_PORT:
	// the daemon may fall back to a different port than the one requested. Two
	// confirmed sources race — the "daemon listening" slog line (stderr, but both
	// streams are scanned) and the running.json handshake — first one wins.
	const spawnedAtMs = Date.now();
	let portConfirmed = false;
	let runFileTimer: ReturnType<typeof setInterval> | undefined;
	let fallbackTimer: ReturnType<typeof setTimeout> | undefined;

	const stopDiscovery = () => {
		if (runFileTimer) clearInterval(runFileTimer);
		runFileTimer = undefined;
		if (fallbackTimer) clearTimeout(fallbackTimer);
		fallbackTimer = undefined;
	};

	const reportBoundPort = (port: number) => {
		if (portConfirmed || daemonProcess !== child || daemonStoppingProcess === child) return;
		portConfirmed = true;
		stopDiscovery();
		setDaemonStatus({ state: "ready", port, pid: child.pid, owner: keep ? "persistent" : "app" });

		// Establish the OS-native liveness link on the spawn path (we own this
		// daemon). Holding the connection keeps the daemon alive; when Electron
		// exits for any reason, the OS closes the fd and the daemon detects EOF,
		// then self-stops after its ~5s grace period. The attach paths link only
		// when the daemon is app-owned (see establishSupervisorLink +
		// shouldLinkOnAttach); headless `ao start` daemons stay unlinked so they
		// remain persistent across app quit.
		//
		// AO_KEEP_DAEMON opts out of the link entirely: the daemon is spawned but
		// survives the window closing, stopping only on an explicit `ao stop`.
		// Reuse the `keep` captured at spawn rather than re-reading process.env
		// here: the flag is a property of this spawn, not a value that should be
		// able to flip between spawn and port-confirmation. (The process.on("exit")
		// orphan-cleanup below re-reads process.env because this `keep` is scoped
		// to the spawn function — AO_KEEP_DAEMON is set once at startup and never
		// mutated, so both reads agree.)
		if (!keep) {
			establishSupervisorLink();
		}
	};

	// One scanner per stream: each keeps its own partial-line buffer.
	// Skipped under AO_KEEP_DAEMON: stdio is redirected to a log file (no pipes
	// to scan), so port discovery falls back to the running.json handshake below.
	if (!keep) {
		const scanStdout = createListenPortScanner(reportBoundPort);
		const scanStderr = createListenPortScanner(reportBoundPort);
		// Mirror the pipes to disk: the scanners still need them, so the log is a
		// tee rather than the stdio redirect keep-daemon mode uses.
		openDaemonLog(daemonLogPath());
		daemonLogChild = child;

		child.stdout?.on("data", (chunk: Buffer) => {
			const text = chunk.toString("utf8");
			appendDaemonOutput(text);
			writeDaemonLog(text);
			console.log(text.trimEnd());
			scanStdout(text);
		});

		child.stderr?.on("data", (chunk: Buffer) => {
			const text = chunk.toString("utf8");
			appendDaemonOutput(text);
			writeDaemonLog(text);
			console.error(text.trimEnd());
			scanStderr(text);
		});
	}

	const handshakePath = runFilePath();
	if (handshakePath) {
		runFileTimer = setInterval(() => {
			readFile(handshakePath, "utf8")
				.then((contents) => {
					const info = parseRunFile(contents);
					// Ignore a stale handshake left by a previous daemon: only trust a
					// file written at/after this spawn.
					if (info && info.startedAtMs >= spawnedAtMs - RUN_FILE_FRESHNESS_SKEW_MS) {
						reportBoundPort(info.port);
					}
				})
				.catch(() => undefined); // absent until the daemon binds; keep polling
		}, RUN_FILE_POLL_MS);
	}

	// Neither source confirmed startup yet. The child is still alive and both
	// discovery mechanisms remain active, so surface this as slow progress rather
	// than a failure. A later listen line or running.json handshake still moves
	// the same launch to ready.
	fallbackTimer = setTimeout(() => {
		if (portConfirmed || daemonProcess !== child || daemonStoppingProcess === child) return;
		// Keep running.json polling alive after surfacing slow startup. In
		// keep-daemon mode there are no stdout/stderr scanners, so the run file is
		// the only way a slow-but-successful boot can still recover to ready.
		fallbackTimer = undefined;
		setDaemonStatus(slowDaemonStartupStatus({
			output: daemonOutput,
			executablePath: launch.command,
			workingDirectory: launch.cwd,
			handshakePath,
		}));
	}, PORT_DISCOVERY_TIMEOUT_MS);

	child.once("error", (error) => {
		stopDiscovery();
		if (daemonProcess !== child) return;
		daemonProcess = null;
		if (daemonStoppingProcess === child) daemonStoppingProcess = null;
		setDaemonStatus({
			state: "error",
			message: error.message,
			details: daemonOutput.trim() || undefined,
			code: "spawn_failed",
		});
	});

	child.once("exit", (code, signal) => {
		stopDiscovery();
		// Stale-exit guard before any log work: after a spawn failure Node emits
		// both 'error' and 'exit' for the same child, and 'error' may already have
		// cleared daemonProcess before a restart opened a fresh log. The exit
		// stamp below acts on the module-level shared stream, so it must run only
		// while this child is still the current one — otherwise a stale 'exit'
		// stamps the new child's active log.
		if (daemonProcess !== child) return;
		// Stamp the exit now: a bare stack with no terminator reads as a
		// truncated log, while "exited with SIGSEGV" names the failure outright.
		// The close itself waits for 'close' (below): 'exit' can fire while
		// stdout/stderr still hold buffered output, and closing here drops the
		// final crash lines this log exists to capture (PR #3892 review).
		writeDaemonLog(
			`\n[ao] daemon exited ${signal ? `with ${signal}` : `with code ${code ?? "unknown"}`} at ${new Date().toISOString()}\n`,
		);
		daemonProcess = null;
		// An explicit stopDaemon() already set a clean `{ state: "stopped" }`.
		// daemon-telemetry reports any status carrying a `code` as
		// ao.renderer.daemon_failure, so don't stamp `code: "exited"` on a stop
		// the user or app asked for — that would count intentional stops as
		// failures. Preserve the clean stopped status instead.
		if (daemonStoppingProcess === child) {
			daemonStoppingProcess = null;
			if (daemonRestartAfterExitProcess === child) {
				daemonRestartAfterExitProcess = null;
				void startDaemonForRestart();
				return;
			}
			setDaemonStatus({ state: "stopped" });
			return;
		}
		supervisorLink?.dispose();
		supervisorLink = null;
		daemonAutoRestartStandDown = true;
		setDaemonStatus({
			state: "stopped",
			message: signal ? `Daemon exited with ${signal}` : `Daemon exited with code ${code ?? "unknown"}`,
			details: daemonOutput.trim() || undefined,
			code: "exited",
			exitCode: code,
			signal,
		});
		const exitedPid = child.pid ?? null;
		const generation = daemonAutoRestartGeneration;
		void readRunFileState().then((runFile) => {
			if (generation !== daemonAutoRestartGeneration || browserQuitRequested || daemonProcess) return;
			if (
				daemonExitWasUngraceful({
					runFilePresent: runFile.present,
					runFilePid: runFile.pid,
					childPid: exitedPid,
					code,
					signal,
				})
			) {
				scheduleDaemonAutoRestart(exitedPid, runFile.present, keep);
			}
		});
	});

	child.once("close", () => {
		// 'close' fires once the stdio pipes have flushed, so whatever the daemon
		// printed last is already teed into the log before it ends. Ownership
		// guard: a respawned daemon owns the log by then, and the old child's
		// late 'close' must not end the new child's active stream.
		if (daemonLogChild !== child) return;
		daemonLogChild = undefined;
		void closeDaemonLog();
	});

	return daemonStatus;
}

// Signal the daemon's whole process group so the kill reaches the real daemon
// behind the /bin/sh wrapper (and any PTY children it forked), not just the
// shell. Falls back to a direct kill if the group signal can't be delivered
// (e.g. the process already exited).
function killDaemon(child: ChildProcess): void {
	if (child.pid === undefined) return;
	try {
		process.kill(-child.pid, "SIGTERM");
	} catch {
		child.kill("SIGTERM");
	}
}

async function readRunFileState(): Promise<{ present: boolean; pid: number | null }> {
	const rfp = runFilePath();
	if (rfp === null) return { present: true, pid: null };
	try {
		return { present: true, pid: parseRunFile(await readFile(rfp, "utf8"))?.pid ?? null };
	} catch (error) {
		return { present: (error as NodeJS.ErrnoException).code !== "ENOENT", pid: null };
	}
}

function daemonAutoRestartMarkerMatches(intent: DaemonAutoRestartIntent, runFile: { present: boolean; pid: number | null }): boolean {
	return intent.runFilePresent ? runFile.present && runFile.pid === intent.crashedPid : !runFile.present;
}

// Cancel a pending auto-restart and forget the recent-exit window. Called when
// the user (or the app) deliberately changes daemon state, so a stale respawn
// cannot race an explicit stop/restart or fire during shutdown.
function cancelDaemonAutoRestart(): void {
	daemonAutoRestartGeneration += 1;
	if (daemonAutoRestartTimer !== null) {
		clearTimeout(daemonAutoRestartTimer);
		daemonAutoRestartTimer = null;
	}
	daemonAutoRestartExits = [];
}

function scheduleDaemonAutoRestart(crashedPid: number | null, runFilePresent: boolean, keepAlive: boolean): void {
	if (browserQuitRequested || crashedPid === null) return;
	if (daemonAutoRestartTimer !== null) clearTimeout(daemonAutoRestartTimer);
	const { plan, recentExits } = planDaemonAutoRestart(daemonAutoRestartExits, Date.now());
	daemonAutoRestartExits = recentExits;
	daemonAutoRestartTimer = null;
	if (plan.action === "give_up") return;
	const intent = { generation: daemonAutoRestartGeneration, crashedPid, runFilePresent, keepAlive };
	daemonAutoRestartTimer = setTimeout(() => {
		daemonAutoRestartTimer = null;
		if (intent.generation !== daemonAutoRestartGeneration || daemonProcess || browserQuitRequested) return;
		void readRunFileState().then((runFile) => {
			if (!daemonAutoRestartMarkerMatches(intent, runFile)) return;
			if (intent.generation !== daemonAutoRestartGeneration || daemonProcess || browserQuitRequested) return;
			void startDaemonForRestart(intent);
		});
	}, plan.delayMs);
}

function stopDaemon(): DaemonStatus {
	daemonStartEpoch += 1;
	daemonStartPromise = null;
	daemonStartAutoRestartIntent = undefined;
	// An explicit stop (or a newer restart request) cancels any deferred restart
	// left waiting for a previously slow child to exit.
	daemonRestartAfterExitProcess = null;
	cancelDaemonAutoRestart();
	if (!daemonProcess) {
		setDaemonStatus({ state: "stopped" });
		return daemonStatus;
	}

	daemonStoppingProcess = daemonProcess;
	// Drop the liveness link: an explicit stop is not a frontend death, so stop
	// holding the socket open (and stop the reconnect loop retrying a dead daemon).
	// A later daemon:start re-establishes the link via reportBoundPort.
	supervisorLink?.dispose();
	supervisorLink = null;
	disposeBrowserRuntimeLink();
	killDaemon(daemonProcess);
	setDaemonStatus({ state: "stopped" });
	return daemonStatus;
}

function reportDaemonRestartFailure(error: unknown): DaemonStatus {
	setDaemonStatus({
		state: "error",
		message: `Could not restart the AO daemon: ${error instanceof Error ? error.message : String(error)}`,
		details: daemonOutput.trim() || undefined,
		code: "spawn_failed",
	});
	return daemonStatus;
}

async function startDaemonForRestart(autoRestartIntent?: DaemonAutoRestartIntent): Promise<DaemonStatus> {
	try {
		return await startDaemon({ autoRestartIntent });
	} catch (error) {
		if (autoRestartIntent && (autoRestartIntent.generation !== daemonAutoRestartGeneration || browserQuitRequested)) return daemonStatus;
		return reportDaemonRestartFailure(error);
	}
}

async function restartDaemon(): Promise<DaemonStatus> {
	daemonAutoRestartStandDown = false;
	// A manual restart supersedes any pending automatic respawn.
	cancelDaemonAutoRestart();
	const child = daemonProcess;
	if (!child) return startDaemonForRestart();

	const exited = new Promise<boolean>((resolve) => {
		let settled = false;
		const finish = (didExit: boolean) => {
			if (settled) return;
			settled = true;
			clearTimeout(timer);
			child.off("exit", onExit);
			resolve(didExit);
		};
		const onExit = () => finish(true);
		const timer = setTimeout(() => finish(false), DAEMON_RESTART_STOP_TIMEOUT_MS);
		child.once("exit", onExit);
	});

	stopDaemon();
	// Register the deferred intent immediately after signaling the child. The
	// exit can race the five-second UI timeout, so waiting until after the
	// timeout to set this would occasionally miss the only exit event.
	daemonRestartAfterExitProcess = child;
	if (!(await exited)) {
		// The process may still honor SIGTERM after the UI timeout. Keep the
		// restart intent attached to that exact child so its eventual exit starts
		// a replacement instead of collapsing back to a code-less stopped state.
		setDaemonStatus({
			state: "error",
			message: "AO daemon is still stopping. It will restart automatically when shutdown completes.",
			details: daemonOutput.trim() || undefined,
			code: "not_ready",
		});
		return daemonStatus;
	}
	return startDaemonForRestart();
}

registerCliLinkIpc({
	isPackaged: () => app.isPackaged,
	resourcesPath: process.resourcesPath,
	appImage: process.env.APPIMAGE,
	dataDir: desktopDataDir,
	appVersion: app.getVersion(),
	shellPath: () => cachedShellEnv?.PATH ?? process.env.PATH,
});

ipcMain.handle("daemon:getStatus", () => refreshDaemonStatus());
ipcMain.handle("daemon:start", () => {
	daemonAutoRestartStandDown = false;
	cancelDaemonAutoRestart();
	return startDaemon();
});
ipcMain.handle("daemon:stop", () => stopDaemon());
ipcMain.handle("daemon:restart", async () => {
	try {
		return await restartDaemon();
	} catch (error) {
		return reportDaemonRestartFailure(error);
	}
});

ipcMain.handle("editorHandoff:getState", (event, sessionId: string, options) => {
	if (event.sender !== getShellWebContents()) throw new Error("Untrusted editor handoff request.");
	return editorHandoff.getState(typeof sessionId === "string" ? sessionId : "", { refreshTerminals: options?.refreshTerminals === true });
});
ipcMain.handle("editorHandoff:open", (event, input) => {
	if (event.sender !== getShellWebContents()) throw new Error("Untrusted editor handoff request.");
	return editorHandoff.open(input && typeof input === "object" ? input : { sessionId: "" });
});
ipcMain.handle("editorHandoff:openArtifacts", (event, input) => {
	if (event.sender !== getShellWebContents()) throw new Error("Untrusted editor handoff request.");
	return editorHandoff.openArtifacts(input && typeof input === "object" ? input : { sessionId: "", targetId: "file-manager" });
});
ipcMain.handle("editorHandoff:copyWorkspacePath", (event, sessionId: string) => {
	if (event.sender !== getShellWebContents()) throw new Error("Untrusted editor handoff request.");
	return editorHandoff.copyWorkspacePath(typeof sessionId === "string" ? sessionId : "");
});
ipcMain.handle("app:getVersion", () => app.getVersion());
ipcMain.handle("app:openExternal", async (_event, url: string) => {
	await openAllowedAppExternalURL(url, shell);
});

ipcMain.handle("window:getZoomFactor", () => {
	const shell = getShellWebContents();
	if (process.platform === "darwin" && mainWindow && shell) syncMacWindowButtons(mainWindow, shell);
	return shell?.getZoomFactor() ?? 1;
});
ipcMain.handle("window:isFullScreen", () => mainWindow?.isFullScreen() ?? false);
ipcMain.handle("window:isMaximized", () => mainWindow?.isMaximized() ?? false);

// Drive Electron's nativeTheme from the app's theme preference so embedded
// preview WebContentsViews (which follow prefers-color-scheme) flip in step with
// the shell. The three preference values map 1:1 onto themeSource; "system" keeps
// both the preview and the shell's own matchMedia following the OS.
ipcMain.handle("theme:set", (_event, preference: "light" | "dark" | "system") => {
	if (preference === "light" || preference === "dark" || preference === "system") {
		nativeTheme.themeSource = preference;
		syncNativeWindowBackground();
	}
});

ipcMain.handle("theme:set-window-background", (_event, color: unknown) => {
	if (typeof color === "string" && /^#[0-9a-f]{6}$/i.test(color)) {
		rendererWindowBackground = color;
		syncNativeWindowBackground();
	}
});

ipcMain.handle("theme:set-window-translucent", (_event, enabled: unknown) => {
	// No early return when the value is unchanged: each new shell document asks
	// again, and re-applying is cheap and recovers any native state that drifted.
	if (process.platform !== "darwin" || typeof enabled !== "boolean") return;
	if (!mainWindow || mainWindow.isDestroyed()) return;
	windowTranslucent = enabled;
	syncNativeWindowBackground(true);
});

ipcMain.handle("theme:persist-terminal",(_event, scheme: unknown) => {
	if (scheme === "light" || scheme === "dark") {
		persistTerminalThemeHint(scheme);
	}
});

// Renderer calls this when focus lands on real shell UI (not the titlebar menu), so menu:action's panel fallback below doesn't go stale.
ipcMain.on("shell:focus", () => browserViewHost?.forgetLastFocusedPanel());

ipcMain.handle("browser:runtime:reconnect", (event) => {
		if (event.sender !== getShellWebContents()) throw new Error("Untrusted browser runtime request.");
		reconnectBrowserRuntimeLink();
});

ipcMain.handle("browser:runtime:state", (event): BrowserRuntimeState => {
	if (event.sender !== getShellWebContents()) throw new Error("Untrusted browser runtime request.");
	return browserRuntimeLink?.state ?? BROWSER_RUNTIME_DISCONNECTED;
});

ipcMain.on("browser:overlay", (event, open: unknown) => {
	if (event.sender !== getShellWebContents() || typeof open !== "boolean") return;
	windowComposition?.setOverlayOpen(open);
	// Refresh the live page's surface only on macOS: refreshLastFocusedPanelSurface
	// is a macOS-specific compositor workaround (its own docstring says so). On
	// Windows, hiding/restoring the native view under the raised shell causes a
	// brief black flash, and window-composition.ts gates its equivalent nudge to
	// darwin for the same reason.
	if (open && process.platform === "darwin") {
		browserViewHost?.refreshLastFocusedPanelSurface();
	}
});

ipcMain.on(SET_CLOSE_SHELL_TERMINAL_SHORTCUT_ENABLED_CHANNEL, (_event, enabled: unknown) => {
	closeShellTerminalShortcutEnabled = enabled === true;
});

ipcMain.on(SET_TERMINAL_FOCUSED_CHANNEL, (event, focused: unknown, handlesFontSize: unknown) => {
	if (event.sender !== getShellWebContents() || typeof focused !== "boolean") return;
	terminalFocused = focused;
	terminalFontSizeFocused = focused && handlesFontSize === true;
});

ipcMain.on(SET_CHAT_DRAFT_RISK_CHANNEL, (event, risks: unknown, dialogCopy: unknown) => {
	if (event.sender !== getShellWebContents()) return;
	const parsed = parseChatDraftBoundaryKinds(risks);
	const parsedCopy = parseChatDraftDialogCopy(dialogCopy);
	if (!parsed || (parsed.length > 0 && !parsedCopy)) return;
	if (
		chatDraftRisks.length === parsed.length &&
		chatDraftRisks.every((risk, index) => risk === parsed[index]) &&
		JSON.stringify(chatDraftDialog) === JSON.stringify(parsedCopy)
	) return;
	chatDraftRisks = [...parsed];
	chatDraftDialog = parsedCopy;
	chatDraftQuitConfirmed = false;
	chatDraftWindowCloseConfirmed = false;
});

// Backs the custom title-bar menu (WindowTitlebar). Each item maps to the same
// action the native default menu would have performed.
ipcMain.handle("menu:action", (_event, action: string) => {
	const win = mainWindow;
	if (!win) return;
	// Clicking this shell-painted menu moves focus off the panel, so prefer the last-focused panel, else the focused contents, else the shell.
	const focused = webContents.getFocusedWebContents();
	const shell = getShellWebContents();
	const wc =
		(focused && focused !== shell ? focused : browserViewHost?.getLastFocusedPanelContents()) ?? shell;
	if (!wc) return;
	switch (action) {
		case "edit.undo":
			return wc.undo();
		case "edit.redo":
			return wc.redo();
		case "edit.cut":
			return wc.cut();
		case "edit.copy":
			return wc.copy();
		case "edit.paste":
			return wc.paste();
		case "edit.selectAll":
			return wc.selectAll();
		case "view.reload":
			// An agent tab's Reload is the agent's page, not its viewer's.
			if (browserViewHost?.reloadAgentTab(wc)) return;
			return wc.reload();
		case "view.devtools":
			if (browserViewHost) {
				return browserViewHost.toggleDevToolsForLastFocused().then((state) => {
					if (!state) wc?.toggleDevTools();
				}).catch(() => wc?.toggleDevTools());
			}
			return wc?.toggleDevTools();
		case "view.zoomIn":
			wc.setZoomLevel(wc.getZoomLevel() + 0.5);
			if (process.platform === "darwin" && wc === getShellWebContents()) syncMacWindowButtons(win, wc);
			wc.send("window:zoom", wc.getZoomFactor());
			return;
		case "view.zoomOut":
			wc.setZoomLevel(wc.getZoomLevel() - 0.5);
			if (process.platform === "darwin" && wc === getShellWebContents()) syncMacWindowButtons(win, wc);
			wc.send("window:zoom", wc.getZoomFactor());
			return;
		case "view.zoomReset":
			wc.setZoomLevel(0);
			if (process.platform === "darwin" && wc === getShellWebContents()) syncMacWindowButtons(win, wc);
			wc.send("window:zoom", wc.getZoomFactor());
			return;
		case "view.fullscreen":
			return win.setFullScreen(!win.isFullScreen());
		case "window.minimize":
			return win.minimize();
		case "window.maximize":
			return win.isMaximized() ? win.unmaximize() : win.maximize();
		case "window.close":
			return win.close();
		case "app.quit":
			return app.quit();
		case "help.shortcuts":
			shell?.focus();
			return shell?.send(KEYBOARD_SHORTCUTS_HELP_CHANNEL);
		case "help.about":
			void dialog.showMessageBox(win, {
				type: "info",
				title: `About ${APP_DISPLAY_NAME}`,
				message: APP_DISPLAY_NAME,
				detail: `Version ${app.getVersion()}`,
				buttons: ["OK"],
			});
			return;
	}
});
ipcMain.handle("telemetry:getBootstrap", () => {
	if (!telemetryPolicyController) return null;
	return buildTelemetryBootstrap({ ...process.env, AO_DATA_DIR: desktopDataDir }, app.getVersion(), process.platform, os.homedir(), app.isPackaged, telemetryPolicyController.snapshot());
});
ipcMain.handle("telemetry:getPolicy", () => telemetryPolicyController?.snapshot() ?? failClosedTelemetryPolicyView());
ipcMain.handle("telemetry:setEventsEnabled", (_event, input: { eventsEnabled?: unknown; expectedGeneration?: unknown }) => {
	if (!telemetryPolicyController || typeof input?.eventsEnabled !== "boolean" || typeof input.expectedGeneration !== "string") throw new Error("invalid telemetry policy request");
	return telemetryPolicyController.setEventsEnabled(input.eventsEnabled, input.expectedGeneration);
});
ipcMain.on(TELEMETRY_RENDERER_QUEUES_CLEARED_CHANNEL, (event, input: unknown) => {
	const trustedSender = trustedShellWebContents.get(event.sender.id);
	if (!trustedSender || trustedSender !== event.sender || trustedSender.isDestroyed()) return;
	if (!input || typeof input !== "object" || Array.isArray(input)) return;
	const result = input as Record<string, unknown>;
	if (Object.keys(result).length !== 2 || typeof result.requestId !== "string" || typeof result.ok !== "boolean") return;
	const pending = pendingRendererQueuePurges.get(result.requestId);
	if (!pending || pending.senderId !== event.sender.id) return;
	finishRendererQueuePurge(result.requestId, result.ok ? undefined : new Error("renderer telemetry queue purge failed"));
});
ipcMain.on(AGENT_SWITCH_VISIBILITY_IPC_CHANNEL, (event, request: unknown) => {
	const trustedSender = trustedShellWebContents.get(event.sender.id);
	if (trustedSender !== event.sender || trustedSender.isDestroyed()) return;
	agentSwitchVisibilityController?.signal(event.sender.id, request);
});
const rendererCrashLog = createRendererCrashLog(rendererCrashLogPath(), app.getVersion());
ipcMain.on(RENDERER_CRASH_REPORT_CHANNEL, (event, input: unknown) => {
	const trustedSender = trustedShellWebContents.get(event.sender.id);
	if (!trustedSender || trustedSender !== event.sender || trustedSender.isDestroyed()) return;
	const report = parseRendererCrashReport(input);
	if (report) rendererCrashLog(report);
});
// Tray badge transitions, same convention as renderer-crashes.jsonl (#353):
// ~/.ao, dev keeps its own copy under ~/.ao/dev/.
const trayNotificationLog = createTrayNotificationLog(
	path.join(os.homedir(), ".ao", ...(isDev ? [DEV_STATE_SUBDIR] : []), "tray-notifications.jsonl"),
	app.getVersion(),
);

function failClosedTelemetryPolicyView(): TelemetryPolicyView {
	return { eventsEnabled: false, consentGeneration: "unavailable", updatedAt: new Date(0).toISOString(), acknowledged: false, consentRenewalRequired: false, state: "cleanup_failed", environmentVeto: true, durabilitySupported: false, reason: "invalid_authority" };
}
async function chooseDirectory(title: string, defaultPath?: string): Promise<string | null> {
	if (defaultPath) await mkdir(defaultPath, { recursive: true });
	const options: OpenDialogOptions = {
		defaultPath,
		properties: ["openDirectory", "createDirectory"],
		title,
	};
	// On Windows, parenting the common file dialog forces a repaint of the main
	// window while Explorer initializes, which produces a visible white flash.
	// The unparented native dialog remains foregrounded by Electron without that
	// compositor handoff.
	const result = await dialog.showOpenDialog(options);

	if (result.canceled) return null;
	return result.filePaths[0] ?? null;
}

const remoteRegistry = new RemoteRegistry((entry) => {
	// Node reports "null" for the custom app:// origin; only Vite's HTTP URL
	// needs parsing. Never reflect an arbitrary request Origin here.
	const devUrl = typeof MAIN_WINDOW_VITE_DEV_SERVER_URL === "undefined" ? undefined : MAIN_WINDOW_VITE_DEV_SERVER_URL;
	return startRemoteProxy(entry, devUrl ? new URL(devUrl).origin : RENDERER_ORIGIN);
});
registerDockerSnapshot(ipcMain, getShellWebContents);
// The explicit SSH-only QA Preview deliberately has no local daemon and keeps
// its existing ephemeral mode. A regular shell never falls back to it.
const sshCatalog = qaSshOnly ? undefined : createDesktopSshCatalogClient(
	() => daemonStatus.state === "ready" && daemonStatus.port ? `http://127.0.0.1:${daemonStatus.port}` : null,
);
const sshLocalIdentity = createLocalHostIdentity(() => daemonStatus.state === "ready" && daemonStatus.port
	? { port: daemonStatus.port, pid: daemonStatus.pid, generation: daemonAttachmentGeneration } : null);
registerSshRead(ipcMain, getShellWebContents, createSshBridge(undefined, sshCatalog, sshLocalIdentity), undefined, async target => {
	const runFile = runFilePath();
	const settings = runFile ? await readUiSettings(path.dirname(runFile)) : DEFAULT_UI_SETTINGS;
	const warning = shellInputWarning(settings.locale, target);
	const result = await dialog.showMessageBox(warning);
	return result.response === 1;
}, sender => sender === getShellWebContents() ? mainWindow : null);
registerRemotesIpc(ipcMain, {
	file: remotesFilePath(),
	registry: remoteRegistry,
	requireAccount: async () => {
		if (!await getCloudSession(cloudDataDir())) throw new Error("Sign in to AO Cloud to use remote hosts.");
	},
	getAccountId: async () => (await getCloudSession(cloudDataDir()))?.user.id ?? "",
	localIdentity: createLocalHostIdentity(() => daemonStatus.state === "ready" && daemonStatus.port
		? { port: daemonStatus.port, pid: daemonStatus.pid, generation: daemonAttachmentGeneration }
		: null),
});

ipcMain.handle("app:chooseDirectory", async (_event, input?: string | { title?: string; defaultPath?: string }) => {
	const title = typeof input === "string"
		? input
		: input?.title;
	const defaultPath = typeof input === "object" && input !== null && typeof input.defaultPath === "string"
		? input.defaultPath.trim()
		: "";
	return chooseDirectory(title?.trim() || "Choose a git repository", defaultPath === "~/ao/projects" ? path.join(os.homedir(), "ao", "projects") : undefined);
});
ipcMain.handle("app:checkGitRepository", async (_event, remoteUrl: string) => {
	await ensureShellEnv();
	try {
		await execFileAsync("git", ["ls-remote", "--quiet", remoteUrl, "HEAD"], {
			env: daemonEnv(),
			timeout: 8000,
		});
		return true;
	} catch {
		return false;
	}
});
ipcMain.handle("app:scanImportFolder", async (_event, input: { path: string; mode: "project" | "workspace" }) => {
	await ensureShellEnv();
	return scanImportFolder(input.path, input.mode, { env: daemonEnv(), homeDir: os.homedir() });
});
ipcMain.handle("app:checkAncestorRepo", async (_event, path: string) => {
	await ensureShellEnv();
	return ancestorRepositorySetupWarning(path, { env: daemonEnv(), homeDir: os.homedir() });
});
ipcMain.handle("app:getRepositoryBranch", async (_event, path: string) => {
	await ensureShellEnv();
	return resolveCheckedOutBranch(path, { env: daemonEnv(), homeDir: os.homedir() });
});
ipcMain.handle("app:getGitHubLogin", async (_event, repoPath?: string) => {
	await ensureShellEnv();
	const gitConfig = async (args: string[]) => {
		try {
			const { stdout } = await execFileAsync("git", args, { env: daemonEnv(), timeout: 3000 });
			return stdout.trim();
		} catch {
			return "";
		}
	};
	const candidates = [
		typeof repoPath === "string" && repoPath.trim() ? await gitConfig(["-C", repoPath.trim(), "config", "--get", "github.user"]) : "",
		await gitConfig(["config", "--global", "--get", "github.user"]),
		process.env.AO_GITHUB_LOGIN?.trim() ?? "",
	];
	try {
		const { stdout } = await execFileAsync("gh", ["api", "user", "--jq", ".login"], {
			env: daemonEnv(),
			timeout: 5000,
		});
		candidates.push(stdout.trim());
	} catch {
		// GitHub CLI may not be installed or authenticated yet; keep the editable fallback.
	}
	const gitNames = [
		typeof repoPath === "string" && repoPath.trim() ? await gitConfig(["-C", repoPath.trim(), "config", "--get", "user.name"]) : "",
		await gitConfig(["config", "--global", "--get", "user.name"]),
	].filter((candidate) => /^[A-Za-z0-9](?:[A-Za-z0-9-]{0,37}[A-Za-z0-9])?$/.test(candidate));
	candidates.push(...gitNames);
	return candidates.find((candidate) => candidate.length > 0) ?? "";
});
type GitHubOwner = { login: string; avatarUrl: string };
let cachedGitHubOwners: GitHubOwner[] = [];

async function refreshGitHubOwners(): Promise<GitHubOwner[]> {
	if (qaSshOnly) return [];
	await ensureShellEnv();
	try {
		const { stdout } = await execFileAsync("gh", ["api", "user", "--jq", "[.login, .avatar_url] | @tsv"], {
			env: daemonEnv(),
			timeout: 5000,
		});
		let organizationOutput = "";
		try {
			({ stdout: organizationOutput } = await execFileAsync("gh", ["api", "user/memberships/orgs", "--paginate", "--jq", ".[] | [.organization.login, .organization.avatar_url] | @tsv"], {
				env: daemonEnv(),
				timeout: 8000,
			}));
		} catch {
			// The authenticated account may not have the read:org scope; the personal owner is still usable.
		}
		const owners = [stdout, ...organizationOutput.split("\n")].map((line) => {
			const [login, avatarUrl] = line.trim().split("\t");
			return login && avatarUrl ? { login, avatarUrl } : null;
		}).filter((owner): owner is GitHubOwner => owner !== null);
		cachedGitHubOwners = [...new Map(owners.map((owner) => [owner.login, owner])).values()];
		return cachedGitHubOwners;
	} catch {
		return cachedGitHubOwners;
	}
}

ipcMain.handle("app:getCachedGitHubOwners", () => cachedGitHubOwners);
ipcMain.handle("app:refreshGitHubOwners", () => refreshGitHubOwners());
ipcMain.handle("app:checkGitHubRepositoryAvailability", async (_event, input: { owner: string; name: string }) => {
	await ensureShellEnv();
	const owner = input.owner.trim();
	const name = input.name.trim();
	if (!owner || !name) {
		return { available: false, message: "Owner and repository name are required." };
	}
	try {
		await execFileAsync("gh", ["api", `repos/${owner}/${name}`], {
			env: daemonEnv(),
			timeout: 8000,
		});
		return { available: false, message: "Repository name is already in use for this owner." };
	} catch (error) {
		const output = error instanceof Error ? error.message : String(error);
		if (/404|not found/i.test(output)) {
			return { available: true };
		}
		return { available: false, message: "Could not check this repository name. Confirm GitHub CLI is signed in." };
	}
});
ipcMain.handle("clipboard:writeText", async (_event, text: string) => {
	// Electron 44: writeText is async and the Linux selection clipboard moved
	// to the clipboard.selection sub-namespace.
	await clipboard.writeText(text);
	if (process.platform === "linux") {
		await clipboard.selection.writeText(text);
	}
});
ipcMain.handle("clipboard:readText", () => clipboard.readText());
registerChatImageIpc({
	ipcMain,
	clipboard: { writeImage: writeClipboardImage },
	createImage: (bytes) => nativeImage.createFromBuffer(bytes),
	dialog,
	downloadsDirectory: () => app.getPath("downloads"),
});

// A file dropped onto the terminal is delivered as raw bytes (its original path
// is unavailable to the sandboxed renderer on macOS — see webUtils.getPathForFile
// regressions in Electron 30-33). Stash the bytes under the app's own state dir
// and return the path so the terminal can insert it, mirroring how a native
// terminal inserts a dropped file's path.
ipcMain.handle("terminal:saveDroppedFile", async (_event, input: { name: string; bytes: Uint8Array }) => {
	const dir = path.join(app.getPath("userData"), "terminal-drops");
	await mkdir(dir, { recursive: true });
	const base = path.basename(input.name || "").replace(/[^\w.-]+/g, "_") || "dropped";
	const target = path.join(dir, `${Date.now()}-${base}`);
	await writeFile(target, Buffer.from(input.bytes));
	return target;
});

ipcMain.handle("appState:getMigration", async (): Promise<MigrationState> => {
	const runFile = runFilePath();
	if (!runFile) return { status: "pending" };
	return readMigrationState(path.dirname(runFile));
});
ipcMain.handle("appState:setMigration", async (_event, migration: MigrationState) => {
	const runFile = runFilePath();
	if (!runFile) return;
	await updateMigration({ stateDir: path.dirname(runFile), migration, now: () => new Date() });
});

ipcMain.handle("uiSettings:get", async (): Promise<UiSettings> => {
	const runFile = runFilePath();
	if (!runFile) return { ...DEFAULT_UI_SETTINGS };
	return readUiSettings(path.dirname(runFile));
});
	ipcMain.handle("uiSettings:set", async (_event, settings: Partial<UiSettings>): Promise<UiSettings> => {
		const runFile = runFilePath();
	const result = !runFile ? coerceUiSettings(settings) : await writeUiSettings(path.dirname(runFile), settings);
	trayController?.setLocale(result.locale);
	soundNotificationsEnabled = result.soundNotificationsEnabled;
	terminalShellPreference = result.terminalShell;
	shellEnvPromise = null;
	cachedShellEnv = null;
	return result;
	});

ipcMain.handle("keybindings:get", (): KeybindingOverrides => keybindingOverrides);
ipcMain.handle("keybindings:set", async (_event, overrides: KeybindingOverrides): Promise<KeybindingOverrides> => {
	const runFile = runFilePath();
	if (!runFile) return keybindingOverrides;
	keybindingOverrides = await writeKeybindingOverrides(path.dirname(runFile), overrides);
	return keybindingOverrides;
});
ipcMain.handle("keybindings:setRecording", (event, active: unknown): void => {
	if (event.sender !== getShellWebContents() || typeof active !== "boolean") return;
	keybindingRecordingActive = active;
});

function cancelDockBounce(): void {
	if (pendingBounce === null) return;
	const { id } = pendingBounce;
	pendingBounce = null;
	app.dock?.cancelBounce(id);
}

ipcMain.handle(
	"notifications:show",
	(_event, notification: { id: string; title: string; body?: string; type?: string; watched?: boolean }) => {
		if (!notification.id || !mainWindow) return;
		if (trayNotificationsOff) return;
		// Quiet by default: only human-feedback events may signal at all. Routine
		// notifications stay in the renderer's feed; no toast, sound, or bounce.
		// Loud mode (AO_NO_QUIET_NOTIFICATIONS) restores the upstream behavior.
		if (!notificationsLoud && !needsHumanFeedback(notification.type)) return;
		// "Already looking" = the window has focus, or the renderer reports the
		// prompt itself is on screen (`watched`). Visual signals are skipped then.
		const looking = mainWindow.isFocused() || notification.watched === true;
		// On Linux the sound ignores that guess: Wayland gives apps no reliable
		// visibility, so a window parked on another workspace still reports
		// focused/visible and would otherwise stay silent. macOS and Windows
		// report focus accurately and keep the quieter behaviour.
		const playsSound =
			shouldSignalAttention(notification.type, notificationsLoud) &&
			soundNotificationsEnabled &&
			(process.platform === "linux" || !looking);
		if (playsSound) playNotificationSound();
		if (looking) return;
		// OS toast: a native banner the user can click to jump straight back to the
		// session. Quiet mode lets only human-feedback types reach this point (see
		// the early return above); loud mode toasts every type, and shouldToast
		// keeps the title and support guards.
		if (shouldToast(notification, ElectronNotification.isSupported(), notificationsLoud)) {
			const toast = new ElectronNotification({
				title: notification.title,
				body: notification.body,
				// Mute the OS chime when our sound replaces it or the user turned
				// sound notifications off. Honoured on macOS/Windows only; Linux
				// notification daemons ignore it (see toastSilent).
				silent: toastSilent(process.platform, soundNotificationsEnabled, playsSound),
				// AO logo as the notification icon on Windows/Linux. Omitted on macOS,
				// where a custom icon renders only as a redundant right-side content image —
				// macOS uses the app-bundle icon (the AO logo in a packaged build) as the
				// single main icon.
				icon: process.platform === "darwin" ? undefined : windowIconPath(),
			});
			toast.on("click", () => {
				if (!mainWindow) return;
				if (mainWindow.isMinimized()) mainWindow.restore();
				mainWindow.show();
				mainWindow.focus();
				getShellWebContents()?.send("notifications:click", notification.id);
			});
			toast.show();
		}

		// Dock (macOS) / taskbar (Windows/Linux) attention signal for the
		// human-feedback types that got past the early return. On macOS urgency is
		// carried by the bounce type, so a changes-requested review bounces once
		// while a blocked agent keeps bouncing. Windows/Linux flash the taskbar
		// for those same types.
		if (process.platform === "darwin" && app.dock) {
			// A pending critical bounce (agent blocked on the user) is never
			// replaced: a later informational notification must not downgrade it
			// to a one-shot bounce.
			if (shouldReplaceBounce(pendingBounce)) {
				// A focus listener from an earlier un-cancelled bounce still works for
				// the new id, so only attach one at a time.
				const hadPendingBounce = pendingBounce !== null;
				cancelDockBounce();
				const bounceType = dockBounceType(notification.type);
				const id = app.dock.bounce(bounceType);
				if (typeof id === "number" && id >= 0) {
					pendingBounce = { id, critical: bounceType === "critical" };
					if (!hadPendingBounce) mainWindow.once("focus", cancelDockBounce);
				}
			}
		} else if ((process.platform === "win32" || process.platform === "linux") && shouldSignalAttention(notification.type, notificationsLoud)) {
			if (!isFlashing) {
				isFlashing = true;
				mainWindow.flashFrame(true);
				mainWindow.once("focus", () => {
					isFlashing = false;
					mainWindow?.flashFrame(false);
				});
			}
		}
	},
);

// The renderer counts bell/badge rows in the same mode as main signals with.
ipcMain.handle("notifications:mode", () => notificationsLoud);

// The renderer could not decode or start the bundled sound. Beep so the
// notification still makes a sound where the OS beep works at all.
ipcMain.on("notifications:soundFailed", (event) => {
	if (event.sender !== getShellWebContents()) return;
	shell.beep();
});

// Dev-only: force attention signal regardless of window focus (for testing)
if (!app.isPackaged) {
	ipcMain.handle("notifications:devBounce", () => {
		if (!mainWindow) return;
		if (process.platform === "darwin") {
			const id = app.dock?.bounce("critical");
			setTimeout(() => {
				if (id !== undefined) app.dock?.cancelBounce(id);
			}, 2000);
		} else if (process.platform === "win32" || process.platform === "linux") {
			mainWindow.flashFrame(true);
			setTimeout(() => {
				mainWindow?.flashFrame(false);
			}, 2000);
		}
		if (soundNotificationsEnabled) {
			playNotificationSound();
		}
	});
}

ipcMain.handle("notifications:setBadge", (_event, count: number) => {
	if (!mainWindow) return { error: "no mainWindow" };
	if (trayNotificationsOff) return { ok: true };
	const n = Number.isFinite(count) && count > 0 ? Math.floor(count) : 0;
	if (process.platform === "darwin") {
		const dock = app.dock;
		if (!dock) return { error: "no app.dock" };
		try {
			dock.setBadge(n > 0 ? String(n) : "");
		} catch (e) {
			return { error: String(e) };
		}
	} else if (process.platform === "win32") {
		if (n > 0) {
			// Pre-built red dot PNG overlay — indicates unread without needing Canvas.
			const badgeDataUrl =
				"data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAABAAAAAQCAYAAAAf8/9hAAAAN0lEQVR42mNgoAW4o6b2HxumSDNRhhDSjNcQYjVjNYRUzRiGjBpABQMojkaqJCSqJGWqZCZSAQASKE/UCaPI8AAAAABJRU5ErkJggg==";
			const icon = nativeImage.createFromDataURL(badgeDataUrl);
			mainWindow.setOverlayIcon(icon, `${n} unread`);
		} else {
			mainWindow.setOverlayIcon(null, "");
		}
	} else if (process.platform === "linux") {
		// setBadgeCount drives a numeric launcher badge on Unity only, and only
		// when the app ships a matching .desktop entry. Other Linux launchers
		// (KDE, GNOME) expose no equivalent API, so the call is a no-op there.
		// Surface the boolean result so the renderer can tell the badge was not
		// applied instead of assuming unconditional success.
		return { ok: app.setBadgeCount(n) };
	}
	return { ok: true };
});

// The attention state only drives the tray's count/tooltip surface; dropping it
// keeps the icon and its Show/Quit menu working while the flag is set.
ipcMain.on(TRAY_SET_ATTENTION_STATE_CHANNEL, (event, state) => {
	if (trayNotificationsOff) return;
	trayLifecycle.handleSetAttentionState(event, state);
});

ipcMain.on(TRAY_RENDERER_READY_CHANNEL, (event) => {
	trayLifecycle.handleRendererReady(event);

	if (pendingFolderPath && event.sender === getShellWebContents()) {
		event.sender.send(OPEN_FOLDER_PATH_CHANNEL, pendingFolderPath);
		pendingFolderPath = null;
	}
});

// Cloud auth IPC — cloud:getSession, cloud:signIn, cloud:signOut.
// Data dir resolves to ~/.ao (prod) or ~/.ao/dev (dev) matching daemon conventions.
function cloudDataDir(): string {
	if (superAO) return superRoot;
	return isDev
		? path.join(os.homedir(), ".ao", DEV_STATE_SUBDIR)
		: path.join(os.homedir(), ".ao");
}

// Cloud sessions' agent browsers, served to the Browser panel's agent tabs.
const cloudAgentProxy = createCloudAgentProxy(cloudDataDir);

function notifyRenderersOfCloudSession(account: import("./shared/cloud-account").CloudAccount | null): void {
	if (!account) {
		void remoteRegistry.disconnectAll();
		void cloudAgentProxy.close();
	}
	const contents = getShellWebContents();
	if (!contents || contents.isDestroyed()) return;
	contents.send("cloud:sessionChanged", account);
}

installCloudIPC(cloudDataDir, notifyRenderersOfCloudSession);

// Dev-only local (email/password) sign-in against a loopback Docker control
// plane running AO_CLOUD_LOCAL_AUTH. Gated to unpackaged/dev builds + loopback
// CP inside the handlers; a no-op surface for production/WorkOS users.
installCloudLocalAuthIPC(cloudDataDir, notifyRenderersOfCloudSession);

// Cloud control-plane proxy IPC — cloudCp:request/openStream/closeStream.
// CP calls go through main so the WorkOS bearer token never reaches a renderer.
installCloudCpProxy(cloudDataDir);
ipcMain.handle("cloudCp:agentBrowserUrl", (_event, baseUrl: unknown, orgId: unknown, sessionId: unknown) =>
	cloudAgentProxy.agentBrowserUrl(baseUrl, orgId, sessionId));

function focusCloudWindow(): void {
	const window = BaseWindow.getAllWindows()[0];
	if (!window) return;
	if (window.isMinimized()) window.restore();
	window.show();
	window.focus();
}

async function handleCloudDeepLinkAndFocus(url: string): Promise<void> {
	if (qaPreview) return;
	focusCloudWindow();
	// Stripe Checkout and the Customer Portal return here (via the control
	// plane's /billing/return page): open Settings on Billing, which re-reads
	// the plan when it mounts.
	if (isBillingDeepLink(url)) {
		getShellWebContents()?.send(OPEN_SETTINGS_SHORTCUT_CHANNEL, "billing");
		return;
	}
	try {
		const session = await handleCloudDeepLink(url, cloudDataDir());
		if (!session) return;
		notifyRenderersOfCloudSession(session);
	} catch (error) {
		console.error("WorkOS callback failed:", error);
		await showCloudSignInFailure(error);
	}
}

function isBillingDeepLink(raw: string): boolean {
	try {
		const url = new URL(raw);
		return url.protocol === "ao-app:" && url.hostname === "billing";
	} catch {
		return false;
	}
}

// macOS: the OS sends the ao-app:// URL via the open-url event when the app is
// already running. If the app is not running, the URL is passed in process.argv
// on first launch (handled in app.whenReady below).
app.on("open-url", (event, url) => {
	event.preventDefault();
	void handleCloudDeepLinkAndFocus(url);
});

app.on("second-instance", (_event, argv) => {
	const deepLink = argv.find((value) => value.startsWith("ao-app://"));
	if (deepLink) {
		void handleCloudDeepLinkAndFocus(deepLink);
		return;
	}
	// A folder dropped on the taskbar icon/shortcut while already running.
	// Usually the renderer is already mounted and listening, so send directly
	// — but this can still fire while the first instance is early in
	// app.whenReady() or creating its window, before any shell WebContents
	// exists. Fall back to the same pendingFolderPath queue the cold-start
	// path uses rather than silently dropping it.
	const folderPath = parseOpenFolderPathArg(argv);
	if (folderPath) {
		const window = BaseWindow.getAllWindows()[0];
		if (window) {
			if (window.isMinimized()) window.restore();
			window.show();
			window.focus();
		}
		const contents = getShellWebContents();
		if (contents) {
			contents.send(OPEN_FOLDER_PATH_CHANNEL, folderPath);
		} else {
			pendingFolderPath = folderPath;
		}
		return;
	}
	const window = BaseWindow.getAllWindows()[0];
	if (!window) return;
	if (window.isMinimized()) window.restore();
	window.show();
	window.focus();
});
// Resolve the bundle path `ao start` will later `open` and stat as a usable app.
// On macOS process.execPath is .../Agent Orchestrator.app/Contents/MacOS/<exe>;
// the thing `ao start` opens is the enclosing `.app` directory, so walk up three
// levels (MacOS -> Contents -> .app). app.getAppPath() is WRONG here: it returns
// the app.asar archive path inside the bundle, not the bundle itself.
// On win32/linux there is no .app wrapper, so record execPath; a richer
// resolveApp() for those platforms lands in T6/T7.
function resolveBundlePath(): string {
	if (process.platform === "darwin") {
		return path.resolve(process.execPath, "..", "..", "..");
	}
	return process.execPath;
}

// `ao start` opens the app with `--installed-via=<value>` so the app can record
// how it arrived on first marker creation. Parse it out of argv; absent => the
// marker defaults installSource to "unknown".
function parseInstalledVia(argv: string[]): string | undefined {
	const flag = argv.find((a) => a.startsWith("--installed-via="));
	return flag ? flag.slice("--installed-via=".length) : undefined;
}

// Write ~/.ao/app-state.json so `ao start`'s resolveApp() can find this bundle
// (spec §7.1). The app is the sole writer (invariant 3) and writes every launch.
// A failure here must NOT block startup, so the caller wraps this in try/catch;
// we still surface it via the log.
async function writeAppStateOnLaunch(): Promise<void> {
	// Reuse the same ~/.ao resolution as running.json; the marker lives beside it
	// (the Go side computes its dir as dirname(RunFilePath)). runFilePath() returns
	// null only when the home dir is unresolvable, in which case we cannot place
	// the marker; the caller's try/catch logs it.
	const runFile = runFilePath();
	if (!runFile) {
		throw new Error("cannot resolve ~/.ao run-file path; skipping app-state marker");
	}
	const stateDir = path.dirname(runFile);
	await writeAppStateMarker({
		stateDir,
		updateRestartProtocol: 1,
		appPath: resolveBundlePath(),
		version: app.getVersion(),
		installedVia: parseInstalledVia(process.argv),
		now: () => new Date(),
	});
}

app.whenReady().then(async () => {
	// A macOS pthread condition-variable bug (libuv #5280) can leave every
	// libuv pool thread of this process asleep with work queued: async fs,
	// dns.lookup, crypto and zlib then stop while sockets and timers keep
	// working, so remote hosts read as unreachable until the app restarts.
	// Posting one short pbkdf2 job per worker a minute gives each parked
	// worker a fresh wait generation. The next batch is scheduled only once
	// every callback of this one has returned, so a stuck pool never queues
	// more. Remove once Electron ships a libuv with #5351.
	if (process.platform === "darwin") {
		const poolSize = Math.min(Number.parseInt(process.env.UV_THREADPOOL_SIZE ?? "", 10) || 4, 1024);
		const wakePoolThreads = () => {
			let pending = poolSize;
			for (let i = 0; i < poolSize; i++) {
				pbkdf2("", "", 6000, 32, "sha256", () => {
					if (--pending === 0) setTimeout(wakePoolThreads, 60_000).unref();
				});
			}
		};
		setTimeout(wakePoolThreads, 60_000).unref();
	}
	void refreshGitHubOwners();
	const visibilityKillSwitched = (process.env.AO_TELEMETRY_DISABLED_EVENTS ?? "").split(",").some((name) => name.trim() === "ao.agent_switch.visibility_failure");
	// The approved release gate is intentionally closed. Tests inject the
	// dedicated no-cache sender; the shipping composition creates no visibility
	// network transport until that gate is separately approved.
	agentSwitchVisibilityController = new AgentSwitchVisibilityController({ send: async () => undefined, killSwitched: visibilityKillSwitched, diagnostic: (code) => console.warn("agent switch visibility diagnostic:", code) });
	for (const shellContents of trustedShellWebContents.values()) agentSwitchVisibilityController.registerWindow(shellContents.id);
	const authority = new TelemetryPolicyAuthority({ dataDir: desktopDataDir, packagedDefault: app.isPackaged, platform: process.platform });
	const daemonPolicy = new DaemonTelemetryPolicyClient(() => daemonStatus.state === "ready" && daemonStatus.port ? `http://127.0.0.1:${daemonStatus.port}` : null, (url, init) => net.fetch(url, init));
	const policyController = new DesktopTelemetryController({
		authority,
		daemon: daemonPolicy,
		environmentAllowsEvents: rendererTelemetryEnabled(process.env, app.isPackaged),
		// The desktop error transport is gone with Sentry; the policy controller
		// keeps the seam for consent/purge bookkeeping but nothing ever captures.
		transportFactory: () => Promise.resolve(null),
		visibility: agentSwitchVisibilityController,
		clearRendererQueues: clearRendererTelemetryQueues,
		broadcast: (view) => {
			for (const shellContents of trustedShellWebContents.values()) if (!shellContents.isDestroyed()) shellContents.send(TELEMETRY_POLICY_CHANGED_CHANNEL, view);
		},
	});
	telemetryPolicyController = policyController;
	try { await policyController.initialize(); }
	catch (error) { console.error("telemetry policy bootstrap failed; reporting remains disabled:", error); }
	setInterval(() => { if (telemetryPolicyRetryable(policyController.snapshot())) void policyController.retryPendingCleanup(); }, 1_000).unref();
	// Capture install provenance BEFORE relocation. moveToApplicationsFolder()
	// relaunches from /Applications WITHOUT forwarding our --installed-via arg, and
	// code past a successful move never runs in this instance, so a post-move-only
	// write would record installSource="unknown" and the sticky logic in
	// writeAppStateMarker would then lock it there forever. Writing now (only when
	// the arg is present, i.e. the npm-bootstrap launch) persists the source so the
	// post-move instance preserves it while refreshing appPath to /Applications.
	if (parseInstalledVia(process.argv)) {
		try {
			await writeAppStateOnLaunch();
		} catch (err) {
			console.error("failed to write pre-relocation app-state marker:", err);
		}
	}

	if (!qaPreview && process.platform === "darwin" && app.isPackaged) {
		const bundlePath = resolveBundlePath();
		const action = decideRelocation({
			inApplicationsFolder: app.isInApplicationsFolder(),
			runningVersion: app.getVersion(),
			...inspectInstalledBundle(bundlePath),
		});
		if (action === "handoff") {
			// A stale copy (the original download, a mounted dmg) launching while a
			// newer build sits in /Applications. Relocating here would trash that
			// build and pin the user to this bundle's version forever, so open the
			// install and quit instead. Return before the marker write below: the
			// instance we just launched records the path and version.
			const installed = installedBundlePath(bundlePath);
			console.info(`newer install at ${installed}; handing off and quitting`);
			await shell.openPath(installed);
			app.quit();
			return;
		}
		if (action === "relocate") {
			try {
				// On success this restarts the app from /Applications, so code past
				// here only runs when no move happened (already there, or declined).
				app.moveToApplicationsFolder();
			} catch (err) {
				console.error("relocation to Applications failed:", err);
			}
		}
	}

	// Refresh the marker post-relocation so appPath records the final bundle path;
	// the sticky installSource preserves the value captured above. A marker-write
	// failure is non-fatal: log and continue so the app still boots.
	try {
		await writeAppStateOnLaunch();
	} catch (err) {
		console.error("failed to write app-state marker:", err);
	}

	// A pre-fix bundle cannot be patched retroactively. After the maintained
	// /Applications build runs, offer to retire older AO copies that can still
	// overwrite it if Finder, Spotlight, or an old Dock tile launches them.
	if (!qaPreview) {
		try {
			const { formatStaleAppCopies, retireStaleMacAppCopies } = await import("./main/stale-app-copies");
			await retireStaleMacAppCopies({
				platform: process.platform,
				isPackaged: app.isPackaged,
				runningPath: resolveBundlePath(),
				runningVersion: app.getVersion(),
				confirm: async (copies) => {
					const result = await dialog.showMessageBox({
						type: "warning",
						buttons: ["Move old copies to Trash", "Not now"],
						defaultId: 0,
						cancelId: 1,
						title: "Remove old AO copies",
						message: `Old copies of ${APP_DISPLAY_NAME} can replace your updated app.`,
						detail: `${formatStaleAppCopies(copies)}\n\nMove these copies to Trash to prevent another downgrade. Your AO projects and sessions will not be removed.`,
						noLink: true,
					});
					return result.response === 0;
				},
				trashItem: (candidate) => shell.trashItem(candidate),
				reportFailures: async (paths) => {
					await dialog.showMessageBox({
						type: "warning",
						buttons: ["OK"],
						defaultId: 0,
						title: "Some old copies could not be removed",
						message: "Move these copies to Trash manually before launching AO again.",
						detail: paths.join("\n"),
						noLink: true,
					});
				},
			});
		} catch (err) {
			console.warn("stale AO copy cleanup failed:", err);
		}
	}

	const keybindingRunFile = runFilePath();
	if (keybindingRunFile) {
		keybindingOverrides = await readKeybindingOverrides(path.dirname(keybindingRunFile));
	}

	registerRendererProtocol();
	applyRuntimeAppIcon();
	const initialUiSettings = keybindingRunFile
		? await readUiSettings(path.dirname(keybindingRunFile))
		: { ...DEFAULT_UI_SETTINGS };
	soundNotificationsEnabled = initialUiSettings.soundNotificationsEnabled;
	terminalShellPreference = initialUiSettings.terminalShell;
	if (browserQuitRequested) return;
	if (isTrayEnabled(process.platform)) {
		trayController = createTrayController({
			focusWindow: focusMainWindow,
			openSession: trayLifecycle.openSession,
			quitCompletely: () => app.quit(),
			locale: initialUiSettings.locale,
		});
	}
	if (process.platform === "darwin") {
		powerMonitor.on("shutdown", () => app.quit());
	}
	// Boot the daemon BEFORE the window: the board cannot show until the daemon
	// answers, so give the start a bounded wait instead of racing the first
	// paint. Windows keeps the old order until this path has been tried there.
	await bootDaemonAndWindow({
		startDaemon,
		createWindow,
		isWindows: process.platform === "win32",
		shouldAbort: () => browserQuitRequested,
	});

	// Windows/Linux: on first launch, the deep-link URL may arrive as a
	// process.argv entry (e.g. ao-app://callback?token=...).
	const deepLinkArg = process.argv.find((a) => a.startsWith("ao-app://"));
	if (deepLinkArg) {
		void handleCloudDeepLinkAndFocus(deepLinkArg);
	}

	// Windows/Linux: a folder dropped on the taskbar icon/shortcut while the
	// app was not running launches it with the folder's path in argv. The
	// renderer isn't mounted yet — queue it, flushed on TRAY_RENDERER_READY_CHANNEL.
	const folderPathArg = parseOpenFolderPathArg(process.argv);
	if (folderPathArg) {
		pendingFolderPath = folderPathArg;
	}

	app.on("activate", () => {
		if (!mainWindow) {
			void createWindow().catch((error) => console.error("failed to recreate main window:", error));
		}
	});
});

// Daemon teardown is handled via the OS-native supervisor socket: the daemon
// self-stops ~5s after the last client (this process) drops its connection.
// Quit is never swallowed: desktopQuit runs the browser-quit cleanup once
// under a deadline, then the app really exits and the dropped socket stops
// the app-owned daemon after its grace period. Sessions survive.

app.on("before-quit", (event) => {
	if (chatDraftRisks.length > 0 && !chatDraftQuitConfirmed) {
		event.preventDefault();
		if (confirmUnsafeChatDraftLeave(
			chatDraftRisks,
			(options) => dialog.showMessageBoxSync(options),
			chatDraftDialog,
		)) {
			chatDraftQuitConfirmed = true;
			app.quit();
		}
		return;
	}
	browserQuitRequested = true;
	// Never respawn the daemon while the app is shutting down; the daemon's own
	// link-EOF self-stop (or the orphan-cleanup kill below) handles teardown.
	cancelDaemonAutoRestart();
	disposeBrowserRuntimeLink();
	trayLifecycle.dispose();
	trayController = null;
	if (!browserCleanupComplete) desktopQuit.handleBeforeQuit(event);
});

// Last resort: if the OS-native supervisor link is not actually connected
// (daemon socket never bound, e.g. UDS path-length limit, or addr was null),
// the dropped fd will NOT stop the daemon on quit, so kill it here to avoid an
// orphan. Safe because Phase A made the daemon's SIGTERM non-destructive: it
// exits without tearing down sessions, which survive for the next boot to adopt.
// When the link IS connected we do nothing here and rely on the OS closing the
// fd on exit, which covers crash and SIGKILL uniformly.
//
// AO_KEEP_DAEMON opts out entirely: the daemon is deliberately spawned without a
// supervisor link so it persists across app quit, so this orphan-cleanup kill
// must be skipped — otherwise it would defeat the whole point on quit.
process.on("exit", () => {
	if (daemonProcess && !supervisorLink?.connected && !keepDaemonAlive(process.env)) {
		killDaemon(daemonProcess);
	}
});

app.on("window-all-closed", () => {
	if (process.platform !== "darwin") {
		app.quit();
	}
});
