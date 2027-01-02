import { Monitor, Server } from "lucide-react";
import { useTranslation } from "react-i18next";
import type { ProcessInventory } from "../hooks/useProcessInventoryQuery";
import { formatCPU, useSystemMemory } from "../hooks/useSessionMemory";
import { formatBytes } from "../lib/format-bytes";
import { useShellMaybe } from "../lib/shell-context";
import { useUiStore } from "../stores/ui-store";
import { RemoteHostDialogContent } from "./RemoteHostDialogContent";
import { Dialog, DialogTrigger } from "./ui/dialog";
import { Button } from "./ui/button";

export function OverviewHosts({ inventory }: { inventory?: ProcessInventory | null }) {
	const { t } = useTranslation();
	const shell = useShellMaybe();
	const developerMode = useUiStore((state) => state.developerMode);
	const openSettings = useUiStore((state) => state.openGlobalSettings);
	const memory = useSystemMemory();
	const ready = shell?.daemonStatus.state === "ready";
	const snapshot = ready && !inventory?.disabled ? inventory : null;
	const host = snapshot?.host;
	const cpu = ready && memory.isEnabled && !memory.isError ? memory.data : undefined;
	const unknown = t("activity.unknown");

	// The inventory counts process trees, including orphans and orchestrators.
	// Only distinct owned worker sessions are evidence of detected workers.
	const trees = snapshot?.trees;
	const workers = Array.isArray(trees) && trees.every((tree) =>
		tree?.state && (tree.state !== "owned" || (tree.kind && tree.sessionId)))
		? new Set(trees.filter((tree) => tree.state === "owned" && tree.kind === "worker").map((tree) => tree.sessionId)).size
		: unknown;
	const cpuUsage = cpu?.cpuMeasured === true && Number.isFinite(cpu.cpuPercent) && cpu.cpuPercent >= 0 && cpu.cpuPercent <= 100
		? formatCPU(cpu.cpuPercent)
		: unknown;
	const ramUsage = host && Number.isFinite(host.totalBytes) && host.totalBytes > 0 &&
		Number.isFinite(host.usedBytes) && host.usedBytes >= 0 && host.usedBytes <= host.totalBytes
		? `${formatBytes(host.usedBytes)} / ${formatBytes(host.totalBytes)}`
		: unknown;
	const metrics = [
		[t("overview.detectedWorkers"), workers],
		[t("shell.memoryColumnCpu"), cpuUsage],
		[t("statusBar.ramLabel"), ramUsage],
		// No host-level capacity contract. Never infer slots from cores or projects.
		[t("overview.slots"), unknown],
	];

	return (
		<section className="@container mx-auto max-w-4xl space-y-3 p-5" aria-label={t("overview.hosts")}>
			<div className="flex flex-wrap items-center justify-between gap-2">
				<h2 className="text-base font-semibold">{t("overview.hosts")}</h2>
				{developerMode ? (
					<Button size="sm" variant="outline" onClick={() => openSettings("remoteHosts")}>
						{t("overview.connectHost")}
					</Button>
				) : (
					<Dialog>
						<DialogTrigger asChild>
							<Button size="sm" variant="outline">{t("overview.connectHost")}</Button>
						</DialogTrigger>
						<RemoteHostDialogContent />
					</Dialog>
				)}
			</div>
			<div className="rounded-xl border border-border bg-card">
				<div className="flex items-center gap-2 border-b border-border px-4 py-3">
					<Monitor className="size-4" aria-hidden="true" />
					<h3 className="font-medium">{t("remote.thisComputer")}</h3>
					<span className="ml-auto text-sm text-muted-foreground">
						{ready ? t("cloud.lifecycle.connected") : shell?.daemonStatus.state === "stopped" ? t("overview.offline") : unknown}
					</span>
				</div>
				<dl className="grid grid-cols-2 gap-4 p-4 @lg:grid-cols-4">
					{metrics.map(([label, value]) => (
						<div key={label}>
							<dt className="text-xs text-muted-foreground">{label}</dt>
							<dd className="mt-1 text-sm font-medium tabular-nums">{value}</dd>
						</div>
					))}
				</dl>
			</div>
			{shell?.remoteHosts?.map((host) => (
				<div key={host.hostId} className="flex items-center gap-2 rounded-xl border border-border px-4 py-3">
					<Server className="size-4 shrink-0" aria-hidden="true" />
					<h3 className="truncate font-medium">{host.label}</h3>
					<span className="ml-auto text-sm text-muted-foreground">
						{host.status === "connected" ? t("cloud.lifecycle.connected") : host.status === "connecting" ? t("cloud.lifecycle.connecting") : t("overview.offline")}
					</span>
				</div>
			))}
		</section>
	);
}
