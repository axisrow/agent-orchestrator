import { refKey } from "./hosts";
import { resumeOrchestrator, spawnOrchestrator, type OrchestratorSpawnSource } from "./spawn-orchestrator";
import { sessionAgentExited, type WorkspaceSession } from "../types/workspace";

const inFlight = new Map<string, Promise<string>>();

/** Open one project's orchestrator on its owning daemon. Shared by the board
 * and sidebar so two rapid clicks cannot launch two copies. */
export function openRemoteOrchestrator(
	hostId: string,
	projectId: string,
	orchestrator?: WorkspaceSession,
	mode?: "tui",
	clean = false,
	source: OrchestratorSpawnSource = "sidebar",
	// Aborts the replacement spawn when set (#449): callers that surface the
	// wait to the user bound it so a daemon that never answers cannot hang them.
	signal?: AbortSignal,
): Promise<string> {
	const key = `${refKey({ host: hostId, id: projectId })}:${clean ? "clean" : "ensure"}`;
	const current = inFlight.get(key);
	// A signal caller needs its own bounded request: the cached one may come
	// from a caller without a signal (the restore dialog shares this clean
	// key), and awaiting it would outlive the caller's budget (#449).
	if (current && !signal) return current;
	if (!clean && orchestrator && !sessionAgentExited(orchestrator)) return Promise.resolve(orchestrator.id);
	const request = (async () => {
		if (!clean && orchestrator) {
			await resumeOrchestrator(orchestrator.id, hostId);
			return orchestrator.id;
		}
		return spawnOrchestrator(projectId, source, clean, mode, undefined, hostId, signal);
	})();
	if (!signal) {
		inFlight.set(key, request);
		void request.finally(() => {
			if (inFlight.get(key) === request) inFlight.delete(key);
		}).catch(() => undefined);
	}
	return request;
}
