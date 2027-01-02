import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { WorkspaceSession, WorkspaceSummary } from "../types/workspace";

const h = vi.hoisted(() => ({
	workspaces: [] as WorkspaceSummary[],
	worktrees: [] as { sessionId: string; projectId?: string; path: string; bytes: number; terminated: boolean }[],
	stuckBySession: new Map<string, number>(),
	inventory: undefined as Record<string, unknown> | undefined,
	daemonState: "ready",
	remoteHosts: [] as { hostId: string; label: string; status: string }[],
	cpu: undefined as { cpuMeasured: boolean; cpuPercent: number } | undefined,
	navigate: vi.fn(),
	toast: vi.fn(),
	cleanupMutate: vi.fn(),
	cleanupPending: false,
	terminateMutate: vi.fn(),
	terminatePending: false,
	terminateError: null as unknown,
	setInspectorView: vi.fn(),
	setInspectorOpen: vi.fn(),
	processKill: vi.fn(),
	get: vi.fn(),
}));

vi.mock("@tanstack/react-router", () => ({
	useNavigate: () => h.navigate,
}));

vi.mock("../lib/shell-context", () => ({
	useShellMaybe: () => ({ daemonStatus: { state: h.daemonState }, remoteHosts: h.remoteHosts }),
}));

vi.mock("../hooks/useSessionMemory", () => ({
	useSystemMemory: () => ({ data: h.cpu, isEnabled: true }),
	formatCPU: (percent: number) => `${percent}%`,
}));

vi.mock("../hooks/useWorkspaceQuery", () => ({
	useWorkspaceQuery: () => ({ data: h.workspaces, isLoading: false, isError: false }),
}));

vi.mock("../hooks/useWorktrees", () => ({
	useWorktreesQuery: () => ({ data: h.worktrees }),
	useCleanupWorktrees: () => ({
		mutate: h.cleanupMutate,
		isPending: h.cleanupPending,
		isError: false,
		error: null,
	}),
}));

vi.mock("../hooks/useStuckDeliveries", () => ({
	useStuckDeliveriesBySession: () => h.stuckBySession,
}));

vi.mock("../hooks/useProcessInventoryQuery", () => ({
	useProcessInventoryQuery: () => ({ data: h.inventory, refetch: vi.fn() }),
	isStoppableOwnedTree: (tree: { state: string; activityState?: string }) =>
		tree.state === "owned" && (tree.activityState === "idle" || tree.activityState === "exited"),
	activityStateLabelKey: (state: string | undefined) =>
		state === "active" ? "statusBar.activityActive" : state ? `statusBar.activity${state}` : "",
}));

vi.mock("../hooks/useTerminateSession", () => ({
	useTerminateSession: () => ({
		mutateAsync: h.terminateMutate,
		isPending: h.terminatePending,
		isError: h.terminateError !== null,
		error: h.terminateError,
	}),
}));

vi.mock("../stores/ui-store", () => ({
	useUiStore: Object.assign(
		(selector: (state: { showGlobalToast: unknown; setInspectorView: unknown; setInspectorOpen: unknown }) => unknown) =>
			selector({ showGlobalToast: h.toast, setInspectorView: h.setInspectorView, setInspectorOpen: h.setInspectorOpen }),
		{
			getState: () => ({
				showGlobalToast: h.toast,
				setInspectorView: h.setInspectorView,
				setInspectorOpen: h.setInspectorOpen,
			}),
		},
	),
}));

vi.mock("../lib/api-client", () => ({
	apiClient: {
		GET: h.get,
		POST: h.processKill,
	},
	apiErrorMessage: (error: unknown) => `api error: ${String(error)}`,
}));

vi.mock("./ProductExternalLink", () => ({
	ProductExternalLink: ({ children, href }: { children: React.ReactNode; href: string }) => (
		<a href={href}>{children}</a>
	),
}));

import { TooltipProvider } from "./ui/tooltip";
import { OverviewPage } from "./OverviewPage";

// OverviewResources reads the shared query client for inventory invalidation,
// and its MemoryPopover needs the tooltip provider; wrap the page like the
// shell does.
function renderPage() {
	const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
	return render(
		<QueryClientProvider client={client}>
			<TooltipProvider>
				<OverviewPage />
			</TooltipProvider>
		</QueryClientProvider>,
	);
}

function session(overrides: Partial<WorkspaceSession> & { id: string }): WorkspaceSession {
	return {
		workspaceId: "proj-beam",
		workspaceName: "beamcraft",
		title: overrides.id,
		provider: "claude-code",
		kind: "worker",
		status: "idle",
		updatedAt: "2026-11-12T00:00:00Z",
		activity: { state: "idle", lastActivityAt: "2026-11-12T00:00:00Z" },
		prs: [],
		...overrides,
	};
}

function pr(overrides: Partial<WorkspaceSession["prs"][number]> & { url: string; number: number }): WorkspaceSession["prs"][number] {
	return {
		state: "open",
		ci: "passing",
		review: "approved",
		mergeability: "mergeable",
		reviewComments: false,
		// Fresh by default so fixtures never rot past the visibility window.
		updatedAt: new Date(Date.now() - 60 * 60 * 1000).toISOString(),
		...overrides,
	};
}

