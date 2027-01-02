import { create } from "zustand";
import type { HostSnapshot, SshCatalogEntry, SshHostFailure, SshTarget, SshConnectRequest } from "../../shared/host-snapshot";
import { invalidateWorkerTerminal, type RemoteWorkerTerminalBinding } from "../lib/remote-worker-terminal-invalidation";

export type SshRead = { target: SshTarget; snapshot: HostSnapshot; checkedAt: number; invalidatedTerminalWorkerIds?: readonly string[] };
export type SshReadState = {
	current: SshRead | null;
	saved: SshCatalogEntry[];
	connections: Record<string, SshRead>;
	failures: Record<string, SshHostFailure>;
	stale: Record<string, Pick<HostSnapshot, "projects" | "sessions">>;
};
export const useSshRead = create<SshReadState>(() => ({ current: null, saved: [], connections: {}, failures: {}, stale: {} }));
const endpointKey = (target: SshConnectRequest) => `${target.user}@${target.host.toLowerCase()}:${target.port}`;
export const targetForHost = ({ host, port, user, profile }: SshCatalogEntry): SshTarget => ({ host, port, user, ...(profile !== undefined && { profile }) });
export const sshConnection = (state: SshReadState, hostId: string) => state.connections[hostId] ?? (state.current?.snapshot.hostId === hostId ? state.current : undefined);

// Publish only a view marker; the raw verified observation is never rewritten.
export function invalidateSshWorkerTerminal(active: RemoteWorkerTerminalBinding | undefined, evidence: RemoteWorkerTerminalBinding): boolean {
	let invalidated = false;
	useSshRead.setState(state => {
		const previous = sshConnection(state, evidence.hostId);
		const next = invalidateWorkerTerminal(active, evidence, previous);
		if (!next) return state;
		invalidated = true;
		return {
			connections: { ...state.connections, [evidence.hostId]: next },
			current: state.current === previous ? next : state.current,
		};
	});
	return invalidated;
}

let sequence = 0;
let listGeneration = 0;
const pending = new Map<string, number>();
function removeConnection(state: SshReadState, hostId: string) {
	const connections = { ...state.connections }, stale = { ...state.stale };
	delete connections[hostId]; delete stale[hostId];
	return { connections, stale, current: state.current?.snapshot.hostId === hostId ? null : state.current };
}

// Catalog is owned by the daemon. The renderer never persists credentials,
// snapshots or another copy of the authority; the list is a transient view.
export async function loadSshHosts() {
	const request = ++listGeneration;
	const saved = await window.ao?.listSshHosts?.().catch(() => null);
	if (request !== listGeneration || !saved) return;
	useSshRead.setState(state => ({ saved, stale: Object.fromEntries(Object.entries(state.stale).filter(([id]) => saved.some(e => e.hostId === id))), connections: Object.fromEntries(Object.entries(state.connections).filter(([id]) => saved.some(e => e.hostId === id))), current: state.current && saved.some(e => e.hostId === state.current?.snapshot.hostId) ? state.current : null }));
}

export function disconnectSsh(hostId?: string) {
	if (hostId === undefined) {
		cancelSshRead();
		window.ao?.disconnectSsh?.();
		useSshRead.setState({ current: null, connections: {}, stale: {}, failures: {} });
		return;
	}
	const state = useSshRead.getState();
	const saved = state.saved.find(e => e.hostId === hostId);
	const target = sshConnection(state, hostId)?.target ?? (saved && targetForHost(saved));
	if (target) { pending.delete(endpointKey(target)); window.ao?.disconnectSsh?.(target); }
	useSshRead.setState(s => {
		const failures = { ...s.failures }; delete failures[hostId];
		return { ...removeConnection(s, hostId), failures };
	});
}

export async function forgetSsh(hostId: string) {
	const saved = useSshRead.getState().saved.find(e => e.hostId === hostId);
	if (!saved || !window.ao?.forgetSshHost) return false;
	disconnectSsh(hostId);
	if (!await window.ao.forgetSshHost(targetForHost(saved), hostId).catch(() => false)) return false;
	listGeneration++;
	useSshRead.setState(s => ({ ...removeConnection(s, hostId), saved: s.saved.filter(e => e.hostId !== hostId), failures: Object.fromEntries(Object.entries(s.failures).filter(([id]) => id !== hostId)) }));
	return true;
}

