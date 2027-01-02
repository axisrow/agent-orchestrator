import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, expect, it, vi } from "vitest";
import { aoBridge } from "../lib/bridge";
import { connectHost, connectedHosts, disconnectHost } from "../lib/host-clients";
import { useUiStore } from "../stores/ui-store";
import { StandaloneReviews } from "./StandaloneReviews";

const api = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn() }));
vi.mock("../lib/api-client", () => ({ apiClient: api, apiErrorMessage: String }));

afterEach(async () => {
	useUiStore.setState({ developerMode: false, remoteHosts: false });
	for (const host of connectedHosts()) await disconnectHost(host);
	vi.unstubAllGlobals();
	vi.restoreAllMocks();
	vi.clearAllMocks();
});

it("sends just the URL to the selected secure host and never falls back after disconnect", async () => {
	useUiStore.setState({ developerMode: true, remoteHosts: true });
	vi.spyOn(aoBridge.remotes, "connect").mockImplementation(async (url) => ({
		hostId: url, url, label: url.startsWith("https:") ? "Review box" : "Plain HTTP", base: "http://127.0.0.1:4500/proxy",
	}));
	vi.spyOn(aoBridge.remotes, "disconnect").mockResolvedValue(undefined);
	await connectHost("http://plain.test");
	await connectHost("https://box.test");
	const posts: unknown[] = [];
	const prUrl = "https://github.com/o/r/pull/42";
	const remote = vi.fn(async (request: Request) => {
		expect(request.url).toBe("http://127.0.0.1:4500/proxy/api/v1/reviews/standalone");
		if (request.method === "POST") posts.push(await request.json());
		return Response.json({ isolatedLaunchConfigured: true, jobs: [
			{ phase: "complete", baseSha: "base", run: { id: "remote-run", prUrl, targetSha: "head" } },
		] });
	});
	vi.stubGlobal("fetch", remote);
	api.GET.mockResolvedValue({ data: { isolatedLaunchConfigured: false, jobs: [] } });
	render(<QueryClientProvider client={new QueryClient()}><StandaloneReviews /></QueryClientProvider>);
	await userEvent.click(screen.getByText("Standalone PR reviews"));
	expect(await screen.findByRole("alert")).toHaveTextContent("Debian");
	expect(screen.getByRole("button", { name: "Review and comment" })).toBeDisabled();
	expect(remote).not.toHaveBeenCalled();
	await userEvent.click(screen.getByRole("button", { name: "Host" }));
	expect(screen.queryByText("Plain HTTP")).toBeNull();
	await userEvent.click(await screen.findByText("Review box"));
	expect(await screen.findByText(/base.*head.*remote-run/)).toBeTruthy();
	fireEvent.change(screen.getByLabelText("GitHub pull request URL"), { target: { value: prUrl } });
	await userEvent.click(screen.getByRole("button", { name: "Review and comment" }));
	await waitFor(() => expect(posts).toEqual([{ prUrl }]));
	await act(async () => { await disconnectHost("https://box.test"); });
	expect(screen.getByRole("alert")).toHaveTextContent("Host is offline");
	expect(screen.queryByLabelText("GitHub pull request URL")).toBeNull();
	expect(screen.queryByText(/remote-run/)).toBeNull();
	expect(api.GET).toHaveBeenCalledTimes(1);
	expect(api.POST).not.toHaveBeenCalled();
});

it("blocks review requests to older daemons even on form submit", async () => {
	api.GET.mockResolvedValue({ data: { jobs: [] } });
	render(<QueryClientProvider client={new QueryClient()}><StandaloneReviews /></QueryClientProvider>);
	await userEvent.click(screen.getByText("Standalone PR reviews"));
	expect(await screen.findByRole("alert")).toHaveTextContent("Update AO");
	const input = screen.getByLabelText("GitHub pull request URL");
	fireEvent.change(input, { target: { value: "https://github.com/o/r/pull/42" } });
	fireEvent.submit(input.closest("form")!);
	expect(api.POST).not.toHaveBeenCalled();
});

