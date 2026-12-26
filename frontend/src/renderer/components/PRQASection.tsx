import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { useTranslation } from "react-i18next";
import type { components } from "../../api/schema";
import { sessionScmSummaryQueryKey, type SessionPRSummary } from "../hooks/useSessionScmSummary";
import { apiErrorMessage } from "../lib/api-client";
import { clientForSessionHost } from "../lib/host-clients";
import { LOCAL_HOST } from "../lib/hosts";
import { sessionNavigateTarget } from "../lib/navigate-to-session";
import { Button } from "./ui/button";

type SessionQA = components["schemas"]["ListQAResponse"];
type Run = components["schemas"]["QARun"];
type PR = Pick<SessionPRSummary, "url" | "headSha" | "state">;

const qaKey = (sessionId: string, hostId?: string) => ["session-qa", hostId ?? LOCAL_HOST, sessionId] as const;

// One query per worker, even when its inspector contains several PRs.
// A coordinator or CLI can start a pass without a renderer-side mutation.
export function useSessionQA(sessionId: string, hostId: string | undefined, enabled: boolean) {
	return useQuery<SessionQA | null>({
		queryKey: qaKey(sessionId, hostId),
		enabled,
		retry: 1,
		refetchInterval: (query) => query.state.data?.runs?.some((run) => run.status === "running") ? 2500 : 15_000,
		queryFn: async () => {
			const { data, error } = await clientForSessionHost(hostId).GET("/api/v1/sessions/{sessionId}/qa", {
				params: { path: { sessionId } },
			});
			if (error) throw new Error(apiErrorMessage(error));
			if (!data || !["off", "manual", "auto"].includes(data.mode) || !Array.isArray(data.prs) || !Array.isArray(data.runs)) {
				throw new Error("Invalid QA response");
			}
			return data;
		},
	});
}

function stateFor(qa: SessionQA, pr: PR) {
	return qa.prs.find((state) => state.prUrl === pr.url && state.targetSha === pr.headSha);
}

export function qaAllowsMerge(qa: SessionQA | null | undefined, pr: PR) {
	if (!qa) return false;
	if (qa.mode === "off") return true;
	if (qa.mode !== "manual" && qa.mode !== "auto") return false;
	const run = stateFor(qa, pr)?.run;
	return run?.status === "complete" && run.verdict === "passed" && run.targetSha === pr.headSha && run.prUrl === pr.url;
}

