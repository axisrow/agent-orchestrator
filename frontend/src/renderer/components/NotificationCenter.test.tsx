import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { remoteNotificationsQueryKey } from "../hooks/useRemoteNotifications";
import { remoteSessionsQueryKey } from "../hooks/useWorkspaceQuery";
import { refKey } from "../lib/hosts";
import { appI18n } from "../i18n";
import { aoBridge } from "../lib/bridge";
import type { CloudCpNotification } from "../lib/cloud-cp/types";
import {
	applyNotificationsCleared,
	unreadNotificationsQueryKey,
	type NotificationDTO,
	type NotificationListStatus,
	recentNotificationsQueryKey,
	type NotificationsCache,
} from "../lib/notifications";
import { useUiStore } from "../stores/ui-store";
import { NotificationCenter, NotificationRuntime } from "./NotificationCenter";
import { TooltipProvider } from "./ui/tooltip";

const {
	clearAllMock,
	clearOneMock,
	cloudNotificationsMock,
	connectMock,
	fetchNextPageMock,
	markAllMock,
	navigateMock,
	notificationQueryMock,
	paramsMock,
	reapPostMock,
	restoreSessionMock,
	workspaceQueryMock,
} = vi.hoisted(() => ({
	clearAllMock: vi.fn(),
	clearOneMock: vi.fn(),
	cloudNotificationsMock: vi.fn(),
	connectMock: vi.fn(),
	fetchNextPageMock: vi.fn(),
	markAllMock: vi.fn(),
	navigateMock: vi.fn(),
	notificationQueryMock: vi.fn(),
	paramsMock: vi.fn(),
	reapPostMock: vi.fn(),
	restoreSessionMock: vi.fn(),
	workspaceQueryMock: vi.fn(),
}));

const allNotifications: NotificationDTO[] = [
	{
		id: "ntf_2",
		sessionId: "sess-2",
		projectId: "proj-1",
		prUrl: "https://github.com/acme/app/pull/67",
		type: "ready_to_merge",
		title: "Fix checkout totals · PR #67",
		body: "PR from session Checkout flow is ready to merge. CI passed with no blocking review feedback.",
		status: "unread",
		createdAt: "2026-07-21T11:00:00Z",
		target: { kind: "pr", sessionId: "sess-2", prUrl: "https://github.com/acme/app/pull/67" },
	},
	{
		id: "ntf_1",
		sessionId: "sess-1",
		projectId: "proj-1",
		prUrl: "",
		type: "needs_input",
		title: "Checkout flow needs input",
		body: "The agent is waiting for your response.",
		status: "unread",
		createdAt: "2026-07-21T10:00:00Z",
		target: { kind: "session", sessionId: "sess-1" },
	},
	{
		id: "ntf_4",
		sessionId: "sess-4",
		projectId: "proj-1",
		prUrl: "",
		type: "needs_input",
		title: "Docs sweep needs input",
		body: "The agent is still waiting for your response.",
		status: "read",
		createdAt: "2026-07-20T09:00:00Z",
		target: { kind: "session", sessionId: "sess-4" },
	},
	{
		id: "ntf_dead",
		sessionId: "sess-dead",
		projectId: "proj-1",
		prUrl: "",
		// needs_input: an agent is genuinely paused waiting on this session, so a
		// terminated backing session should still require restore before opening.
		type: "needs_input",
		title: "PR #9 merged",
		body: "The agent session has ended.",
		status: "read",
		createdAt: "2026-07-19T09:00:00Z",
		target: { kind: "session", sessionId: "sess-dead" },
	},
];

const unreadNotifications = allNotifications.filter((item) => item.status === "unread");

const cloudNotifications: CloudCpNotification[] = [
	{
		id: "cntf_ready",
		source: "cloud",
		orgId: "org-1",
		projectId: "cproj-1",
		sessionId: "csess-1",
		type: "ready_to_merge",
		title: "Pull request ready to merge",
		body: "acme/cloud#8 is ready to merge.",
		status: "unread",
		createdAt: "2026-07-21T10:30:00Z",
		updatedAt: "2026-07-21T10:30:00Z",
	},
	{
		id: "cntf_gone",
		source: "cloud",
		orgId: "org-1",
		projectId: "cproj-1",
		sessionId: "csess-gone",
		type: "review_feedback",
		title: "Review changes requested",
		body: "acme/cloud#2 has unresolved review feedback.",
		status: "read",
		createdAt: "2026-07-20T12:00:00Z",
		updatedAt: "2026-07-20T12:00:00Z",
	},
];

const cloudMarkAllReadMock = vi.fn();
const cloudMarkReadMock = vi.fn();
const cloudClearAllMock = vi.fn();
const cloudClearOneMock = vi.fn();

function cloudNotificationsResult(items: CloudCpNotification[]) {
	return {
		data: { items, unreadCount: items.filter((item) => item.status === "unread").length },
		items,
		isLoading: false,
		markAllRead: cloudMarkAllReadMock,
		markRead: cloudMarkReadMock,
		clearAll: cloudClearAllMock,
		clearOne: cloudClearOneMock,
	};
}

const emptyCloudResult = cloudNotificationsResult([]);

vi.mock("@tanstack/react-router", () => ({ useNavigate: () => navigateMock, useParams: () => paramsMock() }));

vi.mock("../hooks/useNotificationsQuery", () => ({
	useClearAllNotificationsMutation: () => ({ isPending: false, mutateAsync: clearAllMock }),
	useClearNotificationMutation: () => ({ isPending: false, mutateAsync: clearOneMock, variables: undefined }),
	useMarkAllNotificationsReadMutation: () => ({ isPending: false, mutateAsync: markAllMock }),
	useNotificationsQuery: (status: NotificationListStatus, enabled?: boolean) => notificationQueryMock(status, enabled),
}));

vi.mock("../hooks/useCloudNotifications", () => ({
	useCloudNotifications: (status: "all" | "unread" | "read") => cloudNotificationsMock(status),
}));

vi.mock("../hooks/useRestoreSession", () => ({
	useRestoreSession: () => restoreSessionMock,
}));

const { remoteGet, remoteClient } = vi.hoisted(() => {
	const remoteGet = vi.fn();
	return { remoteGet, remoteClient: vi.fn(() => ({ GET: remoteGet })) };
});
vi.mock("../lib/host-clients", async (importOriginal) => ({
	...await importOriginal<typeof import("../lib/host-clients")>(),
	clientForHost: remoteClient,
}));

vi.mock("../hooks/useWorkspaceQuery", async (importOriginal) => ({
	...await importOriginal<typeof import("../hooks/useWorkspaceQuery")>(),
	useWorkspaceQuery: () => workspaceQueryMock(),
	useRemoteWorkspaces: () => ({ data: [], failedHostIds: [], loadedProjectHostIds: [], loadedSessionHostIds: [], refetch: vi.fn() }),
	workspaceQueryKey: ["workspaces"],
}));

vi.mock("../lib/notifications", async (importOriginal) => ({
	...((await importOriginal()) as object),
	createNotificationsTransport: (...args: unknown[]) => {
		connectMock(...args);
		return { connect: () => undefined };
	},
}));

vi.mock("../lib/api-client", async (importOriginal) => {
	const real = await importOriginal<typeof import("../lib/api-client")>();
	return {
		...real,
		apiClient: { ...real.apiClient, POST: reapPostMock },
	};
});

function renderNotificationCenter(
	queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } }),
) {
	return render(
		<QueryClientProvider client={queryClient}>
			<TooltipProvider>
				<NotificationCenter />
			</TooltipProvider>
		</QueryClientProvider>,
	);
}

async function clickOpen() {
	const trigger = screen.getByRole("button", { name: /unread notifications/ });
	await userEvent.click(trigger);
	await screen.findByRole("dialog", { name: "Notifications" });
	return trigger;
}

// Loud mode (AO_NO_QUIET_NOTIFICATIONS) for one test: the quiet feed keeps
// outcomes and review findings out (fork issue #370), so tests exercising
// those rows run in loud mode, where every backend type renders. afterEach
// restores the setup's quiet default.
function useLoudMode() {
	return vi.spyOn(aoBridge.notifications, "mode").mockResolvedValue(true);
}

function notificationQueryResult(
	status: NotificationListStatus,
	overrides: Partial<{
		hasNextPage: boolean;
		isError: boolean;
		isFetchNextPageError: boolean;
		isFetchingNextPage: boolean;
		isLoading: boolean;
	}> = {},
) {
	const hasNextPage = overrides.hasNextPage ?? false;
	const notifications = status === "unread" ? unreadNotifications : status === "all" ? allNotifications : [];
	return {
		data: {
			pageParams: [""],
			pages: [
				{
					notifications,
					nextCursor: hasNextPage ? "older" : undefined,
					unreadCount: unreadNotifications.length,
					unresolvedCount: 2,
				},
			],
		},
		fetchNextPage: fetchNextPageMock,
		hasNextPage,
		isError: false,
		isFetchNextPageError: false,
		isFetchingNextPage: false,
		isLoading: false,
		...overrides,
	};
}