it("rechecks isolation before sending the URL after a daemon change", async () => {
	api.GET.mockResolvedValueOnce({ data: { isolatedLaunchConfigured: true, jobs: [] } })
		.mockResolvedValue({ data: { jobs: [] } });
	render(<QueryClientProvider client={new QueryClient()}><StandaloneReviews /></QueryClientProvider>);
	await userEvent.click(screen.getByText("Standalone PR reviews"));
	fireEvent.change(screen.getByLabelText("GitHub pull request URL"), { target: { value: "https://github.com/o/r/pull/42" } });
	const button = screen.getByRole("button", { name: "Review and comment" });
	await waitFor(() => expect(button).toBeEnabled());
	await userEvent.click(button);
	expect(await screen.findByRole("alert")).toHaveTextContent("Update AO");
	expect(api.POST).not.toHaveBeenCalled();
});

it("submits only the PR URL and separates internal approval from a GitHub comment", async () => {
	const prUrl = "https://github.com/o/r/pull/42";
	api.GET.mockResolvedValue({ data: { isolatedLaunchConfigured: true, jobs: [
		{ phase: "complete", baseSha: "base1", githubCommentId: "123", githubCommentUrl: prUrl + "#issuecomment-123", run: { id: "run1", prUrl, targetSha: "head1", verdict: "approved", publishState: "published" } },
		{ phase: "complete", baseSha: "base2", routing: "blocked: verify original thread", run: { id: "run2", targetSha: "head2", verdict: "changes_requested", findings: [{ path: "a.go", line: 4, body: "handle error" }] } },
	] } });
	api.POST.mockResolvedValue({ data: {} });
	render(<QueryClientProvider client={new QueryClient()}><StandaloneReviews /></QueryClientProvider>);
	fireEvent.click(screen.getByText("Standalone PR reviews"));
	expect(await screen.findByText(/approved.*GitHub published/)).toBeTruthy();
	expect(screen.getByRole("link", { name: "PR comment #123" }).getAttribute("href")).toBe(prUrl + "#issuecomment-123");
	expect(screen.queryByText(/APPROVED|COMMENTED/)).toBeNull();
	expect(screen.getByText(/base1.*head1.*run1/)).toBeTruthy();
	expect(screen.getByText(/blocked: verify original thread/)).toBeTruthy();
	expect(screen.getByText(/a.go:4.*handle error/)).toBeTruthy();
	fireEvent.change(screen.getByLabelText("GitHub pull request URL"), { target: { value: prUrl } });
	fireEvent.click(screen.getByRole("button", { name: "Review and comment" }));
	await waitFor(() => expect(api.POST).toHaveBeenCalledWith("/api/v1/reviews/standalone", { body: { prUrl }, redirect: "error" }));
	expect(api.POST).toHaveBeenCalledTimes(1);
});

it("shows sign-in guidance when the daemon rejects a request", async () => {
	api.GET.mockResolvedValue({ data: { isolatedLaunchConfigured: true, jobs: [] } });
	api.POST.mockResolvedValue({ error: "GitHub sign-in required. Run gh auth login." });
	render(<QueryClientProvider client={new QueryClient()}><StandaloneReviews /></QueryClientProvider>);
	fireEvent.click(screen.getByText("Standalone PR reviews"));
	fireEvent.change(await screen.findByLabelText("GitHub pull request URL"), { target: { value: "https://github.com/o/r/pull/42" } });
	await waitFor(() => expect(screen.getByRole("button", { name: "Review and comment" })).toBeEnabled());
	fireEvent.click(screen.getByRole("button", { name: "Review and comment" }));
	expect((await screen.findByRole("alert")).textContent).toContain("gh auth login");
});

