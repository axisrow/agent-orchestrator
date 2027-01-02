import { describe, expect, it } from "vitest";
import type { SessionPRSummary } from "../hooks/useSessionScmSummary";
import { attentionZone, type PullRequestFacts, type SessionStatus, type WorkspaceSession } from "../types/workspace";
import type { PRReviewState, ReviewRunFacts } from "./session-reviews";
import {
	ciDataStale,
	prBrowserUrl,
	prCanMerge,
	prCardPresentation,
	prDiffSummary,
	prFactsStale,
	PR_FACTS_STALE_MS,
	prStatusRows,
	prSummaryParts,
	sessionPRDisplaySummaries,
} from "./pr-display";

const summary = (overrides: Partial<SessionPRSummary> = {}): SessionPRSummary => ({
	url: "https://github.com/acme/repo/pull/7",
	htmlUrl: "https://github.com/acme/repo/pull/7",
	number: 7,
	title: "Fix dashboard",
	state: "open",
	provider: "github",
	repo: "acme/repo",
	author: "ada",
	sourceBranch: "fix/dashboard",
	targetBranch: "main",
	headSha: "abc123",
	additions: 10,
	deletions: 3,
	changedFiles: 2,
	ci: { autoInjectCI: true, state: "passing", failingChecks: [] },
	review: { decision: "approved", hasUnresolvedHumanComments: false, unresolvedBy: [] },
	mergeability: { state: "mergeable", reasons: [], prUrl: "https://github.com/acme/repo/pull/7" },
	updatedAt: freshIso(),
	observedAt: freshIso(),
	ciObservedAt: freshIso(),
	ciPendingSince: freshIso(),
	reviewObservedAt: freshIso(),
	lastSeenAt: freshIso(),
	...overrides,
});

// Observation stamps default to "just happened" so tests that do not care
// about staleness never trip the CI stale threshold.
const freshIso = () => new Date().toISOString();

const session = (prs: WorkspaceSession["prs"]): WorkspaceSession => ({
	id: "sess-1",
	workspaceId: "ws-1",
	workspaceName: "repo",
	title: "Fix timing",
	provider: "codex",
	branch: "feat/timing",
	status: "review_pending",
	updatedAt: "2026-06-15T12:00:00Z",
	prs,
});

function sessionWith(overrides: Partial<WorkspaceSession> = {}): WorkspaceSession {
	return {
		id: "sess-1",
		workspaceId: "ws-1",
		workspaceName: "my-app",
		title: "fix-bug",
		provider: "claude-code",
		branch: "feat/x",
		status: "working",
		updatedAt: "2026-01-01T00:00:00Z",
		prs: [],
		...overrides,
	};
}

describe("sessionPRDisplaySummaries", () => {
	it("keeps GitHub PR #7 and GitLab MR #7 distinct in the same session", () => {
		// Both providers have a PR/MR numbered 7. Keying by number alone collapses
		// them into one summary (the second wins), hiding the other. Keying by the
		// canonical web URL keeps both visible.
		const githubPR: PullRequestFacts = {
			url: "https://github.com/acme/repo/pull/7",
			number: 7,
			state: "open",
			ci: "passing",
			review: "approved",
			mergeability: "mergeable",
			reviewComments: false,
			updatedAt: "2026-06-15T00:00:00Z",
		};
		const gitlabMR: PullRequestFacts = {
			url: "https://gitlab.com/acme/repo/-/merge_requests/7",
			number: 7,
			state: "open",
			ci: "passing",
			review: "approved",
			mergeability: "mergeable",
			reviewComments: false,
			updatedAt: "2026-06-15T00:00:00Z",
		};
		const session = sessionWith({ prs: [githubPR, gitlabMR] });
		const githubSummary = summary({
			url: "https://github.com/acme/repo/pull/7",
			htmlUrl: "https://github.com/acme/repo/pull/7",
			number: 7,
			provider: "github",
			repo: "acme/repo",
			mergeability: {
				state: "mergeable",
				reasons: [],
				prUrl: "https://github.com/acme/repo/pull/7",
			},
		});
		const gitlabSummary = summary({
			url: "https://gitlab.com/acme/repo/-/merge_requests/7",
			htmlUrl: "https://gitlab.com/acme/repo/-/merge_requests/7",
			number: 7,
			provider: "gitlab",
			repo: "acme/repo",
			mergeability: {
				state: "mergeable",
				reasons: [],
				prUrl: "https://gitlab.com/acme/repo/-/merge_requests/7",
			},
		});

		const result = sessionPRDisplaySummaries(session, [githubSummary, gitlabSummary]);

		// Both summaries appear — not deduped to one.
		expect(result).toHaveLength(2);
		const urls = result.map((r) => r.url).sort();
		expect(urls).toEqual(["https://github.com/acme/repo/pull/7", "https://gitlab.com/acme/repo/-/merge_requests/7"]);
		// Each retains its own provider/repo, no summary is hidden.
		const github = result.find((r) => r.url === "https://github.com/acme/repo/pull/7");
		const gitlab = result.find((r) => r.url === "https://gitlab.com/acme/repo/-/merge_requests/7");
		expect(github?.provider).toBe("github");
		expect(gitlab?.provider).toBe("gitlab");
	});

	it("does not drop summaries whose url is empty, falling back to number:${number}", () => {
		// Two facts with empty urls and distinct numbers must both surface. The
		// fallback key `number:${number}` keeps them distinct within one provider
		// even when the canonical URL is not yet populated.
		const session = sessionWith({
			prs: [
				{
					url: "",
					number: 7,
					state: "open",
					ci: "passing",
					review: "approved",
					mergeability: "mergeable",
					reviewComments: false,
					updatedAt: "2026-06-15T00:00:00Z",
				},
				{
					url: "",
					number: 8,
					state: "open",
					ci: "passing",
					review: "approved",
					mergeability: "mergeable",
					reviewComments: false,
					updatedAt: "2026-06-15T00:00:00Z",
				},
			],
		});
		const summaries: SessionPRSummary[] = [
			summary({
				url: "",
				htmlUrl: undefined,
				number: 7,
			}),
			summary({
				url: "",
				htmlUrl: undefined,
				number: 8,
			}),
		];

		const result = sessionPRDisplaySummaries(session, summaries);

		expect(result.map((r) => r.number).sort((a, b) => a - b)).toEqual([7, 8]);
	});
});

describe("prStatusRows", () => {
	it("shows unavailable checks without a loading indicator when cloud cannot read CI", () => {
		const pr = summary({ ci: { autoInjectCI: true, state: "unknown", failingChecks: [] }, mergeability: {
			state: "mergeable", reasons: ["github_checks_unavailable"], prUrl: "https://github.com/acme/repo/pull/7",
		} });
		const card = prCardPresentation(pr);
		expect(card.statusRows?.find((row) => row.key === "ci")).toMatchObject({ label: "Checks unavailable", breathe: false });
		expect(card.readiness?.label).toBe("Status unavailable");
		expect(card.readiness?.detail).toContain("Checks and Commit statuses read access");
	});
	it("shows a run cancelled with no replacement as settled, not loading", () => {
		const pr = summary({ ci: { autoInjectCI: true, state: "unknown", failingChecks: [
			{ name: "lint", status: "cancelled", conclusion: "cancelled" },
		] } });
		const card = prCardPresentation(pr);
		expect(card.statusRows?.find((row) => row.key === "ci")).toMatchObject({ label: "Checks cancelled", breathe: false });
		expect(card.readiness?.label).toBe("Checks cancelled");
		expect(prStatusRows(pr).find((row) => row.key === "ci")?.value).toBe("Checks cancelled");
	});
	it("shows lost GitHub App access instead of checking merge status", () => {
		const pr = summary({ mergeability: {
			state: "unknown", reasons: ["github_access_lost"], prUrl: "https://github.com/acme/repo/pull/7",
		} });
		const merge = prStatusRows(pr).find((row) => row.key === "merge");
		expect(merge?.value).toBe("Status unavailable");
		expect(prCardPresentation(pr).readiness?.detail).toBe("GitHub access to this repository is unavailable, so merge readiness cannot be checked.");
	});

	it("formats the three PR states without exposing raw unknown", () => {
		const rows = prStatusRows(
			summary({
				ci: { autoInjectCI: true, state: "unknown", failingChecks: [] },
				review: { decision: "none", hasUnresolvedHumanComments: false, unresolvedBy: [] },
				mergeability: { state: "unknown", reasons: [], prUrl: "https://github.com/acme/repo/pull/7" },
			}),
		);

		expect(rows.map((row) => `${row.label}:${row.value}`)).toEqual(["CI:Checking", "Merge:Checking", "Review:None"]);
	});

	it("includes minimal diff detail on the merge row", () => {
		const rows = prStatusRows(summary({ changedFiles: 4, additions: 25, deletions: 2 }));
		expect(rows.find((row) => row.key === "merge")?.detail).toBe("4 files");
	});
});

describe("prDiffSummary", () => {
	it("formats file and line delta metadata", () => {
		expect(prDiffSummary(summary({ changedFiles: 6, additions: 42, deletions: 8 }))).toBe("6 files · +42 -8");
	});

	it("omits the diff label when no diff metadata is available", () => {
		expect(prDiffSummary(summary({ changedFiles: 0, additions: 0, deletions: 0 }))).toBeUndefined();
	});
});

