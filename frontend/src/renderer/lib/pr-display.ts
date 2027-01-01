import type { SessionPRSummary } from "../hooks/useSessionScmSummary";
import { sortedPRs, type PRState, type PullRequestFacts, type WorkspaceSession } from "../types/workspace";
import type { PRReviewState, ReviewRunFacts } from "./session-reviews";
import { formatTimeTerse } from "./format-time";
import { appI18n, type PluralMessageKey } from "../i18n";
import type {
	PRCardPresentation,
	PRCardStatus,
	PRDisplayTone,
	PRNoun,
	PRStatusRow,
	PRSummaryLink,
	PRSummaryPart,
} from "@aoagents/product-ui";

export type {
	PRCardPresentation,
	PRCardStatus,
	PRDisplayTone,
	PRNoun,
	PRSummaryLink,
	PRSummaryPart,
	PRSummaryPartKey,
} from "@aoagents/product-ui";

function detectProviderFromUrl(url: string): "github" | "gitlab" {
	if (url.includes("/-/merge_requests/")) return "gitlab";
	return "github";
}

const prStateRank: Record<PRState, number> = { open: 0, draft: 1, merged: 2, closed: 3 };
const ciStates = new Set<SessionPRSummary["ci"]["state"]>(["unknown", "pending", "passing", "failing", "none"]);
const reviewDecisions = new Set<SessionPRSummary["review"]["decision"]>([
	"none",
	"approved",
	"changes_requested",
	"review_required",
]);
const mergeabilityStates = new Set<SessionPRSummary["mergeability"]["state"]>([
	"unknown",
	"mergeable",
	"conflicting",
	"blocked",
	"unstable",
]);

export const prNounKeys: Record<PRNoun, PluralMessageKey> = {
	check: "pr.noun.check",
	comment: "pr.noun.comment",
	file: "pr.noun.file",
	line: "pr.noun.line",
	reason: "pr.noun.reason",
	reviewer: "pr.noun.reviewer",
};

export function comparePRDisplaySummaries(a: SessionPRSummary, b: SessionPRSummary): number {
	return prStateRank[a.state] - prStateRank[b.state] || a.number - b.number;
}

export function prBrowserUrl(pr: SessionPRSummary): string {
	return prBaseUrl(pr) ?? pr.htmlUrl ?? pr.url;
}

export function prChecksUrl(pr: SessionPRSummary): string | undefined {
	try {
		const url = new URL(prBrowserUrl(pr));
		if (url.hostname.toLowerCase() !== "github.com" || !/\/pull\/\d+\/?$/.test(url.pathname)) return undefined;
		return `${url.origin}${url.pathname.replace(/\/$/, "")}/checks`;
	} catch {
		return undefined;
	}
}

// Older daemons and cloud responses can omit the provider's explanation list.
// Keep the display layer tolerant of that wire-format drift because the PR
// card is rendered as soon as the inspector tab opens.
function mergeReasons(pr: SessionPRSummary): string[] {
	return pr.mergeability.reasons ?? [];
}

/**
 * Canonical identity key for deduplication. Reuses the URL normalization
 * from `prURL` (which normalizes GitHub issues→pull, strips query/fragment,
 * and handles GitLab MR paths). When the URL is absent or unrecognized
 * (e.g. API URLs), falls back to `number:${number}` so the enriched summary
 * still matches the session fact.
 */
function canonicalKey(url: string, number: number): string {
	return canonicalURL(url) || `number:${number}`;
}

function canonicalURL(rawUrl: string): string | undefined {
	return prURL({ url: rawUrl, htmlUrl: rawUrl, mergeability: { prUrl: rawUrl } } as SessionPRSummary);
}

export function sessionPRDisplaySummaries(
	session: WorkspaceSession,
	summaries: SessionPRSummary[] = [],
): SessionPRSummary[] {
	// Key by canonical web URL so a GitHub PR #7 and a GitLab MR #7 (or any
	// same-numbered PRs across providers/repos) both appear instead of one
	// hiding the other. The key normalizes known URL shapes (e.g. GitHub
	// issues/7 → pull/7, query params/fragments stripped) so the same PR
	// observed under different URL variants collapses to one card.
	// Non-standard URLs (API URLs, etc.) fall back to `number:${number}` so
	// the enriched summary still matches the session fact.
	const summariesByUrl = new Map<string, SessionPRSummary>();
	for (const s of summaries) {
		const key = canonicalKey(s.url, s.number);
		if (!summariesByUrl.has(key)) summariesByUrl.set(key, s);
	}
	const seen = new Set<string>();
	const fromFactsMap = new Map<string, SessionPRSummary>();
	for (const pr of sortedPRs(session)) {
		const key = canonicalKey(pr.url, pr.number);
		seen.add(key);
		if (!fromFactsMap.has(key)) {
			fromFactsMap.set(key, summariesByUrl.get(key) ?? sessionPRFactToSummary(session, pr));
		}
	}
	const summaryOnly = [...summariesByUrl.values()].filter((s) => !seen.has(canonicalKey(s.url, s.number)));
	return [...fromFactsMap.values(), ...summaryOnly].sort(comparePRDisplaySummaries);
}

function sessionPRFactToSummary(session: WorkspaceSession, pr: PullRequestFacts): SessionPRSummary {
	return {
		url: pr.url,
		htmlUrl: pr.url,
		number: pr.number,
		title: session.title,
		state: pr.state,
		provider: detectProviderFromUrl(pr.url),
		repo: session.workspaceName,
		author: "",
		sourceBranch: session.branch ?? "",
		targetBranch: "",
		headSha: "",
		additions: 0,
		deletions: 0,
		changedFiles: 0,
		ci: {
			autoInjectCI: true,
			state: toCIState(pr.ci),
			failingChecks: pr.failingChecks ?? [],
		},
		review: {
			decision: toReviewDecision(pr.review),
			hasUnresolvedHumanComments: pr.reviewComments,
			unresolvedBy: [],
		},
		mergeability: {
			state: toMergeabilityState(pr.mergeability),
			reasons: [],
			prUrl: pr.url,
			conflictFiles: [],
		},
		// Session facts say when the PR last changed, not when it was last
		// observed: the observation stamps arrive with its summary.
		updatedAt: pr.updatedAt,
	};
}

export function prStatusRows(pr: SessionPRSummary): PRStatusRow[] {
	return prSummaryParts(pr).map((part) => ({
		key: part.key,
		label: part.label,
		value: part.status,
		detail: part.key === "merge" ? formatDiffSummary(pr) : undefined,
		tone: part.tone,
	}));
}

