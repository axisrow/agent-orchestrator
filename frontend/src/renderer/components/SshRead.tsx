import { useEffect, useState, type FormEvent } from "react";
import { useNavigate } from "@tanstack/react-router";
import { useTranslation } from "react-i18next";
import { cancelSshRead, disconnectSsh, readSsh, useSshRead } from "../stores/ssh-read";
import { Input } from "./ui/input";
import { Button } from "./ui/button";

const destination = (hostId: string, project?: string) => ({
	to: "/ssh/$sshHost" as const, params: { sshHost: hostId }, search: { project },
});

export function SshForm() {
	const { t } = useTranslation();
	const navigate = useNavigate();
	const [busy, setBusy] = useState(false);
	const [error, setError] = useState(false);
	useEffect(() => () => cancelSshRead(), []);
	async function submit(event: FormEvent<HTMLFormElement>) {
		event.preventDefault();
		if (busy) return;
		const fields = new FormData(event.currentTarget);
		setBusy(true);
		setError(false);
		const data = await readSsh({ host: String(fields.get("host")), port: Number(fields.get("port")), user: String(fields.get("user")) });
		if (data === undefined) return;
		setBusy(false);
		if (!data) setError(true);
		else await navigate(destination(data.hostId));
	}
	return (
		<form className="grid gap-3 text-sm" onSubmit={submit}>
			<p className="text-muted-foreground">{t("home.sshHint")}</p>
			<div className="grid grid-cols-[1fr_6rem] gap-3">
				<label>{t("remote.host")}<Input name="host" defaultValue="127.0.0.1" required pattern="127[.]0[.]0[.]1" disabled={busy} /></label>
				<label>{t("home.sshPort")}<Input name="port" type="number" defaultValue="22" min={1} max={65535} required disabled={busy} /></label>
			</div>
			<label>{t("home.sshUser")}<Input name="user" required autoComplete="off" maxLength={32} disabled={busy} /></label>
			{error && <p role="alert">{t("home.sshFailed")}</p>}
			<Button type="submit" className="justify-self-start" disabled={busy}>{busy ? t("common.loading") : t("cloudCredential.connect")}</Button>
		</form>
	);
}

export function SshSidebar() {
	const current = useSshRead(s => s.current);
	const navigate = useNavigate();
	if (!current) return null;
	const { snapshot, target } = current;
	return (
		<div className="mb-2 grid max-h-48 gap-1 overflow-auto text-sm group-data-[collapsible=icon]:hidden">
			<button className="truncate rounded p-2 text-left hover:bg-muted" onClick={() => void navigate(destination(snapshot.hostId))}>
				{target.user}@{target.host}:{target.port}
			</button>
			{snapshot.projects.map(p => <button key={p.id} className="truncate rounded px-4 py-1 text-left hover:bg-muted"
				onClick={() => void navigate(destination(snapshot.hostId, p.id))}>{p.name}</button>)}
		</div>
	);
}

export function SshProjects({ hostId, project }: { hostId: string; project?: string }) {
	const { t } = useTranslation();
	const navigate = useNavigate();
	const current = useSshRead(s => s.current);
	const [busy, setBusy] = useState(false);
	function leave() {
		disconnectSsh();
		void navigate({ to: "/", replace: true });
	}
	if (!current || current.snapshot.hostId !== hostId) return (
		<div className="p-6"><p role="alert">{t("home.sshFailed")}</p>
			<Button onClick={() => void navigate({ to: "/", replace: true })}>{t("common.close")}</Button>
		</div>
	);
	const { target, snapshot } = current;
	const selected = snapshot.projects.find(p => p.id === project);
	const sessions = snapshot.sessions.filter(s => !project || s.projectId === project);
	return (
		<main className="mx-auto h-full w-full max-w-3xl space-y-5 overflow-auto px-8 py-12 text-sm">
			<h1 className="text-xl font-medium">{target.user}@{target.host}:{target.port}</h1>
			<p className="break-all text-muted-foreground">{t("home.sshRead")} · {t("home.dockerApi", { version: snapshot.apiVersion })} · {hostId}</p>
			<p className="text-xs text-muted-foreground">{t("shell.updatedAt", { time: new Date(current.checkedAt).toLocaleString() })}</p>
			<div className="flex gap-3">
				<Button variant="outline" disabled={busy} onClick={async () => {
					setBusy(true);
					await readSsh(target);
					setBusy(false);
				}}>{busy ? t("common.loading") : t("settings.project.refresh")}</Button>
				<Button variant="outline" onClick={leave}>{t("home.sshDisconnect")}</Button>
			</div>
			<h2 className="font-medium">{t("command.group.projects")} ({snapshot.projects.length})</h2>
			{snapshot.projects.map(p => <button key={p.id} className="block w-full break-all rounded-lg border p-3 text-left hover:bg-muted"
				onClick={() => void navigate(destination(hostId, p.id))}>{p.name} · {p.id}</button>)}
			{project && !selected ? <p role="alert">{t("home.sshFailed")}</p> : <>
				<h2 className="font-medium">{selected && selected.name + " · "}{t("command.group.sessions")} ({sessions.length})</h2>
				<ul>{sessions.map(s => <li className="break-all" key={s.id}>{s.projectId} · {s.id}</li>)}</ul>
			</>}
		</main>
	);
}