describe("prCardPresentation", () => {
	it("renders when the provider returns null merge reasons", () => {
		const malformed = summary({
			mergeability: { state: "blocked", reasons: null, prUrl: "https://github.com/acme/repo/pull/7" } as unknown as SessionPRSummary["mergeability"],
		});

		expect(() => prCardPresentation(malformed)).not.toThrow();
	});

	const priorityCases: Array<[string, Partial<SessionPRSummary>, string]> = [
		["conflict + passing + approval", { mergeability: { state: "conflicting", reasons: [], prUrl: "" } }, "Not mergeable yet"],
		["clean + passing + approval", { mergeability: { state: "mergeable", reasons: [], prUrl: "" } }, "Mergeable"],
		["clean + failing + approval", { ci: { autoInjectCI: true, state: "failing", failingChecks: [] }, mergeability: { state: "mergeable", reasons: [], prUrl: "" } }, "Not mergeable yet"],
	];
	it.each(priorityCases)("renders the priority stack for %s", (_name, overrides, readiness) => {
		const presentation = prCardPresentation(summary(overrides));
		expect(presentation.statusRows?.map((status) => status.label)).toEqual(
			readiness === "Mergeable" ? ["Checks passing", "Approved"] : overrides.mergeability?.state === "conflicting" ? ["Merge conflict", "Checks passing", "Approved"] : ["Checks failing", "Approved"],
		);
		expect(presentation.readiness?.label).toBe(readiness);
		// The rows already state the conflict, checks, and approval, so the
		// verdict stays one line instead of repeating them (#160).
		expect(presentation.readiness?.detail).toBeUndefined();
		expect(presentation.statusRows?.find((status) => status.key === "merge")?.detail).toBeUndefined();
	});

	it("shows a required review once instead of repeating it as a merge blocker", () => {
		const presentation = prCardPresentation(
			summary({
				review: { decision: "review_required", hasUnresolvedHumanComments: false, unresolvedBy: [] },
				mergeability: {
					state: "blocked",
					reasons: ["review_required"],
					prUrl: "https://github.com/acme/repo/pull/7",
				},
			}),
		);

		expect(presentation.primary).toMatchObject({
			key: "review",
			label: "Review required",
			detail: "Merge blocked until a required review is submitted.",
			tone: "review",
		});
		expect(presentation.supporting.map((status) => status.label)).toEqual(["Checks passing"]);
	});

	it("treats a PR that needs no review as mergeable", () => {
		const presentation = prCardPresentation(
			summary({ review: { decision: "none", hasUnresolvedHumanComments: false, unresolvedBy: [] } }),
		);

		expect(presentation.readiness).toMatchObject({
			label: "Mergeable",
			tone: "success",
		});
		expect(presentation.readiness?.detail).toBeUndefined();
		expect(presentation.statusRows?.find((status) => status.key === "review")?.detail).toBe("No review required");
	});

	it.each(["review_required", "changes_requested"] as const)("does not call a %s PR mergeable", (decision) => {
		const presentation = prCardPresentation(
			summary({ review: { decision, hasUnresolvedHumanComments: false, unresolvedBy: [] } }),
		);

		expect(presentation.readiness?.label).toBe("Not mergeable yet");
	});

	it.each(["blocked", "unstable"] as const)("does not call a %s PR mergeable", (state) => {
		const presentation = prCardPresentation(
			summary({ mergeability: { state, reasons: [], prUrl: "https://github.com/acme/repo/pull/7" } }),
		);

		expect(presentation.readiness).toMatchObject({
			label: "Not mergeable yet",
			detail: "GitHub currently reports this pull request can't be merged.",
		});
	});

	it.each(["approved", "none"] as const)("does not call a %s PR with unresolved review comments mergeable", (decision) => {
		const presentation = prCardPresentation(
			summary({ review: { decision, hasUnresolvedHumanComments: true, unresolvedBy: [] } }),
		);

		expect(presentation.readiness).toMatchObject({
			label: "Not mergeable yet",
			detail: "Unresolved review comments must be resolved before this PR can merge.",
		});
	});

	it("shows checking merge readiness while provider state is pending", () => {
		const presentation = prCardPresentation(
			summary({
				ci: { autoInjectCI: true, state: "pending", failingChecks: [] },
				mergeability: { state: "unknown", reasons: [], prUrl: "https://github.com/acme/repo/pull/7" },
			}),
		);

		expect(presentation.readiness?.label).toBe("Checking merge readiness");
		expect(presentation.readiness?.detail).toBe("Waiting for the latest checks and review state.");
	});

	// Only a verdict still being reached shows live progress (issue #387). A
	// reached verdict, a failed readiness check and a stale snapshot stay still
	// (#170, #306, #403).
	const readinessBreatheCases: Array<[string, Partial<SessionPRSummary>, string, boolean]> = [
		["checks running", { ci: { autoInjectCI: true, state: "pending", failingChecks: [] }, mergeability: { state: "unknown", reasons: [], prUrl: "https://github.com/acme/repo/pull/7" } }, "Checking merge readiness", true],
		["checks loading", { ci: { autoInjectCI: true, state: "unknown", failingChecks: [] } }, "Checking merge readiness", true],
		["checks passed and approved, mergeability still unknown", { mergeability: { state: "unknown", reasons: [], prUrl: "https://github.com/acme/repo/pull/7" } }, "Checking merge readiness", true],
		["mergeable", {}, "Mergeable", false],
		["review required", { review: { decision: "review_required", hasUnresolvedHumanComments: false, unresolvedBy: [] } }, "Not mergeable yet", false],
		["checks failing", { ci: { autoInjectCI: true, state: "failing", failingChecks: [] } }, "Not mergeable yet", false],
		["readiness check failed", { ci: { autoInjectCI: true, state: "unknown", failingChecks: [] }, mergeability: { state: "unknown", reasons: [], prUrl: "https://github.com/acme/repo/pull/7" }, readinessCheck: { attempts: 3, lastError: "connection reset by peer", lastFailedAt: new Date(Date.now() - 30_000).toISOString(), nextRetryAt: new Date(Date.now() + 45_000).toISOString() } }, "Readiness check failed", false],
		["stale facts", { ci: { autoInjectCI: true, state: "pending", failingChecks: [] }, mergeability: { state: "unknown", reasons: [], prUrl: "https://github.com/acme/repo/pull/7" }, lastSeenAt: new Date(Date.now() - 41 * 60_000).toISOString() }, "Facts 41m old", false],
	];
	it.each(readinessBreatheCases)("shows live progress on the readiness line only while it is being reached: %s", (_name, overrides, label, breathe) => {
		const presentation = prCardPresentation(summary(overrides));

		expect(presentation.readiness?.label).toBe(label);
		expect(Boolean(presentation.readiness?.breathe)).toBe(breathe);
	});

	it("shows an explicit readiness-check failure with the reason and retry schedule (issue #306)", () => {
		const presentation = prCardPresentation(
			summary({
				ci: { autoInjectCI: true, state: "unknown", failingChecks: [] },
				mergeability: { state: "unknown", reasons: [], prUrl: "https://github.com/acme/repo/pull/7" },
				readinessCheck: {
					attempts: 3,
					lastError: "context deadline exceeded (Client.Timeout exceeded while awaiting headers)",
					lastFailedAt: new Date(Date.now() - 30_000).toISOString(),
					nextRetryAt: new Date(Date.now() + 45_000).toISOString(),
				},
			}),
		);

		expect(presentation.readiness).toMatchObject({
			label: "Readiness check failed",
			tone: "error",
		});
		expect(presentation.readiness?.detail).toContain("context deadline exceeded");
		expect(presentation.readiness?.detail).toMatch(/Next retry in (44|45)s/);
		// The primary chip stops breathing "Checking" once the failure is known.
		expect(presentation.primary).toMatchObject({ key: "ci", label: "Readiness check failed", tone: "error" });
		expect(presentation.primary.breathe).toBe(false);
	});

	it("omits an overdue retry instead of counting down to zero seconds (issue #403)", () => {
		const presentation = prCardPresentation(
			summary({
				readinessCheck: {
					attempts: 2,
					lastError: "connection reset by peer",
					lastFailedAt: new Date(Date.now() - 120_000).toISOString(),
					nextRetryAt: new Date(Date.now() - 5_000).toISOString(),
				},
			}),
		);

		expect(presentation.readiness?.detail).toContain("connection reset by peer");
		expect(presentation.readiness?.detail).not.toMatch(/Next retry in \d+s/);
	});

	it("keeps the healthy flow free of readiness-check errors", () => {
		const presentation = prCardPresentation(summary({}));
		expect(presentation.readiness?.label).toBe("Mergeable");
		expect(presentation.primary.label).not.toBe("Readiness check failed");
	});

	// Issue #403's two live cases: facts froze for the length of a provider
	// outage while the card kept rendering the snapshot as live. Both sat
	// inside the old one-hour blind window; the marker must fire well inside it.
	it("names the facts' age in place of a merge verdict gone stale (issue #403)", () => {
		const aged = summary({ lastSeenAt: new Date(Date.now() - 20 * 60_000).toISOString() });
		const presentation = prCardPresentation(aged);

		expect(prFactsStale(aged)).toBe(true);
		expect(presentation.primary).toMatchObject({ key: "lifecycle", label: "Facts 20m old", tone: "warning", breathe: false });
		// An open PR's card shows its rows and this verdict line rather than the
		// badge, so no merge verdict may stand there in the age's place.
		expect(presentation.readiness).toMatchObject({ label: "Facts 20m old", tone: "warning" });
		expect(presentation.readiness?.detail).toContain("out of date");
	});

	it("leads a stale checks-running card with the age, and nothing on it breathes (issue #403)", () => {
		const presentation = prCardPresentation(
			summary({
				ci: { autoInjectCI: true, state: "pending", failingChecks: [] },
				mergeability: { state: "unknown", reasons: [], prUrl: "https://github.com/acme/repo/pull/7" },
				lastSeenAt: new Date(Date.now() - 41 * 60_000).toISOString(),
			}),
		);

		expect(presentation.primary).toMatchObject({ label: "Facts 41m old", tone: "warning" });
		// The snapshot's rows stay for reference, but they are not live state.
		expect(presentation.statusRows?.some((row) => row.label === "Checks running")).toBe(true);
		for (const row of [presentation.primary, ...presentation.supporting, ...presentation.statusRows ?? []]) {
			expect(row.breathe).toBe(false);
		}
		expect(presentation.readiness).toMatchObject({ label: "Facts 41m old", tone: "warning" });
	});

	it("keeps the readiness-failure reason on its row and still leads with the age on old facts", () => {
		const presentation = prCardPresentation(
			summary({
				ci: { autoInjectCI: true, state: "unknown", failingChecks: [] },
				mergeability: { state: "unknown", reasons: [], prUrl: "https://github.com/acme/repo/pull/7" },
				lastSeenAt: new Date(Date.now() - 90 * 60_000).toISOString(),
				readinessCheck: {
					attempts: 4,
					lastError: "http2: timeout awaiting response headers",
					lastFailedAt: new Date(Date.now() - 30_000).toISOString(),
					nextRetryAt: new Date(Date.now() + 45_000).toISOString(),
				},
			}),
		);

		expect(presentation.primary.label).toBe("Facts 1h old");
		// The verdict line gives the age, not a live-looking retry plan.
		expect(presentation.readiness).toMatchObject({ label: "Facts 1h old", tone: "warning" });
		expect(presentation.statusRows?.find((row) => row.key === "ci")).toMatchObject({ label: "Readiness check failed" });
		expect(presentation.statusRows?.find((row) => row.key === "ci")?.detail).toContain("http2: timeout awaiting response headers");
	});

	it("leads a stale draft with its age too", () => {
		const presentation = prCardPresentation(
			summary({ state: "draft", lastSeenAt: new Date(Date.now() - 20 * 60_000).toISOString() }),
		);
		expect(presentation.primary.label).toBe("Facts 20m old");
	});

	it("keeps a fresh snapshot's verdicts intact", () => {
		const fresh = summary({ lastSeenAt: new Date(Date.now() - 14 * 60_000).toISOString() });
		const presentation = prCardPresentation(fresh);

		expect(prFactsStale(fresh)).toBe(false);
		expect(presentation.readiness).toMatchObject({ label: "Mergeable", tone: "success" });
		expect(presentation.primary.label).toBe("Ready to merge");
	});

	it("treats an empty check rollup as terminal no-checks, not an eternal load (issue #170)", () => {
		const presentation = prCardPresentation(
			summary({
				ci: { autoInjectCI: true, state: "none", failingChecks: [] },
			}),
		);

		// The verdict comes from the remaining facts (mergeable + approval), not
		// from an in-flight load.
		expect(presentation.readiness).toMatchObject({ label: "Mergeable", tone: "success" });
		expect(presentation.statusRows?.find((row) => row.key === "ci")).toMatchObject({ label: "No checks", breathe: false });
		for (const row of [presentation.primary, ...presentation.supporting, ...presentation.statusRows ?? []]) {
			expect(row.breathe).toBe(false);
		}
	});

	it("keeps the review verdict primary while the no-checks row stays terminal", () => {
		const presentation = prCardPresentation(
			summary({
				ci: { autoInjectCI: true, state: "none", failingChecks: [] },
				review: { decision: "review_required", hasUnresolvedHumanComments: false, unresolvedBy: [] },
				mergeability: { state: "blocked", reasons: ["review_required"], prUrl: "https://github.com/acme/repo/pull/7" },
			}),
		);

		expect(presentation.primary).toMatchObject({ key: "review", label: "Review required" });
		expect(presentation.supporting[0]).toMatchObject({ label: "No checks", breathe: false });
	});

	it("prioritizes failing checks over lower-priority review and merge facts", () => {
		const presentation = prCardPresentation(
			summary({
				ci: {
					autoInjectCI: true,
					state: "failing",
					failingChecks: [{ name: "unit", status: "failed", conclusion: "failure", url: "https://ci/unit" }],
				},
				review: { decision: "review_required", hasUnresolvedHumanComments: false, unresolvedBy: [] },
				mergeability: {
					state: "blocked",
					reasons: ["review_required"],
					prUrl: "https://github.com/acme/repo/pull/7",
				},
			}),
		);

		expect(presentation.primary.label).toBe("Checks failing");
		expect(presentation.primary.links[0]).toMatchObject({ label: "unit", href: "https://ci/unit" });
		expect(presentation.supporting).toEqual([]);
	});

	it("retains running checks as linked supporting state when review is the primary action", () => {
		const presentation = prCardPresentation(
			summary({
				ci: { autoInjectCI: true, state: "pending", failingChecks: [] },
				review: { decision: "review_required", hasUnresolvedHumanComments: false, unresolvedBy: [] },
				mergeability: {
					state: "blocked",
					reasons: ["review_required"],
					prUrl: "https://github.com/acme/repo/pull/7",
				},
			}),
		);

		expect(presentation.primary.label).toBe("Review required");
		expect(presentation.supporting[0]).toMatchObject({
			label: "Checks running",
			href: "https://github.com/acme/repo/pull/7/checks",
			breathe: true,
			since: expect.any(String),
		});
	});

	it("shows running checks instead of an internal provider blocker", () => {
		const presentation = prCardPresentation(
			summary({
				ci: { autoInjectCI: true, state: "pending", failingChecks: [] },
				mergeability: {
					state: "unstable",
					reasons: ["blocked_by_provider"],
					prUrl: "https://github.com/acme/repo/pull/7",
				},
			}),
		);

		expect(presentation.primary).toMatchObject({
			key: "ci",
			label: "Checks running",
			href: "https://github.com/acme/repo/pull/7/checks",
			breathe: true,
		});
		expect(presentation.supporting).toEqual([]);
	});

	it("maps the three CI states to distinct tones: validating (with spinner flag), error, success", () => {
		const pending = prCardPresentation(
			summary({ ci: { autoInjectCI: true, state: "pending", failingChecks: [] }, ciObservedAt: "2026-10-01T00:00:19Z", ciPendingSince: "2026-10-01T00:00:00Z" }),
		);
		const failing = prCardPresentation(
			summary({
				ci: {
					autoInjectCI: true,
					state: "failing",
					failingChecks: [{ name: "unit", status: "failed", conclusion: "failure", url: "https://ci/unit" }],
				},
				ciObservedAt: "2026-10-01T00:00:00Z",
			}),
		);
		const passing = prCardPresentation(
			summary({ ci: { autoInjectCI: true, state: "passing", failingChecks: [] }, ciObservedAt: "2026-10-01T00:00:00Z" }),
		);
		const loading = prCardPresentation(
			summary({ ci: { autoInjectCI: true, state: "unknown", failingChecks: [] }, ciObservedAt: "2026-10-01T00:00:00Z" }),
		);

		// pending must render neither as failing nor as the old neutral: it is
		// the amber validating tone, carries the breathe flag that renders the
		// spinner glyph, and passes the observation time the elapsed label
		// ticks from. Settled and still-loading states carry no timer.
		expect(pending.primary).toMatchObject({ key: "ci", tone: "validating", breathe: true, since: "2026-10-01T00:00:00Z" });
		expect(pending.statusRows?.find((row) => row.key === "ci")).toMatchObject({ tone: "validating", breathe: true, since: "2026-10-01T00:00:00Z" });
		expect(failing.primary).toMatchObject({ key: "ci", tone: "error" });
		expect(failing.primary.breathe).toBeFalsy();
		expect(failing.primary.since).toBeUndefined();
		expect(passing.primary).toMatchObject({ key: "merge", tone: "success" });
		expect(passing.statusRows?.find((row) => row.key === "ci")).toMatchObject({ tone: "success" });
		expect(passing.statusRows?.find((row) => row.key === "ci")?.since).toBeUndefined();
		// "Checking merge readiness" breathes but is not a running check run.
		expect(loading.primary.breathe).toBe(true);
		expect(loading.primary.since).toBeUndefined();
		expect(loading.statusRows?.find((row) => row.key === "ci")?.since).toBeUndefined();
	});

	it("uses customer-facing copy for an unexplained merge blocker", () => {
		const presentation = prCardPresentation(
			summary({
				mergeability: {
					state: "blocked",
					reasons: ["blocked_by_provider"],
					prUrl: "https://github.com/acme/repo/pull/7",
				},
			}),
		);

		expect(presentation.primary).toMatchObject({
			key: "merge",
			label: "Merge unavailable",
			detail: "GitHub currently reports this pull request can't be merged.",
			links: [],
		});
	});

	it("names GitLab when a merge request is blocked", () => {
		const url = "https://gitlab.com/acme/repo/-/merge_requests/7";
		const presentation = prCardPresentation(
			summary({
				url,
				htmlUrl: url,
				provider: "gitlab",
				mergeability: { state: "blocked", reasons: ["blocked_by_provider"], prUrl: url },
			}),
		);

		expect(presentation.primary.detail).toBe("GitLab currently reports this pull request can't be merged.");
		expect(presentation.readiness?.detail).toBe("GitLab currently reports this pull request can't be merged.");
	});
});