/**
 * Reduces provider facts to one next-action headline for compact PR cards.
 * The detailed three-row presentation remains available for dense reports,
 * but cards should not repeat the same blocker under Merge and Review.
 */
export function prCardPresentation(pr: SessionPRSummary, aoReview?: PRReviewState, aoReviewLoading = false): PRCardPresentation {
	const stale = prFactsStale(pr);
	const aoHold = aoReviewHoldsMerge(pr, aoReview);
	let primary: PRCardStatus;
	if (pr.state === "merged") {
		primary = cardStatus("lifecycle", "pr.card.merged", "success");
	} else if (pr.state === "closed") {
		primary = cardStatus("lifecycle", "pr.card.closed", "passive");
	} else if (pr.ci.state === "failing") {
		primary = cardStatus("ci", "pr.card.checksFailing", "error", ciSummary(pr), ciLinks(pr));
	} else if (pr.mergeability.state === "conflicting") {
		primary = cardStatus("merge", "pr.card.mergeConflict", "error", mergeSummary(pr), mergeLinks(pr));
	} else if (pr.review.decision === "changes_requested" || pr.review.hasUnresolvedHumanComments) {
		primary = cardStatus("review", "pr.card.changesRequested", "warning", reviewSummary(pr), reviewLinks(pr));
	} else if (pr.review.decision === "review_required") {
		primary = cardStatus("review", "pr.card.reviewRequired", "review", appI18n.t("pr.card.reviewRequiredDetail"));
	} else if (pr.ci.state === "pending") {
		primary = pr.readinessCheck
			? cardStatus("ci", "pr.card.checkFailed", "error", readinessCheckDetail(pr), [], prChecksUrl(pr))
			: cardStatus("ci", "pr.card.checksPending", "validating", undefined, [], prChecksUrl(pr), true, pr.ciPendingSince ?? undefined);
	} else if (ciCancelled(pr)) {
		primary = cardStatus("ci", "pr.card.checksCancelled", "passive", undefined, [], prChecksUrl(pr));
	} else if (pr.ci.state === "unknown") {
		primary = pr.readinessCheck
			? cardStatus("ci", "pr.card.checkFailed", "error", readinessCheckDetail(pr), [], prChecksUrl(pr))
			: cardStatus("ci", "pr.card.checksLoading", "passive", undefined, [], prChecksUrl(pr), true);
	} else if (pr.mergeability.state === "blocked" || pr.mergeability.state === "unstable") {
		primary = cardStatus(
			"merge",
			visibleMergeReasons(pr).length === 0 ? "pr.card.mergeUnavailable" : "pr.card.mergeBlocked",
			"warning",
			mergeSummary(pr),
			mergeLinks(pr),
		);
	} else if (pr.state === "draft") {
		primary = cardStatus("lifecycle", "pr.card.draft", "neutral");
	} else if (aoHold === "changes_requested") {
		// The provider is satisfied and only AO's standing verdict holds the merge
		// (issue #514): the headline says so instead of "Ready to merge".
		primary = cardStatus("merge", "pr.card.mergeBlocked", "warning");
	} else if (pr.mergeability.state === "mergeable") {
		primary = cardStatus("merge", "pr.card.readyToMerge", "success");
	} else if (pr.review.decision === "approved") {
		primary = cardStatus("review", "pr.card.reviewApproved", "success");
	} else {
		primary = cardStatus("lifecycle", "pr.card.open", "neutral");
	}
	// Stale facts are a snapshot, not live state (#338, issue #403): whatever
	// the snapshot said, the badge names the facts' age until a refresh lands.
	if (stale) primary = staleFactsStatus(pr);

	// A draft is an open PR to the readiness rules: the provider reports it
	// blocked, and the facts below (checks, review verdict, AO review) say what
	// stands between it and a merge. A draft card used to stop at the
	// "Merge blocked" headline with none of that (issue #503).
	const readinessState = pr.state === "open" || pr.state === "draft";
	const supporting: PRCardStatus[] = [];
	if (readinessState && primary.key !== "ci") {
		if (pr.ci.state === "passing") {
			supporting.push(cardStatus("ci", "pr.card.checksPassing", "success", undefined, [], prChecksUrl(pr)));
		} else if (pr.ci.state === "pending") {
			supporting.push(cardStatus("ci", "pr.card.checksPending", "validating", undefined, [], prChecksUrl(pr), true, pr.ciPendingSince ?? undefined));
		} else if (ciCancelled(pr)) {
			supporting.push(cardStatus("ci", "pr.card.checksCancelled", "passive", undefined, [], prChecksUrl(pr)));
		} else if (pr.ci.state === "unknown") {
			supporting.push(cardStatus("ci", "pr.card.checksLoading", "passive", undefined, [], prChecksUrl(pr), true));
		} else if (pr.ci.state === "none") {
			// Terminal provider verdict, not a load (issue #170): the head commit
			// has no checks, so this row must never breathe.
			supporting.push(cardStatus("ci", "pr.card.noChecks", "passive", undefined, [], prChecksUrl(pr)));
		}
	}
	if (readinessState) {
		const statusRows: PRCardStatus[] = [];
		if (pr.mergeability.state === "conflicting") {
			statusRows.push(cardStatus("merge", "pr.card.mergeConflict", "error", undefined, mergeLinks(pr)));
		}
		if (pr.ci.state === "passing") {
			statusRows.push(cardStatus("ci", "pr.card.checksPassing", "success", undefined, [], prChecksUrl(pr)));
		} else if (pr.ci.state === "failing") {
			statusRows.push(cardStatus("ci", "pr.card.checksFailing", "error", undefined, [], prChecksUrl(pr)));
		} else if (mergeReasons(pr).includes("github_checks_unavailable")) {
			statusRows.push(cardStatus("ci", "pr.card.checksUnavailable", "warning", undefined, [], prChecksUrl(pr)));
		} else if (pr.ci.state === "none") {
			statusRows.push(cardStatus("ci", "pr.card.noChecks", "passive", undefined, [], prChecksUrl(pr)));
		} else if (ciCancelled(pr)) {
			statusRows.push(cardStatus("ci", "pr.card.checksCancelled", "neutral", undefined, [], prChecksUrl(pr)));
		} else if (pr.ci.state === "pending" || pr.ci.state === "unknown") {
			// A repeatedly failing readiness pipeline replaces the breathing
			// "Checking" row with the explicit error row (issue #306).
			statusRows.push(pr.readinessCheck
				? cardStatus("ci", "pr.card.checkFailed", "error", readinessCheckDetail(pr), [], prChecksUrl(pr))
				: cardStatus("ci", pr.ci.state === "pending" ? "pr.card.checksPending" : "pr.card.checksLoading", pr.ci.state === "pending" ? "validating" : "passive", undefined, [], prChecksUrl(pr), true, pr.ci.state === "pending" ? pr.ciPendingSince ?? undefined : undefined));
		}
		statusRows.push(reviewVerdictRow(pr));
		// Independent of the review status above: the GitHub requirement and the
		// AO reviewer verdict are separate facts and never merge into one row.
		const aoRow = aoReviewCardRow(pr, aoReview);
		if (aoRow) statusRows.push(aoRow);
		const mergeable = prCanMerge(pr, aoReview);
		if (stale) {
			// Nothing on a stale card keeps breathing and no readiness is claimed
			// from it: the rows above stay as what the snapshot last said, and the
			// verdict line names the facts' age instead.
			const still = (status: PRCardStatus): PRCardStatus => (status.breathe ? { ...status, breathe: false } : status);
			return { primary, supporting: supporting.map(still), statusRows: statusRows.map(still), readiness: {
				label: staleFactsLabel(pr),
				detail: staleFactsDetail(pr),
				tone: "warning",
			} };
		}
		if (mergeReasons(pr).includes("github_checks_unavailable")) {
			return { primary, supporting, statusRows, readiness: {
				label: appI18n.t("pr.merge.accessLost"),
				detail: appI18n.t("pr.merge.checksUnavailableDetail"),
				tone: "warning",
			} };
		}
		if (hasLostGitHubAccess(pr)) {
			return { primary, supporting, statusRows, readiness: {
				label: appI18n.t("pr.merge.accessLost"),
				detail: appI18n.t("pr.merge.accessLostDetail"),
				tone: "warning",
			} };
		}
		// A repeatedly failing readiness pipeline must never read as an endless
		// silent "Checking" (issue #306): surface the reason and the retry
		// schedule. The backend only sets readinessCheck past its failure
		// threshold, so its presence alone is the error state.
		if (pr.readinessCheck) {
			return { primary, supporting, statusRows, readiness: {
				label: appI18n.t("pr.merge.checkFailed"),
				detail: readinessCheckDetail(pr),
				tone: "error",
			} };
		}
		if (ciCancelled(pr)) {
			return { primary, supporting, statusRows, readiness: {
				label: appI18n.t("pr.card.checksCancelled"),
				detail: appI18n.t("pr.merge.checksCancelledDetail"),
				tone: "neutral",
			} };
		}
		const checkingProvider = pr.ci.state === "pending" || pr.ci.state === "unknown" || pr.mergeability.state === "unknown";
		// An approved, settled draft with nothing else in the way: the provider
		// blocks the merge only because the PR is a draft, so the verdict names
		// that instead of reading as a failure, and says what unblocks it and
		// who acts (issue #503). The provider's own reason list is the authority
		// on "only": behind_base, ci_failing or discussions_unresolved beside
		// "draft" keep the plain not-mergeable verdict, matching the merge row
		// that links those reasons. An empty list (older daemons) passes.
		const providerOnlyBlocksDraft = pr.state === "draft"
			&& !checkingProvider
			&& reviewAllowsMerge(pr.review.decision)
			&& !pr.review.hasUnresolvedHumanComments
			&& !pr.readinessCheck
			&& pr.mergeability.state !== "conflicting"
			&& visibleMergeReasons(pr).every((reason) => reason === "draft")
			&& (pr.ci.state === "passing" || pr.ci.state === "none");
		// A cached draft summary can arrive before the first AO verdict.
		// Wait before claiming draft-only readiness, but keep known blockers visible.
		const checkingReadiness = checkingProvider || (providerOnlyBlocksDraft && aoReviewLoading);
		if (providerOnlyBlocksDraft && !aoReviewLoading) {
			// A provider decision of "none" waives a requirement, it isn't an
			// approval. Only an existing AO hold can require a re-review.
			const approved = aoApprovedHead(pr, aoReview);
			const pendingVerdict = aoReview && aoReview.status !== "ineligible" && !approved
				&& (aoReview.status !== "needs_review" || aoReview.latestRun || aoReview.previousRun);
			if (aoHold || pendingVerdict) {
				return { primary, supporting, statusRows, readiness: {
					label: appI18n.t(aoHold ? "pr.merge.notMergeableYet" : "pr.card.draft"),
					detail: aoHold === "changes_requested" ? appI18n.t("pr.merge.reasonAoChangesRequested")
						: aoHold === "running" ? undefined : appI18n.t("inspector.review.runLatest"),
					tone: aoHold === "changes_requested" ? "warning" : "neutral",
				} };
			}
			return { primary, supporting, statusRows, readiness: {
				label: appI18n.t("pr.merge.draftOnlyBlocker"),
				detail: approved || pr.review.decision === "approved" ? appI18n.t("pr.merge.draftOnlyBlockerDetail") : undefined,
				tone: "neutral",
			} };
		}
		return { primary, supporting, statusRows, readiness: {
			label: appI18n.t(checkingReadiness ? "pr.merge.checkingReadiness" : mergeable ? "pr.merge.mergeable" : "pr.merge.notMergeableYet"),
			detail: checkingReadiness ? appI18n.t("pr.merge.checkingDetail") : mergeReadinessDetail(pr, aoHold === "changes_requested"),
			tone: checkingReadiness ? "neutral" : mergeable ? "success" : "error",
			breathe: checkingReadiness,
		} };
	}
	return { primary, supporting };
}

