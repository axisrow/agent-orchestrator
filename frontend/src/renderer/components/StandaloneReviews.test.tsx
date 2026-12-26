import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { StandaloneReviews } from "./StandaloneReviews";

const api = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn() }));
vi.mock("../lib/api-client", () => ({ apiClient: api, apiErrorMessage: String }));

it("submits only the PR URL and separates internal approval from a GitHub comment", async () => {
	const prUrl = "https://github.com/o/r/pull/42";
	api.GET.mockResolvedValue({ data: { jobs: [
		{ phase: "complete", baseSha: "base1", run: { id: "run1", prUrl, targetSha: "head1", verdict: "approved", publishState: "published", githubReviewState: "COMMENTED" } },
		{ phase: "complete", baseSha: "base2", routing: "blocked: verify original thread", run: { id: "run2", targetSha: "head2", verdict: "changes_requested", findings: [{ path: "a.go", line: 4, body: "handle error" }] } },
	] } });
	api.POST.mockResolvedValue({ data: {} });
	render(<QueryClientProvider client={new QueryClient()}><StandaloneReviews /></QueryClientProvider>);
	fireEvent.click(screen.getByText("Standalone PR reviews"));
	expect(await screen.findByText(/approved.*GitHub published.*COMMENTED/)).toBeTruthy();
	expect(screen.getByText(/base1.*head1.*run1/)).toBeTruthy();
	expect(screen.getByText(/blocked: verify original thread/)).toBeTruthy();
	expect(screen.getByText(/a.go:4.*handle error/)).toBeTruthy();
	fireEvent.change(screen.getByPlaceholderText("GitHub pull request URL"), { target: { value: prUrl } });
	fireEvent.click(screen.getByRole("button", { name: "Review and publish" }));
	await waitFor(() => expect(api.POST).toHaveBeenCalledWith("/api/v1/reviews/standalone", { body: { prUrl } }));
	expect(api.POST).toHaveBeenCalledTimes(1);
	await waitFor(() => expect((screen.getByPlaceholderText("GitHub pull request URL") as HTMLInputElement).value).toBe(""));
	fireEvent.click(screen.getByText(/Use reviewer settings/));
	fireEvent.change(screen.getByLabelText(/Use reviewer settings/), { target: { value: "matching" } });
	fireEvent.change(screen.getByPlaceholderText("GitHub pull request URL"), { target: { value: prUrl } });
	fireEvent.click(screen.getByRole("button", { name: "Review and publish" }));
	await waitFor(() => expect(api.POST).toHaveBeenLastCalledWith("/api/v1/reviews/standalone", { body: { prUrl, projectId: "matching" } }));
});
