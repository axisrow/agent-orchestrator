import type { EndpointReply, HostSnapshot, SshTarget, SshTask } from "../../shared/host-snapshot";

// Keep an ambiguous request across dialog closes, route remounts and reconnects.
// Only a matching live worker in the authoritative snapshot completes the intent.
const requests = new Map<string, string>();
let pending = false;

export async function createSshTask(
	connection: { target: SshTarget; snapshot: HostSnapshot },
	hostId: string,
	projectId: string,
	bridge: {
		selected: (refreshed?: HostSnapshot) => boolean;
		profile: () => Promise<EndpointReply | null>;
		task: SshTask;
		refresh: (target: SshTarget) => Promise<HostSnapshot | null | undefined>;
	},
): Promise<{ sessionId: string } | { code: string }> {
	const failed = { code: "REMOTE_TASK_UNCONFIRMED" };
	const { target, snapshot } = connection;
	if (pending || !bridge.selected() || !projectId || snapshot.hostId !== hostId ||
		snapshot.taskProject !== projectId || !snapshot.projects.some(p => p.id === projectId) ||
		snapshot.endpointAgent !== "claude-code") return failed;
	pending = true;
	try {
		const status = await bridge.profile();
		if (!bridge.selected() || !status || !("endpoint" in status)) return failed;
		const profile = status.endpoint;
		// The daemon alone resolves the keychain or host environment at launch.
		if (!profile.configured || !(profile.credentialMode === "hostEnv" ||
			((profile.credentialMode === "session" || profile.credentialMode === "keychain") && profile.credentialHeld === true))) {
			return { code: "AGENT_ENDPOINT_CREDENTIAL_MISSING" };
		}
		const key = JSON.stringify([hostId, projectId]);
		const id = requests.get(key) ?? crypto.randomUUID();
		requests.set(key, id);
		const reply = await bridge.task(target, hostId, projectId, id);
		if (!bridge.selected() || !reply) return failed;
		if ("code" in reply) return reply;
		const refreshed = await bridge.refresh(target);
		if (!refreshed || !bridge.selected(refreshed) || refreshed.hostId !== hostId || refreshed.taskProject !== projectId ||
			refreshed.endpointAgent !== "claude-code" || !refreshed.sessions.some(s => s.id === reply.sessionId && s.projectId === projectId &&
				s.manual?.worker === reply.sessionId && s.manual.start === false)) return failed;
		requests.delete(key);
		return reply;
	} catch {
		return failed;
	} finally {
		pending = false;
	}
}