function cardStatus(
	key: PRCardStatus["key"],
	labelKey:
		| "pr.card.merged"
		| "pr.card.closed"
		| "pr.card.checksFailing"
		| "pr.card.mergeConflict"
		| "pr.card.changesRequested"
		| "pr.card.reviewRequired"
		| "pr.card.mergeBlocked"
		| "pr.card.mergeUnavailable"
		| "pr.card.checksPending"
		| "pr.card.checksLoading"
		| "pr.card.checkFailed"
		| "pr.card.noChecks"
		| "pr.card.checksUnavailable"
		| "pr.card.checksCancelled"
		| "pr.card.draft"
		| "pr.card.readyToMerge"
		| "pr.card.reviewApproved"
		| "pr.card.open"
		| "pr.card.checksPassing"
		| "pr.card.reviewStatus"
		| "pr.card.aoReviewApproved"
		| "pr.card.aoReviewChangesRequested"
		| "pr.card.aoReviewFailed"
		| "pr.card.aoReviewCancelled"
		| "pr.card.aoReviewQueued"
		| "pr.card.aoReviewRunning"
		| "pr.card.aoReviewStalled"
		| "pr.card.aoReviewOutdated"
		| "pr.facts.stale",
	tone: PRDisplayTone,
	detail?: string,
	links: PRSummaryLink[] = [],
	href?: string,
	breathe = false,
	since?: string,
): PRCardStatus {
	return { key, label: appI18n.t(labelKey), detail, href, breathe, since, links, tone, timeUnavailable: labelKey === "pr.card.checksPending" || labelKey === "pr.card.aoReviewRunning" ? appI18n.t("pr.card.timeUnavailable") : undefined };
}

