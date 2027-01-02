import { execFile, spawn, type ChildProcess } from "node:child_process";
import { homedir } from "node:os";
import { isIP } from "node:net";
import { join } from "node:path";
import { createInterface } from "node:readline";
import { promisify } from "node:util";
import type { BaseWindow, IpcMain, IpcMainEvent, WebContents } from "electron";
import { isQaShellId, isShellInputGeneration, type RemoteShellInput, hasRemoteWorkerAuthority, remoteWorkerEnded, type EndpointReply, type EndpointRequest, type HostSnapshot, type ManualClaudeTarget, type RemoteInputTarget, type SshTarget, type SshTaskReply, type SshCatalogEntry, type SshHostFailure, type SshFailureDiagnostic, type SshAutoRequest, type SshAutoReply, type SshBoundReply, type SshTerminalRetirement } from "../shared/host-snapshot";
import { terminalReadOnlyFromEnv } from "../shared/launch-env";
import { verifiedSnapshot } from "./verified-snapshot";
import {
	acknowledgeExistingSshTraffic, beginPassiveSshCheck, passiveSshBlocksExistingHumanInput, passiveSshBlocksNewAction,
	settlePassiveSshCheck, verifiedSshHealth, SSH_MISSED_CHECK_RETRY_MS, SSH_RECENT_TRAFFIC_MS,
	type PassiveSshBinding, type PassiveSshHealth, type PassiveSshResult,
} from "../shared/ssh-host-health";
import { resolveSshAutoTarget } from "./ssh-auto-profile";
import { readSshHealthView, sameSshHealthBinding } from "../shared/ssh-health-view";

const execute = promisify(execFile);
type SshOperation = "snapshot" | "terminal" | "endpoint" | "task";
// Frames toward the host keep the cap its relay enforces. The daemon merges
// PTY output into frames of up to 256 KiB before base64, so a frame from the
// host is several times larger.
const sendLimit = 64 * 1024;
const outputLimit = 512 * 1024;
const sessionLimit = 128;
const sessionId = /^[A-Za-z0-9_-]+(?:\.[A-Za-z0-9_-]+)*$/;

function validHost(host: string) {
	if (isIP(host) === 4) return true;
	// Only literal IPv4 or ASCII DNS names; never an SSH option, URL, alias
	// containing a user/port, or a numeric address with ambiguous syntax.
	return host.length <= 253 && !/^[0-9.]+$/.test(host)
		&& host.split(".").every(label => /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/i.test(label));
}

export function isTrustedSshTarget(value: unknown): value is SshTarget {
	if (!value || typeof value !== "object") return false;
	const { host, user, port, profile } = value as SshTarget;
	const keys = Object.keys(value);
	if (typeof host !== "string" || typeof user !== "string" || !/^[a-z_][a-z0-9_-]{0,31}$/i.test(user)
		|| !Number.isInteger(port) || port < 1 || port > 65535
		|| !["host", "user", "port"].every(key => keys.includes(key))) return false;
	return host === "127.0.0.1" ? keys.length === 3 && profile === undefined
		: keys.length === 4 && keys.includes("profile") && (profile === "pilot" || profile === "windows-pilot") && validHost(host);
}

export function isLocalTarget(value: unknown): value is SshTarget {
	return isTrustedSshTarget(value) && value.host === "127.0.0.1";
}

const pinKey = ({ host, port, user }: SshTarget) => `${user}@${host.toLowerCase()}:${port}`;
const targetKey = (target: SshTarget) => `${target.profile ?? "local"}:${pinKey(target)}`;
const autoKey = (target: Pick<SshTarget, "host" | "port" | "user">) => `auto:${pinKey(target)}`;
function autoConcrete(target: SshAutoRequest, profile: "pilot" | "windows-pilot"): SshTarget {
	return { host: target.host, port: target.port, user: target.user, profile };
}

// Auto cannot pass the ordinary target validator, terminal IPC or catalog.
export function isTrustedSshAutoRequest(value: unknown): value is SshAutoRequest {
	if (!value || typeof value !== "object") return false;
	const target = value as SshAutoRequest;
	return target.profile === "auto" && target.host !== "127.0.0.1" &&
		Object.keys(target).length === 4 && ["host", "port", "user", "profile"].every(key => Object.hasOwn(target, key)) &&
		isTrustedSshTarget(autoConcrete(target, "pilot"));
}

// All command profiles are immutable literals. The remote pilot's wrapper
// selects its own daemon on the host; the renderer never supplies a path.
function remoteCommand(target: SshTarget, operation: SshOperation) {
	if (!isTrustedSshTarget(target) || (!isLocalTarget(target) && operation !== "snapshot" && operation !== "terminal")) throw new Error("Untrusted SSH target");
	if (target.profile === "windows-pilot") {
		return `cmd.exe /d /c call "%USERPROFILE%\\.local\\bin\\superao-qa.cmd" remote-host ${operation}`;
	}
	return `${isLocalTarget(target) ? "ao" : "~/.local/bin/superao-qa"} remote-host ${operation}`;
}

// No shell, config hooks, forwarding, prompts, passwords or private key files.
// Trust must already exist for this exact host and port in OpenSSH known_hosts.
function sshInvocation(target: SshTarget, operation: SshOperation, stream: boolean) {
	const { host, port, user } = target;
	const remote = remoteCommand(target, operation);
	const home = homedir();
	const knownHosts = join(home, ".ssh", "known_hosts");
	return {
		knownHosts,
		options: {
			env: { HOME: home, SSH_AUTH_SOCK: process.env.SSH_AUTH_SOCK, PATH: "/usr/bin:/bin" },
			timeout: 12000, maxBuffer: 1024 * 1024, shell: false,
		},
		args: [
			"-F", "/dev/null", "-T", ...(stream ? ["-o", "ServerAliveInterval=15"] : ["-n"]), "-a", "-x",
			"-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes", "-o", "UpdateHostKeys=no",
			"-o", `UserKnownHostsFile="${knownHosts}"`, "-o", "IdentityFile=none",
			"-o", "PreferredAuthentications=publickey", "-o", "ClearAllForwardings=yes", "-o", "ConnectTimeout=5",
			"-p", String(port), "-l", user, host, remote,
		],
	};
}

export function snapshotInvocation(target: SshTarget) {
	const invocation = sshInvocation(target, "snapshot", false);
	return {
		...invocation,
		keyCheck: ["-F", target.port === 22 ? target.host : `[${target.host}]:${target.port}`, "-f", invocation.knownHosts],
	};
}

class SshAgentUnavailable extends Error {}
class SshDiagnostic extends Error {
	constructor(readonly failure: SshFailureDiagnostic) { super(failure.details); }
}

// Recognize only exact known OpenSSH lines for this selected target. A remote
// process can write arbitrary stderr, so mixed, oversized, blank/unknown SSH
// diagnostics stay generic. Never forward raw stderr, stdout, error.message,
// argv, environment, key fingerprints or home paths.
function sshDiagnostic(error: unknown, stage: SshFailureDiagnostic["stage"], target: SshTarget, knownHosts: string): SshDiagnostic | undefined {
	if (!error || typeof error !== "object") return;
	const { code, stderr } = error as { code?: unknown; stderr?: unknown };
	if (typeof stderr !== "string" || stderr.length > 4096 || Buffer.byteLength(stderr, "utf8") > 4096 || (code !== 1 && code !== 255)) return;
	const lines = stderr.split(/\r?\n/).filter(line => line.length !== 0);
	let details: string | undefined;
	if (stage === "ssh-keygen") {
		if (code === 1 && !stderr.trim()) details = "Host key not found in ~/.ssh/known_hosts.";
		else if (code === 255 && lines.length === 1) {
			for (const reason of ["No such file or directory", "Permission denied"]) {
				if (lines[0] === `Cannot stat ${knownHosts}: ${reason}`) details = `Cannot stat ~/.ssh/known_hosts: ${reason}`;
			}
		}
	} else if (code === 255) {
		const banner = "Connection timed out during banner exchange";
		const timedOut = `Connection to ${target.host} port ${target.port} timed out`;
		if (lines.length === 2 && lines[0] === banner && lines[1] === timedOut) details = `${banner}\n${timedOut}`;
		else if (lines.length === 1) {
			const allowed = [
				timedOut,
				"Host key verification failed.",
				`${target.user}@${target.host}: Permission denied (publickey).`,
				...["Operation timed out", "Connection timed out", "Connection refused", "No route to host", "Network is unreachable", "Operation not permitted"].map(reason =>
					`ssh: connect to host ${target.host} port ${target.port}: ${reason}`),
				...["nodename nor servname provided, or not known", "Name or service not known", "Temporary failure in name resolution"].map(reason =>
					`ssh: Could not resolve hostname ${target.host}: ${reason}`),
			];
			details = allowed.find(canonical => canonical === lines[0]);
		}
	}
	return details ? new SshDiagnostic({ kind: "diagnostic", stage, exitCode: code, details }) : undefined;
}

