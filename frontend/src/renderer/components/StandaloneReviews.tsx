import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useTranslation } from "react-i18next";
import { apiClient, apiErrorMessage } from "../lib/api-client";
import { ProductExternalLink } from "./ProductExternalLink";
import { Button } from "./ui/button";
import { Input } from "./ui/input";

const botName = "AO Mate";
const commands = ["review", "full review", "pause", "resume"] as const;
const commandLabel = (cmd: (typeof commands)[number]) => `@aomate ${cmd}`;
type BotCommand = (typeof commands)[number] | "cancel" | "reconcile" | "retry delivery";
const path = "/api/v1/reviews/standalone";

export function StandaloneReviews() {
	const { t } = useTranslation();
	const [open, setOpen] = useState(false);
	return (
		<details
			className="border-b border-border px-4 py-2 text-sm"
			onToggle={(event) => setOpen(event.currentTarget.open)}
		>
			<summary className="cursor-pointer font-medium">{t("overview.standalone")}</summary>
			{open && <ReviewQueue />}
		</details>
	);
}

function ReviewQueue() {
	const { t } = useTranslation();
	const client = useQueryClient();
	const [url, setUrl] = useState("");
	const jobs = useQuery({
		queryKey: [path],
		queryFn: async () => {
			const { data, error } = await apiClient.GET(path);
			if (error) throw error;
			return data;
		},
		refetchInterval: 5000,
	});
	const submit = useMutation({
		mutationFn: async ({ prUrl, botCommand }: { prUrl: string; botCommand?: BotCommand }) => {
			const { error } = await apiClient.POST(path, { body: botCommand ? { prUrl, botCommand } : { prUrl } });
			if (error) throw error;
		},
		onSuccess: () => {
			setUrl("");
			void client.invalidateQueries({ queryKey: [path] });
		},
	});
	const problem = submit.error ?? jobs.error;
	const bot = jobs.data?.bot;
	const isPilot = !!bot && url.trim().toLowerCase().startsWith(`https://github.com/${bot.repository}/pull/`);
	const action = (prUrl: string, botCommand: BotCommand, label: string) => (
		<Button
			key={botCommand}
			size="sm"
			type="button"
			variant="outline"
			disabled={submit.isPending}
			onClick={() => submit.mutate({ prUrl, botCommand })}
		>
			{label}
		</Button>
	);
	return (
		<div className="mt-2 space-y-2">
			{bot && (
				<div className="space-y-1">
					<p className="font-medium">{botName} · {bot.repository}</p>
					<p className="text-xs text-muted-foreground">
						{!bot.enabled ? (
							t("overview.botDisabled")
						) : (
							<>
								{bot.automatic ? t("overview.botAuto") : t("overview.botManual")} ·{" "}
								{bot.publish ? t("overview.botPublish") : t("overview.botShadow")}
							</>
						)}
					</p>
					{bot.enabled &&
						bot.paused?.map((prUrl) => (
							<p key={prUrl} className="flex flex-wrap items-center gap-2 text-xs">
								{t("overview.botPaused")} · {prUrl} {action(prUrl, "resume", commandLabel("resume"))}
							</p>
						))}
				</div>
			)}
			<form
				className="flex flex-wrap items-center gap-2"
				onSubmit={(event) => {
					event.preventDefault();
					if (!submit.isPending && (!isPilot || bot?.enabled))
						submit.mutate({ prUrl: url.trim(), botCommand: isPilot ? "review" : undefined });
				}}
			>
				<Input
					type="url"
					required
					aria-label={t("overview.reviewUrl")}
					placeholder={t("overview.reviewUrl")}
					value={url}
					onChange={(event) => setUrl(event.target.value)}
				/>
				<Button
					size="sm"
					type="submit"
					disabled={!url.trim() || submit.isPending || jobs.isPending || (isPilot && !bot?.enabled)}
				>
					{isPilot ? commandLabel("review") : t("overview.requestReview")}
				</Button>
				{isPilot && bot?.enabled && commands.slice(1).map((cmd) => action(url.trim(), cmd, commandLabel(cmd)))}
			</form>
			{problem && (
				<p role="alert" className="text-error">
					{apiErrorMessage(problem)}
				</p>
			)}
			{jobs.data?.jobs?.map(({ run, phase, baseSha, routing, problem, githubCommentId, githubCommentUrl, botMode, botModel, botCoverage, botScope }) => (
				<article key={run.id} className="space-y-1 break-words rounded-md border border-border p-3 text-xs">
					<p className="font-medium">
						{run.prUrl} · {phase}
					</p>
					{botScope && (
						<p>{botName} · {[botMode, run.harness, botModel, botCoverage].filter(Boolean).join(" · ")}</p>
					)}
					{botScope && bot?.enabled && phase !== "superseded" && (
						<div className="flex flex-wrap gap-2">
							{["queued", "running"].includes(phase) && action(run.prUrl, "cancel", t("overview.botCancel"))}
							{["uncertain", "publishing"].includes(run.publishState) &&
								action(run.prUrl, "reconcile", t("overview.botReconcile"))}
							{routing === "blocked" && action(run.prUrl, "retry delivery", t("overview.botDeliver"))}
						</div>
					)}
					<p className="font-mono text-muted-foreground">
						{baseSha} → {run.targetSha} · {run.id}
					</p>
					<p>{t("overview.reviewResult", { verdict: run.verdict || "—", publication: run.publishState })}</p>
					{githubCommentUrl && githubCommentId ? (
						<ProductExternalLink href={githubCommentUrl} className="text-foreground underline underline-offset-2">
							{t("overview.reviewComment", { id: githubCommentId })}
						</ProductExternalLink>
					) : run.githubReviewId && <p>{run.githubReviewState} {run.githubReviewId}</p>}
					{(problem || run.publishError) && (
						<p className="text-error">
							{problem} {run.publishError}
						</p>
					)}
					{run.verdict === "changes_requested" && <p className="font-medium">{routing}</p>}
					{run.body && <p className="whitespace-pre-wrap">{run.body}</p>}
					{run.findings?.map((finding, i) => (
						<p key={i}>
							{finding.path}:{finding.line} · {finding.body}
						</p>
					))}
				</article>
			))}
		</div>
	);
}
