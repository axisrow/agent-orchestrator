import { act, render, screen } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import type { SessionPRSummary } from "../hooks/useSessionScmSummary";
import { appI18n } from "../i18n";
import { useLocaleStore } from "../stores/locale-store";
import { PRCardStatusSummary, PRSummaryMeta, PRSummaryParts } from "./PRSummaryDisplay";

const summary = (overrides: Partial<SessionPRSummary> = {}): SessionPRSummary => ({
	url: "https://github.com/acme/repo/pull/7",
	htmlUrl: "https://github.com/acme/repo/pull/7",
	number: 7,
	title: "Fix dashboard",
	state: "open",
	provider: "github",
	repo: "acme/repo",
	author: "ada",
	authorAvatarUrl: "https://avatars.githubusercontent.com/u/123?v=4",
	sourceBranch: "fix/dashboard",
	targetBranch: "main",
	headSha: "abc123",
	additions: 10,
	deletions: 3,
	changedFiles: 2,
	ci: { autoInjectCI: true, state: "passing", failingChecks: [] },
	review: { decision: "approved", hasUnresolvedHumanComments: false, unresolvedBy: [] },
	mergeability: { state: "mergeable", reasons: [], prUrl: "https://github.com/acme/repo/pull/7" },
	// Fresh stamps: these fixtures depict a live PR, and stale facts would
	// downgrade its green merge verdict to the stale badge (#338).
	updatedAt: new Date().toISOString(),
	observedAt: new Date().toISOString(),
	ciObservedAt: new Date().toISOString(),
	reviewObservedAt: new Date().toISOString(),
	...overrides,
});

