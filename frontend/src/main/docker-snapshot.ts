import { execFile } from "node:child_process";
import { existsSync } from "node:fs";
import { homedir } from "node:os";
import { promisify } from "node:util";
import type { IpcMain, WebContents } from "electron";
import type { DockerSnapshot, DockerTarget } from "../shared/docker-snapshot";

const execute = promisify(execFile);
const inspect = "{{.Id}} {{.State.Running}} {{.State.StartedAt}} {{.Config.User}} {{.HostConfig.NetworkMode}} {{.HostConfig.Privileged}} {{len .Mounts}}";

// Only the launching owner can nominate an installation. No discovery or
// command, endpoint, container or host selection from renderer IPC.
export function dockerTarget(env: NodeJS.ProcessEnv): DockerTarget | null {
	const containerId = env.SUPERAO_DOCKER_CONTAINER_ID ?? "";
	const hostId = env.SUPERAO_DOCKER_HOST_ID ?? "";
	return /^[a-f0-9]{64}$/.test(containerId) && /^h_[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}$/.test(hostId)
		? { containerId, hostId } : null;
}

async function docker(args: string[]): Promise<string> {
	const bin = existsSync("/usr/local/bin/docker") ? "/usr/local/bin/docker" : "/usr/bin/docker";
	const { stdout } = await execute(bin, args, {
		timeout: 8000, maxBuffer: 1024 * 1024, shell: false,
		env: { HOME: homedir(), PATH: "/usr/local/bin:/usr/bin:/bin" },
	});
	return stdout.trim();
}

function field(value: unknown): string {
	if (typeof value !== "string" || !value.trim() || value.length > 512 || /[\p{Cc}\p{Cf}]/u.test(value)) {
		throw new Error("Invalid AO field");
	}
	return value;
}

export async function readDockerSnapshot(target: DockerTarget, run = docker): Promise<DockerSnapshot> {
	const { hostId, containerId } = target;
	const endpoint = await run(["context", "inspect", "--format", "{{.Endpoints.docker.Host}}"]);
	if (endpoint !== "unix:///var/run/docker.sock" && endpoint !== `unix://${homedir()}/.docker/run/docker.sock`) {
		throw new Error("Local Docker required");
	}
	const local = ["--host", endpoint];
	const check = () => run([...local, "container", "inspect", "--format", inspect, containerId]);
	const before = await check();
	const [id, running, started, user, network, privileged, mounts] = before.split(" ");
	if (id !== containerId || running !== "true" || !started || !/^[1-9]\d*(?::[1-9]\d*)?$/.test(user)
		|| network !== "none" || privileged !== "false" || mounts !== "0") throw new Error("Unsupported container");
	const raw = await run([...local, "exec", containerId, "ao", "remote-host", "snapshot", "--expect-host", hostId]);
	const data = JSON.parse(raw) as DockerSnapshot;
	if (data.hostId !== hostId || data.apiVersion !== 1 || !Array.isArray(data.projects) || !Array.isArray(data.sessions)
		|| before !== await check()) throw new Error("Unverified AO installation");
	return {
		hostId, apiVersion: 1,
		projects: data.projects.map(p => ({ id: field(p.id), name: field(p.name) })),
		sessions: data.sessions.map(s => ({ id: field(s.id), projectId: field(s.projectId) })),
	};
}

export function registerDockerSnapshot(ipc: IpcMain, shell: () => WebContents | null) {
	const target = dockerTarget(process.env);
	let busy = false;
	ipc.handle("local-docker:target", (event) =>
		event.sender === shell() && event.senderFrame === event.sender.mainFrame ? target : null);
	ipc.handle("local-docker:read", async (event, ...args) => {
		if (!target || busy || args.length || event.sender !== shell() || event.senderFrame !== event.sender.mainFrame
			|| process.env.DOCKER_HOST || process.env.DOCKER_CONTEXT || process.env.DOCKER_CONFIG) return null;
		busy = true;
		try {
			return await readDockerSnapshot(target);
		} catch {
			// Docker stderr and container output must never reach the renderer.
			return null;
		} finally {
			busy = false;
		}
	});
}