it("sends @aomate full review only for the opted-in PR and shows shadow mode", async () => {
	const prUrl = "https://github.com/axisrow/agent-orchestrator/pull/42";
	api.GET.mockResolvedValue({
		data: {
			isolatedLaunchConfigured: true,
			bot: { enabled: true, repository: "axisrow/agent-orchestrator", automatic: false, publish: false },
			jobs: [],
		},
	});
	api.POST.mockResolvedValue({ data: {} });
	render(
		<QueryClientProvider client={new QueryClient()}>
			<StandaloneReviews />
		</QueryClientProvider>,
	);
	fireEvent.click(screen.getByText("Standalone PR reviews"));
	await screen.findByText(/Local results only/);
	expect(screen.getByText(/AO Mate · axisrow/)).toBeTruthy();
	expect(screen.queryByText("@aomate full review")).toBeNull();
	fireEvent.change(screen.getByLabelText("GitHub pull request URL"), { target: { value: prUrl } });
	expect(screen.queryByText("@ao review")).toBeNull();
	for (const command of ["review", "pause", "resume"]) expect(screen.getByText(`@aomate ${command}`)).toBeTruthy();
	fireEvent.click(screen.getByText("@aomate full review"));
	await waitFor(() =>
		expect(api.POST).toHaveBeenLastCalledWith("/api/v1/reviews/standalone", {
			redirect: "error",
			body: { prUrl, botCommand: "full review" },
		}),
	);
});

it("shows the pause status and resumes the exact saved PR", async () => {
	const prUrl = "https://github.com/axisrow/agent-orchestrator/pull/43";
	api.GET.mockResolvedValue({
		data: {
			isolatedLaunchConfigured: true,
			bot: { enabled: true, repository: "axisrow/agent-orchestrator", automatic: true, publish: false, paused: [prUrl] },
			jobs: [],
		},
	});
	api.POST.mockResolvedValue({ data: {} });
	render(
		<QueryClientProvider client={new QueryClient()}>
			<StandaloneReviews />
		</QueryClientProvider>,
	);
	fireEvent.click(screen.getByText("Standalone PR reviews"));
	expect(await screen.findByText(`Paused · ${prUrl}`)).toBeTruthy();
	fireEvent.click(screen.getByRole("button", { name: "@aomate resume" }));
	await waitFor(() =>
		expect(api.POST).toHaveBeenLastCalledWith("/api/v1/reviews/standalone", {
			redirect: "error",
			body: { prUrl, botCommand: "resume" },
		}),
	);
});

it.each(["missing", "disabled", "publishing", "unconfined"])(
	"does not submit a cached AO Mate request when the selected host becomes %s",
	async (state) => {
		const repository = "axisrow/agent-orchestrator";
		const bot = { enabled: true, repository, automatic: false, publish: false };
		api.GET.mockResolvedValueOnce({ data: { isolatedLaunchConfigured: true, bot, jobs: [] } })
			.mockResolvedValue({ data: {
				isolatedLaunchConfigured: state !== "unconfined",
				bot: state === "missing" ? undefined : { ...bot, enabled: state !== "disabled", publish: state === "publishing" },
				jobs: [],
			} });
		render(<QueryClientProvider client={new QueryClient()}><StandaloneReviews /></QueryClientProvider>);
		fireEvent.click(screen.getByText("Standalone PR reviews"));
		await screen.findByText(/Local results only/);
		fireEvent.change(screen.getByLabelText("GitHub pull request URL"), { target: { value: `https://github.com/${repository}/pull/42` } });
		fireEvent.click(screen.getByRole("button", { name: "@aomate review" }));
		expect(await screen.findByRole("alert")).toHaveTextContent(state === "unconfined" ? "Debian" : "Review settings changed");
		expect(api.POST).not.toHaveBeenCalled();
	},
);

it("requests explicit project settings only through the dedicated selected-host route", async () => {
	const prUrl = "https://github.com/o/r/pull/42";
	api.GET.mockResolvedValue({ data: { isolatedLaunchConfigured: true, projectSettingsSupported: true, jobs: [
		{ phase: "complete", baseSha: "base", model: "model-fixture", effort: "low", run: { id: "run", prUrl, targetSha: "head" } },
	] } });
	api.POST.mockResolvedValue({ data: {} });
	render(<QueryClientProvider client={new QueryClient()}><StandaloneReviews /></QueryClientProvider>);
	fireEvent.click(screen.getByText("Standalone PR reviews"));
	expect(await screen.findByText(/model-fixture.*low/)).toBeTruthy();
	fireEvent.click(screen.getByText(/Use reviewer settings/));
	fireEvent.change(screen.getByLabelText(/Use reviewer settings/), { target: { value: "matching" } });
	fireEvent.change(screen.getByLabelText("GitHub pull request URL"), { target: { value: prUrl } });
	fireEvent.click(screen.getByRole("button", { name: "Review and comment" }));
	await waitFor(() => expect(api.POST).toHaveBeenCalledExactlyOnceWith("/api/v1/reviews/standalone/project", { body: { prUrl, projectId: "matching" }, redirect: "error" }));
	await waitFor(() => expect(screen.getByLabelText(/Use reviewer settings/)).toHaveValue(""));
});

