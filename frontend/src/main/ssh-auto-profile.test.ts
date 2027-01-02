import { expect, it, vi } from "vitest";
import type { SshCatalogEntry, SshTarget } from "../shared/host-snapshot";
import { resolveSshAutoTarget, type SshAutoRequest } from "./ssh-auto-profile";

const hostId = "h_01234567-1234-1234-1234-123456789abc";
const otherId = "h_22222222-2222-2222-2222-222222222222";
const request: SshAutoRequest = { host: "fixture.example.invalid", port: 2222, user: "fixture", profile: "auto" };
const base = { hostId, apiVersion: 1, projects: [{ id: "p", name: "Fixture" }], sessions: [] };
const raw = (extra: object) => JSON.stringify({ ...base, ...extra });

it.each([["unix", "pilot"], ["windows", "windows-pilot"]] as const)("resolves %s to the concrete %s profile only", (osFamily, profile) => {
	const verify = vi.fn((_target: SshTarget) => true);
	const target = { host: request.host, port: request.port, user: request.user, profile };
	expect(resolveSshAutoTarget(request, raw({
		osFamily, path: "PRIVATE", credentials: "PRIVATE",
		sessions: [{ id: "s", projectId: "p", isTerminated: false, activity: { state: "active" },
			interactive: { session: "s", generation: "g1", grantId: "grant", expiresAt: "2027-01-02T10:00:00Z" } }],
	}), verify)).toEqual({ target, hostId });
	expect(verify).toHaveBeenCalledExactlyOnceWith(target);
});

it("refuses unknown or malformed family and invalid snapshots without a concrete-profile fallback", () => {
	const verify = vi.fn((_target: SshTarget) => true);
	for (const family of [undefined, null, "", "PRIVATE", { value: "unix" }]) {
		expect(resolveSshAutoTarget(request, raw({ osFamily: family }), verify)).toBeUndefined();
	}
	for (const invalid of ["not JSON", raw({ osFamily: "unix", apiVersion: 2 }), raw({ osFamily: "unix", hostId: "wrong" }),
		raw({ osFamily: "unix", projects: [...base.projects, { id: "p", name: "Duplicate" }] })]) {
		expect(resolveSshAutoTarget(request, invalid, verify)).toBeUndefined();
	}
	expect(verify).not.toHaveBeenCalled();
});

it("preserves the exact persisted tuple, host identity and concrete family on reconnect", () => {
	const verify = vi.fn((_target: SshTarget) => true);
	const saved: SshCatalogEntry = { host: request.host, port: request.port, user: request.user, profile: "pilot", hostId, label: "Fixture" };
	expect(resolveSshAutoTarget(request, raw({ osFamily: "unix" }), verify, saved))
		.toEqual({ target: { host: request.host, port: request.port, user: request.user, profile: "pilot" }, hostId });
	for (const changed of [{ host: "other.example.invalid" }, { port: 2223 }, { user: "other" },
		{ hostId: otherId }, { profile: "windows-pilot" as const }]) {
		expect(resolveSshAutoTarget(request, raw({ osFamily: "unix" }), verify, { ...saved, ...changed })).toBeUndefined();
	}
	expect(resolveSshAutoTarget(request, raw({ osFamily: "windows" }), verify, saved)).toBeUndefined();
	expect(resolveSshAutoTarget(request, raw({ osFamily: "unix", hostId: otherId }), verify, saved)).toBeUndefined();
	expect(verify).toHaveBeenCalledTimes(1);
});

it("never overrides the existing concrete-target allowlist or the local Docker profile", () => {
	const verify = vi.fn((_target: SshTarget) => false);
	expect(resolveSshAutoTarget(request, raw({ osFamily: "unix" }), verify)).toBeUndefined();
	expect(verify).toHaveBeenCalledTimes(1);
	expect(resolveSshAutoTarget({ ...request, host: "127.0.0.1" }, raw({ osFamily: "unix" }), verify)).toBeUndefined();
	expect(resolveSshAutoTarget({ ...request, command: "PRIVATE" } as SshAutoRequest, raw({ osFamily: "unix" }), verify)).toBeUndefined();
	expect(verify).toHaveBeenCalledTimes(1);
});