const stableUnreadQuery = notificationQueryResult("unread");
const stableAllQuery = notificationQueryResult("all");

beforeEach(() => {
	clearAllMock
		.mockReset()
		.mockResolvedValue({ clearId: "clear-1", clearEpoch: "epoch-1", clearSequence: 1, clearedCount: 4 });
	clearOneMock.mockReset().mockResolvedValue(allNotifications[0]);
	cloudMarkAllReadMock.mockReset().mockResolvedValue(undefined);
	cloudMarkReadMock.mockReset().mockResolvedValue(undefined);
	cloudClearAllMock.mockReset().mockResolvedValue(undefined);
	cloudClearOneMock.mockReset().mockResolvedValue(undefined);
	cloudNotificationsMock.mockReset().mockReturnValue(emptyCloudResult);
	connectMock.mockReset();
	paramsMock.mockReset().mockReturnValue({});
	useUiStore.setState({ visibleTerminalKindBySession: {} });
	fetchNextPageMock.mockReset().mockResolvedValue(undefined);
	markAllMock.mockReset().mockResolvedValue(0);
	navigateMock.mockReset();
	restoreSessionMock.mockReset().mockResolvedValue({ status: "success" });
	workspaceQueryMock.mockReset().mockReturnValue({
		data: [
			{
				id: "proj-1",
				name: "acme/app",
				sessions: [
					{ id: "sess-1", isTerminated: false, status: "needs_input", title: "Checkout flow" },
					{ id: "sess-2", isTerminated: false, status: "ready_to_merge", title: "Checkout flow" },
					{ id: "sess-4", isTerminated: false, status: "needs_input", title: "Docs sweep" },
					{ id: "sess-dead", isTerminated: true, status: "terminated", title: "Old PR" },
				],
			},
		],
		isError: false,
		isPending: false,
		isSuccess: true,
		refetch: vi.fn(),
	});
	notificationQueryMock.mockReset().mockImplementation((status: NotificationListStatus) =>
		status === "unread" ? stableUnreadQuery : status === "all" ? stableAllQuery : notificationQueryResult(status),
	);
	vi.spyOn(window, "open").mockImplementation(() => null);
});

// Restore per-test spies (loud-mode overrides, window.open) so the next test
// starts from the setup's quiet default.
afterEach(() => {
	vi.restoreAllMocks();
});

// The runtime tells the transport which session the user is actually watching.
// Being on the session route is not enough: the pane shows one terminal at a
// time, so a shell or reviewer tab hides the agent while the URL is unchanged.
describe("NotificationRuntime", () => {
	function renderRuntime() {
		const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		render(
			<QueryClientProvider client={queryClient}>
				<NotificationRuntime />
			</QueryClientProvider>,
		);
		return connectMock.mock.calls[0][1] as () => string | undefined;
	}

	it("resolves desktop clicks against current sessions without logging stale IDs", () => {
		const client = new QueryClient();
		client.setQueryData(unreadNotificationsQueryKey, notificationQueryResult("all").data);
		client.setQueryData(["workspaces"], [{ id: "moved", sessions: [{ id: "sess-1" }] }]);
		const listen = vi.spyOn(aoBridge.notifications, "onClick");
		render(<QueryClientProvider client={client}><NotificationRuntime /></QueryClientProvider>);
		const click = listen.mock.calls[0][0];
		click("ntf_1");
		expect(navigateMock).toHaveBeenCalledWith({
			to: "/projects/$projectId/sessions/$sessionId",
			params: { projectId: "moved", sessionId: "sess-1" },
		});
		const warn = vi.spyOn(console, "warn").mockImplementation(() => {});
		client.setQueryData(["workspaces"], []);
		click("ntf_1");
		click("private?secret=fixture");
		expect(navigateMock).toHaveBeenCalledTimes(1);
		expect(warn.mock.calls).toEqual([
			["ao.navigation.unavailable", { source: "notification", route: "session", reason: "target-unavailable" }],
			["ao.navigation.unavailable", { source: "notification", route: "session", reason: "stale-reference" }],
		]);
	});

	function remoteClick() {
		const host = "https://fixture.invalid";
		const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity } } });
		client.setQueryData(remoteNotificationsQueryKey(host, "unread"), notificationQueryResult("all").data.pages[0]);
		client.setQueryData(remoteSessionsQueryKey(host), []);
		client.setQueryData(remoteSessionsQueryKey("other"), [{ id: "sess-1", projectId: "unrelated" }]);
		remoteGet.mockReset();
		remoteClient.mockClear();
		useUiStore.setState({ globalToast: null, globalToasts: [] });
		const listen = vi.spyOn(aoBridge.notifications, "onClick");
		render(<QueryClientProvider client={client}><NotificationRuntime /></QueryClientProvider>);
		const click = () => listen.mock.calls[0][0]("remote-notification:" + refKey({ host, id: "ntf_1" }));
		return { click, host };
	}

	it("resolves a new remote desktop target before the next workspace poll", async () => {
		const { click, host } = remoteClick();
		remoteGet.mockResolvedValue({ data: { sessions: [{ id: "sess-1", projectId: "current" }] } });
		click();
		expect(useUiStore.getState().globalToasts).toHaveLength(0);
		await waitFor(() => expect(navigateMock).toHaveBeenCalledWith({
			to: "/host/$hostId/project/$projectId/session/$sessionId",
			params: { hostId: host, projectId: "current", sessionId: "sess-1" },
		}));
		expect(remoteClient).toHaveBeenCalledWith(host);
		expect(remoteGet).toHaveBeenCalledWith("/api/v1/sessions");
		click();
		expect(navigateMock).toHaveBeenCalledTimes(2);
		expect(remoteGet).toHaveBeenCalledTimes(1);
	});

	it("shares the pending remote desktop refresh and navigates only once", async () => {
		const { click } = remoteClick();
		remoteGet.mockResolvedValue({ data: { sessions: [{ id: "sess-1", projectId: "current" }] } });
		click();
		click();
		await waitFor(() => expect(navigateMock).toHaveBeenCalledTimes(1));
		expect(remoteGet).toHaveBeenCalledTimes(1);
	});

	it.each(["deleted", "offline"])("keeps the %s remote desktop target unavailable after refresh", async (state) => {
		const { click } = remoteClick();
		if (state === "deleted") remoteGet.mockResolvedValue({ data: { sessions: [] } });
		else remoteGet.mockRejectedValue(new Error("offline fixture"));
		click();
		await waitFor(() => expect(useUiStore.getState().globalToast?.title).toBe("Session unavailable"));
		expect(remoteGet).toHaveBeenCalledTimes(1);
		expect(navigateMock).not.toHaveBeenCalled();
	});

	it("reports the session while its agent terminal is the one on screen", () => {
		paramsMock.mockReturnValue({ sessionId: "sess-1" });
		useUiStore.setState({ visibleTerminalKindBySession: { "sess-1": "worker" } });

		expect(renderRuntime()()).toBe("sess-1");
	});

	it.each(["shell", "reviewer"] as const)("reports nothing while a %s terminal covers the agent", (kind) => {
		paramsMock.mockReturnValue({ sessionId: "sess-1" });
		useUiStore.setState({ visibleTerminalKindBySession: { "sess-1": kind } });

		expect(renderRuntime()()).toBeUndefined();
	});

	it("reports nothing off a session route", () => {
		paramsMock.mockReturnValue({});
		useUiStore.setState({ visibleTerminalKindBySession: { "sess-1": "worker" } });

		expect(renderRuntime()()).toBeUndefined();
	});

	// The transport connects once and outlives navigation, so the getter has to
	// read live state rather than close over the value it was created with.
	it("tracks tab switches without reconnecting the stream", () => {
		paramsMock.mockReturnValue({ sessionId: "sess-1" });
		useUiStore.setState({ visibleTerminalKindBySession: { "sess-1": "worker" } });
		const getVisibleAgentSessionId = renderRuntime();

		useUiStore.setState({ visibleTerminalKindBySession: { "sess-1": "shell" } });
		expect(getVisibleAgentSessionId()).toBeUndefined();

		useUiStore.setState({ visibleTerminalKindBySession: { "sess-1": "worker" } });
		expect(getVisibleAgentSessionId()).toBe("sess-1");
		expect(connectMock).toHaveBeenCalledTimes(1);
	});
});

