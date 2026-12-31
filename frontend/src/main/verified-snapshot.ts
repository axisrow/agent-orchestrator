import { isQaShellId, type HostSnapshot } from "../shared/host-snapshot";

function field(value: unknown): string {
	if (typeof value !== "string" || !value.trim() || value.length > 512 || /[\p{Cc}\p{Cf}]/u.test(value)) {
		throw new Error("Invalid AO field");
	}
	return value;
}

export function verifiedSnapshot(raw: string, expected?: string): HostSnapshot {
	const data = JSON.parse(raw) as HostSnapshot;
	const hostId = field(data.hostId);
	if (!/^h_[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}$/.test(hostId)
		|| (expected && hostId !== expected) || data.apiVersion !== 1 || !Array.isArray(data.projects)
		|| !Array.isArray(data.sessions)) throw new Error("Unverified AO installation");
	// Each lookup by ID must identify a single row on this host.
	for (const rows of [data.projects, data.sessions]) {
		if (new Set(rows.map(row => row.id)).size !== rows.length) throw new Error("Ambiguous AO snapshot");
	}
	if (data.shells !== undefined && (!Array.isArray(data.shells) || data.shells.length > 1 ||
		data.shells.some(s => !isQaShellId(s?.id)) || data.sessions.some(s => data.shells?.some(shell => shell.id === s.id)))) {
		throw new Error("Unverified QA shell");
	}
	return {
		...(data.shells?.length ? { shells: data.shells.map(shell => ({ id: shell.id })) } : {}),
		hostId, apiVersion: 1,
		...(data.endpointAgent === "claude-code" && { endpointAgent: data.endpointAgent }),
		...(typeof data.taskProject === "string" && data.projects.some(p => p.id === data.taskProject) && { taskProject: field(data.taskProject) }),
		projects: data.projects.map(p => ({ id: field(p.id), name: field(p.name) })),
		sessions: data.sessions.map(s => {
			const session = { id: field(s.id), projectId: field(s.projectId) };
			if (s.manual === undefined) return session;
			const { worker, generation, start } = s.manual;
			if (worker !== session.id || typeof start !== "boolean" || typeof generation !== "string"
				|| !/^[a-zA-Z0-9_-]{1,128}$/.test(generation)) throw new Error("Unverified Claude Code worker");
			return { ...session, manual: { worker, generation, start } };
		}),
	};
}