// readinessCheckDetail composes the explicit error text for a PR whose
// readiness pipeline keeps failing: the provider failure reason plus the
// observer's next retry time. The countdown is computed at render time; the
// 15s summary refetch keeps it fresh enough for a seconds-scale schedule.
function readinessCheckDetail(pr: SessionPRSummary): string {
	const check = pr.readinessCheck;
	if (!check) return "";
	const reason = (check.lastError ?? "").trim();
	const seconds = secondsUntil(check.nextRetryAt);
	if (!reason) {
		return seconds === undefined ? "" : appI18n.t("pr.merge.checkRetryIn", { seconds });
	}
	return seconds === undefined ? reason : `${reason} ${appI18n.t("pr.merge.checkRetryIn", { seconds })}`;
}

function secondsUntil(iso: string | null | undefined): number | undefined {
	if (!iso) return undefined;
	const at = new Date(iso).getTime();
	if (Number.isNaN(at)) return undefined;
	// The window has already passed: the next poll picks the retry up, and no
	// honest countdown is left. "0s" read as a schedule with no backoff
	// (issue #403), so the line says the reason alone.
	const seconds = Math.ceil((at - Date.now()) / 1000);
	return seconds > 0 ? seconds : undefined;
}

// A run cancelled with no replacement: the backend reports unknown and lists the
// cancelled checks. It is settled, so it must not read as still loading.
function ciCancelled(pr: SessionPRSummary): boolean {
	return pr.ci.state === "unknown" && pr.ci.failingChecks.some((check) => check.status === "cancelled");
}

export function prCanMerge(pr: SessionPRSummary, aoReview?: PRReviewState): boolean {
	return (
		pr.state === "open" &&
		// "none" means the provider confirmed the head commit has no checks:
		// nothing can run or fail, so it cannot hold the merge back (issue #170).
		(pr.ci.state === "passing" || pr.ci.state === "none") &&
		pr.mergeability.state === "mergeable" &&
		reviewAllowsMerge(pr.review.decision) &&
		!pr.review.hasUnresolvedHumanComments &&
		// No AO review verdict holds the merge (#335, issue #514).
		!aoReviewHoldsMerge(pr, aoReview)
	);
}

// An AO review pass still running against this head holds the merge gate the
// same way the daemon's status gate does (#335): no Ready to merge while it
// works, whatever the provider facts say. So does a changes_requested verdict
// that no later review has lifted (issue #514): the verdict follows the PR
// across pushes, so a head no review has run against inherits it, and a pushed
// fix does not reopen the gate by itself.
function aoReviewHoldsMerge(pr: SessionPRSummary, ao: PRReviewState | undefined): "running" | "changes_requested" | undefined {
	if (ao?.status === "running") return "running";
	if (ao?.status === "changes_requested") return "changes_requested";
	return ao?.status === "needs_review" && outdatedAoRun(pr, ao)?.verdict === "changes_requested"
		? "changes_requested"
		: undefined;
}

function reviewAllowsMerge(decision: SessionPRSummary["review"]["decision"]): boolean {
	return decision === "approved" || decision === "none";
}

function reviewStatusDetail(pr: SessionPRSummary): string {
	switch (pr.review.decision) {
		case "approved": return appI18n.t("pr.review.requirementSatisfied");
		case "changes_requested": return appI18n.t("pr.review.changesActive");
		case "review_required": return appI18n.t("pr.review.requiredNotSubmitted");
		case "none": return appI18n.t("pr.review.notRequired");
	}
}

type PRReviewEntry = NonNullable<SessionPRSummary["review"]["reviews"]>[number];

// Each listed reviewer's newest counted verdict (a later comment or re-request
// of the other kind replaces their earlier one), and the buckets split by that
// newest verdict, oldest first, so the row's link and age name the newest one.
function latestVerdicts(reviews: PRReviewEntry[] = []): { approvedBy: PRReviewEntry[]; changesRequestedBy: PRReviewEntry[] } {
	const latest = new Map<string, PRReviewEntry>();
	for (const review of reviews) {
		if (review.verdict !== "approved" && review.verdict !== "changes_requested") continue;
		const seen = latest.get(review.reviewerId);
		if (!seen || Date.parse(review.submittedAt) >= Date.parse(seen.submittedAt)) latest.set(review.reviewerId, review);
	}
	const entries = [...latest.values()].sort((a, b) => Date.parse(a.submittedAt) - Date.parse(b.submittedAt));
	return {
		approvedBy: entries.filter((review) => review.verdict === "approved"),
		changesRequestedBy: entries.filter((review) => review.verdict === "changes_requested"),
	};
}

// The review row states what happened, not that a review column exists: the
// verdict in words, who gave it, how long ago, linked to that review (issue
// #503). Without listed reviews the verdict stands alone with its requirement
// detail; a pending or no-rule review has nothing to name or date yet.
function reviewVerdictRow(pr: SessionPRSummary): PRCardStatus {
	if (pr.review.decision !== "approved" && pr.review.decision !== "changes_requested") {
		return cardStatus("review", "pr.card.reviewStatus", reviewTone(pr.review.decision, pr.review.hasUnresolvedHumanComments), reviewStatusDetail(pr));
	}
	const changes = pr.review.decision === "changes_requested";
	const { approvedBy, changesRequestedBy } = latestVerdicts(pr.review.reviews);
	const verdicts = changes ? changesRequestedBy : approvedBy;
	const latest = verdicts.at(-1);
	const displayName = (review: PRReviewEntry) => (review.isBot ? appI18n.t("pr.botSuffix", { name: review.reviewerId }) : review.reviewerId);
	return {
		key: "review",
		label: verdicts.length > 0
			? appI18n.t(changes ? "pr.review.changesRequestedBy" : "pr.review.approvedBy", { names: verdicts.map(displayName).join(", ") })
			: appI18n.t(changes ? "pr.review.changesRequested" : "pr.review.approved"),
		detail: latest ? verdictAge(latest.submittedAt) : reviewStatusDetail(pr),
		href: latest?.reviewUrl || undefined,
		breathe: false,
		links: [],
		tone: changes ? "warning" : "success",
	};
}

