import type { WorkspaceSession, WorkspaceSummary } from "../../src/renderer/types/workspace";

const projects = ["Maps", "Analytics", "Delivery", "Catalog", "Builds", "Alerts", "Design", "Events", "Cloud"];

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
];

export const prompt = "I want a super app.";
export const plan = [
	"Authentication",
	"User profiles",
	"Payments",
	"Messaging",
	"Maps & navigation",
	"Marketplace",
	"Delivery",
	"Notifications",
	"Backend API",
	"Integration tests",
];

const timestamp = new Date().toISOString();
const background: WorkspaceSummary[] = projects.map((name, project) => {
	const id = `project-${project + 1}`;
	const sessions = tasks[project].split("|").map((title, index): WorkspaceSession => {
		const n = project * 10 + index;
		const slot = (index + 3 * project) % 10;
		return {
			id: `worker-${n + 1}`,
			kind: "worker",
			workspaceId: id,
			workspaceName: name,
			title: `${String(n + 1).padStart(3, "0")} · ${title}`,
			provider: "codex",
			status: "working",
			activity: { state: "active", lastActivityAt: timestamp },
			updatedAt: timestamp,
			kanbanColumn: slot < 4 ? "validating" : "building",
			displayStatus: slot === 1 ? "Reviewing" : undefined,
			prs:
				slot >= 4
					? []
					: [
							{
								number: 400 + n,
								url: `https://example.invalid/${id}/pull/${400 + n}`,
								state: slot === 0 ? "draft" : "open",
								ci: slot === 0 ? "pending" : "passing",
								review: slot === 2 ? "changes_requested" : slot === 3 ? "review_required" : "none",
								mergeability: "blocked",
								reviewComments: false,
								updatedAt: timestamp,
							},
						],
		};
	});
	return { id, name, path: `/demo/${id}`, type: "main", sessions };
});

// Times are seconds on the video timeline, independent of capture speed.
export const milestones = [
	[25, "Checks running", "Testing retries after a payment timeout."],
	[27, "CI failed", "A retry created two charges for the same order."],
	[30, "Fixing duplicate charges", "The worker reuses the original payment ID on retries."],
	[35, "Running tests again", "Replaying the same request twice."],
	[38, "Checks passed", "Two requests, one charge. All 24 tests passed."],
	[40, "In review", "An automated reviewer checks the fix."],
	[44, "Approved", "The change is ready to merge."],
	[48, "Merged", "The payment fix is on the main branch."],
] as const;

export function plannedCount(time: number) {
	return Math.min(plan.length, Math.max(0, Math.floor(time * 2.5 - 15 * 2.5)));
}

export function snapshot(time: number) {
	if (time < 15) return background;
	const started = Math.max(0, Math.floor(time * 3 - 20 * 3) + 1);
	const sessions = plan.slice(0, started).map((title, i): WorkspaceSession => {
		const payment = i === 2;
		const number = 501 + i;
		const mergeAt = payment ? 48 : 48.5 + (i < 2 ? i : i - 1) * 0.6;
		const merged = time >= mergeAt;
		const archived = time >= mergeAt + 1;
		const hasPR = time >= (payment ? 25 : 26 + i);
		const failed = payment && time >= 27 && time < 35;
		const passed = time >= (payment ? 38 : 28 + i);
		const reviewing = time >= (payment ? 40 : 30 + i);
		const approved = time >= (payment ? 44 : 36 + i);
		const active = !merged && (payment ? time < 26 || (time >= 30 && time < 35) : !reviewing);
		return {
			id: `super-${number}`,
			kind: "worker",
			workspaceId: "super-app",
			workspaceName: "Super App",
			title,
			provider: "codex",
			updatedAt: timestamp,
			isTerminated: archived,
			status: merged ? "merged" : active ? "working" : failed ? "ci_failed" : approved ? "mergeable" : "pr_open",
			activity: { state: archived ? "exited" : active ? "active" : "idle", lastActivityAt: timestamp },
			kanbanColumn: archived ? "archive" : approved ? "ready" : hasPR ? "validating" : "building",
			displayStatus: reviewing && !approved ? "Reviewing" : undefined,
			prs: hasPR
				? [
						{
							number,
							url: `https://example.invalid/super-app/pull/${number}`,
							state: merged ? "merged" : "open",
							ci: failed ? "failing" : passed ? "passing" : "pending",
							review: approved ? "approved" : "review_required",
							mergeability: approved ? "mergeable" : "blocked",
							reviewComments: false,
							updatedAt: timestamp,
						},
					]
				: [],
		};
	});
	const project: WorkspaceSummary = {
		id: "super-app",
		name: "Super App",
		path: "/demo/super-app",
		type: "main",
		sessions,
	};
	return [project, ...background];
}
