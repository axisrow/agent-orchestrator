import { execFile, spawn, type ChildProcess } from "node:child_process";
import { homedir } from "node:os";
import { isIP } from "node:net";
import { join } from "node:path";
import { createInterface } from "node:readline";
import { promisify } from "node:util";
import type { IpcMain, IpcMainEvent, WebContents } from "electron";
import { isQaShellId, type AutoFailure, type ReadSshHost, type EndpointReply, type EndpointRequest, type HostSnapshot, type ManualClaudeTarget, type SshTarget, type SshTaskReply } from "../shared/host-snapshot";
import { terminalReadOnlyFromEnv } from "../shared/launch-env";
import { verifiedSnapshot } from "./verified-snapshot";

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
		: keys.length === 4 && keys.includes("profile") && (profile === "auto" || profile === "pilot" || profile === "windows-pilot") && validHost(host);
}

export function isLocalTarget(value: unknown): value is SshTarget {
	return isTrustedSshTarget(value) && value.host === "127.0.0.1";
}

const pinKey = ({ host, port, user }: SshTarget) => `${user}@${host}:${port}`;
const targetKey = (target: SshTarget) => `${target.profile ?? "local"}:${pinKey(target)}`;

// All command profiles are immutable literals. The remote pilot's wrapper
// selects its own daemon on the host; the renderer never supplies a path.
function remoteCommand(target: SshTarget, operation: SshOperation) {
	if (!isTrustedSshTarget(target) || (!isLocalTarget(target) && operation !== "snapshot" && operation !== "terminal")) throw new Error("Untrusted SSH target");
	if (target.profile === "auto") {
		if (operation !== "snapshot") throw new Error("Unresolved SSH platform");
		// Both pilot wrappers live under the SSH login directory. cmd resolves .cmd.
		return '"./.local/bin/superao-qa" remote-host snapshot';
	}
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

// Only return fixed categories. Never forward stderr or the remote command.
function autoFailure(error: unknown): AutoFailure {
	const { code, stderr, killed, message } = error as { code?: number; stderr?: string; killed?: boolean; message?: string } ?? {};
	if (message === "SSH agent unavailable") return "agent";
	if (message === "SSH trust check failed") return "trust";
	if (killed) return "timeout";
	if (code !== 255) return typeof code === "number" ? "wrapper" : "ssh";
	if (/Host key verification failed|REMOTE HOST IDENTIFICATION HAS CHANGED/i.test(stderr ?? "")) return "trust";
	if (/Permission denied|sign_and_send_pubkey/i.test(stderr ?? "")) return "auth";
	if (/Connection refused/i.test(stderr ?? "")) return "refused";
	if (/timed out/i.test(stderr ?? "")) return "timeout";
	if (/Could not resolve hostname|No route to host|Network is unreachable/i.test(stderr ?? "")) return "unreachable";
	return "ssh";
}

export async function readViaSsh(target: SshTarget, invoke = execute) {
	const { keyCheck, options, args } = snapshotInvocation(target);
	if (!options.env.SSH_AUTH_SOCK) throw new Error("SSH agent unavailable");
	try {
		await invoke("/usr/bin/ssh-keygen", keyCheck, options);
	} catch (error) {
		if (target.profile === "auto") throw new Error("SSH trust check failed");
		throw error;
	}
	const { stdout } = await invoke("/usr/bin/ssh", args, options);
	return stdout;
}

type TerminalProcess = {
	stdin: NodeJS.WritableStream | null;
	stdout: NodeJS.ReadableStream | null;
	kill(): void;
	onExit(callback: (code: number | null) => void): void;
};

// The only variable input is the request line: the daemon's identity stays
// pinned in this process and the session comes from its verified snapshot.
export function terminalInvocation(target: SshTarget, session: string, expectHost: string, manual?: ManualClaudeTarget, shell = false) {
	if (shell && (manual || isLocalTarget(target) || !isQaShellId(session))) throw new Error("Invalid QA shell");
	if (manual && !isLocalTarget(target)) throw new Error("Read-only SSH pilot");
	return { ...streamInvocation(target, "terminal", shell ? { shell: session, expectHost } : manual ? { manual, expectHost } : { session, expectHost }),
		...(!isLocalTarget(target) ? { readOnlySession: session } : {}),
	};
}

function streamInvocation(target: SshTarget, operation: "terminal" | "endpoint" | "task", header: object) {
	const { options, args } = sshInvocation(target, operation, true);
	return {
		args,
		options: { env: options.env, shell: false, stdio: ["pipe", "pipe", "ignore"] as ["pipe", "pipe", "ignore"] },
		request: `${JSON.stringify(header)}\n`,
	};
}

type TerminalCall = ReturnType<typeof terminalInvocation>;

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

export function createSshBridge(run = readViaSsh) {
	// The authenticated SSH channel establishes the first AO identity. Keep
	// the pin across disconnects for this app process, never on disk.
	const pins = new Map<string, Pick<HostSnapshot, "hostId" | "osFamily">>();
	let selected: { key: string; sessions: HostSnapshot["sessions"]; shells?: HostSnapshot["shells"]; endpointAgent?: string; taskProject?: string } | undefined;
	let generation = 0;
	const disconnect = () => { generation++; selected = undefined; };
	const pin = (target: unknown) => (isTrustedSshTarget(target) ? pins.get(pinKey(target))?.hostId ?? null : null);
	let busy = false;
	const readDetailed = async (target: unknown): ReturnType<ReadSshHost> => {
		if (busy || !isTrustedSshTarget(target)) return null;
		const key = targetKey(target);
		disconnect();
		const connection = generation;
		busy = true;
		let failure: AutoFailure | undefined;
		try {
			const identityKey = pinKey(target);
			const previous = pins.get(identityKey);
			const raw = await run(target);
			if (generation !== connection) return null;
			failure = "snapshot";
			const data = verifiedSnapshot(raw);
			if (previous && previous.hostId !== data.hostId) return target.profile === "auto" ? { autoFailure: "identity" } : null;
			if (target.profile && previous?.osFamily && previous.osFamily !== data.osFamily) return target.profile === "auto" ? { autoFailure: "changed" } : null;
			// A manual retry after an old snapshot must still reach the same installation.
			pins.set(identityKey, { hostId: data.hostId, osFamily: data.osFamily });
			if (target.profile === "auto" && !data.osFamily) return { autoFailure: "platform" };
			if (data.osFamily && (target.profile === "pilot" && data.osFamily !== "unix" ||
				target.profile === "windows-pilot" && data.osFamily !== "windows")) return null;
			if (!isLocalTarget(target) || terminalReadOnlyFromEnv(process.env)) {
				delete data.endpointAgent;
				delete data.taskProject;
				for (const session of data.sessions) delete session.manual;
			}
			if (isLocalTarget(target)) delete data.shells;
			selected = { key, sessions: structuredClone(data.sessions), shells: structuredClone(data.shells), endpointAgent: data.endpointAgent, taskProject: data.taskProject };
			return data;
		} catch (error) {
			return target.profile === "auto" ? { autoFailure: failure ?? autoFailure(error) } : null;
		} finally {
			busy = false;
		}
	};
	const read = async (target: unknown) => {
		const result = await readDetailed(target);
		return result && "autoFailure" in result ? null : result;
	};
	const sessionFor = (target: SshTarget, worker: string) =>
		selected?.key === targetKey(target) ? selected.sessions.find(s => s.id === worker) : undefined;
	const shellFor = (target: SshTarget, id: string) => !isLocalTarget(target) && selected?.key === targetKey(target) && selected.shells?.some(s => s.id === id);
	const endpoint = (target: unknown, hostId: string, request: EndpointRequest, launch = openTerminal) => {
		const current = selected;
		if (!isLocalTarget(target) || current?.key !== targetKey(target) || current.endpointAgent !== "claude-code"
			|| pin(target) !== hostId || terminalReadOnlyFromEnv(process.env)) return null;
		return endpointViaSsh(target, hostId, request, () => current === selected, launch);
	};
	let starting = false;
	const task = async (target: unknown, hostId: string, projectId: string, requestId: string, launch = openTerminal): Promise<SshTaskReply | null> => {
		const current = selected;
		if (starting || !isLocalTarget(target) || current?.key !== targetKey(target) || !current.taskProject || current.taskProject !== projectId || pin(target) !== hostId || terminalReadOnlyFromEnv(process.env) || typeof requestId !== "string" || !/^[a-zA-Z0-9_-]{1,100}$/.test(requestId)) return null;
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
				if (Buffer.byteLength(buffer) > sendLimit || current !== selected) return null;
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
	const terminalTarget = (target: SshTarget): SshTarget | undefined => {
		if (target.profile !== "auto") return target;
		const family = pins.get(pinKey(target))?.osFamily;
		if (!family) return undefined;
		return { ...target, profile: family === "windows" ? "windows-pilot" : "pilot" };
	};
	return { read, readDetailed, terminalTarget, pin, sessionFor, shellFor, endpoint, task, disconnect };
}

export function createSshReader(run = readViaSsh) {
	return createSshBridge(run).read;
}

// One SSH process at a time carries one session's terminal frames to the shell.
export function createSshTerminal(launch = openTerminal) {
	let next = 0;
	let live: { id: number; child: TerminalProcess; readOnlySession?: string } | null = null;
	const stop = (child: TerminalProcess) => {
		child.stdin?.end();
		child.kill();
	};
	return {
		connect(call: TerminalCall, deliver: (frame: string | null, sshFailed?: boolean) => void): number {
			const child = launch(call);
			const id = ++next;
			if (live) stop(live.child);
			live = { id, child, readOnlySession: call.readOnlySession };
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
				deliver(line);
			}).on("close", () => {
				ended = true;
				finish();
			});
			child.stdin.write(call.request);
			return id;
		},
		send: (id: number, frame: string, fromShell: boolean) => {
			if (!fromShell || live?.id !== id || frame.length > sendLimit || /[\r\n]/.test(frame)) return;
			// The pilot wrapper is read-only on the host. Also reject input
			// frames here, even from a compromised or stale renderer.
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
	{ readDetailed, terminalTarget, pin, sessionFor, shellFor, endpoint, task, disconnect }: ReturnType<typeof createSshBridge> = createSshBridge(),
	terminal = createSshTerminal(),
) {
	const fromShell = (event: Pick<IpcMainEvent, "sender" | "senderFrame">) =>
		event.sender === shell() && event.senderFrame === event.sender.mainFrame;
	ipc.handle("local-ssh:read", (event, target, ...extra) => {
		if (extra.length || !fromShell(event)) return null;
		return readDetailed(target);
	});
	ipc.on("local-ssh:disconnect", (event) => {
		if (fromShell(event)) disconnect();
	});
	ipc.handle("local-ssh:endpoint", (event, target, hostId, request, ...extra) =>
		extra.length || !fromShell(event) ? null : endpoint(target, hostId, request));
	ipc.handle("local-ssh:task", (event, target, hostId, projectId, requestId, ...extra) =>
		extra.length || !fromShell(event) ? null : task(target, hostId, projectId, requestId));
	ipc.handle("local-ssh:terminal", (event, target: unknown, session, mode, ...extra) => {
		// The host relay bounds the session id the same way.
		if (extra.length || !fromShell(event) || typeof session !== "string" || session.length > sessionLimit
			|| !sessionId.test(session) || !isTrustedSshTarget(target)) return null;
		const expectHost = pin(target);
		if (!expectHost || (mode !== undefined && mode !== "manual" && mode !== "shell") || (mode === "manual" && !isLocalTarget(target))) return null;
		const shell = mode === "shell";
		const selected = shell ? undefined : sessionFor(target, session);
		if (shell ? !shellFor(target, session) : !selected || (mode === "manual") !== !!selected.manual) return null;
		const manual = selected?.manual;
		let id = 0;
		const resolved = terminalTarget(target);
		if (!resolved) return null;
		const call = terminalInvocation(resolved, session, expectHost, manual, shell);
		// Consume the launch action once. Reconnects can only attach to the
		// generation returned by this host, even if the SSH stream drops.
		if (manual) manual.start = false;
		let awaitingReady = !!manual;
		id = terminal.connect(call, (frame, sshFailed) => {
			if (awaitingReady && manual && frame) {
				awaitingReady = false;
				try {
					const first = JSON.parse(frame);
					if (first.ch === "system" && first.type === "ready" && typeof first.generation === "string"
						&& /^manual-claude-[a-zA-Z0-9_-]{1,100}$/.test(first.generation)) {
						manual.generation = first.generation;
					} else if (first.ch !== "terminal" || first.type !== "error") frame = null;
				} catch { frame = null; }
				if (frame === null) terminal.close(id, true);
			}
			if (!event.sender.isDestroyed()) event.sender.send(`local-ssh:terminal:${id}`, frame, sshFailed);
		});
		return id;
	});
	ipc.on("local-ssh:terminal:send", (event, id, frame) => {
		if (typeof id === "number" && typeof frame === "string") terminal.send(id, frame, fromShell(event));
	});
	ipc.on("local-ssh:terminal:close", (event, id) => {
		if (typeof id === "number") terminal.close(id, fromShell(event));
	});
}
