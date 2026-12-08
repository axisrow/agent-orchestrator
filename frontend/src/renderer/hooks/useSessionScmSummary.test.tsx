import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, render, renderHook, screen, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { describe, expect, it, vi } from "vitest";
import { PRCardStatusSummary } from "../components/PRSummaryDisplay";
import { apiClient } from "../lib/api-client";
import { PR_FACTS_STALE_MS, prCardPresentation, prFactsStale, sessionPRDisplaySummaries } from "../lib/pr-display";
import type { PullRequestFacts, WorkspaceSession, WorkspaceSummary } from "../types/workspace";
import type { SessionPRSummary } from "./useSessionScmSummary";
import { sessionScmSummaryQueryKey, usePRFactsClock, usePRFactsRefresh, useSessionScmSummary } from "./useSessionScmSummary";
import { workspaceQueryKey } from "./useWorkspaceQuery";

const { listSessionPullRequestsMock, subscribeSessionEventsMock, refreshPostMock } = vi.hoisted(() => ({
	listSessionPullRequestsMock: vi.fn(),
	subscribeSessionEventsMock: vi.fn(),
	refreshPostMock: vi.fn(),
}));

vi.mock("../lib/cloud-cp/stream-bridge", () => ({
	subscribeSessionEventsBridged: subscribeSessionEventsMock,
}));

vi.mock("../lib/cloud-cp/renderer-client", () => ({
	createRendererCloudCpClient: () => ({ listSessionPullRequests: listSessionPullRequestsMock }),
}));

vi.mock("./useSettings", () => ({
	useSettings: () => ({ settings: { cloudControlPlaneUrl: "https://cloud.example.test" } }),
}));

vi.mock("../lib/api-client", () => ({
	apiClient: { GET: vi.fn(async () => ({ data: { prs: [] } })) },
}));

vi.mock("../lib/host-clients", () => ({
	clientForHost: vi.fn(),
	clientForSessionHost: () => ({ POST: refreshPostMock }),
}));

