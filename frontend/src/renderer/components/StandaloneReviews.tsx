import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useTranslation } from "react-i18next";
import { useConnectedHosts } from "../hooks/useHostConnection";
import { apiErrorMessage } from "../lib/api-client";
import { clientForSessionHost, connectedHost, labelForHost } from "../lib/host-clients";
import { LOCAL_HOST, type HostId } from "../lib/hosts";
import { ProductExternalLink } from "./ProductExternalLink";
import { SettingsOptionMenu } from "./settings/SettingsOptionMenu";
import { Button } from "./ui/button";
import { Input } from "./ui/input";

const path = "/api/v1/reviews/standalone";

function secureHost(id: HostId) {
	return connectedHost(id)?.url.startsWith("https://");
}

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
	const [host, setHost] = useState(LOCAL_HOST);
	const hosts = useConnectedHosts().filter(secureHost);
	const offline = host !== LOCAL_HOST && !hosts.includes(host);
	return <>
		{(hosts.length > 0 || offline) && <SettingsOptionMenu
			aria-label={t("remote.host")}
			value={host}
			options={[
				{ value: LOCAL_HOST, label: t("settings.harness.thisComputer") },
				...hosts.map((id) => ({ value: id, label: labelForHost(id) ?? id })),
				...(offline ? [{ value: host, label: t("remote.hostLabel", { hostId: host }) }] : []),
			]}
			onChange={setHost}
			triggerClassName="mt-2 w-fit max-w-full"
		/>}
		{offline ? <p role="alert" className="text-error">{t("remote.hostOffline")}</p> : <HostQueue key={host} host={host} />}
	</>;
}

function HostQueue({ host }: { host: HostId }) {
	const { t } = useTranslation();
	const client = useQueryClient();
	const [url, setUrl] = useState("");
	const queryKey = [path, host];
	const api = () => {
		if (host !== LOCAL_HOST && !secureHost(host)) throw new Error(t("remote.hostOffline"));
		return clientForSessionHost(host);
	};
	const readQueue = async (target: ReturnType<typeof api>, signal?: AbortSignal) => {
		const { data, error } = await target.GET(path, { signal, cache: "no-store", redirect: "error" });
		if (error) throw error;
		return data;
	};
	const jobs = useQuery({
		queryKey,
		queryFn: ({ signal }) => readQueue(api(), signal),
		refetchInterval: 5000,
		gcTime: 0,
	});
	const ready = !jobs.error && jobs.data?.isolatedLaunchConfigured === true;
	const submit = useMutation({
		mutationFn: async (prUrl: string) => {
			// A cached queue may predate a reconnect or a daemon downgrade.
			const target = api();
			const latest = await readQueue(target);
			if (api() !== target) throw new Error(t("remote.hostOffline"));
			if (latest?.isolatedLaunchConfigured !== true) {
				throw new Error(t(latest?.isolatedLaunchConfigured === false ? "overview.reviewHostRequired" : "remote.hostIncompatible"));
			}
			const { error } = await target.POST(path, { body: { prUrl }, redirect: "error" });
			if (error) throw error;
		},
		onSuccess: () => {
			setUrl("");
			void client.invalidateQueries({ queryKey });
		},
	});
	const problem = submit.error ?? jobs.error;
	return (
		<div className="mt-2 space-y-2">
			<form className="flex items-center gap-2" onSubmit={(event) => {
				event.preventDefault();
				if (ready && url.trim() && !submit.isPending) submit.mutate(url.trim());
			}}>
				<Input type="url" required aria-label={t("overview.reviewUrl")} placeholder={t("overview.reviewUrl")}
					value={url} onChange={(event) => setUrl(event.target.value)} />
				<Button size="sm" type="submit" disabled={!ready || !url.trim() || submit.isPending}>{t("overview.requestReview")}</Button>
			</form>
			{!problem && jobs.isSuccess && !ready && <p role="alert" className="text-error">
				{t(jobs.data?.isolatedLaunchConfigured === false ? "overview.reviewHostRequired" : "remote.hostIncompatible")}
			</p>}
			{problem && <p role="alert" className="text-error">{apiErrorMessage(problem)}</p>}
			{jobs.data?.jobs?.map(({ run, phase, baseSha, routing, problem, githubCommentId, githubCommentUrl }) => (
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
