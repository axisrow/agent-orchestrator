// Issue 433 regression: one-off React error #185 (maximum update depth
// exceeded) on session_view, build 0.10.261209 (main 785945f52a, with the
// #424 facts-age cards), 2026-12-11. The minified stack decodes to
// setRef → Array.map → setRef inside the createLucideIcon vendor chunk —
// @radix-ui/react-compose-refs machinery bundled beside the icons — followed
// by app components in the index chunk.
//
// Same class as issue 400: a composed callback ref whose identity changes on
// every render makes React detach and reattach it on every commit, and every
// detach/attach re-dispatches each composed member with null/node. The #401
// pin fixed @radix-ui/react-popper only. The same unstable inline-lambda
// composition still ships in the other primitives the session surface
// mounts: react-dismissable-layer (under every open menu/popover/select),
// react-focus-scope (dialogs), react-select (open content/items) and
// react-scroll-area (scrollable session panes) — each composing an inline
// `(node) => setXxx(node)` whose identity churns per render.
//
// The churn alone bounces: every commit re-dispatches setXxx(null) then
// setXxx(node), the pair collapses to the same state and React bails out —
// so the crash is one-off, needing #424's re-render pump (useSessionScmSummary
// refetch bursts, the per-minute facts clock) to nest the dispatch chains
// past React's 50-update limit in the shipped renderer. Neither the nesting
// nor the burst is reproducible under vitest's dev-React scheduler, so this
// suite pins the mechanism directly instead:
//
// - the composition check (the popper-ref-churn pattern from issue 400)
//   fails while any mounted primitive carries the unstable inline lambda;
// - the stress probe mounts the session surface (inspector with a PR facts
//   card, an open app-family select whose lucide icons remount per tick) and
//   drives a 40-refresh facts burst in one task, counting how often React
//   re-dispatches the select content's composed ref. With the unstable
//   composition the count grows twice per refresh; with the stable one the
//   ref attaches once and never churns. Both outcomes are deterministic.
import { createRequire } from "node:module";
import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, render, screen } from "@testing-library/react";
import { Component, useState, type ReactNode } from "react";
import { flushSync } from "react-dom";
import { CheckIcon } from "lucide-react";
import { Select as SelectPrimitive } from "radix-ui";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { SessionInspector } from "./SessionInspector";
import { SelectItem, SelectValue } from "./ui/select";
import { TooltipProvider } from "./ui/tooltip";
import { sessionScmSummaryQueryKey } from "../hooks/useSessionScmSummary";
import { agentReadiness } from "../test/agent-readiness-fixtures";
import type { PullRequestFacts, WorkspaceSession } from "../types/workspace";

const { getMock, navigateMock, patchMock, putMock, postMock } = vi.hoisted(() => ({
	getMock: vi.fn(),
	navigateMock: vi.fn(),
	patchMock: vi.fn(),
	putMock: vi.fn(),
	postMock: vi.fn(),
}));

vi.mock("@tanstack/react-router", () => ({
	useNavigate: () => navigateMock,
}));

vi.mock("../lib/preview-mode", () => ({
	usesPreviewWorkspaceData: false,
}));

vi.mock("../lib/api-client", () => ({
	apiClient: {
		GET: getMock,
		PATCH: patchMock,
		POST: postMock,
		PUT: putMock,
	},
	getApiBaseUrl: () => "http://127.0.0.1:3001",
	hasTrustedApiBaseUrl: () => false,
	subscribeApiBaseUrl: () => () => {},
	apiErrorMessage: (error: unknown, fallback = "Request failed") => {
		if (error instanceof Error) return error.message;
		if (typeof error === "object" && error !== null && "message" in error) {
			return String((error as { message: unknown }).message);
		}
		return fallback;
	},
}));

vi.mock("../lib/host-clients", async (importOriginal) => ({
	...await importOriginal<typeof import("../lib/host-clients")>(),
	clientForSessionHost: () => ({ GET: getMock, POST: postMock, PATCH: patchMock, PUT: putMock }),
	clientForHost: () => ({ GET: getMock, POST: postMock, PATCH: patchMock, PUT: putMock }),
}));

function mockCommonGets() {
	getMock.mockImplementation(async (path: string) => {
		if (path === "/api/v1/agents/readiness") {
			const agents = ["claude-code", "codex", "opencode-v2"].map((id) => agentReadiness(id));
			return { data: { agents } };
		}
		if (path === "/api/v1/agents/{agent}/models") {
			return {
				data: {
					agentId: "unknown",
					selectionMode: "text",
					models: [],
					allowCustom: false,
					source: "manual",
					fetchedAt: "2026-08-30T00:00:00Z",
					stale: false,
				},
				error: undefined,
			};
		}
		if (path === "/api/v1/sessions/{sessionId}/workspace/manifest") {
			return { data: { sessionId: "sess-1", files: [], truncated: false }, error: undefined };
		}
		if (path === "/api/v1/sessions/{sessionId}/reviews") {
			return { data: { reviewerHandleId: "", reviewerActivityState: undefined, reviews: [] } };
		}
		return { data: undefined };
	});
}

const freshIso = new Date().toISOString();

const pr = (n: number): PullRequestFacts => ({
	url: `https://example.com/pr/${n}`,
	number: n,
	state: "open",
	ci: "passing",
	review: "approved",
	mergeability: "mergeable",
	reviewComments: false,
	updatedAt: freshIso,
});