// "2h ago", terse like the facts-age badge beside it; a verdict seconds old
// reads "just now" rather than "now ago".
function verdictAge(submittedAt: string): string {
	const age = formatTimeTerse(submittedAt);
	return appI18n.t(age === "now" ? "pr.review.verdictJustNow" : "pr.review.verdictAge", { age });
}

// A run recorded against a different head than the summary's current one is
// outdated. This re-checks `target_sha` locally because the PR summary and the
// reviews query refresh on different schedules; a stale approval must never
// present as current just because the reviews response lags a push.
function aoRunStale(pr: SessionPRSummary, targetSha: string | undefined): boolean {
	return Boolean(targetSha && pr.headSha && targetSha.toLowerCase() !== pr.headSha.toLowerCase());
}

function aoApprovedHead(pr: SessionPRSummary, ao: PRReviewState | undefined): boolean {
	const run = ao?.latestRun;
	return ao?.status === "up_to_date" && run?.verdict === "approved"
		&& (run.status === "complete" || run.status === "delivered")
		&& Boolean(pr.headSha && run.targetSha && !aoRunStale(pr, run.targetSha));
}

function aoReviewCardRow(pr: SessionPRSummary, ao: PRReviewState | undefined): PRCardStatus | undefined {
	if (!ao) return undefined;
	// `ao_review` keeps this row's React key and reviewDetailsAction handling
	// distinct from the GitHub review-decision row above.
	const latestStale = aoRunStale(pr, ao.latestRun?.targetSha);
	if (ao.status === "needs_review" && ao.stalled && !latestStale) {
		return cardStatus("ao_review", "pr.card.aoReviewStalled", "warning");
	}
	if (ao.status === "running" && !latestStale) {
		if (ao.latestRun && !ao.latestRun.startedAt) return cardStatus("ao_review", "pr.card.aoReviewQueued", "passive");
		return cardStatus("ao_review", "pr.card.aoReviewRunning", "neutral", undefined, [], undefined, true, ao.latestRun?.startedAt ?? undefined);
	}
	if (pr.state === "draft" && !latestStale && ao.status === "needs_review") {
		if (ao.latestRun?.status === "failed") return cardStatus("ao_review", "pr.card.aoReviewFailed", "warning");
		if (ao.latestRun?.status === "cancelled") return cardStatus("ao_review", "pr.card.aoReviewCancelled", "neutral");
	}
	if (pr.state === "draft" ? aoApprovedHead(pr, ao) : ao.status === "up_to_date" && !latestStale) {
		return cardStatus("ao_review", "pr.card.aoReviewApproved", "success");
	}
	if (ao.status === "changes_requested" && !latestStale) {
		return cardStatus("ao_review", "pr.card.aoReviewChangesRequested", "warning");
	}
	// A completed verdict against an older head: show it as outdated, never as
	// current.
	const outdated = outdatedAoRun(pr, ao);
	if (outdated?.verdict === "approved" || outdated?.verdict === "changes_requested") {
		return cardStatus(
			"ao_review",
			"pr.card.aoReviewOutdated",
			// A stale changes_requested still holds the merge gate, so it is not
			// a passive leftover (issue #514).
			outdated.verdict === "changes_requested" ? "warning" : "passive",
			appI18n.t(outdated.verdict === "approved" ? "pr.card.aoReviewApproved" : "pr.card.aoReviewChangesRequested"),
		);
	}
	return undefined;
}

// A stalled rerun can retain a verdict for this same head in previousRun.
// Otherwise a push can make latestRun stale; only a completed verdict can
// supersede the planner’s previousRun.
function outdatedAoRun(pr: SessionPRSummary, ao: PRReviewState): ReviewRunFacts | undefined {
	const run = ao.latestRun;
	if (!ao.stalled && run && aoRunStale(pr, run.targetSha)
		&& (run.status === "complete" || run.status === "delivered")
		&& (run.verdict === "approved" || run.verdict === "changes_requested")) {
		return run;
	}
	return ao.previousRun;
}

// The status rows above the verdict already show the conflict, checks, and
// review facts once each, so the verdict detail carries only what is not
// visible elsewhere on the card.
function mergeReadinessDetail(pr: SessionPRSummary, aoChangesRequested: boolean): string | undefined {
	if (pr.mergeability.state === "conflicting") return undefined;
	if (pr.review.hasUnresolvedHumanComments) return appI18n.t("pr.merge.reasonComments");
	if (pr.mergeability.state !== "mergeable") return providerBlockedDetail(pr);
	// The last thing left holding the merge: AO's verdict, and what lifts it.
	if (aoChangesRequested) return appI18n.t("pr.merge.reasonAoChangesRequested");
	return undefined;
}

function providerBlockedDetail(pr: SessionPRSummary): string {
	return appI18n.t("pr.merge.providerBlocked", { provider: pr.provider === "gitlab" ? "GitLab" : "GitHub" });
}

export function prSummaryParts(pr: SessionPRSummary): PRSummaryPart[] {
	return [
		{
			key: "ci",
			label: appI18n.t("pr.section.ci"),
			status: mergeReasons(pr).includes("github_checks_unavailable")
				? appI18n.t("pr.card.checksUnavailable")
				: ciCancelled(pr) ? appI18n.t("pr.card.checksCancelled") : ciLabel(pr.ci.state),
			summary: mergeReasons(pr).includes("github_checks_unavailable") ? appI18n.t("pr.merge.checksUnavailableDetail") : ciSummary(pr),
			links: ciLinks(pr),
			linkTotal: pr.ci.state === "failing" ? pr.ci.failingChecks.length : 0,
			overflowLabel: pr.ci.state === "failing" ? overflowLabel(pr.ci.failingChecks.length, 3, "check") : undefined,
			overflowNoun: "check",
			tone: ciTone(pr.ci.state),
		},
		{
			key: "merge",
			label: appI18n.t("pr.section.merge"),
			status: hasLostGitHubAccess(pr) ? appI18n.t("pr.merge.accessLost") : mergeabilityLabel(pr.mergeability.state),
			summary: hasLostGitHubAccess(pr) ? appI18n.t("pr.merge.accessLostDetail") : mergeSummary(pr),
			links: mergeLinks(pr),
			linkTotal: mergeLinkTotal(pr),
			overflowLabel: mergeOverflowLabel(pr),
			overflowNoun: mergeOverflowNoun(pr),
			tone: hasLostGitHubAccess(pr) ? "warning" : mergeabilityTone(pr.mergeability.state),
		},
		{
			key: "review",
			label: appI18n.t("pr.section.review"),
			status: reviewLabel(pr.review.decision),
			summary: reviewSummary(pr),
			links: reviewLinks(pr),
			linkTotal: reviewLinkTotal(pr),
			overflowLabel:
				pr.state === "draft" || pr.review.decision === "review_required"
					? undefined
					: overflowLabel(pr.review.unresolvedBy.length, 3, "reviewer"),
			overflowNoun: "reviewer",
			tone: reviewTone(pr.review.decision, pr.review.hasUnresolvedHumanComments),
		},
	];
}

