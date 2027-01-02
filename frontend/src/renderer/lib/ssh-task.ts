import { hasRemoteWorkerAuthority, remoteWorkerEnded, type EndpointReply, type HostSnapshot, type SshTarget, type SshTask } from "../../shared/host-snapshot";
import type { SshRead } from "../stores/ssh-read";
import { effectiveRemoteWorker } from "./remote-worker-terminal-invalidation";

// A route can change away and back to the same tuple while an ACK is pending.
// The committed route owns a fresh identity, not merely its current label.
export function createTaskRouteEpoch() {
	let current: object | undefined;
	return {
		enter() { return current = {}; },
		retire(epoch: object) { if (current === epoch) current = undefined; },
		capture() { return current; },
		isCurrent(epoch: object) { return current === epoch; },
	};
}

// A lost ACK is not permission to create another worker. Retain the request
// across route remounts/reconnects in this renderer until explicit acceptance.
// The daemon still owns persistent idempotency; nothing is written to storage.
const requests = new Map<string, string>();
const pending = new Set<string>();

export async function createSshTask(
	connection: SshRead,
	hostId: string,
	projectId: string,
	bridge: {
		selected: (refreshed?: HostSnapshot) => SshRead | undefined;
		profile: () => Promise<(EndpointReply & { hostId: string }) | null>;
		task: SshTask;
		refresh: (target: SshTarget, hostId: string) => Promise<HostSnapshot | null | undefined>;
		accept: (sessionId: string, snapshot: HostSnapshot) => boolean;
	},
): Promise<{ sessionId: string } | { code: string }> {
	const failed = { code: "REMOTE_TASK_UNCONFIRMED" };
	const { target, snapshot } = connection;
	const key = JSON.stringify([hostId, projectId]);
	if (pending.has(key) || bridge.selected() !== connection || !projectId || snapshot.hostId !== hostId ||
		snapshot.taskProject !== projectId || !snapshot.projects.some(p => p.id === projectId) ||
		snapshot.endpointAgent !== "claude-code") return failed;
	pending.add(key);
	try {
		const status = await bridge.profile();
		if (bridge.selected() !== connection || !status || status.hostId !== hostId || !("endpoint" in status)) return failed;
		const profile = status.endpoint;
		// The host alone resolves credentials. No key or override crosses SSH.
		if (!profile.configured || !(profile.credentialMode === "hostEnv" ||
			((profile.credentialMode === "session" || profile.credentialMode === "keychain") && profile.credentialHeld === true))) {
			return { code: "AGENT_ENDPOINT_CREDENTIAL_MISSING" };
		}
		const id = requests.get(key) ?? crypto.randomUUID();
		requests.set(key, id);
		const reply = await bridge.task(target, hostId, projectId, id);
		if (bridge.selected() !== connection || !reply) return failed;
		if ("code" in reply) return reply;
		const refreshed = await bridge.refresh(target, hostId);
		if (!refreshed || refreshed.hostId !== hostId || refreshed.taskProject !== projectId ||
			refreshed.endpointAgent !== "claude-code") return failed;
		const verified = bridge.selected(refreshed);
		if (!verified || verified.snapshot !== refreshed) return failed;
		const worker = effectiveRemoteWorker(verified, reply.sessionId);
		if (!worker || worker.projectId !== projectId || worker.manual?.worker !== reply.sessionId ||
			worker.manual.start !== false || !hasRemoteWorkerAuthority(worker) || remoteWorkerEnded(worker)) return failed;
		// Accept synchronously while the exact route and current snapshot still
		// agree. A stale ACK keeps its ID for a later explicit retry.
		if (!bridge.accept(reply.sessionId, refreshed)) return failed;
		requests.delete(key);
		return reply;
	} catch { return failed; }
	finally { pending.delete(key); }
}
