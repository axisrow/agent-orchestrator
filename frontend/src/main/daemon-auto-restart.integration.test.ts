// @vitest-environment node
import { EventEmitter } from "node:events";
import { readFileSync } from "node:fs";
import path from "node:path";
import vm from "node:vm";
import ts from "typescript";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { daemonExitWasUngraceful, planDaemonAutoRestart } from "./daemon-auto-restart";
import { resolveDaemonFromPort, resolveDaemonFromRunFile } from "../shared/daemon-attach";
import { keepDaemonAlive, shouldLinkOnAttach } from "./daemon-owner";
import { createListenPortScanner, parseRunFile } from "../shared/daemon-discovery";
import { browserDaemonOwnershipDecision, browserRuntimeRecoveryDecision, keepAliveForReplacement, portHolderPidToReplace, RUN_FILE_START_SKEW_MS, shouldReplaceDaemonForStartup } from "../shared/daemon-takeover";

const source = ts.createSourceFile("main.ts", readFileSync(new URL("../main.ts", import.meta.url), "utf8"), ts.ScriptTarget.Latest, true);
const functions = new Set([
	"startDaemon", "startDaemonInner", "killDaemon", "readRunFileState", "cancelDaemonAutoRestart",
	"scheduleDaemonAutoRestart", "daemonAutoRestartMarkerMatches", "stopDaemon", "reportDaemonRestartFailure", "startDaemonForRestart", "restartDaemon",
	"refreshDaemonStatus", "handleBrowserRuntimeRejection", "inspectExistingDaemon", "inspectDaemonPort",
	"gracefullyReplaceDaemonForBrowser", "waitForDaemonExit",
]);
const controllerSource = source.statements.filter((node) => {
	if (ts.isFunctionDeclaration(node)) return functions.has(node.name?.text ?? "");
	if (ts.isVariableStatement(node)) return node.declarationList.declarations.every((declaration) =>
		ts.isIdentifier(declaration.name) && (/^daemon/.test(declaration.name.text) || declaration.name.text === "forceReplaceAdoptedRequested"));
	if (!ts.isExpressionStatement(node) || !ts.isCallExpression(node.expression)) return false;
	const call = node.expression;
	const target = call.expression.getText(source);
	const channel = call.arguments[0];
	return ts.isStringLiteral(channel) && (
		(target === "ipcMain.handle" && ["daemon:start", "daemon:stop", "daemon:restart", "daemon:getStatus"].includes(channel.text)) ||
		(target === "app.on" && channel.text === "before-quit") ||
		(target === "process.on" && channel.text === "exit")
	);
}).map((node) => node.getText(source)).join("\n");
const controller = ts.transpileModule(controllerSource, { compilerOptions: { target: ts.ScriptTarget.ES2022 } }).outputText;

function deferred<T>() {
	let resolve!: (value: T) => void;
	const promise = new Promise<T>((done) => { resolve = done; });
	return { promise, resolve };
}

