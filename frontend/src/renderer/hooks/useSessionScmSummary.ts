import type { PROpener } from "@aoagents/product-ui";
import { useQuery, useQueryClient, type QueryClient } from "@tanstack/react-query";
import { useEffect, useMemo, useReducer, useRef, useState } from "react";
import type { components } from "../../api/schema";
import { apiClient } from "../lib/api-client";
import { clientForHost, clientForSessionHost } from "../lib/host-clients";
import { prFactsStale, prFactsStaleAt } from "../lib/pr-display";
import { LOCAL_HOST } from "../lib/hosts";
import type { CloudCpPullRequestSummary } from "../lib/cloud-cp";
import { createRendererCloudCpClient } from "../lib/cloud-cp/renderer-client";
import { subscribeSessionEventsBridged } from "../lib/cloud-cp/stream-bridge";
import { useSettings } from "./useSettings";
import { workspaceQueryKeyForHost, workspaceQueryOptions } from "./useWorkspaceQuery";
import type { PullRequestFacts, WorkspaceSummary } from "../types/workspace";

// openedBy only comes from AO Cloud, which names the person behind a PR its
// GitHub App opened for them.
export type SessionPRSummary = components["schemas"]["SessionPRSummary"] & { openedBy?: PROpener };
export type SessionPRReference = components["schemas"]["SessionPRReference"];

// The session's zone renders from the workspace query while a PR card renders
// from this query — two cache entries over the same daemon facts. Whichever
// refetches first can show a verdict the other still contradicts (issue #336).
// When their gate facts disagree, one invalidation pulls both back to the same
// answer, so the divergence never outlives one refetch. The per-cache,
// per-session stamp bounds it when the workspace list is slow: at most one
// sync per interval.
const FACTS_SYNC_INTERVAL_MS = 1000;
const lastFactsSyncAt = new WeakMap<QueryClient, Map<string, number>>();

function prGateFactsMatch(facts: PullRequestFacts[], summaries: SessionPRSummary[]): boolean {
	if (facts.length !== summaries.length) return false;
	const byUrl = new Map(facts.map((fact) => [fact.url, fact]));
	return summaries.every((summary) => {
		const fact = byUrl.get(summary.url);
		return Boolean(fact) &&
			fact!.state === summary.state &&
			fact!.ci === summary.ci.state &&
			fact!.review === summary.review.decision &&
			fact!.mergeability === summary.mergeability.state &&
			Boolean(fact!.reviewComments) === Boolean(summary.review.hasUnresolvedHumanComments);
	});
}

export const sessionScmSummaryQueryKey = (sessionId?: string, hostId?: string) =>
	sessionId ? (["session-scm-summary", hostId ?? LOCAL_HOST, sessionId] as const) : (["session-scm-summary"] as const);

export async function fetchSessionScmSummary(sessionId: string, hostId?: string) {
	const { data, error } = await (hostId ? clientForHost(hostId) : apiClient).GET("/api/v1/sessions/{sessionId}/pr", {
		params: { path: { sessionId } },
	});
	if (error) throw error;
	return { prs: data?.prs ?? [], linkedPrs: data?.linkedPrs ?? [] };
}

export function cloudPRSummaryToSessionPRSummary(
	pr: CloudCpPullRequestSummary,
	autoInjectCI: boolean,
): SessionPRSummary {
	return {
		...pr,
		provider: pr.provider === "gitlab" ? "gitlab" : "github",
		repo: pr.repository,
		ci: { ...pr.ci, autoInjectCI },
		review: pr.review,
		mergeability: {
			...pr.mergeability,
			prUrl: pr.mergeability.pullRequestUrl,
		},
	};
}

export function sessionScmSummaryQueryOptions(sessionId: string, hostId?: string) {
	return {
		queryKey: sessionScmSummaryQueryKey(sessionId, hostId),
		enabled: Boolean(sessionId),
		queryFn: () => fetchSessionScmSummary(sessionId, hostId),
		retry: 1,
		...(hostId ? { refetchInterval: 15_000 } : {}),
	};
}