describe("useSessionScmSummary cloud source", () => {
	it.each(["scm.updated", "pull_request.created", "pull_request.claimed"])(
		"refreshes the inspector after %s",
		async (type) => {
			listSessionPullRequestsMock.mockReset().mockResolvedValue({ sessionId: "session-1", pullRequests: [] });
			subscribeSessionEventsMock.mockReset().mockResolvedValue(undefined);
			const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
			const wrapper = ({ children }: { children: ReactNode }) => (
				<QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
			);
			const { unmount } = renderHook(() => useSessionScmSummary("session-1", true, "org-1"), { wrapper });
			await waitFor(() => expect(listSessionPullRequestsMock).toHaveBeenCalledTimes(1));
			await waitFor(() => expect(subscribeSessionEventsMock).toHaveBeenCalledTimes(1));
			const onEvent = subscribeSessionEventsMock.mock.calls[0][0].onEvent;
			act(() => onEvent({ type, sequence: 1 }));
			await waitFor(() => expect(listSessionPullRequestsMock).toHaveBeenCalledTimes(2));
			unmount();
		},
	);

	it("resumes SCM events after the stream closes", async () => {
		listSessionPullRequestsMock.mockReset().mockResolvedValue({ sessionId: "session-1", pullRequests: [] });
		let closeStream: (() => void) | undefined;
		subscribeSessionEventsMock.mockReset()
			.mockImplementationOnce(() => new Promise<void>((resolve) => { closeStream = resolve; }))
			.mockImplementation(() => new Promise<void>(() => undefined));
		const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		const wrapper = ({ children }: { children: ReactNode }) => (
			<QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
		);
		const { unmount } = renderHook(() => useSessionScmSummary("session-1", true, "org-1"), { wrapper });
		await waitFor(() => expect(subscribeSessionEventsMock).toHaveBeenCalledTimes(1));
		act(() => subscribeSessionEventsMock.mock.calls[0][0].onEvent({ type: "scm.updated", sequence: 12 }));
		await waitFor(() => expect(listSessionPullRequestsMock).toHaveBeenCalledTimes(2));
		act(() => closeStream?.());
		await waitFor(() => expect(subscribeSessionEventsMock).toHaveBeenCalledTimes(2), { timeout: 2000 });
		expect(subscribeSessionEventsMock.mock.calls[1][0].after).toBe(12);
		act(() => subscribeSessionEventsMock.mock.calls[1][0].onEvent({ type: "scm.updated", sequence: 13 }));
		await waitFor(() => expect(listSessionPullRequestsMock).toHaveBeenCalledTimes(3));
		unmount();
	});

	it("maps Cloud PR details into the exact local inspector model", async () => {
		listSessionPullRequestsMock.mockResolvedValue({
			sessionId: "session-1",
			pullRequests: [{
				url: "https://api.github.com/repos/acme/widgets/pulls/7",
				htmlUrl: "https://github.com/acme/widgets/pull/7",
				number: 7,
				title: "Cloud details",
				state: "open",
				provider: "github",
				repository: "acme/widgets",
				author: "octocat",
				sourceBranch: "feature",
				targetBranch: "main",
				headSha: "abc123",
				additions: 4,
				deletions: 1,
				changedFiles: 2,
				ci: { state: "passing", failingChecks: [] },
				review: {
					decision: "none",
					hasUnresolvedHumanComments: false,
					unresolvedBy: [],
					reviews: [],
				},
				mergeability: {
					state: "mergeable",
					reasons: [],
					pullRequestUrl: "https://github.com/acme/widgets/pull/7",
					conflictFiles: [],
				},
				updatedAt: "2026-09-22T00:00:00Z",
				observedAt: "2026-09-22T00:00:00Z",
				ciObservedAt: "2026-09-22T00:00:00Z",
				reviewObservedAt: "2026-09-22T00:00:00Z",
			}],
		});
		const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		const wrapper = ({ children }: { children: ReactNode }) => (
			<QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
		);

		const { result } = renderHook(
			() => useSessionScmSummary("session-1", true, "org-1"),
			{ wrapper },
		);

		await waitFor(() => expect(result.current.data?.prs[0]?.title).toBe("Cloud details"));
		expect(result.current.data?.prs[0]).toMatchObject({
			repo: "acme/widgets",
			mergeability: { prUrl: "https://github.com/acme/widgets/pull/7" },
		});
	});
});

