import type { WorkspaceSession, WorkspaceSummary } from "../../src/renderer/types/workspace";

const projects = [
	"Maps",
	"Analytics",
	"Delivery",
	"Catalog",
	"Builds",
	"Alerts",
	"Design",
	"Events",
	"Cloud",
	"Data",
];

const tasks = [
	"Address search|Route imports|Map layers|Location permissions|Zoom controls|Offline tiles|Coordinate cache|Region filters|Track exports|Marker styles",
	"Weekly report|Export format|Sales funnel|Date filters|Metric accuracy|Audience segments|Revenue chart|Anomaly detection|Pivot table|Report speed",
	"Delivery windows|Order confirmation|Courier capacity|Event log|Warehouse lookup|Shipping rates|Packing slips|Route tests|Service areas|Return window",
	"Product cards|Catalog fields|Related products|Price sorting|Cover images|Stock levels|Search suggestions|Discount labels|Pagination|Product photos",
	"Build queue|Platform selection|Test duration|Container image|Report publishing|Package build|Lint checks|Build archive|Version checks|Dependency cache",
	"Service health|Alert channel|Delivery latency|Quiet hours|Error grouping|Event history|On-call routing|Incident summary|Notification retries|Error threshold",
	"Color palette|Button contrast|Form fields|Icon set|Mobile menu|Dark mode|Search bar|Keyboard navigation|Tooltips|Font checks",
	"Event buffer|Message schema|Retry policy|Queue reset|Delivery order|Synchronization|Batch import|Webhook tests|Duplicate handling|Subscriptions",
	"File uploads|Storage limits|Compression|Response time|Region selection|Folder access|Project quotas|Disk snapshots|File migration|Backups",
	"Order index|Retention rules|New columns|Version comparison|CSV validation|Table migration|Deduplication|Total reconciliation|Change history|Data dictionary",
];

export function snapshot(step: number): WorkspaceSummary[] {
	const now = new Date().toISOString();
	return projects.map((name, project) => {
		const id = `project-${project + 1}`;
		const sessions = tasks[project].split("|").map((title, index): WorkspaceSession => {
			const n = project * 10 + index;
			// Shift the pattern across projects while keeping the same final totals.
			const slot = (index + 3 * project) % 10;
			const settled = project < step;
			const waiting = settled && (slot === 1 || (project === 0 && slot === 3) || (project === 1 && slot === 5));
			const idle = settled && (slot === 4 || (slot === 6 && project < 8));
			const exited = settled && slot === 8 && project < 8;
			const activity = waiting
				? n % 3 === 0
					? "waiting_input"
					: "blocked"
				: idle
					? "idle"
					: exited
						? "exited"
						: "active";
			const reviewing = slot === 1 && !settled;
			const review = slot === 3 ? "changes_requested" : slot === 5 ? "review_required" : "approved";
			const draft = slot === 7;
			const failing = slot === 2;
			const number = 400 + n;
			const hasPR = step >= 0 && ![0, 6, 9].includes(slot);
			const ready = hasPR && !reviewing && !draft && !failing && review === "approved";
			return {
				id: `worker-${n + 1}`,
				kind: "worker",
				workspaceId: id,
				workspaceName: name,
				title: `${String(n + 1).padStart(3, "0")} · ${title}`,
				provider: "codex",
				status: waiting ? "needs_input" : exited ? "exited" : idle ? "idle" : "working",
				activity: { state: activity, lastActivityAt: now },
				updatedAt: now,
				kanbanColumn: !hasPR ? "building" : ready ? "ready" : slot === 5 ? "needs_review" : "validating",
				displayStatus: hasPR && reviewing ? "Reviewing" : undefined,
				prs: hasPR
					? [
							{
								number,
								url: `https://example.invalid/${id}/pull/${number}`,
								state: draft ? "draft" : exited ? "merged" : "open",
								ci: failing ? "failing" : draft ? "pending" : "passing",
								review: reviewing || draft ? "none" : review,
								mergeability: ready ? "mergeable" : "blocked",
								reviewComments: false,
								updatedAt: now,
							},
						]
					: [],
			};
		});
		return { id, name, path: `/demo/${id}`, type: "main", sessions };
	});
}
