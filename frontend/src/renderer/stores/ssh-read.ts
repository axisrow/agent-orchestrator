import { create } from "zustand";
import type { HostSnapshot, SshTarget } from "../../shared/host-snapshot";

export type SshRead = { target: SshTarget; snapshot: HostSnapshot; checkedAt: number };
export const useSshRead = create<{ current: SshRead | null }>(() => ({ current: null }));

// The CLI exits after every read. Only the selected, verified data survives
// navigation. A late completion cannot restore a dismissed connection.
let generation = 0;
export function disconnectSsh() {
	generation++;
	window.ao?.disconnectSsh?.();
	useSshRead.setState({ current: null });
}

export function cancelSshRead() {
	generation++;
}

export async function readSsh(target: SshTarget, expectedHostId?: string) {
	const request = ++generation;
	const read = window.ao?.readSshHost;
	const snapshot = await (expectedHostId === undefined ? read?.(target) : read?.(target, expectedHostId))?.catch(() => null);
	if (request !== generation) return undefined;
	const verified = snapshot && (expectedHostId === undefined || snapshot.hostId === expectedHostId) ? snapshot : null;
	useSshRead.setState({ current: verified ? { target, snapshot: verified, checkedAt: Date.now() } : null });
	return verified;
}