describe("useSessionScmSummary facts convergence", () => {
	const prUrl = "https://github.com/acme/app/pull/7";

	const facts = (overrides: Partial<PullRequestFacts> = {}): PullRequestFacts => ({
		url: prUrl,
		number: 7,
		state: "open",
		ci: "passing",
		review: "none",
		mergeability: "mergeable",
		reviewComments: false,
		updatedAt: "2026-11-15T10:00:00Z",
		...overrides,
	});

	const summary = (overrides: Record<string, unknown> = {}) => ({
		url: prUrl,
		htmlUrl: prUrl,
		number: 7,
		title: "Fix it",
		state: "open",
		provider: "github",
		repo: "acme/app",
		author: "ada",
		sourceBranch: "fix/it",
		targetBranch: "main",
		headSha: "abc123",
		additions: 1,
		deletions: 0,
		changedFiles: 1,
		ci: { autoInjectCI: true, state: "passing", failingChecks: [], checks: [] },
		review: { decision: "none", hasUnresolvedHumanComments: false, unresolvedBy: [] },
		mergeability: { state: "mergeable", reasons: [], prUrl, conflictFiles: [] },
		updatedAt: "2026-11-15T10:00:00Z",
		observedAt: "2026-11-15T10:00:00Z",
		...overrides,
	});

	function seedWorkspace(queryClient: QueryClient, prs: PullRequestFacts[]) {
		const workspaces: WorkspaceSummary[] = [{
			id: "ws-1",
			name: "app",
			kind: "single_repo",
			path: "/tmp/app",
			sessions: [{
				id: "sess-1",
				workspaceId: "ws-1",
				workspaceName: "app",
				title: "fix",
				provider: "codex",
				status: "idle",
				updatedAt: "2026-11-15T10:00:00Z",
				prs,
			}],
		}];
		queryClient.setQueryData<WorkspaceSummary[]>(workspaceQueryKey, workspaces);
		return workspaces;
	}

	function serveSummaries(prs: Record<string, unknown>[]) {
		vi.mocked(apiClient.GET).mockImplementation(async (path) => {
			if (path === "/api/v1/sessions/{sessionId}/pr") {
				return { data: { sessionId: "sess-1", prs, linkedPrs: [] } } as never;
			}
			throw new Error(`unexpected GET ${String(path)}`);
		});
	}

	it("invalidates the workspace and the summaries when their gate facts disagree", async () => {
		// The card's query has learned about a changes_requested verdict; the
		// workspace the sidebar zone renders from still says mergeable. One
		// invalidation pulls both to the same answer, with no window focus.
		serveSummaries([summary({
			review: { decision: "changes_requested", hasUnresolvedHumanComments: false, unresolvedBy: [] },
		})]);
		const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		seedWorkspace(queryClient, [facts()]);
		const invalidate = vi.spyOn(queryClient, "invalidateQueries").mockImplementation(async () => undefined);
		const { result } = renderHook(() => useSessionScmSummary("sess-1", true), { wrapper: ({ children }: { children: ReactNode }) => (
			<QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
		) });

		await waitFor(() => expect(result.current.data?.prs[0]?.review.decision).toBe("changes_requested"));
		await waitFor(() => expect(invalidate).toHaveBeenCalledWith({ queryKey: workspaceQueryKey }));
		expect(invalidate).toHaveBeenCalledWith({ queryKey: sessionScmSummaryQueryKey("sess-1", undefined) });
	});

	it("invalidates both queries in the other direction when the workspace facts move first", async () => {
		serveSummaries([summary()]);
		const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		seedWorkspace(queryClient, [facts({ review: "changes_requested" })]);
		const invalidate = vi.spyOn(queryClient, "invalidateQueries").mockImplementation(async () => undefined);
		renderHook(() => useSessionScmSummary("sess-1", true), { wrapper: ({ children }: { children: ReactNode }) => (
			<QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
		) });

		await waitFor(() => {
			expect(invalidate).toHaveBeenCalledWith({ queryKey: workspaceQueryKey });
			expect(invalidate).toHaveBeenCalledWith({ queryKey: sessionScmSummaryQueryKey("sess-1", undefined) });
		});
	});

	it("leaves matched facts alone", async () => {
		serveSummaries([summary()]);
		const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		seedWorkspace(queryClient, [facts()]);
		const invalidate = vi.spyOn(queryClient, "invalidateQueries").mockImplementation(async () => undefined);
		const { result } = renderHook(() => useSessionScmSummary("sess-1", true), { wrapper: ({ children }: { children: ReactNode }) => (
			<QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
		) });

		await waitFor(() => expect(result.current.isSuccess).toBe(true));
		expect(invalidate).not.toHaveBeenCalled();
	});

	it("bounds the sync while the workspace list stays behind", async () => {
		serveSummaries([summary({
			review: { decision: "changes_requested", hasUnresolvedHumanComments: false, unresolvedBy: [] },
		})]);
		const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		seedWorkspace(queryClient, [facts()]);
		const invalidate = vi.spyOn(queryClient, "invalidateQueries").mockImplementation(async () => undefined);
		const { result } = renderHook(() => useSessionScmSummary("sess-1", true), { wrapper: ({ children }: { children: ReactNode }) => (
			<QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
		) });

		await waitFor(() => expect(invalidate).toHaveBeenCalledWith({ queryKey: workspaceQueryKey }));
		// A refetch that still disagrees inside the sync interval waits for the
		// next one instead of hammering both lists.
		await result.current.refetch();
		const syncs = invalidate.mock.calls.filter(([input]) => JSON.stringify((input as { queryKey: unknown[] }).queryKey) === JSON.stringify(workspaceQueryKey)).length;
		expect(syncs).toBe(1);
	});
});

