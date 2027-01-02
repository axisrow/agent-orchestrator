/**
 * Passive health only for an already verified saved SSH host.
 * Threshold/count helpers adapted from upstream #13070,
 * merge 6dabb4c74987f7f95556f457dd10886eb915ac39.
 * No IPC, authority, transport, selection, timer or launch side effects.
 */
export const SSH_UNREACHABLE_AFTER_MS = 30_000;
export const SSH_UNREACHABLE_AFTER_CHECKS = 4;
export const SSH_CONNECTED_CHECK_MS = 10_000;
export const SSH_MISSED_CHECK_RETRY_MS = 3_000;
export const SSH_RECENT_TRAFFIC_MS = 15_000;

type FailedChecks = { since: number; checks: number };

function countFailedCheck(previous: FailedChecks | undefined, now: number): FailedChecks {
	return { since: previous?.since ?? now, checks: (previous?.checks ?? 0) + 1 };
}

function checksSayUnreachable(failed: FailedChecks | undefined, now: number): boolean {
	return failed !== undefined && failed.checks >= SSH_UNREACHABLE_AFTER_CHECKS && now - failed.since >= SSH_UNREACHABLE_AFTER_MS;
}

export type PassiveSshPhase = "connected" | "reconnecting-silent" | "reconnecting-answering" | "unreachable" |
	"local-not-ready" | "reachable-needs-verification" | "refused" | "disconnected";
type PassiveSshFailure = "unanswered" | "local-not-ready" | "host-key-rejected" | "auth-rejected" | "identity-mismatch" | "unverified";

export type PassiveSshBinding = Readonly<{ hostId: string; targetKey: string; epoch: number }>;
export type PassiveSshTicket = Readonly<{ binding: PassiveSshBinding; attempt: number; startedAt: number }>;
export type PassiveSshHealth = Readonly<{
	binding: PassiveSshBinding;
	phase: PassiveSshPhase;
	attempt: number;
	inFlight?: PassiveSshTicket;
	failed?: FailedChecks;
	lastEvidenceAt: number;
	lastTrafficAt?: number;
	nextCheckAt?: number;
	needsFreshVerification: boolean;
	// Grace only preserves a local relay; not an authority receipt.
	relayMayRemain: boolean;
}>;
export type PassiveSshResult = { kind: "verified"; hostId: string } | { kind: PassiveSshFailure };
export type PassiveSshSettlement = { health: PassiveSshHealth; closeLocalRelay: boolean };

function sameBinding(a: PassiveSshBinding, b: PassiveSshBinding): boolean {
	return a.hostId === b.hostId && a.targetKey === b.targetKey && a.epoch === b.epoch;
}
function clockOK(now: number, after: number): boolean {
	return Number.isFinite(now) && now >= 0 && now >= after;
}

/** Only an independently verified normal snapshot may establish this state. */
export function verifiedSshHealth(binding: PassiveSshBinding, now: number): PassiveSshHealth | undefined {
	if (!binding.hostId || !binding.targetKey || !Number.isSafeInteger(binding.epoch) || binding.epoch < 0 || !clockOK(now, 0)) return undefined;
	return { binding: { ...binding }, phase: "connected", attempt: 0, lastEvidenceAt: now,
		nextCheckAt: now + SSH_CONNECTED_CHECK_MS, needsFreshVerification: false, relayMayRemain: true };
}

/** The owning caller supplies a monotonic clock and visible-window evidence.
 * This only returns a ticket; it must not call the destructive readSsh.
 * One in-flight ticket per exact pinned target and generation.
 */
export function beginPassiveSshCheck(health: PassiveSshHealth, now: number, visible: boolean): { health: PassiveSshHealth; ticket: PassiveSshTicket } | undefined {
	if (!visible || health.inFlight || health.nextCheckAt === undefined || !clockOK(now, health.lastEvidenceAt) ||
		now < health.nextCheckAt || !Number.isSafeInteger(health.attempt + 1)) return undefined;
	const ticket = { binding: { ...health.binding }, attempt: health.attempt + 1, startedAt: now };
	return { health: { ...health, attempt: ticket.attempt, inFlight: ticket }, ticket };
}