function setup(qaPreview = false, qaSshOnly = false, service = false) {
	let marker: string | Error = JSON.stringify({ pid: 42, port: 3001 });
	const read = vi.fn(async () => {
		if (marker instanceof Error) throw marker;
		return marker;
	});
	const unlink = vi.fn(async (): Promise<void> => { marker = Object.assign(new Error("missing"), { code: "ENOENT" }); });
	const children: Array<EventEmitter & { pid: number; stdout: EventEmitter; stderr: EventEmitter; stdin: { on: () => void; end: () => void }; kill: ReturnType<typeof vi.fn>; unref: ReturnType<typeof vi.fn> }> = [];
	const spawn = vi.fn((_command: string, _args: string[], _options: { env: Record<string, string>; stdio: unknown }) => {
		const child = Object.assign(new EventEmitter(), {
			pid: 42 + children.length, stdout: new EventEmitter(), stderr: new EventEmitter(),
			stdin: { on() {}, end() {} }, kill: vi.fn(), unref: vi.fn(),
		});
		children.push(child);
		return child;
	});
	const ipc = new Map<string, () => Promise<unknown> | unknown>();
	const app = new EventEmitter();
	const processEvents = new EventEmitter();
	Object.assign(app, { isPackaged: false, getAppPath: () => "/owned/lab" });
	const fetchMock = vi.fn(async (): Promise<unknown> => ({ ok: true, status: 202 }));
	const probe = vi.fn(async (): Promise<unknown> => null);
	const kill = vi.fn();
	const processStart = vi.fn(async (): Promise<number | null> => null);
	const inspect = vi.fn(async (): Promise<unknown> => null);
	const direct = vi.fn(async (_deps: Parameters<typeof resolveDaemonFromPort>[0]): Promise<unknown> => null);
	const identity = vi.fn((): string | null => service ? "Different bundled binary" : null);
	const stage = vi.fn(async (): Promise<void> => undefined);
	const supervisorDisposed = vi.fn();
	const establishSupervisorLink = vi.fn();
	const daemonEnv = vi.fn((keep: boolean) => ({ AO_OWNER: keep ? "persistent" : "app" }));
	const env: Record<string, string | undefined> = {};
	const identifyPortHolder = vi.fn(portHolderPidToReplace);
	const context = vm.createContext({
		qaPreview,
		qaSshOnly,
		console, Date, setTimeout, clearTimeout, setInterval, clearInterval, Buffer, path,
		openSync: vi.fn(() => 73), closeSync: vi.fn(),
		process: { on: processEvents.on.bind(processEvents), env, platform: "linux", resourcesPath: "/owned/lab", kill },
		os: { homedir: () => "/owned/home" }, app, ipcMain: { handle: (name: string, handler: () => unknown) => ipc.set(name, handler) },
		browserQuitRequested: false, daemonOutput: "", supervisorLink: { dispose: supervisorDisposed }, appRunId: "test-app",
		browserRuntimeRecoveryDecision, browserRuntimeRecoveryAttempted: false,
		forceReplaceAdoptedRequested: false, cachedShellEnv: {}, earlyShellEnvProbe: null,
		repairDevAcpRuntime: async () => undefined, ensureShellEnv: async () => undefined,
		resolveDaemonLaunch: () => ({ command: "/owned/ao", args: [], cwd: "/owned/data", source: service ? "bundled" : "override", shell: false }),
		daemonLaunchEnv: () => ({}), resolveDaemonFromRunFile, browserDaemonOwnershipDecision,
		shouldReplaceDaemonForStartup, keepAliveForReplacement, fetch: fetchMock,
		shouldLinkOnAttach, establishSupervisorLink, resolveDaemonFromPort: direct,
		resolvedDaemonPort: () => 3001, readDaemonProbe: probe, daemonIdentityError: identity,
		runFilePath: () => "/owned/running.json", parseRunFile, readFile: read, rm: unlink,
		portHolderPidToReplace: identifyPortHolder, RUN_FILE_START_SKEW_MS, readProcessStartMs: processStart, processAlive: () => service,
		mkdir: vi.fn(), existsSync: () => true, ensureBundledTmuxStaged: stage, keepDaemonAlive,
		spawn, daemonEnv, browserRuntimeToken: "test-only", createListenPortScanner,
		RUN_FILE_FRESHNESS_SKEW_MS: 1000, RUN_FILE_POLL_MS: 100, PORT_DISCOVERY_TIMEOUT_MS: 5000,
		DAEMON_REPLACE_SHUTDOWN_WINDOW_MS: 8000, DAEMON_REPLACE_TOTAL_BUDGET_MS: 60000, DAEMON_REPLACE_KILL_WINDOW_MS: 2000, DAEMON_REPLACE_POLL_MS: 100,
		DAEMON_RESTART_STOP_TIMEOUT_MS: 5000, appendDaemonOutput: vi.fn(), slowDaemonStartupStatus: () => ({ state: "starting" }),
		openDaemonLog: vi.fn(), writeDaemonLog: vi.fn(), closeDaemonLog: vi.fn(), daemonLogPath: () => "/owned/daemon.log",
		planDaemonAutoRestart, daemonExitWasUngraceful, disposeBrowserRuntimeLink: vi.fn(), captureSideChatState: async () => undefined,
		desktopQuit: { handleBeforeQuit: () => false }, chatDraftRisks: [], browserCleanupComplete: true,
		disposeBrowserStreamLink: vi.fn(), trayLifecycle: { dispose: vi.fn() },
	});
	vm.runInContext(`${controller}\nfunction setDaemonStatus(status) { daemonStatus = status; }`, context);
	if (!service) context.inspectExistingDaemon = inspect;
	return {
		read, unlink, spawn, children, identifyPortHolder, processStart, fetch: fetchMock, probe, kill, inspect, direct, identity, stage, supervisorDisposed, establishSupervisorLink, daemonEnv, env,
		setMarker(value: string | Error) { marker = value; },
		start: () => ipc.get("daemon:start")!(), stop: () => ipc.get("daemon:stop")!(), restart: () => ipc.get("daemon:restart")!(),
		status: () => vm.runInContext("daemonStatus", context),
		refresh: () => ipc.get("daemon:getStatus")!(),
		rejectRuntime: () => vm.runInContext('handleBrowserRuntimeRejection("invalid-token")', context),
		quit: () => app.emit("before-quit", { preventDefault: vi.fn() }),
		exit: () => processEvents.emit("exit"),
		crash(code: number | null = 1, signal: string | null = null) { children.at(-1)!.emit("exit", code, signal); },
	};
}

