import { execFile, spawn, type ChildProcess } from "node:child_process";
import { homedir } from "node:os";
import { join } from "node:path";
import { createInterface } from "node:readline";
import { promisify } from "node:util";
import type { IpcMain, IpcMainEvent, WebContents } from "electron";
import type { EndpointReply, EndpointRequest, HostSnapshot, ManualClaudeTarget, SshTarget, SshTaskReply, SshCatalogEntry } from "../shared/host-snapshot";
import { terminalReadOnlyFromEnv } from "../shared/launch-env";
import { verifiedSnapshot } from "./verified-snapshot";

const execute = promisify(execFile);
const terminalCommand = "ao remote-host terminal";
// Frames toward the host keep the cap its relay enforces. The daemon merges
// PTY output into frames of up to 256 KiB before base64, so a frame from the
// host is several times larger.
const sendLimit = 64 * 1024;
const outputLimit = 512 * 1024;
const sessionLimit = 128;
const sessionId = /^[A-Za-z0-9_-]+(?:\.[A-Za-z0-9_-]+)*$/;

export function isLocalTarget(value: unknown): value is SshTarget {
	if (!value || typeof value !== "object" || Object.keys(value).length !== 3) return false;
	const { host, user, port } = value as SshTarget;
	return host === "127.0.0.1" && typeof user === "string" && /^[a-z_][a-z0-9_-]{0,31}$/i.test(user)
		&& Number.isInteger(port) && port >= 1 && port <= 65535;
}

const targetKey = ({ host, port, user }: SshTarget) => `${user}@${host}:${port}`;