// Only classify the already-recognized, bounded local diagnostic contract.
function passiveSshFailure(error: unknown, target: SshTarget): PassiveSshResult {
	if (error instanceof SshAgentUnavailable) return { kind: "local-not-ready" };
	if (!(error instanceof SshDiagnostic)) return { kind: "unverified" };
	const { stage, details } = error.failure;
	if (stage === "ssh-keygen" || details === "Host key verification failed.") return { kind: "host-key-rejected" };
	if (details === `${target.user}@${target.host}: Permission denied (publickey).`) return { kind: "auth-rejected" };
	const timedOut = `Connection to ${target.host} port ${target.port} timed out`;
	const unanswered = [
		timedOut, `Connection timed out during banner exchange\n${timedOut}`,
		...["Operation timed out", "Connection timed out", "Connection refused", "No route to host", "Network is unreachable"].map(reason =>
			`ssh: connect to host ${target.host} port ${target.port}: ${reason}`),
		...["nodename nor servname provided, or not known", "Name or service not known", "Temporary failure in name resolution"].map(reason =>
			`ssh: Could not resolve hostname ${target.host}: ${reason}`),
	];
	return { kind: unanswered.includes(details) ? "unanswered" : "unverified" };
}

async function readSnapshotInvocation(target: SshTarget, invocation: ReturnType<typeof snapshotInvocation>, invoke = execute) {
	const { keyCheck, options, args, knownHosts } = invocation;
	if (!options.env.SSH_AUTH_SOCK) throw new SshAgentUnavailable("SSH agent unavailable");
	try { await invoke("/usr/bin/ssh-keygen", keyCheck, options); }
	catch (error) { throw sshDiagnostic(error, "ssh-keygen", target, knownHosts) ?? error; }
	try {
		const { stdout } = await invoke("/usr/bin/ssh", args, options);
		return stdout;
	} catch (error) { throw sshDiagnostic(error, "ssh", target, knownHosts) ?? error; }
}

export async function readViaSsh(target: SshTarget, invoke = execute) {
	return readSnapshotInvocation(target, snapshotInvocation(target), invoke);
}

// One fixed, read-only discovery command, after the same exact host-key and
// public-key checks. Never probe a different installation or guess an OS.
// The login shell must resolve the existing wrapper relative to its home.
export function autoSnapshotInvocation(request: SshAutoRequest) {
	if (!isTrustedSshAutoRequest(request)) throw new Error("Untrusted SSH Auto request");
	const invocation = snapshotInvocation(autoConcrete(request, "pilot"));
	return { ...invocation, args: [...invocation.args.slice(0, -1), '"./.local/bin/superao-qa" remote-host snapshot'] };
}
export async function readAutoViaSsh(request: SshAutoRequest, invoke = execute) {
	return readSnapshotInvocation(autoConcrete(request, "pilot"), autoSnapshotInvocation(request), invoke);
}

type TerminalProcess = {
	stdin: NodeJS.WritableStream | null;
	stdout: NodeJS.ReadableStream | null;
	kill(): void;
	onExit(callback: (code: number | null) => void): void;
};

// The only variable input is the request line: the daemon's identity stays
// pinned in this process and the session comes from its verified snapshot.
export function terminalInvocation(target: SshTarget, session: string, expectHost: string, manual?: ManualClaudeTarget, shell = false, interactive?: RemoteInputTarget, shellInput?: RemoteShellInput) {
	if (shellInput && (!shell || manual || interactive || target.profile !== "windows-pilot" || shellInput.shell !== session || !isShellInputGeneration(shellInput.generation))) throw new Error("Invalid shell input");
	if (shell && (manual || isLocalTarget(target) || !isQaShellId(session))) throw new Error("Invalid QA shell");
	if (manual && !isLocalTarget(target)) throw new Error("Read-only SSH pilot");
	if (interactive && (manual || shell || target.profile !== "pilot" || interactive.session !== session || Date.parse(interactive.expiresAt) <= Date.now())) throw new Error("Invalid remote input grant");
	return { ...streamInvocation(target, "terminal", shellInput ? { shellInput, expectHost } : shell ? { shell: session, expectHost } : manual ? { manual, expectHost } : interactive ? { interactive, expectHost } : { session, expectHost }),
		...(!isLocalTarget(target) && !interactive && !shellInput ? { readOnlySession: session } : {}),
		...(shellInput ? { shellInputSession: shellInput } : {}),
		...(interactive ? { interactiveSession: interactive } : {}),
	};
}

function streamInvocation(target: SshTarget, operation: "terminal" | "endpoint" | "task", header: object) {
	const { options, args } = sshInvocation(target, operation, true);
	return {
		args,
		options: { env: options.env, shell: false, stdio: ["pipe", "pipe", "ignore"] as ["pipe", "pipe", "ignore"] },
		request: `${JSON.stringify(header)}\n`,
		connectionKey: targetKey(target),
	};
}

type TerminalCall = ReturnType<typeof terminalInvocation> & { shellInputStillCurrent?: () => boolean; plainShellStillCurrent?: () => boolean; healthAllowsFrame?: (frame: string) => boolean; healthBinding?: PassiveSshBinding; onHealthRetired?: (notice: SshTerminalRetirement) => void };

// A process that could not start failed the way ssh reports it.
export function terminalProcess(child: Pick<ChildProcess, "stdin" | "stdout" | "kill" | "on">): TerminalProcess {
	return {
		stdin: child.stdin,
		stdout: child.stdout,
		kill: () => {
			child.kill();
		},
		onExit: (callback) => {
			// A process reports its end once.
			let reported = false;
			const report = (code: number | null) => {
				if (reported) return;
				reported = true;
				callback(code);
			};
			child.on("error", () => report(255));
			child.on("exit", report);
		},
	};
}

// StrictHostKeyChecking=yes refuses an unknown or changed key without a prompt.
function openTerminal(call: TerminalCall): TerminalProcess {
	const child = spawn("/usr/bin/ssh", call.args, call.options);
	child.stdin?.on("error", () => undefined);
	return terminalProcess(child);
}

const profileFields = new Set(["baseUrl", "authStyle", "model", "models", "haiku", "sonnet", "opus", "subagent", "maxContextTokens", "autoCompactWindow", "effort", "apiKey", "storageMode"]);

// Keep credential bytes out of argv and out of old or unrelated SSH commands.
// One process verifies the installation, then accepts exactly one request.
async function endpointViaSsh(target: SshTarget, expectHost: string, request: EndpointRequest, selected: () => boolean, launch: typeof openTerminal): Promise<EndpointReply | null> {
	if (!request || !["get", "save", "models", "clear"].includes(request.action)) return null;
	const { action } = request;
	const body = "body" in request ? request.body : {};
	const credential = "body" in request ? request.body?.apiKey : undefined;
	if (("body" in request) !== (action === "save" || action === "models")) return null;
	if (!body || Object.keys(body).some(k => !profileFields.has(k))) return null;
	const storageMode = "storageMode" in body ? body.storageMode : undefined;
	if (storageMode !== undefined && storageMode !== "keychain" && storageMode !== "session" && storageMode !== "hostEnv") return null;
	const payload = JSON.stringify(body) + "\n";
	if (Buffer.byteLength(payload) > sendLimit) return null;
	const agentId = "claude-code";
	const call = streamInvocation(target, "endpoint", { expectHost, agentId, action });
	const child = launch(call);
	child.onExit(() => {}); // The stream closes on spawn failure too.
	const timeout = setTimeout(() => child.kill(), 30000);
	try {
		if (!child.stdin || !child.stdout) return null;
		child.stdin.write(call.request);
		let ready = action === "get";
		let buffer = "";
		child.stdout.setEncoding("utf8");
		for await (const chunk of child.stdout) {
			buffer += chunk;
			if (Buffer.byteLength(buffer) > sendLimit || !selected()) return null;
			if (!buffer.includes("\n")) continue;
			const reply = JSON.parse(buffer);
			buffer = "";
			if (reply.hostId !== expectHost || reply.agentId !== agentId) return null;
			if (!ready) {
				if (reply.ready !== true) return null;
				ready = true;
				child.stdin.end(payload);
				continue;
			}
			if (credential && JSON.stringify(reply).includes(credential)) return null;
			if (typeof reply.code === "string" && /^[A-Z_]{1,80}$/.test(reply.code)) return { code: reply.code, requestId: reply.requestId };
			if (action === "models") return Array.isArray(reply.models) && reply.models.every((id: unknown) => typeof id === "string") ? { models: reply.models } : null;
			const status = reply.endpoint;
			return status && typeof status.configured === "boolean" && typeof status.baseUrl === "string" && Array.isArray(status.models)
				&& !("apiKey" in status) ? { endpoint: status } : null;
		}
	} catch { /* No SSH stderr or remote payload reaches the renderer. */ }
	finally { clearTimeout(timeout); child.kill(); }
	return null;
}