// A draft reads as blocked to the provider whatever else is true, so its card
// used to stop at the "Merge blocked" headline (issue #503): no review
// verdict, no checks, no verdict line naming what actually stands between it
// and a merge.
describe("prCardPresentation for a draft", () => {
	const draft = (overrides: Partial<SessionPRSummary> = {}): Partial<SessionPRSummary> => ({
		state: "draft",
		mergeability: { state: "blocked", reasons: ["draft"], prUrl: "https://github.com/acme/repo/pull/7", conflictFiles: [] },
		...overrides,
	});
	const adaApproval = {
		reviews: [{
			autoInjectReview: false,
			reviewUrl: "https://github.com/acme/repo/pull/7#pullrequestreview-1",
			reviewerId: "ada",
			submittedAt: new Date(Date.now() - 7_200_000).toISOString(),
			verdict: "approved" as const,
		}],
	};

	it("names the verdict and the checks, and says the draft alone blocks", () => {
		const presentation = prCardPresentation(
			summary(draft({ review: { decision: "approved", hasUnresolvedHumanComments: false, unresolvedBy: [], ...adaApproval } })),
		);

		expect(presentation.statusRows?.map((row) => row.label)).toEqual(["Checks passing", "Approved by ada"]);
		const reviewRow = presentation.statusRows?.find((row) => row.key === "review");
		expect(reviewRow).toMatchObject({
			tone: "success",
			detail: "2h ago",
			href: "https://github.com/acme/repo/pull/7#pullrequestreview-1",
		});
		expect(presentation.readiness).toMatchObject({ label: "Draft is the only blocker", tone: "neutral" });
		expect(presentation.readiness?.detail).toBe("Approved — mark it ready for review to merge.");
		// Nothing else blocks, so the rows say it all and no failure is claimed.
		expect(presentation.primary).toMatchObject({ key: "merge", label: "Merge blocked", tone: "warning" });
	});

	it("keeps a waiting review a blocker of its own", () => {
		const presentation = prCardPresentation(
			summary(draft({ review: { decision: "review_required", hasUnresolvedHumanComments: false, unresolvedBy: [] } })),
		);

		expect(presentation.statusRows?.find((row) => row.key === "review")).toMatchObject({
			label: "Review status",
			detail: "Required review not submitted",
		});
		expect(presentation.readiness?.label).toBe("Not mergeable yet");
	});

	it("keeps waiting for unread checks instead of calling the draft the only blocker", () => {
		const presentation = prCardPresentation(
			summary(draft({ ci: { autoInjectCI: true, state: "unknown", failingChecks: [] } })),
		);

		expect(presentation.readiness).toMatchObject({ label: "Checking merge readiness", tone: "neutral" });
	});

	it("reads a head nothing checks as blocked by the draft alone", () => {
		const presentation = prCardPresentation(
			summary(draft({
				ci: { autoInjectCI: true, state: "none", failingChecks: [] },
				review: { decision: "approved", hasUnresolvedHumanComments: false, unresolvedBy: [] },
			})),
		);

		expect(presentation.readiness).toMatchObject({ label: "Draft is the only blocker", tone: "neutral" });
	});

	// The provider's reason list is the authority on "only": a draft that also
	// reports behind_base (GitHub BEHIND, GitLab need_rebase), ci_failing or
	// discussions_unresolved keeps the plain verdict, matching the merge row
	// that links that reason.
	it("keeps another provider reason beside the draft a blocker of its own", () => {
		const presentation = prCardPresentation(
			summary(draft({
				mergeability: {
					state: "blocked",
					reasons: ["draft", "behind_base"],
					prUrl: "https://github.com/acme/repo/pull/7",
					conflictFiles: [],
				},
			})),
		);

		expect(presentation.readiness).toMatchObject({ label: "Not mergeable yet", tone: "error" });
	});

	it("shows requested changes as a blocker beside the draft", () => {
		const presentation = prCardPresentation(
			summary(draft({
				review: {
					decision: "changes_requested",
					hasUnresolvedHumanComments: false,
					unresolvedBy: [],
					reviews: [{
						autoInjectReview: false,
						reviewerId: "grace",
						submittedAt: new Date(Date.now() - 86_400_000).toISOString(),
						verdict: "changes_requested" as const,
					}],
				},
			})),
		);

		expect(presentation.statusRows?.find((row) => row.key === "review")).toMatchObject({
			label: "Changes requested by grace",
			tone: "warning",
			detail: "1d ago",
		});
		expect(presentation.readiness).toMatchObject({ label: "Not mergeable yet", tone: "error" });
	});

	it("reads a reviewer's newest verdict, so an approval after requested changes counts alone", () => {
		const presentation = prCardPresentation(
			summary(draft({
				review: {
					decision: "approved",
					hasUnresolvedHumanComments: false,
					unresolvedBy: [],
					reviews: [
						{ autoInjectReview: false, reviewerId: "grace", submittedAt: new Date(Date.now() - 86_400_000).toISOString(), verdict: "changes_requested" as const },
						{ autoInjectReview: false, reviewerId: "grace", submittedAt: new Date(Date.now() - 3_600_000).toISOString(), verdict: "approved" as const },
					],
				},
			})),
		);

		expect(presentation.statusRows?.map((row) => row.label)).toEqual(["Checks passing", "Approved by grace"]);
	});
});

