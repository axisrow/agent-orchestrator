import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import {
  act,
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { ReactNode } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { SessionInspector, resolvePromptOverrideDisplay } from "./SessionInspector";
import { TooltipProvider } from "./ui/tooltip";
import type { SessionPRSummary } from "../hooks/useSessionScmSummary";
import { sessionScmSummaryQueryKey } from "../hooks/useSessionScmSummary";
import { PR_FACTS_STALE_MS } from "../lib/pr-display";
import { settingsQueryKey } from "../hooks/useSettings";
import { sessionWorkspaceFilesQueryKey } from "../hooks/useSessionWorkspaceFiles";
import { sessionInterfaceTransitionQueryKey } from "../hooks/useSessionInterfaceTransition";
import { workspaceQueryKey } from "../hooks/useWorkspaceQuery";
import { agentReadiness } from "../test/agent-readiness-fixtures";
import { useUiStore } from "../stores/ui-store";
import { sessionInterfaceTransitionStatus } from "../test/interface-transition-fixtures";
import type {
  PRState,
  PullRequestFacts,
  SessionArtifact,
  WorkspaceSession,
  WorkspaceSummary,
} from "../types/workspace";

const { cloudCpMock, getMock, navigateMock, patchMock, putMock, postMock } = vi.hoisted(
  () => ({
    cloudCpMock: {
      cancelSessionReviews: vi.fn(),
      getSessionReviewState: vi.fn(),
      inspectSessionReviewerHarnesses: vi.fn(),
      installSessionReviewerHarness: vi.fn(),
      listChatEvents: vi.fn(),
      listSessionPullRequests: vi.fn(),
      mergePullRequest: vi.fn(),
      sendSessionMessage: vi.fn(),
      sendSessionReviewToWorker: vi.fn(),
      triggerSessionReviews: vi.fn(),
      updateSessionPreferences: vi.fn(),
    },
    getMock: vi.fn(),
    navigateMock: vi.fn(),
    patchMock: vi.fn(),
    putMock: vi.fn(),
    postMock: vi.fn(),
  }),
);

function postCallsFor(path: string) {
  return postMock.mock.calls.filter(([calledPath]) => calledPath === path);
}

function setRenderedOverflow(element: HTMLElement, overflowing: boolean) {
  Object.defineProperties(element, {
    clientHeight: { configurable: true, value: 64 },
    scrollHeight: { configurable: true, value: overflowing ? 96 : 64 },
  });
  fireEvent(window, new Event("resize"));
}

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

// Only the Cloud reviews suite swaps in a ready control-plane client; other
// suites exercise the real hook through the desktop bridge.
const cloudCpMockState = vi.hoisted(() => ({ enabled: false }));
vi.mock("../hooks/useCloudCp", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../hooks/useCloudCp")>();
  return {
    ...actual,
    useCloudCp: () =>
      cloudCpMockState.enabled
        ? { client: cloudCpMock, ready: true, baseUrl: "https://cloud.example.test" }
        : actual.useCloudCp(),
  };
});

vi.mock("../lib/host-clients", async (importOriginal) => ({
  ...await importOriginal<typeof import("../lib/host-clients")>(),
  clientForSessionHost: () => ({ GET: getMock, POST: postMock, PATCH: patchMock, PUT: putMock }),
  clientForHost: () => ({ GET: getMock, POST: postMock, PATCH: patchMock, PUT: putMock }),
}));

// PR fixtures stand for a live session's facts: their stamps must read as
// fresh, because stale facts now hold the card's Merge button down (#338).
const freshIso = new Date().toISOString();

const pr = (
  n: number,
  state: PRState,
  overrides: Partial<PullRequestFacts> = {},
): PullRequestFacts => ({
  url: `https://example.com/pr/${n}`,
  number: n,
  state,
  ci: "passing",
  review: "approved",
  mergeability: "mergeable",
  reviewComments: false,
  updatedAt: freshIso,
  ...overrides,
});

const session = (
  prs: PullRequestFacts[],
  overrides: Partial<WorkspaceSession> = {},
): WorkspaceSession => ({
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
  ...overrides,
});

const sessionWithProvider = (
  prs: PullRequestFacts[],
  provider: WorkspaceSession["provider"],
): WorkspaceSession => ({
  ...session(prs),
  provider,
});

const prSummary = (
  number: number,
  state: SessionPRSummary["state"],
  overrides: Partial<SessionPRSummary> = {},
): SessionPRSummary => {
  const url = `https://github.com/acme/repo/pull/${number}`;
  return {
    url: `https://api.github.com/repos/acme/repo/pulls/${number}`,
    htmlUrl: url,
    number,
    title: `PR ${number}`,
    state,
    provider: "github",
    repo: "acme/repo",
    author: "ada",
    sourceBranch: `feat/${number}`,
    targetBranch: "main",
    headSha: `sha-${number}`,
    additions: 4,
    deletions: 1,
    changedFiles: 2,
    ci: { autoInjectCI: true, state: "passing", failingChecks: [] },
    review: {
      decision: "none",
      hasUnresolvedHumanComments: false,
      unresolvedBy: [],
    },
    mergeability: {
      state: "mergeable",
      reasons: [],
      prUrl: url,
      conflictFiles: [],
    },
    updatedAt: freshIso,
    ...overrides,
  };
};

function seedPRSummaries(client: QueryClient, prs: SessionPRSummary[]) {
  client.setQueryData(sessionScmSummaryQueryKey("sess-1"), { prs, linkedPrs: [] });
}

function renderWithQuery(
  children: ReactNode,
  workspaces?: WorkspaceSummary[],
  seed?: (client: QueryClient) => void,
  liveQA = false,
) {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  });
  // Non-QA inspector tests model a repository whose QA mode is known Off.
  // QA-specific tests disable this seed to exercise the asynchronous boundary.
  if (!liveQA) {
    client.setQueryDefaults(["session-qa"], { staleTime: Infinity });
    client.setQueryData(["session-qa", "local", "sess-1"], { mode: "off", prs: [], runs: [] });
  }
  if (workspaces) client.setQueryData(workspaceQueryKey, workspaces);
  seed?.(client);
  return {
    ...render(
      <QueryClientProvider client={client}>
        <TooltipProvider>{children}</TooltipProvider>
      </QueryClientProvider>,
    ),
    queryClient: client,
  };
}

function commonGetsResponder(
  _unusedRuns: unknown[] = [],
  reviewerHandleId = "",
  reviews: unknown[] = [],
  reviewerActivityState?: string,
) {
  return async (path: string) => {
    if (path === "/api/v1/sessions/{sessionId}/qa") {
      return { data: { mode: "off", prs: [], runs: [] } };
    }
    if (path === "/api/v1/agents/readiness") {
      const agents = ["claude-code", "codex", "opencode-v2"].map((id) => agentReadiness(id, id, { canStopTurn: id !== "opencode-v2" }));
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
      return {
        data: { sessionId: "sess-1", files: [], truncated: false },
        error: undefined,
      };
    }
    if (path === "/api/v1/sessions/{sessionId}/reviews") {
      return { data: { reviewerHandleId, reviewerActivityState, reviews } };
    }
    if (path === "/api/v1/projects/{id}") {
      return {
        data: {
          status: "ok",
          project: {
            id: "ws-1",
            kind: "git",
            name: "my-app",
            path: "/repo",
            repo: "my-app",
            defaultBranch: "main",
            config: { reviewers: [{ harness: "codex" }] },
          },
        },
      };
    }
    return { data: undefined };
  };
}

function mockCommonGets(
  _unusedRuns: unknown[] = [],
  reviewerHandleId = "",
  reviews: unknown[] = [],
  reviewerActivityState?: string,
) {
  getMock.mockImplementation(commonGetsResponder(_unusedRuns, reviewerHandleId, reviews, reviewerActivityState));
}

const approvedReview = {
  id: "run-1",
  reviewId: "review-1",
  sessionId: "sess-1",
  harness: "codex",
  status: "complete",
  verdict: "approved",
  body: "Looks good.",
  prUrl: "https://example.com/pr/3",
  targetSha: "abc123",
  createdAt: "2026-06-16T10:06:00Z",
  autoInjectReview: true,
};

const failedReview = {
  ...approvedReview,
  id: "run-failed",
  status: "failed",
  verdict: "",
  body: "reviewer crashed",
};

const reviewState = (n: number, status: string, targetSha = `sha-${n}`) => ({
  prUrl: `https://example.com/pr/${n}`,
  prNumber: n,
  title: `Reviewable change ${n}`,
  targetSha,
  status,
  latestRun:
    status === "up_to_date"
      ? { ...approvedReview, prUrl: `https://example.com/pr/${n}`, targetSha }
      : undefined,
});

beforeEach(() => {
  cloudCpMock.cancelSessionReviews.mockReset();
  cloudCpMock.getSessionReviewState.mockReset();
  cloudCpMock.inspectSessionReviewerHarnesses.mockReset();
  cloudCpMock.installSessionReviewerHarness.mockReset();
  cloudCpMock.listSessionPullRequests.mockReset();
  cloudCpMock.mergePullRequest.mockReset();
  cloudCpMock.sendSessionMessage.mockReset();
  cloudCpMock.sendSessionReviewToWorker.mockReset();
  cloudCpMock.triggerSessionReviews.mockReset();
  cloudCpMock.updateSessionPreferences.mockReset();
  cloudCpMock.listSessionPullRequests.mockResolvedValue({
    sessionId: "sess-1",
    pullRequests: [],
  });
  cloudCpMock.getSessionReviewState.mockResolvedValue({
    sessionId: "sess-1",
    reviews: [],
    runs: [],
  });
  cloudCpMock.inspectSessionReviewerHarnesses.mockResolvedValue({
    harnesses: [
      { harness: "claude-code", status: "ready" },
      { harness: "codex", status: "ready" },
    ],
  });
  cloudCpMock.updateSessionPreferences.mockResolvedValue({
    session: { harness: "claude-code", reviewerHarness: "claude-code" },
  });
  cloudCpMock.sendSessionMessage.mockResolvedValue({
    event: { id: "event-1" },
  });
  cloudCpMock.sendSessionReviewToWorker.mockResolvedValue({
    event: { id: "event-1" },
  });
  getMock.mockReset();
  navigateMock.mockReset();
  patchMock.mockReset();
  postMock.mockReset();
  useUiStore.setState({ developerMode: false, inspectorSessions: {}, settingsModal: null });
  putMock.mockReset();
  mockCommonGets();
  patchMock.mockResolvedValue({
    data: { ok: true },
    error: undefined,
    response: { status: 200 },
  });
  postMock.mockResolvedValue({
    data: { ok: true, sessionId: "sess-1" },
    error: undefined,
  });
  putMock.mockResolvedValue({
    data: { session: {} },
    error: undefined,
    response: { status: 200 },
  });
});

afterEach(() => {
  vi.useRealTimers();
});

describe("SessionInspector tabs", () => {
  it("shows only Browser content without navigation tabs for an orchestrator", () => {
    renderWithQuery(<SessionInspector browserOnly session={session([], { kind: "orchestrator" })} />);
    expect(screen.queryByRole("tablist")).not.toBeInTheDocument();
    expect(screen.getByText("Browser")).toBeInTheDocument();
    expect(screen.queryByRole("tab", { name: "Summary" })).not.toBeInTheDocument();
    expect(screen.queryByRole("tab", { name: "Files" })).not.toBeInTheDocument();
    expect(screen.getByRole("complementary", { name: "Session inspector" }).querySelector(".session-inspector__body--browser")).toBeInTheDocument();
  });

  it("keeps the same Browser-only inspector for a remote orchestrator", () => {
    renderWithQuery(<SessionInspector browserOnly hostId="box-a" session={session([], { kind: "orchestrator", hostId: "box-a" })} />);
    expect(screen.queryByRole("tablist")).not.toBeInTheDocument();
    expect(screen.queryByRole("tab", { name: "Files" })).not.toBeInTheDocument();
    expect(screen.getByRole("complementary", { name: "Session inspector" }).querySelector(".session-inspector__body--browser")).toBeInTheDocument();
  });

  it("shows an orchestrator's direct and rendered HTML artifacts beside Summary and Browser", async () => {
    vi.stubGlobal("IntersectionObserver", class {
      observe() {}
      unobserve() {}
      disconnect() {}
    });
    renderWithQuery(<SessionInspector session={session([], {
      kind: "orchestrator",
      artifactFiles: [
        artifact({ path: "direct.html", name: "direct.html", kind: "html" }),
        artifact({ path: "renders/chart.html", name: "chart.html", kind: "html" }),
      ],
    })} />);

    expect(screen.getAllByRole("tab").map((tab) => tab.textContent?.trim())).toEqual(["Summary", "Browser", "Files", "Artifacts"]);
    expect(screen.getByRole("tab", { name: "Summary" })).toHaveAttribute("aria-selected", "true");
    await userEvent.click(screen.getByRole("tab", { name: "Artifacts" }));
    expect(screen.getByText("direct.html")).toBeInTheDocument();
    expect(screen.getByText("chart.html")).toBeInTheDocument();
  });

  it("keeps an orchestrator's pending artifact link available before the list refreshes", () => {
    renderWithQuery(<SessionInspector artifactRequest={{ key: 1, path: "fresh.html" }}
      session={session([], { kind: "orchestrator", artifactFiles: [] })} view="artifacts" />);

    expect(screen.getByRole("tab", { name: "Artifacts" })).toHaveAttribute("aria-selected", "true");
    expect(screen.getByRole("tab", { name: "Summary" })).toBeInTheDocument();
  });

  it("gives the Browser viewport the full inspector body without the default content gutter", async () => {
    renderWithQuery(<SessionInspector session={session([])} />);

    await userEvent.click(screen.getByRole("tab", { name: "Browser" }));

    const body = screen
      .getByRole("complementary", { name: "Session inspector" })
      .querySelector(".session-inspector__body--browser");
    expect(body).toHaveClass(
      "session-inspector__body--browser",
      "p-0",
      "overflow-hidden",
    );
    expect(body).not.toHaveClass(
      "p-3",
      "pb-4",
      "@max-[300px]/inspector:px-2.5",
    );
  });

  it("keeps rail tabs square instead of stretching across the inspector", () => {
    renderWithQuery(<SessionInspector session={session([])} />);

    const summaryTab = screen.getByRole("tab", { name: "Summary" });


		expect(summaryTab).not.toHaveClass("flex-1");
		expect(summaryTab).toHaveClass("size-control-md", "p-0", "shrink-0");
		expect(summaryTab).not.toHaveClass("h-control-md", "px-1");
		expect(summaryTab).toHaveAttribute("title", "Summary");
	});

  it("renders the supplied files view when the Files tab opens", async () => {
    const onOpenFiles = vi.fn();
    renderWithQuery(
      <SessionInspector
        filesView={<div>workspace file review</div>}
        onOpenFiles={onOpenFiles}
        session={session([])}
      />,
    );

    await userEvent.click(screen.getByRole("tab", { name: "Files" }));

    expect(onOpenFiles).toHaveBeenCalledTimes(1);
    expect(screen.getByText("workspace file review")).toBeInTheDocument();
  });

  it("warms the workspace files cache before the Files tab opens", async () => {
    renderWithQuery(<SessionInspector session={session([])} />);

    const filesTab = screen.getByRole("tab", { name: "Files" });
    expect(within(filesTab).getByText("Files")).toBeInTheDocument();
    expect(within(filesTab).getByTestId("files-viewer-icon")).toBeInTheDocument();
    await waitFor(() =>
      expect(getMock).toHaveBeenCalledWith(
        "/api/v1/sessions/{sessionId}/workspace/manifest",
        {
          params: { path: { sessionId: "sess-1" } },
        },
      ),
    );
  });

  it("does not query the local workspace files endpoint for a cloud session", async () => {
    renderWithQuery(
      <SessionInspector
        session={session([], {
          id: "cloud-session-1",
          cloud: {
            orgId: "cloud-org-1",
            sandboxProvider: "docker",
            desiredState: "running",
            observedState: "running",
          },
        })}
      />,
    );

    await waitFor(() => expect(getMock.mock.calls.length).toBeGreaterThan(0));

    expect(
      getMock.mock.calls.some(
        ([path]) => path === "/api/v1/sessions/{sessionId}/workspace/manifest",
      ),
    ).toBe(false);
  });

  it("shows a live changed-file count on the Files tab once the shared cache is populated", () => {
    renderWithQuery(
      <SessionInspector session={session([])} />,
      undefined,
      (client) => {
        client.setQueryData(sessionWorkspaceFilesQueryKey("sess-1"), {
          sessionId: "sess-1",
          truncated: false,
          files: [
            {
              path: "src/App.tsx",
              status: "modified",
              additions: 2,
              deletions: 1,
              size: 120,
              binary: false,
            },
            {
              path: "README.md",
              status: "unmodified",
              additions: 0,
              deletions: 0,
              size: 80,
              binary: false,
            },
          ],
        });
      },
    );

    const filesTab = screen.getByRole("tab", { name: "Files" });
    expect(within(filesTab).getByText("1 File")).toBeInTheDocument();
    // The accessible name stays static so existing name-based tab queries keep resolving.
    expect(filesTab).toHaveAttribute("title", "Files");
  });

  it("distinguishes a checked-but-clean workspace (0 Files) from an unopened tab (Files)", () => {
    renderWithQuery(
      <SessionInspector session={session([])} />,
      undefined,
      (client) => {
        client.setQueryData(sessionWorkspaceFilesQueryKey("sess-1"), {
          sessionId: "sess-1",
          truncated: false,
          files: [
            {
              path: "README.md",
              status: "unmodified",
              additions: 0,
              deletions: 0,
              size: 80,
              binary: false,
            },
          ],
        });
      },
    );

    const filesTab = screen.getByRole("tab", { name: "Files" });
    expect(within(filesTab).getByText("0 Files")).toBeInTheDocument();
  });

  it("keeps collapsed inspector content hidden and inert", () => {
    renderWithQuery(
      <SessionInspector isInspectorVisible={false} session={session([])} />,
    );

    expect(screen.queryByRole("tablist")).not.toBeInTheDocument();
    expect(
      screen.queryByRole("button", { name: /inspector panel/i }),
    ).not.toBeInTheDocument();
    expect(
      document.querySelector("[aria-hidden='true'][inert]"),
    ).toBeInTheDocument();
  });
});