// No shell, config hooks, forwarding, prompts, passwords or private key files.
// Trust must already exist for this exact loopback port in OpenSSH known_hosts.
function sshInvocation({ host, port, user }: SshTarget, remote: string, stream: boolean) {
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

async function readViaSsh(target: SshTarget) {
	const { knownHosts, options, args } = sshInvocation(target, "ao remote-host snapshot", false);
	if (!options.env.SSH_AUTH_SOCK) throw new Error("SSH agent unavailable");
	await execute("/usr/bin/ssh-keygen", ["-F", target.port === 22 ? target.host : `[${target.host}]:${target.port}`, "-f", knownHosts], options);
	const { stdout } = await execute("/usr/bin/ssh", args, options);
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
export function terminalInvocation(target: SshTarget, session: string, expectHost: string, manual?: ManualClaudeTarget) {
	return streamInvocation(target, terminalCommand, manual ? { manual, expectHost } : { session, expectHost });
}

function streamInvocation(target: SshTarget, command: string, header: object) {
	const { options, args } = sshInvocation(target, command, true);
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
	const call = streamInvocation(target, "ao remote-host endpoint", { expectHost, agentId, action });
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
	register(target: SshTarget, expectedHostId: string): Promise<SshCatalogEntry>;
	refresh(target: SshTarget, expectedHostId: string): Promise<SshCatalogEntry>;
};
const hostIdPattern = /^h_[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}$/;

export function createSshBridge(run = readViaSsh, catalog?: SharedSshCatalog) {
	// Keep the verified pin across disconnects in this process. In catalog mode,
	// the local daemon also owns the durable pin; an API failure is never a
	// fallback to the old ephemeral path. Explicit SSH-only Preview has no local daemon.
	const pins = new Map<string, string>();
	let selected: { key: string; sessions: HostSnapshot["sessions"]; endpointAgent?: string; taskProject?: string } | undefined;
	let generation = 0;
	const disconnect = () => { generation++; selected = undefined; };
	const pin = (target: unknown) => (isLocalTarget(target) ? pins.get(targetKey(target)) ?? null : null);
	let busy = false;
	const list = async () => {
		if (!catalog) return null;
		try { return await catalog.list(); } catch { return null; }
	};
	const read = async (target: unknown, requestedHostId?: unknown) => {
		if (busy || !isLocalTarget(target) || (requestedHostId !== undefined && (typeof requestedHostId !== "string" || !hostIdPattern.test(requestedHostId) || !catalog))) return null;
		const key = targetKey(target);
		disconnect();
		const connection = generation;
		busy = true;
		try {
			let expected = pins.get(key);
			if (catalog) {
				const entries = await catalog.list();
				if (generation !== connection) return null;
				const registered = entries.find(e => targetKey(e) === key);
				// A record removed by the owner must not be silently recreated by a
				// lingering connected view or a late refresh.
				if ((requestedHostId && registered?.hostId !== requestedHostId) || (expected && registered?.hostId !== expected)) return null;
				expected = registered?.hostId ?? expected;
			}
			const data = verifiedSnapshot(await run(target), expected);
			if (generation !== connection) return null;
			if (catalog) {
				// Existing pins are verified without writing. If the owner removed
				// this host while SSH was in flight, refresh refuses instead of
				// recreating the record via register.
				const registered = expected
					? await catalog.refresh(target, expected)
					: await catalog.register(target, data.hostId);
				if (generation !== connection || registered.hostId !== data.hostId || targetKey(registered) !== key) return null;
			}
			pins.set(key, data.hostId);
			if (terminalReadOnlyFromEnv(process.env)) {
				delete data.endpointAgent;
				delete data.taskProject;
				for (const session of data.sessions) delete session.manual;
			}
			selected = { key, sessions: structuredClone(data.sessions), endpointAgent: data.endpointAgent, taskProject: data.taskProject };
			return data;
		} catch {
			return null; // Do not expose stderr, agent details or arbitrary remote output.
		} finally {
			busy = false;
		}
	};
	const sessionFor = (target: SshTarget, worker: string) =>
		selected?.key === targetKey(target) ? selected.sessions.find(s => s.id === worker) : undefined;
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
		const call = streamInvocation(target, "ao remote-host task", { expectHost: hostId, projectId, requestId });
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
	return { read, list, pin, sessionFor, endpoint, task, disconnect };
}

export function createSshReader(run = readViaSsh) {
	return createSshBridge(run).read;
}

// One SSH process at a time carries one session's terminal frames to the shell.
export function createSshTerminal(launch = openTerminal) {
	let next = 0;
	let live: { id: number; child: TerminalProcess } | null = null;
	const stop = (child: TerminalProcess) => {
		child.stdin?.end();
		child.kill();
	};
	return {
		connect(call: TerminalCall, deliver: (frame: string | null, sshFailed?: boolean) => void): number {
			const child = launch(call);
			const id = ++next;
			if (live) stop(live.child);
			live = { id, child };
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
			if (fromShell && live?.id === id && frame.length <= sendLimit && !/[\r\n]/.test(frame)) live.child.stdin?.write(`${frame}\n`);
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
	{ read, list, pin, sessionFor, endpoint, task, disconnect }: ReturnType<typeof createSshBridge> = createSshBridge(),
	terminal = createSshTerminal(),
) {
	const fromShell = (event: Pick<IpcMainEvent, "sender" | "senderFrame">) =>
		event.sender === shell() && event.senderFrame === event.sender.mainFrame;
	ipc.handle("local-ssh:read", (event, target, expectedHostId, ...extra) => {
		if (extra.length || !fromShell(event)) return null;
		return read(target, expectedHostId);
	});
	ipc.handle("local-ssh:catalog", (event, ...extra) => extra.length || !fromShell(event) ? null : list());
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
			|| !sessionId.test(session) || !isLocalTarget(target)) return null;
		const expectHost = pin(target);
		if (!expectHost || (mode !== undefined && mode !== "manual")) return null;
		const selected = sessionFor(target, session);
		if (!selected || (mode === "manual") !== !!selected.manual) return null;
		const { manual } = selected;
		let id = 0;
		const call = terminalInvocation(target, session, expectHost, manual);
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
