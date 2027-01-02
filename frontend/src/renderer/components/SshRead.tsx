import { lazy, Suspense, useCallback, useEffect, useLayoutEffect, useRef, useState, type FormEvent } from "react";
import { useNavigate } from "@tanstack/react-router";
import { useTranslation } from "react-i18next";
import { ChevronDown, ChevronRight } from "lucide-react";
import type { SshTarget, SshTerminalBridge, SshCatalogEntry, SshHostFailure, RemoteSessionSummary } from "../../shared/host-snapshot";
import { remoteWorkerEnded as workerEnded } from "../../shared/host-snapshot";
import { useTerminalSession, type AttachableTerminal } from "../hooks/useTerminalSession";
import { sshTerminalSocket } from "../lib/ssh-terminal-socket";
import { createTerminalMux } from "../lib/terminal-mux";
import { cancelSshRead, disconnectSsh, forgetSsh, invalidateSshWorkerTerminal, loadSshHosts, readSsh, selectSshHost, sshConnection, targetForHost, useSshRead, type SshRead } from "../stores/ssh-read";
import { effectiveRemoteWorker, terminalWorkerInvalidated, type RemoteWorkerTerminalBinding } from "../lib/remote-worker-terminal-invalidation";
import { useSshHostView } from "../stores/ssh-host-view";
import { LOCAL_HOST } from "../lib/hosts";
import { getAgentActivityView, getAttentionZoneView, getSessionStatusView } from "../lib/session-presentation";
import { useResolvedTheme, useUiStore } from "../stores/ui-store";
import { LazyChunkBoundary } from "./LazyChunkBoundary";
import { Input } from "./ui/input";
import { Button } from "./ui/button";
import { NewTaskButton } from "./NewTaskButton";
import { requestEndpoint } from "../hooks/useAgentEndpoint";
import { createSshTask, createTaskRouteEpoch } from "../lib/ssh-task";
import { TaskComposerForm } from "@aoagents/product-ui";
import { NewTaskDialogFrame } from "./NewTaskDialog";

const XtermTerminal = lazy(() => import("./XtermTerminal").then((module) => ({ default: module.XtermTerminal })));
const SshEndpointAccount = lazy(() => import("./settings/harness/CustomEndpointMethod").then(module => ({ default: module.SshEndpointAccount })));

const destination = (hostId: string, project?: string) => ({
	to: "/ssh/$sshHost" as const, params: { sshHost: hostId }, search: { project, session: undefined },
});

const sshFailureKey = (reason: SshHostFailure | undefined) => reason === "agent-unavailable" ? "remote.sshSavedAgentUnavailable" as const
	: reason === "identity-mismatch" ? "remote.sshSavedIdentityMismatch" as const
	: reason === "catalog-unavailable" ? "remote.sshSavedCatalogUnavailable" as const : "home.sshTerminalUnreachable" as const;
const hostLabel = (entry: SshCatalogEntry) => entry.label || `${entry.user}@${entry.host}:${entry.port}`;

function SshFailureNotice({ failure, role, expand = false }: { failure: SshHostFailure; role: "alert" | "status"; expand?: boolean }) {
	const { t } = useTranslation();
	const diagnostic = typeof failure === "object" && failure.kind === "diagnostic" ? failure : undefined;
	return <div role={role} className="space-y-1">
		<p>{t(diagnostic ? "remote.sshSavedUnverified" : sshFailureKey(failure))}</p>
		{diagnostic && <details open={expand || undefined}>
			<summary className="cursor-pointer text-muted-foreground">{t("daemon.showDetails")}</summary>
			<p className="text-xs text-muted-foreground">{t("daemon.details.code", { code:`${diagnostic.stage} (${diagnostic.exitCode})` })}</p>
			<p className="whitespace-pre-line break-all font-mono text-xs">{diagnostic.details}</p>
		</details>}
	</div>;
}

