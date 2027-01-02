import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { useUiStore } from "../stores/ui-store";
import type { WorkspaceSummary } from "../types/workspace";

const routeMocks = vi.hoisted(() => ({
	createProjectFlowProps: null as null | {
		existingProjectPaths?: readonly string[];
		onOpenExistingProject?: (path: string) => void | Promise<void>;
		sourceSignal?: { source: string; nonce: number } | null;
	},
	navigate: vi.fn(),
	getReviewQueue: vi.fn(),
	postReview: vi.fn(),
	workspaces: [] as WorkspaceSummary[],
	requirements: [] as Array<{ id: string; label: string; satisfied: boolean; required: boolean; detail: string }>,
	authRequirement: undefined as { id: string; label: string; satisfied: boolean; required: boolean; detail: string } | undefined,
	startGitHubAuth: vi.fn(),
	markAutoLoginOffered: vi.fn(),
	closeTerminal: vi.fn(),
	cloudEnabled: false,
}));

vi.mock("@tanstack/react-router", async (importOriginal) => ({
	...(await importOriginal<typeof import("@tanstack/react-router")>()),
	useNavigate: () => routeMocks.navigate,
}));

vi.mock("../lib/api-client", async (importOriginal) => {
	const actual = await importOriginal<typeof import("../lib/api-client")>();
	return { ...actual, apiClient: { ...actual.apiClient, GET: routeMocks.getReviewQueue, POST: routeMocks.postReview } };
});

vi.mock("../hooks/useWorkspaceQuery", () => ({
	useWorkspaceQuery: () => ({ data: routeMocks.workspaces, isSuccess: true }),
}));

vi.mock("../hooks/useCloudGate", () => ({
	useCloudGate: () => ({ cloudEnabled: routeMocks.cloudEnabled }),
}));

vi.mock("../hooks/useSystemRequirementsGate", () => ({
	useSystemRequirementsGate: () => ({ blocked: false, requirements: routeMocks.requirements, query: { refetch: vi.fn() } }),
	useGitHubAuthRequirement: () => ({ data: routeMocks.authRequirement, isFetching: false, refetch: vi.fn() }),
	useGitHubAuthAutoLoginOffered: () => ({ offered: false, markOffered: routeMocks.markAutoLoginOffered }),
	useGitHubAuthTerminal: () => ({ data: null, clear: vi.fn() }),
	useStartGitHubAuthTerminal: () => ({ mutate: routeMocks.startGitHubAuth, isPending: false, isError: false }),
}));

vi.mock("../hooks/useShellTerminals", () => ({
	useCloseShellTerminal: () => ({ mutate: routeMocks.closeTerminal }),
}));

vi.mock("../lib/shell-context", () => ({
	useShell: () => ({
		daemonStatus: { state: "ready" },
		workspaceStartupState: "ready",
		cloneProject: vi.fn(),
		createProject: vi.fn(),
		initializeProjectRepository: vi.fn(),
	}),
	useShellMaybe: () => ({ daemonStatus: { state: "ready" } }),
}));

vi.mock("../components/CreateProjectFlow", () => ({
	CreateProjectFlow: (props: NonNullable<typeof routeMocks.createProjectFlowProps>) => {
		routeMocks.createProjectFlowProps = props;
		return null;
	},
}));

import { HomePage } from "../components/HomePage";

beforeEach(() => {
	useUiStore.setState({ developerMode: false, newTaskRequest: null });
	routeMocks.navigate.mockReset();
	routeMocks.getReviewQueue.mockReset().mockResolvedValue({ data: { isolatedLaunchConfigured: true, projectSettingsSupported: true, jobs: [] } });
	routeMocks.postReview.mockReset().mockResolvedValue({ data: { jobs: [] } });
	routeMocks.workspaces = [];
	routeMocks.createProjectFlowProps = null;
	routeMocks.requirements = [];
	routeMocks.authRequirement = undefined;
	routeMocks.startGitHubAuth.mockReset();
	routeMocks.markAutoLoginOffered.mockReset();
	routeMocks.closeTerminal.mockReset();
	routeMocks.cloudEnabled = false;
});