it("never silently drops an explicit project when the daemon loses support", async () => {
	api.GET.mockResolvedValueOnce({ data: { isolatedLaunchConfigured: true, projectSettingsSupported: true, jobs: [] } })
		.mockResolvedValue({ data: { isolatedLaunchConfigured: true, jobs: [] } });
	render(<QueryClientProvider client={new QueryClient()}><StandaloneReviews /></QueryClientProvider>);
	fireEvent.click(screen.getByText("Standalone PR reviews"));
	fireEvent.click(await screen.findByText(/Use reviewer settings/));
	fireEvent.change(screen.getByLabelText(/Use reviewer settings/), { target: { value: "matching" } });
	fireEvent.change(screen.getByLabelText("GitHub pull request URL"), { target: { value: "https://github.com/o/r/pull/42" } });
	fireEvent.click(screen.getByRole("button", { name: "Review and comment" }));
	expect(await screen.findByRole("alert")).toHaveTextContent("Update AO");
	expect(api.POST).not.toHaveBeenCalled();
	expect(screen.getByLabelText(/Use reviewer settings/)).toHaveValue("matching");
});

it("does not retry the ordinary endpoint if the explicit route disappears after the capability check", async () => {
	const prUrl = "https://github.com/o/r/pull/42";
	api.GET.mockResolvedValue({ data: { isolatedLaunchConfigured: true, projectSettingsSupported: true, jobs: [] } });
	api.POST.mockResolvedValue({ error: "404 fixture" });
	render(<QueryClientProvider client={new QueryClient()}><StandaloneReviews /></QueryClientProvider>);
	fireEvent.click(screen.getByText("Standalone PR reviews"));
	fireEvent.click(await screen.findByText(/Use reviewer settings/));
	fireEvent.change(screen.getByLabelText(/Use reviewer settings/), { target: { value: "matching" } });
	fireEvent.change(screen.getByLabelText("GitHub pull request URL"), { target: { value: prUrl } });
	fireEvent.click(screen.getByRole("button", { name: "Review and comment" }));
	expect(await screen.findByRole("alert")).toHaveTextContent("404 fixture");
	expect(api.POST).toHaveBeenCalledExactlyOnceWith("/api/v1/reviews/standalone/project", { body: { prUrl, projectId: "matching" }, redirect: "error" });
});

it("requires clearing the explicit project before an AO Mate pilot command", async () => {
	const bot = { enabled: true, repository: "axisrow/agent-orchestrator", automatic: false, publish: false };
	api.GET.mockResolvedValue({ data: { isolatedLaunchConfigured: true, projectSettingsSupported: true, bot, jobs: [] } });
	api.POST.mockResolvedValue({ data: {} });
	render(<QueryClientProvider client={new QueryClient()}><StandaloneReviews /></QueryClientProvider>);
	fireEvent.click(screen.getByText("Standalone PR reviews"));
	fireEvent.click(await screen.findByText(/Use reviewer settings/));
	fireEvent.change(screen.getByLabelText(/Use reviewer settings/), { target: { value: "matching" } });
	const prUrl = "https://github.com/axisrow/agent-orchestrator/pull/42";
	fireEvent.change(screen.getByLabelText("GitHub pull request URL"), { target: { value: prUrl } });
	const button = screen.getByRole("button", { name: "@aomate review" });
	expect(button).toBeDisabled();
	expect(screen.getByRole("alert")).toHaveTextContent("Clear the project");
	fireEvent.submit(button.closest("form")!);
	expect(api.POST).not.toHaveBeenCalled();
	fireEvent.change(screen.getByLabelText(/Use reviewer settings/), { target: { value: "" } });
	expect(button).toBeEnabled();
	fireEvent.click(button);
	await waitFor(() => expect(api.POST).toHaveBeenCalledExactlyOnceWith("/api/v1/reviews/standalone", { body: { prUrl, botCommand: "review" }, redirect: "error" }));
});
