import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useTranslation } from "react-i18next";
import { apiClient, apiErrorMessage } from "../lib/api-client";
import { ProductExternalLink } from "./ProductExternalLink";
import { Button } from "./ui/button";
import { Input } from "./ui/input";

const path = "/api/v1/reviews/standalone";

export function StandaloneReviews() {
	const { t } = useTranslation();
	const [open, setOpen] = useState(false);
	return (
		<details className="border-b border-border px-4 py-2 text-sm" onToggle={(event) => setOpen(event.currentTarget.open)}>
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
			return data?.jobs ?? [];
		},
		refetchInterval: 5000,
	});
	const submit = useMutation({
		mutationFn: async (prUrl: string) => {
			const { error } = await apiClient.POST(path, { body: { prUrl } });
			if (error) throw error;
		},
		onSuccess: () => {
			setUrl("");
			void client.invalidateQueries({ queryKey: [path] });
		},
	});
	const problem = submit.error ?? jobs.error;
	return (
		<div className="mt-2 space-y-2">
			<form className="flex items-center gap-2" onSubmit={(event) => {
				event.preventDefault();
				if (!submit.isPending) submit.mutate(url.trim());
			}}>
				<Input type="url" required aria-label={t("overview.reviewUrl")} placeholder={t("overview.reviewUrl")}
					value={url} onChange={(event) => setUrl(event.target.value)} />
				<Button size="sm" type="submit" disabled={!url.trim() || submit.isPending}>{t("overview.requestReview")}</Button>
			</form>
			{problem && <p role="alert" className="text-error">{apiErrorMessage(problem)}</p>}
			{jobs.data?.map(({ run, phase, baseSha, routing, problem, githubCommentId, githubCommentUrl }) => (
				<article key={run.id} className="space-y-1 break-words rounded-md border border-border p-3 text-xs">
					<p className="font-medium">{run.prUrl} · {phase}</p>
					<p className="font-mono text-muted-foreground">{baseSha} → {run.targetSha} · {run.id}</p>
					<p>{t("overview.reviewResult", { verdict: run.verdict || "—", publication: run.publishState })}</p>
					{githubCommentUrl && githubCommentId ? (
						<ProductExternalLink href={githubCommentUrl} className="text-foreground underline underline-offset-2">
							{t("overview.reviewComment", { id: githubCommentId })}
						</ProductExternalLink>
					) : run.githubReviewId && <p>{run.githubReviewState} {run.githubReviewId}</p>}
					{(problem || run.publishError) && <p className="text-error">{problem} {run.publishError}</p>}
					{run.verdict === "changes_requested" && <p className="font-medium">{routing}</p>}
					{run.body && <p className="whitespace-pre-wrap">{run.body}</p>}
					{run.findings?.map((finding, i) => <p key={i}>{finding.path}:{finding.line} · {finding.body}</p>)}
				</article>
			))}
		</div>
	);
}
