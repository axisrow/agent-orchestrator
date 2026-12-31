import { create } from "zustand";
import type { HostSnapshot, SshReadFailure, SshTarget } from "../../shared/host-snapshot";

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

export async function readSsh(target: SshTarget, onError?: (failure: SshReadFailure["error"]) => void) {
	const request = ++generation;
	const result = await window.ao?.readSshHost?.(target).catch(() => null);
	if (request !== generation) return undefined;
	if (result && "error" in result) {
		useSshRead.setState({ current: null });
		onError?.(result.error);
		return null;
	}
	useSshRead.setState({ current: result ? { target, snapshot: result, checkedAt: Date.now() } : null });
	return result ?? null;
}