export function prDiffSummary(pr: SessionPRSummary): string | undefined {
	const parts: string[] = [];
	if (pr.changedFiles > 0) {
		parts.push(`${pr.changedFiles} ${pluralize("file", pr.changedFiles)}`);
	}
	const lineDelta = formatLineDelta(pr.additions, pr.deletions);
	if (lineDelta) {
		parts.push(lineDelta);
	}
	return parts.length > 0 ? parts.join(" · ") : undefined;
}

// PR facts older than this no longer speak for the provider. The SCM observer
// refreshes open PRs every 30s while a session is observed and force-refetches
// each one at least every 5min, so anything this old is a record it stopped
// updating: an unreachable provider, a terminated session's frozen row, or an
// observer that lost the PR. Issue #403's cards sat 41 minutes and several
// hours inside the old one-hour window, shown as live. 15min is three forced
// refetches late and matches the CI cursor threshold below.
// ponytail: fixed threshold, same shape as ciDataStale; expose a setting if
// users need to tune it.
export const PR_FACTS_STALE_MS = 15 * 60 * 1000;

/** When the observer last refreshed the PR: its cursor, else its observation stamps. */
function factsSeenAt(pr: SessionPRSummary): string | undefined {
	// A PR's own updatedAt says when it last changed, not when AO last looked,
	// so it is no freshness signal: a quiet PR would read stale forever.
	return pr.lastSeenAt ?? pr.observedAt;
}

/** When the PR's facts go stale, in milliseconds; NaN when there is nothing left to observe. */
export function prFactsStaleAt(pr: SessionPRSummary): number {
	// A merged or closed PR has nothing left to move.
	if (pr.state === "merged" || pr.state === "closed") return NaN;
	// A zero-time stamp ("0001-01-01…", Go's empty time) parses to a huge
	// negative instant, which lands far past the threshold — exactly the
	// never-observed staleness it means.
	return Date.parse(factsSeenAt(pr) ?? "") + PR_FACTS_STALE_MS;
}

export function prFactsStale(pr: SessionPRSummary, now: number = Date.now()): boolean {
	return now > prFactsStaleAt(pr);
}

function staleFactsLabel(pr: SessionPRSummary): string {
	return appI18n.t("pr.facts.stale", { age: formatTimeTerse(factsSeenAt(pr)) });
}

function staleFactsDetail(pr: SessionPRSummary): string {
	return appI18n.t("pr.facts.staleDetail", { age: formatTimeTerse(factsSeenAt(pr)) });
}

// The badge names the age in its own label, so the card says how old its facts
// are wherever the badge lands.
function staleFactsStatus(pr: SessionPRSummary): PRCardStatus {
	return {
		...cardStatus("lifecycle", "pr.facts.stale", "warning", staleFactsDetail(pr)),
		label: staleFactsLabel(pr),
	};
}

// CI facts older than this mean the observer's refreshes are failing (it
// ticks every 30s and force-refetches every 5min), so the card's check
// verdicts may lag the provider's live rollup (issue #199). The threshold
// reads lastSeenAt — the observer's freshness cursor, bumped on every
// successful refresh including no-op polls — never ciObservedAt, which is a
// change timestamp frozen while a green PR stays quiet. ponytail: fixed
// threshold; expose a setting if users need to tune it.
const CI_STALE_AFTER_MS = 15 * 60 * 1000;

export function ciDataStale(pr: SessionPRSummary, now: number = Date.now()): boolean {
	if (pr.state !== "open" && pr.state !== "draft") return false;
	const at = Date.parse(pr.lastSeenAt ?? "");
	return Number.isFinite(at) && now - at > CI_STALE_AFTER_MS;
}

function ciSummary(pr: SessionPRSummary): string | undefined {
	const parts: string[] = [];
	if (pr.ci.state === "failing" && pr.ci.failingChecks.length === 0) {
		parts.push(appI18n.t("pr.ci.noFailingLink"));
	}
	if (ciDataStale(pr)) {
		parts.push(appI18n.t("pr.ci.staleData"));
	}
	return parts.length > 0 ? parts.join(" ") : undefined;
}

function ciLinks(pr: SessionPRSummary): PRSummaryLink[] {
	if (pr.ci.state !== "failing") {
		return [];
	}
	return pr.ci.failingChecks.slice(0, 3).map((check) => ({
		label: check.name,
		href: check.url || undefined,
		title: check.conclusion || check.status,
	}));
}

function reviewSummary(pr: SessionPRSummary): string | undefined {
	if (pr.state === "merged" || pr.state === "closed") {
		return undefined;
	}
	if (pr.state === "draft") {
		return appI18n.t("pr.review.draftNotReady");
	}
	if (pr.review.decision === "changes_requested" || pr.review.hasUnresolvedHumanComments) {
		return reviewLinks(pr).length === 0 ? appI18n.t("pr.review.changesActive") : undefined;
	}
	if (pr.review.decision === "review_required") {
		return appI18n.t("pr.review.requiredNotSubmitted");
	}
	return undefined;
}

function reviewLinks(pr: SessionPRSummary): PRSummaryLink[] {
	if (pr.state === "merged" || pr.state === "closed" || pr.state === "draft") {
		return [];
	}
	if (pr.review.decision !== "changes_requested" && !pr.review.hasUnresolvedHumanComments) {
		return [];
	}
	const links = pr.review.unresolvedBy.slice(0, 3).map((reviewer) => reviewAttentionLink(pr, reviewer));
	if (links.length === 0 && pr.review.decision === "changes_requested") {
		links.push({
			label: appI18n.t("pr.short"),
			href: prBrowserUrl(pr),
			title: appI18n.t("pr.review.openPR"),
		});
	}
	return links;
}