type SharedSshCatalog = {
	list(): Promise<SshCatalogEntry[]>;
	register(target: SshTarget, expectedHostId: string, label?: string, expectedOSFamily?: HostSnapshot["osFamily"]): Promise<SshCatalogEntry>;
	refresh(target: SshTarget, expectedHostId: string, expectedOSFamily?: HostSnapshot["osFamily"]): Promise<SshCatalogEntry>;
	remove?(hostId: string): Promise<boolean>;
};
const hostIdPattern = /^h_[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}$/;
const catalogTarget = ({ host, port, user, profile }: SshCatalogEntry): SshTarget => ({ host, port, user, ...(profile !== undefined && { profile }) });
const validLabel = (label: unknown): label is string | undefined => label === undefined || (typeof label === "string" && label.trim() === label && label.length <= 128 && !/[\p{Cc}\p{Cf}]/u.test(label));

export function createSshBridge(run = readViaSsh, catalog?: SharedSshCatalog, localIdentity?: () => Promise<string | null>, autoRun = readAutoViaSsh, clock = () => performance.now()) {
	// Catalog owns the durable pins. Each in-memory connection has its own generation
	// and exact target, independently of another host with the same project/session IDs.
	const pins = new Map<string, string>();
	type Selection = { sessions: HostSnapshot["sessions"]; shells?: HostSnapshot["shells"]; endpointAgent?: string; taskProject?: string; autoOSFamily?: HostSnapshot["osFamily"] };
	const selections = new Map<string, Selection>();
	const generations = new Map<string, number>();
	const failures = new Map<string, SshHostFailure>();
	const busy = new Set<string>();
	const passiveBusy = new Set<string>();
	type HealthRecord = { target: SshTarget; health: PassiveSshHealth; lastResult?: PassiveSshResult };
	const healthByTarget = new Map<string, HealthRecord>();
	let sequence = 0;
	const invalidate = (key: string) => { generations.set(key, ++sequence); selections.delete(key); failures.delete(key); healthByTarget.delete(key); };
	const disconnect = (target?: unknown) => {
		if (target === undefined) { for (const key of generations.keys()) invalidate(key); return; }
		if (isTrustedSshTarget(target)) { invalidate(targetKey(target)); invalidate(autoKey(target)); }
	};
	const cancelAuto = (target: unknown) => { if (isTrustedSshAutoRequest(target)) invalidate(autoKey(target)); };
	const pin = (target: unknown) => (isTrustedSshTarget(target) ? pins.get(pinKey(target)) ?? null : null);
	const getFailure = (target: unknown) => isTrustedSshTarget(target) ? failures.get(targetKey(target)) ?? null : null;
	const healthFor = (target: unknown) => {
		if (!isTrustedSshTarget(target)) return null;
		const key = targetKey(target), record = healthByTarget.get(key);
		return record && selections.has(key) && record.target.host === target.host && record.target.user === target.user &&
			record.target.port === target.port && record.target.profile === target.profile && record.health.binding.hostId === pin(target) &&
			record.health.binding.epoch === generations.get(key) ? record : null;
	};
	const newActionAllowed = (target: unknown) => {
		const record = healthFor(target);
		return !!record && !passiveSshBlocksNewAction(record.health);
	};
	const existingInputAllowed = (target: unknown, binding: PassiveSshBinding) => {
		const record = healthFor(target);
		if (!record || record.health.binding.hostId !== binding.hostId || record.health.binding.targetKey !== binding.targetKey ||
			record.health.binding.epoch !== binding.epoch || passiveSshBlocksExistingHumanInput(record.health)) return false;
		if (record.health.phase === "connected") return true;
		// A stale answering label is not a permanent permission: the trusted
		// clock and actual latest inbound frame must still be recent at send.
		const now = clock(), last = record.health.lastTrafficAt;
		return last !== undefined && Number.isFinite(now) && now >= Math.max(last, record.health.lastEvidenceAt) &&
			now - last < SSH_RECENT_TRAFFIC_MS;
	};
	const noteExistingTraffic = (target: unknown, binding: PassiveSshBinding) => {
		if (!isTrustedSshTarget(target)) return;
		const record = healthFor(target);
		if (!record) return;
		const health = acknowledgeExistingSshTraffic(record.health, binding, clock());
		if (health !== record.health) healthByTarget.set(targetKey(target), { ...record, health });
	};
	const list = async (onInvalidated?: (key: string) => void, onPinChanged?: (target: SshTarget) => void) => {
		if (!catalog) return null;
		try {
			const before = [...selections.entries()];
			const entries = await catalog.list();
			for (const [key, selection] of before) {
				if (selections.get(key) !== selection) continue;
				const entry = entries.find(entry => targetKey(catalogTarget(entry)) === key && pins.get(pinKey(catalogTarget(entry))) === entry.hostId);
				if (!entry || entry.autoOSFamily !== selection.autoOSFamily) {
					invalidate(key);
					onInvalidated?.(key);
					// Another trusted client can strengthen the same durable pin.
					// Retire the old selection and local relay; a fresh read must
					// authenticate positive family evidence before reconnecting.
					if (entry) onPinChanged?.(catalogTarget(entry));
				}
			}
			return entries;
		} catch { return null; }
	};
	const forget = async (target: unknown, hostId: unknown) => {
		if (!catalog?.remove || !isTrustedSshTarget(target) || typeof hostId !== "string" || !hostIdPattern.test(hostId)) return false;
		const key = targetKey(target);
		try {
			const entries = await catalog.list();
			const saved = entries.find(e => e.hostId === hostId);
			if (!saved || targetKey(catalogTarget(saved)) !== key) return false;
			invalidate(key);
			invalidate(autoKey(target));
			if (!await catalog.remove(hostId)) return false;
			// Explicit Forget removes the catalog pin only; OpenSSH trust is untouched.
			pins.delete(pinKey(target));
			failures.delete(key);
			return true;
		} catch { return false; }
	};
	// Both explicit and Auto reads share one endpoint lock. Auto never writes
	// a pin, selection or catalog target until two snapshots agree on a concrete
	// profile (one for saved concrete targets, whose pin is already durable).
	const readRequest = async (request: unknown, requestedHostId?: unknown, label?: unknown, onSettled?: (key: string) => void): Promise<SshBoundReply | null> => {
		const automatic = isTrustedSshAutoRequest(request);
		if ((!automatic && !isTrustedSshTarget(request)) || !validLabel(label) || (requestedHostId !== undefined && (typeof requestedHostId !== "string" || !hostIdPattern.test(requestedHostId)))) return null;
		const identityKey = pinKey(request as SshTarget);
		let target: SshTarget | undefined = automatic ? undefined : request as SshTarget;
		const requestKey = automatic ? autoKey(request) : targetKey(target!);
		failures.delete(requestKey);
		if (automatic && !catalog) return { failure: "catalog-unavailable" };
		if (!catalog && requestedHostId !== undefined && pins.get(identityKey) !== requestedHostId) return null;
		if (busy.has(identityKey)) return null;
		invalidate(requestKey);
		// Revocation is restricted to this endpoint. Neither candidate profile
		// can inherit an older selection or a standalone input generation.
		const candidateKeys = automatic ? [targetKey(autoConcrete(request, "pilot")), targetKey(autoConcrete(request, "windows-pilot"))] : [requestKey];
		for (const key of candidateKeys) if (key !== requestKey) invalidate(key);
		const connection = generations.get(requestKey);
		const candidates = candidateKeys.map(key => [key, generations.get(key)] as const);
		const active = () => generations.get(requestKey) === connection && candidates.every(([key, generation]) => generations.get(key) === generation);
		const fail = (reason: SshHostFailure): Extract<SshBoundReply, { failure: SshHostFailure }> | null => {
			if (!active()) return null;
			failures.set(requestKey, reason);
			return { failure: reason };
		};
		const readFailure = (error: unknown) => fail(error instanceof SshAgentUnavailable ? "agent-unavailable" : error instanceof SshDiagnostic ? error.failure : "unverified");
		busy.add(identityKey);
		try {
			let expected = pins.get(identityKey);
			let registered: SshCatalogEntry | undefined;
			if (catalog) {
				const entries = await catalog.list().catch(() => null);
				if (!active()) return null;
				if (!entries) return fail("catalog-unavailable");
				registered = entries.find(e => pinKey(catalogTarget(e)) === identityKey);
				if (registered && (registered.host !== (request as SshTarget).host || (!automatic && targetKey(catalogTarget(registered)) !== requestKey))) return fail("identity-mismatch");
				if ((requestedHostId && registered?.hostId !== requestedHostId) || (expected && registered?.hostId !== expected)) return fail("identity-mismatch");
				expected = registered?.hostId ?? expected;
			}
			let discoveryHost: string | undefined;
			if (automatic) {
				if (registered) {
					const saved = catalogTarget(registered);
					if (!isTrustedSshTarget(saved) || isLocalTarget(saved)) return fail("identity-mismatch");
					target = saved;
				} else {
					let discovery: string;
					try { discovery = await autoRun(request); } catch (error) { return readFailure(error); }
					if (!active()) return null;
					const resolved = resolveSshAutoTarget(request, discovery, isTrustedSshTarget);
					if (!resolved) return fail("auto-platform");
					target = resolved.target;
					discoveryHost = resolved.hostId;
				}
			}
			if (!target || !active()) return null;
			const key = targetKey(target);
			let raw: string;
			try { raw = await run(target); } catch (error) {
				return readFailure(error);
			}
			if (!active()) return null;
			let data: HostSnapshot;
			try { data = verifiedSnapshot(raw, expected ?? discoveryHost); } catch { return fail("identity-mismatch"); }
			const family = target.profile === "pilot" ? "unix" : target.profile === "windows-pilot" ? "windows" : undefined;
			// Auto provenance is durable catalog evidence, not a transient
			// renderer/profile label. A saved Auto target requires the same
			// positive family on normal reads, including after app restart.
			const pinnedFamily = registered?.autoOSFamily;
			if (pinnedFamily !== undefined && pinnedFamily !== family) return fail("identity-mismatch");
			const requiredFamily = automatic ? family : pinnedFamily;
			// Only explicit/manual entries without a pin accept old snapshots.
			if (family && (data.osFamily ? data.osFamily !== family : requiredFamily !== undefined)) return fail("auto-platform");
			if (automatic && registered && !resolveSshAutoTarget(request, raw, isTrustedSshTarget, registered)) return fail("identity-mismatch");
			if (localIdentity && data.hostId === await localIdentity()) return fail("identity-mismatch");
			if (!active()) return null;
			if ([...pins.entries()].some(([other, id]) => other !== identityKey && id === data.hostId)) return fail("identity-mismatch");
			if (catalog) {
				// Refresh refuses an entry removed in flight; never recreate a previously pinned host.
				const accepted = await (requiredFamily !== undefined
					? expected ? catalog.refresh(target, expected, requiredFamily) : catalog.register(target, data.hostId, label, requiredFamily)
					: expected ? catalog.refresh(target, expected) : label === undefined ? catalog.register(target, data.hostId) : catalog.register(target, data.hostId, label)).catch(() => null);
				if (!active()) return null;
				// An old daemon may validate transient family evidence without
				// persisting it. Never publish an Auto connection on such an ack.
				if (!accepted || accepted.hostId !== data.hostId || targetKey(catalogTarget(accepted)) !== key || accepted.host !== target.host || accepted.autoOSFamily !== requiredFamily) return fail("unverified");
			}
			if ([...pins.entries()].some(([other, id]) => other !== identityKey && id === data.hostId)) return fail("identity-mismatch");
			pins.set(identityKey, data.hostId);
			for (const otherKey of selections.keys()) if (otherKey !== key && otherKey.endsWith(`:${identityKey}`)) {
				invalidate(otherKey);
				onSettled?.(otherKey);
			}
			if (!isLocalTarget(target) || terminalReadOnlyFromEnv(process.env)) {
				delete data.endpointAgent;
				delete data.taskProject;
				for (const session of data.sessions) delete session.manual;
			}
			if (isLocalTarget(target)) delete data.shells;
			if (target.profile !== "windows-pilot" || terminalReadOnlyFromEnv(process.env)) for (const shell of data.shells ?? []) delete shell.inputGeneration;
			if (target.profile !== "pilot" || terminalReadOnlyFromEnv(process.env)) for (const session of data.sessions) delete session.interactive;
			const health = verifiedSshHealth({ hostId: data.hostId, targetKey: key, epoch: generations.get(key)! }, clock());
			if (!health) return fail("unverified");
			selections.set(key, { sessions: structuredClone(data.sessions), shells: structuredClone(data.shells), endpointAgent: data.endpointAgent, taskProject: data.taskProject, autoOSFamily: requiredFamily });
			healthByTarget.set(key, { target: { ...target }, health });
			failures.delete(requestKey);
			return { target, snapshot: data, ...(requiredFamily !== undefined && { autoOSFamily: requiredFamily }), health: { binding: { ...health.binding }, phase: health.phase, needsFreshVerification: health.needsFreshVerification } };
		} catch { return fail("unverified"); }
		finally {
			busy.delete(identityKey);
			// Busy/rejected/superseded reads never revoke another live viewer.
			if (active()) for (const key of candidateKeys) onSettled?.(key);
		}
	};
	const read = async (target: unknown, requestedHostId?: unknown, label?: unknown, onSettled?: (key: string) => void) => {
		if (!isTrustedSshTarget(target)) return null;
		const reply = await readRequest(target, requestedHostId, label, onSettled);
		return reply && "snapshot" in reply ? reply.snapshot : null;
	};
	const readAuto = async (target: unknown, requestedHostId?: unknown, label?: unknown, onSettled?: (key: string) => void): Promise<SshAutoReply | null> => {
		if (!isTrustedSshAutoRequest(target)) return null;
		const reply = await readRequest(target, requestedHostId, label, onSettled);
		return reply && "snapshot" in reply ? { target: reply.target, snapshot: reply.snapshot } : reply;
	};
	// Inert health-probe seam for an already selected, pinned, saved target.
	// This is intentionally not an IPC handler or an authority-producing read.
	// No selection/pin replacement, catalog refresh/register, grant changes,
	// or relay operation. The caller must apply health policy separately.
	const probeKnown = async (target: unknown, expectedHostId: unknown): Promise<PassiveSshResult | null> => {
		if (!catalog || !isTrustedSshTarget(target) || typeof expectedHostId !== "string" || !hostIdPattern.test(expectedHostId)) return null;
		const key = targetKey(target), identityKey = pinKey(target);
		const selection = selections.get(key), generation = generations.get(key);
		if (!selection || generation === undefined || pins.get(identityKey) !== expectedHostId || busy.has(identityKey) || passiveBusy.has(identityKey)) return null;
		const active = () => selections.get(key) === selection && generations.get(key) === generation &&
			pins.get(identityKey) === expectedHostId && !busy.has(identityKey);
		// A person's explicit read keeps priority and the existing contract:
		// it may invalidate this observation even while the bounded probe is in
		// flight. A late observation cannot replace authority or a fresh result.
		passiveBusy.add(identityKey);
		const catalogState = async (): Promise<"current" | "changed" | "unavailable" | "superseded"> => {
			let entries: SshCatalogEntry[];
			try { entries = await catalog.list(); } catch { return active() ? "unavailable" : "superseded"; }
			if (!active()) return "superseded";
			if (!Array.isArray(entries) || entries.some(entry => !entry || !isTrustedSshTarget(catalogTarget(entry)))) return "unavailable";
			const matching = entries.filter(entry => entry.hostId === expectedHostId || pinKey(catalogTarget(entry)) === identityKey);
			if (matching.length !== 1) return "changed";
			const entry = matching[0];
			return entry.hostId === expectedHostId && targetKey(catalogTarget(entry)) === key && entry.host === target.host && entry.autoOSFamily === selection.autoOSFamily ? "current" : "changed";
		};
		const checkCatalog = (state: Awaited<ReturnType<typeof catalogState>>): PassiveSshResult | null =>
			state === "unavailable" ? { kind: "local-not-ready" } : state === "changed" ? { kind: "identity-mismatch" } : null;
		try {
			const before = await catalogState();
			if (!active()) return null;
			if (before !== "current") return checkCatalog(before);
			let outcome: PassiveSshResult;
			try {
				const raw = await run(target);
				if (!active()) return null;
				try {
					const snapshot = verifiedSnapshot(raw);
					const family = target.profile === "pilot" ? "unix" : target.profile === "windows-pilot" ? "windows" : undefined;
					outcome = snapshot.hostId === expectedHostId && (!selection.autoOSFamily || snapshot.osFamily === selection.autoOSFamily) && (!family || !snapshot.osFamily || snapshot.osFamily === family) ? { kind: "verified", hostId: expectedHostId } : { kind: "identity-mismatch" };
				} catch { outcome = { kind: "unverified" }; }
			} catch (error) {
				if (!active()) return null;
				outcome = passiveSshFailure(error, target);
			}
			if (localIdentity && outcome.kind === "verified") {
				let local: string | null;
				try { local = await localIdentity(); } catch { local = null; }
				if (!active()) return null;
				if (local === null) outcome = { kind: "local-not-ready" };
				else if (local === expectedHostId) outcome = { kind: "identity-mismatch" };
			}
			const after = await catalogState();
			if (!active() || after === "superseded") return null;
			if (after === "changed") return { kind: "identity-mismatch" };
			// A definitive remote refusal must not be hidden by a local catalog
			// outage while unwinding. Other outcomes require the exact saved row.
			if (["host-key-rejected", "auth-rejected", "identity-mismatch", "unverified"].includes(outcome.kind)) return outcome;
			return after === "current" ? outcome : checkCatalog(after);
		} finally { passiveBusy.delete(identityKey); }
	};
	// Health reducer applies evidence only to the same exact accepted
	// selection. A passive success never refreshes that selection/grant.
	const checkHealth = async (target: unknown, expectedHostId: unknown, visible: boolean) => {
		if (!catalog || !isTrustedSshTarget(target) || typeof expectedHostId !== "string" ||
			pin(target) !== expectedHostId) return null;
		const key = targetKey(target), current = healthFor(target);
		if (!current) return null;
		const begin = beginPassiveSshCheck(current.health, clock(), visible);
		if (!begin) return null;
		healthByTarget.set(key, { ...current, health: begin.health });
		let outcome: PassiveSshResult | null;
		try { outcome = await probeKnown(target, expectedHostId); } catch { outcome = { kind: "unverified" }; }
		const latest = healthFor(target);
		if (!latest || latest.health.inFlight !== begin.ticket) return null;
		const now = clock();
		if (!outcome) {
			// A foreground/duplicate skip is not a failed remote check.
			healthByTarget.set(key, { ...latest, health: { ...latest.health, inFlight: undefined,
				nextCheckAt: Number.isFinite(now) && now >= latest.health.lastEvidenceAt ? now + SSH_MISSED_CHECK_RETRY_MS : undefined } });
			return null;
		}
		const settled = settlePassiveSshCheck(latest.health, begin.ticket, outcome, now);
		if (settled.health === latest.health) {
			healthByTarget.set(key, { ...latest, health: { ...latest.health, phase: "local-not-ready", inFlight: undefined, nextCheckAt: undefined, needsFreshVerification: true }, lastResult: { kind: "local-not-ready" } });
			return null;
		}
		const record = { ...latest, health: settled.health, lastResult: outcome };
		healthByTarget.set(key, record);
		return { record, closeLocalRelay: settled.closeLocalRelay };
	};
	const sessionFor = (target: SshTarget, worker: string) => selections.get(targetKey(target))?.sessions.find(s => s.id === worker);
	const shellDescriptorFor = (target: SshTarget, id: string) => !isLocalTarget(target) ? selections.get(targetKey(target))?.shells?.find(s => s.id === id) : undefined;
	const shellFor = (target: SshTarget, id: string) => !!shellDescriptorFor(target, id);
	const endpoint = (target: unknown, hostId: string, request: EndpointRequest, launch = openTerminal) => {
		if (!isLocalTarget(target)) return null;
		const key = targetKey(target), current = selections.get(key);
		if (current?.endpointAgent !== "claude-code" || pin(target) !== hostId || !newActionAllowed(target) || terminalReadOnlyFromEnv(process.env)) return null;
		return endpointViaSsh(target, hostId, request, () => current === selections.get(key) && newActionAllowed(target), launch);
	};
	let starting = false;
	const task = async (target: unknown, hostId: string, projectId: string, requestId: string, launch = openTerminal): Promise<SshTaskReply | null> => {
		if (!isLocalTarget(target)) return null;
		const key = targetKey(target), current = selections.get(key);
		if (starting || !current?.taskProject || current.taskProject !== projectId || pin(target) !== hostId || !newActionAllowed(target) || terminalReadOnlyFromEnv(process.env) || typeof requestId !== "string" || !/^[a-zA-Z0-9_-]{1,100}$/.test(requestId)) return null;
		starting = true;
		const call = streamInvocation(target, "task", { expectHost: hostId, projectId, requestId });
		let child: TerminalProcess;
		try { child = launch(call); } catch { starting = false; return null; }
		child.onExit(() => {});
		const timeout = setTimeout(() => child.kill(), 60000);
		try {
			if (!child.stdin || !child.stdout) return null;
			child.stdin.end(call.request);
			child.stdout.setEncoding("utf8");
			let buffer = "";
			for await (const chunk of child.stdout) {
				buffer += chunk;
				if (Buffer.byteLength(buffer) > sendLimit || current !== selections.get(key) || !newActionAllowed(target)) return null;
				if (!buffer.includes("\n")) continue;
				const reply = JSON.parse(buffer);
				if (reply.hostId !== hostId || reply.projectId !== projectId) return null;
				if (typeof reply.code === "string" && /^[A-Z_]{1,80}$/.test(reply.code)) return { code: reply.code };
				return typeof reply.sessionId === "string" && reply.sessionId.length <= sessionLimit && sessionId.test(reply.sessionId) ? { sessionId: reply.sessionId } : null;
			}
		} catch { /* No remote stderr or arbitrary data is returned. */ }
		finally { clearTimeout(timeout); child.kill(); starting = false; }
		return null;
	};
	return { read, readAuto, cancelAuto, readRequest, probeKnown, checkHealth, healthFor, newActionAllowed, existingInputAllowed, noteExistingTraffic, list, forget, getFailure, pin, sessionFor, shellFor, shellDescriptorFor, endpoint, task, disconnect };
}

