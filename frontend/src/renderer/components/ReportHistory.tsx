import { useQuery } from "@tanstack/react-query";
import { FileText } from "lucide-react";
import { useTranslation } from "react-i18next";
import { fetchProjectReports, projectReportsQueryKey, type ProjectReport } from "../hooks/useProjectReports";
import type { MessageKey } from "../i18n";
import type { WorkspaceSummary } from "../types/workspace";
import { Button } from "./ui/button";
import { Dialog, DialogContent, DialogDescription, DialogTitle, DialogTrigger } from "./ui/dialog";

function status(report: ProjectReport): MessageKey {
	switch (report.deliveryState) {
		case "acknowledged": return "reportHistory.accepted";
		case "stale": return "reportHistory.stale";
		case "claimed": return "reportHistory.claimed";
		case "pending": return report.lastError === "project has no active orchestrator" ? "reportHistory.absent" : "reportHistory.pending";
		default: return "reportHistory.unknown";
	}
}

// Mounted only while the dialog is open. The project mailbox outlives its workers.
function ReportList({ id, hostId }: WorkspaceSummary) {
	const { t } = useTranslation();
	const query = useQuery({
		queryKey: projectReportsQueryKey(id, hostId),
		queryFn: () => fetchProjectReports(id, hostId),
		refetchInterval: 15_000,
		retry: 1,
	});
	if (query.isError) return <p role="alert">{t("reportHistory.error")}</p>;
	if (query.isPending) return <p>{t("common.loading")}</p>;
	if (!query.data.length) return <p>{t("reportHistory.empty")}</p>;
	return (
		<div className="max-h-[60vh] overflow-y-auto text-sm [overflow-wrap:anywhere]">
			{[...query.data].reverse().map((report) => (
				<details className="border-t py-2" key={report.id}>
					<summary className="cursor-pointer">
						{report.sessionId} → {report.recipientSessionId || "—"} · {t(status(report))} · {t("reportHistory.attempts")} {report.deliveryState ? report.deliveryAttempts ?? 0 : "—"}
						<span className="block text-xs text-muted-foreground">{new Date(report.createdAt).toLocaleString()} · {report.id}</span>
						{report.lastError && <span className="block text-xs">{report.lastError}</span>}
					</summary>
					<div className="mt-2 whitespace-pre-wrap">{report.note || report.message}</div>
					{report.outputs?.map((output, i) => <div key={i}>{output.label || output.kind} · {output.reference}</div>)}
				</details>
			))}
		</div>
	);
}

export function ReportHistory({ project }: { project: WorkspaceSummary }) {
	const { t } = useTranslation();
	return (
		<Dialog>
			<DialogTrigger asChild>
				<Button className="relative z-[1]" variant="ghost" size="icon-sm" aria-label={t("reportHistory.title")} title={t("reportHistory.title")}>
					<FileText aria-hidden="true" className="size-icon-sm" />
				</Button>
			</DialogTrigger>
			<DialogContent>
				<DialogTitle>{t("reportHistory.title")}</DialogTitle>
				<DialogDescription>{t("overview.orchestrator")} · {project.name}</DialogDescription>
				<ReportList {...project} />
			</DialogContent>
		</Dialog>
	);
}