describe("NotificationCenter", () => {
	it("subscribes to workspace metadata only while the panel is open", async () => {
		renderNotificationCenter();

		expect(workspaceQueryMock).not.toHaveBeenCalled();
		await clickOpen();
		expect(workspaceQueryMock).toHaveBeenCalledTimes(1);
	});

	it("uses the compact topbar bell and unread badge sizing", () => {
		renderNotificationCenter();
		const trigger = screen.getByRole("button", { name: /unread notifications/ });
		const bell = trigger.querySelector("svg");
		const badge = trigger.querySelector("span");

		expect(bell?.classList.contains("size-icon-base")).toBe(true);
		expect(badge?.classList.contains("h-3")).toBe(true);
		expect(badge?.classList.contains("min-w-3")).toBe(true);
		expect(badge?.classList.contains("text-[7px]")).toBe(true);
	});

	it("keeps a read decision on an older page when the quiet bell closes (#618)", async () => {
		const client = new QueryClient();
		const decision = allNotifications.find((row) => row.id === "ntf_4")!;
		const outcome = { ...allNotifications[0], status: "read" as const };
		client.setQueryData<NotificationsCache>(recentNotificationsQueryKey, {
			pageParams: ["", "older", "oldest"],
			pages: [
				{ notifications: [outcome], nextCursor: "older", unreadCount: 0, unresolvedCount: 1 },
				{ notifications: [decision], nextCursor: "oldest", unreadCount: 0, unresolvedCount: 1 },
				{ notifications: [{ ...outcome, id: "old" }], unreadCount: 0, unresolvedCount: 1 },
			],
		});
		notificationQueryMock.mockImplementation((status: NotificationListStatus) => ({
			...notificationQueryResult(status),
			data: status === "all" ? client.getQueryData(recentNotificationsQueryKey) : undefined,
		}));
		renderNotificationCenter(client);
		await clickOpen();
		expect(screen.getByText(decision.title)).toBeInTheDocument();
		await userEvent.keyboard("{Escape}");
		await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());

		expect(screen.getByRole("button", { name: "1 unread notifications" })).toBeInTheDocument();
		expect(client.getQueryData<NotificationsCache>(recentNotificationsQueryKey)?.pageParams).toEqual(["", "older"]);
		await clickOpen();
		expect(screen.getByText(decision.title)).toBeInTheDocument();
	});

	it("opens once on click without a hover/focus remount and dismisses outside", async () => {
		renderNotificationCenter();
		const trigger = screen.getByRole("button", { name: /unread notifications/ });
		fireEvent.mouseEnter(trigger);
		fireEvent.focus(trigger);
		expect(screen.queryByRole("dialog", { name: "Notifications" })).not.toBeInTheDocument();

		await clickOpen();

		expect(screen.queryByText(/last 7 days/i)).not.toBeInTheDocument();
		fireEvent.pointerDown(document.body);
		await waitFor(() => expect(screen.queryByRole("dialog", { name: "Notifications" })).not.toBeInTheDocument());
	});

	it("supports tab navigation inside the panel and restores focus to the bell", async () => {
		renderNotificationCenter();
		const trigger = screen.getByRole("button", { name: /unread notifications/ });
		trigger.focus();
		await userEvent.keyboard("{Enter}");

		const panel = await screen.findByRole("dialog", { name: "Notifications" });
		expect(panel).toContainElement(document.activeElement as HTMLElement | null);
		await userEvent.keyboard("{Escape}");
		await waitFor(() => expect(trigger).toHaveFocus());
	});

	it("shows one paginated list of all notifications without Unread/All tabs", async () => {
		renderNotificationCenter();
		await clickOpen();

		const panel = within(screen.getByRole("dialog", { name: "Notifications" }));
		expect(panel.getByRole("list")).toHaveClass("board-scrollbar", "overflow-y-auto");
		expect(panel.queryByRole("tab", { name: "Unread" })).not.toBeInTheDocument();
		expect(panel.queryByRole("tab", { name: "All" })).not.toBeInTheDocument();
		expect(panel.queryByText("Unseen")).not.toBeInTheDocument();
		expect(panel.queryByText("Unresolved")).not.toBeInTheDocument();

		const rows = panel.getAllByRole("listitem");
		// The ready_to_merge row (ntf_2) stays out of the quiet feed (fork
		// issue #370); the decision rows render newest first.
		expect(rows.map((row) => row.textContent)).toEqual([
			expect.stringContaining("Checkout flow needs input"),
			expect.stringContaining("Docs sweep needs input"),
			expect.stringContaining("PR #9 merged"),
		]);
	});

	it("clears notification history from the panel header", async () => {
		renderNotificationCenter();
		await clickOpen();

		await userEvent.click(screen.getByRole("button", { name: "Clear all" }));

		expect(clearAllMock).toHaveBeenCalledTimes(1);
	});

	it("keeps the row's Open session tooltip off its action buttons", async () => {
		renderNotificationCenter();
		await clickOpen();

		const localClear = screen.getByRole("button", { name: "Clear notification: Checkout flow needs input" });
		expect(localClear.closest("[title='Open session']")).not.toBeNull();
		expect(localClear).toHaveAttribute("title", "");
		expect(screen.getByRole("button", { name: "Restore session" })).toHaveAttribute("title", "");
	});

	it("clears one notification without opening its session", async () => {
		renderNotificationCenter();
		await clickOpen();

		await userEvent.click(screen.getByRole("button", { name: "Clear notification: Checkout flow needs input" }));

		expect(clearOneMock).toHaveBeenCalledWith(expect.objectContaining({ id: "ntf_1" }));
		expect(navigateMock).not.toHaveBeenCalled();
	});

	it("allows other notifications to clear while one delete is pending", async () => {
		let resolveFirst: (notification: NotificationDTO) => void = () => undefined;
		let resolveSecond: (notification: NotificationDTO) => void = () => undefined;
		const firstDelete = new Promise<NotificationDTO>((resolve) => {
			resolveFirst = resolve;
		});
		const secondDelete = new Promise<NotificationDTO>((resolve) => {
			resolveSecond = resolve;
		});
		clearOneMock.mockReturnValueOnce(firstDelete).mockReturnValueOnce(secondDelete);
		renderNotificationCenter();
		await clickOpen();

		const first = screen.getByRole("button", { name: "Clear notification: Checkout flow needs input" });
		const second = screen.getByRole("button", { name: "Clear notification: Docs sweep needs input" });
		await userEvent.click(first);

		expect(first).toBeDisabled();
		expect(second).toBeEnabled();
		await userEvent.click(second);
		expect(clearOneMock).toHaveBeenCalledTimes(2);
		expect(first).toBeDisabled();
		expect(second).toBeDisabled();

		resolveSecond(allNotifications[2]);
		await waitFor(() => expect(second).toBeEnabled());
		expect(first).toBeDisabled();

		resolveFirst(allNotifications[1]);
		await waitFor(() => expect(first).toBeEnabled());
	});

	it("keeps the row visible and reports a failed single clear", async () => {
		clearOneMock.mockRejectedValueOnce(new Error("single clear failed"));
		renderNotificationCenter();
		await clickOpen();

		await userEvent.click(screen.getByRole("button", { name: "Clear notification: Checkout flow needs input" }));

		expect(await screen.findByText("single clear failed")).toBeInTheDocument();
		expect(screen.getByText("Checkout flow needs input")).toBeInTheDocument();
	});

	it("keeps the panel contents when clear-all fails", async () => {
		clearAllMock.mockRejectedValueOnce(new Error("clear failed"));
		renderNotificationCenter();
		await clickOpen();

		await userEvent.click(screen.getByRole("button", { name: "Clear all" }));

		expect(await screen.findByText("clear failed")).toBeInTheDocument();
		expect(screen.getByText("Checkout flow needs input")).toBeInTheDocument();
	});

	// Opening acknowledges loaded unread ids only, so later unread pages stay
	// fetchable and highlighted when they appear in the all-list. An unresolved
	// needs_input row is exempt (fork issue #376): seeing the panel is not
	// answering the agent, so the row keeps lighting the bell until the
	// backend resolves it.
	it("acknowledges loaded unread ids on open, except pending input, and keeps showing them highlighted", async () => {
		renderNotificationCenter();
		await clickOpen();

		expect(markAllMock.mock.calls[0][0]).toEqual(["ntf_2"]);
		expect(screen.queryByRole("button", { name: "Mark all notifications read" })).not.toBeInTheDocument();
		expect(screen.queryByRole("button", { name: "Mark notification read" })).not.toBeInTheDocument();
		expect(screen.getByText("Checkout flow needs input")).toBeInTheDocument();
		expect(screen.getByText("Checkout flow needs input").className).toContain("font-medium");
		// The ready_to_merge row is acknowledged on open but stays out of the
		// quiet feed (fork issue #370).
		expect(screen.queryByLabelText("Fix checkout totals · PR #67")).not.toBeInTheDocument();
		expect(screen.getByText("Docs sweep needs input").className).not.toContain("font-medium");
	});

	// Read parity (fork issue #376): the quiet feed is the decision inbox. A
	// row whose issue resolved and that has been read has nothing left to
	// decide and stops persisting; a resolved row never read stays lit while
	// unread, and a read row whose decision is still live stays listed.
	it("retires read resolved rows from the quiet feed and keeps live decisions listed", async () => {
		const handled: NotificationDTO = {
			id: "ntf_handled",
			sessionId: "sess-5",
			projectId: "proj-1",
			prUrl: "",
			type: "needs_input",
			title: "Handled prompt needs input",
			body: "The input arrived hours ago.",
			status: "read",
			resolvedAt: "2026-07-21T12:00:00Z",
			createdAt: "2026-07-21T08:00:00Z",
			target: { kind: "session", sessionId: "sess-5" },
		};
		const resolvedUnseen: NotificationDTO = {
			...handled,
			id: "ntf_resolved_unseen",
			sessionId: "sess-6",
			title: "Resolved but unseen needs input",
			status: "unread",
			createdAt: "2026-07-21T09:00:00Z",
			target: { kind: "session", sessionId: "sess-6" },
		};
		notificationQueryMock.mockImplementation((status: NotificationListStatus) =>
			status === "all"
				? {
						...stableAllQuery,
						data: {
							pageParams: [""],
							pages: [{
								notifications: [handled, resolvedUnseen, ...allNotifications],
								nextCursor: undefined,
								unreadCount: 2,
								unresolvedCount: 2,
							}],
						},
					}
				: notificationQueryResult(status),
		);
		renderNotificationCenter();
		await clickOpen();

		expect(screen.queryByText("Handled prompt needs input")).not.toBeInTheDocument();
		expect(screen.queryByText("Resolved but unseen needs input")).not.toBeInTheDocument();
		expect(screen.getByText("Docs sweep needs input")).toBeInTheDocument();
	});

	it("retries mark-read after a transient failure without closing the panel", async () => {
		markAllMock.mockRejectedValueOnce(new Error("network down")).mockResolvedValueOnce(1);
		renderNotificationCenter();
		await clickOpen();

		expect(await screen.findByText("network down")).toBeInTheDocument();
		expect(markAllMock).toHaveBeenCalledTimes(1);

		await userEvent.click(screen.getByRole("button", { name: "Retry" }));

		await waitFor(() => expect(markAllMock).toHaveBeenCalledTimes(2));
		expect(markAllMock.mock.calls[1][0]).toEqual(["ntf_2"]);
		await waitFor(() => expect(screen.queryByText("network down")).not.toBeInTheDocument());
		expect(screen.getByText("Checkout flow needs input").className).toContain("font-medium");
	});

	it("keeps later unread pages highlighted when they load after open", async () => {
		useLoudMode();
		const laterUnread: NotificationDTO = {
			id: "ntf_later",
			sessionId: "sess-1",
			projectId: "proj-1",
			prUrl: "",
			// A later-page row the open-path can acknowledge: needs_input would be
			// exempt while its agent waits (fork issue #376), so this page-ack
			// mechanic is pinned with an ackable decision class.
			type: "stuck_delivery",
			title: "Later unread needs input",
			body: "Still waiting after the first page.",
			status: "unread",
			createdAt: "2026-07-18T09:00:00Z",
			target: { kind: "session", sessionId: "sess-1" },
		};
		const allState = {
			pages: [
				{
					notifications: allNotifications,
					nextCursor: "older" as string | undefined,
					unreadCount: 3,
					unresolvedCount: 2,
				},
			],
		};
		fetchNextPageMock.mockImplementation(async () => {
			allState.pages = [
				{
					notifications: allNotifications,
					nextCursor: "older",
					unreadCount: 3,
					unresolvedCount: 2,
				},
				{
					notifications: [laterUnread],
					nextCursor: undefined,
					unreadCount: 3,
					unresolvedCount: 2,
				},
			];
		});
		// The unread cache only holds the first page; the later row arrives
		// through the all list and is acknowledged as soon as it renders.
		const unreadPage = {
			notifications: unreadNotifications,
			nextCursor: "older-unread",
			unreadCount: 3,
			unresolvedCount: 2,
		};
		const unreadQuery = {
			...notificationQueryResult("unread", { hasNextPage: true }),
			data: {
				pageParams: [""],
				pages: [unreadPage],
			},
		};
		// The mocked hook renders this static fixture, so mirror what
		// markAllCachedNotificationsRead really does — flip acknowledged rows to
		// read — instead of decrementing a server tally.
		markAllMock.mockImplementation(async (ids: string[]) => {
			unreadPage.notifications = unreadPage.notifications.map((item) =>
				ids.includes(item.id) && item.status === "unread" ? { ...item, status: "read" as const } : item,
			);
			return ids.length;
		});
		const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });

		notificationQueryMock.mockImplementation((status: NotificationListStatus) => {
			if (status === "unread") return unreadQuery;
			return {
				data: {
					pageParams: allState.pages.map((_, index) => (index === 0 ? "" : "older")),
					pages: allState.pages,
				},
				fetchNextPage: fetchNextPageMock,
				hasNextPage: allState.pages.length < 2,
				isError: false,
				isFetchNextPageError: false,
				isFetchingNextPage: false,
				isLoading: false,
			};
		});

		const view = render(
			<QueryClientProvider client={queryClient}>
				<TooltipProvider>
					<NotificationCenter />
				</TooltipProvider>
			</QueryClientProvider>,
		);
		await clickOpen();
		expect(markAllMock.mock.calls[0][0]).toEqual(["ntf_2"]);
		// Only the pending ntf_1 counts after the open (fork issue #376): ntf_2
		// was acknowledged, and the later page has not loaded yet.
		await waitFor(() => expect(screen.getByRole("button", { name: /1 unread notification/ })).toBeInTheDocument());
		markAllMock.mockClear();

		const list = screen.getByRole("list");
		Object.defineProperties(list, {
			clientHeight: { configurable: true, value: 420 },
			scrollHeight: { configurable: true, value: 600 },
			scrollTop: { configurable: true, value: 130 },
		});
		fireEvent.scroll(list);
		await waitFor(() => expect(fetchNextPageMock).toHaveBeenCalled());

		view.rerender(
			<QueryClientProvider client={queryClient}>
				<TooltipProvider>
					<NotificationCenter />
				</TooltipProvider>
			</QueryClientProvider>,
		);

		expect(await screen.findByText("Later unread needs input")).toHaveClass("font-medium");
		await waitFor(() => expect(markAllMock).toHaveBeenCalledWith(["ntf_later"]));
		// The acked later page goes quiet; only the pending needs_input row
		// still counts (fork issue #376).
		await waitFor(() => expect(screen.getByRole("button", { name: /1 unread notification/ })).toBeInTheDocument());
	});
	it("surfaces a failed all-list load instead of claiming success", async () => {
		notificationQueryMock.mockImplementation((status: NotificationListStatus) =>
			status === "all"
				? { ...notificationQueryResult(status, { isError: true }), data: undefined }
				: notificationQueryResult(status),
		);
		renderNotificationCenter();
		await userEvent.click(screen.getByRole("button", { name: /notifications/i }));

		expect(await screen.findByText("Could not load notifications.")).toBeInTheDocument();
		expect(screen.queryByText("No notifications yet.")).not.toBeInTheDocument();
	});

	it("shows the empty state when the all list loaded with nothing", async () => {
		notificationQueryMock.mockImplementation((status: NotificationListStatus) => ({
			...notificationQueryResult(status),
			data: { pageParams: [""], pages: [{ notifications: [], unreadCount: 0, unresolvedCount: 0 }] },
		}));
		renderNotificationCenter();
		await userEvent.click(screen.getByRole("button", { name: /notifications/i }));

		expect(await screen.findByText("No notifications yet.")).toBeInTheDocument();
		expect(screen.getByRole("button", { name: "Clear all" })).toBeDisabled();
	});

	it("surfaces a failed refresh over an unrelated cached empty page", async () => {
		notificationQueryMock.mockImplementation((status: NotificationListStatus) => ({
			...notificationQueryResult(status, { isError: status === "all" }),
			data: { pageParams: [""], pages: [{ notifications: [], unreadCount: 0, unresolvedCount: 0 }] },
		}));
		renderNotificationCenter();
		await userEvent.click(screen.getByRole("button", { name: /notifications/i }));

		expect(await screen.findByText("Could not load notifications.")).toBeInTheDocument();
		expect(screen.queryByText("No notifications yet.")).not.toBeInTheDocument();
	});

	it("keeps the confirmed empty state when a background refresh fails after clear", async () => {
		notificationQueryMock.mockImplementation((status: NotificationListStatus) => ({
			...notificationQueryResult(status, { isError: status === "all" }),
			data: { pageParams: [""], pages: [{ notifications: [], unreadCount: 0, unresolvedCount: 0 }] },
		}));
		const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		applyNotificationsCleared(queryClient, {
			clearId: "clear-1",
			clearEpoch: "epoch-1",
			clearSequence: 1,
		});
		renderNotificationCenter(queryClient);
		await userEvent.click(screen.getByRole("button", { name: /notifications/i }));

		expect(await screen.findByText("No notifications yet.")).toBeInTheDocument();
		expect(screen.queryByText("Could not load notifications.")).not.toBeInTheDocument();
	});

	it("navigates to the session from anywhere on the row, including the body text", async () => {
		renderNotificationCenter();
		await clickOpen();

		await userEvent.click(screen.getByText("The agent is waiting for your response."));
		expect(navigateMock).toHaveBeenCalledWith({
			to: "/projects/$projectId/sessions/$sessionId",
			params: { projectId: "proj-1", sessionId: "sess-1" },
		});
	});

	it("uses the current project after a session moves", async () => {
		const workspace = workspaceQueryMock();
		workspaceQueryMock.mockReturnValue({ ...workspace, data: [{ ...workspace.data[0], id: "moved" }] });
		renderNotificationCenter();
		await clickOpen();
		await userEvent.click(screen.getByText("The agent is waiting for your response."));
		expect(navigateMock).toHaveBeenCalledWith({
			to: "/projects/$projectId/sessions/$sessionId",
			params: { projectId: "moved", sessionId: "sess-1" },
		});
	});

	it("does not open a session that has no project and explains why", async () => {
		const projectless: NotificationDTO = {
			id: "ntf_projectless",
			sessionId: "standalone-1",
			projectId: "",
			prUrl: "",
			type: "needs_input",
			title: "Standalone notes needs input",
			body: "The agent is still waiting for your response.",
			status: "unread",
			createdAt: "2026-07-21T09:30:00Z",
			target: { kind: "session", sessionId: "standalone-1" },
		};
		notificationQueryMock.mockImplementation((status: NotificationListStatus) =>
			status === "all"
				? {
					...stableAllQuery,
					data: {
						pageParams: [""],
						pages: [{
							notifications: [projectless, ...allNotifications],
							nextCursor: undefined,
							unreadCount: 3,
							unresolvedCount: 3,
						}],
					},
				}
				: notificationQueryResult(status),
		);
		useUiStore.setState({ globalToast: null, globalToasts: [], globalToastSequence: 0 });
		renderNotificationCenter();
		await clickOpen();

		await userEvent.click(screen.getByText("Standalone notes needs input"));
		expect(navigateMock).not.toHaveBeenCalled();
		expect(screen.getByText("Standalone notes needs input").closest('[role="button"]')).toBeNull();
		expect(screen.getByText("Session unavailable")).toBeInTheDocument();
		try {
			await act(() => appI18n.changeLanguage("ru"));
			expect(screen.getByText("Сессия недоступна")).toBeInTheDocument();
		} finally {
			await act(() => appI18n.changeLanguage("en"));
		}
	});

	// The PR-row mechanics below exercise a ready_to_merge row, which the quiet
	// feed keeps out (fork issue #370), so they run in loud mode.
	it("opens the session from the non-link portion of a PR row title", async () => {
		useLoudMode();
		renderNotificationCenter();
		await clickOpen();

		await userEvent.click(screen.getByLabelText("Fix checkout totals · PR #67"));
		expect(window.open).not.toHaveBeenCalled();
		expect(navigateMock).toHaveBeenCalledWith({
			to: "/projects/$projectId/sessions/$sessionId",
			params: { projectId: "proj-1", sessionId: "sess-2" },
		});
	});

	it("opens the linked PR number in the system browser without opening the session", async () => {
		useLoudMode();
		const openExternal = vi.spyOn(aoBridge.app, "openExternal").mockResolvedValue(undefined);
		renderNotificationCenter();
		await clickOpen();

		await userEvent.click(screen.getByRole("link", { name: "Open PR #67" }));

		expect(openExternal).toHaveBeenCalledWith("https://github.com/acme/app/pull/67");
		expect(navigateMock).not.toHaveBeenCalled();
		openExternal.mockRestore();
	});

	it("lets Enter on the nested PR link act on the link without opening the session", async () => {
		useLoudMode();
		const openExternal = vi.spyOn(aoBridge.app, "openExternal").mockResolvedValue(undefined);
		renderNotificationCenter();
		await clickOpen();

		screen.getByRole("link", { name: "Open PR #67" }).focus();
		await userEvent.keyboard("{Enter}");

		expect(openExternal).toHaveBeenCalledWith("https://github.com/acme/app/pull/67");
		expect(navigateMock).not.toHaveBeenCalled();
		openExternal.mockRestore();
	});

	it("shows the PR title prominently and does not repeat the session name in metadata", async () => {
		useLoudMode();
		renderNotificationCenter();
		await clickOpen();

		const title = screen.getByLabelText("Fix checkout totals · PR #67");
		const row = title.closest('[role="listitem"]');
		expect(row).not.toBeNull();
		expect(row).toHaveTextContent("acme/app");
		expect(row?.textContent?.match(/Checkout flow/g)).toHaveLength(1);
	});

	it("normalizes legacy ready notifications without rewriting stored history", async () => {
		useLoudMode(); // The quiet feed keeps ready_to_merge out (fork issue #370).
		const legacyReady = {
			...allNotifications[0],
			title: "Checkout flow is ready to merge",
			body: "CI passed with no blocking review feedback.",
		};
		notificationQueryMock.mockImplementation((status: NotificationListStatus) => ({
			...notificationQueryResult(status),
			data: {
				pageParams: [""],
				pages: [
					{
						notifications: [legacyReady],
						unreadCount: 1,
						unresolvedCount: 1,
					},
				],
			},
		}));
		// A legacy ready_to_merge row renders normalized in loud mode, without
		// rewriting the stored record.
		renderNotificationCenter();
		await userEvent.click(screen.getByRole("button", { name: "Notifications" }));
		await screen.findByRole("dialog", { name: "Notifications" });
		expect(screen.getByLabelText("PR #67 is ready to merge")).toBeInTheDocument();
		expect(
			screen.getByText(
				"PR from session Checkout flow is ready to merge. CI passed with no blocking review feedback.",
			),
		).toBeInTheDocument();
		expect(screen.queryByText("Checkout flow is ready to merge")).not.toBeInTheDocument();
	});

	it("opens the session with the keyboard from a focused row", async () => {
		renderNotificationCenter();
		await clickOpen();

		const row = within(screen.getByRole("dialog", { name: "Notifications" })).getAllByRole("button", {
			name: /Checkout flow needs input/,
		})[0];
		row.focus();
		await userEvent.keyboard("{Enter}");

		expect(navigateMock).toHaveBeenCalledWith({
			to: "/projects/$projectId/sessions/$sessionId",
			params: { projectId: "proj-1", sessionId: "sess-1" },
		});
	});

	it("opens retained history without restoring when the project is no longer listed", async () => {
		useLoudMode(); // Quiet mode hides read, resolved rows.
		workspaceQueryMock.mockReturnValue({ data: [], isSuccess: true, isError: false, refetch: vi.fn() });
		const retained = { ...allNotifications[3], resolvedAt: "2026-07-19T10:00:00Z" };
		notificationQueryMock.mockImplementation((status: NotificationListStatus) => status === "all" ? {
			...stableAllQuery,
			data: { pageParams: [""], pages: [{ notifications: [retained], unreadCount: 0, unresolvedCount: 0 }] },
		} : notificationQueryResult(status));
		renderNotificationCenter();
		await userEvent.click(screen.getByRole("button", { name: /notifications/i }));
		expect(screen.queryByRole("button", { name: "Restore session" })).not.toBeInTheDocument();
		await userEvent.click(await screen.findByText(retained.body));
		expect(navigateMock).toHaveBeenCalledWith({
			to: "/projects/$projectId/sessions/$sessionId",
			params: { projectId: retained.projectId, sessionId: retained.sessionId },
		});
		expect(restoreSessionMock).not.toHaveBeenCalled();
	});

	it("does not open unresolved history with only a stale saved project", async () => {
		useLoudMode();
		workspaceQueryMock.mockReturnValue({ data: [], isSuccess: true, isError: false, refetch: vi.fn() });
		const unresolved = allNotifications[3];
		notificationQueryMock.mockImplementation((status: NotificationListStatus) => status === "all" ? {
			...stableAllQuery,
			data: { pageParams: [""], pages: [{ notifications: [unresolved], unreadCount: 0, unresolvedCount: 1 }] },
		} : notificationQueryResult(status));
		renderNotificationCenter();
		await userEvent.click(screen.getByRole("button", { name: /notifications/i }));
		const body = await screen.findByText(unresolved.body);
		const row = body.closest<HTMLElement>('[role="listitem"]')!;
		await userEvent.click(body);
		expect(within(row).getByText("Session unavailable")).toBeInTheDocument();
		expect(navigateMock).not.toHaveBeenCalled();
		expect(restoreSessionMock).not.toHaveBeenCalled();
	});

	it("does not open terminated sessions from the row and restores them instead", async () => {
		renderNotificationCenter();
		await clickOpen();

		await userEvent.click(screen.getByText("The agent session has ended."));
		expect(navigateMock).not.toHaveBeenCalled();
		expect(restoreSessionMock).not.toHaveBeenCalled();

		await userEvent.click(screen.getByRole("button", { name: "Restore session" }));
		await waitFor(() => expect(restoreSessionMock).toHaveBeenCalledWith("sess-dead"));
		expect(navigateMock).toHaveBeenCalledWith({
			to: "/projects/$projectId/sessions/$sessionId",
			params: { projectId: "proj-1", sessionId: "sess-dead" },
		});
	});

	// A PR outcome describes work that already finished — there's no paused
	// agent to resume, so a terminated session behind one should stay directly
	// viewable instead of gated behind restore. The quiet feed keeps
	// ready_to_merge out (fork issue #370), so this runs in loud mode.
	it("opens a terminated session directly for a PR-outcome notification, with no restore option", async () => {
		useLoudMode();
		notificationQueryMock.mockImplementation((status: NotificationListStatus) =>
			status === "all"
				? {
						...notificationQueryResult(status),
						data: {
							pageParams: [""],
							pages: [
								{
									notifications: [
										{
											id: "ntf_dead_pr",
											sessionId: "sess-dead",
											projectId: "proj-1",
											prUrl: "https://github.com/acme/app/pull/9",
											type: "ready_to_merge",
											title: "PR #9 is ready to merge",
											body: "The agent session has ended.",
											status: "read",
											createdAt: "2026-07-19T09:00:00Z",
											target: { kind: "session", sessionId: "sess-dead" },
										},
									],
									unreadCount: 0,
									unresolvedCount: 0,
								},
							],
						},
					}
				: notificationQueryResult(status),
		);
		renderNotificationCenter();
		await clickOpen();

		expect(screen.queryByRole("button", { name: "Restore session" })).not.toBeInTheDocument();

		// A known session title rewrites the ready_to_merge body (notificationCopy).
		await userEvent.click(screen.getByText("PR from session Old PR is ready to merge. CI passed with no blocking review feedback."));
		expect(restoreSessionMock).not.toHaveBeenCalled();
		expect(navigateMock).toHaveBeenCalledWith({
			to: "/projects/$projectId/sessions/$sessionId",
			params: { projectId: "proj-1", sessionId: "sess-dead" },
		});
	});

	it("does not open sessions while workspace facts are still loading", async () => {
		workspaceQueryMock.mockReturnValue({
			data: undefined,
			isError: false,
			isPending: true,
			isSuccess: false,
			refetch: vi.fn(),
		});
		renderNotificationCenter();
		await clickOpen();

		await userEvent.click(screen.getByText("The agent is waiting for your response."));
		expect(navigateMock).not.toHaveBeenCalled();
		expect(screen.queryByRole("button", { name: "Restore session" })).not.toBeInTheDocument();
	});

	it("does not treat terminated sessions as live when the workspace query fails", async () => {
		const refetch = vi.fn();
		workspaceQueryMock.mockReturnValue({
			data: undefined,
			isError: true,
			isPending: false,
			isSuccess: false,
			refetch,
		});
		renderNotificationCenter();
		await clickOpen();

		expect(screen.getByText("Could not load sessions. Restore and open may be unavailable.")).toBeInTheDocument();

		await userEvent.click(screen.getByText("The agent is waiting for your response."));
		expect(navigateMock).not.toHaveBeenCalled();
		await userEvent.click(screen.getByText("The agent session has ended."));
		expect(navigateMock).not.toHaveBeenCalled();
		expect(screen.queryByRole("button", { name: "Restore session" })).not.toBeInTheDocument();

		await userEvent.click(screen.getByRole("button", { name: "Retry" }));
		expect(refetch).toHaveBeenCalledTimes(1);
	});

	it("loads earlier history near the end of the scroll viewport", async () => {
		notificationQueryMock.mockImplementation((status: NotificationListStatus) =>
			notificationQueryResult(status, { hasNextPage: true }),
		);
		renderNotificationCenter();
		await clickOpen();

		const list = screen.getByRole("list");
		Object.defineProperties(list, {
			clientHeight: { configurable: true, value: 420 },
			scrollHeight: { configurable: true, value: 600 },
			scrollTop: { configurable: true, value: 130 },
		});
		fireEvent.scroll(list);

		expect(fetchNextPageMock).toHaveBeenCalledTimes(1);
	});

	it("offers a retry when loading earlier notifications fails", async () => {
		notificationQueryMock.mockImplementation((status: NotificationListStatus) =>
			notificationQueryResult(status, {
				hasNextPage: true,
				isError: true,
				isFetchNextPageError: true,
			}),
		);
		renderNotificationCenter();
		await clickOpen();

		expect(screen.getByText("Couldn’t load earlier notifications.")).toBeInTheDocument();
		await userEvent.click(screen.getByRole("button", { name: "Retry" }));
		expect(fetchNextPageMock).toHaveBeenCalledTimes(1);
	});

	it("shows the full notification body instead of clamping it", async () => {
		renderNotificationCenter();
		await clickOpen();

		expect(screen.getByText("The agent is waiting for your response.")).not.toHaveClass("line-clamp-2");
	});
});

