import { useEffect, useRef } from "react";
import { useWorkspaceTraySessions } from "../hooks/useWorkspaceQuery";
import { reportNavigationFailure } from "../lib/navigation-failure";
import { appI18n } from "../i18n";
import { useUiStore } from "../stores/ui-store";
import { aoBridge } from "../lib/bridge";
import { useNavigateToSession } from "../lib/navigate-to-session";

export function TrayRuntime() {
	const { data: sessions = [], resolveProject } = useWorkspaceTraySessions();
	const navigateToSession = useNavigateToSession();

	const lastPushed = useRef<string | null>(null);
	const serialized = JSON.stringify(sessions);
	useEffect(() => {
		if (lastPushed.current === serialized) return;
		lastPushed.current = serialized;
		aoBridge.tray.setAttentionState({ sessions });
	}, [serialized, sessions]);

	useEffect(() => {
		return aoBridge.tray.onOpenSession((target) => {
			// A native menu may outlive the snapshot that built it.
			const projectId = resolveProject(target);
			if (!projectId) {
				reportNavigationFailure({ source: "tray", route: "session", reason: target.projectId ? "stale-reference" : "missing-project" });
				useUiStore.getState().showGlobalToast(appI18n.t("session.unavailable"), undefined, { tone: "error", dedupeKey: "tray:unavailable" });
				return;
			}
			navigateToSession(projectId, target.sessionId);
		});
	}, [navigateToSession, resolveProject]);

	return null;
}
