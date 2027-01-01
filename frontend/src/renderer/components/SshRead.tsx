import { lazy, Suspense, useCallback, useEffect, useRef, useState, type FormEvent } from "react";
import { useNavigate } from "@tanstack/react-router";
import { useTranslation } from "react-i18next";
import type { SshTarget, SshTerminalBridge } from "../../shared/host-snapshot";
import { useTerminalSession, type AttachableTerminal } from "../hooks/useTerminalSession";
import { sshTerminalSocket } from "../lib/ssh-terminal-socket";
import { createTerminalMux } from "../lib/terminal-mux";
import { cancelSshRead, disconnectSsh, readSsh, useSshRead } from "../stores/ssh-read";
import { useResolvedTheme } from "../stores/ui-store";
import { LazyChunkBoundary } from "./LazyChunkBoundary";
import { Input } from "./ui/input";
import { Button } from "./ui/button";
import { NewTaskButton } from "./NewTaskButton";

const XtermTerminal = lazy(() => import("./XtermTerminal").then((module) => ({ default: module.XtermTerminal })));
const SshEndpointAccount = lazy(() => import("./settings/harness/CustomEndpointMethod").then(module => ({ default: module.SshEndpointAccount })));

const destination = (hostId: string, project?: string) => ({
	to: "/ssh/$sshHost" as const, params: { sshHost: hostId }, search: { project, session: undefined },
});