export function cancelSshRead(target?: SshConnectRequest) {
	if (target) {
		pending.delete(endpointKey(target));
		if (target.profile === "auto") window.ao?.cancelSshAuto?.(target);
	} else pending.clear();
}

export function selectSshHost(hostId: string) {
	sequence++;
	const current = sshConnection(useSshRead.getState(), hostId);
	if (current) useSshRead.setState({ current });
}

export async function readSsh(target: SshConnectRequest, expectedHostId?: string, label?: string, onFailure?: (failure: SshHostFailure) => void) {
	const key = endpointKey(target), request = ++sequence;
	pending.set(key, request);
	const state = useSshRead.getState();
	const saved = state.saved.find(e => endpointKey(targetForHost(e)) === key);
	const expected = expectedHostId ?? saved?.hostId;
	if (expected && state.failures[expected]) useSshRead.setState(s => {
		const failures = { ...s.failures }; delete failures[expected];
		return { failures };
	});
	let snapshot: HostSnapshot | null | undefined;
	let resolved: SshTarget | undefined;
	let autoFailure: SshHostFailure | undefined;
	if (target.profile === "auto") {
		const reply = await window.ao?.readSshAuto?.(target, expected, label).catch(() => null);
		if (reply && "failure" in reply) autoFailure = reply.failure;
		if (reply && "snapshot" in reply) {
			const concrete = reply.target;
			const family = reply.snapshot.osFamily === "unix" ? "pilot" : reply.snapshot.osFamily === "windows" ? "windows-pilot" : undefined;
			if (family && concrete.profile === family && concrete.host === target.host && concrete.user === target.user && concrete.port === target.port &&
				(!saved || saved.profile === concrete.profile && saved.host === concrete.host && saved.hostId === reply.snapshot.hostId)) {
				resolved = concrete;
				snapshot = reply.snapshot;
			}
		}
	} else {
		const read = window.ao?.readSshHost;
		resolved = target;
		snapshot = await (label !== undefined ? read?.(target, expected, label) : expected === undefined ? read?.(target) : read?.(target, expected))?.catch(() => null);
	}
	if (pending.get(key) !== request) return undefined;
	const verified = snapshot && (expected === undefined || snapshot.hostId === expected) ? snapshot : null;
	if (!verified || !resolved) {
		const failure = target.profile === "auto" ? autoFailure ?? "unverified" : await window.ao?.sshHostFailure?.(target).catch(() => null) ?? "unverified";
		if (pending.get(key) !== request) return undefined;
		pending.delete(key);
		if (expected) useSshRead.setState(s => {
			const last = sshConnection(s, expected)?.snapshot;
			// Never retain a terminal/manual/interactive grant or let a stale row route.
			const previous = last ? { projects: last.projects.map(({ id, name }) => ({ id, name })), sessions: last.sessions.map(({ id, projectId }) => ({ id, projectId })) } : s.stale[expected];
			const next = removeConnection(s, expected);
			if (previous && s.saved.some(e => e.hostId === expected)) next.stale[expected] = previous;
			return { ...next, failures: { ...s.failures, [expected]: failure } };
		});
		onFailure?.(failure);
		return null;
	}
	pending.delete(key);
	const current = { target: resolved, snapshot: verified, checkedAt: Date.now() };
	useSshRead.setState(s => {
		const failures = { ...s.failures }, stale = { ...s.stale }; delete failures[verified.hostId]; delete stale[verified.hostId];
		return { stale, current: request === sequence ? current : s.current, connections: { ...s.connections, [verified.hostId]: current }, failures };
	});
	// Read back catalog after a successful explicit connection. A stale list
	// from before registration cannot erase the newly accepted host.
	if (window.ao?.listSshHosts) await loadSshHosts();
	return verified;
}