describe("prCardPresentation AO review verdict", () => {
	const aoRun = (overrides: Partial<ReviewRunFacts> = {}): ReviewRunFacts => ({
		autoInjectReview: true,
		batchId: "batch-1",
		body: "",
		createdAt: "2026-06-15T00:00:00Z",
		githubReviewId: "",
		githubReviewState: "",
		harness: "codex",
		id: "run-1",
		prUrl: "https://github.com/acme/repo/pull/7",
		publishAttempts: 0,
		publishState: "unpublished",
		reviewId: "review-1",
		sessionId: "sess-1",
		status: "complete",
		targetSha: "abc123",
		triggerSource: "manual",
		verdict: "approved",
		...overrides,
	});
	const aoReview = (overrides: Partial<PRReviewState> = {}): PRReviewState => ({
		prUrl: "https://github.com/acme/repo/pull/7",
		prNumber: 7,
		title: "Fix dashboard",
		targetSha: "abc123",
		status: "up_to_date",
		...overrides,
	});
	const noReviewRequired = { review: { decision: "none" as const, hasUnresolvedHumanComments: false, unresolvedBy: [] } };
	const aoRow = (presentation: ReturnType<typeof prCardPresentation>) =>
		presentation.statusRows?.find((row) => row.key === "ao_review");

	describe("draft with no provider review or checks required", () => {
		const pr = summary({
			state: "draft",
			...noReviewRequired,
			ci: { autoInjectCI: true, state: "none", failingChecks: [] },
			mergeability: { state: "blocked", reasons: ["draft"], prUrl: aoRun().prUrl, conflictFiles: [] },
		});

		it("keeps known provider blockers visible during the first AO read", () => {
			for (const blocked of [
				{ ...pr, mergeability: { ...pr.mergeability, state: "conflicting" as const } },
				{ ...pr, ci: { ...pr.ci, state: "failing" as const } },
			]) {
				expect(prCardPresentation(blocked, undefined, true).readiness).toEqual(prCardPresentation(blocked).readiness);
			}
		});

		it.each(["failed", "cancelled"])("distinguishes a %s retry from a running review after requested changes", (status) => {
			const card = prCardPresentation(pr, aoReview({
				status: "needs_review",
				latestRun: aoRun({ status, verdict: "", publishState: "pending" }),
				previousRun: aoRun({ id: "old", targetSha: "def456", verdict: "changes_requested" }),
			}));
			expect(aoRow(card)).toMatchObject({ label: `AO review: ${status}`, breathe: false });
			expect(card.readiness).toMatchObject({
				label: "Not mergeable yet",
				detail: "AO review requested changes. A re-review must approve the latest commit before this PR can merge.",
			});
		});

		it.each([
			aoReview({ status: "running", latestRun: aoRun({ status: "running", verdict: "" }) }),
			aoReview({ status: "changes_requested", latestRun: aoRun({ verdict: "changes_requested" }) }),
			aoReview({ latestRun: aoRun({ targetSha: "def456" }) }),
			aoReview({ status: "needs_review", previousRun: aoRun({ targetSha: "def456" }) }),
			aoReview({ status: "needs_review", latestRun: aoRun({ status: "failed", verdict: "" }) }),
			aoReview({ latestRun: aoRun({ targetSha: "" }) }),
		])("withholds draft-only readiness for $status without exact approval", (ao) => {
			const { readiness } = prCardPresentation(pr, ao);
			expect(readiness?.label).not.toBe("Draft is the only blocker");
			expect(readiness?.detail ?? "").not.toMatch(/^Approved/);
		});

		it("keeps the stalled draft retry and preceding change request visible", () => {
			const ao = aoReview({
				status: "needs_review",
				stalled: true,
				latestRun: aoRun({ status: "failed", verdict: "" }),
				previousRun: aoRun({ id: "old", targetSha: "def456", verdict: "changes_requested" }),
			});
			const card = prCardPresentation(pr, ao);
			expect(aoRow(card)).toMatchObject({ label: "AO review: stalled", tone: "warning", breathe: false });
			expect(card.readiness).toMatchObject({ label: "Not mergeable yet" });
			expect(prCanMerge(pr, ao)).toBe(false);
		});

		it("credits exact-head AO approval without inventing approval when AO is inactive", () => {
			const card = prCardPresentation(pr, aoReview({ latestRun: aoRun({ targetSha: "ABC123" }) }));
			expect(card.readiness?.label).toBe("Draft is the only blocker");
			expect(card.readiness?.detail).toMatch(/^Approved/);
			for (const ao of [undefined, aoReview({ status: "ineligible" }), aoReview({ status: "needs_review" })]) {
				const { readiness } = prCardPresentation(pr, ao);
				expect(readiness?.label).toBe("Draft is the only blocker");
				expect(readiness?.detail).toBeUndefined();
			}
		});
	});

	it("shows the GitHub requirement and the AO verdict as two independent rows", () => {
		// "No review required" (GitHub) and "AO review: approved" are separate
		// facts: the card must show both, never collapse them into one.
		const presentation = prCardPresentation(summary(noReviewRequired), aoReview({ latestRun: aoRun() }));
		const reviewRow = presentation.statusRows?.find((row) => row.key === "review");
		expect(reviewRow).toMatchObject({ label: "Review status", detail: "No review required" });
		expect(aoRow(presentation)).toMatchObject({ label: "AO review: approved", tone: "success", breathe: false });
	});

	it("shows the AO verdict next to a required review", () => {
		const presentation = prCardPresentation(
			summary({ ...noReviewRequired, review: { decision: "review_required", hasUnresolvedHumanComments: false, unresolvedBy: [] } }),
			aoReview({ latestRun: aoRun() }),
		);
		expect(presentation.statusRows?.find((row) => row.key === "review")?.detail).toBe("Required review not submitted");
		expect(aoRow(presentation)?.label).toBe("AO review: approved");
	});

	it("renders a current changes_requested verdict as a warning", () => {
		const presentation = prCardPresentation(
			summary(),
			aoReview({ status: "changes_requested", latestRun: aoRun({ verdict: "changes_requested" }) }),
		);
		expect(aoRow(presentation)).toMatchObject({ label: "AO review: changes requested", tone: "warning" });
	});

	it("waits for pickup and times only the confirmed head", () => {
		const queued = aoRow(prCardPresentation(summary(), aoReview({ status: "running", latestRun: aoRun({ status: "running", verdict: "" }) })));
		expect(queued).toMatchObject({ label: "AO review: queued", breathe: false });
		expect(queued?.since).toBeUndefined();
		const presentation = prCardPresentation(
			summary(),
			aoReview({ status: "running", latestRun: aoRun({ status: "running", verdict: "", startedAt: "2026-06-15T00:00:30Z" }) }),
		);
		expect(aoRow(presentation)).toMatchObject({ label: "AO review: running", tone: "neutral", breathe: true, since: "2026-06-15T00:00:30Z" });
		const switched = prCardPresentation(summary(), aoReview({ status: "running", latestRun: aoRun({ status: "running", startedAt: "2026-06-15T00:01:00Z" }) }));
		expect(aoRow(switched)?.since).toBe("2026-06-15T00:01:00Z");
		expect(aoRow(prCardPresentation(summary(), aoReview({ status: "running" })))?.timeUnavailable).toBe("Time unavailable");
		expect(aoRow(prCardPresentation(summary(), aoReview({ latestRun: aoRun() })))?.since).toBeUndefined();
	});

	it("renders a completed verdict on an older head as outdated, never current", () => {
		// Push after approval: the run's target_sha is behind the PR head, so the
		// verdict is demoted even though the run itself said approved.
		const presentation = prCardPresentation(
			summary(),
			aoReview({
				status: "needs_review",
				targetSha: "def456",
				previousRun: aoRun({ id: "run-0", targetSha: "abc123" }),
			}),
		);
		expect(aoRow(presentation)).toMatchObject({ label: "AO review outdated", detail: "AO review: approved", tone: "passive" });
	});

	it("demotes a stale approval the reviews query still calls current", () => {
		// The PR summary and reviews query refresh on different schedules; the
		// card re-checks target_sha against the summary's head.
		const presentation = prCardPresentation(
			summary(),
			aoReview({ status: "up_to_date", latestRun: aoRun({ targetSha: "def456" }) }),
		);
		expect(aoRow(presentation)).toMatchObject({ label: "AO review outdated", tone: "passive" });
	});

	it("names a stale changes_requested verdict in the outdated detail", () => {
		const presentation = prCardPresentation(
			summary(),
			aoReview({
				status: "needs_review",
				targetSha: "def456",
				previousRun: aoRun({ id: "run-0", verdict: "changes_requested" }),
			}),
		);
		// The stale verdict holds the merge gate (issue #514), so it is no passive row.
		expect(aoRow(presentation)).toMatchObject({ label: "AO review outdated", detail: "AO review: changes requested", tone: "warning" });
	});

	// Issue #514: AO requested changes, the worker pushed a fix, and nothing has
	// reviewed the new head. The provider is satisfied (no checks, no review rule,
	// mergeable, no open threads), so the AO verdict is the only fact left that
	// can hold the merge, and it must until AO approves the head that is there now.
	describe("Merge gate after AO requested changes", () => {
		const pr = summary({
			headSha: "def456",
			ci: { autoInjectCI: true, state: "none", failingChecks: [] },
			...noReviewRequired,
		});
		const delivered = (id: string, targetSha: string, verdict: ReviewRunFacts["verdict"]) =>
			aoRun({ id, targetSha, verdict, status: "delivered", publishState: "published" });
		const changesRequested = delivered("run-old", "abc123", "changes_requested");
		const card = (ao: PRReviewState) => prCardPresentation(pr, ao);

		it("shows a stalled auto pass without a clock and preserves independent merge blockers", () => {
			const latestRun = aoRun({ targetSha: "def456", status: "failed", triggerSource: "auto", verdict: "" });
			const ao = aoReview({ status: "needs_review", targetSha: "def456", stalled: true, latestRun });
			expect(aoRow(card(ao))).toMatchObject({ label: "AO review: stalled", tone: "warning", breathe: false });
			expect(aoRow(card(ao))?.since).toBeUndefined();
			expect(prCanMerge(pr, ao)).toBe(true);
			expect(prCanMerge(pr, { ...ao, previousRun: changesRequested })).toBe(false);
			expect(aoRow(card({ ...ao, latestRun: { ...latestRun, targetSha: "old" } }))).toBeUndefined();
		});

		it("keeps a same-head request blocking after a stalled rerun until approval", () => {
			const latestRun = aoRun({ id: "retry", targetSha: "def456", status: "failed", verdict: "", startedAt: "2026-06-15T00:01:00Z" });
			const previousRun = delivered("request", "def456", "changes_requested");
			const ao = aoReview({ status: "needs_review", targetSha: "def456", stalled: true, latestRun, previousRun });
			expect(aoRow(card(ao))).toMatchObject({ label: "AO review: stalled", breathe: false });
			expect(aoRow(card(ao))?.since).toBeUndefined();
			expect(prCanMerge(pr, ao)).toBe(false);
			expect(prCanMerge({ ...pr, headSha: "next" }, ao)).toBe(false);
			expect(prCanMerge(pr, { ...ao, previousRun: delivered("approved", "def456", "approved") })).toBe(true);
		});

		it("stays closed on a new head no review has run against, and says why", () => {
			const ao = aoReview({ status: "needs_review", targetSha: "def456", previousRun: changesRequested });
			expect(prCanMerge(pr, ao)).toBe(false);
			expect(card(ao).primary).toMatchObject({ label: "Merge blocked", tone: "warning" });
			expect(card(ao).readiness).toMatchObject({
				label: "Not mergeable yet",
				detail: "AO review requested changes. A re-review must approve the latest commit before this PR can merge.",
			});
			expect(aoRow(card(ao))).toMatchObject({ label: "AO review outdated", tone: "warning" });
		});

		it.each(["failed", "cancelled"])("keeps the hold across a third head after a %s retry without a verdict", (status) => {
			const ao = aoReview({
				status: "needs_review",
				targetSha: "bbb222",
				latestRun: aoRun({ targetSha: "bbb222", status, verdict: "" }),
				previousRun: changesRequested,
			});
			expect(prCanMerge(pr, ao)).toBe(false);
			expect(card(ao).primary.label).toBe("Merge blocked");
			expect(aoRow(card(ao))).toMatchObject({ detail: "AO review: changes requested", tone: "warning" });
			const draft = prCardPresentation({
				...pr, state: "draft",
				mergeability: { ...pr.mergeability, state: "blocked", reasons: ["draft"] },
			}, ao);
			for (const presentation of [card(ao), draft]) {
				expect(presentation.readiness).toMatchObject({
					label: "Not mergeable yet",
					detail: "AO review requested changes. A re-review must approve the latest commit before this PR can merge.",
				});
			}
		});

		it("stays closed on the head that got the verdict, open threads or not", () => {
			const ao = aoReview({ status: "changes_requested", targetSha: "def456", latestRun: delivered("run-new", "def456", "changes_requested") });
			expect(prCanMerge(pr, ao)).toBe(false);
			// Right after a push the reviews query still shows the old head as current.
			expect(prCanMerge(pr, aoReview({ status: "changes_requested", targetSha: "abc123", latestRun: changesRequested }))).toBe(false);
		});

		it("opens once AO approves the current head", () => {
			const ao = aoReview({ status: "up_to_date", targetSha: "def456", latestRun: delivered("run-new", "def456", "approved"), previousRun: changesRequested });
			expect(prCanMerge(pr, ao)).toBe(true);
			expect(card(ao).primary).toMatchObject({ label: "Ready to merge" });
			expect(card(ao).readiness).toMatchObject({ label: "Mergeable", tone: "success" });
		});
	});

	it("omits the AO row when the session has no review-run data", () => {
		const presentation = prCardPresentation(summary());
		expect(presentation.statusRows?.some((row) => row.key === "ao_review")).toBe(false);
	});
});