describe("PRSummaryParts", () => {
	it("ticks the reliable CI observation time and keeps the link name", () => {
		vi.useFakeTimers();
		try {
			vi.setSystemTime(new Date("2026-10-01T00:00:40Z"));
			const pr = summary({ ci: { autoInjectCI: true, state: "pending", failingChecks: [] }, ciPendingSince: "2026-10-01T00:00:00Z", ciObservedAt: "2026-10-01T00:00:19Z" });
			const { rerender } = render(<PRCardStatusSummary pr={pr} />);
			expect(screen.getByText("· 40s")).toBeInTheDocument();
			expect(screen.getByRole("link", { name: "Checks running" })).toBeInTheDocument();
			act(() => vi.advanceTimersByTime(20_000));
			expect(screen.getByText("· 1m 00s")).toBeInTheDocument();
			act(() => vi.advanceTimersByTime(1_000));
			expect(screen.getByText("· 1m 01s")).toBeInTheDocument();
			rerender(<PRCardStatusSummary pr={{ ...pr, ciPendingSince: undefined }} />);
			expect(screen.getByText("· Time unavailable")).toBeInTheDocument();
		} finally { vi.useRealTimers(); }
	});

	it("links GitHub authors and successful checks to their provider pages", () => {
		render(
			<>
				<PRSummaryMeta pr={summary()} />
				<PRCardStatusSummary pr={summary()} />
			</>,
		);

		expect(screen.getByRole("link", { name: "ada" })).toHaveAttribute("href", "https://github.com/ada");
		expect(screen.getByRole("link", { name: "ada" }).querySelector("img")).toHaveAttribute(
			"src",
			"https://avatars.githubusercontent.com/u/123?v=4",
		);
		expect(screen.getByRole("link", { name: "Checks passing" })).toHaveAttribute(
			"href",
			"https://github.com/acme/repo/pull/7/checks",
		);
	});

	it("names the person behind a PR AO's GitHub App opened instead of the bot", () => {
		const { rerender } = render(
			<PRSummaryMeta
				pr={summary({
					author: "ao-by-untrivial",
					authorAvatarUrl: undefined,
					openedBy: { name: "Ada Lovelace", githubLogin: "ada", avatarUrl: "https://avatars.githubusercontent.com/u/9?v=4" },
				})}
			/>,
		);
		expect(screen.getByRole("link", { name: "ada" })).toHaveAttribute("href", "https://github.com/ada");
		expect(screen.getByText("via AO")).toBeInTheDocument();
		expect(screen.queryByText("ao-by-untrivial")).not.toBeInTheDocument();

		// Without a connected GitHub account, the AO name shows, unlinked.
		rerender(<PRSummaryMeta pr={summary({ author: "ao-by-untrivial[bot]", openedBy: { name: "Ada Lovelace" } })} />);
		expect(screen.getByText("Ada Lovelace")).toBeInTheDocument();
		expect(screen.queryByRole("link", { name: /Ada/ })).not.toBeInTheDocument();
		expect(screen.queryByText(/ao-by-untrivial/)).not.toBeInTheDocument();
	});

	it("keeps running checks visible beneath a higher-priority review blocker, spinning in the validating tone", () => {
		const { container } = render(
			<PRCardStatusSummary
				pr={summary({
					ci: { autoInjectCI: true, state: "pending", failingChecks: [] },
					review: { decision: "review_required", hasUnresolvedHumanComments: false, unresolvedBy: [] },
					mergeability: {
						state: "blocked",
						reasons: ["review_required"],
						prUrl: "https://github.com/acme/repo/pull/7",
					},
				})}
			/>,
		);

		expect(screen.getByText("Review status")).toBeInTheDocument();
		expect(screen.getByText("Required review not submitted")).toBeInTheDocument();
		expect(screen.getByRole("link", { name: "Checks running" })).toHaveAttribute(
			"href",
			"https://github.com/acme/repo/pull/7/checks",
		);
		expect(container.querySelector(".motion-safe\\:animate-spin")).toBeInTheDocument();
		expect(container.querySelector(".text-status-validating")).toBeInTheDocument();
		expect(container.querySelector(".text-error")).not.toBeInTheDocument();
	});

	it("optically centers the primary status marker with its text line", () => {
		const { container } = render(<PRCardStatusSummary pr={summary()} />);

		const marker = container.querySelector(".size-dot-sm");
		expect(marker).toHaveClass("size-dot-sm");
		expect(marker).not.toHaveClass("mt-1");
	});

	it("centers a supplied primary action beside the compact status stack", () => {
		const { container } = render(<PRCardStatusSummary action={<button type="button">Merge</button>} pr={summary()} />);

		const action = screen.getByRole("button", { name: "Merge" });
		const supportingStatus = screen.getByRole("link", { name: "Checks passing" });
		expect(action.parentElement).toHaveClass("shrink-0", "self-center");
		expect(action.parentElement?.parentElement).toHaveClass("items-center");
		expect(container.querySelector(".grid")).toContainElement(supportingStatus);
		expect(screen.getByText("Mergeable")).toBeInTheDocument();
	});

	it("renders failing check links with visible error contrast", () => {
		render(
			<PRCardStatusSummary
				pr={summary({
					ci: {
						autoInjectCI: true,
						state: "failing",
						failingChecks: [
							{ name: "renderer-smoke", status: "failed", conclusion: "failure", url: "https://ci/smoke" },
						],
					},
				})}
			/>,
		);

		expect(screen.getByText("Checks failing")).toBeInTheDocument();
		expect(screen.queryByRole("link", { name: "renderer-smoke" })).not.toBeInTheDocument();
	});

	it("states each blocking fact once and keeps the merge verdict to one line (#160)", () => {
		render(
			<PRCardStatusSummary
				pr={summary({
					mergeability: { state: "conflicting", reasons: [], prUrl: "https://github.com/acme/repo/pull/7" },
				})}
			/>,
		);

		expect(screen.getAllByText("Merge conflict")).toHaveLength(1);
		expect(screen.getByText("Checks passing")).toBeInTheDocument();
		// The review row carries the verdict in words, not a column label.
		expect(screen.getByText("Approved")).toBeInTheDocument();
		expect(screen.getByText("Not mergeable yet")).toBeInTheDocument();
		expect(
			screen.queryByText("One approval is sufficient, but the merge conflict still blocks this PR."),
		).not.toBeInTheDocument();
	});

	it("localizes changed-file plurals instead of rebuilding English nouns", async () => {
		await appI18n.changeLanguage("zh-CN");
		useLocaleStore.setState({ locale: "zh-CN" });
		render(<PRSummaryMeta pr={summary({ changedFiles: 2 })} />);
		expect(screen.getByText(/2 个文件/)).toBeInTheDocument();
		await appI18n.changeLanguage("en");
		useLocaleStore.setState({ locale: "en" });
	});

	it("counts overflow from the rendered maxLinks limit", () => {
		render(
			<PRSummaryParts
				interactiveLinks={false}
				maxLinks={2}
				pr={summary({
					ci: {
						autoInjectCI: true,
						state: "failing",
						failingChecks: [
							{ name: "unit", status: "failed", conclusion: "failure", url: "https://checks.example/unit" },
							{ name: "lint", status: "failed", conclusion: "failure", url: "https://checks.example/lint" },
							{ name: "types", status: "failed", conclusion: "failure", url: "https://checks.example/types" },
						],
					},
				})}
			/>,
		);

		expect(screen.getByText("unit")).toBeInTheDocument();
		expect(screen.getByText("lint")).toBeInTheDocument();
		expect(screen.queryByText("types")).not.toBeInTheDocument();
		expect(screen.getByText("+1 check")).toBeInTheDocument();
	});

	it("counts overflow beyond helper-truncated links", () => {
		render(
			<PRSummaryParts
				interactiveLinks={false}
				pr={summary({
					ci: {
						autoInjectCI: true,
						state: "failing",
						failingChecks: [
							{ name: "unit", status: "failed", conclusion: "failure", url: "https://checks.example/unit" },
							{ name: "lint", status: "failed", conclusion: "failure", url: "https://checks.example/lint" },
							{ name: "types", status: "failed", conclusion: "failure", url: "https://checks.example/types" },
							{ name: "build", status: "failed", conclusion: "failure", url: "https://checks.example/build" },
						],
					},
				})}
			/>,
		);

		expect(screen.getByText("unit")).toBeInTheDocument();
		expect(screen.getByText("lint")).toBeInTheDocument();
		expect(screen.getByText("types")).toBeInTheDocument();
		expect(screen.queryByText("build")).not.toBeInTheDocument();
		expect(screen.getByText("+1 check")).toBeInTheDocument();
	});
});