export function SshForm() {
	const { t } = useTranslation();
	const navigate = useNavigate();
	const [busy, setBusy] = useState(false);
	const [error, setError] = useState(false);
	const [host, setHost] = useState("127.0.0.1");
	useEffect(() => () => cancelSshRead(), []);
	async function submit(event: FormEvent<HTMLFormElement>) {
		event.preventDefault();
		if (busy) return;
		const fields = new FormData(event.currentTarget);
		setBusy(true);
		setError(false);
		const address = String(fields.get("host"));
		const profile = fields.get("sshProfile") === "windows-pilot" ? "windows-pilot" : "pilot";
		const data = await readSsh({ host: address, port: Number(fields.get("port")), user: String(fields.get("user")),
			...(address === "127.0.0.1" ? {} : { profile }),
		});
		if (data === undefined) return;
		setBusy(false);
		if (!data) setError(true);
		else await navigate(destination(data.hostId));
	}
	return (
		<form className="grid gap-3 text-sm" onSubmit={submit}>
			<p className="text-muted-foreground">{t("home.sshHint")}</p>
			<div className="grid grid-cols-[1fr_6rem] gap-3">
				<label>{t("remote.host")}<Input name="host" value={host} onChange={event => setHost(event.target.value)} required maxLength={253} disabled={busy} /></label>
				<label>{t("home.sshPort")}<Input name="port" type="number" defaultValue="22" min={1} max={65535} required disabled={busy} /></label>
			</div>
			<label>{t("home.sshUser")}<Input name="user" required autoComplete="off" maxLength={32} disabled={busy} /></label>
			{host !== "127.0.0.1" && <fieldset className="flex flex-wrap gap-3" disabled={busy}>
				<legend className="mb-1">{t("home.sshHostOs")}</legend>
				<label className="flex items-center gap-2"><input type="radio" name="sshProfile" value="pilot" defaultChecked />{t("home.sshHostUnix")}</label>
				<label className="flex items-center gap-2"><input type="radio" name="sshProfile" value="windows-pilot" />{t("home.sshHostWindows")}</label>
			</fieldset>}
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

type InputEnd = "expired" | "ended";

function SshTerminal({ target, session, manual, shell = false, interactive = false, inputExpiresAt, onInputEnd }: {
	target: SshTarget; session: string; manual: boolean; shell?: boolean; interactive?: boolean;
	inputExpiresAt?: string; onInputEnd?: (reason: InputEnd) => void;
}) {
	const { t } = useTranslation();
	const bridge = window.ao?.sshTerminal;
	if (!bridge) return <p className="p-6" role="alert">{t("home.sshTerminalUnavailable")}</p>;
	return <SshAttachment target={target} session={session} manual={manual} shell={shell} interactive={interactive} inputExpiresAt={inputExpiresAt} onInputEnd={onInputEnd} bridge={bridge} refused={t("home.sshTerminalUnavailable")}
		unreachable={t("home.sshTerminalUnreachable")} />;
}

function SshAttachment({ target, session, manual, shell, interactive, inputExpiresAt, onInputEnd, bridge, refused, unreachable }: {
	target: SshTarget; session: string; manual: boolean; shell: boolean; interactive: boolean; bridge: SshTerminalBridge; refused: string; unreachable: string;
	inputExpiresAt?: string; onInputEnd?: (reason: InputEnd) => void;
}) {
	const { t } = useTranslation();
	const theme = useResolvedTheme();
	const createMux = useCallback(() => createTerminalMux(
		"ssh", sshTerminalSocket(bridge, target, session, refused, unreachable, manual, shell, interactive) as unknown as typeof WebSocket,
	), [bridge, target, session, manual, shell, interactive, refused, unreachable]);
	const { attach, state, error } = useTerminalSession(undefined, {
		daemonReady: true, readOnly: !manual && !interactive, manualInputOnly: interactive, shellTerminalHandleId: session, createMux,
		// SSH, the host and its daemon all answer before the pane opens.
		openTimeoutMs: 15000,
	});
	const [terminal, setTerminal] = useState<AttachableTerminal | null>(null);
	useEffect(() => {
		if (!terminal) return;
		let current = true;
		let detach: (() => void) | undefined;
		const attachNow = () => {
			if (current) detach = attach(terminal);
		};
		void terminal.prepareForActivation().then(attachNow, attachNow);
		return () => {
			current = false;
			detach?.();
		};
	}, [terminal, attach]);
	// Never renew a consumed grant. Drop this attachment at its known expiry or
	// the first refusal/disconnect, and let the parent return to read-only.
	useEffect(() => {
		if (!interactive || !inputExpiresAt || !onInputEnd) return;
		const expiresAt = Date.parse(inputExpiresAt);
		const remaining = expiresAt - Date.now();
		if (!Number.isFinite(remaining) || remaining <= 0) {
			onInputEnd("expired");
			return;
		}
		if (state === "error" || state === "exited" || state === "reattaching") {
			onInputEnd("ended");
			return;
		}
		const timeout = window.setTimeout(() => onInputEnd("expired"), remaining);
		return () => window.clearTimeout(timeout);
	}, [interactive, inputExpiresAt, onInputEnd, state]);
	const notice = state === "error"
		? t("terminal.error", { error: error ?? t("terminal.connectionFailed") })
		: state === "reattaching" ? t("terminal.reattaching")
		: state === "exited" ? t("terminal.agentExited")
		: state === "connecting" ? t("terminal.connecting") : undefined;
	return (
		<div className="terminal-surface relative min-h-0 flex-1 pl-2">
			<LazyChunkBoundary>
				<Suspense fallback={null}>
					<XtermTerminal theme={theme} ariaLabel={t("terminal.sessionAria")} onReady={setTerminal} focusRequested={manual || (interactive && state === "attached")} />
				</Suspense>
			</LazyChunkBoundary>
			{interactive && state === "attached" && <p role="status" className="absolute top-2 right-3 rounded bg-muted px-2 py-1 text-xs text-foreground">{t("home.sshInteractiveReady")}</p>}
			{notice && <p role="status" className="absolute bottom-3 left-4 rounded bg-muted px-3 py-2 text-sm text-foreground">{notice}</p>}
		</div>
	);
}

export function SshProjects({ hostId, project, session }: { hostId: string; project?: string; session?: string }) {
	const { t } = useTranslation();
	const navigate = useNavigate();
	const current = useSshRead(s => s.current);
	const [busy, setBusy] = useState(false);
	// A route or deep link can only open a read-only viewer. Launch requires a click.
	const [manualWorker, setManualWorker] = useState<string>();
	const [inputGrant, setInputGrant] = useState<string>();
	const [consumedInput, setConsumedInput] = useState<string>();
	const [inputEnd, setInputEnd] = useState<InputEnd>();
	useEffect(() => { setInputGrant(undefined); setConsumedInput(undefined); setInputEnd(undefined); }, [hostId, session]);
	const onInputEnd = useCallback((reason: InputEnd) => { setInputGrant(undefined); setInputEnd(reason); }, []);
	const [settings, setSettings] = useState(false);
	const [taskError, setTaskError] = useState<string>();
	const taskPending = useRef(false);
	const taskRequest = useRef<{ hostId: string; projectId: string; id: string } | undefined>(undefined);
	function leave() {
		disconnectSsh();
		void navigate({ to: "/", replace: true });
	}
	const failed = (
		<div className="p-6"><p role="alert">{t("home.sshFailed")}</p>
			<Button onClick={() => void navigate({ to: "/", replace: true })}>{t("common.close")}</Button>
		</div>
	);
	if (!current || current.snapshot.hostId !== hostId) return failed;
	const { target, snapshot } = current;
	const selected = snapshot.projects.find(p => p.id === project);
	const sessions = snapshot.sessions.filter(s => !project || s.projectId === project);
	const manual = !session && !!manualWorker;
	const worker = session ?? manualWorker;
	const shell = !manual && !project && !!snapshot.shells?.some(s => s.id === worker);
	const taskProject = snapshot.taskProject && (!project || project === snapshot.taskProject) ? snapshot.taskProject : undefined;
	async function startTask() {
		if (taskPending.current || !taskProject || !window.ao?.sshTask || !current) return;
		taskPending.current = true;
		setBusy(true);
		setTaskError(undefined);
		const previous = taskRequest.current;
		const id = previous?.hostId === hostId && previous.projectId === taskProject ? previous.id : crypto.randomUUID();
		taskRequest.current = { hostId, projectId: taskProject, id };
		try {
			const reply = await window.ao.sshTask(target, hostId, taskProject, id);
			if (useSshRead.getState().current !== current) return;
			if (!reply || !("sessionId" in reply)) {
				setTaskError(reply && "code" in reply ? reply.code : "REMOTE_TASK_UNCONFIRMED");
				return;
			}
			const refreshed = await readSsh(target);
			if (!refreshed || refreshed.hostId !== hostId || !refreshed.sessions.some(s => s.id === reply.sessionId && s.projectId === taskProject && s.manual)) {
				setTaskError("REMOTE_TASK_UNCONFIRMED");
				return;
			}
			taskRequest.current = undefined;
			setSettings(false);
			setManualWorker(reply.sessionId);
		} catch { setTaskError("REMOTE_TASK_UNCONFIRMED"); }
		finally { taskPending.current = false; setBusy(false); }
	}
	if (worker) {
		// Only a session of the verified snapshot opens; the host resolves the rest.
		if (!shell && !sessions.some(s => s.id === worker && (!manual || s.manual))) return failed;
		const grant = !manual && !shell ? sessions.find(s => s.id === worker)?.interactive : undefined;
		const grantKey = grant && target.profile === "pilot" ? JSON.stringify([hostId, worker, grant.generation, grant.grantId, grant.expiresAt]) : undefined;
		const interactive = !!grantKey && inputGrant === grantKey;
		const canEnable = !!grant && !!grantKey && consumedInput !== grantKey && Date.parse(grant.expiresAt) > Date.now();
		return (
			<main className="flex h-full w-full flex-col">
				<div className="flex items-center gap-3 border-b px-4 py-2 text-sm">
					<Button variant="outline" onClick={() => {
						setManualWorker(undefined);
						setInputGrant(undefined);
						void navigate(destination(hostId, project));
					}}>{t("home.sshTerminalBack")}</Button>
					<span className="truncate font-mono text-xs">{target.user}@{target.host}:{target.port} · {shell ? t("home.sshQaShell") : worker}</span>
					<span className="ml-auto text-muted-foreground">{manual ? t("home.sshManual") : interactive ? t("home.sshInteractiveHint") : t("home.sshTerminalHint")}</span>
					{interactive ? <Button variant="outline" onClick={() => setInputGrant(undefined)}>{t("home.sshDisableInput")}</Button> : canEnable && <Button variant="outline" onClick={(event) => {
						// The explicit handoff may release this button only. xterm's
						// existing autofocus guard still protects other controls/dialogs.
						if (document.activeElement === event.currentTarget) event.currentTarget.blur();
						setInputEnd(undefined);
						setConsumedInput(grantKey);
						setInputGrant(grantKey);
					}}>{t("home.sshEnableInput")}</Button>}
				</div>
				{!interactive && !manual && !shell && target.profile === "pilot" && (inputEnd || !canEnable) && <div className="space-y-1 border-b bg-background px-4 py-2 text-xs text-foreground">
					{inputEnd && <p role="status">{t(inputEnd === "expired" ? "home.sshInputExpired" : "home.sshInputEnded")}</p>}
					{!canEnable && <p>{t("home.sshInputGrantHelp")}</p>}
				</div>}
				<SshTerminal key={JSON.stringify([target, worker, manual, interactive])} target={target} session={worker} manual={manual} shell={shell} interactive={interactive}
					inputExpiresAt={grant?.expiresAt} onInputEnd={onInputEnd} />
			</main>
		);
	}
	return (
		<main className="mx-auto h-full w-full max-w-3xl space-y-5 overflow-auto px-8 py-12 text-sm">
			<h1 className="text-xl font-medium">{target.user}@{target.host}:{target.port}</h1>
			<p className="break-all text-muted-foreground">
				{!sessions.some(s => s.manual) && <>{t("home.sshRead")} · </>}
				{t("home.dockerApi", { version: snapshot.apiVersion })} · {hostId}
			</p>
			<p className="text-xs text-muted-foreground">{t("shell.updatedAt", { time: new Date(current.checkedAt).toLocaleString() })}</p>
			<div className="flex gap-3">
				<Button variant="outline" disabled={busy} onClick={async () => {
					setBusy(true);
					await readSsh(target);
					setBusy(false);
				}}>{busy ? t("common.loading") : t("settings.project.refresh")}</Button>
				{snapshot.endpointAgent && <Button variant="outline" disabled={busy} aria-expanded={settings} onClick={() => setSettings(!settings)}>{t("settings.title")} · {t("settings.project.agents")}</Button>}
				<Button variant="outline" onClick={leave}>{t("home.sshDisconnect")}</Button>
			</div>
			{settings && snapshot.endpointAgent && !busy && <LazyChunkBoundary>
				<Suspense fallback={<p>{t("common.loading")}</p>}><SshEndpointAccount connection={current} /></Suspense>
			</LazyChunkBoundary>}
			{!project && snapshot.shells?.map(s => <div key={s.id} className="flex items-center gap-3">
				<span className="flex-1">{t("home.sshQaShell")}</span>
				<Button size="sm" variant="outline" onClick={() => void navigate({
					to: "/ssh/$sshHost", params: { sshHost: hostId }, search: { project: undefined, session: s.id },
				})}>{t("home.sshTerminal")}</Button>
			</div>)}
			<h2 className="font-medium">{t("command.group.projects")} ({snapshot.projects.length})</h2>
			{snapshot.projects.map(p => <button key={p.id} className="block w-full break-all rounded-lg border p-3 text-left hover:bg-muted"
				onClick={() => void navigate(destination(hostId, p.id))}>{p.name} · {p.id}</button>)}
			{project && !selected ? <p role="alert">{t("home.sshFailed")}</p> : <>
				<div className="flex items-center justify-between gap-3">
					<h2 className="font-medium">{selected && selected.name + " · "}{t("command.group.sessions")} ({sessions.length})</h2>
					{taskProject && window.ao?.sshTask && <NewTaskButton disabled={busy} onClick={() => void startTask()} />}
				</div>
				{taskError && <p role="alert" className="text-destructive">{t("home.sshTaskFailed", { defaultValue: "Could not confirm the remote task. Check the host and retry." })} ({taskError})</p>}
				<ul className="space-y-2">{sessions.map(s => <li className="flex items-center gap-3" key={s.id}>
					<span className="min-w-0 flex-1 break-all">{s.projectId} · {s.id}</span>
					{s.manual
						? <Button size="sm" disabled={busy} onClick={() => setManualWorker(s.id)}>{t("home.sshOpenClaude")}</Button>
						: <Button size="sm" variant="outline" onClick={() => void navigate({
							to: "/ssh/$sshHost", params: { sshHost: hostId }, search: { project, session: s.id },
						})}>{t("home.sshTerminal")}</Button>}
				</li>)}</ul>
			</>}
		</main>
	);
}
