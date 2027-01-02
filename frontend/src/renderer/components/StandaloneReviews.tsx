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

const botName = "AO Mate";
const commands = ["review", "full review", "pause", "resume"] as const;
const commandLabel = (cmd: (typeof commands)[number]) => `@aomate ${cmd}`;
type BotCommand = (typeof commands)[number] | "cancel" | "reconcile" | "retry delivery";
const path = "/api/v1/reviews/standalone";
const projectPath = "/api/v1/reviews/standalone/project";

function matchesPilot(url: string, repository?: string) {
	return !!repository && url.trim().toLowerCase().startsWith(`https://github.com/${repository}/pull/`);
}

function secureHost(id: HostId) {
	return connectedHost(id)?.url.startsWith("https://");
}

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
	const [projectId, setProjectId] = useState("");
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
		mutationFn: async ({ prUrl, botCommand, projectId }: { prUrl: string; botCommand?: BotCommand; projectId?: string }) => {
			// A cached queue may predate a reconnect or a daemon downgrade.
			const target = api();
			const latest = await readQueue(target);
			if (api() !== target) throw new Error(t("remote.hostOffline"));
			if (latest?.isolatedLaunchConfigured !== true) {
				throw new Error(t(latest?.isolatedLaunchConfigured === false ? "overview.reviewHostRequired" : "remote.hostIncompatible"));
			}
			// A reconnect must not turn a bot command into a regular comment
			// or silently switch a local-only request to publication.
			const current = latest.bot;
			const changed = !current?.enabled || current.repository !== jobs.data?.bot?.repository ||
				current.publish !== jobs.data?.bot?.publish;
			if (matchesPilot(prUrl, current?.repository) !== !!botCommand || (botCommand && changed)) {
				void client.invalidateQueries({ queryKey });
				throw new Error(t("overview.botPolicyChanged"));
			}
			// Project settings are an explicit capability, never an ignored field
			// on an older daemon. The separate path refuses a downgrade even
			// between this check and the POST.
			if (projectId && (botCommand || matchesPilot(prUrl, current?.repository))) throw new Error(t("overview.reviewProjectPilot"));
			if (projectId && latest.projectSettingsSupported !== true) throw new Error(t("remote.hostIncompatible"));
			const { error } = projectId
				? await target.POST(projectPath, { body: { prUrl, projectId }, redirect: "error" })
				: await target.POST(path, { body: botCommand ? { prUrl, botCommand } : { prUrl }, redirect: "error" });
			if (error) throw error;
		},
		onSuccess: () => {
			setUrl("");
			setProjectId("");
			void client.invalidateQueries({ queryKey });
		},
	});
	const problem = submit.error ?? jobs.error;
	const bot = jobs.data?.bot;
	const isPilot = matchesPilot(url, bot?.repository);
	const explicitProject = projectId.trim();
	const projectSupported = jobs.data?.projectSettingsSupported === true;
	const blockedProject = !!explicitProject && (isPilot || !projectSupported);
	const action = (prUrl: string, botCommand: BotCommand, label: string) => (
		<Button
			key={botCommand}
			size="sm"
			type="button"
			variant="outline"
			disabled={!ready || submit.isPending}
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
					if (ready && url.trim() && !submit.isPending && !blockedProject && (!isPilot || bot?.enabled))
						submit.mutate({ prUrl: url.trim(), botCommand: isPilot ? "review" : undefined, ...(explicitProject ? { projectId: explicitProject } : {}) });
				}}
			>
				<Input
					type="url"
					required
					disabled={submit.isPending}
					aria-label={t("overview.reviewUrl")}
					placeholder={t("overview.reviewUrl")}
					value={url}
					onChange={(event) => setUrl(event.target.value)}
				/>
				<Button
					size="sm"
					type="submit"
					disabled={!ready || !url.trim() || submit.isPending || blockedProject || (isPilot && !bot?.enabled)}
				>
					{isPilot ? commandLabel("review") : t("overview.requestReview")}
				</Button>
				{isPilot && bot?.enabled && !blockedProject && commands.slice(1).map((cmd) => action(url.trim(), cmd, commandLabel(cmd)))}
				{((projectSupported && !isPilot) || explicitProject) && <details className="w-full order-last">
					<summary className="cursor-pointer text-xs text-muted-foreground">{t("overview.reviewProject")}</summary>
					<Input className="mt-1" disabled={submit.isPending} aria-label={t("overview.reviewProject")}
						value={projectId} onChange={(event) => setProjectId(event.target.value)} />
					{blockedProject && <p role="alert" className="text-error text-xs">{t(isPilot ? "overview.reviewProjectPilot" : "remote.hostIncompatible")}</p>}
				</details>}
			</form>
			{!problem && jobs.isSuccess && !ready && <p role="alert" className="text-error">
				{t(jobs.data?.isolatedLaunchConfigured === false ? "overview.reviewHostRequired" : "remote.hostIncompatible")}
			</p>}
			{problem && (
				<p role="alert" className="text-error">
					{apiErrorMessage(problem)}
				</p>
			)}
			{jobs.data?.jobs?.map(({ run, phase, baseSha, routing, problem, model, effort, githubCommentId, githubCommentUrl, botMode, botModel, botCoverage, botScope }) => (
				<article key={run.id} className="space-y-1 break-words rounded-md border border-border p-3 text-xs">
					<p className="font-medium">
						{run.prUrl} · {phase}{!botScope && model && ` · ${model}`}{!botScope && effort && ` · ${effort}`}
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
