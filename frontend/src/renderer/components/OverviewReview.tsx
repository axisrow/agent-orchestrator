import { useQuery } from "@tanstack/react-query";
import { MessageSquareText } from "lucide-react";
import { useTranslation } from "react-i18next";
import { isLocal } from "../lib/hosts";
import { prRepositoryFromUrl } from "../lib/pr-display";
import { sessionReviewsQueryOptions, type PRReviewState } from "../lib/session-reviews";
import { openPRs, type WorkspaceSession } from "../types/workspace";
import { AppLink } from "./AppLink";
import { Popover, PopoverContent, PopoverTrigger } from "./ui/popover";
import { Tooltip, TooltipContent, TooltipTrigger } from "./ui/tooltip";

export function OverviewReview({ session }: { session: WorkspaceSession }) {
	const { t } = useTranslation();
	if (session.cloud || (session.hostId && !isLocal(session.hostId))) return null;
	const label = `${t("inspector.reviews")} · ${session.title}`;
	return (
		<Popover>
			<Tooltip>
				<TooltipTrigger asChild>
					<PopoverTrigger aria-label={label} className="relative z-[1] shrink-0 rounded-sm text-muted-foreground hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring">
						<MessageSquareText aria-hidden="true" className="size-3.5" />
					</PopoverTrigger>
				</TooltipTrigger>
				<TooltipContent>{label}</TooltipContent>
			</Tooltip>
			<PopoverContent aria-label={label} className="max-h-80 w-80 space-y-3 overflow-auto p-3 text-xs">
				<ReviewDetails session={session} />
			</PopoverContent>
		</Popover>
	);
}

// Only the open popover mounts the inspector query. On reopening, wait for
// fresh planner facts: the workspace list itself does not carry the head SHA.
function ReviewDetails({ session }: { session: WorkspaceSession }) {
	const { t } = useTranslation();
	const query = useQuery(sessionReviewsQueryOptions(session, true, 0));
	if (query.isError) return <p role="status">{t("activity.unknown")}</p>;
	if (!query.isFetchedAfterMount) return <p role="status">{t("common.loading")}</p>;
	return openPRs(session).map((pr) => {
		const state = query.data?.reviews.find((item) => item.prUrl === pr.url && item.prNumber === pr.number);
		return (
			<section key={pr.url} className="space-y-1 break-words">
				<AppLink href={pr.url} target="_blank" rel="noopener noreferrer" className="underline">
					{prRepositoryFromUrl(pr.url)} #{pr.number}
				</AppLink>
				{state?.targetSha && <span> · {state.targetSha.slice(0, 8)}</span>}
				<ReviewFacts state={state} sessionId={session.id} />
				{pr.review === "review_required" && <p>{t("pr.review.requiredNotSubmitted")}</p>}
			</section>
		);
	});
}

function ReviewFacts({ state, sessionId }: { state?: PRReviewState; sessionId: string }) {
	const { t } = useTranslation();
	if (!state?.targetSha || state.status === "ineligible") return <p>{t("statusBar.aoShort")} · {t("activity.unknown")}</p>;
	const run = state.latestRun;
	if (!run || run.sessionId !== sessionId || run.prUrl !== state.prUrl || run.targetSha !== state.targetSha) {
		return <p>{t("statusBar.aoShort")} · {t("pr.review.pending")}</p>;
	}
	if (state.stalled) return <p>{t("pr.card.aoReviewStalled")}</p>;
	if (run.status === "failed") return <p>{t("pr.card.aoReviewFailed")}</p>;
	if (run.status === "cancelled") return <p>{t("pr.card.aoReviewCancelled")}</p>;
	if (state.status === "running" && run.status === "running") {
		return <p>{t(run.startedAt ? "pr.card.aoReviewRunning" : "pr.card.aoReviewQueued")}</p>;
	}
	const approved = state.status === "up_to_date" && run.verdict === "approved";
	const changes = state.status === "changes_requested" && run.verdict === "changes_requested";
	if ((!approved && !changes) || (run.status !== "complete" && run.status !== "delivered")) {
		return <p>{t("statusBar.aoShort")} · {t("activity.unknown")}</p>;
	}
	const publication = run.publishState === "published" ? run.githubReviewState : "";
	const github = publication === "COMMENTED" ? t("inspector.review.commented")
		: publication === "APPROVED" ? t("inspector.review.approved")
		: publication === "CHANGES_REQUESTED" ? t("inspector.review.changesRequested")
		: run.publishState === "failed" ? t("inspector.review.failed")
		: run.publishState === "pending" || run.publishState === "publishing" ? t("pr.ci.pending")
		: t("activity.unknown");
	return (
		<>
			<p>{t(approved ? "pr.card.aoReviewApproved" : "pr.card.aoReviewChangesRequested")}</p>
			<p>{t("report.github")} · {github}</p>
			{changes && <p>{t(run.status === "delivered" && run.deliveredAt ? "overview.reviewSent"
				: run.autoInjectReview ? "overview.reviewAwaiting" : "overview.reviewManual")}</p>}
		</>
	);
}