export function createSshReader(run = readViaSsh) {
	return createSshBridge(run).read;
}

// One SSH process at a time carries one session's terminal frames to the shell.
export function createSshTerminal(launch = openTerminal) {
	let next = 0;
	let live: { id: number; child: TerminalProcess; connectionKey: string; readOnlySession?: string; interactiveSession?: RemoteInputTarget; shellInputSession?: RemoteShellInput; ready?: boolean; shellOpenSent?: boolean; shellOpened?: boolean; shellClosed?: boolean; shellExpiresAt?: number; shellInputStillCurrent?: () => boolean; plainShell?: { stillCurrent: () => boolean; deliver: (frame: string | null, sshFailed?: boolean) => void }; healthAllowsFrame?: (frame: string) => boolean; healthBinding?: PassiveSshBinding; onHealthRetired?: (notice: SshTerminalRetirement) => void } | null = null;
	const stop = (child: TerminalProcess) => {
		child.stdin?.end();
		child.kill();
	};
	return {
		revalidatePlainShell(key: string) {
			if (!live?.plainShell || live.connectionKey !== key || live.plainShell.stillCurrent()) return;
			const { child, plainShell } = live;
			live = null;
			stop(child);
			plainShell.deliver(null);
		},
		connect(call: TerminalCall, deliver: (frame: string | null, sshFailed?: boolean) => void): number {
			// The health callback is local-only; keep the exact subprocess invocation unchanged.
			const { healthAllowsFrame, healthBinding, onHealthRetired, ...invocation } = call;
			const child = launch(invocation);
			const id = ++next;
			if (live) stop(live.child);
			live = { id, child, connectionKey: call.connectionKey, readOnlySession: call.readOnlySession, interactiveSession: call.interactiveSession, shellInputSession: call.shellInputSession, shellExpiresAt: call.shellInputSession ? Date.now() + 60 * 60_000 : undefined, shellInputStillCurrent: call.shellInputStillCurrent, plainShell: call.plainShellStillCurrent ? { stillCurrent: call.plainShellStillCurrent, deliver } : undefined, healthAllowsFrame, healthBinding, onHealthRetired };
			if (!child.stdin || !child.stdout) {
				live = null;
				stop(child);
				deliver(null, true);
				return id;
			}
			// Every line is delivered before the end of the stream is reported,
			// and ssh's own exit status tells a failed connection from a relay
			// the host refused to run.
			let ended = false;
			let code: number | null | undefined;
			let reported = false;
			const finish = () => {
				if (reported || !ended || code === undefined || live?.child !== child) return;
				reported = true;
				live = null;
				deliver(null, code === 255);
			};
			child.onExit((exitCode) => {
				code = exitCode;
				finish();
			});
			createInterface({ input: child.stdout }).on("line", (line) => {
				if (live?.child !== child) return;
				if (line.length > outputLimit) {
					// Not a frame the daemon sends. End the stream rather than
					// lose output without a word.
					live = null;
					stop(child);
					deliver(null);
					return;
				}
				if (live.shellInputSession) {
					try {
						const value = JSON.parse(line);
						if (!live.ready) live.ready = value.ch === "system" && value.type === "ready" && value.generation === live.shellInputSession.generation;
						else if (live.shellOpenSent && !live.shellClosed && value.ch === "terminal" && value.id === live.shellInputSession.shell && value.type === "opened") live.shellOpened = true;
						else if (value.ch === "terminal" && value.id === live.shellInputSession.shell && ["error", "exit", "exited", "closed"].includes(value.type)) live.shellClosed = true;
					} catch { /* No input until the exact shell generation and opened receipt answer. */ }
				}
				if (live.interactiveSession && !live.ready) {
					try { const first = JSON.parse(line); live.ready = first.ch === "system" && first.type === "ready" && first.generation === live.interactiveSession.generation; } catch { /* No input before confirmed bound ready. */ }
				}
				deliver(line);
			}).on("close", () => {
				ended = true;
				finish();
			});
			child.stdin.write(call.request);
			return id;
		},
		send: (id: number, frame: string, fromShell: boolean) => {
			if (!fromShell || live?.id !== id || frame.length > sendLimit || /[\r\n]/.test(frame) || (live.healthAllowsFrame && !live.healthAllowsFrame(frame))) return;
			// The pilot wrapper is read-only on the host. Also reject input
			// frames here, even from a compromised or stale renderer.
			if (live.shellInputSession) {
				if (live.shellInputStillCurrent && !live.shellInputStillCurrent()) { const child = live.child; live = null; stop(child); return; }
				if (!live.ready || live.shellClosed || (live.shellExpiresAt ?? 0) <= Date.now()) return;
				const alias = live.shellInputSession.shell;
				try {
					const value = JSON.parse(frame);
					if (value.ch === "system" && value.type === "ping") frame = JSON.stringify({ ch: "system", type: "ping" });
					else if (value.ch === "terminal" && value.id === alias && value.type === "open" && !live.shellOpenSent) {
						live.shellOpenSent = true;
						frame = JSON.stringify({ ch: "terminal", id: alias, type: "open", cols: 0, rows: 0 });
					} else if (value.ch === "terminal" && value.id === alias && value.type === "data" && live.shellOpened && typeof value.data === "string" && /^[A-Za-z0-9+/]+={0,2}$/.test(value.data)) {
						frame = JSON.stringify({ ch: "terminal", id: alias, type: "data", data: value.data });
					} else if (value.ch === "terminal" && value.id === alias && value.type === "close" && live.shellOpenSent) {
						live.shellClosed = true;
						frame = JSON.stringify({ ch: "terminal", id: alias, type: "close" });
					} else return;
				} catch { return; }
			}
			if (live.interactiveSession) {
				if (!live.ready || Date.parse(live.interactiveSession.expiresAt) <= Date.now()) return;
				try {
					const value = JSON.parse(frame); const session = live.interactiveSession.session;
					if (value.ch === "system" && value.type === "ping") frame = JSON.stringify({ ch: "system", type: "ping" });
					else if (value.ch === "terminal" && value.id === session && value.type === "data" && typeof value.data === "string" && /^[A-Za-z0-9+/]+={0,2}$/.test(value.data)) frame = JSON.stringify({ ch: "terminal", id: session, type: "data", data: value.data });
					else if (value.ch === "terminal" && value.id === session && ["open", "resize", "close"].includes(value.type)) {
						const grid = (n: unknown) => typeof n === "number" && Number.isInteger(n) && n >= 0 && n <= 2000 ? n : undefined;
						frame = JSON.stringify({ ch: "terminal", id: session, type: value.type, cols: grid(value.cols), rows: grid(value.rows) });
					} else return;
				} catch { return; }
			}
			if (live.readOnlySession) {
				try {
					const value = JSON.parse(frame);
					if (value.ch === "system" && value.type === "ping") frame = JSON.stringify({ ch: "system", type: "ping" });
					else if (value.ch === "terminal" && value.id === live.readOnlySession && ["open", "resize", "close"].includes(value.type)) {
						// Do not carry data, runtime handles or arbitrary metadata.
						const grid = (n: unknown) => typeof n === "number" && Number.isInteger(n) && n >= 0 && n <= 2000 ? n : undefined;
						frame = JSON.stringify({ ch: "terminal", id: live.readOnlySession, type: value.type, cols: grid(value.cols), rows: grid(value.rows) });
					} else return;
				} catch { return; }
			}
			live.child.stdin?.write(`${frame}\n`);
		},
		closeShellInput: (target?: unknown) => {
			if (live?.shellInputSession && (target === undefined || isTrustedSshTarget(target) && live.connectionKey.endsWith(`:${pinKey(target)}`))) { const child = live.child; live = null; stop(child); }
		},
		closeInteractive: (target?: unknown) => {
			if (live?.interactiveSession && (target === undefined || isTrustedSshTarget(target) && live.connectionKey === targetKey(target))) { const child = live.child; live = null; stop(child); }
		},
		closeForHealth: (binding: PassiveSshBinding, reason: SshTerminalRetirement["reason"]) => {
			const current = live, owned = current?.healthBinding;
			if (!current || !owned || current.connectionKey !== binding.targetKey ||
				owned.hostId !== binding.hostId || owned.targetKey !== binding.targetKey || owned.epoch !== binding.epoch) return false;
			// Retire the exact local attachment before stopping its SSH child.
			// Late stream EOF/exit cannot deliver a second or remote exit event.
			live = null;
			stop(current.child);
			current.onHealthRetired?.({ kind: "local-health-retired", binding: { ...owned }, attachmentId: current.id, reason });
			return true;
		},
		closeConnection: (target?: unknown) => {
			if (live && (target === undefined || isTrustedSshTarget(target) && live.connectionKey === targetKey(target))) { const child = live.child; live = null; stop(child); }
		},
		close: (id: number, fromShell: boolean) => {
			if (!fromShell || live?.id !== id) return;
			const child = live.child;
			live = null;
			stop(child);
		},
	};
}