export function SshForm() {
	const { t } = useTranslation();
	const navigate = useNavigate();
	const [busy, setBusy] = useState(false);
	const [error, setError] = useState<SshHostFailure | null>(null);
	const [host, setHost] = useState("127.0.0.1");
	const saved = useSshRead(s => s.saved);
	const pendingTarget = useRef<SshTarget | undefined>(undefined);
	useEffect(() => { void loadSshHosts(); return () => { if (pendingTarget.current) cancelSshRead(pendingTarget.current); }; }, []);
	async function connect(target: SshTarget, expectedHostId?: string, label?: string) {
		if (busy) return;
		setBusy(true); setError(null); pendingTarget.current = target;
		const data = await readSsh(target, expectedHostId, label, setError);
		pendingTarget.current = undefined;
		if (data === undefined) return;
		setBusy(false);
		if (data) await navigate(destination(data.hostId));
	}
	async function submit(event: FormEvent<HTMLFormElement>) {
		event.preventDefault();
		const fields = new FormData(event.currentTarget);
		const address = String(fields.get("host"));
		const profile = fields.get("sshProfile") === "windows-pilot" ? "windows-pilot" : "pilot";
		const label = String(fields.get("label") ?? "").trim();
		await connect({ host: address, port: Number(fields.get("port")), user: String(fields.get("user")), ...(address === "127.0.0.1" ? {} : { profile }) }, undefined, label || undefined);
	}
	return (
		<form className="grid gap-3 text-sm" onSubmit={submit}>
			<p className="text-muted-foreground">{t("home.sshHint")}</p>
			{saved.length > 0 && <div className="grid gap-1" aria-label={t("remote.savedHosts")}>
				<span className="text-muted-foreground">{t("remote.savedHosts")}</span>
				{saved.map(entry => <Button key={entry.hostId} type="button" variant="outline" disabled={busy}
					onClick={() => void connect(targetForHost(entry), entry.hostId)}>{hostLabel(entry)}</Button>)}
			</div>}
			<label>{t("remote.name")}<Input name="label" maxLength={128} disabled={busy} /></label>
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
			{error && <SshFailureNotice failure={error} role="alert" expand />}
			<Button type="submit" className="justify-self-start" disabled={busy}>{busy ? t("common.loading") : t("cloudCredential.connect")}</Button>
		</form>
	);
}

function WorkerState({ session, checkedAt, compact = false }: { session: RemoteSessionSummary; checkedAt: number; compact?: boolean }) {
	const { t } = useTranslation();
	const ended = workerEnded(session);
	const ready = session.statusReadiness === "ready";
	const activity = session.activity;
	const view = getAgentActivityView(ready && activity?.state ? { state: activity.state, lastActivityAt: activity.lastActivityAt ?? "", turnStalled: activity.turnStalled } : undefined, t);
	const noSignal = ready && session.status === "no_signal";
	const stalled = ready && activity?.state === "active" && activity.turnStalled === true;
	const label = ended === "terminated" ? t("terminal.sessionTerminated") : ended === "exited" && ready ? t("terminal.agentExited")
		: noSignal ? getSessionStatusView("no_signal", t).label : stalled ? t("remote.sshTurnStalled") : view.label;
	const indicator = ended === "terminated" ? getSessionStatusView("terminated", t).dotClassName
		: ended === "exited" && ready ? getSessionStatusView("exited", t).dotClassName
		: noSignal && !ended ? getAttentionZoneView("no_signal", t).dotClassName : view.dotClassName;
	const status = ready && session.status && !(stalled && session.status === "working") ? getSessionStatusView(session.status === "unknown_error" ? "unknown" : session.status, t).label : undefined;
	return <span title={t("shell.updatedAt", { time: new Date(checkedAt).toLocaleString() })} className={compact ? "ml-1 inline-flex items-center gap-1 text-xs text-muted-foreground" : "flex flex-col gap-1 text-xs text-muted-foreground"}>
		<span className="inline-flex items-center gap-1"><span aria-hidden="true" className={`inline-block size-2 rounded-full ${indicator}`}/>{label}</span>
		{!compact && ready && !ended && status && status !== label && status !== view.label && <span>{status}</span>}
		{!compact && ready && activity?.lastActivityAt && <span>{t("remote.sshLastActivity", { time: new Date(activity.lastActivityAt).toLocaleString() })}</span>}
		{!compact && ready && session.lastEventAt && session.lastEventAt !== activity?.lastActivityAt && <span>{t("remote.sshLastEvent", { time: new Date(session.lastEventAt).toLocaleString() })}</span>}
	</span>;
}

