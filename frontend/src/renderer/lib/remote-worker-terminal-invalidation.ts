import { remoteWorkerEnded, type RemoteSessionSummary } from "../../shared/host-snapshot";
import type { SshRead } from "../stores/ssh-read";

// A renderer-only fence for an ordinary worker terminal. The token must be
// created once for the exact attachment, and retired on selection/disconnect.
// Object identity (not a wall-clock timestamp or session name) fences both a
// replaced verified snapshot and a late callback from an older attachment.
export type RemoteWorkerTerminalBinding = Readonly<{
	kind: "worker";
	connection: SshRead;
	hostId: string;
	workerId: string;
}>;

// This is not a second catalog or daemon state. A newly verified SshRead has
// no invalidation marker; the marker only suppresses automatic reopen of the
// failed terminal and authority from its last snapshot.
export type TerminalInvalidatedConnection = SshRead & {
	invalidatedTerminalWorkerIds?: readonly string[];
};

export function terminalWorkerInvalidated(connection: TerminalInvalidatedConnection, workerId: string): boolean {
	return connection.invalidatedTerminalWorkerIds?.includes(workerId) ?? false;
}

function unknownWorker(session: RemoteSessionSummary): RemoteSessionSummary {
	// Transport evidence cannot prove the process exited or the session was
	// terminated. Retain the identity only; discard all lifecycle authority.
	return { id: session.id, projectId: session.projectId, statusReadiness: "unavailable", activity: { state: "unknown" } };
}

// Raw verified observations are not changed by terminal transport evidence.
// Every renderer consumer of worker status or authority must use this selector
// rather than deriving either from the raw session row. The ID is resolved
// against the selected connection, so foreign/cloned rows are never trusted.
export function effectiveRemoteWorker(connection: TerminalInvalidatedConnection, workerId: string): RemoteSessionSummary | undefined {
	const verified = connection.snapshot.sessions.find(session => session.id === workerId);
	if (!verified) return undefined;
	return terminalWorkerInvalidated(connection, workerId) ? unknownWorker(verified) : verified;
}

// Return undefined for stale, foreign, ended or duplicate evidence. Callers
// publish both the selected connection and host's connection atomically only
// if their old connection still matches. Retire the attachment token on a
// successful invalidation; a subsequent rerender is not a new attachment.
// This helper never dials, restarts or changes the verified snapshot/timestamp.
export function invalidateWorkerTerminal(
	active: RemoteWorkerTerminalBinding | undefined,
	evidence: RemoteWorkerTerminalBinding,
	current: TerminalInvalidatedConnection | undefined,
): TerminalInvalidatedConnection | undefined {
	if (active !== evidence || evidence.kind !== "worker" || current !== evidence.connection ||
		!current || current.snapshot.hostId !== evidence.hostId || terminalWorkerInvalidated(current, evidence.workerId)) return undefined;
	const selected = current.snapshot.sessions.find(session => session.id === evidence.workerId);
	if (!selected || remoteWorkerEnded(selected)) return undefined;
	return {
		...current,
		invalidatedTerminalWorkerIds: [...(current.invalidatedTerminalWorkerIds ?? []), evidence.workerId],
	};
}
