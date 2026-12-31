import { ListTree } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";
import type { RemoteHost } from "../hooks/useRemoteHosts";
import type { DaemonStatus } from "../lib/daemon-status";
import { CLOUD_PROJECT_KIND, sessionIsActive, workerSessions, type WorkspaceSummary } from "../types/workspace";
import { Button } from "./ui/button";
import { Dialog, DialogContent, DialogTitle, DialogTrigger } from "./ui/dialog";

type Props = {
	workspaces: WorkspaceSummary[];
	remoteWorkspaces: WorkspaceSummary[];
	hosts: RemoteHost[];
	failedHostIds: string[];
	daemonState?: DaemonStatus["state"];
	localError: boolean;
};

export function WorkerGroups(props: Props) {
	const { t } = useTranslation();
	return (
		<Dialog>
			<DialogTrigger asChild>
				<button type="button" className="rounded-md p-1 hover:bg-interactive-hover" title={t("inspector.workers")} aria-label={t("inspector.workers")}>
					<ListTree className="size-4" aria-hidden="true" />
				</button>
			</DialogTrigger>
			<DialogContent aria-describedby={undefined} className="flex max-h-[80vh] flex-col">
				<DialogTitle>{t("inspector.workers")}</DialogTitle>
				<WorkerList {...props} />
			</DialogContent>
		</Dialog>
	);
}

function WorkerList({ workspaces, remoteWorkspaces, hosts, failedHostIds, daemonState, localError }: Props) {
	const { t } = useTranslation();
	const [byHost, setByHost] = useState(false);
	const localStatus = daemonState === "ready" ? t("cloud.lifecycle.connected")
		: daemonState === "stopped" ? t("overview.offline") : t("activity.unknown");
	const sources = new Map<string | undefined, { label: string; status: string; stale: boolean }>();
	sources.set(undefined, { label: t("remote.thisComputer"), status: localStatus, stale: localError || daemonState !== "ready" });
	for (const host of hosts) {
		sources.set(host.hostId, {
			label: host.label && host.label !== host.hostId ? `${host.label} (${host.hostId})` : host.hostId,
			status: host.status === "connected" ? t("cloud.lifecycle.connected")
				: host.status === "connecting" ? t("cloud.lifecycle.connecting") : t("overview.offline"),
			stale: host.status !== "connected" || failedHostIds.includes(host.hostId),
		});
	}

	const groups = new Map<string, { heading: string; rows: Map<string, React.ReactNode> }>();
	for (const project of [...workspaces.filter((p) => !p.hostId), ...remoteWorkspaces.filter((p) => p.hostId)]) {
		const host = sources.get(project.hostId);
		if (!host || project.kind === CLOUD_PROJECT_KIND) continue;
		// Project IDs are daemon-local. Workspace summaries carry no verified cross-host repository identity.
		const key = JSON.stringify(byHost ? [project.hostId] : [project.hostId, project.id]);
		const name = project.name.trim();
		const label = name && name !== project.id ? `${name} (${project.id})` : project.id;
		for (const session of workerSessions(project.sessions)) {
			if (!sessionIsActive(session) || session.hostId !== project.hostId || session.workspaceId !== project.id) continue;
			const id = JSON.stringify([project.hostId, project.id, session.id]);
			const group = groups.get(key) ?? { heading: byHost ? host.label : label, rows: new Map<string, React.ReactNode>() };
			group.rows.set(id, (
				<li key={id} className="border-t border-border py-2 text-sm">
					<div>{session.title || session.id} · {t(`status.${session.status}`)}</div>
					<div className="text-xs text-muted-foreground">
						{byHost ? label : host.label} · {host.status}{host.stale && <span className="text-warning"> · {t("settings.harness.health.stale")}</span>}
					</div>
				</li>
			));
			groups.set(key, group);
		}
	}

	return (
		<>
			<div className="flex gap-2">
				<Button size="sm" variant={!byHost ? "primary" : "outline"} aria-pressed={!byHost} onClick={() => setByHost(false)}>{t("workers.byProject")}</Button>
				<Button size="sm" variant={byHost ? "primary" : "outline"} aria-pressed={byHost} onClick={() => setByHost(true)}>{t("workers.byHost")}</Button>
			</div>
			<div className="min-h-0 space-y-3 overflow-y-auto break-words">
				{Array.from(sources, ([id, host]) => host.stale && (
					<p className="text-xs text-warning" key={JSON.stringify([id])}>
						{host.label} · {host.status}{(id ? failedHostIds.includes(id) : localError) && <> · {t("settings.harness.health.stale")}</>}
					</p>
				))}
				{groups.size === 0 && <p className="text-sm text-muted-foreground">{t("overview.projectEmpty")}</p>}
				{Array.from(groups, ([key, group]) => (
					<section key={key}>
						<h3 className="pb-1 font-medium">{group.heading}</h3>
						<ul>{Array.from(group.rows.values())}</ul>
					</section>
				))}
			</div>
		</>
	);
}
