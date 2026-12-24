import { useNavigate } from "@tanstack/react-router";
import { useCallback } from "react";
import { LOCAL_HOST, type HostId } from "./hosts";
import { newestActiveOrchestrator, newestOrchestrator, sessionIsActive, sortedWorkerSessions, type WorkspaceSession } from "../types/workspace";
import { useUiStore } from "../stores/ui-store";

export type SessionNavigateTarget =
	| { to: "/projects/$projectId/sessions/$sessionId"; params: { projectId: string; sessionId: string } }
	| { to: "/host/$hostId/project/$projectId/session/$sessionId"; params: { hostId: string; projectId: string; sessionId: string } };

export function projectNavigateTarget(projectId: string, host: HostId = LOCAL_HOST) {
	return host === LOCAL_HOST
		? { to: "/projects/$projectId" as const, params: { projectId } }
		: { to: "/host/$hostId/project/$projectId" as const, params: { hostId: host, projectId } };
}

/** Id of the session a project click lands on now that the kanban board is
 * gone (#163): the project's live orchestrator — the same session its sidebar
 * icon opens (#260) — or, when the newest orchestrator is terminated, that
 * orchestrator's own view (it carries Restore, so it is not a dead end —
 * the title click must reach the orchestrator, not an unrelated worker;
 * #260 reopen) — or, with no orchestrator session at all, the top of the
 * worker order (most recently messaged first). */
export function projectLandingSessionId(sessions: WorkspaceSession[]): string | undefined {
	return newestActiveOrchestrator(sessions)?.id ?? newestOrchestrator(sessions)?.id ?? sortedWorkerSessions(sessions.filter(sessionIsActive))[0]?.id;
}

// A session is addressed through its project. There is no route for a session
// without one: an empty segment builds an address nothing matches (fork #406).
export function sessionNavigateTarget(projectId: string, sessionId: string, host: HostId = LOCAL_HOST): SessionNavigateTarget {
	if (host !== LOCAL_HOST) {
		return { to: "/host/$hostId/project/$projectId/session/$sessionId", params: { hostId: host, projectId, sessionId } };
	}
	return {
		to: "/projects/$projectId/sessions/$sessionId",
		params: { projectId, sessionId },
	};
}

export function useNavigateToSession(): (projectId: string | undefined, sessionId: string, host?: HostId) => void {
	const navigate = useNavigate();
	return useCallback(
		(projectId: string | undefined, sessionId: string, host: HostId = LOCAL_HOST) => {
			if (!sessionId) return;
			// Every caller passes through here (bell, tray, artifacts), so the
			// message lives in the hook: no project, no page to open (fork #406).
			if (!projectId) {
				useUiStore.getState().showGlobalToast(`Session ${sessionId} has no project and cannot be opened here`, undefined, {
					tone: "error",
					placement: "top-center",
					dismissible: true,
					dedupeKey: `session:no-project:${sessionId}`,
				});
				return;
			}
			void navigate(sessionNavigateTarget(projectId, sessionId, host));
		},
		[navigate],
	);
}

export function useNavigateToTerminals(): () => void {
	const navigate = useNavigate();
	return useCallback(() => {
		void navigate({ to: "/terminals" });
	}, [navigate]);
}