// Fork issues #283 and #370: the quiet bell panel is an inbox for the user's
// decisions and failures, so PR/review outcomes and review findings stay out
// of the feed while the decision classes stay listed. Loud mode restores the
// full feed.
describe("NotificationCenter quiet feed", () => {
	const informationalRows: NotificationDTO[] = [
		{
			id: "ntf_merged",
			sessionId: "sess-5",
			projectId: "proj-1",
			prUrl: "https://github.com/acme/app/pull/71",
			type: "pr_merged",
			title: "PR #71 merged",
			body: "Merged with a squash.",
			status: "unread",
			createdAt: "2026-07-21T12:00:00Z",
			target: { kind: "pr", sessionId: "sess-5", prUrl: "https://github.com/acme/app/pull/71" },
		},
		{
			id: "ntf_review_ok",
			sessionId: "sess-6",
			projectId: "proj-1",
			prUrl: "https://github.com/acme/app/pull/72",
			type: "review_completed",
			title: "Review complete for PR #72 — approved",
			body: "The AO reviewer approved the pull request.",
			status: "unread",
			createdAt: "2026-07-21T12:05:00Z",
			target: { kind: "pr", sessionId: "sess-6", prUrl: "https://github.com/acme/app/pull/72" },
		},
		{
			id: "ntf_closed",
			sessionId: "sess-7",
			projectId: "proj-1",
			prUrl: "https://github.com/acme/app/pull/73",
			type: "pr_closed_unmerged",
			title: "PR #73 closed without merging",
			body: "The pull request was closed.",
			status: "read",
			createdAt: "2026-07-21T12:10:00Z",
			target: { kind: "pr", sessionId: "sess-7", prUrl: "https://github.com/acme/app/pull/73" },
		},
		{
			id: "ntf_died",
			sessionId: "sess-8",
			projectId: "proj-1",
			prUrl: "",
			type: "delivery_died",
			title: "Report delivery died",
			body: "The stuck delivery group was retired as stale.",
			status: "unread",
			createdAt: "2026-07-21T12:15:00Z",
			target: { kind: "session", sessionId: "sess-8" },
		},
		// PR outcomes and review findings need no owner decision (fork issue
		// #370): the workers address review findings on their own.
		{
			id: "ntf_rtm",
			sessionId: "sess-9",
			projectId: "proj-1",
			prUrl: "https://github.com/acme/app/pull/74",
			type: "ready_to_merge",
			title: "PR #74 is ready to merge",
			body: "CI passed with no blocking review feedback.",
			status: "unread",
			createdAt: "2026-07-21T12:20:00Z",
			target: { kind: "pr", sessionId: "sess-9", prUrl: "https://github.com/acme/app/pull/74" },
		},
		{
			id: "ntf_rcr",
			sessionId: "sess-10",
			projectId: "proj-1",
			prUrl: "https://github.com/acme/app/pull/75",
			type: "review_changes_requested",
			title: "Review found changes for PR #75",
			body: "The AO reviewer requested changes.",
			status: "unread",
			createdAt: "2026-07-21T12:25:00Z",
			target: { kind: "pr", sessionId: "sess-10", prUrl: "https://github.com/acme/app/pull/75" },
		},
	];

	function queryWith(rows: NotificationDTO[]) {
		return (status: NotificationListStatus) =>
			status === "all"
				? {
						data: {
							pageParams: [""],
							pages: [
								{
									notifications: rows,
									nextCursor: undefined,
									unreadCount: rows.filter((item) => item.status === "unread").length,
									unresolvedCount: 2,
								},
							],
						},
						fetchNextPage: fetchNextPageMock,
						hasNextPage: false,
						isError: false,
						isFetchNextPageError: false,
						isFetchingNextPage: false,
						isLoading: false,
					}
				: notificationQueryResult(status);
	}

	it("restores only the read approval and clears it on resolution without removing delivery history (#618)", async () => {
		const history: NotificationDTO[] = [
			{ ...allNotifications[1], type: "delivery_died", id: "dead", status: "read",
				title: "Report delivery died", body: "Superseded by a newer prompt" },
			{ ...allNotifications[1], type: "stuck_delivery", id: "routing",
				title: "Report delivery is failing", body: "No active orchestrator, zero attempts" },
			{ ...allNotifications[1], id: "approval", status: "read",
				title: "Approve deployment", body: "Deployment cannot proceed without approval." },
		];
		const original = structuredClone(history);
		function load(rows: NotificationDTO[]) {
			notificationQueryMock.mockImplementation((status: NotificationListStatus) =>
				queryWith(status === "all" ? rows : rows.filter((item) => item.status === "unread"))("all"));
			return renderNotificationCenter();
		}
		const first = load(history);
		expect(screen.getByRole("button", { name: "1 unread notifications" })).toBeInTheDocument();
		await clickOpen();
		expect(screen.getAllByRole("listitem")).toHaveLength(1);
		expect(screen.getByText("Approve deployment")).toBeInTheDocument();
		first.unmount();
		const refreshed = load(structuredClone(history));
		await clickOpen();
		expect(screen.getByText("Approve deployment")).toBeInTheDocument();
		refreshed.unmount();
		load(history.map((item) => item.id === "approval" ? { ...item, resolvedAt: "2026-12-25T12:00:00Z" } : item));
		expect(screen.queryByRole("button", { name: /unread notifications/ })).not.toBeInTheDocument();
		await userEvent.click(screen.getByRole("button", { name: "Notifications" }));
		expect(await screen.findByText("No notifications yet.")).toBeInTheDocument();
		expect(history).toEqual(original);
		expect(clearOneMock).not.toHaveBeenCalled();
		expect(clearAllMock).not.toHaveBeenCalled();
	});

	it("keeps informational outcomes and review findings out of the quiet feed and the bell count steady", async () => {
		notificationQueryMock.mockImplementation(queryWith([...allNotifications, ...informationalRows]));
		renderNotificationCenter();
		await clickOpen();

		expect(screen.getByText("Checkout flow needs input")).toBeInTheDocument();
		expect(screen.queryByText("Report delivery died")).not.toBeInTheDocument();
		// Outcomes and review findings stay out of the feed (fork issue #370),
		// including the ready_to_merge row of the default fixture (ntf_2).
		expect(screen.queryByLabelText("Fix checkout totals · PR #67")).not.toBeInTheDocument();
		expect(screen.queryByLabelText("PR #71 merged")).not.toBeInTheDocument();
		expect(screen.queryByLabelText("Review complete for PR #72 — approved")).not.toBeInTheDocument();
		expect(screen.queryByLabelText("PR #73 closed without merging")).not.toBeInTheDocument();
		expect(screen.queryByLabelText("PR #74 is ready to merge")).not.toBeInTheDocument();
		expect(screen.queryByLabelText("Review found changes for PR #75")).not.toBeInTheDocument();
		// The informational unread rows never reach the counter: the badge still
		// counts all three pending input rows, including read ones.
		expect(screen.getByRole("button", { name: "3 unread notifications" })).toBeInTheDocument();
	});

	// Fork issue #451: the badge counts the unread query while the feed lists
	// the all query's loaded pages, and the quiet hide-list can strip those
	// pages down to zero counted rows — a pending needs_input row deeper than
	// pagination then holds the bell lit over an empty panel. The unread
	// source feeds the panel directly, so the invariant holds: unreadCount ⊆
	// visible feed rows.
	it("shows a pending needs_input row the badge counts even when the loaded pages hold only hidden rows", async () => {
		const deepRow: NotificationDTO = {
			id: "ntf_deep",
			sessionId: "sess-11",
			projectId: "proj-1",
			prUrl: "",
			type: "needs_input",
			title: "Deep session needs input",
			body: "Waiting deeper than the loaded pages.",
			status: "unread",
			createdAt: "2026-07-21T09:00:00Z",
			target: { kind: "session", sessionId: "sess-11" },
		};
		// A day's worth of quiet-hidden outcomes filling the first page — none
		// of them counts toward the bell.
		const wave = informationalRows.filter((row) => row.type !== "delivery_died");
		notificationQueryMock.mockImplementation((status: NotificationListStatus) =>
			status === "unread"
				? {
						...notificationQueryResult(status),
						data: {
							pageParams: [""],
							pages: [{ notifications: [deepRow], nextCursor: undefined, unreadCount: 1, unresolvedCount: 1 }],
						},
					}
				: { ...queryWith(wave)(status), hasNextPage: true },
		);
		renderNotificationCenter();
		await clickOpen();

		expect(screen.getByRole("button", { name: "1 unread notifications" })).toBeInTheDocument();
		expect(screen.getByText("Deep session needs input")).toBeInTheDocument();
		expect(screen.queryByText("No notifications yet.")).not.toBeInTheDocument();
		const rowTitles = within(screen.getByRole("list")).getAllByRole("listitem").map((row) => row.textContent);
		for (const counted of [deepRow]) {
			expect(rowTitles.some((title) => title?.includes(counted.title))).toBe(true);
		}
		for (const row of wave) {
			expect(rowTitles.some((title) => title?.includes(row.title))).toBe(false);
		}
	});

	it("lists every type again in loud mode", async () => {
		useLoudMode();
		notificationQueryMock.mockImplementation(queryWith([...allNotifications, ...informationalRows]));
		renderNotificationCenter();
		await clickOpen();

		expect(screen.getByLabelText("PR #71 merged")).toBeInTheDocument();
		expect(screen.getByLabelText("Review complete for PR #72 — approved")).toBeInTheDocument();
		expect(screen.getByLabelText("PR #73 closed without merging")).toBeInTheDocument();
		expect(screen.getByLabelText("PR #74 is ready to merge")).toBeInTheDocument();
		expect(screen.getByLabelText("Review found changes for PR #75")).toBeInTheDocument();
		expect(screen.getByText("Report delivery died")).toBeInTheDocument();
	});
});