describe("SessionInspector PR section", () => {
  // Scope assertions to the PR section so the card order is explicit.
  const prSection = (title: string) =>
    within(
      screen
        .getByText(title)
        .closest("[data-testid='inspector-section']") as HTMLElement,
    );

  it("shows a reported external PR from one SCM request without tracked actions", async () => {
    const respond = commonGetsResponder();
    getMock.mockImplementation(async (path: string) => {
      if (path === "/api/v1/projects/{id}") {
        return { data: { status: "ok", project: { id: "ws-1", repo: "https://gitlab.com/my-app/backend", config: {} } } };
      }
      return path === "/api/v1/sessions/{sessionId}/pr"
        ? { data: { prs: [], linkedPrs: [{
          url: "https://gitlab.com/release/notes/-/merge_requests/9",
          provider: "gitlab",
          host: "gitlab.com",
          repo: "release/notes",
          number: 9,
        }] } }
        : respond(path);
    });
    renderWithQuery(<SessionInspector session={session([])} />, undefined, (client) => {
      client.setQueryData(["project", "ws-1"], { repo: "https://gitlab.com/my-app/backend", config: {} });
    });

    await screen.findByRole("link", { name: /MR #9 gitlab\.com\/release\/notes/ });

    const section = prSection("Pull request");
    expect(section.getByRole("link", { name: /MR #9 gitlab\.com\/release\/notes/ })).toHaveAttribute("href", "https://gitlab.com/release/notes/-/merge_requests/9");
    expect(section.getByText("Reported by worker")).toBeInTheDocument();
    expect(section.getByText("External repository")).toBeInTheDocument();
    expect(section.getByRole("button", { name: /Linked for reference.*AO does not track checks/ })).toBeInTheDocument();
    expect(section.getByRole("button", { name: "Copy link" })).toBeInTheDocument();
    expect(section.queryByRole("button", { name: /^Merge PR #/ })).not.toBeInTheDocument();
    expect(section.queryByText("No pull request opened yet.")).not.toBeInTheDocument();
    expect(getMock.mock.calls.filter(([path]) => path === "/api/v1/sessions/{sessionId}/pr")).toHaveLength(1);
  });

  it("does not label a reported PR from the project repository as external", async () => {
    const respond = commonGetsResponder();
    getMock.mockImplementation(async (path: string) =>
      path === "/api/v1/sessions/{sessionId}/pr"
        ? { data: { prs: [], linkedPrs: [{
          url: "https://github.com/acme/repo/pull/9",
          provider: "github",
          host: "github.com",
          repo: "acme/repo",
          number: 9,
        }] } }
        : respond(path),
    );
    renderWithQuery(<SessionInspector session={session([])} />, undefined, (client) => {
      client.setQueryData(["project", "ws-1"], { repo: "git@github.com:acme/repo.git", config: {} });
    });

    await screen.findByRole("link", { name: /PR #9 github\.com\/acme\/repo/ });
    expect(prSection("Pull request").queryByText("External repository")).not.toBeInTheDocument();
  });

  it("renders one card per PR, ordered actionable-first, when a session owns a stack", () => {
    renderWithQuery(
      <SessionInspector
        session={session([pr(40, "merged"), pr(41, "open"), pr(42, "draft")])}
      />,
    );

    expect(screen.getByText("Pull requests (3)")).toBeInTheDocument();
    const cards = prSection("Pull requests (3)")
      .getAllByText(/^PR #\d+$/)
      .map((el) => el.textContent);
    // open (41), draft (42), merged (40)
    expect(cards).toEqual(["PR #41", "PR #42", "PR #40"]);
  });

  it("withholds merge until local QA mode is known, then honors Off", async () => {
    const current = prSummary(7, "open", { headSha: "a".repeat(40),
      review: { decision: "approved", hasUnresolvedHumanComments: false, unresolvedBy: [] },
    });
    let release!: () => void;
    const pending = new Promise<void>((resolve) => { release = resolve; });
    const common = commonGetsResponder();
    getMock.mockImplementation(async (path: string) => {
      if (path === "/api/v1/sessions/{sessionId}/pr") return { data: { prs: [current], linkedPrs: [] } };
      if (path === "/api/v1/sessions/{sessionId}/qa") {
        await pending;
        return { data: { mode: "off", prs: [], runs: [] } };
      }
      return common(path);
    });
    renderWithQuery(<SessionInspector session={session([pr(7, "open", { url: current.url })])} />,
      undefined, (client) => seedPRSummaries(client, [current]), true);
    await waitFor(() => expect(getMock).toHaveBeenCalledWith("/api/v1/sessions/{sessionId}/qa", expect.anything()));
    expect(screen.queryByRole("button", { name: "Merge PR #7" })).not.toBeInTheDocument();
    await act(async () => release());
    expect(await screen.findByRole("button", { name: "Merge PR #7" })).toBeEnabled();
  });

  it("keeps merge unavailable when the local QA response is invalid", async () => {
    const current = prSummary(7, "open", { headSha: "a".repeat(40),
      review: { decision: "approved", hasUnresolvedHumanComments: false, unresolvedBy: [] },
    });
    const common = commonGetsResponder();
    getMock.mockImplementation(async (path: string) => {
      if (path === "/api/v1/sessions/{sessionId}/pr") return { data: { prs: [current], linkedPrs: [] } };
      if (path === "/api/v1/sessions/{sessionId}/qa") return { data: { reviews: [] } };
      return common(path);
    });
    renderWithQuery(<SessionInspector session={session([pr(7, "open", { url: current.url })])} />,
      undefined, (client) => seedPRSummaries(client, [current]), true);
    expect(await screen.findByText("Unable to refresh QA results", {}, { timeout: 5000 })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Merge PR #7" })).not.toBeInTheDocument();
  });

  it("starts QA for the selected PR and keeps evidence from an older head out of the merge gate", async () => {
    const current = prSummary(7, "open", { headSha: "a".repeat(40) });
    const old = {
      id: "run-old", prUrl: current.url, targetSha: "b".repeat(40),
      sessionId: "sess-1", qaSessionId: "qa-1", status: "complete", verdict: "passed",
      createdAt: freshIso, triggerSource: "manual",
      scenarios: [{ title: "Cart", action: "cart total 3 4", expected: "12", actual: "12", evidence: "exit 0: 12", outcome: "passed" }],
    };
    const common = commonGetsResponder();
    let running = false;
    getMock.mockImplementation(async (path: string) => {
      if (path === "/api/v1/sessions/{sessionId}/pr") return { data: { prs: [current], linkedPrs: [] } };
      if (path !== "/api/v1/sessions/{sessionId}/qa") return common(path);
      const run = running ? {
        ...old, id: "run-new", targetSha: current.headSha, status: "running",
        verdict: "", scenarios: [], qaSessionId: "qa-2",
      } : undefined;
      return { data: { mode: "manual", sessionId: "sess-1", runs: run ? [run, old] : [old],
        prs: [{ prUrl: current.url, targetSha: current.headSha, canStart: !running, autoStart: false, staleRun: old, run }],
      } };
    });
    postMock.mockImplementation(async () => { running = true; return { data: {} }; });
    renderWithQuery(
      <SessionInspector session={session([pr(7, "open", { url: current.url })])} />,
      undefined, (client) => seedPRSummaries(client, [current]), true,
    );
    const run = await screen.findByRole("button", { name: "Run QA" });
    expect(screen.queryByRole("button", { name: "Merge PR #7" })).not.toBeInTheDocument();
    fireEvent.click(screen.getByText(/Previous runs/));
    expect(screen.getByText(/Outdated ·/)).toBeInTheDocument();
    fireEvent.click(screen.getByText(/Scenarios and evidence/));
    expect(screen.getByText("exit 0: 12")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Open QA session" }));
    expect(navigateMock).toHaveBeenCalledWith(expect.objectContaining({ params: { projectId: "ws-1", sessionId: "qa-1" } }));
    fireEvent.click(run);
    await waitFor(() => expect(postMock).toHaveBeenCalledWith("/api/v1/sessions/{sessionId}/qa/trigger", {
      params: { path: { sessionId: "sess-1" } }, body: { prUrl: current.url },
    }));
    await waitFor(() => expect(screen.queryByRole("button", { name: "Run QA" })).not.toBeInTheDocument());
  });

  it("uses the singular heading and shows enriched facts for a single PR", () => {
    renderWithQuery(
      <SessionInspector session={session([pr(7, "open")])} />,
      undefined,
      (client) => {
        seedPRSummaries(client, [
          prSummary(7, "open", {
            review: {
              decision: "approved",
              hasUnresolvedHumanComments: false,
              unresolvedBy: [],
            },
          }),
        ]);
      },
    );

    expect(screen.getByText("Pull request")).toBeInTheDocument();
    expect(screen.queryByText(/Pull requests \(/)).not.toBeInTheDocument();
    expect(prSection("Pull request").getByText("PR #7")).toBeInTheDocument();
    expect(
      prSection("Pull request").getByText("Mergeable"),
    ).toBeInTheDocument();
    expect(prSection("Pull request").getByText("PR approved")).toBeInTheDocument();
    expect(
      prSection("Pull request").getByText("Checks passing"),
    ).toBeInTheDocument();
    expect(
      prSection("Pull request").getByRole("link", { name: "PR 7" }),
    ).toHaveClass("text-sm");
    expect(
      prSection("Pull request").getByRole("link", { name: "PR 7" }),
    ).toHaveAttribute("href", "https://github.com/acme/repo/pull/7");
    expect(prSection("Pull request").getByText("open")).toHaveClass(
      "text-[9px]",
      "leading-none",
    );
    expect(
      prSection("Pull request").getByRole("button", { name: "Merge PR #7" }),
    ).toBeInTheDocument();
  });

  it("marks a GitHub draft ready only on click and sends the displayed head", async () => {
    const url = "https://github.com/acme/repo/pull/8";
    const headSha = "a".repeat(40);
    const summary = prSummary(8, "draft", {
      url, headSha,
      mergeability: { state: "blocked", reasons: ["draft"], prUrl: url, conflictFiles: [] },
    });
    const respond = commonGetsResponder();
    getMock.mockImplementation(async (path: string) => path === "/api/v1/sessions/{sessionId}/pr"
      ? { data: { prs: [summary], linkedPrs: [] } }
      : respond(path));
    postMock.mockImplementation(async () => ({ response: { status: 204 } }));
    renderWithQuery(
      <SessionInspector session={session([pr(8, "draft", { url, mergeability: "blocked" })])} />,
      undefined,
      (client) => seedPRSummaries(client, [summary]),
    );
    const button = await screen.findByRole("button", { name: "Ready for review" });
    expect(postCallsFor("/api/v1/prs/{id}/ready")).toHaveLength(0);
    fireEvent.click(button);
    await waitFor(() => expect(postMock).toHaveBeenCalledWith("/api/v1/prs/{id}/ready", {
      params: { path: { id: "8" } },
      body: { prUrl: url, expectedHeadSha: headSha },
    }));
    expect(postCallsFor("/api/v1/prs/{id}/merge")).toHaveLength(0);
  });

  it("does not offer Ready for review on GitLab, open, or unpinned cards", () => {
    const summaries = [
      prSummary(8, "draft", { provider: "gitlab", url: "https://gitlab.com/acme/repo/-/merge_requests/8", headSha: "a".repeat(40) }),
      prSummary(9, "open", { headSha: "b".repeat(40) }),
      prSummary(10, "draft", { headSha: "" }),
    ];
    renderWithQuery(
      <SessionInspector session={session(summaries.map(({ number, state, url }) => pr(number, state, { url })))} />,
      undefined,
      (client) => seedPRSummaries(client, summaries),
    );
    expect(screen.queryByRole("button", { name: "Ready for review" })).not.toBeInTheDocument();
  });

  // Issue #503: a draft reads as "Merge blocked · draft" to the provider
  // whatever else is true, and the card used to stop there — an approved,
  // green draft was indistinguishable from one nobody had looked at.
  it("tells an approved draft from an unseen one: verdict, checks, and the draft as the only blocker", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const respond = commonGetsResponder();
    const summary = prSummary(8, "draft", {
      review: {
        decision: "approved",
        hasUnresolvedHumanComments: false,
        unresolvedBy: [],
        reviews: [{
          autoInjectReview: false,
          reviewUrl: "https://github.com/acme/repo/pull/8#pullrequestreview-2",
          reviewerId: "ada",
          submittedAt: new Date(Date.now() - 7_200_000).toISOString(),
          verdict: "approved",
        }],
      },
      mergeability: {
        state: "blocked",
        reasons: ["draft"],
        prUrl: "https://github.com/acme/repo/pull/8",
        conflictFiles: [],
      },
    });
    getMock.mockImplementation(async (path: string) => path === "/api/v1/sessions/{sessionId}/pr"
      ? { data: { prs: [summary], linkedPrs: [] } }
      : respond(path));
    // The workspace list agrees with the summaries, so the facts-convergence
    // effect (#336) has nothing to reconcile during the test.
    const fact = pr(8, "draft", { mergeability: "blocked" });
    const workspaces: WorkspaceSummary[] = [{
      id: "ws-1",
      name: "my-app",
      kind: "single_repo",
      path: "/repo",
      sessions: [session([fact])],
    }];
    renderWithQuery(<SessionInspector session={session([fact])} />, workspaces);
    // Let the reads a mount starts land before asserting.
    await act(async () => { await vi.advanceTimersByTimeAsync(0); });

    const card = prSection("Pull request");
    // The compact card renders the fact rows and the verdict line; the
    // "Merge blocked · draft" headline stays at the presentation level, which
    // the pr-display unit tests pin.
    expect(card.getByText("Draft is the only blocker")).toBeInTheDocument();
    expect(card.getByText("Checks passing")).toBeInTheDocument();
    expect(card.getByText("2h ago")).toBeInTheDocument();
    expect(card.getByRole("link", { name: /Approved by ada/ })).toHaveAttribute(
      "href",
      "https://github.com/acme/repo/pull/8#pullrequestreview-2",
    );
    // A draft is not mergeable from the card: the owner marks it ready first.
    expect(card.queryByRole("button", { name: /Merge/ })).not.toBeInTheDocument();
  });

  // Issue #403's live case on the real card: a card left open while the
  // provider went away kept its green verdict and Merge button on facts that
  // had gone stale underneath it, because nothing re-rendered it. The card
  // must notice the threshold by itself, and take fresh facts the moment the
  // feed delivers them.
  it("holds Merge and names the facts' age once they age past the threshold, then converges on fresh facts (issue #403)", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const justInside = new Date(Date.now() - PR_FACTS_STALE_MS + 20_000).toISOString();
    const aging = prSummary(7, "open", {
      url: "https://example.com/pr/7",
      headSha: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
      review: { decision: "approved", hasUnresolvedHumanComments: false, unresolvedBy: [] },
      lastSeenAt: justInside,
      observedAt: justInside,
    });
    const respond = commonGetsResponder();
    const serve = (prs: SessionPRSummary[]) => {
      getMock.mockImplementation(async (path: string) => path === "/api/v1/sessions/{sessionId}/pr"
        ? { data: { prs, linkedPrs: [] } }
        : respond(path));
    };
    serve([aging]);
    // The workspace list agrees with the summaries, so the facts-convergence
    // effect (#336) has nothing to reconcile during the test.
    const fact = pr(7, "open");
    const workspaces: WorkspaceSummary[] = [{
      id: "ws-1",
      name: "my-app",
      kind: "single_repo",
      path: "/repo",
      sessions: [session([fact])],
    }];
    const { queryClient } = renderWithQuery(
      <SessionInspector session={session([fact])} />,
      workspaces,
      (client) => { seedPRSummaries(client, [aging]); },
    );
    // Let the reads a mount starts land before the clock moves.
    await act(async () => { await vi.advanceTimersByTimeAsync(0); });
    const section = () => prSection("Pull request");
    const mergeButton = () => section().queryByRole("button", { name: "Merge PR #7" });
    expect(mergeButton()).toBeInTheDocument();
    expect(screen.queryByText(/^Facts .* old$/)).not.toBeInTheDocument();

    // Seconds later the facts cross the threshold: no refetch, no event, no
    // click — the card has to notice on its own.
    act(() => { vi.advanceTimersByTime(20_100); });
    expect(section().getByText("Facts 15m old")).toBeInTheDocument();
    expect(mergeButton()).not.toBeInTheDocument();

    // Fresh facts land in the feed: the next render replaces the stale state.
    const seen = new Date().toISOString();
    serve([{ ...aging, lastSeenAt: seen, observedAt: seen }]);
    await act(async () => {
      await queryClient.refetchQueries({ queryKey: sessionScmSummaryQueryKey("sess-1"), exact: true });
    });
    await waitFor(() => expect(screen.queryByText(/^Facts .* old$/)).not.toBeInTheDocument());
    expect(section().getByText("Mergeable")).toBeInTheDocument();
    expect(mergeButton()).toBeInTheDocument();
  });

  it.each([
    { name: "active", sessionOverrides: {} },
    { name: "terminated", sessionOverrides: { isTerminated: true, status: "merged" as const } },
  ])("removes Merge after an external merge for a $name session", async ({ sessionOverrides }) => {
    const readyPR = prSummary(7, "open", {
      url: "https://example.com/pr/7",
      headSha: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
      review: {
        decision: "approved",
        hasUnresolvedHumanComments: false,
        unresolvedBy: [],
      },
    });
    const respond = commonGetsResponder();
    getMock.mockImplementation(async (path: string) => path === "/api/v1/sessions/{sessionId}/pr"
      ? { data: { prs: [readyPR], linkedPrs: [] } }
      : respond(path));
    const { queryClient } = renderWithQuery(
      <SessionInspector session={session([pr(7, "open")], sessionOverrides)} />,
      undefined,
      (client) => seedPRSummaries(client, [readyPR]),
    );
    const section = prSection("Pull request");
    expect(await screen.findByRole("button", { name: "Merge PR #7" })).toBeInTheDocument();

    const mergedAt = new Date().toISOString();
    act(() => queryClient.setQueryData(sessionScmSummaryQueryKey("sess-1"), {
      prs: [{
        ...readyPR,
        state: "merged",
        stateChangedAt: mergedAt,
        updatedAt: mergedAt,
        mergeability: { ...readyPR.mergeability, state: "unknown" },
      }],
      linkedPrs: [],
    }));

    expect(await section.findByText("merged")).toBeInTheDocument();
    expect(section.queryByRole("button", { name: "Merge PR #7" })).not.toBeInTheDocument();
  });

  it("merges a ready pull request directly through the daemon", async () => {
    postMock.mockImplementation(async (path: string) => path === "/api/v1/prs/{id}/merge" ? {
      data: {
        ok: true,
        prNumber: 7,
        method: "squash",
        state: "merged",
        stateChangedAt: "2026-10-19T11:06:22Z",
      },
      error: undefined,
    } : {
      data: { ok: true, sessionId: "sess-1" },
      error: undefined,
    });
    const readyPR = prSummary(7, "open", {
      url: "https://example.com/pr/7",
      headSha: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
      review: {
        decision: "approved",
        hasUnresolvedHumanComments: false,
        unresolvedBy: [],
      },
    });
    const respond = commonGetsResponder();
    getMock.mockImplementation(async (path: string) => path === "/api/v1/sessions/{sessionId}/pr"
      ? { data: { prs: [readyPR], linkedPrs: [] } }
      : respond(path));
    const { queryClient } = renderWithQuery(
      <SessionInspector session={session([pr(7, "open")])} />,
      undefined,
      (client) => {
        seedPRSummaries(client, [readyPR]);
      },
    );

    const mergeButton = screen.getByRole("button", { name: "Merge PR #7" });
    expect(mergeButton).toBeEnabled();
    fireEvent.click(mergeButton);

    await waitFor(() =>
      expect(postMock).toHaveBeenCalledWith("/api/v1/prs/{id}/merge", {
        params: { path: { id: "7" } },
        body: {
          prUrl: "https://example.com/pr/7",
          expectedHeadSha: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
        },
      }),
    );
    await waitFor(() =>
      expect(queryClient.getQueryData<{ prs: SessionPRSummary[] }>(sessionScmSummaryQueryKey("sess-1"))?.prs[0]?.state).toBe("merged"),
    );
    await waitFor(() =>
      expect(prSection("Pull request").getByText("merged")).toBeInTheDocument(),
    );
    expect(prSection("Pull request").queryByRole("button", { name: "Merge PR #7" })).not.toBeInTheDocument();
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
  });

  // A base that isn't the default branch is how a stack child lands in its
  // parent's branch, so Merge asks first and only a confirm merges.
  it("asks before merging into a side branch and proceeds only on confirmation", async () => {
    postMock.mockImplementation(async (path: string) => path === "/api/v1/prs/{id}/merge" ? {
      data: {
        ok: true,
        prNumber: 7,
        method: "squash",
        state: "merged",
        stateChangedAt: "2026-10-19T11:06:22Z",
      },
      error: undefined,
    } : {
      data: { ok: true, sessionId: "sess-1" },
      error: undefined,
    });
    const sidePR = prSummary(7, "open", {
      url: "https://example.com/pr/7",
      headSha: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
      targetBranch: "feature/parent-head",
      review: {
        decision: "approved",
        hasUnresolvedHumanComments: false,
        unresolvedBy: [],
      },
    });
    const respond = commonGetsResponder();
    getMock.mockImplementation(async (path: string) => path === "/api/v1/sessions/{sessionId}/pr"
      ? { data: { prs: [sidePR], linkedPrs: [] } }
      : path === "/api/v1/prs/{id}/default-branch"
        ? { data: { defaultBranch: "master" }, error: undefined }
        : respond(path));
    renderWithQuery(
      <SessionInspector session={session([pr(7, "open")])} />,
      undefined,
      (client) => {
        seedPRSummaries(client, [sidePR]);
      },
    );

    const mergeButton = screen.getByRole("button", { name: "Merge PR #7" });
    await waitFor(() => expect(mergeButton).toBeEnabled());
    fireEvent.click(mergeButton);

    const dialog = await screen.findByRole("dialog");
    expect(postMock).not.toHaveBeenCalled();
    expect(dialog).toHaveTextContent("feature/parent-head");
    expect(dialog).toHaveTextContent("master");

    fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    expect(postCallsFor("/api/v1/prs/{id}/merge")).toHaveLength(0);

    fireEvent.click(mergeButton);
    await screen.findByRole("dialog");
    fireEvent.click(screen.getByRole("button", { name: "Merge" }));
    await waitFor(() => expect(postCallsFor("/api/v1/prs/{id}/merge")).toHaveLength(1));
  });

  // The merge outcome lists children still targeting the merged branch; the
  // card offers one click each and clears the row once the daemon retargets.
  it("offers retargeting a stacked child after the merge lands", async () => {
    postMock.mockImplementation(async (path: string, init?: { body?: unknown }) => {
      if (path === "/api/v1/prs/{id}/merge") {
        return {
          data: {
            ok: true,
            prNumber: 7,
            method: "squash",
            state: "merged",
            stateChangedAt: "2026-10-19T11:06:22Z",
            retargetable: [604],
          },
          error: undefined,
        };
      }
      if (path === "/api/v1/prs/{id}/retarget") {
        expect((init?.body as { child: number }).child).toBe(604);
        return { data: { ok: true, child: 604, base: "main" }, error: undefined };
      }
      return { data: { ok: true, sessionId: "sess-1" }, error: undefined };
    });
    const readyPR = prSummary(7, "open", {
      url: "https://example.com/pr/7",
      headSha: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
      review: {
        decision: "approved",
        hasUnresolvedHumanComments: false,
        unresolvedBy: [],
      },
    });
    const respond = commonGetsResponder();
    getMock.mockImplementation(async (path: string) => path === "/api/v1/sessions/{sessionId}/pr"
      ? { data: { prs: [readyPR], linkedPrs: [] } }
      : path === "/api/v1/prs/{id}/default-branch"
        ? { data: { defaultBranch: "main" }, error: undefined }
        : respond(path));
    renderWithQuery(
      <SessionInspector session={session([pr(7, "open")])} />,
      undefined,
      (client) => {
        seedPRSummaries(client, [readyPR]);
      },
    );

    const mergeButton = screen.getByRole("button", { name: "Merge PR #7" });
    await waitFor(() => expect(mergeButton).toBeEnabled());
    fireEvent.click(mergeButton);

    // The default read succeeded and equals the base, so nothing asks.
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();

    const offer = await screen.findByTestId("pr-retarget-offer");
    expect(offer).toHaveTextContent("#604");
    fireEvent.click(screen.getByRole("button", { name: "Retarget to main" }));

    await waitFor(() => expect(postCallsFor("/api/v1/prs/{id}/retarget")).toHaveLength(1));
    await waitFor(() => expect(screen.queryByTestId("pr-retarget-offer")).not.toBeInTheDocument());
  });

  it("merges a ready cloud pull request through the control plane", async () => {
    const requests: Array<{ path: string; method: string; body?: string }> = [];
    const originalBridge = (window as unknown as { aoBridge?: unknown }).aoBridge;
    (window as unknown as { aoBridge?: unknown }).aoBridge = {
      cloudCp: { request: async (request: { path: string; method: string; body?: string }) => {
        requests.push(request);
        return { status: 202, headers: { "Content-Type": "application/json" }, body: JSON.stringify({ status: "merge_accepted" }) };
      } },
    };
    try {
      const readyPR = prSummary(7, "open", { headSha: "abc123" });
      renderWithQuery(
        <SessionInspector session={session([pr(7, "open")], { cloud: {
          orgId: "cloud-org-1", sandboxProvider: "docker", desiredState: "running", observedState: "running",
        } })} />,
        undefined,
        (client) => {
          client.setQueryData(settingsQueryKey, {
            defaultSessionMode: "tui", chatHarnesses: [], client: "", localEnabled: true,
            cloudOffering: true, cloudEnabled: true, cloudControlPlaneUrl: "https://staging-api.aoagents.dev",
          });
          client.setQueryData(["cloud-session-scm-summary", "https://staging-api.aoagents.dev", "cloud-org-1", "sess-1"], { prs: [readyPR], linkedPrs: [] });
        },
      );
      fireEvent.click(screen.getByRole("button", { name: "Merge PR #7" }));
      await waitFor(() => expect(requests.some((request) => request.method === "POST" && request.path.endsWith("/pull-requests/7/merge"))).toBe(true));
      const merge = requests.find((request) => request.method === "POST" && request.path.endsWith("/pull-requests/7/merge"));
      expect(JSON.parse(merge?.body ?? "{}")) .toEqual({ prUrl: readyPR.url, expectedHeadSha: "abc123" });
      expect(postCallsFor("/api/v1/prs/{id}/merge")).toHaveLength(0);
    } finally {
      (window as unknown as { aoBridge?: unknown }).aoBridge = originalBridge;
    }
  });

  it("does not offer Merge when the pull request is not ready", () => {
    renderWithQuery(
      <SessionInspector
        session={session([
          pr(7, "open", {
            ci: "failing",
            mergeability: "blocked",
          }),
        ])}
      />,
    );

    expect(
      screen.queryByRole("button", { name: "Merge PR #7" }),
    ).not.toBeInTheDocument();
  });

  it.each(["unknown", "blocked", "unstable"] as const)(
    "does not offer Merge when provider mergeability is %s",
    (mergeability) => {
      renderWithQuery(
        <SessionInspector session={session([pr(7, "open")])} />,
        undefined,
        (client) => {
          seedPRSummaries(client, [
            prSummary(7, "open", {
              ci: { autoInjectCI: true, state: "passing", failingChecks: [] },
              review: { decision: "approved", hasUnresolvedHumanComments: false, unresolvedBy: [] },
              mergeability: { state: mergeability, reasons: [], prUrl: "https://example.com/pr/7" },
            }),
          ]);
        },
      );
      expect(screen.queryByRole("button", { name: "Merge PR #7" })).not.toBeInTheDocument();
    },
  );

  it("does not offer Merge without a current head SHA", () => {
    renderWithQuery(
      <SessionInspector session={session([pr(7, "open")])} />,
      undefined,
      (client) => {
        seedPRSummaries(client, [
          prSummary(7, "open", {
            headSha: "",
            ci: { autoInjectCI: true, state: "passing", failingChecks: [] },
            review: { decision: "approved", hasUnresolvedHumanComments: false, unresolvedBy: [] },
            mergeability: { state: "mergeable", reasons: [], prUrl: "https://example.com/pr/7" },
          }),
        ]);
      },
    );
    expect(screen.queryByRole("button", { name: "Merge PR #7" })).not.toBeInTheDocument();
  });

  it("offers Merge when the provider requires no review", () => {
    renderWithQuery(
      <SessionInspector session={session([pr(7, "open", { review: "none" })])} />,
      undefined,
      (client) => {
        seedPRSummaries(client, [prSummary(7, "open")]);
      },
    );

    expect(screen.getByRole("button", { name: "Merge PR #7" })).toBeEnabled();
    expect(prSection("Pull request").getByText("No review required")).toBeInTheDocument();
    expect(prSection("Pull request").queryByText("Review pending")).not.toBeInTheDocument();
  });

  it.each(["review_required", "changes_requested"] as const)(
    "does not offer Merge when the review decision is %s",
    (decision) => {
      renderWithQuery(
        <SessionInspector session={session([pr(7, "open")])} />,
        undefined,
        (client) => {
          seedPRSummaries(client, [
            prSummary(7, "open", {
              review: { decision, hasUnresolvedHumanComments: false, unresolvedBy: [] },
            }),
          ]);
        },
      );
      expect(screen.queryByRole("button", { name: "Merge PR #7" })).not.toBeInTheDocument();
    },
  );

  it("does not offer Merge while human review comments are unresolved", () => {
    renderWithQuery(
      <SessionInspector session={session([pr(7, "open")])} />,
      undefined,
      (client) => {
        seedPRSummaries(client, [
          prSummary(7, "open", {
            review: { decision: "none", hasUnresolvedHumanComments: true, unresolvedBy: [] },
          }),
        ]);
      },
    );
    expect(screen.queryByRole("button", { name: "Merge PR #7" })).not.toBeInTheDocument();
  });

  // Issue #514: AO requested changes, the worker pushed a fix, and the provider
  // is satisfied (no checks, no review rule, no open threads). The verdict no
  // review has lifted yet keeps the card's Merge down until AO approves the new
  // head, and the card says what lifts it.
  const renderAfterPushedFix = (ao: Record<string, unknown>) => {
    const respond = commonGetsResponder([], "reviewer-pane", [ao]);
    const fact = pr(7, "open", { ci: "none", review: "none" });
    const summary = prSummary(7, "open", {
      url: fact.url,
      headSha: "def456",
      ci: { autoInjectCI: true, state: "none", failingChecks: [] },
    });
    // Keep the fresh SHA through the mount refetch while the AO query lags.
    getMock.mockImplementation(async (path: string) => path === "/api/v1/sessions/{sessionId}/pr"
      ? { data: { prs: [summary], linkedPrs: [] } }
      : respond(path));
    renderWithQuery(<SessionInspector session={session([fact])} />, undefined, (client) => {
      seedPRSummaries(client, [summary]);
    });
  };
  const changesRequestedOnOldHead = {
    ...approvedReview,
    id: "run-old",
    prUrl: "https://example.com/pr/7",
    status: "delivered",
    verdict: "changes_requested",
    targetSha: "abc123",
  };

  it("shows a failed draft re-review and the remaining AO hold in the PR card", async () => {
    const ao = reviewState(7, "needs_review", "def456");
    mockCommonGets([], "", [{
      ...ao,
      previousRun: changesRequestedOnOldHead,
      latestRun: { ...approvedReview, prUrl: ao.prUrl, targetSha: ao.targetSha, status: "failed", verdict: "", publishState: "pending" },
    }]);
    renderWithQuery(<SessionInspector session={session([pr(7, "draft")])} />, undefined, (client) => {
      seedPRSummaries(client, [prSummary(7, "draft", {
        url: ao.prUrl,
        headSha: ao.targetSha,
        ci: { autoInjectCI: true, state: "none", failingChecks: [] },
        mergeability: { state: "blocked", reasons: ["draft"], prUrl: ao.prUrl, conflictFiles: [] },
      })]);
    });

    const card = prSection("Pull request");
    // The PR summary is cached before the first reviews response arrives.
    expect(card.getByText("Checking merge readiness")).toBeInTheDocument();
    expect(card.queryByText(/Draft is the only blocker|Approved —/)).not.toBeInTheDocument();
    expect(await card.findByText("AO review: failed")).toBeInTheDocument();
    expect(card.getByText(/A re-review must approve the latest commit/)).toBeInTheDocument();
    expect(card.queryByText(/Draft is the only blocker|Approved —|AO review: running/)).not.toBeInTheDocument();
  });

  it.each(["unreviewed", "failed", "cancelled"])("does not offer Merge after a push with an outstanding AO hold (%s)", async (status) => {
    const ao = reviewState(7, "needs_review", status === "unreviewed" ? "def456" : "bbb222");
    renderAfterPushedFix({
      ...ao,
      previousRun: changesRequestedOnOldHead,
      latestRun: status === "unreviewed" ? undefined : {
        ...approvedReview, prUrl: ao.prUrl, targetSha: ao.targetSha, status, verdict: "",
      },
    });

    expect(
      await screen.findByText("AO review requested changes. A re-review must approve the latest commit before this PR can merge."),
    ).toBeInTheDocument();
    const section = prSection("Pull request");
    expect(section.getByText("Not mergeable yet")).toBeInTheDocument();
    expect(section.queryByRole("button", { name: "Merge PR #7" })).not.toBeInTheDocument();
  });

  it("offers Merge once AO approves the new head", async () => {
    renderAfterPushedFix({ ...reviewState(7, "up_to_date", "def456"), previousRun: changesRequestedOnOldHead });

    expect(await screen.findByRole("button", { name: "Merge PR #7" })).toBeEnabled();
    expect(screen.queryByText("Not mergeable yet")).not.toBeInTheDocument();
  });

  it("uses the state chip as the single merged-state indicator", () => {
    renderWithQuery(
      <SessionInspector
        session={session([pr(7, "merged")], { status: "merged" })}
      />,
    );

    const card = prSection("Pull request")
      .getByText("PR #7")
      .closest("article") as HTMLElement;
    expect(within(card).getByText("merged", { exact: true })).toHaveClass(
      "border-border-strong",
      "bg-overlay",
      "text-success",
    );
    expect(
      within(card).queryByText("Pull request merged"),
    ).not.toBeInTheDocument();
  });

  it("omits PR cards and PR policies until a PR is known, even for PR output", () => {
    renderWithQuery(<SessionInspector session={session([], { outputType: "pr" })} />);
    expect(screen.queryByText(/PR #\d+/)).not.toBeInTheDocument();
    expect(screen.queryByText("No pull request opened yet.")).not.toBeInTheDocument();
    expect(screen.queryByText("Session controls")).not.toBeInTheDocument();
    expect(screen.queryByRole("switch", { name: "Automatically fix CI failures" })).not.toBeInTheDocument();
  });

  it("renders the PR section only when the session has a PR", () => {
    const { unmount } = renderWithQuery(<SessionInspector session={session([], { outputType: "none" })} />);
    expect(screen.queryByRole("button", { name: "Branch" })).not.toBeInTheDocument();
    expect(screen.queryByText("Pull request")).not.toBeInTheDocument();
    unmount();

    renderWithQuery(<SessionInspector session={session([pr(7, "open")], { outputType: "none" })} />);
    expect(screen.getByRole("button", { name: "Pull request" })).toBeInTheDocument();
  });

  it("hides the section entirely when the session has no known output type", () => {
    renderWithQuery(<SessionInspector session={session([], { outputType: undefined })} />);
    expect(
      screen.queryByText("No pull request opened yet."),
    ).not.toBeInTheDocument();
    expect(screen.queryByText("Pull request")).not.toBeInTheDocument();
  });

  it("hides the section entirely when the session's output type is explicitly none", () => {
    renderWithQuery(<SessionInspector session={session([], { outputType: "none" })} />);
    expect(
      screen.queryByText("No pull request opened yet."),
    ).not.toBeInTheDocument();
    expect(screen.queryByText("Pull request")).not.toBeInTheDocument();
  });

  it("keeps durable session policies in Summary and operational review controls in Reviews", async () => {
    renderWithQuery(<SessionInspector session={session([pr(7, "open")])} />);

    expect(screen.getByText("Session controls")).toBeInTheDocument();

    const policyRow = (name: string) =>
      screen
        .getByRole("switch", { name })
        .closest("[data-slot='inspector-policy-row']") as HTMLElement;
    const ciRow = policyRow("Automatically fix CI failures");
    const reviewRow = policyRow("Automatically fix review comments");
    const terminateRow = policyRow(
      "Archive session when pull requests merge",
    );
    const prCard = prSection("Pull request")
      .getByText("PR #7")
      .closest("article") as HTMLElement;
    const appearsBefore = (first: HTMLElement, second: HTMLElement) =>
      Boolean(
        first.compareDocumentPosition(second) &
        Node.DOCUMENT_POSITION_FOLLOWING,
      );

    expect(appearsBefore(prCard, ciRow)).toBe(true);
    expect(ciRow.className).toBe(terminateRow.className);
    expect(reviewRow.className).toBe(terminateRow.className);
    expect(ciRow.parentElement).not.toHaveClass(
      "rounded-lg",
      "border",
      "bg-surface",
    );


    for (const name of [
      "Automatically fix CI failures",
      "Automatically fix review comments",
      "Archive session when pull requests merge",
    ]) {
      const toggle = screen.getByRole("switch", { name });
      expect(toggle).toHaveClass("h-4", "w-8", "rounded-full");
      expect(toggle.querySelector("[data-slot='switch-thumb']")).toHaveClass(
        "size-3.5",
        "rounded-full",
      );
    }
    expect(
      screen.getByRole("button", {
        name: "Sends CI failures to the worker for this session's PRs.",
      }),
    ).toBeInTheDocument();
    expect(
      screen.getByRole("button", {
        name: "When disabled, AO keeps this session open after all pull requests merge.",
      }),
    ).toBeInTheDocument();

    await userEvent.click(screen.getByRole("tab", { name: "Reviews" }));
    expect(
      await screen.findByRole("button", { name: "Run review" }),
    ).toBeInTheDocument();
    expect(
      screen.queryByRole("switch", { name: "Automatically fix review comments" }),
    ).not.toBeInTheDocument();
    expect(screen.getByRole("switch", { name: "Auto review" })).toBeInTheDocument();

  });

  it("stops an active TUI turn without archiving its session", async () => {
    renderWithQuery(
      <SessionInspector session={session([], {
        mode: "tui",
        status: "working",
        activity: { state: "active", lastActivityAt: "2026-06-15T10:00:00Z" },
      })} />,
    );

    await userEvent.click(await screen.findByRole("button", { name: "Stop turn" }));
    await waitFor(() => expect(postMock).toHaveBeenCalledWith(
      "/api/v1/sessions/{sessionId}/stop-turn",
      { params: { path: { sessionId: "sess-1" } } },
    ));
    expect(postCallsFor("/api/v1/sessions/{sessionId}/kill")).toHaveLength(0);
    const requested = await screen.findByRole("button", { name: "Stop requested" });
    expect(requested).toBeDisabled();
    await userEvent.click(requested);
    expect(postCallsFor("/api/v1/sessions/{sessionId}/stop-turn")).toHaveLength(1);
  });

  it("shows Stop requested when another client already stopped the turn", async () => {
    postMock.mockResolvedValue({
      error: { error: "conflict", code: "SESSION_TURN_STOP_PENDING", message: "a stop was already sent for this turn" },
      response: { status: 409 },
    });
    renderWithQuery(<SessionInspector session={session([], { mode: "tui", activity: { state: "active", lastActivityAt: "2026-06-15T10:00:00Z" } })} />);
    await userEvent.click(await screen.findByRole("button", { name: "Stop turn" }));
    expect(await screen.findByRole("button", { name: "Stop requested" })).toBeDisabled();
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
  });

  it("shows a stop failure and allows a retry", async () => {
    postMock.mockResolvedValue({
      error: { error: "conflict", code: "SESSION_COMPOSER_BUSY", message: "Clear the draft first" },
      response: { status: 409 },
    });
    renderWithQuery(<SessionInspector session={session([], { mode: "tui", activity: { state: "active", lastActivityAt: "2026-06-15T10:00:00Z" } })} />);
    await userEvent.click(await screen.findByRole("button", { name: "Stop turn" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Clear the draft first");
    expect(screen.getByRole("button", { name: "Stop turn" })).toBeEnabled();
  });

  it.each([
    { activity: { state: "idle", lastActivityAt: "2026-06-15T10:00:00Z" } },
    { mode: "chat" },
    { cloud: { orgId: "org-1" } },
    { provider: "opencode-v2" },
    { isTerminated: true },
  ] satisfies Partial<WorkspaceSession>[])("hides Stop turn for an ineligible session %j", (overrides) => {
    renderWithQuery(<SessionInspector session={session([pr(7, "open")], {
      mode: "tui", activity: { state: "active", lastActivityAt: "2026-06-15T10:00:00Z" }, ...overrides,
    })} />, undefined, (client) => client.setQueryData(["agent-readiness"], {
      agents: ["claude-code", "opencode-v2"].map((id) => agentReadiness(id, id, { canStopTurn: id === "claude-code" })),
    }));
    expect(screen.queryByRole("button", { name: "Stop turn" })).not.toBeInTheDocument();
  });

  it("allows Stop turn again when a new prompt starts a turn", async () => {
    const active = session([], { mode: "tui", activity: { state: "active", lastActivityAt: "2026-06-15T10:00:00Z" } });
    const { rerender, queryClient } = renderWithQuery(<SessionInspector session={active} />);
    await userEvent.click(await screen.findByRole("button", { name: "Stop turn" }));
    expect(await screen.findByRole("button", { name: "Stop requested" })).toBeDisabled();
    rerender(
      <QueryClientProvider client={queryClient}>
        <TooltipProvider><SessionInspector session={{ ...active, lastUserMessageAt: "2026-06-15T10:01:00Z" }} /></TooltipProvider>
      </QueryClientProvider>,
    );
    expect(screen.getByRole("button", { name: "Stop turn" })).toBeEnabled();
  });

  it("persists the CI injection policy", async () => {
    renderWithQuery(<SessionInspector session={session([pr(7, "open")])} />);

    const toggle = screen.getByRole("switch", {
      name: "Automatically fix CI failures",
    });
    expect(toggle).toBeChecked();
    await userEvent.click(toggle);

    expect(toggle).not.toBeChecked();
    await waitFor(() =>
      expect(patchMock).toHaveBeenCalledWith(
        "/api/v1/sessions/{sessionId}/auto-inject-ci",
        {
          params: { path: { sessionId: "sess-1" } },
          body: { autoInjectCI: false },
        },
      ),
    );
  });

  it("restores the CI injection toggle and shows the API error when saving fails", async () => {
    patchMock.mockResolvedValueOnce({
      error: new Error("CI policy unavailable"),
      response: { status: 500 },
    });
    renderWithQuery(<SessionInspector session={session([pr(7, "open")])} />);

    const toggle = screen.getByRole("switch", {
      name: "Automatically fix CI failures",
    });
    await userEvent.click(toggle);

    expect(
      await screen.findByText("CI policy unavailable"),
    ).toBeInTheDocument();
    expect(toggle).toBeChecked();
  });

  it("shows failing checks without an injection notice", () => {
    const failingPR = prSummary(7, "open", {
      ci: {
        autoInjectCI: false,
        state: "failing",
        failingChecks: [
          {
            name: "unit",
            status: "failed",
            conclusion: "failure",
            url: "https://ci.example/unit",
          },
        ],
      },
      mergeability: {
        state: "blocked",
        reasons: ["required checks failing"],
        prUrl: "https://example.com/pr/7",
      },
    });
    renderWithQuery(
      <SessionInspector session={session([pr(7, "open")])} />,
      undefined,
      (client) => {
        seedPRSummaries(client, [failingPR]);
      },
    );

    const card = prSection("Pull request")
      .getByText("PR #7")
      .closest("article") as HTMLElement;
    expect(within(card).getByText("Checks failing")).toBeInTheDocument();
    expect(within(card).queryByText("CI failures not injected")).not.toBeInTheDocument();
  });

  it("links each PR to its url", () => {
    renderWithQuery(
      <SessionInspector session={session([pr(41, "open"), pr(42, "draft")])} />,
    );
    const links = [
      prSection("Pull requests (2)").getByRole("link", { name: "Open PR #41" }),
      prSection("Pull requests (2)").getByRole("link", { name: "Open PR #42" }),
    ];
    expect(links[0]).toHaveClass(
      "text-settings-label",
      "hover:text-settings-label",
    );
    expect(links.map((a) => a.getAttribute("href"))).toEqual([
      "https://example.com/pr/41",
      "https://example.com/pr/42",
    ]);
  });
});

const artifact = (
  overrides: Partial<SessionArtifact> & { path: string },
): SessionArtifact => ({
  kind: "file",
  name: overrides.path,
  size: 128,
  updatedAt: freshIso,
  ...overrides,
});

describe("SessionInspector Artifacts section", () => {
  it("shows an artifact list, not the empty PR state, when the session output is artifacts", () => {
    renderWithQuery(
      <SessionInspector
        session={session([], {
          outputType: "artifact",
          artifactFiles: [
            artifact({ path: "notes.md", name: "notes.md", kind: "markdown" }),
            artifact({ path: "report.html", name: "report.html", kind: "html" }),
          ],
        })}
      />,
    );

    expect(screen.getByText("Artifacts (2)")).toBeInTheDocument();
    expect(screen.getByText("notes.md")).toBeInTheDocument();
    expect(screen.getByText("report.html")).toBeInTheDocument();
    expect(
      screen.queryByText("No pull request opened yet."),
    ).not.toBeInTheDocument();
  });

  it("does not show artifacts for a plain PR session with no artifact files", () => {
    renderWithQuery(<SessionInspector session={session([pr(7, "open")], { outputType: "pr" })} />);

    expect(screen.getByText("Pull request")).toBeInTheDocument();
    expect(screen.queryByText(/Artifacts? /)).not.toBeInTheDocument();
  });

  it("shows separate pull request and artifact sections when a session has both (pr_artifact)", () => {
    renderWithQuery(
      <SessionInspector
        session={session([pr(7, "open")], {
          outputType: "pr_artifact",
          artifactFiles: [artifact({ path: "notes.md" })],
        })}
      />,
    );

    expect(screen.getByText("Pull request")).toBeInTheDocument();
    expect(screen.getByText("Artifact")).toBeInTheDocument();
    expect(screen.getAllByText("PR #7").length).toBeGreaterThan(0);
    expect(screen.getByText("notes.md")).toBeInTheDocument();
  });

  it("opens an html artifact through the Browser preview flow", async () => {
    renderWithQuery(
      <SessionInspector
        session={session([], {
          outputType: "artifact",
          artifactFiles: [
            artifact({
              path: "report.html",
              name: "report.html",
              kind: "html",
              previewUrl: "http://sess-1.localhost:3001/report.html",
            }),
          ],
        })}
      />,
    );

    fireEvent.click(screen.getByText("report.html"));

    await waitFor(() =>
      expect(postMock).toHaveBeenCalledWith("/api/v1/sessions/{sessionId}/preview", {
        params: { path: { sessionId: "sess-1" } },
        body: { url: "http://sess-1.localhost:3001/report.html" },
      }),
    );
  });

  it("opens an html artifact through the Browser preview flow even after the session terminates", async () => {
    renderWithQuery(
      <SessionInspector
        session={session([], {
          outputType: "artifact",
          isTerminated: true,
          status: "terminated",
          artifactFiles: [
            artifact({
              path: "report.html",
              name: "report.html",
              kind: "html",
              previewUrl: "http://sess-1.localhost:3001/report.html",
            }),
          ],
        })}
      />,
    );

    fireEvent.click(screen.getByText("report.html"));

    await waitFor(() =>
      expect(postMock).toHaveBeenCalledWith("/api/v1/sessions/{sessionId}/preview", {
        params: { path: { sessionId: "sess-1" } },
        body: { url: "http://sess-1.localhost:3001/report.html" },
      }),
    );
  });

  it("opens a markdown/file artifact through the artifact viewer flow", () => {
    const onOpenArtifact = vi.fn();
    renderWithQuery(
      <SessionInspector
        onOpenArtifact={onOpenArtifact}
        session={session([], {
          outputType: "artifact",
          artifactFiles: [artifact({ path: "notes.md", name: "notes.md", kind: "markdown" })],
        })}
      />,
    );

    fireEvent.click(screen.getByText("notes.md"));

    expect(onOpenArtifact).toHaveBeenCalledWith({ path: "notes.md" });
    expect(postMock).not.toHaveBeenCalledWith(
      "/api/v1/sessions/{sessionId}/preview",
      expect.anything(),
    );
  });

  it("opens the Artifacts view from its own tab", async () => {
    const onViewChange = vi.fn();
    renderWithQuery(
      <SessionInspector
        onViewChange={onViewChange}
        session={session([], {
          artifactFiles: [artifact({ path: "notes.md", name: "notes.md", kind: "markdown" })],
        })}
      />,
    );

    expect(screen.queryByRole("button", { name: "More" })).not.toBeInTheDocument();
    expect(screen.getByRole("tab", { name: "Summary" })).toHaveAttribute("aria-selected", "true");

    await userEvent.click(screen.getByRole("tab", { name: "Artifacts" }));

    expect(onViewChange).toHaveBeenCalledWith("artifacts");
    expect(await screen.findByRole("button", { name: /notes\.md/ })).toBeInTheDocument();
    expect(screen.getByRole("tab", { name: "Summary" })).toHaveAttribute("aria-selected", "false");
    expect(screen.getByRole("tab", { name: "Artifacts" })).toHaveAttribute("aria-selected", "true");
  });

  it("keeps the Artifacts tab for a requested artifact the session does not list yet", () => {
    const onViewChange = vi.fn();
    renderWithQuery(
      <SessionInspector
        artifactRequest={{ key: 1, path: "fresh.md" }}
        onViewChange={onViewChange}
        session={session([], { artifactFiles: [] })}
        view="artifacts"
      />,
    );

    expect(screen.getByRole("tab", { name: "Artifacts" })).toHaveAttribute("aria-selected", "true");
    expect(onViewChange).not.toHaveBeenCalledWith("summary");
  });

  it("keeps a requested Artifacts view while the session is loading", () => {
    const onViewChange = vi.fn();
    renderWithQuery(<SessionInspector onViewChange={onViewChange} view="artifacts" />);

    expect(onViewChange).not.toHaveBeenCalled();
  });

  it("hides the Artifacts tab when the session has no artifacts", () => {
    renderWithQuery(<SessionInspector session={session([], { artifactFiles: [] })} view="artifacts" />);

    expect(screen.queryByRole("tab", { name: "Artifacts" })).not.toBeInTheDocument();
    expect(screen.getByRole("tab", { name: "Summary" })).toHaveAttribute("aria-selected", "true");
  });

  it("does not render a feedback button on artifact rows", () => {
    renderWithQuery(
      <SessionInspector
        onOpenArtifact={vi.fn()}
        session={session([], {
          outputType: "artifact",
          artifactFiles: [artifact({ path: "report.html", name: "report.html", kind: "html", previewUrl: "http://sess-1.localhost:3001/report.html" })],
        })}
      />,
    );

    expect(screen.queryByRole("button", { name: "Add feedback: report.html" })).not.toBeInTheDocument();
  });
});

describe("SessionInspector usage", () => {
	it("does not show usage or cost, even in Developer Mode", async () => {
		useUiStore.getState().setDeveloperMode(true);

		renderWithQuery(<SessionInspector session={session([pr(7, "open")])} />);
		expect(await screen.findByRole("button", { name: "Pull request" })).toBeInTheDocument();
		expect(screen.queryByText("Usage & cost")).not.toBeInTheDocument();
		expect(getMock).not.toHaveBeenCalledWith("/api/v1/usage/sessions/{sessionId}", expect.anything());
	});
});

describe("SessionInspector completion controls", () => {
  it("persists the terminate-on-merge preference", async () => {
    renderWithQuery(<SessionInspector session={session([pr(7, "open")])} />);

    await userEvent.click(
      screen.getByRole("switch", {
        name: "Archive session when pull requests merge",
      }),
    );

    await waitFor(() =>
      expect(patchMock).toHaveBeenCalledWith(
        "/api/v1/sessions/{sessionId}/merge-policy",
        {
          params: { path: { sessionId: "sess-1" } },
          body: { terminateOnPrMerge: true },
        },
      ),
    );
  });

  it("terminates a live merged session and returns to its orchestrator immediately", async () => {
    postMock.mockReturnValue(new Promise(() => {}));
    const worker = session([pr(7, "merged")], { status: "merged" });
    const orchestrator = session([], {
      id: "orch-1",
      kind: "orchestrator",
      title: "orchestrator",
    });
    renderWithQuery(<SessionInspector session={worker} />, [
      {
        id: "ws-1",
        name: "my-app",
        path: "/repo",
        sessions: [worker, orchestrator],
      },
    ]);

    expect(
      screen.queryByRole("switch", {
        name: "Archive session when pull requests merge",
      }),
    ).not.toBeInTheDocument();
    await userEvent.click(
      screen.getByRole("button", { name: "Archive session" }),
    );

    await waitFor(() =>
      expect(postMock).toHaveBeenCalledWith("/api/v1/sessions/{sessionId}/kill", {
        params: { path: { sessionId: "sess-1" } },
        body: undefined,
      }),
    );
    // Archiving is instant: no confirmation dialog, the kill POST is in flight.
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
    expect(navigateMock).toHaveBeenCalledWith({
      to: "/projects/$projectId/sessions/$sessionId",
      params: { projectId: "ws-1", sessionId: "orch-1" },
    });
  });

  it("still navigates optimistically when a termination fails", async () => {
    postMock.mockResolvedValueOnce({
      error: new Error("runtime teardown failed"),
      response: { status: 500 },
    });
    renderWithQuery(
      <SessionInspector
        session={session([pr(7, "merged")], { status: "merged" })}
      />,
    );

    await userEvent.click(
      screen.getByRole("button", { name: "Archive session" }),
    );

    await waitFor(() => expect(postMock).toHaveBeenCalledTimes(1));
    expect(navigateMock).toHaveBeenCalledWith({
      to: "/projects/$projectId",
      params: { projectId: "ws-1" },
    });
  });

  it("hides completion controls after the session is terminated", () => {
    renderWithQuery(
      <SessionInspector
        session={session([pr(7, "merged")], {
          status: "merged",
          isTerminated: true,
        })}
      />,
    );

    expect(screen.queryByText("Completion")).not.toBeInTheDocument();
    expect(
      screen.queryByRole("button", { name: "Archive session" }),
    ).not.toBeInTheDocument();
  });

  it("does not show completion controls for orchestrator sessions", () => {
    renderWithQuery(
      <SessionInspector session={session([], { kind: "orchestrator" })} />,
    );

    expect(screen.queryByText("Completion")).not.toBeInTheDocument();
    expect(
      screen.queryByRole("switch", {
        name: "Archive session when pull requests merge",
      }),
    ).not.toBeInTheDocument();
  });
});

describe("SessionInspector Activity section", () => {
  const activitySectionElement = () =>
    screen
      .getByText("Activity")
      .closest("[data-testid='inspector-section']") as HTMLElement;
  const activitySection = () => within(activitySectionElement());

  it("offers a managed resume only for an exited, nonterminated agent", async () => {
    renderWithQuery(
      <SessionInspector
        session={session([], {
          status: "exited",
          activity: { state: "exited", lastActivityAt: "2026-06-15T10:00:00Z" },
        })}
      />,
    );

    await userEvent.click(
      activitySection().getByRole("button", { name: "Resume agent" }),
    );

    await waitFor(() =>
      expect(postMock).toHaveBeenCalledWith(
        "/api/v1/sessions/{sessionId}/resume-agent",
        {
          params: { path: { sessionId: "sess-1" } },
        },
      ),
    );
  });

  it("does not offer agent resume for a live or terminated session", () => {
    const live = renderWithQuery(
      <SessionInspector
        session={session([], {
          status: "idle",
          activity: { state: "idle", lastActivityAt: "2026-06-15T10:00:00Z" },
        })}
      />,
    );

    expect(
      screen.queryByRole("button", { name: "Resume agent" }),
    ).not.toBeInTheDocument();
    expect(
      activitySectionElement().querySelector(".mt-3.border-t.pt-3:not([data-testid=session-account-summary])"),
    ).not.toBeInTheDocument();

    live.unmount();
    renderWithQuery(
      <SessionInspector
        session={session([], {
          status: "terminated",
          isTerminated: true,
          activity: { state: "exited", lastActivityAt: "2026-06-15T10:00:00Z" },
        })}
      />,
    );
    expect(
      screen.queryByRole("button", { name: "Resume agent" }),
    ).not.toBeInTheDocument();
  });

  it("does not offer agent resume while an agent switch owns the exited source", () => {
    renderWithQuery(
      <SessionInspector
        session={session([], {
          status: "exited",
          activity: { state: "exited", lastActivityAt: "2026-06-15T10:00:00Z" },
          activeAgentSwitch: {
            id: "switch-1",
            fromHarness: "claude-code",
            targetHarness: "codex",
            state: "source_stopped",
            agentHandoffStatus: "received",
          },
        })}
      />,
    );

    expect(
      screen.queryByRole("button", { name: "Resume agent" }),
    ).not.toBeInTheDocument();
  });

  it("does not offer agent resume during an interface transition", () => {
    renderWithQuery(
      <SessionInspector
        session={session([], {
          status: "exited",
          activity: { state: "exited", lastActivityAt: "2026-06-15T10:00:00Z" },
        })}
      />,
      undefined,
      (client) => {
        client.setQueryData(
          sessionInterfaceTransitionQueryKey("sess-1"),
          sessionInterfaceTransitionStatus("sess-1"),
        );
      },
    );

    expect(
      screen.queryByRole("button", { name: "Resume agent" }),
    ).not.toBeInTheDocument();
    expect(
      activitySectionElement().querySelector(".mt-3.border-t.pt-3:not([data-testid=session-account-summary])"),
    ).not.toBeInTheDocument();
  });

  it("keeps resume failures visible beside the action", async () => {
    postMock.mockResolvedValueOnce({
      error: new Error("agent restart failed"),
      response: { status: 500 },
    });
    renderWithQuery(
      <SessionInspector
        session={session([], {
          status: "exited",
          activity: { state: "exited", lastActivityAt: "2026-06-15T10:00:00Z" },
        })}
      />,
    );

    await userEvent.click(
      activitySection().getByRole("button", { name: "Resume agent" }),
    );

    expect(
      await activitySection().findByText("agent restart failed"),
    ).toBeInTheDocument();
  });

  it.each([
    ["idle", "Idle"],
    ["active", "Working"],
    ["waiting_input", "Input Needed"],
    ["exited", "Exited"],
  ] as const)("renders %s from raw session activity", (state, label) => {
    renderWithQuery(
      <SessionInspector
        session={session([pr(7, "open")], {
          status: "review_pending",
          activity: { state, lastActivityAt: "2026-06-15T10:00:00Z" },
        })}
      />,
    );

    expect(activitySection().getByText(label)).toBeInTheDocument();
  });

  it("renders unknown activity through the shared activity label", () => {
    renderWithQuery(
      <SessionInspector
        session={session([], {
          status: "working",
          activity: {
            state: "unknown",
            lastActivityAt: "2026-06-15T10:00:00Z",
          },
        })}
      />,
    );

    expect(activitySection().getByText("Unknown")).toBeInTheDocument();
    expect(
      activitySection().queryByText("Activity Unavailable"),
    ).not.toBeInTheDocument();
  });

  it("falls back to unknown when no activity has been reported", () => {
    renderWithQuery(
      <SessionInspector session={session([], { status: "working" })} />,
    );

    expect(activitySection().getByText("Unknown")).toBeInTheDocument();
  });

  it("keeps the last known activity visible when the daemon reports no signal", () => {
    renderWithQuery(
      <SessionInspector
        session={session([], {
          status: "no_signal",
          activity: { state: "idle", lastActivityAt: "2026-06-15T10:00:00Z" },
        })}
      />,
    );

    const activityRow = activitySection()
      .getByText("Idle")
      .closest("[data-testid='inspector-timeline-event']") as HTMLElement;
    expect(within(activityRow).getByText("No Signal")).toBeInTheDocument();
  });

  it("does not derive the Activity label from PR-oriented session status", () => {
    renderWithQuery(
      <SessionInspector
        session={session([], {
          status: "review_pending",
          activity: { state: "idle", lastActivityAt: "2026-06-15T10:00:00Z" },
        })}
      />,
    );

    expect(activitySection().getByText("Idle")).toBeInTheDocument();
    expect(
      activitySection().queryByText("Input Needed"),
    ).not.toBeInTheDocument();
  });

  it.each([
    ["ci_failed", "CI Failed"],
    ["changes_requested", "Changes Requested"],
    ["commented", "Commented"],
  ] as const)(
    "renders %s as an SCM state in the current Activity row",
    (status, label) => {
      renderWithQuery(
        <SessionInspector
          session={session([], {
            status,
            activity: { state: "idle", lastActivityAt: "2026-06-15T10:00:00Z" },
          })}
        />,
      );

      const activityRow = activitySection()
        .getByText("Idle")
        .closest("[data-testid='inspector-timeline-event']") as HTMLElement;
      expect(within(activityRow).getByText(label)).toBeInTheDocument();
    },
  );

  it("keeps an unresolved, non-blocking review comment visible as Commented feedback while the agent is working (#5765)", () => {
    renderWithQuery(
      <SessionInspector
        session={session(
          [pr(5765, "open", { review: "review_required", reviewComments: true })],
          {
            status: "working",
            activity: { state: "active", lastActivityAt: "2026-06-15T10:00:00Z" },
          },
        )}
      />,
    );

    const activityRow = activitySection()
      .getByText("Working")
      .closest("[data-testid='inspector-timeline-event']") as HTMLElement;
    expect(within(activityRow).getByText("Commented")).toBeInTheDocument();
    expect(within(activityRow).queryByText("Changes Requested")).not.toBeInTheDocument();
  });

  it("does not show Commented for a stale unresolved comment on a merged PR", () => {
    renderWithQuery(
      <SessionInspector
        session={session(
          [pr(5765, "merged", { review: "review_required", reviewComments: true })],
          {
            status: "idle",
            activity: { state: "idle", lastActivityAt: "2026-06-15T10:00:00Z" },
          },
        )}
      />,
    );

    const activityRow = activitySection()
      .getByText("Idle")
      .closest("[data-testid='inspector-timeline-event']") as HTMLElement;
    expect(within(activityRow).queryByText("Commented")).not.toBeInTheDocument();
  });

  it("ignores stale failing CI from a merged PR when the open PR is passing", () => {
    renderWithQuery(
      <SessionInspector
        session={session(
          [pr(5753, "open", { ci: "passing" }), pr(5754, "merged", { ci: "failing" })],
          {
            status: "working",
            activity: { state: "idle", lastActivityAt: "2026-06-15T10:00:00Z" },
          },
        )}
      />,
    );

    const activityRow = activitySection()
      .getByText("Idle")
      .closest("[data-testid='inspector-timeline-event']") as HTMLElement;
    expect(within(activityRow).queryByText("CI Failed")).not.toBeInTheDocument();
  });

  it("renders PR conflicts as an SCM state in the current Activity row", () => {
    renderWithQuery(
      <SessionInspector
        session={session([pr(7, "open", { mergeability: "conflicting" })], {
          status: "working",
          activity: { state: "idle", lastActivityAt: "2026-06-15T10:00:00Z" },
        })}
      />,
    );

    const activityRow = activitySection()
      .getByText("Idle")
      .closest("[data-testid='inspector-timeline-event']") as HTMLElement;
    expect(within(activityRow).getByText("Conflict")).toBeInTheDocument();
  });

  it.each(["closed", "merged"] as const)("ignores a conflict and changes requested left on a %s PR when the open PR is clean", (state) => {
    renderWithQuery(
      <SessionInspector
        session={session(
          [pr(5134, state, { mergeability: "conflicting", review: "changes_requested" }), pr(5135, "open", { mergeability: "mergeable" })],
          {
            status: "working",
            activity: { state: "idle", lastActivityAt: "2026-06-15T10:00:00Z" },
          },
        )}
      />,
    );

    const activityRow = activitySection()
      .getByText("Idle")
      .closest("[data-testid='inspector-timeline-event']") as HTMLElement;
    expect(within(activityRow).queryByText("Conflict")).not.toBeInTheDocument();
    expect(within(activityRow).queryByText("Changes Requested")).not.toBeInTheDocument();
  });

  it.each(["open", "draft"] as const)("keeps a %s PR's conflict and requested changes beside a clean closed PR", (state) => {
    renderWithQuery(
      <SessionInspector
        session={session(
          [pr(7, state, { mergeability: "conflicting", review: "changes_requested" }), pr(8, "closed", { mergeability: "mergeable" })],
          {
            status: "working",
            activity: { state: "idle", lastActivityAt: "2026-06-15T10:00:00Z" },
          },
        )}
      />,
    );

    const activityRow = activitySection()
      .getByText("Idle")
      .closest("[data-testid='inspector-timeline-event']") as HTMLElement;
    expect(within(activityRow).getByText("Conflict")).toBeInTheDocument();
    expect(within(activityRow).getByText("Changes Requested")).toBeInTheDocument();
  });

  it("timestamps the live Activity state so it participates in chronological ordering", () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date("2026-06-15T12:00:00Z"));

    renderWithQuery(
      <SessionInspector
        session={session([], {
          status: "working",
          updatedAt: freshIso,
          activity: { state: "active", lastActivityAt: "2026-06-15T10:00:00Z" },
        })}
      />,
    );

    const activityRow = activitySection()
      .getByText("Working")
      .closest("[data-testid='inspector-timeline-event']") as HTMLElement;
    expect(within(activityRow).getByText("2h ago")).toBeInTheDocument();
  });

  it("renders each Activity event as one row with its time on the right", () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date("2026-06-15T12:00:00Z"));
    renderWithQuery(
      <SessionInspector
        session={session([pr(7, "open")], {
          status: "working",
          createdAt: "2026-06-15T09:00:00Z",
          activity: { state: "idle", lastActivityAt: "2026-06-15T10:00:00Z" },
        })}
      />,
    );

    for (const label of [/Created workspace/, "Idle"]) {
      const row = activitySection()
        .getByText(label)
        .closest("[data-testid='inspector-timeline-event']") as HTMLElement;
      expect(row).toHaveClass("flex", "items-center");
      expect(row.firstElementChild).toHaveClass("rounded-full");
      expect(row.lastElementChild).toHaveClass("font-mono");
    }
    expect(screen.queryByTestId("inspector-timeline-connector")).not.toBeInTheDocument();
  });

  it("lists the branch's newest commits in Activity", async () => {
    const respond = commonGetsResponder();
    getMock.mockImplementation(async (path: string) =>
      path === "/api/v1/sessions/{sessionId}/workspace/history"
        ? {
          data: {
            sessionId: "sess-1",
            commits: Array.from({ length: 7 }, (_, index) => ({
              sha: `c${index}`,
              subject: `commit ${index}`,
              author: "ada",
              timestamp: `2026-06-15T10:0${index}:00Z`,
              files: [],
            })),
          },
          error: undefined,
        }
        : respond(path),
    );
    renderWithQuery(<SessionInspector session={session([])} />);

    expect(await activitySection().findByText("commit 0")).toBeInTheDocument();
    expect(activitySection().getAllByText("Committed")).toHaveLength(5);
    expect(activitySection().queryByText("commit 5")).not.toBeInTheDocument();
  });

  it("uses the timeline node as the single live activity indicator", () => {
    renderWithQuery(
      <SessionInspector
        session={session([], {
          status: "working",
          activity: { state: "active", lastActivityAt: "2026-06-15T10:00:00Z" },
        })}
      />,
    );

    const activityRow = activitySection()
      .getByText("Working")
      .closest("[data-testid='inspector-timeline-event']") as HTMLElement;
    const marker = activityRow.querySelector(
      "span[aria-hidden='true'].rounded-full",
    ) as HTMLElement;
    expect(marker).toHaveClass("animate-status-pulse");
    expect(
      within(activityRow).getByText("Working").querySelector(".rounded-full"),
    ).not.toBeInTheDocument();
  });

  it("aligns summary section headings on one shared inset", () => {
    renderWithQuery(
      <SessionInspector
        session={session([pr(7, "open")], {
          status: "working",
          activity: { state: "active", lastActivityAt: "2026-06-15T10:00:00Z" },
        })}
      />,
    );

    for (const title of ["Pull request", "Session controls", "Activity"]) {
      expect(
        screen.getByText(title).closest('[data-testid="inspector-section"]'),
      ).toBeInTheDocument();
    }
  });

	it("keeps execution context out of the summary", () => {
		renderWithQuery(<SessionInspector session={session([], { branch: "feature/session" })} />);

		expect(screen.queryByTestId("execution-context")).not.toBeInTheDocument();
	});

  it("keeps workspace, PR, and SCM context rows in the Activity timeline", () => {
    renderWithQuery(
      <SessionInspector
        session={session(
          [pr(7, "open", { ci: "failing", review: "changes_requested" })],
          {
            status: "ci_failed",
            activity: { state: "idle", lastActivityAt: "2026-06-15T10:00:00Z" },
          },
        )}
      />,
    );

    expect(
      activitySection().getByText(/Created workspace/),
    ).toBeInTheDocument();
    expect(activitySection().getByText("Opened")).toBeInTheDocument();
    expect(activitySection().getByText("PR #7")).toBeInTheDocument();
    const activityRow = activitySection()
      .getByText("Idle")
      .closest("[data-testid='inspector-timeline-event']") as HTMLElement;
    expect(within(activityRow).getByText("CI Failed")).toBeInTheDocument();
    expect(
      within(activityRow).getByText("Changes Requested"),
    ).toBeInTheDocument();
  });

  it("links and timestamps draft, opened, and merged PR milestones from backend lifecycle times", async () => {
    const minutesAgo = (minutes: number) =>
      new Date(Date.now() - minutes * 60 * 1000).toISOString();
    const summaries = [
      prSummary(8, "draft", {
        createdAt: minutesAgo(120),
        stateChangedAt: minutesAgo(120),
      }),
      prSummary(7, "open", {
        createdAt: minutesAgo(60),
        stateChangedAt: minutesAgo(15),
      }),
      prSummary(6, "merged", {
        createdAt: minutesAgo(180),
        stateChangedAt: minutesAgo(30),
      }),
    ];
    getMock.mockImplementation(async (path: string) => {
      if (path === "/api/v1/sessions/{sessionId}/pr") {
        return {
          data: { sessionId: "sess-1", prs: summaries },
          error: undefined,
        };
      }
      if (path === "/api/v1/sessions/{sessionId}/qa") return { data: { mode: "off", prs: [], runs: [] }, error: undefined };
      return { data: { reviewerHandleId: "", reviews: [] }, error: undefined };
    });

    renderWithQuery(
      <SessionInspector
        session={session(
          [
            pr(8, "draft", {
              url: `https://api.github.com/repos/acme/repo/pulls/8`,
            }),
            pr(7, "open", {
              url: `https://api.github.com/repos/acme/repo/pulls/7`,
            }),
            pr(6, "merged", {
              url: `https://api.github.com/repos/acme/repo/pulls/6`,
            }),
          ],
          {
            status: "merged",
            activity: { state: "idle", lastActivityAt: "2026-06-15T11:50:00Z" },
          },
        )}
      />,
    );

    await waitFor(() => {
      expect(screen.getByRole("link", { name: "Draft PR #8" })).toHaveAttribute(
        "href",
        "https://github.com/acme/repo/pull/8",
      );
    });
    const draftLink = screen.getByRole("link", { name: "Draft PR #8" });
    expect(
      within(
        draftLink.closest(
          "[data-testid='inspector-timeline-event']",
        ) as HTMLElement,
      ).getByText("2h ago"),
    ).toBeInTheDocument();

    const openLink = screen.getByRole("link", { name: "Opened PR #7" });
    expect(
      within(
        openLink.closest(
          "[data-testid='inspector-timeline-event']",
        ) as HTMLElement,
      ).getByText("1h ago"),
    ).toBeInTheDocument();

    const mergedOpenedLink = screen.getByRole("link", { name: "Opened PR #6" });
    expect(
      within(
        mergedOpenedLink.closest(
          "[data-testid='inspector-timeline-event']",
        ) as HTMLElement,
      ).getByText("3h ago"),
    ).toBeInTheDocument();

    const mergedLink = screen.getByRole("link", { name: "Merged PR #6" });
    expect(
      within(
        mergedLink.closest(
          "[data-testid='inspector-timeline-event']",
        ) as HTMLElement,
      ).getByText("30m ago"),
    ).toBeInTheDocument();
    const doneRow = screen
      .getByText("Done")
      .closest("[data-testid='inspector-timeline-event']") as HTMLElement;
    expect(within(doneRow).getByText("30m ago")).toBeInTheDocument();
  });

  it("orders Activity timeline rows by timestamp with the latest event on top", () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date("2026-06-15T12:00:00Z"));
    const summaries = [
      prSummary(42, "draft", {
        createdAt: "2026-06-15T08:00:00Z",
        stateChangedAt: "2026-06-15T08:00:00Z",
      }),
      prSummary(41, "open", {
        createdAt: "2026-06-15T11:30:00Z",
        stateChangedAt: "2026-06-15T11:30:00Z",
      }),
      prSummary(40, "merged", {
        createdAt: "2026-06-15T09:15:00Z",
        stateChangedAt: "2026-06-15T10:45:00Z",
      }),
    ];

    renderWithQuery(
      <SessionInspector
        session={session(
          [
            pr(42, "draft", {
              url: `https://api.github.com/repos/acme/repo/pulls/42`,
            }),
            pr(41, "open", {
              url: `https://api.github.com/repos/acme/repo/pulls/41`,
            }),
            pr(40, "merged", {
              url: `https://api.github.com/repos/acme/repo/pulls/40`,
            }),
          ],
          {
            status: "merged",
            createdAt: "2026-06-15T09:00:00Z",
            updatedAt: freshIso,
            activity: { state: "idle", lastActivityAt: "2026-06-15T10:00:00Z" },
          },
        )}
      />,
      undefined,
      (client) => seedPRSummaries(client, summaries),
    );

    const section = screen
      .getByText("Activity")
      .closest("[data-testid='inspector-section']") as HTMLElement;
    const rows = Array.from(
      section.querySelectorAll("[data-testid='inspector-timeline-event']"),
      (row) => row.textContent?.replace(/\s+/g, " ").trim(),
    );
    expect(rows).toEqual([
      "Opened PR #4130m ago",
      "Merged PR #401h ago",
      "Done1h ago",
      "Idle2h ago",
      "Opened PR #402h ago",
      "Created workspace3h ago",
      "Draft PR #424h ago",
    ]);

  });
});

describe("SessionInspector tabs", () => {
  it("exposes Reviews after Summary and keeps review content out of Summary", async () => {
    mockCommonGets([], "", [reviewState(1, "needs_review")]);
    renderWithQuery(<SessionInspector session={session([pr(1, "open")])} />);
    const tabs = screen.getAllByRole("tab").map((el) => el.textContent?.trim());
    expect(tabs).toEqual(["Summary", "Reviews", "Browser", "Files"]);
    expect(screen.queryByText("Review controls")).not.toBeInTheDocument();

    await userEvent.click(screen.getByRole("tab", { name: "Reviews" }));

    expect(await screen.findByText("Review controls")).toBeInTheDocument();
    expect(screen.queryByText("Pull request")).not.toBeInTheDocument();
  });

  it("keeps the Reviews tab available for draft PRs", async () => {
    mockCommonGets([], "", [reviewState(1, "needs_review")]);
    renderWithQuery(<SessionInspector session={session([pr(1, "draft")])} />);

    await userEvent.click(screen.getByRole("tab", { name: "Reviews" }));

    expect(await screen.findByText("Review controls")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Review latest commit" })).not.toBeDisabled();
  });

  it("hides the Reviews tab when every PR is merged or closed", async () => {
    mockCommonGets([], "", [reviewState(1, "up_to_date"), reviewState(2, "up_to_date")]);
    renderWithQuery(
      <SessionInspector
        session={session([pr(1, "merged"), pr(2, "closed")])}
        view="reviews"
      />,
    );

    expect(screen.queryByRole("tab", { name: "Reviews" })).not.toBeInTheDocument();
    expect(screen.getByRole("tab", { name: "Summary" })).toHaveAttribute(
      "aria-selected",
      "true",
    );
    expect(screen.queryByText("Review controls")).not.toBeInTheDocument();
    expect(screen.queryByText("View review details")).not.toBeInTheDocument();
  });

  it("collapses and expands a section from its heading", async () => {
    renderWithQuery(<SessionInspector session={session([])} />);
    const heading = screen.getByRole("button", { name: "Activity" });
    await userEvent.click(heading);
    expect(heading).toHaveAttribute("aria-expanded", "false");
    await userEvent.click(heading);
    expect(heading).toHaveAttribute("aria-expanded", "true");
  });

  it("does not render the overview card in the summary", () => {
    renderWithQuery(
      <SessionInspector
        session={{ ...session([], { outputType: "pr" }), issueId: "github:acme/project-one#42" }}
      />,
    );

    expect(screen.queryByText("Overview")).not.toBeInTheDocument();
    expect(screen.queryByText("Issue")).not.toBeInTheDocument();
    expect(
      screen.queryByText("github:acme/project-one#42"),
    ).not.toBeInTheDocument();
    expect(screen.queryByText("Branch")).not.toBeInTheDocument();
  });
});

describe("SessionInspector summary reviews", () => {
  // Review rows start collapsed. Open the Reviews tab and reveal every row,
  // since these tests are about what a review says.
  const openReviewsSection = async () => {
    await userEvent.click(screen.getByRole("tab", { name: "Reviews" }));
    // Rows arrive with the reviews query, so wait for them before expanding.
    const rows = await screen.findAllByTestId("review-pr-row").catch(() => []);
    for (const row of rows) {
      if (row.getAttribute("aria-expanded") === "false")
        await userEvent.click(row);
    }
  };

  it("triggers a review without switching to the reviewer", async () => {
    mockCommonGets([], "", [reviewState(3, "needs_review")]);
    const runningReview = {
      ...approvedReview,
      status: "running",
      verdict: "",
      body: "",
    };
    postMock.mockResolvedValue({
      response: { status: 201 },
      data: {
        reviewerHandleId: "reviewer-pane",
        reviews: [{ ...reviewState(3, "running"), latestRun: runningReview }],
      },
    });
    const onOpenReviewerTerminal = vi.fn();

    renderWithQuery(
      <SessionInspector
        onOpenReviewerTerminal={onOpenReviewerTerminal}
        session={session([pr(3, "open")])}
      />,
    );
    await openReviewsSection();

    await userEvent.click(
      await screen.findByRole("button", { name: "Review latest commit" }),
    );

    await waitFor(() =>
      expect(postMock).toHaveBeenCalledWith(
        "/api/v1/sessions/{sessionId}/reviews/trigger",
        {
          params: { path: { sessionId: "sess-1" } },
          body: {},
        },
      ),
    );
    expect(onOpenReviewerTerminal).not.toHaveBeenCalled();
  });

  it("does not switch to reviewer Chat when triggering a review from a Chat session", async () => {
    mockCommonGets([], "", [reviewState(3, "needs_review")]);
    postMock.mockResolvedValue({
      response: { status: 201 },
      data: {
        reviewerHandleId: "reviewer-pane",
        reviewerSurface: { mode: "chat", reviewId: "review-1", harness: "codex" },
        reviews: [{ ...reviewState(3, "running"), latestRun: { ...approvedReview, status: "running", verdict: "", body: "" } }],
      },
    });
    const onOpenReviewerTerminal = vi.fn();
    const onOpenReviewerChat = vi.fn();

    renderWithQuery(
      <SessionInspector
        onOpenReviewerTerminal={onOpenReviewerTerminal}
        onOpenReviewerChat={onOpenReviewerChat}
        session={session([pr(3, "open")], { mode: "chat" })}
      />,
    );
    await openReviewsSection();
    await userEvent.click(await screen.findByRole("button", { name: "Review latest commit" }));

    await waitFor(() => expect(postMock).toHaveBeenCalledWith("/api/v1/sessions/{sessionId}/reviews/trigger", expect.anything()));
    expect(onOpenReviewerChat).not.toHaveBeenCalled();
    expect(onOpenReviewerTerminal).not.toHaveBeenCalled();
  });

  it("retries only the stalled PR while automatic review is enabled", async () => {
    mockCommonGets([], "", [
      { ...reviewState(3, "needs_review", "abc123"), stalled: true,
        latestRun: { ...approvedReview, triggerSource: "auto", status: "failed", verdict: "" } },
      reviewState(4, "up_to_date"),
    ]);
    postMock.mockResolvedValue({ response: { status: 201 }, data: { reviews: [], runs: [] } });
    renderWithQuery(
      <SessionInspector session={session([pr(3, "open"), pr(4, "open")], { autoReviewEnabled: true })} />,
    );
    await openReviewsSection();
    await userEvent.click(await screen.findByRole("button", { name: "Re-run review #3" }));
    await waitFor(() => expect(postMock).toHaveBeenCalledWith(
      "/api/v1/sessions/{sessionId}/reviews/trigger",
      expect.objectContaining({ body: { prUrl: approvedReview.prUrl, rejectReviewedHead: true } }),
    ));
  });

  it.each(["approved", "changes_requested"])("confirms a stalled rerun after %s only for that PR", async (verdict) => {
    const stalled = { ...approvedReview, id: "failed-2", status: "failed", verdict: "" };
    const reviews = [
      { ...reviewState(3, "needs_review", "abc123"), stalled: true, latestRun: stalled },
      reviewState(4, "up_to_date"),
    ];
    const respond = commonGetsResponder();
    getMock.mockImplementation(async (path: string) => {
      if (path === "/api/v1/sessions/{sessionId}/reviews") {
        return { data: { reviewerHandleId: "", reviews, runs: [{ ...approvedReview, verdict }, stalled] } };
      }
      return respond(path);
    });
    postMock.mockResolvedValue({ response: { status: 201 }, data: { reviews: [], runs: [] } });
    renderWithQuery(<SessionInspector session={session([pr(3, "open"), pr(4, "open")], { autoReviewEnabled: true })} />);
    await openReviewsSection();
    await userEvent.click(await screen.findByRole("button", { name: "Re-run review #3" }));
    expect(postMock).not.toHaveBeenCalledWith("/api/v1/sessions/{sessionId}/reviews/trigger", expect.anything());
    await userEvent.click(await screen.findByRole("button", { name: "Re-review commit" }));
    await waitFor(() => expect(postMock).toHaveBeenCalledWith(
      "/api/v1/sessions/{sessionId}/reviews/trigger",
      expect.objectContaining({ body: { prUrl: stalled.prUrl, rerun: true, stalledRunId: stalled.id } }),
    ));
  });

  it("lets the daemon select the reviewer interface", async () => {
    mockCommonGets([], "", [reviewState(3, "needs_review")]);
    postMock.mockResolvedValue({ response: { status: 200 }, data: { reviews: [], runs: [], reviewerHandleId: "" } });
    renderWithQuery(<SessionInspector session={session([pr(3, "open")], { provider: "codex" })} />);
    await openReviewsSection();
    expect(screen.queryByRole("button", { name: "Chat" })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Terminal" })).not.toBeInTheDocument();
    await userEvent.click(await screen.findByRole("button", { name: "Review latest commit" }));
    await waitFor(() => expect(postCallsFor("/api/v1/sessions/{sessionId}/reviews/trigger")).toHaveLength(1));
    expect(postCallsFor("/api/v1/sessions/{sessionId}/reviews/trigger")[0][1].body).not.toHaveProperty("interfaceMode");
  });

  it("does not override the stored Terminal surface on an ordinary review trigger", async () => {
    const common = commonGetsResponder([], "terminal-pane", [reviewState(3, "needs_review")]);
    getMock.mockImplementation(async (path: string) => path === "/api/v1/sessions/{sessionId}/reviews"
      ? { data: { reviewerHandleId: "terminal-pane", reviewerSurface: { mode: "tui", reviewId: "review-1", harness: "codex", handleId: "terminal-pane" }, reviews: [reviewState(3, "needs_review")] } }
      : common(path));
    renderWithQuery(<SessionInspector session={session([pr(3, "open")])} />);
    await openReviewsSection();
    await userEvent.click(await screen.findByRole("button", { name: "Review latest commit" }));
    await waitFor(() => expect(postCallsFor("/api/v1/sessions/{sessionId}/reviews/trigger")[0]?.[1]).toEqual({
      params: { path: { sessionId: "sess-1" } }, body: {},
    }));
  });

  it("shows the worker-compatible default reviewer before a run exists", async () => {
    getMock.mockImplementation(async (path: string) => {
      if (path === "/api/v1/sessions/{sessionId}/reviews") {
        return { data: { reviewerHandleId: "", reviews: [] } };
      }
      if (path === "/api/v1/projects/{id}") {
        return {
          data: {
            status: "ok",
            project: {
              id: "ws-1",
              kind: "git",
              name: "my-app",
              path: "/repo",
              repo: "my-app",
              defaultBranch: "main",
              config: {},
            },
          },
        };
      }
      return { data: undefined };
    });

    renderWithQuery(
      <SessionInspector
        session={sessionWithProvider([pr(3, "open")], "codex")}
      />,
    );
    await openReviewsSection();

    expect(
      await screen.findByRole("button", { name: /Select reviewer agent/ }),
    ).toHaveTextContent("Codex");
    expect(screen.queryByText("reviewer")).not.toBeInTheDocument();
  });

  // The label is a display name, not the wire id: the trigger used to print the
  // raw harness id, which read as a second, selectable "claude-code" entry
  // alongside the catalog's properly-cased "Claude Code".
  it("labels the default reviewer with its display name, not the raw id", async () => {
    getMock.mockImplementation(async (path: string) => {
      if (path === "/api/v1/agents/readiness") {
        const agents = ["claude-code", "codex", "opencode-v2"].map((id) => agentReadiness(id));
        return { data: { agents } };
      }
      if (path === "/api/v1/sessions/{sessionId}/workspace/manifest") {
        return {
          data: { sessionId: "sess-1", files: [], truncated: false },
          error: undefined,
        };
      }
      if (path === "/api/v1/sessions/{sessionId}/reviews") {
        return { data: { reviewerHandleId: "", reviews: [] } };
      }
      if (path === "/api/v1/projects/{id}") {
        return {
          data: {
            status: "ok",
            project: {
              id: "ws-1",
              kind: "git",
              name: "my-app",
              path: "/repo",
              repo: "my-app",
              defaultBranch: "main",
              config: {},
            },
          },
        };
      }
      return { data: undefined };
    });

    renderWithQuery(
      <SessionInspector
        session={sessionWithProvider([pr(3, "open")], "claude-code")}
      />,
    );
    await openReviewsSection();

    const trigger = await screen.findByRole("button", {
      name: /Select reviewer agent/,
    });
    expect(trigger).toHaveTextContent("Claude Code");
    expect(trigger).not.toHaveTextContent("claude-code");
  });

  it("opens Harness from the reviewer menu for its unavailable selection", async () => {
    const responder = commonGetsResponder();
    getMock.mockImplementation(async (path: string) => {
      if (path === "/api/v1/agents/readiness") {
        return {
          data: {
            agents: [
              agentReadiness("claude-code", "Claude Code"),
              agentReadiness("codex", "Codex", { authentication: "unauthorized" }),
            ],
          },
        };
      }
      return responder(path);
    });

    renderWithQuery(<SessionInspector session={session([pr(3, "open")])} />);
    await openReviewsSection();
    await userEvent.click(await screen.findByRole("button", { name: /Select reviewer agent/ }));
    await userEvent.click(screen.getByRole("menuitem", { name: "Manage agents…" }));
    await waitFor(() => expect(useUiStore.getState().settingsModal).not.toBeNull());

    expect(useUiStore.getState().settingsModal).toEqual({
      scope: "global",
      section: "harness",
      focusAgentId: "codex",
    });
  });

  it("configures session auto-review and disables manual controls", async () => {
    getMock.mockImplementation(async (path: string) => {
      if (path === "/api/v1/agents/readiness") {
        const agents = ["claude-code", "codex", "opencode-v2"].map((id) => agentReadiness(id));
        return { data: { agents } };
      }
      if (path === "/api/v1/sessions/{sessionId}/reviews") {
        return {
          data: {
            reviewerHandleId: "",
            reviews: [reviewState(3, "needs_review")],
          },
        };
      }
      if (path === "/api/v1/projects/{id}") {
        return {
          data: {
            status: "ok",
            project: {
              id: "ws-1",
              kind: "git",
              name: "my-app",
              path: "/repo",
              repo: "my-app",
              defaultBranch: "main",
              config: { reviewers: [{ harness: "codex" }] },
            },
          },
        };
      }
      return { data: undefined };
    });

    renderWithQuery(
      <SessionInspector
        session={session([pr(3, "open")], { autoReviewEnabled: true })}
      />,
    );
    await openReviewsSection();

    expect(
      screen.getByRole("button", { name: "Review latest commit" }),
    ).toBeDisabled();
    expect(
      screen.getByRole("button", { name: "Select reviewer agent" }),
    ).toBeDisabled();
    const toggle = screen.getByRole("switch", { name: "Auto review" });
    expect(toggle).toBeChecked();
    await userEvent.click(toggle);
    await waitFor(() =>
      expect(putMock).toHaveBeenCalledWith(
        "/api/v1/sessions/{sessionId}/auto-review",
        {
          params: { path: { sessionId: "sess-1" } },
          body: { enabled: false },
        },
      ),
    );
    expect(
      screen.queryByRole("button", { name: "Re-run review" }),
    ).not.toBeInTheDocument();
  });

  it("enables auto-review for the current session", async () => {
    mockCommonGets([], "", [reviewState(3, "needs_review")]);
    renderWithQuery(<SessionInspector session={session([pr(3, "open")])} />);
    await openReviewsSection();

    const toggle = screen.getByRole("switch", { name: "Auto review" });
    expect(toggle).not.toBeChecked();
    await userEvent.click(toggle);
    await waitFor(() =>
      expect(putMock).toHaveBeenCalledWith(
        "/api/v1/sessions/{sessionId}/auto-review",
        {
          params: { path: { sessionId: "sess-1" } },
          body: { enabled: true },
        },
      ),
    );
  });

  it.each(["chat", "tui"])("archives a %s reviewer and refreshes its conversation without changing review history", async (mode) => {
    const reviews = [reviewState(3, "up_to_date")];
    const common = commonGetsResponder([], "", reviews);
    getMock.mockImplementation(async (path: string) => path === "/api/v1/sessions/{sessionId}/reviews"
      ? { data: { reviewerHandleId: mode === "tui" ? "terminal-pane" : "", reviewerSurface: { mode, reviewId: "review-1", harness: "codex" }, reviews } }
      : common(path));
    postMock.mockResolvedValue({ data: { reviewerHandleId: "", reviews } });
    const { queryClient } = renderWithQuery(<SessionInspector session={session([pr(3, "open")])} />);
    const invalidate = vi.spyOn(queryClient, "invalidateQueries");
    await openReviewsSection();
    const stop = await screen.findByRole("button", { name: "Archive reviewer" });
    expect(stop).toBeEnabled();
    expect(stop.textContent).toBe("");
    await userEvent.hover(stop);
    expect(await screen.findByRole("tooltip")).toHaveTextContent("Archive reviewer");
    await userEvent.unhover(stop);
    await userEvent.click(stop);
    await waitFor(() => expect(postMock).toHaveBeenCalledWith("/api/v1/sessions/{sessionId}/reviews/kill", { params: { path: { sessionId: "sess-1" } } }));
    await waitFor(() => expect(invalidate).toHaveBeenCalledWith({ queryKey: ["reviewer-conversation", "review-1"] }));
    expect(queryClient.getQueryData<{ reviews: unknown[] }>(["session-reviews", "sess-1"])?.reviews).toEqual(reviews);
    expect(putMock).not.toHaveBeenCalledWith("/api/v1/sessions/{sessionId}/auto-review", expect.anything());
  });

  it("shows a disabled Archive reviewer control before any reviewer exists", async () => {
    mockCommonGets([], "", []);
    renderWithQuery(<SessionInspector session={session([pr(3, "open")])} />);
    await openReviewsSection();
    expect(screen.getByRole("button", { name: "Archive reviewer" })).toBeDisabled();
  });

  it("removes the archived Chat surface while the reviews refresh is pending", async () => {
    const reviews = [reviewState(3, "up_to_date")];
    const reviewerSurface = { mode: "chat", reviewId: "review-1", harness: "codex" };
    const response = { data: { reviewerHandleId: "", reviewerSurface, reviews } };
    const common = commonGetsResponder([], "", reviews);
    let stopped = false;
    let finishRefresh!: (value: typeof response) => void;
    const refresh = new Promise<typeof response>((resolve) => { finishRefresh = resolve; });
    getMock.mockImplementation(async (path: string) => path === "/api/v1/sessions/{sessionId}/reviews"
      ? stopped ? refresh : response
      : common(path));
    postMock.mockImplementation(async () => { stopped = true; return { data: { reviewerHandleId: "", reviews } }; });
    const { queryClient } = renderWithQuery(<SessionInspector session={session([pr(3, "open")])} />);
    await openReviewsSection();
    await userEvent.click(await screen.findByRole("button", { name: "Archive reviewer" }));
    await waitFor(() => expect(queryClient.getQueryState(["session-reviews", "sess-1"])?.fetchStatus).toBe("fetching"));
    await waitFor(() => expect(queryClient.getQueryData<{ reviewerSurface: unknown }>(["session-reviews", "sess-1"])?.reviewerSurface).toBeUndefined());
    expect(stopped).toBe(true);
    finishRefresh(response);
  });

  it("shows reviewing status and cancel action while auto-review is running", async () => {
    const runningReview = {
      ...approvedReview,
      status: "running",
      verdict: "",
      body: "",
    };
    getMock.mockImplementation(async (path: string) => {
      if (path === "/api/v1/agents/readiness") {
        const agents = ["claude-code", "codex", "opencode-v2"].map((id) => agentReadiness(id));
        return { data: { agents } };
      }
      if (path === "/api/v1/sessions/{sessionId}/reviews") {
        return {
          data: {
            reviewerHandleId: "reviewer-pane",
            reviewerActivityState: "active",
            reviews: [
              { ...reviewState(3, "running"), latestRun: runningReview },
            ],
          },
        };
      }
      if (path === "/api/v1/projects/{id}") {
        return {
          data: {
            status: "ok",
            project: {
              id: "ws-1",
              kind: "git",
              name: "my-app",
              path: "/repo",
              repo: "my-app",
              defaultBranch: "main",
              config: { reviewers: [{ harness: "codex" }] },
            },
          },
        };
      }
      return { data: undefined };
    });

    renderWithQuery(
      <SessionInspector
        session={session([pr(3, "open")], { autoReviewEnabled: true })}
      />,
    );
    await openReviewsSection();

    expect(
      screen.getByRole("button", { name: "Stop review" }),
    ).toBeInTheDocument();
    expect(
      screen.getByRole("button", { name: "Archive reviewer" }),
    ).toBeEnabled();
    expect(
      screen.queryByRole("button", { name: "Re-run review" }),
    ).not.toBeInTheDocument();
    expect(
      screen.queryByRole("button", { name: "Run review" }),
    ).not.toBeInTheDocument();
  });

  it("hides review summary sections when no review data exists", async () => {
    mockCommonGets([], "", []);

    renderWithQuery(<SessionInspector session={session([pr(3, "open")])} />);
    await openReviewsSection();

    expect(
      await screen.findByRole("button", { name: "Run review" }),
    ).toBeInTheDocument();
    expect(screen.queryByText("AO code reviews")).not.toBeInTheDocument();
    expect(
      screen.queryByText("Reviews on the pull request"),
    ).not.toBeInTheDocument();
  });

  it("hides AO code reviews until a review run has been triggered", async () => {
    mockCommonGets([], "", [reviewState(3, "needs_review", "abc123")]);

    renderWithQuery(<SessionInspector session={session([pr(3, "open")])} />);
    await openReviewsSection();

    expect(
      await screen.findByRole("button", { name: "Review latest commit" }),
    ).toBeInTheDocument();
    expect(screen.queryByText("AO code reviews")).not.toBeInTheDocument();
    expect(screen.queryByText("Reviewable change 3")).not.toBeInTheDocument();
  });

  it("shows AO code reviews for verdict-only review states", async () => {
    mockCommonGets([], "reviewer-pane", [
      reviewState(3, "changes_requested", "abc123"),
    ]);

    renderWithQuery(<SessionInspector session={session([pr(3, "open")])} />);
    await openReviewsSection();

    expect(await screen.findByText("Reviewable change 3")).toBeInTheDocument();
    expect(screen.getByText("Changes requested")).toBeInTheDocument();
  });

  it("hides agent review PR rows while a triggered review is still running without a verdict", async () => {
    const running = {
      ...reviewState(3, "running", "sha-1"),
      latestRun: {
        ...approvedReview,
        id: "run-live",
        harness: "codex",
        status: "running",
        verdict: "",
      },
    };
    mockCommonGets([], "reviewer-pane", [running], "active");

    renderWithQuery(<SessionInspector session={session([pr(3, "open")])} />);
    await openReviewsSection();
    await screen.findByText("Review in progress · Codex");

    expect(screen.queryByText("Reviewable change 3")).not.toBeInTheDocument();
    expect(screen.queryByText("Review summary")).not.toBeInTheDocument();
  });

  it("shows eligible and up-to-date open PR review rows", async () => {
    mockCommonGets([approvedReview], "reviewer-pane", [
      reviewState(3, "needs_review", "abc123"),
      reviewState(4, "up_to_date", "def456"),
      reviewState(5, "ineligible", "ghi789"),
    ]);

    renderWithQuery(
      <SessionInspector
        session={session([pr(3, "open"), pr(4, "open"), pr(5, "draft")])}
      />,
    );
    await openReviewsSection();

    expect(
      screen.getByRole("button", { name: /Select reviewer agent/ }),
    ).toHaveTextContent("Codex");
    expect(screen.queryByText("Reviewable change 3")).not.toBeInTheDocument();
    expect(await screen.findByText("Reviewable change 4")).toBeInTheDocument();
    expect(
      within(
        screen
          .getByText("Reviewable change 4")
          .closest("[data-testid='review-pr-row']") as HTMLElement,
      ).getAllByText("Approved"),
    ).not.toHaveLength(0);
    expect(screen.queryByText("Reviewable change 5")).not.toBeInTheDocument();
    expect(screen.getAllByText("Approved")).not.toHaveLength(0);
    expect(
      screen.getByRole("button", { name: "Review latest commit" }),
    ).toBeInTheDocument();
    expect(
      screen.queryByRole("button", { name: "Open terminal" }),
    ).not.toBeInTheDocument();
    expect(
      screen.queryByRole("button", { name: "Run" }),
    ).not.toBeInTheDocument();
    expect(
      screen.queryByRole("button", { name: "Re-run" }),
    ).not.toBeInTheDocument();
  });

  // A review body is a multi-paragraph write-up. Rendered whole it buries the
  // verdict and every earlier pass below it, which is the opposite of reading
  // the history in one place.
  it("clamps a long review summary and expands it in place", async () => {
    const longBody = Array.from(
      { length: 12 },
      (_, i) => `Finding ${i + 1}: something worth reading.`,
    ).join("\n");
    mockCommonGets([], "reviewer-pane", [
      {
        ...reviewState(3, "up_to_date", "abc123"),
        latestRun: { ...approvedReview, body: longBody },
      },
    ]);

    renderWithQuery(<SessionInspector session={session([pr(3, "open")])} />);
    await openReviewsSection();

    const summary = await screen.findByTestId("review-run-summary");
    expect(summary).toHaveClass("line-clamp-4");
    setRenderedOverflow(summary, true);

    await userEvent.click(await screen.findByRole("button", { name: "Show more" }));
    expect(screen.getByTestId("review-run-summary")).not.toHaveClass(
      "line-clamp-4",
    );

    await userEvent.click(screen.getByRole("button", { name: "Show less" }));
    expect(screen.getByTestId("review-run-summary")).toHaveClass(
      "line-clamp-4",
    );
  });

  // Reviews an agent asked for must be distinguishable from a person's click.
  it("labels an agent-requested review run", async () => {
    mockCommonGets([], "reviewer-pane", [
      {
        ...reviewState(3, "up_to_date", "abc123"),
        latestRun: { ...approvedReview, triggerSource: "agent" },
      },
    ]);

    renderWithQuery(<SessionInspector session={session([pr(3, "open")])} />);
    await openReviewsSection();

    expect(await screen.findByText(/Requested by agent/)).toBeInTheDocument();
  });

  // Several reviewers can run on one worker at once; each must be reachable.
  it("offers to open each of several live reviewers", async () => {
    const base = commonGetsResponder([], "claude-pane", [
      { ...reviewState(3, "running"), latestRun: { ...approvedReview, status: "running", verdict: "", body: "" } },
    ]);
    getMock.mockImplementation(async (path: string) => {
      if (path === "/api/v1/sessions/{sessionId}/reviews") {
        return {
          data: {
            reviewerHandleId: "claude-pane",
            reviews: [{ ...reviewState(3, "running"), latestRun: { ...approvedReview, status: "running", verdict: "", body: "" } }],
            activeReviewers: [
              { mode: "tui", reviewId: "review-claude", harness: "claude-code", handleId: "claude-pane" },
              { mode: "tui", reviewId: "review-codex", harness: "codex", handleId: "codex-pane" },
            ],
          },
        };
      }
      return base(path);
    });
    const onOpenReviewerTerminal = vi.fn();

    renderWithQuery(
      <SessionInspector onOpenReviewerTerminal={onOpenReviewerTerminal} session={session([pr(3, "open")])} />,
    );
    await openReviewsSection();

    const openButtons = await screen.findAllByRole("button", { name: "Open" });
    expect(openButtons).toHaveLength(2);
    await userEvent.click(openButtons[1]!);
    expect(onOpenReviewerTerminal).toHaveBeenCalledWith({ handleId: "codex-pane", harness: "codex" });
  });

  it("does not list reviewers when only one is live", async () => {
    const base = commonGetsResponder([], "claude-pane", [reviewState(3, "up_to_date", "abc123")]);
    getMock.mockImplementation(async (path: string) => {
      if (path === "/api/v1/sessions/{sessionId}/reviews") {
        return {
          data: {
            reviewerHandleId: "claude-pane",
            reviews: [reviewState(3, "up_to_date", "abc123")],
            reviewerSurface: { mode: "tui", reviewId: "review-claude", harness: "claude-code", handleId: "claude-pane" },
            activeReviewers: [{ mode: "tui", reviewId: "review-claude", harness: "claude-code", handleId: "claude-pane" }],
          },
        };
      }
      return base(path);
    });

    renderWithQuery(<SessionInspector session={session([pr(3, "open")])} />);
    await openReviewsSection();

    await screen.findByTestId("review-run-summary");
    expect(screen.queryByRole("button", { name: "Open" })).not.toBeInTheDocument();
  });

  // An agent can ask a reviewer other than the selected one. The selected
  // reviewer stays selected; the working one must still be reachable.
  it("offers to open a working reviewer that is not the selected one", async () => {
    const base = commonGetsResponder([], "", [
      { ...reviewState(3, "running"), latestRun: { ...approvedReview, status: "running", verdict: "", body: "" } },
    ]);
    getMock.mockImplementation(async (path: string) => {
      if (path === "/api/v1/sessions/{sessionId}/reviews") {
        return {
          data: {
            reviewerHandleId: "",
            reviews: [{ ...reviewState(3, "running"), latestRun: { ...approvedReview, status: "running", verdict: "", body: "" } }],
            reviewerSurface: { mode: "tui", reviewId: "review-claude", harness: "claude-code" },
            activeReviewers: [{ mode: "tui", reviewId: "review-codex", harness: "codex", handleId: "codex-pane" }],
          },
        };
      }
      return base(path);
    });
    const onOpenReviewerTerminal = vi.fn();

    renderWithQuery(
      <SessionInspector onOpenReviewerTerminal={onOpenReviewerTerminal} session={session([pr(3, "open")])} />,
    );
    await openReviewsSection();

    await userEvent.click(await screen.findByRole("button", { name: "Open" }));
    expect(onOpenReviewerTerminal).toHaveBeenCalledWith({ handleId: "codex-pane", harness: "codex" });
  });

  // Nothing to hide, so offering to expand would be noise.
  it("does not offer to expand a short review summary", async () => {
    mockCommonGets([], "reviewer-pane", [
      {
        ...reviewState(3, "up_to_date", "abc123"),
        latestRun: { ...approvedReview, body: "Looks good." },
      },
    ]);

    renderWithQuery(<SessionInspector session={session([pr(3, "open")])} />);
    await openReviewsSection();

    const summary = await screen.findByTestId("review-run-summary");
    setRenderedOverflow(summary, false);
    expect(summary).toHaveClass("line-clamp-4");
    expect(
      screen.queryByRole("button", { name: "Show more" }),
    ).not.toBeInTheDocument();
  });

  it("renders AO review summaries as Markdown", async () => {
    mockCommonGets([], "reviewer-pane", [
      {
        ...reviewState(3, "up_to_date", "abc123"),
        latestRun: {
          ...approvedReview,
          body: "Fix **auth validation**.\n\n- Add tests",
        },
      },
    ]);

    renderWithQuery(<SessionInspector session={session([pr(3, "open")])} />);
    await openReviewsSection();

    const summary = await screen.findByTestId("review-run-summary");
    expect(within(summary).getByText("auth validation").tagName).toBe("STRONG");
    expect(within(summary).getByText("Add tests").tagName).toBe("LI");
    expect(summary).not.toHaveTextContent("**auth validation**");
  });

  it("does not show a View on PR CTA for review summaries", async () => {
    mockCommonGets([], "reviewer-pane", [
      {
        ...reviewState(3, "up_to_date", "abc123"),
        latestRun: { ...approvedReview, githubReviewId: "98765" },
      },
    ]);

    renderWithQuery(<SessionInspector session={session([pr(3, "open")])} />);
    await openReviewsSection();

    expect(await screen.findByTestId("review-run-summary")).toBeInTheDocument();
    expect(screen.queryByRole("link", { name: /View on PR/ })).not.toBeInTheDocument();
  });

  it("opens an AO review in Browser and sends its summary to the worker", async () => {
    const reviewUrl = "https://github.com/acme/repo/pull/3#pullrequestreview-98765";
    const onWorkerMessageSent = vi.fn();
    mockCommonGets([], "reviewer-pane", [
      {
        ...reviewState(3, "up_to_date", "abc123"),
        latestRun: {
          ...approvedReview,
          body: "Please tighten validation and add a regression test.",
          githubReviewId: "98765",
          prUrl: "https://github.com/acme/repo/pull/3",
        },
      },
    ]);

    renderWithQuery(
      <SessionInspector
        onWorkerMessageSent={onWorkerMessageSent}
        session={session([pr(3, "open")])}
      />,
    );
    await openReviewsSection();

    await userEvent.click(await screen.findByRole("button", { name: "Review actions" }));
    await userEvent.click(screen.getByRole("button", { name: "Open in AO Browser" }));

    await waitFor(() =>
      expect(postMock).toHaveBeenCalledWith("/api/v1/sessions/{sessionId}/preview", {
        params: { path: { sessionId: "sess-1" } },
        body: { url: reviewUrl },
      }),
    );
    expect(useUiStore.getState().inspectorSessions["sess-1"]?.view).toBe("browser");
    expect(useUiStore.getState().inspectorSessions["sess-1"]?.isOpen).toBe(true);

    await userEvent.click(screen.getByRole("button", { name: "Send to worker agent" }));
    await waitFor(() =>
      expect(postMock).toHaveBeenCalledWith("/api/v1/sessions/{sessionId}/send", {
        params: { path: { sessionId: "sess-1" } },
        body: {
          userAuthored: true,
          message: expect.stringContaining("Review summary:\nPlease tighten validation and add a regression test."),
        },
      }),
    );
    expect(postMock).toHaveBeenCalledWith("/api/v1/sessions/{sessionId}/send", {
      params: { path: { sessionId: "sess-1" } },
      body: { message: expect.stringContaining(`Review URL: ${reviewUrl}`), userAuthored: true },
    });
    expect(onWorkerMessageSent).toHaveBeenCalledOnce();
  });

  it("shows inline comments on their exact AO review pass without duplicating them externally", async () => {
    const onOpenReviewFile = vi.fn();
    const currentRun = {
      ...approvedReview,
      body: "Current AO review.",
      githubReviewId: "111",
      prUrl: "https://example.com/pr/3",
    };
    const previousRun = {
      ...approvedReview,
      id: "run-previous",
      body: "Earlier AO review.",
      githubReviewId: "222",
      prUrl: "https://example.com/pr/3",
      createdAt: "2026-06-15T10:06:00Z",
    };
    mockCommonGets([], "reviewer-pane", [{
      ...reviewState(3, "up_to_date", "abc123"),
      latestRun: currentRun,
      previousRun,
    }]);
    const previousGet = getMock.getMockImplementation()!;
    getMock.mockImplementation(async (path: string, opts?: unknown) => {
      if (path === "/api/v1/sessions/{sessionId}/pr") {
        return {
          data: {
            prs: [prSummary(3, "open", {
              author: "codebanditssss",
              review: {
                decision: "changes_requested",
                hasUnresolvedHumanComments: true,
                reviews: [],
                unresolvedBy: [{
                  reviewerId: "codebanditssss",
                  count: 2,
                  links: [
                    { reviewId: "111", body: "Current-pass comment.", file: "src/current.ts", line: 11, url: "https://example.com/current", autoInjectReview: false },
                    { reviewId: "222", body: "Earlier-pass comment.", file: "src/earlier.ts", line: 22, url: "https://example.com/earlier", autoInjectReview: true },
                  ],
                }, {
                  reviewerId: "maya",
                  count: 1,
                  links: [
                    { body: "Legacy external comment.", file: "src/legacy.ts", line: 33, url: "https://example.com/legacy", autoInjectReview: true },
                  ],
                }],
                resolvedBy: [{
                  reviewerId: "codebanditssss",
                  count: 1,
                  links: [{ reviewId: "111", body: "Resolved current-pass comment.", file: "src/current.ts", line: 9, url: "https://example.com/resolved", autoInjectReview: true }],
                }],
              },
            })],
          },
        };
      }
      return previousGet(path, opts);
    });

    renderWithQuery(
      <SessionInspector
        onOpenReviewFile={onOpenReviewFile}
        session={session([pr(3, "open")])}
      />,
    );
    await openReviewsSection();

    expect(await screen.findByText("Current-pass comment.")).toBeInTheDocument();
    expect(screen.queryByText("Earlier-pass comment.")).not.toBeInTheDocument();
    expect(screen.getByText("Resolved comments · 1")).toBeInTheDocument();

    await userEvent.click(screen.getAllByRole("button", { name: "Comment actions" })[0]!);
    await userEvent.click(screen.getByRole("button", { name: "Send to worker agent" }));
    expect(postMock).toHaveBeenCalledWith("/api/v1/sessions/{sessionId}/send", expect.objectContaining({
      params: { path: { sessionId: "sess-1" } },
      body: { message: expect.stringContaining("Current-pass comment."), userAuthored: true },
    }));
    await userEvent.click(screen.getAllByRole("button", { name: "Comment actions" })[0]!);
    await userEvent.click(screen.getByRole("button", { name: "View in file" }));
    expect(onOpenReviewFile).toHaveBeenCalledWith({ path: "src/current.ts", line: 11 });
    await userEvent.click(screen.getByRole("button", { name: "Resolve comment" }));
    await waitFor(() => expect(postMock).toHaveBeenCalledWith(
      "/api/v1/sessions/{sessionId}/reviews/comments/resolve",
      expect.objectContaining({ params: { path: { sessionId: "sess-1" } } }),
    ));

    await userEvent.click(screen.getByRole("button", { name: /Load more.*1 earlier/i }));
    expect(screen.getByText("Earlier-pass comment.")).toBeInTheDocument();
    expect(screen.getAllByText("Current-pass comment.")).toHaveLength(1);

    await userEvent.click(screen.getByRole("button", { name: /maya.*Commented/i }));
    expect(screen.getByText("Legacy external comment.")).toBeInTheDocument();
    expect(screen.getAllByText("Current-pass comment.")).toHaveLength(1);
    expect(screen.getAllByText("Earlier-pass comment.")).toHaveLength(1);
  });

  it("passes an inline review location to the Files diff viewer", async () => {
    const onOpenReviewFile = vi.fn();
    const previous = getMock.getMockImplementation()!;
    getMock.mockImplementation(async (path: string, opts?: unknown) => {
      if (path === "/api/v1/sessions/{sessionId}/pr") {
        return {
          data: {
            prs: [
              prSummary(3, "open", {
                review: {
                  decision: "changes_requested",
                  hasUnresolvedHumanComments: true,
                  reviews: [],
                  unresolvedBy: [{
                    reviewerId: "maya",
                    count: 1,
                    links: [{
                      body: "Guard this optional value.",
                      file: "src/panel.tsx",
                      line: 42,
                      url: "https://example.com/comment-42",
                      autoInjectReview: false,
                    }],
                  }],
                },
              }),
            ],
          },
        };
      }
      return previous(path, opts);
    });

    renderWithQuery(
      <SessionInspector
        onOpenReviewFile={onOpenReviewFile}
        session={session([pr(3, "open")])}
      />,
    );
    await openReviewsSection();
    await userEvent.click(await screen.findByRole("button", { name: /maya.*Commented/i }));
    await userEvent.click(screen.getByRole("button", { name: "Comment actions" }));
    await userEvent.click(screen.getByRole("button", { name: "View in file" }));

    expect(onOpenReviewFile).toHaveBeenCalledWith({ path: "src/panel.tsx", line: 42 });
  });

  it.each([
    [
      "needs_review",
      "changes_requested",
      "Review needed",
      "Review latest commit",
    ],
    ["cancelled", "approved", "Review needed", "Review latest commit"],
    ["running", "approved", "Reviewing...", "Stop review"],
  ] as const)(
    "keeps the current AO review state clear while the current head is %s",
    async (status, previousVerdict, runLabel, actionLabel) => {
      const current = {
        ...reviewState(
          3,
          status === "cancelled" ? "needs_review" : status,
          "sha-current",
        ),
        previousRun: {
          ...approvedReview,
          id: "run-previous",
          status: "delivered",
          verdict: previousVerdict,
          body: "Previous review summary with actionable detail.",
          githubReviewId: "98765",
          targetSha: "sha-previous",
        },
      };
      if (status === "running" || status === "cancelled") {
        current.latestRun = {
          ...approvedReview,
          id: "run-current",
          status,
          verdict: "",
          targetSha: "sha-current",
        };
      }
      mockCommonGets([], "reviewer-pane", [current]);

      renderWithQuery(<SessionInspector session={session([pr(3, "open")])} />);
      await openReviewsSection();

      expect(await screen.findAllByText(runLabel)).not.toHaveLength(0);
      expect(
        screen.getByText("Previous review summary with actionable detail."),
      ).toBeInTheDocument();
      expect(screen.queryByText(/Previous:/)).not.toBeInTheDocument();
      if (status === "needs_review" || status === "cancelled") {
        expect(
          screen.getByText(
            status === "cancelled" ? "Approved" : "Changes requested",
          ),
        ).toBeInTheDocument();
        expect(screen.getByText("Earlier commit")).toBeInTheDocument();
        expect(
          screen.getByText("#3 · Latest commit has not been reviewed"),
        ).toBeInTheDocument();
      } else {
        expect(screen.queryByText("Changes requested")).not.toBeInTheDocument();
        expect(screen.queryByText("Earlier commit")).not.toBeInTheDocument();
      }
      expect(screen.queryByRole("link", { name: "View on PR" })).not.toBeInTheDocument();
      // A run in flight gets its own live strip naming the harness, not just a
      // word on the button.
      if (status === "running") {
        expect(
          screen.getByText("Review in progress · Codex"),
        ).toBeInTheDocument();
      } else {
        expect(
          screen.queryByText(/is reviewing this change/),
        ).not.toBeInTheDocument();
      }
      expect(
        screen.getByRole("button", { name: actionLabel }),
      ).toBeInTheDocument();
    },
  );

  it("shows PRs with unresolved comments but no decisive review", async () => {
    mockCommonGets([], "reviewer-pane", [
      reviewState(3, "up_to_date", "sha-1"),
    ]);
    const previous = getMock.getMockImplementation()!;
    getMock.mockImplementation(async (path: string, opts?: unknown) => {
      if (path === "/api/v1/sessions/{sessionId}/pr") {
        return {
          data: {
            prs: [
              {
                number: 3,
                title: "Reviewable change 3",
                url: "https://example.com/pr/3",
                htmlUrl: "https://example.com/pr/3",
                state: "open",
                author: "ada",
                ci: {
                  state: "passing",
                  failingChecks: [],
                  prUrl: "https://example.com/pr/3",
                },
                mergeability: {
                  state: "mergeable",
                  reasons: [],
                  prUrl: "https://example.com/pr/3",
                  conflictFiles: [],
                },
                review: {
                  decision: "changes_requested",
                  hasUnresolvedHumanComments: true,
                  reviews: [],
                  unresolvedBy: [
                    {
                      reviewerId: "maya",
                      count: 2,
                      links: [
                        { file: "a.ts", line: 3, autoInjectReview: true },
                        { file: "a.ts", line: 9, autoInjectReview: true },
                      ],
                    },
                  ],
                },
              },
            ],
          },
        };
      }
      return previous(path, opts);
    });
    renderWithQuery(<SessionInspector session={session([pr(3, "open")])} />);
    await openReviewsSection();

    expect(
      await screen.findByRole("button", { name: "Re-run review" }),
    ).toBeInTheDocument();
    expect(
      (await screen.findAllByText("Reviewable change 3")).length,
    ).toBeGreaterThan(0);
    expect(screen.getAllByText(/2 unresolved comments/).length).toBeGreaterThanOrEqual(
      1,
    );
    expect(
      screen.queryByTestId("github-inline-comments"),
    ).not.toBeInTheDocument();
    await userEvent.click(
      screen.getByRole("button", { name: /maya.*Commented/i }),
    );
    const comments = screen.getByTestId("github-inline-comments");
    expect(comments).toHaveTextContent("Open comments · 2");
    expect(comments).not.toHaveTextContent("maya");
    expect(
      within(comments).getAllByRole("status", { name: "Sent to worker agent" }),
    ).toHaveLength(2);
    expect(comments).toHaveTextContent("a.ts:3");
    expect(comments).toHaveTextContent("a.ts:9");
    // AO's runs and the PR's own reviews share one section keyed by PR, so the
    // unresolved count rides the same row as the AO verdict.
    expect(screen.getByText("Review summary")).toBeInTheDocument();
    expect(
      screen.queryByText("Reviews on the pull request"),
    ).not.toBeInTheDocument();
    expect(screen.queryByText("AO code reviews")).not.toBeInTheDocument();
    expect(
      screen.queryByText("No unresolved threads."),
    ).not.toBeInTheDocument();
  });

  it("renders PR review summaries as Markdown", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    vi.setSystemTime(new Date("2026-06-19T11:00:00Z"));
    mockCommonGets([], "reviewer-pane", [
      reviewState(3, "up_to_date", "sha-1"),
    ]);
    const previous = getMock.getMockImplementation()!;
    getMock.mockImplementation(async (path: string, opts?: unknown) => {
      if (path === "/api/v1/sessions/{sessionId}/pr") {
        return {
          data: {
            prs: [
              {
                number: 3,
                title: "Reviewable change 3",
                url: "https://example.com/pr/3",
                htmlUrl: "https://example.com/pr/3",
                state: "open",
                author: "ada",
                ci: {
                  state: "passing",
                  failingChecks: [],
                  prUrl: "https://example.com/pr/3",
                },
                mergeability: {
                  state: "mergeable",
                  reasons: [],
                  prUrl: "https://example.com/pr/3",
                  conflictFiles: [],
                },
                review: {
                  decision: "approved",
                  hasUnresolvedHumanComments: false,
                  reviews: [
                    {
                      reviewerId: "maya",
                      verdict: "approved",
                      submittedAt: "2026-06-16T11:00:00Z",
                      body: "Looks **ready**.\n\n1. Ship it",
                      reviewUrl:
                        "https://example.com/pr/3#pullrequestreview-456",
                      autoInjectReview: true,
                    },
                    {
                      reviewerId: "ada",
                      verdict: "changes_requested",
                      submittedAt: "2026-06-16T12:00:00Z",
                      body: "Self review should stay hidden.",
                      reviewUrl:
                        "https://example.com/pr/3#pullrequestreview-789",
                      autoInjectReview: true,
                    },
                  ],
                  unresolvedBy: [
                    {
                      reviewerId: "ada",
                      count: 1,
                      links: [
                        {
                          body: "Self comment should stay hidden.",
                          file: "self.ts",
                          line: 1,
                          autoInjectReview: true,
                        },
                      ],
                    },
                  ],
                },
              },
            ],
          },
        };
      }
      return previous(path, opts);
    });

    renderWithQuery(<SessionInspector session={session([pr(3, "open")])} />);
    await openReviewsSection();

    const summary = await screen.findByTestId("github-review-summary");
    const externalReview = summary.closest("article") as HTMLElement;
    expect(screen.queryByRole("button", { name: /ada/i })).not.toBeInTheDocument();
    expect(screen.queryByText("Self review should stay hidden.")).not.toBeInTheDocument();
    expect(screen.queryByText("Self comment should stay hidden.")).not.toBeInTheDocument();
    expect(summary).toHaveClass("select-text");
    expect(within(summary).getByText("ready").tagName).toBe("STRONG");
    expect(within(summary).getByText("Ship it").tagName).toBe("LI");
    expect(summary).not.toHaveTextContent("**ready**");
    expect(
      within(externalReview).getByText("Reviewed 3d ago"),
    ).toBeInTheDocument();
    expect(
      within(externalReview).queryByRole("link", { name: "View on PR" }),
    ).not.toBeInTheDocument();
    expect(
      within(externalReview).queryByRole("button", { name: "Request to re-review PR" }),
    ).not.toBeInTheDocument();
    expect(screen.getByText("External reviews")).toBeInTheDocument();
  });

  it("requests PR re-review from the external review actions menu", async () => {
    const previous = getMock.getMockImplementation()!;
    getMock.mockImplementation(async (path: string, opts?: unknown) => {
      if (path === "/api/v1/sessions/{sessionId}/pr") {
        return {
          data: {
            prs: [
              prSummary(3, "open", {
                review: {
                  decision: "changes_requested",
                  hasUnresolvedHumanComments: false,
                  reviews: [
                    {
                      reviewerId: "maya",
                      verdict: "changes_requested",
                      submittedAt: "2026-06-16T11:00:00Z",
                      reviewUrl:
                        "https://example.com/pr/3#pullrequestreview-456",
                      body: "Please request another look after the fixes.",
                      autoInjectReview: false,
                    },
                  ],
                  unresolvedBy: [],
                },
              }),
            ],
          },
        };
      }
      return previous(path, opts);
    });

    renderWithQuery(<SessionInspector session={session([pr(3, "open")])} />);
    await openReviewsSection();
    expect(screen.getByText("Please request another look after the fixes.")).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Review actions" }));
    await userEvent.click(screen.getByRole("button", { name: "Request to re-review PR" }));
    await waitFor(() => expect(postMock).toHaveBeenCalledWith(
      "/api/v1/sessions/{sessionId}/reviews/rerequest",
      {
        params: { path: { sessionId: "sess-1" } },
        body: {
          pullRequestUrl: "https://api.github.com/repos/acme/repo/pulls/3",
          reviewerId: "maya",
        },
      },
    ));
    expect(
      screen.getByRole("button", { name: "Asked for re-review" }),
    ).toBeDisabled();
  });

  it("marks SCM reviews and individual comments using their stored injection decision", async () => {
    const previous = getMock.getMockImplementation()!;
    getMock.mockImplementation(async (path: string, opts?: unknown) => {
      if (path === "/api/v1/sessions/{sessionId}/pr") {
        return {
          data: {
            prs: [
              prSummary(3, "open", {
                review: {
                  decision: "changes_requested",
                  hasUnresolvedHumanComments: true,
                  reviews: [
                    {
                      reviewerId: "maya",
                      verdict: "changes_requested",
                      submittedAt: "2026-06-16T11:00:00Z",
                      autoInjectReview: true,
                    },
                  ],
                  unresolvedBy: [
                    {
                      reviewerId: "maya",
                      count: 2,
                      links: [
                        { file: "a.ts", line: 3, autoInjectReview: true },
                        {
                          file: "a.ts",
                          line: 9,
                          url: "https://example.com/comment-9",
                          autoInjectReview: false,
                        },
                      ],
                    },
                  ],
                },
              }),
            ],
          },
        };
      }
      return previous(path, opts);
    });

    renderWithQuery(<SessionInspector session={session([pr(3, "open")])} />);
    await openReviewsSection();

    expect(screen.queryByText("Not injected")).not.toBeInTheDocument();
    expect(screen.getByText("External reviews")).toBeInTheDocument();
    expect(
      screen.queryByRole("button", { name: "Send to worker agent" }),
    ).not.toBeInTheDocument();
    await userEvent.click(
      screen.getByRole("button", { name: /maya.*Changes requested/i }),
    );
    await userEvent.click(
      screen.getAllByRole("button", { name: "Comment actions" })[1]!,
    );
    const sendButton = screen.getByRole("button", {
      name: "Send to worker agent",
    });
    expect(sendButton).toBeEnabled();
    await userEvent.click(sendButton);
    await waitFor(() =>
      expect(postMock).toHaveBeenCalledWith(
        "/api/v1/sessions/{sessionId}/send",
        {
          params: { path: { sessionId: "sess-1" } },
          body: {
            userAuthored: true,
            message: expect.stringContaining("Location: a.ts:9"),
          },
        },
      ),
    );
    expect(postMock).toHaveBeenCalledWith("/api/v1/sessions/{sessionId}/send", {
      params: { path: { sessionId: "sess-1" } },
      body: {
        userAuthored: true,
        message: expect.stringContaining(
          "commit the fix, and push the branch to GitHub",
        ),
      },
    });
    expect(postMock).toHaveBeenCalledWith("/api/v1/sessions/{sessionId}/send", {
      params: { path: { sessionId: "sess-1" } },
      body: {
        userAuthored: true,
        message: expect.stringContaining("Reviewer: @maya"),
      },
    });
    expect(
      screen.queryByRole("button", { name: "Resolve comment" }),
    ).not.toBeInTheDocument();
    expect(
      screen.getAllByRole("status", { name: "Sent to worker agent" }),
    ).toHaveLength(2);
  });

  it("marks an AO review using its stored injection decision", async () => {
    mockCommonGets([], "reviewer-pane", [
      {
        ...reviewState(3, "up_to_date", "abc123"),
        latestRun: { ...approvedReview, autoInjectReview: false },
      },
    ]);

    renderWithQuery(<SessionInspector session={session([pr(3, "open")])} />);
    await openReviewsSection();

    expect(screen.queryByText("Not injected")).not.toBeInTheDocument();
    expect(screen.getByText("Agent reviews")).toBeInTheDocument();
  });

  it("persists the automatic review injection toggle", async () => {
    renderWithQuery(<SessionInspector session={session([pr(3, "open")])} />);

    const toggle = screen.getByRole("switch", {
      name: "Automatically fix review comments",
    });
    expect(toggle).toBeChecked();
    await userEvent.click(toggle);

    await waitFor(() =>
      expect(patchMock).toHaveBeenCalledWith(
        "/api/v1/sessions/{sessionId}/auto-inject-review",
        {
          params: { path: { sessionId: "sess-1" } },
          body: { autoInjectReview: false },
        },
      ),
    );
  });

  it("persists the chosen reviewer for the session and uses it for the run", async () => {
    mockCommonGets([], "reviewer-pane", [
      reviewState(3, "needs_review", "sha-1"),
    ]);
    postMock.mockResolvedValue({
      data: { reviewerHandleId: "", reviews: [] },
      response: { status: 201 },
    });

    renderWithQuery(<SessionInspector session={session([pr(3, "open")])} />);
    await openReviewsSection();

    await userEvent.click(
      await screen.findByRole("button", { name: /Select reviewer agent/ }),
    );
    await userEvent.click(
      await screen.findByRole("menuitem", { name: /opencode/ }),
    );
    await waitFor(() =>
      expect(postMock).toHaveBeenCalledWith(
        "/api/v1/sessions/{sessionId}/reviews/switch",
        {
          params: { path: { sessionId: "sess-1" } },
          body: { harness: "opencode-v2" },
        },
      ),
    );
    await userEvent.click(
      screen.getByRole("button", { name: "Review latest commit" }),
    );

    expect(postMock).toHaveBeenCalledWith(
      "/api/v1/sessions/{sessionId}/reviews/trigger",
      {
        params: { path: { sessionId: "sess-1" } },
        body: { harness: "opencode-v2" },
      },
    );
  });

  it("keeps the persisted reviewer across a panel reload and triggers with it", async () => {
    mockCommonGets([], "reviewer-pane", [
      reviewState(3, "needs_review", "sha-1"),
    ]);
    postMock.mockResolvedValue({
      data: { reviewerHandleId: "", reviews: [] },
      response: { status: 201 },
    });

    // A panel reopened later mounts with the reviewer a previous visit saved
    // (opencode-v2), not the project default (codex).
    renderWithQuery(
      <SessionInspector session={session([pr(3, "open")], { reviewerHarness: "opencode-v2" })} />,
    );
    await openReviewsSection();

    expect(screen.getByRole("button", { name: /Select reviewer agent/ })).toHaveTextContent("OpenCode 2");

    await userEvent.click(
      screen.getByRole("button", { name: "Review latest commit" }),
    );
    await waitFor(() =>
      expect(postMock).toHaveBeenCalledWith(
        "/api/v1/sessions/{sessionId}/reviews/trigger",
        {
          params: { path: { sessionId: "sess-1" } },
          body: { harness: "opencode-v2" },
        },
      ),
    );
    expect(postCallsFor("/api/v1/sessions/{sessionId}/reviews/switch")).toHaveLength(0);
  });

  it("preserves hidden reviewer config fields when saving a session reviewer model", async () => {
    getMock.mockImplementation(async (path: string, options?: { params?: { path?: { agent?: string } } }) => {
      if (path === "/api/v1/agents/{agent}/models" && options?.params?.path?.agent === "codex") {
        return {
          data: {
            agentId: "codex",
            selectionMode: "catalog",
            models: [
              { id: "gpt-5", label: "GPT-5", isDefault: true },
              { id: "gpt-5-mini", label: "GPT-5 Mini" },
            ],
            allowCustom: false,
            source: "official-catalog",
            fetchedAt: "2026-08-30T00:00:00Z",
            stale: false,
          },
          error: undefined,
        };
      }
      return commonGetsResponder([], "reviewer-pane", [reviewState(3, "needs_review", "sha-1")])(path);
    });
    postMock.mockResolvedValue({
      data: { reviewerHandleId: "", reviews: [] },
      error: undefined,
      response: { status: 200 },
    });

    renderWithQuery(
      <SessionInspector
        session={session([pr(3, "open")], {
          reviewerHarness: "codex",
          reviewerConfig: { model: "gpt-5", permissions: "bypass-permissions" },
        })}
      />,
    );
    await openReviewsSection();

    await userEvent.click(await screen.findByRole("button", { name: /Select reviewer agent/ }));
    await userEvent.click(await screen.findByRole("menuitem", { name: /codex/i }));
    await waitFor(() =>
      expect(screen.getByRole("menuitem", { name: "GPT-5 Mini" })).toBeInTheDocument(),
    );
    expect(postCallsFor("/api/v1/sessions/{sessionId}/reviews/switch")).toHaveLength(0);
    await userEvent.click(screen.getByRole("menuitem", { name: "GPT-5 Mini" }));

    await waitFor(() =>
      expect(postMock).toHaveBeenCalledWith(
        "/api/v1/sessions/{sessionId}/reviews/switch",
        {
          params: { path: { sessionId: "sess-1" } },
          body: { harness: undefined, agentConfig: { model: "gpt-5-mini", permissions: "bypass-permissions" } },
        },
      ),
    );
  });

  it("preserves hidden reviewer config when the explicit override matches the default harness", async () => {
    getMock.mockImplementation(async (path: string, options?: { params?: { path?: { agent?: string } } }) => {
      if (path === "/api/v1/agents/{agent}/models" && options?.params?.path?.agent === "codex") {
        return {
          data: {
            agentId: "codex",
            selectionMode: "catalog",
            models: [
              { id: "gpt-5", label: "GPT-5", isDefault: true },
              { id: "gpt-5-mini", label: "GPT-5 Mini" },
            ],
            allowCustom: false,
            source: "official-catalog",
            fetchedAt: "2026-08-30T00:00:00Z",
            stale: false,
          },
          error: undefined,
        };
      }
      return commonGetsResponder([], "reviewer-pane", [reviewState(3, "needs_review", "sha-1")])(path);
    });
    postMock.mockResolvedValue({
      data: { reviewerHandleId: "", reviews: [] },
      error: undefined,
      response: { status: 200 },
    });

    renderWithQuery(
      <SessionInspector
        session={session([pr(3, "open")], {
          provider: "codex",
          reviewerHarness: "codex",
          reviewerConfig: { permissions: "bypass-permissions" },
        })}
      />,
    );
    await openReviewsSection();

    await userEvent.click(await screen.findByRole("button", { name: /Select reviewer agent/ }));
    await userEvent.click(await screen.findByRole("menuitem", { name: /codex/i }));
    await waitFor(() =>
      expect(screen.getByRole("menuitem", { name: "GPT-5 Mini" })).toBeInTheDocument(),
    );
    expect(postCallsFor("/api/v1/sessions/{sessionId}/reviews/switch")).toHaveLength(0);

    await userEvent.click(screen.getByRole("menuitem", { name: "GPT-5 Mini" }));
    await waitFor(() =>
      expect(postMock).toHaveBeenCalledWith(
        "/api/v1/sessions/{sessionId}/reviews/switch",
        {
          params: { path: { sessionId: "sess-1" } },
          body: { harness: undefined, agentConfig: { model: "gpt-5-mini", permissions: "bypass-permissions" } },
        },
      ),
    );
  });

  it("does not expose arbitrary custom reviewer models from another reviewer row", async () => {
    getMock.mockImplementation(async (path: string, options?: { params?: { path?: { agent?: string } } }) => {
      if (path === "/api/v1/agents/{agent}/models") {
        const agent = options?.params?.path?.agent ?? "";
        return {
          data: {
            agentId: agent,
            selectionMode: agent === "opencode-v2" ? "text" : "catalog",
            models: [],
            allowCustom: agent === "opencode-v2",
            source: "manual",
            fetchedAt: "2026-08-30T00:00:00Z",
            stale: false,
          },
          error: undefined,
        };
      }
      return commonGetsResponder([], "reviewer-pane", [reviewState(3, "needs_review", "sha-1")])(path);
    });
    postMock.mockResolvedValue({
      data: { reviewerHandleId: "", reviews: [] },
      error: undefined,
      response: { status: 200 },
    });

    renderWithQuery(<SessionInspector session={session([pr(3, "open")])} />);
    await openReviewsSection();

    await userEvent.click(await screen.findByRole("button", { name: /Select reviewer agent/ }));
    await userEvent.click(await screen.findByRole("menuitem", { name: /^opencode-v2$/i }));

    await waitFor(() =>
      expect(postMock).toHaveBeenCalledWith(
        "/api/v1/sessions/{sessionId}/reviews/switch",
        {
          params: { path: { sessionId: "sess-1" } },
          body: { harness: "opencode-v2" },
        },
      ),
    );
    expect(screen.queryByRole("menuitem", { name: /^custom opencode model$/i })).not.toBeInTheDocument();
    expect(screen.queryByRole("textbox", { name: /custom opencode/i })).not.toBeInTheDocument();
    expect(postCallsFor("/api/v1/sessions/{sessionId}/reviews/switch")).toHaveLength(1);
  });

  it("shows suggested reviewer models after reopening the selected reviewer picker", async () => {
    getMock.mockImplementation(async (path: string, options?: { params?: { path?: { agent?: string } } }) => {
      if (path === "/api/v1/agents/{agent}/models") {
        const agent = options?.params?.path?.agent ?? "";
        if (agent === "opencode-v2") {
          return {
            data: {
              agentId: agent,
              selectionMode: "text",
              models: [
                { id: "suggested-a", label: "Suggested A" },
                { id: "suggested-b", label: "Suggested B" },
              ],
              allowCustom: true,
              source: "manual",
              fetchedAt: "2026-08-30T00:00:00Z",
              stale: false,
            },
            error: undefined,
          };
        }
        return {
          data: {
            agentId: agent,
            selectionMode: "catalog",
            models: [],
            allowCustom: false,
            source: "manual",
            fetchedAt: "2026-08-30T00:00:00Z",
            stale: false,
          },
          error: undefined,
        };
      }
      return commonGetsResponder([], "reviewer-pane", [reviewState(3, "needs_review", "sha-1")])(path);
    });
    postMock.mockResolvedValue({
      data: { reviewerHandleId: "", reviews: [] },
      error: undefined,
      response: { status: 200 },
    });

    renderWithQuery(<SessionInspector session={session([pr(3, "open")])} />);
    await openReviewsSection();

    await userEvent.click(await screen.findByRole("button", { name: /Select reviewer agent/ }));
    await userEvent.click(await screen.findByRole("menuitem", { name: /^opencode-v2$/i }));
    await waitFor(() =>
      expect(postMock).toHaveBeenCalledWith(
        "/api/v1/sessions/{sessionId}/reviews/switch",
        {
          params: { path: { sessionId: "sess-1" } },
          body: { harness: "opencode-v2" },
        },
      ),
    );
    await userEvent.click(await screen.findByRole("button", { name: /Select reviewer agent/ }));
    await userEvent.click(await screen.findByRole("menuitem", { name: /^opencode-v2$/i }));
    expect(await screen.findByRole("menuitem", { name: "Suggested A" })).toBeInTheDocument();
    expect(screen.queryByRole("menuitem", { name: /^custom opencode model$/i })).not.toBeInTheDocument();
    expect(screen.queryByRole("textbox", { name: /custom opencode/i })).not.toBeInTheDocument();
  });

  it("allows selecting a text-selection reviewer harness without exposing custom reviewer entry", async () => {
    getMock.mockImplementation(async (path: string, options?: { params?: { path?: { agent?: string } } }) => {
      if (path === "/api/v1/agents/{agent}/models") {
        const agent = options?.params?.path?.agent ?? "";
        return {
          data: {
            agentId: agent,
            selectionMode: agent === "opencode-v2" ? "text" : "catalog",
            models: [],
            allowCustom: agent === "opencode-v2",
            source: "manual",
            fetchedAt: "2026-08-30T00:00:00Z",
            stale: false,
          },
          error: undefined,
        };
      }
      return commonGetsResponder([], "reviewer-pane", [reviewState(3, "needs_review", "sha-1")])(path);
    });
    postMock.mockResolvedValue({
      data: { reviewerHandleId: "", reviews: [] },
      error: undefined,
      response: { status: 200 },
    });

    renderWithQuery(<SessionInspector session={session([pr(3, "open")])} />);
    await openReviewsSection();

    await userEvent.click(await screen.findByRole("button", { name: /Select reviewer agent/ }));
    await userEvent.click(await screen.findByRole("menuitem", { name: /^opencode-v2$/i }));
    await waitFor(() =>
      expect(postMock).toHaveBeenCalledWith(
        "/api/v1/sessions/{sessionId}/reviews/switch",
        {
          params: { path: { sessionId: "sess-1" } },
          body: { harness: "opencode-v2" },
        },
      ),
    );
    expect(screen.queryByRole("menuitem", { name: /^custom opencode model$/i })).not.toBeInTheDocument();
    expect(screen.queryByRole("textbox", { name: /custom opencode/i })).not.toBeInTheDocument();
  });

  it("keeps the current default reviewer open for model selection", async () => {
    getMock.mockImplementation(async (path: string, options?: { params?: { path?: { agent?: string } } }) => {
      if (path === "/api/v1/agents/{agent}/models" && options?.params?.path?.agent === "codex") {
        return {
          data: {
            agentId: "codex",
            selectionMode: "catalog",
            models: [
              { id: "gpt-5", label: "GPT-5", isDefault: true },
              { id: "gpt-5-mini", label: "GPT-5 Mini" },
            ],
            allowCustom: false,
            source: "official-catalog",
            fetchedAt: "2026-08-29T00:00:00Z",
            stale: false,
          },
          error: undefined,
        };
      }
      return commonGetsResponder([], "reviewer-pane", [reviewState(3, "needs_review", "sha-1")])(path);
    });
    postMock.mockResolvedValue({
      data: { reviewerHandleId: "", reviews: [] },
      error: undefined,
      response: { status: 200 },
    });

    renderWithQuery(<SessionInspector session={session([pr(3, "open")])} />);
    await openReviewsSection();

    await userEvent.click(await screen.findByRole("button", { name: /Select reviewer agent/ }));
    await userEvent.click(await screen.findByRole("menuitem", { name: /codex/i }));

    await waitFor(() =>
      expect(screen.getByRole("menuitem", { name: "GPT-5 Mini" })).toBeInTheDocument(),
    );
    expect(postCallsFor("/api/v1/sessions/{sessionId}/reviews/switch")).toHaveLength(0);
    await userEvent.click(screen.getByRole("menuitem", { name: "GPT-5 Mini" }));
    await waitFor(() =>
      expect(postMock).toHaveBeenLastCalledWith(
        "/api/v1/sessions/{sessionId}/reviews/switch",
        {
          params: { path: { sessionId: "sess-1" } },
          body: { harness: undefined, agentConfig: { model: "gpt-5-mini" } },
        },
      ),
    );
    expect(postCallsFor("/api/v1/sessions/{sessionId}/reviews/switch")).toHaveLength(1);
  });

  it("clears hidden session reviewer config when returning an explicit default-matching reviewer to project default", async () => {
    mockCommonGets([], "reviewer-pane", [reviewState(3, "needs_review", "sha-1")]);
    postMock.mockResolvedValue({
      data: { reviewerHandleId: "", reviews: [] },
      response: { status: 200 },
    });

    renderWithQuery(
      <SessionInspector
        session={session([pr(3, "open")], {
          provider: "codex",
          reviewerHarness: "codex",
          reviewerConfig: { permissions: "bypass-permissions" },
        })}
      />,
    );
    await openReviewsSection();

    const picker = await screen.findByRole("button", {
      name: /Select reviewer agent/,
    });
    await userEvent.click(picker);
    await userEvent.click(screen.getByRole("menuitem", { name: /codex/i }));

    await waitFor(() =>
      expect(postMock).toHaveBeenLastCalledWith(
        "/api/v1/sessions/{sessionId}/reviews/switch",
        {
          params: { path: { sessionId: "sess-1" } },
          body: { harness: undefined, agentConfig: undefined },
        },
      ),
    );
  });

  it("keeps an explicit reviewer visible and lets it return to the resolved default", async () => {
    mockCommonGets([], "reviewer-pane", [
      reviewState(3, "needs_review", "sha-1"),
    ]);
    postMock.mockResolvedValue({
      data: { reviewerHandleId: "", reviews: [] },
      response: { status: 201 },
    });

    renderWithQuery(
      <SessionInspector
        session={sessionWithProvider([pr(3, "open")], "codex")}
      />,
    );
    await openReviewsSection();

    const picker = await screen.findByRole("button", {
      name: /Select reviewer agent/,
    });
    await userEvent.click(picker);
    expect(screen.getAllByRole("menuitem", { name: /codex/i })).toHaveLength(1);
    expect(
      screen.getByRole("menuitem", { name: /opencode/ }),
    ).toBeInTheDocument();
    await userEvent.click(screen.getByRole("menuitem", { name: /opencode/ }));

    await waitFor(() =>
      expect(postMock).toHaveBeenCalledWith(
        "/api/v1/sessions/{sessionId}/reviews/switch",
        {
          params: { path: { sessionId: "sess-1" } },
          body: { harness: "opencode-v2" },
        },
      ),
    );

    await userEvent.click(picker);
    expect(screen.getAllByRole("menuitem", { name: /codex/i })).toHaveLength(1);
    await userEvent.click(screen.getByRole("menuitem", { name: /codex/i }));

    await waitFor(() =>
      expect(postMock).toHaveBeenLastCalledWith(
        "/api/v1/sessions/{sessionId}/reviews/switch",
        {
          params: { path: { sessionId: "sess-1" } },
          body: { harness: undefined },
        },
      ),
    );
  });

  it("names the reviewer that is actually running, not whichever PR comes first", async () => {
    // One PR reviewed earlier by claude-code, another running under codex.
    const done = {
      ...reviewState(3, "up_to_date", "sha-a"),
      latestRun: {
        ...approvedReview,
        id: "run-done",
        harness: "claude-code",
        status: "complete",
      },
    };
    const running = {
      ...reviewState(4, "running", "sha-b"),
      latestRun: {
        ...approvedReview,
        id: "run-live",
        harness: "codex",
        status: "running",
        verdict: "",
        createdAt: "2026-01-02T00:00:00Z",
      },
    };
    mockCommonGets([], "reviewer-pane", [done, running], "active");

    renderWithQuery(
      <SessionInspector session={session([pr(3, "open"), pr(4, "open")])} />,
    );
    await openReviewsSection();

    expect(
      await screen.findByText("Review in progress · Codex"),
    ).toBeInTheDocument();
    expect(
      screen.queryByText("Review in progress · Claude Code"),
    ).not.toBeInTheDocument();
  });

  it("keeps older harness summaries behind explicit pagination when selecting the next agent", async () => {
    const state = {
      ...reviewState(3, "changes_requested", "sha-1"),
      latestRun: {
        ...approvedReview,
        id: "run-codex",
        harness: "codex",
        verdict: "changes_requested",
        body: "codex asked for tests.",
        createdAt: "2026-01-03T00:00:00Z",
      },
    };
    mockCommonGets([], "reviewer-pane", [state]);
    const previous = getMock.getMockImplementation()!;
    getMock.mockImplementation(async (path: string, opts?: unknown) => {
      if (path === "/api/v1/sessions/{sessionId}/reviews") {
        return {
          data: {
            reviewerHandleId: "reviewer-pane",
            reviews: [state],
            runs: [
              state.latestRun,
              {
                ...approvedReview,
                id: "run-claude",
                harness: "claude-code",
                verdict: "approved",
                body: "claude-code found nothing blocking.",
                createdAt: "2026-01-01T00:00:00Z",
              },
            ],
          },
        };
      }
      return previous(path, opts);
    });

    renderWithQuery(<SessionInspector session={session([pr(3, "open")])} />);
    await openReviewsSection();

    expect(
      await screen.findByText("codex asked for tests."),
    ).toBeInTheDocument();
    expect(
      screen.queryByText("claude-code found nothing blocking."),
    ).not.toBeInTheDocument();
    await userEvent.click(
      screen.getByRole("button", { name: "Load more · 1 earlier" }),
    );
    expect(
      screen.getByText("claude-code found nothing blocking."),
    ).toBeInTheDocument();
    await userEvent.click(
      screen.getByRole("button", { name: "Show latest only" }),
    );
    expect(
      screen.queryByText("claude-code found nothing blocking."),
    ).not.toBeInTheDocument();
    await userEvent.click(
      screen.getByRole("button", { name: /Select reviewer agent/ }),
    );
    await userEvent.click(
      screen.getByRole("menuitem", { name: /claude-code/ }),
    );
    expect(
      screen.queryByText("claude-code found nothing blocking."),
    ).not.toBeInTheDocument();
    expect(screen.getByText("codex asked for tests.")).toBeInTheDocument();
    expect(screen.getByText("Reviewable change 3")).toBeInTheDocument();
  });

  it("locks the reviewer choice while one is running", async () => {
    const running = {
      ...reviewState(3, "running", "sha-1"),
      latestRun: {
        ...approvedReview,
        id: "run-live",
        harness: "codex",
        status: "running",
        verdict: "",
      },
    };
    mockCommonGets([], "reviewer-pane", [running], "active");

    renderWithQuery(<SessionInspector session={session([pr(3, "open")])} />);
    await openReviewsSection();

    // AO runs one reviewer per worker, so a second harness cannot start
    // alongside it. Say so rather than silently ignoring the choice.
    expect(screen.getByText("Review in progress · Codex")).toBeInTheDocument();
    expect(
      screen.getByRole("button", { name: /Select reviewer agent/ }),
    ).toBeDisabled();
  });

  it("hides the review in progress strip when the reviewer hook reports idle", async () => {
    const running = {
      ...reviewState(3, "running", "sha-1"),
      latestRun: {
        ...approvedReview,
        id: "run-live",
        harness: "codex",
        status: "running",
        verdict: "",
      },
    };
    mockCommonGets([], "reviewer-pane", [running], "idle");

    renderWithQuery(<SessionInspector session={session([pr(3, "open")])} />);
    await openReviewsSection();

    expect(
      screen.queryByText("Review in progress · Codex"),
    ).not.toBeInTheDocument();
    expect(
      screen.getByRole("button", { name: "Stop review" }),
    ).toBeInTheDocument();
  });

  it("shows the review in progress strip when the reviewer hook reports blocked", async () => {
    const running = {
      ...reviewState(3, "running", "sha-1"),
      latestRun: {
        ...approvedReview,
        id: "run-live",
        harness: "codex",
        status: "running",
        verdict: "",
      },
    };
    mockCommonGets([], "reviewer-pane", [running], "blocked");

    renderWithQuery(<SessionInspector session={session([pr(3, "open")])} />);
    await openReviewsSection();

    expect(
      await screen.findByText("Review in progress · Codex"),
    ).toBeInTheDocument();
  });

  it("hides the previous verdict after the current head review completes", async () => {
    const current = {
      ...reviewState(3, "up_to_date", "sha-current"),
      previousRun: {
        ...approvedReview,
        id: "run-previous",
        status: "delivered",
        verdict: "changes_requested",
        targetSha: "sha-previous",
      },
    };
    mockCommonGets([], "reviewer-pane", [current]);

    renderWithQuery(<SessionInspector session={session([pr(3, "open")])} />);
    await openReviewsSection();

    expect(await screen.findAllByText("Approved")).not.toHaveLength(0);
    expect(screen.queryByText(/Previous:/)).not.toBeInTheDocument();
    expect(
      screen.getByRole("button", { name: "Re-run review" }),
    ).toBeInTheDocument();
  });

  it.each([false, true])("confirms a same-commit re-review before sending it (confirm=%s)", async (confirm) => {
    mockCommonGets([approvedReview], "reviewer-pane", [reviewState(3, "up_to_date")]);
    postMock.mockResolvedValue({
      response: { status: 201 },
      data: { reviewerHandleId: "reviewer-pane", reviews: [{ ...reviewState(3, "running"), latestRun: { ...approvedReview, id: "rerun-1", status: "running", verdict: "" } }] },
    });
    const onOpenReviewerTerminal = vi.fn();
    renderWithQuery(<SessionInspector onOpenReviewerTerminal={onOpenReviewerTerminal} session={session([pr(3, "open")])} />);
    await openReviewsSection();
    await userEvent.click(await screen.findByRole("button", { name: "Re-run review" }));
    expect(await screen.findByText("This commit has already been reviewed, are you sure you want to re-review the same commit?")).toBeInTheDocument();
    expect(postMock).not.toHaveBeenCalledWith("/api/v1/sessions/{sessionId}/reviews/trigger", expect.anything());
    await userEvent.click(screen.getByRole("button", { name: confirm ? "Re-review commit" : "Cancel" }));
    if (confirm) {
      await waitFor(() => expect(postMock).toHaveBeenCalledWith("/api/v1/sessions/{sessionId}/reviews/trigger", expect.objectContaining({ body: expect.objectContaining({ rerun: true }) })));
    } else {
      expect(postMock).not.toHaveBeenCalledWith("/api/v1/sessions/{sessionId}/reviews/trigger", expect.anything());
    }
    expect(onOpenReviewerTerminal).not.toHaveBeenCalled();
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
  });

  it("cancels the running review instead of allowing rerun", async () => {
    mockCommonGets([approvedReview], "reviewer-pane", [
      reviewState(3, "running", "abc123"),
      reviewState(4, "up_to_date", "def456"),
    ]);
    const onOpenReviewerTerminal = vi.fn();

    renderWithQuery(
      <SessionInspector
        onOpenReviewerTerminal={onOpenReviewerTerminal}
        session={session([pr(3, "open")])}
      />,
    );
    await openReviewsSection();

    await waitFor(() =>
      expect(screen.getByRole("button", { name: "Stop review" })).toBeEnabled(),
    );
    expect(
      screen.queryByRole("button", { name: /re-run review/i }),
    ).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: /^stop review$/i }));

    await waitFor(() => {
      expect(postMock).toHaveBeenCalledWith(
        "/api/v1/sessions/{sessionId}/reviews/cancel",
        {
          params: { path: { sessionId: "sess-1" } },
        },
      );
    });
    expect(onOpenReviewerTerminal).not.toHaveBeenCalled();
  });

  it("does not list a cancelled run as a reviewed outcome", async () => {
    mockCommonGets([], "reviewer-pane", [
      {
        ...reviewState(3, "needs_review", "abc123"),
        latestRun: { ...failedReview, status: "cancelled" },
      },
    ]);

    renderWithQuery(<SessionInspector session={session([pr(3, "open")])} />);
    await openReviewsSection();

    expect(screen.queryByText("Cancelled")).not.toBeInTheDocument();
    expect(screen.queryByText("Failed")).not.toBeInTheDocument();
    expect(screen.queryByText("reviewer crashed")).not.toBeInTheDocument();
    expect(
      screen.getByRole("button", { name: "Review latest commit" }),
    ).toBeEnabled();
  });

  it("shows the reviewer identity and aggregate verdict", async () => {
    mockCommonGets([], "reviewer-pane", [
      {
        ...reviewState(3, "changes_requested", "abc123"),
        latestRun: {
          ...approvedReview,
          verdict: "changes_requested",
          body: "Please fix auth.",
        },
      },
    ]);

    renderWithQuery(<SessionInspector session={session([pr(3, "open")])} />);
    await openReviewsSection();

    expect(
      await screen.findByRole("button", { name: /Select reviewer agent/ }),
    ).toHaveTextContent("Codex");
    expect(screen.queryByText("reviewer")).not.toBeInTheDocument();
    expect(screen.queryByText("sess-1")).not.toBeInTheDocument();
    expect(screen.queryByText("review session")).not.toBeInTheDocument();
    expect(screen.getAllByText("Changes requested")).not.toHaveLength(0);
  });

  it("does not list a failed run without a verdict and still allows reviewing the latest commit", async () => {
    mockCommonGets([failedReview], "reviewer-pane", [
      { ...reviewState(3, "needs_review", "abc123"), latestRun: failedReview },
    ]);

    renderWithQuery(<SessionInspector session={session([pr(3, "open")])} />);
    await openReviewsSection();

    expect(screen.queryByText("Failed")).not.toBeInTheDocument();
    expect(
      screen.getByRole("button", { name: "Review latest commit" }),
    ).toBeEnabled();
  });

  it("surfaces the latest automatic review failure while auto review is enabled", async () => {
    const failedAutoReview = {
      ...failedReview,
      triggerSource: "auto",
      body: 'reviewer preflight: reviewer harness "pi" is unauthorized',
    };
    mockCommonGets([], "", [
      {
        ...reviewState(3, "needs_review", "abc123"),
        latestRun: failedAutoReview,
      },
    ]);

    renderWithQuery(
      <SessionInspector
        session={session([pr(3, "open")], { autoReviewEnabled: true })}
      />,
    );
    await openReviewsSection();

    expect(screen.getByRole("status")).toHaveTextContent(
      'Auto review Failed: reviewer preflight: reviewer harness "pi" is unauthorized',
    );
  });

  it("surfaces the stored reason of a failed manual review", async () => {
    const failedManualReview = {
      ...failedReview,
      triggerSource: "manual",
      body: "launch reviewer: reviewer replace stale pane: no such session",
    };
    mockCommonGets([], "", [
      {
        ...reviewState(3, "needs_review", "abc123"),
        latestRun: failedManualReview,
      },
    ]);

    renderWithQuery(<SessionInspector session={session([pr(3, "open")])} />);
    await openReviewsSection();

    expect(screen.getByRole("status")).toHaveTextContent(
      "Review Failed: launch reviewer: reviewer replace stale pane: no such session",
    );
  });

  it("hides Reviews and the review preference when the session has no PR", async () => {
    mockCommonGets();
    renderWithQuery(<SessionInspector session={session([], { outputType: "pr" })} />);

    await screen.findByRole("tab", { name: /Summary/ });
    expect(screen.queryByRole("tab", { name: /Reviews/ })).not.toBeInTheDocument();
    // No side chat view from the host (side chats off or unsupported): no tab.
    expect(screen.getAllByRole("tab").map((tab) => tab.textContent?.trim())).toEqual([
      "Summary",
      "Browser",
      "Files",
    ]);
    expect(
      screen.queryByRole("switch", { name: "Automatically fix review comments" }),
    ).not.toBeInTheDocument();
    expect(screen.queryByText("No pull request opened yet.")).not.toBeInTheDocument();
  });

  it("falls back to Summary when a controlled Reviews selection has no PR", async () => {
    const onViewChange = vi.fn();
    renderWithQuery(
      <SessionInspector
        onViewChange={onViewChange}
        session={session([])}
        view="reviews"
      />,
    );

    expect(screen.getByRole("tab", { name: "Summary" })).toHaveAttribute(
      "aria-selected",
      "true",
    );
    expect(screen.queryByRole("tab", { name: "Reviews" })).not.toBeInTheDocument();
    expect(screen.getByText("Activity")).toBeInTheDocument();
    await waitFor(() => expect(onViewChange).toHaveBeenCalledWith("summary"));
  });
});

describe("SessionInspector Cloud reviews", () => {
  beforeEach(() => {
    cloudCpMockState.enabled = true;
    cloudCpMock.listChatEvents.mockReset();
    cloudCpMock.listChatEvents.mockResolvedValue({ events: [], hasMore: false, nextAfter: 0 });
  });
  afterEach(() => {
    cloudCpMockState.enabled = false;
  });
  it("keeps the latest Setup and Cleanup runs in collapsed Summary sections", async () => {
    cloudCpMock.listSessionPullRequests.mockResolvedValue({ sessionId: "sess-1", pullRequests: [] });
    const step = (sequence: number, payload: Record<string, unknown>) => ({
      sessionId: "sess-1", sequence, type: "workspace.script.step", createdAt: "2026-10-18T10:00:00Z",
      payload: { phase: "setup", total: 1, step: 1, repository: "", ...payload },
    });
    cloudCpMock.listChatEvents.mockResolvedValue({
      events: [
        step(1, { runId: "old", status: "failed", command: "make old", exitCode: 1 }),
        step(2, { runId: "new", status: "succeeded", command: "make setup", exitCode: 0, durationMs: 3000 }),
        step(3, { runId: "c", phase: "cleanup", status: "succeeded", command: "make teardown", exitCode: 0, durationMs: 1000 }),
      ],
      hasMore: false,
      nextAfter: 3,
    });
    renderWithQuery(<SessionInspector session={session([], { cloud: { orgId: "org-1" } })} />);
    const setup = await screen.findByRole("button", { name: "Setup" });
    const cleanup = screen.getByRole("button", { name: "Cleanup" });
    expect(setup).toHaveAttribute("aria-expanded", "false");
    expect(cleanup).toHaveAttribute("aria-expanded", "false");
    await userEvent.click(setup);
    expect(await screen.findByText("make setup")).toBeInTheDocument();
    expect(screen.queryByText("make old")).not.toBeInTheDocument();
    expect(screen.queryByText("make teardown")).not.toBeInTheDocument();
  });
  it("does not report an already-reviewed commit while a cloud review handle is pending", async () => {
    cloudCpMock.listSessionPullRequests.mockResolvedValue({
      sessionId: "sess-1",
      pullRequests: [
        {
          url: "https://github.com/acme/repo/pull/7",
          number: 7,
          state: "open",
          updatedAt: freshIso,
        },
      ],
    });
    cloudCpMock.getSessionReviewState.mockResolvedValue({
      sessionId: "sess-1",
      reviewerHarness: "claude-code",
      reviews: [
        {
          pullRequestUrl: "https://github.com/acme/repo/pull/7",
          pullRequestNumber: 7,
          title: "Cloud review",
          targetSha: "head-7",
          status: "needs_review",
        },
      ],
      runs: [],
    });
    cloudCpMock.triggerSessionReviews.mockResolvedValue({
      sessionId: "sess-1",
      reviewerHandleId: "",
      reviewerHarness: "claude-code",
      reviews: [
        {
          pullRequestUrl: "https://github.com/acme/repo/pull/7",
          pullRequestNumber: 7,
          title: "Cloud review",
          targetSha: "head-7",
          status: "running",
        },
      ],
      runs: [],
    });
    const onOpenReviewerTerminal = vi.fn();

    renderWithQuery(
      <SessionInspector
        onOpenReviewerTerminal={onOpenReviewerTerminal}
        session={session([], { cloud: { orgId: "org-1" } })}
      />,
    );

    await userEvent.click(screen.getByRole("tab", { name: "Reviews" }));
    await userEvent.click(
      screen.getByRole("button", { name: "Review latest commit" }),
    );

    await waitFor(() =>
      expect(cloudCpMock.triggerSessionReviews).toHaveBeenCalledWith(
        "org-1",
        "sess-1",
      ),
    );
    expect(
      screen.queryByRole("button", {
        name: "This commit has already been reviewed. Push a new commit to run another review.",
      }),
    ).not.toBeInTheDocument();
    expect(onOpenReviewerTerminal).not.toHaveBeenCalled();
  });
  it("installs a missing cloud reviewer harness before selecting it", async () => {
    cloudCpMock.listSessionPullRequests.mockResolvedValue({
      sessionId: "sess-1",
      pullRequests: [
        {
          url: "https://github.com/acme/repo/pull/7",
          number: 7,
          state: "open",
          updatedAt: freshIso,
        },
      ],
    });
    cloudCpMock.getSessionReviewState.mockResolvedValue({
      sessionId: "sess-1",
      reviewerHarness: "claude-code",
      availableReviewerHarnesses: ["claude-code", "codex"],
      reviews: [],
      runs: [],
    });
    cloudCpMock.inspectSessionReviewerHarnesses.mockResolvedValue({
      harnesses: [
        { harness: "claude-code", status: "ready" },
        { harness: "codex", status: "missing" },
      ],
    });
    cloudCpMock.installSessionReviewerHarness.mockResolvedValue({
      harness: "codex",
      status: "ready",
      version: "2026.08.11",
    });
    cloudCpMock.updateSessionPreferences.mockResolvedValue({
      session: { harness: "claude-code", reviewerHarness: "codex" },
    });

    renderWithQuery(
      <SessionInspector session={session([], { cloud: { orgId: "org-1" } })} />,
    );

    await userEvent.click(screen.getByRole("tab", { name: "Reviews" }));
    await userEvent.click(
      await screen.findByRole("combobox", { name: /Select reviewer agent/ }),
    );
    await userEvent.click(
      await screen.findByRole("option", {
        name: /^Codex$/i,
      }),
    );

    const install = await screen.findByRole("button", { name: "Install" });
    expect(cloudCpMock.updateSessionPreferences).not.toHaveBeenCalled();
    await userEvent.click(install);

    await waitFor(() =>
      expect(cloudCpMock.installSessionReviewerHarness).toHaveBeenCalledWith(
        "org-1",
        "sess-1",
        "codex",
      ),
    );
    await waitFor(() =>
      expect(cloudCpMock.updateSessionPreferences).toHaveBeenCalledWith(
        "org-1",
        "sess-1",
        {
          reviewerHarness: "codex",
        },
      ),
    );
  });
  it("sends a cloud review summary to the worker through the control plane", async () => {
    cloudCpMock.listSessionPullRequests.mockResolvedValue({
      sessionId: "sess-1",
      pullRequests: [
        {
          url: "https://github.com/acme/repo/pull/7",
          number: 7,
          state: "open",
          updatedAt: freshIso,
        },
      ],
    });
    cloudCpMock.getSessionReviewState.mockResolvedValue({
      sessionId: "sess-1",
      reviewerHarness: "codex",
      availableReviewerHarnesses: ["codex"],
      reviews: [
        {
          pullRequestUrl: "https://github.com/acme/repo/pull/7",
          pullRequestNumber: 7,
          title: "Cloud review",
          targetSha: "head-7",
          status: "up_to_date",
          latestRun: {
            id: "run-7",
            reviewId: "review-7",
            sessionId: "sess-1",
            batchId: "batch-7",
            harness: "codex",
            triggerSource: "manual",
            pullRequestUrl: "https://github.com/acme/repo/pull/7",
            targetSha: "head-7",
            status: "delivered",
            verdict: "approved",
            body: "Cloud review is ready for the worker.",
            providerReviewId: "98765",
            createdAt: "2026-06-15T00:00:00Z",
            deliveredAt: "2026-06-15T00:01:00Z",
            autoInjectReview: false,
          },
        },
      ],
      runs: [
        {
          id: "run-7",
          reviewId: "review-7",
          sessionId: "sess-1",
          batchId: "batch-7",
          harness: "codex",
          triggerSource: "manual",
          pullRequestUrl: "https://github.com/acme/repo/pull/7",
          targetSha: "head-7",
          status: "delivered",
          verdict: "approved",
          body: "Cloud review is ready for the worker.",
          providerReviewId: "98765",
          createdAt: "2026-06-15T00:00:00Z",
          deliveredAt: "2026-06-15T00:01:00Z",
          autoInjectReview: false,
        },
      ],
    });

    const view = renderWithQuery(
      <SessionInspector session={session([], { cloud: { orgId: "org-1" } })} />,
    );

    await userEvent.click(screen.getByRole("tab", { name: "Reviews" }));
    await waitFor(() => expect(cloudCpMock.getSessionReviewState).toHaveBeenCalled());
    await view.queryClient.refetchQueries({
      queryKey: ["cloud-session-reviews", "https://cloud.example.test", "org-1", "sess-1"],
    });
    await userEvent.click(await screen.findByTestId("review-pr-row"));
    await userEvent.click(
      await screen.findByRole("button", { name: "Review actions" }),
    );
    await userEvent.click(
      screen.getByRole("button", { name: "Send to worker agent" }),
    );

    await waitFor(() =>
      expect(cloudCpMock.sendSessionReviewToWorker).toHaveBeenCalledWith(
        "org-1",
        "sess-1",
        "run-7",
      ),
    );
    expect(cloudCpMock.sendSessionMessage).not.toHaveBeenCalled();
    expect(
      postCallsFor("/api/v1/sessions/{sessionId}/send"),
    ).toHaveLength(0);
  });
  it("updates cloud auto review immediately and rolls back a failed save", async () => {
    cloudCpMock.listSessionPullRequests.mockResolvedValue({
      sessionId: "sess-1",
      pullRequests: [
        {
          url: "https://github.com/acme/repo/pull/7",
          number: 7,
          state: "open",
          updatedAt: freshIso,
        },
      ],
    });
    let rejectSave: (error: Error) => void = () => {};
    cloudCpMock.updateSessionPreferences.mockReturnValue(
      new Promise((_resolve, reject) => {
        rejectSave = reject;
      }),
    );

    renderWithQuery(
      <SessionInspector
        session={session([], {
          autoReviewEnabled: false,
          cloud: { orgId: "org-1" },
        })}
      />,
    );

    await userEvent.click(screen.getByRole("tab", { name: "Reviews" }));
    const autoReview = await screen.findByRole("switch", {
      name: "Auto review",
    });
    expect(autoReview).not.toBeChecked();

    await userEvent.click(autoReview);

    expect(autoReview).toBeChecked();
    expect(cloudCpMock.updateSessionPreferences).toHaveBeenCalledWith(
      "org-1",
      "sess-1",
      { autoReviewEnabled: true },
    );

    act(() => rejectSave(new Error("save failed")));
    await waitFor(() => expect(autoReview).not.toBeChecked());
  });
  it("uses the same review panel and Cloud control-plane actions for cloud sessions", async () => {
    cloudCpMock.listSessionPullRequests.mockResolvedValue({
      sessionId: "sess-1",
      pullRequests: [
        {
          url: "https://github.com/acme/repo/pull/7",
          number: 7,
          state: "open",
          updatedAt: freshIso,
        },
      ],
    });
    cloudCpMock.getSessionReviewState.mockResolvedValue({
      sessionId: "sess-1",
      reviewerHarness: "claude-code",
      reviews: [
        {
          pullRequestUrl: "https://github.com/acme/repo/pull/7",
          pullRequestNumber: 7,
          title: "Cloud review",
          targetSha: "head-7",
          status: "needs_review",
        },
      ],
      runs: [],
    });
    cloudCpMock.triggerSessionReviews.mockResolvedValue({
      sessionId: "sess-1",
      reviewerHandleId: "cloud-reviewer-7",
      reviewerHarness: "claude-code",
      reviews: [
        {
          pullRequestUrl: "https://github.com/acme/repo/pull/7",
          pullRequestNumber: 7,
          title: "Cloud review",
          targetSha: "head-7",
          status: "running",
        },
      ],
      runs: [],
    });
    const onOpenReviewerTerminal = vi.fn();

    renderWithQuery(
      <SessionInspector
        onOpenReviewerTerminal={onOpenReviewerTerminal}
        session={session([], { cloud: { orgId: "org-1" } })}
      />,
    );

    expect(screen.getByRole("tab", { name: "Reviews" })).toBeInTheDocument();
    await userEvent.click(screen.getByRole("tab", { name: "Reviews" }));
    expect(await screen.findByText("Review controls")).toBeInTheDocument();

    await userEvent.click(
      screen.getByRole("button", { name: "Review latest commit" }),
    );

    await waitFor(() =>
      expect(cloudCpMock.triggerSessionReviews).toHaveBeenCalledWith(
        "org-1",
        "sess-1",
      ),
    );
    expect(onOpenReviewerTerminal).not.toHaveBeenCalled();
  });
});

describe("SessionInspector prompt override indicator", () => {
  function mockPromptOverrideGets(
    projectConfig: Record<string, unknown> | undefined,
    agentConfig: Record<string, unknown> | undefined,
  ) {
    const common = commonGetsResponder();
    getMock.mockImplementation(async (path: string) => {
      if (path === "/api/v1/projects/{id}") {
        return {
          data: {
            status: "ok",
            project: {
              id: "ws-1",
              kind: "git",
              name: "my-app",
              path: "/repo",
              repo: "my-app",
              defaultBranch: "main",
              config: projectConfig ?? {},
            },
          },
        };
      }
      if (path === "/api/v1/user-config") {
        return { data: { agentConfig: agentConfig ?? {} } };
      }
      return common(path);
    });
  }

  const promptRow = () => screen.getByTestId("inspector-prompt-override");

  it("resolves the effective override as project over user over baseline for both roles", () => {
    const project = { workerPromptOverride: "project worker", orchestratorPromptOverride: "project orchestrator" };
    const user = { workerPromptOverride: "user worker", orchestratorPromptOverride: "user orchestrator" };

    expect(resolvePromptOverrideDisplay("worker", project, user)).toEqual({
      scope: "project",
      value: "project worker",
    });
    expect(resolvePromptOverrideDisplay("orchestrator", project, user)).toEqual({
      scope: "project",
      value: "project orchestrator",
    });
    expect(resolvePromptOverrideDisplay("worker", undefined, user)).toEqual({
      scope: "user",
      value: "user worker",
    });
    expect(resolvePromptOverrideDisplay("orchestrator", project, undefined)).toEqual({
      scope: "project",
      value: "project orchestrator",
    });
    expect(resolvePromptOverrideDisplay("worker", undefined, undefined)).toBeUndefined();
    // Blank values behave as unset, like the daemon's trim-then-decide.
    expect(
      resolvePromptOverrideDisplay("worker", { workerPromptOverride: "   " }, { workerPromptOverride: "user worker" }),
    ).toEqual({ scope: "user", value: "user worker" });
  });

  it("shows the project override, its scope, and a first-lines tooltip when the project scope wins", async () => {
    mockPromptOverrideGets(
      { workerPromptOverride: "First line of the project prompt\nSecond line\nThird line\nFourth line" },
      { workerPromptOverride: "user prompt" },
    );
    renderWithQuery(<SessionInspector session={session([])} />);

    const row = await screen.findByTestId("inspector-prompt-override");
    expect(within(row).getByText("Prompt override")).toBeInTheDocument();
    expect(within(row).getByText("Project")).toBeInTheDocument();
    const trigger = within(row).getByRole("button");
    expect(trigger).toHaveTextContent("First line of the project prompt");
    await userEvent.hover(trigger);
    const tooltip = await screen.findByRole("tooltip");
    expect(tooltip).toHaveTextContent("First line of the project prompt");
    expect(tooltip).toHaveTextContent("Second line");
    expect(tooltip).toHaveTextContent("Third line");
    expect(tooltip).not.toHaveTextContent("Fourth line");
    await userEvent.unhover(trigger);
  });

  it("falls back to the user-scope override when the project has none", async () => {
    mockPromptOverrideGets(undefined, { workerPromptOverride: "user prompt for the worker" });
    renderWithQuery(<SessionInspector session={session([])} />);

    const row = await screen.findByTestId("inspector-prompt-override");
    expect(within(row).getByText("User")).toBeInTheDocument();
    expect(within(row).getByRole("button")).toHaveTextContent("user prompt for the worker");
  });

  it("shows Default when nothing is set and reads the orchestrator field for an orchestrator", async () => {
    mockPromptOverrideGets(undefined, undefined);
    const { unmount } = renderWithQuery(<SessionInspector session={session([])} />);
    expect(await within(promptRow()).findByText("Default")).toBeInTheDocument();
    unmount();

    mockPromptOverrideGets(
      { workerPromptOverride: "project worker", orchestratorPromptOverride: "project orchestrator prompt" },
      { workerPromptOverride: "user worker", orchestratorPromptOverride: "user orchestrator prompt" },
    );
    renderWithQuery(<SessionInspector session={session([], { kind: "orchestrator" })} />);

    const row = await screen.findByTestId("inspector-prompt-override");
    expect(within(row).getByText("Project")).toBeInTheDocument();
    expect(within(row).getByRole("button")).toHaveTextContent("project orchestrator prompt");
  });
});