beforeEach(() => vi.useFakeTimers());
afterEach(() => vi.useRealTimers());

describe("main.ts daemon lifecycle wiring with controlled I/O", () => {
	it("keeps local daemons untouched when the SSH-only QA window starts or restarts", async () => {
		const h = setup(true, true);
		await h.start();
		await h.restart();
		expect(h.inspect).not.toHaveBeenCalled();
		expect(h.direct).not.toHaveBeenCalled();
		expect(h.spawn).not.toHaveBeenCalled();
		expect(h.kill).not.toHaveBeenCalled();
	});

	it("restarts a crashed child through the actual startup path", async () => {
		const h = setup();
		await h.start();
		h.crash();
		await vi.advanceTimersByTimeAsync(1000);
		expect(h.spawn).toHaveBeenCalledTimes(2);
	});

	it.each(["stop", "restart", "quit"] as const)("invalidates an exit-classification read on %s", async (action) => {
		const h = setup();
		await h.start();
		const held = deferred<string>();
		h.read.mockImplementationOnce(() => held.promise);
		h.crash();
		await h[action]();
		const starts = h.spawn.mock.calls.length;
		held.resolve(JSON.stringify({ pid: 42, port: 3001 }));
		await vi.advanceTimersByTimeAsync(2000);
		expect(h.spawn).toHaveBeenCalledTimes(starts);
	});

	it.each(["stop", "restart", "quit"] as const)("invalidates a timer read on %s", async (action) => {
		const h = setup();
		await h.start();
		h.crash();
		await vi.advanceTimersByTimeAsync(0);
		const held = deferred<string>();
		h.read.mockImplementationOnce(() => held.promise);
		await vi.advanceTimersByTimeAsync(1000);
		await h[action]();
		const starts = h.spawn.mock.calls.length;
		held.resolve(JSON.stringify({ pid: 42, port: 3001 }));
		await vi.advanceTimersByTimeAsync(1000);
		expect(h.spawn).toHaveBeenCalledTimes(starts);
	});

	it("does not resurrect after stop while stale-marker removal is in flight", async () => {
		const h = setup();
		await h.start();
		const held = deferred<void>();
		h.unlink.mockImplementationOnce(() => held.promise);
		h.stage.mockImplementationOnce(() => held.promise);
		h.crash();
		await vi.advanceTimersByTimeAsync(1000);
		h.stop();
		held.resolve();
		await vi.advanceTimersByTimeAsync(2000);
		expect(h.spawn).toHaveBeenCalledTimes(1);
		expect(h.unlink).not.toHaveBeenCalled();
		expect(h.status()).toEqual({ state: "stopped" });
	});

	it("recovers a signal crash whose marker was initially absent", async () => {
		const h = setup();
		await h.start();
		h.setMarker(Object.assign(new Error("missing"), { code: "ENOENT" }));
		h.crash(null, "SIGKILL");
		await vi.advanceTimersByTimeAsync(1000);
		expect(h.spawn).toHaveBeenCalledTimes(2);
	});

	it.each(["removed", "successor", "malformed", "unreadable"])("stands down when the crash marker becomes %s", async (state) => {
		const h = setup();
		await h.start();
		h.crash(null, "SIGKILL");
		await vi.advanceTimersByTimeAsync(0);
		h.setMarker(state === "successor" ? JSON.stringify({ pid: 99, port: 3001 }) : state === "malformed" ? "{" : Object.assign(new Error(state), { code: state === "removed" ? "ENOENT" : "EACCES" }));
		await vi.advanceTimersByTimeAsync(2000);
		expect(h.spawn).toHaveBeenCalledTimes(1);
		expect(h.unlink).not.toHaveBeenCalled();
		expect(h.fetch).not.toHaveBeenCalled();
	});

	it("does not treat an unreadable or malformed initial marker as missing on signal", async () => {
		for (const marker of ["{", Object.assign(new Error("denied"), { code: "EACCES" })]) {
			const h = setup();
			await h.start();
			h.setMarker(marker);
			h.crash(null, "SIGKILL");
			await vi.advanceTimersByTimeAsync(2000);
			expect(h.spawn).toHaveBeenCalledTimes(1);
		}
	});

	it("honors a graceful nonzero CLI stop", async () => {
		const h = setup();
		await h.start();
		h.setMarker(Object.assign(new Error("missing"), { code: "ENOENT" }));
		h.crash(1);
		await vi.advanceTimersByTimeAsync(2000);
		expect(h.spawn).toHaveBeenCalledTimes(1);
	});

	it("manual Start cancels a pending timer and resets the crash budget", async () => {
		const h = setup();
		await h.start();
		h.crash();
		await vi.advanceTimersByTimeAsync(0);
		await h.start();
		h.setMarker(JSON.stringify({ pid: 43, port: 3001 }));
		h.crash();
		await vi.advanceTimersByTimeAsync(1000);
		expect(h.spawn).toHaveBeenCalledTimes(3);
	});

	it("does not replace a successor discovered after the timer validation", async () => {
		const h = setup();
		await h.start();
		h.inspect.mockResolvedValueOnce({ status: { state: "ready", port: 3001 }, owner: "app", appRunId: "successor" });
		h.crash();
		await vi.advanceTimersByTimeAsync(2000);
		expect(h.spawn).toHaveBeenCalledTimes(1);
		expect(h.fetch).not.toHaveBeenCalled();
	});

	it("manual Start supersedes an automatic startup awaiting I/O", async () => {
		const h = setup();
		await h.start();
		const held = deferred<void>();
		h.stage.mockImplementationOnce(() => held.promise);
		h.crash();
		await vi.advanceTimersByTimeAsync(1000);
		const manualStart = h.start();
		held.resolve();
		await manualStart;
		await vi.advanceTimersByTimeAsync(0);
		expect(h.spawn).toHaveBeenCalledTimes(2);
	});

	it("uses the full bounded backoff through repeated actual child exits", async () => {
		const h = setup();
		await h.start();
		for (const delay of [1000, 2000, 4000, 8000, 16000, 30000]) {
			h.setMarker(JSON.stringify({ pid: h.children.at(-1)!.pid, port: 3001 }));
			h.crash();
			const count = h.spawn.mock.calls.length;
			await vi.advanceTimersByTimeAsync(delay - 1);
			expect(h.spawn).toHaveBeenCalledTimes(count);
			await vi.advanceTimersByTimeAsync(1);
			expect(h.spawn).toHaveBeenCalledTimes(count + 1);
		}
		h.setMarker(JSON.stringify({ pid: h.children.at(-1)!.pid, port: 3001 }));
		h.crash();
		await vi.advanceTimersByTimeAsync(30000);
		expect(h.spawn).toHaveBeenCalledTimes(7);
	});

	it("never replaces a direct-probe successor", async () => {
		const h = setup();
		await h.start();
		h.direct.mockResolvedValueOnce({ state: "ready", port: 3001 });
		h.crash();
		await vi.advanceTimersByTimeAsync(1000);
		expect(h.spawn).toHaveBeenCalledTimes(1);
		expect(h.fetch).not.toHaveBeenCalled();
	});

	it("revalidates the marker after asynchronous startup preparation", async () => {
		const h = setup();
		await h.start();
		const held = deferred<void>();
		h.stage.mockImplementationOnce(() => held.promise);
		h.crash();
		await vi.advanceTimersByTimeAsync(1000);
		h.setMarker(JSON.stringify({ pid: 99, port: 3001 }));
		held.resolve();
		await vi.advanceTimersByTimeAsync(0);
		expect(h.spawn).toHaveBeenCalledTimes(1);
		expect(h.unlink).not.toHaveBeenCalled();
	});

	it.each(["stop", "restart", "quit"] as const)("invalidates the final pre-spawn read on %s", async (action) => {
		const h = setup();
		await h.start();
		const held = deferred<string>();
		h.stage.mockImplementationOnce(async () => { h.read.mockImplementationOnce(() => held.promise); });
		h.crash();
		await vi.advanceTimersByTimeAsync(1000);
		await h[action]();
		const count = h.spawn.mock.calls.length;
		held.resolve(JSON.stringify({ pid: 42, port: 3001 }));
		await vi.advanceTimersByTimeAsync(0);
		expect(h.spawn).toHaveBeenCalledTimes(count);
	});

	it("does not overwrite explicit stop with a late preparation failure", async () => {
		const h = setup();
		await h.start();
		const held = deferred<void>();
		h.stage.mockImplementationOnce(async () => { await held.promise; throw new Error("staging failed"); });
		h.crash();
		await vi.advanceTimersByTimeAsync(1000);
		h.stop();
		held.resolve();
		await vi.advanceTimersByTimeAsync(0);
		expect(h.status()).toEqual({ state: "stopped" });
		expect(h.spawn).toHaveBeenCalledTimes(1);
	});

	it("status polling after a crash does not take over a successor", async () => {
		const h = setup();
		await h.start();
		h.crash();
		await vi.advanceTimersByTimeAsync(0);
		h.inspect.mockResolvedValue({ status: { state: "ready", port: 3001, pid: 99 }, owner: "app", appRunId: "successor" });
		h.setMarker(JSON.stringify({ pid: 99, port: 3001 }));
		await h.refresh();
		await vi.advanceTimersByTimeAsync(2000);
		expect(h.spawn).toHaveBeenCalledTimes(1);
		expect(h.fetch).not.toHaveBeenCalled();
		expect(h.status()).toEqual({ state: "ready", port: 3001, pid: 99 });
	});

	it("automatic runtime rejection recovery after a crash does not take over a successor", async () => {
		const h = setup();
		await h.start();
		h.crash();
		await vi.advanceTimersByTimeAsync(0);
		h.setMarker(JSON.stringify({ pid: 99, port: 3001 }));
		h.rejectRuntime();
		await vi.advanceTimersByTimeAsync(2000);
		expect(h.spawn).toHaveBeenCalledTimes(1);
		expect(h.fetch).not.toHaveBeenCalled();
	});

	it("preserves normal startup takeover before any owned child has crashed", async () => {
		const h = setup();
		h.inspect.mockResolvedValue({ status: { state: "ready", port: 3001, pid: 99 }, owner: "app", appRunId: "previous-launch" });
		await h.refresh();
		expect(h.fetch).toHaveBeenCalledTimes(1);
		expect(h.spawn).toHaveBeenCalledTimes(1);
	});


	it("QA Preview refuses run-file daemon ownership instead of attaching or replacing", async () => {
		const h = setup(true);
		h.inspect.mockResolvedValue({ status: { state: "ready", port: 3001, pid: 99 }, owner: "app", appRunId: "previous-launch" });
		await h.start();
		expect(h.status()).toMatchObject({ state: "error", code: "not_ready", message: "QA Preview will not attach to an existing daemon." });
		expect(h.fetch).not.toHaveBeenCalled();
		expect(h.kill).not.toHaveBeenCalled();
		expect(h.establishSupervisorLink).not.toHaveBeenCalled();
		expect(h.spawn).not.toHaveBeenCalled();
	});

	it("QA Preview refuses a daemon found directly on its port", async () => {
		const h = setup(true);
		h.direct.mockResolvedValue({ state: "ready", port: 3001, pid: 99 });
		await h.start();
		expect(h.status()).toMatchObject({ state: "error", code: "not_ready", message: "QA Preview port is occupied; refusing daemon attachment or replacement." });
		expect(h.fetch).not.toHaveBeenCalled();
		expect(h.kill).not.toHaveBeenCalled();
		expect(h.establishSupervisorLink).not.toHaveBeenCalled();
		expect(h.spawn).not.toHaveBeenCalled();
	});

	it("QA Preview status polling cannot adopt a daemon it did not spawn", async () => {
		const h = setup(true);
		h.inspect.mockResolvedValue({ status: { state: "ready", port: 3001, pid: 99 }, owner: "app", appRunId: "previous-launch" });
		const before = h.status();
		await h.refresh();
		expect(h.status()).toEqual(before);
		expect(h.inspect).not.toHaveBeenCalled();
		expect(h.fetch).not.toHaveBeenCalled();
		expect(h.spawn).not.toHaveBeenCalled();
	});

	it("QA Preview never attempts to identify or signal an orphan port holder", async () => {
		const h = setup(true);
		h.setMarker(JSON.stringify({ pid: 99, port: 3001 }));
		h.probe.mockResolvedValueOnce({ status: "ok", service: "agent-orchestrator-daemon", pid: 99 });
		await h.start();
		expect(h.identifyPortHolder).not.toHaveBeenCalled();
		expect(h.kill).not.toHaveBeenCalled();
		expect(h.unlink).not.toHaveBeenCalled();
	});

	it("disposes the dead child's supervisor reconnect loop before classifying its exit", async () => {
		const h = setup();
		await h.start();
		const held = deferred<string>();
		h.read.mockImplementationOnce(() => held.promise);
		h.crash();
		expect(h.supervisorDisposed).toHaveBeenCalledTimes(1);
		held.resolve(JSON.stringify({ pid: 99, port: 3001 }));
		await vi.advanceTimersByTimeAsync(2000);
		expect(h.spawn).toHaveBeenCalledTimes(1);
	});

	it.each(["persistent", "", undefined])("opens and quits without touching a service (owner %s)", async (owner) => {
		const h = setup(false, false, true);
		h.setMarker(JSON.stringify({ pid: 99, port: 4317, owner, appRunId: "previous-launch" }));
		h.probe.mockResolvedValue({ pid: 99, executablePath: "/service/ao" });
		const expected = { state: "ready", port: 4317, pid: 99, owner: owner || "headless" };
		expect(await h.refresh()).toMatchObject(expected);
		expect(await h.start()).toMatchObject(expected);
		h.rejectRuntime();
		h.quit();
		h.exit();
		await vi.advanceTimersByTimeAsync(6000);
		expect(h.status()).toMatchObject(expected);
		expect(h.establishSupervisorLink).not.toHaveBeenCalled();
		expect(h.fetch).not.toHaveBeenCalled();
		expect(h.kill).not.toHaveBeenCalled();
		expect(h.unlink).not.toHaveBeenCalled();
		expect(h.spawn).not.toHaveBeenCalled();
	});

	it.each([
		["missing", new Error("ENOENT")],
		["malformed", "{"],
		["stale", JSON.stringify({ pid: 42, port: 3001, owner: "app" })],
	] as const)("keeps a direct attachment across refreshes with a %s marker", async (_, marker) => {
		const h = setup(false, false, true);
		h.setMarker(marker);
		h.direct.mockImplementation(resolveDaemonFromPort);
		h.identity.mockReturnValue(null);
		h.probe.mockResolvedValue({ pid: 99 });
		const expected = { state: "ready", pid: 99, port: 3001, owner: "headless" };
		expect(await h.start()).toMatchObject(expected);
		expect(await h.refresh()).toMatchObject(expected);
		expect(await h.refresh()).toMatchObject(expected);
		h.rejectRuntime();
		expect(h.fetch).not.toHaveBeenCalled();
		expect(h.establishSupervisorLink).not.toHaveBeenCalled();
		expect(h.spawn).not.toHaveBeenCalled();
		expect(h.kill).not.toHaveBeenCalled();
	});

	it("keeps checking a service when its valid marker disappears between polls", async () => {
		const h = setup(false, false, true);
		h.setMarker(JSON.stringify({ pid: 99, port: 4317, owner: "persistent" }));
		h.direct.mockImplementation(resolveDaemonFromPort);
		h.identity.mockReturnValue(null);
		h.probe.mockResolvedValue({ pid: 99 });
		expect(await h.start()).toMatchObject({ state: "ready", owner: "persistent" });
		h.setMarker(new Error("ENOENT"));
		expect(await h.refresh()).toMatchObject({ state: "ready", pid: 99, port: 4317, owner: "persistent" });
		expect(h.fetch).not.toHaveBeenCalled();
		expect(h.establishSupervisorLink).not.toHaveBeenCalled();
	});

	it("does not restore a stopped attachment from a late port response", async () => {
		const h = setup();
		const ready = { state: "ready", pid: 99, port: 3001 };
		h.direct.mockResolvedValueOnce(ready);
		await h.start();
		const pending = deferred<typeof ready>();
		h.direct.mockReturnValueOnce(pending.promise);
		const refresh = h.refresh();
		await vi.advanceTimersByTimeAsync(0);
		expect(h.direct).toHaveBeenCalledTimes(2);
		h.stop();
		pending.resolve(ready);
		expect(await refresh).toEqual({ state: "stopped" });
	});

	it("revalidates readiness and identity on direct refresh and detects a lost listener", async () => {
		const h = setup(false, false, true);
		h.setMarker(new Error("ENOENT"));
		h.direct.mockImplementation(resolveDaemonFromPort);
		h.identity.mockReturnValue(null);
		h.probe.mockResolvedValue({ pid: 99 });
		expect(await h.start()).toMatchObject({ state: "ready" });
		h.probe.mockResolvedValueOnce({ pid: 99 }).mockResolvedValueOnce({ pid: 100 });
		expect(await h.refresh()).toMatchObject({ state: "error", code: "not_ready" });
		h.identity.mockReturnValue("Different bundled binary");
		expect(await h.refresh()).toMatchObject({ state: "error", code: "identity_mismatch" });
		h.probe.mockResolvedValue(null);
		expect(await h.refresh()).toMatchObject({ state: "stopped", code: "daemon_unreachable" });
		expect(h.fetch).not.toHaveBeenCalled();
		expect(h.spawn).not.toHaveBeenCalled();
		expect(h.kill).not.toHaveBeenCalled();
	});

	it("never posts shutdown when readiness reports a successor PID", async () => {
		const h = setup(false, false, true);
		h.setMarker(JSON.stringify({ pid: 42, port: 3001, owner: "app" }));
		h.probe.mockResolvedValueOnce({ pid: 42 }).mockResolvedValueOnce({ pid: 99 });
		await h.start();
		expect(h.fetch).not.toHaveBeenCalled();
		expect(h.status()).toMatchObject({ state: "error", code: "not_ready" });
		expect(h.spawn).not.toHaveBeenCalled();
		expect(h.kill).not.toHaveBeenCalled();
	});

	it("rechecks ownership before shutdown even when the PID and port still match", async () => {
		const h = setup();
		const status = { state: "ready", port: 3001, pid: 42 };
		h.inspect.mockResolvedValueOnce({ status, owner: "app" })
			.mockResolvedValue({ status, owner: "persistent" });
		await h.start();
		expect(h.fetch).not.toHaveBeenCalled();
		expect(h.spawn).not.toHaveBeenCalled();
		expect(h.kill).not.toHaveBeenCalled();
	});

	it("starts without signaling a process that reused a dead service PID", async () => {
		const h = setup(false, false, true);
		h.setMarker(JSON.stringify({ pid: 99, port: 3001, owner: "persistent", startedAt: "2026-01-01T00:00:00Z" }));
		h.processStart.mockResolvedValue(Date.parse("2026-12-01T00:00:00Z"));
		await h.start();
		expect(h.spawn).toHaveBeenCalledTimes(1);
		expect(h.processStart).toHaveBeenCalledWith(99);
		expect(h.kill).not.toHaveBeenCalled();
		expect(h.unlink).not.toHaveBeenCalled();
	});

	it.each([null, 0, RUN_FILE_START_SKEW_MS])("protects a possible service with start offset %s", async (offset) => {
		const h = setup(false, false, true);
		const startedAt = "2026-01-01T00:00:00Z";
		h.setMarker(JSON.stringify({ pid: 99, port: 3001, startedAt }));
		h.processStart.mockResolvedValue(offset === null ? null : Date.parse(startedAt) + offset);
		expect(await h.start()).toMatchObject({ state: "error", code: "not_ready" });
		expect(h.kill).not.toHaveBeenCalled();
		expect(h.unlink).not.toHaveBeenCalled();
		expect(h.spawn).not.toHaveBeenCalled();
	});

	it.each([
		{ name: "environment-selected persistent", initialEnv: "1", nextEnv: "1", keep: true },
		{ name: "ordinary app-owned", initialEnv: undefined, nextEnv: undefined, keep: false },
		{ name: "persistent after its environment flag is removed", initialEnv: "1", nextEnv: undefined, keep: true },
		{ name: "app-owned after its environment flag is enabled", initialEnv: undefined, nextEnv: "1", keep: false },
	])("preserves captured $name launch mode through automatic recovery", async ({ initialEnv, nextEnv, keep }) => {
		const h = setup();
		h.env.AO_KEEP_DAEMON = initialEnv;
		await h.start();
		h.setMarker(JSON.stringify({ pid: 42, port: 3001, startedAt: new Date().toISOString() }));
		await vi.advanceTimersByTimeAsync(100);
		h.env.AO_KEEP_DAEMON = nextEnv;
		h.crash();
		await vi.advanceTimersByTimeAsync(1000);
		h.setMarker(JSON.stringify({ pid: 43, port: 3001, startedAt: new Date().toISOString() }));
		await vi.advanceTimersByTimeAsync(100);
		expect(h.spawn).toHaveBeenCalledTimes(2);
		expect(h.daemonEnv.mock.calls.map(([value]) => value)).toEqual([keep, keep]);
		for (const [, , options] of h.spawn.mock.calls) {
			expect(options.env.AO_OWNER).toBe(keep ? "persistent" : "app");
			expect(options.stdio).toEqual(keep ? ["pipe", 73, 73] : "pipe");
		}
		for (const child of h.children) expect(child.unref).toHaveBeenCalledTimes(keep ? 1 : 0);
		expect(h.establishSupervisorLink).toHaveBeenCalledTimes(keep ? 0 : 2);
	});
});