function mergeSummary(pr: SessionPRSummary): string | undefined {
	if (pr.state === "merged" || pr.state === "closed") {
		return formatDiffSummary(pr);
	}
	if (pr.mergeability.state === "conflicting") {
		return mergeLinks(pr).length === 0 ? appI18n.t("pr.merge.conflictsWithBase") : undefined;
	}
	if (pr.mergeability.state === "blocked" || pr.mergeability.state === "unstable") {
		return mergeLinks(pr).length === 0 ? providerBlockedDetail(pr) : undefined;
	}
	return formatDiffSummary(pr);
}

function mergeLinks(pr: SessionPRSummary): PRSummaryLink[] {
	if (pr.state === "merged" || pr.state === "closed") {
		return [];
	}
	if (pr.mergeability.state === "conflicting") {
		return mergeAttentionLinks(pr, "merge_conflict");
	}
	if (pr.mergeability.state === "blocked" || pr.mergeability.state === "unstable") {
		return mergeAttentionLinks(pr, "merge_blocked");
	}
	return [];
}

function mergeOverflowLabel(pr: SessionPRSummary): string | undefined {
	if (pr.state === "merged" || pr.state === "closed") {
		return undefined;
	}
	const hasFileLinks = (pr.mergeability.conflictFiles ?? []).length > 0;
	if (hasFileLinks) {
		return overflowLabel(pr.mergeability.conflictFiles?.length ?? 0, 3, "file");
	}
	if (pr.mergeability.state === "blocked" || pr.mergeability.state === "unstable") {
		return overflowLabel(visibleMergeReasons(pr).length, 3, "reason");
	}
	return undefined;
}

function mergeLinkTotal(pr: SessionPRSummary): number {
	if (pr.state === "merged" || pr.state === "closed") {
		return 0;
	}
	if (pr.mergeability.state === "conflicting") {
		const conflictFileCount = pr.mergeability.conflictFiles?.length ?? 0;
		return conflictFileCount > 0 ? conflictFileCount : mergeLinks(pr).length;
	}
	if (pr.mergeability.state === "blocked" || pr.mergeability.state === "unstable") {
		return visibleMergeReasons(pr).length;
	}
	return 0;
}

function mergeOverflowNoun(pr: SessionPRSummary): PRNoun {
	return (pr.mergeability.conflictFiles ?? []).length > 0 ? "file" : "reason";
}

function reviewLinkTotal(pr: SessionPRSummary): number {
	if (pr.state === "merged" || pr.state === "closed" || pr.state === "draft") {
		return 0;
	}
	if (pr.review.decision !== "changes_requested" && !pr.review.hasUnresolvedHumanComments) {
		return 0;
	}
	return pr.review.unresolvedBy.length > 0 ? pr.review.unresolvedBy.length : reviewLinks(pr).length;
}

function toCIState(value: string): SessionPRSummary["ci"]["state"] {
	return ciStates.has(value as SessionPRSummary["ci"]["state"])
		? (value as SessionPRSummary["ci"]["state"])
		: "unknown";
}

function toReviewDecision(value: string): SessionPRSummary["review"]["decision"] {
	return reviewDecisions.has(value as SessionPRSummary["review"]["decision"])
		? (value as SessionPRSummary["review"]["decision"])
		: "none";
}

function toMergeabilityState(value: string): SessionPRSummary["mergeability"]["state"] {
	return mergeabilityStates.has(value as SessionPRSummary["mergeability"]["state"])
		? (value as SessionPRSummary["mergeability"]["state"])
		: "unknown";
}

function ciLabel(state: SessionPRSummary["ci"]["state"]): string {
	switch (state) {
		case "passing":
			return appI18n.t("pr.ci.passing");
		case "failing":
			return appI18n.t("pr.ci.failing");
		case "pending":
			return appI18n.t("pr.ci.pending");
		case "none":
			return appI18n.t("pr.ci.noChecks");
		case "unknown":
			return appI18n.t("pr.ci.checking");
	}
}

function ciTone(state: SessionPRSummary["ci"]["state"]): PRDisplayTone {
	switch (state) {
		case "passing":
			return "success";
		case "failing":
			return "error";
		case "pending":
			return "validating";
		case "none":
		case "unknown":
			return "passive";
	}
}

function reviewLabel(decision: SessionPRSummary["review"]["decision"]): string {
	switch (decision) {
		case "approved":
			return appI18n.t("pr.review.approved");
		case "changes_requested":
			return appI18n.t("pr.review.changesRequested");
		case "review_required":
			return appI18n.t("pr.review.pending");
		case "none":
			return appI18n.t("pr.review.none");
	}
}

function reviewTone(
	decision: SessionPRSummary["review"]["decision"],
	hasUnresolvedHumanComments: boolean,
): PRDisplayTone {
	switch (decision) {
		case "approved":
			return "success";
		case "changes_requested":
			return "warning";
		case "review_required":
			return "review";
		case "none":
			return hasUnresolvedHumanComments ? "warning" : "passive";
	}
}

function mergeabilityLabel(state: SessionPRSummary["mergeability"]["state"]): string {
	switch (state) {
		case "mergeable":
			return appI18n.t("pr.merge.mergeable");
		case "conflicting":
			return appI18n.t("pr.merge.conflict");
		case "blocked":
			return appI18n.t("pr.merge.blocked");
		case "unstable":
			return appI18n.t("pr.merge.unstable");
		case "unknown":
			return appI18n.t("pr.merge.checking");
	}
}

function hasLostGitHubAccess(pr: SessionPRSummary): boolean {
	return mergeReasons(pr).includes("github_access_lost");
}

function mergeabilityTone(state: SessionPRSummary["mergeability"]["state"]): PRDisplayTone {
	switch (state) {
		case "mergeable":
			return "success";
		case "conflicting":
			return "error";
		case "blocked":
		case "unstable":
			return "warning";
		case "unknown":
			return "passive";
	}
}

function formatDiffSummary(pr: SessionPRSummary): string | undefined {
	if (pr.changedFiles > 0) {
		return `${pr.changedFiles} ${pluralize("file", pr.changedFiles)}`;
	}
	const changedLines = pr.additions + pr.deletions;
	if (changedLines > 0) {
		return `${changedLines} ${pluralize("line", changedLines)}`;
	}
	return undefined;
}

function formatLineDelta(additions: number, deletions: number): string | undefined {
	const parts: string[] = [];
	if (additions > 0) {
		parts.push(`+${additions}`);
	}
	if (deletions > 0) {
		parts.push(`-${deletions}`);
	}
	return parts.length > 0 ? parts.join(" ") : undefined;
}