export function SshSidebar({ localConfigured = true, catalogReady = true }: { localConfigured?: boolean; catalogReady?: boolean }) {
	const { t } = useTranslation();
	const state = useSshRead();
	const { grouping, collapsed, setGrouping, toggle } = useSshHostView();
	const navigate = useNavigate();
	const connectingRef = useRef(new Set<string>());
	const [connecting, setConnecting] = useState<Set<string>>(new Set());
	const [confirmForget, setConfirmForget] = useState<string>();
	const [forgetFailed, setForgetFailed] = useState<string>();
	useEffect(() => { if (catalogReady) void loadSshHosts(); }, [catalogReady]);
	const catalog = state.saved.length ? state.saved : state.current ? [{ ...state.current.target, hostId: state.current.snapshot.hostId }] : [];
	const multi = catalog.length + (localConfigured ? 1 : 0) > 1;
	if (!catalog.length) return null;
	const grouped = multi && grouping === "host";
	const connect = async (entry: SshCatalogEntry) => {
		if (connectingRef.current.has(entry.hostId)) return;
		if (sshConnection(useSshRead.getState(), entry.hostId)) {
			selectSshHost(entry.hostId); void navigate(destination(entry.hostId)); return;
		}
		connectingRef.current.add(entry.hostId); setConnecting(new Set(connectingRef.current));
		try {
			const data = await readSsh(targetForHost(entry), entry.hostId);
			if (data && useSshRead.getState().current?.snapshot.hostId === entry.hostId) void navigate(destination(entry.hostId));
		} finally { connectingRef.current.delete(entry.hostId); setConnecting(new Set(connectingRef.current)); }
	};
	const renderProjects = (entry: SshCatalogEntry, connection: SshRead, label: boolean) => connection.snapshot.projects.map(p => <div key={JSON.stringify([entry.hostId, p.id])} className="grid gap-0.5">
		<button className="truncate rounded px-4 py-1 text-left hover:bg-muted" onClick={() => { selectSshHost(entry.hostId); void navigate(destination(entry.hostId, p.id)); }}>{p.name}{label && <span className="ml-1 text-xs text-muted-foreground"> · {hostLabel(entry)}</span>}</button>
		{connection.snapshot.sessions.filter(s => s.projectId === p.id).flatMap(s => effectiveRemoteWorker(connection, s.id) ?? []).map(s => <div key={JSON.stringify([entry.hostId, p.id, s.id])} className="flex min-w-0 items-center"><button className="min-w-0 truncate rounded pl-7 py-1 text-left hover:bg-muted" onClick={() => { selectSshHost(entry.hostId); void navigate({ ...destination(entry.hostId, p.id), search: { project: p.id, session: s.id } }); }}>{s.id}</button><WorkerState session={s} checkedAt={connection.checkedAt} compact /></div>)}
	</div>);
	const renderStale = (entry: SshCatalogEntry) => {
		const previous = state.stale[entry.hostId];
		if (!previous) return null;
		return <div key={entry.hostId} className="grid gap-0.5 text-muted-foreground" aria-label={`${hostLabel(entry)} · ${t("remote.sshSavedUnverified")}`}>
			{previous.projects.map(p => <div key={p.id} className="grid gap-0.5"><span className="truncate px-4 py-1">{p.name} · {hostLabel(entry)} · {t("remote.sshSavedUnverified")}</span>
			{previous.sessions.filter(s => s.projectId === p.id).map(s => <span key={s.id} className="truncate px-7 py-1">{s.id} · {t("activity.unknown")}</span>)}</div>)}
		</div>;
	};
	return <div className="mb-2 grid gap-1 text-sm group-data-[collapsible=icon]:hidden" aria-label={t("remote.savedHosts")}>
		{multi && <div className="flex gap-1" role="group" aria-label={t("remote.hosts")}>
			<Button size="sm" variant={grouped ? "primary" : "outline"} aria-pressed={grouped} onClick={() => setGrouping("host")}>{t("remote.sshGroupHost")}</Button>
			<Button size="sm" variant={grouped ? "outline" : "primary"} aria-pressed={!grouped} onClick={() => setGrouping("project")}>{t("remote.sshGroupProject")}</Button>
		</div>}
		{catalog.map(entry => {
			const connection = sshConnection(state, entry.hostId), opened = !collapsed.includes(entry.hostId), failure = state.failures[entry.hostId], label = hostLabel(entry);
			return <div key={entry.hostId} data-ssh-host-id={entry.hostId} className="grid gap-1">
				{(multi || !connection) && <div className="flex items-center gap-1">
					{grouped ? <button className="flex min-w-0 flex-1 items-center gap-1 rounded px-1 py-1 text-left hover:bg-muted" aria-expanded={opened} onClick={() => toggle(entry.hostId)}>{opened ? <ChevronDown size={16}/> : <ChevronRight size={16}/>}<span className="truncate">{label}</span></button> : <button className="min-w-0 flex-1 truncate rounded px-1 py-1 text-left hover:bg-muted" onClick={() => void connect(entry)}>{label}</button>}
					<span className="text-xs text-muted-foreground">{connecting.has(entry.hostId) ? t("common.loading") : connection ? t("remote.sshSavedOnline") : failure ? t("remote.sshSavedUnverified") : t("remote.sshSavedDisconnected")}</span>
				</div>}
				{failure && <div className="text-xs text-error"><SshFailureNotice failure={failure} role="status" /></div>}
				{(!grouped || opened) && <>
					<div className="flex flex-wrap gap-1">
						{connection ? <><Button size="sm" variant="outline" onClick={() => void connect(entry)}>{t("remote.host")}</Button><Button size="sm" variant="outline" onClick={() => disconnectSsh(entry.hostId)}>{t("home.sshDisconnect")}</Button></> : <Button size="sm" variant="outline" disabled={connecting.has(entry.hostId)} onClick={() => void connect(entry)}>{t("cloudCredential.connect")}</Button>}
						{window.ao?.forgetSshHost && <Button size="sm" variant="ghost" onClick={() => setConfirmForget(entry.hostId)}>{t("remote.removeHost", { label })}</Button>}
					</div>
					{confirmForget === entry.hostId && <div className="grid gap-1 rounded border p-1"><p>{t("remote.removeDescription")}</p><div className="flex gap-1"><Button size="sm" variant="outline" onClick={async () => { const ok = await forgetSsh(entry.hostId); setForgetFailed(ok ? undefined : entry.hostId); setConfirmForget(undefined); }}>{t("remote.removeHost", { label })}</Button><Button size="sm" variant="ghost" onClick={() => setConfirmForget(undefined)}>{t("confirm.cancel")}</Button></div></div>}
					{forgetFailed === entry.hostId && <p role="alert">{t("remote.removeHostFailed")}</p>}
					{grouped && (connection ? renderProjects(entry, connection, false) : renderStale(entry))}
				</>}
			</div>;
		})}
		{!grouped && catalog.flatMap(entry => { const connection = sshConnection(state, entry.hostId); return connection ? renderProjects(entry, connection, multi) : [renderStale(entry)]; })}
		{grouped && localConfigured && <button data-ssh-host-id={LOCAL_HOST} aria-expanded={!collapsed.includes(LOCAL_HOST)} className="flex items-center gap-1 rounded px-1 py-1 text-left hover:bg-muted" onClick={() => toggle(LOCAL_HOST)}>{collapsed.includes(LOCAL_HOST) ? <ChevronRight size={16}/> : <ChevronDown size={16}/>}<span>{t("remote.thisComputer")}</span></button>}
	</div>;
}

