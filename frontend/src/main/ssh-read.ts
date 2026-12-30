import { execFile, spawn, type ChildProcess } from "node:child_process";
import { homedir } from "node:os";
import { join } from "node:path";
import { createInterface } from "node:readline";
import { promisify } from "node:util";
import type { IpcMain, IpcMainEvent, WebContents } from "electron";
import type { HostSnapshot, ManualClaudeTarget, SshTarget } from "../shared/host-snapshot";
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
	const { options, args } = sshInvocation(target, terminalCommand, true);
	return {
		args,
		options: { env: options.env, shell: false, stdio: ["pipe", "pipe", "ignore"] as ["pipe", "pipe", "ignore"] },
		request: `${JSON.stringify(manual ? { manual, expectHost } : { session, expectHost })}\n`,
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

export function createSshBridge(run = readViaSsh) {
	// The authenticated SSH channel establishes the first AO identity. Keep
	// the pin across disconnects for this app process, never on disk.
	const pins = new Map<string, string>();
	let selected: { key: string; sessions: HostSnapshot["sessions"] } | undefined;
	const pin = (target: unknown) => (isLocalTarget(target) ? pins.get(targetKey(target)) ?? null : null);
	let busy = false;
	const read = async (target: unknown) => {
		if (busy || !isLocalTarget(target)) return null;
		const key = targetKey(target);
		selected = undefined;
		busy = true;
		try {
			const data = verifiedSnapshot(await run(target), pins.get(key));
			pins.set(key, data.hostId);
			if (terminalReadOnlyFromEnv(process.env)) {
				for (const session of data.sessions) delete session.manual;
			}
			selected = { key, sessions: structuredClone(data.sessions) };
			return data;
		} catch {
			return null; // Do not expose stderr, agent details or arbitrary remote output.
		} finally {
			busy = false;
		}
	};
	const sessionFor = (target: SshTarget, worker: string) =>
		selected?.key === targetKey(target) ? selected.sessions.find(s => s.id === worker) : undefined;
	return { read, pin, sessionFor };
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
	{ read, pin, sessionFor }: ReturnType<typeof createSshBridge> = createSshBridge(),
	terminal = createSshTerminal(),
) {
	const fromShell = (event: Pick<IpcMainEvent, "sender" | "senderFrame">) =>
		event.sender === shell() && event.senderFrame === event.sender.mainFrame;
	ipc.handle("local-ssh:read", (event, target, ...extra) => {
		if (extra.length || !fromShell(event)) return null;
		return read(target);
	});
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