function mergeAttentionLinks(pr: SessionPRSummary, kind: "merge_conflict" | "merge_blocked"): PRSummaryLink[] {
	const href =
		kind === "merge_conflict" ? mergeConflictUrl(pr) : pr.mergeability.prUrl || pr.htmlUrl || pr.url || undefined;
	const openConflicts = appI18n.t("pr.merge.openConflicts");
	const fileLinks = (pr.mergeability.conflictFiles ?? []).slice(0, 3).map((file) => ({
		label: file.path,
		href: file.url || href,
		title: kind === "merge_conflict" ? openConflicts : undefined,
	}));
	const reasonLinks =
		fileLinks.length > 0 || kind === "merge_conflict"
			? []
			: visibleMergeReasons(pr).slice(0, 3).map((reason) => ({
					label: mergeReasonLabel(reason),
					href,
				}));
	const fallbackLink =
		kind === "merge_conflict" && href
			? [{ label: appI18n.t("pr.merge.conflicts"), href, title: openConflicts }]
			: [];
	return fileLinks.length > 0 ? fileLinks : reasonLinks.length > 0 ? reasonLinks : fallbackLink;
}

// `blocked_by_provider` is an internal fallback for a host verdict AO cannot
// explain more precisely. It is not an actionable reason, so cards summarize
// it as merge availability instead of exposing implementation terminology.
function visibleMergeReasons(pr: SessionPRSummary): string[] {
	return mergeReasons(pr).filter((reason) => reason !== "blocked_by_provider");
}

// GitHub's and GitLab's `/conflicts` subpages only exist when the host judges the
// conflict resolvable in its web editor; otherwise they 404. The PR page always
// exists and shows the conflict banner, so link there instead.
function mergeConflictUrl(pr: SessionPRSummary): string | undefined {
	return prURL(pr) ?? pr.mergeability.prUrl ?? prBrowserUrl(pr);
}

function prBaseUrl(pr: SessionPRSummary): string | undefined {
	return prURL(pr);
}

function prURL(pr: SessionPRSummary): string | undefined {
	const raw = pr.htmlUrl || pr.mergeability.prUrl || pr.url;
	if (!raw) {
		return undefined;
	}
	try {
		const url = new URL(raw);
		// GitHub: /owner/repo/pull/N or /issues/N
		const ghMatch = url.pathname.match(/^(\/[^/]+\/[^/]+)\/(?:pull|issues)\/(\d+)(?:\/.*)?$/);
		if (ghMatch) {
			url.pathname = `${ghMatch[1]}/pull/${ghMatch[2]}`;
			url.search = "";
			url.hash = "";
			return url.toString();
		}
		// GitLab: /owner/repo/-/merge_requests/N
		const glMatch = url.pathname.match(/^(\/[^/]+\/[^/]+)\/-\/merge_requests\/(\d+)(?:\/.*)?$/);
		if (glMatch) {
			url.pathname = `${glMatch[1]}/-/merge_requests/${glMatch[2]}`;
			url.search = "";
			url.hash = "";
			return url.toString();
		}
		return undefined;
	} catch {
		return undefined;
	}
}

function reviewerLabel(reviewer: SessionPRSummary["review"]["unresolvedBy"][number]): string {
	const name = reviewerDisplayName(reviewer);
	if (reviewer.count <= 1) {
		return name;
	}
	return `${name} +${reviewer.count - 1}`;
}

function reviewerDisplayName(reviewer: SessionPRSummary["review"]["unresolvedBy"][number]): string {
	if (!reviewer.isBot) return reviewer.reviewerId;
	return appI18n.t("pr.botSuffix", { name: reviewer.reviewerId });
}

function reviewAttentionLink(
	pr: SessionPRSummary,
	reviewer: SessionPRSummary["review"]["unresolvedBy"][number],
): PRSummaryLink {
	const name = reviewerDisplayName(reviewer);
	const inlineURL = reviewer.links.find((link) => link.url)?.url;
	if (reviewer.reviewUrl) {
		return {
			label: reviewerLabel(reviewer),
			href: reviewer.reviewUrl,
			title: appI18n.t("pr.openReviewFrom", { name }),
		};
	}
	if (inlineURL) {
		return {
			label: reviewerLabel(reviewer),
			href: inlineURL,
				title:
					reviewer.count > 0
						? appI18n.t("pr.unresolvedComments", {
								count: reviewer.count,
								name,
							})
					: appI18n.t("pr.openCommentsFrom", { name }),
		};
	}
	return {
		label: reviewerLabel(reviewer),
		href: prBrowserUrl(pr),
		title: appI18n.t("pr.openPRFor", { name }),
	};
}

function mergeReasonLabel(reason: string): string {
	switch (reason) {
		case "behind_base":
			return appI18n.t("pr.reason.behindBase");
		case "ci_failing":
			return appI18n.t("pr.reason.ciFailing");
		case "changes_requested":
			return appI18n.t("pr.reason.changesRequested");
		case "review_required":
			return appI18n.t("pr.reason.reviewRequired");
		case "blocked_by_provider":
			return appI18n.t("pr.reason.providerBlocked");
		default:
			return reason.replaceAll("_", " ");
	}
}

function overflowLabel(total: number, shown: number, noun: PRNoun): string | undefined {
	const extra = total - shown;
	if (extra <= 0) {
		return undefined;
	}
	return appI18n.t("pr.overflow", { n: extra, noun: pluralize(noun, extra) });
}

function pluralize(noun: PRNoun, count: number): string {
	return appI18n.t(prNounKeys[noun], { count });
}

/**
 * owner/name of the repository a pull request URL points at (GitHub
 * /owner/name/pull/N or GitLab /owner/name/-/merge_requests/N), or undefined.
 */
export function prRepositoryFromUrl(raw: string | undefined): string | undefined {
	if (!raw) return undefined;
	try {
		const match = new URL(raw).pathname.match(/^\/([^/]+\/[^/]+)\/(?:pull|issues|-\/merge_requests)\/\d+/);
		return match?.[1];
	} catch {
		return undefined;
	}
}

/**
 * Whether a session's pull requests span more than one repository (a
 * multi-repository cloud session can open one per repository), in which case
 * each one is labelled with its repository.
 */
export function prsSpanRepositories(prs: ReadonlyArray<{ url?: string; htmlUrl?: string; repo?: string }>): boolean {
	const repositories = new Set(prs.map((pr) => (pr.repo || prRepositoryFromUrl(pr.htmlUrl || pr.url) || "").toLowerCase()).filter(Boolean));
	return repositories.size > 1;
}