describe("prBrowserUrl", () => {
	it("normalizes issue-shaped GitHub PR URLs to the pull request page", () => {
		expect(
			prBrowserUrl(
				summary({
					url: "https://github.com/acme/repo/issues/7",
					htmlUrl: "https://github.com/acme/repo/issues/7",
				}),
			),
		).toBe("https://github.com/acme/repo/pull/7");
	});

	it("normalizes GitLab merge request URLs", () => {
		expect(
			prBrowserUrl(
				summary({
					provider: "gitlab",
					url: "https://gitlab.com/acme/repo/-/merge_requests/7",
					htmlUrl: "https://gitlab.com/acme/repo/-/merge_requests/7",
					mergeability: {
						state: "mergeable",
						reasons: [],
						prUrl: "https://gitlab.com/acme/repo/-/merge_requests/7",
					},
				}),
			),
		).toBe("https://gitlab.com/acme/repo/-/merge_requests/7");
	});

	it("strips query params and fragments from GitLab MR URLs", () => {
		expect(
			prBrowserUrl(
				summary({
					provider: "gitlab",
					url: "https://gitlab.com/acme/repo/-/merge_requests/7/diffs?view=inline#note_123",
					htmlUrl: "https://gitlab.com/acme/repo/-/merge_requests/7/diffs?view=inline#note_123",
					mergeability: {
						state: "mergeable",
						reasons: [],
						prUrl: "https://gitlab.com/acme/repo/-/merge_requests/7",
					},
				}),
			),
		).toBe("https://gitlab.com/acme/repo/-/merge_requests/7");
	});
});