// Issue #394: a draft PR flips to ready on the daemon, the workspace poll
// brings the fresh facts, but the card's summary cache has no poll of its own
// for a local session and no SSE event when the stream is down. The badge on
// the card is drawn from the summary state, so it must follow the facts within
// one poll tick or it stays Draft for minutes.
describe("useSessionScmSummary draft badge timing", () => {
	const prUrl = "https://github.com/acme/app/pull/805";

	// Staleness is judged against the real clock, so the observation stamps
	// stay just-now fresh: the transition timing, not fact age, is under test.
	const observedAt = new Date().toISOString();

	const facts = (state: PullRequestFacts["state"]): PullRequestFacts => ({
		url: prUrl,
		number: 805,
		state,
		// Checks already known and green: the card's priority stack then renders
		// the lifecycle chip (the Draft badge) instead of a checks spinner.
		ci: "passing",
		review: "none",
		mergeability: state === "open" ? "mergeable" : "unknown",
		reviewComments: false,
		updatedAt: observedAt,
	});

	const payload = (state: string) => ({
		url: prUrl,
		htmlUrl: prUrl,
		number: 805,
		title: "Ship it",
		state,
		provider: "github",
		repo: "acme/app",
		author: "ada",
		sourceBranch: "ship/it",
		targetBranch: "main",
		headSha: "abc123",
		additions: 1,
		deletions: 0,
		changedFiles: 1,
		ci: { autoInjectCI: true, state: "passing", failingChecks: [], checks: [] },
		review: { decision: "none", hasUnresolvedHumanComments: false, unresolvedBy: [] },
		mergeability: { state: state === "open" ? "mergeable" : "unknown", reasons: [], prUrl, conflictFiles: [] },
		updatedAt: observedAt,
		observedAt,
	});

	function workspacesFor(prs: PullRequestFacts[]): WorkspaceSummary[] {
		return [{
			id: "ws-1",
			name: "app",
			kind: "single_repo",
			path: "/tmp/app",
			sessions: [{
				id: "sess-1",
				workspaceId: "ws-1",
				workspaceName: "app",
				title: "ship",
				provider: "codex",
				status: "idle",
				updatedAt: observedAt,
				prs,
			}],
		}];
	}

	const cardSession = (prs: PullRequestFacts[]): WorkspaceSession => ({ ...workspacesFor(prs)[0].sessions[0], workspaceName: "app" });

	it("clears the draft badge within one poll tick when the workspace facts move first", async () => {
		// The daemon serves what its store holds, so once the observer has
		// flipped the PR the same endpoint answers the fresh state; the card's
		// problem is that nothing asks it again.
		let served = [payload("draft")];
		vi.mocked(apiClient.GET).mockImplementation(async (path) => {
			if (path === "/api/v1/sessions/{sessionId}/pr") {
				return { data: { sessionId: "sess-1", prs: served, linkedPrs: [] } } as never;
			}
			throw new Error(`unexpected GET ${String(path)}`);
		});
		const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		queryClient.setQueryData<WorkspaceSummary[]>(workspaceQueryKey, workspacesFor([facts("draft")]));
		const wrapper = ({ children }: { children: ReactNode }) => (
			<QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
		);
		const { result } = renderHook(() => useSessionScmSummary("sess-1", true), { wrapper });

		await waitFor(() => expect(result.current.data?.prs[0]?.state).toBe("draft"));
		const draftCard = sessionPRDisplaySummaries(cardSession([facts("draft")]), result.current.data?.prs)[0];
		expect(prCardPresentation(draftCard).primary).toMatchObject({ key: "lifecycle", label: "Draft pull request" });

		// One poll tick later: the workspace cache holds the ready facts. No CDC
		// event, no focus, no remount — the summary cache has to converge.
		served = [payload("open")];
		act(() => {
			queryClient.setQueryData<WorkspaceSummary[]>(workspaceQueryKey, workspacesFor([facts("open")]));
		});
		await waitFor(() => expect(result.current.data?.prs[0]?.state).toBe("open"), { timeout: 1500 });
		const readyCard = sessionPRDisplaySummaries(cardSession([facts("open")]), result.current.data?.prs)[0];
		expect(prCardPresentation(readyCard).primary).toMatchObject({ key: "merge", label: "Ready to merge" });
	});
});

