import { execFile, spawn } from "node:child_process";
import { homedir } from "node:os";
import { join } from "node:path";
import { createInterface } from "node:readline";
import { promisify } from "node:util";
import type { IpcMain, IpcMainEvent, WebContents } from "electron";
import type { SshTarget } from "../shared/host-snapshot";
import { verifiedSnapshot } from "./verified-snapshot";

const execute = promisify(execFile);
const terminalCommand = "ao remote-host terminal";
// One line is one terminal frame. The relay on the host keeps the same cap.
const frameLimit = 64 * 1024;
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

type TerminalProcess = { stdin: NodeJS.WritableStream | null; stdout: NodeJS.ReadableStream | null; kill(): void };

// The only variable input is the request line: the daemon's identity stays
// pinned in this process and the session comes from its verified snapshot.
export function terminalInvocation(target: SshTarget, session: string, expectHost: string) {
	const { options, args } = sshInvocation(target, terminalCommand, true);
	return {
		args,
		options: { env: options.env, shell: false, stdio: ["pipe", "pipe", "ignore"] as ["pipe", "pipe", "ignore"] },
		request: `${JSON.stringify({ session, expectHost })}\n`,
	};
}

type TerminalCall = ReturnType<typeof terminalInvocation>;

// StrictHostKeyChecking=yes refuses an unknown or changed key without a prompt.
function openTerminal(call: TerminalCall): TerminalProcess {
	const child = spawn("/usr/bin/ssh", call.args, call.options);
	child.stdin?.on("error", () => undefined);
	return child;
}

export function createSshBridge(run = readViaSsh) {
	// The authenticated SSH channel establishes the first AO identity. Keep
	// the pin across disconnects for this app process, never on disk.
	const pins = new Map<string, string>();
	const pin = (target: unknown) => (isLocalTarget(target) ? pins.get(targetKey(target)) ?? null : null);
	let busy = false;
	const read = async (target: unknown) => {
		if (busy || !isLocalTarget(target)) return null;
		const key = targetKey(target);
		busy = true;
		try {
			const data = verifiedSnapshot(await run(target), pins.get(key));
			pins.set(key, data.hostId);
			return data;
		} catch {
			return null; // Do not expose stderr, agent details or arbitrary remote output.
		} finally {
			busy = false;
		}
	};
	return { read, pin };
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
		connect(call: TerminalCall, deliver: (frame: string | null) => void): number {
			const child = launch(call);
			const id = ++next;
			if (live) stop(live.child);
			live = { id, child };
			if (!child.stdin || !child.stdout) {
				live = null;
				stop(child);
				deliver(null);
				return id;
			}
			child.stdin.write(call.request);
			// Every line is delivered before the end of output reports the close.
			createInterface({ input: child.stdout }).on("line", (line) => {
				if (live?.child === child && line.length <= frameLimit) deliver(line);
			}).on("close", () => {
				if (live?.child === child) {
					live = null;
					deliver(null);
				}
			});
			return id;
		},
		send: (id: number, frame: string, fromShell: boolean) => {
			if (fromShell && live?.id === id && frame.length <= frameLimit) live.child.stdin?.write(`${frame}\n`);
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
	{ read, pin }: ReturnType<typeof createSshBridge> = createSshBridge(),
	terminal = createSshTerminal(),
) {
	const fromShell = (event: Pick<IpcMainEvent, "sender" | "senderFrame">) =>
		event.sender === shell() && event.senderFrame === event.sender.mainFrame;
	ipc.handle("local-ssh:read", (event, target, ...extra) => {
		if (extra.length || !fromShell(event)) return null;
		return read(target);
	});
	ipc.handle("local-ssh:terminal", (event, target: unknown, session, ...extra) => {
		if (extra.length || !fromShell(event) || typeof session !== "string" || !sessionId.test(session) || !isLocalTarget(target)) return null;
		const expectHost = pin(target);
		if (!expectHost) return null;
		let id = 0;
		id = terminal.connect(terminalInvocation(target, session, expectHost), (frame) => {
			if (!event.sender.isDestroyed()) event.sender.send(`local-ssh:terminal:${id}`, frame);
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