function workspaces(): WorkspaceSummary[] {
	return [
		{
			id: "proj-beam",
			name: "beamcraft",
			path: "/repos/beamcraft",
			type: "main",
			sessions: [
				session({ id: "s-orch", title: "orchestrator", kind: "orchestrator", activity: { state: "active", lastActivityAt: "" } }),
				session({ id: "s-running", title: "executing worker", activity: { state: "active", lastActivityAt: "" } }),
				session({
					id: "s-gate-open",
					title: "gate open",
					kanbanColumn: "ready",
					prs: [pr({ url: "https://github.com/aoagents/agent-orchestrator/pull/1", number: 1 })],
				}),
				session({
					id: "s-checks",
					title: "checks running",
					prs: [pr({ url: "https://github.com/aoagents/agent-orchestrator/pull/2", number: 2, ci: "pending" })],
				}),
				session({
					id: "s-changes",
					title: "changes requested",
					prs: [pr({ url: "https://github.com/aoagents/agent-orchestrator/pull/3", number: 3, review: "changes_requested" })],
				}),
				session({
					id: "s-closed",
					title: "closed without merge",
					kanbanColumn: "archive",
					prs: [pr({ url: "https://github.com/aoagents/agent-orchestrator/pull/4", number: 4, state: "closed" })],
				}),
				session({
					id: "s-unknown-ci",
					title: "cancelled checks",
					prs: [pr({ url: "https://github.com/aoagents/agent-orchestrator/pull/5", number: 5, ci: "unknown" })],
				}),
				session({
					id: "s-merged",
					title: "merged worker",
					kanbanColumn: "ready",
					prs: [pr({ url: "https://github.com/aoagents/agent-orchestrator/pull/6", number: 6, state: "merged" })],
				}),
				session({ id: "s-blocked", title: "needs you", activity: { state: "waiting_input", lastActivityAt: "" } }),
				session({
					id: "s-exited",
					title: "old worker",
					isTerminated: true,
					kanbanColumn: "archive",
					activity: { state: "active", lastActivityAt: "" },
				}),
				session({
					id: "s-archived-dirty",
					title: "dirty archive",
					isTerminated: true,
					workspaceCleanup: "preserved_dirty",
					kanbanColumn: "archive",
				}),
				session({
					id: "s-archived-pr",
					title: "archive with pr",
					isTerminated: true,
					kanbanColumn: "archive",
					prs: [pr({ url: "https://github.com/aoagents/agent-orchestrator/pull/7", number: 7 })],
				}),
				session({
					id: "s-archived-stale-pr",
					title: "stale review",
					isTerminated: true,
					kanbanColumn: "archive",
					// The issue's flood case: an open PR whose "Review required"
					// has been sitting for weeks. A fixed date only grows staler,
					// so the fixture stays valid as the wall clock moves on.
					prs: [pr({ url: "https://github.com/aoagents/agent-orchestrator/pull/8", number: 8, updatedAt: "2026-10-18T00:00:00Z" })],
				}),
				session({ id: "s-spawning", title: "just spawned", provisionState: "provisioning" }),
			],
		},
		{
			id: "proj-note",
			name: "note-tauri",
			path: "/repos/note",
			type: "main",
			sessions: [],
		},
	];
}

function worktrees(): typeof h.worktrees {
	return [
		{ sessionId: "s-archived-dirty", projectId: "proj-beam", path: "/wt/dirty", bytes: 8192, terminated: true },
		{ sessionId: "s-gate-open", projectId: "proj-beam", path: "/wt/s-gate-open", bytes: 2048, terminated: false },
	];
}

function inventoryWithOrphans() {
	return {
		disabled: false,
		host: { totalBytes: 24, usedBytes: 8, freeBytes: 16, cachedBytes: 1, swapTotalBytes: 0, swapUsedBytes: 0, swapMaxBytes: 0 },
		trees: [
			{ sessionId: "legacy-x", rootPid: 8123, rootLstart: "Mon Sep 14 00:13:02 2026", pidCount: 3, rssBytes: 1153433600, kind: "worker", state: "orphan", attached: false },
		],
		totals: { sessionsCount: 0, sessionsRssBytes: 0, orphansCount: 1, orphansRssBytes: 1153433600, foreignCount: 0, foreignRssBytes: 0, daemonRssBytes: 0, tmuxRssBytes: 0 },
	};
}

afterEach(() => {
	h.navigate.mockReset();
	h.toast.mockReset();
	h.cleanupMutate.mockReset();
	h.terminateMutate.mockReset();
	h.setInspectorView.mockReset();
	h.setInspectorOpen.mockReset();
	h.processKill.mockReset();
	h.stuckBySession = new Map();
	h.inventory = undefined;
	h.cpu = undefined;
	h.remoteHosts = [];
	h.daemonState = "ready";
});