// A tracked PR as the daemon summarizes it; its stamps default to "just seen".
const scmCard = (overrides: Partial<SessionPRSummary> = {}): SessionPRSummary => ({
	url: "https://github.com/acme/app/pull/9",
	htmlUrl: "https://github.com/acme/app/pull/9",
	number: 9,
	title: "Stale card",
	state: "open",
	provider: "github",
	repo: "acme/app",
	author: "ada",
	sourceBranch: "fix/card",
	targetBranch: "main",
	headSha: "abc123",
	additions: 1,
	deletions: 0,
	changedFiles: 1,
	ci: { autoInjectCI: true, state: "passing", failingChecks: [] },
	review: { decision: "none", hasUnresolvedHumanComments: false, unresolvedBy: [] },
	mergeability: { state: "mergeable", reasons: [], prUrl: "https://github.com/acme/app/pull/9", conflictFiles: [] },
	updatedAt: new Date().toISOString(),
	observedAt: new Date().toISOString(),
	lastSeenAt: new Date().toISOString(),
	...overrides,
});

// Issue #403's repro, red-green on a mocked SCM feed: the daemon's facts froze
// for the length of a provider outage while the card kept serving the snapshot
// as live — "Mergeable" with a Merge button, and "Checks running" for 41
// minutes against a provider that had long finished. The card must mark the
// facts' age and must replace the snapshot with fresh facts the moment the
// feed delivers them, within one render tick.
describe("PR card on a mocked SCM feed (issue #403)", () => {
	const frozen = () => new Date(Date.now() - 41 * 60_000).toISOString();

	function serve(prs: SessionPRSummary[]) {
		vi.mocked(apiClient.GET).mockImplementation(async (path) => {
			if (path === "/api/v1/sessions/{sessionId}/pr") {
				return { data: { sessionId: "sess-1", prs, linkedPrs: [] } } as never;
			}
			throw new Error(`unexpected GET ${String(path)}`);
		});
	}

	function CardHarness() {
		const query = useSessionScmSummary("sess-1", true);
		const pr = query.data?.prs[0];
		return pr ? <PRCardStatusSummary pr={pr} /> : null;
	}

	it("marks a stale snapshot as stale and converges to fresh facts in one tick", async () => {
		serve([scmCard({ ci: { autoInjectCI: true, state: "pending", failingChecks: [] }, lastSeenAt: frozen(), observedAt: frozen(), updatedAt: frozen() })]);
		const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		render(
			<QueryClientProvider client={queryClient}>
				<CardHarness />
			</QueryClientProvider>,
		);

		await waitFor(() => expect(screen.getAllByText("Facts 41m old").length).toBeGreaterThan(0));
		expect(screen.queryByText("Mergeable")).not.toBeInTheDocument();
		expect(screen.queryByText(/Next retry in 0s/)).not.toBeInTheDocument();

		serve([scmCard()]);
		await act(async () => {
			await queryClient.refetchQueries({ queryKey: sessionScmSummaryQueryKey("sess-1", undefined), exact: true });
		});
		await waitFor(() => expect(screen.getByText("Mergeable")).toBeInTheDocument());
		expect(screen.queryByText(/Facts \d+[mhd] old/)).not.toBeInTheDocument();
	});
});