/** Only actual inbound traffic on the existing exact authenticated relay may
 * supply this observation. Local/cached frames or a new connection cannot.
 * It carries no authority for a new terminal or task.
 */
export function acknowledgeExistingSshTraffic(health: PassiveSshHealth, binding: PassiveSshBinding, now: number): PassiveSshHealth {
	if (!sameBinding(binding, health.binding) || !health.relayMayRemain || !clockOK(now, health.lastEvidenceAt) ||
		!clockOK(now, health.lastTrafficAt ?? 0)) return health;
	return { ...health, lastTrafficAt: now };
}

/** Superseded, cancelled and wrong-target settlements are inert.
 * A passive success NEVER creates a new authority or restores a closed relay.
 */
export function settlePassiveSshCheck(health: PassiveSshHealth, ticket: PassiveSshTicket, result: PassiveSshResult, now: number): PassiveSshSettlement {
	const unchanged = { health, closeLocalRelay: false };
	if (health.inFlight !== ticket || !sameBinding(health.binding, ticket.binding) ||
		!clockOK(now, Math.max(ticket.startedAt, health.lastEvidenceAt, health.lastTrafficAt ?? 0))) return unchanged;
	const { inFlight: _unused, ...before } = health;
	const base = { ...before, lastEvidenceAt: now };
	if (result.kind === "verified" && result.hostId === health.binding.hostId) {
		const phase = before.needsFreshVerification ? "reachable-needs-verification" : "connected";
		return { health: { ...base, phase, failed: undefined, nextCheckAt: now + SSH_CONNECTED_CHECK_MS }, closeLocalRelay: false };
	}
	if (result.kind === "verified" || result.kind === "identity-mismatch" || result.kind === "host-key-rejected" ||
		result.kind === "auth-rejected" || result.kind === "unverified" || (result.kind !== "unanswered" && result.kind !== "local-not-ready")) {
		return { health: { ...base, phase: "refused", failed: undefined, nextCheckAt: undefined, needsFreshVerification: true, relayMayRemain: false },
			closeLocalRelay: before.relayMayRemain };
	}
	if (result.kind === "local-not-ready") {
		return { health: { ...base, phase: "local-not-ready", failed: undefined, nextCheckAt: now + SSH_MISSED_CHECK_RETRY_MS, needsFreshVerification: true }, closeLocalRelay: false };
	}
	const recent = before.relayMayRemain && before.lastTrafficAt !== undefined && now - before.lastTrafficAt < SSH_RECENT_TRAFFIC_MS;
	const failed = recent ? undefined : countFailedCheck(before.failed, now);
	const unreachable = checksSayUnreachable(failed, now);
	return { health: { ...base, failed,
		phase: recent ? "reconnecting-answering" : unreachable ? "unreachable" : "reconnecting-silent",
		needsFreshVerification: true, relayMayRemain: before.relayMayRemain && !unreachable,
		nextCheckAt: now + SSH_MISSED_CHECK_RETRY_MS },
		closeLocalRelay: before.relayMayRemain && unreachable };
}

/** Explicit Disconnect/Forget always ends local grace and cancels the ticket.
 * The catalog's saved pin is owned elsewhere and is not modified here.
 */
export function disconnectPassiveSsh(health: PassiveSshHealth): PassiveSshSettlement {
	return { health: { ...health, phase: "disconnected", inFlight: undefined, failed: undefined,
		nextCheckAt: undefined, needsFreshVerification: true, relayMayRemain: false }, closeLocalRelay: health.relayMayRemain };
}

/** UI blocker only, never permission to send. All existing main-process relay
 * ownership/generation checks still apply; no buffering or replay is allowed.
 */
export function passiveSshBlocksNewAction(health: PassiveSshHealth): boolean {
	return health.needsFreshVerification || health.phase !== "connected";
}
export function passiveSshBlocksExistingHumanInput(health: PassiveSshHealth): boolean {
	return !health.relayMayRemain || (health.phase !== "connected" && health.phase !== "reconnecting-answering");
}