describe("sessionPRDisplaySummaries", () => {
	it("leaves lifecycle timing absent for fallback PR facts until provider times arrive", () => {
		const [fallback] = sessionPRDisplaySummaries(
			session([
				{
					url: "https://github.com/acme/repo/pull/7",
					number: 7,
					state: "open",
					ci: "passing",
					review: "none",
					mergeability: "mergeable",
					reviewComments: false,
					updatedAt: "2026-06-15T11:00:00Z",
				},
			]),
		);

		expect(fallback.updatedAt).toBe("2026-06-15T11:00:00Z");
		expect(fallback.createdAt).toBeUndefined();
		expect(fallback.stateChangedAt).toBeUndefined();
	});

	it("deduplicates repeated API summaries before rendering", () => {
		const got = sessionPRDisplaySummaries(session([]), [
			summary({ number: 7, title: "first observed PR #7" }),
			summary({ number: 7, title: "duplicate PR #7" }),
			summary({ number: 8, title: "PR #8", url: "https://github.com/acme/repo/pull/8", htmlUrl: "https://github.com/acme/repo/pull/8" }),
		]);

		expect(got.map((pr) => pr.number)).toEqual([7, 8]);
		expect(got[0].title).toBe("first observed PR #7");
	});

	it("keeps same-number PRs from different repositories distinct", () => {
		const got = sessionPRDisplaySummaries(session([]), [
			summary({
				url: "https://github.com/acme/api/pull/7",
				htmlUrl: "https://github.com/acme/api/pull/7",
				repo: "acme/api",
				number: 7,
				title: "API PR #7",
			}),
			summary({
				url: "https://github.com/acme/web/pull/7",
				htmlUrl: "https://github.com/acme/web/pull/7",
				repo: "acme/web",
				number: 7,
				title: "Web PR #7",
			}),
		]);

		expect(got.map((pr) => pr.title)).toEqual(["API PR #7", "Web PR #7"]);
	});

	it("keeps same-number PRs with the same repository basename from different owners distinct", () => {
		const got = sessionPRDisplaySummaries(session([]), [
			summary({
				url: "https://github.com/acme/repo/pull/7",
				htmlUrl: "https://github.com/acme/repo/pull/7",
				repo: "acme/repo",
				number: 7,
				title: "Acme PR #7",
				headSha: "acme-head",
			}),
			summary({
				url: "https://github.com/other/repo/pull/7",
				htmlUrl: "https://github.com/other/repo/pull/7",
				repo: "other/repo",
				number: 7,
				title: "Other PR #7",
				headSha: "other-head",
			}),
		]);

		expect(got.map((pr) => pr.title)).toEqual(["Acme PR #7", "Other PR #7"]);
	});

	it("uses the enriched summary for a unique session fact when URL identities differ", () => {
		const got = sessionPRDisplaySummaries(
			session([
				{
					url: "https://example.com/pr/8",
					number: 8,
					state: "draft",
					ci: "pending",
					review: "none",
					mergeability: "unknown",
					reviewComments: false,
					updatedAt: "2026-06-15T10:00:00Z",
				},
			]),
			[
				summary({
					number: 8,
					url: "https://api.github.com/repos/acme/repo/pulls/8",
					htmlUrl: "https://github.com/acme/repo/pull/8",
					title: "enriched PR #8",
				}),
			],
		);

		expect(got).toHaveLength(1);
		expect(got[0]).toMatchObject({
			number: 8,
			title: "enriched PR #8",
			htmlUrl: "https://github.com/acme/repo/pull/8",
		});
	});

	it("keeps a same-number summary for another repository after an exact fact match", () => {
		const got = sessionPRDisplaySummaries(
			session([
				{
					url: "https://github.com/acme/api/pull/7",
					number: 7,
					state: "open",
					ci: "passing",
					review: "approved",
					mergeability: "mergeable",
					reviewComments: false,
					updatedAt: "2026-06-15T10:00:00Z",
				},
			]),
			[
				summary({
					url: "https://github.com/acme/api/pull/7",
					htmlUrl: "https://github.com/acme/api/pull/7",
					repo: "acme/api",
					number: 7,
					title: "API PR #7",
				}),
				summary({
					url: "https://github.com/acme/web/pull/7",
					htmlUrl: "https://github.com/acme/web/pull/7",
					repo: "acme/web",
					number: 7,
					title: "Web PR #7",
				}),
			],
		);

		expect(got.map((pr) => pr.title)).toEqual(["API PR #7", "Web PR #7"]);
	});

	it("deduplicates repeated session facts and uses the enriched summary for the surviving card", () => {
		const got = sessionPRDisplaySummaries(
			session([
				{
					url: "https://github.com/acme/repo/pull/7",
					number: 7,
					state: "open",
					ci: "pending",
					review: "none",
					mergeability: "unknown",
					reviewComments: false,
					updatedAt: "2026-06-15T10:00:00Z",
				},
				{
					url: "https://github.com/acme/repo/issues/7",
					number: 7,
					state: "open",
					ci: "passing",
					review: "approved",
					mergeability: "mergeable",
					reviewComments: false,
					updatedAt: "2026-06-15T11:00:00Z",
				},
			]),
			[
				summary({ number: 7, title: "enriched PR #7", ci: { autoInjectCI: true, state: "passing", failingChecks: [] } }),
				summary({ number: 7, title: "duplicate enriched PR #7" }),
			],
		);

		expect(got).toHaveLength(1);
		expect(got[0]).toMatchObject({ number: 7, title: "enriched PR #7", ci: { state: "passing" } });
	});

	it("keeps the next selected session's PR list independent after a duplicated list", () => {
		const firstSelection = sessionPRDisplaySummaries(
			session([
				{
					url: "https://github.com/acme/repo/pull/7",
					number: 7,
					state: "open",
					ci: "passing",
					review: "approved",
					mergeability: "mergeable",
					reviewComments: false,
					updatedAt: "2026-06-15T10:00:00Z",
				},
				{
					url: "https://github.com/acme/repo/issues/7",
					number: 7,
					state: "open",
					ci: "passing",
					review: "approved",
					mergeability: "mergeable",
					reviewComments: false,
					updatedAt: "2026-06-15T11:00:00Z",
				},
			]),
			[summary({ number: 7 }), summary({ number: 7 })],
		);
		const nextSelection = sessionPRDisplaySummaries(
			session([
				{
					url: "https://github.com/acme/repo/pull/9",
					number: 9,
					state: "open",
					ci: "passing",
					review: "approved",
					mergeability: "mergeable",
					reviewComments: false,
					updatedAt: "2026-06-15T12:00:00Z",
				},
			]),
		);

		expect(firstSelection.map((pr) => pr.number)).toEqual([7]);
		expect(nextSelection.map((pr) => pr.number)).toEqual([9]);
	});
});