export function useSessionScmSummary(
	sessionId?: string,
	enabled = true,
	cloudOrgId?: string,
	cloudAutoInjectCI = false,
	hostId?: string,
) {
	const { settings } = useSettings(undefined, Boolean(cloudOrgId));
	const baseUrl = settings?.cloudControlPlaneUrl ?? "";
	const cloudClient = useMemo(() => createRendererCloudCpClient(baseUrl), [baseUrl]);
	const cloud = Boolean(cloudOrgId);
	const queryClient = useQueryClient();
	const queryKey = useMemo(
		() => cloud
			? ["cloud-session-scm-summary", baseUrl, cloudOrgId, sessionId] as const
			: sessionScmSummaryQueryKey(sessionId, hostId),
		[baseUrl, cloud, cloudOrgId, hostId, sessionId],
	);
	useEffect(() => {
		if (!enabled || !cloudOrgId || !sessionId || baseUrl === "") return;
		const controller = new AbortController();
		let after: number | undefined;
		const reconnect = async () => {
			while (!controller.signal.aborted) {
				await subscribeSessionEventsBridged({
					baseUrl,
					orgId: cloudOrgId,
					sessionId,
					after,
					signal: controller.signal,
					onEvent: (event) => {
						after = Math.max(after ?? 0, event.sequence);
						if (
							event.type === "scm.updated" ||
							event.type === "pull_request.created" ||
							event.type === "pull_request.claimed"
						) {
							void queryClient.invalidateQueries({ queryKey });
						}
					},
				});
				if (controller.signal.aborted) return;
				await new Promise<void>((resolve) => {
					const onAbort = () => {
						clearTimeout(timer);
						resolve();
					};
					const timer = setTimeout(() => {
						controller.signal.removeEventListener("abort", onAbort);
						resolve();
					}, 1000);
					controller.signal.addEventListener("abort", onAbort, { once: true });
				});
			}
		};
		void reconnect();
		return () => controller.abort();
	}, [baseUrl, cloudOrgId, enabled, queryClient, queryKey, sessionId]);
	const query = useQuery({
		queryKey,
		enabled: enabled && Boolean(sessionId) && (!cloud || baseUrl !== ""),
		queryFn: async () => {
			if (!cloudOrgId) return fetchSessionScmSummary(sessionId!, hostId);
			const response = await cloudClient.listSessionPullRequests(cloudOrgId, sessionId!);
			return {
				prs: response.pullRequests.map((pr) => cloudPRSummaryToSessionPRSummary(pr, cloudAutoInjectCI)),
				linkedPrs: [],
			};
		},
		retry: 1,
		...(hostId ? { refetchInterval: 15_000 } : {}),
	});
	// Pull the workspace facts and these summaries back together whenever one
	// has moved without the other (issue #336): the zone and the card must not
	// contradict each other longer than one refetch, focus or not. The facts
	// observer keeps the workspace side of that comparison reactive (issue
	// #394): a local session's summaries have no poll of their own, so when the
	// 15s workspace poll moves the facts while no CDC event reaches this client
	// (an SSE gap), only this effect can pull the summary cache along. Without
	// the observer the comparison ran solely when the summaries changed and a
	// stale Draft badge outlived poll tick after poll tick. Remote hosts poll
	// their summaries directly (refetchInterval above), so they skip it.
	const summaryData = query.data;
	const selectSessionFacts = useMemo(
		() => (workspaces: WorkspaceSummary[]) =>
			workspaces.flatMap((workspace) => workspace.sessions).find((candidate) => candidate.id === sessionId)?.prs,
		[sessionId],
	);
	const factsData = useQuery({
		...workspaceQueryOptions,
		enabled: !cloud && !hostId && enabled && Boolean(sessionId),
		select: selectSessionFacts,
	}).data;
	useEffect(() => {
		if (cloud || !enabled || !sessionId || !summaryData) return;
		const workspaces = queryClient.getQueryData<WorkspaceSummary[]>(workspaceQueryKeyForHost(hostId));
		const session = workspaces?.flatMap((workspace) => workspace.sessions).find((candidate) => candidate.id === sessionId);
		// factsData rides the same local cache the lookup above reads; it is
		// defined exactly when the observer is on, and its change re-runs this
		// effect so a facts-first move converges here.
		const facts = factsData ?? session?.prs;
		if (!facts) return;
		if (prGateFactsMatch(facts, summaryData.prs)) return;
		const key = `${hostId ?? LOCAL_HOST}:${sessionId}`;
		let stamps = lastFactsSyncAt.get(queryClient);
		if (!stamps) {
			stamps = new Map();
			lastFactsSyncAt.set(queryClient, stamps);
		}
		const now = Date.now();
		if (now - (stamps.get(key) ?? 0) < FACTS_SYNC_INTERVAL_MS) return;
		stamps.set(key, now);
		void queryClient.invalidateQueries({ queryKey: workspaceQueryKeyForHost(hostId) });
		void queryClient.invalidateQueries({ queryKey });
	}, [cloud, enabled, factsData, hostId, queryClient, queryKey, sessionId, summaryData]);
	return query;
}