// Regression tests for fork issue #246: a takeover that already accepted
// POST /shutdown must end with exactly one daemon serving, even when the old
// daemon dies slower than the fast shutdown window (the 2026-11-02 outage:
// a stale-session teardown tail stretched the death to 20s and the failed
// replace left zero daemons behind).
describe("ownership replace survives a slow-shutdown daemon", () => {
	const oldDaemonProbe = { status: "ok", service: "agent-orchestrator-daemon", pid: 99 };
	function replaceHarness() {
		const h = setup();
		h.inspect.mockResolvedValue({ status: { state: "ready", port: 3001, pid: 99 }, owner: "app", appRunId: "previous-launch" });
		return h;
	}

	it.each([
		{ name: "dies within the fast window", downAfterMs: 4_000 },
		{ name: "dies past the fast window (2026-11-02 outage timing)", downAfterMs: 20_000 },
	])("spawns the replacement when the old daemon $name", async ({ downAfterMs }) => {
		const h = replaceHarness();
		const t0 = Date.now();
		h.probe.mockImplementation(async () => (Date.now() < t0 + downAfterMs ? oldDaemonProbe : null));
		const started = h.refresh();
		// While the doomed daemon still serves, nothing is spawned and the status
		// is no terminal error; daemon:getStatus awaits the memoized startup, so
		// there is no daemon_unreachable window either.
		await vi.advanceTimersByTimeAsync(Math.min(9_000, downAfterMs - 100));
		expect(h.spawn).not.toHaveBeenCalled();
		expect((h.status() as { state?: string }).state).not.toBe("error");
		// The daemon dies; the replace keeps waiting and then spawns exactly once.
		await vi.advanceTimersByTimeAsync(downAfterMs);
		await started;
		expect(h.fetch).toHaveBeenCalledTimes(1);
		expect(h.kill).not.toHaveBeenCalled();
		expect(h.spawn).toHaveBeenCalledTimes(1);
		// The same launch settles to ready through the run-file handshake.
		h.setMarker(JSON.stringify({ pid: 42, port: 3001, startedAt: new Date().toISOString() }));
		await vi.advanceTimersByTimeAsync(400);
		expect(h.status()).toEqual({ state: "ready", port: 3001, pid: 42, owner: "app" });
	});

	it("does not escalate when a service takes over during shutdown", async () => {
		const h = replaceHarness();
		h.probe.mockResolvedValue(oldDaemonProbe);
		const started = h.start();
		await vi.advanceTimersByTimeAsync(1000);
		expect(h.fetch).toHaveBeenCalledTimes(1);
		h.inspect.mockResolvedValue({ status: { state: "ready", port: 3001, pid: 100 }, owner: "persistent" });
		await vi.advanceTimersByTimeAsync(70_000);
		await started;
		expect(h.kill).not.toHaveBeenCalled();
		expect(h.spawn).not.toHaveBeenCalled();
	});

	it("escalates to SIGKILL when the daemon still serves after the total budget", async () => {
		const h = replaceHarness();
		const t0 = Date.now();
		// Wedged teardown: serves until shortly after the 8s window + 60s budget,
		// dies only after the kill.
		h.probe.mockImplementation(async () => (Date.now() < t0 + 68_500 ? oldDaemonProbe : null));
		const started = h.refresh();
		await vi.advanceTimersByTimeAsync(68_200);
		expect(h.kill).toHaveBeenCalledWith(-99, "SIGKILL");
		await vi.advanceTimersByTimeAsync(2_000);
		await started;
		expect(h.kill).toHaveBeenCalledTimes(1);
		expect(h.spawn).toHaveBeenCalledTimes(1);
	});

	it("surfaces an error only when the daemon outlives even SIGKILL", async () => {
		const h = replaceHarness();
		h.probe.mockResolvedValue(oldDaemonProbe);
		const started = h.refresh();
		await vi.advanceTimersByTimeAsync(71_000);
		await started;
		expect(h.kill).toHaveBeenCalledWith(-99, "SIGKILL");
		expect(h.spawn).not.toHaveBeenCalled();
		const status = h.status() as { state?: string; code?: string; message?: string };
		expect(status).toMatchObject({ state: "error", code: "not_ready" });
		expect(status.message).toContain("did not stop");
	});
});