describe("prSummaryParts", () => {
	it("always returns CI, Merge, and Review parts", () => {
		expect(prSummaryParts(summary()).map((part) => part.label)).toEqual(["CI", "Merge", "Review"]);
	});

	it("details active CI, merge, and review blockers under their parts", () => {
		const parts = prSummaryParts(
			summary({
				ci: {
					autoInjectCI: true,
					state: "failing",
					failingChecks: [
						{ name: "copy-check", status: "failed", conclusion: "failure", url: "https://checks.example/copy" },
					],
				},
				review: {
					decision: "changes_requested",
					hasUnresolvedHumanComments: true,
					unresolvedBy: [
						{
							reviewerId: "alice",
							count: 6,
							links: [
								{
									url: "https://github.com/acme/repo/pull/7#discussion_r1",
									file: "main.go",
									line: 12,
									autoInjectReview: true,
								},
							],
						},
					],
				},
				mergeability: {
					state: "blocked",
					reasons: ["behind_base"],
					prUrl: "https://github.com/acme/repo/pull/7",
				},
			}),
		);

		expect(parts.map((part) => part.key)).toEqual(["ci", "merge", "review"]);
		expect(parts.find((part) => part.key === "ci")).toMatchObject({
			status: "Failing",
			summary: undefined,
			tone: "error",
		});
		expect(parts.find((part) => part.key === "ci")?.links[0]).toMatchObject({
			label: "copy-check",
			href: "https://checks.example/copy",
		});
		expect(parts.find((part) => part.key === "merge")).toMatchObject({
			status: "Blocked",
			summary: undefined,
			tone: "warning",
		});
		expect(parts.find((part) => part.key === "review")).toMatchObject({
			status: "Changes requested",
			summary: undefined,
			tone: "warning",
		});
		expect(parts.find((part) => part.key === "review")?.links[0]).toMatchObject({
			label: "alice +5",
			href: "https://github.com/acme/repo/pull/7#discussion_r1",
		});
	});

	it("links failing CI checks to their provider URLs", () => {
		const parts = prSummaryParts(
			summary({
				ci: {
					autoInjectCI: true,
					state: "failing",
					failingChecks: [
						{ name: "unit", status: "failed", conclusion: "failure", url: "https://checks.example/unit" },
						{ name: "lint", status: "failed", conclusion: "failure", url: "https://checks.example/lint" },
						{ name: "build", status: "failed", conclusion: "failure", url: "https://checks.example/build" },
						{ name: "types", status: "failed", conclusion: "failure", url: "https://checks.example/types" },
					],
				},
			}),
		);

		const ciPart = parts.find((part) => part.key === "ci");
		expect(ciPart?.links).toEqual([
			{ label: "unit", href: "https://checks.example/unit", title: "failure" },
			{ label: "lint", href: "https://checks.example/lint", title: "failure" },
			{ label: "build", href: "https://checks.example/build", title: "failure" },
		]);
		expect(ciPart?.overflowLabel).toBe("+1 check");
	});

	it("prefers the submitted review summary over inline comments", () => {
		const parts = prSummaryParts(
			summary({
				review: {
					decision: "changes_requested",
					hasUnresolvedHumanComments: true,
					unresolvedBy: [
						{
							reviewerId: "alice",
							count: 2,
							reviewUrl: "https://github.com/acme/repo/pull/7#pullrequestreview-1",
							links: [
								{
									url: "https://github.com/acme/repo/pull/7#discussion_r1",
									file: "main.go",
									line: 12,
									autoInjectReview: true,
								},
								{
									url: "https://github.com/acme/repo/pull/7#discussion_r2",
									file: "test.go",
									line: 20,
									autoInjectReview: true,
								},
							],
						},
					],
				},
			}),
		);

		expect(parts.find((part) => part.key === "review")?.links[0]).toMatchObject({
			label: "alice +1",
			href: "https://github.com/acme/repo/pull/7#pullrequestreview-1",
			title: "Open requested-changes review from alice",
		});
	});

	it("falls back to the first inline comment when no review summary exists", () => {
		const parts = prSummaryParts(
			summary({
				review: {
					decision: "changes_requested",
					hasUnresolvedHumanComments: true,
					unresolvedBy: [
						{
							reviewerId: "alice",
							count: 2,
							links: [
								{
									url: "https://github.com/acme/repo/pull/7#discussion_r1",
									file: "main.go",
									line: 12,
									autoInjectReview: true,
								},
								{
									url: "https://github.com/acme/repo/pull/7#discussion_r2",
									file: "test.go",
									line: 20,
									autoInjectReview: true,
								},
							],
						},
					],
				},
			}),
		);

		expect(parts.find((part) => part.key === "review")?.links[0]).toMatchObject({
			label: "alice +1",
			href: "https://github.com/acme/repo/pull/7#discussion_r1",
			title: "2 unresolved comments from alice",
		});
	});

	it("falls back to the PR page when review summary and inline comment URLs are missing", () => {
		const parts = prSummaryParts(
			summary({
				url: "https://github.com/acme/repo/issues/7",
				htmlUrl: "https://github.com/acme/repo/issues/7",
				review: {
					decision: "changes_requested",
					hasUnresolvedHumanComments: true,
					unresolvedBy: [{ reviewerId: "alice", count: 1, links: [] }],
				},
			}),
		);

		expect(parts.find((part) => part.key === "review")?.links[0]).toMatchObject({
			label: "alice",
			href: "https://github.com/acme/repo/pull/7",
			title: "Open pull request for alice",
		});
	});

	it("shows bot reviewers with a bot label", () => {
		const parts = prSummaryParts(
			summary({
				review: {
					decision: "changes_requested",
					hasUnresolvedHumanComments: false,
					unresolvedBy: [
						{
							reviewerId: "codex",
							count: 0,
							reviewUrl: "https://github.com/acme/repo/pull/7#pullrequestreview-2",
							isBot: true,
							links: [],
						},
					],
				},
			}),
		);

		expect(parts.find((part) => part.key === "review")?.links[0]).toMatchObject({
			label: "codex bot",
			href: "https://github.com/acme/repo/pull/7#pullrequestreview-2",
			title: "Open requested-changes review from codex bot",
		});
	});

	it("links merge conflicts to the PR page instead of the host's conflicts subpage", () => {
		const parts = prSummaryParts(
			summary({
				url: "https://github.com/acme/repo/issues/7",
				htmlUrl: "https://github.com/acme/repo/issues/7",
				mergeability: {
					state: "conflicting",
					reasons: [],
					prUrl: "https://github.com/acme/repo/issues/7",
				},
			}),
		);

		expect(parts.find((part) => part.key === "merge")).toMatchObject({
			status: "Conflict",
			summary: undefined,
		});
		expect(parts.find((part) => part.key === "merge")?.links[0]).toMatchObject({
			label: "conflicts",
			href: "https://github.com/acme/repo/pull/7",
		});
	});

	it("keeps closed or merged PR summaries to the three status parts", () => {
		const parts = prSummaryParts(
			summary({
				state: "merged",
				ci: {
					autoInjectCI: true,
					state: "failing",
					failingChecks: [{ name: "unit", status: "failed", conclusion: "failure" }],
				},
				review: { decision: "changes_requested", hasUnresolvedHumanComments: true, unresolvedBy: [] },
				mergeability: { state: "conflicting", reasons: ["conflicts"], prUrl: "https://github.com/acme/repo/pull/7" },
			}),
		);

		expect(parts).toHaveLength(3);
		expect(parts.find((part) => part.key === "merge")?.links).toEqual([]);
		expect(parts.find((part) => part.key === "review")?.links).toEqual([]);
	});

	it("puts draft readiness under Review", () => {
		const parts = prSummaryParts(
			summary({ state: "draft", review: { decision: "none", hasUnresolvedHumanComments: false, unresolvedBy: [] } }),
		);

		expect(parts.find((part) => part.key === "review")).toMatchObject({
			status: "None",
			summary: "Draft PR · Not ready for review",
		});
	});
});

// A terminated session's PR record never refreshes on its own, so a card
// opened onto it must not render an ancient snapshot as live: stale facts
// hide the green merge verdict and hold the Merge button until the one-shot
// refresh reconciles them (#338).
describe("prFactsStale", () => {
	const now = Date.parse("2026-11-15T12:00:00Z");

	it("marks facts past the freshness threshold", () => {
		const old = new Date(now - PR_FACTS_STALE_MS - 60_000).toISOString();
		const fresh = new Date(now - 60_000).toISOString();
		expect(prFactsStale(summary({ lastSeenAt: old }), now)).toBe(true);
		expect(prFactsStale(summary({ lastSeenAt: fresh }), now)).toBe(false);
	});

	it("falls back to the observation stamps when the cursor is missing", () => {
		const old = new Date(now - PR_FACTS_STALE_MS - 60_000).toISOString();
		expect(prFactsStale(summary({ lastSeenAt: undefined, observedAt: old }), now)).toBe(true);
		expect(prFactsStale(summary({ lastSeenAt: undefined, observedAt: old, updatedAt: old }), now)).toBe(true);
	});

	it("reads a zero observation stamp as stale, never as ancient-beyond-epoch", () => {
		expect(prFactsStale(summary({ lastSeenAt: undefined, observedAt: "0001-01-01T00:00:00Z", updatedAt: "0001-01-01T00:00:00Z" }), now)).toBe(true);
	});

	it("downgrades a stale green merge verdict to the stale badge", () => {
		// The presentation reads the real clock, so age the stamp from it.
		const old = new Date(Date.now() - PR_FACTS_STALE_MS - 60_000).toISOString();
		const stale = summary({ lastSeenAt: old });
		const presentation = prCardPresentation(stale);
		expect(presentation.primary.label).not.toBe("Ready to merge");
		expect(presentation.primary.tone).toBe("warning");
		expect(presentation.readiness?.tone).toBe("warning");
		expect(presentation.readiness?.label).toMatch(/old/);
		// Fresh facts keep the green verdict. The presentation reads the real
		// clock here too, so the fresh stamp moves with it — a fixed date rots
		// past the threshold and fails the suite from then on.
		const freshPresentation = prCardPresentation(summary({ lastSeenAt: new Date(Date.now() - 60_000).toISOString() }));
		expect(freshPresentation.primary.label).toBe("Ready to merge");
		expect(freshPresentation.readiness?.tone).toBe("success");
	});

	it("judges freshness by observation stamps alone, never by the PR's own update time", () => {
		// A quiet PR's updatedAt says when it last changed, not when AO last
		// looked: read as freshness, it marks every settled card stale.
		const quiet = new Date(now - PR_FACTS_STALE_MS - 60_000).toISOString();
		expect(prFactsStale(summary({ lastSeenAt: undefined, observedAt: undefined, updatedAt: quiet }), now)).toBe(false);
	});

	it("never marks a merged or closed pull request stale", () => {
		const old = new Date(now - PR_FACTS_STALE_MS - 60_000).toISOString();
		expect(prFactsStale(summary({ state: "merged", lastSeenAt: old }), now)).toBe(false);
		expect(prFactsStale(summary({ state: "closed", lastSeenAt: old }), now)).toBe(false);
	});

	it("does not judge a PR known only from session facts stale while its summary loads", () => {
		const old = new Date(now - PR_FACTS_STALE_MS - 60_000).toISOString();
		const fact: PullRequestFacts = { url: "https://github.com/acme/repo/pull/7", number: 7, state: "open", ci: "passing", review: "approved", mergeability: "mergeable", reviewComments: false, updatedAt: old };
		const [placeholder] = sessionPRDisplaySummaries(sessionWith({ prs: [fact] }), []);
		expect(prFactsStale(placeholder!, now)).toBe(false);
		expect(prCardPresentation(placeholder!).primary.label).toBe("Ready to merge");
	});
});

