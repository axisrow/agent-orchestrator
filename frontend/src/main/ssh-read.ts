import { execFile } from "node:child_process";
import { homedir } from "node:os";
import { join } from "node:path";
import { promisify } from "node:util";
import type { IpcMain, WebContents } from "electron";
import type { SshTarget } from "../shared/host-snapshot";
import { verifiedSnapshot } from "./verified-snapshot";

const execute = promisify(execFile);

export function isLocalTarget(value: unknown): value is SshTarget {
	if (!value || typeof value !== "object" || Object.keys(value).length !== 3) return false;
	const { host, user, port } = value as SshTarget;
	return host === "127.0.0.1" && typeof user === "string" && /^[a-z_][a-z0-9_-]{0,31}$/i.test(user)
		&& Number.isInteger(port) && port >= 1 && port <= 65535;
}

// No shell, config hooks, forwarding, prompts, passwords or private key files.
// Trust must already exist for this exact loopback port in OpenSSH known_hosts.
async function readViaSsh({ host, port, user }: SshTarget) {
	const home = homedir();
	const knownHosts = join(home, ".ssh", "known_hosts");
	const options = {
		env: { HOME: home, SSH_AUTH_SOCK: process.env.SSH_AUTH_SOCK, PATH: "/usr/bin:/bin" },
		timeout: 12000, maxBuffer: 1024 * 1024, shell: false,
	};
	if (!options.env.SSH_AUTH_SOCK) throw new Error("SSH agent unavailable");
	await execute("/usr/bin/ssh-keygen", ["-F", port === 22 ? host : `[${host}]:${port}`, "-f", knownHosts], options);
	const { stdout } = await execute("/usr/bin/ssh", [
		"-F", "/dev/null", "-T", "-n", "-a", "-x",
		"-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes", "-o", "UpdateHostKeys=no",
		"-o", `UserKnownHostsFile="${knownHosts}"`, "-o", "IdentityFile=none",
		"-o", "PreferredAuthentications=publickey", "-o", "ClearAllForwardings=yes", "-o", "ConnectTimeout=5",
		"-p", String(port), "-l", user, host, "ao remote-host snapshot",
	], options);
	return stdout;
}

export function createSshReader(run = readViaSsh) {
	// The authenticated SSH channel establishes the first AO identity. Keep
	// the pin across disconnects for this app process, never on disk.
	const pins = new Map<string, string>();
	let busy = false;
	return async (target: unknown) => {
		if (busy || !isLocalTarget(target)) return null;
		const key = `${target.user}@${target.host}:${target.port}`;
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
}

export function registerSshRead(ipc: IpcMain, shell: () => WebContents | null) {
	const read = createSshReader();
	ipc.handle("local-ssh:read", (event, target, ...extra) => {
		if (extra.length || event.sender !== shell() || event.senderFrame !== event.sender.mainFrame) return null;
		return read(target);
	});
}