/** How soon a peek that found nothing for the card's PR is tried again: 30s, doubling to 2min. */
const PEEK_RETRY_BASE_MS = 30_000;
const PEEK_RETRY_MAX_MS = 120_000;

/**
 * Read-only provider refresh for a PR card holding stale facts (#338). A
 * terminated session's PR record never refreshes on its own, so a card opened
 * onto it would render an 80-day-old snapshot as live. While the facts are
 * stale the card peeks the provider, patches what it finds into its cached
 * summaries (state, CI, review decision, mergeability and the freshness
 * stamps; unresolved-comment counts are not the peek's to say), and the
 * workspace list follows so the zone agrees.
 *
 * A peek that fails, or that comes back without the card's PR (how the daemon
 * answers a dead provider), is tried again on a backoff (issue #403): a card
 * left open through an outage has to come back by itself, and nothing else
 * refetches a PR that did not change. Fresh facts end the stale spell, and the
 * next one peeks at once again.
 */
export function usePRFactsRefresh(
	sessionId: string | undefined,
	pr: SessionPRSummary | undefined,
	hostId?: string,
	enabled = true,
) {
	const queryClient = useQueryClient();
	const askedFor = useRef<string | null>(null);
	const failures = useRef(0);
	const [retry, setRetry] = useState(0);
	const stale = pr ? prFactsStale(pr) : false;
	const prUrl = pr?.url;
	useEffect(() => {
		if (stale) return;
		askedFor.current = null;
		failures.current = 0;
	}, [stale]);
	useEffect(() => {
		if (!enabled || !sessionId || !prUrl || !stale) return;
		if (askedFor.current === prUrl) return;
		askedFor.current = prUrl;
		let cancelled = false;
		const lookAgain = () => {
			failures.current += 1;
			askedFor.current = null;
			setTimeout(() => {
				if (!cancelled) setRetry((count) => count + 1);
			}, Math.min(PEEK_RETRY_BASE_MS * 2 ** (failures.current - 1), PEEK_RETRY_MAX_MS));
		};
		void (async () => {
			try {
				const { data, error } = await clientForSessionHost(hostId).POST("/api/v1/sessions/{sessionId}/pr/refresh", {
					params: { path: { sessionId } },
				});
				if (cancelled) return;
				if (error || !data?.prs?.some((peeked) => peeked.url === prUrl)) return lookAgain();
				const fresh = new Map(data.prs.map((peeked) => [peeked.url, peeked]));
				queryClient.setQueryData<{ prs: SessionPRSummary[]; linkedPrs: SessionPRReference[] }>(
					sessionScmSummaryQueryKey(sessionId, hostId),
					(current) => current ? {
						...current,
						prs: current.prs.map((cached) => {
							const peeked = fresh.get(cached.url);
							if (!peeked) return cached;
							return {
								...cached,
								state: peeked.state,
								ci: { ...cached.ci, state: peeked.ci },
								review: { ...cached.review, decision: peeked.review },
								mergeability: { ...cached.mergeability, state: peeked.mergeability },
								updatedAt: peeked.updatedAt,
								observedAt: peeked.updatedAt,
								lastSeenAt: peeked.updatedAt,
							};
						}),
					} : current,
				);
				// Patch the workspace session's facts to the same peek, rather than
				// invalidating the list: a refetch would hand back the frozen store
				// record and wipe both caches, and the facts-convergence effect
				// (#336) would then see the patched summaries disagreeing with the
				// unpatched workspace facts and do exactly that. Matching facts
				// leave the comparison in agreement, so the patch survives. The
				// comments flag rides along from the paired summary: the facts'
				// reviewComments counts any author while the summary's flag is
				// human-only, and an AO/bot thread in a frozen session would keep
				// the pair in disagreement without it.
				const paired = queryClient.getQueryData<{ prs: SessionPRSummary[]; linkedPrs: SessionPRReference[] }>(sessionScmSummaryQueryKey(sessionId, hostId));
				const commentsByURL = new Map((paired?.prs ?? []).map((cached) => [cached.url, Boolean(cached.review.hasUnresolvedHumanComments)]));
				queryClient.setQueryData<WorkspaceSummary[]>(workspaceQueryKeyForHost(hostId), (current) => {
					if (!current) return current;
					let changed = false;
					const next = current.map((workspace) => {
						let workspaceChanged = false;
						const sessions = workspace.sessions.map((session) => {
							if (session.id !== sessionId) return session;
							let sessionChanged = false;
							const prs = session.prs.map((fact) => {
								const peeked = fresh.get(fact.url);
								if (!peeked) return fact;
								sessionChanged = true;
								return {
									...fact,
									state: peeked.state,
									ci: peeked.ci,
									review: peeked.review,
									mergeability: peeked.mergeability,
									reviewComments: commentsByURL.get(fact.url) ?? fact.reviewComments,
									updatedAt: peeked.updatedAt,
								};
							});
							if (!sessionChanged) return session;
							workspaceChanged = true;
							return { ...session, prs };
						});
						if (!workspaceChanged) return workspace;
						changed = true;
						return { ...workspace, sessions };
					});
					return changed ? next : current;
				});
			} catch {
				// The daemon or the provider is unreachable: the card keeps its badge.
				lookAgain();
			}
		})();
		return () => {
			cancelled = true;
		};
	}, [enabled, hostId, prUrl, queryClient, retry, sessionId, stale]);
}

/**
 * Renders again when the first of these PRs' facts age into stale (see
 * prFactsStale) and once a minute while any is, so a card left open names the
 * facts' true age and holds Merge at the threshold with nothing else changing.
 */
export function usePRFactsClock(prs: readonly (SessionPRSummary | undefined)[]): void {
	const [, tick] = useReducer((count: number) => count + 1, 0);
	const now = Date.now();
	let anyStale = false;
	const next = prs.reduce((soonest, pr) => {
		if (!pr) return soonest;
		if (prFactsStale(pr, now)) anyStale = true;
		const at = prFactsStaleAt(pr);
		return Number.isFinite(at) ? Math.min(soonest, at) : soonest;
	}, Infinity);
	useEffect(() => {
		if (anyStale) {
			const timer = setInterval(tick, 60_000);
			return () => clearInterval(timer);
		}
		if (!Number.isFinite(next)) return;
		const timer = setTimeout(tick, Math.max(0, next - Date.now()) + 50);
		return () => clearTimeout(timer);
	}, [next, anyStale]);
}