describe("shell index route", () => {
	it("shows the home actions when no projects exist", () => {
		render(<HomePage />);

		expect(screen.getByText("Get started")).toBeInTheDocument();
		expect(screen.queryByText("Jump back right in")).not.toBeInTheDocument();
		expect(screen.getByRole("button", { name: "Clone a repo" })).toBeInTheDocument();
		expect(screen.getByRole("button", { name: "Open a local folder" })).toBeInTheDocument();
		expect(screen.getByRole("button", { name: "Open a workspace" })).toBeInTheDocument();
		expect(screen.getByRole("button", { name: "Connect to a remote host" })).toBeEnabled();
		expect(screen.queryByRole("button", { name: "Clone to the cloud" })).not.toBeInTheDocument();
		expect(routeMocks.navigate).not.toHaveBeenCalled();
	});

	it("requests a standalone review from Home with an empty registry", async () => {
		const url = "https://github.com/fork/repo/pull/42";
		render(<QueryClientProvider client={new QueryClient()}><HomePage /></QueryClientProvider>);
		fireEvent.click(screen.getByText("Standalone PR reviews"));
		fireEvent.change(await screen.findByLabelText("GitHub pull request URL"), { target: { value: url } });
		const button = screen.getByRole("button", { name: "Review and comment" });
		await waitFor(() => expect(button).toBeEnabled());
		fireEvent.click(button);
		await waitFor(() => expect(routeMocks.postReview).toHaveBeenCalledExactlyOnceWith("/api/v1/reviews/standalone", { body: { prUrl: url }, redirect: "error" }));
		expect(routeMocks.navigate).not.toHaveBeenCalled();
		expect(routeMocks.startGitHubAuth).not.toHaveBeenCalled();
	});

	it.each([false, true])("opens the actual SSH dialog as fourth action (existing projects: %s)", (hasProjects) => {
		if (hasProjects) {
			routeMocks.workspaces = [
				{ id: "proj-1", name: "Project One", kind: "single_repo", path: "/repo/project-one", sessions: [] },
			];
		}
		const previous = window.ao;
		const readSshHost = vi.fn(async () => null);
		try {
			window.ao = { ...previous!, readSshHost };
			render(<HomePage />);
			const remote = screen.getByRole("button", { name: "Connect to a remote host" });
			expect(remote).toBeEnabled();
			expect(Array.from(remote.parentElement!.children).indexOf(remote)).toBe(3);
			fireEvent.click(remote);
			expect(screen.getByRole("dialog", { name: "Connect to a remote host" })).toBeVisible();
			expect(screen.getByLabelText("Host")).toHaveValue("127.0.0.1");
			expect(screen.getByLabelText("Port")).toHaveValue(22);
			expect(screen.getByLabelText("User")).toBeEnabled();
			expect(readSshHost).not.toHaveBeenCalled();
			expect(routeMocks.navigate).not.toHaveBeenCalled();
			fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
			expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
		} finally {
			window.ao = previous;
		}
	});

	it.each([
		["Clone a repo", "clone"],
		["Open a local folder", "local"],
		["Open a workspace", "workspace"],
	])("preserves the %s action", (name, source) => {
		render(<HomePage />);
		fireEvent.click(screen.getByRole("button", { name }));
		expect(routeMocks.createProjectFlowProps?.sourceSignal?.source).toBe(source);
	});

	it("shows cloud project creation when Developer Mode and Cloud are enabled", () => {
		useUiStore.setState({ developerMode: true });
		routeMocks.cloudEnabled = true;
		render(<HomePage />);

		expect(screen.getByRole("button", { name: "Connect to a remote host" })).toBeEnabled();
		fireEvent.click(screen.getByRole("button", { name: "Clone to the cloud" }));
		expect(routeMocks.createProjectFlowProps?.sourceSignal?.source).toBe("cloud");
	});

	it("renders the home page instead of redirecting to a scratch board when projects exist", async () => {
		useUiStore.setState({ developerMode: true });
		routeMocks.cloudEnabled = true;
		routeMocks.workspaces = [
			{
				id: "scratch",
				name: "Scratch",
				kind: "scratch",
				path: "/home/me/.ao/scratch/default",
				sessions: [],
			},
		];

		render(<HomePage />);

		expect(screen.getByText("Jump back right in")).toBeInTheDocument();
		expect(screen.getByRole("button", { name: "Clone to the cloud" })).toBeInTheDocument();
		expect(screen.getByRole("button", { name: "Connect to a remote host" })).toBeEnabled();
		fireEvent.click(screen.getByRole("button", { name: "Clone to the cloud" }));
		expect(routeMocks.createProjectFlowProps?.sourceSignal?.source).toBe("cloud");
		expect(screen.queryByRole("button", { name: "Connect mobile" })).not.toBeInTheDocument();
		expect(routeMocks.navigate).not.toHaveBeenCalled();
	});

	it("surfaces missing GitHub authentication on the seeded first-run home page", () => {
		routeMocks.workspaces = [
			{ id: "scratch", name: "Scratch", kind: "scratch", path: "/scratch", sessions: [] },
		];
		routeMocks.requirements = [
			{ id: "gh", label: "gh", satisfied: true, required: false, detail: "/usr/bin/gh" },
		];
		routeMocks.authRequirement = { id: "github-auth", label: "GitHub access", satisfied: false, required: false, detail: "Sign in." };

		render(<HomePage />);

		expect(screen.getByText("Connect GitHub for pull requests")).toBeInTheDocument();
		expect(screen.getByRole("button", { name: "Sign in with GitHub" })).toBeInTheDocument();
		expect(
			screen.getByRole("button", { name: /Scratch/ }).compareDocumentPosition(
				screen.getByText("Connect GitHub for pull requests"),
			) & Node.DOCUMENT_POSITION_FOLLOWING,
		).toBeTruthy();
	});

	it("opens a project from the recent-project list", async () => {
		routeMocks.workspaces = [
			{ id: "scratch", name: "Scratch", kind: "scratch", path: "/scratch", sessions: [] },
			{ id: "proj-1", name: "Project One", kind: "single_repo", path: "/repo/project-one", sessions: [] },
		];

		render(<HomePage />);

		fireEvent.click(screen.getByRole("button", { name: /Project One/ }));
		expect(routeMocks.navigate).toHaveBeenCalledWith({
			to: "/projects/$projectId",
			params: { projectId: "proj-1" },
		});
	});

	it("opens an already registered path from the import flow", async () => {
		routeMocks.workspaces = [
			{ id: "proj-1", name: "Project One", kind: "single_repo", path: "/repo/project-one", sessions: [] },
		];

		render(<HomePage />);

		expect(routeMocks.createProjectFlowProps?.existingProjectPaths).toEqual(["/repo/project-one"]);
		await act(async () => routeMocks.createProjectFlowProps?.onOpenExistingProject?.("/repo/project-one"));
		expect(routeMocks.navigate).toHaveBeenCalledWith({
			to: "/projects/$projectId",
			params: { projectId: "proj-1" },
		});
	});

	it("shows only the first three projects", () => {
		routeMocks.workspaces = [
			{ id: "proj-1", name: "Project One", kind: "single_repo", path: "/repo/project-one", sessions: [] },
			{ id: "proj-2", name: "Project Two", kind: "single_repo", path: "/repo/project-two", sessions: [] },
			{ id: "proj-3", name: "Project Three", kind: "single_repo", path: "/repo/project-three", sessions: [] },
			{ id: "proj-4", name: "Project Four", kind: "single_repo", path: "/repo/project-four", sessions: [] },
		];

		render(<HomePage />);

		expect(screen.getByRole("button", { name: /Project One/ })).toBeInTheDocument();
		expect(screen.getByRole("button", { name: /Project Three/ })).toBeInTheDocument();
		expect(screen.queryByRole("button", { name: /Project Four/ })).not.toBeInTheDocument();
	});
});