describe("ciDataStale", () => {
	const now = Date.parse("2026-06-15T12:00:00Z");

	it("marks open PRs whose observer stopped refreshing", () => {
		expect(ciDataStale(summary({ lastSeenAt: "2026-06-15T11:44:00Z" }), now)).toBe(true);
		expect(ciDataStale(summary({ lastSeenAt: "2026-06-15T11:50:00Z" }), now)).toBe(false);
		expect(ciDataStale(summary({ lastSeenAt: undefined }), now)).toBe(false);
	});

	it("keeps a quiet green PR fresh while the observer keeps seeing it", () => {
		// ciObservedAt is a change timestamp: frozen while checks stay green.
		// Only the observer's lastSeen cursor may drive the staleness verdict.
		expect(
			ciDataStale(summary({ ciObservedAt: "2026-06-15T09:00:00Z", lastSeenAt: "2026-06-15T11:50:00Z" }), now),
		).toBe(false);
		expect(
			ciDataStale(summary({ ciObservedAt: freshIso(), lastSeenAt: "2026-06-15T11:44:00Z" }), now),
		).toBe(true);
	});

	it("ignores terminal PR states", () => {
		expect(ciDataStale(summary({ state: "merged", lastSeenAt: "2026-06-15T11:44:00Z" }), now)).toBe(false);
		expect(ciDataStale(summary({ state: "closed", lastSeenAt: "2026-06-15T11:44:00Z" }), now)).toBe(false);
	});

	it("surfaces the stale note in the CI part summary", () => {
		const parts = prSummaryParts(summary({ lastSeenAt: "2026-06-15T11:00:00Z" }));
		expect(parts.find((part) => part.key === "ci")?.summary).toBe("Data may be stale");
	});

	it("keeps fresh PR CI summaries clean", () => {
		const parts = prSummaryParts(summary({}));
		expect(parts.find((part) => part.key === "ci")?.summary).toBeUndefined();
	});
});

describe("pull request repositories", () => {
	it("reads owner/name from GitHub and GitLab pull request URLs", async () => {
		const { prRepositoryFromUrl } = await import("./pr-display");
		expect(prRepositoryFromUrl("https://github.com/acme/11x/pull/12")).toBe("acme/11x");
		expect(prRepositoryFromUrl("https://gitlab.com/acme/app/-/merge_requests/3")).toBe("acme/app");
		expect(prRepositoryFromUrl("not a url")).toBeUndefined();
	});

	it("tells when a session's pull requests span repositories", async () => {
		const { prsSpanRepositories } = await import("./pr-display");
		expect(prsSpanRepositories([{ url: "https://github.com/acme/a/pull/1" }, { url: "https://github.com/acme/a/pull/2" }])).toBe(false);
		expect(prsSpanRepositories([{ url: "https://github.com/acme/a/pull/1" }, { url: "https://github.com/acme/b/pull/1" }])).toBe(true);
	});
});

// The "Ready to merge" zone comes from the session status the daemon derives
// from PR facts, and the PR card's Merge button from prCanMerge over the same
// facts. One PR must never speak with two voices (issue #335): each row pins
// the status the daemon's pipeline (backend/pkg/contract prPipelineStatus)
// derives from those facts, and asserts the zone it maps to agrees with the
// card's gate on those very facts. The contract's own tests pin the daemon
// half; this table pins the renderer half, so neither side can drift apart.
describe("merge zone matches the card merge gate", () => {
	type Facts = {
		state?: SessionPRSummary["state"];
		ci: SessionPRSummary["ci"]["state"];
		review: SessionPRSummary["review"]["decision"];
		mergeability: SessionPRSummary["mergeability"]["state"];
		comments?: boolean;
		/** The AO review pass's live status, as the card receives it. */
		ao?: PRReviewState["status"];
	};

	const rows: { name: string; facts: Facts; status: SessionStatus }[] = [
		{ name: "all gates green", facts: { ci: "passing", review: "none", mergeability: "mergeable" }, status: "mergeable" },
		{ name: "green with approval", facts: { ci: "passing", review: "approved", mergeability: "mergeable" }, status: "approved" },
		{ name: "green with nothing checking the head", facts: { ci: "none", review: "none", mergeability: "mergeable" }, status: "mergeable" },
		{ name: "AO review still running", facts: { ci: "passing", review: "none", mergeability: "mergeable", ao: "running" }, status: "merge_blocked" },
		{ name: "required review not submitted", facts: { ci: "passing", review: "review_required", mergeability: "mergeable" }, status: "merge_blocked" },
		{ name: "provider blocks the merge", facts: { ci: "passing", review: "none", mergeability: "blocked" }, status: "merge_blocked" },
		{ name: "changes requested", facts: { ci: "passing", review: "changes_requested", mergeability: "mergeable" }, status: "changes_requested" },
		{ name: "unresolved comments", facts: { ci: "passing", review: "none", mergeability: "mergeable", comments: true }, status: "commented" },
		{ name: "checks still unread", facts: { ci: "unknown", review: "none", mergeability: "mergeable" }, status: "pr_open" },
		{ name: "checks failing", facts: { ci: "failing", review: "none", mergeability: "mergeable" }, status: "ci_failed" },
		{ name: "conflicts with the base", facts: { ci: "passing", review: "none", mergeability: "conflicting" }, status: "pr_open" },
		{ name: "draft", facts: { state: "draft", ci: "passing", review: "none", mergeability: "mergeable" }, status: "draft" },
	];

	it.each(rows)("$name: status $status speaks with one voice", ({ facts, status }) => {
		const pr = summary({
			state: facts.state ?? "open",
			ci: { ...summary().ci, state: facts.ci },
			review: { ...summary().review, decision: facts.review, hasUnresolvedHumanComments: facts.comments ?? false },
			mergeability: { ...summary().mergeability, state: facts.mergeability },
		});
		const aoReview: PRReviewState | undefined = facts.ao
			? { status: facts.ao, prUrl: pr.url, prNumber: pr.number, title: pr.title, targetSha: pr.headSha }
			: undefined;
		const zone = attentionZone(status);
		if (prCanMerge(pr, aoReview)) expect(zone).toBe("merge");
		else expect(zone).not.toBe("merge");
	});
});

// Issue #394: after a payload refresh the card must speak the new state for
// every lifecycle value, from session facts alone and from an enriched
// summary alike — the badge cannot cling to the previous verdict.
describe("pr card badge per state after a payload refresh", () => {
	const rows = [
		["open", { ci: "passing", mergeability: "mergeable" }, { key: "merge", label: "Ready to merge" }],
		["draft", { ci: "passing", mergeability: "unknown" }, { key: "lifecycle", label: "Draft pull request" }],
		["merged", { ci: "passing", mergeability: "mergeable" }, { key: "lifecycle", label: "Pull request merged" }],
		["closed", { ci: "passing", mergeability: "mergeable" }, { key: "lifecycle", label: "Pull request closed" }],
	] as const;

	it.each(rows)("%s renders its badge from the facts", (state, gate, badge) => {
		const fact: PullRequestFacts = {
			url: "https://github.com/acme/repo/pull/7",
			number: 7,
			state,
			ci: gate.ci,
			review: "none",
			mergeability: gate.mergeability,
			reviewComments: false,
			updatedAt: freshIso(),
		};
		const card = sessionPRDisplaySummaries(session([fact]))[0];
		expect(prCardPresentation(card).primary).toMatchObject(badge);
	});

	it.each(rows)("%s renders its badge from a refreshed summary", (state, gate, badge) => {
		const card = sessionPRDisplaySummaries(session([]), [summary({
			state,
			ci: { ...summary().ci, state: gate.ci },
			review: { ...summary().review, decision: "none", hasUnresolvedHumanComments: false },
			mergeability: { ...summary().mergeability, state: gate.mergeability },
		})])[0];
		expect(prCardPresentation(card).primary).toMatchObject(badge);
	});
});
