import { useState } from "react";
import { useTranslation } from "react-i18next";
import type { DockerSnapshot, DockerTarget } from "../../shared/docker-snapshot";
import { Button } from "./ui/button";

export function DockerHostRead({ target }: { target: DockerTarget }) {
	const { t } = useTranslation();
	const [state, setState] = useState<"idle" | "loading" | "error" | DockerSnapshot>("idle");
	async function read() {
		setState("loading");
		try {
			const result = await window.ao?.localDocker?.read();
			setState(result?.hostId === target.hostId && result.apiVersion === 1 ? result : "error");
		} catch {
			setState("error");
		}
	}
	return (
		<section className="flex flex-col gap-3 text-sm">
			<h3 className="font-medium">{t("home.localDocker")}</h3>
			<code className="break-all text-xs">{target.containerId}<br />{target.hostId}</code>
			<Button type="button" className="self-start" disabled={state === "loading"} onClick={read}>
				{typeof state === "object" ? t("settings.project.refresh") : state === "loading" ? t("common.loading") : t("cloudCredential.connect")}
			</Button>
			{state === "error" && <p role="alert">{t("home.dockerReadFailed")}</p>}
			{typeof state === "object" && (
				<div className="space-y-2 break-all">
					<p role="status">{t("cloud.lifecycle.connected")} · {t("home.dockerApi", { version: state.apiVersion })}</p>
					<h4>{t("command.group.projects")} ({state.projects.length})</h4>
					<ul>{state.projects.map(p => <li key={p.id}>{p.name} · {p.id}</li>)}</ul>
					<h4>{t("command.group.sessions")} ({state.sessions.length})</h4>
					<ul>{state.sessions.map(s => <li key={s.id}>{s.projectId} · {s.id}</li>)}</ul>
				</div>
			)}
		</section>
	);
}