describe("OverviewPage", () => {
	it("refreshes on reopen without treating publication as receipt or an unstarted rerun as active", async () => {
		const url = "https://github.com/acme/payments/pull/9";
		const worker = session({ id: "payments", prs: [pr({ number: 9, url })] });
		h.workspaces = [{ ...workspaces()[0]!, sessions: [worker] }];
		const run = {
			sessionId: worker.id, prUrl: url, status: "complete", targetSha: "aaa1111",
			verdict: "changes_requested", publishState: "uncertain", githubReviewState: "APPROVED", autoInjectReview: true,
		};
		renderPage();
		const trigger = screen.getByRole("button", { name: "Review summary · payments" });
		const user = userEvent.setup();
		await user.hover(trigger);
		expect(await screen.findByRole("tooltip")).toHaveTextContent("Review summary · payments");
		async function check(status: string, latestRun: typeof run & { startedAt?: string; deliveredAt?: string }, expected: string) {
			const review = { prNumber: 9, prUrl: url, targetSha: latestRun.targetSha, status, latestRun };
			h.get.mockResolvedValueOnce({ data: { reviews: [review] } });
			await user.click(trigger);
			const dialog = await screen.findByRole("dialog");
			await within(dialog).findByText(expected);
			expect(dialog).not.toHaveTextContent("GitHub · Approved");
			await user.keyboard("{Escape}");
		}
		await check("changes_requested", run, "GitHub · Unknown");
		await check("changes_requested", { ...run, publishState: "failed" }, "GitHub · Failed");
		await check("changes_requested", { ...run, publishState: "published", githubReviewState: "COMMENTED" }, "Awaiting automatic delivery to the worker.");
		await check("changes_requested", { ...run, autoInjectReview: false }, "Automatic delivery is off. Send the review from the inspector.");
		await check("changes_requested", { ...run, status: "delivered", deliveredAt: worker.updatedAt }, "Sent to the worker. Receipt unconfirmed.");
		const rerun = { ...run, targetSha: "bbb2222", status: "running", verdict: "" };
		await check("running", rerun, "AO review: queued");
		await check("running", { ...rerun, startedAt: worker.updatedAt }, "AO review: running");
		await check("up_to_date", { ...rerun, status: "complete", verdict: "approved" }, "AO review: approved");
	}, 15000);

	it("loads review facts only for the expanded worker and separates same-number PRs by URL and head", async () => {
		const url = "https://github.com/acme/payments/pull/7";
		const other = "https://github.com/acme/store/pull/7";
		const sessions = Array.from({ length: 100 }, (_, i) => session({
			id: "worker-" + i,
			prs: i ? [pr({ number: i, url: "https://github.com/acme/other/pull/" + i })]
				: [pr({ url, number: 7, review: "review_required" }), pr({ url: other, number: 7 })],
		}));
		h.workspaces = [{ ...workspaces()[0]!, sessions }];
		const run = {
			sessionId: "worker-0", prUrl: url, status: "complete", targetSha: "abc1234",
			verdict: "approved", publishState: "published", githubReviewState: "COMMENTED",
			body: "diff --git a/payments b/payments",
		};
		const first = { prNumber: 7, prUrl: url, targetSha: run.targetSha, status: "up_to_date", latestRun: run };
		const second = { ...first, prUrl: other, targetSha: "def5678", latestRun: { ...run, prUrl: other } };
		h.get.mockClear().mockResolvedValueOnce({ data: { reviews: [second, first] } });
		const { container } = renderPage();
		expect(container.querySelectorAll("[data-session-row]")).toHaveLength(100);
		expect(h.get).not.toHaveBeenCalled();
		const row = container.querySelector<HTMLElement>('[data-session-id="worker-0"]')!;
		const trigger = within(row).getByRole("button", { name: "Review summary · worker-0" });
		trigger.focus();
		expect(await screen.findByRole("tooltip")).toHaveTextContent("Review summary · worker-0");
		await userEvent.keyboard("{Enter}");
		const dialog = await screen.findByRole("dialog", { name: "Review summary · worker-0" });
		await within(dialog).findByText("AO review: approved");
		expect(h.get).toHaveBeenCalledTimes(1);
		expect(h.get).toHaveBeenCalledWith("/api/v1/sessions/{sessionId}/reviews", { params: { path: { sessionId: "worker-0" } } });
		expect(within(dialog).getByRole("link", { name: /payments/ }).parentElement).toHaveTextContent("GitHub · Commented");
		expect(within(dialog).getByRole("link", { name: /store/ }).parentElement).toHaveTextContent("Review pending");
		expect(dialog).not.toHaveTextContent(/diff --git|GitHub · Approved/);
		await userEvent.keyboard("{Escape}");
		expect(trigger).toHaveFocus();
		h.get.mockResolvedValueOnce({ error: "offline" });
		await userEvent.keyboard("{Enter}");
		const reopened = await screen.findByRole("dialog", { name: "Review summary · worker-0" });
		await within(reopened).findByText("Unknown");
		expect(reopened).not.toHaveTextContent("AO review: approved");
	}, 15000);

	it("shows only detected local workers and measured load alongside an offline remote", () => {
		h.workspaces = [];
		h.remoteHosts = [{ hostId: "test", label: "Lab machine", status: "offline" }];
		h.cpu = { cpuMeasured: true, cpuPercent: 23 };
		h.inventory = {
			trees: [
				{ state: "owned", kind: "worker", sessionId: "one" },
				{ state: "owned", kind: "worker", sessionId: "one" },
				{ state: "owned", kind: "orchestrator", sessionId: "two" },
				{ state: "orphan", kind: "worker", sessionId: "three" },
			],
			host: { usedBytes: 2 ** 30, totalBytes: 2 ** 33 },
		};
		renderPage();
		const panel = within(screen.getByRole("region", { name: "Hosts" }));
		expect(panel.getByText("Lab machine").parentElement).toHaveTextContent("Offline");
		expect(panel.getByText("This computer").parentElement).toHaveTextContent("Connected");
		expect(panel.getByText("Detected workers").nextElementSibling).toHaveTextContent(/^1$/);
		expect(panel.getByText("23%")).toBeVisible();
		expect(panel.getByText("1 GB / 8 GB")).toBeVisible();
		expect(panel.getByText("Available slots").nextElementSibling).toHaveTextContent("Unknown");
		expect(panel.getAllByRole("button")).toEqual([panel.getByRole("button", { name: "Connect to a remote host" })]);
		expect(screen.queryByRole("dialog")).toBeNull();
	});

	it("keeps incomplete inventory and an unmeasured first CPU sample unknown", () => {
		h.workspaces = [];
		h.cpu = { cpuMeasured: false, cpuPercent: 0 };
		h.inventory = { trees: [{ state: "owned" }], host: { totalBytes: 100 } };
		renderPage();
		expect(within(screen.getByRole("region", { name: "Hosts" })).getAllByText("Unknown")).toHaveLength(4);
	});

	it("does not present cached metrics after a daemon failure", () => {
		h.workspaces = [];
		h.daemonState = "error";
		h.inventory = { trees: [], host: { usedBytes: 0, totalBytes: 1024 } };
		h.cpu = { cpuMeasured: true, cpuPercent: 10 };
		renderPage();
		expect(within(screen.getByRole("region", { name: "Hosts" })).getAllByText("Unknown")).toHaveLength(5);
	});

	it("groups sessions under project bands with worktree totals and a cleanup action", () => {
		h.workspaces = workspaces();
		h.worktrees = worktrees();
		renderPage();

		expect(screen.queryByRole("region", { name: "Hosts" })).toBeNull();
		expect(screen.getByText("beamcraft")).toBeInTheDocument();
		expect(screen.getByText("note-tauri")).toBeInTheDocument();
		expect(screen.getByText("10 KB · 1 to reclaim")).toBeInTheDocument();
		// note-tauri has no worktrees: nothing to reclaim, so cleanup is off.
		const cleanupButtons = screen.getAllByRole("button", { name: "Clean up" });
		expect(cleanupButtons.some((button) => (button as HTMLButtonElement).disabled)).toBe(true);
		expect(screen.getByText("No sessions.")).toBeInTheDocument();
	});

	it("shows the worker state and leaves PR details on the accessible link (#511)", async () => {
		h.workspaces = workspaces();
		const worker = h.workspaces[0].sessions.find((item) => item.id === "s-gate-open")!;
		worker.activity = { state: "active", lastActivityAt: "" };
		renderPage();
		const row = screen.getByRole("button", { name: "gate open" }).closest("div")!;
		expect(row).toHaveTextContent("Working");
		expect(row).not.toHaveTextContent("Ready");
		const link = within(row).getByRole("link", { name: "PR #1 · Ready · Gate open" });
		expect(link).toHaveAttribute("href", worker.prs[0].url);
		link.focus();
		expect(await screen.findByRole("tooltip")).toHaveTextContent("PR #1 · Ready · Gate open");
		expect(screen.getByRole("link", { name: /PR #2 .*Checks running/ })).toBeInTheDocument();
		expect(screen.getByRole("link", { name: /PR #3 .*Changes requested/ })).toBeInTheDocument();
		expect(screen.getByRole("link", { name: /PR #4 .*Closed without merge/ })).toBeInTheDocument();
		expect(screen.getByRole("link", { name: /PR #5/ })).not.toHaveAccessibleName(/Blocked by provider/);
		expect(screen.getByRole("link", { name: "PR #6 · Merged" })).toBeInTheDocument();
		expect(screen.getByTestId("overview-running-count")).toHaveTextContent("Running (2)");
	});

	it.each([
		["pending", "Waiting for CI"],
		["passing", "CI · Passing"],
		["failing", "CI · Failing"],
		["cancelled", "CI · Cancelled"],
	] as const)("shows a verified watch separately from PR status (%s)", (state, label) => {
		const url = "https://github.com/acme/app/actions/runs/123";
		const prUrl = "https://github.com/acme/app/pull/912";
		const since = "2026-12-26T01:02:03Z";
		const gate = "https://github.com/acme/app/pull/911";
		h.workspaces = [{ ...workspaces()[0], sessions: [session({
			id: "worker-7", status: "ci_failed",
			stackMergeGateUrl: state === "pending" ? gate : undefined,
			prs: [pr({ number: 911, url: gate }), pr({ number: 912, url: prUrl, ci: "failing" })],
			watchedCI: { state, name: "stand", headSha: "abc123", url, prUrl, since },
		})] }];
		renderPage();
		const counts = within(screen.getByTestId("overview-worker-counts"));
		expect(counts.getByText(state === "pending" ? "Waiting for QA / CI (1)" : "Idle (1)")).toBeInTheDocument();
		expect(screen.getByRole("link", { name: [label, "stand", "worker-7", "abc123", since].join(" · ") })).toHaveAttribute("href", url);
		if (state === "pending") expect(screen.getByRole("link", { name: "Merge gate #911" })).toHaveAttribute("href", gate);
	});

	it("partitions seven workers and clears waits on the next snapshot (#511)", async () => {
		const user = userEvent.setup();
		const now = "2026-12-26T01:02:03Z";
		const activity = (state: NonNullable<WorkspaceSession["activity"]>["state"]) => ({ state, lastActivityAt: now });
		const workers = [
			session({ id: "running", activity: activity("active"), kanbanColumn: "ready", prs: [pr({ number: 884, url: "https://example.org/pull/884" })] }),
			session({ id: "gate", activity: activity("blocked"), status: "needs_input" }),
			session({
				id: "test", status: "ci_failed",
				stackMergeGateUrl: "https://example.org/pull/911",
				prs: [pr({ number: 911, url: "https://example.org/pull/911" }), pr({ number: 912, url: "https://example.org/pull/912", ci: "failing" })],
				qaWait: { runId: "pass-1", qaSessionId: "tester", prUrl: "https://example.org/pull/912", prNumber: 912, startedAt: now },
			}),
			session({ id: "quota", activity: activity("waiting_input"), turnFailure: { at: now, reason: "usage_limit", source: "hook", status: "identified" } }),
			session({ id: "idle", prs: [pr({ number: 3, url: "https://example.org/pull/3", ci: "pending" })] }),
			session({ id: "unavailable", statusReadiness: "unavailable", activity: activity("active") }),
			session({ id: "finished", activity: activity("exited") }),
			session({ id: "archived", isTerminated: true }),
			session({ id: "orch", kind: "orchestrator", activity: activity("active") }),
		];
		h.workspaces = [{ ...workspaces()[0], sessions: workers }];
		renderPage();
		const counts = within(screen.getByTestId("overview-worker-counts"));
		for (const text of ["Running (1)", "Waiting (3)", "Waiting for gate (1)", "Waiting for QA / CI (1)", "Waiting for quota (1)", "Idle (1)", "Unknown (1)", "Exited (1)"]) {
			expect(counts.getByText(text)).toBeInTheDocument();
		}
		expect(screen.getByRole("button", { name: "idle" }).closest("div")).toHaveTextContent("Idle");
		expect(screen.getByRole("link", { name: "Merge gate #911" })).toHaveAttribute("href", "https://example.org/pull/911");
		fireEvent.click(screen.getByRole("button", { name: /Waiting for QA #912/ }));
		expect(h.navigate).toHaveBeenCalledWith(expect.objectContaining({ params: { projectId: "proj-beam", sessionId: "tester" } }));
		const filter = async (label: string) => {
			await user.click(screen.getByRole("combobox", { name: "Status" }));
			await user.click(screen.getByRole("option", { name: label }));
		};
		await filter("Waiting");
		expect(document.querySelectorAll("[data-session-row]")).toHaveLength(3);
		expect(counts.getByText("Running (0)")).toBeInTheDocument();
		h.workspaces = [{
			...h.workspaces[0],
			sessions: workers.map((item) => item.id === "test" ? { ...item, qaWait: undefined } : item),
		}];
		await filter("Waiting for gate");
		expect(counts.getByText("Waiting for gate (2)")).toBeInTheDocument();
		expect(screen.getByRole("button", { name: "test" }).closest("div")).toHaveTextContent("Waiting for gate");
		h.workspaces = [{
			...h.workspaces[0],
			sessions: workers.map((item) => ["gate", "test", "running"].includes(item.id)
				? { ...item, activity: activity("idle"), status: "idle" as const, qaWait: undefined, stackMergeGateUrl: undefined }
				: item),
		}];
		await filter("All");
		expect(counts.getByText("Waiting (1)")).toBeInTheDocument();
		expect(counts.getByText("Idle (4)")).toBeInTheDocument();
		expect(counts.getByText("Running (0)")).toBeInTheDocument();
		expect(screen.queryByRole("button", { name: /Waiting for QA #912/ })).not.toBeInTheDocument();
		expect(screen.getByRole("link", { name: /PR #884 · Ready/ })).toBeInTheDocument();
	});

	it("shows a confirmed unclassified failure without overriding live work or confirmed waits", () => {
		const now = "2026-12-26T01:02:03Z";
		const activity = (state: NonNullable<WorkspaceSession["activity"]>["state"]) => ({ state, lastActivityAt: now });
		h.workspaces = [{ ...workspaces()[0], sessions: [
			session({ id: "failed", status: "unknown_error", displayStatus: "Awaiting PR" }),
			session({ id: "failed-no-activity", status: "unknown_error", activity: undefined }),
			session({ id: "working", status: "unknown_error", activity: activity("active") }),
			session({ id: "gated", status: "unknown_error", activity: activity("blocked") }),
			session({ id: "quota", status: "unknown_error", activity: activity("waiting_input"), turnFailure: { at: now, reason: "usage_limit", source: "hook", status: "identified" } }),
			session({ id: "unavailable", status: "unknown_error", statusReadiness: "unavailable" }),
		] }];
		renderPage();
		const row = (id: string) => screen.getByRole("button", { name: id }).closest("[data-session-row]")!;
		expect(row("failed")).toHaveTextContent("Unknown error");
		expect(row("failed-no-activity")).toHaveTextContent("Unknown error");
		expect(row("failed")).not.toHaveTextContent("Awaiting PR");
		expect(row("working")).toHaveTextContent("Working");
		expect(row("gated")).toHaveTextContent("Waiting for gate");
		expect(row("quota")).toHaveTextContent("Waiting for quota");
		expect(row("unavailable")).not.toHaveTextContent("Unknown error");
		const counts = within(screen.getByTestId("overview-worker-counts"));
		expect(counts.getByText("Waiting (4)")).toBeInTheDocument();
		expect(counts.getByText("Idle (0)")).toBeInTheDocument();
	});

	it("does not infer a wait from pending CI, a past refusal, or missing QA data", () => {
		const now = "2026-12-26T01:02:03Z";
		h.workspaces = [{
			...workspaces()[0],
			sessions: [
				session({ id: "qa-unavailable", qaWaitUnavailable: true }),
				session({ id: "no-activity", activity: undefined }),
				session({ id: "recovered", turnFailure: { at: now, reason: "rate_limit", source: "hook", status: "identified" } }),
				session({ id: "pending", prs: [pr({ number: 2, url: "https://example.org/pull/2", ci: "pending" })] }),
			],
		}];
		renderPage();
		const counts = within(screen.getByTestId("overview-worker-counts"));
		expect(counts.getByText("Unknown (2)")).toBeInTheDocument();
		expect(counts.getByText("Idle (2)")).toBeInTheDocument();
		expect(counts.getByText("Waiting (0)")).toBeInTheDocument();
	});

	it("shows an idle orchestrator as Idle, not Building, in the Stage column (#355)", () => {
		// The live case behind the issue: an orchestrator's aggregated status
		// stays "working" for its whole life, and the old cell fell back to the
		// building lane, so idle orchestrators read as Building for weeks while
		// the sidebar called them idle.
		const spaces = workspaces();
		for (const project of spaces) {
			for (const item of project.sessions) {
				if (item.kind === "orchestrator") item.activity = { state: "idle", lastActivityAt: "" };
			}
		}
		h.workspaces = spaces;
		h.worktrees = worktrees();
		renderPage();

		const row = screen.getByRole("button", { name: "orchestrator" }).closest("div")!;
		expect(row.textContent).toContain("Idle");
		expect(row.textContent).not.toContain("Building");
	});

	it("keeps idle workers idle even with PR facts and shows Spawning for provisioning", () => {
		h.workspaces = workspaces();
		h.worktrees = worktrees();
		renderPage();

		const checksRow = screen.getByRole("button", { name: "cancelled checks" }).closest("div")!;
		expect(checksRow.textContent).toContain("Idle");
		expect(screen.getByText("Spawning")).toBeInTheDocument();
		// A PR-less worker executing a turn says Working, not Building.
		const idleRow = screen.getByRole("button", { name: "executing worker" }).closest("div")!;
		expect(idleRow.textContent).toContain("Working");
		expect(within(idleRow).queryByRole("link")).toBeNull();
		expect(idleRow.textContent).not.toContain("Building");
	});

	it("matches the Blocked status filter for waiting-input and blocked states alike", async () => {
		const user = userEvent.setup();
		const spaces = workspaces();
		// One session blocked by activity state, one waiting on input: the two
		// facts are one "waiting on the user" bucket in the filter.
		for (const project of spaces) {
			for (const item of project.sessions) {
				if (item.id === "s-blocked") item.activity = { state: "blocked", lastActivityAt: "" };
				if (item.id === "s-running") item.activity = { state: "waiting_input", lastActivityAt: "" };
			}
		}
		h.workspaces = spaces;
		h.worktrees = worktrees();
		renderPage();

		await user.click(screen.getByRole("combobox", { name: "Status" }));
		await user.click(screen.getByRole("option", { name: "Blocked" }));

		expect(screen.getByRole("button", { name: "needs you" })).toBeInTheDocument();
		expect(screen.getByRole("button", { name: "executing worker" })).toBeInTheDocument();
		expect(screen.queryByRole("button", { name: "gate open" })).not.toBeInTheDocument();
	});

	it("keeps a provisioning session out of the idle status filter", async () => {
		const user = userEvent.setup();
		h.workspaces = workspaces();
		h.worktrees = worktrees();
		renderPage();

		await user.click(screen.getByRole("combobox", { name: "Status" }));
		await user.click(screen.getByRole("option", { name: "Idle" }));

		expect(screen.queryByRole("button", { name: "just spawned" })).not.toBeInTheDocument();
	});

	it("hides cleanly terminated sessions behind the archived toggle", async () => {
		const user = userEvent.setup();
		h.workspaces = workspaces();
		h.worktrees = worktrees();
		renderPage();

		// A terminated session is history even when it carries no signal at
		// all: hidden until the toggle turns (issue #350).
		expect(screen.queryByRole("button", { name: "old worker" })).not.toBeInTheDocument();
		await user.click(screen.getByRole("button", { name: "Show archived" }));
		expect(screen.getByRole("button", { name: "old worker" })).toBeInTheDocument();
		expect(screen.getByRole("button", { name: "Hide archived" })).toBeInTheDocument();
	});

	it("keeps every terminated session out of the default view regardless of signals", () => {
		h.workspaces = workspaces();
		h.worktrees = worktrees();
		renderPage();

		// Issue #350, owner directive: undelivered messages, a kept-dirty
		// worktree, and open PRs (fresh or stale) no longer keep a dead row in
		// the default list. The rows return only behind the toggle.
		expect(screen.queryByRole("button", { name: "old worker" })).not.toBeInTheDocument();
		expect(screen.queryByRole("button", { name: "dirty archive" })).not.toBeInTheDocument();
		expect(screen.queryByRole("button", { name: "archive with pr" })).not.toBeInTheDocument();
		expect(screen.queryByRole("button", { name: "stale review" })).not.toBeInTheDocument();
	});

	it("surfaces terminated debts on the project band without expanding the archive", () => {
		h.workspaces = workspaces();
		h.worktrees = worktrees();
		// Undelivered messages sitting on a terminated session still count —
		// on the band, not as a dead row (issue #350 acceptance).
		h.stuckBySession = new Map([["s-archived-stale-pr", 3]]);
		renderPage();

		const band = document.querySelector("[data-project-row]") as HTMLElement;
		expect(within(band).getByTitle("3 undelivered")).toBeInTheDocument();
		// s-archived-dirty keeps a worktree cleanup would discard.
		expect(within(band).getByTitle("1 dirty worktree")).toBeInTheDocument();
		expect(screen.queryByRole("button", { name: "dirty archive" })).not.toBeInTheDocument();
	});

	it("shows the hidden archive scale next to the toggle until the toggle reveals it", async () => {
		const user = userEvent.setup();
		h.workspaces = workspaces();
		h.worktrees = worktrees();
		renderPage();

		// Every terminated session of the project hides by default now, so the
		// counter reflects the full archive, not a signal-filtered subset.
		expect(screen.getByTestId("overview-archived-count").textContent).toBe("Archived (4)");
		await user.click(screen.getByRole("button", { name: "Show archived" }));
		expect(screen.queryByTestId("overview-archived-count")).not.toBeInTheDocument();
	});

	it("treats an Archive stage filter as an explicit request for archived rows", async () => {
		const user = userEvent.setup();
		h.workspaces = workspaces();
		h.worktrees = worktrees();
		renderPage();

		await user.click(screen.getByRole("combobox", { name: "Stage" }));
		await user.click(screen.getByRole("option", { name: "Archive" }));

		expect(screen.getByRole("button", { name: "stale review" })).toBeInTheDocument();
		expect(screen.queryByTestId("overview-archived-count")).not.toBeInTheDocument();
	});

	it("keeps the linked PR stage separate from the session lane", () => {
		h.workspaces = [{ ...workspaces()[0], sessions: [session({
			id: "stack", kanbanColumn: "ready",
			prs: [
				pr({ number: 7, url: "https://github.com/acme/a/pull/7", ci: "failing", kanbanColumn: "validating" }),
				pr({ number: 8, url: "https://github.com/acme/a/pull/8", kanbanColumn: "ready" }),
			],
		})] }];
		renderPage();
		const link = screen.getByRole("link");
		expect(link).toHaveAttribute("href", "https://github.com/acme/a/pull/7");
		expect(link).toHaveAccessibleName("PR #7 · Validating · CI failing");
	});

	it.each(["a", "b"])("attributes QA only to the matching repository (%s)", (repo) => {
		const url = "https://github.com/acme/a/pull/7";
		h.workspaces = [{ ...workspaces()[0], sessions: [session({
			id: "two-repos", kanbanColumn: "ready",
			prs: [pr({ number: 7, url, kanbanColumn: "ready" }), pr({ number: 7, url: "https://github.com/acme/b/pull/7" })],
			qaWait: { runId: "run", qaSessionId: "tester", prNumber: 7, prUrl: `https://github.com/acme/${repo}/pull/7`, startedAt: "2026-12-26T01:02:03Z" },
		})] }];
		renderPage();
		const link = screen.getByRole("link");
		expect(link).toHaveAttribute("href", url);
		expect(link).toHaveAccessibleName(repo === "a" ? "PR #7 · Ready · Waiting for QA" : "PR #7 · Ready · Gate open");
	});

	it("keeps Exited rows aligned with the count even when showing archives", async () => {
		const user = userEvent.setup();
		h.workspaces = [{ ...workspaces()[0], sessions: [
			session({ id: "finished", activity: { state: "exited", lastActivityAt: "" } }),
			session({ id: "archived", isTerminated: true }),
		] }];
		renderPage();
		await user.click(screen.getByRole("button", { name: "Show archived" }));
		expect(screen.getByRole("button", { name: "archived" })).toBeInTheDocument();
		await user.click(screen.getByRole("combobox", { name: "Status" }));
		await user.click(screen.getByRole("option", { name: "Exited" }));
		expect(screen.getByText("Exited (1)")).toBeInTheDocument();
		expect(screen.getByRole("button", { name: "finished" })).toBeInTheDocument();
		expect(document.querySelectorAll("[data-session-row]")).toHaveLength(1);
	});

	it("opens saved reports without confusing retirement, uncertainty or a missing recipient with acceptance", async () => {
		h.workspaces = workspaces().slice(0, 1);
		const reasons = [
			"superseded by a newer prompt to this session",
			"source session terminated before delivery",
			"project has no active orchestrator",
			"report delivery outcome unknown: awaiting acceptance from orch",
			"",
		];
		const reports = reasons.map((lastError, i) => ({
			id: "rpt_" + i, sessionId: "worker-" + i, projectId: "proj-beam", createdAt: "2026-12-01T10:00:00Z",
			deliveryState: ["stale", "stale", "pending", "stale", "acknowledged"][i],
			recipientSessionId: i === 2 ? undefined : "original-orch",
			deliveryAttempts: i === 2 ? undefined : 1, lastError, note: "Saved text " + i,
		}));
		h.get.mockResolvedValueOnce({ data: { reports } });
		renderPage();
		await userEvent.click(screen.getByRole("button", { name: "Worker reports" }));
		const dialog = within(await screen.findByRole("dialog"));
		await dialog.findByText(/No active orchestrator/);
		expect(h.get).toHaveBeenCalledWith("/api/v1/reports", { params: { query: { projectId: "proj-beam" } } });
		expect(dialog.getByText(/No active orchestrator/)).toHaveTextContent("Attempts 0");
		expect(dialog.getAllByText(/Ended without confirmation/)).toHaveLength(3);
		expect(dialog.getAllByText(/Confirmed/)).toHaveLength(1);
		for (const [i, reason] of reasons.entries()) {
			const summary = dialog.getByText(new RegExp("worker-" + i));
			expect(summary).toHaveTextContent(i === 2 ? "→ —" : "→ original-orch");
			if (reason) expect(summary).toHaveTextContent(reason);
			await userEvent.click(summary);
			expect(dialog.getByText("Saved text " + i)).toBeVisible();
		}
	});

	it("shows undelivered counters from the delivery journal", () => {
		h.workspaces = workspaces();
		h.worktrees = worktrees();
		h.stuckBySession = new Map([["s-blocked", 2]]);
		renderPage();

		// The session row carries the count chip and the project band sums it.
		expect(screen.getAllByTitle("2 undelivered")).toHaveLength(2);
	});

	it("links a session through the session route target", () => {
		h.workspaces = workspaces();
		h.worktrees = worktrees();
		renderPage();

		fireEvent.click(screen.getByRole("button", { name: "gate open" }));
		expect(h.navigate).toHaveBeenCalledWith({
			to: "/projects/$projectId/sessions/$sessionId",
			params: { projectId: "proj-beam", sessionId: "s-gate-open" },
		});
	});

	it("opens the PR card by navigating with the inspector summary forced open", () => {
		h.workspaces = workspaces();
		h.worktrees = worktrees();
		renderPage();

		// The first PR row is s-gate-open; its card action navigates and opens
		// the inspector's summary view where the PR card lives.
		fireEvent.click(screen.getAllByRole("button", { name: "Open pull request" })[0]);
		expect(h.setInspectorView).toHaveBeenCalledWith("s-gate-open", "summary");
		expect(h.setInspectorOpen).toHaveBeenCalledWith("s-gate-open", true);
		expect(h.navigate).toHaveBeenCalledWith({
			to: "/projects/$projectId/sessions/$sessionId",
			params: { projectId: "proj-beam", sessionId: "s-gate-open" },
		});
	});

	it("filters by status without losing the project bands", async () => {
		const user = userEvent.setup();
		h.workspaces = workspaces();
		h.worktrees = worktrees();
		renderPage();

		await user.click(screen.getByRole("combobox", { name: "Status" }));
		await user.click(screen.getByRole("option", { name: "Blocked" }));

		expect(screen.queryByRole("button", { name: "gate open" })).not.toBeInTheDocument();
		expect(screen.getByRole("button", { name: "needs you" })).toBeInTheDocument();
		expect(screen.getByText("beamcraft")).toBeInTheDocument();
	});

	it("counts running sessions and narrows the list to them under the Running filter", async () => {
		const user = userEvent.setup();
		h.workspaces = workspaces();
		h.worktrees = worktrees();
		renderPage();

		// The active orchestrator is not a worker.
		expect(screen.getByTestId("overview-running-count").textContent).toBe("Running (1)");

		await user.click(screen.getByRole("button", { name: "Running" }));

		expect(screen.getByRole("button", { name: "executing worker" })).toBeInTheDocument();
		expect(screen.queryByRole("button", { name: "orchestrator" })).not.toBeInTheDocument();
		expect(screen.queryByRole("button", { name: "gate open" })).not.toBeInTheDocument();
		expect(screen.queryByRole("button", { name: "needs you" })).not.toBeInTheDocument();
		expect(screen.queryByRole("button", { name: "merged worker" })).not.toBeInTheDocument();
		expect(screen.getByTestId("overview-running-count").textContent).toBe("Running (1)");
		expect(screen.getByText("beamcraft")).toBeInTheDocument();
	});

	it("never counts a terminated session as running, however fresh its stage", async () => {
		const user = userEvent.setup();
		h.workspaces = workspaces();
		h.worktrees = worktrees();
		renderPage();

		// Show archived first so the terminated rows are visible at all: the
		// old worker still carries a stale "active" activity fact, but Running
		// only ever follows a live agent (issue #342 acceptance).
		await user.click(screen.getByRole("button", { name: "Show archived" }));
		await user.click(screen.getByRole("button", { name: "Running" }));

		expect(screen.queryByRole("button", { name: "old worker" })).not.toBeInTheDocument();
		expect(screen.queryByRole("button", { name: "stale review" })).not.toBeInTheDocument();
		expect(screen.queryByRole("button", { name: "archive with pr" })).not.toBeInTheDocument();
		expect(screen.getByTestId("overview-running-count").textContent).toBe("Running (1)");
	});

	it("excludes an idle orchestrator from Running", async () => {
		const user = userEvent.setup();
		const spaces = workspaces();
		for (const project of spaces) {
			for (const item of project.sessions) {
				if (item.kind === "orchestrator") item.activity = { state: "idle", lastActivityAt: "" };
			}
		}
		h.workspaces = spaces;
		h.worktrees = worktrees();
		renderPage();

		expect(screen.getByTestId("overview-running-count").textContent).toBe("Running (1)");

		await user.click(screen.getByRole("button", { name: "Running" }));

		expect(screen.queryByRole("button", { name: "orchestrator" })).not.toBeInTheDocument();
		expect(screen.getByRole("button", { name: "executing worker" })).toBeInTheDocument();
	});

	it("marks executing workers with the working spinner and orchestrators with their own glyph", () => {
		h.workspaces = workspaces();
		h.worktrees = worktrees();
		renderPage();

		// The markers live in the status slot: a spinner for a live worker, the
		// orchestrator glyph for orchestrator rows, the plain dot otherwise.
		const runningRow = screen.getByRole("button", { name: "executing worker" }).closest("div")!;
		expect(runningRow.querySelector('[data-session-marker="running"]')).not.toBeNull();
		const orchestratorRow = screen.getByRole("button", { name: "orchestrator" }).closest("div")!;
		expect(orchestratorRow.querySelector('[data-session-marker="orchestrator"]')).not.toBeNull();
		const idleRow = screen.getByRole("button", { name: "gate open" }).closest("div")!;
		expect(idleRow.querySelector('[data-session-marker="running"]')).toBeNull();
		expect(idleRow.querySelector('[data-session-marker="dot"]')).not.toBeNull();
	});

	it("cleans up a project worktrees after confirmation and reports the freed size", async () => {
		h.workspaces = workspaces();
		h.worktrees = worktrees();
		h.cleanupMutate.mockImplementation((_projectId: string, options: { onSuccess: (result: unknown) => void }) => {
			options.onSuccess({ reclaimed: [{ bytes: 8192 }] });
		});
		renderPage();

		fireEvent.click(screen.getAllByRole("button", { name: "Clean up" })[0]);

		const dialog = await screen.findByRole("dialog");
		expect(dialog.textContent).toContain("beamcraft");

		fireEvent.click(within(dialog).getByRole("button", { name: "Clean up" }));
		expect(h.cleanupMutate).toHaveBeenCalledWith("proj-beam", expect.anything());
		await waitFor(() => {
			expect(h.toast).toHaveBeenCalledWith("Worktrees cleaned", "Freed 8 KB in beamcraft.");
		});
	});

	it("terminates one session after a confirmation naming the session and project", async () => {
		const user = userEvent.setup();
		h.workspaces = workspaces();
		h.worktrees = worktrees();
		h.terminateMutate.mockResolvedValue(undefined);
		renderPage();

		await user.click(screen.getByRole("button", { name: "Terminate gate open" }));

		const dialog = await screen.findByRole("dialog");
		expect(dialog.textContent).toContain("Terminate gate open?");
		expect(dialog.textContent).toContain("beamcraft");

		await user.click(within(dialog).getByRole("button", { name: "Terminate selected sessions" }));
		expect(h.terminateMutate).toHaveBeenCalledWith(expect.objectContaining({ id: "s-gate-open" }));
	});

	it("warns before terminating a session that is waiting for the human", async () => {
		const user = userEvent.setup();
		h.workspaces = workspaces();
		h.worktrees = worktrees();
		h.terminateMutate.mockResolvedValue(undefined);
		renderPage();

		await user.click(screen.getByRole("button", { name: "Terminate needs you" }));

		const dialog = await screen.findByRole("dialog");
		expect(dialog.textContent).toContain("waiting for your input");
		expect(dialog.textContent).toContain("silence the question");
	});

	it("terminates a batch after a confirmation listing every affected session", async () => {
		const user = userEvent.setup();
		h.workspaces = workspaces();
		h.worktrees = worktrees();
		h.terminateMutate.mockResolvedValue(undefined);
		renderPage();

		await user.click(screen.getByRole("checkbox", { name: "Select gate open" }));
		await user.click(screen.getByRole("checkbox", { name: "Select needs you" }));
		expect(screen.getByTestId("overview-bulk-bar").textContent).toContain("2 selected");

		await user.click(within(screen.getByTestId("overview-bulk-bar")).getByRole("button", { name: "Terminate" }));

		const dialog = await screen.findByRole("dialog");
		expect(dialog.textContent).toContain("Terminate 2 sessions?");
		expect(dialog.textContent).toContain("gate open — beamcraft");
		expect(dialog.textContent).toContain("needs you — beamcraft");
		// The blocked session in the batch carries the human-input warning.
		expect(dialog.textContent).toContain("waiting for your input");

		await user.click(within(dialog).getByRole("button", { name: "Terminate selected sessions" }));
		await waitFor(() => {
			expect(h.terminateMutate).toHaveBeenCalledTimes(2);
		});
	});

	it("drops filtered-away rows from the batch instead of terminating invisible sessions", async () => {
		const user = userEvent.setup();
		h.workspaces = workspaces();
		h.worktrees = worktrees();
		h.terminateMutate.mockResolvedValue(undefined);
		renderPage();

		await user.click(screen.getByRole("checkbox", { name: "Select gate open" }));
		await user.click(screen.getByRole("checkbox", { name: "Select needs you" }));
		expect(screen.getByTestId("overview-bulk-bar").textContent).toContain("2 selected");

		// Filtering hides one of the two rows: the batch shrinks to what the
		// screen still shows, so Terminate can never reach the hidden session.
		await user.click(screen.getByRole("combobox", { name: "Status" }));
		await user.click(screen.getByRole("option", { name: "Blocked" }));

		expect(screen.getByTestId("overview-bulk-bar").textContent).toContain("1 selected");
		await user.click(within(screen.getByTestId("overview-bulk-bar")).getByRole("button", { name: "Terminate" }));

		const dialog = await screen.findByRole("dialog");
		// One surviving row renders the single-session dialog naming session
		// and project; the filtered-away row is not part of it.
		expect(dialog.textContent).toContain("Terminate needs you?");
		expect(dialog.textContent).toContain("beamcraft");
		expect(dialog.textContent).not.toContain("gate open");

		await user.click(within(dialog).getByRole("button", { name: "Terminate selected sessions" }));
		await waitFor(() => {
			expect(h.terminateMutate).toHaveBeenCalledTimes(1);
		});
		expect(h.terminateMutate).toHaveBeenCalledWith(expect.objectContaining({ id: "s-blocked" }));
	});

	it("selects every visible non-terminated session from the header checkbox", async () => {
		const user = userEvent.setup();
		h.workspaces = workspaces();
		h.worktrees = worktrees();
		renderPage();

		await user.click(screen.getByRole("checkbox", { name: "Select sessions" }));

		// Word-boundary match: "10 selected" contains the substring
		// "0 selected" and must not read as a zero selection.
		expect(screen.getByTestId("overview-bulk-bar").textContent).not.toMatch(/\b0 selected/);
		const bar = screen.getByTestId("overview-bulk-bar").textContent ?? "";
		expect(bar).toMatch(/\bselected/);
		// Terminated rows have no checkbox, so the batch cannot pick them.
		expect(screen.queryByRole("checkbox", { name: "Select dirty archive" })).not.toBeInTheDocument();
	});

	it("scrolls one container when the list overflows, with sticky chrome inside it", () => {
		h.workspaces = workspaces();
		h.worktrees = worktrees();
		const { container } = renderPage();

		// The v2 rework's Radix ScrollArea had no Scrollbar part, which leaves
		// the viewport overflow-y: hidden — the screen rendered fully but
		// nothing could scroll (issue #347). Pin the structural regression:
		// exactly one plain scroll container, no Radix viewport on the screen.
		const scroller = container.querySelector("main")!;
		expect(container.querySelectorAll("[data-radix-scroll-area-viewport]")).toHaveLength(0);
		expect(scroller.className).toContain("overflow-y-auto");
		expect(container.querySelectorAll("main")).toHaveLength(1);

		// jsdom has no layout engine, so simulate the overflow on the box the
		// screen scrolls and check the container accepts a programmatic scroll;
		// the real wheel behavior is verified live in the browser (issue #347
		// acceptance).
		Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 1200 });
		Object.defineProperty(scroller, "clientHeight", { configurable: true, value: 300 });
		Object.defineProperty(scroller, "scrollTop", { configurable: true, value: 0, writable: true });
		expect(scroller.scrollHeight).toBeGreaterThan(scroller.clientHeight);
		scroller.scrollTop = 400;
		expect(scroller.scrollTop).toBe(400);

		// The filter titlebar and each project band header stick inside that
		// same container instead of scrolling away with the rows.
		const header = screen.getByRole("heading", { name: "Overview" }).closest("header")!;
		expect(header.className).toContain("sticky");
		expect(header.className).toContain("top-0");
		const band = screen.getByText("beamcraft").closest("div")!;
		expect(band.className).toContain("sticky");
		expect(band.className).toContain("top-toolbar");
	});

	it("renders the orphan section with warning-marked rows and a kill action", async () => {
		const user = userEvent.setup();
		h.workspaces = workspaces();
		h.worktrees = worktrees();
		h.inventory = inventoryWithOrphans();
		h.processKill.mockResolvedValue({ data: { results: [] }, error: undefined });
		renderPage();

		expect(screen.getByTestId("overview-orphans")).toBeInTheDocument();
		expect(screen.getByTestId("overview-orphans").textContent).toContain("legacy-x · pid 8123");

		await user.click(screen.getByRole("button", { name: "Kill orphan legacy-x" }));
		await waitFor(() => {
			expect(h.processKill).toHaveBeenCalledWith("/api/v1/system/processes/kill", {
				body: { targets: [{ sessionId: "legacy-x", rootPid: 8123, rootLstart: "Mon Sep 14 00:13:02 2026" }] },
			});
		});
	});
});