const session = (prs: PullRequestFacts[]): WorkspaceSession => ({
	id: "sess-1",
	workspaceId: "ws-1",
	workspaceName: "my-app",
	title: "do the thing",
	provider: "claude-code",
	kind: "worker",
	branch: "feat/ns",
	status: "review_pending",
	updatedAt: freshIso,
	autoInjectReview: true,
	autoInjectCI: true,
	prs,
});

class CrashBoundary extends Component<{ children: ReactNode }, { error: Error | null }> {
	state = { error: null as Error | null };
	static getDerivedStateFromError(error: Error) {
		return { error };
	}
	render() {
		if (this.state.error) return null;
		return this.props.children;
	}
}

// The session_view stand-in: a mounted inspector with a live PR facts card,
// plus an open select whose lucide icons remount on every facts tick (`key`
// includes the tick, mirroring the list-reorder remounts of a facts churn).
// The content is the app's own installed radix primitive — the same module
// graph the app's ui/select.tsx renders — with a spy callback ref where the
// popper-style compose chain re-dispatches.
function SessionSurface({ tick, contentRef }: { tick: number; contentRef: (node: unknown) => void }) {
	return (
		<>
			<SessionInspector session={session([pr(7)])} />
			<SelectPrimitive.Root open defaultValue="claude-code">
				<SelectPrimitive.Trigger aria-label="Pick harness">
					<SelectValue />
				</SelectPrimitive.Trigger>
				<SelectPrimitive.Portal>
					<SelectPrimitive.Content position="popper" ref={contentRef}>
						{["claude-code", "codex", "opencode-v2"].map((id) => (
							<SelectItem key={`${tick % 2}-${id}`} value={id}>
								{id}
								<CheckIcon data-testid={`icon-${id}`} />
							</SelectItem>
						))}
					</SelectPrimitive.Content>
				</SelectPrimitive.Portal>
			</SelectPrimitive.Root>
		</>
	);
}

// One facts-refresh burst: 40 refreshes in one task (flushSync), each
// ticking the surface and refreshing the session's scm summary the way the
// useSessionScmSummary intervals do.
function renderSurface(contentRef: (node: unknown) => void) {
	const client = new QueryClient({
		defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
	});
	client.setQueryData(sessionScmSummaryQueryKey("sess-1"), { prs: [], linkedPrs: [] });

	let setTick: ((n: number) => void) | undefined;
	function Pump() {
		const [tick, setTickState] = useState(0);
		setTick = setTickState;
		return <SessionSurface tick={tick} contentRef={contentRef} />;
	}

	render(
		<QueryClientProvider client={client}>
			<TooltipProvider>
				<CrashBoundary>
					<Pump />
				</CrashBoundary>
			</TooltipProvider>
		</QueryClientProvider>,
	);

	act(() => {
		for (let i = 1; i <= 40; i++) {
			flushSync(() => setTick?.(i));
			client.setQueryData(sessionScmSummaryQueryKey("sess-1"), { prs: [pr(7)], linkedPrs: [] });
		}
	});
}

describe("lucide/menu ref churn under facts bursts (issue 433)", () => {
	beforeEach(() => {
		getMock.mockReset();
		navigateMock.mockReset();
		patchMock.mockReset();
		putMock.mockReset();
		postMock.mockReset();
		mockCommonGets();
	});

	afterEach(() => {
		vi.restoreAllMocks();
	});

	it("keeps the stable composed-ref composition in the mounted menu primitives", () => {
		const require = createRequire(import.meta.url);
		// The unstable inline lambda must not come back in any primitive the
		// session surface mounts: it made every re-render of an open surface a
		// commit-phase setXxx(null/node) pair for every composed member — the
		// same defect the #401 popper pin removed from @radix-ui/react-popper.
		for (const pkg of [
			"@radix-ui/react-dismissable-layer",
			"@radix-ui/react-focus-scope",
			"@radix-ui/react-select",
			"@radix-ui/react-scroll-area",
		]) {
			const entryDir = dirname(require.resolve(pkg));
			const source = readFileSync(join(entryDir, "index.mjs"), "utf8");
			expect(source, `${pkg} regressed to the unstable composition`).not.toMatch(
				/useComposedRefs\([^)]*, \(node\d?\) => set\w+\(node\d?\)\)/,
			);
		}
	});

	it("stops re-dispatching the select content's composed ref across a facts burst", () => {
		const refDispatches: string[] = [];
		const contentRef = (node: unknown) => refDispatches.push(node ? "attach" : "detach");
		renderSurface(contentRef);
		// The composed ref must attach once on mount and stay stable: with the
		// unstable composition every one of the 40 burst refreshes detaches and
		// reattaches it (≥ 80 dispatches), and in the shipped renderer those
		// commit-phase re-dispatches are what nested past React's update limit.
		expect(refDispatches, `composed ref re-dispatched ${refDispatches.length}× during the burst`).toHaveLength(1);
		// The surface is intact after the burst: icons mounted, PR card present.
		expect(screen.getAllByTestId("icon-claude-code").length).toBeGreaterThan(0);
		expect(screen.getAllByText("PR #7").length).toBeGreaterThan(0);
	});
});