export function PRQASection({ query, sessionId, workspaceId, hostId, pr, stale }: {
	query: ReturnType<typeof useSessionQA>;
	sessionId: string;
	workspaceId: string;
	hostId?: string;
	pr: PR;
	stale: boolean;
}) {
	const { t } = useTranslation();
	const client = useQueryClient();
	const navigate = useNavigate();
	const trigger = useMutation({
		mutationFn: async () => {
			const { error } = await clientForSessionHost(hostId).POST("/api/v1/sessions/{sessionId}/qa/trigger", {
				params: { path: { sessionId } },
				body: { prUrl: pr.url },
			});
			if (error) throw new Error(apiErrorMessage(error, t("qa.startError")));
		},
		onSettled: async () => {
			await Promise.all([
				client.invalidateQueries({ queryKey: qaKey(sessionId, hostId) }),
				client.invalidateQueries({ queryKey: sessionScmSummaryQueryKey(sessionId, hostId) }),
			]);
		},
	});
	const qa = query.data;
	if (query.isError && !qa) return <p className="mt-2 text-xs text-error" role="status">{t("qa.loadError")}</p>;
	if (!qa) return null;
	const state = stateFor(qa, pr);
	const runs = qa.runs.filter((run) => run.prUrl === pr.url);
	const current = state?.run;
	const history = runs.filter((run) => run.id !== current?.id);
	const active = qa.mode !== "off" && (pr.state === "open" || pr.state === "draft");
	if (!active && !runs.length) return null;
	const canStart = active && !stale && !query.isError && !!pr.headSha && state?.canStart && !state.autoStart;

	const report = (run: Run) => (
		<QAReport key={run.id} run={run} stale={run.targetSha !== pr.headSha}
			openSession={(id) => void navigate(sessionNavigateTarget(workspaceId, id, hostId))} />
	);

	return (
		<section className="mt-2 min-w-0 border-t border-border pt-2 text-xs" aria-label={t("qa.mode")}>
			<div className="flex flex-wrap items-center justify-between gap-2">
				<strong>{t("qa.mode")}</strong>
				{canStart && <Button size="sm" variant="outline" type="button" disabled={trigger.isPending}
					onClick={() => trigger.mutate()}>{current ? t("qa.retry") : t("qa.start")}</Button>}
			</div>
			{query.isError && <p className="text-error" role="status">{t("qa.loadError")}</p>}
			{trigger.isError && <p className="text-error [overflow-wrap:anywhere]" role="alert">{trigger.error.message}</p>}
			{active && !current && <p className="mt-1 text-muted-foreground" role="status">
				<code title={pr.headSha}>{pr.headSha?.slice(0, 12)}</code>{" "}
				{!state || stale ? t("qa.refresh") : state.autoStart ? t("qa.queued") :
					state.canStart ? t("qa.ready") : t("qa.awaitingApproval")}
			</p>}
			{current && report(current)}
			{history.length > 0 && <details className="mt-2">
				<summary className="cursor-pointer text-muted-foreground">
					{t("qa.history")} ({history.length}){history.every((run) => run.targetSha !== pr.headSha) && <span> · {t("qa.stale")}</span>}
				</summary>
				{history.map(report)}
			</details>}
		</section>
	);
}

function QAReport({ run, stale, openSession }: { run: Run; stale: boolean; openSession: (id: string) => void }) {
	const { t } = useTranslation();
	const verdict = (value: string) => value === "passed" ? t("qa.passed") :
		value === "failed" ? t("qa.failed") : value === "blocked" ? t("qa.blocked") : t("qa.incomplete");
	const label = run.status === "running" ? t("qa.running") : verdict(run.verdict);
	const tone = stale ? "text-muted-foreground" : run.verdict === "passed" ? "text-success" :
		run.verdict === "failed" ? "text-error" : "text-warning";
	const session = run.qaSessionId;
	return (
		<div className="mt-2 space-y-1 [overflow-wrap:anywhere]">
			<div className="flex flex-wrap items-center gap-x-2">
				<span className={tone}>{stale && <strong>{t("qa.stale")} · </strong>}{label}</span>
				<code title={run.targetSha}>{run.targetSha.slice(0, 12)}</code>
				<time className="text-muted-foreground" dateTime={run.createdAt}>{new Date(run.createdAt).toLocaleString()}</time>
			</div>
			{run.failureReason && <p className="text-muted-foreground">{run.failureReason === "auth_required" ? t("qa.authRequired") : run.failureReason}</p>}
			{!!run.scenarios?.length && <details>
				<summary className="cursor-pointer">{t("qa.evidence")} ({run.scenarios.length})</summary>
				{run.scenarios.map((scenario, index) => (
					<div key={index} className="my-2 space-y-1 border-l border-border pl-2">
						<strong>{scenario.title || scenario.action} · {verdict(scenario.outcome)}</strong>
						<dl>
							{[[t("qa.action"), scenario.action], [t("qa.expected"), scenario.expected],
								[t("qa.actual"), scenario.actual], [t("qa.proof"), scenario.evidence]].map(([name, value]) => (
								<div key={name}>
									<dt className="mt-1 text-muted-foreground">{name}</dt>
									<dd className="whitespace-pre-wrap">{value}</dd>
								</div>
							))}
						</dl>
					</div>
				))}
			</details>}
			{session && <button className="text-muted-foreground underline underline-offset-2 hover:text-foreground"
				type="button" onClick={() => openSession(session)}>{t("qa.openSession")}</button>}
		</div>
	);
}