describe("NotificationCenter cloud rows", () => {
	const cloudResult = cloudNotificationsResult(cloudNotifications);

	beforeEach(() => {
		cloudNotificationsMock.mockReturnValue(cloudResult);
		workspaceQueryMock.mockReturnValue({
			data: [
				{
					id: "proj-1",
					name: "acme/app",
					sessions: [
						{ id: "cloud:csess-gone", isTerminated: false, status: "working", title: "Local prefixed ID" },
						{ id: "csess-gone", isTerminated: false, status: "working", title: "Unrelated local session" },
						{ id: "sess-1", isTerminated: false, status: "needs_input", title: "Checkout flow" },
						{ id: "sess-2", isTerminated: false, status: "ready_to_merge", title: "Checkout flow" },
						{ id: "sess-4", isTerminated: false, status: "needs_input", title: "Docs sweep" },
						{ id: "sess-dead", isTerminated: true, status: "terminated", title: "Old PR" },
					],
				},
				{
					id: "cproj-1",
					name: "acme/cloud",
					kind: "cloud",
					sessions: [{ id: "csess-1", isTerminated: false, status: "working", title: "Cloud checkout" }],
				},
			],
			isError: false,
			isPending: false,
			isSuccess: true,
			refetch: vi.fn(),
		});
	});

	// The cloud fixtures are ready_to_merge and review_feedback rows, which the
	// quiet feed keeps out (fork issue #370), so the row-mechanics tests run in
	// loud mode, where every type renders.
	it("interleaves cloud rows by time with a Cloud tag, meta line, and clear action", async () => {
		useLoudMode();
		renderNotificationCenter();
		await clickOpen();

		const rows = within(screen.getByRole("list")).getAllByRole("listitem");
		expect(rows.map((row) => row.getAttribute("data-notification-source") ?? "local")).toEqual([
			"local",
			"cloud",
			"local",
			"cloud",
			"local",
			"local",
		]);
		const cloudRow = rows[1];
		expect(within(cloudRow).getByText("Cloud")).toBeInTheDocument();
		expect(within(cloudRow).getByText("acme/cloud")).toBeInTheDocument();
		expect(within(cloudRow).getByText("Cloud checkout")).toBeInTheDocument();
		expect(within(cloudRow).getByRole("button", { name: "Clear notification: Pull request ready to merge" })).toBeInTheDocument();
	});

	it("opens the cloud session through its project route", async () => {
		useLoudMode();
		renderNotificationCenter();
		await clickOpen();

		await userEvent.click(screen.getByText("acme/cloud#8 is ready to merge."));
		expect(navigateMock).toHaveBeenCalledWith({
			to: "/projects/$projectId/sessions/$sessionId",
			params: { projectId: "cproj-1", sessionId: "csess-1" },
		});
	});

	it("does not open a deleted cloud session through an unrelated local session with the same ID", async () => {
		useLoudMode();
		renderNotificationCenter();
		await clickOpen();

		await userEvent.click(screen.getByText("acme/cloud#2 has unresolved review feedback."));
		expect(navigateMock).not.toHaveBeenCalled();
	});

	it("clears one cloud row without opening its session", async () => {
		useLoudMode();
		renderNotificationCenter();
		await clickOpen();

		const cloudRow = screen.getByText("acme/cloud#8 is ready to merge.").closest("[role='listitem']") as HTMLElement;
		await userEvent.click(within(cloudRow).getByRole("button", { name: /^Clear notification/ }));
		expect(cloudClearOneMock).toHaveBeenCalledWith(cloudNotifications[0]);
		expect(navigateMock).not.toHaveBeenCalled();
	});

	it("clears local and cloud notifications together", async () => {
		renderNotificationCenter();
		await clickOpen();

		await userEvent.click(screen.getByRole("button", { name: "Clear all" }));
		expect(clearAllMock).toHaveBeenCalledTimes(1);
		expect(cloudClearAllMock).toHaveBeenCalledTimes(1);
	});

	it("acknowledges exactly the loaded unread cloud rows when the panel opens", async () => {
		renderNotificationCenter();
		await clickOpen();

		await waitFor(() => expect(cloudMarkReadMock).toHaveBeenCalledWith(["cntf_ready"]));
		expect(cloudMarkReadMock).toHaveBeenCalledTimes(1);
		expect(cloudMarkAllReadMock).not.toHaveBeenCalled();
	});

	// Quiet feed keeps cloud outcomes and review findings out (fork issue
	// #370): neither ready row renders, and the badge counts only needs_input.
	it("keeps cloud outcomes and review findings out of the quiet feed", async () => {
		renderNotificationCenter();
		await clickOpen();

		expect(screen.queryByText("acme/cloud#8 is ready to merge.")).not.toBeInTheDocument();
		expect(screen.queryByText("acme/cloud#2 has unresolved review feedback.")).not.toBeInTheDocument();
		expect(screen.getByRole("button", { name: "3 unread notifications" })).toBeInTheDocument();
	});

	it("rings the bell for pending decisions including read rows", () => {
		renderNotificationCenter();

		// ntf_2 (ready_to_merge) and the cloud ready row never reach the badge:
		// only the three needs_input rows count.
		expect(screen.getByRole("button", { name: "3 unread notifications" })).toBeInTheDocument();
	});

	it("rings the bell for every unread row in loud mode", async () => {
		useLoudMode();
		renderNotificationCenter();

		// AO_NO_QUIET_NOTIFICATIONS restores the upstream behavior: the routine
		// local ready_to_merge row and the unread cloud row count too.
		await waitFor(() => expect(screen.getByRole("button", { name: "3 unread notifications" })).toBeInTheDocument());
	});

	it("still clears local history when it failed to load", async () => {
		useLoudMode(); // The cloud fixture rows stay out of the quiet feed (#370).
		notificationQueryMock.mockImplementation((status: NotificationListStatus) =>
			status === "all"
				? { ...notificationQueryResult(status, { isError: true }), data: undefined, isSuccess: false, refetch: vi.fn() }
				: notificationQueryResult(status),
		);
		renderNotificationCenter();
		await clickOpen();

		await userEvent.click(screen.getByRole("button", { name: "Clear all" }));
		expect(clearAllMock).toHaveBeenCalledTimes(1);
		expect(cloudClearAllMock).toHaveBeenCalledTimes(1);
	});

	describe("with a cloud row older than all loaded local history", () => {
		const olderCloud: CloudCpNotification = {
			...cloudNotifications[1],
			id: "cntf_old",
			body: "acme/cloud#1 was merged.",
			type: "pr_merged",
			createdAt: "2026-07-18T09:00:00Z",
			updatedAt: "2026-07-18T09:00:00Z",
		};
		const withOlder = cloudNotificationsResult([...cloudNotifications, olderCloud]);

		it("holds it back while older local pages remain", async () => {
			useLoudMode();
			cloudNotificationsMock.mockReturnValue(withOlder);
			notificationQueryMock.mockImplementation((status: NotificationListStatus) =>
				status === "all" ? notificationQueryResult(status, { hasNextPage: true }) : notificationQueryResult(status),
			);
			renderNotificationCenter();
			await clickOpen();

			expect(screen.getByText("acme/cloud#2 has unresolved review feedback.")).toBeInTheDocument();
			expect(screen.queryByText("acme/cloud#1 was merged.")).not.toBeInTheDocument();
		});

		it("shows it once local history is exhausted", async () => {
			useLoudMode();
			cloudNotificationsMock.mockReturnValue(withOlder);
			renderNotificationCenter();
			await clickOpen();

			const rows = within(screen.getByRole("list")).getAllByRole("listitem");
			expect(within(rows[rows.length - 1]).getByText("acme/cloud#1 was merged.")).toBeInTheDocument();
		});

		// Quiet mode: a row the bell counts is not held back by the local
		// pagination window — the badge must not point at a row the feed
		// hides (fork issue #451).
		it("shows a bell-counted cloud row older than the local window", async () => {
			const olderSignal: CloudCpNotification = {
				...cloudNotifications[1],
				id: "cntf_old_signal",
				type: "needs_input",
				title: "Cloud sweep needs input",
				body: "acme/cloud#1 is waiting for your response.",
				status: "unread",
				createdAt: "2026-07-18T09:00:00Z",
				updatedAt: "2026-07-18T09:00:00Z",
			};
			cloudNotificationsMock.mockReturnValue(cloudNotificationsResult([...cloudNotifications, olderSignal]));
			notificationQueryMock.mockImplementation((status: NotificationListStatus) =>
				status === "all" ? notificationQueryResult(status, { hasNextPage: true }) : notificationQueryResult(status),
			);
			renderNotificationCenter();
			await clickOpen();

			expect(screen.getByText("acme/cloud#1 is waiting for your response.")).toBeInTheDocument();
			// All three local decisions and the cloud decision count.
			expect(screen.getByRole("button", { name: "4 unread notifications" })).toBeInTheDocument();
		});
	});

	it("waits for local history before showing cloud rows", async () => {
		notificationQueryMock.mockImplementation((status: NotificationListStatus) =>
			status === "all"
				? { ...notificationQueryResult(status, { isLoading: true }), data: undefined }
				: notificationQueryResult(status),
		);
		renderNotificationCenter();
		await clickOpen();

		expect(screen.getByText("Loading notifications…")).toBeInTheDocument();
		expect(screen.queryByText("acme/cloud#8 is ready to merge.")).not.toBeInTheDocument();
		expect(screen.getByRole("button", { name: "Clear all" })).toBeDisabled();
	});

	it("keeps a local load failure visible next to cloud rows", async () => {
		useLoudMode();
		const refetch = vi.fn();
		notificationQueryMock.mockImplementation((status: NotificationListStatus) =>
			status === "all"
				? { ...notificationQueryResult(status, { isError: true }), data: undefined, refetch }
				: notificationQueryResult(status),
		);
		renderNotificationCenter();
		await clickOpen();

		expect(screen.getByText("Could not load notifications.")).toBeInTheDocument();
		expect(screen.getByText("acme/cloud#8 is ready to merge.")).toBeInTheDocument();
		await userEvent.click(screen.getByRole("button", { name: "Retry" }));
		expect(refetch).toHaveBeenCalledTimes(1);
	});

	// The orphan_workers report is the one notification with a decision: Allow
	// reaps the trees and clears the row; the X beside it stays the deny.
	it("allows the orphan report by reaping and clearing the row", async () => {
		const orphan: NotificationDTO = {
			id: "ntf_orphan",
			sessionId: "sess-dead",
			projectId: "proj-1",
			prUrl: "",
			type: "orphan_workers",
			title: "Orphaned worker processes found",
			body: "1 orphaned worker process tree of terminated sessions: dead-1. Allow to kill them; dismiss to keep them until the next start.",
			status: "read",
			createdAt: "2026-07-18T09:00:00Z",
			target: { kind: "session", sessionId: "sess-dead" },
		};
		notificationQueryMock.mockImplementation((status: NotificationListStatus) => {
			const result = notificationQueryResult(status);
			if (status === "all") {
				result.data.pages[0].notifications = [...result.data.pages[0].notifications, orphan];
			}
			return result;
		});
		reapPostMock.mockResolvedValue({ data: { sessions: ["dead-1"], killed: 1 }, error: undefined });
		renderNotificationCenter();
		await clickOpen();

		const row = screen.getByText("Orphaned worker processes found").closest("[role='listitem']") as HTMLElement;
		await userEvent.click(within(row).getByRole("button", { name: "Kill orphaned processes" }));
		await waitFor(() => expect(reapPostMock).toHaveBeenCalledWith("/api/v1/system/orphan-workers/reap"));
		await waitFor(() => expect(clearOneMock).toHaveBeenCalledWith(orphan));

		reapPostMock.mockResolvedValue({ data: undefined, error: { body: { code: "PROCESS_SCAN_FAILED" } } });
		await userEvent.click(within(row).getByRole("button", { name: "Kill orphaned processes" }));
		await screen.findByText("Could not kill orphaned processes");
	});
});
