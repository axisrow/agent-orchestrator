/**
 * Inert redacted local-IPC binding adapter for SSH health. No transport,
 * scheduler, snapshot parsing or authority. The owning main read operation
 * must emit this view atomically with its independently verified snapshot.
 */
import type { PassiveSshBinding, PassiveSshPhase, PassiveSshResult } from "./ssh-host-health";

export type SshHealthFailure = Exclude<PassiveSshResult["kind"], "verified">;
export type SshHealthView = Readonly<{
	binding: PassiveSshBinding;
	phase: PassiveSshPhase;
	needsFreshVerification: boolean;
	failure?: SshHealthFailure;
}>;

function isRecord(value: unknown): value is Record<string, unknown> {
	return !!value && typeof value === "object" && !Array.isArray(value);
}
function exactKeys(value: Record<string, unknown>, keys: readonly string[]): boolean {
	return Object.keys(value).every(key => keys.includes(key));
}
function readBinding(value: unknown): PassiveSshBinding | undefined {
	if (!isRecord(value) || !exactKeys(value, ["hostId", "targetKey", "epoch"])) return undefined;
	const { hostId, targetKey, epoch } = value;
	// TargetKey is opaque and must come from the trusted main process. Do
	// not reconstruct it from renderer address fields or Auto discovery.
	if (typeof hostId !== "string" || !/^h_[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}$/.test(hostId) ||
		typeof targetKey !== "string" || targetKey.length > 512 || !/^(?:local|pilot|windows-pilot):[A-Za-z0-9._@:-]+$/.test(targetKey) ||
		typeof epoch !== "number" || !Number.isSafeInteger(epoch) || epoch < 0) return undefined;
	return { hostId, targetKey, epoch };
}
export function sameSshHealthBinding(a: PassiveSshBinding, b: PassiveSshBinding): boolean {
	return a.hostId === b.hostId && a.targetKey === b.targetKey && a.epoch === b.epoch;
}

/** Accept only the fixed redacted projection. No remote snapshot, grant,
 * credential, separate address fields, raw error or terminal frame belongs here.
 */
export function readSshHealthView(value: unknown): SshHealthView | undefined {
	if (!isRecord(value) || !exactKeys(value, ["binding", "phase", "needsFreshVerification", "failure"])) return undefined;
	const binding = readBinding(value.binding);
	const { phase, needsFreshVerification, failure } = value;
	if (!binding || typeof needsFreshVerification !== "boolean") return undefined;
	switch (phase) {
		case "connected":
			if (needsFreshVerification || failure !== undefined) return undefined;
			return { binding, phase, needsFreshVerification };
		case "reachable-needs-verification":
		case "disconnected":
			if (!needsFreshVerification || failure !== undefined) return undefined;
			return { binding, phase, needsFreshVerification };
		case "local-not-ready":
			if (!needsFreshVerification || failure !== "local-not-ready") return undefined;
			return { binding, phase, needsFreshVerification, failure };
		case "reconnecting-silent":
		case "reconnecting-answering":
		case "unreachable":
			if (!needsFreshVerification || failure !== "unanswered") return undefined;
			return { binding, phase, needsFreshVerification, failure };
		case "refused":
			if (!needsFreshVerification || (failure !== "identity-mismatch" && failure !== "auth-rejected" &&
				failure !== "host-key-rejected" && failure !== "unverified")) return undefined;
			return { binding, phase, needsFreshVerification, failure };
		default: return undefined;
	}
}

/** For the successful *bound read envelope only*, after the existing
 * snapshot/target/Auto checks and renderer pending-request fence. A
 * separately fetched health view cannot establish an initial binding.
 */
export function adoptFreshSshHealthBinding(snapshotHostId: string, value: unknown, previous?: PassiveSshBinding): PassiveSshBinding | undefined {
	const view = readSshHealthView(value);
	if (!view || view.phase !== "connected" || view.binding.hostId !== snapshotHostId ||
		(previous?.hostId === snapshotHostId && view.binding.epoch <= previous.epoch)) return undefined;
	return view.binding;
}

/** Existing accepted read owns the independent comparison basis. A view
 * whose internal binding is self-consistent but from an older read, target
 * or host must be ignored, not used to relabel or authorize the new row.
 */
export function matchSshHealthView(current: PassiveSshBinding | undefined, value: unknown): SshHealthView | undefined {
	const view = readSshHealthView(value);
	return current && view && sameSshHealthBinding(current, view.binding) ? view : undefined;
}

/** UI blocker only, never main-process permission. No fallback from a
 * present but invalid/missing bound-mode observation to a connected label.
 * Legacy mode is selected only when the entire new local bridge is absent.
 */
export function boundSshHealthBlocksNewAction(boundMode: boolean, current: PassiveSshBinding | undefined, value: unknown): boolean {
	if (!boundMode) return false;
	const view = matchSshHealthView(current, value);
	return !view || view.phase !== "connected" || view.needsFreshVerification;
}

/** UI evidence only: an attached local pane has a unique mount token.
 * An older pane cannot retire a replacement that reused the route and
 * the same verified connection object. All relay modes use this fence.
 */
export type RetainedSshRelay<T> = Readonly<{ key: string; connection: T; token: symbol }>;
export function isExactRetainedSshRelay<T>(current: RetainedSshRelay<T> | undefined, key: string, connection: T, token: symbol): boolean {
	return !!current && current.token === token && current.key === key && current.connection === connection;
}

/** A hard local retirement destroys retained-view eligibility. A later
 * passive success is still not authority to recreate that lost pane.
 */
export function retainSshRelayOnHealth<T>(current: RetainedSshRelay<T> | undefined, key: string, connection: T, health: SshHealthView | undefined): RetainedSshRelay<T> | undefined {
	if (!current || current.key !== key || current.connection !== connection || health?.phase === "unreachable" || health?.phase === "refused" || health?.phase === "disconnected") return undefined;
	return current;
}
