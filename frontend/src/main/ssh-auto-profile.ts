import type { SshAutoRequest, SshCatalogEntry, SshTarget } from "../shared/host-snapshot";
import { verifiedSnapshot } from "./verified-snapshot";

// Auto is a transient request, never a persisted catalog/terminal profile.
export type { SshAutoRequest } from "../shared/host-snapshot";

// Resolve only the coarse family from a snapshot received over the existing
// authenticated channel. The caller must pass the existing concrete-target
// verifier and supply any previously pinned catalog entry. This helper grants
// no transport access, returns no session authority, and never persists a pin.
export function resolveSshAutoTarget(
	request: SshAutoRequest,
	raw: string,
	verifyConcreteTarget: (target: SshTarget) => boolean,
	expected?: SshCatalogEntry,
): { target: SshTarget; hostId: string } | undefined {
	if (!request || request.profile !== "auto" || request.host === "127.0.0.1" ||
		Object.keys(request).length !== 4 || !["host", "port", "user", "profile"].every(key => Object.hasOwn(request, key))) {
		return undefined;
	}
	try {
		const snapshot = verifiedSnapshot(raw, expected?.hostId);
		const profile = snapshot.osFamily === "unix" ? "pilot" : snapshot.osFamily === "windows" ? "windows-pilot" : undefined;
		if (!profile) return undefined;
		const target: SshTarget = { host: request.host, port: request.port, user: request.user, profile };
		if (expected && (expected.hostId !== snapshot.hostId || expected.host !== target.host ||
			expected.port !== target.port || expected.user !== target.user || expected.profile !== target.profile)) {
			return undefined;
		}
		if (!verifyConcreteTarget(target)) return undefined;
		return { target, hostId: snapshot.hostId };
	} catch {
		return undefined;
	}
}