// A card left open must not wait for a refetch, an event or a click to notice
// its facts have gone stale: it renders again at the threshold, and once a
// minute after that so the age it names keeps counting.
describe("usePRFactsClock", () => {
	it("renders again when facts age into stale, then each minute while they stay stale", () => {
		vi.useFakeTimers();
		try {
			const pr = scmCard({ lastSeenAt: new Date(Date.now() - PR_FACTS_STALE_MS + 1_000).toISOString() });
			let renders = 0;
			function Status() {
				renders += 1;
				usePRFactsClock([pr]);
				return <output>{prFactsStale(pr) ? "stale" : "fresh"}</output>;
			}
			render(<Status />);
			expect(screen.getByText("fresh")).toBeInTheDocument();

			act(() => { vi.advanceTimersByTime(1_100); });
			expect(screen.getByText("stale")).toBeInTheDocument();
			const atThreshold = renders;
			act(() => { vi.advanceTimersByTime(60_000); });
			expect(renders).toBe(atThreshold + 1);
		} finally {
			vi.useRealTimers();
		}
	});
});

// The one-shot provider peek (#338): a card opened onto stale facts asks the
// daemon once, patches the fresh facts into its cached summaries read-only,
// and lets the workspace list follow. The regression case is the terminated
// session whose PR the provider merged while the stored row still says open.
describe("usePRFactsRefresh", () => {
	const prUrl = "https://github.com/acme/app/pull/1361";
	const old = "2026-08-26T12:00:00Z";

	const staleSummary = (overrides: Partial<SessionPRSummary> = {}): SessionPRSummary => ({
		url: prUrl,
		htmlUrl: prUrl,
		number: 1361,
		title: "Batch ledger",
		state: "open",
		provider: "github",
		repo: "acme/app",
		author: "ada",
		sourceBranch: "fix/ledger",
		targetBranch: "main",
		headSha: "abc123",
		additions: 2,
		deletions: 1,
		changedFiles: 1,
		ci: { autoInjectCI: true, state: "passing", failingChecks: [], checks: [] },
		review: { decision: "none", hasUnresolvedHumanComments: false, unresolvedBy: [] },
		mergeability: { state: "mergeable", reasons: [], prUrl, conflictFiles: [] },
		updatedAt: old,
		observedAt: old,
		lastSeenAt: old,
		...overrides,
	}) as SessionPRSummary;

	function seedCard(queryClient: QueryClient, prs: SessionPRSummary[]) {
		queryClient.setQueryData(sessionScmSummaryQueryKey("sess-1", undefined), { prs, linkedPrs: [] });
	}

	it("peeks once and reconciles a snapshot the provider has already merged", async () => {
		refreshPostMock.mockReset().mockResolvedValue({
			data: {
				ok: true,
				sessionId: "sess-1",
				refreshedAt: "2026-11-15T12:00:00Z",
				prs: [{
					url: prUrl, number: 1361, state: "merged", ci: "passing",
					review: "none", mergeability: "mergeable", updatedAt: "2026-11-15T12:00:00Z",
				}],
			},
		});
		const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		seedCard(queryClient, [staleSummary()]);
		// The workspace facts still say open: the peek must patch them too, or
		// the facts-convergence effect would see the patched summaries disagree
		// with the frozen workspace facts and invalidate both back to stale.
		queryClient.setQueryData<WorkspaceSummary[]>(workspaceQueryKey, [{
			id: "ws-1",
			name: "app",
			kind: "single_repo",
			path: "/tmp/app",
			sessions: [{
				id: "sess-1",
				workspaceId: "ws-1",
				workspaceName: "app",
				title: "fix",
				provider: "codex",
				status: "terminated",
				updatedAt: "2026-11-15T10:00:00Z",
				prs: [{
					url: prUrl, number: 1361, state: "open", ci: "passing",
					review: "none", mergeability: "mergeable", reviewComments: false,
					updatedAt: "2026-08-26T12:00:00Z",
				}],
			}],
		}]);
		const invalidate = vi.spyOn(queryClient, "invalidateQueries").mockImplementation(async () => undefined);
		renderHook(() => usePRFactsRefresh("sess-1", staleSummary(), undefined, true), {
			wrapper: ({ children }: { children: ReactNode }) => <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>,
		});

		await waitFor(() => expect(refreshPostMock).toHaveBeenCalledWith("/api/v1/sessions/{sessionId}/pr/refresh", { params: { path: { sessionId: "sess-1" } } }));
		const cached = queryClient.getQueryData<{ prs: SessionPRSummary[] }>(sessionScmSummaryQueryKey("sess-1", undefined));
		expect(cached?.prs[0]?.state).toBe("merged");
		expect(cached?.prs[0]?.observedAt).toBe("2026-11-15T12:00:00Z");
		// Both caches carry the peek: the workspace session's facts match the
		// patched summaries, so convergence has nothing to reconcile and the
		// patch survives instead of being refetched away.
		const workspaces = queryClient.getQueryData<WorkspaceSummary[]>(workspaceQueryKey);
		expect(workspaces?.[0]?.sessions[0]?.prs[0]?.state).toBe("merged");
		expect(workspaces?.[0]?.sessions[0]?.prs[0]?.updatedAt).toBe("2026-11-15T12:00:00Z");
		expect(invalidate).not.toHaveBeenCalled();
		// One-shot: the effect never asks again while the facts stay put.
		expect(refreshPostMock).toHaveBeenCalledTimes(1);
	});

	it("aligns the comments pair with the summary so a bot thread cannot resurrect the divergence", async () => {
		// The workspace fact counts any author's unresolved comments; the
		// summary's flag is human-only. A frozen session holding an AO thread
		// has fact true / summary false, and leaving that pair alone would keep
		// the convergence effect invalidating both caches away from the peek.
		refreshPostMock.mockReset().mockResolvedValue({
			data: {
				ok: true,
				sessionId: "sess-1",
				refreshedAt: "2026-11-15T12:00:00Z",
				prs: [{
					url: prUrl, number: 1361, state: "open", ci: "passing",
					review: "none", mergeability: "mergeable", updatedAt: "2026-11-15T12:00:00Z",
				}],
			},
		});
		const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		seedCard(queryClient, [staleSummary({
			review: { decision: "none", hasUnresolvedHumanComments: false, unresolvedBy: [] },
		})]);
		queryClient.setQueryData<WorkspaceSummary[]>(workspaceQueryKey, [{
			id: "ws-1",
			name: "app",
			kind: "single_repo",
			path: "/tmp/app",
			sessions: [{
				id: "sess-1",
				workspaceId: "ws-1",
				workspaceName: "app",
				title: "fix",
				provider: "codex",
				status: "terminated",
				updatedAt: "2026-11-15T10:00:00Z",
				prs: [{
					url: prUrl, number: 1361, state: "open", ci: "passing",
					review: "none", mergeability: "mergeable", reviewComments: true,
					updatedAt: "2026-08-26T12:00:00Z",
				}],
			}],
		}]);
		const invalidate = vi.spyOn(queryClient, "invalidateQueries").mockImplementation(async () => undefined);
		renderHook(() => usePRFactsRefresh("sess-1", staleSummary(), undefined, true), {
			wrapper: ({ children }: { children: ReactNode }) => <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>,
		});

		await waitFor(() => expect(refreshPostMock).toHaveBeenCalledTimes(1));
		const workspaces = queryClient.getQueryData<WorkspaceSummary[]>(workspaceQueryKey);
		// The patched fact carries the summary's human-only flag, so the pair
		// agrees and no invalidation fires.
		expect(workspaces?.[0]?.sessions[0]?.prs[0]?.reviewComments).toBe(false);
		expect(invalidate).not.toHaveBeenCalled();
	});

	it("leaves fresh facts and a failed peek alone", async () => {
		refreshPostMock.mockReset().mockRejectedValue(new Error("provider down"));
		const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		// Freshness is judged against the real clock, so the fresh stamp moves
		// with it: a fixed date aged past the staleness threshold and the card
		// started asking, flaking the call count.
		const freshStamp = new Date(Date.now() - 60_000).toISOString();
		const fresh = staleSummary({
			updatedAt: freshStamp,
			observedAt: freshStamp,
			lastSeenAt: freshStamp,
		});
		seedCard(queryClient, [fresh]);
		const invalidate = vi.spyOn(queryClient, "invalidateQueries").mockImplementation(async () => undefined);
		renderHook(() => usePRFactsRefresh("sess-1", fresh, undefined, true), {
			wrapper: ({ children }: { children: ReactNode }) => <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>,
		});
		renderHook(() => usePRFactsRefresh("sess-1", staleSummary(), undefined, true), {
			wrapper: ({ children }: { children: ReactNode }) => <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>,
		});

		await waitFor(() => expect(refreshPostMock).toHaveBeenCalledTimes(1));
		// The fresh card never asked; the stale card's failed peek left its snapshot.
		const cached = queryClient.getQueryData<{ prs: SessionPRSummary[] }>(sessionScmSummaryQueryKey("sess-1", undefined));
		expect(cached?.prs[0]?.state).toBe("open");
		expect(invalidate).not.toHaveBeenCalled();
	});

	// Issue #403: a card left open through a provider outage has to come back
	// by itself. The daemon answers a dead provider with the PR missing, not
	// with an error, and nothing else may refetch a PR that did not change, so
	// a peek that found nothing is looked at again: half a minute later, then
	// backing off, until fresh facts land and the stale spell ends.
	it("looks again on a backoff while the peek keeps missing the PR, and stops once fresh facts land", async () => {
		vi.useFakeTimers({ shouldAdvanceTime: true });
		try {
			refreshPostMock.mockReset().mockResolvedValue({ data: { ok: true, sessionId: "sess-1", refreshedAt: old, prs: [] } });
			const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
			seedCard(queryClient, [staleSummary()]);
			renderHook(() => usePRFactsRefresh("sess-1", staleSummary(), undefined, true), {
				wrapper: ({ children }: { children: ReactNode }) => <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>,
			});

			await waitFor(() => expect(refreshPostMock).toHaveBeenCalledTimes(1));
			await act(async () => { vi.advanceTimersByTime(29_000); });
			expect(refreshPostMock).toHaveBeenCalledTimes(1);
			await act(async () => { vi.advanceTimersByTime(1_100); });
			await waitFor(() => expect(refreshPostMock).toHaveBeenCalledTimes(2));
			await act(async () => { vi.advanceTimersByTime(60_100); });
			await waitFor(() => expect(refreshPostMock).toHaveBeenCalledTimes(3));

			// The provider is back: the next look lands and the card is fresh again.
			const fresh = new Date().toISOString();
			refreshPostMock.mockResolvedValue({
				data: {
					ok: true,
					sessionId: "sess-1",
					refreshedAt: fresh,
					prs: [{ url: prUrl, number: 1361, state: "merged", ci: "passing", review: "none", mergeability: "mergeable", updatedAt: fresh }],
				},
			});
			await act(async () => { vi.advanceTimersByTime(120_100); });
			await waitFor(() => {
				expect(queryClient.getQueryData<{ prs: SessionPRSummary[] }>(sessionScmSummaryQueryKey("sess-1", undefined))?.prs[0]?.state).toBe("merged");
			});
			await act(async () => { vi.advanceTimersByTime(10 * 60_000); });
			expect(refreshPostMock).toHaveBeenCalledTimes(4);
		} finally {
			vi.useRealTimers();
		}
	});
});
