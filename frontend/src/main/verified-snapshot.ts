import { isQaShellId, isShellInputGeneration, hasRemoteWorkerAuthority, remoteWorkerEnded, remoteActivityStates, remoteSessionStatuses, remoteReadinessStates, remoteProvisionStates, type RemoteSessionState, type HostSnapshot } from "../shared/host-snapshot";

function field(value: unknown): string {
	if (typeof value !== "string" || !value.trim() || value.length > 512 || /[\p{Cc}\p{Cf}]/u.test(value)) {
		throw new Error("Invalid AO field");
	}
	return value;
}

function known<T extends string>(value: unknown, allowed: readonly T[]): T | undefined {
	return typeof value === "string" && allowed.includes(value as T) ? value as T : undefined;
}

// The Go snapshot emits canonical UTC RFC3339 timestamps. Refuse invalid
// calendar values, zero-time sentinels, or non-timestamp remote payloads.
function timestamp(value: unknown): string | undefined {
	if (typeof value !== "string" || !/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d{1,9})?Z$/.test(value) || Number(value.slice(0,4)) < 2) return undefined;
	const date = new Date(value);
	return Number.isFinite(date.getTime()) && date.toISOString().slice(0,19) === value.slice(0,19) ? value : undefined;
}

function readState(value: RemoteSessionState): RemoteSessionState {
	const statusReadiness = known(value.statusReadiness, remoteReadinessStates);
	const status = known(value.status, remoteSessionStatuses);
	const provisionState = known(value.provisionState, remoteProvisionStates);
	const isTerminated = typeof value.isTerminated === "boolean" ? value.isTerminated : undefined;
	const lastEventAt = timestamp(value.lastEventAt);
	const state = known(value.activity?.state, remoteActivityStates);
	const lastActivityAt = timestamp(value.activity?.lastActivityAt);
	const turnStalled = typeof value.activity?.turnStalled === "boolean" ? value.activity.turnStalled : undefined;
	const activity = {
		...(state !== undefined && { state }),
		...(lastActivityAt !== undefined && { lastActivityAt }),
		...(turnStalled !== undefined && { turnStalled }),
	};
	return {
		...(statusReadiness !== undefined && { statusReadiness }),
		...(status !== undefined && { status }),
		...(provisionState !== undefined && { provisionState }),
		...(isTerminated !== undefined && { isTerminated }),
		...(Object.keys(activity).length > 0 && { activity }),
		...(lastEventAt !== undefined && { lastEventAt }),
	};
}

export function verifiedSnapshot(raw: string, expected?: string): HostSnapshot {
	const data = JSON.parse(raw) as HostSnapshot;
	const hostId = field(data.hostId);
	if (!/^h_[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}$/.test(hostId)
		|| (expected && hostId !== expected) || data.apiVersion !== 1 || !Array.isArray(data.projects)
		|| !Array.isArray(data.sessions)) throw new Error("Unverified AO installation");
	if (new Set(data.projects.map(p => p.id)).size !== data.projects.length || new Set(data.sessions.map(s => s.id)).size !== data.sessions.length) throw new Error("Unverified duplicate AO identity");
	if (data.shells !== undefined && (!Array.isArray(data.shells) || data.shells.length > 1 ||
		data.shells.some(s => !isQaShellId(s?.id)) || data.sessions.some(s => data.shells?.some(shell => shell.id === s.id)))) {
		throw new Error("Unverified QA shell");
	}
	return {
		...(data.shells?.length ? { shells: data.shells.map(shell => ({ id: shell.id, ...(isShellInputGeneration(shell.inputGeneration) && { inputGeneration: shell.inputGeneration }) })) } : {}),
		hostId, apiVersion: 1,
		...((data.osFamily === "unix" || data.osFamily === "windows") && { osFamily: data.osFamily }),
		...(data.endpointAgent === "claude-code" && { endpointAgent: data.endpointAgent }),
		...(typeof data.taskProject === "string" && data.projects.some(p => p.id === data.taskProject) && { taskProject: field(data.taskProject) }),
		projects: data.projects.map(p => ({ id: field(p.id), name: field(p.name) })),
		sessions: data.sessions.map(s => {
			const session = { id: field(s.id), projectId: field(s.projectId), ...readState(s) };
			if (s.interactive !== undefined) {
				const { session: worker, generation, grantId, expiresAt } = s.interactive;
				if (s.manual !== undefined || worker !== session.id || typeof generation !== "string" || !/^[a-zA-Z0-9_-]{1,128}$/.test(generation) || typeof grantId !== "string" || !/^[a-zA-Z0-9_-]{1,128}$/.test(grantId) || typeof expiresAt !== "string" || !Number.isFinite(Date.parse(expiresAt))) throw new Error("Unverified interactive worker");
				if (!hasRemoteWorkerAuthority(session) || remoteWorkerEnded(session)) return session;
				return { ...session, interactive: { session: worker, generation, grantId, expiresAt } };
			}
			if (s.manual === undefined) return session;
			const { worker, generation, start } = s.manual;
			if (worker !== session.id || typeof start !== "boolean" || typeof generation !== "string"
				|| !/^[a-zA-Z0-9_-]{1,128}$/.test(generation)) throw new Error("Unverified Claude Code worker");
			if (!hasRemoteWorkerAuthority(session) || start !== (session.activity?.state === "exited")) return session;
			return { ...session, manual: { worker, generation, start } };
		}),
	};
}