export function registerSshRead(
	ipc: IpcMain,
	shell: () => WebContents | null,
	{ read, readAuto, cancelAuto, readRequest, checkHealth, healthFor, newActionAllowed, existingInputAllowed, noteExistingTraffic, list, forget, getFailure, pin, sessionFor, shellFor, shellDescriptorFor, endpoint, task, disconnect }: ReturnType<typeof createSshBridge> = createSshBridge(),
	terminal = createSshTerminal(),
	confirmShellInput: (target: SshTarget) => Promise<boolean> = async () => false,
	// The application shell is a WebContentsView owned by a BaseWindow.
	// Only the app's current exact shell/window association is authority.
	shellWindow: (sender: WebContents) => Pick<BaseWindow, "isDestroyed" | "isVisible" | "isMinimized"> | null = () => null,
) {
	const fromShell = (event: Pick<IpcMainEvent, "sender" | "senderFrame">) =>
		event.sender === shell() && event.senderFrame === event.sender.mainFrame;
	// One explicit native warning grants only one open of this exact verified shell.
	type ShellOwner = { sender: WebContents; frame: IpcMainEvent["senderFrame"]; epoch: number };
	const ownerEpoch = new WeakMap<WebContents, number>();
	const autoOwners = new Map<string, { request: SshAutoRequest; owner: ShellOwner }>();
	const boundOwners = new Map<string, { binding: PassiveSshBinding; target: SshTarget; owner: ShellOwner }>();
	const pendingBoundReads = new Map<string, { target: SshTarget; owner: ShellOwner }>();
	let consent: { key: string; shell: string; generation: string; hostId: string; expiresAt: number; owner: ShellOwner } | undefined;
	let warning: { key: string; request: number; owner: ShellOwner } | undefined;
	let activeShellOwner: { key: string; owner: ShellOwner } | undefined;
	let activeRelayOwner: { id: number; owner: ShellOwner } | undefined;
	let lastHealthRetirement: { notice: SshTerminalRetirement; owner: ShellOwner } | undefined;
	let consentSequence = 0;
	const ownerCurrent = (owner: ShellOwner) => shell() === owner.sender && !owner.sender.isDestroyed() &&
		owner.sender.mainFrame === owner.frame && ownerEpoch.get(owner.sender) === owner.epoch;
	const captureOwner = (event: Pick<IpcMainEvent, "sender" | "senderFrame">): ShellOwner => {
		const sender = event.sender;
		if (!ownerEpoch.has(sender)) {
			ownerEpoch.set(sender, 0);
			const retire = () => {
				ownerEpoch.set(sender, (ownerEpoch.get(sender) ?? 0) + 1);
				for (const [key, pending] of autoOwners) if (pending.owner.sender === sender) {
					cancelAuto(pending.request);
					autoOwners.delete(key);
				}
				for (const [key, pending] of pendingBoundReads) if (pending.owner.sender === sender) {
					disconnect(pending.target);
					pendingBoundReads.delete(key);
				}
				for (const [key, bound] of boundOwners) if (bound.owner.sender === sender) {
					const current = healthFor(bound.target);
					if (current && sameSshHealthBinding(current.health.binding, bound.binding)) disconnect(bound.target);
					boundOwners.delete(key);
				}
				if (activeRelayOwner?.owner.sender === sender) {
					terminal.close(activeRelayOwner.id, true);
					activeRelayOwner = undefined;
				}
				if (consent?.owner.sender === sender) consent = undefined;
				if (warning?.owner.sender === sender) { warning = undefined; ++consentSequence; }
				if (activeShellOwner?.owner.sender === sender) { activeShellOwner = undefined; terminal.closeShellInput(); }
				if (lastHealthRetirement?.owner.sender === sender) lastHealthRetirement = undefined;
			};
			// A frame object may survive navigation; never inherit a prior consent
			// across reload, renderer loss, or destruction of the warning's owner.
			sender.on("did-start-navigation", retire);
			sender.on("render-process-gone", retire);
			sender.once("destroyed", retire);
		}
		return { sender, frame: event.senderFrame, epoch: ownerEpoch.get(sender)! };
	};
	const cancelShellInput = (target?: unknown) => {
		if (target !== undefined && !isTrustedSshTarget(target)) return;
		const endpoint = target === undefined ? undefined : pinKey(target);
		const matches = (key?: string) => endpoint === undefined || !!key && key.endsWith(`:${endpoint}`);
		if (matches(consent?.key)) consent = undefined;
		if (matches(warning?.key)) { warning = undefined; ++consentSequence; }
		if (matches(activeShellOwner?.key)) activeShellOwner = undefined;
		terminal.closeShellInput(target);
	};
	ipc.handle("local-ssh:shell-input-authorize", async (event, target: unknown, alias: unknown, ...extra) => {
		if (extra.length || !fromShell(event) || !event.senderFrame || warning || !isTrustedSshTarget(target) || !newActionAllowed(target) || target.profile !== "windows-pilot" || !isQaShellId(alias) || terminalReadOnlyFromEnv(process.env)) return false;
		const key = targetKey(target), hostId = pin(target), descriptor = shellDescriptorFor(target, alias);
		if (!hostId || !descriptor || !isShellInputGeneration(descriptor.inputGeneration)) return false;
		const generation = descriptor.inputGeneration;
		consent = undefined;
		const request = ++consentSequence;
		const owner = captureOwner(event);
		warning = { key, request, owner };
		try {
			if (!await confirmShellInput(target) || warning?.request !== request || !ownerCurrent(owner) || !newActionAllowed(target) || pin(target) !== hostId || shellDescriptorFor(target, alias) !== descriptor || descriptor.inputGeneration !== generation) return false;
			consent = { key, shell: alias, generation, hostId, expiresAt: Date.now() + 15_000, owner };
			return true;
		} catch { return false; }
		finally { if (warning?.request === request) warning = undefined; }
	});
	ipc.on("local-ssh:shell-input-cancel", (event, target, ...extra) => {
		if (!extra.length && fromShell(event) && isTrustedSshTarget(target)) cancelShellInput(target);
	});
	ipc.handle("local-ssh:read", (event, target, expectedHostId, label, ...extra) => {
		if (extra.length || !fromShell(event)) return null;
		cancelShellInput(target);
		terminal.closeInteractive(target);
		return read(target, expectedHostId, label, terminal.revalidatePlainShell);
	});
	ipc.handle("local-ssh:read-bound", async (event, target, expectedHostId, label, ...extra) => {
		if (extra.length || !fromShell(event) || !event.senderFrame || !isTrustedSshTarget(target)) return null;
		const key = targetKey(target);
		if (pendingBoundReads.has(key)) return null;
		const pending = { target, owner: captureOwner(event) };
		pendingBoundReads.set(key, pending);
		cancelShellInput(target);
		terminal.closeInteractive(target);
		try {
			const result = await readRequest(target, expectedHostId, label, terminal.revalidatePlainShell);
			if (pendingBoundReads.get(key) !== pending || !ownerCurrent(pending.owner) || !result || !("snapshot" in result)) return null;
			if (!healthFor(target) || !sameSshHealthBinding(healthFor(target)!.health.binding, result.health.binding)) return null;
			boundOwners.set(key, { binding: result.health.binding, target: result.target, owner: pending.owner });
			return result;
		} finally { if (pendingBoundReads.get(key) === pending) pendingBoundReads.delete(key); }
	});
	const readAutoIpc = async (bound: boolean, event: Parameters<Parameters<IpcMain["handle"]>[1]>[0], target: unknown, expectedHostId: unknown, label: unknown, ...extra: unknown[]) => {
		if (extra.length || !fromShell(event) || !event.senderFrame || !isTrustedSshAutoRequest(target)) return null;
		const key = autoKey(target);
		if (autoOwners.has(key)) return null;
		const pending = { request: target, owner: captureOwner(event) };
		autoOwners.set(key, pending);
		try {
			for (const profile of ["pilot", "windows-pilot"] as const) {
				const concrete = autoConcrete(target, profile);
				cancelShellInput(concrete);
				terminal.closeInteractive(concrete);
			}
			const reading = bound ? readRequest(target, expectedHostId, label, terminal.revalidatePlainShell) : readAuto(target, expectedHostId, label, terminal.revalidatePlainShell);
			for (const profile of ["pilot", "windows-pilot"] as const) terminal.revalidatePlainShell(targetKey(autoConcrete(target, profile)));
			const result = await reading;
			if (autoOwners.get(key) !== pending || !ownerCurrent(pending.owner)) return null;
			if (bound && result && "snapshot" in result && "health" in result) {
				const view = readSshHealthView(result.health);
				const fresh = healthFor(result.target);
				if (!view || !fresh || !sameSshHealthBinding(fresh.health.binding, view.binding)) return null;
				boundOwners.set(view.binding.targetKey, { binding: view.binding, target: result.target, owner: pending.owner });
			}
			return result;
		} finally { if (autoOwners.get(key) === pending) autoOwners.delete(key); }
	};
	ipc.handle("local-ssh:read-auto", (event, target, expectedHostId, label, ...extra) => readAutoIpc(false, event, target, expectedHostId, label, ...extra));
	ipc.handle("local-ssh:read-auto-bound", (event, target, expectedHostId, label, ...extra) => readAutoIpc(true, event, target, expectedHostId, label, ...extra));
	ipc.on("local-ssh:cancel-auto", (event, target, ...extra) => {
		if (!extra.length && fromShell(event) && isTrustedSshAutoRequest(target)) {
			const key = autoKey(target), pending = autoOwners.get(key);
			if (pending?.owner.sender === event.sender && pending.owner.frame === event.senderFrame) {
				cancelAuto(target);
				autoOwners.delete(key);
			}
		}
	});
	// This local main-process IPC is deliberately not exposed by preload or
	// a renderer timer in this slice. It cannot register a target, grant
	// permission or adopt a passive snapshot.
	const healthView = (target: unknown, expected: unknown) => {
		if (!expected || typeof expected !== "object") return null;
		const binding = readSshHealthView({ binding: expected, phase: "connected", needsFreshVerification: false })?.binding;
		if (!binding) return null;
		const record = healthFor(target);
		if (!record || !sameSshHealthBinding(record.health.binding, binding)) return null;
		const { phase, needsFreshVerification } = record.health;
		return { binding: { ...binding }, phase, needsFreshVerification,
			...(record.lastResult && record.lastResult.kind !== "verified" && { failure: record.lastResult.kind }) };
	};
	const ownerHealthView = (event: Pick<IpcMainEvent, "sender" | "senderFrame">, target: unknown, expected: unknown) => {
		const view = healthView(target, expected);
		const bound = view && boundOwners.get(view.binding.targetKey);
		return view && bound && sameSshHealthBinding(bound.binding, view.binding) && bound.owner.sender === event.sender && bound.owner.frame === event.senderFrame && ownerCurrent(bound.owner) ? view : null;
	};
	ipc.handle("local-ssh:health", (event, target, expected, ...extra) =>
		extra.length || !fromShell(event) ? null : ownerHealthView(event, target, expected));
	ipc.handle("local-ssh:health-check", async (event, target, expected, ...extra) => {
		if (extra.length || !fromShell(event) || !event.senderFrame || !isTrustedSshTarget(target)) return null;
		const view = ownerHealthView(event, target, expected);
		if (!view) return null;
		const requester = captureOwner(event);
		const owner = shellWindow(event.sender);
		const visible = !!owner && !owner.isDestroyed() && owner.isVisible() && !owner.isMinimized();
		const result = await checkHealth(target, view.binding.hostId, visible);
		if (result && healthFor(target) === result.record) {
			const key = targetKey(target);
			if (result.record.health.needsFreshVerification) {
				// Do not permit a delayed warning/unused consent to authorize
				// a new stream. Existing authorized relay is kept during grace.
				if (consent?.key === key) consent = undefined;
				if (warning?.key === key) { warning = undefined; ++consentSequence; }
			}
			if (result.closeLocalRelay) {
				const reason = result.record.health.phase === "unreachable" ? "unreachable" : "refused";
				if (terminal.closeForHealth(result.record.health.binding, reason) && activeShellOwner?.key === key) activeShellOwner = undefined;
			}
		}
		if (!ownerCurrent(requester)) return null;
		return ownerHealthView(event, target, view.binding);
	});
	ipc.handle("local-ssh:catalog", (event, ...extra) => extra.length || !fromShell(event) ? null : list(terminal.revalidatePlainShell, target => {
		cancelShellInput(target);
		terminal.closeConnection(target);
	}));
	ipc.handle("local-ssh:failure", (event, target, ...extra) => extra.length || !fromShell(event) ? null : getFailure(target));
	ipc.handle("local-ssh:forget", async (event, target, hostId, ...extra) => {
		if (extra.length || !fromShell(event)) return false;
		if (!isTrustedSshTarget(target)) return false;
		cancelShellInput(target);
		const removed = await forget(target, hostId);
		if (removed) terminal.closeConnection(target);
		return removed;
	});
	ipc.on("local-ssh:disconnect", (event, target, ...extra) => {
		if (!extra.length && fromShell(event)) { cancelShellInput(target); terminal.closeConnection(target); disconnect(target); }
	});
	ipc.handle("local-ssh:endpoint", (event, target, hostId, request, ...extra) =>
		extra.length || !fromShell(event) ? null : endpoint(target, hostId, request));
	ipc.handle("local-ssh:task", (event, target, hostId, projectId, requestId, ...extra) =>
		extra.length || !fromShell(event) ? null : task(target, hostId, projectId, requestId));
	ipc.handle("local-ssh:terminal", (event, target: unknown, session, mode, expectedBinding?: unknown, ...extra) => {
		// The host relay bounds the session id the same way.
		if (extra.length || !fromShell(event) || typeof session !== "string" || session.length > sessionLimit
			|| !sessionId.test(session) || !isTrustedSshTarget(target) || !event.senderFrame || !newActionAllowed(target)) return null;
		const healthBinding = healthFor(target)?.health.binding;
		if (!healthBinding) return null;
		const bound = boundOwners.get(healthBinding.targetKey);
		// If the accepted selection was read with bound IPC, every new
		// attachment must prove that exact independently held receipt.
		if (expectedBinding !== undefined || bound && sameSshHealthBinding(bound.binding, healthBinding)) {
			if (!ownerHealthView(event, target, expectedBinding)) return null;
		}
		const relayOwner = captureOwner(event);
		const expectHost = pin(target);
		if (!expectHost || (mode !== undefined && mode !== "manual" && mode !== "shell" && mode !== "interactive" && mode !== "shell-input") || (mode === "manual" && !isLocalTarget(target))) return null;
		const shell = mode === "shell" || mode === "shell-input";
		const selected = shell ? undefined : sessionFor(target, session);
		if (shell ? !shellFor(target, session) : !selected || (mode === "manual") !== !!selected.manual) return null;
		// The main process never relies on renderer state to authorize a grant.
		if (selected && (mode === "manual" || mode === "interactive") && !hasRemoteWorkerAuthority(selected)) return null;
		if (selected && mode !== "manual" && remoteWorkerEnded(selected)) return null;
		const manual = selected?.manual;
		const interactive = mode === "interactive" ? selected?.interactive : undefined;
		if (mode === "interactive" && (!interactive || target.profile !== "pilot" || terminalReadOnlyFromEnv(process.env) || Date.parse(interactive.expiresAt) <= Date.now())) return null;
		let shellInput: RemoteShellInput | undefined;
		let shellInputStillCurrent: (() => boolean) | undefined;
		if (mode === "shell-input") {
			const grant = consent;
			consent = undefined; // Consume even on refusal; never replay an authorization.
			const descriptor = shellDescriptorFor(target, session);
			if (!grant || grant.owner.sender !== event.sender || grant.owner.frame !== event.senderFrame || !ownerCurrent(grant.owner) || grant.key !== targetKey(target) || grant.shell !== session || grant.hostId !== expectHost || grant.expiresAt <= Date.now() || descriptor?.inputGeneration !== grant.generation || target.profile !== "windows-pilot" || terminalReadOnlyFromEnv(process.env)) return null;
			shellInput = { shell: session, generation: grant.generation };
			activeShellOwner = { key: grant.key, owner: grant.owner };
			shellInputStillCurrent = () => ownerCurrent(grant.owner) && pin(target) === expectHost && shellDescriptorFor(target, session) === descriptor && !terminalReadOnlyFromEnv(process.env);
		}
		// Moving to any other verified terminal invalidates unanswered consent and
		// closes only the old local shell-input relay, never the remote owned shell.
		if (!shellInput) cancelShellInput();
		let id = 0;
		const plainShellStillCurrent = mode === "shell" ? () => pin(target) === expectHost && shellFor(target, session) : undefined;
		const healthAllowsFrame = (frame: string) => {
			if (!ownerCurrent(relayOwner)) return false;
			const current = healthFor(target)?.health;
			if (current && current.binding.hostId === healthBinding.hostId && current.binding.targetKey === healthBinding.targetKey &&
				current.binding.epoch === healthBinding.epoch && !passiveSshBlocksNewAction(current)) return true;
			try {
				const value = JSON.parse(frame);
				// A stale relay may still receive, close and answer liveness;
				// only independently still-valid human data on its exact
				// answering connection is admitted. No queue or replay.
				if (value.ch === "system" && value.type === "ping") return true;
				if (value.ch !== "terminal" || value.id !== session) return false;
				if (value.type === "close") return true;
				return value.type === "data" && typeof value.data === "string" && /^[A-Za-z0-9+/]+={0,2}$/.test(value.data) &&
					existingInputAllowed(target, healthBinding);
			} catch { return false; }
		};
		const onHealthRetired = (notice: SshTerminalRetirement) => {
			if (!ownerCurrent(relayOwner) || notice.attachmentId !== id) return;
			// One metadata receipt bridges the IPC listener-install race. It
			// never contains input, output or a remote status/exit claim.
			lastHealthRetirement = { notice, owner: relayOwner };
			event.sender.send(`local-ssh:terminal:${id}`, null, false, notice);
		};
		const call = { ...terminalInvocation(target, session, expectHost, manual, shell, interactive, shellInput), healthAllowsFrame, healthBinding, onHealthRetired, ...(shellInputStillCurrent && { shellInputStillCurrent }), ...(plainShellStillCurrent && { plainShellStillCurrent }) };
		if (interactive && selected) delete selected.interactive; // no reconnect or replay of this grant
		// Consume the launch action once. Reconnects can only attach to the
		// generation returned by this host, even if the SSH stream drops.
		if (manual) manual.start = false;
		let awaitingReady = !!manual || !!interactive || !!shellInput;
		let boundReady = !awaitingReady;
		let trafficOpened = false;
		lastHealthRetirement = undefined;
		id = terminal.connect(call, (frame, sshFailed) => {
			if (!ownerCurrent(relayOwner)) return;
			if (awaitingReady && frame) {
				awaitingReady = false;
				try {
					const first = JSON.parse(frame);
					if (first.ch === "system" && first.type === "ready" && typeof first.generation === "string"
						&& ((manual && /^manual-claude-[a-zA-Z0-9_-]{1,100}$/.test(first.generation)) || (interactive && first.generation === interactive.generation) || (shellInput && first.generation === shellInput.generation))) {
						if (manual) manual.generation = first.generation;
						boundReady = true;
					} else if (first.ch !== "terminal" || first.type !== "error") frame = null;
				} catch { frame = null; }
				if (frame === null) terminal.close(id, true);
			}
			// Only actual inbound data after the exact ready/open receipt
			// counts as existing traffic, not a local ping, arbitrary line,
			// cached output or a remote error. Never log frame content.
			if (boundReady && frame) {
				try {
					const value = JSON.parse(frame);
					if (value.ch === "terminal" && value.id === session) {
						if (value.type === "opened") trafficOpened = true;
						else if (trafficOpened && value.type === "data" && typeof value.data === "string" && /^[A-Za-z0-9+/]+={0,2}$/.test(value.data)) {
							noteExistingTraffic(target, healthBinding);
						} else if (["error", "exit", "exited", "closed"].includes(value.type)) trafficOpened = false;
					}
				} catch { /* malformed output is not health evidence */ }
			}
			if (!event.sender.isDestroyed()) event.sender.send(`local-ssh:terminal:${id}`, frame, sshFailed);
		});
		if (id !== null) activeRelayOwner = { id, owner: relayOwner };
		return id;
	});
	// onFrame subscribes after open's async reply; a health closure may
	// already have occurred. Read only the single exact current-owner
	// retirement receipt. A new relay or owner epoch discards it.
	ipc.handle("local-ssh:terminal-retirement", (event, id, ...extra) => {
		const last = lastHealthRetirement;
		return extra.length || !fromShell(event) || !last || !Number.isSafeInteger(id) ||
			id !== last.notice.attachmentId || last.owner.sender !== event.sender || last.owner.frame !== event.senderFrame ||
			!ownerCurrent(last.owner) ? null : last.notice;
	});
	ipc.on("local-ssh:terminal:send", (event, id, frame) => {
		if (typeof id === "number" && typeof frame === "string") terminal.send(id, frame, fromShell(event));
	});
	ipc.on("local-ssh:terminal:close", (event, id) => {
		if (typeof id === "number") terminal.close(id, fromShell(event));
	});
}