type InputEnd = "expired" | "ended";

function SshTerminal({ target, session, manual, shell = false, interactive = false, shellInput = false, inputExpiresAt, onInputEnd, onWorkerTerminalLoss }: {
	target: SshTarget; session: string; manual: boolean; shell?: boolean; interactive?: boolean; shellInput?: boolean;
	inputExpiresAt?: string; onInputEnd?: (reason: InputEnd) => void; onWorkerTerminalLoss?: () => void;
}) {
	const { t } = useTranslation();
	const bridge = window.ao?.sshTerminal;
	if (!bridge) return <p className="p-6" role="alert">{t("home.sshTerminalUnavailable")}</p>;
	return <SshAttachment target={target} session={session} manual={manual} shell={shell} interactive={interactive} shellInput={shellInput} inputExpiresAt={inputExpiresAt} onInputEnd={onInputEnd} onWorkerTerminalLoss={onWorkerTerminalLoss} bridge={bridge} refused={t("home.sshTerminalUnavailable")}
		unreachable={t("home.sshTerminalUnreachable")} />;
}

function SshAttachment({ target, session, manual, shell, interactive, shellInput, inputExpiresAt, onInputEnd, onWorkerTerminalLoss, bridge, refused, unreachable }: {
	target: SshTarget; session: string; manual: boolean; shell: boolean; interactive: boolean; shellInput: boolean; bridge: SshTerminalBridge; refused: string; unreachable: string;
	inputExpiresAt?: string; onInputEnd?: (reason: InputEnd) => void; onWorkerTerminalLoss?: () => void;
}) {
	const { t } = useTranslation();
	const theme = useResolvedTheme();
	const createMux = useCallback(() => createTerminalMux(
		"ssh", sshTerminalSocket(bridge, target, session, refused, unreachable, manual, shell, interactive, shellInput) as unknown as typeof WebSocket,
	), [bridge, target, session, manual, shell, interactive, shellInput, refused, unreachable]);
	const { attach, state, error } = useTerminalSession(undefined, {
		daemonReady: true, autoReattach: !onWorkerTerminalLoss, readOnly: !manual && !interactive && !shellInput, manualInputOnly: interactive || shellInput, shellTerminalHandleId: session, createMux,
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
	// A lost ordinary worker relay is not evidence that the worker terminated.
	// Retire that exact attachment before any fallback can create another mux.
	const lossReported = useRef(false);
	useEffect(() => {
		if (!onWorkerTerminalLoss || lossReported.current || !["error", "exited", "reattaching"].includes(state)) return;
		lossReported.current = true;
		onWorkerTerminalLoss();
	}, [state, onWorkerTerminalLoss]);
	// Never renew a consumed grant. Drop this attachment at its known expiry or
	// the first refusal/disconnect, and let the parent return to read-only.
	useEffect(() => {
		if ((!interactive && !shellInput) || !inputExpiresAt || !onInputEnd) return;
		const expiresAt = Date.parse(inputExpiresAt);
		const remaining = expiresAt - Date.now();
		if (!Number.isFinite(remaining) || remaining <= 0) {
			onInputEnd("expired");
			return;
		}
		if (state === "error" || state === "exited" || state === "reattaching") {
			if (!onWorkerTerminalLoss) onInputEnd("ended");
			return;
		}
		const timeout = window.setTimeout(() => onInputEnd("expired"), remaining);
		return () => window.clearTimeout(timeout);
	}, [interactive, shellInput, inputExpiresAt, onInputEnd, onWorkerTerminalLoss, state]);
	const notice = state === "error"
		? t("terminal.error", { error: error ?? t("terminal.connectionFailed") })
		: state === "reattaching" ? t("terminal.reattaching")
		: state === "exited" ? t("terminal.agentExited")
		: state === "connecting" ? t("terminal.connecting") : undefined;
	return (
		<div className="terminal-surface relative min-h-0 flex-1 pl-2">
			<LazyChunkBoundary>
				<Suspense fallback={null}>
					<XtermTerminal theme={theme} ariaLabel={t("terminal.sessionAria")} onReady={setTerminal} focusRequested={manual || ((interactive || shellInput) && state === "attached")} />
				</Suspense>
			</LazyChunkBoundary>
			{(interactive || shellInput) && state === "attached" && <p role="status" className="absolute top-2 right-3 rounded bg-muted px-2 py-1 text-xs text-foreground">{t("home.sshInteractiveReady")}</p>}
			{notice && <p role="status" className="absolute bottom-3 left-4 rounded bg-muted px-3 py-2 text-sm text-foreground">{notice}</p>}
		</div>
	);
}

export function SshProjects({ hostId, project, session }: { hostId: string; project?: string; session?: string }) {
	const { t } = useTranslation();
	const navigate = useNavigate();
	const current = useSshRead(s => sshConnection(s, hostId));
	const savedHost = useSshRead(s => s.saved.find(e => e.hostId === hostId));
	const [busy, setBusy] = useState(false);
	// A route or deep link can only open a read-only viewer. Launch requires a click.
	const [manualWorker, setManualWorker] = useState<string>();
	const [inputGrant, setInputGrant] = useState<string>();
	const [consumedInput, setConsumedInput] = useState<string>();
	const [inputEnd, setInputEnd] = useState<InputEnd>();
	const routeKey = JSON.stringify([hostId, project, session]);
	const [retiredRoute, setRetiredRoute] = useState<string>();
	const activeWorkerTerminal = useRef<{ key: string; binding: RemoteWorkerTerminalBinding } | undefined>(undefined);
	const marker = !!session && !!current && terminalWorkerInvalidated(current, session);
	useEffect(() => {
		setRetiredRoute(previous => marker ? routeKey : previous === routeKey ? previous : undefined);
	}, [routeKey, marker]);
	const [shellApproval, setShellApproval] = useState<{ connection: SshRead; alias: string; expiresAt: string }>();
	const [shellConsumed, setShellConsumed] = useState<string>();
	const [shellWarning, setShellWarning] = useState(false);
	const [shellEnd, setShellEnd] = useState<InputEnd>();
	const shellAttempt = useRef(0);
	// Changing the selected route or verified snapshot disarms any unanswered
	// warning and closes that connection-scoped shell input grant.
	useEffect(() => {
		setShellApproval(undefined); setShellConsumed(undefined); setShellWarning(false); setShellEnd(undefined);
		return () => {
			++shellAttempt.current;
			if (current) window.ao?.sshTerminal?.cancelShellInput?.(current.target);
		};
	}, [hostId, session, project, current]);
	const onShellInputEnd = useCallback((reason: InputEnd) => {
		if (current) window.ao?.sshTerminal?.cancelShellInput?.(current.target);
		setShellApproval(undefined); setShellEnd(reason);
	}, [current]);
	useEffect(() => { setInputGrant(undefined); setConsumedInput(undefined); setInputEnd(undefined); setManualWorker(undefined); setSettings(false); setTaskError(undefined); }, [hostId, session]);
	const onInputEnd = useCallback((reason: InputEnd) => { setInputGrant(undefined); setInputEnd(reason); }, []);
	const [settings, setSettings] = useState(false);
	const [taskError, setTaskError] = useState<string>();
	const taskEpoch = useRef(createTaskRouteEpoch()).current;
	const taskAttempt = useRef<{ epoch: object } | undefined>(undefined);
	const [taskBusy, setTaskBusy] = useState(false);
	const request = useUiStore(s => s.newTaskRequest);
	const lastNonce = useRef(request?.nonce ?? 0);
	const [composer, setComposer] = useState<{ connection: SshRead; epoch: object }>();
	useLayoutEffect(() => {
		const epoch = taskEpoch.enter();
		lastNonce.current = useUiStore.getState().newTaskRequest?.nonce ?? 0;
		setComposer(undefined);
		setTaskBusy(false);
		setTaskError(undefined);
		setManualWorker(undefined);
		return () => taskEpoch.retire(epoch);
	}, [routeKey, taskEpoch]);
	useEffect(() => {
		if (!request || lastNonce.current === request.nonce) return;
		lastNonce.current = request.nonce;
		const epoch = taskEpoch.capture();
		if (!epoch || request.transport !== "ssh" || request.hostId !== hostId || request.projectId !== project ||
			!current || current.snapshot.hostId !== hostId || current.snapshot.taskProject !== project ||
			current.snapshot.endpointAgent !== "claude-code" || !current.snapshot.projects.some(p => p.id === project) ||
			busy || taskBusy || composer?.connection === current) return;
		setTaskError(undefined);
		setSettings(false);
		setComposer({ connection: current, epoch });
	}, [request, current, hostId, project, busy, taskBusy, composer, taskEpoch]);
	function leave() {
		disconnectSsh(hostId);
		void navigate({ to: "/", replace: true });
	}
	const failed = (
		<div className="p-6"><p role="alert">{t("home.sshFailed")}</p>
			{savedHost && <Button onClick={async () => { const data = await readSsh(targetForHost(savedHost), hostId); if (data) selectSshHost(hostId); }}>{t("cloudCredential.connect")}</Button>}
			<Button onClick={() => void navigate({ to: "/", replace: true })}>{t("common.close")}</Button>
		</div>
	);
	if (!current || current.snapshot.hostId !== hostId) {
		activeWorkerTerminal.current = undefined;
		return failed;
	}
	const { target, snapshot } = current;
	const selected = snapshot.projects.find(p => p.id === project);
	const sessions = snapshot.sessions.filter(s => !project || s.projectId === project).flatMap(s => effectiveRemoteWorker(current, s.id) ?? []);
	const manual = !session && !!manualWorker;
	const worker = session ?? manualWorker;
	const shell = !manual && !project && !!snapshot.shells?.some(s => s.id === worker);
	if (!worker || manual || shell) activeWorkerTerminal.current = undefined;
	const shellDescriptor = shell ? snapshot.shells?.find(s => s.id === worker) : undefined;
	const shellInput = !!shellDescriptor?.inputGeneration && !!shellApproval && shellApproval.connection === current && shellApproval.alias === worker;
	const shellKey = shellDescriptor?.inputGeneration ? JSON.stringify([hostId, worker, shellDescriptor.inputGeneration, current.checkedAt]) : undefined;
	const canEnableShell = !!shellKey && shellConsumed !== shellKey && !shellWarning && target.profile === "windows-pilot" && !!window.ao?.sshTerminal?.authorizeShellInput;
	async function enableShellInput() {
		if (!canEnableShell || !current || !worker || !shellKey || !window.ao?.sshTerminal?.authorizeShellInput) return;
		const request = ++shellAttempt.current;
		setShellWarning(true); setShellEnd(undefined);
		try {
			const accepted = await window.ao.sshTerminal.authorizeShellInput(target, worker);
			if (request !== shellAttempt.current || sshConnection(useSshRead.getState(), hostId) !== current) return;
			if (accepted) {
				setShellConsumed(shellKey);
				setShellApproval({ connection: current, alias: worker, expiresAt: new Date(Date.now() + 60 * 60_000).toISOString() });
			}
		} catch { if (request === shellAttempt.current) setShellEnd("ended"); }
		finally { if (request === shellAttempt.current) setShellWarning(false); }
	}
	const taskProject = selected && selected.id === snapshot.taskProject && snapshot.endpointAgent === "claude-code" ? selected.id : undefined;
	async function startTask() {
		const epoch = taskEpoch.capture();
		if (!epoch || composer?.epoch !== epoch || composer.connection !== current || taskAttempt.current?.epoch === epoch ||
			!taskProject || !window.ao?.sshTask || !current || busy) return;
		const attempt = { epoch };
		taskAttempt.current = attempt;
		setTaskBusy(true);
		setTaskError(undefined);
		const selectedConnection = (refreshed?: typeof snapshot) => {
			if (!taskEpoch.isCurrent(epoch) || taskAttempt.current !== attempt) return undefined;
			const latest = sshConnection(useSshRead.getState(), hostId);
			return refreshed ? latest?.snapshot === refreshed ? latest : undefined : latest === current ? latest : undefined;
		};
		try {
			const reply = await createSshTask(current, hostId, taskProject, {
				selected: selectedConnection,
				profile: () => requestEndpoint({ target, hostId }, { action: "get" }, hostId),
				task: window.ao.sshTask,
				refresh: readSsh,
				accept: (id, refreshed) => {
					if (!selectedConnection(refreshed)) return false;
					setSettings(false);
					setComposer(undefined);
					setManualWorker(id);
					return true;
				},
			});
			if ("code" in reply && taskEpoch.isCurrent(epoch) && taskAttempt.current === attempt) setTaskError(reply.code);
		} finally {
			if (taskAttempt.current === attempt) {
				taskAttempt.current = undefined;
				if (taskEpoch.isCurrent(epoch)) setTaskBusy(false);
			}
		}
	}
	const taskAlert = taskError && <p role="alert" className="px-3 text-destructive">{t("home.sshTaskFailed", { defaultValue: "Could not confirm the remote task. Check the host and retry." })} ({taskError})</p>;
	if (worker) {
		// Only a session of the verified snapshot opens; the host resolves the rest.
		const selectedWorker = sessions.find(s => s.id === worker && (!manual || s.manual));
		if (!shell && !selectedWorker) {
			activeWorkerTerminal.current = undefined;
			return failed;
		}
		if (!shell && !manual && selectedWorker && (marker || retiredRoute === routeKey)) {
			activeWorkerTerminal.current = undefined;
			return (
				<main className="flex h-full w-full flex-col gap-4 p-4">
					<div className="flex items-center gap-3">
						<Button variant="outline" onClick={() => void navigate(destination(hostId, project))}>{t("home.sshTerminalBack")}</Button>
						<span className="truncate font-mono text-xs">{target.user}@{target.host}:{target.port} · {worker}</span>
					</div>
					<WorkerState session={selectedWorker} checkedAt={current.checkedAt} />
					<p className="text-xs text-muted-foreground">{t("shell.updatedAt", { time: new Date(current.checkedAt).toLocaleString() })}</p>
					{inputEnd && <p role="status">{t("home.sshInputEnded")}</p>}
					<div className="flex gap-2">
						<Button variant="outline" disabled={busy} onClick={async () => {
							setRetiredRoute(routeKey);
							setBusy(true);
							try { await readSsh(target, hostId); } finally { setBusy(false); }
						}}>{busy ? t("common.loading") : t("settings.project.refresh")}</Button>
						{!marker && !workerEnded(selectedWorker) && <Button disabled={busy} onClick={() => setRetiredRoute(undefined)}>{t("home.sshTerminal")}</Button>}
					</div>
				</main>
			);
		}
		// Ordinary ended workers never start a terminal or advertise input. The
		// separately opt-in manual QA launch remains reachable only by its explicit click.
		if (!shell && !manual && selectedWorker && workerEnded(selectedWorker)) {
			activeWorkerTerminal.current = undefined;
			return (
			<main className="flex h-full w-full flex-col gap-4 p-4">
				<div className="flex items-center gap-3">
					<Button variant="outline" onClick={() => { setInputGrant(undefined); void navigate(destination(hostId, project)); }}>{t("home.sshTerminalBack")}</Button>
					<span className="truncate font-mono text-xs">{target.user}@{target.host}:{target.port} · {worker}</span>
				</div>
				<WorkerState session={selectedWorker} checkedAt={current.checkedAt} />
				<p className="text-xs text-muted-foreground">{t("shell.updatedAt", { time: new Date(current.checkedAt).toLocaleString() })}</p>
				<p className="text-sm text-muted-foreground">{t("remote.sshEndedUnavailable")}</p>
			</main>
			);
		}
		const grant = !manual && !shell ? selectedWorker?.interactive : undefined;
		const grantKey = grant && target.profile === "pilot" ? JSON.stringify([hostId, worker, grant.generation, grant.grantId, grant.expiresAt]) : undefined;
		const interactive = !!grantKey && inputGrant === grantKey;
		const canEnable = !!grant && !!grantKey && consumedInput !== grantKey && Date.parse(grant.expiresAt) > Date.now();
		const terminalKey = JSON.stringify([target, worker, manual, interactive, shellInput, ...(!manual && !shell ? [hostId, project] : [])]);
		let onWorkerTerminalLoss: (() => void) | undefined;
		if (!manual && !shell) {
			// Bind once per actual pane (including mode switches). A replacement
			// snapshot alone does not let a late callback invalidate new facts.
			if (activeWorkerTerminal.current?.key !== terminalKey) activeWorkerTerminal.current = {
				key: terminalKey, binding: { kind: "worker", connection: current, hostId, workerId: worker },
			};
			const evidence = activeWorkerTerminal.current.binding;
			onWorkerTerminalLoss = () => {
				// A callback from a retired pane is not evidence about the new
				// selection. A still-active pane must retire even when a newer
				// verified snapshot makes its older observation ineligible for CAS.
				if (activeWorkerTerminal.current?.binding !== evidence) return;
				invalidateSshWorkerTerminal(evidence, evidence);
				activeWorkerTerminal.current = undefined;
				setRetiredRoute(routeKey);
				setInputGrant(undefined);
				if (interactive) setInputEnd("ended");
			};
		}
		return (
			<main className="flex h-full w-full flex-col">
				<div className="flex items-center gap-3 border-b px-4 py-2 text-sm">
					<Button variant="outline" onClick={() => {
						setManualWorker(undefined);
						setInputGrant(undefined);
						if (shell) onShellInputEnd("ended");
						void navigate(destination(hostId, project));
					}}>{t("home.sshTerminalBack")}</Button>
					<span className="truncate font-mono text-xs">{target.user}@{target.host}:{target.port} · {shell ? t(shellInput ? "terminal.sessionAria" : "home.sshQaShell") : worker}</span>
					{!manual && !shell && selectedWorker && <WorkerState session={selectedWorker} checkedAt={current.checkedAt} compact />}
					<span className="ml-auto text-muted-foreground">{manual ? t("home.sshManual") : interactive ? t("home.sshInteractiveHint") : shellInput ? null : t("home.sshTerminalHint")}</span>
					{shell && (shellInput ? <Button variant="outline" onClick={() => onShellInputEnd("ended")}>{t("home.sshDisableInput")}</Button> : canEnableShell && <Button variant="outline" onClick={() => void enableShellInput()}>{t("home.sshEnableInput")}</Button>)}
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
				{shell && !shellInput && shellEnd && <p role="status" className="border-b px-4 py-2 text-xs">{t(shellEnd === "expired" ? "home.sshInputExpired" : "home.sshInputEnded")}</p>}
				<SshTerminal key={terminalKey} target={target} session={worker} manual={manual} shell={shell} interactive={interactive} shellInput={shellInput}
					inputExpiresAt={shellInput ? shellApproval?.expiresAt : grant?.expiresAt} onInputEnd={shellInput ? onShellInputEnd : onInputEnd} onWorkerTerminalLoss={onWorkerTerminalLoss} />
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
					await readSsh(target, hostId);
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
					{taskProject && window.ao?.sshTask && <NewTaskButton disabled={busy || taskBusy} onClick={() => useUiStore.getState().requestNewTask(taskProject, hostId, "ssh")} />}
				</div>
				{taskProject && composer?.connection === current && (
					<NewTaskDialogFrame open title={`${selected?.name} · ${target.user}@${target.host}:${target.port}`}
						onOpenChange={open => { if (!open && !taskBusy) { setComposer(undefined); setTaskError(undefined); } }}>
						<TaskComposerForm canSubmit={!busy && !taskBusy} isSubmitting={taskBusy} onCreate={() => void startTask()}
							labels={{ start: t("newTask.create"), starting: t("newTask.starting") }}
							controls={<span className="flex-1">{t("home.sshManual")}</span>}>
							<p className="p-3">{t("home.sshTaskHint", { defaultValue: "Create a session using this host’s saved profile. Type your first prompt in the terminal." })}</p>
							{taskAlert}
						</TaskComposerForm>
					</NewTaskDialogFrame>
				)}
				{composer?.connection !== current && taskAlert}
				<ul className="space-y-2">{sessions.map(s => <li className="flex items-center gap-3" key={s.id}>
					<div className="min-w-0 flex-1 break-all"><span>{s.projectId} · {s.id}</span><WorkerState session={s} checkedAt={current.checkedAt} /></div>
					{s.manual
						? <Button size="sm" disabled={busy} onClick={() => setManualWorker(s.id)}>{t("home.sshOpenClaude")}</Button>
						: <Button size="sm" variant="outline" onClick={() => void navigate({
							to: "/ssh/$sshHost", params: { sshHost: hostId }, search: { project, session: s.id },
						})}>{t(workerEnded(s) || terminalWorkerInvalidated(current, s.id) ? "remote.sshWorkerDetails" : "home.sshTerminal")}</Button>}
				</li>)}</ul>
			</>}
		</main>
	);
}
