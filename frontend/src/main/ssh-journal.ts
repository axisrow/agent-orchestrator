import { createHmac, randomBytes } from "node:crypto";
import type { SshTarget } from "../shared/host-snapshot";

type Stage = "agent-env" | "ssh-keygen" | "ssh" | "verify-snapshot";
type Event = {
	stage: Stage;
	durationMs: number;
	result: "ok" | "failed";
	phase?: "agent" | "known_hosts" | "dns" | "tcp" | "banner" | "host-key" | "auth" | "snapshot" | "unknown";
	code?: string;
	exitCode?: number;
};

type Attempt = {
	id: number;
	targetId: string;
	route: "direct";
	startedAt: string;
	finishedAt: string;
	events: Event[];
	failingSince?: string;
	recoveredAt?: string;
};

// OpenSSH multiplexes connection and command failures on one stderr. Match
// only bounded diagnostics for this target. Never return any subprocess text.
function failure(stage: Stage, target: SshTarget, error: unknown): Pick<Event, "phase" | "code" | "exitCode"> {
	if (stage === "agent-env") return { phase: "agent", code: "socket-unset" };
	if (stage === "verify-snapshot") return { phase: "snapshot", code: "unverified" };
	const { code, stderr } = (error ?? {}) as { code?: unknown; stderr?: unknown };
	const exitCode = typeof code === "number" && Number.isInteger(code) && code > 0 && code <= 255 ? code : undefined;
	if (stage === "ssh-keygen") {
		return { phase: "known_hosts", code: exitCode === 1 && typeof stderr === "string" && stderr.length <= 4096 && !stderr.trim()
			? "no-match" : "lookup-failed", exitCode };
	}
	if (exitCode && exitCode !== 255) return { phase: "snapshot", code: "command-exit", exitCode };
	if (exitCode === 255 && typeof stderr === "string" && stderr.length <= 4096) {
		const { host, user, port } = target;
		const connect = `ssh: connect to host ${host} port ${port}: `;
		for (const line of stderr.split(/\r?\n/)) {
			if (line === connect + "Operation timed out" || line === connect + "Connection timed out")
				return { phase: "tcp", code: "timeout", exitCode };
			if (line === connect + "Connection refused") return { phase: "tcp", code: "refused", exitCode };
			if (line === connect + "No route to host" || line === connect + "Network is unreachable")
				return { phase: "tcp", code: "unreachable", exitCode };
			if (["nodename nor servname provided, or not known", "Name or service not known", "Temporary failure in name resolution"]
				.some(reason => line === `ssh: Could not resolve hostname ${host}: ${reason}`))
				return { phase: "dns", code: "resolution-failed", exitCode };
			if (line === "Connection timed out during banner exchange") return { phase: "banner", code: "timeout", exitCode };
			if (line === "Host key verification failed.") return { phase: "host-key", code: "verification-failed", exitCode };
			if (line === `${user}@${host}: Permission denied (publickey).`) return { phase: "auth", code: "publickey-denied", exitCode };
		}
	}
	return { phase: "unknown", code: "unclassified", exitCode };
}

export function createSshJournal() {
	const salt = randomBytes(32);
	const history: Attempt[] = [];
	let next = 0;
	function begin(key: string, target: SshTarget, initial: "agent-env" | "ssh") {
		const targetId = createHmac("sha256", salt).update(key).digest("hex").slice(0, 24);
		const startedAt = new Date().toISOString();
		const events: Event[] = [];
		let stage: Stage = initial;
		let start = performance.now();
		function record(result: Event["result"], error?: unknown) {
			const now = performance.now();
			events.push({ stage, durationMs: Math.round(now - start), result,
				...(result === "failed" && failure(stage, target, error)) });
			start = now;
		}
		return {
			advance(to: Stage) { record("ok"); stage = to; },
			finish(result: Event["result"], error?: unknown) {
				record(result, error);
				const finishedAt = new Date().toISOString();
				const previous = [...history].reverse().find(item => item.targetId === targetId);
				const failingSince = previous?.recoveredAt ? undefined : previous?.failingSince;
				const attempt: Attempt = { id: ++next, targetId, route: "direct", startedAt, finishedAt, events };
				if (result === "failed") attempt.failingSince = failingSince ?? finishedAt;
				else if (failingSince) Object.assign(attempt, { failingSince, recoveredAt: finishedAt });
				history.push(attempt);
				if (history.length > 64) history.shift();
			},
		};
	}
	return { begin, report: () => JSON.stringify(history) };
}

export type SshTrace = ReturnType<ReturnType<typeof createSshJournal>["begin"]>;
