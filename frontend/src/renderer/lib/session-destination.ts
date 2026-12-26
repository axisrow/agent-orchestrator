import type { WorkspaceSummary } from "../types/workspace";

// A saved project is a hint only. Follow a move if there is exactly one
// current owner, but do not guess between colliding local and cloud IDs.
export function sessionDestination(workspaces: WorkspaceSummary[], sessionId: string, projectId: string) {
	if (!sessionId.trim()) return undefined;
	const matches = workspaces.filter((workspace) => workspace.sessions.some((session) => session.id === sessionId));
	const owner = matches.length === 1 ? matches[0] : matches.find((workspace) => workspace.id === projectId);
	return owner?.id.trim() ? owner.id : undefined;
}
