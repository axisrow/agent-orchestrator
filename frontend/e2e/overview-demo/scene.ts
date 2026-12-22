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

export type Answers = { login?: string; notifications?: string };
export const reply = "Order updates only.";

// Compressed video seconds. Independent schedules keep slower tasks on screen
// while shorter tasks have already merged. The stage times are absolute.
const schedule = [
	// start, PR, review, approval, merge, archive
	[17, 33, 41, 49, 51, 52.5], // Authentication
	[17.5, 22, 25, 27, 28, 29.5], // User profiles
	[18, 28, 38, 53, 54, 56], // Payments
	[18.5, 27, 33, 36, 38, 39], // Messaging
	[19.5, 25, 31, 35, 36, 37.5], // Maps
	[20, 36, 40, 45, 47, 48.5], // Marketplace
	[20, 44, 56, 61, 63, 64.5], // Delivery
	[21, 65, 67, 68, 69, 70], // Notifications
	[21.5, 29, 35, 39, 41, 43.5], // Backend API
	[22, 63, 70, 72, 73, 75], // Integration tests
];

export const timings = {
	plan: 12,
	start: 17,
	login: 21,
	failed: 30,
	fixing: 33,
	recheck: 35,
	passed: 37,
	review: 38,
	changes: 41,
	revision: 45,
	secondReview: 48,
	approved: 51,
	github: 53,
	merged: 54,
	notifications: 46,
	showQuestion: 56,
	complete: 75,
};

export function plannedCount(time: number) {
	return Math.min(plan.length, Math.max(0, Math.floor(time * 2.5 - timings.plan * 2.5)));
}

const timestamp = new Date().toISOString();
const ago = (minutes: number) => new Date(Date.parse(timestamp) - minutes * 60_000).toISOString();
const states = ["idle", "active", "unknown", "waiting_input", "blocked", "exited"] as const;
// Each digit selects one state above. Keep the fixture repeatable across recordings.
const initial = [
	"0104120031",
	"1300002105",
	"0011103200",
	"0125104100",
	"1001010211",
	"0510021030",
	"1014010002",
	"0021001050",
	"0101020001",
];
const transitions: Record<number, [number, number][]> = {
	1: [
		[4, 1],
		[22, 0],
		[57, 1],
	],
	2: [
		[7, 0],
		[18, 1],
		[45, 0],
	],
	5: [
		[24, 0],
		[64, 1],
	],
	6: [[32, 0]],
	7: [
		[13, 1],
		[50, 0],
	],
	12: [[40, 1]],
	20: [
		[3, 1],
		[44, 0],
	],
	36: [
		[20, 1],
		[42, 0],
	],
	63: [
		[29, 1],
		[53, 0],
	],
};

function background(time: number): WorkspaceSummary[] {
	return projects.map((name, project) => {
		const id = `project-${project + 1}`;
		const sessions = tasks[project].split("|").map((title, index): WorkspaceSession => {
			const n = project * 10 + index;
			const initialCode = Number(initial[project][index]);
			let code = initialCode;
			for (const [at, next] of transitions[n + 1] ?? []) if (time >= at) code = next;
			const state = states[code];
			const slot = (n * 7 + project) % 13;
			const pr = slot < 7;
			const draft = slot === 0;
			const merged = slot === 4;
			const when = ago([34, 3, 82, 16, 5, 1200][initialCode] + ((n * 19) % 17));
			return {
				id: `worker-${n + 1}`,
				kind: "worker",
				workspaceId: id,
				workspaceName: name,
				title: `${String(n + 1).padStart(3, "0")} · ${title}`,
				provider: "codex",
				status:
					state === "active"
						? "working"
						: state === "exited"
							? "exited"
							: state === "unknown"
								? "no_signal"
								: state === "idle"
									? "idle"
									: "needs_input",
				activity: { state, lastActivityAt: when },
				updatedAt: when,
				lastInteractionAt: when,
				kanbanColumn: !pr ? "building" : merged || slot === 5 ? "ready" : "validating",
				displayStatus: slot === 1 ? "Reviewing" : undefined,
				prs: pr
					? [
							{
								number: 400 + n,
								url: `https://example.invalid/${id}/pull/${400 + n}`,
								state: draft ? "draft" : merged ? "merged" : "open",
								ci: draft ? "pending" : slot === 6 ? "failing" : "passing",
								review:
									slot === 2 ? "changes_requested" : slot === 3 ? "review_required" : slot === 5 ? "approved" : "none",
								mergeability: slot === 5 ? "mergeable" : "blocked",
								reviewComments: false,
								updatedAt: when,
							},
						]
					: [],
			};
		});
		return { id, name, path: `/demo/${id}`, type: "main", sessions };
	});
}

export function snapshot(time: number, answers: Answers = {}) {
	const other = background(time);
	if (time < timings.plan) return other;
	const sessions = plan
		.slice(0, schedule.filter(([start]) => time >= start).length)
		.map((title, i): WorkspaceSession => {
			const [, opened, reviewAt, approvedAt, mergeAt, closeAt] = schedule[i];
			const payment = i === 2;
			const number = 501 + i;
			const waiting =
				(i === 0 && time >= timings.login && !answers.login) ||
				(i === 7 && time >= timings.notifications && !answers.notifications);
			const merged = !waiting && time >= mergeAt;
			const archived = merged && time >= closeAt;
			const hasPR = !waiting && time >= opened;
			const failed = payment && time >= timings.failed && time < timings.recheck;
			const revising = payment && time >= timings.revision && time < timings.secondReview;
			const changes = payment && time >= timings.changes && time < timings.secondReview;
			const approved = hasPR && time >= approvedAt;
			// AO's internal verdict does not grant GitHub approval.
			const reviewing = hasPR && !changes && time >= reviewAt && time < (payment ? timings.approved : approvedAt);
			const silent = i === 6 && time >= 26 && time < 32;
			const active = !hasPR || revising || (failed && time >= timings.fixing);
			const state = archived ? "exited" : waiting ? "waiting_input" : silent ? "unknown" : active ? "active" : "idle";
			const passing = payment ? time >= timings.passed && !revising : time >= reviewAt;
			return {
				id: `super-${number}`,
				kind: "worker",
				workspaceId: "super-app",
				workspaceName: "Super App",
				title,
				provider: "codex",
				updatedAt: timestamp,
				isTerminated: archived,
				status: merged
					? "merged"
					: waiting
						? "needs_input"
						: silent
							? "no_signal"
							: active
								? "working"
								: failed
									? "ci_failed"
									: changes
										? "changes_requested"
										: approved
											? "mergeable"
											: "pr_open",
				activity: { state, lastActivityAt: timestamp },
				kanbanColumn: archived ? "archive" : approved ? "ready" : hasPR ? "validating" : "building",
				displayStatus: reviewing ? "Reviewing" : undefined,
				prs: hasPR
					? [
							{
								number,
								url: `https://example.invalid/super-app/pull/${number}`,
								state: merged ? "merged" : "open",
								ci: failed ? "failing" : passing ? "passing" : "pending",
								review: approved ? "approved" : changes ? "changes_requested" : "review_required",
								mergeability: approved ? "mergeable" : "blocked",
								reviewComments: changes,
								updatedAt: timestamp,
							},
						]
					: [],
			};
		});
	return [
		{ id: "super-app", name: "Super App", path: "/demo/super-app", type: "main", sessions } satisfies WorkspaceSummary,
		...other,
	];
}
