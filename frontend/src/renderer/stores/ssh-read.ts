import { create } from "zustand";
import type { AutoFailure, HostSnapshot, SshTarget } from "../../shared/host-snapshot";

export type SshRead = { target: SshTarget; snapshot: HostSnapshot; checkedAt: number };
export const useSshRead = create<{ current: SshRead | null; autoFailure?: AutoFailure }>(() => ({ current: null }));

// The CLI exits after every read. Only the selected, verified data survives
// navigation. A late completion cannot restore a dismissed connection.
let generation = 0;
export function disconnectSsh() {
	generation++;
	window.ao?.disconnectSsh?.();
	useSshRead.setState({ current: null, autoFailure: undefined });
}

export function cancelSshRead() {
	generation++;
}

export async function readSsh(target: SshTarget) {
	const request = ++generation;
	const result = await window.ao?.readSshHost?.(target).catch(() => null);
	if (request !== generation) return undefined;
	if (result && "autoFailure" in result) {
		useSshRead.setState({ current: null, autoFailure: result.autoFailure });
		return null;
	}
	const snapshot = result;
	useSshRead.setState({ autoFailure: undefined, current: snapshot ? { target, snapshot, checkedAt: Date.now() } : null });
	return snapshot ?? null;
}
